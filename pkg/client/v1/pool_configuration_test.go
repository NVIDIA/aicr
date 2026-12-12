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

package aicr

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func TestValidateStateRejectsPoolConfiguration(t *testing.T) {
	client := newClientForBundleTest(t)
	rec := newRecipeResultForBundleTest(client, []recipe.ComponentRef{
		{Name: "gpu-operator", Overrides: map[string]any{"poolConfiguration": map[string]any{}}},
	}, []ComponentRef{{Name: "gpu-operator", Kind: "Helm"}})

	if err := client.PreflightSkipChecks(t.Context(), rec); err == nil || !strings.Contains(err.Error(), "multi-pool validation is not yet supported") {
		t.Fatalf("pool recipe passed early client preflight: %v", err)
	}
	for _, snap := range []*Snapshot{nil, {}} {
		results, err := client.ValidateState(t.Context(), rec, snap, WithValidationNoCluster(true))
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if !strings.Contains(err.Error(), "multi-pool validation is not yet supported") {
			t.Fatal(err)
		}
		if results != nil {
			t.Fatal("unsupported recipe produced validation results")
		}
	}
}

func TestCollectCNCFEvidenceRejectsPoolConfigurationBeforeSnapshot(t *testing.T) {
	client := newClientForBundleTest(t)
	rec := newRecipeResultForBundleTest(client, []recipe.ComponentRef{
		{Name: "gpu-operator", Overrides: map[string]any{"poolConfiguration": map[string]any{}}},
	}, []ComponentRef{{Name: "gpu-operator", Kind: "Helm"}})
	dir := t.TempDir()
	output := filepath.Join(dir, "evidence")
	// A regressed guard must fail locally, never discover a real cluster.
	err := client.CollectCNCFEvidence(t.Context(), rec, CNCFCollectOptions{
		Dir:        output,
		Kubeconfig: filepath.Join(dir, "missing-kubeconfig"),
	})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "multi-pool validation is not yet supported")
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("unsupported recipe created evidence output: %v", err)
	}
}
