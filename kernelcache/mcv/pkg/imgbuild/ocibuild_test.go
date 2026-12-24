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
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/config"
	cachesnapshot "github.com/talt5/localmodelcache/kernelcache/mcv/pkg/snapshot"
)

const testCacheHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func copyCache(source, destination string) error {
	_, err := snapshotOCICache(context.Background(), source, destination)
	return err
}

// Leaves out symlinks, FIFOs, OCI whiteouts and downloaded models, and packs the kernels next to them.
func TestOCISnapshotLeavesOutWhatAnImageCannotHold(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(secret, []byte("private"), 0o600))
	for name, test := range map[string]struct {
		entry  string
		create func(path string) error
	}{
		"symlink to a file outside the cache": {"cache", func(path string) error { return os.Symlink(secret, path) }},
		"symlink to a directory":              {"latest", func(path string) error { return os.Symlink(filepath.Dir(secret), path) }},
		"fifo":                                {"pipe", func(path string) error { return syscall.Mkfifo(path, 0o600) }},
		"whiteout":                            {".wh.cache", func(path string) error { return os.WriteFile(path, nil, 0o600) }},
		"model":                               {"models--org--name", func(path string) error { return os.MkdirAll(filepath.Join(path, "blobs"), 0o700) }},
	} {
		t.Run(name, func(t *testing.T) {
			source, destination := t.TempDir(), filepath.Join(t.TempDir(), "snapshot")
			for _, directory := range []string{".", "torch_compile_cache"} {
				require.NoError(t, os.MkdirAll(filepath.Join(source, directory), 0o700))
				require.NoError(t, test.create(filepath.Join(source, directory, test.entry)))
				require.NoError(t, os.WriteFile(filepath.Join(source, directory, "kernel.bin"), []byte("kernel"), 0o600))
			}

			unsettled, err := snapshotOCICache(context.Background(), source, destination)
			require.NoError(t, err)
			require.Empty(t, unsettled)
			for _, directory := range []string{".", "torch_compile_cache"} {
				require.FileExists(t, filepath.Join(destination, directory, "kernel.bin"))
				_, err := os.Lstat(filepath.Join(destination, directory, test.entry))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

// The image holds the kernels in SGLang's cache, and none of the data that SGLang keeps beside them,
// wherever SGLANG_CACHE_DIR points, nor model weights.
func TestOCISnapshotLeavesOutSGLangData(t *testing.T) {
	source, destination := t.TempDir(), filepath.Join(t.TempDir(), "snapshot")
	files := map[string]bool{
		"nv/ComputeCache/index":                         true,
		"sglang/deep_gemm/kernel.cubin":                 true,
		"sglang/triton/hash/kernel.cubin":               true,
		"sglang/paged_experts/layer_0.bin":              false,
		"sglang/model_streamer/0123/model.safetensors":  false,
		"sglang/ple/table.bin":                          false,
		"own-sglang-cache/paged_experts/layer_0.bin":    false,
		"own-sglang-cache/deep_gemm/kernel.cubin":       true,
		"torch_compile_cache/weights/model.safetensors": false,
		"converted/qwen3-0.6b-q4_k_m.gguf":              false,
		"converted/model.safetensors.index.json":        true,
	}
	for file := range files {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(file)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(source, file), []byte("content"), 0o600))
	}

	unsettled, err := snapshotOCICache(context.Background(), source, destination)
	require.NoError(t, err)
	require.Empty(t, unsettled)
	for file, kept := range files {
		_, err := os.Lstat(filepath.Join(destination, file))
		if kept {
			require.NoError(t, err, file)
			continue
		}
		require.ErrorIs(t, err, os.ErrNotExist, file)
	}
	for _, folder := range []string{"sglang/paged_experts", "sglang/model_streamer", "sglang/ple"} {
		_, err := os.Lstat(filepath.Join(destination, folder))
		require.ErrorIs(t, err, os.ErrNotExist, folder)
	}
}

// A capture stops copying once the files that it takes exceed the size limit, before it fills the
// disk. The files that it leaves out do not count.
func TestOCISnapshotStopsAtTheSizeLimit(t *testing.T) {
	source := t.TempDir()
	for file, size := range map[string]int{
		"torch_compile_cache/a/rank_0_0/model": 600,
		"torch_compile_cache/b/rank_0_0/model": 600,
		"model_streamer/model.safetensors":     5000,
		"weights/model.gguf":                   5000,
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(source, filepath.Dir(file)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(source, file), make([]byte, size), 0o600))
	}
	for limit, fits := range map[int64]bool{0: true, 1200: true, 1199: false, 100: false} {
		destination := filepath.Join(t.TempDir(), "snapshot")
		_, err := snapshotOCICacheDirectories(context.Background(), source, destination, nil, nil, &sizeLimit{limit: limit})
		if fits {
			require.NoError(t, err, limit)
			continue
		}
		require.ErrorIs(t, err, ErrTooLarge, limit)
		require.Contains(t, err.Error(), "of "+formatBytes(limit), limit)
	}
	require.Equal(t, "8Gi", formatBytes(8<<30))
	require.Equal(t, "512Mi", formatBytes(512<<20))
	require.Equal(t, "1199 bytes", formatBytes(1199))
}

// writeUntilStopped appends to a file without a pause, until the returned function is called. The
// file is large enough that a copy of it takes longer than a write.
func writeUntilStopped(t *testing.T, path string) (stop func()) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, make([]byte, 32<<20), 0o600))
	file, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			select {
			case <-done:
				return
			default:
				_, _ = file.WriteString("x")
			}
		}
	}()
	stop = sync.OnceFunc(func() {
		close(done)
		<-stopped
		_ = file.Close()
	})
	t.Cleanup(stop)
	return stop
}

