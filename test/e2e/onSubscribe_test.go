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

package e2e_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/falcosecurity/k8s-metacollector/pkg/events"
	"github.com/falcosecurity/k8s-metacollector/pkg/resource"
	"github.com/falcosecurity/k8s-metacollector/test/e2e"
)

// expectedObject is a resource for which the subscriber is expected to receive an event.
type expectedObject struct {
	meta *metav1.ObjectMeta
	// podStatus is set only for pods, the only resource whose status is sent to subscribers.
	podStatus *corev1.PodStatus
}

// lister returns the resources related to the given node.
type lister func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error)

// toExpected converts a list of resources to the objects expected by the subscriber.
func toExpected[T any](items []T, err error, meta func(*T) *metav1.ObjectMeta) ([]expectedObject, error) {
	if err != nil {
		return nil, err
	}
	objs := make([]expectedObject, 0, len(items))
	for i := range items {
		objs = append(objs, expectedObject{meta: meta(&items[i])})
	}
	return objs, nil
}

var (
	listPods lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		pods, err := deployer.ListPods(ctx, t, t.Output(), node)
		if err != nil {
			return nil, err
		}
		objs := make([]expectedObject, 0, len(pods))
		for i := range pods {
			objs = append(objs, expectedObject{meta: &pods[i].ObjectMeta, podStatus: &pods[i].Status})
		}
		return objs, nil
	}
	listDeployments lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		items, err := deployer.ListDeployments(ctx, t, t.Output(), node)
		return toExpected(items, err, func(o *appsv1.Deployment) *metav1.ObjectMeta { return &o.ObjectMeta })
	}
	listReplicaSets lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		items, err := deployer.ListReplicaSets(ctx, t, t.Output(), node)
		return toExpected(items, err, func(o *appsv1.ReplicaSet) *metav1.ObjectMeta { return &o.ObjectMeta })
	}
	listReplicationControllers lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		items, err := deployer.ListReplicationControllers(ctx, t, t.Output(), node)
		return toExpected(items, err, func(o *corev1.ReplicationController) *metav1.ObjectMeta { return &o.ObjectMeta })
	}
	listDaemonSets lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		items, err := deployer.ListDaemonsets(ctx, t, t.Output(), node)
		return toExpected(items, err, func(o *appsv1.DaemonSet) *metav1.ObjectMeta { return &o.ObjectMeta })
	}
	listServices lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		items, err := deployer.ListServices(ctx, t, t.Output(), node)
		return toExpected(items, err, func(o *corev1.Service) *metav1.ObjectMeta { return &o.ObjectMeta })
	}
	listNamespaces lister = func(ctx context.Context, t *testing.T, node string) ([]expectedObject, error) {
		t.Helper()
		items, err := deployer.ListNamespaces(ctx, t, t.Output(), node)
		return toExpected(items, err, func(o *corev1.Namespace) *metav1.ObjectMeta { return &o.ObjectMeta })
	}
)

// subscribe creates a client for the given node and starts watching, until the end of the test.
func subscribe(t *testing.T, node string) *e2e.Client {
	t.Helper()
	client, err := e2e.NewClient(node, "45000")
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.Watch(t.Context()))

	return &client
}

func testOnSubscribe(t *testing.T) {
	for _, test := range []struct {
		name string
		kind string
		list lister
	}{
		{"pods", resource.Pod, listPods},
		{"deployments", resource.Deployment, listDeployments},
		{"replicasets", resource.ReplicaSet, listReplicaSets},
		{"replication controllers", resource.ReplicationController, listReplicationControllers},
		{"daemonsets", resource.Daemonset, listDaemonSets},
		{"services", resource.Service, listServices},
		{"namespaces", resource.Namespace, listNamespaces},
	} {
		t.Run("create event for each of the "+test.name+" related to the node", func(t *testing.T) {
			checkCreateEvents(t, test.kind, test.list)
		})
	}

	t.Run("no events for a non existing node", func(t *testing.T) {
		client := subscribe(t, "no-node-exists")
		consistently(5*time.Second, func() {
			require.Zero(t, client.NumMessages())
		})
	})
}

// checkCreateEvents checks that a new client gets exactly one create event for each listed resource, and no events for
// other resources of the same kind.
func checkCreateEvents(t *testing.T, kind string, list lister) {
	t.Helper()
	client := subscribe(t, nodeName)
	ctx := withTimeout(t, 2*time.Minute)

	objs, err := list(ctx, t, nodeName)
	require.NoError(t, err)
	require.NotEmpty(t, objs, "no %s found for node %q", kind, nodeName)

	expected := make(map[string]struct{}, len(objs))
	for _, obj := range objs {
		expected[string(obj.meta.UID)] = struct{}{}

		wantMeta, err := e2e.MetaToString(obj.meta.DeepCopy())
		require.NoError(t, err)
		var wantStatus string
		if obj.podStatus != nil {
			wantStatus, err = e2e.PodStatusToString(obj.podStatus)
			require.NoError(t, err)
		}

		eventually(ctx, t, func(c *assert.CollectT) {
			evt, ok := client.Get(string(obj.meta.UID))
			require.True(c, ok, "no event received for %s %s/%s", kind, obj.meta.Namespace, obj.meta.Name)
			assert.Equal(c, events.Create, evt.GetReason())
			assert.Equal(c, kind, evt.GetKind())
			assert.Equal(c, wantMeta, evt.GetMeta())
			if obj.podStatus != nil {
				assert.Equal(c, wantStatus, evt.GetStatus())
			}
		})
	}

	consistently(6*time.Second, func() {
		// The initial sync sends each resource once, even if both its own collector and its pods trigger it.
		for _, obj := range objs {
			creates := 0
			for _, evt := range client.History(string(obj.meta.UID)) {
				if evt.GetReason() == events.Create {
					creates++
				}
			}
			require.Equal(t, 1, creates, "create events for %s %s/%s", kind, obj.meta.Namespace, obj.meta.Name)
		}

		// No events for resources unrelated to the node.
		for _, evt := range client.EventsForKind(kind) {
			require.Contains(t, expected, evt.GetUid(), "%s event for %s not related to node %q: %s",
				evt.GetReason(), kind, nodeName, evt.GetMeta())
		}
	})
}
