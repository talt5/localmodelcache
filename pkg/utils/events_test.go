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

package utils

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEventNote(t *testing.T) {
	for name, tc := range map[string]struct{ note, want string }{
		"short":                      {"short", "short"},
		"as long as allowed":         {strings.Repeat("x", 1024), strings.Repeat("x", 1024)},
		"too long":                   {strings.Repeat("x", 1025), strings.Repeat("x", 1021) + "..."},
		"a character is not cut":     {strings.Repeat("é", 1000), strings.Repeat("é", 510) + "..."},
		"a character that just fits": {"x" + strings.Repeat("é", 1000), "x" + strings.Repeat("é", 510) + "..."},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, EventNote(tc.note))
		})
	}
}

// The recorder drops the text of an event that has the objects, reason and action of the last one.
func TestEventAction(t *testing.T) {
	action := EventAction("Pull", "the disk is full")
	require.Equal(t, action, EventAction("Pull", "the disk is full"), "the same problem is counted")
	require.NotEqual(t, action, EventAction("Pull", "no such image"))
	require.Regexp(t, "^Pull-[0-9a-f]{8}$", action)
}