// replaceSettle runs a function instead of the pause before files are copied again.
func replaceSettle(t *testing.T, replacement func(context.Context) error) {
	t.Helper()
	original := settle
	settle = replacement
	t.Cleanup(func() { settle = original })
}

// Copies a file again that the runtime wrote to, once it is complete.
func TestOCISnapshotWaitsForAFileThatChanges(t *testing.T) {
	source := t.TempDir()
	kernel := filepath.Join(source, "kernel.bin")
	stop := writeUntilStopped(t, kernel)
	pauses := 0
	replaceSettle(t, func(context.Context) error {
		pauses++
		if pauses == 2 {
			stop()
		}
		return nil
	})

	destination := filepath.Join(t.TempDir(), "snapshot")
	unsettled, err := snapshotOCICache(context.Background(), source, destination)
	require.NoError(t, err)
	require.Empty(t, unsettled)
	require.Equal(t, 2, pauses)
	expected, err := os.ReadFile(filepath.Clean(kernel))
	require.NoError(t, err)
	packed, err := os.ReadFile(filepath.Clean(filepath.Join(destination, "kernel.bin")))
	require.NoError(t, err)
	require.True(t, bytes.Equal(expected, packed), "packed %d bytes of %d", len(packed), len(expected))
}

// Gives up on a file that never settles, names it, and packs the rest.
func TestOCISnapshotLeavesOutAFileThatNeverSettles(t *testing.T) {
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "kernel.bin"), []byte("kernel"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(source, "logs"), 0o700))
	writeUntilStopped(t, filepath.Join(source, "logs", "runtime"))
	pauses := 0
	replaceSettle(t, func(context.Context) error { pauses++; return nil })

	destination := filepath.Join(t.TempDir(), "snapshot")
	unsettled, err := snapshotOCICache(context.Background(), source, destination)
	require.NoError(t, err)
	require.Equal(t, []string{"logs/runtime"}, unsettled)
	require.Equal(t, settleAttempts, pauses)
	require.FileExists(t, filepath.Join(destination, "kernel.bin"))
	require.NoFileExists(t, filepath.Join(destination, "logs", "runtime"))
}

// Drops a file that the runtime deletes while the capture waits for it.
func TestOCISnapshotDropsAFileThatGoes(t *testing.T) {
	source := t.TempDir()
	temporary := filepath.Join(source, "temporary")
	stop := writeUntilStopped(t, temporary)
	replaceSettle(t, func(context.Context) error {
		stop()
		return os.Remove(temporary)
	})

	destination := filepath.Join(t.TempDir(), "snapshot")
	unsettled, err := snapshotOCICache(context.Background(), source, destination)
	require.NoError(t, err)
	require.Empty(t, unsettled)
	require.NoFileExists(t, filepath.Join(destination, "temporary"))
}

