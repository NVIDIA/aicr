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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"

	"github.com/Masterminds/semver/v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/outcome"
	validatorv1 "aicr.run/pkg/validator/v1"
)

// otherSchemaVersion is the predicate schema version that added the other
// status count.
var otherSchemaVersion = semver.MustParse("1.1.0")

// recount recomputes the run's classified outcome (ADR-034) from the
// manifest-verified recipe.yaml bytes and the phase report bytes
// checkPhaseDigestsCapture hashed, and compares it with the predicate's signed
// results. It also names each report in manifestFiles, the verified manifest's
// paths, whose phase the predicate has no entry for. o is nil when the recipe or a report cannot be decoded.
//
// With full set, for predicate schema 1.2.0 and later, every signed result is
// compared: the requested phase set, each requested phase's status counts,
// state, expected checks and result counts, the verdict, run.withheld when
// present, run.failFast when it is a present false, and the outcome stamped in
// each report. err is non-nil when any of them disagrees, a report cannot be
// parsed or a report has no phases entry, and rows name each mismatch.
//
// Without full, the requested phases are the predicate's phases keys in
// AllPhases order and only the status counts are compared, other from schema
// 1.1.0 on, and a report with no phases entry is still named. rows are then warnings and err is nil.
//
// When ctx ends first, recount returns only err, from errors.WrapCtxErr: no
// verdict on the evidence was reached.
func recount(
	ctx context.Context,
	pred *attestation.Predicate,
	full bool,
	manifestFiles []string,
	recipeYAML []byte,
	reports map[attestation.Phase][]byte,
) (o *ctrf.Outcome, rows []KV, err error) {

	o, rows, err = recountRows(ctx, pred, full, manifestFiles, recipeYAML, reports)
	if err != nil {
		return nil, nil, err
	}
	if !full || len(rows) == 0 {
		return o, rows, nil
	}
	return o, rows, errors.New(errors.ErrCodeInvalidRequest,
		"signed results disagree with the recount of the bundled reports in "+
			strconv.Itoa(len(rows))+" place(s)")
}

// recountRows returns the recomputed outcome and the rows naming each
// disagreement. err is non-nil only when ctx ended.
func recountRows(
	ctx context.Context,
	pred *attestation.Predicate,
	full bool,
	manifestFiles []string,
	recipeYAML []byte,
	reports map[attestation.Phase][]byte,
) (*ctrf.Outcome, []KV, error) {

	if err := recountCtxErr(ctx); err != nil {
		return nil, nil, err
	}
	rows := strayReports(pred, manifestFiles)
	if full && pred.Run == nil {
		return nil, append(rows, KV{Key: "run", Value: "missing"}), nil
	}
	rec, err := recipe.DecodeRecipeResult(recipeYAML, serializer.FormatYAML)
	if err != nil {
		if ctxErr := recountCtxErr(ctx); ctxErr != nil {
			return nil, nil, ctxErr
		}
		return nil, append(rows, KV{Key: attestation.RecipeFilename, Value: "recipe could not be decoded: " + err.Error()}), nil
	}
	phases := requestedPhases(pred, full)

	if full {
		rows = append(rows, phaseSetMismatches(pred)...)
	}
	parsed, parseRows, err := parseReports(ctx, pred, phases, reports)
	if err != nil {
		return nil, nil, err
	}
	rows = append(rows, parseRows...)
	if len(parseRows) > 0 {
		if err = recountCtxErr(ctx); err != nil {
			return nil, nil, err
		}
		return nil, rows, nil
	}

	requested := make([]validatorv1.Phase, len(phases))
	for i, p := range phases {
		requested[i] = validatorv1.Phase(p)
	}
	if err = recountCtxErr(ctx); err != nil {
		return nil, nil, err
	}
	o := validatorv1.ClassifyRun(validatorv1.ToValidationInput(rec), requested, parsed)

	rows = append(rows, countMismatches(pred, full, phases, parsed)...)
	if full {
		rows = append(rows, outcomeMismatches(pred, o, phases, parsed)...)
	}
	// Classification and the comparisons do not take ctx, so it is read again
	// before a verdict is returned.
	if err = recountCtxErr(ctx); err != nil {
		return nil, nil, err
	}
	return o, rows, nil
}

