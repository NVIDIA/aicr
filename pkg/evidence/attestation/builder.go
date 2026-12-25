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

package attestation

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"aicr.run/pkg/allocpolicy"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/ctrf"
	validatorv1 "aicr.run/pkg/validator/v1"
)

// BuildOptions controls bundle construction. The zero value is not usable.
type BuildOptions struct {
	OutputDir string

	Recipe *recipe.RecipeResult

	// RecipeYAML must be the canonical post-resolution bytes; the builder
	// canonicalizes once and reuses the result for both the bundle's
	// recipe.yaml and the in-toto subject digest.
	RecipeYAML []byte

	// Snapshot is the full (raw) snapshot. The predicate's Fingerprint and
	// CriteriaMatch are deliberately derived from this — the unredacted
	// cluster state — so the conformance signal is identical whether or not
	// the shipped snapshot bytes were minimized.
	Snapshot *snapshotter.Snapshot

	// SnapshotYAML is the byte payload written to the bundle's snapshot.yaml
	// and bound (transitively, via the manifest) to the signature. In a
	// minimal bundle this is a redacted projection of Snapshot and therefore
	// intentionally differs from MarshalYAMLDeterministic(Snapshot).
	SnapshotYAML []byte

	BOM BOMInputs

	PhaseResults []*validator.PhaseResult

	// Phases are the phases the run requested, in order, for the outcome Build
	// classifies once, stamps into every bundled report and records in the
	// predicate. Empty means the phases that have a report, in
	// validator.PhaseOrder, so a bundle of a partial run does not sign the
	// rest as not-run. A repeated phase counts once, at its first occurrence.
	// Build rejects a list that names a phase outside AllPhases, names a phase
	// with no report, or leaves out a phase that has a report.
	Phases []validator.Phase

	// Run is recorded in the predicate's run block and checklistVersion.
	Run RunSettings

	AICRVersion             string
	AICRCommit              string
	ValidatorCatalogVersion string
	ValidatorImages         []ValidatorImage

	// Redaction records the minimal-bundle redaction policy in the
	// predicate. nil for full bundles.
	Redaction *RedactionInfo

	// AttestedAt overrides the wall-clock for tests.
	AttestedAt time.Time
}

// BOMInputs carries the CycloneDX BOM the validate run produced.
type BOMInputs struct {
	Body []byte

	// CycloneDXVersion is the spec version (e.g., "1.5").
	CycloneDXVersion string
}

// Bundle is what the builder returns: a description of the on-disk
// artifacts and the in-memory predicate ready to be signed.
type Bundle struct {
	SummaryDir string

	RecipeName string

	// Profile is the canonical name=value selection carried by the
	// attested recipe's metadata.selectedProfile, or "" for an
	// unprofiled recipe. Recorded in the evidence pointer so the repo
	// gate can recompute the digest with the same selection.
	Profile string

	// Advertiser is the attested recipe's
	// metadata.selectedProfile.advertiser ("" when the recipe is
	// unprofiled or declares none). ValidateBundleProfileCoherence
	// compares it against the predicate's profile block so an on-disk
	// bundle whose advertiser diverged from its recipe fails closed
	// BEFORE the sign/push side effects — the verifier rejects the
	// mismatch anyway (pkg/evidence/verifier/identity.go).
	Advertiser string

	// PolicyDescriptorIdentity is the recipe-scoped #1327 policy-descriptor
	// identity recomputed from the attested recipe's closure-contributing
	// descriptor entries ("" when the recipe is unprofiled).
	// ValidateBundleProfileCoherence compares it against the predicate's
	// recorded identity so a bundle whose evidence predates a descriptor
	// expansion fails closed BEFORE the sign/push side effects — the
	// verifier rejects the mismatch as historical-only anyway
	// (pkg/evidence/verifier/identity.go, ADR-015 descriptor-currentness).
	PolicyDescriptorIdentity string

	// SubjectDigest is SubjectDigestV4(recipe.yaml) as hex.
	SubjectDigest string

	// PredicateType is the predicateType the statement carrying Predicate
	// was (or, for a newly built bundle, will be) signed under. Build sets
	// it to PredicateTypeV4 unconditionally. loadOnDiskBundle instead
	// copies it from the on-disk statement's own predicateType field, so a
	// reconstructed legacy V1/V2 bundle keeps signing and pointer/OCI
	// labeling under the algorithm its recipe.digest was actually computed
	// with, rather than being relabeled V4 and rejected by the verifier's
	// SubjectDigestForType dispatch.
	PredicateType string

	Predicate *Predicate

	// StatementJSON is the protobuf-canonical JSON of the unsigned
	// in-toto Statement. The signer wraps it in DSSE.
	StatementJSON []byte
}

