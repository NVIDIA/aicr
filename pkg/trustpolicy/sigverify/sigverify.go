// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// Package sigverify verifies a Sigstore bundle against the signers of one
// trust policy rule and reports the signer that admitted it. A keyless
// signature is verified first and then matched to the rule's keyless and
// firstParty signers in document order; a key signature is verified against
// the rule's key and kms signers in document order, resolving kms signers
// only when reached.
//
// The caller selects the rule, names it in Signers for messages, and decides
// what a *Refusal means: this package does not classify failures.
package sigverify

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	protobundle "github.com/sigstore/protobuf-specs/gen/pb-go/bundle/v1"
	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"
	"google.golang.org/protobuf/encoding/protojson"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/trustpolicy"
)

// KeySignerIssuer is the Match.Issuer of a key signature. A key signature
// carries no OIDC issuer, so it is reported under this fixed value and the
// signer is identified by its public key fingerprint instead.
const KeySignerIssuer = "key"

// ResolveKMSIdentity resolves a kms signer. A variable so tests can stand in
// for a live provider; a test that replaces it must not run in parallel.
var ResolveKMSIdentity = bundleattest.NewKeyVerificationIdentity

// Signers is one rule's signer list and the context messages name.
type Signers struct {
	List            []trustpolicy.EvidenceSigner
	TransparencyLog trustpolicy.TransparencyLog
	// Field is the policy field List came from, such as "evidence.signers".
	Field string
	// Subject is what was signed, such as "evidence" or "catalog".
	Subject string
	// Rule is the catalog rule's CatalogRule.String().
	Rule string
	// Policy is the policy's metadata.name.
	Policy string
}

// Match is a verified signer and the signer rule that admitted it.
type Match struct {
	// Label is "signers[<j>] <Describe()>" of the admitting rule.
	Label string
	Class trustpolicy.Class
	// Identity is the certificate's SAN, or the key fingerprint.
	Identity string
	// Issuer is the certificate's issuer, or KeySignerIssuer.
	Issuer string
	// RekorLogIndex is nil when the bundle has no entry or the rule ignores
	// the transparency log.
	RekorLogIndex *int64
}

// Refusal is a policy refusal: the signer or signing mode is outside the rule.
// Callers classify it.
type Refusal struct {
	Msg, Hint string
	// Signer describes the certificate that matched no signer rule: its
	// identity, issuer and source repository. It is set only for that refusal
	// of a keyless bundle.
	Signer string
}

func (r *Refusal) Error() string { return r.Msg }

// ParseBundle parses a protojson Sigstore bundle. The caller bounds the read
// that produced data.
func ParseBundle(data []byte) (*bundle.Bundle, error) {
	var pb protobundle.Bundle
	if uErr := protojson.Unmarshal(data, &pb); uErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid sigstore bundle JSON", uErr)
	}
	b, ctorErr := bundle.NewBundle(&pb)
	if ctorErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "invalid sigstore bundle", ctorErr)
	}
	return b, nil
}

