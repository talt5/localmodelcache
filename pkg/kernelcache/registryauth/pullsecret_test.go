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
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// pullSecret is what kubectl create secret docker-registry makes: a login for each registry, with the
// password <name>-password.
func pullSecret(namespace, name string, registries ...string) *corev1.Secret {
	auths := map[string]any{}
	for _, registry := range registries {
		auths[registry] = map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(name + ":" + name + "-password"))}
	}
	data, err := json.Marshal(map[string]any{"auths": auths})
	if err != nil {
		panic(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: data},
	}
}

func pullSecretConfig() kernelcacheconfig.KernelCacheRegistryConfig {
	return kernelcacheconfig.KernelCacheRegistryConfig{
		Endpoint: "registry.example",
		Auth:     kernelcacheconfig.KernelCacheRegistryAuth{Type: kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret, PullSecretName: "kernel-cache"},
	}
}

func podWithPullSecrets(names ...string) *corev1.Pod {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "runtime", Namespace: "team"}, Spec: corev1.PodSpec{ServiceAccountName: "vllm"}}
	for _, name := range names {
		pod.Spec.ImagePullSecrets = append(pod.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
	}
	return pod
}

// The node pulls with the same Secrets, so a login counts for the same images as with the kubelet.
func TestLoginForMatchesLikeTheKubelet(t *testing.T) {
	for name, test := range map[string]struct {
		keys       []string
		repository string
		want       string
	}{
		"the host":                         {keys: []string{"registry.example"}, repository: "registry.example/team/cache", want: "registry.example"},
		"in capitals":                      {keys: []string{"Registry.Example"}, repository: "registry.example/team/cache", want: "Registry.Example"},
		"with a scheme":                    {keys: []string{"https://registry.example"}, repository: "registry.example/team/cache", want: "https://registry.example"},
		"with the path of the API":         {keys: []string{"https://registry.example/v2/"}, repository: "registry.example/team/cache", want: "https://registry.example/v2/"},
		"the host and port":                {keys: []string{"registry.example:5000"}, repository: "registry.example:5000/team/cache", want: "registry.example:5000"},
		"another port":                     {keys: []string{"registry.example:5001"}, repository: "registry.example:5000/team/cache"},
		"no port":                          {keys: []string{"registry.example"}, repository: "registry.example:5000/team/cache"},
		"another host":                     {keys: []string{"quay.example"}, repository: "registry.example/team/cache"},
		"a host that ends the same":        {keys: []string{"example"}, repository: "registry.example/team/cache"},
		"a longer host":                    {keys: []string{"registry.example.org"}, repository: "registry.example/team/cache"},
		"any host of a domain":             {keys: []string{"*.example"}, repository: "registry.example/team/cache", want: "*.example"},
		"* is one part of the name":        {keys: []string{"*.example"}, repository: "a.registry.example/team/cache"},
		"the host before a pattern":        {keys: []string{"*.example", "registry.example"}, repository: "registry.example/team/cache", want: "registry.example"},
		"a folder of the registry":         {keys: []string{"registry.example/team"}, repository: "registry.example/team/cache", want: "registry.example/team"},
		"another folder":                   {keys: []string{"registry.example/other"}, repository: "registry.example/team/cache"},
		"the folder before the whole host": {keys: []string{"registry.example", "https://registry.example/team", "registry.example/other"}, repository: "registry.example/team/cache", want: "https://registry.example/team"},
		"no keys":                          {repository: "registry.example/team/cache"},
	} {
		t.Run(name, func(t *testing.T) {
			auths := map[string]authn.AuthConfig{}
			for _, key := range test.keys {
				auths[key] = authn.AuthConfig{Username: key, Password: "password"}
			}
			login, found := loginFor(auths, test.repository)
			require.Equal(t, test.want != "", found)
			require.Equal(t, test.want, login.Username)
		})
	}

	// Such as from the config.json of a desktop, whose passwords are in the system's keychain.
	_, found := loginFor(map[string]authn.AuthConfig{"registry.example": {}}, "registry.example/team/cache")
	require.False(t, found, "an entry without a password is no login")
}

func TestPodLogin(t *testing.T) {
	notJSON := pullSecret("team", "broken")
	notJSON.Data[corev1.DockerConfigJsonKey] = []byte(`{"auths":{"registry.example":{"auth":"hunter2"}}}`)
	opaque := pullSecret("team", "opaque", "registry.example")
	opaque.Type = corev1.SecretTypeOpaque
	reader := fake.NewClientBuilder().WithObjects(
		pullSecret("team", "kernel-cache", "registry.example"), pullSecret("team", "read-only", "registry.example"), pullSecret("team", "quay", "quay.example"),
		pullSecret("other", "elsewhere", "registry.example"), pullSecret("team", "folder", "registry.example/team"), notJSON, opaque,
	).Build()
	const advice = ". Add a pull secret with one to its ServiceAccount vllm, or to imagePullSecrets if the Pod template lists any"
	for name, test := range map[string]struct {
		secrets []string
		user    string
		problem string
	}{
		"its only pull secret":                     {secrets: []string{"read-only"}, user: "read-only"},
		"the first with a login":                   {secrets: []string{"quay", "missing", "read-only"}, user: "read-only"},
		"the one named like the controller's":      {secrets: []string{"read-only", "kernel-cache"}, user: "kernel-cache"},
		"a login for the folder of the namespace":  {secrets: []string{"folder"}, user: "folder"},
		"no pull secret":                           {problem: "it has no pull secret"},
		"a login to another registry":              {secrets: []string{"quay"}, problem: "its pull secret quay has no user name and password for it"},
		"a Secret that does not exist, or another": {secrets: []string{"elsewhere", "opaque"}, problem: "its pull secret elsewhere does not exist, its pull secret opaque is not of type kubernetes.io/dockerconfigjson"},
		"a Secret that is not valid":               {secrets: []string{"broken"}, problem: "its pull secret broken holds no valid Docker config"},
	} {
		t.Run(name, func(t *testing.T) {
			login, err := PodLogin(t.Context(), reader, podWithPullSecrets(test.secrets...), pullSecretConfig())
			if test.problem != "" {
				noLogin := &NoLoginError{}
				require.ErrorAs(t, err, &noLogin)
				require.EqualError(t, err, "the Pod has no login to the kernel cache registry registry.example: "+test.problem+advice)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.user, login.Username)
			require.Equal(t, test.user+"-password", login.Password)
		})
	}
}

