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
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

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

// ModelFolder returns the storage key of the model folder that a node path is, or is inside of,
// below the node path of a node group. The volumes of the claims that the controller creates are
// model folders, and so are those that users create of a model folder or a directory inside it.
func ModelFolder(nodePath, root string) (string, bool) {
	rest, ok := strings.CutPrefix(path.Clean(nodePath), path.Join(root, "models")+"/")
	if !ok {
		return "", false
	}
	key, _, _ := strings.Cut(rest, "/")
	return key, key != ""
}