// A runtime creates and deletes temporary files while the capture copies its cache.
func TestOCISnapshotSurvivesARuntimeThatWrites(t *testing.T) {
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "kernel.bin"), []byte("kernel"), 0o600))
	replaceSettle(t, func(context.Context) error { return nil })
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		temporary := filepath.Join(source, "tmp")
		for {
			select {
			case <-done:
				return
			default:
				_ = os.MkdirAll(filepath.Join(temporary, "a", "b"), 0o700)
				_ = os.WriteFile(filepath.Join(temporary, "a", "b", "file"), []byte("x"), 0o600)
				_ = os.RemoveAll(temporary)
			}
		}
	}()
	defer func() { close(done); <-stopped }()

	for range 100 {
		destination := filepath.Join(t.TempDir(), "snapshot")
		_, err := snapshotOCICache(context.Background(), source, destination)
		require.NoError(t, err)
		require.FileExists(t, filepath.Join(destination, "kernel.bin"))
	}
}

// Resolves cache links only when their targets stay within the configured root.
func TestOCISnapshotCacheLinks(t *testing.T) {
	allowed := t.TempDir()
	t.Setenv("MCV_CACHE_LINK_ROOT", allowed)
	cacheFile := filepath.Join(allowed, "kernel.bin")
	require.NoError(t, os.WriteFile(cacheFile, []byte("cached"), 0o600))
	source := t.TempDir()
	require.NoError(t, os.Symlink(cacheFile, filepath.Join(source, "kernel.bin")))
	destination := filepath.Join(t.TempDir(), "snapshot")
	require.NoError(t, copyCache(source, destination))
	data, err := os.ReadFile(filepath.Join(destination, "kernel.bin")) // #nosec G304 -- destination is a test temporary directory
	require.NoError(t, err)
	require.Equal(t, "cached", string(data))
	outside := filepath.Join(t.TempDir(), "credential")
	require.NoError(t, os.WriteFile(outside, []byte("private"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(source, "escape")))
	require.NoError(t, os.Symlink("kernel.bin", filepath.Join(source, "relative")))
	require.NoError(t, os.Symlink(cacheFile, filepath.Join(source, ".wh.kernel.bin")))
	destination = filepath.Join(t.TempDir(), "snapshot")
	require.NoError(t, copyCache(source, destination))
	require.FileExists(t, filepath.Join(destination, "kernel.bin"))
	for _, name := range []string{"escape", "relative", ".wh.kernel.bin"} {
		require.NoFileExists(t, filepath.Join(destination, name))
	}
}

// Includes the selected directory tree and excludes all other cache content.
func TestOCISnapshotSelectedTrees(t *testing.T) {
	source := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(source, "torch_compile_cache", "existing"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "torch_compile_cache", "new-hash", "nested"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "unrelated"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch_compile_cache", "existing", "old.bin"), []byte("old"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch_compile_cache", "new-hash", "kernel.bin"), []byte("new"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "unrelated", "other.bin"), []byte("other"), 0o600))

	destination := filepath.Join(t.TempDir(), "snapshot")
	_, err := snapshotOCICacheDirectories(
		context.Background(), source, destination, []string{"torch_compile_cache/new-hash"}, nil, nil,
	)
	require.NoError(t, err)

	data, err := os.ReadFile(filepath.Join(destination, "torch_compile_cache", "new-hash", "kernel.bin")) // #nosec G304 -- destination is a test temporary directory
	require.NoError(t, err)
	require.Equal(t, "new", string(data))
	require.DirExists(t, filepath.Join(destination, "torch_compile_cache", "new-hash", "nested"))
	require.NoFileExists(t, filepath.Join(destination, "torch_compile_cache", "existing", "old.bin"))
	require.NoFileExists(t, filepath.Join(destination, "unrelated", "other.bin"))
}

// Excludes configured directory trees and their contents from the snapshot.
func TestOCISnapshotExcludedTrees(t *testing.T) {
	source := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(source, "included"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "included", "kernel.bin"), []byte("included"), 0o600))

	outside := filepath.Join(t.TempDir(), "secret")
	require.NoError(t, os.WriteFile(outside, []byte("private"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "dummy_cache"), 0o700))
	require.NoError(t, os.Symlink(outside, filepath.Join(source, "dummy_cache", "escape")))

	destination := filepath.Join(t.TempDir(), "snapshot")
	_, err := snapshotOCICacheDirectories(
		context.Background(), source, destination, nil, []string{"dummy_cache"}, nil,
	)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(destination, "included", "kernel.bin"))
	require.NoDirExists(t, filepath.Join(destination, "dummy_cache"))
}

