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

package imgbuild

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/config"
)

// Pods look for a cache in the directory that its capture names, whatever mcv detects in it.
func TestPrepareBuildContextPacksIntoTheRequestedOCIPath(t *testing.T) {
	cacheDir := t.TempDir()
	directory := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", testCacheHash, "rank_0_0")
	require.NoError(t, os.MkdirAll(directory, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(directory, "model"), []byte("kernel"), 0o600))

	config.SetOCIPath("io.triton.cache")
	t.Cleanup(func() { config.SetOCIPath("") })
	buildRoot := t.TempDir()
	prep, err := prepareBuildContextAt(buildRoot, cacheDir)
	require.NoError(t, err)
	require.Equal(t, "io.triton.cache", prep.CacheTag)
	require.FileExists(t, filepath.Join(buildRoot, "io.triton.cache", "torch_compile_cache", "torch_aot_compile", testCacheHash, "rank_0_0", "model"))

	config.SetOCIPath("../outside")
	_, err = prepareBuildContextAt(t.TempDir(), cacheDir)
	require.ErrorContains(t, err, "--oci-path")
}

func TestPrepareBuildContextReportsNoKernels(t *testing.T) {
	_, err := prepareBuildContextAt(t.TempDir(), t.TempDir())
	require.True(t, errors.Is(err, ErrNoKernels), err)
}

// The CUDA driver keeps its JIT cache private to the runtime's user. The capture leaves it out
// instead of failing.
func TestOCISnapshotSkipsUnreadableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	source := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(source, "nv", "ComputeCache"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "nv", "ComputeCache", "index"), []byte("jit"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(source, "torch_compile_cache", "hash"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch_compile_cache", "hash", "kernel.bin"), []byte("kernel"), 0o600))
	require.NoError(t, os.Chmod(filepath.Join(source, "nv"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(source, "nv"), 0o700) }) // #nosec G302 -- lets the test remove its directory

	destination := filepath.Join(t.TempDir(), "snapshot")
	require.NoError(t, snapshotOCICache(context.Background(), source, destination))
	require.FileExists(t, filepath.Join(destination, "torch_compile_cache", "hash", "kernel.bin"))
	require.NoFileExists(t, filepath.Join(destination, "nv", "ComputeCache", "index"))
}
