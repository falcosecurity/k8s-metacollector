// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Falco Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package collectors

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/falcosecurity/k8s-metacollector/pkg/events"
	"github.com/falcosecurity/k8s-metacollector/pkg/resource"
)

// newPodCache returns a started cache, configured as the one of the manager, holding the given pods.
func newPodCache(t *testing.T, pods ...corev1.Pod) cache.Cache {
	t.Helper()

	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(corev1.SchemeGroupVersion.WithKind(resource.Pod), meta.RESTScopeNamespace)
	disableDeepCopy := true
	c, err := cache.New(&rest.Config{}, cache.Options{
		Scheme:                       scheme.Scheme,
		Mapper:                       mapper,
		DefaultUnsafeDisableDeepCopy: &disableDeepCopy,
		// Serve the pods from memory instead of an API server.
		NewInformer: func(_ toolscache.ListerWatcher, obj runtime.Object, resync time.Duration, idx toolscache.Indexers) toolscache.SharedIndexInformer {
			return toolscache.NewSharedIndexInformer(toolscache.ToListWatcherWithWatchListSemantics(&toolscache.ListWatch{
				ListWithContextFunc: func(_ context.Context, _ metav1.ListOptions) (runtime.Object, error) {
					return &corev1.PodList{ResourceVersion: "1", Items: pods}, nil
				},
				WatchFuncWithContext: func(_ context.Context, _ metav1.ListOptions) (watch.Interface, error) { return watch.NewFake(), nil },
			}, unsupportedWatchList{}), obj, resync, idx)
		},
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, IndexPodByPrefixName(ctx, c))
	done := make(chan error, 1)
	go func() { done <- c.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})
	require.True(t, c.WaitForCacheSync(ctx))
	return c
}

// unsupportedWatchList makes the informers list the objects, instead of streaming them through the watch.
type unsupportedWatchList struct{}

func (unsupportedWatchList) IsWatchListSemanticsUnSupported() bool { return true }

func TestPodsFromCache(t *testing.T) {
	inOtherNamespace := newDeploymentPod("nginx-7d9f-c", "node-3")
	inOtherNamespace.Namespace = "other"
	c := newPodCache(t, *newDeploymentPod("nginx-7d9f-a", "node-1"), *newDeploymentPod("nginx-7d9f-b", "node-2"),
		*newPod("standalone", "node-1"), *inOtherNamespace)

	tests := []struct {
		name      string
		namespace string
		match     client.ListOption
		want      []string
	}{
		{"namespace", testNamespace, &client.ListOptions{}, []string{"nginx-7d9f-a", "nginx-7d9f-b", "standalone"}},
		{"deployment", testNamespace, &client.MatchingFields{podPrefixName: "nginx"}, []string{"nginx-7d9f-a", "nginx-7d9f-b"}},
		{"replicaset", "other", &client.MatchingFields{podPrefixName: "nginx-7d9f-"}, []string{"nginx-7d9f-c"}},
		{"no pods", testNamespace, &client.MatchingFields{podPrefixName: "missing"}, []string{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			names := func(pods []*corev1.Pod) []string {
				n := make([]string, 0, len(pods))
				for _, pod := range pods {
					n = append(n, pod.Name)
				}
				return n
			}

			opts := []client.ListOption{client.InNamespace(test.namespace), test.match}
			pods, err := podsFromCache(c)(context.Background(), opts...)
			require.NoError(t, err)
			require.ElementsMatch(t, test.want, names(pods))

			// Same pods as the regular client.
			listed, err := podsFromClient(c)(context.Background(), opts...)
			require.NoError(t, err)
			require.ElementsMatch(t, names(listed), names(pods))

			// The pods are the cached ones, not copies.
			again, err := podsFromCache(c)(context.Background(), opts...)
			require.NoError(t, err)
			cached := make(map[*corev1.Pod]bool, len(again))
			for _, pod := range again {
				cached[pod] = true
			}
			for _, pod := range pods {
				require.True(t, cached[pod], "pod %s has been copied", pod.Name)
			}
		})
	}

	// Options that the lister would otherwise ignore.
	for name, opts := range map[string][]client.ListOption{
		"no namespace":   {&client.MatchingFields{podPrefixName: "nginx"}},
		"labels":         {client.InNamespace(testNamespace), client.MatchingLabels{"app": "nginx"}},
		"several fields": {client.InNamespace(testNamespace), client.MatchingFields{podPrefixName: "nginx", nodeNameIndex: "node-1"}},
		"unknown index":  {client.InNamespace(testNamespace), client.MatchingFields{"spec.unknown": "nginx"}},
	} {
		_, err := podsFromCache(c)(context.Background(), opts...)
		require.Error(t, err, name)
	}
}

func TestObjectMetaCollectorWithPodCache(t *testing.T) {
	c := newPodCache(t, *newDeploymentPod("nginx-7d9f-a", "node-1"), *newDeploymentPod("nginx-7d9f-b", "node-1"),
		*newDeploymentPod("nginx-7d9f-c", "node-2"), *newDeploymentPod("nginx-7d9f-d", "node-3"), *newDeploymentPod("nginx-7d9f-e", ""))
	q := &recordingQueue{}
	// The client knows no pods: they can only come from the cache.
	col := NewObjectMetaCollector(newFakeClient(newNamespace()), q, events.NewCache(), NewPartialObjectMetadata(resource.Namespace, nil),
		"namespace-collector", WithPodCache(c))
	col.subscribers.AddSubscriberPerNode("node-1", "sub-1")
	col.subscribers.AddSubscriberPerNode("node-1", "sub-1b")
	col.subscribers.AddSubscriberPerNode("node-2", "sub-2")
	// No pods on these nodes.
	col.subscribers.AddSubscriberPerNode("node-4", "sub-4")
	col.subscribers.AddSubscriberPerNode("", "sub-no-node")

	_, err := col.Reconcile(context.Background(), reconcileRequest("", testNamespace))
	require.NoError(t, err)
	require.Equal(t, []wantEvent{{events.Create, []string{"sub-1", "sub-1b", "sub-2"}}}, summarize(q.take()))
}
