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

package verifier

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"path/filepath"
	"strconv"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/trustpolicy"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
)

// Step numbers recorded in StepResult.Step. Signature verification
// runs between materialize and predicate-parse so the predicate body
// downstream steps consume is the cryptographically anchored one when
// available. The results recount runs only on bytes the manifest hash check
// verified. Constraint replay is reserved for a follow-up slice.
const (
	stepMaterialize = 1
	stepSignature   = 2
	stepPredicate   = 3
	stepInventory   = 4
	stepRecount     = 5
	stepRender      = 6
)

var stepNames = map[int]string{
	stepMaterialize: "materialize-bundle",
	stepSignature:   "signature-verify",
	stepPredicate:   "predicate-parse",
	stepInventory:   "manifest-hash-check",
	stepRecount:     "results-recount",
	stepRender:      "render-summary",
}

// Verify runs the verification pipeline. Returns a non-nil error only
// when verification could not begin (bad input, etc.); step-level
// failures are recorded in VerifyResult.Steps and reflected in Exit.
func Verify(ctx context.Context, opts VerifyOptions) (*VerifyResult, error) {
	if opts.Input == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "Input is required")
	}
	policy, err := resolveSignerPolicy(ctx, opts)
	if err != nil {
		return nil, err
	}
	form, err := DetectInputFormContext(ctx, opts.Input)
	if err != nil {
		return nil, err
	}

	r := &VerifyResult{Input: form, Steps: make([]StepResult, 0, len(stepNames)), StrictResults: opts.StrictResults}

	// Pointer file is loaded up front for the pointer input form so
	// materialization knows the OCI ref to pull from.
	var pointer *attestation.Pointer
	if form == InputFormPointer {
		p, perr := LoadAndValidatePointerContext(ctx, opts.Input)
		if perr != nil {
			return nil, perr
		}
		pointer = p
		r.Pointer = p
	}

	// Step 1 — materialize.
	mat, err := MaterializeBundle(ctx, opts, form, pointer)
	if err != nil {
		record(r, stepMaterialize, StepFailed, err.Error(), nil)
		recordFailure(r, stepMaterialize, err)
		return r, nil
	}
	defer mat.Cleanup()
	if mat.Digest != "" {
		r.BundleDigest = mat.Digest
	}
	record(r, stepMaterialize, StepPassed, "bundle at "+mat.BundleDir, nil)

	// Step 2 — signature verify. When attestation.intoto.jsonl is
	// present, sigstore-go anchors the DSSE-wrapped Statement to a
	// Fulcio cert + optional Rekor entry. The predicate inside that
	// verified Statement is the cryptographically authoritative value.
	verifiedPredicate, verifiedType, pendingSignature, catalog := stepSignatureCheck(ctx, r, mat, opts, policy)

	// Step 3 — predicate parse. Prefer the predicate the signature
	// step produced (cryptographically anchored); fall back to the
	// bundle's unsigned statement.intoto.json when no signature was
	// attached. Either way the manifest digest comes from this value.
	pred, predType, perr := resolvePredicate(ctx, verifiedPredicate, verifiedType, mat)
	if perr != nil {
		record(r, stepPredicate, StepFailed, perr.Error(), nil)
		recordFailure(r, stepPredicate, perr)
		return r, nil
	}
	r.Predicate = pred
	r.PredicateType = predType
	r.RecipeName = pred.Recipe.Name
	full, serr := checkPredicateSchema(pred)
	if serr != nil {
		record(r, stepPredicate, StepFailed, serr.Error(), nil)
		recordFailure(r, stepPredicate, serr)
		return r, nil
	}
	// Early pointer-to-predicate name check (fast fail with clear step
	// attribution). The AUTHORITATIVE identity binding — including the
	// profile claim, which suffix rules alone cannot secure against
	// name-collision spoofs — is checkRecipeIdentity after CheckInventory,
	// which derives name/selection/digest from the manifest-verified
	// recipe bytes.
	if pointer != nil && pointer.Recipe != pred.Recipe.Name {
		berr := errors.New(errors.ErrCodeInvalidRequest,
			"pointer.recipe "+pointer.Recipe+" does not match the predicate's recipe name "+
				pred.Recipe.Name+" — the pointer's identity (including any profile claim) must "+
				"be the signed bundle's identity")
		record(r, stepPredicate, StepFailed, berr.Error(), nil)
		recordFailure(r, stepPredicate, berr)
		return r, nil
	}
	if rerr := checkPredicateRules(catalog, pred, full); rerr != nil {
		record(r, stepPredicate, StepFailed, rerr.Error(), nil)
		recordFailure(r, stepPredicate, rerr)
		return r, nil
	}
	source := "unsigned statement.intoto.json"
	if verifiedPredicate != nil {
		source = "verified DSSE payload"
	}
	record(r, stepPredicate, StepPassed,
		"predicate "+pred.SchemaVersion+" for recipe "+pred.Recipe.Name+
			" (from "+source+")", nil)

	// Step 4 — manifest hash check. Binds manifest.json to
	// predicate.Manifest.Digest, then every file in the manifest to its
	// recorded sha256.
	// The capture variant retains the exact recipe.yaml bytes the inventory
	// pass hashed, so the identity binding below cannot be raced by a
	// swap of the caller-owned file between the two steps (CWE-367).
	// The phase reports are captured the same way, so the recount parses the
	// bytes whose digests were checked.
	recipeYAML, manifestFiles, mismatches, invErr := checkInventoryCaptureRecipe(ctx, mat, pred.Manifest.Digest)
	var reports map[attestation.Phase][]byte
	inventoryPassed := false
	if invErr != nil {
		record(r, stepInventory, StepFailed, invErr.Error(), mismatches)
		recordFailure(r, stepInventory, invErr)
	} else if captured, phaseRows, phaseErr := checkPhaseDigestsCapture(ctx, mat, pred); phaseErr != nil {
		// Manifest chain is intact, but the predicate's per-phase CTRFDigest
		// claim disagrees with the committed report — fail closed.
		record(r, stepInventory, StepFailed, phaseErr.Error(), phaseRows)
		recordFailure(r, stepInventory, phaseErr)
	} else if idErr := checkRecipeIdentity(recipeYAML, pointer, pred, predType); idErr != nil {
		// Content-bound identity: the pointer/predicate recipe name,
		// profile claim (presence, selection, advertiser, descriptor
		// currentness), and digest must all derive from the
		// manifest-verified recipe bytes (suffix heuristics are
		// name-spoofable). Runs on both the unsigned-statement and the
		// Sigstore-verified predicate paths.
		record(r, stepInventory, StepFailed, idErr.Error(), nil)
		recordFailure(r, stepInventory, idErr)
	} else {
		record(r, stepInventory, StepPassed,
			"manifest digest matches predicate; bundle files, phase digests, and recipe identity (name/profile/digest) verified", nil)
		reports, inventoryPassed = captured, true
		recordBundledRecipe(r, recipeYAML)
		recipe.WarnExtraDocument(recipeYAML, serializer.FormatYAML, "the recipe of evidence "+strconv.Quote(opts.Input))
	}

	// Step 5 — results recount (ADR-034). Recomputes each check's result
	// word, each phase state and the verdict from the verified bytes.
	if inventoryPassed {
		if stepRecountCheck(ctx, r, pred, full, manifestFiles, recipeYAML, reports) {
			r.StrictFindings = strictFindings(r.Outcome)
		}
	} else {
		record(r, stepRecount, StepSkipped, "not run: the manifest hash check did not pass", nil)
	}

	// Surface recorded phase failures as the informational exit-1 signal.
	if r.Exit == ExitValidPassed && hasPhaseFailures(pred) {
		r.Exit = ExitValidPhaseFailures
	}

	if opts.StrictResults && r.Exit == ExitValidPassed && len(r.StrictFindings) > 0 {
		r.Exit = ExitValidPhaseFailures
	}

	// "Pending signature" is strictly an exit-0 state. Set it only once the
	// final exit is known, so an unsigned bundle that later failed predicate
	// parsing, the manifest hash check, or carries phase failures or strict
	// findings is reported
	// as that failure — never as a misleading pending result with a non-zero
	// exit.
	if r.Exit == ExitValidPassed && pendingSignature {
		r.Pending = true
	}

	record(r, stepRender, StepInformational, "report assembled", nil)
	return r, nil
}

