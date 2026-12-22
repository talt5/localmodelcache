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

package jobs

import (
	"maps"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/credentials"
	pkgtypes "github.com/talt5/localmodelcache/pkg/types"
)

func storageContainer(name string, container corev1.Container, formats ...v1alpha1.SupportedUriFormat) *v1alpha1.ClusterStorageContainer {
	return &v1alpha1.ClusterStorageContainer{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.StorageContainerSpec{
			Container:           container,
			SupportedUriFormats: formats,
			WorkloadType:        v1alpha1.LocalModelDownloadJob,
		},
	}
}

func fakeClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestResolveDownload(t *testing.T) {
	config := &pkgtypes.StorageInitializerConfig{Image: "reg/init:v1", MemoryLimit: "1Gi"}
	configured := ContainerFromConfig(config)
	env := []corev1.EnvVar{{Name: "AWS_ENDPOINT_URL", Value: "https://s5.internal"}}

	alias := storageContainer("b-alias", corev1.Container{Name: "s5", Args: []string{"ignored"}},
		v1alpha1.SupportedUriFormat{Prefix: "s5-cmd://", TargetPrefix: "s3://", Env: env, ServiceAccountName: "s5-reader"},
		v1alpha1.SupportedUriFormat{Prefix: "myreg://", TargetPrefix: "oci+native://"})
	custom := storageContainer("c-custom", corev1.Container{
		Name: "custom", Image: "reg/custom:v2",
		Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")}},
	}, v1alpha1.SupportedUriFormat{Prefix: "s5-cmd://"}, v1alpha1.SupportedUriFormat{Prefix: "gs://"})
	disabled := storageContainer("a-disabled", corev1.Container{Name: "off", Image: "reg/off"}, v1alpha1.SupportedUriFormat{Prefix: "s5-cmd://"})
	disabled.Disabled = ptr.To(true)
	initContainer := storageContainer("a-init", corev1.Container{Name: "init", Image: "reg/init"}, v1alpha1.SupportedUriFormat{Prefix: "s5-cmd://"})
	initContainer.Spec.WorkloadType = v1alpha1.InitContainer
	cl := fakeClient(t, custom, alias, disabled, initContainer)

	tests := map[string]struct {
		uri  string
		want Download
	}{
		"alias, by name before c-custom": {
			uri: "s5-cmd://bucket/model",
			want: Download{
				Container:          &corev1.Container{Name: "s5", Image: "reg/init:v1", Args: []string{"ignored"}, Resources: configured.Resources},
				URI:                "s3://bucket/model",
				Env:                env,
				ServiceAccountName: "s5-reader",
				Spec:               "matched",
			},
		},
		"alias to OCI is normalised": {
			uri:  "myreg://reg/img:tag",
			want: Download{Container: &corev1.Container{Name: "s5", Image: "reg/init:v1", Args: []string{"ignored"}, Resources: configured.Resources}, URI: "oci://reg/img:tag", Spec: "matched"},
		},
		"own image and resources stay": {
			uri:  "gs://bucket/model",
			want: Download{Container: custom.Spec.Container.DeepCopy(), URI: "gs://bucket/model", Spec: "matched"},
		},
		"no match uses the configured container": {
			uri:  "oci+native://reg/img:tag",
			want: Download{Container: configured, URI: "oci://reg/img:tag"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveDownload(t.Context(), cl, config, tc.uri)
			require.NoError(t, err)
			require.Equal(t, tc.want.Spec == "", got.Spec == "", "a spec exactly when a ClusterStorageContainer matches")
			got.Spec = tc.want.Spec
			require.Equal(t, tc.want, *got)
		})
	}
}

