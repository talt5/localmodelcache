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

package cache

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/config"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/constants"
)

const (
	megaAOTHash = "d5313e9d59c8842ac8d3b743f0c1c018ea9b101c4f9ae1134b8c85e61557f070"
	secondHash  = "a1b2c3d4e5f6789012345678901234567890abcdef1234567890abcdef123456"
	thirdHash   = "fedcba0987654321fedcba0987654321fedcba0987654321fedcba0987654321"
	testRank00  = "rank_0_0"
	testRank01  = "rank_0_1"
)

// writeTestFile is a test helper that creates parent dirs and writes content.
func writeTestFile(t *testing.T, path string, content []byte) {
	t.Helper()
	assert.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	assert.NoError(t, os.WriteFile(path, content, 0o640))
}

// newMegaAOTCache builds a fake mega-AOT cache tree rooted at cacheDir with
// the a hash and rank dirs. Each rank dir gets a "model" file plus a
// shared inductor_cache/triton/0/ kernel dir next to the rank dirs.
func newMegaAOTCache(t *testing.T, cacheDir string, ranks []string) {
	hash := megaAOTHash
	t.Helper()
	hashDir := filepath.Join(cacheDir, constants.TorchCompileDir, torchAOTCompileDirName, hash)
	for _, rank := range ranks {
		writeTestFile(t, filepath.Join(hashDir, rank, "model"), []byte("mega-aot-blob"))
	}
	writeTestFile(t, filepath.Join(hashDir, "inductor_cache", "triton", "0", "kernel.cubin"), []byte("cubin"))
}

// newMegaAOTCacheWithHashes builds a fake mega-AOT cache tree with multiple hashes.
// Each hash gets its own directory with the specified ranks.
func newMegaAOTCacheWithHashes(t *testing.T, cacheDir string, hashes, ranks []string) {
	t.Helper()
	for _, hash := range hashes {
		hashDir := filepath.Join(cacheDir, constants.TorchCompileDir, torchAOTCompileDirName, hash)
		for _, rank := range ranks {
			writeTestFile(t, filepath.Join(hashDir, rank, "model"), []byte("mega-aot-blob"))
		}
		writeTestFile(t, filepath.Join(hashDir, "inductor_cache", "triton", "0", "kernel.cubin"), []byte("cubin"))
	}
}

func TestDetectVLLMCache_NoCacheReturnsNil(t *testing.T) {
	assert.Nil(t, DetectVLLMCache(t.TempDir()))
}

func TestDetectVLLMCache_MegaAOTSingleRank(t *testing.T) {
	cacheDir := t.TempDir()
	newMegaAOTCache(t, cacheDir, []string{testRank00})

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)
	assert.Equal(t, 1, got.EntryCount())

	meta := got.Metadata()
	assert.Len(t, meta, 1)

	entry, ok := meta[0].(VLLMCacheMetadata)
	assert.True(t, ok, "expected VLLMCacheMetadata, got %T", meta[0])
	assert.Equal(t, megaAOTHash, entry.VllmHash)
	assert.Equal(t, BinaryCacheFormat, entry.CacheFormat)
	assert.Len(t, entry.BinaryCacheEntries, 1)

	bin := entry.BinaryCacheEntries[0]
	assert.Equal(t, testRank00, bin.Rank)
	assert.Equal(t, 1, bin.ArtifactCount)
	assert.Equal(t, []string{"model"}, bin.ArtifactNames)
	assert.Equal(t, megaAOTSaveFormat, bin.CacheSaveFormat)

	// Labels flag the cache as binary format, matching existing manifest
	// consumers and the preflight check.
	labels := got.Labels()
	assert.Equal(t, BinaryCacheFormat, labels[cacheVLLMImageFormat])
	assert.Equal(t, "1", labels[cacheVLLMImageEntryCount])
}

