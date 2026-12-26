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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	kernelcacheregistry "github.com/talt5/localmodelcache/pkg/kernelcache/registry"
	securityfixture "github.com/talt5/localmodelcache/pkg/kernelcache/security/fixture"
)

const certMode = "cert"

// certModeConfig is the configuration of a cluster that signs its caches with the default Secrets.
func certModeConfig(registry string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data: map[string]string{"kernelcache": fmt.Sprintf(`{"enabled":true,"registry":{"endpoint":%q},
			"artifactSecurity":{"mode":"cert","cert":{"subjectRegexp":"^spiffe://localmodelcache-test/.*$"}}}`, registry)},
	}
}

func trustBundleSecret(ca *securityfixture.TestCA) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kernelcache-root-ca", Namespace: constants.SystemNamespace},
		Data:       map[string][]byte{"ca.crt": ca.CertPEM},
	}
}

// signerSecret is the Secret of a signer that the CA issued.
func signerSecret(t *testing.T, ca *securityfixture.TestCA, options ...securityfixture.LeafOption) *corev1.Secret {
	t.Helper()
	key, certificate := ca.IssueLeaf(t, options...)
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "kernelcache-signer", Namespace: constants.SystemNamespace},
		Data:       securityfixture.SigningSecret(securityfixture.LeafKeyPEM(t, key, true), certificate, ca.CertPEM),
	}
}

func artifactSecurityClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.KernelCache{}, &v1alpha1.KernelCacheCapture{}).Build()
}

func kernelCacheOf(image string) *v1alpha1.KernelCache {
	return &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
		Spec:       v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{ImageReference: image}},
	}
}

func TestReconcileChecksTheSignatureOfAKernelCache(t *testing.T) {
	ca := securityfixture.NewCA(t)
	registry := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, registry, "kc/cache")
	leafKey, leafPEM := ca.IssueLeaf(t)
	securityfixture.SignWithClaims(t, ref, digest, leafKey, leafPEM, ca.CertPEM, artifactClaims(kernelCacheOf("").Spec.Artifact))
	signed := ref.Context().Digest(digest).String()
	unsignedRef, unsignedDigest := securityfixture.PushImage(t, registry, "kc/unsigned")
	unsigned := unsignedRef.Context().Digest(unsignedDigest).String()
	config := certModeConfig(registry)
	// The probe asks a registry without TLS only when it is configured as insecure.
	config.Data["kernelcache"] = strings.Replace(config.Data["kernelcache"], `"registry":{`, `"registry":{"insecure":true,`, 1)
	olderRef, olderDigest := securityfixture.PushImage(t, registry, "kc/older")
	securityfixture.Sign(t, olderRef, olderDigest, leafKey, leafPEM, ca.CertPEM)
	older := olderRef.Context().Digest(olderDigest).String()

	for _, tc := range []struct {
		name    string
		image   string
		secrets []client.Object
		reason  string
		message string
		retry   time.Duration
	}{
		{name: "signed", image: signed, secrets: []client.Object{trustBundleSecret(ca)}, reason: "VerificationSucceeded"},
		{
			name: "signed by a signer from before the renewal of the CA", image: signed,
			secrets: []client.Object{trustBundleSecret(securityfixture.NewCA(t)), signerSecret(t, ca)}, reason: "VerificationSucceeded",
		},
		{
			name: "signed before signatures said what the image is for", image: older, secrets: []client.Object{trustBundleSecret(ca)},
			reason: "TargetMismatch", message: "Delete this KernelCache and its KernelCacheCapture", retry: failedVerificationRetryDelay,
		},
		{
			name: "without a signature", image: unsigned, secrets: []client.Object{trustBundleSecret(ca)},
			reason: "VerificationFailed", message: "no signatures found", retry: failedVerificationRetryDelay,
		},
		{
			name: "the registry does not answer", image: "127.0.0.1:1/kc/cache@" + digest, secrets: []client.Object{trustBundleSecret(ca)},
			reason: "RegistryUnavailable", message: "connection refused", retry: verificationRetryDelay,
		},
		{
			name: "the registry no longer has the image", image: registry + "/kc/cache@sha256:" + strings.Repeat("a", 64),
			secrets: []client.Object{trustBundleSecret(ca)},
			reason:  "ImageNotFound", message: "Delete the KernelCache, and the next Pod captures again", retry: failedVerificationRetryDelay,
		},
		{
			name: "no CA to check with", image: signed,
			reason: "VerifierUnavailable", message: "kernelcache-root-ca", retry: verificationRetryDelay,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := kernelCacheOf(tc.image)
			k8sClient := artifactSecurityClient(t, append(tc.secrets, cache, config.DeepCopy())...)

			result, err := (&KernelCacheReconciler{Client: k8sClient, ImageProbe: &kernelcacheregistry.Probe{}}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
			require.NoError(t, err)
			require.Equal(t, tc.retry, result.RequeueAfter)

			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
			require.NotNil(t, cache.Status.Verification)
			require.Equal(t, tc.reason, cache.Status.Verification.Reason, cache.Status.Verification.Message)
			require.Equal(t, tc.retry == 0, cache.Status.Verification.Verified)
			ready := meta.FindStatusCondition(cache.Status.Conditions, kernelCacheReadyConditionType)
			require.NotNil(t, ready)
			if tc.retry == 0 {
				require.Equal(t, reasonNodeGroupNotFound, ready.Reason, "the reconciler goes on with the cache")
				return
			}
			require.Equal(t, v1alpha1.KernelCacheStateError, cache.Status.State)
			require.Equal(t, tc.reason, ready.Reason)
			require.Contains(t, ready.Message, tc.message)
		})
	}
}

