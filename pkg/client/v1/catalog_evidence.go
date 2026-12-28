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

package aicr

import (
	"bytes"
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"log/slog"
	"reflect"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
	evattest "aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/evidence/catalogevidence"
	"aicr.run/pkg/evidence/catalogindex"
	"aicr.run/pkg/netutil"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/trustpolicy"
)

// CatalogEvidenceVerification records the index entry that admitted a recipe
// from a third-party catalog and what the verifier found in its bundle: the
// signer rule and trust class that accepted the signature, the verified signer
// identity, the recomputed verdict, and the phases of the recomputed outcome.
//
// Deliberate transparent alias of pkg/evidence/catalogevidence.Verification,
// the record the gate itself returns, so the SDK and the gate cannot disagree
// about what admitted a recipe.
type CatalogEvidenceVerification = catalogevidence.Verification

// CatalogEvidenceEntry is one entry of an EvidenceIndex: the recipe's v4
// digest and the catalog name it is keyed by, the catalog digest it records,
// and the evidence bundle it points at, pinned by digest.
//
// Deliberate transparent alias of pkg/evidence/catalogindex.Entry, the entry
// as the index file stores it, so the entry AddCatalogEvidence returns is the
// one it wrote.
type CatalogEvidenceEntry = catalogindex.Entry

// CatalogEvidenceOptions configures Client.RequireCatalogEvidence.
type CatalogEvidenceOptions struct {
	// Index is the path of the EvidenceIndex file that lists evidence bundles
	// by recipe digest and catalog name. Required.
	Index string

	// Policy is the path of the EvidenceTrustPolicy file that admits the
	// catalog and names who may sign its evidence. Required. For an
	// OCISource it must hold the policy the Client was built with through
	// WithTrustPolicy: the same document and keys, at any path.
	Policy string

	// TrustRoot is the path of a private Sigstore trusted_root.json, added to
	// the public-good root. Empty uses the public-good root alone.
	TrustRoot string
}

// CatalogEvidenceAddOptions configures Client.AddCatalogEvidence.
type CatalogEvidenceAddOptions struct {
	// Index is the path of the EvidenceIndex file to add the entry to. A
	// missing file is created. Required.
	Index string

	// Bundle is the evidence bundle, registry/repository[:tag]@sha256:<hex>,
	// with an optional oci:// scheme. Required.
	Bundle string

	// Catalog is the name of the catalog the evidence is for. Required.
	Catalog string

	// Policy is the path of the EvidenceTrustPolicy file whose rule for
	// Catalog names who may sign its evidence. Required.
	Policy string

	// CatalogDigest is the content digest, sha256:<hex>, of the catalog
	// directory the evidence is for. It selects the dir rule whose
	// match.digest equals it, as RequireCatalogEvidence does for a catalog
	// directory, and that rule's match.name must be Catalog. Empty selects by
	// name, which is refused when the evidence blocks of the rules named
	// Catalog differ.
	CatalogDigest string

	// Name is the metadata.name of an index this call creates. Empty uses
	// Catalog. An existing index keeps its name; a Name that differs from it
	// is refused.
	Name string

	// TrustRoot is the path of a private Sigstore trusted_root.json, added to
	// the public-good root. Empty uses the public-good root alone.
	TrustRoot string
}