func TestDetectVLLMCache_MegaAOTMultiRank(t *testing.T) {
	cacheDir := t.TempDir()
	newMegaAOTCache(t, cacheDir, []string{testRank00, "rank_1_0"})

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)

	meta := got.Metadata()
	assert.Len(t, meta, 1)
	entry, ok := meta[0].(VLLMCacheMetadata)
	assert.True(t, ok)
	assert.Len(t, entry.BinaryCacheEntries, 2)

	ranks := []string{entry.BinaryCacheEntries[0].Rank, entry.BinaryCacheEntries[1].Rank}
	assert.ElementsMatch(t, []string{testRank00, "rank_1_0"}, ranks)
}

func TestDetectVLLMCache_MegaAOTSkipsRankWithoutModel(t *testing.T) {
	cacheDir := t.TempDir()
	hashDir := filepath.Join(cacheDir, constants.TorchCompileDir, torchAOTCompileDirName, megaAOTHash)
	// rank_0_0 has model; rank_1_0 is an empty dir (e.g. partial write).
	writeTestFile(t, filepath.Join(hashDir, testRank00, "model"), []byte("blob"))
	assert.NoError(t, os.MkdirAll(filepath.Join(hashDir, "rank_1_0"), 0o750))
	writeTestFile(t, filepath.Join(hashDir, "inductor_cache", "fxgraph", "key"), []byte("x"))

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)
	entry := got.Metadata()[0].(VLLMCacheMetadata)
	assert.Len(t, entry.BinaryCacheEntries, 1)
	assert.Equal(t, testRank00, entry.BinaryCacheEntries[0].Rank)
}

func TestDetectVLLMCache_MegaAOTMetadataMarshalsToManifest(t *testing.T) {
	cacheDir := t.TempDir()
	newMegaAOTCache(t, cacheDir, []string{testRank00})

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)

	// Round-trip through the VLLMManifest shape used on disk, matching what
	// the preflight check ingests at mcv/pkg/preflightcheck/vllm.go.
	entries := make([]VLLMCacheMetadata, 0, len(got.Metadata()))
	for _, m := range got.Metadata() {
		entries = append(entries, m.(VLLMCacheMetadata))
	}
	data, err := json.Marshal(VLLMManifest{VLLM: entries})
	assert.NoError(t, err)

	var round VLLMManifest
	assert.NoError(t, json.Unmarshal(data, &round))
	assert.Len(t, round.VLLM, 1)
	assert.Equal(t, BinaryCacheFormat, round.VLLM[0].CacheFormat)
	assert.Len(t, round.VLLM[0].BinaryCacheEntries, 1)
	assert.Equal(t, megaAOTSaveFormat, round.VLLM[0].BinaryCacheEntries[0].CacheSaveFormat)
}

func TestVLLMCache_GenericMountingLabels(t *testing.T) {
	cacheDir := t.TempDir()
	newMegaAOTCache(t, cacheDir, []string{testRank00})

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)

	labels := got.Labels()

	// Verify the 5 generic mounting labels for LocalModelCache Kernel Manager integration
	assert.Equal(t, constants.VLLM, labels[kmFramework], "framework label should be 'vllm'")
	assert.Equal(t, constants.CacheTypeVLLMTorchCompile, labels[kmCacheType],
		"cache-type label should be 'torch-compile'")

	assert.Equal(t, megaAOTHash, labels[kmCacheHash], "cache-hash label should contain the vLLM hash")

	// Mega-AOT caches mount at parent directory to expose all hashes (even for single-hash images)
	expectedSubpath := filepath.Join(constants.TorchCompileDir, torchAOTCompileDirName)
	assert.Equal(t, expectedSubpath, labels[kmCacheMountSubpath],
		"cache-mount-subpath should be torch_compile_cache/torch_aot_compile (parent dir, no hash)")

	assert.Equal(t, vllmCacheRootEnvDefault, labels[kmCacheRootEnv],
		"cache-root-env should be VLLM_CACHE_ROOT=/home/localmodelcache/.cache/vllm")

	// Verify existing labels still present
	assert.Equal(t, BinaryCacheFormat, labels[cacheVLLMImageFormat])
	assert.Equal(t, "1", labels[cacheVLLMImageEntryCount])
}

