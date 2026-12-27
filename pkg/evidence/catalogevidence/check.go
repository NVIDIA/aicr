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

package catalogevidence

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/evidence/catalogindex"
	"aicr.run/pkg/evidence/verifier"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

const ociScheme = "oci://"

// runVerdictSchema is the predicate schema version that added the run's
// verdict.
var runVerdictSchema = semver.MustParse("1.2.0")

// uncheckedCauses maps the verifier failure classes that leave a bundle
// unchecked to the code they carry. Every other class is a refusal.
var uncheckedCauses = map[string]errors.ErrorCode{
	verifier.CauseNotFound:          errors.ErrCodeNotFound,
	verifier.CauseRegistryForbidden: errors.ErrCodeUnavailable,
	verifier.CauseRegistry:          errors.ErrCodeUnavailable,
	verifier.CauseTransient:         errors.ErrCodeUnavailable,
	verifier.CauseCanceled:          errors.ErrCodeCanceled,
}

// Catalog is the catalog in use as the caller admitted it. Rule is the policy
// rule that admitted it, a pointer into Options.Policy.Spec.Catalogs such as
// CatalogRuleForDigest and CatalogRuleForRepository return, and Name is the
// rule's match.name.
type Catalog struct {
	Name string
	Rule *trustpolicy.CatalogRule
}

// Options configures Require and VerifyEntry.
type Options struct {
	// Index lists the evidence bundles. Require requires it; VerifyEntry does
	// not read it.
	Index *catalogindex.Index

	// Policy is the caller's evidence trust policy, from trustpolicy.Load or
	// trustpolicy.Read. Required.
	Policy *trustpolicy.Policy

	// TrustRoot is a path to a private Sigstore trusted_root.json, added to
	// the public-good root. Empty uses the public-good root alone.
	TrustRoot string

	verify func(context.Context, verifier.VerifyOptions) (*verifier.VerifyResult, error)
}

func (o Options) verifyFunc() func(context.Context, verifier.VerifyOptions) (*verifier.VerifyResult, error) {
	if o.verify != nil {
		return o.verify
	}
	return verifier.Verify
}

// Verification records the index entry that admitted a recipe and what the
// verifier found in its bundle.
type Verification struct {
	// Recipe is the name of the resolved recipe, whose v4 digest selected
	// the entry, or that digest when the recipe derives no name. It is not
	// Entry.Recipe, which nothing verifies. Client.RequireCatalogEvidence
	// sets it; Require, which sees only the recipe's bytes, does not.
	Recipe string `json:"recipe" yaml:"recipe"`

	// Entry is the admitting index entry.
	Entry catalogindex.Entry `json:"entry" yaml:"entry"`

	// Signer is the policy signer rule that accepted the signature, and Class
	// is the trust class it grants.
	Signer string `json:"signer" yaml:"signer"`
	Class  string `json:"class" yaml:"class"`

	// SignerIdentity is the verified signer: a keyless identity, or a key
	// fingerprint.
	SignerIdentity string `json:"signerIdentity" yaml:"signerIdentity"`

	// Verdict is the recomputed run verdict.
	Verdict string `json:"verdict" yaml:"verdict"`

	// Phases are the phases of the recomputed outcome, in its order.
	Phases []string `json:"phases" yaml:"phases"`
}

// Require admits the recipe recipeYAML from catalog c when an entry of
// o.Index for its v4 digest and c.Name passes. Entries are verified in index
// order, and the first that passes is returned.
//
// When none passes, the error is ErrCodeUnauthorized if any entry was refused,
// listing every entry and its reason. When every entry could not be checked,
// because its bundle could not be fetched or verification could not run, the
// error carries the first entry's code, such as ErrCodeNotFound or
// ErrCodeUnavailable. No entry for the key, or a rule without an evidence
// block, is ErrCodeUnauthorized. Invalid options are ErrCodeInvalidRequest.
func Require(ctx context.Context, recipeYAML []byte, c Catalog, o Options) (*Verification, error) {
	if o.Index == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "an evidence index is required")
	}
	if err := checkCatalog(c, o.Policy); err != nil {
		return nil, err
	}
	if len(recipeYAML) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "the resolved recipe is required")
	}
	if err := requireEvidenceBlock(c, o.Policy); err != nil {
		return nil, err
	}
	hex, err := attestation.SubjectDigestV4(recipeYAML)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "failed to digest the resolved recipe")
	}
	recipeDigest := digest.NewDigestFromEncoded(digest.SHA256, hex).String()

	entries := o.Index.Lookup(recipeDigest, c.Name)
	if len(entries) == 0 {
		return nil, errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"evidence index %s has no entry for recipe %s and catalog %s: add one with aicr evidence index add",
			o.Index.Metadata.Name, recipeDigest, c.Name))
	}

	failures := make([]listedFailure, 0, len(entries))
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "catalog evidence check stopped")
		}
		res, f := checkEntry(ctx, e, recipeDigest, c, o)
		if f == nil {
			slog.Debug("catalog evidence admitted", "catalog", c.Name, "recipeDigest", recipeDigest,
				"bundle", bundleName(e.Bundle))
			return newVerification(e, res), nil
		}
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "catalog evidence check stopped")
		}
		slog.Debug("catalog evidence entry did not pass", "catalog", c.Name, "recipeDigest", recipeDigest,
			"bundle", bundleName(e.Bundle), "code", f.code, "reason", f.detail())
		failures = append(failures, listedFailure{
			entry:        fmt.Sprintf("spec.entries[%d] %s", slices.Index(o.Index.Spec.Entries, e), bundleName(e.Bundle)),
			entryFailure: f,
		})
	}
	return nil, noEntryPassed(o.Index.Metadata.Name, recipeDigest, c, o.Policy, failures)
}

