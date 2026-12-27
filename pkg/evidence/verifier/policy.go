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
	"strings"

	"github.com/sigstore/sigstore-go/pkg/bundle"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/trustpolicy/sigverify"
)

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

// verifyUnderPolicy verifies b, whose statement binds digest, against
// opts.CatalogRule, or else the catalog rule opts.Policy selects for it, and
// matches the verified signer to one of that rule's evidence signers. The trace
// is filled on failure too, so a refusal still reports the rule that refused.
func verifyUnderPolicy(
	ctx context.Context,
	mat *MaterializedBundle,
	opts VerifyOptions,
	src bundleattest.TrustedRootSource,
	b *bundle.Bundle,
	digest []byte,
) (*policySignature, policyTrace, error) {

	var trace policyTrace
	policy := opts.Policy

	rule := opts.CatalogRule
	if rule == nil {
		// Evidence records no catalog identity yet, which selects the
		// embedded NVIDIA catalog.
		selected, err := policy.SelectCatalog(nil)
		if err != nil {
			msg := err.Error()
			if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
				msg = se.Message
			}
			return nil, trace, newPolicyRefusal(msg,
				"add a spec.catalogs rule that matches the catalog the evidence was produced against")
		}
		rule = selected
	}
	trace.catalog = rule
	if rule.Evidence == nil {
		return nil, trace, newPolicyRefusal("catalog rule "+rule.String()+" has no evidence block",
			"add an evidence block to catalog rule "+rule.String()+" of evidence trust policy "+policy.Metadata.Name)
	}
	if err := checkEvidenceRegistry(mat.Reference, rule.Evidence.Registries.Evidence, rule.String()); err != nil {
		return nil, trace, err
	}

	match, warnings, err := sigverify.Verify(ctx, b, digest, sigverify.Signers{
		List:            rule.Evidence.Signers,
		TransparencyLog: rule.Evidence.TransparencyLog,
		Field:           "evidence.signers",
		Subject:         "evidence",
		Rule:            rule.String(),
		Policy:          policy.Metadata.Name,
	}, src)
	trace.warnings = warnings
	if refusal, ok := stderrors.AsType[*sigverify.Refusal](err); ok {
		return nil, trace, newPolicyRefusal(refusal.Msg, refusal.Hint)
	}
	if err != nil {
		return nil, trace, err
	}
	return &policySignature{
		claims: &SignerClaims{
			Identity:      match.Identity,
			Issuer:        match.Issuer,
			RekorLogIndex: match.RekorLogIndex,
		},
		signerRule: match.Label,
		class:      match.Class,
	}, trace, nil
}

// EvidenceRegistryRefusal returns the cause Verify records when ref, an
// evidence reference with no scheme, is under none of prefixes, the
// registries.evidence of rule, and nil when the rule admits ref. A caller uses
// it to refuse a reference before Verify pulls it.
func EvidenceRegistryRefusal(ref string, prefixes []string, rule string) *FailureCause {
	err := checkEvidenceRegistry(ref, prefixes, rule)
	if err == nil {
		return nil
	}
	return classifyFailure(stepSignature, err)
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
