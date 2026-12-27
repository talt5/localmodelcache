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
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/constants"
)

const openShiftRegistry = `{"enabled": true, "artifactSecurity": {"mode": "none"}, "registry": {
	"endpoint": "image-registry.openshift-image-registry.svc:5000",
	"auth": {"type": "serviceAccountToken", "pushRoleRef": {"kind": "ClusterRole", "name": "system:image-builder"}, "pullRoleRef": {"kind": "ClusterRole", "name": "system:image-puller"}}}}`

func pullSecrets(names ...string) []corev1.LocalObjectReference {
	refs := make([]corev1.LocalObjectReference, len(names))
	for index, name := range names {
		refs[index].Name = name
	}
	return refs
}

// A Pod that lists pull secrets gets none of its ServiceAccount's, and so not the login to the registry
// of OpenShift, which holds its cache. The Pod keeps its kernel cache: another secret may have a login.
func TestPodMutatorWarnsAboutPullSecretsWithoutTheRegistryLogin(t *testing.T) {
	account := func(name, login string) *corev1.ServiceAccount {
		account := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"}}
		if login != "" {
			account.Annotations = map[string]string{"openshift.io/internal-registry-pull-secret-ref": login}
			account.ImagePullSecrets = pullSecrets(login)
		}
		return account
	}
	for name, test := range map[string]struct {
		config   string
		account  string
		secrets  []string
		accounts []client.Object
		login    string
	}{
		"only a secret of its own":      {secrets: []string{"quay"}, accounts: []client.Object{account("default", "default-dockercfg-abcde")}, login: "default-dockercfg-abcde"},
		"another ServiceAccount":        {account: "vllm", secrets: []string{"quay"}, accounts: []client.Object{account("default", ""), account("vllm", "vllm-dockercfg-abcde")}, login: "vllm-dockercfg-abcde"},
		"the login of another account":  {account: "vllm", secrets: []string{"default-dockercfg-abcde"}, accounts: []client.Object{account("vllm", "vllm-dockercfg-abcde")}, login: "vllm-dockercfg-abcde"},
		"both":                          {secrets: []string{"quay", "default-dockercfg-abcde"}, accounts: []client.Object{account("default", "default-dockercfg-abcde")}},
		"no secrets":                    {accounts: []client.Object{account("default", "default-dockercfg-abcde")}},
		"an account without a login":    {secrets: []string{"quay"}, accounts: []client.Object{account("default", "")}},
		"no account":                    {secrets: []string{"quay"}},
		"a registry with another login": {config: enabledKernelCache, secrets: []string{"quay"}, accounts: []client.Object{account("default", "default-dockercfg-abcde")}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPodMutatorFixture()
			fixture.pod.Spec.ServiceAccountName = test.account
			fixture.pod.Spec.ImagePullSecrets = pullSecrets(test.secrets...)
			config := test.config
			if config == "" {
				config = openShiftRegistry
			}
			mutator := fixture.mutator(t, config, test.accounts...)
			recorder := &eventRecorder{}
			mutator.Recorder = recorder
			response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
			require.True(t, response.Allowed, response.Result)
			require.Equal(t, "vllm", patchedLabel(response), "the Pod keeps its kernel cache")
			if test.login == "" {
				require.Empty(t, response.Warnings)
				require.Empty(t, recorder.events)
				return
			}
			serviceAccount := test.account
			if serviceAccount == "" {
				serviceAccount = "default"
			}
			require.Equal(t, []string{"kernel cache: the Pod's imagePullSecrets leave out " + test.login + ", the login of its ServiceAccount " + serviceAccount +
				" to the registry of its kernel caches, so the node may not be allowed to pull them. Link the secrets that the Pod lists to the ServiceAccount, " +
				"and remove imagePullSecrets from the Pod template: the Pod then gets all of them"}, response.Warnings)
			require.Len(t, recorder.events, 1)
			require.Contains(t, recorder.events[0], " Warning KernelCacheWarning ")
		})
	}
}