func TestVLLMCache_GenericMountingLabels_MultipleHashes(t *testing.T) {
	cacheDir := t.TempDir()
	// Create cache with 3 unique hashes, plus a duplicate to test deduplication
	// Note: filesystem order is non-deterministic, so we can't assert specific order
	hashes := []string{megaAOTHash, secondHash, megaAOTHash, thirdHash}
	newMegaAOTCacheWithHashes(t, cacheDir, hashes, []string{testRank00, testRank01})

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)

	labels := got.Labels()

	// Verify framework and cache-type labels
	assert.Equal(t, constants.VLLM, labels[kmFramework])
	assert.Equal(t, constants.CacheTypeVLLMTorchCompile, labels[kmCacheType])

	// Verify kmCacheHash contains comma-separated UNIQUE hashes
	// We can't assert specific order (filesystem-dependent), but we can verify:
	// 1. All 3 unique hashes are present
	// 2. No duplicates
	// 3. Comma-separated format
	cacheHashLabel := labels[kmCacheHash]
	hashesInLabel := make(map[string]bool)
	for _, h := range []string{megaAOTHash, secondHash, thirdHash} {
		assert.Contains(t, cacheHashLabel, h, "cache-hash label should contain hash %s", h)
		hashesInLabel[h] = true
	}
	// Count commas - should be 2 (for 3 hashes)
	commaCount := 0
	for _, c := range cacheHashLabel {
		if c == ',' {
			commaCount++
		}
	}
	assert.Equal(t, 2, commaCount, "cache-hash label should have exactly 2 commas for 3 unique hashes")

	// Verify kmCacheMountSubpath mounts at PARENT directory to expose ALL hashes
	// For multi-hash images, mounting at parent allows vLLM to discover all hashes
	// For single-hash, mounting at parent is also fine (same visibility, more flexible)
	mountSubpath := labels[kmCacheMountSubpath]
	expectedSubpath := filepath.Join(constants.TorchCompileDir, torchAOTCompileDirName)
	assert.Equal(t, expectedSubpath, mountSubpath,
		"cache-mount-subpath should mount at parent directory (torch_compile_cache/torch_aot_compile) to expose all hashes")

	// Verify kmCacheRootEnv is still set correctly
	assert.Equal(t, vllmCacheRootEnvDefault, labels[kmCacheRootEnv],
		"cache-root-env should be VLLM_CACHE_ROOT=/home/localmodelcache/.cache/vllm")

	// Verify existing labels still present
	assert.Equal(t, BinaryCacheFormat, labels[cacheVLLMImageFormat])
	// Entry count should be 3 (deduplicated unique hashes), not 4
	assert.Equal(t, "3", labels[cacheVLLMImageEntryCount], "should count 3 unique hash directories")
}

func TestVLLMCache_AOTCompileFormat_CorrectMountSubpath(t *testing.T) {
	// Regression test: Caches in torch_aot_compile directory should include
	// torch_aot_compile in the mount subpath, regardless of whether they're
	// detected as mega-AOT binary format or AOT compile format.
	//
	// Note: rank_X_Y/model structure is detected as mega-AOT (BinaryCacheFormat)
	// by detectMegaAOTEntries, which runs before detectAOTCompileCache.
	// Both use the same torch_aot_compile directory structure.
	cacheDir := t.TempDir()

	// Create cache with rank_X_Y/model structure in torch_aot_compile
	aotHash := "f1e2d3c4b5a69780123456789abcdef0123456789abcdef0123456789abcdef"
	hashDir := filepath.Join(cacheDir, constants.TorchCompileDir, torchAOTCompileDirName, aotHash)
	writeTestFile(t, filepath.Join(hashDir, testRank00, "model"), []byte("aot-model-blob"))

	got := DetectVLLMCache(cacheDir)
	assert.NotNil(t, got)

	meta := got.Metadata()
	assert.Len(t, meta, 1)
	entry, ok := meta[0].(VLLMCacheMetadata)
	assert.True(t, ok)
	// Will be detected as BinaryCacheFormat with mega-AOT save format
	assert.Equal(t, BinaryCacheFormat, entry.CacheFormat)
	assert.Len(t, entry.BinaryCacheEntries, 1)
	assert.Equal(t, megaAOTSaveFormat, entry.BinaryCacheEntries[0].CacheSaveFormat)

	labels := got.Labels()

	// Verify framework and cache-type labels
	assert.Equal(t, constants.VLLM, labels[kmFramework])
	assert.Equal(t, constants.CacheTypeVLLMTorchCompile, labels[kmCacheType])

	// CRITICAL: Caches in torch_aot_compile mount at parent directory
	expectedSubpath := filepath.Join(constants.TorchCompileDir, torchAOTCompileDirName)
	assert.Equal(t, expectedSubpath, labels[kmCacheMountSubpath],
		"torch_aot_compile cache mount subpath should be parent directory (no hash)")

	// Verify hash label
	assert.Equal(t, aotHash, labels[kmCacheHash])
}

