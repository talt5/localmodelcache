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
	"regexp"
	"strings"
	"testing"
)

// Each release updates the compatibility list in README.md.
func TestCompatibilityList(t *testing.T) {
	deps, err := os.ReadFile("../../deps.env")
	if err != nil {
		t.Fatal(err)
	}
	version := func(name string) string {
		match := regexp.MustCompile(`(?m)^` + name + `=(\S+)$`).FindSubmatch(deps)
		if match == nil {
			t.Fatalf("deps.env does not set %s", name)
		}
		return string(match[1])
	}
	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, list, found := strings.Cut(string(readme), "\n## Compatibility\n")
	if !found {
		t.Fatal("README.md has no Compatibility section")
	}
	list, _, _ = strings.Cut(list, "\n## ")

	if want := "For " + version("LOCALMODELCACHE_VERSION") + "."; !strings.Contains(list, want) {
		t.Errorf("the compatibility list in README.md does not say %q: update it for this release", want)
	}
	for _, dependency := range []string{"Kubernetes", "OpenShift", "vLLM", "SGLang", "cert-manager", "Helm"} {
		if !strings.Contains(list, "\n| "+dependency+" | ") {
			t.Errorf("the compatibility list in README.md has no row for %s", dependency)
		}
	}
	if want := version("CERT_MANAGER_VERSION"); !strings.Contains(list, want) {
		t.Errorf("the compatibility list in README.md does not name cert-manager %s", want)
	}
}
