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

package cpumodel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Excerpts of /proc/cpuinfo as the kernel writes it on each architecture.
const (
	intelCPUInfo = `processor	: 0
vendor_id	: GenuineIntel
cpu family	: 6
model		: 143
model name	: Intel(R) Xeon(R) Platinum 8488C
flags		: fpu vme avx512f amx_tile

processor	: 1
vendor_id	: GenuineIntel
model name	: Intel(R) Xeon(R) Platinum 8488C
flags		: fpu vme avx512f amx_tile
`
	amdCPUInfo = `processor	: 0
vendor_id	: AuthenticAMD
model name	: AMD EPYC 7R32
`
	arm64CPUInfo = `processor	: 0
BogoMIPS	: 243.75
Features	: fp asimd evtstrm aes pmull sha1 sha2 crc32 atomics
CPU implementer	: 0x41
CPU architecture: 8
CPU variant	: 0x3
CPU part	: 0xd0c
CPU revision	: 1

processor	: 1
CPU implementer	: 0x41
CPU part	: 0xd0c
`
	bigLittleCPUInfo = `processor	: 0
CPU implementer	: 0x41
CPU part	: 0xd05

processor	: 4
CPU implementer	: 0x41
CPU part	: 0xd0b
`
	// The 32-bit ARM kernel writes a model name next to the implementer and part.
	arm32CPUInfo = `processor	: 0
model name	: ARMv7 Processor rev 4 (v7l)
CPU implementer	: 0x41
CPU part	: 0xd03
`
)

func TestDetect(t *testing.T) {
	for name, test := range map[string]struct {
		cpuInfo string
		want    []string
	}{
		"Intel":                      {cpuInfo: intelCPUInfo, want: []string{"Intel(R) Xeon(R) Platinum 8488C"}},
		"AMD":                        {cpuInfo: amdCPUInfo, want: []string{"AMD EPYC 7R32"}},
		"arm64 names no model":       {cpuInfo: arm64CPUInfo, want: []string{"implementer 0x41 part 0xd0c"}},
		"two arm64 cores":            {cpuInfo: bigLittleCPUInfo, want: []string{"implementer 0x41 part 0xd05", "implementer 0x41 part 0xd0b"}},
		"the model name comes first": {cpuInfo: arm32CPUInfo, want: []string{"ARMv7 Processor rev 4 (v7l)"}},
		"spaces are collapsed":       {cpuInfo: "model name\t:  AMD   EPYC 7R32  \n", want: []string{"AMD EPYC 7R32"}},
		"an empty model name":        {cpuInfo: "model name\t:\n", want: []string{""}},
		"nothing to tell":            {cpuInfo: "processor\t: 0\ncpu\t: POWER9\n", want: nil},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cpuinfo")
			require.NoError(t, os.WriteFile(path, []byte(test.cpuInfo), 0o600))
			models, err := Detect(path)
			require.NoError(t, err)
			require.Equal(t, test.want, models)
		})
	}
	_, err := Detect(filepath.Join(t.TempDir(), "missing"))
	require.Error(t, err)
}

func TestOfNode(t *testing.T) {
	for name, test := range map[string]struct {
		models    []string
		want      string
		wantKnown bool
	}{
		"one model":           {models: []string{"AMD EPYC 7R32"}, want: "AMD EPYC 7R32", wantKnown: true},
		"no model":            {models: nil},
		"several models":      {models: []string{"implementer 0x41 part 0xd05", "implementer 0x41 part 0xd0b"}},
		"an empty model name": {models: []string{""}},
		// The linker writes the model into JSON without escaping it.
		"a quote":     {models: []string{`Some "CPU"`}},
		"a backslash": {models: []string{`Some\CPU`}},
	} {
		t.Run(name, func(t *testing.T) {
			model, known := OfNode(test.models)
			require.Equal(t, test.want, model)
			require.Equal(t, test.wantKnown, known)
		})
	}
}

func TestFitsNode(t *testing.T) {
	require.True(t, FitsNode("AMD EPYC 7R32", []string{"AMD EPYC 7R32"}))
	require.False(t, FitsNode("Intel(R) Xeon(R) Platinum 8488C", []string{"AMD EPYC 7R32"}))
	// A cache that does not name its CPU, such as one captured before 0.7, loads on no node.
	require.False(t, FitsNode("", []string{"AMD EPYC 7R32"}))
	require.False(t, FitsNode("", nil))
	require.False(t, FitsNode("AMD EPYC 7R32", []string{"AMD EPYC 7R32", "AMD EPYC 9R14"}))
}
