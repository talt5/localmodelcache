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

package security

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/sigstore/cosign/v3/pkg/cosign"
	"github.com/sigstore/cosign/v3/pkg/oci"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"github.com/sigstore/sigstore/pkg/signature/payload"

	"github.com/talt5/localmodelcache/pkg/kernelcache/types"
)

// secretLoadTimeout bounds the one-time load of key/trust material (CA bundle or
// signing secret) from the SecretSource at construction.
const secretLoadTimeout = 5 * time.Second

// certVerifier verifies a signature made with a cert-manager issued key by
// checking the X.509 chain against a CA bundle plus a SAN identity. It does not
// use a transparency log or SCT.
type certVerifier struct {
	caPool *x509.CertPool
	// subjectPattern is the identity regexp, anchored to a full match, passed to
	// cosign. Anchoring closes cosign's default unanchored (substring) matching.
	subjectPattern string
}

// newCertVerifier loads the CA bundle from src and prepares the identity match.
// It fails fast on a missing or invalid trust bundle. The load is bounded by a
// timeout derived from the caller's context.
func newCertVerifier(ctx context.Context, cfg types.CertConfig, src SecretSource) (*certVerifier, error) {
	// Verification needs both the trust anchor and the identity to match against;
	// presence is enforced here (SecurityConfig.Validate only checks syntax).
	if cfg.TrustBundle == "" {
		return nil, errors.New("cert.trustBundle must be set")
	}
	if cfg.SubjectRegexp == "" {
		return nil, errors.New("cert.subjectRegexp must be set")
	}

	// Anchor the operator's regexp so it must match the whole SAN, not just a
	// substring (cosign matches identity regexps unanchored). The pattern's
	// syntax was already validated by SecurityConfig.Validate.
	subjectPattern := "^(?:" + cfg.SubjectRegexp + ")$"

	loadCtx, cancel := context.WithTimeout(ctx, secretLoadTimeout)
	defer cancel()
	caPEM, err := loadTrustBundle(loadCtx, src, cfg.TrustBundle, cfg.TrustBundleKey)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("trust bundle %q: no valid CA certificate found", cfg.TrustBundle)
	}
	for _, ca := range signerCACertificates(loadCtx, src, cfg, caPEM) {
		pool.AddCert(ca)
	}
	return &certVerifier{caPool: pool, subjectPattern: subjectPattern}, nil
}

// signerCACertificates returns the CA certificates that the signing Secret came with, if the trust
// bundle holds a certificate of the same CA, that is, of the same name. cert-manager renews the
// certificate of the CA, often with a new key, months before the old one expires. The signer stays
// in use until its own renewal, and until then only the old certificate vouches for what it signs.
func signerCACertificates(ctx context.Context, src SecretSource, cfg types.CertConfig, trustBundle []byte) []*x509.Certificate {
	if cfg.SigningSecret == "" {
		return nil
	}
	trusted, err := cryptoutils.UnmarshalCertificatesFromPEM(trustBundle)
	if err != nil {
		return nil
	}
	// Whoever only verifies has no signing Secret. The trust bundle is enough for them.
	signer, err := src.GetSecret(ctx, cfg.SigningSecret)
	if err != nil {
		return nil
	}
	issuers, err := cryptoutils.UnmarshalCertificatesFromPEM(signer[cmp.Or(cfg.SigningChainKey, defaultSigningChainKey)])
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(issuers, func(issuer *x509.Certificate) bool {
		return !issuer.IsCA || !slices.ContainsFunc(trusted, func(ca *x509.Certificate) bool {
			return len(ca.Subject.Names) > 0 && bytes.Equal(ca.RawSubject, issuer.RawSubject)
		})
	})
}

// requireDataKey returns a non-empty value for key in secret/configmap data,
// or a clear error. An empty value is treated the same as a missing one so a
// blank field does not slip through to a later, murkier parse failure.
// Used by both signing and verification material loading.
func requireDataKey(data map[string][]byte, key, ref string) ([]byte, error) {
	v, ok := data[key]
	if !ok || len(v) == 0 {
		return nil, fmt.Errorf("key %q not present in %q", key, ref)
	}
	return v, nil
}

// loadTrustBundle reads the CA PEM under key from the referenced Secret or
// ConfigMap. A Secret and a ConfigMap of the same name may both exist; the
// Secret takes precedence. When neither yields the key, the underlying lookup
// errors (or "key not present") are surfaced so a real permission/network
// failure is not masked as a plain "not found".
func loadTrustBundle(ctx context.Context, src SecretSource, ref, key string) ([]byte, error) {
	if src == nil {
		return nil, fmt.Errorf("trust bundle %q: no secret source configured", ref)
	}
	if key == "" {
		key = types.DefaultTrustBundleKey
	}

	var problems []string

	// Secret takes precedence.
	if data, err := src.GetSecret(ctx, ref); err != nil {
		problems = append(problems, fmt.Sprintf("secret: %v", err))
	} else if ca, ok := data[key]; ok {
		return ca, nil
	} else {
		problems = append(problems, fmt.Sprintf("secret: key %q not present", key))
	}

	// ConfigMap fallback.
	if data, err := src.GetConfigMap(ctx, ref); err != nil {
		problems = append(problems, fmt.Sprintf("configmap: %v", err))
	} else if ca, ok := data[key]; ok {
		return []byte(ca), nil
	} else {
		problems = append(problems, fmt.Sprintf("configmap: key %q not present", key))
	}

	return nil, fmt.Errorf("trust bundle %q: key %q not found (%s)", ref, key, strings.Join(problems, "; "))
}