// Returns Unchanged when the current cache matches the saved snapshot.
func TestCreateDeltaImageUnchanged(t *testing.T) {
	cacheDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "torch_compile_cache", "existing"), 0o700))
	document, err := cachesnapshot.Capture([]string{cacheDir})
	require.NoError(t, err)
	snapshotPath := writeSnapshotFile(t, document)

	result, err := (&ociBuilder{}).CreateDeltaImageWithResult("example.com/cache:test", cacheDir, snapshotPath)
	require.NoError(t, err)
	require.Equal(t, CreateStateUnchanged, result.State)
	require.Empty(t, result.ImageReference)
}

// Packages a changed directory while excluding unrelated directories.
func TestCreateDeltaImageModifiedFile(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()
	directory := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", testCacheHash, "rank_0_0")
	require.NoError(t, os.MkdirAll(directory, 0o700))
	file := filepath.Join(directory, "model")
	require.NoError(t, os.WriteFile(file, []byte("before"), 0o600))
	unrelated := filepath.Join(cacheDir, "torch_compile_cache", "unrelated", "other.bin")
	require.NoError(t, os.MkdirAll(filepath.Dir(unrelated), 0o700))
	require.NoError(t, os.WriteFile(unrelated, []byte("other"), 0o600))
	document, err := cachesnapshot.Capture([]string{cacheDir})
	require.NoError(t, err)
	snapshotPath := writeSnapshotFile(t, document)
	require.NoError(t, os.WriteFile(file, []byte("after"), 0o600))

	imageName := newTestRegistry(t) + "/cache:modified"
	result, err := (&ociBuilder{}).CreateDeltaImageWithResult(imageName, cacheDir, snapshotPath)
	require.NoError(t, err)
	require.Equal(t, CreateStateSucceeded, result.State)

	ref, err := name.NewDigest(result.ImageReference, name.Insecure)
	require.NoError(t, err)
	image, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	files := readLayerFiles(t, image)
	require.Equal(t, "after", files["io.vllm.cache/torch_compile_cache/torch_aot_compile/"+testCacheHash+"/rank_0_0/model"])
	require.NotContains(t, files, "io.vllm.cache/torch_compile_cache/unrelated/other.bin")
}

// Packs the kernels of a runtime that never stops writing to its log, and names the log.
func TestCreateDeltaImageNamesTheFilesThatItLeavesOut(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()
	document, err := cachesnapshot.Capture([]string{cacheDir})
	require.NoError(t, err)
	snapshotPath := writeSnapshotFile(t, document)
	directory := "torch_compile_cache/torch_aot_compile/" + testCacheHash + "/rank_0_0"
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, directory), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, directory, "model"), []byte("kernel"), 0o600))
	writeUntilStopped(t, filepath.Join(cacheDir, directory, "runtime.log"))
	replaceSettle(t, func(context.Context) error { return nil })

	result, err := (&ociBuilder{}).CreateDeltaImageWithResult(newTestRegistry(t)+"/cache:log", cacheDir, snapshotPath)
	require.NoError(t, err)
	require.Equal(t, CreateStateSucceeded, result.State)
	require.Contains(t, result.Message, directory+"/runtime.log")

	ref, err := name.NewDigest(result.ImageReference, name.Insecure)
	require.NoError(t, err)
	image, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	files := readLayerFiles(t, image)
	require.Equal(t, "kernel", files["io.vllm.cache/"+directory+"/model"])
	require.NotContains(t, files, "io.vllm.cache/"+directory+"/runtime.log")
}

