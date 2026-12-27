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

package registryauth

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	controllerclient "sigs.k8s.io/controller-runtime/pkg/client"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// Credentials is called only after the registry reconciler verifies the Pod owner chain.
// No callback endpoint is registered by this package.
type Credentials struct {
	Client kubernetes.Interface
	// Reader reads the pull secrets of a Pod, for auth type pullSecret.
	Reader controllerclient.Reader
}

// IssueForCapture publishes the registry access of a capture in a Secret of its Pod: a Secret-bound
// token of the registry identity scoped to one KernelCacheCapture, or the login of a pull secret of
// the Pod. Without such a login it returns a NoLoginError.
func (c *Credentials) IssueForCapture(ctx context.Context, pod *corev1.Pod, captureName string, cfg kernelcacheconfig.KernelCacheRegistryConfig) (*corev1.Secret, error) {
	if captureName == "" {
		return nil, errors.New("registry credential requires a capture name")
	}
	if cfg.Auth.Type == "" || cfg.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeNone {
		return nil, nil
	}
	provider, err := NewProvider(c.Client, c.Reader, cfg)
	if err != nil {
		return nil, err
	}
	live, err := c.Client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if live.UID != pod.UID || live.UID == "" || live.DeletionTimestamp != nil {
		return nil, apierrors.NewResourceExpired("capture Pod is no longer active")
	}
	name := accessSecretName(live)
	if !strings.HasPrefix(name, AccessNamePrefix) {
		return nil, errors.New("capture Pod has no registry access Secret reference")
	}
	secrets := c.Client.CoreV1().Secrets(live.Namespace)
	secret, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		owner := metav1.NewControllerRef(live, corev1.SchemeGroupVersion.WithKind("Pod"))
		// Access cleanup must not block runtime Pod deletion.
		blockOwnerDeletion := false
		owner.BlockOwnerDeletion = &blockOwnerDeletion
		secret, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: live.Namespace,
				Labels:          map[string]string{ManagedLabel: "true"},
				OwnerReferences: []metav1.OwnerReference{*owner},
			},
			Type: corev1.SecretTypeOpaque,
			Data: map[string][]byte{AccessKey: []byte("{}")},
		}, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			secret, err = secrets.Get(ctx, name, metav1.GetOptions{})
		}
	}
	if err != nil {
		return nil, err
	}
	var updated *corev1.Secret
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := secrets.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if !ownedByPod(current, live) || current.UID != secret.UID || current.DeletionTimestamp != nil {
			return errors.New("registry access Secret does not belong to this capture Pod")
		}
		// The kubelet copies a renewed token into the capture container's volume only after a
		// minute or so: renew while half of its life is left.
		var existing RegistryCredential
		if json.Unmarshal(current.Data[AccessKey], &existing) == nil &&
			existing.Token != "" && existing.Registry == cfg.Endpoint && existing.ExpiresAt.After(time.Now().Add(accessTTL(cfg)/2)) {
			updated = current
			return nil
		}
		credential, err := provider.GetCredential(ctx, CredentialRequest{
			Registry:           cfg.Endpoint,
			ServiceAccountName: PusherServiceAccountName(captureName),
			Pod:                live,
			Secret:             corev1.ObjectReference{APIVersion: "v1", Kind: "Secret", Namespace: current.Namespace, Name: current.Name, UID: current.UID},
		})
		if err != nil {
			return err
		}
		data, err := json.Marshal(credential)
		if err != nil {
			return err
		}
		if current.Data == nil {
			current.Data = map[string][]byte{}
		}
		current.Data[AccessKey] = data
		updated, err = secrets.Update(ctx, current, metav1.UpdateOptions{})
		return err
	})
	return updated, err
}

// accessTTL returns the lifetime of the registry access that the controller gives a capture.
func accessTTL(cfg kernelcacheconfig.KernelCacheRegistryConfig) time.Duration {
	if cfg.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret {
		return pullSecretAccessTTL
	}
	ttl := cfg.Auth.TokenTTLSeconds
	if ttl == 0 {
		ttl = kernelcacheconfig.DefaultKernelCacheRegistryTokenTTLSeconds
	}
	return time.Duration(ttl) * time.Second
}

// Revoke deletes the bound object; clearing data alone does not revoke a token.
func Revoke(ctx context.Context, c controllerclient.Client, pod *corev1.Pod) error {
	name := accessSecretName(pod)
	if name == "" {
		return nil
	}
	secret := &corev1.Secret{}
	err := c.Get(ctx, controllerclient.ObjectKey{Namespace: pod.Namespace, Name: name}, secret)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ownedByPod(secret, pod) {
		return errors.New("registry access Secret does not belong to this capture Pod")
	}
	uid := secret.UID
	resourceVersion := secret.ResourceVersion
	return controllerclient.IgnoreNotFound(c.Delete(ctx, secret, controllerclient.Preconditions{
		UID:             &uid,
		ResourceVersion: &resourceVersion,
	}))
}

func accessSecretName(pod *corev1.Pod) string {
	return pod.Annotations[AccessSecretAnnotation]
}

func ownedByPod(secret *corev1.Secret, pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(secret)
	return pod.UID != "" && secret.Labels[ManagedLabel] == "true" &&
		owner != nil && owner.APIVersion == "v1" && owner.Kind == "Pod" && owner.Name == pod.Name && owner.UID == pod.UID
}