// Verify resolves the image digest, then checks its signature against the CA
// bundle and the signer identity. The digest is resolved first: a failure there
// is operational (retryable) and returns an error, whereas a completed check
// that fails returns VerifyResult{Verified: false} with the digest still set so
// a warn policy can pin it.
func (v *certVerifier) Verify(ctx context.Context, req types.VerifyRequest) (types.VerifyResult, error) {
	res := types.VerifyResult{Mode: types.ModeCert}

	parseOptions := []name.Option{}
	if req.RegistryInsecure {
		parseOptions = append(parseOptions, name.Insecure)
	}
	ref, err := name.ParseReference(req.ImageRef, parseOptions...)
	if err != nil {
		return res, fmt.Errorf("parse image reference %q: %w", req.ImageRef, err)
	}

	// Resolve the digest first. Failure here means the image is unreachable
	// (operational, retryable), not a verification failure.
	remoteClientOpts := []remote.Option{
		remote.WithContext(ctx),
	}
	if req.RegistryAuthenticator != nil {
		remoteClientOpts = append(remoteClientOpts, remote.WithAuth(req.RegistryAuthenticator))
	} else {
		remoteClientOpts = append(remoteClientOpts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
	}
	if req.RegistryTransport != nil {
		remoteClientOpts = append(remoteClientOpts, remote.WithTransport(req.RegistryTransport))
	}
	desc, err := remote.Head(ref, remoteClientOpts...)
	if err != nil {
		return res, fmt.Errorf("resolve image %q: %w", req.ImageRef, err)
	}
	res.Digest = desc.Digest.String()
	digestRef := ref.Context().Digest(res.Digest)

	co := &cosign.CheckOpts{
		RootCerts:          v.caPool,
		IgnoreTlog:         true,
		IgnoreSCT:          true,
		Identities:         []cosign.Identity{{SubjectRegExp: v.subjectPattern}},
		ClaimVerifier:      cosign.SimpleClaimVerifier,
		RegistryClientOpts: []ociremote.Option{ociremote.WithRemoteOptions(remoteClientOpts...)},
	}

	sigs, _, err := cosign.VerifyImageSignatures(ctx, digestRef, co)
	if err != nil {
		if !isFailedCheck(err) {
			return res, fmt.Errorf("read the signatures of image %q: %w", req.ImageRef, err)
		}
		res.Verified = false
		res.Reason = err.Error()
		return res, nil
	}
	if len(sigs) == 0 {
		res.Verified = false
		res.Reason = "no valid signatures"
		return res, nil
	}
	if req.Claims != nil {
		if signed, matched := matchClaims(sigs, req.Claims); !matched {
			res.Verified = false
			res.ClaimsMismatch = true
			res.SignedClaims = signed
			res.Reason = "no valid signature says that the image was captured for this target"
			return res, nil
		}
	}

	res.Verified = true
	return res, nil
}

// matchClaims reports whether one of the verified signatures makes every claim, and returns the
// claims of the first one to say what the image was captured for instead.
func matchClaims(sigs []oci.Signature, claims map[string]string) (map[string]string, bool) {
	var first map[string]string
	for _, sig := range sigs {
		signed, err := claimsOf(sig)
		if err != nil {
			continue
		}
		if first == nil {
			first = signed
		}
		if claimsMade(signed, claims) {
			return nil, true
		}
	}
	if first == nil {
		first = map[string]string{}
	}
	return first, false
}

// claimsOf returns the string claims in the optional part of a signature's payload.
func claimsOf(sig oci.Signature) (map[string]string, error) {
	data, err := sig.Payload()
	if err != nil {
		return nil, err
	}
	var signed payload.SimpleContainerImage
	if err := json.Unmarshal(data, &signed); err != nil {
		return nil, err
	}
	claims := make(map[string]string, len(signed.Optional))
	for key, value := range signed.Optional {
		if text, ok := value.(string); ok {
			claims[key] = text
		}
	}
	return claims, nil
}

// claimsMade reports whether signed makes each claim, an empty one included. Claims that the
// check does not name are left to later checks.
func claimsMade(signed, claims map[string]string) bool {
	for key, value := range claims {
		if made, ok := signed[key]; !ok || made != value {
			return false
		}
	}
	return true
}

// isFailedCheck tells a signature that is missing or does not verify, which is the result of a
// completed check, from a registry that did not give out the signatures.
func isFailedCheck(err error) bool {
	var missing *cosign.ErrNoSignaturesFound
	var mismatch *cosign.ErrNoMatchingSignatures
	return errors.As(err, &missing) || errors.As(err, &mismatch)
}
