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

package upgrade

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// crdOwnersFindingsReport is a check that found two CRDs the target's release
// cannot adopt: one another release owns, one nothing Helm recognizes owns.
func crdOwnersFindingsReport(t *testing.T) *Report {
	t.Helper()
	return NewReport(nil, ReportOptions{
		From:     "cluster",
		To:       "./bundles-v0.18.0",
		Deployer: "helm",
		AtRisk:   &AtRiskReport{Scanned: true},
		CRDOwners: &CRDOwnersReport{
			Checked:   true,
			Expected:  10,
			Installed: 2,
			Findings: []CRDOwnerFinding{
				{Name: "gateways.gateway.networking.k8s.io", Component: "gateway-api-crds",
					Release: "gateway-api-crds", Namespace: "gateway-api-system",
					LiveRelease: "agentgateway-crds-post", LiveNamespace: "agentgateway-system"},
				{Name: "httproutes.gateway.networking.k8s.io", Component: "gateway-api-crds",
					Release: "gateway-api-crds", Namespace: "gateway-api-system"},
			},
		},
	})
}

func crdOwnersCleanReport(t *testing.T) *Report {
	t.Helper()
	return NewReport(nil, ReportOptions{
		From:      "cluster",
		To:        "./bundles-v0.18.0",
		Deployer:  "flux",
		AtRisk:    &AtRiskReport{Scanned: true},
		CRDOwners: &CRDOwnersReport{Checked: true, Expected: 10, Installed: 10},
	})
}

// crdOwnersPartialReport is a check that compared some releases and could not
// read two others: its finding stands, and the section must not read clean.
func crdOwnersPartialReport(t *testing.T) *Report {
	t.Helper()
	return NewReport(nil, ReportOptions{
		From:     "cluster",
		To:       "./bundles-v0.18.0",
		Deployer: "flux",
		AtRisk:   &AtRiskReport{Scanned: true},
		CRDOwners: &CRDOwnersReport{
			Reason:    CRDOwnersPartial,
			Expected:  3,
			Installed: 1,
			Findings: []CRDOwnerFinding{
				{Name: "gateways.gateway.networking.k8s.io", Component: "gateway-api-crds",
					Release: "gateway-api-system-gateway-api-crds", Namespace: "gateway-api-system",
					LiveRelease: "agentgateway-system-agentgateway-crds-post", LiveNamespace: "agentgateway-system"},
			},
			Unchecked: []CRDOwnersGap{
				{Component: "dynamo-platform", Release: "dynamo-system-dynamo-platform-post",
					Namespace: "dynamo-system", Reason: "release dynamo-platform-post takes values through spec.valuesFrom"},
				{Component: "loose", Reason: "component loose sets no namespace"},
			},
		},
	})
}

// crdOwnersPartialCleanReport compared every release it could read and found
// nothing, which is still not a clean answer.
func crdOwnersPartialCleanReport(t *testing.T) *Report {
	t.Helper()
	report := crdOwnersPartialReport(t)
	report.CRDOwners.Findings = nil
	report.CRDOwners.Unchecked = report.CRDOwners.Unchecked[:1]

	return report
}

// crdOwnersConflictReport is a target that installs one CRD from two releases
// beside one ordinary finding.
func crdOwnersConflictReport(t *testing.T) *Report {
	t.Helper()
	return NewReport(nil, ReportOptions{
		From:     "cluster",
		To:       "recipe.yaml",
		Deployer: "helm",
		AtRisk:   &AtRiskReport{Scanned: true},
		CRDOwners: &CRDOwnersReport{
			Reason:    CRDOwnersConflicting,
			Expected:  1,
			Installed: 1,
			Findings: []CRDOwnerFinding{
				{Name: "httproutes.gateway.networking.k8s.io", Component: "gateway-api-crds",
					Release: "gateway-api-crds", Namespace: "gateway-api-system",
					LiveRelease: "old", LiveNamespace: "old-system"},
			},
			Conflicts: []CRDOwnerConflict{{Name: "gateways.gateway.networking.k8s.io", InstalledFrom: []CRDOwnerRelease{
				{Component: "gateway-api-crds", Release: "gateway-api-crds", Namespace: "gateway-api-system"},
				{Component: "agentgateway-crds", Release: "agentgateway-crds-post", Namespace: "agentgateway-system"},
			}}},
		},
	})
}

