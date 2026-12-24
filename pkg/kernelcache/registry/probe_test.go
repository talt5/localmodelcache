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

package registry

import (
	"cmp"
	"encoding/pem"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

const testDigest = "@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

func registryHost(t *testing.T, server *httptest.Server) string {
	t.Helper()
	return strings.TrimPrefix(strings.TrimPrefix(server.URL, "https://"), "http://")
}

// cacheRegistry has one image and answers every request for a manifest with status instead, when it is
// not zero.
func cacheRegistry(t *testing.T, status int) (host string, cached string, requests *atomic.Int32) {
	t.Helper()
	next := ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0)))
	requests = &atomic.Int32{}
	var refuse atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") && refuse.Load() {
			requests.Add(1)
			if status != 0 {
				w.WriteHeader(status)
				return
			}
		}
		next.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	host = registryHost(t, server)
	image, err := random.Image(64, 1)
	require.NoError(t, err)
	tag, err := name.NewTag(host+"/team/cache:v1", name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, image))
	digest, err := image.Digest()
	require.NoError(t, err)
	refuse.Store(true)
	return host, host + "/team/cache@" + digest.String(), requests
}

func TestProbeFindsTheImageOnce(t *testing.T) {
	host, image, requests := cacheRegistry(t, 0)
	probe := &Probe{}
	config := kernelcacheconfig.KernelCacheRegistryConfig{Insecure: true, Endpoint: host}
	require.NoError(t, probe.Check(t.Context(), time.Minute, nil, "team", config, image))
	require.NoError(t, probe.Check(t.Context(), time.Minute, nil, "team", config, image))
	require.Equal(t, int32(1), requests.Load(), "the answer is reused")

	// Another image of the same registry is another question.
	require.ErrorIs(t, probe.Check(t.Context(), time.Minute, nil, "team", config, host+"/team/cache"+testDigest), ErrImageNotFound)
	require.Equal(t, int32(2), requests.Load())

	// The webhook wants a newer answer than the controller, which then has it as well.
	time.Sleep(2 * time.Millisecond)
	require.NoError(t, probe.Check(t.Context(), time.Millisecond, nil, "team", config, image))
	require.Equal(t, int32(3), requests.Load(), "an answer that is too old is not reused")
	require.NoError(t, probe.Check(t.Context(), time.Minute, nil, "team", config, image))
	require.Equal(t, int32(3), requests.Load())
}

// The registry of OpenShift answers a request for an image by its digest with an internal error when the
// image stream is gone, and says only when asked for the tags that it does not know the repository.
func TestProbeFindsThatTheRepositoryIsGone(t *testing.T) {
	const unknown = `{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}`
	for name, test := range map[string]struct {
		tagsStatus int
		tags       string
		endpoint   string
		gone       bool
	}{
		"the registry does not know the repository": {tagsStatus: http.StatusNotFound, tags: unknown, gone: true},
		"the repository is there":                   {tagsStatus: http.StatusOK, tags: `{"name":"team/cache","tags":[]}`},
		"the registry is broken":                    {tagsStatus: http.StatusInternalServerError},
		"a proxy does not know the path":            {tagsStatus: http.StatusNotFound, tags: "not found"},
		"the controller may not read it":            {tagsStatus: http.StatusUnauthorized, tags: `{"errors":[{"code":"UNAUTHORIZED"}]}`},
		"somebody else's registry":                  {tagsStatus: http.StatusNotFound, tags: unknown, endpoint: "registry.example"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.Contains(r.URL.Path, "/manifests/"):
					w.WriteHeader(http.StatusInternalServerError)
				case strings.HasSuffix(r.URL.Path, "/tags/list"):
					w.WriteHeader(test.tagsStatus)
					_, _ = io.WriteString(w, test.tags)
				}
			}))
			defer server.Close()
			host := registryHost(t, server)
			config := kernelcacheconfig.KernelCacheRegistryConfig{Insecure: true, Endpoint: cmp.Or(test.endpoint, host)}
			err := (&Probe{}).Check(t.Context(), time.Minute, nil, "team", config, host+"/team/cache"+testDigest)
			require.Error(t, err)
			require.Equal(t, test.gone, errors.Is(err, ErrImageNotFound), err)
		})
	}
}

// A Pod with a cache whose image is gone would wait in ImagePullBackOff for good. The kubelet may have
// credentials that the controller does not have, so an answer that asks for them says nothing.
func TestProbeTellsAGoneImageFromOtherAnswers(t *testing.T) {
	for name, test := range map[string]struct {
		status   int
		endpoint string
		gone     bool
		fails    bool
	}{
		"not found":                             {status: http.StatusNotFound, gone: true},
		"not found in somebody else's registry": {status: http.StatusNotFound, endpoint: "registry.example"},
		"unauthorized":                          {status: http.StatusUnauthorized},
		"forbidden":                             {status: http.StatusForbidden},
		"too many requests":                     {status: http.StatusTooManyRequests},
		"a broken registry":                     {status: http.StatusInternalServerError, fails: true},
		"a proxy without its registry":          {status: http.StatusBadGateway, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			host, image, requests := cacheRegistry(t, test.status)
			config := kernelcacheconfig.KernelCacheRegistryConfig{Insecure: true, Endpoint: cmp.Or(test.endpoint, host)}
			err := (&Probe{}).Check(t.Context(), time.Minute, nil, "team", config, image)
			require.Equal(t, int32(1), requests.Load(), "a registry in trouble is asked once")
			require.Equal(t, test.gone, errors.Is(err, ErrImageNotFound), err)
			if test.gone || test.fails {
				require.ErrorContains(t, err, host)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestProbeUsesTheRegistryCA(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	reader := fake.NewClientBuilder().WithObjects(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "registry-ca", Namespace: "team"},
		Data:       map[string]string{"ca.crt": string(caPEM)},
	}).Build()
	withCA := kernelcacheconfig.KernelCacheRegistryConfig{
		CAConfigMapRef: &kernelcacheconfig.KernelCacheConfigMapKeyRef{Name: "registry-ca", Key: "ca.crt"},
	}
	image := registryHost(t, server) + "/team/cache" + testDigest

	require.NoError(t, (&Probe{}).Check(t.Context(), time.Minute, reader, "team", withCA, image))
	require.Error(t, (&Probe{}).Check(t.Context(), time.Minute, reader, "team", kernelcacheconfig.KernelCacheRegistryConfig{}, image),
		"without the CA the registry's certificate is not trusted")
}

// The registry client falls back to plain HTTP for private addresses. The kubelet does not, so the Pod
// would wait for its image.
func TestProbeUsesPlainHTTPOnlyWhereItIsConfigured(t *testing.T) {
	host, image, requests := cacheRegistry(t, 0)
	config := kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: host}
	require.ErrorContains(t, (&Probe{}).Check(t.Context(), time.Minute, nil, "team", config, image), "registry "+host+" is unreachable")
	require.Zero(t, requests.Load())
	config.Insecure = true
	require.NoError(t, (&Probe{}).Check(t.Context(), time.Minute, nil, "team", config, image))
}

func TestProbeRejectsAnUnreachableRegistry(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())

	probe := &Probe{Timeout: time.Second}
	err = probe.Check(t.Context(), time.Minute, nil, "team", kernelcacheconfig.KernelCacheRegistryConfig{Insecure: true}, address+"/team/cache"+testDigest)
	require.ErrorContains(t, err, address)
}