// RequireCatalogEvidence admits result, resolved from this Client's
// third-party catalog, only when the EvidenceIndex at opts.Index holds an
// entry for the recipe's v4 digest and the catalog's name whose evidence
// bundle verifies under the policy at opts.Policy. It returns the entry that
// passed and what its bundle showed.
//
// The policy must first admit the catalog the Client resolves from:
//
//   - FilesystemSource or ExternalFilesystemSource: the directory's
//     standalone content digest, the one a recipe resolved with
//     ExternalFilesystemSource records, must be the match.digest of a dir
//     rule, and the directory's metadata.name must be that rule's match.name.
//     The digest is of the files the Client captured when it was built, which
//     it resolves and bundles from: the directory is captured again, alone,
//     and must hold exactly those files, with the same bytes and execute bits.
//     A directory changed since is ErrCodeConflict, and one the Client did not
//     capture is ErrCodeInvalidRequest. Layered and standalone use of one
//     directory are admitted by the same rule. A directory the capture
//     refuses, such as one on a case-insensitive filesystem, is an error,
//     never an admission.
//   - OCISource: the catalog must have been admitted when the Client was
//     built, under WithTrustPolicy, and opts.Policy must hold that same
//     policy, compared by content (trustpolicy.Policy.ContentDigest), not by
//     path; another policy is ErrCodeInvalidRequest. The oci rule it selects
//     for the catalog's repository must be the rule that admitted it.
//
// The embedded catalog and a ComposedSource are ErrCodeInvalidRequest: the
// embedded catalog's evidence is required with RequirePublishedEvidence, and
// a composition records no catalog identity. A catalog the policy does not
// admit is ErrCodeUnauthorized. The index entries are then checked as
// catalogevidence.Require describes: no entry for the key, or a refused entry
// when none passes, is ErrCodeUnauthorized, and when every entry could not be
// checked the error carries the first entry's code, such as ErrCodeNotFound.
//
// A nil result is ErrCodeInternal and a result this Client did not produce is
// ErrCodeInvalidRequest, as for RequirePublishedEvidence. The call is bounded
// by defaults.CatalogEvidenceTimeout. ResolveRecipe does not call it.
func (c *Client) RequireCatalogEvidence(ctx context.Context, result *RecipeResult,
	opts CatalogEvidenceOptions) (*CatalogEvidenceVerification, error) {

	if result == nil || result.Resolved() == nil {
		return nil, errors.New(errors.ErrCodeInternal, "resolved recipe is missing")
	}
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if err := opts.check(); err != nil {
		return nil, err
	}
	if err := c.assertOpen(); err != nil {
		return nil, err
	}
	if err := c.checkCatalogEvidenceSource(); err != nil {
		return nil, err
	}
	if err := c.assertOwns(result); err != nil {
		return nil, err
	}
	if c.deps == nil || c.deps.requireCatalogEvidence == nil {
		return nil, errors.New(errors.ErrCodeInternal, "the catalog evidence check is unavailable")
	}

	ctx, cancel := context.WithTimeout(ctx, defaults.CatalogEvidenceTimeout)
	defer cancel()

	policy, err := trustpolicy.Load(ctx, opts.Policy)
	if err != nil {
		return nil, err
	}
	catalog, err := c.admittedCatalog(ctx, policy)
	if err != nil {
		return nil, err
	}
	index, err := catalogindex.Load(ctx, opts.Index)
	if err != nil {
		return nil, err
	}
	// The bytes the v4 digest is computed over, as for evidence and for
	// RecipeDigest.
	recipeYAML, err := serializer.MarshalYAMLDeterministic(result.Resolved())
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "serialize the resolved recipe")
	}
	v, err := c.deps.requireCatalogEvidence(ctx, recipeYAML, catalog,
		catalogevidence.Options{Index: index, Policy: policy, TrustRoot: opts.TrustRoot})
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "check the evidence for catalog "+catalog.Name)
	}
	if v == nil {
		return nil, errors.New(errors.ErrCodeInternal, "the catalog evidence check returned no verification")
	}
	v.Recipe = cmp.Or(evattest.RecipeNameFor(result.Resolved()), v.Entry.RecipeDigest)
	return v, nil
}