// crdOwnersConflictOnlyReport is a conflict beside CRDs that are all clean,
// which still must not read clean.
func crdOwnersConflictOnlyReport(t *testing.T) *Report {
	t.Helper()
	report := crdOwnersConflictReport(t)
	report.CRDOwners.Findings = nil

	return report
}

// crdOwnersPartialConflictReport has both a release it could not read and a
// conflict among the others.
func crdOwnersPartialConflictReport(t *testing.T) *Report {
	t.Helper()
	report := crdOwnersConflictReport(t)
	report.CRDOwners.Reason = CRDOwnersPartial
	report.CRDOwners.Findings = nil
	report.CRDOwners.Unchecked = []CRDOwnersGap{{Component: "loose", Reason: "component loose sets no namespace"}}

	return report
}

// crdOwnersNotCheckedReport is a run that scanned the cluster and still could
// not make this check, which the section has to say for itself.
func crdOwnersNotCheckedReport(t *testing.T) *Report {
	t.Helper()
	return NewReport(nil, ReportOptions{
		From:      "cluster",
		To:        "./bundles-v0.18.0",
		Deployer:  "argocd",
		AtRisk:    &AtRiskReport{Scanned: true},
		CRDOwners: &CRDOwnersReport{Reason: CRDOwnersNoHelmRelease},
	})
}

// The section is serialized on every run for the reason the at-risk section
// is: a missing one reads as a check that passed.
func TestCRDOwnersSectionIsAlwaysSerialized(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		report     *Report
		wantJSON   []string
		rejectJSON []string
		wantYAML   []string
	}{
		{
			name:     "no cluster access requested",
			report:   NewReport(nil, ReportOptions{}),
			wantJSON: []string{`"crdOwners"`, `"checked": false`, `"reason": "` + NotScannedOffline + `"`},
			wantYAML: []string{"crdOwners:", "checked: false", "reason: " + NotScannedOffline},
		},
		{
			name:       "checked and clean",
			report:     crdOwnersCleanReport(t),
			wantJSON:   []string{`"crdOwners"`, `"checked": true`, `"expected": 10`, `"installed": 10`},
			rejectJSON: []string{`"liveRelease"`},
			wantYAML:   []string{"crdOwners:", "checked: true", "installed: 10"},
		},
		{
			name:     "a zero section still renders",
			report:   &Report{},
			wantJSON: []string{`"crdOwners"`, `"checked": false`},
			wantYAML: []string{"crdOwners:", "checked: false"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotJSON, err := json.MarshalIndent(tt.report, "", "  ")
			if err != nil {
				t.Fatalf("marshal JSON: %v", err)
			}
			at := strings.Index(string(gotJSON), `"crdOwners"`)
			if at < 0 {
				t.Fatalf("JSON has no crdOwners section:\n%s", gotJSON)
			}
			section := string(gotJSON[at:])
			for _, want := range tt.wantJSON {
				if !strings.Contains(section, want) {
					t.Errorf("JSON crdOwners section does not contain %s:\n%s", want, section)
				}
			}
			for _, reject := range tt.rejectJSON {
				if strings.Contains(section, reject) {
					t.Errorf("JSON crdOwners section contains %s:\n%s", reject, section)
				}
			}
			gotYAML, err := yaml.Marshal(tt.report)
			if err != nil {
				t.Fatalf("marshal YAML: %v", err)
			}
			for _, want := range tt.wantYAML {
				if !strings.Contains(string(gotYAML), want) {
					t.Errorf("YAML does not contain %q:\n%s", want, gotYAML)
				}
			}
		})
	}
}

func TestNewReportCopiesCRDOwners(t *testing.T) {
	t.Parallel()

	given := &CRDOwnersReport{Checked: true, Expected: 1, Installed: 1,
		Findings:  []CRDOwnerFinding{{Name: "widgets.example.io", Component: "a", Release: "a", Namespace: "a-system"}},
		Unchecked: []CRDOwnersGap{{Component: "b", Reason: "unknown"}},
		Conflicts: []CRDOwnerConflict{{Name: "gadgets.example.io",
			InstalledFrom: []CRDOwnerRelease{{Component: "c", Release: "c", Namespace: "c-system"}}}},
	}
	report := NewReport(nil, ReportOptions{CRDOwners: given})
	given.Findings[0].Name = "changed"
	given.Unchecked[0].Component = "changed"
	given.Conflicts[0].InstalledFrom[0].Release = "changed"
	if got := report.CRDOwners.Findings[0].Name; got != "widgets.example.io" {
		t.Errorf("report finding = %q, want the report to own its findings", got)
	}
	if got := report.CRDOwners.Unchecked[0].Component; got != "b" {
		t.Errorf("report gap = %q, want the report to own its gaps", got)
	}
	if got := report.CRDOwners.Conflicts[0].InstalledFrom[0].Release; got != "c" {
		t.Errorf("report conflict release = %q, want the report to own its conflicts", got)
	}
}