// The webhook asks the registry for the image when a Pod starts. The image can be deleted right after.
func TestRestoredKernelCacheOfAnImageThatWasJustThereIsLost(t *testing.T) {
	ca := securityfixture.NewCA(t)
	registry := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, registry, "kc/cache")
	image := ref.Context().Digest(digest)
	cache := kernelCacheOf(image.String())
	config := certModeConfig(registry)
	config.Data["kernelcache"] = strings.Replace(config.Data["kernelcache"], `"registry":{`, `"registry":{"insecure":true,`, 1)
	k8sClient := artifactSecurityClient(t, cache, config, trustBundleSecret(ca))
	settings, err := kernelcacheconfig.Load(t.Context(), k8sClient)
	require.NoError(t, err)
	probe := &kernelcacheregistry.Probe{}
	require.NoError(t, probe.Check(t.Context(), time.Minute, k8sClient, cache.Namespace, settings.Registry, image.String()))
	require.NoError(t, remote.Delete(image))

	_, err = (&KernelCacheReconciler{Client: k8sClient, ImageProbe: probe}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)

	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
	require.Equal(t, "ImageNotFound", cache.Status.Verification.Reason, cache.Status.Verification.Message)
}

// The controller signs what a captured image is for. A KernelCache that names the image passes its
// check only when it says the same: a copy that claims another GPU, CPU or configuration is refused,
// and Pods never mount it.
func TestKernelCacheMustMatchWhatItsImageWasCapturedFor(t *testing.T) {
	const (
		rtx4500 = "NVIDIA RTX PRO 4500 Blackwell Server Edition"
		rtx6000 = "NVIDIA RTX PRO 6000 Blackwell Server Edition"
		xeon    = "Intel(R) Xeon(R) 6975P-C"
	)
	footprint := "sha256:82ede7c70b37ab1708f21f5cef71aa848bd377941a44e8c8890ec9599013f13a"
	otherFootprint := "sha256:5c0c3b2a9e1d4f6a7b8c9d0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c"
	ca := securityfixture.NewCA(t)
	registry := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, registry, "kc/cache")
	image := ref.Context().Digest(digest).String()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}}
	capture := completedUnsignedCapture("capture", deployment)
	capture.Status.Artifact.ImageReference, capture.Status.RuntimeResult[runtimeResultImageReferenceKey] = image, image
	capture.Status.Artifact.GPUModel = rtx4500
	capture.Status.Artifact.Identity.Footprints.CompatibilityFootprint = footprint
	k8sClient := artifactSecurityClient(t, deployment, capture, certModeConfig(registry), signerSecret(t, ca), trustBundleSecret(ca))
	_, err := (&KernelCacheCaptureReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
	require.True(t, capture.Status.Signing.Signed, capture.Status.Signing.Message)

	for index, tc := range []struct {
		name    string
		change  func(*v1alpha1.KernelCacheArtifact)
		reason  string
		message string
	}{
		{name: "the captured artifact", change: func(*v1alpha1.KernelCacheArtifact) {}, reason: "VerificationSucceeded"},
		{
			name:   "another GPU model",
			change: func(artifact *v1alpha1.KernelCacheArtifact) { artifact.GPUModel = rtx6000 },
			reason: "TargetMismatch", message: `the image was captured for GPU model "` + rtx4500 + `", not "` + rtx6000 + `"`,
		},
		{
			name: "another configuration",
			change: func(artifact *v1alpha1.KernelCacheArtifact) {
				artifact.Identity.Footprints.CompatibilityFootprint = otherFootprint
			},
			reason: "TargetMismatch", message: `the image was captured for configuration "` + footprint + `", not "` + otherFootprint + `"`,
		},
		{
			name:    "a CPU model instead of the GPU model",
			change:  func(artifact *v1alpha1.KernelCacheArtifact) { artifact.GPUModel, artifact.CPUModel = "", xeon },
			reason:  "TargetMismatch",
			message: `the image was captured for GPU model "` + rtx4500 + `", not none; CPU model none, not "` + xeon + `"`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := &v1alpha1.KernelCache{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("cache-%d", index), Namespace: "team"},
				Spec:       v1alpha1.KernelCacheSpec{Artifact: *capture.Status.Artifact.DeepCopy()},
			}
			tc.change(&cache.Spec.Artifact)
			require.NoError(t, k8sClient.Create(t.Context(), cache))

			_, err := (&KernelCacheReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
			require.NoError(t, err)

			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
			require.Equal(t, tc.reason, cache.Status.Verification.Reason, cache.Status.Verification.Message)
			require.Contains(t, cache.Status.Verification.Message, tc.message)
			require.Equal(t, tc.message == "", cache.Status.Verification.Verified)
			if tc.message != "" {
				require.Equal(t, v1alpha1.KernelCacheStateError, cache.Status.State)
				require.Equal(t, reasonTargetMismatch, meta.FindStatusCondition(cache.Status.Conditions, kernelCacheReadyConditionType).Reason)
			}
		})
	}
}

