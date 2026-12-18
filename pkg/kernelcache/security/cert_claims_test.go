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

package security_test

import (
	"context"
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/pkg/kernelcache/security/fixture"
	"github.com/talt5/localmodelcache/pkg/kernelcache/types"
)

// claimsWith returns the claims of a cache for an RTX PRO 4500, with the given changes.
func claimsWith(changes map[string]string) map[string]string {
	claims := map[string]string{
		"example/gpu-model": "NVIDIA RTX PRO 4500 Blackwell Server Edition",
		"example/cpu-model": "",
		"example/footprint": "sha256:82ede7c70b37ab1708f21f5cef71aa848bd377941a44e8c8890ec9599013f13a",
	}
	maps.Copy(claims, changes)
	return claims
}

// The signature says what the image was captured for. A check that names claims passes only when a
// valid signature makes all of them, so a KernelCache cannot name an image for another target.
func TestCertClaims(t *testing.T) {
	rtx4500 := claimsWith(nil)
	rtx6000 := claimsWith(map[string]string{"example/gpu-model": "NVIDIA RTX PRO 6000 Blackwell Server Edition"})
	otherFootprint := claimsWith(map[string]string{"example/footprint": "sha256:5c0c"})
	cpuCache := claimsWith(map[string]string{"example/gpu-model": "", "example/cpu-model": "Intel(R) Xeon(R) 6975P-C"})
	withoutCPUModel := claimsWith(nil)
	delete(withoutCPUModel, "example/cpu-model")
	tests := []struct {
		name string
		// signed has the claims of each signature of the image. A nil entry signs without claims.
		signed       []map[string]string
		check        map[string]string
		verified     bool
		signedClaims map[string]string
	}{
		{name: "the same claims", signed: []map[string]string{rtx4500}, check: rtx4500, verified: true},
		{name: "another GPU model", signed: []map[string]string{rtx6000}, check: rtx4500, signedClaims: rtx6000},
		{name: "another configuration", signed: []map[string]string{otherFootprint}, check: rtx4500, signedClaims: otherFootprint},
		{name: "a CPU cache checked as a GPU cache", signed: []map[string]string{cpuCache}, check: rtx4500, signedClaims: cpuCache},
		{name: "a GPU cache checked as a CPU cache", signed: []map[string]string{rtx4500}, check: cpuCache, signedClaims: rtx4500},
		{name: "a signature from before claims", signed: []map[string]string{nil}, check: rtx4500, signedClaims: map[string]string{}},
		{
			name:         "a signature without one of the claims",
			signed:       []map[string]string{withoutCPUModel},
			check:        rtx4500,
			signedClaims: withoutCPUModel,
		},
		{name: "one of several signatures", signed: []map[string]string{rtx6000, rtx4500}, check: rtx4500, verified: true},
		{
			name:     "a claim that the check does not name",
			signed:   []map[string]string{claimsWith(map[string]string{"example/later": "x"})},
			check:    rtx4500,
			verified: true,
		},
		{name: "a check without claims", signed: []map[string]string{rtx6000}, verified: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			ca := fixture.NewCA(t)
			leafKey, leafPEM := ca.IssueLeaf(t, fixture.WithSAN(signerSAN))
			ref, digest := fixture.PushImage(t, fixture.StartRegistry(t), "kc/claims")
			src := &fixture.FakeSecretSource{Secrets: map[string]map[string][]byte{
				"localmodelcache/signer": fixture.SigningSecret(fixture.LeafKeyPEM(t, leafKey, true), leafPEM, ca.CertPEM),
				"localmodelcache/ca":     {"ca.crt": ca.CertPEM},
			}}
			signer := signerOver(t, src, "localmodelcache/signer")
			for _, claims := range tc.signed {
				_, err := signer.Sign(ctx, types.SignRequest{ImageRef: ref.Name(), Claims: claims})
				require.NoError(t, err)
			}

			res, err := verifierWith(t, src, "", signerSubject).Verify(ctx, types.VerifyRequest{ImageRef: ref.Name(), Claims: tc.check})

			require.NoError(t, err)
			assert.Equal(t, digest, res.Digest)
			assert.Equal(t, tc.verified, res.Verified, "reason: %s", res.Reason)
			assert.Equal(t, !tc.verified, res.ClaimsMismatch)
			if !tc.verified {
				assert.Equal(t, tc.signedClaims, res.SignedClaims)
			}
		})
	}
}

// A signature that does not verify is a failed check, whatever it claims: its claims prove nothing.
func TestCertClaims_UntrustedSignatureIsNotAClaimsMismatch(t *testing.T) {
	ctx := context.Background()
	trusted := fixture.NewCA(t)
	other := untrustedCA(t)
	leafKey, leafPEM := other.IssueLeaf(t, fixture.WithSAN(signerSAN))
	ref, _ := fixture.PushImage(t, fixture.StartRegistry(t), "kc/claims-untrusted")
	src := &fixture.FakeSecretSource{Secrets: map[string]map[string][]byte{
		"localmodelcache/signer": fixture.SigningSecret(fixture.LeafKeyPEM(t, leafKey, true), leafPEM, other.CertPEM),
		"localmodelcache/ca":     {"ca.crt": trusted.CertPEM},
	}}
	_, err := signerOver(t, src, "localmodelcache/signer").Sign(ctx, types.SignRequest{ImageRef: ref.Name(), Claims: claimsWith(nil)})
	require.NoError(t, err)

	res, err := verifierWith(t, src, "", signerSubject).Verify(ctx, types.VerifyRequest{ImageRef: ref.Name(), Claims: claimsWith(nil)})

	require.NoError(t, err)
	assert.False(t, res.Verified)
	assert.False(t, res.ClaimsMismatch)
	assert.Empty(t, res.SignedClaims)
}
