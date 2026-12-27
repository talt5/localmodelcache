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

package registry

import (
	"context"
	"crypto/tls"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

func TestNewControllerAuthenticatorUsesProjectedToken(t *testing.T) {
	originalReadServiceAccountToken := readServiceAccountToken
	t.Cleanup(func() { readServiceAccountToken = originalReadServiceAccountToken })
	readServiceAccountToken = func(string) ([]byte, error) { return []byte("projected-token"), nil }

	authenticator, err := NewControllerAuthenticator(t.Context(), nil, serviceAccountTokenRegistryConfig(), "registry.example:5000/team/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	require.NoError(t, err)
	require.NotNil(t, authenticator)
	config, err := authenticator.Authorization()
	require.NoError(t, err)
	require.Equal(t, "unused", config.Username)
	require.Equal(t, "projected-token", config.Password)
}

func TestNewControllerAuthenticatorRejectsRegistryOutsideConfiguredEndpoint(t *testing.T) {
	authenticator, err := NewControllerAuthenticator(t.Context(), nil, serviceAccountTokenRegistryConfig(), "other.example:5000/team/cache:latest")
	require.Nil(t, authenticator)
	require.ErrorContains(t, err, "outside configured endpoint")
}

func TestNewControllerAuthenticatorReturnsNoAuthForNone(t *testing.T) {
	config := serviceAccountTokenRegistryConfig()
	config.Auth.Type = kernelcacheconfig.KernelCacheRegistryAuthTypeNone
	authenticator, err := NewControllerAuthenticator(t.Context(), nil, config, "registry.example:5000/team/cache:latest")
	require.NoError(t, err)
	require.Nil(t, authenticator)
}

func TestNewControllerAuthenticatorReportsTokenReadFailure(t *testing.T) {
	originalReadServiceAccountToken := readServiceAccountToken
	t.Cleanup(func() { readServiceAccountToken = originalReadServiceAccountToken })
	readServiceAccountToken = func(string) ([]byte, error) { return nil, errors.New("not mounted") }

	authenticator, err := NewControllerAuthenticator(t.Context(), nil, serviceAccountTokenRegistryConfig(), "registry.example:5000/team/cache:latest")
	require.Nil(t, authenticator)
	require.ErrorContains(t, err, "read controller ServiceAccount token")
}

func TestNewControllerRegistryAccessBuildsScopedAuthenticator(t *testing.T) {
	originalReadServiceAccountToken := readServiceAccountToken
	t.Cleanup(func() { readServiceAccountToken = originalReadServiceAccountToken })
	readServiceAccountToken = func(string) ([]byte, error) { return []byte("projected-token"), nil }

	registryAccess, err := NewControllerRegistryAccess(
		context.Background(),
		fake.NewClientBuilder().Build(),
		"workload",
		serviceAccountTokenRegistryConfig(),
		"registry.example:5000/team/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	)
	require.NoError(t, err)
	require.NotNil(t, registryAccess.Transport)
	require.False(t, registryAccess.Insecure)
	auth, err := registryAccess.Authenticator.Authorization()
	require.NoError(t, err)
	require.Equal(t, "projected-token", auth.Password)
}

// loginRegistry is an in-memory registry that answers only requests with the login controller:secret.
func loginRegistry(t *testing.T) (config kernelcacheconfig.KernelCacheRegistryConfig, image name.Digest) {
	t.Helper()
	next := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if user, password, _ := r.BasicAuth(); user != "controller" || password != "secret" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	content, err := random.Image(64, 1)
	require.NoError(t, err)
	tag, err := name.NewTag(registryHost(t, server) + "/team/cache:v1")
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, content, remote.WithTransport(server.Client().Transport), remote.WithAuth(authn.FromConfig(authn.AuthConfig{Username: "controller", Password: "secret"}))))
	digest, err := content.Digest()
	require.NoError(t, err)
	return kernelcacheconfig.KernelCacheRegistryConfig{
		Endpoint:       registryHost(t, server),
		CAConfigMapRef: &kernelcacheconfig.KernelCacheConfigMapKeyRef{Name: "registry-ca", Key: "ca.crt"},
		Auth:           kernelcacheconfig.KernelCacheRegistryAuth{Type: kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret, PullSecretName: "kernel-cache"},
	}, tag.Digest(digest.String())
}

// registryObjects are the CA of a loginRegistry and the pull secret of the controller.
func registryObjects(t *testing.T, config kernelcacheconfig.KernelCacheRegistryConfig, password string) []client.Object {
	t.Helper()
	connection, err := tls.Dial("tcp", config.Endpoint, &tls.Config{InsecureSkipVerify: true}) // #nosec G402 -- reads the certificate of the test's own server
	require.NoError(t, err)
	defer connection.Close()
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: connection.ConnectionState().PeerCertificates[0].Raw})
	objects := []client.Object{&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: "registry-ca"}, Data: map[string]string{"ca.crt": string(certificate)}}}
	if password != "" {
		objects = append(objects, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: "kernel-cache"}, Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: fmt.Appendf(nil, `{"auths":{%q:{"username":"controller","password":%q}}}`, config.Endpoint, password)},
		})
	}
	return objects
}