// Build produces an unsigned bundle on disk and an in-memory predicate.
// Signing is a separate step (see signer.go) so test code can exercise
// builder behavior without sigstore credentials.
//
// The summary-bundle directory contains every file referenced by the
// manifest *except* attestation.intoto.jsonl, which is the signature
// itself. The manifest digest recorded in the predicate is therefore
// stable: signing does not alter the predicate.
//
// Build classifies the run once (ADR-034) and stamps the outcome into every
// bundled report before writing it, so the reports' digests cover it. The
// predicate's schema 1.2.0 fields are SummarizeOutcome of that outcome, and
// each phase's counts are StatusCounts of its report.
//
// The bundle carries only this run's reports: a ctrf directory left in
// OutputDir by an earlier run is removed first. A report larger than
// defaults.MaxAttestationFileBytes, which verifiers cannot read, is rejected
// with ErrCodeInvalidRequest before anything is written.
func Build(ctx context.Context, opts BuildOptions) (*Bundle, error) {
	if err := validateOpts(opts); err != nil {
		return nil, err
	}
	phases := validator.UniquePhases(opts.Phases)
	if err := checkRequestedPhases(phases, opts.PhaseResults); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeUnavailable, "build canceled", err)
	}

	recipeName := RecipeNameFor(opts.Recipe)
	if recipeName == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe has no resolvable name")
	}

	phaseResults, runOutcome := stampOutcome(opts.Recipe, phases, opts.PhaseResults)
	phaseReports, err := encodePhaseReports(ctx, phaseResults)
	if err != nil {
		return nil, err
	}

	summaryDir := filepath.Join(opts.OutputDir, SummaryBundleDirName)
	if err := os.MkdirAll(summaryDir, 0o755); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create summary bundle dir", err)
	}

	canon, err := CanonicalizeRecipeYAML(opts.RecipeYAML)
	if err != nil {
		return nil, err
	}
	if writeErr := os.WriteFile(filepath.Join(summaryDir, RecipeFilename), canon, 0o600); writeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write recipe.yaml", writeErr)
	}
	// The bundled recipe.yaml keeps its full content (including
	// metadata.version) for human/audit purposes. The subject digest that
	// goes into the predicate uses the V4 content-only canonicalization,
	// so it does not depend on which aicr binary or catalog produced it.
	subjectDigest, err := SubjectDigestV4(opts.RecipeYAML)
	if err != nil {
		return nil, err
	}

	if writeErr := os.WriteFile(filepath.Join(summaryDir, SnapshotFilename), opts.SnapshotYAML, 0o600); writeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write snapshot.yaml", writeErr)
	}

	if writeErr := os.WriteFile(filepath.Join(summaryDir, BOMFilename), opts.BOM.Body, 0o600); writeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write bom.cdx.json", writeErr)
	}
	bomDigest := HashBytesSHA256(opts.BOM.Body)
	bomImageCount, err := countBOMComponents(opts.BOM.Body)
	if err != nil {
		return nil, err
	}

	phaseSummaries, err := writePhaseReports(ctx, filepath.Join(summaryDir, ctrfDirName), phaseReports)
	if err != nil {
		return nil, err
	}

	manifest, err := BuildManifestContext(ctx, summaryDir, ManifestFilename, StatementFilename, AttestationFilename)
	if err != nil {
		return nil, normalizeManifestBuildError(ctx, err)
	}
	manifestDigest, err := WriteManifest(summaryDir, manifest)
	if err != nil {
		return nil, err
	}

	attestedAt := opts.AttestedAt
	if attestedAt.IsZero() {
		attestedAt = time.Now().UTC()
	}
	var snapMeasurements []*measurement.Measurement
	if opts.Snapshot != nil {
		snapMeasurements = opts.Snapshot.Measurements
	}
	fp := fingerprint.FromMeasurements(snapMeasurements)
	cm := fp.MatchWith(criteriaOf(opts.Recipe), recipe.NewCriteriaRegistry())
	results := SummarizeOutcome(runOutcome)
	pred := BuildPredicate(PredicateInputs{
		Profile:                 profilePredicateOf(opts.Recipe),
		AttestedAt:              attestedAt,
		AICRVersion:             opts.AICRVersion,
		AICRCommit:              opts.AICRCommit,
		ValidatorCatalogVersion: opts.ValidatorCatalogVersion,
		ValidatorImages:         opts.ValidatorImages,
		Recipe:                  RecipeRef{Name: recipeName, Digest: subjectDigest},
		Fingerprint:             *fp,
		CriteriaMatch:           cm,
		Phases:                  phaseSummaries,
		BOM: BOMRef{
			Format:     BOMFormat,
			Version:    opts.BOM.CycloneDXVersion,
			Digest:     bomDigest,
			ImageCount: bomImageCount,
		},
		Manifest: ManifestRef{
			Digest:    manifestDigest,
			FileCount: len(manifest.Files),
		},
		Redaction: opts.Redaction,
		Results:   &results,
		Run:       opts.Run,
	})

	stmt, err := BuildStatement(recipeName, subjectDigest, pred)
	if err != nil {
		return nil, err
	}

	// Persist the unsigned Statement so the bundle is self-contained: a
	// caller can sign it later with cosign or any DSSE signer.
	if writeErr := os.WriteFile(filepath.Join(summaryDir, StatementFilename), stmt, 0o600); writeErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write unsigned statement", writeErr)
	}

	slog.Debug("built recipe evidence bundle",
		"recipe", recipeName,
		"summaryDir", summaryDir,
		"subjectDigest", subjectDigest,
		"manifestDigest", manifestDigest,
		"fileCount", len(manifest.Files))

	return &Bundle{
		SummaryDir:               summaryDir,
		RecipeName:               recipeName,
		Profile:                  ProfileSelectionString(opts.Recipe),
		Advertiser:               ProfileAdvertiserString(opts.Recipe),
		PolicyDescriptorIdentity: profileDescriptorIdentityOf(opts.Recipe),
		SubjectDigest:            subjectDigest,
		PredicateType:            StatementPredicateType(pred),
		Predicate:                pred,
		StatementJSON:            stmt,
	}, nil
}

