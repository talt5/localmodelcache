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
	"strings"

	"github.com/talt5/localmodelcache/pkg/constants"
)

// ParseAnnotationBool reads a true or false annotation, in any case. A missing or empty one is
// false; valid is false for any other value.
func ParseAnnotationBool(annotations map[string]string, key string) (value, valid bool) {
	switch strings.ToLower(strings.TrimSpace(annotations[key])) {
	case "true":
		return true, true
	case "false", "":
		return false, true
	default:
		return false, false
	}
}

// OptedIn reports whether the annotations of a Pod or its template opt into the kernel cache.
func OptedIn(annotations map[string]string) bool {
	optedIn, _ := ParseAnnotationBool(annotations, constants.KernelCacheSupportedAnnotationKey)
	return optedIn
}

// CaptureWanted reports whether an opted-in Pod may capture. Its annotation overrides the default,
// and valid is false when that is neither true nor false.
func CaptureWanted(annotations map[string]string, byDefault bool) (wanted, valid bool) {
	if strings.TrimSpace(annotations[constants.KernelCacheSidecarInjectionAnnotationKey]) == "" {
		return byDefault, true
	}
	return ParseAnnotationBool(annotations, constants.KernelCacheSidecarInjectionAnnotationKey)
}
