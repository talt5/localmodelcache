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
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/security/fixture"
)

// deleteRecorder serves an in-memory registry and records the manifest DELETE requests. A
// non-zero refuse status answers every DELETE with that status instead.
type deleteRecorder struct {
	mu      sync.Mutex
	deletes []string
	refuse  int
	next    http.Handler
}

func (d *deleteRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		d.mu.Lock()
		d.deletes = append(d.deletes, r.URL.Path)
		refuse := d.refuse
		d.mu.Unlock()
		if refuse != 0 {
			w.WriteHeader(refuse)
			return
		}
	}
	d.next.ServeHTTP(w, r)
}

func (d *deleteRecorder) refuseWith(status int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.refuse = status
}

func (d *deleteRecorder) deleted() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.deletes...)
}

func startDeleteRecorder(t *testing.T) (*deleteRecorder, string) {
	t.Helper()
	recorder := &deleteRecorder{next: ggcrregistry.New()}
	server := httptest.NewServer(recorder)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	return recorder, u.Host
}

// pushSigned pushes an image with a cosign signature and returns its digest reference.
func pushSigned(t *testing.T, host, repo string) name.Digest {
	t.Helper()
	ref, digest := fixture.PushImage(t, host, repo)
	ca := fixture.NewCA(t)
	key, leaf := ca.IssueLeaf(t)
	fixture.Sign(t, ref, digest, key, leaf, ca.CertPEM)
	return ref.Context().Digest(digest)
}

func exists(t *testing.T, ref name.Reference) bool {
	t.Helper()
	_, err := remote.Head(ref)
	if err == nil {
		return true
	}
	var terr *transport.Error
	require.ErrorAs(t, err, &terr)
	require.Equal(t, http.StatusNotFound, terr.StatusCode, "unexpected error: %v", err)
	return false
}

func signatureTag(t *testing.T, image name.Digest) name.Tag {
	t.Helper()
	tag, err := ociremote.SignatureTag(image)
	require.NoError(t, err)
	return tag
}

func TestDeleteImageDeletesTheImageAndItsSignature(t *testing.T) {
	recorder, host := startDeleteRecorder(t)
	image := pushSigned(t, host, "team/kernel-cache-vllm")
	sigTag := signatureTag(t, image)
	sigDescriptor, err := remote.Head(sigTag)
	require.NoError(t, err)
	// Registries drop the tags of a manifest deleted by digest; this in-memory one keeps them.
	signature := sigTag.Context().Digest(sigDescriptor.Digest.String())
	other := pushSigned(t, host, "team/kernel-cache-other")

	require.NoError(t, DeleteImage(context.Background(), RegistryAccess{}, image.String()))

	require.False(t, exists(t, image))
	require.False(t, exists(t, signature))
	require.True(t, exists(t, other), "another image stays")
	require.True(t, exists(t, signatureTag(t, other)), "the signature of another image stays")
	deletes := recorder.deleted()
	require.Len(t, deletes, 2)
	require.True(t, strings.HasSuffix(deletes[1], "/manifests/"+image.DigestStr()),
		"the signature goes first, so that none is left without its image: %v", deletes)
}

func TestDeleteImageWithoutSignature(t *testing.T) {
	_, host := startDeleteRecorder(t)
	ref, digest := fixture.PushImage(t, host, "team/kernel-cache-vllm")
	image := ref.Context().Digest(digest)

	require.NoError(t, DeleteImage(context.Background(), RegistryAccess{}, image.String()))
	require.False(t, exists(t, image))
}

func TestDeleteImageThatIsGone(t *testing.T) {
	_, host := startDeleteRecorder(t)
	image := pushSigned(t, host, "team/kernel-cache-vllm")
	require.NoError(t, DeleteImage(context.Background(), RegistryAccess{}, image.String()))

	require.NoError(t, DeleteImage(context.Background(), RegistryAccess{}, image.String()),
		"an image that is already gone counts as deleted")
}

