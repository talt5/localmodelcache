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

package kernelcache

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"

	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/runtimeoptions"
)

// offlineModelWarning warns about a model ID that vLLM serves from the Hugging Face cache without a
// commit. Offline, vLLM keys the compiled kernels of a model ID by the path of the snapshot that
// the cache names as current: a newer snapshot makes the Pods compile again, and the cache that
// they find no longer fits them.
func offlineModelWarning(container *corev1.Container) string {
	model, revision, known := cacheidentity.ServedModel(container)
	if !known || cacheidentity.IsLocalModel(model) || commitPattern.MatchString(revision) || strings.Contains(revision, "$") || servedBySGLang(container) {
		return ""
	}
	// Hugging Face reads TRANSFORMERS_OFFLINE only when HF_HUB_OFFLINE is empty.
	name := "HF_HUB_OFFLINE"
	value := literalEnv(container, name)
	if value == "" {
		name = "TRANSFORMERS_OFFLINE"
		value = literalEnv(container, name)
	}
	switch strings.ToUpper(value) {
	case "1", "ON", "YES", "TRUE":
		return fmt.Sprintf("kernel cache: with %s set, vLLM keys the kernels of %s by the path of its current snapshot in the Hugging Face cache, so a newer snapshot leaves the Pods without a fitting cache; pin the model with --revision <commit>", name, model)
	default:
		return ""
	}
}

// commitPattern matches the commits of Hugging Face repositories.
var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

// literalEnv returns the value of a variable that a container sets itself, the last one if it sets
// it twice, as the kubelet does.
func literalEnv(container *corev1.Container, name string) string {
	value := ""
	for _, variable := range container.Env {
		if variable.Name == name && variable.ValueFrom == nil {
			value = variable.Value
		}
	}
	return value
}

// servedBySGLang reports whether SGLang runs in a container, which keys no kernels by the model's path.
func servedBySGLang(container *corev1.Container) bool {
	tokens := runtimeoptions.Tokens(container)
	for _, token := range tokens[:min(3, len(tokens))] {
		if path.Base(token) == "sglang" || strings.HasPrefix(token, "sglang.") {
			return true
		}
	}
	return false
}
