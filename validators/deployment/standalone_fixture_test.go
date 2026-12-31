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

package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	k8sfake "k8s.io/client-go/kubernetes/fake"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/derive"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// fixtureAttachmentContext builds the standalone fixture's EKS training
// recipe, derives the attachment check's input from the fixture as aicr
// validate does, and returns the context the check's Job would run with.
func fixtureAttachmentContext(t *testing.T, client *k8sfake.Clientset) *validators.Context {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "tests", "fixtures", "standalone-catalog"))
	if err != nil {
		t.Fatal(err)
	}
	dp, err := recipe.NewLayeredDataProvider(t.Context(), recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	goCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	criteria := recipe.NewCriteria()
	criteria.Service = recipe.CriteriaServiceEKS
	criteria.Intent = recipe.CriteriaIntentTraining
	rec, err := recipe.NewBuilder(recipe.WithDataProvider(dp)).BuildFromCriteria(goCtx, criteria)
	if err != nil {
		t.Fatalf("build the fixture recipe: %v", err)
	}
	networks, err := derive.SecondaryNetworks(goCtx, dp, rec.ComponentRefs)
	if err != nil {
		t.Fatalf("derive the fixture's secondary networks: %v", err)
	}
	return &validators.Context{
		Ctx:       goCtx,
		Clientset: client,
		ValidationInput: &v1.ValidationInput{
			ComponentRefs: rec.ComponentRefs,
			InputVersion:  v1.ValidationInputVersion,
			Catalog:       &v1.CatalogInputs{SecondaryNetworks: networks},
		},
	}
}

// The check's verdict on a standalone catalog kept outside the repository
// depends on that catalog's own network: it probes the fixture-only NAD and
// judges the attached address against the fixture's subnet, so an address
// the fixture's IPAM does not cover fails.
func TestSecondaryNetworkAttachmentJudgesTheStandaloneFixtureNetwork(t *testing.T) {
	tests := []struct {
		name    string
		ip      string
		wantErr string
	}{
		{"address in the fixture's subnet", "10.77.0.12", ""},
		{"address outside the fixture's subnet", "10.1.0.12", "outside the declared range(s) [10.77.0.0/24]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newAttachmentCluster(t, attachedStatus(tt.ip), attachmentNode("gpu-a", map[string]int64{testMlnxNICs: 4}))
			ctx := fixtureAttachmentContext(t, cluster.client)
			_, err := captureExtras(t, func() error { return runSecondaryNetworkAttachment(ctx, cluster.config(testAttachmentConfig)) })
			if tt.wantErr == "" && err != nil {
				t.Fatalf("runSecondaryNetworkAttachment() error = %v, want pass", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("runSecondaryNetworkAttachment() error = %v, want it to contain %q", err, tt.wantErr)
			}
			probes := cluster.createdProbes()
			if len(probes) != 1 {
				t.Fatalf("created %d probes, want 1", len(probes))
			}
			if got := probes[0].Annotations[multusNetworksAnnotation]; got != "site-networks/fixture-rdma-net" {
				t.Errorf("probe requests network %q, want the fixture's site-networks/fixture-rdma-net", got)
			}
		})
	}
}
