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
	"slices"
	"testing"

	"aicr.run/pkg/recipe"
)

func TestDeployBehaviorRecipe(t *testing.T) {
	rr := DeployBehaviorRecipe(t)
	registry, err := recipe.GetComponentRegistryFor(rr.DataProvider())
	if err != nil {
		t.Fatalf("GetComponentRegistryFor: %v", err)
	}
	cfg := registry.Get(DeployBehaviorComponent)
	if cfg == nil {
		t.Fatalf("registry lacks %s", DeployBehaviorComponent)
	}
	d := cfg.Deploy
	if d.Waits() || d.Timeout != DeployBehaviorTimeout || d.MaxRetries != DeployBehaviorRetries ||
		!slices.Equal(d.CRDGroups, []string{DeployBehaviorCRDGroup}) {

		t.Errorf("deploy block = %+v", d)
	}
	if len(rr.ComponentRefs) != 1 || rr.ComponentRefs[0].Name != DeployBehaviorComponent {
		t.Errorf("recipe components = %+v", rr.ComponentRefs)
	}
}