// Packs a cache of vLLM without torch.compile, as with DeepSeek V4.1: TileLang's kernels, and
// Triton's in the hidden folder that TRITON_HOME gives them.
func TestCreateChangedImageWithoutTorchCompile(t *testing.T) {
	const (
		elf      = "\x7fELF kernel"
		tileLang = "tilelang/0.1.12/linux-x86_64/kernels/353120df/executable.so"
		triton   = "triton/.triton/cache/ABC/k.cubin"
	)
	for test, files := range map[string][]string{
		"TileLang alone":      {tileLang},
		"TileLang and Triton": {tileLang, triton},
	} {
		t.Run(test, func(t *testing.T) {
			config.SetOCIPath("io.vllm.cache")
			t.Cleanup(func() { config.SetOCIPath("") })
			cacheDir := t.TempDir()
			contents := map[string]string{
				"modelinfos/model.json":                                   "{}",
				"tilelang/0.1.12/linux-x86_64/.staging/1_2/executable.so": elf,
			}
			for _, file := range files {
				contents[file] = elf
			}
			if len(files) > 1 {
				contents["triton/.triton/cache/ABC/__grp__k.json"] = "{}"
				contents["triton/.triton/cache/ABC/k.json"] = `{"hash":"abc","target":{"backend":"cuda","arch":100,"warp_size":32}}`
			}
			since := time.Now().Add(-time.Minute)
			for file, content := range contents {
				require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, filepath.Dir(file)), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(cacheDir, file), []byte(content), 0o600))
			}

			result, err := (&ociBuilder{}).CreateChangedImageWithResult(newTestRegistry(t)+"/cache:tilelang", cacheDir, since)
			require.NoError(t, err)
			require.Equal(t, CreateStateSucceeded, result.State)
			require.Contains(t, result.Kernels, "tilelang 1")
			require.Equal(t, len(files) > 1, strings.Contains(result.Kernels, "triton 1"), result.Kernels)
			require.Positive(t, result.CacheSizeBytes)

			ref, err := name.NewDigest(result.ImageReference, name.Insecure)
			require.NoError(t, err)
			image, err := remote.Image(ref, remote.WithContext(context.Background()))
			require.NoError(t, err)
			packed := readLayerFiles(t, image)
			for _, file := range files {
				require.Equal(t, elf, packed["io.vllm.cache/"+file], file)
			}
			for file := range packed {
				require.NotContains(t, file, ".staging")
			}
		})
	}
}

func TestUnsettledMessage(t *testing.T) {
	require.Empty(t, unsettledMessage(nil))
	require.Equal(t, "the cache image leaves out files that the runtime kept writing to: a, b, c",
		unsettledMessage([]string{"a", "b", "c"}))
	require.Equal(t, "the cache image leaves out files that the runtime kept writing to: a, b, c and 2 more",
		unsettledMessage([]string{"a", "b", "c", "d", "e"}))
}

// Creates a full image when a file deletion cannot be represented by a delta layer.
func TestCreateDeltaImageDeletedFile(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()
	directory := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", testCacheHash, "rank_0_0")
	require.NoError(t, os.MkdirAll(directory, 0o700))
	deleted := filepath.Join(directory, "deleted.bin")
	kept := filepath.Join(directory, "kept.bin")
	require.NoError(t, os.WriteFile(deleted, []byte("deleted"), 0o600))
	require.NoError(t, os.WriteFile(kept, []byte("kept"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "model"), []byte("model"), 0o600))
	unrelated := filepath.Join(cacheDir, "torch_compile_cache", "unrelated", "other.bin")
	require.NoError(t, os.MkdirAll(filepath.Dir(unrelated), 0o700))
	require.NoError(t, os.WriteFile(unrelated, []byte("other"), 0o600))
	document, err := cachesnapshot.Capture([]string{cacheDir})
	require.NoError(t, err)
	snapshotPath := writeSnapshotFile(t, document)
	require.NoError(t, os.Remove(deleted))

	imageName := newTestRegistry(t) + "/cache:deleted"
	result, err := (&ociBuilder{}).CreateDeltaImageWithResult(imageName, cacheDir, snapshotPath)
	require.NoError(t, err)
	require.Equal(t, CreateStateSucceeded, result.State)

	ref, err := name.NewDigest(result.ImageReference, name.Insecure)
	require.NoError(t, err)
	image, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	files := readLayerFiles(t, image)
	require.Equal(t, "kept", files["io.vllm.cache/torch_compile_cache/torch_aot_compile/"+testCacheHash+"/rank_0_0/kept.bin"])
	_, exists := files["io.vllm.cache/torch_compile_cache/torch_aot_compile/"+testCacheHash+"/rank_0_0/deleted.bin"]
	require.False(t, exists)
	require.Equal(t, "other", files["io.vllm.cache/torch_compile_cache/unrelated/other.bin"])
}

