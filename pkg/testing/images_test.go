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
	"k8s.io/apimachinery/pkg/util/sets"
)

// TestChartImagesArePublished fails when the chart names an image that no workflow publishes: the
// chart then installs, but its Pods cannot pull the image.
func TestChartImagesArePublished(t *testing.T) {
	read := func(path string) string {
		data, err := os.ReadFile(filepath.Join("..", "..", path)) // #nosec G304 -- fixed paths in the repository
		require.NoError(t, err)
		return string(data)
	}
	names := func(pattern, text string) map[string]bool {
		found := map[string]bool{}
		for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1) {
			found[match[1]] = true
		}
		return found
	}

	workflows, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*docker-publish*.yml"))
	require.NoError(t, err)
	published := ""
	var publishedSb47 strings.Builder
	for _, workflow := range workflows {
		publishedSb47.WriteString(read(filepath.Join(".github", "workflows", filepath.Base(workflow))))
	}
	published += publishedSb47.String()

	charted := names(`ghcr\.io/talt5/([\w-]+)`, read("charts/localmodelcache/values.yaml"))
	require.NotEmpty(t, charted)
	require.Equal(t, charted, names(`(?m)^  IMAGE_NAME: ([\w-]+)$`, published))
	require.Equal(t, charted, names(`(?m)_IMG \?= ([\w-]+)$`, read("images.env")))
}

// TestEveryImageIsScanned fails when an image is missing in the scheduled scan for vulnerabilities, or
// is there under a name that nobody publishes.
func TestEveryImageIsScanned(t *testing.T) {
	names := func(path, pattern string) []string {
		data, err := os.ReadFile(filepath.Join("..", "..", path)) // #nosec G304 -- fixed paths in the repository
		require.NoError(t, err)
		found := sets.New[string]()
		for _, match := range regexp.MustCompile(pattern).FindAllStringSubmatch(string(data), -1) {
			found.Insert(match[1])
		}
		return sets.List(found)
	}
	scanned := names(".github/workflows/scheduled-image-scan.yml", `(?m)^ +- ([\w-]+):latest(?:-\w+)?$`)
	require.NotEmpty(t, scanned)
	require.Equal(t, names("images.env", `(?m)_IMG \?= ([\w-]+)$`), scanned)
}

// TestImagesArePublishedForBothArchitectures fails when a workflow publishes an image for one
// architecture only. The capture sidecar cannot start on a node of the other one, which keeps its
// Pod from becoming ready.
func TestImagesArePublishedForBothArchitectures(t *testing.T) {
	workflows, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*docker-publish*.yml"))
	require.NoError(t, err)
	require.NotEmpty(t, workflows)
	for _, workflow := range workflows {
		data, err := os.ReadFile(workflow) // #nosec G304 -- fixed paths in the repository
		require.NoError(t, err)
		// The trigger has the same name as the job.
		push := strings.LastIndex(string(data), "\n  push:\n")
		require.Positive(t, push, workflow)
		for _, platform := range []string{"linux/amd64", "linux/arm64/v8"} {
			require.Contains(t, string(data[push:]), platform, workflow)
		}
	}
}

// TestImagesNameTheirUserByNumber fails when an image names its user. The kubelet cannot tell that a
// named user is not root, so it refuses to start the container in a Pod with runAsNonRoot, and a
// capture sidecar that does not start keeps its Pod from becoming ready.
func TestImagesNameTheirUserByNumber(t *testing.T) {
	dockerfiles := make([]string, 0, 8)
	for _, pattern := range []string{"*Dockerfile", "python/*Dockerfile", "kernelcache/mcv/*Dockerfile"} {
		found, err := filepath.Glob(filepath.Join("..", "..", pattern))
		require.NoError(t, err)
		dockerfiles = append(dockerfiles, found...)
	}
	stage := regexp.MustCompile(`(?m)^FROM .*$`)
	user := regexp.MustCompile(`(?m)^USER (\S+)`)
	checked := 0
	for _, path := range dockerfiles {
		data, err := os.ReadFile(path) // #nosec G304 -- fixed paths in the repository
		require.NoError(t, err)
		names := stage.FindAllString(string(data), -1)
		for i, body := range stage.Split(string(data), -1)[1:] {
			// A stage may become root to install something. The last user is the image's.
			if users := user.FindAllStringSubmatch(body, -1); len(users) > 0 {
				require.Regexp(t, `^[1-9]\d*$`, users[len(users)-1][1], "%s: %s", filepath.Base(path), names[i])
				checked++
			}
		}
	}
	// The storage image and the five variants of the capture image.
	require.GreaterOrEqual(t, checked, 6)
}
