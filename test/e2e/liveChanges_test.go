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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/rand"

	"github.com/falcosecurity/k8s-metacollector/pkg/events"
	"github.com/falcosecurity/k8s-metacollector/pkg/resource"
	"github.com/falcosecurity/k8s-metacollector/test/e2e"
)

// livePod is a pod pinned to the subscribed node, so it does not depend on the scheduler.
const livePod = `
apiVersion: v1
kind: Pod
metadata:
  name: live
  labels:
    app: live
spec:
  nodeName: %s
  containers:
    - name: nginx
      image: nginx:1.14.2
`

// gatedOwner is an owner whose pod is created behind a scheduling gate, so the test decides when the pod lands on the
// node, and never becomes ready, so the owner status does not change once the pod is scheduled. The arguments are the
// apiVersion, the kind, the spec fields before the template, and the node name. Scheduling gates need Kubernetes 1.27
// or newer: on older clusters the gate is dropped and the pod lands on the node right away.
const gatedOwner = `
apiVersion: %s
kind: %s
metadata:
  name: owner
spec:
%s
  template:
    metadata:
      labels:
        app: owner
    spec:
      schedulingGates:
        - name: e2e/gated
      terminationGracePeriodSeconds: 0
      nodeSelector:
        kubernetes.io/hostname: %s
      tolerations:
        - operator: Exists
      containers:
        - name: nginx
          image: nginx:1.14.2
          readinessProbe:
            exec:
              command: ["false"]
            periodSeconds: 1
`

const (
	appsOwnerSelector = "  selector:\n    matchLabels:\n      app: owner"
	singleReplica     = "  replicas: 1\n"
)

const liveService = `
apiVersion: v1
kind: Service
metadata:
  name: live
spec:
  selector:
    app: live
  ports:
    - port: 80
`

func testLiveChanges(t *testing.T) {
	t.Run("pod and its namespace", testLivePod)
	t.Run("namespace deleted", testLiveNamespaceDeleted)

	for _, test := range []struct {
		name, kind, apiVersion, spec string
	}{
		{"replicaset", resource.ReplicaSet, "apps/v1", singleReplica + appsOwnerSelector},
		{"deployment", resource.Deployment, "apps/v1", singleReplica + appsOwnerSelector},
		{"daemonset", resource.Daemonset, "apps/v1", appsOwnerSelector},
		{"replicationcontroller", resource.ReplicationController, "v1", singleReplica + "  selector:\n    app: owner"},
	} {
		t.Run(test.name+" followed through its pods on the node", func(t *testing.T) {
			testLiveOwner(t, test.kind, test.apiVersion, test.spec)
		})
	}

	t.Run("service selecting pods on the node", testLiveService)
	t.Run("service no longer selecting pods on the node", testLiveServiceSelector)
}

// setupLive subscribes a client, and creates a namespace for the test, to not interfere with the resources checked by
// the other tests.
func setupLive(t *testing.T) (*e2e.Client, *k8s.KubectlOptions) {
	t.Helper()
	client := subscribe(t, nodeName)

	ns := "e2e-live-" + rand.String(5)
	opts := k8s.NewKubectlOptions("", "", ns)
	opts.Logger = logger.New(e2e.NewLogger(t.Output()))
	require.NoError(t, k8s.CreateNamespaceContextE(t, withTimeout(t, time.Minute), opts, ns))
	// Wait for the namespace to be gone: the other tests list the pods on the node, terminating ones included.
	t.Cleanup(func() {
		assert.NoError(t, k8s.RunKubectlContextE(t, cleanupContext(t), opts, "delete", "namespace", ns,
			"--ignore-not-found", "--wait=true", "--timeout=2m"))
	})
	return client, opts
}

// expectEventSince waits until an event with the given reason, and metadata containing the given string, is
// received for the resource, among the events received after the first since ones.
func expectEventSince(ctx context.Context, t *testing.T, client *e2e.Client, uid string, since int, reason, metaContains string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	eventually(ctx, t, func(c *assert.CollectT) {
		reasons := []string{}
		for _, evt := range client.History(uid)[since:] {
			if evt.GetReason() == reason && strings.Contains(evt.GetMeta(), metaContains) {
				return
			}
			reasons = append(reasons, evt.GetReason())
		}
		assert.Fail(c, "event not received", "no %s event with %q in the metadata for %s, received %v", reason, metaContains, uid, reasons)
	})
}

