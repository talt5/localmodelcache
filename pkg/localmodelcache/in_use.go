/*
Copyright 2026 The LocalModelCache Authors.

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

package localmodelcache

import (
	"context"
	"fmt"
	"path"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

// maxConcurrentPodLists bounds the Pod lists that one check makes at a time.
const maxConcurrentPodLists = 16

// NodePath is the node directory that a local or hostPath volume exposes, or "".
func NodePath(source corev1.PersistentVolumeSource) string {
	switch {
	case source.Local != nil:
		return path.Clean(source.Local.Path)
	case source.HostPath != nil:
		return path.Clean(source.HostPath.Path)
	}
	return ""
}

// ModelsInUse returns the storage keys among keys whose model a Pod uses on the nodes of the group:
// a Pod that has not finished mounts a claim bound to a PersistentVolume that exposes the model's
// folder, or a folder inside it, on those nodes. These are the claims the controller creates and
// volumes of a model folder that users create themselves. A volume of the whole node path is not
// seen.
//
// cached reads the volumes and live the Pods of their namespaces. A group without a node path
// cannot tell its models apart, so all of them count as used.
func ModelsInUse(ctx context.Context, cached, live client.Reader, group *v1alpha1.LocalModelNodeGroup, groups []v1alpha1.LocalModelNodeGroup, keys sets.Set[string]) (sets.Set[string], error) {
	root := NodePath(group.Spec.PersistentVolumeSpec.PersistentVolumeSource)
	if root == "" {
		return keys.Clone(), nil
	}
	volumes := &corev1.PersistentVolumeList{}
	if err := cached.List(ctx, volumes); err != nil {
		return nil, err
	}
	// The model of each claim, by namespace and name.
	claims := map[string]map[string]string{}
	for i := range volumes.Items {
		volume := &volumes.Items[i]
		ref := volume.Spec.ClaimRef
		if ref == nil {
			continue
		}
		key, ok := modelFolder(NodePath(volume.Spec.PersistentVolumeSource), root)
		if !ok || !keys.Has(key) || !onGroup(volume, group, groups, root) {
			continue
		}
		if claims[ref.Namespace] == nil {
			claims[ref.Namespace] = map[string]string{}
		}
		claims[ref.Namespace][ref.Name] = key
	}

	inUse := sets.New[string]()
	var lock sync.Mutex
	// A check must stay fast with claims in very many namespaces.
	tasks, ctx := errgroup.WithContext(ctx)
	tasks.SetLimit(maxConcurrentPodLists)
	for namespace, models := range claims {
		tasks.Go(func() error {
			pods := &corev1.PodList{}
			if err := live.List(ctx, pods, client.InNamespace(namespace)); err != nil {
				return fmt.Errorf("list Pods in namespace %s: %w", namespace, err)
			}
			for i := range pods.Items {
				for claim, key := range models {
					if PodMountsClaim(&pods.Items[i], claim) {
						lock.Lock()
						inUse.Insert(key)
						lock.Unlock()
					}
				}
			}
			return nil
		})
	}
	if err := tasks.Wait(); err != nil {
		return nil, err
	}
	return inUse, nil
}

// ModelsOnNodes returns the storage keys of the models that the LocalModelNodes list for the node
// group: those on its nodes, or being downloaded to them.
func ModelsOnNodes(ctx context.Context, reader client.Reader, nodeGroup string) (sets.Set[string], error) {
	nodes := &v1alpha1.LocalModelNodeList{}
	if err := reader.List(ctx, nodes); err != nil {
		return nil, err
	}
	keys := sets.New[string]()
	for i := range nodes.Items {
		for j := range nodes.Items[i].Spec.LocalModels {
			if model := &nodes.Items[i].Spec.LocalModels[j]; model.NodeGroup == nodeGroup {
				keys.Insert(model.StorageKey())
			}
		}
	}
	return keys, nil
}

// modelFolder returns the storage key of the model folder that a node path is, or is inside of,
// below the node path of a group.
func modelFolder(nodePath, root string) (string, bool) {
	rest, ok := strings.CutPrefix(nodePath, path.Join(root, "models")+"/")
	if !ok {
		return "", false
	}
	key, _, _ := strings.Cut(rest, "/")
	return key, key != ""
}

// onGroup reports whether a volume is on the nodes of the group: it has the group's node affinity,
// as the claims of the controller do, or the affinity of no other group with the same node path, so
// that it may be.
func onGroup(volume *corev1.PersistentVolume, group *v1alpha1.LocalModelNodeGroup, groups []v1alpha1.LocalModelNodeGroup, root string) bool {
	affinity := volume.Spec.NodeAffinity
	if equality.Semantic.DeepEqual(affinity, group.Spec.PersistentVolumeSpec.NodeAffinity) {
		return true
	}
	for i := range groups {
		other := &groups[i].Spec.PersistentVolumeSpec
		if groups[i].Name != group.Name && NodePath(other.PersistentVolumeSource) == root && equality.Semantic.DeepEqual(affinity, other.NodeAffinity) {
			return false
		}
	}
	return true
}
