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
	"crypto/sha256"
	"fmt"
	"strings"
)

// MaxEventNote is the longest note of an event, in bytes, that the API server takes.
const MaxEventNote = 1024

// EventNote shortens the note of an event to what the API server takes: it refuses the whole event
// otherwise. It does not cut a character in two.
func EventNote(note string) string {
	if len(note) <= MaxEventNote {
		return note
	}
	return strings.ToValidUTF8(note[:MaxEventNote-len("...")], "") + "..."
}

// EventAction returns the action of an event whose note can differ from that of another event with
// the same objects and reason. The recorder counts events that agree on these and the action as one
// series, for about six minutes, and keeps the first note: the next problem would show up under the
// text of the last one. A hash of the note in the action keeps them apart.
func EventAction(action, note string) string {
	sum := sha256.Sum256([]byte(note))
	return fmt.Sprintf("%s-%x", action, sum[:4])
}
