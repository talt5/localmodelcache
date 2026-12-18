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

package podconfig

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

// InjectedSecurityContext is the security context of a container that LocalModelCache adds next
// to the runtime container. It runs as the runtime's user and group, which the Pod's security
// context otherwise gives both of them, so that it reaches the files the runtime makes and the
// runtime reaches its files. It holds no privileges, as the restricted Pod Security Standard
// requires.
func InjectedSecurityContext(runtime *corev1.Container) *corev1.SecurityContext {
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

// RuntimeUser returns the user that the Pod runs the runtime container as, nil when the image
// decides, and whether the Pod requires a non-root user.
func RuntimeUser(pod *corev1.Pod, runtime *corev1.Container) (*int64, bool) {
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

func copyPointer[T any](value *T) *T {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}