// stepSignatureCheck runs step 2, returning the cryptographically anchored
// pred and predType when the bundle is signed. pending reports whether the
// bundle is unsigned instead (a candidate "pending signature" state). catalog
// is the catalog rule whose step 3 rules apply: opts.CatalogRule or the one
// opts.Policy selected, and nil without a policy or when this step did not
// pass. It also records the step row, sets r.Signer and r.Trust, and may update
// r.Exit.
// The caller decides whether to surface Pending on VerifyResult, since that is
// only valid once the final exit is known.
//
// When the input is a pointer file with a signer claim, this step also
// cross-checks the pointer's claim against the verified signer. A malicious
// pointer that names a different signer than the bundle fails here, and its
// signer is not recorded as accepted.
func stepSignatureCheck(
	ctx context.Context,
	r *VerifyResult,
	mat *MaterializedBundle,
	opts VerifyOptions,
	policy *signerPolicy,
) (pred *attestation.Predicate, predType string, pending bool, catalog *trustpolicy.CatalogRule) {

	r.Trust = newTrustResult(opts)
	sig, trace, sigErr := verifySignature(ctx, mat, opts, policy)
	catalog = trace.catalog
	if catalog != nil {
		r.Trust.Catalog = catalog.String()
	}
	r.Trust.Warnings = append(r.Trust.Warnings, trace.warnings...)

	var claimedSigner *attestation.PointerSigner
	if r.Pointer != nil && len(r.Pointer.Attestations) > 0 {
		claimedSigner = r.Pointer.Attestations[0].Signer
	}

	switch {
	case stderrors.Is(sigErr, ErrUnsignedBundle):
		// Pointer claims a signer but the bundle is unsigned → fail.
		if claimedSigner != nil {
			if ccErr := CrossCheckPointerSigner(claimedSigner, nil); ccErr != nil {
				record(r, stepSignature, StepFailed, ccErr.Error(), nil)
				recordFailure(r, stepSignature, ccErr)
				return nil, "", false, nil
			}
		}
		if opts.Policy != nil {
			refusal := newPolicyRefusal(
				"no signature attached (unsigned bundle): evidence trust policy "+opts.Policy.Metadata.Name+
					" accepts only signed evidence",
				"sign the evidence bundle (aicr evidence sign), or verify it without --policy")
			record(r, stepSignature, StepFailed, refusal.Error(), nil)
			recordFailure(r, stepSignature, refusal)
			return nil, "", false, nil
		}
		// Unsigned with no signer claim: a candidate "pending signature"
		// state, not a failure. The bundle was pushed (often via --no-sign)
		// and awaits the signing leg; verification of the rest of the bundle
		// continues. The caller sets r.Pending only if the final exit is 0.
		record(r, stepSignature, StepSkipped, "no signature attached (unsigned bundle — pending signature)", nil)
		return nil, "", true, nil
	case sigErr != nil:
		record(r, stepSignature, StepFailed, sigErr.Error(), nil)
		recordFailure(r, stepSignature, sigErr)
		return nil, "", false, nil
	default:
		r.Signer = sig.Signer
		// verifyUnderFlags logs the same warning on the same condition.
		if noSignerPinned(opts) {
			r.Trust.Warnings = append(r.Trust.Warnings, warnNoSignerPinned)
		}
		if ccErr := CrossCheckPointerSigner(comparableSignerClaim(claimedSigner, ignoresTLog(opts, catalog)), sig.Signer); ccErr != nil {
			record(r, stepSignature, StepFailed, ccErr.Error(), nil)
			recordFailure(r, stepSignature, ccErr)
			return nil, "", false, nil
		}
		r.Trust.recordSigner(opts, sig)
		detail := "signer " + sig.Signer.Identity + " (issuer " + sig.Signer.Issuer + ")"
		if opts.Policy != nil {
			detail += ", class " + string(sig.Class)
		}
		var sub []KV
		if sig.Signer.RekorLogIndex != nil {
			sub = []KV{{Key: "rekorLogIndex",
				Value: strconv.FormatInt(*sig.Signer.RekorLogIndex, 10)}}
		}
		record(r, stepSignature, StepPassed, detail, sub)
		return sig.Predicate, sig.PredicateType, false, catalog
	}
}

