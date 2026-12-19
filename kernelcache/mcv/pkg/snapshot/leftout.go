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
	"errors"
	"io/fs"
	"path"
	"path/filepath"
	"strings"

	logging "github.com/sirupsen/logrus"
)

// whiteoutPrefix starts the names with which an image layer deletes files of the layers below it.
const whiteoutPrefix = ".wh."

// LeftOut says why a capture leaves an entry out of a cache, or returns "" for an entry that it
// takes. relative is the entry's path in the cache, with slashes. The snapshot and the image both
// ask it, so that they agree on what a cache holds. One such entry must not cost the runtime its
// whole cache.
func LeftOut(relative string, entry fs.DirEntry) string {
	switch {
	case strings.HasPrefix(entry.Name(), whiteoutPrefix):
		return "an image layer cannot hold a name that starts with " + whiteoutPrefix
	case entry.IsDir() && isDownload(entry.Name()):
		return "it holds downloads of Hugging Face, not kernels"
	case entry.IsDir() && isSGLangData(relative):
		return "it holds data of SGLang, not kernels"
	case entry.Type()&fs.ModeSymlink != 0:
		return "it is a symbolic link"
	case !entry.IsDir() && !entry.Type().IsRegular():
		return "it is not a regular file"
	}
	return ""
}

// isDownload recognizes the directories of Hugging Face's cache. When HF_HOME is below the cache
// path, the image would hold the model as well.
func isDownload(directory string) bool {
	return directory == "huggingface" || strings.HasPrefix(directory, "models--") ||
		strings.HasPrefix(directory, "datasets--") || strings.HasPrefix(directory, "spaces--")
}

// sglangData are the folders of SGLANG_CACHE_DIR that hold data rather than kernels: the experts
// that paged experts keep on disk, the weights that the Run:ai model streamer downloads, and the
// file-backed tables of Qwen4's per-layer embeddings. Each can take gigabytes.
var sglangData = []string{"paged_experts", "model_streamer", "ple"}

// isSGLangData recognizes the data folders of SGLang's cache in the sglang folder of the cache path,
// where the kernel cache points SGLANG_CACHE_DIR. The same names elsewhere are not SGLang's.
func isSGLangData(relative string) bool {
	parent, name := path.Split(path.Clean(relative))
	if parent != "sglang/" {
		return false
	}
	for _, data := range sglangData {
		if name == data {
			return true
		}
	}
	return false
}

// SkipDirectory leaves out a directory that the walk of a cache could not list, and returns the
// error if it stops the walk. A runtime can keep a directory to itself: the CUDA driver makes its
// JIT cache private to the user that the runtime runs as. It can also delete one meanwhile.
func SkipDirectory(relative string, entry fs.DirEntry, walkErr error) error {
	if relative == "." || entry == nil || !entry.IsDir() {
		return walkErr
	}
	switch {
	case errors.Is(walkErr, fs.ErrPermission):
		logging.Warnf("Skipping cache directory the capture cannot read: %s", filepath.ToSlash(relative))
		return fs.SkipDir
	case errors.Is(walkErr, fs.ErrNotExist):
		return fs.SkipDir
	}
	return walkErr
}