// Verify verifies b, whose statement binds digest, against s, and returns
// the signer of s.List that admits it. Whether b is signed with a key or a
// keyless certificate decides which signers are tried; a list with none of
// that kind is a *Refusal. warnings names the key signers that could not be
// resolved, and is returned on failure too. A nil src means the public-good
// root.
func Verify(
	ctx context.Context,
	b *bundle.Bundle,
	digest []byte,
	s Signers,
	src bundleattest.TrustedRootSource,
) (*Match, []string, error) {

	if b == nil {
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest, "sigstore bundle is required")
	}
	if src == nil {
		src = bundleattest.PublicGoodTrustedRoot
	}
	keySigned, known := SignedWithKey(b)
	switch {
	case known && keySigned && !slices.ContainsFunc(s.List, isKeySigner):
		return nil, nil, &Refusal{
			Msg: "the bundle is signed with a key, and catalog rule " + s.Rule +
				" of evidence trust policy " + s.Policy + " lists no key or kms signer",
			Hint: "add a key or kms signer to " + s.Field + " of catalog rule " + s.Rule + ", or sign keylessly",
		}
	case known && keySigned:
		return verifyKeySigned(ctx, s, src, b, digest)
	case known && !slices.ContainsFunc(s.List, isKeylessSigner):
		return nil, nil, &Refusal{
			Msg: "the bundle is signed with a keyless certificate, and catalog rule " + s.Rule +
				" of evidence trust policy " + s.Policy + " lists no keyless or firstParty signer",
			Hint: "add a keyless or firstParty signer to " + s.Field + " of catalog rule " + s.Rule +
				", or sign with a key the rule lists",
		}
	}

	trustedMaterial, err := src(ctx)
	if err != nil {
		return nil, nil, err
	}
	v, err := verify.NewVerifier(trustedMaterial, ruleTLogPolicy(s).VerifierOptions()...)
	if err != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, "failed to create sigstore verifier", err)
	}
	// The signer is matched against the rule's signers below, after
	// sigstore-go has checked the certificate chain and the transparency log.
	result, err := v.Verify(b, verify.NewPolicy(
		verify.WithArtifactDigest("sha256", digest),
		verify.WithoutIdentitiesUnsafe(),
	))
	if err != nil {
		return nil, nil, SigstoreVerifyError(err)
	}
	if result == nil || result.Signature == nil || result.Signature.Certificate == nil {
		return nil, nil, errors.New(errors.ErrCodeUnauthorized,
			"sigstore verification returned no signing certificate")
	}
	cert := *result.Signature.Certificate

	matched, class, err := matchKeylessSigner(s, cert)
	if err != nil {
		return nil, nil, err
	}
	return &Match{
		Label:         matched,
		Class:         class,
		Identity:      cert.SubjectAlternativeName,
		Issuer:        cert.Issuer,
		RekorLogIndex: VerifiedRekorLogIndex(b, s.TransparencyLog == trustpolicy.TransparencyLogIgnore),
	}, nil, nil
}

// verifyKeySigned verifies b against the key and kms signers of s in
// document order; the first that verifies wins. A signer that cannot be
// resolved is skipped with a warning, and its error is returned when no other
// signer verifies, because the bundle was then never checked against every key.
func verifyKeySigned(
	ctx context.Context,
	s Signers,
	src bundleattest.TrustedRootSource,
	b *bundle.Bundle,
	digest []byte,
) (*Match, []string, error) {

	var warnings []string
	var resolveErr, verifyErr error
	ignoreTLog := s.TransparencyLog == trustpolicy.TransparencyLogIgnore
	for j, signer := range s.List {
		if !isKeySigner(signer) {
			continue
		}
		if ctx.Err() != nil {
			return nil, warnings, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "verify against the policy's key signers")
		}
		identity, err := keyIdentity(ctx, signer, src)
		if err != nil {
			slog.Warn("could not resolve an evidence trust policy key signer",
				"policy", s.Policy, "signer", j, "error", err)
			warnings = append(warnings, fmt.Sprintf("signers[%d] %s could not be resolved", j, signer.Describe()))
			resolveErr = cmp.Or(resolveErr, err)
			continue
		}
		fingerprint, err := KeyFingerprint(identity)
		if err != nil {
			return nil, warnings, err
		}
		trustedMaterial, err := identity.TrustedMaterial(ctx)
		if err != nil {
			return nil, warnings, err
		}
		v, err := verify.NewVerifier(trustedMaterial, ruleTLogPolicy(s).VerifierOptions()...)
		if err != nil {
			return nil, warnings, errors.Wrap(errors.ErrCodeInternal, "failed to create sigstore verifier", err)
		}
		if _, err = v.Verify(b, verify.NewPolicy(
			verify.WithArtifactDigest("sha256", digest),
			identity.PolicyOption(),
		)); err != nil {
			verifyErr = err
			continue
		}
		if ignoreTLog {
			slog.Warn("signature verified without a transparency log — the signing time is unproven",
				"identity", fingerprint)
		}
		return &Match{
			Label:         fmt.Sprintf("signers[%d] %s", j, signer.Describe()),
			Class:         signer.Class,
			Identity:      fingerprint,
			Issuer:        KeySignerIssuer,
			RekorLogIndex: VerifiedRekorLogIndex(b, ignoreTLog),
		}, warnings, nil
	}

	if resolveErr != nil {
		// A provider call cut short by an abort reports the abort, not a
		// provider fault.
		if ctx.Err() != nil {
			return nil, warnings, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "verify against the policy's key signers")
		}
		return nil, warnings, resolveErr
	}
	msg := "no key signer in the policy verifies this bundle: the signing key may be missing from " +
		s.Field + " of catalog rule " + s.Rule + " in evidence trust policy " + s.Policy
	if verifyErr != nil {
		return nil, warnings, errors.Wrap(errors.ErrCodeUnauthorized, msg, SigstoreVerifyError(verifyErr))
	}
	return nil, warnings, errors.New(errors.ErrCodeUnauthorized, msg)
}