// stepRecountCheck runs step 5, sets r.Outcome to the recomputed outcome and
// records the step row. Schema 1.2.0 evidence that disagrees with the recount
// fails as an integrity failure; older evidence only reports its
// disagreements. completed is false when ctx ended before the recount
// finished, which records a failure that reaches no verdict.
func stepRecountCheck(
	ctx context.Context,
	r *VerifyResult,
	pred *attestation.Predicate,
	full bool,
	manifestFiles []string,
	recipeYAML []byte,
	reports map[attestation.Phase][]byte,
) (completed bool) {

	o, rows, err := recount(ctx, pred, full, manifestFiles, recipeYAML, reports)
	if stderrors.Is(err, context.Canceled) || stderrors.Is(err, context.DeadlineExceeded) {
		record(r, stepRecount, StepFailed, err.Error(), nil)
		recordFailure(r, stepRecount, err)
		return false
	}
	r.Outcome = o
	switch {
	case err != nil:
		record(r, stepRecount, StepFailed, err.Error(), rows)
		recordFailure(r, stepRecount, err)
	case len(rows) > 0:
		record(r, stepRecount, StepInformational,
			"schema "+pred.SchemaVersion+" evidence disagrees with its bundled reports in "+
				strconv.Itoa(len(rows))+" place(s); reported, not rejected", rows)
	case full:
		record(r, stepRecount, StepPassed,
			"signed results match the outcome recomputed from the bundled recipe and reports", nil)
	default:
		record(r, stepRecount, StepPassed,
			"status counts match the bundled reports; schema "+pred.SchemaVersion+" signs no outcome to compare", nil)
	}
	return true
}

