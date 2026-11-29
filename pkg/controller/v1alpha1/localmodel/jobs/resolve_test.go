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
			},
		},
		"alias to OCI is normalised": {
			uri:  "myreg://reg/img:tag",
			want: Download{Container: &corev1.Container{Name: "s5", Image: "reg/init:v1", Args: []string{"ignored"}, Resources: configured.Resources}, URI: "oci://reg/img:tag"},
		},
		"own image and resources stay": {
			uri:  "gs://bucket/model",
			want: Download{Container: custom.Spec.Container.DeepCopy(), URI: "gs://bucket/model"},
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
			require.Equal(t, tc.want, *got)
		})
	}
}

func TestResolveDownloadBadRegex(t *testing.T) {
	cl := fakeClient(t, storageContainer("bad", corev1.Container{Name: "c"}, v1alpha1.SupportedUriFormat{Regex: "("}))
	_, err := ResolveDownload(t.Context(), cl, nil, "s3://x")
	require.ErrorContains(t, err, "bad")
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

func TestInjectCredentialsServiceAccounts(t *testing.T) {
	const ns = "jobs"
	secret := func(name, key string) *corev1.Secret {
		return &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Data:       map[string][]byte{"awsAccessKeyID": []byte(key), "awsSecretAccessKey": []byte("secret")},
		}
	}
	serviceAccount := func(name, secretName string) *corev1.ServiceAccount {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Secrets: []corev1.ObjectReference{{Name: secretName}}}
	}
	clientset := k8sfake.NewClientset(
		secret("cache-secret", "cache"), serviceAccount("cache-sa", "cache-secret"),
		secret("prefix-secret", "prefix"), serviceAccount("prefix-sa", "prefix-secret"),
	)
	builder := credentials.NewCredentialBuilderFromConfig(nil, clientset, credentials.CredentialConfig{})

	tests := map[string]struct {
		cacheServiceAccount, prefixServiceAccount string
		secret                                    string
	}{
		"the prefix's service account":     {prefixServiceAccount: "prefix-sa", secret: "prefix-secret"},
		"the cache's service account wins": {cacheServiceAccount: "cache-sa", prefixServiceAccount: "prefix-sa", secret: "cache-secret"},
		"none":                             {},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			container := &corev1.Container{}
			var volumes []corev1.Volume
			download := &Download{ServiceAccountName: tc.prefixServiceAccount}
			require.NoError(t, InjectCredentials(t.Context(), builder, logr.Discard(), container, &volumes,
				download.CredentialServiceAccount(tc.cacheServiceAccount), nil, ns))
			var secretNames []string
			for _, env := range container.Env {
				if env.ValueFrom != nil && env.ValueFrom.SecretKeyRef != nil {
					secretNames = append(secretNames, env.ValueFrom.SecretKeyRef.Name)
				}
			}
			if tc.secret == "" {
				require.Empty(t, container.Env)
				return
			}
			require.NotEmpty(t, secretNames)
			for _, got := range secretNames {
				require.Equal(t, tc.secret, got)
			}
		})
	}
}
