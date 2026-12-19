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

package v1

import (
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestCatalogInputVersion(t *testing.T) {
	const check = "input-version-test-check"
	if version, ok := CatalogInputVersion(check); ok {
		t.Fatalf("CatalogInputVersion(%q) = %d, true before it is listed", check, version)
	}

	restore := SetCatalogInputVersionForTesting(check, 2)
	if version, ok := CatalogInputVersion(check); !ok || version != 2 {
		t.Errorf("CatalogInputVersion(%q) = %d, %v; want 2, true", check, version, ok)
	}
	restoreInner := SetCatalogInputVersionForTesting(check, 3)
	restoreInner()
	if version, _ := CatalogInputVersion(check); version != 2 {
		t.Errorf("after restoring an override, version = %d, want 2", version)
	}
	restore()
	if _, ok := CatalogInputVersion(check); ok {
		t.Errorf("CatalogInputVersion(%q) is still listed after restore", check)
	}
}

// The checks that read CatalogInputs are listed at the version that added
// them. A missing or misspelled entry would credit an older image's verdict.
func TestCatalogInputVersionsListTheCatalogChecks(t *testing.T) {
	for check, want := range map[string]int{
		"nccl-all-reduce-bw":                2,
		"nccl-all-reduce-bw-net":            2,
		"nccl-all-reduce-bw-nvls":           2,
		ExpectedResourcesCheckName:          2,
		SecondaryNetworkAttachmentCheckName: 3,
		InferenceGatewayCheckName:           4,
		InferencePerfCheckName:              4,
	} {
		if version, ok := CatalogInputVersion(check); !ok || version != want {
			t.Errorf("CatalogInputVersion(%q) = %d, %v; want %d, true", check, version, ok, want)
		}
	}
}

// Every listed check must name a version this build can write, or its
// verdict could never be credited with a layered or standalone catalog.
func TestCatalogInputVersionsAreWritable(t *testing.T) {
	for check, version := range catalogInputVersions {
		if version < 1 || version > ValidationInputVersion {
			t.Errorf("check %q needs input version %d, outside 1..%d", check, version, ValidationInputVersion)
		}
	}
}

func TestRequireCatalogInputs(t *testing.T) {
	inputs := &CatalogInputs{KubeflowTrainerVersion: "2.4.0"}
	const tooOld, notDerived = "this check needs version 2", "the caller must derive it"
	tests := []struct {
		name    string
		input   *ValidationInput
		needs   int
		wantErr string
	}{
		{name: "input at the needed version", input: &ValidationInput{InputVersion: 2, Catalog: inputs}, needs: 2},
		{name: "input at a later version", input: &ValidationInput{InputVersion: 3, Catalog: inputs}, needs: 2},
		{name: "input from an older caller", input: &ValidationInput{InputVersion: 1, Catalog: inputs}, needs: 2, wantErr: tooOld},
		{name: "input without a version", input: &ValidationInput{Catalog: inputs}, needs: 2, wantErr: tooOld},
		// A caller that writes the input without deriving has the current
		// version, so the message must not tell it to change releases.
		{name: "input without catalog inputs", input: &ValidationInput{InputVersion: 2}, needs: 2, wantErr: notDerived},
		{name: "no input", needs: 2, wantErr: tooOld},
		{name: "no input and no version needed", needs: 0, wantErr: "this check needs version 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RequireCatalogInputs(tt.input, tt.needs)
			if tt.wantErr != "" {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if got != nil {
					t.Errorf("RequireCatalogInputs() = %+v with an error, want nil", got)
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want it to say %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != inputs {
				t.Errorf("RequireCatalogInputs() = %+v, %v; want the input's catalog inputs", got, err)
			}
		})
	}
}