// Returns Unchanged when changes occur only under an excluded directory.
func TestCreateDeltaImageExcludedChange(t *testing.T) {
	cacheDir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "torch_compile_cache", "existing"), 0o700))
	document, err := cachesnapshot.CaptureRoots([]cachesnapshot.RootOptions{{
		Source:              cacheDir,
		ExcludedDirectories: []string{"dummy_cache"},
	}})
	require.NoError(t, err)
	snapshotPath := writeSnapshotFile(t, document)
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "dummy_cache", "nested"), 0o700))

	result, err := (&ociBuilder{}).CreateDeltaImageWithResult("example.com/cache:test", cacheDir, snapshotPath)
	require.NoError(t, err)
	require.Equal(t, CreateStateUnchanged, result.State)
	require.Empty(t, result.ImageReference)
}

// Returns Unchanged when an initial cache contains only an excluded directory.
func TestCreateDeltaImageExcludedOnly(t *testing.T) {
	cacheDir := t.TempDir()
	document, err := cachesnapshot.CaptureRoots([]cachesnapshot.RootOptions{{
		Source:              cacheDir,
		ExcludedDirectories: []string{"dummy_cache"},
	}})
	require.NoError(t, err)
	snapshotPath := writeSnapshotFile(t, document)
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "dummy_cache", "nested"), 0o700))

	result, err := (&ociBuilder{}).CreateDeltaImageWithResult("example.com/cache:test", cacheDir, snapshotPath)
	require.NoError(t, err)
	require.Equal(t, CreateStateUnchanged, result.State)
	require.Empty(t, result.ImageReference)
}

// Returns an error when the requested snapshot file is missing.
func TestCreateDeltaImageMissingSnapshot(t *testing.T) {
	_, err := (&ociBuilder{}).CreateDeltaImageWithResult(
		"example.com/cache:test", t.TempDir(), filepath.Join(t.TempDir(), "missing.json"),
	)
	require.ErrorContains(t, err, "read delta snapshot")
}

// Reports whether a snapshot contains directories or regular files.
func TestSnapshotContent(t *testing.T) {
	tests := []struct {
		name     string
		document *cachesnapshot.Document
		expected bool
	}{
		{
			name: "empty snapshot has no content",
			document: &cachesnapshot.Document{
				Version: cachesnapshot.Version,
				Roots:   []cachesnapshot.Root{{Source: "/tmp/cache"}},
			},
			expected: false,
		},
		{
			name: "snapshot with directories has content",
			document: &cachesnapshot.Document{
				Version: cachesnapshot.Version,
				Roots: []cachesnapshot.Root{{
					Source:      "/tmp/cache",
					Directories: []string{"torch_compile_cache"},
				}},
			},
			expected: true,
		},
		{
			name: "snapshot with files has content",
			document: &cachesnapshot.Document{
				Version: cachesnapshot.Version,
				Roots: []cachesnapshot.Root{{
					Source: "/tmp/cache",
					Files:  []cachesnapshot.File{{Path: "cache.bin", Size: 1, Digest: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
				}},
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.expected, snapshotHasContent(tt.document))
		})
	}
}

// Preserves OCI metadata and layer contents through a registry round trip.
func TestPackageOCIImageRegistry(t *testing.T) {
	ctx := context.Background()
	source := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(source, "kernel.bin"), []byte("compiled-cache"), 0o600))
	workDir := t.TempDir()
	cacheDir := filepath.Join(workDir, "cache")
	require.NoError(t, copyCache(source, cacheDir))
	manifestDir := filepath.Join(workDir, "manifest")
	require.NoError(t, os.Mkdir(manifestDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(manifestDir, "manifest.json"), []byte(`{"vllm":[]}`), 0o600))
	prep := &buildContext{
		CacheBuildDir: cacheDir, CacheTag: "io.vllm.cache",
		ManifestBuildDir: manifestDir, ManifestTag: "io.vllm.manifest",
		Labels: map[string]string{"cache.vllm.image/format": "test"},
	}
	img, err := packageOCIImage(ctx, prep, filepath.Join(workDir, "layer.tar"))
	require.NoError(t, err)
	digest, err := img.Digest()
	require.NoError(t, err)

	ref, err := name.NewTag(newTestRegistry(t)+"/cache:test", name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.Write(ref, img, remote.WithContext(ctx)))
	actual, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	actualDigest, err := actual.Digest()
	require.NoError(t, err)
	require.Equal(t, digest, actualDigest)
	manifest, err := actual.Manifest()
	require.NoError(t, err)
	require.Equal(t, types.OCIManifestSchema1, manifest.MediaType)
	require.Equal(t, types.OCIConfigJSON, manifest.Config.MediaType)
	cfg, err := actual.ConfigFile()
	require.NoError(t, err)
	require.Equal(t, prep.Labels, cfg.Config.Labels)
	layers, err := actual.Layers()
	require.NoError(t, err)
	require.Len(t, layers, 1)
	require.Equal(t, types.OCILayer, manifest.Layers[0].MediaType)
	reader, err := layers[0].Uncompressed()
	require.NoError(t, err)
	defer reader.Close()
	tr := tar.NewReader(reader)
	files := map[string]string{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		require.Zero(t, header.Uid)
		require.Zero(t, header.Gid)
		if header.Typeflag == tar.TypeDir {
			require.EqualValues(t, 0o755, header.Mode)
			continue
		}
		require.EqualValues(t, 0o644, header.Mode)
		content, err := io.ReadAll(tr)
		require.NoError(t, err)
		files[header.Name] = string(content)
	}
	require.Equal(t, map[string]string{
		"io.vllm.cache/kernel.bin":       "compiled-cache",
		"io.vllm.manifest/manifest.json": `{"vllm":[]}`,
	}, files)
}