// The controller has a login of its own: one of a namespace is gone with it, before its images are deleted.
func TestControllerLoginIsInItsOwnNamespace(t *testing.T) {
	reader := fake.NewClientBuilder().WithObjects(pullSecret("team", "kernel-cache", "registry.example")).Build()
	_, err := ControllerLogin(t.Context(), reader, pullSecretConfig(), "registry.example/team/cache")
	noLogin := &NoLoginError{}
	require.ErrorAs(t, err, &noLogin)
	require.EqualError(t, err, "the controller has no login to the kernel cache registry registry.example: the Secret "+constants.SystemNamespace+
		"/kernel-cache, which registry.auth.pullSecretName names, does not exist")

	require.NoError(t, reader.Create(t.Context(), pullSecret(constants.SystemNamespace, "kernel-cache", "registry.example")))
	login, err := ControllerLogin(t.Context(), reader, pullSecretConfig(), "registry.example/team/cache")
	require.NoError(t, err)
	require.Equal(t, "kernel-cache", login.Username)
}

// The Secret of the capture gets the one login that it needs, and none of the others in the pull secret.
func TestIssueForCaptureFromAPullSecret(t *testing.T) {
	pod := podWithPullSecrets("both")
	pod.UID = types.UID("pod-uid")
	pod.Annotations = map[string]string{AccessSecretAnnotation: AccessNamePrefix + "test"}
	source := pullSecret("team", "both", "registry.example", "quay.example")
	reader := fake.NewClientBuilder().WithObjects(source).Build()
	clientset := kubernetesfake.NewSimpleClientset(pod)
	credentials := &Credentials{Client: clientset, Reader: reader}

	issued, err := credentials.IssueForCapture(t.Context(), pod, "capture", pullSecretConfig())
	require.NoError(t, err)
	require.Len(t, issued.Data, 1)
	require.True(t, ownedByPod(issued, pod), "the Secret goes with the Pod")
	require.NotContains(t, string(issued.Data[AccessKey]), "quay.example")
	var access RegistryCredential
	require.NoError(t, json.Unmarshal(issued.Data[AccessKey], &access))
	require.Equal(t, []string{"registry.example", "both", "both-password"}, []string{access.Registry, access.Username, access.Token})
	require.Greater(t, time.Until(access.ExpiresAt.Time), time.Hour, "it outlasts the capture")
	for _, action := range clientset.Actions() {
		require.NotEqual(t, "serviceaccounts", action.GetResource().Resource, "no token is requested")
	}

	// The capture program compares the host only, and the login can be for the folder.
	inFolder := podWithPullSecrets("folder")
	inFolder.Name, inFolder.UID, inFolder.Annotations = "folder", types.UID("folder-uid"), map[string]string{AccessSecretAnnotation: AccessNamePrefix + "folder"}
	_, err = clientset.CoreV1().Pods("team").Create(t.Context(), inFolder, metav1.CreateOptions{})
	require.NoError(t, err)
	require.NoError(t, reader.Create(t.Context(), pullSecret("team", "folder", "registry.example/docker-local")))
	config := pullSecretConfig()
	config.Endpoint = "registry.example/docker-local"
	issued, err = credentials.IssueForCapture(t.Context(), inFolder, "capture", config)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(issued.Data[AccessKey], &access))
	require.Equal(t, []string{"registry.example", "folder"}, []string{access.Registry, access.Username})

	other := podWithPullSecrets()
	other.Name, other.UID, other.Annotations = "other", types.UID("other-uid"), map[string]string{AccessSecretAnnotation: AccessNamePrefix + "other"}
	_, err = clientset.CoreV1().Pods("team").Create(t.Context(), other, metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = credentials.IssueForCapture(t.Context(), other, "capture", pullSecretConfig())
	noLogin := &NoLoginError{}
	require.ErrorAs(t, err, &noLogin)
}

// An API server that does not answer is no missing login: the caller tries again.
func TestPodLoginReportsAnErrorOfTheAPIServer(t *testing.T) {
	reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("etcd is down")
		},
	}).Build()
	_, err := PodLogin(t.Context(), reader, podWithPullSecrets("kernel-cache"), pullSecretConfig())
	require.ErrorContains(t, err, "get the pull secret team/kernel-cache: etcd is down")
	noLogin := &NoLoginError{}
	require.NotErrorAs(t, err, &noLogin)
}
