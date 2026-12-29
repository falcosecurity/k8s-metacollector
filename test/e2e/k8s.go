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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/gruntwork-io/terratest/modules/k8s"
	"github.com/gruntwork-io/terratest/modules/logger"
	"github.com/gruntwork-io/terratest/modules/testing"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/falcosecurity/k8s-metacollector/pkg/events"
	"github.com/falcosecurity/k8s-metacollector/pkg/resource"
)

// Deployer knows how to deploy resources.
type Deployer struct {
	resourcesPath string
	namespaces    map[string]struct{}
}

// NewDeployer returns a new deployer.
func NewDeployer(resourcePath string) Deployer {
	return Deployer{
		resourcesPath: resourcePath,
		namespaces:    make(map[string]struct{}),
	}
}

// DeployAll deploys all resources and waits until exactly the expected number of pods exists and all of them are available.
// The expected number must match the pods created by the resources: the wait returns as soon as the count matches.
func (dpl *Deployer) DeployAll(ctx context.Context, t testing.TestingT, writer io.Writer, namespace string, expectedPods int) error {
	log := logger.New(NewLogger(writer))
	// We use it to clean up at the end.
	dpl.namespaces[namespace] = struct{}{}

	if err := k8s.CreateNamespaceContextE(t, ctx, &k8s.KubectlOptions{Logger: log}, namespace); err != nil {
		return err
	}

	// Deploy k8s resources in the cluster.
	kubectlOptions := k8s.NewKubectlOptions("", "", namespace)
	kubectlOptions.Logger = log
	if err := k8s.KubectlApplyContextE(t, ctx, kubectlOptions, strings.TrimSuffix(dpl.resourcesPath, "/")+"/*"); err != nil {
		return err
	}

	if err := k8s.WaitUntilNumPodsCreatedContextE(t, ctx, kubectlOptions, metav1.ListOptions{}, expectedPods, 10, time.Second*5); err != nil {
		return err
	}

	// Wait for the pods to be available, so their status (e.g. the pod IP) no longer changes.
	pods, err := k8s.ListPodsContextE(t, ctx, kubectlOptions, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range pods {
		if err := k8s.WaitUntilPodAvailableContextE(t, ctx, kubectlOptions, pods[i].Name, 30, time.Second*2); err != nil {
			return err
		}
	}

	return nil
}

// CleanUp removes all resources previously deployed.
func (dpl *Deployer) CleanUp(ctx context.Context, t testing.TestingT, writer io.Writer) error {
	for ns := range dpl.namespaces {
		if err := k8s.DeleteNamespaceContextE(t, ctx, &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}, ns); err != nil {
			return err
		}
	}

	for ns := range dpl.namespaces {
		var err error

		for !k8serrors.IsNotFound(err) {
			if ctx.Err() != nil {
				return fmt.Errorf("namespace %s not deleted: %w", ns, ctx.Err())
			}
			time.Sleep(5 * time.Second)
			_, err = k8s.GetNamespaceContextE(t, ctx, &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}, ns)
		}

		err = nil
	}

	return nil
}

// ListPods returns all the pods running on the given node.
func (dpl *Deployer) ListPods(ctx context.Context, t testing.TestingT, writer io.Writer, node string) ([]corev1.Pod, error) {
	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	pods, err := k8s.ListPodsContextE(t, ctx, opt, metav1.ListOptions{
		FieldSelector: NodeFieldSelector + node,
	})
	if err != nil {
		return nil, err
	}

	return pods, nil
}

// NodeExists returns true if a node with the given name exists in the cluster.
func (dpl *Deployer) NodeExists(ctx context.Context, t testing.TestingT, writer io.Writer, node string) (bool, error) {
	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	nodes, err := k8s.GetNodesByFilterContextE(t, ctx, opt, metav1.ListOptions{FieldSelector: "metadata.name=" + node})
	if err != nil {
		return false, err
	}

	return len(nodes) == 1, nil
}

