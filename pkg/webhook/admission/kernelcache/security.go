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
	"context"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// openShiftUIDRangeAnnotation is on every OpenShift namespace. OpenShift gives the
	// containers of its Pods a user from that range, and refuses users outside of it.
	openShiftUIDRangeAnnotation = "openshift.io/sa.scc.uid-range"
	// kernelCacheLinkerUser runs the linker when the Pod must run as non-root and names no user.
	kernelCacheLinkerUser int64 = 1000
)

// assignsUserIDs reports whether the platform gives the containers of a Pod that names no user
// one of its own, as OpenShift does. The webhook then names none either.
func (m *PodMutator) assignsUserIDs(ctx context.Context, namespace string) bool {
	object := &corev1.Namespace{}
	if err := m.reader().Get(ctx, client.ObjectKey{Name: namespace}, object); err != nil {
		// Without the namespace, set no user that the platform could refuse.
		logger.Info("Cannot read the namespace; leaving the user of the kernel cache containers to the platform", "namespace", namespace, "error", err.Error())
		return true
	}
	_, found := object.Annotations[openShiftUIDRangeAnnotation]
	return found
}
