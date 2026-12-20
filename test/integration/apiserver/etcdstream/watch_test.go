/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package etcdstream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onsi/gomega"
	pb "go.etcd.io/etcd/api/v3/etcdserverpb"
	clientv3 "go.etcd.io/etcd/client/v3"
	etcdkube "go.etcd.io/etcd/client/v3/kubernetes"
	"go.etcd.io/etcd/server/v3/embed"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/registry/generic"
	"k8s.io/apiserver/pkg/storage"
	"k8s.io/apiserver/pkg/storage/cacher"
	"k8s.io/apiserver/pkg/storage/etcd3"
	etcd3testing "k8s.io/apiserver/pkg/storage/etcd3/testing"
	"k8s.io/apiserver/pkg/storage/etcd3/testserver"
	"k8s.io/apiserver/pkg/storage/storagebackend"
	"k8s.io/apiserver/pkg/storage/storagebackend/factory"
	"k8s.io/apiserver/pkg/storage/value"
	"k8s.io/apiserver/pkg/storage/value/encrypt/identity"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/ktesting"
	kubeapiservertesting "k8s.io/kubernetes/cmd/kube-apiserver/app/testing"
	"k8s.io/kubernetes/test/integration/framework"
)

// A progress notification queued before a watch retry must not advance the
// replacement watch past events that it hasn't received yet.
func TestHTTPListAfterWatchRetry(t *testing.T) {
	tCtx := ktesting.Init(t).WithTimeout(time.Minute, "waiting for the cache watch to retry")
	fault := &watchRetry{
		Transformer: identity.NewEncryptCheckTransformer(),
		ready:       make(chan struct{}),
		progress:    make(chan struct{}),
		retried:     make(chan struct{}),
		disconnect:  make(chan struct{}),
		resumed:     make(chan int64, 1),
	}

	// Isolate the policy watch and its revisions from control plane writes.
	db := testserver.RunEtcd(t, func(cfg *embed.Config) {
		cfg.GRPCAdditionalServerOptions = append(cfg.GRPCAdditionalServerOptions, grpc.ChainStreamInterceptor(fault.intercept))
	})
	fault.Watcher = db.Watcher
	db.Watcher = fault
	_, cfg := etcd3testing.NewUnsecuredEtcd3TestClientServer(t)
	opts := kubeapiservertesting.NewDefaultTestServerOptions()
	opts.RESTOptionsGetterWrapFunc = func(delegate generic.RESTOptionsGetter) generic.RESTOptionsGetter {
		return &policyStorage{RESTOptionsGetter: delegate, client: db, fault: fault}
	}
	server := kubeapiservertesting.StartTestServerOrDie(tCtx, opts, framework.DefaultTestServerFlags(), cfg)
	policies := kubernetes.NewForConfigOrDie(server.ClientConfig).NetworkingV1().NetworkPolicies("default")
	tCtx.Eventually(fault.ready).Should(gomega.BeClosed(), "initial policy watch")
	defer fault.cancelFirst()

	create := func(name string) string {
		tCtx.Helper()
		obj := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name}}
		policy, err := policies.Create(tCtx, obj, metav1.CreateOptions{})
		tCtx.ExpectNoError(err, "create NetworkPolicy %s", name)
		return policy.ResourceVersion
	}
	checkList := func(rv string) {
		tCtx.Helper()
		list, err := policies.List(tCtx, metav1.ListOptions{})
		tCtx.ExpectNoError(err, "list NetworkPolicies")
		tCtx.Expect(list.ResourceVersion).To(gomega.Equal(rv))

		resp, err := db.KV.Get(tCtx, "/", clientv3.WithPrefix(), clientv3.WithKeysOnly())
		tCtx.ExpectNoError(err, "read NetworkPolicy keys from etcd")
		tCtx.Expect(fmt.Sprint(resp.Header.Revision)).To(gomega.Equal(rv))
		got := make([]string, len(list.Items))
		for i := range list.Items {
			got[i] = list.Items[i].Name
		}
		want := make([]string, len(resp.Kvs))
		for i, kv := range resp.Kvs {
			want[i] = path.Base(string(kv.Key))
		}
		tCtx.Assert(got).To(gomega.ConsistOf(want), "LIST at resourceVersion %s", rv)
	}

	// Queue updates behind a blocked send so the earlier progress reply
	// competes with the replacement watch's Created response.
	retryRev, err := strconv.ParseInt(create("retry"), 10, 64)
	tCtx.ExpectNoError(err, "parse retry resourceVersion")
	for i := range 20 {
		create(fmt.Sprintf("queued-%d", i))
	}
	checkList(create("wanted"))
	// A relist can populate the cache and pass the name checks without replaying the failed event.
	tCtx.Eventually(fault.retried).Should(gomega.BeClosed(), "second watch on the original RPC")
	tCtx.Expect(fault.retryStart).To(gomega.And(gomega.BeNumerically(">", 0), gomega.BeNumerically("<=", retryRev)), "the replacement watch must include the retry event")
	tCtx.Eventually(fault.disconnect).Should(gomega.BeClosed(), "disconnect after progress")

	var resume int64
	tCtx.Eventually(fault.resumed).Should(gomega.Receive(&resume), "policy watch reconnect")
	t.Logf("etcd resumed the watch at revision %d", resume)
	checkList(create("next"))
}

type watchRetry struct {
	clientv3.Watcher
	value.Transformer
	watching, failed, intercepted atomic.Bool
	cancelFirst                   context.CancelFunc
	progressOnce                  sync.Once

	ready, progress, retried chan struct{}
	retryStart               int64
	disconnect               chan struct{}
	resumed                  chan int64
}

