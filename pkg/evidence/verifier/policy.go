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

package verifier

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
)

// resolveKMSIdentity resolves a kms signer. A variable so tests can stand in
// for a live provider.
var resolveKMSIdentity = bundleattest.NewKeyVerificationIdentity

// policyTrace is what a policy run learned that is reported whether or not the
// signature was accepted.
type policyTrace struct {
	// catalog is the selected rule, nil when none was.
	catalog *trustpolicy.CatalogRule
	// warnings names the key signers that could not be resolved.
	warnings []string
}

// policySignature is a signature a policy accepted, and the signer rule that
// accepted it.
type policySignature struct {
	claims     *SignerClaims
	signerRule string
	class      trustpolicy.Class
}

// verifyUnderPolicy verifies b, whose statement binds digest, against the
// catalog rule policy selects for it, and matches the verified signer to one of
// that rule's signers. The trace is filled on failure too, so a refusal still
// reports the rule that refused.
func verifyUnderPolicy(
	ctx context.Context,
	mat *MaterializedBundle,
	policy *trustpolicy.Policy,
	src bundleattest.TrustedRootSource,
	b *bundle.Bundle,
	digest []byte,
) (*policySignature, policyTrace, error) {

	var trace policyTrace

	// Evidence records no catalog identity yet, which selects the embedded
	// NVIDIA catalog.
	rule, err := policy.SelectCatalog(nil)
	if err != nil {
		msg := err.Error()
		if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			msg = se.Message
		}
		return nil, trace, newPolicyRefusal(msg,
			"add a spec.catalogs rule that matches the catalog the evidence was produced against")
	}
	trace.catalog = rule
	if err = checkEvidenceRegistry(mat.Reference, rule.Evidence.Registries.Evidence, rule.String()); err != nil {
		return nil, trace, err
	}

	keySigned, known := signedWithKey(b)
	switch {
	case known && keySigned && !slices.ContainsFunc(rule.Evidence.Signers, isKeySigner):
		return nil, trace, newPolicyRefusal(
			"the bundle is signed with a key, and catalog rule "+rule.String()+
				" of evidence trust policy "+policy.Metadata.Name+" lists no key or kms signer",
			"add a key or kms signer to evidence.signers of catalog rule "+rule.String()+", or sign keylessly")
	case known && keySigned:
		accepted, warnings, keyErr := verifyKeySigned(ctx, policy, rule, src, b, digest)
		trace.warnings = warnings
		return accepted, trace, keyErr
	case known && !slices.ContainsFunc(rule.Evidence.Signers, isKeylessSigner):
		return nil, trace, newPolicyRefusal(
			"the bundle is signed with a keyless certificate, and catalog rule "+rule.String()+
				" of evidence trust policy "+policy.Metadata.Name+" lists no keyless or firstParty signer",
			"add a keyless or firstParty signer to evidence.signers of catalog rule "+rule.String()+
				", or sign with a key the rule lists")
	}

	trustedMaterial, err := src(ctx)
	if err != nil {
		return nil, trace, err
	}
	v, err := verify.NewVerifier(trustedMaterial, ruleTLogPolicy(rule).VerifierOptions()...)
	if err != nil {
		return nil, trace, errors.Wrap(errors.ErrCodeInternal, "failed to create sigstore verifier", err)
	}
	// The signer is matched against the rule's signers below, after
	// sigstore-go has checked the certificate chain and the transparency log.
	result, err := v.Verify(b, verify.NewPolicy(
		verify.WithArtifactDigest("sha256", digest),
		verify.WithoutIdentitiesUnsafe(),
	))
	if err != nil {
		return nil, trace, sigstoreVerifyError(err)
	}
	if result == nil || result.Signature == nil || result.Signature.Certificate == nil {
		return nil, trace, errors.New(errors.ErrCodeUnauthorized,
			"sigstore verification returned no signing certificate")
	}
	cert := *result.Signature.Certificate

	matched, class, err := matchKeylessSigner(policy, rule, cert)
	if err != nil {
		return nil, trace, err
	}
	return &policySignature{
		claims: &SignerClaims{
			Identity:      cert.SubjectAlternativeName,
			Issuer:        cert.Issuer,
			RekorLogIndex: verifiedRekorLogIndex(b, rule.Evidence.TransparencyLog == trustpolicy.TransparencyLogIgnore),
		},
		signerRule: matched,
		class:      class,
	}, trace, nil
}