// checkRequestedPhases rejects a non-empty requested phase list naming a phase
// outside AllPhases, or leaving out a phase whose report the bundle carries:
// the signed outcome would cover other phases than the bundle does. It also
// rejects a requested phase with no report, so every phase the predicate's run
// names has an entry binding its report.
func checkRequestedPhases(phases []validator.Phase, results []*validator.PhaseResult) error {
	if len(phases) == 0 {
		return nil
	}
	for _, p := range phases {
		if !slices.Contains(AllPhases, Phase(p)) {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("requested phase %q is not a recipe evidence phase", p))
		}
	}
	reported := map[validator.Phase]bool{}
	for _, pr := range results {
		if pr != nil && pr.Report != nil {
			reported[pr.Phase] = true
		}
	}
	for _, p := range phases {
		if !reported[p] {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("requested phase %q has no report: a run that did not finish is not evidence", p))
		}
	}
	for _, pr := range results {
		if pr != nil && pr.Report != nil && !slices.Contains(phases, pr.Phase) {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("phase %q has a report but is not a requested phase", pr.Phase))
		}
	}
	return nil
}

// phaseReport is one phase's encoded report and its StatusCounts.
type phaseReport struct {
	body   []byte
	counts PhaseSummary
}

// encodePhaseReports encodes each report in results as it is bundled. A later
// report for a phase replaces an earlier one. It rejects an encoded report over
// the size verifiers read.
func encodePhaseReports(ctx context.Context, results []*validator.PhaseResult) (map[Phase]phaseReport, error) {
	reports := map[Phase]phaseReport{}
	for _, pr := range results {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(errors.ErrCodeUnavailable, "build canceled", err)
		}
		if pr == nil || pr.Report == nil {
			continue
		}
		body, err := json.MarshalIndent(pr.Report, "", "  ")
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to marshal CTRF report", err)
		}
		body = append(body, '\n')
		if size := int64(len(body)); size > defaults.MaxAttestationFileBytes {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"CTRF report for phase %q is %d bytes, over the %d byte limit verifiers read",
				pr.Phase, size, defaults.MaxAttestationFileBytes))
		}
		reports[Phase(pr.Phase)] = phaseReport{body: body, counts: StatusCounts(pr.Report)}
	}
	return reports, nil
}

