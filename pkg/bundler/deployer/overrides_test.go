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

package deployer

import (
	"testing"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// TestComponentOverrides_EmbeddedRegistry pins that the embedded registry's
// deploy blocks reach the deployers, keyed by component. A component's
// injected -pre, -post and -readiness releases have their own names, and a
// caller must look the override up by the parent: keying by release name
// would return nothing for every injected folder and re-arm a wait known to
// time out.
func TestComponentOverrides_EmbeddedRegistry(t *testing.T) {
	overrides, err := ComponentOverrides(nil)
	if err != nil {
		t.Fatalf("ComponentOverrides() error = %v", err)
	}
	kai, ok := overrides["kai-scheduler"]
	if !ok {
		t.Fatal("kai-scheduler has no override; its registry deploy block did not load")
	}
	if !kai.Async() || kai.Timeout != "20m" || kai.TimeoutSeconds != 20*60 || kai.MaxRetries != 1 {
		t.Errorf("kai-scheduler override = %+v, want async, 20m, 1200s, 1 retry", kai)
	}
	if _, found := overrides["kai-scheduler-readiness"]; found {
		t.Error("an injected release name resolves as its own key; callers must key by the parent")
	}
	if _, found := overrides["gpu-operator"]; found {
		t.Error("gpu-operator declares only crdGroups, which is not an install override")
	}
}

// TestComponentOverrides_ExternalCatalog pins the point of #4605: a component
// an external catalog adds gets the same install behavior from data that
// kai-scheduler gets.
func TestComponentOverrides_ExternalCatalog(t *testing.T) {
	registry := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: example-operator
    displayName: Example Operator
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example/operator
      defaultVersion: v1.0.0
    deploy:
      wait: false
      timeout: 90s
`
	provider, err := recipe.NewLayeredDataProvider(t.Context(), recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, map[string][]byte{
			recipe.RegistryFileName: []byte(registry)})})
	if err != nil {
		t.Fatalf("layer registry: %v", err)
	}
	t.Cleanup(func() { recipe.EvictCachedRegistry(provider) })

	overrides, err := ComponentOverrides(provider)
	if err != nil {
		t.Fatalf("ComponentOverrides() error = %v", err)
	}
	if got := overrides["example-operator"]; !got.Async() || got.Timeout != "90s" || got.TimeoutSeconds != 90 {
		t.Errorf("example-operator override = %+v, want async with a 90s timeout", got)
	}
	if _, found := overrides["kai-scheduler"]; !found {
		t.Error("the embedded kai-scheduler override was lost when an external registry was layered on")
	}
}

func TestOverrideFrom_UnsetWaitStaysUnset(t *testing.T) {
	ov, ok := OverrideFrom(recipe.ComponentDeployConfig{Timeout: "90s"})
	if !ok {
		t.Fatal("a timeout is an override")
	}
	if ov.Wait != nil || ov.Async() {
		t.Errorf("a timeout-only block declared a wait: %+v", ov)
	}
	if _, ok = OverrideFrom(recipe.ComponentDeployConfig{CRDGroups: []string{"example.com"}}); ok {
		t.Error("crdGroups alone is not an install override")
	}
}