// verifyKeySigned verifies b against the key and kms signers of rule in
// document order; the first that verifies wins. A signer that cannot be
// resolved is skipped with a warning, and its error is returned when no other
// signer verifies, because the bundle was then never checked against every key.
func verifyKeySigned(
	ctx context.Context,
	policy *trustpolicy.Policy,
	rule *trustpolicy.CatalogRule,
	src bundleattest.TrustedRootSource,
	b *bundle.Bundle,
	digest []byte,
) (*policySignature, []string, error) {

	var warnings []string
	var resolveErr, verifyErr error
	ignoreTLog := rule.Evidence.TransparencyLog == trustpolicy.TransparencyLogIgnore
	for j, signer := range rule.Evidence.Signers {
		if !isKeySigner(signer) {
			continue
		}
		if ctx.Err() != nil {
			return nil, warnings, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "verify against the policy's key signers")
		}
		identity, err := keyIdentity(ctx, signer, src)
		if err != nil {
			slog.Warn("could not resolve an evidence trust policy key signer",
				"policy", policy.Metadata.Name, "signer", j, "error", err)
			warnings = append(warnings, fmt.Sprintf("signers[%d] %s could not be resolved", j, signer.Describe()))
			resolveErr = cmp.Or(resolveErr, err)
			continue
		}
		fingerprint, err := keyFingerprintOf(identity)
		if err != nil {
			return nil, warnings, err
		}
		trustedMaterial, err := identity.TrustedMaterial(ctx)
		if err != nil {
			return nil, warnings, err
		}
		v, err := verify.NewVerifier(trustedMaterial, ruleTLogPolicy(rule).VerifierOptions()...)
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
		return &policySignature{
			claims: &SignerClaims{
				Identity:      fingerprint,
				Issuer:        attestation.KeySignerIssuer,
				RekorLogIndex: verifiedRekorLogIndex(b, ignoreTLog),
			},
			signerRule: fmt.Sprintf("signers[%d] %s", j, signer.Describe()),
			class:      signer.Class,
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
		"evidence.signers of catalog rule " + rule.String() + " in evidence trust policy " + policy.Metadata.Name
	if verifyErr != nil {
		return nil, warnings, errors.Wrap(errors.ErrCodeUnauthorized, msg, sigstoreVerifyError(verifyErr))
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
	return resolveKMSIdentity(ctx, signer.KMS, src)
}

// matchKeylessSigner returns the first keyless or firstParty signer of rule, in
// document order, that admits cert, labeled with its index, and the class it
// grants.
func matchKeylessSigner(policy *trustpolicy.Policy, rule *trustpolicy.CatalogRule, cert certificate.Summary) (string, trustpolicy.Class, error) {
	for j, signer := range rule.Evidence.Signers {
		id, ok, err := certificateIdentity(signer)
		switch {
		case !ok:
			continue
		case err != nil:
			return "", "", errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"evidence trust policy %s: catalog rule %s: evidence.signers[%d]", policy.Metadata.Name, rule, j), err)
		case id.Verify(cert) == nil:
			return fmt.Sprintf("signers[%d] %s", j, signer.Describe()), signer.Class, nil
		}
	}
	return "", "", newPolicyRefusal(
		"signer "+cert.SubjectAlternativeName+" (issuer "+cert.Issuer+
			", source repository "+cmp.Or(cert.SourceRepositoryURI, "none")+") matches no signer rule of catalog rule "+
			rule.String()+" in evidence trust policy "+policy.Metadata.Name,
		"add a signer rule to evidence.signers of catalog rule "+rule.String()+
			" that admits this identity, issuer and source repository, or check that the evidence came from the expected signer")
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

// ruleTLogPolicy returns the transparency-log requirement of rule. Any value
// but "ignore" requires the log.
func ruleTLogPolicy(rule *trustpolicy.CatalogRule) bundleattest.VerifyTransparencyPolicy {
	if rule.Evidence.TransparencyLog == trustpolicy.TransparencyLogIgnore {
		return bundleattest.NewNoTLogVerifyPolicy()
	}
	return bundleattest.NewRequireTLogPolicy()
}

// checkEvidenceRegistry refuses an evidence reference outside every prefix of
// a catalog rule's registries.evidence. Empty prefixes admit any reference. A
// directory input, ref "", has no registry to check, so a rule with prefixes
// refuses it.
func checkEvidenceRegistry(ref string, prefixes []string, rule string) error {
	if len(prefixes) == 0 {
		return nil
	}
	allowed := strings.Join(prefixes, ", ")
	if ref == "" {
		return newPolicyRefusal(
			"catalog rule "+rule+" admits evidence only from registries.evidence ["+allowed+
				"], and a directory input has no registry reference to check",
			"verify the bundle by its OCI reference or pointer file, or remove registries.evidence from catalog rule "+rule)
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(ref, prefix) {
			return nil
		}
	}
	return newPolicyRefusal(
		"evidence reference "+ref+" is under none of registries.evidence ["+allowed+"] of catalog rule "+rule,
		"add the evidence registry to registries.evidence of catalog rule "+rule+
			", or publish the evidence under an allowed prefix")
}
