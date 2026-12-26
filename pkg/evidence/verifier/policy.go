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
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sigstore/sigstore-go/pkg/bundle"
	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/trustpolicy"
)

// policySignature is a signature a policy accepted, and the signer rule that
// accepted it.
type policySignature struct {
	claims     *SignerClaims
	signerRule string
	class      trustpolicy.Class
}

// verifyUnderPolicy verifies b, whose statement binds digest, against the
// catalog rule policy selects for it, and matches the verified signer to one of
// that rule's signers. It also returns the selected rule, nil when none was,
// so a refusal still reports the rule that refused.
func verifyUnderPolicy(
	ctx context.Context,
	mat *MaterializedBundle,
	policy *trustpolicy.Policy,
	src bundleattest.TrustedRootSource,
	b *bundle.Bundle,
	digest []byte,
) (*policySignature, *trustpolicy.CatalogRule, error) {

	// Evidence records no catalog identity yet, which selects the embedded
	// NVIDIA catalog.
	rule, err := policy.SelectCatalog(nil)
	if err != nil {
		msg := err.Error()
		if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			msg = se.Message
		}
		return nil, nil, newPolicyRefusal(msg,
			"add a spec.catalogs rule that matches the catalog the evidence was produced against")
	}
	if err = checkEvidenceRegistry(mat.Reference, rule.Evidence.Registries.Evidence, rule.String()); err != nil {
		return nil, rule, err
	}

	keySigned, known := signedWithKey(b)
	switch {
	case known && keySigned && !slices.ContainsFunc(rule.Evidence.Signers, isKeySigner):
		return nil, rule, newPolicyRefusal(
			"the bundle is signed with a key, and catalog rule "+rule.String()+
				" of evidence trust policy "+policy.Metadata.Name+" lists no key or kms signer",
			"add a key or kms signer to evidence.signers of catalog rule "+rule.String()+", or sign keylessly")
	case known && keySigned:
		return nil, rule, errors.New(errors.ErrCodeInternal, "key signers are not implemented")
	case known && !slices.ContainsFunc(rule.Evidence.Signers, isKeylessSigner):
		return nil, rule, newPolicyRefusal(
			"the bundle is signed with a keyless certificate, and catalog rule "+rule.String()+
				" of evidence trust policy "+policy.Metadata.Name+" lists no keyless or firstParty signer",
			"add a keyless or firstParty signer to evidence.signers of catalog rule "+rule.String()+
				", or sign with a key the rule lists")
	}

	trustedMaterial, err := src(ctx)
	if err != nil {
		return nil, rule, err
	}
	v, err := verify.NewVerifier(trustedMaterial, ruleTLogPolicy(rule).VerifierOptions()...)
	if err != nil {
		return nil, rule, errors.Wrap(errors.ErrCodeInternal, "failed to create sigstore verifier", err)
	}
	// The signer is matched against the rule's signers below, after
	// sigstore-go has checked the certificate chain and the transparency log.
	result, err := v.Verify(b, verify.NewPolicy(
		verify.WithArtifactDigest("sha256", digest),
		verify.WithoutIdentitiesUnsafe(),
	))
	if err != nil {
		return nil, rule, sigstoreVerifyError(err)
	}
	if result == nil || result.Signature == nil || result.Signature.Certificate == nil {
		return nil, rule, errors.New(errors.ErrCodeUnauthorized,
			"sigstore verification returned no signing certificate")
	}
	cert := *result.Signature.Certificate

	matched, class, err := matchKeylessSigner(policy, rule, cert)
	if err != nil {
		return nil, rule, err
	}
	return &policySignature{
		claims: &SignerClaims{
			Identity:      cert.SubjectAlternativeName,
			Issuer:        cert.Issuer,
			RekorLogIndex: verifiedRekorLogIndex(b, rule.Evidence.TransparencyLog == trustpolicy.TransparencyLogIgnore),
		},
		signerRule: matched,
		class:      class,
	}, rule, nil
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
		"signer "+cert.SubjectAlternativeName+" (issuer "+cert.Issuer+") matches no signer rule of catalog rule "+
			rule.String()+" in evidence trust policy "+policy.Metadata.Name,
		"add a signer for this identity and issuer to evidence.signers of catalog rule "+rule.String()+
			", or have the evidence signed by a signer the rule lists")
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
	id, err = verify.NewShortCertificateIdentity(rule.Issuer, "", "", rule.Identity)
	return id, true, err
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
