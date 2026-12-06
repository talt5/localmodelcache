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
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// openShiftUIDRangeAnnotation is on every OpenShift namespace. OpenShift gives the
	// containers of its Pods a user from that range, and refuses users outside of it.
	openShiftUIDRangeAnnotation = "openshift.io/sa.scc.uid-range"
	// kernelCacheLinkerUser runs the linker when the Pod must run as non-root and names no user.
	kernelCacheLinkerUser int64 = 1000
)

// injectedSecurityContext is the security context of a container that the webhook adds next to
// the runtime container. It runs as the runtime's user and group, which the Pod's security
// context otherwise gives both of them, so that it reaches the files the runtime makes and the
// runtime reaches its files. It holds no privileges, as the restricted Pod Security Standard
// requires.
func injectedSecurityContext(runtime *corev1.Container) *corev1.SecurityContext {
	securityContext := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	if own := runtime.SecurityContext; own != nil {
		securityContext.RunAsUser = copyPointer(own.RunAsUser)
		securityContext.RunAsGroup = copyPointer(own.RunAsGroup)
		securityContext.RunAsNonRoot = copyPointer(own.RunAsNonRoot)
		securityContext.SELinuxOptions = own.SELinuxOptions.DeepCopy()
		securityContext.SeccompProfile = own.SeccompProfile.DeepCopy()
	}
	return securityContext
}

// runtimeUser returns the user that the Pod runs the runtime container as, nil when the image
// decides, and whether the Pod requires a non-root user.
func runtimeUser(pod *corev1.Pod, runtime *corev1.Container) (*int64, bool) {
	var user *int64
	var nonRoot *bool
	if podContext := pod.Spec.SecurityContext; podContext != nil {
		user, nonRoot = podContext.RunAsUser, podContext.RunAsNonRoot
	}
	if own := runtime.SecurityContext; own != nil {
		if own.RunAsUser != nil {
			user = own.RunAsUser
		}
		if own.RunAsNonRoot != nil {
			nonRoot = own.RunAsNonRoot
		}
	}
	return user, ptr.Deref(nonRoot, false)
}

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

func copyPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}