// The image of a cache is named by digest and cannot change, so what was verified stays good. The
// signing certificate expires after months, the CA is renewed, and registries are down at times.
func TestVerifiedKernelCacheStaysVerified(t *testing.T) {
	verifiedAt := metav1.NewTime(time.Now().Add(-120 * 24 * time.Hour).Truncate(time.Second))
	cache := kernelCacheOf("127.0.0.1:1/kc/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	verification := v1alpha1.KernelCacheVerificationStatus{
		Mode: certMode, State: v1alpha1.KernelCacheArtifactSecurityStateSucceeded, Verified: true,
		Reason: "VerificationSucceeded", VerifiedAt: &verifiedAt,
	}
	cache.Status.Verification = &verification
	k8sClient := artifactSecurityClient(t, cache, certModeConfig("127.0.0.1:1"))

	result, err := (&KernelCacheReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
	require.True(t, cache.Status.Verification.Verified)
	require.True(t, verifiedAt.Equal(cache.Status.Verification.VerifiedAt), "the cache was not checked again")
	require.Equal(t, reasonNodeGroupNotFound, meta.FindStatusCondition(cache.Status.Conditions, kernelCacheReadyConditionType).Reason)
}

// A cache that was accepted without a check must be checked once signing is turned on.
func TestKernelCacheOfModeNoneIsVerifiedInCertMode(t *testing.T) {
	cache := kernelCacheOf("127.0.0.1:1/kc/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	cache.Status.Verification = &v1alpha1.KernelCacheVerificationStatus{Mode: "none", State: v1alpha1.KernelCacheArtifactSecurityStateSkipped}
	k8sClient := artifactSecurityClient(t, cache, certModeConfig("127.0.0.1:1"), trustBundleSecret(securityfixture.NewCA(t)))

	result, err := (&KernelCacheReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)
	require.Equal(t, verificationRetryDelay, result.RequeueAfter)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
	require.False(t, cache.Status.Verification.Verified)
	require.Equal(t, certMode, cache.Status.Verification.Mode)
}

func TestFailedSigningIsTriedAgain(t *testing.T) {
	ca := securityfixture.NewCA(t)
	registry := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, registry, "kc/cache")
	image := ref.Context().Digest(digest).String()

	for _, tc := range []struct {
		name     string
		image    string
		signer   *corev1.Secret
		reason   string
		repaired *corev1.Secret
	}{
		{name: "the signing Secret is missing", image: image, reason: "SignerUnavailable", repaired: signerSecret(t, ca)},
		{
			name: "the signing certificate expired", image: image, signer: signerSecret(t, ca, securityfixture.Expired()),
			reason: "SignerUnavailable", repaired: signerSecret(t, ca),
		},
		{name: "the registry does not answer", image: "127.0.0.1:1/kc/cache@" + digest, signer: signerSecret(t, ca), reason: "SigningFailed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}}
			capture := completedUnsignedCapture("capture", deployment)
			capture.Status.Artifact.ImageReference = tc.image
			capture.Status.RuntimeResult[runtimeResultImageReferenceKey] = tc.image
			objects := []client.Object{deployment, capture, certModeConfig(registry)}
			if tc.signer != nil {
				objects = append(objects, tc.signer.DeepCopy())
			}
			k8sClient := artifactSecurityClient(t, objects...)
			reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}
			request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)}

			result, err := reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			require.Equal(t, signingRetryDelay, result.RequeueAfter)
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
			require.Equal(t, tc.reason, capture.Status.Signing.Reason, capture.Status.Signing.Message)
			require.Equal(t, tc.reason, meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType).Reason)
			if tc.repaired == nil {
				return
			}

			repaired := tc.repaired.DeepCopy()
			if tc.signer != nil {
				require.NoError(t, k8sClient.Update(t.Context(), repaired))
			} else {
				require.NoError(t, k8sClient.Create(t.Context(), repaired))
			}
			result, err = reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			require.Zero(t, result.RequeueAfter)
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
			require.True(t, capture.Status.Signing.Signed, capture.Status.Signing.Message)
			require.True(t, meta.IsStatusConditionTrue(capture.Status.Conditions, kernelCacheCaptureReadyConditionType))
		})
	}
}

