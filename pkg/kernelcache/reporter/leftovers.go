/*
Copyright 2026 The KServe Authors.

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
// Package reporter names the objects through which the capture sidecars of LocalModelCache 0.6
// reported their results, so that the controller deletes those that Pods from before the upgrade
// left. Remove it in the release after 0.7.
package reporter

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// AccessSecretAnnotation named the Secret that gave a Pod its reporter token.
	AccessSecretAnnotation = "internal.local.cache.ai/kernelcache-reporter-secret"
	// ManagedLabel is on each object that the controller made for a reporter.
	ManagedLabel           = "internal.local.cache.ai/kernelcache-reporter"
	reporterResourcePrefix = "kernel-cache-reporter-"
)

// ServiceAccountName returns the name of the reporter identity of one capture.
func ServiceAccountName(captureName string) string { return scopedName(captureName) }

// RoleName returns the name of the reporter Role of one capture.
func RoleName(captureName string) string { return scopedName(captureName) }

// RoleBindingName returns the name of the reporter RoleBinding of one capture.
func RoleBindingName(captureName string) string { return scopedName(captureName) }

func scopedName(captureName string) string {
	digest := sha256.Sum256([]byte(captureName))
	suffix := fmt.Sprintf("-%x", digest[:6])
	maxBase := 63 - len(reporterResourcePrefix) - len(suffix)
	if maxBase < 1 {
		return reporterResourcePrefix + strings.TrimPrefix(suffix, "-")
	}
	base := captureName
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-.")
	}
	return reporterResourcePrefix + base + suffix
}

// Revoke deletes the Secret that a Pod's token is bound to; clearing its data alone does not
// revoke the token.
func Revoke(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	name := pod.Annotations[AccessSecretAnnotation]
	if name == "" {
		return nil
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: name}, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !ownedByPod(secret, pod) {
		// The Secret of an earlier release belongs to its capture, and goes with it.
		return nil
	}
	uid := secret.UID
	resourceVersion := secret.ResourceVersion
	return client.IgnoreNotFound(c.Delete(ctx, secret, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}))
}

func ownedByPod(secret *corev1.Secret, pod *corev1.Pod) bool {
	return pod.UID != "" && secret.Labels[ManagedLabel] == "true" && metav1.IsControlledBy(secret, pod)
}
