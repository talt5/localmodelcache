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

package devices

import "testing"

func TestTranslateGPUToArch(t *testing.T) {
	for product, want := range gpuToGFXMap {
		if got := TranslateGPUToArch(product); got != want {
			t.Errorf("TranslateGPUToArch(%q) = %q, want %q", product, got, want)
		}
	}
	if got := TranslateGPUToArch("Radeon"); got != "Unknown architecture for this GPU" {
		t.Errorf("TranslateGPUToArch of an unknown GPU = %q", got)
	}
}
