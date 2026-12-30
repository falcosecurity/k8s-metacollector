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
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// podLister lists the pods matching the options. The pods are shared: do not modify them.
type podLister func(ctx context.Context, opts ...client.ListOption) ([]*corev1.Pod, error)

// podsFromClient lists the pods using the client, which copies each pod.
func podsFromClient(cl client.Reader) podLister {
	return func(ctx context.Context, opts ...client.ListOption) ([]*corev1.Pod, error) {
		list := corev1.PodList{}
		if err := cl.List(ctx, &list, opts...); err != nil {
			return nil, err
		}
		pods := make([]*corev1.Pod, len(list.Items))
		for i := range list.Items {
			pods[i] = &list.Items[i]
		}
		return pods, nil
	}
}

// podsFromCache lists the pods using the indexes of the informer, without copying the pods. It supports what the
// collectors need: the pods of a namespace, optionally matching an indexed field.
func podsFromCache(c cache.Cache) podLister {
	return func(ctx context.Context, opts ...client.ListOption) ([]*corev1.Pod, error) {
		listOpts := client.ListOptions{}
		listOpts.ApplyOptions(opts)

		index, value := toolscache.NamespaceIndex, listOpts.Namespace
		if listOpts.FieldSelector != nil {
			reqs := listOpts.FieldSelector.Requirements()
			if len(reqs) != 1 {
				return nil, fmt.Errorf("expected one field to match, got %q", listOpts.FieldSelector)
			}
			// Same names as the indexes created by the controller-runtime for IndexField.
			index, value = "field:"+reqs[0].Field, listOpts.Namespace+"/"+reqs[0].Value
		}
		if listOpts.Namespace == "" || listOpts.LabelSelector != nil {
			return nil, errors.New("pods can only be listed by namespace and field")
		}

		// It waits for the informer to be synced.
		informer, err := c.GetInformer(ctx, &corev1.Pod{})
		if err != nil {
			return nil, err
		}
		indexed, ok := informer.(toolscache.SharedIndexInformer)
		if !ok {
			return nil, fmt.Errorf("unexpected type for the pod informer: %T", informer)
		}
		objs, err := indexed.GetIndexer().ByIndex(index, value)
		if err != nil {
			return nil, err
		}

		pods := make([]*corev1.Pod, 0, len(objs))
		for _, obj := range objs {
			pod, ok := obj.(*corev1.Pod)
			if !ok {
				return nil, fmt.Errorf("unexpected type in the pod informer: %T", obj)
			}
			pods = append(pods, pod)
		}
		return pods, nil
	}
}
