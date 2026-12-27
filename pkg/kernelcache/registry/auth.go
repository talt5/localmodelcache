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
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
)

const serviceAccountMountPath = "/var/run/secrets/kubernetes.io/serviceaccount"

var projectedCredentialPath = path.Join(serviceAccountMountPath, "token")

var readServiceAccountToken = os.ReadFile

// RegistryAccess contains the registry connection settings used by the
// localmodel controller for artifact signing and verification.
type RegistryAccess struct {
	Transport     http.RoundTripper
	Authenticator authn.Authenticator
	Insecure      bool
}

// NewControllerRegistryAccess builds registry connection settings for an image
// in a workload namespace. It loads the configured CA bundle and obtains the
// controller's credential when registry authentication is enabled.
func NewControllerRegistryAccess(ctx context.Context, reader client.Reader, namespace string, config kernelcacheconfig.KernelCacheRegistryConfig, imageRef string) (RegistryAccess, error) {
	transport, err := NewTransport(ctx, reader, namespace, config)
	if err != nil {
		return RegistryAccess{}, err
	}
	authenticator, err := NewControllerAuthenticator(ctx, reader, config, imageRef)
	if err != nil {
		return RegistryAccess{}, err
	}
	return RegistryAccess{Transport: transport, Authenticator: authenticator, Insecure: config.Insecure}, nil
}

// NewControllerAuthenticator returns the login of the controller to the configured registry, for an
// image there, or nil when the registry asks for none: the token of the controller's ServiceAccount, or
// the login of its pull secret. It is read each time, so that a rotated one is picked up without
// restarting the controller.
func NewControllerAuthenticator(ctx context.Context, reader client.Reader, config kernelcacheconfig.KernelCacheRegistryConfig, imageRef string) (authn.Authenticator, error) {
	switch config.Auth.Type {
	case "", kernelcacheconfig.KernelCacheRegistryAuthTypeNone:
		return nil, nil
	case kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken, kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret:
	default:
		return nil, fmt.Errorf("unsupported registry authentication provider %q", config.Auth.Type)
	}

	ref, err := imageWithinEndpoint(config, imageRef)
	if err != nil {
		return nil, err
	}
	if config.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret {
		if reader == nil {
			return nil, errors.New("the login of a pull secret needs a reader")
		}
		login, err := registryauth.ControllerLogin(ctx, reader, config, ref.Context().Name())
		if err != nil {
			return nil, err
		}
		return authn.FromConfig(login), nil
	}

	token, err := readServiceAccountToken(projectedCredentialPath)
	if err != nil {
		return nil, fmt.Errorf("read controller ServiceAccount token: %w", err)
	}
	if token = []byte(strings.TrimSpace(string(token))); len(token) == 0 {
		return nil, errors.New("controller ServiceAccount token is empty")
	}
	return authn.FromConfig(authn.AuthConfig{Username: "unused", Password: string(token)}), nil
}

// imageWithinEndpoint parses an image reference, and returns an error unless the image is in the
// configured registry.
func imageWithinEndpoint(config kernelcacheconfig.KernelCacheRegistryConfig, imageRef string) (name.Reference, error) {
	options := []name.Option{}
	if config.Insecure {
		options = append(options, name.Insecure)
	}
	ref, err := name.ParseReference(imageRef, options...)
	if err != nil {
		return nil, fmt.Errorf("parse registry image reference %q: %w", imageRef, err)
	}
	configured, err := name.NewRegistry(config.Host(), name.StrictValidation)
	if err != nil {
		return nil, fmt.Errorf("parse configured registry endpoint %q: %w", config.Endpoint, err)
	}
	if !strings.EqualFold(ref.Context().RegistryStr(), configured.RegistryStr()) {
		return nil, fmt.Errorf("registry image %q is outside configured endpoint %q", ref.Context().RegistryStr(), configured.RegistryStr())
	}
	if _, folder, _ := strings.Cut(config.Endpoint, "/"); folder != "" && !strings.HasPrefix(ref.Context().RepositoryStr(), folder+"/") {
		return nil, fmt.Errorf("registry image %q is outside configured endpoint %q", ref.Context().Name(), config.Endpoint)
	}
	return ref, nil
}