// VerifyEntry verifies the bundle e points at, pinned by its digest, under the
// evidence block of c.Rule, and applies the checks Require applies to each
// entry. wantRecipeDigest is the resolved recipe's v4 digest in the index's
// sha256:<hex> form; empty skips the recipe match, for an entry whose key comes
// from the bundle. e.Catalog must be c.Name.
//
// A refused bundle is ErrCodeUnauthorized. A bundle that could not be checked
// carries the code of what stopped it, such as ErrCodeNotFound.
func VerifyEntry(ctx context.Context, e catalogindex.Entry, wantRecipeDigest string, c Catalog, o Options) (*verifier.VerifyResult, error) {
	if err := checkCatalog(c, o.Policy); err != nil {
		return nil, err
	}
	if e.Catalog != c.Name {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"index entry for catalog %s cannot be verified for catalog %s", e.Catalog, c.Name))
	}
	if wantRecipeDigest != "" {
		if d, err := digest.Parse(wantRecipeDigest); err != nil || d.Algorithm() != digest.SHA256 {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"recipe digest %q must be sha256:<64 lowercase hex>", wantRecipeDigest))
		}
	}
	if err := requireEvidenceBlock(c, o.Policy); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "evidence verification stopped")
	}
	res, f := checkEntry(ctx, e, wantRecipeDigest, c, o)
	if f != nil {
		return nil, f.entryError(e, c, o.Policy)
	}
	return res, nil
}

// checkCatalog refuses options Require and VerifyEntry cannot run with.
func checkCatalog(c Catalog, p *trustpolicy.Policy) error {
	switch {
	case p == nil:
		return errors.New(errors.ErrCodeInvalidRequest, "an evidence trust policy is required")
	case c.Rule == nil:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the catalog rule that admitted catalog %s is required", c.Name))
	case c.Name != c.Rule.Match.Name:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog %s is not the catalog that rule %s admits", c.Name, c.Rule))
	}
	return nil
}

// requireEvidenceBlock refuses a rule that names no evidence signers, which
// admits no evidence.
func requireEvidenceBlock(c Catalog, p *trustpolicy.Policy) error {
	if c.Rule.Evidence != nil {
		return nil
	}
	return errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
		"catalog rule %s of evidence trust policy %s has no evidence block, so it admits no evidence for catalog %s: "+
			"add an evidence block naming the signers trusted for it", c.Rule, p.Metadata.Name, c.Name))
}

// entryFailure is why an entry did not pass. Code ErrCodeUnauthorized is a
// refusal; any other code means the entry could not be checked.
type entryFailure struct {
	code   errors.ErrorCode
	reason string
	cause  error
}

func refusal(format string, args ...any) *entryFailure {
	return &entryFailure{code: errors.ErrCodeUnauthorized, reason: fmt.Sprintf(format, args...)}
}

// unchecked returns an entry that could not be checked. reason is appended to
// "could not be checked", so it starts with its own separator or is empty.
func unchecked(code errors.ErrorCode, reason string, cause error) *entryFailure {
	return &entryFailure{code: code, reason: "could not be checked" + reason, cause: cause}
}

func (f *entryFailure) refused() bool { return f.code == errors.ErrCodeUnauthorized }

func (f *entryFailure) detail() string {
	if f.cause == nil {
		return f.reason
	}
	return f.reason + ": " + f.cause.Error()
}

// entryError is f as VerifyEntry reports it, naming the bundle and the policy
// rule it was verified under.
func (f *entryFailure) entryError(e catalogindex.Entry, c Catalog, p *trustpolicy.Policy) error {
	if f.refused() {
		return errors.New(f.code, fmt.Sprintf(
			"evidence bundle %s is refused for catalog %s under the evidence block of catalog rule %s in evidence trust policy %s: %s",
			bundleName(e.Bundle), c.Name, c.Rule, p.Metadata.Name, f.reason))
	}
	return errors.Wrap(f.code, fmt.Sprintf("evidence bundle %s for catalog %s %s", bundleName(e.Bundle), c.Name, f.reason), f.cause)
}

