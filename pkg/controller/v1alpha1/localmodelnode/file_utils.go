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
)

type FileSystemInterface interface {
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
}

// stagingFolder is the folder, next to the models folder, where downloads write until they finish.
// Workloads mount only the models folder, so they never see a model that is half downloaded.
const stagingFolder = ".partial"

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
	path := getModelFolder(f.modelsRootFolder, modelName)
	return os.RemoveAll(path)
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
	info, err := os.Stat(filepath.Dir(f.modelsRootFolder))
	if err != nil {
		return err
	}
	perm := info.Mode().Perm()
	folder := getModelFolder(f.stagingRootFolder, modelName)
	if err := os.RemoveAll(folder); err != nil {
		return err
	}
	for _, dir := range []string{f.stagingRootFolder, folder} {
		if err := os.Mkdir(dir, perm); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		// The umask may have taken some of the permissions.
		if err := os.Chmod(dir, perm); err != nil {
			return err
		}
	}
	return nil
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