func TestDeleteImageErrors(t *testing.T) {
	tests := []struct {
		name      string
		refuse    int
		permanent bool
	}{
		{name: "the registry does not allow deletes", refuse: http.StatusMethodNotAllowed, permanent: true},
		{name: "unauthorized", refuse: http.StatusUnauthorized, permanent: true},
		{name: "forbidden", refuse: http.StatusForbidden, permanent: true},
		{name: "bad request", refuse: http.StatusBadRequest, permanent: true},
		{name: "unavailable", refuse: http.StatusServiceUnavailable, permanent: false},
		{name: "internal error", refuse: http.StatusInternalServerError, permanent: false},
		{name: "too many requests", refuse: http.StatusTooManyRequests, permanent: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recorder, host := startDeleteRecorder(t)
			ref, digest := fixture.PushImage(t, host, "team/kernel-cache-vllm")
			image := ref.Context().Digest(digest)
			recorder.refuseWith(test.refuse)

			err := DeleteImage(context.Background(), RegistryAccess{}, image.String())
			require.Error(t, err)
			require.Equal(t, test.permanent, IsPermanentDeleteError(err), "error: %v", err)
			require.Contains(t, err.Error(), image.String())
		})
	}
}

func TestDeleteImageUnreachableRegistryIsNotPermanent(t *testing.T) {
	server := httptest.NewServer(ggcrregistry.New())
	host := strings.TrimPrefix(server.URL, "http://")
	server.Close()

	err := DeleteImage(context.Background(), RegistryAccess{}, host+"/team/kernel-cache-vllm@sha256:"+strings.Repeat("a", 64))
	require.Error(t, err)
	require.False(t, IsPermanentDeleteError(err))
}

func TestDeleteImageRejectsAReferenceWithoutDigest(t *testing.T) {
	err := DeleteImage(context.Background(), RegistryAccess{}, "registry.example/team/kernel-cache-vllm:latest")
	require.Error(t, err)
	require.True(t, IsPermanentDeleteError(err))
}

func TestDeleteControllerImage(t *testing.T) {
	_, host := startDeleteRecorder(t)
	image := pushSigned(t, host, "team/kernel-cache-vllm")
	reader := fake.NewClientBuilder().Build()

	for _, test := range []struct {
		name     string
		endpoint string
		message  string
	}{
		{name: "no endpoint", endpoint: "", message: "no kernel cache registry endpoint is configured"},
		{name: "another registry", endpoint: "registry.example", message: "outside configured endpoint"},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := DeleteControllerImage(context.Background(), reader, "team",
				kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: test.endpoint}, image.String())
			require.ErrorContains(t, err, test.message)
			require.True(t, IsPermanentDeleteError(err))
			require.True(t, exists(t, image))
		})
	}

	require.NoError(t, DeleteControllerImage(context.Background(), reader, "team",
		kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: host}, image.String()))
	require.False(t, exists(t, image))
}

func TestDeleteControllerImageRetriesAnAPIServerErrorButNotAMissingCA(t *testing.T) {
	for name, tc := range map[string]struct {
		err       error
		permanent bool
	}{
		"missing CA":       {err: apierrors.NewNotFound(corev1.Resource("configmaps"), "registry-ca"), permanent: true},
		"API server error": {err: apierrors.NewInternalError(errors.New("etcd is down"))},
	} {
		t.Run(name, func(t *testing.T) {
			reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
				Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
					return tc.err
				},
			}).Build()
			err := DeleteControllerImage(t.Context(), reader, "team", kernelcacheconfig.KernelCacheRegistryConfig{
				Endpoint:       "registry.example",
				CAConfigMapRef: &kernelcacheconfig.KernelCacheConfigMapKeyRef{Name: "registry-ca", Key: "ca.crt"},
			}, "registry.example/team/cache@sha256:"+strings.Repeat("a", 64))
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.permanent, IsPermanentDeleteError(err))
		})
	}
}