// writePhaseReports replaces dir with one <phase>.json per report, so a report
// an earlier run left there is not bundled, and returns each phase's counts
// with the digest of the bytes written.
func writePhaseReports(ctx context.Context, dir string, reports map[Phase]phaseReport) (map[Phase]PhaseSummary, error) {
	if err := os.RemoveAll(dir); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to clear ctrf dir", err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create ctrf dir", err)
	}
	summaries := map[Phase]PhaseSummary{}
	for p, report := range reports {
		if err := ctx.Err(); err != nil {
			return nil, errors.Wrap(errors.ErrCodeUnavailable, "build canceled", err)
		}
		if err := os.WriteFile(filepath.Join(dir, string(p)+".json"), report.body, 0o600); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write CTRF report", err)
		}
		counts := report.counts
		counts.CTRFDigest = HashBytesSHA256(report.body)
		summaries[p] = counts
	}
	return summaries, nil
}

// stampOutcome classifies the run (ADR-034) and returns results with that
// outcome set at results.environment.extra.outcome of every report, and the
// outcome. An empty phases means the phases that have a report, in
// validator.PhaseOrder. The caller's results and reports are not modified.
func stampOutcome(rec *recipe.RecipeResult, phases []validator.Phase, results []*validator.PhaseResult) ([]*validator.PhaseResult, *ctrf.Outcome) {
	reports := map[validatorv1.Phase]*ctrf.Report{}
	for _, pr := range results {
		if pr != nil && pr.Report != nil {
			reports[pr.Phase] = pr.Report
		}
	}
	if len(phases) == 0 {
		phases = nil // never append into the caller's backing array
		for _, p := range validator.PhaseOrder {
			if _, ok := reports[p]; ok {
				phases = append(phases, p)
			}
		}
	}
	runOutcome := validatorv1.ClassifyRun(validatorv1.ToValidationInput(rec), phases, reports)

	stamped := make([]*validator.PhaseResult, len(results))
	for i, pr := range results {
		if pr == nil || pr.Report == nil {
			stamped[i] = pr
			continue
		}
		clone := *pr
		clone.Report = ctrf.WithOutcome(pr.Report, runOutcome)
		stamped[i] = &clone
	}
	return stamped, runOutcome
}

func normalizeManifestBuildError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.Wrap(errors.ErrCodeUnavailable, "build canceled", ctxErr)
	}
	return err
}

func validateOpts(opts BuildOptions) error {
	if opts.OutputDir == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "OutputDir is required")
	}
	if opts.Recipe == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "Recipe is required")
	}
	if len(opts.RecipeYAML) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "RecipeYAML is required")
	}
	if len(opts.SnapshotYAML) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "SnapshotYAML is required")
	}
	if len(opts.BOM.Body) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "BOM.Body is required")
	}
	return nil
}

// defaultRecipeName is the fallback name used when a RecipeResult has
// no concrete (non-wildcard) criteria values to derive a name from.
const defaultRecipeName = "recipe"

// criteriaWildcard mirrors the wildcard literal pkg/recipe uses for
// criteria fields.
const criteriaWildcard = "any"

// RecipeNameFor derives the bundle's recipe identifier from the resolved
// criteria: hyphen-joined non-wildcard accelerator/service/os/intent/
// platform values, or "recipe" when every slot is empty or wildcard.
//
// A profile-bearing recipe (metadata.selectedProfile set) additionally
// carries the ProfileSegment suffix (e.g. "h100-aks-ubuntu-training-
// gpustack-operator-managed") so evidence for two values of one profile family
// lands under distinct names instead of overwriting each other. The
// suffix applies to every profiled recipe, including the declaration's
// default value — deterministic, with no knowledge of the default needed.
// An unresolvable segment (invalid selection identifiers) yields "" so
// callers fail closed rather than collapse two values onto one name.
func RecipeNameFor(r *recipe.RecipeResult) string {
	if r == nil || r.Criteria == nil {
		return ""
	}
	c := r.Criteria
	parts := make([]string, 0, 5)
	for _, v := range []string{
		string(c.Accelerator),
		string(c.Service),
		string(c.OS),
		string(c.Intent),
		string(c.Platform),
	} {
		if v != "" && v != criteriaWildcard {
			parts = append(parts, v)
		}
	}
	name := defaultRecipeName
	if len(parts) > 0 {
		name = strings.Join(parts, "-")
	}
	if r.Metadata.SelectedProfile != nil {
		segment, err := ProfileSegment(r.Metadata.SelectedProfile)
		if err != nil {
			return ""
		}
		name += "-" + segment
	}
	return name
}

// ParsePointerProfile converts a pointer's recorded wire-form selection
// ("name=value") into the lowercase path segment RecipeNameFor appends,
// validating the form on the way.
func ParsePointerProfile(selection string) (string, error) {
	sel, err := recipe.ParseProfileSelection(selection)
	if err != nil {
		return "", err
	}
	if sel == nil {
		return "", errors.New(errors.ErrCodeInvalidRequest, "profile selection is empty")
	}
	return ProfileSegment(&recipe.SelectedProfile{Name: sel.Name, Value: sel.Value})
}