// strayReports names each ctrf/<name>.json in manifestFiles whose phase the
// predicate has no entry for. Such a report is bound by the manifest, and so
// published with the evidence, but no signed result covers it.
func strayReports(pred *attestation.Predicate, manifestFiles []string) []KV {
	recorded := make(map[string]bool, len(pred.Phases))
	for p := range pred.Phases {
		recorded[attestation.CTRFRelPath(p)] = true
	}
	ctrfDir := path.Dir(attestation.CTRFRelPath(attestation.PhaseDeployment))
	var rows []KV
	for _, f := range manifestFiles {
		rel := path.Clean(f)
		if path.Dir(rel) == ctrfDir && path.Ext(rel) == ".json" && !recorded[rel] {
			rows = append(rows, KV{Key: f, Value: "report is in the manifest, but its phase has no phases entry"})
		}
	}
	return rows
}

// recountCtxErr returns an error when ctx has ended: ErrCodeCanceled when it
// was canceled, ErrCodeTimeout otherwise.
func recountCtxErr(ctx context.Context) error {
	if ctx.Err() == nil {
		return nil
	}
	return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "results recount did not complete")
}

// requestedPhases returns the phases the run requested, in run order: the
// signed run.phases when full, and otherwise the phases the predicate records.
func requestedPhases(pred *attestation.Predicate, full bool) []attestation.Phase {
	if full {
		return pred.Run.Phases
	}
	var phases []attestation.Phase
	for _, p := range attestation.AllPhases {
		if _, ok := pred.Phases[p]; ok {
			phases = append(phases, p)
		}
	}
	return phases
}

// phaseSetMismatches names every phase run.phases and the phases keys do not
// agree on, in both directions.
func phaseSetMismatches(pred *attestation.Predicate) []KV {
	var rows []KV
	for _, p := range pred.Run.Phases {
		if _, ok := pred.Phases[p]; !ok {
			rows = append(rows, KV{Key: "run.phases", Value: "requests " + string(p) + ", which has no phases entry"})
		}
	}
	for _, p := range slices.Sorted(maps.Keys(pred.Phases)) {
		if !slices.Contains(pred.Run.Phases, p) {
			rows = append(rows, KV{Key: "run.phases", Value: "does not request " + string(p) + ", which has a phases entry"})
		}
	}
	return rows
}

// parseReports decodes the report of each requested phase the predicate has an
// entry for. A requested phase with no entry never reported, so it is absent
// from the result. err is non-nil only when ctx ended.
func parseReports(
	ctx context.Context,
	pred *attestation.Predicate,
	phases []attestation.Phase,
	reports map[attestation.Phase][]byte,
) (map[validatorv1.Phase]*ctrf.Report, []KV, error) {

	parsed := make(map[validatorv1.Phase]*ctrf.Report, len(phases))
	var rows []KV
	for _, p := range phases {
		if err := recountCtxErr(ctx); err != nil {
			return nil, nil, err
		}
		if _, ok := pred.Phases[p]; !ok {
			continue
		}
		rel := attestation.CTRFRelPath(p)
		body, ok := reports[p]
		if !ok {
			rows = append(rows, KV{Key: rel, Value: "report was not captured by the phase digest check"})
			continue
		}
		var report ctrf.Report
		if err := json.Unmarshal(body, &report); err != nil {
			rows = append(rows, KV{Key: rel, Value: "report is not valid CTRF JSON: " + err.Error()})
			continue
		}
		parsed[validatorv1.Phase(p)] = &report
	}
	return parsed, rows, nil
}

// countMismatches compares each requested phase's signed status counts with
// attestation.StatusCounts of its report. other is compared when full or from
// schema 1.1.0 on.
func countMismatches(
	pred *attestation.Predicate,
	full bool,
	phases []attestation.Phase,
	parsed map[validatorv1.Phase]*ctrf.Report,
) []KV {

	type count struct {
		name            string
		signed, counted int
	}
	withOther := full || schemaAtLeast(pred.SchemaVersion, otherSchemaVersion)
	var rows []KV
	for _, p := range phases {
		report, ok := parsed[validatorv1.Phase(p)]
		if !ok {
			continue
		}
		signed, got := pred.Phases[p], attestation.StatusCounts(report)
		counts := []count{
			{"passed", signed.Passed, got.Passed},
			{"failed", signed.Failed, got.Failed},
			{"skipped", signed.Skipped, got.Skipped},
		}
		if withOther {
			counts = append(counts, count{"other", signed.Other, got.Other})
		}
		for _, c := range counts {
			if c.signed != c.counted {
				rows = append(rows, mismatch(phaseField(p, c.name), c.signed, c.counted))
			}
		}
	}
	return rows
}