// Hold cancellation of the first subscription until the reflector retries on
// the same RPC. Both watches are opened by the reflector.
func (w *watchRetry) Watch(ctx context.Context, key string, opts ...clientv3.OpOption) clientv3.WatchChan {
	if !w.watching.Swap(true) {
		ctx, w.cancelFirst = context.WithCancel(context.WithoutCancel(ctx))
		defer close(w.ready)
	}
	return w.Watcher.Watch(ctx, key, opts...)
}

// Fail the first read only after etcd has queued the waiting LIST's progress.
func (w *watchRetry) TransformFromStorage(ctx context.Context, data []byte, key value.Context) ([]byte, bool, error) {
	if bytes.HasSuffix(key.AuthenticatedData(), []byte("/retry")) && !w.failed.Swap(true) {
		select {
		case <-w.progress:
			return nil, false, errors.New("injected transient watch error")
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
	return w.Transformer.TransformFromStorage(ctx, data, key)
}

func (w *watchRetry) intercept(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if info.FullMethod != pb.Watch_Watch_FullMethodName {
		return handler(srv, stream)
	}
	return handler(srv, &watchStream{ServerStream: stream, fault: w, reconnect: w.intercepted.Swap(true)})
}

type watchStream struct {
	grpc.ServerStream
	fault      *watchRetry
	reconnect  bool
	previous   *pb.WatchRequest
	registered int
}

var errWatchInterrupted = status.Error(codes.Unavailable, "disconnect after progress")

func (s *watchStream) RecvMsg(m any) error {
	// etcd calls Recv again only after it has handled the previous request.
	w := s.fault
	if req := s.previous.GetCreateRequest(); req != nil {
		s.registered++
		if s.reconnect && s.registered == 1 {
			select {
			case w.resumed <- req.StartRevision:
			default:
			}
		} else if !s.reconnect && s.registered == 2 {
			<-w.ready
			w.cancelFirst()
			w.retryStart = req.StartRevision
			close(w.retried)
			select {
			case <-w.disconnect:
				return errWatchInterrupted
			case <-s.Context().Done():
				return s.Context().Err()
			}
		}
	}
	if s.previous.GetProgressRequest() != nil && !s.reconnect {
		w.progressOnce.Do(func() { close(w.progress) })
	}
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	s.previous = m.(*pb.WatchRequest)
	return nil
}

func (s *watchStream) SendMsg(m any) error {
	if s.reconnect {
		return s.ServerStream.SendMsg(m)
	}
	w, resp := s.fault, m.(*pb.WatchResponse)
	if len(resp.Events) > 0 && bytes.HasSuffix(resp.Events[0].Kv.Key, []byte("/queued-0")) {
		select {
		case <-w.retried:
		case <-s.Context().Done():
			return s.Context().Err()
		}
	}
	if err := s.ServerStream.SendMsg(m); err != nil {
		return err
	}
	if resp.WatchId == clientv3.InvalidWatchID && len(resp.Events) == 0 {
		// Disconnect before the retry can replay any events.
		close(w.disconnect)
		return errWatchInterrupted
	}
	return nil
}

// Inject the observed etcd client only for NetworkPolicies.
type policyStorage struct {
	generic.RESTOptionsGetter
	client *etcdkube.Client
	fault  *watchRetry
}

func (p *policyStorage) GetRESTOptions(resource schema.GroupResource, example runtime.Object) (generic.RESTOptions, error) {
	opts, err := p.RESTOptionsGetter.GetRESTOptions(resource, example)
	if err == nil && resource == networkingv1.Resource("networkpolicies") {
		opts.Decorator = p.decorate
	}
	return opts, err
}

func (p *policyStorage) decorate(cfg *storagebackend.ConfigForResource, prefix string, key generic.CacheKeyFunc,
	reverse storage.ReverseKeyFunc, newObject, newList func() runtime.Object, attrs storage.AttrFunc,
	triggers storage.IndexerFuncs, indices *cache.Indexers) (storage.Interface, factory.DestroyFunc, error) {
	v := storage.APIObjectVersioner{}
	store, err := etcd3.New(p.client, nil, cfg.Codec, newObject, newList, reverse, cfg.Prefix, prefix, cfg.GroupResource,
		p.fault, cfg.LeaseManagerConfig, etcd3.NewDefaultDecoder(cfg.Codec, v), v)
	if err != nil {
		return nil, nil, err
	}
	c, err := cacher.NewCacherFromConfig(cacher.Config{
		Storage:             store,
		Versioner:           v,
		GroupResource:       cfg.GroupResource,
		EventsHistoryWindow: cfg.EventsHistoryWindow,
		WatchCacheMaxEvents: cfg.WatchCacheMaxEvents,
		ResourcePrefix:      prefix,
		KeyFunc:             key,
		NewFunc:             newObject,
		NewListFunc:         newList,
		GetAttrsFunc:        attrs,
		IndexerFuncs:        triggers,
		Indexers:            indices,
		Codec:               cfg.Codec,
	})
	if err != nil {
		store.Close()
		return nil, nil, err
	}
	d := cacher.NewCacheDelegator(c, noListFallback{store})
	return d, sync.OnceFunc(func() {
		d.Stop()
		c.Stop()
		store.Close()
	}), nil
}

// Let the client retry a slow cache. A direct read would hide stale data.
type noListFallback struct{ storage.Interface }

func (noListFallback) GetList(context.Context, string, storage.ListOptions, runtime.Object) error {
	return apierrors.NewTooManyRequests("waiting for the policy cache", 1)
}
