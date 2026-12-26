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
package reconcilers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
	securityfixture "github.com/talt5/localmodelcache/pkg/kernelcache/security/fixture"
)

func cacheOnANode(image string) *v1alpha1.KernelCache {
	return &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{
			Artifact:     v1alpha1.KernelCacheArtifact{ImageReference: image, CPUModel: testCPU},
			NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"},
		},
	}
}

// clientWithCacheOnANode returns a client for a cluster whose only node has the cache.
func clientWithCacheOnANode(t *testing.T, cache *v1alpha1.KernelCache, registryHost, artifactSecurity string, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, corev1.AddToScheme, rbacv1.AddToScheme, batchv1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cache).WithObjects(objects...).WithObjects(
		cache,
		&v1alpha1.KernelCacheNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"role": "gpu", "kubernetes.io/hostname": "node-a"}},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		},
		&v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}, Status: v1alpha1.KernelCacheNodeStatus{
			CPUModels:   []string{testCPU},
			CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{"team/cache": {State: v1alpha1.KernelCacheNodePreparationStateReady}},
		}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace}, Data: map[string]string{
			"kernelcache": `{"enabled":true,"jobNamespace":"jobs","prefetchImage":"example/prefetch:latest","artifactSecurity":` + artifactSecurity + `,"registry":{"insecure":true,"endpoint":"` + registryHost + `"}}`,
		}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}},
	).Build()
}

// A backup can bring back a cache before the registry has its image again. The cache is ready with the
// next check, and does not go by the answer from before.
func TestRestoredKernelCacheIsReadyOnceItsImageIsBack(t *testing.T) {
	ca := securityfixture.NewCA(t)
	host := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, host, "team/cache")
	image := ref.Context().Digest(digest)
	cache := cacheOnANode(image.String())
	key, certificate := ca.IssueLeaf(t)
	securityfixture.SignWithClaims(t, ref, digest, key, certificate, ca.CertPEM, artifactClaims(cache.Spec.Artifact))
	saved, err := remote.Image(image)
	require.NoError(t, err)
	require.NoError(t, remote.Delete(image))
	k8sClient := clientWithCacheOnANode(t, cache, host, `{"mode":"cert","cert":{"subjectRegexp":"^spiffe://localmodelcache-test/.*$"}}`, trustBundleSecret(ca))
	reconciler := &KernelCacheReconciler{Client: k8sClient, Reader: k8sClient, Log: logr.Discard(), ImageProbe: &registry.Probe{}}

	for _, want := range []struct {
		reason string
		again  time.Duration
	}{{reasonImageNotFound, verificationRetryDelay}, {reasonCacheReady, imageCheckInterval}} {
		result, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
		require.NoError(t, err)
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
		condition := meta.FindStatusCondition(cache.Status.Conditions, kernelCacheReadyConditionType)
		require.NotNil(t, condition)
		require.Equal(t, want.reason, condition.Reason, condition.Message)
		require.Equal(t, want.again, result.RequeueAfter)
		require.NoError(t, remote.Write(image, saved))
	}
}

// A cache whose image somebody deleted from the registry is of no use, since the webhook leaves it
// out. Its nodes still have the image and say nothing.
func TestKernelCacheWhoseImageIsGoneSaysSo(t *testing.T) {
	for name, test := range map[string]struct {
		status int
		state  v1alpha1.KernelCacheState
		reason string
		again  time.Duration
	}{
		"the image is there":           {status: http.StatusOK, state: v1alpha1.KernelCacheStateReady, reason: reasonCacheReady, again: time.Hour},
		"the image is gone":            {status: http.StatusNotFound, state: v1alpha1.KernelCacheStateError, reason: reasonImageNotFound, again: 10 * time.Minute},
		"the registry is broken":       {status: http.StatusInternalServerError, state: v1alpha1.KernelCacheStateReady, reason: reasonCacheReady, again: time.Hour},
		"the registry asks who we are": {status: http.StatusUnauthorized, state: v1alpha1.KernelCacheStateReady, reason: reasonCacheReady, again: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, "/manifests/") {
					return
				}
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
				w.Header().Set("Content-Length", "2")
				w.WriteHeader(test.status)
			}))
			defer server.Close()
			host := strings.TrimPrefix(server.URL, "http://")

			cache := cacheOnANode(host + "/cache@sha256:" + strings.Repeat("a", 64))
			k8sClient := clientWithCacheOnANode(t, cache, host, `{"mode":"none"}`)
			reconciler := &KernelCacheReconciler{Client: k8sClient, Reader: k8sClient, Log: logr.Discard(), ImageProbe: &registry.Probe{}}

			if test.reason == reasonImageNotFound {
				// The webhook found it just now. The controller must not go by its older answer.
				reconciler.ImageProbe = &registry.Probe{}
				config := kernelcacheconfig.KernelCacheRegistryConfig{Insecure: true, Endpoint: host}
				require.ErrorIs(t, reconciler.ImageProbe.Check(t.Context(), time.Nanosecond, nil, "team", config, cache.Spec.Artifact.ImageReference), registry.ErrImageNotFound)
				server.Close()
			}
			result, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
			require.NoError(t, err)
			require.Equal(t, test.again, result.RequeueAfter)
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
			require.Equal(t, test.state, cache.Status.State)
			condition := meta.FindStatusCondition(cache.Status.Conditions, kernelCacheReadyConditionType)
			require.NotNil(t, condition)
			require.Equal(t, test.reason, condition.Reason)
			require.Equal(t, 1, cache.Status.Counts.NodeCount)
			if test.reason == reasonImageNotFound {
				require.Zero(t, cache.Status.Counts.NodesReady, "no Pod gets what the node still has")
				require.Contains(t, condition.Message, "Delete the KernelCache")
			} else {
				require.Equal(t, 1, cache.Status.Counts.NodesReady)
			}
		})
	}
}
