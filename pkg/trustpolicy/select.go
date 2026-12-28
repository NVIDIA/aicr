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
	"fmt"
	"strings"

	"aicr.run/pkg/errors"
)

// SelectCatalog returns the evidence rule for the catalog ref names. A nil ref,
// evidence that records no catalog, selects the embedded NVIDIA catalog. No
// matching rule that carries evidence is ErrCodeNotFound.
func (p *Policy) SelectCatalog(ref *CatalogRef) (*CatalogRule, error) {
	want := CatalogRef{Name: CatalogNVIDIA, Source: CatalogSourceEmbedded}
	if ref != nil {
		want = *ref
	}
	for i := range p.Spec.Catalogs {
		rule := &p.Spec.Catalogs[i]
		if rule.Evidence != nil && rule.Match.Name == want.Name && rule.Match.Source == want.Source {
			return rule, nil
		}
	}
	return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf(
		"evidence trust policy %s: no spec.catalogs[].match for %s (%s)", p.Metadata.Name, want.Name, want.Source))
}

// CatalogRuleForRepository returns the oci rule whose repository prefix
// repository, a "registry/repository" with no scheme, tag or digest, starts
// with. No matching rule is ErrCodeNotFound.
func (p *Policy) CatalogRuleForRepository(repository string) (*CatalogRule, error) {
	for i := range p.Spec.Catalogs {
		rule := &p.Spec.Catalogs[i]
		if rule.Match.Source == CatalogSourceOCI && strings.HasPrefix(repository, rule.Match.Repository) {
			return rule, nil
		}
	}
	return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf(
		"evidence trust policy %s: no spec.catalogs[].match.repository for %q", p.Metadata.Name, repository))
}

// CatalogRuleForDigest returns the dir rule that pins digest. No matching rule
// is ErrCodeNotFound.
func (p *Policy) CatalogRuleForDigest(digest string) (*CatalogRule, error) {
	for i := range p.Spec.Catalogs {
		rule := &p.Spec.Catalogs[i]
		if rule.Match.Source == CatalogSourceDir && rule.Match.Digest == digest {
			return rule, nil
		}
	}
	return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf(
		"evidence trust policy %s: no spec.catalogs[].match.digest for %q", p.Metadata.Name, digest))
}
