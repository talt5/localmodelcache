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

package cache

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/constants"
)

const (
	elfFile          = "\x7fELF\x02\x01\x01"
	tritonKernelJSON = `{"hash":"abc","target":{"backend":"cuda","arch":100,"warp_size":32},"name":"k","num_warps":4}`
)

// writeCache writes files, by their paths, below a new folder.
func writeCache(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		file := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	return root
}

// vLLM runs a model such as DeepSeek V4.1 without torch.compile, so its cache has no
// torch_compile_cache. The capture must take the kernels of the libraries all the same.
func TestDetectCachesWithoutTorchCompile(t *testing.T) {
	tileLang := "tilelang/0.1.12/linux-x86_64/kernels/353120df/"
	metadata := map[string]string{
		"modelinfos/model.json":             "{}",
		"startup_plan/startup_plan_1.json":  "{}",
		"nv/ComputeCache/index":             "jit",
		tileLang + "params.pkl":             "\x80\x05",
		tileLang + "device_kernel.cu":       "__global__ void kernel() {}",
		"flashinfer/autotune/managed.jsonl": "{}",
	}
	for name, test := range map[string]struct {
		files map[string]string
		want  []string
	}{
		"metadata only":        {nil, nil},
		"TileLang":             {map[string]string{tileLang + "executable.so": elfFile}, []string{constants.VLLM}},
		"DeepGEMM":             {map[string]string{"deep_gemm/cache/kernel.1/kernel.cubin": elfFile}, []string{constants.VLLM}},
		"a library of its own": {map[string]string{".newlib/a/b/c": elfFile}, []string{constants.VLLM}},
		"CuTeDSL":              {map[string]string{"cutedsl/cute_dsl_1.mlir": "ML\xefR\x0d"}, []string{constants.VLLM}},
		"NVIDIA fat binary":    {map[string]string{"x/kernel.fatbin": "\x50\xed\x55\xba\x01\x00"}, []string{constants.VLLM}},
		"AMD fat binary":       {map[string]string{"x/kernel.hipfb": "__CLANG_OFFLOAD_BUNDLE__\x00"}, []string{constants.VLLM}},
		"Triton under TRITON_CACHE_DIR": {map[string]string{
			"triton/ABC/__grp__k.json": `{"k.cubin":"/x"}`,
			"triton/ABC/k.json":        tritonKernelJSON,
			"triton/ABC/k.cubin":       elfFile,
			tileLang + "executable.so": elfFile,
		}, []string{constants.Triton}},
		"Triton under TRITON_HOME": {map[string]string{
			"triton/.triton/cache/ABC/__grp__k.json": `{"k.cubin":"/x"}`,
			"triton/.triton/cache/ABC/k.json":        tritonKernelJSON,
			"triton/.triton/cache/ABC/k.cubin":       elfFile,
			tileLang + "executable.so":               elfFile,
		}, []string{constants.Triton}},
	} {
		t.Run(name, func(t *testing.T) {
			files := map[string]string{}
			for _, part := range []map[string]string{metadata, test.files} {
				for file, content := range part {
					files[file] = content
				}
			}
			caches := DetectCaches(writeCache(t, files))
			if test.want == nil {
				require.Empty(t, caches)
				return
			}
			require.Equal(t, test.want, CacheTypes(caches))
			manifestTag, cacheTag, err := GetTagsFromCaches(caches)
			require.NoError(t, err)
			require.NotEmpty(t, manifestTag)
			require.NotEmpty(t, cacheTag)
			require.Positive(t, caches[0].EntryCount())
		})
	}
}

func TestCountKernels(t *testing.T) {
	folders, err := CountKernels(writeCache(t, map[string]string{
		"tilelang/a/executable.so":         elfFile,
		"tilelang/cuda-binaries/a.cubin":   elfFile,
		"flashattention/5f/fwd/a.o":        elfFile,
		"flashattention/5f/fwd/a.lock":     "",
		"humming/5f/kernel.cubin":          elfFile,
		"humming/5f/kernel.cu":             "#include <humming/kernel/humming.cuh>",
		"triton/.triton/cache/K/k.cubin":   elfFile,
		"triton/.triton/cache/K/k.json":    tritonKernelJSON,
		"modelinfos/m.json":                "{}",
		"empty":                            "",
		"short":                            "\x7f",
		"kernel.so":                        elfFile,
		"torch_compile_cache/a/k/kernel.o": elfFile,
	}))
	require.NoError(t, err)
	require.Equal(t, ". 1, flashattention 1, humming 1, tilelang 2, torch_compile_cache 1, triton 1", DescribeKernels(folders))
	require.Empty(t, DescribeKernels(nil))
}

func TestDescribeKernelsStaysShort(t *testing.T) {
	folders := make([]KernelFolder, 25)
	for index := range folders {
		folders[index] = KernelFolder{Folder: fmt.Sprintf("f%d", index), Files: 1}
	}
	description := DescribeKernels(folders)
	require.Contains(t, description, "f19 1, and 5 more folders")
	require.NotContains(t, description, "f20")
}

// The capture looks for Triton's kernels in the whole cache, where other libraries keep JSON files too.
func TestCheckFirstKeyHashOfOtherLibraries(t *testing.T) {
	for name, tc := range map[string]struct {
		content string
		match   bool
		fails   bool
	}{
		"Triton's kernel":          {content: tritonKernelJSON, match: true},
		"vLLM's model info":        {content: `{"hash":"5d41402a","modelinfo":{}}`},
		"Humming's command":        {content: `["nvrtc_compile","--input"]`},
		"a kernel cut off":         {content: `{"hash":"5d41402a"`, fails: true},
		"a hash of another format": {content: `{"hash":["5d41402a"]}`, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "k.json")
			writeTestFile(t, file, []byte(tc.content))
			match, err := checkFirstKeyHash(file)
			if match != tc.match || (err != nil) != tc.fails {
				t.Fatalf("checkFirstKeyHash() = %v, %v, want %v, an error: %v", match, err, tc.match, tc.fails)
			}
		})
	}
}
