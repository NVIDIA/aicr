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
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	intoto "github.com/in-toto/attestation/go/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
)

// PredicateInputs is the data BuildPredicate needs.
type PredicateInputs struct {
	AttestedAt              time.Time
	AICRVersion             string
	AICRCommit              string
	ValidatorCatalogVersion string
	ValidatorImages         []ValidatorImage
	Recipe                  RecipeRef
	Fingerprint             fingerprint.Fingerprint
	CriteriaMatch           fingerprint.MatchResult
	Phases                  map[Phase]PhaseSummary
	BOM                     BOMRef
	Manifest                ManifestRef

	// Redaction is nil for full bundles and set for minimal bundles.
	Redaction *RedactionInfo

	// Profile is nil for unprofiled recipes and set for profile-bearing
	// ones.
	Profile *ProfilePredicate

	// Results is the run's classified outcome, from SummarizeOutcome. It is
	// required for a verifiable predicate: one built without it carries
	// schemaVersion 1.2.0 with none of the fields that version requires, Run's
	// included, so verifiers reject it.
	Results *OutcomeSummary

	// Run is recorded with Results.
	Run RunSettings
}

// BuildPredicate constructs the predicate body from in. The result matches
// the shape PredicateTypeV4 requires (see StatementPredicateType) whether
// or not the recipe is profile-bearing. ValidatorImages is sorted by image,
// then platform, then digest, for deterministic field ordering. AICRCommit
// is lowercased and dropped unless it is a 7-40 character hex SHA, so the
// ldflags default "unknown" is never recorded.
//
// The predicate records the outcome fields of schema 1.2.0 from in.Results,
// which verifiers require; see PredicateInputs.Results. A phase's state, expected checks and result counts are added to its
// in.Phases entry, so a phase without an entry is named only in run.phases.
func BuildPredicate(in PredicateInputs) *Predicate {
	commit := strings.ToLower(in.AICRCommit)
	if !catalog.IsValidCommit(commit) {
		commit = ""
	}

	images := append([]ValidatorImage(nil), in.ValidatorImages...)
	slices.SortFunc(images, compareValidatorImages)

	// Filters to the canonical phase set. Any key in in.Phases outside
	// AllPhases is silently dropped.
	phases := map[Phase]PhaseSummary{}
	for _, p := range AllPhases {
		if v, ok := in.Phases[p]; ok {
			phases[p] = v
		}
	}

	pred := &Predicate{
		SchemaVersion:           PredicateSchemaVersion,
		AttestedAt:              in.AttestedAt.UTC().Truncate(time.Second),
		AICRVersion:             in.AICRVersion,
		AICRCommit:              commit,
		ValidatorCatalogVersion: in.ValidatorCatalogVersion,
		ValidatorImages:         images,
		Recipe:                  in.Recipe,
		Fingerprint:             in.Fingerprint,
		CriteriaMatch:           in.CriteriaMatch,
		Phases:                  phases,
		BOM:                     in.BOM,
		Manifest:                in.Manifest,
		Redaction:               in.Redaction,
		Profile:                 in.Profile,
	}
	if in.Results != nil {
		recordOutcome(pred, in.Results, in.Run)
	}
	return pred
}

// recordOutcome sets pred's schema 1.2.0 fields from r and run, copying every
// value so pred shares no memory with them. run.phases and each recorded
// expected and results are never nil, so an empty one still serializes, as []
// or {}.
func recordOutcome(pred *Predicate, r *OutcomeSummary, run RunSettings) {
	vocabulary := r.ResultVocabulary
	pred.ResultVocabulary = &vocabulary
	phases := make([]Phase, len(r.Phases))
	copy(phases, r.Phases)
	pred.Run = &PredicateRun{
		Phases:        phases,
		FailFast:      cloneBool(run.FailFast),
		FailOnError:   cloneBool(run.FailOnError),
		StrictResults: cloneBool(run.StrictResults),
		Withheld:      slices.Clone(r.Withheld),
		Verdict:       r.Verdict,
	}
	pred.ChecklistVersion = run.ChecklistVersion
	for p, pr := range r.PhaseResults {
		entry, ok := pred.Phases[p]
		if !ok {
			continue
		}
		expected := append([]string{}, pr.Expected...)
		results := make(map[string]int, len(pr.Results))
		maps.Copy(results, pr.Results)
		entry.State, entry.Expected, entry.Results = pr.State, &expected, &results
		pred.Phases[p] = entry
	}
}

func cloneBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	return new(*b)
}

// StatementPredicateType returns the predicate type for newly produced
// evidence, always PredicateTypeV4. PredicateTypeV1, V2 and V3 are assigned
// only to historic evidence already on disk.
func StatementPredicateType(_ *Predicate) string {
	return PredicateTypeV4
}

// ValidatePredicateTypeCoherence enforces the type contract shared by every
// evidence consumer. v1 must not carry a profile block, and v2 must carry a
// well-formed one. A profiled recipe attested under v1 would silently lose
// its descriptor identity, exactly the pre-expansion evidence the v2
// cut-over exists to invalidate. v3 and v4 allow either. Its profile block's
// presence reflects whether the recipe carries metadata.selectedProfile,
// not the predicate type, so a present block is validated the same way v2
// validates one, but is never required. Any other predicateType is
// rejected as unknown.
func ValidatePredicateTypeCoherence(predicateType string, pred *Predicate) error {
	switch predicateType {
	case PredicateTypeV1:
		if pred != nil && pred.Profile != nil {
			return errors.New(errors.ErrCodeInvalidRequest,
				"predicateType "+PredicateTypeV1+" cannot carry a profile block; profile-bearing evidence requires "+PredicateTypeV2)
		}
		return nil
	case PredicateTypeV2:
		if pred == nil || pred.Profile == nil {
			return errors.New(errors.ErrCodeInvalidRequest,
				"predicateType "+PredicateTypeV2+" requires the predicate profile block")
		}
		return validateProfileBlock(pred.Profile)
	case PredicateTypeV3, PredicateTypeV4:
		if pred != nil && pred.Profile != nil {
			return validateProfileBlock(pred.Profile)
		}
		return nil
	default:
		return errors.New(errors.ErrCodeInvalidRequest,
			"unexpected predicateType "+predicateType)
	}
}

// validateProfileBlock checks that p carries a non-empty Selection
// matching the recipe profile grammar and a non-empty
// PolicyDescriptorIdentity.
func validateProfileBlock(p *ProfilePredicate) error {
	if p.Selection == "" || p.PolicyDescriptorIdentity == "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"predicate profile block requires selection and policyDescriptorIdentity")
	}
	if _, err := recipe.ParseProfileSelection(p.Selection); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			"predicate profile block carries a malformed selection", err)
	}
	return nil
}

// SubjectName returns the in-toto subject[0].name for a recipe.
func SubjectName(recipeName string) string {
	return SubjectNamePrefix + recipeName
}

// BuildStatement constructs the in-toto Statement carrying our
// recipe-evidence predicate, typed via StatementPredicateType (always
// PredicateTypeV4 for a newly built predicate). The returned bytes are
// protobuf-canonical JSON suitable
// for DSSE wrapping. The recipe canonicalization happens upstream;
// callers pass in the already-computed subject digest.
func BuildStatement(recipeName, recipeSubjectDigest string, pred *Predicate) ([]byte, error) {
	if recipeName == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe name is required")
	}
	if recipeSubjectDigest == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe subject digest is required")
	}
	if len(recipeSubjectDigest) != 64 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "recipe subject digest must be 64 hex characters")
	}
	if pred == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "predicate is required")
	}
	// Producer-side coherence: StatementPredicateType keys off profile
	// presence, so type-vs-profile agreement is structural — but a
	// hand-built v2 profile block missing selection/policyDescriptorIdentity
	// would sign fine and only fail at verify/ingest. Fail closed here.
	if err := ValidatePredicateTypeCoherence(StatementPredicateType(pred), pred); err != nil {
		return nil, err
	}

	predicate, err := predicateAsStruct(pred)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to convert predicate to struct", err)
	}

	stmt := &intoto.Statement{
		Type: intoto.StatementTypeUri,
		Subject: []*intoto.ResourceDescriptor{
			{
				Name:   SubjectName(recipeName),
				Digest: map[string]string{"sha256": recipeSubjectDigest},
			},
		},
		PredicateType: StatementPredicateType(pred),
		Predicate:     predicate,
	}
	if vErr := stmt.Validate(); vErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "in-toto statement failed validation", vErr)
	}

	out, err := protojson.Marshal(stmt)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to marshal in-toto statement", err)
	}
	return out, nil
}