// expectEvent checks the whole history: e.g. a pod gets updates while it starts, after its create event.
func expectEvent(ctx context.Context, t *testing.T, client *e2e.Client, uid, reason, metaContains string) {
	t.Helper()
	expectEventSince(ctx, t, client, uid, 0, reason, metaContains)
}

// kubectl runs the command, and returns its output.
func kubectl(ctx context.Context, t *testing.T, opts *k8s.KubectlOptions, args ...string) string {
	t.Helper()
	out, err := k8s.RunKubectlAndGetOutputContextE(t, ctx, opts, args...)
	require.NoError(t, err)
	return out
}

// createLivePod creates a pod on the node, waits for it to be available, and returns its UID.
func createLivePod(ctx context.Context, t *testing.T, opts *k8s.KubectlOptions) string {
	t.Helper()
	require.NoError(t, k8s.KubectlApplyFromStringContextE(t, ctx, opts, fmt.Sprintf(livePod, nodeName)))
	require.NoError(t, k8s.WaitUntilPodAvailableContextE(t, ctx, opts, "live", 30, 2*time.Second))
	pod, err := k8s.GetPodContextE(t, ctx, opts, "live")
	require.NoError(t, err)
	return string(pod.UID)
}

// namespaceUID returns the UID of the namespace of the test.
func namespaceUID(ctx context.Context, t *testing.T, opts *k8s.KubectlOptions) string {
	t.Helper()
	ns, err := k8s.GetNamespaceContextE(t, ctx, opts, opts.Namespace)
	require.NoError(t, err)
	return string(ns.UID)
}

// createLiveService creates a service selecting the live pod, and returns its UID.
func createLiveService(ctx context.Context, t *testing.T, opts *k8s.KubectlOptions) string {
	t.Helper()
	require.NoError(t, k8s.KubectlApplyFromStringContextE(t, ctx, opts, liveService))
	svc, err := k8s.GetServiceContextE(t, ctx, opts, "live")
	require.NoError(t, err)
	return string(svc.UID)
}

func testLivePod(t *testing.T) {
	client, opts := setupLive(t)
	ctx := withTimeout(t, 2*time.Minute)
	podUID := createLivePod(ctx, t, opts)
	nsUID := namespaceUID(ctx, t, opts)

	expectEvent(ctx, t, client, podUID, events.Create, "")
	expectEvent(ctx, t, client, nsUID, events.Create, "")

	kubectl(ctx, t, opts, "label", "pod", "live", "version=v2")
	expectEvent(ctx, t, client, podUID, events.Update, `"version":"v2"`)

	since := len(client.History(nsUID))
	kubectl(ctx, t, opts, "label", "namespace", opts.Namespace, "version=v2")
	expectEventSince(ctx, t, client, nsUID, since, events.Update, `"version":"v2"`)

	kubectl(ctx, t, opts, "delete", "pod", "live", "--wait=true")
	expectEvent(ctx, t, client, podUID, events.Delete, "")
	// The namespace still exists, but no longer has pods on the node.
	expectEvent(ctx, t, client, nsUID, events.Delete, "")
}

// A namespace is removed only once its pods are gone, so its delete event comes from its last pod leaving the node.
func testLiveNamespaceDeleted(t *testing.T) {
	client, opts := setupLive(t)
	ctx := withTimeout(t, 2*time.Minute)
	podUID := createLivePod(ctx, t, opts)
	nsUID := namespaceUID(ctx, t, opts)
	expectEvent(ctx, t, client, nsUID, events.Create, "")

	kubectl(ctx, t, opts, "delete", "namespace", opts.Namespace, "--wait=true")
	expectEvent(ctx, t, client, podUID, events.Delete, "")
	expectEvent(ctx, t, client, nsUID, events.Delete, "")
}

