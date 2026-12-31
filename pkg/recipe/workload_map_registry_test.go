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

func TestWorkloadMapRegisteredButNotSelectedByStockRecipes(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	component := registry.Get("workload-map")
	if component == nil {
		t.Fatal("workload-map is missing from the component registry")
	}
	if component.Helm.DefaultVersion == "" {
		t.Error("workload-map must have a pinned chart version")
	}
	if component.OwnsCRDs {
		t.Error("workload-map must not claim exclusive CRD ownership: Run:ai also installs kartas.run.ai")
	}
	for _, path := range stockFilesReferencing(t, "workload-map") {
		t.Errorf("stock file %s selects workload-map", path)
	}
}

func TestWorkloadMapRegistryWiresOwnershipGateAndSystemTolerations(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	component := registry.Get("workload-map")
	if component == nil {
		t.Fatal("workload-map is missing from the component registry")
	}

	var hasOwnershipGate bool
	for _, validation := range component.Validations {
		if validation.Function != "CheckWorkloadMapKartaOwnership" {
			continue
		}
		hasOwnershipGate = true
		if validation.Severity != "error" {
			t.Errorf("CheckWorkloadMapKartaOwnership severity = %q, want error", validation.Severity)
		}
		if len(validation.Conditions) != 0 {
			t.Errorf("CheckWorkloadMapKartaOwnership conditions = %v, want no conditions so every recipe is checked", validation.Conditions)
		}
	}
	if !hasOwnershipGate {
		t.Error("workload-map must register CheckWorkloadMapKartaOwnership")
	}

	wantTolerationPaths := []string{"tolerations", "exporter.tolerations"}
	if got := component.GetSystemTolerationPaths(); !slices.Equal(got, wantTolerationPaths) {
		t.Errorf("workload-map system toleration paths = %v, want %v", got, wantTolerationPaths)
	}
}

func TestWorkloadMapOptInExtendsStockDynamoRecipe(t *testing.T) {
	ctx := context.Background()
	const stockOverlayPath = "overlays/h100-kind-inference-dynamo.yaml"
	data, err := defaultEmbeddedProvider.ReadFile(ctx, stockOverlayPath)
	if err != nil {
		t.Fatalf("read stock leaf: %v", err)
	}
	var stockOverlay RecipeMetadata
	if parseErr := yaml.Unmarshal(data, &stockOverlay); parseErr != nil {
		t.Fatalf("parse leaf: %v", parseErr)
	}
	stock, err := loadMetadataStore(ctx)
	if err != nil {
		t.Fatalf("load stock catalog: %v", err)
	}
	stockRecipe, err := stock.BuildRecipeResult(ctx, stockOverlay.Spec.Criteria)
	if err != nil {
		t.Fatalf("resolve stock leaf: %v", err)
	}
	if stockRecipe.GetComponentRef("workload-map") != nil {
		t.Fatal("stock leaf selects workload-map")
	}
	optInOverlay := RecipeMetadata{
		RecipeMetadataHeader: RecipeMetadataHeader{
			Kind:       RecipeMetadataKind,
			APIVersion: RecipeMetadataAPIVersion,
		},
		Spec: RecipeMetadataSpec{
			Base:     stockOverlay.Metadata.Name,
			Criteria: stockOverlay.Spec.Criteria,
			ComponentRefs: []ComponentRef{{
				Name: "workload-map", Type: ComponentTypeHelm,
				ValuesFile:     "components/workload-map/values.yaml",
				DependencyRefs: []string{"prometheus-operator-crds"},
			}},
		},
	}
	optInOverlay.Metadata.Name = "local-dynamo"
	data, err = yaml.Marshal(optInOverlay)
	if err != nil {
		t.Fatalf("marshal opt-in leaf: %v", err)
	}
	externalDataDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":              []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents: []\n"),
		"overlays/local-dynamo.yaml": data,
	})
	provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: externalDataDir})
	if err != nil {
		t.Fatalf("layer external catalog: %v", err)
	}
	layeredStore, err := LoadMetadataStoreFor(ctx, provider)
	if err != nil {
		t.Fatalf("load opt-in catalog: %v", err)
	}
	optInRecipe, err := layeredStore.BuildRecipeResult(ctx, optInOverlay.Spec.Criteria)
	if err != nil {
		t.Fatalf("resolve opt-in leaf: %v", err)
	}
	if len(optInRecipe.ComponentRefs) != len(stockRecipe.ComponentRefs)+1 {
		t.Fatalf("opt-in recipe has %d stock components and %d total components; want exactly one addition", len(stockRecipe.ComponentRefs), len(optInRecipe.ComponentRefs))
	}
	for _, ref := range stockRecipe.ComponentRefs {
		if optInRecipe.GetComponentRef(ref.Name) == nil {
			t.Errorf("lost existing component %s", ref.Name)
		}
	}
	workloadMapRef := optInRecipe.GetComponentRef("workload-map")
	if workloadMapRef == nil || workloadMapRef.Version == "" || workloadMapRef.Chart != "karta" || workloadMapRef.Namespace != "karta-system" {
		t.Fatalf("unexpected workload-map ref: %+v", workloadMapRef)
	}
	monitoringCRDsIndex := slices.Index(optInRecipe.DeploymentOrder, "prometheus-operator-crds")
	workloadMapIndex := slices.Index(optInRecipe.DeploymentOrder, "workload-map")
	if monitoringCRDsIndex < 0 || workloadMapIndex <= monitoringCRDsIndex {
		t.Fatalf("workload-map must deploy after prometheus-operator-crds; got %v", optInRecipe.DeploymentOrder)
	}
	values, err := optInRecipe.GetValuesForComponentWithContext(ctx, "workload-map")
	if err != nil {
		t.Fatalf("resolve exporter values: %v", err)
	}
	for _, setting := range []struct {
		name    string
		enabled bool
	}{
		{name: "operator", enabled: false},
		{name: "webhook", enabled: false},
		{name: "exporter", enabled: true},
	} {
		section, _ := values[setting.name].(map[string]any)
		if section["enabled"] != setting.enabled {
			t.Errorf("%s.enabled = %v, want %t", setting.name, section["enabled"], setting.enabled)
		}
	}

	exporterValues, _ := values["exporter"].(map[string]any)
	monitor, _ := exporterValues["serviceMonitor"].(map[string]any)
	if monitor["enabled"] != true {
		t.Errorf("exporter.serviceMonitor.enabled = %v, want true", monitor["enabled"])
	}
}