// A ServiceAccount that cannot be read costs the Pod only the warning.
func TestPodMutatorKeepsTheKernelCacheWithoutTheServiceAccount(t *testing.T) {
	fixture := newPodMutatorFixture()
	fixture.pod.Spec.ImagePullSecrets = pullSecrets("quay")
	mutator := fixture.mutator(t, openShiftRegistry)
	mutator.Client = interceptor.NewClient(mutator.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, base client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, isAccount := object.(*corev1.ServiceAccount); isAccount {
				return errors.New("the API server does not answer")
			}
			return base.Get(ctx, key, object, options...)
		},
	})
	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Warnings)
	require.Equal(t, "vllm", patchedLabel(response))
}

// With auth type pullSecret, a Pod captures with a pull secret of its own, and the node pulls its cache
// with it. A Pod without a login keeps its kernel cache, and does not capture.
func TestPodMutatorLooksForTheRegistryLoginInThePullSecrets(t *testing.T) {
	login := func(name, registry string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name}, Type: corev1.SecretTypeDockerConfigJson,
			Data: map[string][]byte{corev1.DockerConfigJsonKey: fmt.Appendf(nil, `{"auths":{%q:{"username":"user","password":"hidden"}}}`, registry)},
		}
	}
	const problem = "the Pod has no login to the kernel cache registry registry.example: %s. Add a pull secret with one to its ServiceAccount default, " +
		"or to imagePullSecrets if the Pod template lists any"
	for name, test := range map[string]struct {
		secrets []string
		problem string
	}{
		"a login":            {secrets: []string{"artifactory"}},
		"among others":       {secrets: []string{"quay", "artifactory"}},
		"no pull secret":     {problem: fmt.Sprintf(problem, "it has no pull secret")},
		"another registry":   {secrets: []string{"quay"}, problem: fmt.Sprintf(problem, "its pull secret quay has no user name and password for it")},
		"a missing Secret":   {secrets: []string{"gone"}, problem: fmt.Sprintf(problem, "its pull secret gone does not exist")},
		"the wrong registry": {secrets: []string{"other"}, problem: fmt.Sprintf(problem, "its pull secret other has no user name and password for it")},
	} {
		t.Run(name, func(t *testing.T) {
			for _, cached := range []bool{false, true} {
				cluster := newGPUCluster(t)
				_, err := cluster.mutator.Clientset.CoreV1().ConfigMaps(constants.SystemNamespace).Update(t.Context(), &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.LocalModelConfigMapName},
					Data: map[string]string{"kernelcache": `{"enabled": true, "artifactSecurity": {"mode": "none"}, "registry": {"endpoint": "registry.example",
						"auth": {"type": "pullSecret", "pullSecretName": "kernel-cache"}}}`},
				}, metav1.UpdateOptions{})
				require.NoError(t, err)
				for _, secret := range []*corev1.Secret{login("artifactory", "registry.example"), login("quay", "quay.example"), login("other", "registry.example:5000")} {
					require.NoError(t, cluster.mutator.Client.Create(t.Context(), secret))
				}
				if cached {
					cluster.addNode(t, "worker", "nvidia.com/gpu", []string{teslaT4}, cluster.cache(t, "cache", teslaT4))
				}
				cluster.pod.Spec.ImagePullSecrets = pullSecrets(test.secrets...)
				request := podCreateRequest(t, cluster.pod)
				response := cluster.mutator.Handle(t.Context(), request)
				switch {
				case test.problem == "":
					require.Empty(t, response.Warnings)
				case cached:
					require.Equal(t, []string{"kernel cache: the node may not be allowed to pull the kernel caches of the Pod: " + test.problem}, response.Warnings)
				default:
					require.Equal(t, []string{"kernel cache capture skipped: " + test.problem}, response.Warnings)
				}
				response.Warnings = nil
				pod := patchedPod(t, request, response)
				require.Equal(t, !cached && test.problem == "", hasCapturePlan(pod))
				require.Equal(t, cached, len(kernelCacheVolumes(pod)) > 0, "the Pod keeps its cache")
				require.ElementsMatch(t, cluster.pod.Spec.ImagePullSecrets, pod.Spec.ImagePullSecrets, "the webhook changes no pull secrets")
			}
		})
	}
}

func kernelCacheVolumes(pod *corev1.Pod) []corev1.Volume {
	var volumes []corev1.Volume
	for _, volume := range pod.Spec.Volumes {
		if volume.Image != nil {
			volumes = append(volumes, volume)
		}
	}
	return volumes
}