// AddCatalogEvidence verifies the evidence bundle opts.Bundle for catalog
// opts.Catalog under the evidence block of the policy's rule for that catalog,
// and adds an entry for it to the EvidenceIndex at opts.Index, creating the
// file when it is missing. It returns the entry and whether it added it: an
// index that already lists an entry identical in every field is not written,
// and that entry is returned with added false, so a call can be repeated.
//
// With opts.CatalogDigest, the rule is the dir rule whose match.digest equals
// it, as RequireCatalogEvidence selects it for a catalog directory; no such
// rule, or one whose match.name is not opts.Catalog, is ErrCodeUnauthorized.
// Without it, the candidates are the dir and oci rules whose match.name is
// opts.Catalog and that carry an evidence block: when those blocks differ the
// call is ErrCodeInvalidRequest, and otherwise the rule is the first candidate
// dir rule in policy order, or else the first candidate oci rule. The rule must
// carry an evidence block. The bundle is pulled by its digest and must pass every check
// RequireCatalogEvidence applies to an entry except the recipe match: there
// is no resolved recipe, and the entry's key, the v4 digest of the bundled
// recipe, comes from the bundle, which must therefore be recipe-evidence v4.
// The phases it must cover are the ones the bundled recipe declares.
//
// A refused bundle is ErrCodeUnauthorized, and a bundle that could not be
// checked carries the code of what stopped it. An entry with the recipe digest,
// catalog and bundle digest of a listed one that differs in another field is
// ErrCodeConflict. The nvidia catalog is ErrCodeInvalidRequest: its
// evidence is required with RequirePublishedEvidence. So is an opts.Name that
// differs from an existing index's metadata.name, since Name names only an
// index this call creates. The file is written
// once, atomically, after the entry is added; on any error it is left as it
// was. Concurrent calls on one file are not serialized: each replaces the
// whole file, so the last writer wins and an entry another call added in
// between is lost. The call is bounded by defaults.CatalogEvidenceTimeout.
func (c *Client) AddCatalogEvidence(ctx context.Context, opts CatalogEvidenceAddOptions) (
	entry *CatalogEvidenceEntry, added bool, err error) {

	if c == nil {
		return nil, false, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, false, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	bundle, err := opts.check()
	if err != nil {
		return nil, false, err
	}
	if err = c.assertOpen(); err != nil {
		return nil, false, err
	}
	if c.deps == nil || c.deps.verifyCatalogEvidence == nil {
		return nil, false, errors.New(errors.ErrCodeInternal, "the catalog evidence check is unavailable")
	}

	ctx, cancel := context.WithTimeout(ctx, defaults.CatalogEvidenceTimeout)
	defer cancel()

	policy, err := trustpolicy.Load(ctx, opts.Policy)
	if err != nil {
		return nil, false, err
	}
	rule, err := evidenceRuleFor(policy, opts.Catalog, opts.CatalogDigest)
	if err != nil {
		return nil, false, err
	}
	index, err := loadIndexForAdd(ctx, opts.Index, opts.Name, opts.Catalog)
	if err != nil {
		return nil, false, err
	}

	e := catalogindex.Entry{Catalog: opts.Catalog, Bundle: bundle}
	res, err := c.deps.verifyCatalogEvidence(ctx, e, "", catalogevidence.Catalog{Name: opts.Catalog, Rule: rule},
		catalogevidence.Options{Policy: policy, TrustRoot: opts.TrustRoot})
	if err != nil {
		return nil, false, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "verify evidence bundle "+opts.Bundle)
	}
	if res == nil || res.Predicate == nil {
		return nil, false, errors.New(errors.ErrCodeInternal, "the evidence check returned no predicate for bundle "+opts.Bundle)
	}
	if res.PredicateType != evattest.PredicateTypeV4 {
		return nil, false, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence bundle %s records predicate type %q: an evidence index is keyed by the v4 recipe digest, "+
				"so only %s evidence can be added. Produce the evidence again with a current aicr",
			opts.Bundle, res.PredicateType, evattest.PredicateTypeV4))
	}
	e.Recipe = res.RecipeName
	e.RecipeDigest = digest.NewDigestFromEncoded(digest.SHA256, res.Predicate.Recipe.Digest).String()
	e.CatalogDigest = res.CatalogDigest
	if slices.Contains(index.Spec.Entries, e) {
		return &e, false, nil
	}
	if err = index.Add(e); err != nil {
		return nil, false, err
	}
	if err = index.Write(ctx, opts.Index); err != nil {
		return nil, false, err
	}
	slog.Debug("evidence index entry added", "index", opts.Index, "catalog", e.Catalog,
		"recipeDigest", e.RecipeDigest, "bundle", e.Bundle.OCI+"@"+e.Bundle.Digest)
	return &e, true, nil
}