func writeSnapshotFile(t *testing.T, document *cachesnapshot.Document) string {
	t.Helper()
	snapshotPath := filepath.Join(t.TempDir(), "snapshot.json")
	require.NoError(t, cachesnapshot.Write(snapshotPath, document))
	return snapshotPath
}

func newTestRegistry(t *testing.T) string {
	t.Helper()
	server := httptest.NewUnstartedServer(registry.New())
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

func readLayerFiles(t *testing.T, image v1.Image) map[string]string {
	t.Helper()
	layers, err := image.Layers()
	require.NoError(t, err)
	require.Len(t, layers, 1)
	reader, err := layers[0].Uncompressed()
	require.NoError(t, err)
	defer reader.Close()
	tr := tar.NewReader(reader)
	files := map[string]string{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if header.Typeflag == tar.TypeDir {
			continue
		}
		content, err := io.ReadAll(tr)
		require.NoError(t, err)
		files[header.Name] = string(content)
	}
	return files
}

// Leaves out files the capture sidecar cannot read instead of failing the capture.
func TestOCISnapshotSkipsUnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	source := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(source, "modelinfos"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "torch_compile_cache", "hash"), 0o700))
	unreadable := filepath.Join(source, "modelinfos", "model.json")
	require.NoError(t, os.WriteFile(unreadable, []byte("{}"), 0o600))
	require.NoError(t, os.Chmod(unreadable, 0o000))
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch_compile_cache", "hash", "kernel.bin"), []byte("kernel"), 0o600))

	destination := filepath.Join(t.TempDir(), "snapshot")
	require.NoError(t, copyCache(source, destination))
	require.FileExists(t, filepath.Join(destination, "torch_compile_cache", "hash", "kernel.bin"))
	require.DirExists(t, filepath.Join(destination, "modelinfos"))
	require.NoFileExists(t, filepath.Join(destination, "modelinfos", "model.json"))
}

// Packs what the runtime wrote after a time: the folders and files that are new or changed since.
func TestCreateChangedImage(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(cacheDir, path)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, path), []byte(content), 0o600))
	}
	write("torch_compile_cache/old/kept.bin", "kept")
	time.Sleep(20 * time.Millisecond)
	since := time.Now()
	time.Sleep(20 * time.Millisecond)
	write("torch_compile_cache/torch_aot_compile/"+testCacheHash+"/rank_0_0/model", "compiled")

	imageName := newTestRegistry(t) + "/cache:changed"
	result, err := (&ociBuilder{}).CreateChangedImageWithResult(imageName, cacheDir, since)
	require.NoError(t, err)
	require.Equal(t, CreateStateSucceeded, result.State)
	ref, err := name.NewDigest(result.ImageReference, name.Insecure)
	require.NoError(t, err)
	image, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	files := readLayerFiles(t, image)
	require.Equal(t, "compiled", files["io.vllm.cache/torch_compile_cache/torch_aot_compile/"+testCacheHash+"/rank_0_0/model"])
	require.NotContains(t, files, "io.vllm.cache/torch_compile_cache/old/kept.bin", "a file from before the runtime started is not its cache")
}