func TestVLLMCache_FirstMetadataWithEmptyHash(t *testing.T) {
	// Regression test: When v.allMetadata[0] has empty VllmHash, ensure we use
	// the metadata entry that matches hashes[0], not blindly use allMetadata[0].
	//
	// This simulates a cache where the first metadata entry has an empty hash
	// (which gets skipped during hash deduplication), so hashes[0] comes from
	// a later metadata entry. We must find and use the correct metadata entry
	// for format detection.

	// Create a VLLMCache with manually constructed metadata where:
	// - allMetadata[0] has empty VllmHash (will be skipped)
	// - allMetadata[1] has mega-AOT cache with valid hash
	cache := &VLLMCache{
		allMetadata: []VLLMCacheMetadata{
			{
				VllmHash:    "", // Empty hash - gets skipped in hash dedup
				CacheFormat: TritonCacheFormat,
			},
			{
				VllmHash:    megaAOTHash,
				CacheFormat: BinaryCacheFormat,
				BinaryCacheEntries: []BinaryCacheMetadata{
					{
						Rank:            testRank00,
						CacheSaveFormat: megaAOTSaveFormat, // This is mega-AOT
					},
				},
			},
		},
	}

	labels := cache.Labels()

	// Verify hashes[0] is megaAOTHash (not empty)
	assert.Equal(t, megaAOTHash, labels[kmCacheHash])

	// CRITICAL: Must use the metadata entry with megaAOTHash (allMetadata[1]),
	// not allMetadata[0] which has empty hash and TritonCacheFormat.
	// If we incorrectly used allMetadata[0], we'd think this is a regular
	// torch compile cache and mount at torch_compile_cache instead of
	// torch_compile_cache/torch_aot_compile.
	expectedSubpath := filepath.Join(constants.TorchCompileDir, torchAOTCompileDirName)
	assert.Equal(t, expectedSubpath, labels[kmCacheMountSubpath],
		"Must use metadata entry matching firstHash, not blindly use allMetadata[0]")
}