// check refuses options RequireCatalogEvidence cannot run with.
func (o CatalogEvidenceOptions) check() error {
	if err := requireOptions(
		optionValue{"Index", o.Index, "the path of an EvidenceIndex file"},
		optionValue{"Policy", o.Policy, "the path of an EvidenceTrustPolicy file"},
	); err != nil {
		return err
	}
	return refuseBlank(optionValue{"TrustRoot", o.TrustRoot, "a trusted_root.json path"})
}

// check refuses options AddCatalogEvidence cannot run with, before any I/O,
// and returns the bundle Bundle names.
func (o CatalogEvidenceAddOptions) check() (catalogindex.BundleRef, error) {
	if err := requireOptions(
		optionValue{"Index", o.Index, "the path of an EvidenceIndex file"},
		optionValue{"Bundle", o.Bundle, "an evidence bundle, registry/repository[:tag]@sha256:<hex>"},
		optionValue{"Catalog", o.Catalog, "the name of the catalog the evidence is for"},
		optionValue{"Policy", o.Policy, "the path of an EvidenceTrustPolicy file"},
	); err != nil {
		return catalogindex.BundleRef{}, err
	}
	if err := refuseBlank(
		optionValue{"Name", o.Name, "an evidence index name"},
		optionValue{"TrustRoot", o.TrustRoot, "a trusted_root.json path"},
	); err != nil {
		return catalogindex.BundleRef{}, err
	}
	if o.CatalogDigest != "" && !digestform.IsSHA256(o.CatalogDigest) {
		return catalogindex.BundleRef{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"CatalogDigest (--catalog-digest) %q must be \"sha256:\" and 64 lowercase hex characters", o.CatalogDigest))
	}
	if o.Catalog == trustpolicy.CatalogNVIDIA {
		return catalogindex.BundleRef{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog %s is the embedded catalog, whose evidence an evidence index does not list: "+
				"require it with --require-evidence (RequirePublishedEvidence)", o.Catalog))
	}
	return parseEvidenceBundle(o.Bundle)
}

// optionValue is one string option, by field name, and what it holds.
type optionValue struct {
	field, value, holds string
}

// requireOptions refuses the first option that is empty or only whitespace.
func requireOptions(opts ...optionValue) error {
	for _, o := range opts {
		if strings.TrimSpace(o.value) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s is required: %s", o.field, o.holds))
		}
	}
	return nil
}

// refuseBlank refuses the first option that is set but only whitespace.
func refuseBlank(opts ...optionValue) error {
	for _, o := range opts {
		if o.value != "" && strings.TrimSpace(o.value) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s must be %s, not blank", o.field, o.holds))
		}
	}
	return nil
}

// parseEvidenceBundle splits ref, registry/repository[:tag]@sha256:<hex> with
// an optional oci:// scheme, into an index entry's bundle: the canonical
// reference with any tag, and the digest that pins it.
func parseEvidenceBundle(ref string) (catalogindex.BundleRef, error) {
	named, err := reference.ParseNormalizedNamed(oci.TrimScheme(ref))
	if err != nil {
		return catalogindex.BundleRef{}, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"Bundle %q is not an OCI reference, want registry/repository[:tag]@sha256:<hex> with a lowercase repository",
			netutil.UnlessCredential(ref)), netutil.CauseUnlessCredential(ref, err))
	}
	pinned, ok := named.(reference.Digested)
	if !ok || pinned.Digest().Algorithm() != digest.SHA256 {
		return catalogindex.BundleRef{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"Bundle %q must pin a sha256 digest: registry/repository[:tag]@sha256:<64 lowercase hex>", ref))
	}
	name := reference.TrimNamed(named).String()
	if tagged, isTagged := named.(reference.Tagged); isTagged {
		name += ":" + tagged.Tag()
	}
	return catalogindex.BundleRef{OCI: name, Digest: pinned.Digest().String()}, nil
}

