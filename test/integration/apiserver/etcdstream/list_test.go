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
	"context"
	"fmt"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onsi/gomega"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	etcd3testing "k8s.io/apiserver/pkg/storage/etcd3/testing"
	"k8s.io/apiserver/pkg/storage/value"
	"k8s.io/apiserver/pkg/storage/value/encrypt/identity"
	"k8s.io/client-go/kubernetes"
	"k8s.io/ktesting"
	kubeapiservertesting "k8s.io/kubernetes/cmd/kube-apiserver/app/testing"
	"k8s.io/kubernetes/test/integration/framework"
)

func TestCanceledHTTPListReleasesRangeStream(t *testing.T) {
	tCtx := ktesting.Init(t).WithTimeout(time.Minute, "waiting for LIST cancellation")
	_, cfg := etcd3testing.NewUnsecuredEtcd3TestClientServer(t)
	started := make(chan context.Context, 1)
	cfg.Transformer = &blockingEventTransformer{Transformer: identity.NewEncryptCheckTransformer(), started: started}
	server := kubeapiservertesting.StartTestServerOrDie(tCtx, nil, framework.DefaultTestServerFlags(), cfg)
	events := kubernetes.NewForConfigOrDie(server.ClientConfig).CoreV1().Events("default")

	// Events bypass the watch cache. With 100 objects there are enough chunks
	// to fill the result channel even after the LIST iterator reads ahead.
	const count = 100
	for i := range count {
		event := &v1.Event{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("event-%03d", i)}}
		_, err := events.Create(tCtx, event, metav1.CreateOptions{})
		tCtx.ExpectNoError(err, "create Event %s", event.Name)
	}

	before := blockedStreamSenders(tCtx)
	ctx, cancel := context.WithCancel(tCtx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := events.List(ctx, metav1.ListOptions{})
		done <- err
	}()

	var request context.Context
	tCtx.Eventually(started).Should(gomega.Receive(&request), "LIST never reached the first Event")
	tCtx.Eventually(blockedStreamSenders).Should(gomega.BeNumerically(">", before), "GetStream sender never blocked")
	cancel()
	tCtx.Eventually(done).Should(gomega.Receive(gomega.MatchError(context.Canceled)))
	tCtx.Eventually(request.Done()).Should(gomega.BeClosed())
	tCtx.Eventually(blockedStreamSenders).WithTimeout(2*time.Second).Should(gomega.Equal(before), "GetStream sender survived LIST cancellation")

	list, err := events.List(tCtx, metav1.ListOptions{})
	tCtx.ExpectNoError(err, "list Events after cancellation")
	tCtx.Expect(list.Items).To(gomega.HaveLen(count))
}

type blockingEventTransformer struct {
	value.Transformer
	started chan<- context.Context
	paused  atomic.Bool
}

func (g *blockingEventTransformer) TransformFromStorage(ctx context.Context, data []byte, key value.Context) ([]byte, bool, error) {
	if strings.HasSuffix(string(key.AuthenticatedData()), "/event-000") && !g.paused.Swap(true) {
		g.started <- ctx
		<-ctx.Done()
	}
	return g.Transformer.TransformFromStorage(ctx, data, key)
}

// A blocked send may use either a bare send or a select with cancellation.
// Exclude goroutines still receiving from gRPC by matching only the top frame.
func blockedStreamSenders(tCtx ktesting.TContext) int {
	tCtx.Helper()
	var stacks strings.Builder
	tCtx.ExpectNoError(pprof.Lookup("goroutine").WriteTo(&stacks, 2))
	count := 0
	for stack := range strings.SplitSeq(stacks.String(), "\n\n") {
		state, frames, _ := strings.Cut(stack, "\n")
		frame, _, _ := strings.Cut(frames, "\n")
		if strings.Contains(frame, "go.etcd.io/etcd/client/v3.(*kv).GetStream.func") &&
			(strings.Contains(state, "[chan send") || strings.Contains(state, "[select")) {
			count++
		}
	}
	return count
}