// listedFailure is an entry's failure with the entry's index position and
// bundle.
type listedFailure struct {
	*entryFailure
	entry string
}

// noEntryPassed assembles Require's error from the failure of every entry.
func noEntryPassed(index, recipeDigest string, c Catalog, p *trustpolicy.Policy, failures []listedFailure) error {
	lines := make([]string, len(failures))
	for i, f := range failures {
		lines[i] = f.entry + ": " + f.detail()
	}
	list := strings.Join(lines, "; ")
	if slices.ContainsFunc(failures, func(f listedFailure) bool { return f.refused() }) {
		return errors.New(errors.ErrCodeUnauthorized, fmt.Sprintf(
			"evidence index %s: no entry for recipe %s of catalog %s passes under evidence trust policy %s: %s. "+
				"Add an entry whose evidence passes (aicr evidence index add), or change the evidence block of catalog rule %s",
			index, recipeDigest, c.Name, p.Metadata.Name, list, c.Rule))
	}
	return errors.New(failures[0].code, fmt.Sprintf(
		"evidence index %s: no entry for recipe %s of catalog %s could be checked: %s. "+
			"Correct the entries' bundle.oci and bundle.digest or the trust root, or retry once the registry is reachable",
		index, recipeDigest, c.Name, list))
}

// checkEntry verifies e's bundle and applies the admission checks. It returns
// the verifier's result when the entry passes.
func checkEntry(ctx context.Context, e catalogindex.Entry, wantRecipeDigest string, c Catalog, o Options) (*verifier.VerifyResult, *entryFailure) {
	input, f := pinnedInput(e.Bundle)
	if f != nil {
		return nil, f
	}
	// Verify pulls the bundle before it applies the rule, so a registry the
	// rule does not admit is refused here and never contacted.
	if cause := verifier.EvidenceRegistryRefusal(strings.TrimPrefix(input, ociScheme),
		c.Rule.Evidence.Registries.Evidence, c.Rule.String()); cause != nil {
		return nil, verifierFailure(&verifier.VerifyResult{Exit: verifier.ExitInvalid, FailureCause: cause})
	}
	vctx, cancel := context.WithTimeout(ctx, defaults.VerifyOperationTimeout)
	defer cancel()
	res, err := o.verifyFunc()(vctx, verifier.VerifyOptions{
		Input:       input,
		TrustRoot:   o.TrustRoot,
		Policy:      o.Policy,
		CatalogRule: c.Rule,
	})
	if ctxErr := vctx.Err(); ctxErr != nil {
		stopped := errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "verification did not finish")
		return nil, unchecked(stopped.Code, "", stopped)
	}
	if err != nil {
		return nil, unchecked(reportedCode(err), "", err)
	}
	if res == nil {
		return nil, unchecked(errors.ErrCodeInternal, ": the verifier returned no result", nil)
	}
	if f := admit(res, e, wantRecipeDigest); f != nil {
		return nil, f
	}
	return res, nil
}

// pinnedInput returns the verifier input for b: b.OCI with any tag replaced by
// b.Digest, so the pull is by content and never follows a moved tag.
func pinnedInput(b catalogindex.BundleRef) (string, *entryFailure) {
	pin, err := digest.Parse(b.Digest)
	if err != nil || pin.Algorithm() != digest.SHA256 {
		return "", unchecked(errors.ErrCodeInvalidRequest,
			fmt.Sprintf(": bundle.digest %q must be sha256:<64 lowercase hex>", b.Digest), nil)
	}
	named, err := catalogindex.ParseBundleOCI(b.OCI)
	if err != nil {
		reason := err.Error()
		if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
			reason = se.Message
		}
		return "", unchecked(errors.ErrCodeInvalidRequest, ": bundle.oci "+reason, nil)
	}
	ref, err := reference.WithDigest(reference.TrimNamed(named), pin)
	if err != nil {
		return "", unchecked(errors.ErrCodeInvalidRequest,
			fmt.Sprintf(": bundle.oci %q cannot be pinned to %s", b.OCI, pin), err)
	}
	return ociScheme + ref.String(), nil
}