// keyIdentity returns the verification identity of a key or kms signer. A kms
// signer makes a live provider call.
func keyIdentity(
	ctx context.Context,
	signer trustpolicy.EvidenceSigner,
	src bundleattest.TrustedRootSource,
) (bundleattest.VerificationIdentity, error) {

	if signer.Key != nil {
		return bundleattest.NewPublicKeyVerificationIdentity(signer.Key.Parsed(), src)
	}
	return ResolveKMSIdentity(ctx, signer.KMS, src)
}

// matchKeylessSigner returns the first keyless or firstParty signer of s, in
// document order, that admits cert, labeled with its index, and the class it
// grants.
func matchKeylessSigner(s Signers, cert certificate.Summary) (string, trustpolicy.Class, error) {
	for j, signer := range s.List {
		id, ok, err := certificateIdentity(signer)
		switch {
		case !ok:
			continue
		case err != nil:
			return "", "", errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"evidence trust policy %s: catalog rule %s: %s[%d]", s.Policy, s.Rule, s.Field, j), err)
		case id.Verify(cert) == nil:
			return fmt.Sprintf("signers[%d] %s", j, signer.Describe()), signer.Class, nil
		}
	}
	signer := cert.SubjectAlternativeName + " (issuer " + cert.Issuer +
		", source repository " + cmp.Or(cert.SourceRepositoryURI, "none") + ")"
	return "", "", &Refusal{
		Signer: signer,
		Msg:    "signer " + signer + " matches no signer rule of catalog rule " + s.Rule + " in evidence trust policy " + s.Policy,
		Hint: "add a signer rule to " + s.Field + " of catalog rule " + s.Rule +
			" that admits this identity, issuer and source repository, or check that the " + s.Subject +
			" came from the expected signer",
	}
}

// certificateIdentity returns the certificate identity a keyless or
// firstParty signer admits. ok is false for a key or kms signer.
func certificateIdentity(signer trustpolicy.EvidenceSigner) (id verify.CertificateIdentity, ok bool, err error) {
	var rule trustpolicy.KeylessRule
	switch {
	case signer.Keyless != nil:
		rule = *signer.Keyless
	case signer.FirstParty != nil:
		if rule, err = trustpolicy.FirstParty(signer.FirstParty.Workflows, signer.FirstParty.Branches); err != nil {
			return id, true, err
		}
	default:
		return id, false, nil
	}
	id, err = keylessIdentity(rule)
	return id, true, err
}

// keylessIdentity returns the certificate identity rule admits. An empty
// rule.SourceRepository leaves the certificate's source repository unchecked,
// as sigstore-go compares only the extensions that are set.
func keylessIdentity(rule trustpolicy.KeylessRule) (verify.CertificateIdentity, error) {
	san, err := verify.NewSANMatcher("", rule.Identity)
	if err != nil {
		return verify.CertificateIdentity{}, err
	}
	issuer, err := verify.NewIssuerMatcher(rule.Issuer, "")
	if err != nil {
		return verify.CertificateIdentity{}, err
	}
	return verify.NewCertificateIdentity(san, issuer,
		certificate.Extensions{SourceRepositoryURI: rule.SourceRepository})
}