// recordBundledRecipe sets r.CatalogDigest and r.ValidationPhases from
// recipeYAML, the manifest-verified recipe bytes. A recipe that does not decode
// sets neither.
func recordBundledRecipe(r *VerifyResult, recipeYAML []byte) {
	rec, err := recipe.DecodeRecipeResult(recipeYAML, serializer.FormatYAML)
	if err != nil {
		return
	}
	if rec.Metadata.Catalog != nil {
		r.CatalogDigest = rec.Metadata.Catalog.Digest
	}
	r.ValidationPhases = validator.DeclaredPhases(rec.Validation)
}

// strictFindings renders the strict results rule's findings for o. An outcome
// that could not be recomputed is itself a finding, so strict results never
// passes what it could not judge.
func strictFindings(o *ctrf.Outcome) []string {
	findings, ok := outcome.StrictFindings(o)
	if !ok {
		return []string{"outcome could not be recomputed"}
	}
	var out []string
	for _, f := range findings {
		out = append(out, f.String())
	}
	return out
}

// resolvePredicate picks the predicate and its predicateType for
// downstream steps. Verified payload takes precedence. Otherwise it falls
// back to the unsigned statement.intoto.json. Both shapes go through the
// same ValidatePredicateTypeCoherence check.
func resolvePredicate(
	ctx context.Context,
	verified *attestation.Predicate,
	verifiedType string,
	mat *MaterializedBundle,
) (*attestation.Predicate, string, error) {

	if verified != nil {
		return verified, verifiedType, nil
	}
	return loadUnsignedPredicate(ctx, mat)
}

func record(r *VerifyResult, step int, status StepStatus, detail string, sub []KV) {
	r.Steps = append(r.Steps, StepResult{
		Step: step, Name: stepNames[step], Status: status, Detail: detail, SubRows: sub,
	})
}

// loadUnsignedPredicate reads the bundle's unsigned in-toto Statement and
// returns the predicate body and its predicateType. Used when no Sigstore
// Bundle was emitted. The predicate is trusted as-is (self-consistency
// only).
func loadUnsignedPredicate(ctx context.Context, mat *MaterializedBundle) (*attestation.Predicate, string, error) {
	path := filepath.Join(mat.BundleDir, attestation.StatementFilename)
	body, err := readBoundedFile(ctx, path, "in-toto Statement", defaults.MaxAttestationFileBytes)
	if err != nil {
		return nil, "", err
	}
	var envelope struct {
		PredicateType string                `json:"predicateType"`
		Predicate     attestation.Predicate `json:"predicate"`
	}
	if uErr := json.Unmarshal(body, &envelope); uErr != nil {
		return nil, "", errors.Wrap(errors.ErrCodeInvalidRequest, "Statement is not valid JSON", uErr)
	}
	if cErr := attestation.ValidatePredicateTypeCoherence(envelope.PredicateType, &envelope.Predicate); cErr != nil {
		return nil, "", cErr
	}
	return &envelope.Predicate, envelope.PredicateType, nil
}

// HasPhaseFailures reports whether any phase in r.Predicate recorded a failed
// or an other result. It is false when r or r.Predicate is nil. It reads the
// recorded counts only, so a bundle can have verdict
// ExitValidPhaseFailures without it, when strict results set that verdict.
func (r *VerifyResult) HasPhaseFailures() bool {
	return r != nil && hasPhaseFailures(r.Predicate)
}

// hasPhaseFailures reports whether any phase recorded a failed or an other
// result; both block, as ctrf.IsFailingStatus defines.
func hasPhaseFailures(pred *attestation.Predicate) bool {
	if pred == nil {
		return false
	}
	for _, p := range pred.Phases {
		if p.Failed > 0 || p.Other > 0 {
			return true
		}
	}
	return false
}