// outcomeMismatches compares the predicate's schema 1.2.0 fields, and the
// outcome stamped in each requested phase's report, with o.
func outcomeMismatches(
	pred *attestation.Predicate,
	o *ctrf.Outcome,
	phases []attestation.Phase,
	parsed map[validatorv1.Phase]*ctrf.Report,
) []KV {

	s := attestation.SummarizeOutcome(o)
	var rows []KV
	if pred.Run.Verdict != s.Verdict {
		rows = append(rows, mismatch("run.verdict", pred.Run.Verdict, s.Verdict))
	}
	for _, p := range phases {
		signed, ok := pred.Phases[p]
		if !ok {
			continue
		}
		got := s.PhaseResults[p]
		if signed.State != got.State {
			rows = append(rows, mismatch(phaseField(p, "state"), signed.State, got.State))
		}
		if expected := valueOf(signed.Expected); !slices.Equal(expected, got.Expected) {
			rows = append(rows, mismatch(phaseField(p, "expected"), expected, got.Expected))
		}
		if results := valueOf(signed.Results); !maps.Equal(results, got.Results) {
			rows = append(rows, mismatch(phaseField(p, "results"), results, got.Results))
		}
	}
	if pred.Run.Withheld != nil && !slices.Equal(pred.Run.Withheld, s.Withheld) {
		rows = append(rows, mismatch("run.withheld", pred.Run.Withheld, s.Withheld))
	}
	if ff := pred.Run.FailFast; ff != nil && !*ff {
		if n := failFastNotRun(o); n > 0 {
			rows = append(rows, KV{Key: "run.failFast",
				Value: "signed false, but " + strconv.Itoa(n) + " check(s) were not run because of fail-fast"})
		}
	}
	return append(rows, stampedMismatches(o, phases, parsed)...)
}

// stampedMismatches names each requested phase's report whose stamped outcome
// is absent or differs from o. Outcomes are compared by their JSON encoding, so
// a nil and an empty list compare equal.
func stampedMismatches(o *ctrf.Outcome, phases []attestation.Phase, parsed map[validatorv1.Phase]*ctrf.Report) []KV {
	want, wantErr := json.Marshal(o)
	var rows []KV
	for _, p := range phases {
		report, ok := parsed[validatorv1.Phase(p)]
		if !ok {
			continue
		}
		rel := attestation.CTRFRelPath(p)
		var stamped *ctrf.Outcome
		if env := report.Results.Environment; env != nil && env.Extra != nil {
			stamped = env.Extra.Outcome
		}
		if stamped == nil {
			rows = append(rows, KV{Key: rel, Value: "report carries no stamped outcome"})
			continue
		}
		got, gotErr := json.Marshal(stamped)
		if wantErr != nil || gotErr != nil || !bytes.Equal(got, want) {
			rows = append(rows, KV{Key: rel, Value: "stamped outcome disagrees with the recomputed outcome"})
		}
	}
	return rows
}

// failFastNotRun counts the checks in o that were not run because of
// fail-fast.
func failFastNotRun(o *ctrf.Outcome) int {
	n := 0
	for _, po := range o.Phases {
		for _, c := range po.Checks {
			if c.Result == string(outcome.NotRun) && c.Reason == ctrf.SkipReasonFailFast {
				n++
			}
		}
	}
	return n
}

// schemaAtLeast reports whether version, a predicate schemaVersion, is floor
// or later. A version that does not parse is not.
func schemaAtLeast(version string, floor *semver.Version) bool {
	v, err := semver.StrictNewVersion(version)
	return err == nil && !v.LessThan(floor)
}

func phaseField(p attestation.Phase, field string) string {
	return "phases." + string(p) + "." + field
}

func mismatch(key string, signed, recounted any) KV {
	return KV{Key: key, Value: fmt.Sprintf("signed %v, recounted %v", signed, recounted)}
}

func valueOf[T any](p *T) T {
	var v T
	if p != nil {
		v = *p
	}
	return v
}