// The controller deletes images with the login of its own pull secret, also those of a namespace that is
// gone with its Secrets and ConfigMaps. A missing login can still come within the ten minutes that the
// controller tries, and a wrong one is a refusal.
func TestDeleteControllerImageWithThePullSecret(t *testing.T) {
	config, image := loginRegistry(t)
	remove := func(password string) error {
		return DeleteControllerImage(t.Context(), fake.NewClientBuilder().WithObjects(registryObjects(t, config, password)...).Build(), "team", config, image.String())
	}
	err := remove("")
	require.ErrorContains(t, err, "the controller has no login to the kernel cache registry")
	require.False(t, IsPermanentDeleteError(err))

	err = remove("wrong")
	require.ErrorContains(t, err, "401")
	require.NotContains(t, err.Error(), "wrong", "no error shows the password")
	require.True(t, IsPermanentDeleteError(err))

	require.NoError(t, remove("secret"))
	reader := fake.NewClientBuilder().WithObjects(registryObjects(t, config, "secret")...).Build()
	require.ErrorIs(t, (&Probe{}).Check(t.Context(), 0, reader, "team", config, image.String()), ErrImageNotFound)
}

// Only a login makes a missing image certain.
func TestProbeWithThePullSecret(t *testing.T) {
	config, image := loginRegistry(t)
	missing := image.Context().Name() + testDigest
	for password, lost := range map[string]bool{"secret": true, "wrong": false, "": false} {
		reader := fake.NewClientBuilder().WithObjects(registryObjects(t, config, password)...).Build()
		require.NoError(t, (&Probe{}).Check(t.Context(), 0, reader, "team", config, image.String()), password)
		require.Equal(t, lost, errors.Is((&Probe{}).Check(t.Context(), 0, reader, "team", config, missing), ErrImageNotFound), password)
	}
}

// A registry that keeps its repositories in folders, such as Artifactory with one address for all.
func TestEndpointWithAPath(t *testing.T) {
	config, _ := loginRegistry(t)
	config.Endpoint += "/team"
	for repository, within := range map[string]bool{"team/cache": true, "team/ns/cache": true, "team": false, "team-b/cache": false, "other/team/cache": false} {
		_, err := imageWithinEndpoint(config, config.Host()+"/"+repository+testDigest)
		if within {
			require.NoError(t, err, repository)
		} else {
			require.ErrorContains(t, err, "outside configured endpoint", repository)
		}
	}
}

// The controller deletes an image in the folder of the endpoint, and none next to it.
func TestDeleteControllerImageInAFolder(t *testing.T) {
	config, image := loginRegistry(t)
	objects := registryObjects(t, config, "secret")
	reader := fake.NewClientBuilder().WithObjects(objects...).Build()
	config.Endpoint += "/other"
	err := DeleteControllerImage(t.Context(), reader, "team", config, image.String())
	require.ErrorContains(t, err, "outside configured endpoint")
	require.True(t, IsPermanentDeleteError(err))
	config.Endpoint = config.Host() + "/team"
	require.NoError(t, DeleteControllerImage(t.Context(), reader, "team", config, image.String()))
	require.ErrorIs(t, (&Probe{}).Check(t.Context(), 0, reader, "team", config, image.String()), ErrImageNotFound)
}

// The login goes to no other registry than the configured one.
func TestNewControllerAuthenticatorKeepsThePullSecretToTheEndpoint(t *testing.T) {
	config, _ := loginRegistry(t)
	secret := registryObjects(t, config, "secret")[1].(*corev1.Secret)
	secret.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"other.example":{"username":"controller","password":"secret"}}}`)
	authenticator, err := NewControllerAuthenticator(t.Context(), fake.NewClientBuilder().WithObjects(secret).Build(), config, "other.example/team/cache:latest")
	require.Nil(t, authenticator)
	require.ErrorContains(t, err, "outside configured endpoint")
}

func serviceAccountTokenRegistryConfig() kernelcacheconfig.KernelCacheRegistryConfig {
	return kernelcacheconfig.KernelCacheRegistryConfig{
		Endpoint: "registry.example:5000",
		Auth:     kernelcacheconfig.KernelCacheRegistryAuth{Type: kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken},
	}
}
