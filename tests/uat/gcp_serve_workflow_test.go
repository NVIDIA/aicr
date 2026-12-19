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

package uat

import (
	"strings"
	"testing"

	"aicr.run/pkg/uatbroker"
)

func TestGCPInferenceServeRequiresAIBOM(t *testing.T) {
	registry, err := uatbroker.LoadRegistryFile(registryFile)
	if err != nil {
		t.Fatalf("load reservation registry: %v", err)
	}
	reservation, err := registry.Lookup("gcp-h100")
	if err != nil {
		t.Fatalf("look up GCP H100 reservation: %v", err)
	}

	workflow := decodeWorkflow(t, "uat-gcp.yaml")
	job, ok := workflow.Jobs["uat-gcp"]
	if !ok {
		t.Fatal("uat-gcp.yaml has no uat-gcp job")
	}
	serve := uniqueStepWithID(t, job.Steps, "serve")
	want := "${{ inputs.test_config_dir == '" + reservation.TestConfigDir + "' }}"
	if got := strings.TrimSpace(serve.Env["SERVE_REQUIRE_AIBOM"]); got != want {
		t.Errorf("GCP serve step SERVE_REQUIRE_AIBOM = %q, want %q for gcp-h100", got, want)
	}
}
