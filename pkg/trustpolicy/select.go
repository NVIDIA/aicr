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

	"aicr.run/pkg/errors"
)

// SelectCatalog returns the rule for the catalog ref names. A nil ref, evidence
// that records no catalog, selects the embedded NVIDIA catalog. No matching
// rule is ErrCodeNotFound.
func (p *Policy) SelectCatalog(ref *CatalogRef) (*CatalogRule, error) {
	want := CatalogMatch{Name: CatalogNVIDIA, Source: CatalogSourceEmbedded}
	if ref != nil {
		want = CatalogMatch(*ref)
	}
	for i := range p.Spec.Catalogs {
		if p.Spec.Catalogs[i].Match == want {
			return &p.Spec.Catalogs[i], nil
		}
	}
	return nil, errors.New(errors.ErrCodeNotFound, fmt.Sprintf(
		"evidence trust policy %s: no spec.catalogs[].match for %s (%s)", p.Metadata.Name, want.Name, want.Source))
}