// The files keep their dates, to the nanosecond: ninja compiles a kernel again when it is older than its
// sources, or newer than ninja's record of it. A program stays one: Humming can keep the program that
// calls its compiler in its cache. A capture that is tried again makes the same image.
func TestCreateChangedImageKeepsDatesAndPrograms(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()
	since := time.Now()
	time.Sleep(20 * time.Millisecond)
	type packed struct {
		Date time.Time
		Mode os.FileMode
	}
	want := map[string]packed{
		"flashinfer/cached_ops/module/build.ninja": {time.Date(2026, 12, 23, 20, 45, 34, 927969620, time.UTC), 0o644},
		"flashinfer/cached_ops/module/module.so":   {time.Date(2026, 12, 23, 20, 47, 4, 939817162, time.UTC), 0o644},
		"humming/nvrtc_compile":                    {time.Date(2026, 12, 23, 20, 47, 5, 0, time.UTC), 0o755},
	}
	for file, made := range want {
		target := filepath.Join(cacheDir, filepath.FromSlash(file))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
		// The runtime's umask does not reach the image.
		require.NoError(t, os.WriteFile(target, []byte("\x7fELF"), made.Mode&0o700))
		require.NoError(t, os.Chtimes(target, time.Time{}, made.Date))
	}

	imageName := newTestRegistry(t) + "/cache:dates"
	result, err := (&ociBuilder{}).CreateChangedImageWithResult(imageName, cacheDir, since)
	require.NoError(t, err)
	require.Equal(t, CreateStateSucceeded, result.State)
	ref, err := name.NewDigest(result.ImageReference, name.Insecure)
	require.NoError(t, err)
	image, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	layers, err := image.Layers()
	require.NoError(t, err)
	reader, err := layers[0].Uncompressed()
	require.NoError(t, err)
	defer reader.Close()
	got := map[string]packed{}
	for tr := tar.NewReader(reader); ; {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if file, isCache := strings.CutPrefix(header.Name, "io.vllm.cache/"); isCache && header.Typeflag == tar.TypeReg {
			got[file] = packed{header.ModTime.UTC(), header.FileInfo().Mode()}
		}
	}
	require.Equal(t, want, got)

	again, err := (&ociBuilder{}).CreateChangedImageWithResult(imageName, cacheDir, since)
	require.NoError(t, err)
	require.Equal(t, result.ImageReference, again.ImageReference)
}

// Packs the whole folder when it was empty at the time, as the folder that the webhook adds is.
func TestCreateChangedImageOfAnEmptyFolder(t *testing.T) {
	ctx := context.Background()
	cacheDir := t.TempDir()
	since := time.Now()
	time.Sleep(20 * time.Millisecond)
	compiled := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", testCacheHash, "rank_0_0")
	require.NoError(t, os.MkdirAll(compiled, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(compiled, "model"), []byte("a"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "nv"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "nv", "index"), []byte("nv"), 0o600))

	imageName := newTestRegistry(t) + "/cache:empty"
	result, err := (&ociBuilder{}).CreateChangedImageWithResult(imageName, cacheDir, since)
	require.NoError(t, err)
	require.Equal(t, CreateStateSucceeded, result.State)
	ref, err := name.NewDigest(result.ImageReference, name.Insecure)
	require.NoError(t, err)
	image, err := remote.Image(ref, remote.WithContext(ctx))
	require.NoError(t, err)
	files := readLayerFiles(t, image)
	require.Equal(t, "a", files["io.vllm.cache/torch_compile_cache/torch_aot_compile/"+testCacheHash+"/rank_0_0/model"])
	require.Equal(t, "nv", files["io.vllm.cache/nv/index"])
}

// Reports Unchanged when nothing changed after the time, however much is in the folder.
func TestCreateChangedImageUnchanged(t *testing.T) {
	for name, prepare := range map[string]func(string){
		"empty": func(string) {},
		"only older files": func(cacheDir string) {
			require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "torch_compile_cache", "old"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "torch_compile_cache", "old", "model"), []byte("old"), 0o600))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cacheDir := t.TempDir()
			prepare(cacheDir)
			time.Sleep(20 * time.Millisecond)
			result, err := (&ociBuilder{}).CreateChangedImageWithResult("example.com/cache:test", cacheDir, time.Now())
			require.NoError(t, err)
			require.Equal(t, CreateStateUnchanged, result.State)
			require.Empty(t, result.ImageReference)
		})
	}
}
