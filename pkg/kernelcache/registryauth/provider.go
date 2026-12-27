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
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

const (
	TokenRequesterRole = "localmodelcache-kernelcache-token-requester" // #nosec G101 -- this is an RBAC role name, not a credential
	// TokenRequesterManagedLabel is on the RoleBinding in a workload namespace that lets the
	// controller request tokens for the pusher identities there.
	TokenRequesterManagedLabel    = "internal.local.cache.ai/kernelcache-token-requester" // #nosec G101 -- this is a label name, not a credential
	ManagedLabel                  = "internal.local.cache.ai/kernelcache-registry"
	AccessSecretAnnotation        = "internal.local.cache.ai/kernelcache-access-secret"
	AccessNamePrefix              = "mcv-registry-"
	AccessKey                     = "access.json"
	ControllerPushRoleBindingName = "kernel-cache-controller-registry-push"
	ControllerPullRoleBindingName = "kernel-cache-controller-registry-pull"
)

const (
	pusherServiceAccountPrefix = "kernel-cache-pusher-"
	pusherRoleBindingPrefix    = "kernel-cache-pusher-"
	tokenExpirationClockSkew   = time.Minute
	// pullSecretAccessTTL is how long a capture container takes the login of a pull secret, which does
	// not say when it expires. It outlasts the hour of a capture, so that nothing renews it.
	pullSecretAccessTTL = 2 * time.Hour
)

// Registries supported by this provider derive the identity from the
// ServiceAccount token and require only a non-empty Basic Auth username.
const ignoredRegistryUsername = "unused"

// PusherServiceAccountName returns the registry identity scoped to one KCC.
func PusherServiceAccountName(captureName string) string {
	return scopedName(pusherServiceAccountPrefix, captureName)
}

// PusherRoleBindingName returns the registry binding scoped to one KCC.
func PusherRoleBindingName(captureName string) string {
	return scopedName(pusherRoleBindingPrefix, captureName)
}

func scopedName(prefix, captureName string) string {
	digest := sha256.Sum256([]byte(captureName))
	suffix := fmt.Sprintf("-%x", digest[:6])
	maxBase := 63 - len(prefix) - len(suffix)
	if maxBase < 1 {
		return prefix + strings.TrimPrefix(suffix, "-")
	}
	base := captureName
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], ".-")
	}
	return prefix + base + suffix
}

type CredentialRequest struct {
	Secret             corev1.ObjectReference
	Registry           string
	ServiceAccountName string
	// Pod is the Pod that captures.
	Pod *corev1.Pod
}

// RegistryCredential must never be included in logs or CR status.
type RegistryCredential struct {
	Registry  string      `json:"registry"`
	Username  string      `json:"username"`
	Token     string      `json:"token"`
	ExpiresAt metav1.Time `json:"expiresAt"`
}

type RegistryAuthProvider interface {
	GetCredential(context.Context, CredentialRequest) (*RegistryCredential, error)
}

type NoAuthProvider struct{}

func (NoAuthProvider) GetCredential(context.Context, CredentialRequest) (*RegistryCredential, error) {
	return nil, nil
}

// PullSecretProvider passes on the login that a pull secret of the capture Pod has for the registry.
type PullSecretProvider struct {
	Reader client.Reader
	Config kernelcacheconfig.KernelCacheRegistryConfig
}

func (p *PullSecretProvider) GetCredential(ctx context.Context, req CredentialRequest) (*RegistryCredential, error) {
	if p.Reader == nil || req.Pod == nil {
		return nil, errors.New("registry access from a pull secret requires a reader and the capture Pod")
	}
	login, err := PodLogin(ctx, p.Reader, req.Pod, p.Config)
	if err != nil {
		return nil, err
	}
	return &RegistryCredential{
		Registry: req.Registry, Username: login.Username, Token: login.Password, ExpiresAt: metav1.NewTime(time.Now().Add(pullSecretAccessTTL)),
	}, nil
}

// ServiceAccountTokenProvider issues short-lived registry credentials through
// the Kubernetes TokenRequest API.
type ServiceAccountTokenProvider struct {
	Client     kubernetes.Interface
	TTLSeconds int64
}

func NewProvider(c kubernetes.Interface, reader client.Reader, cfg kernelcacheconfig.KernelCacheRegistryConfig) (RegistryAuthProvider, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	switch cfg.Auth.Type {
	case "", kernelcacheconfig.KernelCacheRegistryAuthTypeNone:
		return NoAuthProvider{}, nil
	case kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken:
		return &ServiceAccountTokenProvider{Client: c, TTLSeconds: int64(accessTTL(cfg) / time.Second)}, nil
	case kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret:
		return &PullSecretProvider{Reader: reader, Config: cfg}, nil
	default:
		return nil, fmt.Errorf("unsupported registry authentication provider %q", cfg.Auth.Type)
	}
}

func (p *ServiceAccountTokenProvider) GetCredential(ctx context.Context, req CredentialRequest) (*RegistryCredential, error) {
	ref := req.Secret
	if ref.Kind != "Secret" || ref.APIVersion != "v1" || ref.Namespace == "" || ref.Name == "" || ref.UID == "" || req.Registry == "" || req.ServiceAccountName == "" {
		return nil, errors.New("registry access requires an existing Secret name, namespace and UID")
	}
	result, err := p.Client.CoreV1().ServiceAccounts(ref.Namespace).CreateToken(ctx, req.ServiceAccountName, &authenticationv1.TokenRequest{
		Spec: authenticationv1.TokenRequestSpec{
			ExpirationSeconds: &p.TTLSeconds,
			BoundObjectRef:    &authenticationv1.BoundObjectReference{Kind: "Secret", APIVersion: "v1", Name: ref.Name, UID: ref.UID},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return nil, fmt.Errorf("request registry access token: %w", err)
	}
	if result.Status.Token == "" {
		return nil, errors.New("TokenRequest returned empty registry access")
	}
	now := time.Now()
	maximumExpiration := now.Add(time.Duration(p.TTLSeconds)*time.Second + tokenExpirationClockSkew)
	if !result.Status.ExpirationTimestamp.After(now) || result.Status.ExpirationTimestamp.After(maximumExpiration) {
		return nil, errors.New("TokenRequest returned an unacceptable expiration")
	}
	return &RegistryCredential{Registry: req.Registry, Username: ignoredRegistryUsername, Token: result.Status.Token, ExpiresAt: result.Status.ExpirationTimestamp}, nil
}
