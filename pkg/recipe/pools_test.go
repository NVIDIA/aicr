// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

func poolTestRequest(t *testing.T) (*Criteria, *PoolConfiguration) {
	t.Helper()
	data, err := os.ReadFile("../../examples/nvke-multi-pool/aicr-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Spec struct {
			Recipe struct {
				Criteria     Criteria    `yaml:"criteria"`
				PoolLabelKey string      `yaml:"poolLabelKey"`
				Pools        []PoolInput `yaml:"pools"`
			} `yaml:"recipe"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	return &config.Spec.Recipe.Criteria, &PoolConfiguration{PoolLabelKey: config.Spec.Recipe.PoolLabelKey, Inputs: config.Spec.Recipe.Pools}
}
func buildTestPools(t *testing.T, b *Builder, c *Criteria, p *PoolConfiguration) *RecipeResult {
	t.Helper()
	r, err := b.BuildFromPoolCriteria(t.Context(), c, p, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPoolCatalogResolutionAndReplay(t *testing.T) {
	c, p := poolTestRequest(t)
	before := clonePoolConfiguration(p)
	b := NewBuilder()
	r := buildTestPools(t, b, c, p)
	if !reflect.DeepEqual(before, p) {
		t.Fatal("generation mutated caller input")
	}
	if r.APIVersion != ConfiguredRecipeResultAPIVersion {
		t.Fatal(r.APIVersion)
	}
	for i, expected := range []struct {
		accelerator        CriteriaAcceleratorType
		version, osVersion string
	}{{"gb200", "580.173.02", "24.04"}, {"gb300", "595.91.07", "26.04"}} {
		pool := r.Configuration.Pools.Effective[i]
		if pool.Criteria.Accelerator != expected.accelerator {
			t.Fatalf("wrong effective criteria: %+v", pool.Criteria)
		}
		baseline, err := b.BuildFromCriteria(t.Context(), pool.Criteria)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(pool.Validation, baseline.Validation) {
			t.Fatal("pool lost catalog validation declarations")
		}
		if !reflect.DeepEqual(pool.Constraints, baseline.Constraints) {
			t.Fatal("pool constraints changed")
		}
		foundOS := false
		for _, constraint := range pool.Constraints {
			if constraint.Name == "OS.release.VERSION_ID" {
				foundOS = constraint.Value == expected.osVersion
			}
		}
		if !foundOS {
			t.Fatalf("%s lost its independent OS version", pool.Name)
		}
		for _, ref := range pool.ComponentRefs {
			values, err := baseline.GetValuesForComponentWithContext(t.Context(), ref.Name)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(ref.Overrides, values) {
				t.Fatalf("%s/%s lost baseline values", pool.Name, ref.Name)
			}
		}
		gpu := r.GetComponentRef("gpu-operator")
		values := gpu.Overrides["poolConfiguration"].(map[string]any)["pools"].([]any)[i].(map[string]any)
		if values["driver"].(map[string]any)["version"] != expected.version {
			t.Fatalf("wrong catalog-derived driver: %+v", values)
		}
	}
	raw, err := yaml.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := DecodeRecipeResult(raw, serializer.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	if !poolSerializedEqual(t, r.Configuration.Pools, loaded.Configuration.Pools) {
		t.Fatal("save/reload lost pool state")
	}
	for _, ref := range r.ComponentRefs {
		a, err := r.GetValuesForComponentWithContext(t.Context(), ref.Name)
		if err != nil {
			t.Fatal(err)
		}
		b, err := loaded.GetValuesForComponentWithContext(t.Context(), ref.Name)
		if err != nil {
			t.Fatal(err)
		}
		if !poolSerializedEqual(t, a, b) {
			t.Fatal("save/reload changed values for " + ref.Name)
		}
	}
	copy := r.DeepCopy()
	copy.Configuration.Pools.Inputs[0].NodeSelector["example.com/gpu-pool"] = "changed"
	copy.Configuration.Pools.Effective[0].ComponentRefs[0].Overrides["changed"] = true
	if reflect.DeepEqual(copy.Configuration.Pools, r.Configuration.Pools) {
		t.Fatal("deep copy aliases pool state")
	}
	r.APIVersion = header.GroupVersionV1
	if err := r.ValidateProfileContract(); err == nil {
		t.Fatal("legacy schema accepted pool state")
	}
}

func TestPoolOrderAndIndependentEdits(t *testing.T) {
	c, p := poolTestRequest(t)
	b := NewBuilder()
	first := buildTestPools(t, b, c, p)
	slices.Reverse(p.Inputs)
	reversed := buildTestPools(t, b, c, p)
	a, err := yaml.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	z, err := yaml.Marshal(reversed)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(z) {
		t.Fatal("pool list order changes saved output")
	}
	p.Inputs[0].Driver = map[string]any{"version": "test-version"}
	edited := buildTestPools(t, b, c, p)
	get := func(r *RecipeResult) any {
		return r.GetComponentRef("gpu-operator").Overrides["poolConfiguration"].(map[string]any)["pools"].([]any)[0]
	}
	if !reflect.DeepEqual(get(first), get(edited)) {
		t.Fatal("editing GB300 changed the GB200 driver configuration")
	}
	// Reuse one GPU model without encoding the model into pool identity.
	p.Inputs = []PoolInput{{Name: "training", Criteria: &PoolCriteria{Accelerator: "gb300"}, NodeSelector: map[string]string{p.PoolLabelKey: "training"}}, {Name: "inference", Criteria: &PoolCriteria{Accelerator: "gb300"}, NodeSelector: map[string]string{p.PoolLabelKey: "inference"}, Driver: map[string]any{"version": "different"}}}
	same := buildTestPools(t, b, c, p)
	if same.GetComponentRef("network-operator") != nil {
		t.Fatal("GB300-only pools unexpectedly selected the IB stack")
	}
	if len(same.Configuration.Pools.Effective) != 2 {
		t.Fatal("same-model pools collapsed")
	}
}

func TestPoolInputErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*PoolConfiguration)
		want   string
	}{
		{"empty", func(p *PoolConfiguration) { p.Inputs = []PoolInput{} }, "nonempty"},
		{"duplicate identity", func(p *PoolConfiguration) { p.Inputs[1].Name = p.Inputs[0].Name }, "unique"},
		{"overlap", func(p *PoolConfiguration) { p.Inputs[1].NodeSelector = p.Inputs[0].NodeSelector }, "distinct"},
		{"invalid selector", func(p *PoolConfiguration) { p.Inputs[0].NodeSelector["bad key"] = "yes" }, "invalid nodeSelector"},
		{"unknown criteria", func(p *PoolConfiguration) { p.Inputs[1].Criteria.OS = "made-up" }, "invalid criteria"},
		{"missing site input", func(p *PoolConfiguration) { p.Inputs[0].RDMA = nil }, "requires rdma"},
		{"unselected fabric", func(p *PoolConfiguration) { p.Inputs[1].RDMA = p.Inputs[0].RDMA }, "no IB mapping"},
		{"generated selector", func(p *PoolConfiguration) { p.Inputs[0].Driver = map[string]any{"nodeSelector": map[string]any{}} }, "generated"},
		{"unknown override", func(p *PoolConfiguration) { p.Inputs[0].Driver = map[string]any{"notAField": true} }, "unsupported"},
		{"fractional VF count", func(p *PoolConfiguration) { p.Inputs[0].RDMA["rails"].([]any)[0].(map[string]any)["numVfs"] = 1.5 }, "numVfs"},
		{"unknown site field", func(p *PoolConfiguration) { p.Inputs[0].RDMA["notAField"] = true }, "notAField"},
		{"computed input", func(p *PoolConfiguration) { p.Effective = []EffectivePool{} }, "generated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, p := poolTestRequest(t)
			tc.change(p)
			_, err := NewBuilder().BuildFromPoolCriteria(t.Context(), c, p, "")
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tc.want)
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c, p := poolTestRequest(t)
	if _, err := NewBuilder().BuildFromPoolCriteria(ctx, c, p, ""); err == nil {
		t.Fatal("cancelled generation succeeded")
	}
}

func TestPoolCompositionConflicts(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		mutate      func(*ComponentRef)
	}{
		{"chart version", "version", func(r *ComponentRef) { r.Version = "different" }},
		{"namespace", "namespace", func(r *ComponentRef) { r.Namespace = "different" }},
		{"shared value", "toolkit.env", func(r *ComponentRef) {
			r.Overrides = map[string]any{"toolkit": map[string]any{"env": []any{"different"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := ComponentRef{Name: "gpu-operator", Version: "v1", Overrides: map[string]any{"toolkit": map[string]any{"env": []any{"original"}}}}
			b := cloneComponentRef(a)
			tc.mutate(&b)
			_, err := composePoolComponent(a, b, poolComponentMapping{}, "pool-a", "pool-b")
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tc.field)
			if !strings.Contains(err.Error(), "pool-a") || !strings.Contains(err.Error(), "pool-b") {
				t.Fatal("conflict does not identify both pools")
			}
		})
	}
}

func TestPoolDriverRendering(t *testing.T) {
	c, p := poolTestRequest(t)
	r := buildTestPools(t, NewBuilder(), c, p)
	for _, name := range []string{"gpu-operator", "network-operator", "rdma-modules", "sriov-ib-networks"} {
		ref := r.GetComponentRef(name)
		values, err := r.GetValuesForComponentWithContext(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range ref.ManifestFiles {
			data, err := defaultEmbeddedProvider.ReadFile(t.Context(), file)
			if err != nil {
				t.Fatal(err)
			}
			out, err := manifest.Render(data, poolManifestInput(*ref, values))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out), "gb200") {
				t.Fatalf("%s lost pool targeting", name)
			}
		}
	}
}

func poolSerializedEqual(t *testing.T, a, b any) bool {
	t.Helper()
	x, err := yaml.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	y, err := yaml.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	return string(x) == string(y)
}

func TestPoolAdditiveConflictNamesBothOwners(t *testing.T) {
	a := ComponentRef{Name: "nfd", Overrides: map[string]any{"sources": map[string]any{"mode": "a"}}}
	b := ComponentRef{Name: "nfd", Overrides: map[string]any{"sources": map[string]any{"mode": "b"}}}
	_, err := composePoolComponent(a, b, poolComponentMapping{AdditiveValues: []string{"sources"}}, "pool-a", "pool-b")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "nfd.sources")
	for _, name := range []string{"pool-a", "pool-b"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatal("missing conflict owner " + name)
		}
	}
}

func TestPoolMappingRejectsUnmappedManifests(t *testing.T) {
	for _, ref := range []ComponentRef{{Name: "network-operator", ManifestFiles: []string{"custom.yaml"}}, {Name: "network-operator", PreManifestFiles: []string{"custom-pre.yaml"}}} {
		_, err := prepareSharedPoolComponent(t.Context(), nil, ref, map[string]any{}, poolComponentMapping{ReplaceManifests: true})
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "no pool mapping")
	}
}
