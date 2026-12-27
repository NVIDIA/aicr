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

//go:build ignore

// gen.go writes the evidence bundles the catalog-evidence-kms-ministack suite
// signs, publishes and indexes, for a recipe the suite resolved from the
// partner catalog. Each is an unsigned recipe-evidence bundle that
// attestation.Emit builds, as `aicr validate --emit-attestation` would, from
// CTRF reports holding one result for each check the recipe declares. Emit
// classifies the run and stamps the outcome into every report, so the
// predicate, the manifest and the reports agree and survive the verifier's
// recount.
//
//	go run ./tests/chainsaw/signing/catalog-evidence-kms-ministack/testdata/gen.go \
//	    -recipe recipe.yaml -out bundles
//
// It writes bundles/<name>/summary-bundle for each name below. The recipe must
// declare the deployment and conformance phases, and no other.
//
//	good           every declared check passed: verdict demonstrated
//	withheld       the first conformance check was skipped by name: verdict incomplete
//	observed       every declared check passed as an observation only: verdict observed
//	missing-phase  only the deployment phase ran, so conformance is absent
//
// It lives under testdata/ so Go tooling and the license-header check skip it.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
)

// aicrVersion is stamped into each predicate and report.
const aicrVersion = "0.0.0-catalog-evidence"

// maxRecipeBytes bounds the recipe read.
const maxRecipeBytes = 4 << 20

// variant is one bundle: the phases its run requested, and how each declared
// check of those phases reported.
type variant struct {
	name   string
	phases []validator.Phase
	// withhold names the phase whose first declared check was skipped by name.
	withhold validator.Phase
	// observed marks every pass as an observation only.
	observed bool
}

var declaredPhases = []validator.Phase{validator.PhaseDeployment, validator.PhaseConformance}

var variants = []variant{
	{name: "good", phases: declaredPhases},
	{name: "withheld", phases: declaredPhases, withhold: validator.PhaseConformance},
	{name: "observed", phases: declaredPhases, observed: true},
	{name: "missing-phase", phases: []validator.Phase{validator.PhaseDeployment}},
}

func main() {
	recipePath := flag.String("recipe", "", "the resolved recipe.yaml the bundles are evidence for")
	out := flag.String("out", "", "directory to write <name>/summary-bundle into; must not exist")
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := run(ctx, *recipePath, *out); err != nil {
		fmt.Fprintln(os.Stderr, "gen:", err)
		os.Exit(errors.ExitCodeFromError(err))
	}
}

func run(ctx context.Context, recipePath, out string) error {
	if recipePath == "" || out == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "usage: gen.go -recipe <recipe.yaml> -out <dir>")
	}
	rec, err := readRecipe(recipePath)
	if err != nil {
		return err
	}
	checks, err := declaredChecks(rec)
	if err != nil {
		return err
	}
	validators, err := catalog.LoadWithDataProvider(ctx, nil, aicrVersion, "")
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "load the validator catalog")
	}
	if err = os.Mkdir(out, 0o755); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "create "+out, err)
	}
	// A fixed BOM keeps Emit from rendering the recipe's charts to build one.
	bom := filepath.Join(out, "bom.cdx.json")
	if err = os.WriteFile(bom, []byte(`{"bomFormat":"CycloneDX","specVersion":"1.6","version":1}`), 0o600); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write "+bom, err)
	}

	for _, v := range variants {
		dir := filepath.Join(out, v.name)
		res, emitErr := attestation.Emit(ctx, attestation.EmitOptions{
			OutDir:       dir,
			BOMPath:      bom,
			Recipe:       rec,
			Snapshot:     &snapshotter.Snapshot{},
			PhaseResults: v.results(checks),
			Phases:       v.phases,
			Catalog:      validators,
			AICRVersion:  aicrVersion,
		})
		if emitErr != nil {
			return errors.PropagateOrWrap(emitErr, errors.ErrCodeInternal, "emit bundle "+v.name)
		}
		// `aicr evidence publish` writes the pointer for the pushed bundle.
		if err = os.Remove(res.PointerPath); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "remove the local pointer of bundle "+v.name, err)
		}
		fmt.Printf("%s\t%s\n", v.name, res.Bundle.SummaryDir)
	}
	if err = os.Remove(bom); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "remove "+bom, err)
	}
	return nil
}

func readRecipe(path string) (*recipe.RecipeResult, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "open "+path, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRecipeBytes+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "read "+path, err)
	}
	if len(data) > maxRecipeBytes {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("%s exceeds %d bytes", path, maxRecipeBytes))
	}
	rec, err := recipe.DecodeRecipeResult(data, serializer.FormatYAML)
	if err != nil {
		return nil, errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "decode "+path)
	}
	return rec, nil
}

// declaredChecks returns the checks rec declares for each phase, and refuses a
// recipe whose declared phases are not exactly deployment and conformance.
func declaredChecks(rec *recipe.RecipeResult) (map[validator.Phase][]string, error) {
	got := validator.DeclaredPhases(rec.Validation)
	want := []string{string(validator.PhaseDeployment), string(validator.PhaseConformance)}
	if !slices.Equal(got, want) {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("the recipe declares phases %v, want %v", got, want))
	}
	checks := map[validator.Phase][]string{
		validator.PhaseDeployment:  rec.Validation.Deployment.Checks,
		validator.PhaseConformance: rec.Validation.Conformance.Checks,
	}
	for p, names := range checks {
		if len(names) == 0 {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("the recipe declares no %s checks", p))
		}
	}
	return checks, nil
}

// results returns one phase result for each phase v requested, with a CTRF
// report holding a result for every check the phase declares.
func (v variant) results(checks map[validator.Phase][]string) []*validator.PhaseResult {
	results := make([]*validator.PhaseResult, 0, len(v.phases))
	for _, p := range v.phases {
		b := ctrf.NewBuilder("aicr", aicrVersion, string(p))
		for i, name := range checks[p] {
			if p == v.withhold && i == 0 {
				b.AddSkippedWithExtra(name, string(p), "named in --skip-checks",
					map[string]string{ctrf.ExtraKeySkipReason: ctrf.SkipReasonWithheld})
				continue
			}
			var extra map[string]string
			if v.observed {
				extra = map[string]string{ctrf.ExtraKeyObservationOnly: ctrf.ExtraValueTrue}
			}
			b.AddResult(&ctrf.ValidatorResult{Name: name, Phase: string(p), ExitCode: 0, Extra: extra})
		}
		results = append(results, &validator.PhaseResult{Phase: p, Status: ctrf.StatusPassed, Report: b.Build()})
	}
	return results
}
