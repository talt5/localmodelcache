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

package testing

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Only the running controller removes its finalizers. An object of a kind that the uninstall steps leave
// out keeps its namespace and its CRD in deletion once the controller is gone.
func TestUninstallStepsDeleteTheObjectsOfAllKinds(t *testing.T) {
	// These have no finalizer of the controller, and go with their CRDs.
	left := map[string]bool{"clusterstoragecontainers": true, "localmodelnodes": true, "kernelcachenodes": true}
	guide, err := os.ReadFile("../../docs/operations.md")
	require.NoError(t, err)
	_, steps, found := strings.Cut(string(guide), "\n## Uninstall\n")
	require.True(t, found)
	steps, _, _ = strings.Cut(steps, "\n## ")
	deleted := map[string]bool{}
	for _, command := range regexp.MustCompile(`kubectl delete (\S+) --all`).FindAllStringSubmatch(steps, -1) {
		for kind := range strings.SplitSeq(command[1], ",") {
			deleted[kind] = true
		}
	}

	crds, err := filepath.Glob("../../config/crd/full/*/local.cache.ai_*.yaml")
	require.NoError(t, err)
	require.NotEmpty(t, crds)
	for _, crd := range crds {
		kind := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(crd), "local.cache.ai_"), ".yaml")
		require.NotEqual(t, left[kind], deleted[kind], kind)
	}
}