// ListNamespaces returns all the namespaces related to the given node.
func (dpl *Deployer) ListNamespaces(ctx context.Context, t testing.TestingT, writer io.Writer, node string) ([]corev1.Namespace, error) {
	var namespaces []corev1.Namespace
	processed := map[string]struct{}{}

	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	pods, err := dpl.ListPods(ctx, t, writer, node)
	if err != nil {
		return nil, err
	}

	for i := range pods {
		if _, ok := processed[pods[i].Namespace]; !ok {
			ns, err := k8s.GetNamespaceContextE(t, ctx, opt, pods[i].Namespace)
			if err != nil {
				return nil, err
			}
			namespaces = append(namespaces, *ns)
			processed[ns.Name] = struct{}{}
		}
	}

	return namespaces, nil
}

// ListReplicaSets returns all the replicasets related to the given node.
func (dpl *Deployer) ListReplicaSets(ctx context.Context, t testing.TestingT, writer io.Writer, node string) ([]appsv1.ReplicaSet, error) {
	var replicasets []appsv1.ReplicaSet
	processed := map[string]struct{}{}

	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	pods, err := dpl.ListPods(ctx, t, writer, node)
	if err != nil {
		return nil, err
	}

	for i := range pods {
		// Get owner.
		owner := events.ManagingOwner(pods[i].OwnerReferences)
		if owner != nil && owner.Kind == resource.ReplicaSet {
			opt.Namespace = pods[i].Namespace
			// Get the replica set.
			rs, err := k8s.GetReplicaSetContextE(t, ctx, opt, owner.Name)
			if err != nil {
				return nil, err
			}

			key := fmt.Sprintf("%s/%s", rs.Name, rs.Namespace)
			if _, ok := processed[key]; !ok {
				replicasets = append(replicasets, *rs)
				processed[key] = struct{}{}
			}
		}
	}

	return replicasets, nil
}

// ListDeployments returns all the deployments related to the given node.
func (dpl *Deployer) ListDeployments(ctx context.Context, t testing.TestingT, writer io.Writer, node string) ([]appsv1.Deployment, error) {
	var deployments []appsv1.Deployment
	processed := map[string]struct{}{}

	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	replicasets, err := dpl.ListReplicaSets(ctx, t, writer, node)
	if err != nil {
		return nil, err
	}

	for i := range replicasets {
		// Get owner.
		owner := events.ManagingOwner(replicasets[i].OwnerReferences)
		if owner != nil && owner.Kind == resource.Deployment {
			opt.Namespace = replicasets[i].Namespace
			// Get the deployment.
			d, err := k8s.GetDeploymentContextE(t, ctx, opt, owner.Name)
			if err != nil {
				return nil, err
			}

			key := fmt.Sprintf("%s/%s", d.Name, d.Namespace)
			if _, ok := processed[key]; !ok {
				deployments = append(deployments, *d)
				processed[key] = struct{}{}
			}
		}
	}

	return deployments, err
}

// ListReplicationControllers returns all the replicationcontrollers related to the given node.
func (dpl *Deployer) ListReplicationControllers(ctx context.Context, t testing.TestingT, writer io.Writer,
	node string) ([]corev1.ReplicationController, error) {
	var replicationcontrollers []corev1.ReplicationController
	processed := map[string]struct{}{}

	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	pods, err := dpl.ListPods(ctx, t, writer, node)
	if err != nil {
		return nil, err
	}

	for i := range pods {
		// Get owner.
		owner := events.ManagingOwner(pods[i].OwnerReferences)
		if owner != nil && owner.Kind == resource.ReplicationController {
			opt.Namespace = pods[i].Namespace
			clientset, err := k8s.GetKubernetesClientFromOptionsContextE(t, ctx, opt)
			if err != nil {
				return nil, err
			}
			rc, err := clientset.CoreV1().ReplicationControllers(opt.Namespace).Get(ctx, owner.Name, metav1.GetOptions{})
			if err != nil {
				return nil, err
			}

			key := fmt.Sprintf("%s/%s", rc.Name, rc.Namespace)
			if _, ok := processed[key]; !ok {
				replicationcontrollers = append(replicationcontrollers, *rc)
				processed[key] = struct{}{}
			}
		}
	}

	return replicationcontrollers, nil
}

