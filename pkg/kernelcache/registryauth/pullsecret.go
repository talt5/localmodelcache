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

package registryauth

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// NoLoginError says that the pull secrets that should have a login to the registry have none. Its
// message names the Secrets, and nothing of what they hold.
type NoLoginError struct{ message string }

func (e *NoLoginError) Error() string { return e.message }

// PodLogin returns the login with which the capture of a Pod pushes to the registry, from the pull
// secrets of the Pod. The node pulls with them as well, so one that may only pull can be among them:
// the one with the name of the controller's Secret comes first, and then the first that has a login.
func PodLogin(ctx context.Context, reader client.Reader, pod *corev1.Pod, cfg kernelcacheconfig.KernelCacheRegistryConfig) (authn.AuthConfig, error) {
	names := make([]string, 0, len(pod.Spec.ImagePullSecrets))
	for _, reference := range pod.Spec.ImagePullSecrets {
		switch {
		case reference.Name == "" || slices.Contains(names, reference.Name):
		case reference.Name == cfg.Auth.PullSecretName:
			names = slices.Insert(names, 0, reference.Name)
		default:
			names = append(names, reference.Name)
		}
	}
	problems := []string{"it has no pull secret"}
	if len(names) > 0 {
		problems = nil
	}
	for _, name := range names {
		login, problem, err := secretLogin(ctx, reader, client.ObjectKey{Namespace: pod.Namespace, Name: name}, cfg.Endpoint+"/"+pod.Namespace)
		if err != nil {
			return authn.AuthConfig{}, err
		}
		if problem == "" {
			return login, nil
		}
		problems = append(problems, fmt.Sprintf("its pull secret %s %s", name, problem))
	}
	return authn.AuthConfig{}, &NoLoginError{fmt.Sprintf("the Pod has no login to the kernel cache registry %s: %s. Add a pull secret with one to its ServiceAccount %s, "+
		"or to imagePullSecrets if the Pod template lists any", cfg.Endpoint, strings.Join(problems, ", "), cmp.Or(pod.Spec.ServiceAccountName, "default"))}
}

// ControllerLogin returns the login of the controller for an image repository, or a folder of them,
// from the Secret auth.pullSecretName in the controller's namespace. It is there also when the
// namespace of a cache is being deleted, and with it its Secrets.
func ControllerLogin(ctx context.Context, reader client.Reader, cfg kernelcacheconfig.KernelCacheRegistryConfig, repository string) (authn.AuthConfig, error) {
	key := client.ObjectKey{Namespace: constants.SystemNamespace, Name: cfg.Auth.PullSecretName}
	login, problem, err := secretLogin(ctx, reader, key, repository)
	if err != nil {
		return authn.AuthConfig{}, err
	}
	if problem != "" {
		return authn.AuthConfig{}, &NoLoginError{fmt.Sprintf("the controller has no login to the kernel cache registry %s: the Secret %s, which registry.auth.pullSecretName names, %s",
			cfg.Endpoint, key, problem)}
	}
	return login, nil
}

// secretLogin returns the login that a pull secret has for an image repository, or a folder of them,
// or what is wrong with the Secret.
func secretLogin(ctx context.Context, reader client.Reader, key client.ObjectKey, repository string) (authn.AuthConfig, string, error) {
	secret := &corev1.Secret{}
	if err := reader.Get(ctx, key, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return authn.AuthConfig{}, "does not exist", nil
		}
		return authn.AuthConfig{}, "", fmt.Errorf("get the pull secret %s: %w", key, err)
	}
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return authn.AuthConfig{}, fmt.Sprintf("is not of type %s", corev1.SecretTypeDockerConfigJson), nil
	}
	var config struct {
		Auths map[string]authn.AuthConfig `json:"auths"`
	}
	// The error is left out, since it can quote the content of the Secret.
	if json.Unmarshal(secret.Data[corev1.DockerConfigJsonKey], &config) != nil {
		return authn.AuthConfig{}, "holds no valid Docker config", nil //nolint:nilerr // the problem says it
	}
	login, found := loginFor(config.Auths, repository)
	if !found {
		return authn.AuthConfig{}, "has no user name and password for it", nil
	}
	return login, "", nil
}

// loginFor returns the login of a Docker config for an image repository. Like the kubelet, it takes
// the most specific of the addresses that match.
func loginFor(auths map[string]authn.AuthConfig, repository string) (authn.AuthConfig, bool) {
	var login authn.AuthConfig
	best := ""
	for _, key := range slices.Sorted(maps.Keys(auths)) {
		address := loginAddress(key)
		if auths[key].Username != "" && auths[key].Password != "" && address >= best && addressMatches(address, repository) {
			best, login = address, auths[key]
		}
	}
	return login, best != ""
}

// loginAddress returns the registry, with an optional path, that a key of a Docker config names. The
// key can have a scheme, and the path of the registry's API.
func loginAddress(key string) string {
	if _, address, hasScheme := strings.Cut(key, "://"); hasScheme {
		key = address
	}
	host, folder, _ := strings.Cut(key, "/")
	for _, api := range []string{"v1/", "v2/"} {
		folder = strings.TrimPrefix(folder, api)
	}
	if folder == "" {
		return host
	}
	return host + "/" + folder
}

// addressMatches reports whether a login for an address counts for an image repository, by the rules
// of the kubelet, which pulls with the same Secrets: the ports are the same, a * in the address stands
// for a part of the host's name, and the path starts with that of the address.
func addressMatches(address, repository string) bool {
	addressHost, addressPath, _ := strings.Cut(address, "/")
	repositoryHost, repositoryPath, _ := strings.Cut(repository, "/")
	addressName, addressPort, _ := strings.Cut(strings.ToLower(addressHost), ":")
	repositoryName, repositoryPort, _ := strings.Cut(strings.ToLower(repositoryHost), ":")
	patterns, parts := strings.Split(addressName, "."), strings.Split(repositoryName, ".")
	if addressPort != repositoryPort || len(patterns) != len(parts) || !strings.HasPrefix(repositoryPath, addressPath) {
		return false
	}
	for index, pattern := range patterns {
		if matched, err := path.Match(pattern, parts[index]); err != nil || !matched {
			return false
		}
	}
	return true
}
