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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

func affinityOf(group string) *corev1.VolumeNodeAffinity {
	return &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "group", Operator: corev1.NodeSelectorOpIn, Values: []string{group}}},
	}}}}
}

func nodeGroupAt(name, root string) v1alpha1.LocalModelNodeGroup {
	return v1alpha1.LocalModelNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalModelNodeGroupSpec{PersistentVolumeSpec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: root}},
			NodeAffinity:           affinityOf(name),
		}},
	}
}

func TestNodePath(t *testing.T) {
	require.Equal(t, "/mnt/models", NodePath(corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/models/"}}))
	require.Equal(t, "/var/mnt/models", NodePath(corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/mnt//models"}}))
	require.Empty(t, NodePath(corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Path: "/models"}}))
}

func TestModelFolder(t *testing.T) {
	tests := map[string]struct {
		nodePath string
		wantKey  string
	}{
		"the folder of a model":      {nodePath: "/mnt/models/models/1a2b", wantKey: "1a2b"},
		"a folder inside it":         {nodePath: "/mnt/models/models/1a2b/snapshots/main", wantKey: "1a2b"},
		"an unclean path":            {nodePath: "/mnt/models//models/1a2b/", wantKey: "1a2b"},
		"the root, as for downloads": {nodePath: "/mnt/models"},
		"the models folder":          {nodePath: "/mnt/models/models"},
		"a staging folder":           {nodePath: "/mnt/models/.partial/1a2b"},
		"another root":               {nodePath: "/data/models/1a2b"},
		"a sibling of the root":      {nodePath: "/mnt/models-old/models/1a2b"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			key, ok := ModelFolder(tc.nodePath, "/mnt/models")
			require.Equal(t, tc.wantKey, key)
			require.Equal(t, tc.wantKey != "", ok)
		})
	}
}
