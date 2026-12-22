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

package snapshot

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func writeCacheFile(t *testing.T, root, path string) {
	t.Helper()
	file := filepath.Join(root, filepath.FromSlash(path))
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o700))
	require.NoError(t, os.WriteFile(file, []byte("content"), 0o600))
}

// The log names each entry that the image leaves out, and says why.
func TestLeftOutSaysWhy(t *testing.T) {
	for name, test := range map[string]struct {
		mode   fs.FileMode
		reason string
	}{
		"kernel.bin":                 {0o600, ""},
		"torch_compile_cache":        {fs.ModeDir | 0o700, ""},
		"models.json":                {0o600, ""},
		".wh.kernel.bin":             {0o600, "starts with .wh."},
		".wh.torch_compile_cache":    {fs.ModeDir | 0o700, "starts with .wh."},
		"models--org--name":          {fs.ModeDir | 0o700, "Hugging Face"},
		"models--org--name.metadata": {0o600, ""},
		"latest":                     {fs.ModeSymlink | 0o777, "symbolic link"},
		"ipc.sock":                   {fs.ModeSocket | 0o600, "not a regular file"},
		"null":                       {fs.ModeDevice | fs.ModeCharDevice | 0o600, "not a regular file"},
		"paged_experts":              {fs.ModeDir | 0o700, "model data"},
		"ple":                        {fs.ModeDir | 0o700, "model data"},
		"model.safetensors":          {0o600, "model weights"},
		"model.gguf":                 {0o600, "model weights"},
		"deep_gemm":                  {fs.ModeDir | 0o700, ""},
		"nv":                         {fs.ModeDir | 0o700, ""},
		"tilelang":                   {fs.ModeDir | 0o700, ""},
		".triton":                    {fs.ModeDir | 0o700, ""},
		"kernel.cubin":               {0o600, ""},
		"template.o":                 {0o600, ""},
		"tmp3f1c.o":                  {0o600, ""},
		"kernel.tmpl":                {0o600, ""},
		".stagings":                  {fs.ModeDir | 0o700, ""},

		// What the libraries write before they rename it: TileLang, SGLang, Humming, FlashAttention,
		// QuACK, Triton and b12x.
		".staging":                 {fs.ModeDir | 0o700, "had not finished"},
		".staging-5f1c":            {fs.ModeDir | 0o700, "had not finished"},
		"sm100.tmp-5f1c":           {fs.ModeDir | 0o700, "had not finished"},
		".9d3c.tmp.o":              {0o600, "had not finished"},
		"kernel_tmp.cubin":         {0o600, "had not finished"},
		".9d3c.41.tmp.o":           {0o600, "had not finished"},
		"9d3c.o.tmp.41":            {0o600, "had not finished"},
		"launcher.so.tmp.pid_41_7": {0o600, "had not finished"},
		".9d3c.json.x7a.tmp":       {0o600, "had not finished"},
	} {
		t.Run(name, func(t *testing.T) {
			entries, err := fs.ReadDir(fstest.MapFS{name: {Mode: test.mode}}, ".")
			require.NoError(t, err)
			require.Len(t, entries, 1)
			if test.reason == "" {
				require.Empty(t, LeftOut(name, entries[0]))
				return
			}
			require.Contains(t, LeftOut(name, entries[0]), test.reason)
		})
	}
}

// SGLang keeps data next to its kernels in SGLANG_CACHE_DIR: the experts that paged experts keep on
// disk, the weights that the Run:ai model streamer downloads, and the tables of per-layer
// embeddings. Each can take gigabytes, and SGLANG_CACHE_DIR can be any folder of the cache path, so
// the capture leaves out folders of these names at any depth, and model weights anywhere.
func TestLeftOutModelData(t *testing.T) {
	for _, test := range []struct {
		relative string
		dir      bool
		leftOut  string
	}{
		{relative: "sglang/paged_experts", dir: true, leftOut: "model data"},
		{relative: "sglang/model_streamer", dir: true, leftOut: "model data"},
		{relative: "sglang/ple", dir: true, leftOut: "model data"},
		{relative: "sglang/ple/", dir: true, leftOut: "model data"},
		{relative: "paged_experts", dir: true, leftOut: "model data"},
		{relative: "cache/sglang-1.0/model_streamer", dir: true, leftOut: "model data"},
		{relative: "sglang/deep_gemm/ple", dir: true, leftOut: "model data"},
		{relative: "model_streamer/model-00001-of-00002.safetensors", leftOut: "model weights"},
		{relative: "weights/Model.SafeTensors", leftOut: "model weights"},
		{relative: "qwen3-0.6b-q4_k_m.gguf", leftOut: "model weights"},
		{relative: "GGUF/model.GGUF", leftOut: "model weights"},
		// The index of the weights is small.
		{relative: "model.safetensors.index.json"},
		// SGLang's kernels.
		{relative: "sglang", dir: true},
		{relative: "sglang/deep_gemm", dir: true},
		{relative: "sglang/triton", dir: true},
		{relative: "sglang/cute_aot", dir: true},
		{relative: "sglang/rust_extensions", dir: true},
		{relative: "torch_compile_cache/simple", dir: true},
		// Files of these names are not folders of data, and folders are not weights.
		{relative: "sglang/ple"},
		{relative: "paged_experts"},
		{relative: "weights.safetensors", dir: true},
	} {
		t.Run(test.relative, func(t *testing.T) {
			mode := fs.FileMode(0o600)
			if test.dir {
				mode = fs.ModeDir | 0o700
			}
			name := path.Base(path.Clean(test.relative))
			entries, err := fs.ReadDir(fstest.MapFS{name: {Mode: mode}}, ".")
			require.NoError(t, err)
			reason := LeftOut(test.relative, entries[0])
			if test.leftOut != "" {
				require.Contains(t, reason, test.leftOut)
				return
			}
			require.Empty(t, reason)
		})
	}
}