// A failed signing of one capture must not hold up the others of the Deployment.
func TestFailedSigningDoesNotHoldUpOtherCaptures(t *testing.T) {
	registry := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, registry, "kc/cache")
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}}
	broken := completedUnsignedCapture("a-broken", deployment)
	image := "127.0.0.1:1/kc/cache@" + digest
	broken.Status.Artifact.ImageReference, broken.Status.RuntimeResult[runtimeResultImageReferenceKey] = image, image
	good := completedUnsignedCapture("b-good", deployment)
	image = ref.Context().Digest(digest).String()
	good.Status.Artifact.ImageReference, good.Status.RuntimeResult[runtimeResultImageReferenceKey] = image, image
	k8sClient := artifactSecurityClient(t, deployment, broken, good, certModeConfig(registry), signerSecret(t, securityfixture.NewCA(t)))

	result, err := (&KernelCacheCaptureReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)
	require.Equal(t, signingRetryDelay, result.RequeueAfter)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(good), good))
	require.True(t, good.Status.Signing.Signed)
}

// A capture from before signing was turned on names no signing profile.
func TestCaptureOfModeNoneIsSignedInCertMode(t *testing.T) {
	registry := securityfixture.StartRegistry(t)
	ref, digest := securityfixture.PushImage(t, registry, "kc/cache")
	image := ref.Context().Digest(digest).String()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}}
	capture := completedUnsignedCapture("capture", deployment)
	capture.Status.Artifact.ImageReference, capture.Status.RuntimeResult[runtimeResultImageReferenceKey] = image, image
	capture.Status.Signing = &v1alpha1.KernelCacheSigningStatus{Mode: "none", State: v1alpha1.KernelCacheArtifactSecurityStateSkipped}
	k8sClient := artifactSecurityClient(t, deployment, capture, certModeConfig(registry), signerSecret(t, securityfixture.NewCA(t)))

	_, err := (&KernelCacheCaptureReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
	require.True(t, capture.Status.Signing.Signed, capture.Status.Signing.Message)
}
