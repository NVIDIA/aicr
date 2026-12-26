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

package trustpolicy

import (
	stderrors "errors"
	"fmt"
	"regexp/syntax"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
)

// kmsSchemes repeats the list in pkg/bundler/attestation, which this package
// cannot import.
var kmsSchemes = []string{"awskms://", "gcpkms://", "azurekms://", "hashivault://"}

// fieldError says which field of a policy is refused, and why.
type fieldError struct {
	field, reason string
}

func (e *fieldError) Error() string { return e.field + ": " + e.reason }

func refuse(field, format string, args ...any) error {
	return &fieldError{field: field, reason: fmt.Sprintf(format, args...)}
}

// validate checks every rule that needs no I/O.
func (p *Policy) validate(name string) error {
	if err := p.check(); err != nil {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("evidence trust policy %s: %s", name, err))
	}
	return nil
}

func (p *Policy) check() error {
	if strings.TrimSpace(p.Metadata.Name) == "" {
		return refuse("metadata.name", "is required")
	}
	if len(p.Spec.Catalogs) == 0 {
		return refuse("spec.catalogs", "needs at least one rule")
	}
	seen := make(map[CatalogMatch]bool, len(p.Spec.Catalogs))
	for i, rule := range p.Spec.Catalogs {
		path := fmt.Sprintf("spec.catalogs[%d]", i)
		if rule.Match.Name != CatalogNVIDIA {
			return refuse(path+".match.name", "%q is not supported; use %q", rule.Match.Name, CatalogNVIDIA)
		}
		if rule.Match.Source != CatalogSourceEmbedded {
			return refuse(path+".match.source", "%q is not supported; use %q", rule.Match.Source, CatalogSourceEmbedded)
		}
		if seen[rule.Match] {
			return refuse(path+".match", "duplicates an earlier rule")
		}
		seen[rule.Match] = true
		if err := rule.Evidence.check(path + ".evidence"); err != nil {
			return err
		}
	}
	return nil
}

func (r EvidenceRule) check(path string) error {
	if len(r.Signers) == 0 {
		return refuse(path+".signers", "needs at least one rule")
	}
	switch r.TransparencyLog {
	case "", TransparencyLogRequired, TransparencyLogIgnore:
	default:
		return refuse(path+".transparencyLog", "%q is not %q or %q",
			r.TransparencyLog, TransparencyLogRequired, TransparencyLogIgnore)
	}
	for i, signer := range r.Signers {
		signerPath := fmt.Sprintf("%s.signers[%d]", path, i)
		if err := signer.check(signerPath); err != nil {
			return err
		}
		if r.TransparencyLog == TransparencyLogIgnore && (signer.Keyless != nil || signer.FirstParty != nil) {
			return refuse(path+".transparencyLog",
				"%q cannot apply to the keyless signer at %s; use %q or only key and kms signers",
				TransparencyLogIgnore, signerPath, TransparencyLogRequired)
		}
	}
	if err := checkPrefixes(path+".registries.evidence", r.Registries.Evidence); err != nil {
		return err
	}
	if err := checkPrefixes(path+".registries.validatorImages", r.Registries.ValidatorImages); err != nil {
		return err
	}
	switch r.LegacyEvidence {
	case "", LegacyEvidenceAccept, LegacyEvidenceReject:
	default:
		return refuse(path+".legacyEvidence", "%q is not %q or %q",
			r.LegacyEvidence, LegacyEvidenceAccept, LegacyEvidenceReject)
	}
	return nil
}

// checkPrefixes requires the trailing "/" so that "ghcr.io/example" cannot
// also admit "ghcr.io/example-evil".
func checkPrefixes(path string, prefixes []string) error {
	for i, prefix := range prefixes {
		entry := fmt.Sprintf("%s[%d]", path, i)
		switch {
		case prefix == "":
			return refuse(entry, "is empty")
		case strings.Contains(prefix, "://"):
			return refuse(entry, "%q must not have a scheme", prefix)
		case !strings.HasSuffix(prefix, "/"):
			return refuse(entry, `%q must end in "/"`, prefix)
		case slices.Contains(prefixes[:i], prefix):
			return refuse(entry, "duplicate prefix %q", prefix)
		}
	}
	return nil
}

func (s EvidenceSigner) check(path string) error {
	kinds := 0
	for _, set := range []bool{s.Keyless != nil, s.Key != nil, s.KMS != "", s.FirstParty != nil} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		return refuse(path, "needs exactly one of keyless, key, kms or firstParty, got %d", kinds)
	}
	switch s.Class {
	case ClassFirstParty, ClassPartner, ClassCommunity:
	default:
		return refuse(path+".class", "%q is not %q, %q or %q",
			s.Class, ClassFirstParty, ClassPartner, ClassCommunity)
	}

	switch {
	case s.FirstParty != nil:
		if s.Class != ClassFirstParty {
			return refuse(path+".class", "a firstParty signer requires %q", ClassFirstParty)
		}
		if _, err := FirstParty(s.FirstParty.Workflows, s.FirstParty.Branches); err != nil {
			// Only the message, so the error carries one code, not two.
			reason := err.Error()
			if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
				reason = se.Message
			}
			return refuse(path+".firstParty", "%s", reason)
		}
	case s.Keyless != nil:
		return s.Keyless.check(path + ".keyless")
	case s.Key != nil:
		if s.Key.PublicKey == "" {
			return refuse(path+".key.publicKey", "is required")
		}
	default:
		lower := strings.ToLower(s.KMS)
		if !slices.ContainsFunc(kmsSchemes, func(scheme string) bool { return strings.HasPrefix(lower, scheme) }) {
			return refuse(path+".kms", "%q must start with one of %s", s.KMS, strings.Join(kmsSchemes, ", "))
		}
	}
	return nil
}

func (k *KeylessRule) check(path string) error {
	if k.Issuer == "" {
		return refuse(path+".issuer", "is required")
	}
	// syntax.Perl is what regexp.Compile, and so sigstore-go, parses with.
	re, err := syntax.Parse(k.Identity, syntax.Perl)
	if err != nil {
		return refuse(path+".identity", "does not compile: %v", err)
	}
	if !anchored(re) {
		return refuse(path+".identity",
			`%q must be anchored as a whole, such as "^(?:a|b)$" rather than "^a$|^b$"`, k.Identity)
	}
	return nil
}

// anchored reports whether every match of re spans the whole input. It reads
// the parse tree because a leading "^" and trailing "$" do not show that: "$"
// may be escaped, and each may bind to only one side of an alternation.
func anchored(re *syntax.Regexp) bool {
	return re.Op == syntax.OpConcat && len(re.Sub) >= 2 &&
		re.Sub[0].Op == syntax.OpBeginText && re.Sub[len(re.Sub)-1].Op == syntax.OpEndText
}

// applyDefaults writes the effective value of every optional setting.
func (p *Policy) applyDefaults() {
	for i := range p.Spec.Catalogs {
		rule := &p.Spec.Catalogs[i].Evidence
		if rule.TransparencyLog == "" {
			rule.TransparencyLog = TransparencyLogRequired
		}
		if rule.LegacyEvidence == "" {
			rule.LegacyEvidence = LegacyEvidenceAccept
		}
	}
}
