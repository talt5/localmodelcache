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
package blocked

import (
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// Pause is how long the Pods of a revision start without the kernel cache after one of them could
// not start with it. It bounds what a problem that stays costs, one delayed Pod for each Pause, and
// what one that went away costs, cold starts until its end.
const Pause = 10 * time.Minute

// Memory remembers which revisions of workloads the kernel cache held up, for the Pod webhook, which
// admits the next Pods. It is in memory only: after a restart of the controller the next Pod tries
// again, and is replaced again if it has to be. The methods of a nil Memory remember nothing.
type Memory struct {
	mu   sync.Mutex
	held map[string]heldUp
	// admitted are the Pods that the webhook gave a linker and that nobody has seen since.
	admitted map[types.NamespacedName]time.Time
	// now is replaced in tests.
	now func() time.Time
}

type heldUp struct {
	reason string
	until  time.Time
}

// NewMemory returns an empty Memory.
func NewMemory() *Memory {
	return &Memory{held: map[string]heldUp{}, admitted: map[types.NamespacedName]time.Time{}, now: time.Now}
}

// Key names the Pods that share their fate: those of one revision of a workload and, in a multi-node
// group, of one place in the group, which has caches of its own.
func Key(namespace, workloadName, captureID string) string {
	return namespace + "/" + workloadName + "/" + captureID
}

// KeyOf returns the Key of a Pod that the webhook admitted.
func KeyOf(pod *corev1.Pod) string {
	return Key(pod.Namespace, workload.RecordedName(pod), workload.RecordedCaptureID(pod))
}

// Hold remembers that the kernel cache held up a Pod with this Key.
func (m *Memory) Hold(key, reason string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for other, entry := range m.held {
		if !now.Before(entry.until) {
			delete(m.held, other)
		}
	}
	m.held[key] = heldUp{reason: reason, until: now.Add(Pause)}
}

// Release forgets a Key: its Pod started after all.
func (m *Memory) Release(key string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.held, key)
}

// Held returns why the Pods with this Key start without the kernel cache for now.
func (m *Memory) Held(key string) (string, bool) {
	if m == nil {
		return "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	entry, found := m.held[key]
	if !found || !m.now().Before(entry.until) {
		return "", false
	}
	return entry.reason, true
}

// Admitted remembers that the webhook gave a named Pod a linker. Pods of StatefulSets, as
// LeaderWorkerSets have, are created under the same name again when the API server refuses them.
func (m *Memory) Admitted(pod types.NamespacedName) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for other, at := range m.admitted {
		if now.Sub(at) >= Pause {
			delete(m.admitted, other)
		}
	}
	m.admitted[pod] = now
}

// Created forgets that a Pod was admitted: it exists.
func (m *Memory) Created(pod types.NamespacedName) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.admitted, pod)
}

// NotCreated reports whether the webhook gave a Pod of this name a linker not long ago, and nobody
// has seen it since: something refused it after the webhook.
func (m *Memory) NotCreated(pod types.NamespacedName) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	at, found := m.admitted[pod]
	return found && m.now().Sub(at) < Pause
}
