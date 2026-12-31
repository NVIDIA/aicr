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

package deployertest

import (
	"strconv"
	"testing"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// The component DeployBehaviorRecipe deploys and what its registry entry's
// deploy block declares.
const (
	DeployBehaviorComponent  = "example-operator"
	DeployBehaviorNamespace  = "example"
	DeployBehaviorTimeout    = "90s"
	DeployBehaviorTimeoutSec = 90
	DeployBehaviorRetries    = 2
	DeployBehaviorCRDGroup   = "operator.example.com"
	deployBehaviorVersion    = "v1.0.0"
)

// DeployBehaviorRecipe returns a recipe that deploys DeployBehaviorComponent,
// a component an external registry adds with its own deploy block: wait
// false, DeployBehaviorTimeout, DeployBehaviorRetries install attempts and
// DeployBehaviorCRDGroup. It is how deployer tests show that catalog data,
// not Go keyed on a component name, sets install behavior (#4605).
func DeployBehaviorRecipe(t testing.TB) *recipe.RecipeResult {
	t.Helper()
	registryYAML := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: ` + DeployBehaviorComponent + `
    displayName: Example Operator
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example/operator
      defaultVersion: ` + deployBehaviorVersion + `
    deploy:
      wait: false
      timeout: ` + DeployBehaviorTimeout + `
      maxRetries: ` + strconv.Itoa(DeployBehaviorRetries) + `
      crdGroups:
        - ` + DeployBehaviorCRDGroup + `
`
	dataDir := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(registryYAML)})
	layered, err := recipe.NewLayeredDataProvider(
		t.Context(),
		recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: dataDir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	t.Cleanup(func() { recipe.EvictCachedRegistry(layered) })

	rr := &recipe.RecipeResult{}
	rr.Metadata.Version = deployBehaviorVersion
	rr.ComponentRefs = []recipe.ComponentRef{{
		Name: DeployBehaviorComponent, Namespace: DeployBehaviorNamespace, Chart: "operator",
		Version: deployBehaviorVersion, Type: recipe.ComponentTypeHelm, Source: "https://charts.example.com",
	}}
	rr.DeploymentOrder = []string{DeployBehaviorComponent}
	rr.BindDataProvider(layered)
	return rr
}
