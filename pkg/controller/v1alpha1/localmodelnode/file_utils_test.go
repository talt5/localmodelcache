/*
Copyright 2023 The KServe Authors.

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

package localmodelnode

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestFileSystemHelper_hasModelFolder tests the hasModelFolder method.
func TestFileSystemHelper_hasModelFolder(t *testing.T) {
	// Create a temporary directory for testing
	tempDir := t.TempDir()
	helper := NewFileSystemHelper(tempDir)

	// Case 1: Model folder does not exist
	exists, err := helper.hasModelFolder("nonexistent-model")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if exists {
		t.Errorf("expected model folder to not exist, got exists=true")
	}

	// Case 2: Model folder exists
	modelName := "test-model"
	modelPath := filepath.Join(tempDir, modelName)
	if err := os.Mkdir(modelPath, 0o755); err != nil { //nolint:gosec // test directory permissions are not security-sensitive
		t.Fatalf("failed to create model folder: %v", err)
	}
	exists, err = helper.hasModelFolder(modelName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !exists {
		t.Errorf("expected model folder to exist, got exists=false")
	}

	// Case 3: Error other than not-exist (simulate permission denied)
	// Remove permission from the root folder
	if err := os.Chmod(tempDir, 0o000); err != nil {
		t.Fatalf("failed to chmod tempDir: %v", err)
	}
	defer os.Chmod(tempDir, 0o755) //nolint

	_, err = helper.hasModelFolder("any-model")
	if err == nil {
		t.Errorf("expected error due to permission denied, got nil")
	}
}

func TestFileSystemHelper_removeModel(t *testing.T) {
	tempDir := t.TempDir()
	helper := NewFileSystemHelper(tempDir)

	// Case 1: Remove non-existent model folder (should not error)
	err := helper.removeModel("nonexistent-model")
	if err != nil {
		t.Errorf("expected no error when removing non-existent model, got: %v", err)
	}

	// Case 2: Remove existing model folder
	modelName := "test-model"
	modelPath := filepath.Join(tempDir, modelName)
	if err := os.Mkdir(modelPath, 0o755); err != nil { //nolint:gosec // test directory permissions are not security-sensitive
		t.Fatalf("failed to create model folder: %v", err)
	}
	// Create a file inside the model folder
	filePath := filepath.Join(modelPath, "file.txt")
	if err := os.WriteFile(filePath, []byte("data"), 0o644); err != nil { //nolint
		t.Fatalf("failed to create file in model folder: %v", err)
	}
	err = helper.removeModel(modelName)
	if err != nil {
		t.Errorf("expected no error when removing existing model, got: %v", err)
	}
	// Ensure the folder is gone
	_, statErr := os.Stat(modelPath)
	if !os.IsNotExist(statErr) {
		t.Errorf("expected model folder to be removed, statErr: %v", statErr)
	}

	// Case 3: Remove model folder when lacking permissions
	permModel := "perm-model"
	permModelPath := filepath.Join(tempDir, permModel)
	if err := os.Mkdir(permModelPath, 0o755); err != nil { //nolint:gosec // test directory permissions are not security-sensitive
		t.Fatalf("failed to create perm-model folder: %v", err)
	}
	// Remove write permission from parent dir
	if err := os.Chmod(tempDir, 0o555); err != nil { //nolint
		t.Fatalf("failed to chmod tempDir: %v", err)
	}
	defer os.Chmod(tempDir, 0o755) //nolint
	err = helper.removeModel(permModel)
	if err == nil {
		t.Errorf("expected error due to permission denied, got nil")
	}
}

// A model folder is taken for a complete model, so a deletion that fails halfway must not leave one.
func TestFileSystemHelper_removeModelHalfway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root deletes everything")
	}
	root := t.TempDir()
	helper := NewFileSystemHelper(filepath.Join(root, "models"))
	locked := filepath.Join(root, "models", "model", "locked")
	require.NoError(t, os.MkdirAll(locked, 0o750))
	for _, file := range []string{filepath.Join(root, "models", "model", "config.json"), filepath.Join(locked, "weights")} {
		require.NoError(t, os.WriteFile(file, []byte("data"), 0o600))
	}
	require.NoError(t, os.Chmod(locked, 0o500)) //nolint:gosec // its files cannot be deleted
	require.Error(t, helper.removeModel("model"))
	found, err := helper.hasModelFolder("model")
	require.NoError(t, err)
	require.False(t, found, "what is left would pass for the model")
	staged, err := helper.hasStagedModel("model")
	require.NoError(t, err)
	require.False(t, staged, "what is left would pass for a finished download")
	entries, err := helper.getStagedFolders()
	require.NoError(t, err)
	require.Len(t, entries, 1, "the agent deletes the staging folders that it does not know, so it tries again")
	require.Error(t, helper.removeStaged(entries[0].Name()))

	// The model was downloaded again, and stays complete while the rest of the old one is there.
	require.NoError(t, os.Mkdir(filepath.Join(root, "models", "model"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(root, "models", "model", "config.json"), []byte("data"), 0o600))
	require.Error(t, helper.removeModel("model"))
	require.FileExists(t, filepath.Join(root, "models", "model", "config.json"))

	require.NoError(t, os.Chmod(filepath.Join(root, stagingFolder, entries[0].Name(), "locked"), 0o700)) //nolint:gosec // a folder of the test
	require.NoError(t, helper.removeModel("model"))
	entries, err = helper.getStagedFolders()
	require.NoError(t, err)
	require.Empty(t, entries)
	require.NoDirExists(t, filepath.Join(root, "models", "model"))
}

// The kubelet made the folder of a model for a Pod that mounted it too early, in earlier releases.
func TestFileSystemHelper_removeModelThatItCannotMove(t *testing.T) {
	root := t.TempDir()
	helper := NewFileSystemHelper(filepath.Join(root, "models"))
	folder := filepath.Join(root, "models", "model")
	require.NoError(t, os.MkdirAll(folder, 0o750))
	require.NoError(t, os.Chmod(folder, 0o500)) //nolint:gosec // as a folder of another owner
	require.NoError(t, helper.removeModel("model"))
	require.NoDirExists(t, folder)
}

func TestFileSystemHelper_ensureModelRootFolderExists(t *testing.T) {
	// Case 1: Folder does not exist, should be created
	tempDir := t.TempDir()
	modelsRoot := filepath.Join(tempDir, "models")
	helper := NewFileSystemHelper(modelsRoot)

	err := helper.ensureModelRootFolderExists()
	if err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
	info, statErr := os.Stat(modelsRoot)
	if statErr != nil {
		t.Fatalf("expected modelsRoot folder to exist, statErr: %v", statErr)
	}
	if !info.IsDir() {
		t.Errorf("expected modelsRoot to be a directory")
	}

	// Case 2: Folder already exists, should not error
	err = helper.ensureModelRootFolderExists()
	if err != nil {
		t.Errorf("expected no error when folder already exists, got: %v", err)
	}

	// Case 3: Parent directory is not writable (simulate permission denied)
	permDir := filepath.Join(tempDir, "perm")
	if err := os.Mkdir(permDir, 0o555); err != nil { //nolint:gosec // intentionally restrictive permissions for test
		t.Fatalf("failed to create permDir: %v", err)
	}
	defer os.Chmod(permDir, 0o755) //nolint
	unwritableRoot := filepath.Join(permDir, "models")
	helper2 := NewFileSystemHelper(unwritableRoot)
	err = helper2.ensureModelRootFolderExists()
	if err == nil {
		t.Errorf("expected error due to permission denied, got nil")
	}
}

// TestFileSystemHelper_staging downloads into a staging folder and moves it into place.
func TestFileSystemHelper_staging(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0o775); err != nil { //nolint:gosec // test directory permissions are not security-sensitive
		t.Fatalf("chmod root: %v", err)
	}
	helper := NewFileSystemHelper(filepath.Join(root, "models"))
	staging := filepath.Join(root, ".partial", "model")

	if err := helper.prepareStaging("model"); err != nil {
		t.Fatalf("prepareStaging() error = %v", err)
	}
	info, err := os.Stat(staging)
	if err != nil {
		t.Fatalf("stat staging folder: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o775 {
		t.Errorf("staging folder permissions = %o, want those of the cache root, 775", got)
	}
	if err := os.WriteFile(filepath.Join(staging, "left-over"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := helper.prepareStaging("model"); err != nil {
		t.Fatalf("prepareStaging() again error = %v", err)
	}
	if entries, _ := os.ReadDir(staging); len(entries) != 0 {
		t.Errorf("staging folder = %v, want it emptied of what an earlier download left", entries)
	}

	staged, err := helper.hasStagedModel("model")
	if err != nil || !staged {
		t.Fatalf("hasStagedModel() = %v, %v, want true", staged, err)
	}
	if entries, err := helper.getStagedFolders(); err != nil || len(entries) != 1 || entries[0].Name() != "model" {
		t.Fatalf("getStagedFolders() = %v, %v, want the model", entries, err)
	}

	// An incomplete copy of the model is replaced.
	if err := os.MkdirAll(filepath.Join(root, "models", "model", "old"), 0o755); err != nil { //nolint:gosec // test directory permissions are not security-sensitive
		t.Fatalf("create old folder: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staging, "weights"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if err := helper.publishModel("model"); err != nil {
		t.Fatalf("publishModel() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "models", "model", "weights")); err != nil {
		t.Errorf("published model: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "models", "model", "old")); !os.IsNotExist(err) {
		t.Errorf("the old copy is still there: %v", err)
	}
	if staged, _ := helper.hasStagedModel("model"); staged {
		t.Errorf("the staging folder is still there")
	}

	if err := helper.prepareStaging("other"); err != nil {
		t.Fatalf("prepareStaging() error = %v", err)
	}
	if err := helper.removeStaged("other"); err != nil {
		t.Fatalf("removeStaged() error = %v", err)
	}
	if entries, err := helper.getStagedFolders(); err != nil || len(entries) != 0 {
		t.Fatalf("getStagedFolders() = %v, %v, want none", entries, err)
	}
	if entries, err := NewFileSystemHelper(filepath.Join(t.TempDir(), "models")).getStagedFolders(); err != nil || entries != nil {
		t.Fatalf("getStagedFolders() without a staging folder = %v, %v", entries, err)
	}
}
