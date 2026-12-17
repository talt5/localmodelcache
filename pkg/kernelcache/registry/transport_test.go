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
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/security/fixture"
)

func TestNewTransportAddsConfiguredCAToRootPool(t *testing.T) {
	ca := fixture.NewCA(t)
	_, leafPEM := ca.IssueLeaf(t)
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "registry-ca", Namespace: "workload"},
		Data:       map[string]string{"service-ca.crt": string(ca.CertPEM)},
	}
	reader := fake.NewClientBuilder().WithObjects(configMap).Build()

	transport, err := NewTransport(t.Context(), reader, "workload", kernelcacheconfig.KernelCacheRegistryConfig{
		CAConfigMapRef: &kernelcacheconfig.KernelCacheConfigMapKeyRef{Name: "registry-ca", Key: "service-ca.crt"},
	})
	require.NoError(t, err)

	leafBlock, _ := pem.Decode(leafPEM)
	require.NotNil(t, leafBlock)
	leaf, err := x509.ParseCertificate(leafBlock.Bytes)
	require.NoError(t, err)
	tlsConfig := transport.(*http.Transport).TLSClientConfig
	require.NotNil(t, tlsConfig)
	_, err = leaf.Verify(x509.VerifyOptions{Roots: tlsConfig.RootCAs, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning}})
	require.NoError(t, err)
}

// A namespace that is being deleted loses its ConfigMaps before the controller has deleted the
// images of its kernel caches.
func TestNewTransportFindsTheCAInTheControllerNamespace(t *testing.T) {
	workloadCA, controllerCA := fixture.NewCA(t), fixture.NewCA(t)
	configMap := func(namespace string, ca *fixture.TestCA) client.Object {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "registry-ca", Namespace: namespace},
			Data:       map[string]string{"ca.crt": string(ca.CertPEM)},
		}
	}
	config := kernelcacheconfig.KernelCacheRegistryConfig{CAConfigMapRef: &kernelcacheconfig.KernelCacheConfigMapKeyRef{Name: "registry-ca", Key: "ca.crt"}}
	for _, tc := range []struct {
		name       string
		configMaps []client.Object
		trusted    *fixture.TestCA
	}{
		{name: "only there", configMaps: []client.Object{configMap(constants.SystemNamespace, controllerCA)}, trusted: controllerCA},
		{
			name:       "the workload namespace has its own",
			configMaps: []client.Object{configMap("workload", workloadCA), configMap(constants.SystemNamespace, controllerCA)}, trusted: workloadCA,
		},
		{name: "nowhere", configMaps: []client.Object{configMap("other", controllerCA)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			transport, err := NewTransport(t.Context(), fake.NewClientBuilder().WithObjects(tc.configMaps...).Build(), "workload", config)
			if tc.trusted == nil {
				require.True(t, apierrors.IsNotFound(err), "%v", err)
				require.ErrorContains(t, err, "workload/registry-ca")
				require.ErrorContains(t, err, constants.SystemNamespace)
				return
			}
			require.NoError(t, err)
			roots := transport.(*http.Transport).TLSClientConfig.RootCAs
			for _, ca := range []*fixture.TestCA{workloadCA, controllerCA} {
				_, err := ca.Cert.Verify(x509.VerifyOptions{Roots: roots})
				require.Equal(t, ca == tc.trusted, err == nil, "%v", err)
			}
		})
	}
}

func TestNewTransportRejectsInvalidConfiguredCA(t *testing.T) {
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "registry-ca", Namespace: "workload"},
		Data:       map[string]string{"service-ca.crt": "not a certificate"},
	}
	reader := fake.NewClientBuilder().WithObjects(configMap).Build()

	_, err := NewTransport(context.Background(), reader, "workload", kernelcacheconfig.KernelCacheRegistryConfig{
		CAConfigMapRef: &kernelcacheconfig.KernelCacheConfigMapKeyRef{Name: "registry-ca", Key: "service-ca.crt"},
	})
	require.EqualError(t, err, "registry CA ConfigMap workload/registry-ca: key \"service-ca.crt\" contains no valid CA certificate")
}

func TestNewTransportUsesExplicitInsecureMode(t *testing.T) {
	transport, err := NewTransport(context.Background(), nil, "workload", kernelcacheconfig.KernelCacheRegistryConfig{Insecure: true})
	require.NoError(t, err)
	require.True(t, transport.(*http.Transport).TLSClientConfig.InsecureSkipVerify)
}
