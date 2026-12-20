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
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// envFromWarning names the variables that the webhook set in a runtime container that also takes
// variables from envFrom. The webhook cannot read what envFrom sets, and env wins over it, so
// the runtime gets the webhook's values. That includes the cache variables when envFrom also
// turns SGLang's FA3 kernels off, which keeps the webhook away from SGLang's cache when env does.
// admitted is the container as it was admitted, and container as the webhook changed it.
func envFromWarning(admitted, container *corev1.Container) string {
	if len(container.EnvFrom) == 0 {
		return ""
	}
	had := make(map[string]bool, len(admitted.Env))
	for _, env := range admitted.Env {
		had[env.Name] = true
	}
	var set []string
	sglang := ""
	for _, env := range container.Env {
		if had[env.Name] {
			continue
		}
		set = append(set, env.Name)
		if env.Name == "SGLANG_CACHE_DIR" {
			sglang = ", and SGLANG_USE_SGL_FA3_KERNEL,"
		}
	}
	if len(set) == 0 {
		return ""
	}
	return fmt.Sprintf("kernel cache: container %q takes variables from envFrom, which the webhook cannot read; its %s under env win over the same variables there: set them%s under env to choose their values",
		container.Name, strings.Join(set, ", "), sglang)
}