// ListDaemonsets returns all the daemonsets related to the given node.
func (dpl *Deployer) ListDaemonsets(ctx context.Context, t testing.TestingT, writer io.Writer, node string) ([]appsv1.DaemonSet, error) {
	var daemonsets []appsv1.DaemonSet
	processed := map[string]struct{}{}

	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	pods, err := dpl.ListPods(ctx, t, writer, node)
	if err != nil {
		return nil, err
	}

	for i := range pods {
		// Get owner.
		owner := events.ManagingOwner(pods[i].OwnerReferences)
		if owner != nil && owner.Kind == resource.Daemonset {
			opt.Namespace = pods[i].Namespace
			ds, err := k8s.GetDaemonSetContextE(t, ctx, opt, owner.Name)
			if err != nil {
				return nil, err
			}

			key := fmt.Sprintf("%s/%s", ds.Name, ds.Namespace)
			if _, ok := processed[key]; !ok {
				daemonsets = append(daemonsets, *ds)
				processed[key] = struct{}{}
			}
		}
	}

	return daemonsets, nil
}

// ListServices returns all the services related to the given node.
func (dpl *Deployer) ListServices(ctx context.Context, t testing.TestingT, writer io.Writer, node string) ([]corev1.Service, error) {
	var svcs []corev1.Service
	processed := map[string]struct{}{}

	opt := &k8s.KubectlOptions{Logger: logger.New(NewLogger(writer))}

	// List all existing pods services.
	services, err := k8s.ListServicesContextE(t, ctx, opt, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	if len(services) == 0 {
		return nil, nil
	}

	for i := range services {
		opt.Namespace = services[i].Namespace

		// Some system services do not have labels, meaning that are not serving regular pods.
		if len(services[i].Spec.Selector) == 0 {
			continue
		}

		pods, err := k8s.ListPodsContextE(t, ctx, opt, metav1.ListOptions{
			LabelSelector: makeLabelSelector(services[i].Spec.Selector),
			FieldSelector: NodeFieldSelector + node,
		})
		if err != nil {
			return nil, err
		}

		if len(pods) != 0 {
			key := fmt.Sprintf("%s/%s", services[i].Name, services[i].Namespace)
			if _, ok := processed[key]; !ok {
				svcs = append(svcs, services[i])
				processed[key] = struct{}{}
			}
		}
	}

	return svcs, nil
}

// makeLabelSelector is a helper to format a map of label key and value pairs into a single string for use as a selector.
func makeLabelSelector(labels map[string]string) string {
	out := make([]string, 0, len(labels))
	for key, value := range labels {
		out = append(out, fmt.Sprintf("%s=%s", key, value))
	}
	return strings.Join(out, ",")
}

// MetaToString returns the metadata to string. But before removes all the unnecessary fields.
func MetaToString(meta *metav1.ObjectMeta) (string, error) {
	// First thing remove all metadata fields that are not of interest.
	// Current fields that are not filtered out:
	// Name, GenerateName, Namespace, UID, CreationTimestamp, Labels, OwnerReferences.
	meta.Annotations = nil
	meta.ManagedFields = nil
	meta.Annotations = nil
	meta.Finalizers = nil
	meta.ResourceVersion = ""
	meta.DeletionTimestamp = nil
	meta.Generation = 0
	meta.CreationTimestamp = metav1.Time{}
	meta.OwnerReferences = nil
	meta.DeletionGracePeriodSeconds = nil

	metaUn, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&meta)
	if err != nil {
		return "", err
	}
	delete(metaUn, "creationTimestamp")
	data, err := json.Marshal(metaUn)
	if err != nil {
		return "", err
	}

	return string(data), nil
}

// PodStatusToString returns the pod status to string. It removes all the unnecessary fields.
func PodStatusToString(status *corev1.PodStatus) (string, error) {
	st := corev1.PodStatus{PodIP: status.PodIP}
	statusUn, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&st)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(statusUn)
	if err != nil {
		return "", err
	}

	return string(data), nil
}