func testLiveOwner(t *testing.T, kind, apiVersion, spec string) {
	t.Helper()
	client, opts := setupLive(t)
	ctx := withTimeout(t, 3*time.Minute)
	require.NoError(t, k8s.KubectlApplyFromStringContextE(t, ctx, opts, fmt.Sprintf(gatedOwner, apiVersion, kind, spec, nodeName)))
	// Remove the pods before their owners: the other tests list the pods on the node and fetch their owners.
	t.Cleanup(func() {
		assert.NoError(t, k8s.RunKubectlContextE(t, cleanupContext(t), opts, "delete",
			"deployments,replicasets,daemonsets,replicationcontrollers,pods", "--all", "--cascade=foreground", "--wait=true"))
	})
	uid := kubectl(ctx, t, opts, "get", kind, "owner", "-o", "jsonpath={.metadata.uid}")

	// gatedPod returns the pod of the owner waiting behind the scheduling gate.
	gatedPod := func() string {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		var name string
		eventually(ctx, t, func(c *assert.CollectT) {
			var err error
			name, err = k8s.RunKubectlAndGetOutputContextE(t, ctx, opts, "get", "pods", "-l", "app=owner",
				"-o", "jsonpath={.items[?(@.spec.schedulingGates)].metadata.name}")
			assert.NoError(c, err)
			assert.NotEmpty(c, name, "no pod behind the scheduling gate")
		})
		return name
	}
	ungate := func(pod string) {
		kubectl(ctx, t, opts, "patch", "pod", pod, "--type=json", "-p", `[{"op":"remove","path":"/spec/schedulingGates"}]`)
	}

	pod := gatedPod()
	require.Empty(t, client.History(uid), "the %s has no pods on the node yet", kind)

	t.Log("scheduling its pod on the node")
	// Only the pod reaching the node can trigger the owner: its status stays the same, the pod is never ready.
	ungate(pod)
	expectEvent(ctx, t, client, uid, events.Create, "")

	t.Log("changing its metadata")
	since := len(client.History(uid))
	kubectl(ctx, t, opts, "label", kind, "owner", "version=v2")
	expectEventSince(ctx, t, client, uid, since, events.Update, `"version":"v2"`)

	t.Log("removing its last pod from the node")
	// The replacement pod stays behind the gate, off the node.
	since = len(client.History(uid))
	kubectl(ctx, t, opts, "delete", "pod", pod, "--wait=true")
	expectEventSince(ctx, t, client, uid, since, events.Delete, "")

	t.Log("scheduling a pod on the node again")
	since = len(client.History(uid))
	ungate(gatedPod())
	expectEventSince(ctx, t, client, uid, since, events.Create, "")

	t.Log("deleting it while its pod stays on the node")
	since = len(client.History(uid))
	kubectl(ctx, t, opts, "delete", kind, "owner", "--cascade=orphan", "--wait=true")
	expectEventSince(ctx, t, client, uid, since, events.Delete, "")

	// Each step sends exactly one event: no duplicates from the owner being triggered by its pods as well.
	consistently(3*time.Second, func() {
		history := client.History(uid)
		reasons := make([]string, 0, len(history))
		for _, evt := range history {
			reasons = append(reasons, evt.GetReason())
		}
		require.Equal(t, []string{events.Create, events.Update, events.Delete, events.Create, events.Delete}, reasons)
	})
}

func testLiveService(t *testing.T) {
	client, opts := setupLive(t)
	ctx := withTimeout(t, 2*time.Minute)
	createLivePod(ctx, t, opts)
	svcUID := createLiveService(ctx, t, opts)
	expectEvent(ctx, t, client, svcUID, events.Create, "")

	since := len(client.History(svcUID))
	kubectl(ctx, t, opts, "label", "service", "live", "version=v2")
	expectEventSince(ctx, t, client, svcUID, since, events.Update, `"version":"v2"`)

	since = len(client.History(svcUID))
	kubectl(ctx, t, opts, "delete", "service", "live", "--wait=true")
	expectEventSince(ctx, t, client, svcUID, since, events.Delete, "")
}

func testLiveServiceSelector(t *testing.T) {
	client, opts := setupLive(t)
	ctx := withTimeout(t, 2*time.Minute)
	createLivePod(ctx, t, opts)
	svcUID := createLiveService(ctx, t, opts)
	expectEvent(ctx, t, client, svcUID, events.Create, "")

	kubectl(ctx, t, opts, "patch", "service", "live", "-p", `{"spec":{"selector":{"app":"none"}}}`)
	expectEvent(ctx, t, client, svcUID, events.Delete, "")
}
