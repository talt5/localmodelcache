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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// A directory that the runtime keeps to itself is left out of the snapshot, as of the image.
func TestCaptureSkipsUnreadableDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every directory")
	}
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "nv", "ComputeCache"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "torch_compile_cache", "hash"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "torch_compile_cache", "hash", "kernel.bin"), []byte("kernel"), 0o600))
	require.NoError(t, os.Chmod(filepath.Join(root, "nv"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "nv"), 0o700) }) // #nosec G302 -- lets the test remove its directory

	document, err := Capture([]string{root})
	require.NoError(t, err)
	require.Len(t, document.Roots, 1)
	require.NotContains(t, document.Roots[0].Directories, "nv/ComputeCache")
	require.Contains(t, document.Roots[0].Directories, "torch_compile_cache/hash")
}
