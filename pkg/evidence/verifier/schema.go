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
	"fmt"
	"maps"
	"slices"

	"github.com/Masterminds/semver/v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/validator/outcome"
)

// outcomeSchemaVersion is the predicate schema version that added the run's
// classified outcome.
var outcomeSchemaVersion = semver.MustParse("1.2.0")

// knownResultVocabularies are the classifier rules versions this verifier can
// read.
var knownResultVocabularies = []int{outcome.ResultVocabulary}

// resignHint explains the likely way a predicate loses its outcome fields.
const resignHint = "the bundle may have been re-signed by an aicr binary older than v1.6 that " +
	"dropped the 1.2.0 fields; sign with v1.6 or later"

// checkPredicateSchema rejects a predicate whose contents do not match its
// schemaVersion. full reports schema 1.2.0 or later, which must carry the run's
// classified outcome; an older predicate must carry none of it. A requested
// phase with no phases entry is accepted here.
func checkPredicateSchema(pred *attestation.Predicate) (full bool, err error) {
	version, err := semver.StrictNewVersion(pred.SchemaVersion)
	if err != nil {
		return false, errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("predicate schemaVersion %q is not a semantic version", pred.SchemaVersion), err)
	}
	if version.Major() != 1 {
		return false, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unsupported predicate schemaVersion %q: only major version 1 is supported", pred.SchemaVersion))
	}
	if version.LessThan(outcomeSchemaVersion) {
		return false, checkNoOutcome(pred)
	}
	if err := checkOutcome(pred); err != nil {
		return false, err
	}
	return true, nil
}

// checkNoOutcome rejects a predicate that carries schema 1.2.0 fields under an
// older schemaVersion, which would let the recount be skipped. The error names
// the first such field.
func checkNoOutcome(pred *attestation.Predicate) error {
	if field := firstOutcomeField(pred); field != "" {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"predicate schemaVersion %s carries %s, a field added in 1.2.0", pred.SchemaVersion, field))
	}
	return nil
}

// firstOutcomeField returns the path of the first schema 1.2.0 field pred
// carries, top-level fields first and then phases in name order, or "" when it
// carries none.
func firstOutcomeField(pred *attestation.Predicate) string {
	switch {
	case pred.ResultVocabulary != nil:
		return "resultVocabulary"
	case pred.Run != nil:
		return "run"
	case pred.ChecklistVersion != "":
		return "checklistVersion"
	}
	for _, p := range slices.Sorted(maps.Keys(pred.Phases)) {
		switch s := pred.Phases[p]; {
		case s.State != "":
			return phaseField(p, "state")
		case s.Expected != nil:
			return phaseField(p, "expected")
		case s.Results != nil:
			return phaseField(p, "results")
		}
	}
	return ""
}

// checkOutcome requires the fields schema 1.2.0 added.
func checkOutcome(pred *attestation.Predicate) error {
	missing := func(field string) error {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"predicate schemaVersion %s is missing %s, required since 1.2.0: %s",
			pred.SchemaVersion, field, resignHint))
	}
	switch {
	case pred.ResultVocabulary == nil:
		return missing("resultVocabulary")
	case !slices.Contains(knownResultVocabularies, *pred.ResultVocabulary):
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unknown resultVocabulary %d: verify with a newer aicr", *pred.ResultVocabulary))
	case pred.Run == nil:
		return missing("run")
	case pred.Run.Phases == nil:
		return missing("run.phases")
	case pred.Run.Verdict == "":
		return missing("run.verdict")
	}

	seen := make(map[attestation.Phase]bool, len(pred.Run.Phases))
	for _, p := range pred.Run.Phases {
		if !slices.Contains(attestation.AllPhases, p) {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("run.phases names unknown phase %q", p))
		}
		if seen[p] {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("run.phases names phase %q more than once", p))
		}
		seen[p] = true

		s, ok := pred.Phases[p]
		if !ok {
			continue
		}
		switch {
		case s.State == "":
			return missing("phases." + string(p) + ".state")
		case s.Expected == nil:
			return missing("phases." + string(p) + ".expected")
		case s.Results == nil:
			return missing("phases." + string(p) + ".results")
		}
	}
	return nil
}