// evidenceRuleFor returns the rule of policy that names who may sign evidence
// for catalog, selected as AddCatalogEvidence describes. It is a pointer into
// policy.Spec.Catalogs.
func evidenceRuleFor(policy *trustpolicy.Policy, catalog, catalogDigest string) (*trustpolicy.CatalogRule, error) {
	policyName := cmp.Or(policy.Metadata.Name, "(unnamed)")
	var rule *trustpolicy.CatalogRule
	var err error
	if catalogDigest != "" {
		rule, err = evidenceRuleByDigest(policy, catalog, catalogDigest)
	} else {
		rule, err = evidenceRuleByName(policy, catalog)
	}
	if err != nil {
		return nil, err
	}
	if rule.Evidence == nil {
		at := slices.IndexFunc(policy.Spec.Catalogs, func(r trustpolicy.CatalogRule) bool { return r.Match == rule.Match })
		return nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"catalog rule %s of evidence trust policy %s has no evidence block, so it admits no evidence for catalog %s: "+
				"add spec.catalogs[%d].evidence naming who may sign it", rule, policyName, catalog, at))
	}
	return rule, nil
}

// evidenceRuleByDigest returns the dir rule that pins catalogDigest, looked up
// as the gate does for a catalog directory, and requires its match.name to be catalog.
func evidenceRuleByDigest(policy *trustpolicy.Policy, catalog, catalogDigest string) (*trustpolicy.CatalogRule, error) {
	policyName := cmp.Or(policy.Metadata.Name, "(unnamed)")
	rule, err := policy.CatalogRuleForDigest(catalogDigest)
	if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
		return nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"evidence trust policy %s has no dir catalog rule whose match.digest is %s: "+
				"pin that digest in a dir rule named %s, with an evidence block naming who may sign its evidence",
			policyName, catalogDigest, catalog))
	}
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInternal, "select the catalog rule for "+catalogDigest)
	}
	if rule.Match.Name != catalog {
		return nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"catalog rule %s of evidence trust policy %s pins that digest, and its match.name is %q, not %q",
			rule, policyName, rule.Match.Name, catalog))
	}
	return rule, nil
}

// evidenceRuleByName returns the first dir rule whose match.name is catalog and
// that carries an evidence block, or else the first such oci rule, when all such
// blocks are equal. When no rule of that name carries one it returns the first,
// dir before oci, for the caller to refuse.
func evidenceRuleByName(policy *trustpolicy.Policy, catalog string) (*trustpolicy.CatalogRule, error) {
	policyName := cmp.Or(policy.Metadata.Name, "(unnamed)")
	var named []*trustpolicy.CatalogRule
	for _, source := range []string{trustpolicy.CatalogSourceDir, trustpolicy.CatalogSourceOCI} {
		for i := range policy.Spec.Catalogs {
			if r := &policy.Spec.Catalogs[i]; r.Match.Source == source && r.Match.Name == catalog {
				named = append(named, r)
			}
		}
	}
	if len(named) == 0 {
		return nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"evidence trust policy %s has no dir or oci catalog rule whose match.name is %q: "+
				"add one, with an evidence block naming who may sign evidence for catalog %s", policyName, catalog, catalog))
	}
	// A rule with no evidence block admits no evidence, so it cannot make the
	// name ambiguous.
	candidates := slices.DeleteFunc(slices.Clone(named), func(r *trustpolicy.CatalogRule) bool { return r.Evidence == nil })
	if len(candidates) == 0 {
		return named[0], nil
	}
	differs := func(r *trustpolicy.CatalogRule) bool { return !reflect.DeepEqual(r.Evidence, candidates[0].Evidence) }
	if !slices.ContainsFunc(candidates, differs) {
		return candidates[0], nil
	}
	names := make([]string, 0, len(candidates))
	for _, r := range candidates {
		names = append(names, r.String())
	}
	// A content digest selects only among dir rules.
	remedy := "pass --catalog-digest (CatalogDigest in the SDK) to pick the rule the gate uses for a catalog directory (--data)"
	if candidates[0].Match.Source != trustpolicy.CatalogSourceDir {
		remedy = "give these oci rules the same evidence block, or pin the catalog's content digest in a dir rule " +
			"with an evidence block and pass --catalog-digest (CatalogDigest in the SDK)"
	}
	return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"evidence trust policy %s has catalog rules named %q with different evidence blocks: %s; %s",
		policyName, catalog, strings.Join(names, ", "), remedy))
}