func TestResolveDownloadSkipsInvalidRegex(t *testing.T) {
	// Sorted first, so that it is checked for every URI.
	bad := storageContainer("a-bad", corev1.Container{Name: "bad", Image: "reg/bad"},
		v1alpha1.SupportedUriFormat{Regex: "^s3://(unclosed"}, v1alpha1.SupportedUriFormat{Prefix: "gs://"})
	alias := storageContainer("b-alias", corev1.Container{Name: "s5"}, v1alpha1.SupportedUriFormat{Prefix: "s5-cmd://", TargetPrefix: "s3://"})
	cl := fakeClient(t, bad, alias)
	config := &pkgtypes.StorageInitializerConfig{Image: "reg/init:v1"}

	for uri, want := range map[string]struct{ image, uri string }{
		"s5-cmd://bucket/model": {"reg/init:v1", "s3://bucket/model"},
		"hf://org/model":        {"reg/init:v1", "hf://org/model"},
		"gs://bucket/model":     {"reg/bad", "gs://bucket/model"},
		"s3://bucket/model":     {"reg/init:v1", "s3://bucket/model"},
	} {
		got, err := ResolveDownload(t.Context(), cl, config, uri)
		require.NoError(t, err, uri)
		require.Equal(t, want.image, got.Container.Image, uri)
		require.Equal(t, want.uri, got.URI, uri)
	}
}

func TestDownloadSpec(t *testing.T) {
	format := v1alpha1.SupportedUriFormat{
		Prefix: "s5-cmd://", TargetPrefix: "s3://", ServiceAccountName: "s5-reader",
		Env: []corev1.EnvVar{{Name: "S3_ENDPOINT_URL", Value: "http://s3:8333"}},
	}
	alias := storageContainer("alias", corev1.Container{Name: "s5"}, format)
	other := storageContainer("other", corev1.Container{Name: "gs", Image: "reg/gs"}, v1alpha1.SupportedUriFormat{Prefix: "gs://"})
	spec := func(objects ...client.Object) string {
		t.Helper()
		got, err := ResolveDownload(t.Context(), fakeClient(t, objects...), &pkgtypes.StorageInitializerConfig{Image: "reg/init:v1"}, "s5-cmd://bucket/model")
		require.NoError(t, err)
		return got.Spec
	}
	base := spec(alias, other)
	require.NotEmpty(t, base)
	require.Equal(t, base, spec(alias.DeepCopy(), other.DeepCopy()), "stable")
	require.Empty(t, spec(other), "no ClusterStorageContainer matches")

	changedOther := other.DeepCopy()
	changedOther.Spec.Container.Image = "reg/gs:v2"
	require.Equal(t, base, spec(alias, changedOther), "a ClusterStorageContainer that does not match does not count")

	for name, change := range map[string]func(*v1alpha1.ClusterStorageContainer){
		"env": func(sc *v1alpha1.ClusterStorageContainer) {
			sc.Spec.SupportedUriFormats[0].Env[0].Value = "http://other:8333"
		},
		"targetPrefix": func(sc *v1alpha1.ClusterStorageContainer) { sc.Spec.SupportedUriFormats[0].TargetPrefix = "gs://" },
		"serviceAccountName": func(sc *v1alpha1.ClusterStorageContainer) {
			sc.Spec.SupportedUriFormats[0].ServiceAccountName = "other"
		},
		"image": func(sc *v1alpha1.ClusterStorageContainer) { sc.Spec.Container.Image = "reg/s5cmd:v2" },
		"securityContext": func(sc *v1alpha1.ClusterStorageContainer) {
			sc.Spec.Container.SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To(int64(1000))}
		},
	} {
		changed := alias.DeepCopy()
		change(changed)
		require.NotEqual(t, base, spec(changed, other), name)
	}
	first := storageContainer("a-first", corev1.Container{Name: "s5"}, format)
	require.NotEqual(t, base, spec(alias, first), "another ClusterStorageContainer matches first")
}

