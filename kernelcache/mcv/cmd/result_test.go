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

package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/kernelcache/mcv/pkg/imgbuild"
)

const runAsMCVEnv = "MCV_TEST_RUN_AS_MCV"

// The program ends with os.Exit, so tests of it run this binary again as mcv.
func TestMain(m *testing.M) {
	if os.Getenv(runAsMCVEnv) == "true" {
		main()
		os.Exit(exitNormal)
	}
	os.Exit(m.Run())
}

// runMCV returns the exit code of mcv, and the result file that it wrote.
func runMCV(t *testing.T, args ...string) (int, *imgbuild.CreateResult) {
	t.Helper()
	resultPath := filepath.Join(t.TempDir(), "result.json")
	command := exec.Command(os.Args[0], append(args, "--result", resultPath)...) // #nosec G204 G702 -- runs this test binary
	command.Env = append(os.Environ(), runAsMCVEnv+"=true")
	output, err := command.CombinedOutput()
	t.Logf("mcv %v: %v\n%s", args, err, output)
	code := 0
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		code = exit.ExitCode()
	} else {
		require.NoError(t, err)
	}
	data, err := os.ReadFile(filepath.Clean(resultPath))
	if errors.Is(err, os.ErrNotExist) {
		return code, nil
	}
	require.NoError(t, err)
	result := &imgbuild.CreateResult{}
	require.NoError(t, json.Unmarshal(data, result))
	return code, result
}

// The capture program copies the reason into the status of the KernelCacheCapture.
func TestMCVWritesWhyItFailed(t *testing.T) {
	cacheDir, snapshotPath := t.TempDir(), filepath.Join(t.TempDir(), "snapshot.json")
	create := []string{
		"--create", "--builder", "oci", "--image", "127.0.0.1:1/cache:test", "--dir", cacheDir,
		"--delta-from-snapshot", "--snapshot-file", snapshotPath,
	}

	code, result := runMCV(t, "--snapshot", "--dir", filepath.Join(cacheDir, "missing"), "--snapshot-file", snapshotPath)
	require.Equal(t, exitSnapshotError, code)
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, filepath.Join(cacheDir, "missing"))

	code, result = runMCV(t, create...)
	require.Equal(t, exitDeltaError, code)
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, snapshotPath)

	code, result = runMCV(t, "--snapshot", "--dir", cacheDir, "--snapshot-file", snapshotPath)
	require.Equal(t, exitNormal, code)
	require.Nil(t, result)

	code, result = runMCV(t, create...)
	require.Equal(t, exitNormal, code)
	require.Equal(t, imgbuild.CreateStateUnchanged, result.State)

	require.NoError(t, os.MkdirAll(filepath.Join(cacheDir, "modelinfos"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cacheDir, "modelinfos", "model.json"), []byte("{}"), 0o600))
	code, result = runMCV(t, create...)
	require.Equal(t, exitNoKernels, code)
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, "no compiled file among modelinfos")

	kernel := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", "0123456789abcdef0123456789abcdef", "rank_0_0", "model")
	require.NoError(t, os.MkdirAll(filepath.Dir(kernel), 0o700))
	require.NoError(t, os.WriteFile(kernel, []byte("kernel"), 0o600))
	code, result = runMCV(t, create...)
	require.Equal(t, exitDeltaError, code)
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, "127.0.0.1:1")

	code, result = runMCV(t, "--create", "--builder", "oci", "--image", "127.0.0.1:1/cache:test", "--dir", cacheDir)
	require.Equal(t, exitCreateError, code)
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, "127.0.0.1:1")

	code, result = runMCV(t, "--create", "--builder", "oci", "--image", "127.0.0.1:1/cache:test", "--dir", filepath.Join(cacheDir, "missing"))
	require.Equal(t, exitCreateError, code)
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, filepath.Join(cacheDir, "missing"))
}

// The capture images hold neither buildah nor docker. The user namespace for buildah cannot be
// created in most containers either, so the missing builder has to be reported first.
func TestMCVNamesTheBuilderToUseWhereNoneIsInstalled(t *testing.T) {
	t.Setenv("PATH", t.TempDir())

	code, result := runMCV(t, "--create", "--image", "localhost/cache:test", "--dir", t.TempDir())

	require.Equal(t, exitCreateError, code)
	require.NotNil(t, result)
	require.Contains(t, result.Message, "--builder oci")
}

// Packs only what changed after a time, which the controller takes from the Pod's start.
func TestMCVCapturesWhatChangedAfterATime(t *testing.T) {
	cacheDir := t.TempDir()
	old := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", "0123456789abcdef0123456789abcdef", "rank_0_0", "model")
	require.NoError(t, os.MkdirAll(filepath.Dir(old), 0o700))
	require.NoError(t, os.WriteFile(old, []byte("old"), 0o600))
	time.Sleep(20 * time.Millisecond)
	since := time.Now().UTC().Format(time.RFC3339Nano)
	create := []string{"--create", "--builder", "oci", "--image", "127.0.0.1:1/cache:test", "--dir", cacheDir, "--changed-after", since}

	code, result := runMCV(t, create...)
	require.Equal(t, exitNormal, code)
	require.Equal(t, imgbuild.CreateStateUnchanged, result.State, "the files were there before the time")

	kernel := filepath.Join(cacheDir, "torch_compile_cache", "torch_aot_compile", "fedcba9876543210fedcba9876543210", "rank_0_0", "model")
	require.NoError(t, os.MkdirAll(filepath.Dir(kernel), 0o700))
	require.NoError(t, os.WriteFile(kernel, []byte("kernel"), 0o600))
	code, result = runMCV(t, create...)
	require.Equal(t, exitDeltaError, code, "the new file is packed, and the push fails")
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, "127.0.0.1:1")

	code, result = runMCV(t, append(create, "--size-limit", "3")...)
	require.Equal(t, exitTooLarge, code, "the new file is larger than the limit, and nothing is pushed")
	require.Equal(t, imgbuild.CreateStateFailed, result.State)
	require.Contains(t, result.Message, "size limit of 3 bytes")

	code, result = runMCV(t, "--create", "--builder", "oci", "--image", "127.0.0.1:1/cache:test", "--dir", cacheDir, "--changed-after", "yesterday")
	require.Equal(t, exitDeltaError, code)
	require.Nil(t, result, "a wrong flag fails before anything runs")
}
