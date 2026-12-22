/*
Copyright 2024 The KServe Authors.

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
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type FileSystemInterface interface {
	// removeModel removes the folder of a model. What it cannot remove is left in the staging folder
	// of removedModel, so that it passes neither for the model nor for a download of it.
	removeModel(modelName string) error
	hasModelFolder(modelName string) (bool, error)
	getModelFolders() ([]os.DirEntry, error)
	ensureModelRootFolderExists() error
	// prepareStaging creates the empty staging folder of a model, where its download writes, and
	// removes what an earlier download left there.
	prepareStaging(modelName string) error
	// hasStagedModel reports whether the staging folder of a model exists.
	hasStagedModel(modelName string) (bool, error)
	// publishModel moves a finished download from its staging folder to the model's folder, which
	// workloads mount, in one rename. It replaces a folder that is there.
	publishModel(modelName string) error
	// getStagedFolders lists the staging folders.
	getStagedFolders() ([]os.DirEntry, error)
	// removeStaged removes the staging folder of a model.
	removeStaged(modelName string) error
	// stagedProgress returns a fingerprint of what the download of a model wrote to its staging
	// folder so far. Every write changes it.
	stagedProgress(modelName string) (stagedProgress, error)
}

// stagedProgress is a fingerprint of a staging folder. A download that writes, creates or renames
// a file changes it, even one that writes into a file it created at its full size.
type stagedProgress struct {
	entries int
	// allocated is the space its files take on the disk.
	allocated int64
	// newest is the newest modification time in it.
	newest time.Time
}

// stagingFolder is the folder, next to the models folder, where downloads write until they finish.
// Workloads mount only the models folder, so they never see a model that is half downloaded.
const stagingFolder = ".partial"

// removedModel returns the name of the staging folder in which a model is removed.
func removedModel(modelName string) string {
	return modelName + ".deleted"
}

type FileSystemHelper struct {
	modelsRootFolder  string
	stagingRootFolder string
}

func NewFileSystemHelper(modelsRootFolder string) *FileSystemHelper {
	return &FileSystemHelper{
		modelsRootFolder:  modelsRootFolder,
		stagingRootFolder: filepath.Join(filepath.Dir(modelsRootFolder), stagingFolder),
	}
}

// should be used only in this struct
func getModelFolder(rootFolderName string, modelName string) string {
	return filepath.Join(rootFolderName, modelName)
}

func (f *FileSystemHelper) removeModel(modelName string) error {
	folder := getModelFolder(f.modelsRootFolder, modelName)
	// An empty folder may belong to root, when the kubelet made it, and only its owner can move it.
	if err := os.Remove(folder); err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	removed := getModelFolder(f.stagingRootFolder, removedModel(modelName))
	if err := os.RemoveAll(removed); err != nil {
		return err
	}
	if _, err := f.ensureStagingRootFolderExists(); err != nil {
		return err
	}
	if err := os.Rename(folder, removed); err != nil {
		return err
	}
	return os.RemoveAll(removed)
}

func (f *FileSystemHelper) getModelFolders() ([]os.DirEntry, error) {
	entries, err := os.ReadDir(f.modelsRootFolder)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return entries, nil
}

func (f *FileSystemHelper) hasModelFolder(modelName string) (bool, error) {
	folder := getModelFolder(f.modelsRootFolder, modelName)
	_, err := os.ReadDir(folder)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func (f *FileSystemHelper) ensureModelRootFolderExists() error {
	// If the folder already exists, this will do nothing
	if err := os.MkdirAll(f.modelsRootFolder, os.ModePerm); err != nil { //nolint:gosec // G301: local model cache must be readable by model server running as a different UID
		return err
	}
	return nil
}

// prepareStaging creates the staging folder with the permissions of the cache root, as the kubelet
// would for a subPath, but owned by the node agent, which can then rename it.
func (f *FileSystemHelper) prepareStaging(modelName string) error {
	folder := getModelFolder(f.stagingRootFolder, modelName)
	if err := os.RemoveAll(folder); err != nil {
		return err
	}
	perm, err := f.ensureStagingRootFolderExists()
	if err != nil {
		return err
	}
	return makeFolder(folder, perm)
}

// ensureStagingRootFolderExists creates the folder of the staging folders with the permissions of
// the cache root, and returns those.
func (f *FileSystemHelper) ensureStagingRootFolderExists() (fs.FileMode, error) {
	info, err := os.Stat(filepath.Dir(f.modelsRootFolder))
	if err != nil {
		return 0, err
	}
	perm := info.Mode().Perm()
	return perm, makeFolder(f.stagingRootFolder, perm)
}

// makeFolder creates a folder, if it is not there, and sets its permissions, of which the umask may
// take some.
func makeFolder(folder string, perm fs.FileMode) error {
	if err := os.Mkdir(folder, perm); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return os.Chmod(folder, perm)
}

func (f *FileSystemHelper) hasStagedModel(modelName string) (bool, error) {
	_, err := os.Stat(getModelFolder(f.stagingRootFolder, modelName))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (f *FileSystemHelper) publishModel(modelName string) error {
	target := getModelFolder(f.modelsRootFolder, modelName)
	if err := os.RemoveAll(target); err != nil {
		return err
	}
	if err := f.ensureModelRootFolderExists(); err != nil {
		return err
	}
	return os.Rename(getModelFolder(f.stagingRootFolder, modelName), target)
}

func (f *FileSystemHelper) getStagedFolders() ([]os.DirEntry, error) {
	entries, err := os.ReadDir(f.stagingRootFolder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return entries, err
}

func (f *FileSystemHelper) removeStaged(modelName string) error {
	return os.RemoveAll(getModelFolder(f.stagingRootFolder, modelName))
}

func (f *FileSystemHelper) stagedProgress(modelName string) (stagedProgress, error) {
	progress := stagedProgress{}
	err := filepath.WalkDir(getModelFolder(f.stagingRootFolder, modelName), func(_ string, entry fs.DirEntry, err error) error {
		if err == nil {
			var info fs.FileInfo
			if info, err = entry.Info(); err == nil {
				progress.entries++
				progress.allocated += allocatedBytes(info)
				if info.ModTime().After(progress.newest) {
					progress.newest = info.ModTime()
				}
			}
		}
		// A download renames and removes its temporary files as it goes.
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	return progress, err
}

// allocatedBytes returns the space that a file takes on the disk, or its size where the system does
// not tell.
func allocatedBytes(info fs.FileInfo) int64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(stat.Blocks) * 512 //nolint:unconvert // Blocks is int32 on some systems
	}
	return info.Size()
}
