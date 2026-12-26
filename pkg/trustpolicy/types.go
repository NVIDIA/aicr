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
	"crypto"
	"fmt"
	"strings"

	"aicr.run/pkg/header"
)

// Kind and APIVersion identify an EvidenceTrustPolicy document.
const (
	Kind       = "EvidenceTrustPolicy"
	APIVersion = header.GroupVersionV1Beta1
)

// The catalog identity that evidence can be tied to.
const (
	CatalogNVIDIA         = "nvidia"
	CatalogSourceEmbedded = "embedded"
)

// Class is the trust class a signer rule grants.
type Class string

// The signer classes.
const (
	ClassFirstParty Class = "first-party"
	ClassPartner    Class = "partner"
	ClassCommunity  Class = "community"
)

// TransparencyLog says whether evidence signatures need a transparency-log
// entry.
type TransparencyLog string

// The transparency-log settings.
const (
	TransparencyLogRequired TransparencyLog = "required"
	TransparencyLogIgnore   TransparencyLog = "ignore"
)

// LegacyEvidence says whether evidence in a superseded format is accepted.
type LegacyEvidence string

// The legacy-evidence settings.
const (
	LegacyEvidenceAccept LegacyEvidence = "accept"
	LegacyEvidenceReject LegacyEvidence = "reject"
)

// Policy is an EvidenceTrustPolicy document.
type Policy struct {
	Kind       string   `json:"kind" yaml:"kind"`
	APIVersion string   `json:"apiVersion" yaml:"apiVersion"`
	Metadata   Metadata `json:"metadata" yaml:"metadata"`
	Spec       Spec     `json:"spec" yaml:"spec"`
}

// Metadata names a Policy.
type Metadata struct {
	Name string `json:"name" yaml:"name"`
}

// Spec holds the rules of a Policy.
type Spec struct {
	Catalogs []CatalogRule `json:"catalogs" yaml:"catalogs"`
}

// CatalogRule holds the evidence rule for one catalog.
type CatalogRule struct {
	Match    CatalogMatch `json:"match" yaml:"match"`
	Evidence EvidenceRule `json:"evidence" yaml:"evidence"`
}

// String returns the matched catalog, such as "nvidia (embedded)".
func (r *CatalogRule) String() string {
	return fmt.Sprintf("%s (%s)", r.Match.Name, r.Match.Source)
}

// CatalogMatch selects the catalog a CatalogRule applies to.
type CatalogMatch struct {
	Name   string `json:"name" yaml:"name"`
	Source string `json:"source" yaml:"source"`
}

// EvidenceRule says which evidence a catalog accepts.
type EvidenceRule struct {
	Signers         []EvidenceSigner `json:"signers" yaml:"signers"`
	TransparencyLog TransparencyLog  `json:"transparencyLog,omitempty" yaml:"transparencyLog,omitempty"`
	Registries      Registries       `json:"registries,omitzero" yaml:"registries,omitempty"`
	LegacyEvidence  LegacyEvidence   `json:"legacyEvidence,omitempty" yaml:"legacyEvidence,omitempty"`
}

// Registries lists the allowed registry prefixes. An empty list allows any.
type Registries struct {
	Evidence        []string `json:"evidence,omitempty" yaml:"evidence,omitempty"`
	ValidatorImages []string `json:"validatorImages,omitempty" yaml:"validatorImages,omitempty"`
}

// EvidenceSigner is a SignerRule with the class it grants.
type EvidenceSigner struct {
	Class      Class `json:"class" yaml:"class"`
	SignerRule `yaml:",inline"`
}

// Describe returns the class and the signer it is granted to, for messages.
func (s EvidenceSigner) Describe() string {
	switch {
	case s.FirstParty != nil:
		branches := strings.Join(s.FirstParty.Branches, ", ")
		if branches == anyBranch {
			branches = "any branch"
		}
		return fmt.Sprintf("%s: %s on %s", s.Class, strings.Join(s.FirstParty.Workflows, ", "), branches)
	case s.Keyless != nil:
		return fmt.Sprintf("%s: keyless %s %s", s.Class, s.Keyless.Issuer, s.Keyless.Identity)
	case s.Key != nil:
		return fmt.Sprintf("%s: key %s", s.Class, s.Key.PublicKey)
	default:
		return fmt.Sprintf("%s: kms %s", s.Class, s.KMS)
	}
}

// SignerRule names one signer; exactly one field is set. #4607 reuses it for
// catalog signers.
type SignerRule struct {
	Keyless    *KeylessRule    `json:"keyless,omitempty" yaml:"keyless,omitempty"`
	Key        *KeyRule        `json:"key,omitempty" yaml:"key,omitempty"`
	KMS        string          `json:"kms,omitempty" yaml:"kms,omitempty"`
	FirstParty *FirstPartyRule `json:"firstParty,omitempty" yaml:"firstParty,omitempty"`
}

// KeyRule pins a signer by a PEM public-key file.
type KeyRule struct {
	PublicKey string `json:"publicKey" yaml:"publicKey"`

	pub crypto.PublicKey
}

// Parsed returns the key read from PublicKey when the policy was loaded.
func (k *KeyRule) Parsed() crypto.PublicKey {
	return k.pub
}

// CatalogRef is a catalog identity recorded in evidence.
type CatalogRef struct {
	Name   string `json:"name" yaml:"name"`
	Source string `json:"source" yaml:"source"`
}
