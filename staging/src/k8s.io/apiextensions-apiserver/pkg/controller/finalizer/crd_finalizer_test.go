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

package finalizer

import (
	"context"
	"testing"

	apiextensionsv1 "k8s.io/apiextensions-api/pkg/apis/apiextensions/v1"
	"k8s.io/apiextensions-api/pkg/client/clientset/clientset/fake"
	listers "k8s.io/apiextensions-api/pkg/client/listers/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// The update handler drops the controller's own status updates, so only the queue can retry a conflict.
func TestSyncReturnsConflict(t *testing.T) {
	now := metav1.Now()
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:              "foos.example.com",
			DeletionTimestamp: &now,
			Finalizers:        []string{apiextensionsv1.CustomResourceCleanupFinalizer},
		},
	}
	crdIndexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	if err := crdIndexer.Add(crd); err != nil {
		t.Fatal(err)
	}
	client := fake.NewClientset()
	client.PrependReactor("update", "customresourcedefinitions", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(apiextensionsv1.Resource("customresourcedefinitions"), crd.Name, nil)
	})
	c := &CRDFinalizer{
		crdClient: client.ApiextensionsV1(),
		crdLister: listers.NewCustomResourceDefinitionLister(crdIndexer),
	}

	if err := c.sync(context.Background(), crd.Name); !apierrors.IsConflict(err) {
		t.Errorf("expected a conflict error so that the queue retries, got %v", err)
	}
}