func TestApplyEnv(t *testing.T) {
	container := &corev1.Container{Env: []corev1.EnvVar{
		{Name: "A", Value: "1"},
		{Name: "B", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "k"}}},
		{Name: "A", Value: "2"},
		{Name: "C", Value: "3"},
	}}
	ApplyEnv(container, []corev1.EnvVar{{Name: "B", Value: "new"}, {Name: "A", Value: "x"}, {Name: "D", Value: "4"}})
	require.Equal(t, []corev1.EnvVar{
		{Name: "C", Value: "3"},
		{Name: "B", Value: "new"},
		{Name: "A", Value: "x"},
		{Name: "D", Value: "4"},
	}, container.Env)
}

func TestApplySettings(t *testing.T) {
	for name, tc := range map[string]struct {
		config      *pkgtypes.StorageInitializerConfig
		uri         string
		env         []corev1.EnvVar
		want        map[string]string
		wantVolumes int
	}{
		"no settings": {uri: "https://git.corp.example/model.git"},
		"settings that are not set": {
			config: &pkgtypes.StorageInitializerConfig{}, uri: "oci://registry.example/model",
		},
		"private hosts": {
			config: &pkgtypes.StorageInitializerConfig{AllowedPrivateHosts: []string{"git.corp.example", "*.blob.core.windows.net"}},
			uri:    "https://git.corp.example/model.git",
			want:   map[string]string{constants.AllowedPrivateHostsEnvVarKey: "git.corp.example,*.blob.core.windows.net"},
		},
		"a registry without TLS": {
			config: &pkgtypes.StorageInitializerConfig{OciInsecureRegistry: true}, uri: "oci://registry.example/model",
			want: map[string]string{credentials.OciInsecureRegistryEnvVar: "true"},
		},
		"another source does not read the setting of registries": {
			config: &pkgtypes.StorageInitializerConfig{OciInsecureRegistry: true}, uri: "hf://org/model",
		},
		"a CA bundle": {
			config: &pkgtypes.StorageInitializerConfig{CaBundleConfigMapName: "corp-ca"}, uri: "hf://org/model",
			want: map[string]string{
				constants.CaBundleConfigMapNameEnvVarKey:   "corp-ca",
				constants.CaBundleVolumeMountPathEnvVarKey: constants.DefaultCaBundleVolumeMountPath,
			},
			wantVolumes: 1,
		},
		"the variables of the URI format win": {
			config: &pkgtypes.StorageInitializerConfig{AllowedPrivateHosts: []string{"*"}}, uri: "https://git.corp.example/model.git",
			env:  []corev1.EnvVar{{Name: constants.AllowedPrivateHostsEnvVarKey, Value: "git.corp.example"}},
			want: map[string]string{constants.AllowedPrivateHostsEnvVarKey: "git.corp.example"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			container := &corev1.Container{Env: []corev1.EnvVar{{Name: "KEPT", Value: "yes"}}}
			var volumes []corev1.Volume
			ApplySettings(tc.config, &Download{URI: tc.uri, Env: tc.env}, container, &volumes)

			want := map[string]string{"KEPT": "yes"}
			maps.Copy(want, tc.want)
			require.Equal(t, want, envOf(container))
			require.Len(t, volumes, tc.wantVolumes)
			require.Len(t, container.VolumeMounts, tc.wantVolumes)
		})
	}
}

// envOf returns the variables of a container, with the Secret and key of those that come from one.
func envOf(container *corev1.Container) map[string]string {
	env := map[string]string{}
	for _, variable := range container.Env {
		env[variable.Name] = variable.Value
		if variable.ValueFrom != nil {
			env[variable.Name] += variable.ValueFrom.SecretKeyRef.Name + "/" + variable.ValueFrom.SecretKeyRef.Key
		}
	}
	return env
}

