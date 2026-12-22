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
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Other libraries keep JSON in the cache path too. That is no error: a capture of a hundred kernels
// must not log a hundred.
func TestFindAllTritonCacheJSON(t *testing.T) {
	for name, test := range map[string]struct {
		file   string
		logged string
	}{
		// b12x names the function that it compiled in "target".
		"b12x":                     {file: `{"schema":"b12x._lib.compile_manifest.v3","cache_key":"04be","target":"b12x.gemm.linear","toolchain":{}}`},
		"one with a hash":          {file: `{"hash":"abc","target":"b12x.gemm.linear"}`},
		"a model info of vLLM":     {file: `{"hash":"abc","modelinfo":{}}`},
		"a list":                   {file: `["cuda"]`},
		"a number":                 {file: `1`},
		"a file that is cut off":   {file: tritonKernelJSON[:40], logged: "unexpected end of JSON input"},
		"Triton's, in a new shape": {file: strings.Replace(tritonKernelJSON, `"num_warps":4`, `"num_warps":"4"`, 1), logged: "num_warps"},
	} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log.SetOutput(&logged)
			t.Cleanup(func() { log.SetOutput(os.Stderr) })
			root := writeCache(t, map[string]string{
				"b12x/04/04be.json":        test.file,
				"triton/ABC/__grp__k.json": `{"k.cubin":"/x"}`,
				"triton/ABC/k.json":        tritonKernelJSON,
			})

			files, err := findAllTritonCacheJSON(root)

			require.NoError(t, err)
			require.Equal(t, []string{filepath.Join(root, "triton", "ABC", "k.json")}, files)
			if test.logged == "" {
				require.Empty(t, logged.String())
				return
			}
			require.Contains(t, logged.String(), filepath.Join("b12x", "04", "04be.json"))
			require.Contains(t, logged.String(), test.logged)
		})
	}
}