// A snapshot lists only what the image will hold, so that an entry that the image leaves out
// never counts as a change of the cache.
func TestCaptureLeavesOutWhatTheImageCannotHold(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{
		"torch_compile_cache/hash/kernel.bin",
		"torch_compile_cache/hash/.wh.kernel.bin",
		".wh..wh..opq",
		".wh.directory/kernel.bin",
		"huggingface/hub/version.txt",
		"hf/hub/models--org--name/blobs/weights",
		"hf/hub/.locks/models--org--name/weights.lock",
		"hf/datasets/datasets--org--name/data",
		"hf/spaces--org--name/app.py",
		"sglang/deep_gemm/kernel.cubin",
		"sglang/paged_experts/layer_0.bin",
		"sglang/model_streamer/0123456789abcdef/model.safetensors",
		"sglang/ple/table.bin",
	} {
		writeCacheFile(t, root, path)
	}
	require.NoError(t, os.Symlink("hash", filepath.Join(root, "torch_compile_cache", "latest")))
	require.NoError(t, os.Symlink("kernel.bin", filepath.Join(root, "torch_compile_cache", "hash", "link")))
	require.NoError(t, syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600))

	document, err := Capture([]string{root})
	require.NoError(t, err)
	require.Len(t, document.Roots, 1)
	require.Equal(t, []string{
		"hf", "hf/datasets", "hf/hub", "hf/hub/.locks", "sglang", "sglang/deep_gemm", "torch_compile_cache", "torch_compile_cache/hash",
	}, document.Roots[0].Directories)
	paths := make([]string, 0, len(document.Roots[0].Files))
	for _, file := range document.Roots[0].Files {
		paths = append(paths, file.Path)
	}
	require.Equal(t, []string{"sglang/deep_gemm/kernel.cubin", "torch_compile_cache/hash/kernel.bin"}, paths)
}

// A runtime appends to its logs, and creates and deletes temporary files, while the capture reads
// its cache.
func TestCaptureSurvivesARuntimeThatWrites(t *testing.T) {
	root := t.TempDir()
	writeCacheFile(t, root, "torch_compile_cache/hash/kernel.bin")
	log, err := os.OpenFile(filepath.Clean(filepath.Join(root, "runtime.log")), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	require.NoError(t, err)

	stop := make(chan struct{})
	var writers sync.WaitGroup
	defer func() {
		close(stop)
		writers.Wait()
		require.NoError(t, log.Close())
	}()
	repeat := func(write func()) {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for {
				select {
				case <-stop:
					return
				default:
					write()
				}
			}
		}()
	}
	line := make([]byte, 4096)
	written := 0
	repeat(func() {
		// A log is rotated, so it shrinks as well. This one must not fill the disk either.
		if written += len(line); written > 1<<20 {
			written = 0
			_ = log.Truncate(0)
		}
		_, _ = log.Write(line)
	})
	temporary := filepath.Join(root, "torch_compile_cache", "tmp")
	repeat(func() {
		_ = os.MkdirAll(filepath.Join(temporary, "a", "b"), 0o700)
		_ = os.WriteFile(filepath.Join(temporary, "a", "b", "file"), line, 0o600)
		_ = os.RemoveAll(temporary)
	})

	for range 200 {
		document, err := Capture([]string{root})
		require.NoError(t, err)
		require.NoError(t, Validate(document))
		require.Contains(t, document.Roots[0].Directories, "torch_compile_cache/hash")
	}
}
