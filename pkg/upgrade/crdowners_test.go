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
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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
		Findings: []CRDOwnerFinding{{Name: "widgets.example.io", Component: "a", Release: "a", Namespace: "a-system"}}}
	report := NewReport(nil, ReportOptions{CRDOwners: given})
	given.Findings[0].Name = "changed"
	if got := report.CRDOwners.Findings[0].Name; got != "widgets.example.io" {
		t.Errorf("report finding = %q, want the report to own its findings", got)
	}
}