// profilePredicateOf builds the predicate profile block from a profiled
// recipe, or nil for an unprofiled one. The recorded descriptor identity is
// recipe-scoped, the deterministic identity of the descriptor entries
// contributing to this recipe's effective closure
// (allocpolicy.IdentityFor over ClosureDescriptorEntries), not the identity
// of the entire global descriptor. Scoping it to the recipe prevents an
// expansion that never touches this recipe's closure from spuriously
// invalidating its evidence (ADR-015 descriptor-currentness).
func profilePredicateOf(rec *recipe.RecipeResult) *ProfilePredicate {
	if rec == nil || rec.Metadata.SelectedProfile == nil {
		return nil
	}
	selected := rec.Metadata.SelectedProfile
	return &ProfilePredicate{
		Selection:                selected.Name + "=" + selected.Value,
		Advertiser:               selected.Advertiser,
		PolicyDescriptorIdentity: profileDescriptorIdentityOf(rec),
	}
}

// profileDescriptorIdentityOf returns the recipe-scoped policy-descriptor
// identity for a profiled recipe — allocpolicy.IdentityFor over the
// recipe's closure-contributing descriptor entries — or "" for an
// unprofiled recipe. Shared by predicate production (profilePredicateOf)
// and the publish-time coherence gate (Bundle.PolicyDescriptorIdentity) so
// the two derivations cannot drift.
func profileDescriptorIdentityOf(rec *recipe.RecipeResult) string {
	if rec == nil || rec.Metadata.SelectedProfile == nil {
		return ""
	}
	return allocpolicy.IdentityFor(rec.ClosureDescriptorEntries())
}

// ProfileSegment returns the lowercase path-forming segment
// "<name>-<value>" derived from a selected profile, or "" when sp is nil
// (unprofiled recipe). It is the single shared derivation joined into the
// evidence recipe name (RecipeNameFor) and the corroboration coordinate
// tab (pkg/evidence/project). The TestGrid coordinate deliberately does
// NOT carry it — the publisher's digest-bound build ID already partitions
// per value (see tools/testgrid-publish RecipeCriteria.ProfileSegment).
//
// The selection is re-validated through recipe.ParseProfileSelection —
// the same [A-Za-z0-9._-]+ name=value contract the profile core enforces
// — so an out-of-contract selection fails closed instead of forming a
// path segment.
func ProfileSegment(sp *recipe.SelectedProfile) (string, error) {
	if sp == nil {
		return "", nil
	}
	if _, err := recipe.ParseProfileSelection(sp.Name + "=" + sp.Value); err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest,
			"selected profile does not form a valid path segment")
	}
	return strings.ToLower(sp.Name) + "-" + strings.ToLower(sp.Value), nil
}

// ProfileSelectionString returns the canonical name=value wire form of
// the recipe's selected profile, or "" when the recipe is unprofiled.
// This is the exact string producers record in the evidence pointer's
// `profile` field and the repo gate replays via
// `aicr evidence digest --profile`.
func ProfileSelectionString(r *recipe.RecipeResult) string {
	if r == nil || r.Metadata.SelectedProfile == nil {
		return ""
	}
	return r.Metadata.SelectedProfile.Name + "=" + r.Metadata.SelectedProfile.Value
}

// ProfileAdvertiserString returns the recipe's declared
// metadata.selectedProfile.advertiser, or "" when the recipe is
// unprofiled or declares none. Paired with ProfileSelectionString so the
// bundle-side coherence gate compares the same tuple the verifier checks.
func ProfileAdvertiserString(r *recipe.RecipeResult) string {
	if r == nil || r.Metadata.SelectedProfile == nil {
		return ""
	}
	return r.Metadata.SelectedProfile.Advertiser
}

func criteriaOf(r *recipe.RecipeResult) *recipe.Criteria {
	if r == nil {
		return nil
	}
	return r.Criteria
}

// countBOMComponents reports the number of components[] entries in a
// CycloneDX BOM body. Errors are surfaced rather than silently zeroed
// because a malformed BOM is a build-time problem, not a runtime one.
func countBOMComponents(body []byte) (int, error) {
	var doc struct {
		Components []json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return 0, errors.Wrap(errors.ErrCodeInvalidRequest, "BOM is not valid JSON", err)
	}
	return len(doc.Components), nil
}
