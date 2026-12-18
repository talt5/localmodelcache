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
	"time"

	"github.com/stretchr/testify/require"
)

// pause makes the next change of a file later than the clock reading before it.
func pause() { time.Sleep(20 * time.Millisecond) }

// Records the root as it was at a time: the files that have not changed since, and their folders.
func TestCaptureRootsBeforeATime(t *testing.T) {
	root := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(content), 0o600))
	}
	write("old/kept.bin", "kept")
	write("old/rewritten.bin", "before")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "old", "empty"), 0o700))
	pause()
	since := time.Now()
	pause()
	write("old/rewritten.bin", "after")
	write("old/new/kernel.bin", "new")
	write("fresh/kernel.bin", "new")

	document, err := CaptureRoots([]RootOptions{{Source: root, ChangedBefore: since}})
	require.NoError(t, err)
	require.Equal(t, []string{"old"}, document.Roots[0].Directories, "only the folders of the files that were there")
	require.Len(t, document.Roots[0].Files, 1)
	require.Equal(t, "old/kept.bin", document.Roots[0].Files[0].Path)

	current, err := CaptureRoots([]RootOptions{{Source: root}})
	require.NoError(t, err)
	deltas, err := Compare(document, current)
	require.NoError(t, err)
	require.Len(t, deltas, 1)
	require.Equal(t, []string{"fresh", "old/empty", "old/new"}, deltas[0].AddedDirectories)
	require.Equal(t, []string{"fresh/kernel.bin", "old/new/kernel.bin", "old/rewritten.bin"}, deltas[0].ChangedFiles)
}

// A folder whose files all came after the time was not there.
func TestCaptureRootsBeforeATimeOfAnEmptyRoot(t *testing.T) {
	root := t.TempDir()
	since := time.Now()
	pause()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "torch_compile_cache", "hash"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "torch_compile_cache", "hash", "model"), []byte("m"), 0o600))

	document, err := CaptureRoots([]RootOptions{{Source: root, ChangedBefore: since}})
	require.NoError(t, err)
	require.Empty(t, document.Roots[0].Directories)
	require.Empty(t, document.Roots[0].Files)
}
