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

package reporter

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestScopedReporterNamesAreDeterministicAndBounded(t *testing.T) {
	require.Equal(t, "kernel-cache-reporter-model-kcc-abc123-691719c36ce8", ServiceAccountName("model-kcc-abc123"))

	captureName := strings.Repeat("model-", 20) + "kcc-abc123"
	for _, name := range []string{
		ServiceAccountName(captureName),
		RoleName(captureName),
		RoleBindingName(captureName),
	} {
		require.LessOrEqual(t, len(name), 63)
		require.Equal(t, name, strings.ToLower(name))
	}
	require.Equal(t, ServiceAccountName(captureName), ServiceAccountName(captureName))
	require.NotEqual(t, ServiceAccountName(captureName), ServiceAccountName("other"))
}

func TestRevokeDeletesOnlyTheSecretOfThePod(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	tests := map[string]struct {
		change func(*corev1.Secret)
		gone   bool
	}{
		"own Secret": {change: func(*corev1.Secret) {}, gone: true},
		"Secret of an earlier release": {change: func(secret *corev1.Secret) {
			secret.OwnerReferences[0].Kind, secret.OwnerReferences[0].UID = "KernelCacheCapture", "capture-uid"
		}},
		"Secret of the user": {change: func(secret *corev1.Secret) { secret.Labels = nil }},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			pod := reporterTestPod()
			secret := reporterTestSecret(pod)
			test.change(secret)
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build()
			require.NoError(t, Revoke(t.Context(), k8sClient, pod))
			err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(secret), &corev1.Secret{})
			require.Equal(t, test.gone, apierrors.IsNotFound(err))
			require.NoError(t, Revoke(t.Context(), k8sClient, pod), "a second run finds nothing to do")
		})
	}
}

func reporterTestPod() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        "model-pod",
		Namespace:   "team",
		UID:         "pod-uid",
		Annotations: map[string]string{AccessSecretAnnotation: "kernel-cache-reporter-session"},
	}}
}

func reporterTestSecret(pod *corev1.Pod) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:            pod.Annotations[AccessSecretAnnotation],
		Namespace:       pod.Namespace,
		Labels:          map[string]string{ManagedLabel: "true"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(pod, corev1.SchemeGroupVersion.WithKind("Pod"))},
	}}
}