// admit applies the admission rule to the verifier's result r for entry e.
func admit(r *verifier.VerifyResult, e catalogindex.Entry, wantRecipeDigest string) *entryFailure {
	if f := verifierFailure(r); f != nil {
		return f
	}
	if r.BundleDigest != e.Bundle.Digest {
		return refusal("pulled bundle digest %s does not match bundle.digest %s",
			cmp.Or(r.BundleDigest, "(none)"), e.Bundle.Digest)
	}
	if r.Predicate == nil {
		return refusal("the verifier returned no predicate")
	}
	bundleRecipe := digest.NewDigestFromEncoded(digest.SHA256, r.Predicate.Recipe.Digest)
	if bundleRecipe.Validate() != nil {
		return refusal("bundle recipe digest %q is not a sha256 digest", r.Predicate.Recipe.Digest)
	}
	if wantRecipeDigest != "" && bundleRecipe.String() != wantRecipeDigest {
		return refusal("bundle recipe digest %s does not match the resolved recipe's digest %s",
			bundleRecipe, wantRecipeDigest)
	}
	if f := checkSchema(r.Predicate.SchemaVersion); f != nil {
		return f
	}
	switch {
	case r.Exit == verifier.ExitValidPhaseFailures:
		return refusal("the bundle records phase failures (verifier exit 1)")
	case r.Pending || r.Signer == nil:
		return refusal("the bundle is unsigned")
	}
	o := r.Outcome
	if o == nil {
		return refusal("the verifier could not recompute the outcome")
	}
	if o.Verdict != string(outcome.StateDemonstrated) {
		return refusal("verdict %s, want demonstrated", cmp.Or(o.Verdict, "(none)"))
	}
	if withheld := withheldChecks(o); len(withheld) > 0 {
		return refusal("checks are withheld: %s", strings.Join(withheld, ", "))
	}
	return checkPhases(o, r.ValidationPhases)
}

// verifierFailure classifies a result that did not verify: a failure class
// that left the bundle unchecked, or a refusal.
func verifierFailure(r *verifier.VerifyResult) *entryFailure {
	if r.Exit == verifier.ExitValidPassed || r.Exit == verifier.ExitValidPhaseFailures {
		return nil
	}
	cause := r.FailureCause
	if cause == nil {
		if r.Exit == verifier.ExitIncomplete {
			return unchecked(errors.ErrCodeUnavailable, fmt.Sprintf(" (verifier exit %d)", r.Exit), nil)
		}
		return refusal("does not verify (verifier exit %d)", r.Exit)
	}
	detail := cause.Detail
	if cause.Hint != "" {
		detail += "; " + cause.Hint
	}
	if code, ok := uncheckedCauses[cause.Class]; ok {
		return unchecked(code, " ("+cause.Class+"): "+detail, nil)
	}
	return refusal("does not verify (%s): %s", cause.Class, detail)
}

func checkSchema(version string) *entryFailure {
	v, err := semver.StrictNewVersion(version)
	if err != nil {
		return refusal("predicate schema %q is not a semantic version", version)
	}
	if v.LessThan(runVerdictSchema) {
		return refusal("predicate schema %s predates run verdicts: produce the evidence with aicr v1.6 or later", version)
	}
	return nil
}

// withheldChecks names every withheld check in o as phase/check.
func withheldChecks(o *ctrf.Outcome) []string {
	var withheld []string
	for _, p := range o.Phases {
		for _, c := range p.Checks {
			if outcome.Result(c.Result) == outcome.Withheld {
				withheld = append(withheld, p.Phase+"/"+c.Name)
			}
		}
	}
	return withheld
}

// checkPhases requires every declared phase in o, demonstrated or observed.
func checkPhases(o *ctrf.Outcome, declared []string) *entryFailure {
	if len(declared) == 0 {
		return refusal("the bundled recipe declares no validation phases")
	}
	for _, name := range declared {
		i := slices.IndexFunc(o.Phases, func(p ctrf.PhaseOutcome) bool { return p.Phase == name })
		if i < 0 {
			return refusal("declared phase %s is missing from the evidence", name)
		}
		if state := outcome.State(o.Phases[i].State); state != outcome.StateDemonstrated && state != outcome.StateObserved {
			return refusal("declared phase %s is %s, want demonstrated or observed", name, cmp.Or(string(state), "(no state)"))
		}
	}
	return nil
}

func newVerification(e catalogindex.Entry, r *verifier.VerifyResult) *Verification {
	v := &Verification{Entry: e, SignerIdentity: r.Signer.Identity, Verdict: r.Outcome.Verdict}
	if r.Trust != nil {
		v.Signer, v.Class = r.Trust.Signer, r.Trust.Class
	}
	for _, p := range r.Outcome.Phases {
		v.Phases = append(v.Phases, p.Phase)
	}
	return v
}

func bundleName(b catalogindex.BundleRef) string { return b.OCI + "@" + b.Digest }

// reportedCode is the code of err's outermost structured error, or
// ErrCodeInternal when it has none.
func reportedCode(err error) errors.ErrorCode {
	if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
		return se.Code
	}
	return errors.ErrCodeInternal
}
