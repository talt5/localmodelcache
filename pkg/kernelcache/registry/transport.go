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

// Package registry builds OCI registry clients from KernelCache configuration.
package registry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// NewTransport returns an HTTP transport that trusts the system certificate
// pool and, when configured, the registry CA bundle in the workload namespace,
// or in the controller's when the workload namespace has none. The returned
// transport is a clone and never mutates http.DefaultTransport.
func NewTransport(ctx context.Context, reader client.Reader, namespace string, config kernelcacheconfig.KernelCacheRegistryConfig) (http.RoundTripper, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if config.Insecure {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true} // #nosec G402 -- explicit registry.insecure opt-in
		return transport, nil
	}

	ref := config.CAConfigMapRef
	if ref == nil {
		return transport, nil
	}
	if reader == nil {
		return nil, fmt.Errorf("registry CA ConfigMap %q: no reader configured", ref.Name)
	}

	configMap, err := registryCAConfigMap(ctx, reader, namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	caPEM, ok := configMap.Data[ref.Key]
	if !ok || caPEM == "" {
		return nil, fmt.Errorf("registry CA ConfigMap %s/%s: key %q not present", configMap.Namespace, ref.Name, ref.Key)
	}

	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if !roots.AppendCertsFromPEM([]byte(caPEM)) {
		return nil, fmt.Errorf("registry CA ConfigMap %s/%s: key %q contains no valid CA certificate", configMap.Namespace, ref.Name, ref.Key)
	}

	tlsConfig := transport.TLSClientConfig.Clone()
	if tlsConfig == nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tlsConfig.RootCAs = roots
	transport.TLSClientConfig = tlsConfig
	return transport, nil
}

// registryCAConfigMap reads the ConfigMap with the CA of the registry from the workload namespace,
// whose capture containers mount it. It reads the controller's own when there is none: a namespace
// that is being deleted loses its ConfigMaps before the images of its caches are deleted.
func registryCAConfigMap(ctx context.Context, reader client.Reader, namespace, name string) (*corev1.ConfigMap, error) {
	configMap := &corev1.ConfigMap{}
	err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, configMap)
	if apierrors.IsNotFound(err) {
		err = reader.Get(ctx, client.ObjectKey{Namespace: constants.SystemNamespace, Name: name}, configMap)
	}
	if err != nil {
		return nil, fmt.Errorf("get registry CA ConfigMap %s/%s, or %s/%s: %w", namespace, name, constants.SystemNamespace, name, err)
	}
	return configMap, nil
}