// TestDetectActualGPUInfo_NoGPUMode verifies that detectActualGPUInfo returns
// UnknownBackend immediately when GPU detection is disabled via --no-gpu, without
// attempting to access any GPU hardware or libraries.
func TestDetectActualGPUInfo_NoGPUMode(t *testing.T) {
	if _, err := config.Initialize(t.TempDir()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	origGPU := config.IsGPUEnabled()
	config.SetEnabledGPU(false)
	t.Cleanup(func() { config.SetEnabledGPU(origGPU) })

	backend, arch, warpSize, ptxVersion := detectActualGPUInfo()
	if backend != UnknownBackend {
		t.Errorf("expected backend %q, got %q", UnknownBackend, backend)
	}
	if arch != UnknownBackend {
		t.Errorf("expected arch %q, got %q", UnknownBackend, arch)
	}
	if warpSize != 0 {
		t.Errorf("expected warpSize 0, got %d", warpSize)
	}
	if ptxVersion != 0 {
		t.Errorf("expected ptxVersion 0, got %d", ptxVersion)
	}
}

// withoutGPU makes mcv run as the capture container does: on a node with a GPU, but without one
// of its own to detect.
func withoutGPU(t *testing.T) {
	t.Helper()
	if _, err := config.Initialize(t.TempDir()); err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	enabled := config.IsGPUEnabled()
	config.SetEnabledGPU(false)
	t.Cleanup(func() { config.SetEnabledGPU(enabled) })
}

// writeTritonKernel writes what Triton keeps of one compiled kernel: the metadata, which names
// the target that it was compiled for, and the group file.
func writeTritonKernel(t *testing.T, dir, backend string, arch any, warpSize int) {
	t.Helper()
	metadata, err := json.Marshal(map[string]any{
		"hash":      "8d2c7c4b0e0a4f7a9b1d3e5f60718293a4b5c6d7e8f9011223344556677889900",
		"target":    map[string]any{"backend": backend, "arch": arch, "warp_size": warpSize},
		"num_warps": 4, "num_stages": 3, "name": "triton_poi_fused_add_0",
	})
	assert.NoError(t, err)
	writeTestFile(t, filepath.Join(dir, "triton_poi_fused_add_0.json"), metadata)
	writeTestFile(t, filepath.Join(dir, "__grp__triton_poi_fused_add_0.json"), []byte(`{"child_paths":{}}`))
	writeTestFile(t, filepath.Join(dir, "triton_poi_fused_add_0.cubin"), []byte("cubin"))
}

// newBinaryCache builds a fake per-piecewise binary cache: a rank folder with the key factors
// that vLLM writes, one compiled artifact, and the inductor cache next to them.
func newBinaryCache(t *testing.T, cacheDir string) (inductorDir string) {
	t.Helper()
	rankDir := filepath.Join(cacheDir, constants.TorchCompileDir, "812060ef78", testRank00)
	factors, err := json.Marshal(map[string]any{
		"code_hash": "c0de", "compiler_hash": "c0c0", "config_hash": "cf9",
		"env": map[string]any{"VLLM_TARGET_DEVICE": "cuda", "VLLM_MAIN_CUDA_VERSION": "12.9"},
	})
	assert.NoError(t, err)
	writeTestFile(t, filepath.Join(rankDir, "backbone", "cache_key_factors.json"), factors)
	writeTestFile(t, filepath.Join(rankDir, "backbone", "artifact_compile_range_1_2048"), []byte("artifact"))
	writeTestFile(t, filepath.Join(rankDir, "inductor_cache", "fxgraph", "kq", "fkq3xvq"), []byte("graph"))
	return filepath.Join(rankDir, "inductor_cache", "triton", "0", "QW3J5Y2L")
}

func summaryTargets(t *testing.T, vllmCache *VLLMCache) []SummaryTargetInfo {
	t.Helper()
	if !assert.NotNil(t, vllmCache) {
		return nil
	}
	var summary Summary
	assert.NoError(t, json.Unmarshal([]byte(vllmCache.Summary()), &summary))
	return summary.Targets
}

// Without a GPU, the summary names the target of the compiled kernels: the capture container never
// has a GPU, and every capture said sm_75 whatever compiled it.
func TestVLLMCacheSummary_WithoutGPUNamesTheTargetOfTheKernels(t *testing.T) {
	withoutGPU(t)
	megaAOTKernels := func(cacheDir string) string {
		return filepath.Join(cacheDir, constants.TorchCompileDir, torchAOTCompileDirName, megaAOTHash,
			"inductor_cache", "triton", "0", "QW3J5Y2L")
	}
	tests := []struct {
		name     string
		build    func(t *testing.T, cacheDir string) string
		backend  string
		arch     any
		warpSize int
		want     SummaryTargetInfo
	}{
		{
			name: "mega-AOT bundle, CUDA",
			build: func(t *testing.T, cacheDir string) string {
				newMegaAOTCache(t, cacheDir, []string{testRank00, "rank_1_0"})
				return megaAOTKernels(cacheDir)
			},
			backend: "cuda", arch: 120, warpSize: 32,
			want: SummaryTargetInfo{Backend: CUDABackend, Arch: "sm_120", WarpSize: 32},
		},
		{
			name: "mega-AOT bundle, ROCm",
			build: func(t *testing.T, cacheDir string) string {
				newMegaAOTCache(t, cacheDir, []string{testRank00})
				return megaAOTKernels(cacheDir)
			},
			backend: "hip", arch: "gfx942", warpSize: 64,
			want: SummaryTargetInfo{Backend: HIPBackend, Arch: "gfx942", WarpSize: 64},
		},
		{
			// The webhook sets TRITON_CACHE_DIR, so torch and vLLM keep all Triton kernels there.
			name: "mega-AOT bundle, kernels in the folder of TRITON_CACHE_DIR",
			build: func(t *testing.T, cacheDir string) string {
				newMegaAOTCache(t, cacheDir, []string{testRank00})
				writeTestFile(t, filepath.Join(cacheDir, "modelinfos", "model.json"), []byte(`{"hash":"5d41402a","modelinfo":{}}`))
				return filepath.Join(cacheDir, "triton", "QW3J5Y2L")
			},
			backend: "cuda", arch: 120, warpSize: 32,
			want: SummaryTargetInfo{Backend: CUDABackend, Arch: "sm_120", WarpSize: 32},
		},
		{
			name: "mega-AOT bundle, next to the kernels of Humming and FlashAttention 4",
			build: func(t *testing.T, cacheDir string) string {
				newMegaAOTCache(t, cacheDir, []string{testRank00})
				writeTestFile(t, filepath.Join(cacheDir, "humming", "0af5", "kernel.cubin"), []byte(elfFile))
				writeTestFile(t, filepath.Join(cacheDir, "humming", "0af5", "cmdline.json"), []byte(`["nvrtc_compile","--input"]`))
				writeTestFile(t, filepath.Join(cacheDir, "flashattention", "9d3c", "FlashAttentionForwardSm100", "1b7e.o"), []byte(elfFile))
				return filepath.Join(cacheDir, "triton", "QW3J5Y2L")
			},
			backend: "cuda", arch: 100, warpSize: 32,
			want: SummaryTargetInfo{Backend: CUDABackend, Arch: "sm_100", WarpSize: 32},
		},
		{
			name:    "per-piecewise binary cache keeps the CUDA version of its environment",
			build:   newBinaryCache,
			backend: "cuda", arch: 89, warpSize: 32,
			want: SummaryTargetInfo{Backend: CUDABackend, Arch: "sm_89", WarpSize: 32, CUDAVersion: "12.9"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			writeTritonKernel(t, tc.build(t, cacheDir), tc.backend, tc.arch, tc.warpSize)

			vllmCache := DetectVLLMCache(cacheDir)
			assert.Equal(t, []SummaryTargetInfo{tc.want}, summaryTargets(t, vllmCache))
			assert.Len(t, vllmCache.compiledKernels, 1, "only Triton's files are its kernels")
		})
	}
}

// Without a GPU and without Triton kernels, nothing says which architecture the cache is for: the
// summary says so rather than naming one.
func TestVLLMCacheSummary_WithoutGPUOrKernelsTheArchIsUnknown(t *testing.T) {
	withoutGPU(t)
	for name, build := range map[string]func(t *testing.T, cacheDir string){
		"mega-AOT bundle": func(t *testing.T, cacheDir string) {
			newMegaAOTCache(t, cacheDir, []string{testRank00})
		},
		"per-piecewise binary cache": func(t *testing.T, cacheDir string) { newBinaryCache(t, cacheDir) },
	} {
		t.Run(name, func(t *testing.T) {
			cacheDir := t.TempDir()
			build(t, cacheDir)

			targets := summaryTargets(t, DetectVLLMCache(cacheDir))
			if assert.Len(t, targets, 1) {
				assert.Equal(t, CUDABackend, targets[0].Backend)
				assert.Equal(t, "unknown", targets[0].Arch)
			}
		})
	}
}
