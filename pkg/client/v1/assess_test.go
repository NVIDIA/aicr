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

package aicr_test

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"aicr.run/pkg/assess"
	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

const assessScanJSON = `{"matches": [{"vulnerability": {"id": "CVE-2026-1", "severity": "High",
  "fix": {"state": "fixed", "versions": ["1.2.4"]}}, "artifact": {"name": "libx", "version": "1.2.3"}}],
  "source": {"type": "image", "target": {"userInput": "registry.example/app:v1",
  "repoDigests": ["registry.example/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"],
  "architecture": "amd64", "os": "linux"}},
  "descriptor": {"name": "grype", "version": "0.124.0"}}`

func TestReadGrypeScan(t *testing.T) {
	scan, err := aicr.ReadGrypeScan("app.json", strings.NewReader(assessScanJSON))
	if err != nil {
		t.Fatalf("ReadGrypeScan: %v", err)
	}
	if scan.Platform != "linux/amd64" || len(scan.Findings) != 1 || scan.Counts["High"] != 1 {
		t.Errorf("scan = %+v, want one High finding on linux/amd64", scan)
	}
	if _, err = aicr.ReadGrypeScan("bad.json", strings.NewReader("{")); errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want invalid request", err)
	}
}

func TestClientAssess(t *testing.T) {
	c := newSnapshotCriteriaClient(t)
	empty := aicr.WrapResolved(&recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{}})

	got, err := c.Assess(context.Background(), empty, aicr.WithAssessOffline(), aicr.WithAssessPlatforms("linux/amd64"))
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	header := got.Kind == assess.Kind && got.APIVersion == assess.APIVersion
	if !header || !got.Offline || got.PlatformSource != assess.PlatformSourceOverride || !got.Coverage.Complete() {
		t.Errorf("assessment = %+v, want an offline, complete ImageAssessment with overridden platforms", got)
	}

	scan, err := aicr.ReadGrypeScan("app.json", strings.NewReader(assessScanJSON))
	if err != nil {
		t.Fatalf("ReadGrypeScan: %v", err)
	}
	got, err = c.Assess(context.Background(), empty, aicr.WithAssessOffline(), aicr.WithAssessScans(scan))
	if err != nil {
		t.Fatalf("Assess with scans: %v", err)
	}
	if got.Coverage.Scans != 1 || len(got.UnmatchedScans) != 1 || !got.Coverage.Complete() {
		t.Errorf("coverage = %+v, want the scan read, unmatched, and coverage still complete", got.Coverage)
	}
}

func TestClientAssessMinSeverity(t *testing.T) {
	c := newSnapshotCriteriaClient(t)
	empty := aicr.WrapResolved(&recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{}})
	got, err := c.Assess(context.Background(), empty, aicr.WithAssessOffline(), aicr.WithAssessMinSeverity("high"))
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	if got.MinSeverity != "High" {
		t.Errorf("minSeverity = %q, want High", got.MinSeverity)
	}
	if got, err = c.Assess(context.Background(), empty, aicr.WithAssessOffline()); err != nil || got.MinSeverity != "" {
		t.Errorf("without the option minSeverity = %q, err %v; want every finding listed", got.MinSeverity, err)
	}
	_, err = c.Assess(context.Background(), empty, aicr.WithAssessOffline(), aicr.WithAssessMinSeverity("severe"))
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want invalid request", err)
	}
}

func TestClientAssessRejects(t *testing.T) {
	c := newSnapshotCriteriaClient(t)
	empty := aicr.WrapResolved(&recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{}})
	tests := []struct {
		name string
		call func() error
	}{
		{"nil recipe", func() error { _, err := c.Assess(context.Background(), nil); return err }},
		{"nil context", func() error {
			_, err := c.Assess(nil, empty) //nolint:staticcheck // the nil context is the case under test
			return err
		}},
		{"nil client", func() error { _, err := (*aicr.Client)(nil).Assess(context.Background(), empty); return err }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want invalid request", err)
			}
		})
	}
}

func TestReadImageAssessmentAndReuseDigests(t *testing.T) {
	c := newSnapshotCriteriaClient(t)
	empty := aicr.WrapResolved(&recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{}})
	prior, err := c.Assess(context.Background(), empty, aicr.WithAssessOffline())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	doc, err := json.Marshal(prior)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	read, err := aicr.ReadImageAssessment("inventory.json", bytes.NewReader(doc))
	if err != nil {
		t.Fatalf("ReadImageAssessment: %v", err)
	}
	if _, err = c.Assess(context.Background(), empty, aicr.WithAssessOffline(), aicr.WithAssessDigestsFrom(read)); err != nil {
		t.Errorf("Assess reusing its own report: %v", err)
	}

	read.Criteria = "service=other"
	_, err = c.Assess(context.Background(), empty, aicr.WithAssessOffline(), aicr.WithAssessDigestsFrom(read))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `"service=other"`)

	_, err = aicr.ReadImageAssessment("bad.json", strings.NewReader(`{"kind": "ImageAssessment"}`))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `apiVersion ""`)
}