func TestInjectCredentials(t *testing.T) {
	const ns = "jobs"
	secret := func(name string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: map[string]string{"local.cache.ai/s3-endpoint": name + ".example"}},
			Data:       map[string][]byte{"awsAccessKeyID": []byte("id"), "awsSecretAccessKey": []byte("secret")},
		}
	}
	serviceAccount := func(name string, secrets ...corev1.ObjectReference) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Secrets: secrets}
	}
	one, two := corev1.ObjectReference{Name: "one"}, corev1.ObjectReference{Name: "two"}
	clientset := k8sfake.NewClientset(
		secret("one"), secret("two"), serviceAccount("default"),
		serviceAccount("cache-sa", one), serviceAccount("prefix-sa", two), serviceAccount("both-sa", one, two),
	)
	builder := credentials.NewCredentialBuilderFromConfig(nil, clientset, credentials.CredentialConfig{})
	from := func(secret string) map[string]string {
		return map[string]string{
			"AWS_ACCESS_KEY_ID": secret + "/awsAccessKeyID", "AWS_SECRET_ACCESS_KEY": secret + "/awsSecretAccessKey",
			"AWS_ENDPOINT_URL": "https://" + secret + ".example", "S3_ENDPOINT": secret + ".example",
		}
	}
	with := func(env map[string]string, name, value string) map[string]string {
		env[name] = value
		return env
	}
	parameters := func(parameters map[string]string) *v1alpha1.LocalModelStorageSpec {
		return &v1alpha1.LocalModelStorageSpec{Parameters: &parameters}
	}

	tests := map[string]struct {
		cacheServiceAccount, prefixServiceAccount string
		storage                                   *v1alpha1.LocalModelStorageSpec
		container                                 []corev1.EnvVar
		want                                      map[string]string
		wantError                                 bool
	}{
		"the prefix's service account":          {prefixServiceAccount: "prefix-sa", want: from("two")},
		"the cache's service account wins":      {cacheServiceAccount: "cache-sa", prefixServiceAccount: "prefix-sa", want: from("one")},
		"none":                                  {want: map[string]string{}},
		"a service account that does not exist": {cacheServiceAccount: "missing-sa", want: map[string]string{}, wantError: true},
		"the last of two Secrets wins":          {cacheServiceAccount: "both-sa", want: from("two")},
		"a Secret replaces the key of the ClusterStorageContainer": {
			cacheServiceAccount: "cache-sa", container: []corev1.EnvVar{{Name: "AWS_ACCESS_KEY_ID", Value: "plain"}}, want: from("one"),
		},
		"parameters without a key": {
			cacheServiceAccount: "cache-sa", storage: parameters(map[string]string{"region": "eu-north-1"}),
			want: with(from("one"), "STORAGE_OVERRIDE_CONFIG", `{"region":"eu-north-1","type":"s3"}`),
		},
		"parameters with a type, without a key and a service account": {
			storage: parameters(map[string]string{"type": "webhdfs"}),
			want:    map[string]string{"STORAGE_OVERRIDE_CONFIG": `{"type":"webhdfs"}`},
		},
		"parameters and a service account that does not exist": {
			cacheServiceAccount: "missing-sa", storage: parameters(map[string]string{"region": "eu-north-1"}),
			want: map[string]string{"STORAGE_OVERRIDE_CONFIG": `{"region":"eu-north-1","type":"s3"}`}, wantError: true,
		},
		"no parameters and no key": {
			cacheServiceAccount: "cache-sa", storage: parameters(map[string]string{}), want: from("one"),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			container := &corev1.Container{Args: []string{"s3://bucket/model", "/mnt/models"}, Env: tc.container}
			var volumes []corev1.Volume
			download := &Download{ServiceAccountName: tc.prefixServiceAccount}
			err := InjectCredentials(t.Context(), builder, logr.Discard(), container, &volumes,
				download.CredentialServiceAccount(tc.cacheServiceAccount), tc.storage, ns)
			require.Equal(t, tc.wantError, err != nil, "%v", err)
			got := envOf(container)
			delete(got, "S3_USE_HTTPS")
			require.Equal(t, tc.want, got)
		})
	}
}
