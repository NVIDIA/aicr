// SPDX-License-Identifier: Apache-2.0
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

package recipe

import (
	"context"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/recipe/providertest"
)

func TestWorkloadMapRegisteredWithoutStockAdoption(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	component := registry.Get("workload-map")
	if component == nil || component.Helm.DefaultVersion == "" {
		t.Fatal("workload-map must have a pinned chart")
	}
	if component.OwnsCRDs {
		t.Error("Karta CRD ownership is shared with Run:ai")
	}
	for _, path := range stockFilesReferencing(t, "workload-map") {
		t.Errorf("stock file %s selects workload-map", path)
	}
}

func TestWorkloadMapExternalOverlay(t *testing.T) {
	ctx := context.Background()
	const path = "overlays/h100-kind-inference-dynamo.yaml"
	data, err := defaultEmbeddedProvider.ReadFile(ctx, path)
	if err != nil {
		t.Fatalf("read stock leaf: %v", err)
	}
	var overlay RecipeMetadata
	if parseErr := yaml.Unmarshal(data, &overlay); parseErr != nil {
		t.Fatalf("parse leaf: %v", parseErr)
	}
	stock, err := loadMetadataStore(ctx)
	if err != nil {
		t.Fatalf("load stock catalog: %v", err)
	}
	baseline, err := stock.BuildRecipeResult(ctx, overlay.Spec.Criteria)
	if err != nil {
		t.Fatalf("resolve stock leaf: %v", err)
	}
	if baseline.GetComponentRef("workload-map") != nil {
		t.Fatal("stock leaf selects workload-map")
	}
	overlay = RecipeMetadata{
		Kind:       RecipeMetadataKind,
		APIVersion: RecipeMetadataAPIVersion,
		Spec: RecipeMetadataSpec{
			Base:     overlay.Metadata.Name,
			Criteria: overlay.Spec.Criteria,
			ComponentRefs: []ComponentRef{{
				Name: "workload-map", Type: ComponentTypeHelm,
				ValuesFile:     "components/workload-map/values.yaml",
				DependencyRefs: []string{"prometheus-operator-crds"},
			}},
		},
	}
	overlay.Metadata.Name = "local-dynamo"
	data, err = yaml.Marshal(overlay)
	if err != nil {
		t.Fatalf("marshal opt-in leaf: %v", err)
	}
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":              []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents: []\n"),
		"overlays/local-dynamo.yaml": data,
	})
	provider, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: dir})
	if err != nil {
		t.Fatalf("layer external catalog: %v", err)
	}
	store, err := LoadMetadataStoreFor(ctx, provider)
	if err != nil {
		t.Fatalf("load opt-in catalog: %v", err)
	}
	result, err := store.BuildRecipeResult(ctx, overlay.Spec.Criteria)
	if err != nil {
		t.Fatalf("resolve opt-in leaf: %v", err)
	}
	if len(result.ComponentRefs) != len(baseline.ComponentRefs)+1 {
		t.Fatalf("component count changed from %d to %d", len(baseline.ComponentRefs), len(result.ComponentRefs))
	}
	for _, ref := range baseline.ComponentRefs {
		if result.GetComponentRef(ref.Name) == nil {
			t.Errorf("lost existing component %s", ref.Name)
		}
	}
	ref := result.GetComponentRef("workload-map")
	if ref == nil || ref.Version == "" || ref.Chart != "karta" || ref.Namespace != "karta-system" {
		t.Fatalf("unexpected workload-map ref: %+v", ref)
	}
	crds := slices.Index(result.DeploymentOrder, "prometheus-operator-crds")
	exporter := slices.Index(result.DeploymentOrder, "workload-map")
	if crds < 0 || exporter <= crds {
		t.Fatalf("invalid dependency order: %v", result.DeploymentOrder)
	}
	values, err := result.GetValuesForComponentWithContext(ctx, "workload-map")
	if err != nil {
		t.Fatalf("resolve exporter values: %v", err)
	}
	for _, name := range []string{"operator", "webhook", "exporter"} {
		section, _ := values[name].(map[string]any)
		if section["enabled"] != (name == "exporter") {
			t.Errorf("%s.enabled = %v", name, section["enabled"])
		}
	}

	exporterValues, _ := values["exporter"].(map[string]any)
	monitor, _ := exporterValues["serviceMonitor"].(map[string]any)
	if monitor["enabled"] != true {
		t.Error("ServiceMonitor must be enabled")
	}
}