// loadIndexForAdd loads the index at path, or returns a new one when there is
// no file, named name or else catalog. A name that is not an existing index's
// is refused.
func loadIndexForAdd(ctx context.Context, path, name, catalog string) (*catalogindex.Index, error) {
	index, err := catalogindex.Load(ctx, path)
	switch {
	case err == nil:
		if name != "" && name != index.Metadata.Name {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"evidence index %s is named %s, not %s: Name applies only to an index this call creates; omit it or pass %s",
				path, index.Metadata.Name, name, index.Metadata.Name))
		}
		return index, nil
	case stderrors.Is(err, fs.ErrNotExist):
		return catalogindex.New(cmp.Or(name, catalog)), nil
	default:
		return nil, err
	}
}

// checkCatalogEvidenceSource refuses a source whose catalog an evidence index
// cannot name.
func (c *Client) checkCatalogEvidenceSource() error {
	switch c.source.kind {
	case sourceKindFilesystem, sourceKindOCI:
		return nil
	case sourceKindEmbedded:
		return errors.New(errors.ErrCodeInvalidRequest,
			"an evidence index does not list evidence for the embedded catalog: "+
				"require it with --require-evidence (RequirePublishedEvidence)")
	case sourceKindComposed:
		return errors.New(errors.ErrCodeInvalidRequest,
			"a catalog composed with --with (ComposedSource) records no catalog identity, so no evidence index "+
				"entry can name it: resolve from one catalog (--data, FilesystemSource)")
	case sourceKindUnset:
		return errors.New(errors.ErrCodeInvalidRequest, "no recipe source configured")
	default:
		return errors.New(errors.ErrCodeInvalidRequest, "unknown recipe source kind")
	}
}

// admittedCatalog returns the catalog this Client resolves from as policy
// admits it.
func (c *Client) admittedCatalog(ctx context.Context, policy *trustpolicy.Policy) (catalogevidence.Catalog, error) {
	if c.source.kind == sourceKindOCI {
		return c.admittedOCICatalog(policy)
	}
	return c.admittedDirCatalog(ctx, policy)
}

// admittedDirCatalog returns the --data directory as policy admits the files
// this Client captured from it when it was built, which it resolves and
// bundles from. The directory is captured again, alone, for its standalone
// content digest, and must hold exactly those files.
func (c *Client) admittedDirCatalog(ctx context.Context, policy *trustpolicy.Policy) (catalogevidence.Catalog, error) {
	dir := c.catalogPath
	now, err := recipecat.CaptureDir(ctx, dir)
	if recipe.IsCatalogCaseInsensitive(err) {
		return catalogevidence.Catalog{}, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog directory %s cannot be admitted on a case-insensitive filesystem, where its content digest "+
				"cannot be computed: move it to a case-sensitive filesystem", dir), err)
	}
	if err != nil {
		return catalogevidence.Catalog{}, err
	}
	built, err := c.constructionCapture()
	if err != nil {
		return catalogevidence.Catalog{}, err
	}
	same, err := sameExternalFiles(ctx, built, now)
	if err != nil {
		return catalogevidence.Catalog{}, err
	}
	if !same {
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeConflict, fmt.Sprintf(
			"catalog directory %s changed since the client was built: the client resolves and bundles from the "+
				"files it captured then, which the files on disk now cannot stand for. Build the client again, "+
				"then resolve and check the recipe again", dir))
	}
	v, rule, err := admitCapturedDir(ctx, dir, now, policy)
	if err != nil {
		return catalogevidence.Catalog{}, err
	}
	return catalogevidence.Catalog{Name: v.CatalogName, Rule: rule}, nil
}