// BuildArtifactStatement constructs an in-toto Statement whose subject is
// an OCI artifact (ociRef + artifactDigest). cosign's Referrers-API
// discovery anchors on the artifact digest, so the signed subject must
// match. Recipe identity is preserved via predicate.recipe.{name,digest},
// which BuildArtifactStatement requires to be populated.
//
// predicateType is taken from the caller rather than derived via
// StatementPredicateType. A freshly built bundle types it V4, but a bundle
// reconstructed from an on-disk statement (Publish, SignExisting) must
// re-sign under the type it was ORIGINALLY built with, because
// pred.Recipe.Digest was computed with that type's canonicalization
// algorithm. Stamping every reconstructed bundle V4 here would sign a V4
// statement around a legacy digest, which the verifier's
// SubjectDigestForType then recomputes under V4 canonicalization and
// rejects as a mismatch.
func BuildArtifactStatement(ociRef, artifactDigest, predicateType string, pred *Predicate) ([]byte, error) {
	if pred == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "predicate is required")
	}
	predicate, err := predicateAsStruct(pred)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to convert predicate to struct", err)
	}
	return BuildArtifactStatementFromStruct(ociRef, artifactDigest, predicateType, predicate)
}

// BuildArtifactStatementFromStruct is BuildArtifactStatement for a predicate
// that is already in struct form. pred is embedded as it is, so fields this
// binary does not know are kept; an empty predicateType means PredicateTypeV4.
func BuildArtifactStatementFromStruct(ociRef, artifactDigest, predicateType string, pred *structpb.Struct) ([]byte, error) {
	if ociRef == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "OCI reference is required")
	}
	if artifactDigest == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "artifact digest is required")
	}
	if len(artifactDigest) != 64 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "artifact digest must be 64 hex characters")
	}
	predicateType, err := checkArtifactPredicate(predicateType, pred)
	if err != nil {
		return nil, err
	}

	stmt := &intoto.Statement{
		Type: intoto.StatementTypeUri,
		Subject: []*intoto.ResourceDescriptor{
			{
				Name:   ociRef,
				Digest: map[string]string{"sha256": artifactDigest},
			},
		},
		PredicateType: predicateType,
		Predicate:     pred,
	}
	if vErr := stmt.Validate(); vErr != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "in-toto artifact statement failed validation", vErr)
	}

	out, err := protojson.Marshal(stmt)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to marshal in-toto artifact statement", err)
	}
	return out, nil
}

// checkArtifactPredicate checks that pred can be the predicate of an
// artifact-subject statement typed predicateType, and returns the type that
// statement carries: predicateType, or PredicateTypeV4 when it is empty. It
// needs no artifact digest, so a caller can run it before pushing.
func checkArtifactPredicate(predicateType string, pred *structpb.Struct) (string, error) {
	if pred == nil {
		return "", errors.New(errors.ErrCodeInvalidRequest, "predicate is required")
	}
	body, err := pred.MarshalJSON()
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal, "failed to marshal predicate", err)
	}
	var known Predicate
	if err = json.Unmarshal(body, &known); err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "predicate does not match the recipe-evidence shape", err)
	}
	if known.Recipe.Name == "" || known.Recipe.Digest == "" {
		return "", errors.New(errors.ErrCodeInvalidRequest, "predicate.recipe.{name,digest} must be populated for artifact-subject statement")
	}
	if predicateType == "" {
		predicateType = StatementPredicateType(&known)
	}
	// Producer-side coherence — same rationale as BuildStatement.
	if err = ValidatePredicateTypeCoherence(predicateType, &known); err != nil {
		return "", err
	}
	return predicateType, nil
}

