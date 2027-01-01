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
	"context"
	"log/slog"
	"strings"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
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
// The notice is a pkg/deprecation.Notice, whose fields and methods are part
// of this package's contract. Read them from the returned value; the API
// server reports the same notice in its response headers.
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
// never a mismatch: the embedded catalog changes between releases, and a
// saved recipe keeps loading after an upgrade.
//
// The logs name no recipe: LoadRecipe accepts a URL, which can carry
// credentials.
func (c *Client) checkCatalogIdentity(ctx context.Context, rec *recipe.RecipeResult, dp recipe.DataProvider) (bool, error) {
	// The first comparison on an embedded catalog hashes it under its own
	// bounded context, so it runs aside and the caller's context can end the
	// wait. It reads a copy of the record: the caller owns rec again once
	// this returns.
	probe := &recipe.RecipeResult{}
	probe.Metadata.Catalog = rec.Metadata.Catalog.Clone()
	type outcome struct {
		cmp recipe.CatalogIdentityComparison
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		cmp, err := probe.CompareCatalogIdentity(dp)
		done <- outcome{cmp, err}
	}()
	var result outcome
	select {
	case <-ctx.Done():
	case result = <-done:
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "recipe catalog identity check interrupted")
	}
	if result.err != nil {
		// Through v1.x the comparison refuses nothing, so a catalog that
		// cannot be identified must not fail a recipe that loads.
		slog.Warn("could not identify the selected catalog, so the recipe's recorded catalog was not checked",
			"error", result.err)
		return false, nil
	}
	cmp := result.cmp
	switch cmp.Status {
	case recipe.CatalogIdentityUnverified, recipe.CatalogIdentityMatched:
	case recipe.CatalogIdentityUnrecorded:
		if c.unrecordedIdentityWarned.CompareAndSwap(false, true) {
			slog.Warn("recipe records no catalog identity, so it cannot be checked against the selected catalog",
				"selectedMode", cmp.Selected.Mode, "selectedDigest", cmp.Selected.Digest)
		}
	case recipe.CatalogIdentityRevised:
		slog.Info("recipe was resolved from an embedded catalog with different contents, as after an aicr upgrade",
			"recordedDigest", cmp.Recorded.Digest, "selectedDigest", cmp.Selected.Digest)
	case recipe.CatalogIdentityMismatched:
		slog.Warn("recipe was resolved from a different catalog than the selected one; its values files and manifests are read from the selected catalog",
			"recordedMode", cmp.Recorded.Mode, "recordedDigest", cmp.Recorded.Digest,
			"selectedMode", cmp.Selected.Mode, "selectedDigest", cmp.Selected.Digest)
		warnDeprecation(catalogMismatchNotice)
		return true, nil
	}
	return false, nil
}

// CatalogIdentity identifies a catalog by mode and content digest, as a
// resolved recipe records it in metadata.catalog.
type CatalogIdentity = recipe.CatalogIdentity

// CatalogIdentity returns the identity of the catalog this Client serves, the
// one every recipe it resolves records in metadata.catalog. It is nil when the
// catalog cannot be identified, as for a --data directory that was not
// captured.
func (c *Client) CatalogIdentity() (*CatalogIdentity, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()
	return recipe.IdentifyCatalog(dp)
}

// VerifyCatalogReferences checks that the Client's catalog serves every
// values file and manifest its recipes read when bundled or queried: the
// recipe each overlay resolves to for its own criteria, and the base recipe.
// A missing file that bundling one of them reads, a missing values file of a
// component one of them keeps disabled (a query hydrates it), or a missing
// health check fails the check. That is stricter than `aicr recipe validate`,
// which reports a disabled component's missing values file as info, so a
// catalog the command passes can fail this check. Other missing references
// are logged as warnings, and so is a catalog that MakeBundle refuses to copy,
// such as one with a credential in a URL.
//
// It returns ErrCodeInvalidRequest naming every failing reference, the
// catalog load error when the catalog does not load, or ErrCodeTimeout or
// ErrCodeCanceled when ctx ends first.
func (c *Client) VerifyCatalogReferences(ctx context.Context) error {
	if c == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	c.mu.RLock()
	if c.builder == nil {
		c.mu.RUnlock()
		return errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	dp := c.dp
	c.inflight.Add(1)
	c.mu.RUnlock()
	defer c.inflight.Done()

	ctx, cancel := context.WithTimeout(ctx, defaults.RecipeOperationTimeout)
	defer cancel()

	fatal, advisory, err := recipe.UnreadCatalogReferences(ctx, dp)
	// Advisory references are reported even when the check fails, so a
	// refusal does not hide them.
	for _, ref := range advisory {
		slog.Warn("catalog references a file it does not serve; no recipe resolved for an overlay's criteria reads it",
			"reference", catalogReferenceLocation(ref), "error", ref.Problem())
	}
	if err != nil {
		return err
	}
	if refusal := bundler.RefuseCatalogCredentials(ctx, dp); refusal != nil {
		if ctx.Err() != nil {
			return refusal
		}
		slog.Warn("no bundle can be made from this catalog", "error", refusal)
	}
	if len(fatal) == 0 {
		return nil
	}
	problems := make([]string, 0, len(fatal))
	for _, ref := range fatal {
		problems = append(problems, catalogReferenceLocation(ref)+": "+ref.Problem().Error())
	}
	return errors.New(errors.ErrCodeInvalidRequest,
		"catalog is missing files its recipes read: "+strings.Join(problems, "; "))
}

// catalogReferenceLocation names the document and field that hold ref.
func catalogReferenceLocation(ref recipe.CatalogReference) string {
	owner := ref.OwnerKind
	if ref.Owner != "" {
		owner += " " + ref.Owner
	}
	return owner + " " + ref.Field
}
