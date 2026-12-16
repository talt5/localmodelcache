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

package testing

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestCaptureImageRetriesInstalls fails when the capture image installs packages without
// apt-retry.sh. Its build, and with it a release, then fails while some of Ubuntu's servers are
// behind the others.
func TestCaptureImageRetriesInstalls(t *testing.T) {
	dockerfile, err := os.ReadFile("../../kernelcache/mcv/mcv.Dockerfile")
	require.NoError(t, err)
	require.Contains(t, string(dockerfile), "apt-retry install")
	require.NotRegexp(t, `\bapt(-get)?\s+(-\S+\s+)*(update|install)\b`, string(dockerfile))
}

func TestAptRetry(t *testing.T) {
	script, err := filepath.Abs("../../kernelcache/mcv/apt-retry.sh")
	require.NoError(t, err)

	const (
		update  = "apt-get [update]"
		install = "apt-get [install] [-y] [python3] [/tmp/a b.deb]"
		// apt-get keeps a list that is newer than the server's, and then asks it for files that it
		// does not have, however often it tries.
		forget = "rm [-rf] [/var/lib/apt/lists]"
	)
	// The same servers answer first for about a minute, so the last tries must be further apart.
	pauses := []string{"5", "10", "20", "40", "60", "60"}
	noList, both := []string{update}, []string{update, install}
	tests := []struct {
		name string
		// failing has the calls of apt-get that fail, counted from 1.
		failing string
		// tries has the calls of each try.
		tries [][]string
		fails bool
	}{
		{
			name:  "installs at once",
			tries: [][]string{both},
		},
		{
			name:    "the package list does not match its index",
			failing: "1",
			tries:   [][]string{noList, both},
		},
		{
			name:    "a package is missing",
			failing: "2",
			tries:   [][]string{both, both},
		},
		{
			name:    "the last try succeeds",
			failing: "1 3 4 6 8 10",
			tries:   [][]string{noList, both, noList, both, both, both, both},
		},
		{
			name:    "every try fails",
			failing: "2 4 6 8 10 12 14",
			tries:   [][]string{both, both, both, both, both, both, both},
			fails:   true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "log")
			// None of them does anything on the machine that runs the test.
			for _, name := range []string{"apt-get", "sleep", "rm"} {
				fake := `#!/bin/sh
echo "${0##*/}$(printf ' [%s]' "$@")" >>"$LOG"
[ "${0##*/}" = apt-get ] || exit 0
case " $FAILING " in *" $(grep -c '^apt-get' "$LOG") "*) exit 100 ;; esac
`
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(fake), 0o700)) //nolint:gosec // the script runs it
			}

			command := exec.CommandContext(t.Context(), "sh", script, "install", "-y", "python3", "/tmp/a b.deb") //nolint:gosec // a fixed path in the repository
			command.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "LOG="+log, "FAILING="+tt.failing)
			output, err := command.CombinedOutput()
			if tt.fails {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, string(output))
				require.Equal(t, 100, exit.ExitCode())
			} else {
				require.NoError(t, err, string(output))
			}
			var want []string
			for i, try := range tt.tries {
				if i > 0 {
					want = append(want, "sleep ["+pauses[i-1]+"]", forget)
				}
				want = append(want, try...)
			}
			calls, err := os.ReadFile(log) // #nosec G304 -- test directory
			require.NoError(t, err)
			require.Equal(t, want, strings.Split(strings.TrimSpace(string(calls)), "\n"))
		})
	}
}