// predicateAsStruct serializes the Predicate via JSON (the on-the-wire
// shape) and re-parses it as a structpb.Struct so it can be embedded
// in the in-toto Statement protobuf. Going through JSON guarantees
// the shape on disk and the shape inside the Statement match.
func predicateAsStruct(pred *Predicate) (*structpb.Struct, error) {
	body, err := json.Marshal(pred)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to marshal predicate", err)
	}
	s := &structpb.Struct{}
	if err := protojson.Unmarshal(body, s); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "predicate is not valid struct JSON", err)
	}
	return s, nil
}

// bundlePredicateStruct returns the predicate inside b.StatementJSON verbatim,
// so re-signing a bundle keeps fields a newer binary wrote. Without a
// statement it converts b.Predicate. A statement predicate holding an object
// with two keys that differ only in case is rejected: encoding/json matches
// keys case-insensitively, so what was decoded and checked could differ from
// what gets signed.
func bundlePredicateStruct(b *Bundle) (*structpb.Struct, error) {
	if b == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "bundle is required")
	}
	if len(b.StatementJSON) == 0 {
		if b.Predicate == nil {
			return nil, errors.New(errors.ErrCodeInvalidRequest, "predicate is required")
		}
		return predicateAsStruct(b.Predicate)
	}
	// DiscardUnknown applies to the Statement envelope only; a Struct keeps
	// every predicate key.
	var stmt intoto.Statement
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b.StatementJSON, &stmt); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "statement is not a valid in-toto Statement", err)
	}
	if stmt.GetPredicate() == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "statement has no predicate")
	}
	if err := rejectCaseCollidingKeys("predicate", structpb.NewStructValue(stmt.GetPredicate())); err != nil {
		return nil, err
	}
	return stmt.GetPredicate(), nil
}

// checkStatementKeys rejects a statement holding an object, the envelope
// included, with two keys that differ only in case. encoding/json matches keys
// case-insensitively and the signer does not, so "predicate" beside
// "Predicate" would check one predicate and sign another.
func checkStatementKeys(statement []byte) error {
	var v structpb.Value
	if err := protojson.Unmarshal(statement, &v); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "statement is not valid JSON", err)
	}
	return rejectCaseCollidingKeys("statement", &v)
}

// rejectCaseCollidingKeys returns an error when v, or any value nested in it,
// is an object with two keys equal under strings.EqualFold. root names v in the
// error. The decoder that produced v bounds its depth.
func rejectCaseCollidingKeys(root string, v *structpb.Value) error {
	c := findCaseCollision(v)
	if c == nil {
		return nil
	}
	slices.Reverse(c.path)
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s%s: keys %q and %q differ only in case",
		root, strings.Join(c.path, ""), c.first, c.second))
}

// caseCollision is two keys of one object that differ only in case. path holds
// the segments leading to that object, innermost first.
type caseCollision struct {
	path          []string
	first, second string
}

// findCaseCollision returns the first collision in v, or nil. Keys and objects
// are visited in order, so the result is deterministic. Path segments are added
// only while returning a collision: building the path on the way down would
// cost memory in proportion to depth times size.
func findCaseCollision(v *structpb.Value) *caseCollision {
	switch kind := v.GetKind().(type) {
	case *structpb.Value_StructValue:
		fields := kind.StructValue.GetFields()
		seen := make(map[string]string, len(fields))
		for _, key := range slices.Sorted(maps.Keys(fields)) {
			folded := foldKey(key)
			if other, ok := seen[folded]; ok {
				return &caseCollision{first: other, second: key}
			}
			seen[folded] = key
			if c := findCaseCollision(fields[key]); c != nil {
				c.path = append(c.path, "."+key)
				return c
			}
		}
	case *structpb.Value_ListValue:
		for i, item := range kind.ListValue.GetValues() {
			if c := findCaseCollision(item); c != nil {
				c.path = append(c.path, fmt.Sprintf("[%d]", i))
				return c
			}
		}
	}
	return nil
}

// foldKey maps s to a form that is identical for exactly the strings equal
// under strings.EqualFold: each rune becomes the smallest of its case-folding
// orbit.
func foldKey(s string) string {
	return strings.Map(func(r rune) rune {
		lowest := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			lowest = min(lowest, next)
		}
		return lowest
	}, s)
}
