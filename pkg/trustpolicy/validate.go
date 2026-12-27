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
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
)

// kmsSchemes repeats the list in pkg/bundler/attestation, which this package
// cannot import.
var kmsSchemes = []string{"awskms://", "gcpkms://", "azurekms://", "hashivault://"}

// maxCatalogNameLength and catalogNamePattern repeat the catalog name grammar
// of pkg/recipe, which this package cannot import.
const maxCatalogNameLength = 63

var (
	catalogNamePattern   = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	catalogDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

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
	for i := range p.Spec.Catalogs {
		path := fmt.Sprintf("spec.catalogs[%d]", i)
		rule := &p.Spec.Catalogs[i]
		if err := rule.check(path); err != nil {
			return err
		}
		if err := rule.Match.checkOverlap(path+".match", p.Spec.Catalogs[:i]); err != nil {
			return err
		}
	}
	return nil
}

// check applies the rules of the match source: which match fields and which
// block the rule needs, which it may carry, and which it refuses.
func (r *CatalogRule) check(path string) error {
	m := r.Match
	var needed, optional string
	switch m.Source {
	case CatalogSourceEmbedded:
		needed = blockEvidence
		if m.Name != CatalogNVIDIA {
			return refuse(path+".match.name", "%q is not supported for source %q; use %q",
				m.Name, m.Source, CatalogNVIDIA)
		}
	case CatalogSourceOCI:
		needed, optional = blockCatalog, blockEvidence
		if err := checkThirdPartyName(path+".match.name", m.Name); err != nil {
			return err
		}
		if m.Repository == "" {
			return refuse(path+".match.repository", "is required for source %q", m.Source)
		}
		if err := checkPrefix(path+".match.repository", m.Repository); err != nil {
			return err
		}
	case CatalogSourceDir:
		optional = blockEvidence
		if err := checkThirdPartyName(path+".match.name", m.Name); err != nil {
			return err
		}
		if !catalogDigestPattern.MatchString(m.Digest) {
			return refuse(path+".match.digest", `%q must be "sha256:" and 64 lowercase hex characters`, m.Digest)
		}
	default:
		return refuse(path+".match.source", "%q is not %q, %q or %q",
			m.Source, CatalogSourceEmbedded, CatalogSourceOCI, CatalogSourceDir)
	}

	for _, f := range []struct {
		field   string
		set     bool
		allowed bool
	}{
		{".match.repository", m.Repository != "", m.Source == CatalogSourceOCI},
		{".match.digest", m.Digest != "", m.Source == CatalogSourceDir},
		{"." + blockEvidence, r.Evidence != nil, needed == blockEvidence || optional == blockEvidence},
		{"." + blockCatalog, r.Catalog != nil, needed == blockCatalog},
	} {
		if f.set && !f.allowed {
			return refuse(path+f.field, "is not allowed for source %q", m.Source)
		}
	}

	if needed == blockEvidence && r.Evidence == nil || needed == blockCatalog && r.Catalog == nil {
		return refuse(path+"."+needed, "is required for source %q", m.Source)
	}
	if r.Evidence != nil {
		if err := r.Evidence.check(path + "." + blockEvidence); err != nil {
			return err
		}
	}
	if r.Catalog != nil {
		return checkSigners(path+"."+blockCatalog, r.Catalog.Signers, r.Catalog.TransparencyLog)
	}
	return nil
}

func checkThirdPartyName(path, name string) error {
	switch {
	case len(name) > maxCatalogNameLength || !catalogNamePattern.MatchString(name):
		return refuse(path, "%q must be a lowercase DNS label of at most %d characters", name, maxCatalogNameLength)
	case name == CatalogNVIDIA:
		return refuse(path, "%q is reserved for source %q", name, CatalogSourceEmbedded)
	}
	return nil
}

// checkOverlap refuses a match that an earlier rule would also select, so that
// selection is unambiguous.
func (m CatalogMatch) checkOverlap(path string, earlier []CatalogRule) error {
	for i, rule := range earlier {
		prev := rule.Match
		if prev.Source != m.Source {
			continue
		}
		switch m.Source {
		case CatalogSourceOCI:
			if strings.HasPrefix(m.Repository, prev.Repository) || strings.HasPrefix(prev.Repository, m.Repository) {
				return refuse(path+".repository", "%q overlaps %q of spec.catalogs[%d]", m.Repository, prev.Repository, i)
			}
		case CatalogSourceDir:
			if m.Digest == prev.Digest {
				return refuse(path+".digest", "duplicates that of spec.catalogs[%d]", i)
			}
		default:
			return refuse(path, "duplicates an earlier rule")
		}
	}
	return nil
}

// checkSigners checks the signers and transparencyLog of the block at path.
func checkSigners(path string, signers []EvidenceSigner, tlog TransparencyLog) error {
	if len(signers) == 0 {
		return refuse(path+".signers", "needs at least one rule")
	}
	switch tlog {
	case "", TransparencyLogRequired, TransparencyLogIgnore:
	default:
		return refuse(path+".transparencyLog", "%q is not %q or %q",
			tlog, TransparencyLogRequired, TransparencyLogIgnore)
	}
	for i, signer := range signers {
		signerPath := fmt.Sprintf("%s.signers[%d]", path, i)
		if err := signer.check(signerPath); err != nil {
			return err
		}
		if tlog == TransparencyLogIgnore && (signer.Keyless != nil || signer.FirstParty != nil) {
			return refuse(path+".transparencyLog",
				"%q cannot apply to the keyless signer at %s; use %q or only key and kms signers",
				TransparencyLogIgnore, signerPath, TransparencyLogRequired)
		}
	}
	return nil
}

func (r EvidenceRule) check(path string) error {
	if err := checkSigners(path, r.Signers, r.TransparencyLog); err != nil {
		return err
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
// also admit "ghcr.io/example-other".
func checkPrefixes(path string, prefixes []string) error {
	for i, prefix := range prefixes {
		entry := fmt.Sprintf("%s[%d]", path, i)
		if err := checkPrefix(entry, prefix); err != nil {
			return err
		}
		if slices.Contains(prefixes[:i], prefix) {
			return refuse(entry, "duplicate prefix %q", prefix)
		}
	}
	return nil
}

func checkPrefix(path, prefix string) error {
	switch {
	case prefix == "":
		return refuse(path, "is empty")
	case strings.Contains(prefix, "://"):
		return refuse(path, "%q must not have a scheme", prefix)
	case !strings.HasSuffix(prefix, "/"):
		return refuse(path, `%q must end in "/"`, prefix)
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
		if rule := p.Spec.Catalogs[i].Evidence; rule != nil {
			if rule.TransparencyLog == "" {
				rule.TransparencyLog = TransparencyLogRequired
			}
			if rule.LegacyEvidence == "" {
				rule.LegacyEvidence = LegacyEvidenceAccept
			}
		}
		if rule := p.Spec.Catalogs[i].Catalog; rule != nil && rule.TransparencyLog == "" {
			rule.TransparencyLog = TransparencyLogRequired
		}
	}
}
