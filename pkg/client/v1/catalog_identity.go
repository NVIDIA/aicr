// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package aicr

import (
	"log/slog"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/recipe"
)

// catalogMismatchNotice announces that a saved recipe stops loading against a
// catalog other than the one its metadata.catalog records.
var catalogMismatchNotice = deprecation.Notice{
	Subject:     "loading a recipe against a catalog other than the one it records",
	Replacement: "the catalog the recipe was resolved from, or a recipe resolved again from the selected catalog",
	RemovedIn:   catalogRemovalRelease,
	Anchor:      "recipes-loaded-against-a-different-catalog",
}

// CatalogNotice returns the deprecation notice for a recipe that LoadRecipe
// or AdoptRecipe accepted although the catalog identity it records
// (metadata.catalog) differs from the Client's catalog. The second result is
// false for every other recipe, including one resolved from the embedded
// catalog of another aicr release and loaded against the embedded catalog.
//
// A REST adapter passes the notice to deprecation.SetHTTPHeaders, so the
// client that posted the recipe learns what the server only logs.
func (r *RecipeResult) CatalogNotice() (deprecation.Notice, bool) {
	if r == nil || !r.catalogMismatch {
		return deprecation.Notice{}, false
	}
	return catalogMismatchNotice, true
}

// checkCatalogIdentity compares the catalog identity rec records with the
// catalog dp serves, logs the outcome, and reports whether the two mismatch.
// Through v1.x a mismatch is accepted with a warning and a deprecation
// notice. A recipe whose recorded and selected catalogs are both embedded is
// never a mismatch: the embedded catalog changes with every release, and a
// saved recipe keeps loading after an upgrade.
func checkCatalogIdentity(rec *recipe.RecipeResult, dp recipe.DataProvider, source string) (bool, error) {
	cmp, err := rec.CompareCatalogIdentity(dp)
	if err != nil {
		return false, err
	}
	switch cmp.Status {
	case recipe.CatalogIdentityUnverified, recipe.CatalogIdentityMatched:
	case recipe.CatalogIdentityUnrecorded:
		if cmp.Selected.Mode == recipe.CatalogModeEmbedded {
			slog.Info("recipe records no catalog identity; loading it against the embedded catalog",
				"recipe", source)
			break
		}
		slog.Warn("recipe records no catalog identity, so it cannot be checked against the selected catalog",
			"recipe", source, "selectedMode", cmp.Selected.Mode, "selectedDigest", cmp.Selected.Digest)
	case recipe.CatalogIdentityRevised:
		slog.Info("recipe was resolved from the embedded catalog of another aicr release",
			"recipe", source, "recordedDigest", cmp.Recorded.Digest, "selectedDigest", cmp.Selected.Digest)
	case recipe.CatalogIdentityMismatched:
		slog.Warn("recipe was resolved from a different catalog than the selected one; its values files and manifests are read from the selected catalog",
			"recipe", source,
			"recordedMode", cmp.Recorded.Mode, "recordedDigest", cmp.Recorded.Digest,
			"selectedMode", cmp.Selected.Mode, "selectedDigest", cmp.Selected.Digest)
		warnDeprecation(catalogMismatchNotice)
		return true, nil
	}
	return false, nil
}