// TestWriteCRDOwnersEscapesControlCharacters pins that no field of a finding
// can emit a control byte into the table. LiveRelease and LiveNamespace come
// from CRD annotations anyone with CRD write access sets, and a newline or an
// ANSI sequence there could forge a row or hide one.
func TestWriteCRDOwnersEscapesControlCharacters(t *testing.T) {
	t.Parallel()

	const hostile = "a\nb\x1b[31m"
	report := NewReport(nil, ReportOptions{
		From: "cluster", To: "./bundle", Deployer: "helm",
		AtRisk: &AtRiskReport{Scanned: true},
		CRDOwners: &CRDOwnersReport{Reason: CRDOwnersPartial, Expected: 1, Installed: 1,
			Findings: []CRDOwnerFinding{{
				Name: hostile, Component: hostile, Release: hostile, Namespace: hostile,
				LiveRelease: hostile, LiveNamespace: hostile,
			}},
			Unchecked: []CRDOwnersGap{{Component: hostile, Release: hostile, Namespace: hostile, Reason: hostile}},
			Conflicts: []CRDOwnerConflict{{Name: hostile, InstalledFrom: []CRDOwnerRelease{
				{Component: hostile, Release: hostile, Namespace: hostile},
				{Component: hostile, Release: hostile, Namespace: hostile},
			}}},
		},
	})

	var sb strings.Builder
	if err := WriteTable(&sb, report); err != nil {
		t.Fatalf("WriteTable() error = %v", err)
	}
	got := sb.String()
	if strings.ContainsRune(got, 0x1b) {
		t.Errorf("ESC survived into the table:\n%s", got)
	}
	if strings.Contains(got, "\nb") {
		t.Errorf("an injected newline started a line:\n%s", got)
	}
	// Six finding cells carry the field (component, CRD, and both halves of two
	// releases), seven conflict cells (the CRD once, then a component and both
	// halves of a release per row), and four in the gap's line.
	if n := strings.Count(got, `a\nb\x1b[31m`); n != 17 {
		t.Errorf("escaped field rendered %d times, want 17:\n%s", n, got)
	}
}

// A gap names its release as the tables do, and says the release is unknown
// when it has neither a release nor a namespace, as a flux component with no
// namespace has.
func TestWriteCRDOwnersNamesAGapsRelease(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		gap  CRDOwnersGap
		want string
	}{
		{"release and namespace", CRDOwnersGap{Component: "c", Release: "r", Namespace: "ns", Reason: "why"},
			"c, ns/r: why"},
		{"release only", CRDOwnersGap{Component: "c", Release: "r", Reason: "why"}, "c, -/r: why"},
		{"neither", CRDOwnersGap{Component: "c", Reason: "why"}, "c, release unknown: why"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			report := NewReport(nil, ReportOptions{
				From: "cluster", To: "./bundle", Deployer: "helm",
				AtRisk:    &AtRiskReport{Scanned: true},
				CRDOwners: &CRDOwnersReport{Reason: CRDOwnersPartial, Unchecked: []CRDOwnersGap{tt.gap}},
			})
			var sb strings.Builder
			if err := WriteTable(&sb, report); err != nil {
				t.Fatalf("WriteTable() error = %v", err)
			}
			if !strings.Contains(sb.String(), "    "+tt.want+"\n") {
				t.Errorf("table does not list the gap as %q:\n%s", tt.want, sb.String())
			}
		})
	}
}

// TestWriteCRDOwnersPropagatesWriteFailure is the at-risk table's test for this
// one: the rows go through their own tabwriter, so a failed Flush loses them
// while the section's other writes may still succeed.
func TestWriteCRDOwnersPropagatesWriteFailure(t *testing.T) {
	t.Parallel()

	report := crdOwnersFindingsReport(t)
	err := writeCRDOwners(failingWriter{}, &errWriter{w: io.Discard}, &report.CRDOwners)
	if err == nil {
		t.Fatal("writeCRDOwners on a failing writer returned nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInternal {
		t.Errorf("error = %v, want ErrCodeInternal", err)
	}
}