func isKeylessSigner(s trustpolicy.EvidenceSigner) bool {
	return s.Keyless != nil || s.FirstParty != nil
}

func isKeySigner(s trustpolicy.EvidenceSigner) bool { return s.Key != nil || s.KMS != "" }

// ruleTLogPolicy returns the transparency-log requirement of s. Any value but
// "ignore" requires the log.
func ruleTLogPolicy(s Signers) bundleattest.VerifyTransparencyPolicy {
	if s.TransparencyLog == trustpolicy.TransparencyLogIgnore {
		return bundleattest.NewNoTLogVerifyPolicy()
	}
	return bundleattest.NewRequireTLogPolicy()
}

// KeyFingerprint returns the fingerprint of a key verification identity.
func KeyFingerprint(id bundleattest.VerificationIdentity) (string, error) {
	fp, ok := id.(interface{ KeyFingerprint() string })
	if !ok || fp.KeyFingerprint() == "" {
		return "", errors.New(errors.ErrCodeInternal, "key verification identity carries no key fingerprint")
	}
	return fp.KeyFingerprint(), nil
}

// SigstoreVerifyError reports a failed sigstore-go verification, suggesting a
// trust-root update when the certificate chain did not verify.
func SigstoreVerifyError(err error) error {
	if isCertChainError(err.Error()) {
		return errors.New(errors.ErrCodeUnauthorized,
			"sigstore verification failed — trusted root may be stale.\n\n  To fix: aicr trust update")
	}
	return errors.New(errors.ErrCodeUnauthorized,
		"sigstore verification failed: "+sanitizeSigstoreError(err))
}

// SignedWithKey reports whether b is signed with a key rather than a keyless
// certificate. known is false for malformed verification material, which
// sigstore-go then reports.
func SignedWithKey(b *bundle.Bundle) (keySigned, known bool) {
	content, err := b.VerificationContent()
	if err != nil {
		return false, false
	}
	return content.PublicKey() != nil, true
}

// VerifiedRekorLogIndex returns the bundle's Rekor log index, or nil when it
// has none or when ignoreTLog means no transparency-log entry was verified.
func VerifiedRekorLogIndex(b *bundle.Bundle, ignoreTLog bool) *int64 {
	if ignoreTLog {
		return nil
	}
	idx := rekorLogIndex(b)
	if idx <= 0 {
		return nil
	}
	return &idx
}

func rekorLogIndex(b *bundle.Bundle) int64 {
	if b == nil || b.Bundle == nil {
		return 0
	}
	vm := b.GetVerificationMaterial()
	if vm == nil {
		return 0
	}
	entries := vm.GetTlogEntries()
	if len(entries) == 0 {
		return 0
	}
	return entries[0].GetLogIndex()
}

// sanitizeSigstoreError strips Go format-string artifacts that
// sigstore-go produces when its threshold-not-met paths wrap an empty
// errors.Join(...) chain with %w. The literal "%!w(<nil>)" leaks into
// user-visible error messages; this helper removes it so the surface
// reads as "threshold not met for verified signed timestamps: 0 < 1"
// instead of "...: 0 < 1; error: %!w(<nil>)".
//
// Tracked upstream; safe to remove when sigstore-go's tsa.go and
// similar wraps guard against nil joins.
func sanitizeSigstoreError(err error) string {
	msg := err.Error()
	for _, suffix := range []string{
		"; error: %!w(<nil>)",
		": %!w(<nil>)",
		" %!w(<nil>)",
		"%!w(<nil>)",
	} {
		msg = strings.ReplaceAll(msg, suffix, "")
	}
	return msg
}

// isCertChainError reports whether the sigstore error string signals
// a stale trusted-root condition. Used to suggest `aicr trust update`.
func isCertChainError(msg string) bool {
	stale := []string{
		"certificate signed by unknown authority",
		"certificate chain",
		"x509",
		"unable to verify certificate",
		"root certificate",
	}
	lower := strings.ToLower(msg)
	for _, s := range stale {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}
