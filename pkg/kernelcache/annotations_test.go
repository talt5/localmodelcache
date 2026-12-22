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

package kernelcache

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/pkg/constants"
)

func TestAnnotationsInAnyCase(t *testing.T) {
	for _, test := range []struct {
		value                    string
		optedIn, captures, valid bool
	}{
		{"true", true, true, true},
		{"True", true, true, true},
		{" TRUE ", true, true, true},
		{"false", false, false, true},
		{"yes", false, false, false},
		{"1", false, false, false},
	} {
		require.Equal(t, test.optedIn, OptedIn(map[string]string{constants.KernelCacheSupportedAnnotationKey: test.value}), test.value)
		wanted, valid := CaptureWanted(map[string]string{constants.KernelCacheSidecarInjectionAnnotationKey: test.value}, true)
		require.Equal(t, test.captures, wanted, test.value)
		require.Equal(t, test.valid, valid, test.value)
	}
	for _, unset := range []map[string]string{nil, {constants.KernelCacheSidecarInjectionAnnotationKey: " "}} {
		require.False(t, OptedIn(unset))
		for _, byDefault := range []bool{true, false} {
			wanted, valid := CaptureWanted(unset, byDefault)
			require.True(t, valid)
			require.Equal(t, byDefault, wanted)
		}
	}
}
