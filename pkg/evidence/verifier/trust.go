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
	"slices"
	"strings"

	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/trustpolicy"
)

// The TrustResult.Source values: what decided which signer to accept.
const (
	TrustSourcePolicy = "policy"
	TrustSourceFlags  = "flags"
	TrustSourceNone   = "none"
)

const (
	trustAnyCatalog       = "any catalog"
	trustAnyKeylessSigner = "any keyless identity"
	warnNoSignerPinned    = "signature verified but no signer pinned — any Fulcio identity will pass"
)

// TrustResult records the trust a verification run applied. Every run whose
// bundle materialized carries one.
type TrustResult struct {
	// Source is one of the TrustSource* constants.
	Source string `json:"source" yaml:"source"`
	// Policy is the applied policy's metadata.name.
	Policy string `json:"policy,omitempty" yaml:"policy,omitempty"`
	// Catalog is the validator catalog the signer is accepted for.
	Catalog string `json:"catalog,omitempty" yaml:"catalog,omitempty"`
	// Signer is the rule that accepted the verified signer. Empty until a
	// signature verifies.
	Signer string `json:"signer,omitempty" yaml:"signer,omitempty"`
	// Class is the trust class that rule grants.
	Class    string   `json:"class,omitempty" yaml:"class,omitempty"`
	Warnings []string `json:"warnings,omitempty" yaml:"warnings,omitempty"`
}

// newTrustResult returns what is known about opts' trust before any signature
// is checked.
func newTrustResult(opts VerifyOptions) *TrustResult {
	if opts.Policy != nil {
		return &TrustResult{Source: TrustSourcePolicy, Policy: opts.Policy.Metadata.Name}
	}
	source := TrustSourceNone
	if opts.ExpectedIssuer != "" || opts.ExpectedIdentityRegexp != "" || opts.Key != "" {
		source = TrustSourceFlags
	}
	return &TrustResult{Source: source, Catalog: trustAnyCatalog}
}

// noSignerPinned reports whether opts accept a keyless signature from any
// identity: no policy, no key and no keyless pins.
func noSignerPinned(opts VerifyOptions) bool {
	return opts.Policy == nil && opts.Key == "" && opts.ExpectedIssuer == "" && opts.ExpectedIdentityRegexp == ""
}

// ignoresTLog reports whether the run verified without requiring a
// transparency-log entry: the selected catalog rule decides under a policy,
// IgnoreTLog otherwise.
func ignoresTLog(opts VerifyOptions, catalog *trustpolicy.CatalogRule) bool {
	if opts.Policy == nil {
		return opts.IgnoreTLog
	}
	return catalog != nil && catalog.Evidence.TransparencyLog == trustpolicy.TransparencyLogIgnore
}

// recordSigner records the rule that accepted sig's signer and the class it
// grants.
func (t *TrustResult) recordSigner(opts VerifyOptions, sig *SignatureResult) {
	if opts.Policy != nil {
		t.Signer, t.Class = sig.SignerRule, string(sig.Class)
		return
	}
	t.Class = string(trustpolicy.ClassCommunity)
	switch {
	case opts.Key != "":
		t.Signer = "flags: key " + sig.Signer.Identity
	case noSignerPinned(opts):
		t.Signer = trustAnyKeylessSigner
	default:
		t.Signer = "flags: keyless issuer " + cmp.Or(opts.ExpectedIssuer, "any issuer") +
			", identity " + cmp.Or(opts.ExpectedIdentityRegexp, "any identity")
	}
}

// checkPredicateRules applies the legacyEvidence and registries.validatorImages
// rules of catalog to pred. full is checkPredicateSchema's result. A nil catalog
// applies no rule, and a predicate that records no images passes.
func checkPredicateRules(catalog *trustpolicy.CatalogRule, pred *attestation.Predicate, full bool) error {
	if catalog == nil {
		return nil
	}
	rule := catalog.String()
	if catalog.Evidence.LegacyEvidence == trustpolicy.LegacyEvidenceReject && !full {
		return newPolicyRefusal(
			"predicate schemaVersion "+pred.SchemaVersion+" is legacy evidence, and catalog rule "+rule+
				" sets legacyEvidence: reject",
			"produce the evidence with aicr v1.6 or later, or set legacyEvidence: accept on catalog rule "+rule)
	}
	prefixes := catalog.Evidence.Registries.ValidatorImages
	if len(prefixes) == 0 {
		return nil
	}
	for _, v := range pred.ValidatorImages {
		if !slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(v.Image, p) }) {
			return newPolicyRefusal(
				"validator image "+v.Image+" is under none of registries.validatorImages ["+
					strings.Join(prefixes, ", ")+"] of catalog rule "+rule,
				"add the image's registry to registries.validatorImages of catalog rule "+rule)
		}
	}
	return nil
}
