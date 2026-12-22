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
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	logging "github.com/sirupsen/logrus"
)

// kernelSignatures start the files that compilers of kernels write, whatever library calls them.
// capture-entrypoint.py has the same list, for its check.
var kernelSignatures = [][]byte{
	[]byte("\x7fELF"),                  // shared libraries, cubins and AMD's code objects
	[]byte("\x50\xed\x55\xba"),         // NVIDIA's fat binaries
	[]byte("__CLANG_OFFLOAD_BUNDLE__"), // AMD's fat binaries
	[]byte("ML\xef\x52"),               // MLIR bytecode, which CuTeDSL keeps
}

// longestKernelSignature is the length of the longest of them.
const longestKernelSignature = 24

// KernelFolder counts the compiled files in a folder of a cache.
type KernelFolder struct {
	Folder string
	Files  int
}

// DetectKernelFiles recognizes a cache by the compiled files in it, whatever library made them. vLLM
// runs models such as DeepSeek V4.1 without torch.compile: all of their kernels are in the caches of
// TileLang, DeepGEMM and other libraries, in folders of vLLM's cache.
func DetectKernelFiles(cacheDir string) *VLLMCache {
	folders, err := CountKernels(cacheDir)
	if err != nil {
		logging.WithError(err).Warnf("Error walking cache directory: %s", cacheDir)
		return nil
	}
	if len(folders) == 0 {
		return nil
	}
	count := 0
	for _, folder := range folders {
		count += folder.Files
	}
	return &VLLMCache{rootPath: cacheDir, count: count}
}

// CountKernels counts the compiled files in each folder of a cache, sorted by name. The webhook
// gives each library a folder of its own, so the names tell whose kernels they are.
func CountKernels(cacheDir string) ([]KernelFolder, error) {
	counts := map[string]int{}
	err := filepath.WalkDir(cacheDir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		compiled, err := isKernelFile(path)
		if err != nil || !compiled {
			return err
		}
		relative, err := filepath.Rel(cacheDir, path)
		if err != nil {
			return err
		}
		folder, _, nested := strings.Cut(filepath.ToSlash(relative), "/")
		if !nested {
			folder = "."
		}
		counts[folder]++
		return nil
	})
	if err != nil {
		return nil, err
	}
	folders := make([]KernelFolder, 0, len(counts))
	for folder, files := range counts {
		folders = append(folders, KernelFolder{Folder: folder, Files: files})
	}
	sort.Slice(folders, func(i, j int) bool { return folders[i].Folder < folders[j].Folder })
	return folders, nil
}

// maxDescribedFolders keeps a description short enough for the status of a capture.
const maxDescribedFolders = 20

// DescribeKernels lists folders with their numbers of compiled files, such as "tilelang 10, triton 28".
func DescribeKernels(folders []KernelFolder) string {
	names := make([]string, 0, len(folders))
	for index, folder := range folders {
		if index == maxDescribedFolders {
			names = append(names, fmt.Sprintf("and %d more folders", len(folders)-index))
			break
		}
		names = append(names, fmt.Sprintf("%s %d", folder.Folder, folder.Files))
	}
	return strings.Join(names, ", ")
}

// isKernelFile reports whether a file starts as a compiled kernel does.
func isKernelFile(path string) (bool, error) {
	file, err := os.Open(filepath.Clean(path))
	if err != nil {
		return false, err
	}
	defer file.Close()
	start := make([]byte, longestKernelSignature)
	read, err := io.ReadFull(file, start)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	for _, signature := range kernelSignatures {
		if bytes.HasPrefix(start[:read], signature) {
			return true, nil
		}
	}
	return false, nil
}
