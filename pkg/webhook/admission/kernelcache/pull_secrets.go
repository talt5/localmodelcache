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
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
)

// internalRegistryPullSecretAnnotation is where OpenShift names the pull secret that it made for a
// ServiceAccount: the login to its own registry. The name is generated.
const internalRegistryPullSecretAnnotation = "openshift.io/internal-registry-pull-secret-ref"

// pullSecretsWarning warns about a Pod that lists pull secrets, without the login of its ServiceAccount
// to the registry of OpenShift. The API server gives the secrets of the ServiceAccount only to a Pod
// that lists none, before it calls this webhook. The kubelet pulls the caches of a Pod with the
// credentials of the Pod, also when a prefetch Job has pulled them to the node before.
func (m *PodMutator) pullSecretsWarning(ctx context.Context, pod *corev1.Pod, cfg *kernelcacheconfig.KernelCacheConfig) string {
	if len(pod.Spec.ImagePullSecrets) == 0 || cfg.Registry.Auth.Type != kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		return ""
	}
	account := &corev1.ServiceAccount{}
	key := client.ObjectKey{Namespace: pod.Namespace, Name: cmp.Or(pod.Spec.ServiceAccountName, "default")}
	if err := m.reader().Get(ctx, key, account); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Error(err, "Cannot tell whether the Pod may pull its kernel caches", "serviceAccount", key)
		}
		return ""
	}
	login := account.Annotations[internalRegistryPullSecretAnnotation]
	if login == "" || slices.Contains(pod.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: login}) {
		return ""
	}
	return fmt.Sprintf("kernel cache: the Pod's imagePullSecrets leave out %s, the login of its ServiceAccount %s to the registry of its kernel caches, "+
		"so the node may not be allowed to pull them. Link the secrets that the Pod lists to the ServiceAccount, and remove imagePullSecrets from the Pod "+
		"template: the Pod then gets all of them", login, key.Name)
}

// noLoginWarning warns about a Pod that got a cache, with a registry whose login comes from pull
// secrets, and that has no pull secret with one. It keeps the cache: the registry may let anyone pull,
// and a node can have a login of its own.
func (m *PodMutator) noLoginWarning(ctx context.Context, pod *corev1.Pod, cfg *kernelcacheconfig.KernelCacheConfig) string {
	if cfg.Registry.Auth.Type != kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret {
		return ""
	}
	_, err := registryauth.PodLogin(ctx, m.reader(), pod, cfg.Registry)
	if noLogin := (*registryauth.NoLoginError)(nil); errors.As(err, &noLogin) {
		return fmt.Sprintf("kernel cache: the node may not be allowed to pull the kernel caches of the Pod: %s", noLogin)
	}
	if err != nil {
		logger.Error(err, "Cannot tell whether the Pod may pull its kernel caches", "namespace", pod.Namespace)
	}
	return ""
}