// constructionCapture returns the catalog a filesystem-source Client captured
// when it was built.
func (c *Client) constructionCapture() (*recipe.CatalogSnapshot, error) {
	c.mu.RLock()
	dp := c.dp
	c.mu.RUnlock()
	if dp == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized (or already closed)")
	}
	snapshot, ok := dp.(*recipe.CatalogSnapshot)
	if !ok {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog directory %s was not captured when the client was built, so no admission can stand for the "+
				"files the client resolves from: build the client with WithRequiredCatalogCapture to see why",
			c.source.path))
	}
	return snapshot, nil
}

// sameExternalFiles reports whether two captures hold the same external
// files, with the same bytes and execute bits.
func sameExternalFiles(ctx context.Context, a, b *recipe.CatalogSnapshot) (bool, error) {
	names := a.ExternalFiles()
	if !slices.Equal(names, b.ExternalFiles()) {
		return false, nil
	}
	for _, name := range names {
		x, err := a.ReadExternalFile(ctx, name)
		if err != nil {
			return false, err
		}
		y, err := b.ReadExternalFile(ctx, name)
		if err != nil {
			return false, err
		}
		if !bytes.Equal(x, y) || a.ExternalFileExecBits(name) != b.ExternalFileExecBits(name) {
			return false, nil
		}
	}
	return true, nil
}

// admittedOCICatalog returns the OCI catalog this Client was built from, when
// it was admitted then under the WithTrustPolicy policy, policy holds that
// same policy, and the rule policy selects for its repository is the one that
// admitted it.
func (c *Client) admittedOCICatalog(policy *trustpolicy.Policy) (catalogevidence.Catalog, error) {
	ref := c.source.registry + "@" + c.source.selector
	record := c.CatalogArtifactVerification()
	switch {
	case record == nil:
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeInternal,
			"OCI catalog "+ref+" kept no record of its signature check")
	case !record.Admitted:
		why := ""
		if len(record.Warnings) > 0 {
			why = ": " + strings.Join(record.Warnings, "; ")
		}
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"OCI catalog %s was not admitted when the client was built%s. Build the client with WithTrustPolicy "+
				"naming a policy whose oci catalog rule admits its signer", ref, why))
	case record.CatalogName == trustpolicy.CatalogNVIDIA:
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"OCI catalog %s is the %s catalog, whose evidence an evidence index does not list", ref, record.CatalogName))
	}
	policyName := cmp.Or(policy.Metadata.Name, "(unnamed)")
	// The catalog's signer was checked against the WithTrustPolicy policy, so
	// only that policy's content can stand for the admission.
	if policy.ContentDigest() != c.trustPolicyDigest {
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"evidence trust policy %s is not the policy OCI catalog %s was admitted under when the client was built: "+
				"its document or a key it names differs. Pass the same policy as WithTrustPolicy", policyName, ref))
	}
	repository, err := recipecat.CanonicalRepository(c.source.registry)
	if err != nil {
		return catalogevidence.Catalog{}, err
	}
	rule, err := policy.CatalogRuleForRepository(repository)
	if stderrors.Is(err, errors.New(errors.ErrCodeNotFound, "")) {
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"no catalog rule admits OCI catalog %s: evidence trust policy %s has no oci rule whose match.repository "+
				"is a prefix of %s. Add one, with the catalog block that admits it and an evidence block",
			ref, policyName, repository))
	}
	if err != nil {
		return catalogevidence.Catalog{}, err
	}
	if rule.Match.Name != record.CatalogName || rule.String() != record.Rule {
		return catalogevidence.Catalog{}, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"OCI catalog %s was admitted as %q by catalog rule %s when the client was built, and evidence trust "+
				"policy %s selects catalog rule %s for it: pass the policy the client was built with (WithTrustPolicy)",
			ref, record.CatalogName, record.Rule, policyName, rule))
	}
	return catalogevidence.Catalog{Name: record.CatalogName, Rule: rule}, nil
}
