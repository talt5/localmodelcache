/*
Copyright 2026 The KServe Authors.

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

package imgbuild

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	logging "github.com/sirupsen/logrus"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/cache"
	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/config"
	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/constants"
	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/utils"
)

func GenerateDockerfile(imageName, cacheDir, manifestDir, outputPath string) error {
	parts := strings.Split(imageName, "/")
	fullImageName := parts[len(parts)-1]
	imageTitle := strings.Split(fullImageName, ":")[0]

	data := DockerfileData{
		ImageTitle:  imageTitle,
		CacheDir:    cacheDir,
		ManifestDir: manifestDir,
	}

	tmpl, err := template.New("dockerfile").Parse(DockerfileTemplate)
	if err != nil {
		return fmt.Errorf("error parsing template: %w", err)
	}

	file, err := os.Create(filepath.Clean(outputPath))
	if err != nil {
		return fmt.Errorf("error creating Dockerfile: %w", err)
	}
	defer file.Close()

	if err = tmpl.Execute(file, data); err != nil {
		return fmt.Errorf("error executing template: %w", err)
	}

	content, err := os.ReadFile(filepath.Clean(outputPath))
	if err != nil {
		return fmt.Errorf("error reading generated Dockerfile: %w", err)
	}
	logging.Debugf("Generated Dockerfile content:\n\n%s", content)

	if _, err = os.Stat(outputPath); os.IsNotExist(err) {
		return fmt.Errorf("dockerfile not found at %s", outputPath)
	}
	logging.Infof("Dockerfile generated successfully at %s", outputPath)
	return nil
}

func prepareBuildContext(buildType, cacheDir string) (*buildContext, error) {
	return prepareBuildContextAt(filepath.Join(constants.MCVBuildDir, buildType), cacheDir)
}

// ErrNoKernels reports a cache directory that holds no vLLM, Triton or Habana cache.
var ErrNoKernels = errors.New("no compiled kernels found")

// ErrTooLarge reports a cache directory that holds more to pack than the size limit.
var ErrTooLarge = errors.New("the cache is larger than the capture size limit")

// noKernelsError explains a cache directory without a vLLM, Triton or Habana cache. A runtime
// that compiled nothing there, such as vLLM's CPU build, leaves only metadata behind.
func noKernelsError(cacheDir string) error {
	entries, err := os.ReadDir(cacheDir)
	if err != nil || len(entries) == 0 {
		return fmt.Errorf("%w: the cache directory is empty", ErrNoKernels)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return fmt.Errorf("%w: no vLLM, Triton or Habana cache among %s", ErrNoKernels, strings.Join(names, ", "))
}

func prepareBuildContextAt(buildRoot, cacheDir string) (*buildContext, error) {
	caches := cache.DetectCaches(cacheDir)
	if len(caches) == 0 {
		return nil, noKernelsError(cacheDir)
	}
	logging.Infof("Detected cache components: %v", cache.CacheTypes(caches))

	manifestTag, cacheTag, err := cache.GetTagsFromCaches(caches)
	if err != nil {
		return nil, fmt.Errorf("error retrieving manifest/cache tags: %w", err)
	}
	if forced := config.OCIPath(); forced != "" {
		// Pods look for the cache where the capture said it would be, whatever the runtime
		// compiled: a vLLM that compiled only Triton kernels keeps them under vLLM's directory.
		if cacheTag, err = normalizeOCIPrefix(forced); err != nil {
			return nil, fmt.Errorf("--oci-path: %w", err)
		}
	}
	logging.Debugf("manifestTag: %s", manifestTag)
	logging.Debugf("cacheTag: %s", cacheTag)

	cacheBuildDir := filepath.Join(buildRoot, cacheTag)
	manifestBuildDir := filepath.Join(buildRoot, manifestTag)

	if err := os.MkdirAll(cacheBuildDir, 0o750); err != nil {
		return nil, err
	}
	logging.Debugf("cache build dir: %s", cacheBuildDir)

	if err := os.MkdirAll(manifestBuildDir, 0o750); err != nil {
		return nil, err
	}
	logging.Debugf("manifest build dir: %s", manifestBuildDir)

	if err := cache.CopyDir(cacheDir, cacheBuildDir); err != nil {
		return nil, fmt.Errorf("error copying contents: %w", err)
	}

	cache.SetCachesBuildDir(caches, cacheBuildDir)

	labels := cache.BuildLabels(caches)
	manifest := cache.BuildManifest(caches)
	manifestPath := filepath.Join(manifestBuildDir, "manifest.json")

	if err := cache.WriteManifest(manifestPath, manifest); err != nil {
		return nil, fmt.Errorf("failed to write manifest: %w", err)
	}

	return &buildContext{
		Caches:           caches,
		Labels:           labels,
		ManifestTag:      manifestTag,
		CacheTag:         cacheTag,
		CacheBuildDir:    cacheBuildDir,
		ManifestBuildDir: manifestBuildDir,
		ManifestPath:     manifestPath,
		BuildRoot:        buildRoot,
	}, nil
}

func CleanupDirs(dirs ...string) {
	for _, dir := range dirs {
		if err := os.RemoveAll(dir); err != nil {
			logging.Warnf("Failed to remove %s: %v", dir, err)
		}
	}
}

func CleanupWithTimeout() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return utils.CleanupMCVDirs(ctx, "")
}

func NormalizeImageTag(imgName string) string {
	if !strings.Contains(imgName, ":") {
		return imgName + ":latest"
	}
	return imgName
}

func DockerfilePath(buildRoot string) string {
	return filepath.Join(buildRoot, "Dockerfile")
}
