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

package bundler

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer/argocdhelm"
	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/recipe/sizing"
)

// Fixture tiers only; real tiers are validated empirically, not in unit tests.
const (
	sizingFixtureComponent = "sizing-fixture"
	sizingFixtureFile      = "components/sizing-fixture/sizing.yaml"
	sizingFixtureValues    = "components/sizing-fixture/values.yaml"
	sizingFixtureDoc       = `apiVersion: aicr.run/v1beta1
kind: ComponentSizing
basis: gpuNodes
resources:
  - path: operator.resources
    tiers:
      - maxNodes: 250
        requests: {memory: 256Mi}
        limits: {memory: 768Mi}
        measurements:
          - {sets: [requests, limits], kind: windowed, window: 24h, gpuNodes: 244, nodes: 249, max: 500Mi, date: 2026-01-01, ref: x}
      - maxNodes: 450
        requests: {memory: 256Mi}
        limits: {memory: 1Gi}
        measurements:
          - {sets: [requests, limits], kind: windowed, window: 24h, gpuNodes: 447, nodes: 453, max: 700Mi, date: 2026-01-01, ref: x}
      - maxNodes: 2000
`
	sizingFixtureValuesDoc = `operator:
  resources:
    requests: {memory: 300Mi, cpu: 100m}
    limits: {memory: 8Gi}
`
)

func sizingFixtureProvider(t *testing.T) recipe.DataProvider {
	t.Helper()
	return sizingFixtureProviderWithValues(t, sizingFixtureValuesDoc)
}

func sizingFixtureProviderWithValues(t *testing.T, valuesDoc string) recipe.DataProvider {
	t.Helper()
	return sizingFixtureProviderWithDocs(t, sizingFixtureDoc, valuesDoc)
}

func sizingFixtureProviderWithDocs(t *testing.T, sizingDoc, valuesDoc string) recipe.DataProvider {
	t.Helper()
	registryYAML := []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: ` + sizingFixtureComponent + `
    displayName: Sizing Fixture
    valueOverrideKeys: [sizingfixture]
    sizing:
      file: ` + sizingFixtureFile + `
`)
	tmpData := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName: registryYAML,
		sizingFixtureFile:       []byte(sizingDoc),
		sizingFixtureValues:     []byte(valuesDoc),
	})
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	layered, err := recipe.NewLayeredDataProvider(embedded, recipe.LayeredProviderConfig{ExternalDir: tmpData})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	recipe.EvictCachedRegistry(layered)
	t.Cleanup(func() { recipe.EvictCachedRegistry(layered) })
	return layered
}

// typedPaths turns path-to-value pairs into --set-json entries for the fixture.
func typedPaths(m map[string]any) []config.TypedComponentPath {
	out := make([]config.TypedComponentPath, 0, len(m))
	for p, v := range m {
		out = append(out, config.TypedComponentPath{Component: sizingFixtureComponent, Path: p, Value: v})
	}
	return out
}

// lockPaths selects a profile that owns paths of the fixture component.
func lockPaths(rr *recipe.RecipeResult, paths []string) {
	if len(paths) == 0 {
		return
	}
	rr.Metadata.SelectedProfile = &recipe.SelectedProfile{Name: "fixture", Value: "locked",
		OwnedPaths: map[string][]string{sizingFixtureComponent: paths}}
}

func sizingFixtureDocument(t *testing.T) *sizing.File {
	t.Helper()
	dp := providertest.NewMap(map[string][]byte{sizingFixtureFile: []byte(sizingFixtureDoc)})
	sz, err := sizing.Load(context.Background(), dp, sizingFixtureComponent, sizingFixtureFile)
	if err != nil {
		t.Fatal(err)
	}
	return sz
}

func resourcesValues(req, lim any) map[string]any {
	res := map[string]any{}
	if req != nil {
		res["requests"] = map[string]any{"memory": req}
	}
	if lim != nil {
		res["limits"] = map[string]any{"memory": lim}
	}
	return map[string]any{"operator": map[string]any{"resources": res}}
}

// nullLimitValues is resourcesValues with an explicit null memory limit, as
// a --set-json null leaves it.
func nullLimitValues(req any) map[string]any {
	v := resourcesValues(req, "8Gi")
	component.SetValueByPath(v, "operator.resources.limits.memory", nil)
	return v
}

// nullMemoryValues is a 256Mi request under a 768Mi limit with the memory of
// field (sizing.Requests or sizing.Limits) set to an explicit null.
func nullMemoryValues(field string) map[string]any {
	v := resourcesValues("256Mi", "768Mi")
	component.SetValueByPath(v, "operator.resources."+field+".memory", nil)
	return v
}

func TestApplySizing(t *testing.T) {
	sz := sizingFixtureDocument(t)
	tests := []struct {
		name     string
		values   map[string]any
		inline   map[string]any
		locked   []string
		n        int
		wantReq  any
		wantLim  any
		wantSize int
		wantErr  bool
	}{
		{name: "no count", values: resourcesValues("300Mi", "8Gi"), n: 0, wantReq: "300Mi", wantLim: "8Gi"},
		{name: "count 1 takes the lowest tier", values: resourcesValues("300Mi", "8Gi"), n: 1, wantReq: "256Mi", wantLim: "768Mi", wantSize: 2},
		{name: "count on a bound", values: resourcesValues("300Mi", "8Gi"), n: 250, wantReq: "256Mi", wantLim: "768Mi", wantSize: 2},
		{name: "count above a bound", values: resourcesValues("300Mi", "8Gi"), n: 251, wantReq: "256Mi", wantLim: "1Gi", wantSize: 2},
		{name: "bound-only tier changes nothing", values: resourcesValues("300Mi", "8Gi"), n: 2000, wantReq: "300Mi", wantLim: "8Gi"},
		{name: "count above every tier", values: resourcesValues("300Mi", "8Gi"), n: 2001, wantReq: "300Mi", wantLim: "8Gi"},
		{name: "resolved value below the tier stays", values: resourcesValues("128Mi", "512Mi"), n: 100, wantReq: "128Mi", wantLim: "512Mi"},
		{name: "resolved value equal to the tier stays", values: resourcesValues("256Mi", "768Mi"), n: 100, wantReq: "256Mi", wantLim: "768Mi"},
		{name: "bare byte count compares as bytes", values: resourcesValues(int(64<<20), "8Gi"), n: 100, wantReq: int(64 << 20), wantLim: "768Mi", wantSize: 1},
		{name: "missing field skipped", values: resourcesValues(nil, "8Gi"), n: 100, wantLim: "768Mi", wantSize: 1},
		{name: "null field skipped", values: nullLimitValues("300Mi"), n: 100, wantReq: "256Mi", wantSize: 1},
		{name: "missing path skipped", values: map[string]any{"other": 1}, n: 100},
		{
			name: "inline override path skipped", values: resourcesValues("300Mi", "8Gi"), n: 100,
			inline:  map[string]any{"operator": map[string]any{"resources": map[string]any{"limits": map[string]any{"memory": "8Gi"}}}},
			wantReq: "256Mi", wantLim: "8Gi", wantSize: 1,
		},
		{name: "locked path skipped", values: resourcesValues("300Mi", "8Gi"), n: 100, locked: []string{"operator.resources"}, wantReq: "300Mi", wantLim: "8Gi"},
		{name: "unparseable resolved value fails", values: resourcesValues("lots", "8Gi"), n: 100, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skip := func(path string) bool {
				return setsPathOrAncestor(tt.inline, path) || lockReaches(tt.locked, path)
			}
			applied, err := applySizing(tt.values, skip, sz, tt.n)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(applied) != tt.wantSize {
				t.Errorf("applied %d fields, want %d: %+v", len(applied), tt.wantSize, applied)
			}
			gotReq, _ := component.GetValueByPath(tt.values, "operator.resources.requests.memory")
			gotLim, _ := component.GetValueByPath(tt.values, "operator.resources.limits.memory")
			if !reflect.DeepEqual(gotReq, tt.wantReq) || !reflect.DeepEqual(gotLim, tt.wantLim) {
				t.Errorf("got %v/%v, want %v/%v", gotReq, gotLim, tt.wantReq, tt.wantLim)
			}
		})
	}
}

func TestCheckRequestsWithinLimits(t *testing.T) {
	const base = "operator.resources"
	limit := []sizedField{{Path: base + "." + sizing.Limits + ".memory"}}
	request := []sizedField{{Path: base + "." + sizing.Requests + ".memory"}}
	tests := []struct {
		name    string
		values  map[string]any
		applied []sizedField
		wantErr bool
	}{
		{name: "within", values: resourcesValues("256Mi", "768Mi"), applied: limit},
		{name: "request equals limit", values: resourcesValues("768Mi", "768Mi"), applied: limit},
		{name: "request above lowered limit", values: resourcesValues("1Gi", "768Mi"), applied: limit, wantErr: true},
		{name: "lowered request above limit", values: resourcesValues("1Gi", "768Mi"), applied: request, wantErr: true},
		{name: "nothing lowered", values: resourcesValues("1Gi", "768Mi")},
		{name: "another resource lowered", values: resourcesValues("1Gi", "768Mi"),
			applied: []sizedField{{Path: "other.resources." + sizing.Limits + ".memory"}}},
		{name: "unparseable", values: resourcesValues("x", "768Mi"), applied: limit, wantErr: true},
		{name: "only one side set", values: resourcesValues(nil, "768Mi"), applied: limit},
		{name: "null limit", values: nullLimitValues("1Gi"), applied: request},
		{name: "null request", values: nullMemoryValues(sizing.Requests), applied: limit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkRequestsWithinLimits(tt.values, tt.applied)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

func TestExtractComponentValuesSizing(t *testing.T) {
	provider := sizingFixtureProvider(t)
	tests := []struct {
		name    string
		nodes   int
		set     map[string]string
		typed   map[string]any
		lock    []string
		dynamic []string
		wantReq string
		wantLim string
		wantErr bool
	}{
		{name: "no count keeps the values file", wantReq: "300Mi", wantLim: "8Gi"},
		{name: "count above every tier keeps the values file", nodes: 2500, wantReq: "300Mi", wantLim: "8Gi"},
		{name: "count lowers to the tier", nodes: 200, wantReq: "256Mi", wantLim: "768Mi"},
		{name: "--set beats the tier", nodes: 200, set: map[string]string{"operator.resources.limits.memory": "2Gi"}, wantReq: "256Mi", wantLim: "2Gi"},
		{name: "--set request above the sized limit fails", nodes: 200, set: map[string]string{"operator.resources.requests.memory": "1Gi"}, wantErr: true},
		{name: "--set-json object without memory keeps sizing", nodes: 200, typed: map[string]any{"operator.resources": map[string]any{"requests": map[string]any{"cpu": "300m"}}}, wantReq: "256Mi", wantLim: "768Mi"},
		{name: "--set-json object writing the limit beats the tier", nodes: 200, typed: map[string]any{"operator.resources": map[string]any{"limits": map[string]any{"memory": "2Gi"}}}, wantReq: "256Mi", wantLim: "2Gi"},
		{name: "lock-set path is not sized", nodes: 200, lock: []string{"operator.resources.limits.memory"}, wantReq: "256Mi", wantLim: "8Gi"},
		{name: "--dynamic path is not sized", nodes: 200, dynamic: []string{"operator.resources.limits.memory"}, wantReq: "256Mi", wantLim: "8Gi"},
		{
			name: "--dynamic limit with a raised --set request is not checked", nodes: 200,
			dynamic: []string{"operator.resources.limits.memory"},
			set:     map[string]string{"operator.resources.requests.memory": "10Gi"},
			wantReq: "10Gi", wantLim: "8Gi",
		},
		{name: "--set-json request above the sized limit fails", nodes: 200, typed: map[string]any{"operator.resources.requests.memory": "1Gi"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(
				config.WithEstimatedNodeCount(tt.nodes),
				config.WithSizeMemory(tt.nodes > 0),
				config.WithValueOverrides(map[string]map[string]string{sizingFixtureComponent: tt.set}),
				config.WithValueOverridesTypedPaths(typedPaths(tt.typed)),
				config.WithDynamicValues(map[string][]string{sizingFixtureComponent: tt.dynamic}),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				{Name: sizingFixtureComponent, Type: "helm", ValuesFile: sizingFixtureValues},
			}}
			lockPaths(rr, tt.lock)
			rr.BindDataProvider(provider)
			values, err := b.extractComponentValues(context.Background(), rr)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			v := values[sizingFixtureComponent]
			gotReq, _ := component.GetValueByPath(v, "operator.resources.requests.memory")
			gotLim, _ := component.GetValueByPath(v, "operator.resources.limits.memory")
			if gotReq != tt.wantReq || gotLim != tt.wantLim {
				t.Errorf("got %v/%v, want %s/%s", gotReq, gotLim, tt.wantReq, tt.wantLim)
			}
			if cpu, _ := component.GetValueByPath(v, "operator.resources.requests.cpu"); tt.typed == nil && cpu != "100m" {
				t.Errorf("cpu request = %v, want it untouched", cpu)
			}
		})
	}
}

// TestExtractComponentValuesSizingSkipsSetPaths fails when generation-time
// sizing parses a value that a --set replaces anyway.
func TestExtractComponentValuesSizingSkipsSetPaths(t *testing.T) {
	provider := sizingFixtureProviderWithValues(t, `operator:
  resources:
    requests: {memory: 300Mi}
    limits: {memory: unbounded}
`)
	const limitPath = "operator.resources.limits.memory"
	tests := []struct {
		name     string
		override config.Option
		wantLim  any
	}{
		{
			name: "--set",
			override: config.WithValueOverrides(map[string]map[string]string{
				sizingFixtureComponent: {limitPath: "2Gi"},
			}),
			wantLim: "2Gi",
		},
		{
			name:     "--set-json at the path",
			override: config.WithValueOverridesTypedPaths(typedPaths(map[string]any{limitPath: "2Gi"})),
			wantLim:  "2Gi",
		},
		{
			name:     "--set-json null at the path",
			override: config.WithValueOverridesTypedPaths(typedPaths(map[string]any{limitPath: nil})),
			wantLim:  nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(config.WithEstimatedNodeCount(200), config.WithSizeMemory(true), tt.override)))
			if err != nil {
				t.Fatal(err)
			}
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				{Name: sizingFixtureComponent, Type: "helm", ValuesFile: sizingFixtureValues},
			}}
			rr.BindDataProvider(provider)
			values, err := b.extractComponentValues(context.Background(), rr)
			if err != nil {
				t.Fatal(err)
			}
			v := values[sizingFixtureComponent]
			gotReq, _ := component.GetValueByPath(v, "operator.resources.requests.memory")
			gotLim, _ := component.GetValueByPath(v, limitPath)
			if gotReq != "256Mi" || gotLim != tt.wantLim {
				t.Errorf("got %v/%v, want 256Mi/%v", gotReq, gotLim, tt.wantLim)
			}
		})
	}
}

func TestExtractComponentValuesInstallSizing(t *testing.T) {
	provider := sizingFixtureProvider(t)
	inline := map[string]any{"operator": map[string]any{"resources": map[string]any{"requests": map[string]any{"memory": "300Mi"}}}}
	tests := []struct {
		name     string
		vendor   bool
		local    bool
		nodes    int
		set      map[string]string
		dynamic  []string
		typed    map[string]any
		lock     []string
		inline   map[string]any
		wantRows []argocdhelm.SizingRow
		wantLim  any
		wantCode errors.ErrorCode
	}{
		{
			name: "rows from the unsized values; --nodes does not size", nodes: 200, wantLim: "8Gi",
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", "768Mi")},
				{MaxNodes: 450, Values: resourcesValues("256Mi", "1Gi")},
			},
		},
		{
			name: "--set path left out of every row", set: map[string]string{"operator.resources.limits.memory": "4Gi"}, wantLim: "4Gi",
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{
			name: "inline override left out of every row", inline: inline, wantLim: "8Gi",
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues(nil, "768Mi")},
				{MaxNodes: 450, Values: resourcesValues(nil, "1Gi")},
			},
		},
		{
			name: "no count: a limit below a --set request is left out of its row", wantLim: "8Gi",
			set: map[string]string{"operator.resources.requests.memory": "900Mi"},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: map[string]any{}},
				{MaxNodes: 450, Values: resourcesValues(nil, "1Gi")},
			},
		},
		{
			name: "count selects another row: the undercut limit is left out", nodes: 400, wantLim: "8Gi",
			set: map[string]string{"operator.resources.requests.memory": "900Mi"},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: map[string]any{}},
				{MaxNodes: 450, Values: resourcesValues(nil, "1Gi")},
			},
		},
		{
			name: "count selects a row whose limit a --set request exceeds", nodes: 200,
			set:      map[string]string{"operator.resources.requests.memory": "900Mi"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name: "count selects a row whose limit a --set-json request exceeds", nodes: 200,
			typed:    map[string]any{"operator.resources.requests.memory": "1Gi"},
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name: "--dynamic limit with a raised --set request is not checked", nodes: 200, wantLim: "8Gi",
			dynamic: []string{"operator.resources.limits.memory"},
			set:     map[string]string{"operator.resources.requests.memory": "10Gi"},
		},
		{
			name: "--set-json null limits object leaves the limit out of every row", wantLim: nil,
			typed: map[string]any{"operator.resources.limits": nil},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{
			name: "scalar inline override at an ancestor leaves the limit out of every row", wantLim: nil,
			inline: map[string]any{"operator": map[string]any{"resources": map[string]any{"limits": "unset"}}},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{name: "--dynamic block leaves the component unsized", dynamic: []string{"operator.resources"}, wantLim: "8Gi"},
		{
			name: "--dynamic field left out of every row", dynamic: []string{"operator.resources.limits.memory"}, wantLim: "8Gi",
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{
			name: "--set-json object without memory keeps sizing", wantLim: "8Gi",
			typed: map[string]any{"operator.resources": map[string]any{"requests": map[string]any{"cpu": "300m"}}},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", "768Mi")},
				{MaxNodes: 450, Values: resourcesValues("256Mi", "1Gi")},
			},
		},
		{
			name: "--set-json object writing the limit leaves it out of every row", wantLim: "4Gi",
			typed: map[string]any{"operator.resources": map[string]any{"limits": map[string]any{"memory": "4Gi"}}},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{
			name: "--set-json at the limit leaves it out of every row", wantLim: "4Gi",
			typed: map[string]any{"operator.resources.limits.memory": "4Gi"},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{
			name: "a limit equal to a --set request stays in its row", wantLim: "8Gi",
			set: map[string]string{"operator.resources.requests.memory": "768Mi"},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues(nil, "768Mi")},
				{MaxNodes: 450, Values: resourcesValues(nil, "1Gi")},
			},
		},
		{
			name: "lock-set path left out of every row", wantLim: "8Gi",
			lock: []string{"operator.resources.limits.memory"},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: resourcesValues("256Mi", nil)},
				{MaxNodes: 450, Values: resourcesValues("256Mi", nil)},
			},
		},
		{
			name: "count above the top bound selects no row and keeps every row", nodes: 5000, wantLim: "8Gi",
			set: map[string]string{"operator.resources.requests.memory": "900Mi"},
			wantRows: []argocdhelm.SizingRow{
				{MaxNodes: 250, Values: map[string]any{}},
				{MaxNodes: 450, Values: resourcesValues(nil, "1Gi")},
			},
		},
		{name: "vendored charts size at generation time", vendor: true, nodes: 400, wantLim: "1Gi"},
		{name: "local chart sizes at generation time", local: true, nodes: 400, wantLim: "1Gi"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(
				config.WithDeployer(config.DeployerArgoCDHelm),
				config.WithVendorCharts(tt.vendor),
				config.WithEstimatedNodeCount(tt.nodes),
				config.WithSizeMemory(tt.nodes > 0),
				config.WithValueOverrides(map[string]map[string]string{sizingFixtureComponent: tt.set}),
				config.WithDynamicValues(map[string][]string{sizingFixtureComponent: tt.dynamic}),
				config.WithValueOverridesTypedPaths(typedPaths(tt.typed)),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatal(err)
			}
			ref := recipe.ComponentRef{Name: sizingFixtureComponent, Type: "helm", ValuesFile: sizingFixtureValues,
				Source: "https://charts.example.com", Overrides: tt.inline}
			if tt.local {
				ref.Source = ""
			}
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{ref}}
			lockPaths(rr, tt.lock)
			rr.BindDataProvider(provider)
			values, err := b.extractComponentValues(context.Background(), rr)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if gotLim, _ := component.GetValueByPath(values[sizingFixtureComponent], "operator.resources.limits.memory"); gotLim != tt.wantLim {
				t.Errorf("static limit = %v, want %v", gotLim, tt.wantLim)
			}
			rows, err := b.installSizing(context.Background(), rr, values)
			if err != nil {
				t.Fatal(err)
			}
			if got := rows[sizingFixtureComponent]; !reflect.DeepEqual(got, tt.wantRows) {
				t.Errorf("rows = %+v, want %+v", got, tt.wantRows)
			}
		})
	}
}

// TestExtractComponentValuesRejectsInvalidSizingFile fails when an invalid
// sizing file bundles the component unsized instead of failing the bundle.
func TestExtractComponentValuesRejectsInvalidSizingFile(t *testing.T) {
	invalid := strings.Replace(sizingFixtureDoc, "basis: gpuNodes", "basis: nodes", 1)
	if invalid == sizingFixtureDoc {
		t.Fatal("fixture has no basis line to break")
	}
	provider := sizingFixtureProviderWithDocs(t, invalid, sizingFixtureValuesDoc)
	for _, deployer := range []config.DeployerType{config.DeployerHelm, config.DeployerArgoCDHelm} {
		t.Run(string(deployer), func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(config.WithDeployer(deployer),
				config.WithEstimatedNodeCount(200), config.WithSizeMemory(true))))
			if err != nil {
				t.Fatal(err)
			}
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				{Name: sizingFixtureComponent, Type: "helm", ValuesFile: sizingFixtureValues, Source: "https://charts.example.com"},
			}}
			rr.BindDataProvider(provider)
			_, err = b.extractComponentValues(context.Background(), rr)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		})
	}
}

// Not parallel: it replaces the default logger.
func TestSizeMemoryWarnsWhenItChangesNothing(t *testing.T) {
	provider := sizingFixtureProvider(t)
	both := map[string]string{"operator.resources.requests.memory": "300Mi", "operator.resources.limits.memory": "8Gi"}
	tests := []struct {
		name     string
		deployer config.DeployerType
		nodes    int
		set      map[string]string
		wantWarn bool
	}{
		{name: "no count", deployer: config.DeployerHelm},
		{name: "a tier lowers a value", deployer: config.DeployerHelm, nodes: 200},
		{name: "overrides cover every sized value", deployer: config.DeployerHelm, nodes: 200, set: both, wantWarn: true},
		{name: "count above every tier", deployer: config.DeployerHelm, nodes: 5000, wantWarn: true},
		{name: "install rows are built", deployer: config.DeployerArgoCDHelm, nodes: 200},
		{name: "overrides leave no install row", deployer: config.DeployerArgoCDHelm, nodes: 200, set: both, wantWarn: true},
		{name: "install count on a tier bound", deployer: config.DeployerArgoCDHelm, nodes: 450},
		{name: "install count above every tier", deployer: config.DeployerArgoCDHelm, nodes: 5000, wantWarn: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			b, err := New(WithConfig(config.NewConfig(
				config.WithDeployer(tt.deployer),
				config.WithEstimatedNodeCount(tt.nodes),
				config.WithSizeMemory(tt.nodes > 0),
				config.WithValueOverrides(map[string]map[string]string{sizingFixtureComponent: tt.set}),
			)))
			if err != nil {
				t.Fatal(err)
			}
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{
				{Name: sizingFixtureComponent, Type: "helm", ValuesFile: sizingFixtureValues, Source: "https://charts.example.com"},
			}}
			rr.BindDataProvider(provider)
			if _, err := b.extractComponentValues(context.Background(), rr); err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(logs.String(), "memory sizing was requested but changed nothing"); got != tt.wantWarn {
				t.Errorf("warned = %v, want %v; log:\n%s", got, tt.wantWarn, logs.String())
			}
		})
	}
}

func TestSizingSkipPredicates(t *testing.T) {
	const path = "operator.resources.limits.memory"
	object := func(v any) map[string]any { return map[string]any{"limits": v} }
	tests := []struct {
		name  string
		typed map[string]any
		inner map[string]any
		want  bool
	}{
		{name: "nothing set"},
		{name: "typed value at the path", typed: map[string]any{path: "2Gi"}, want: true},
		{name: "typed null at an ancestor", typed: map[string]any{"operator.resources.limits": nil}, want: true},
		{name: "typed scalar at an ancestor", typed: map[string]any{"operator.resources": "none"}, want: true},
		{name: "typed object that sets the path", typed: map[string]any{"operator.resources": object(map[string]any{"memory": "2Gi"})}, want: true},
		{name: "typed object that replaces an ancestor", typed: map[string]any{"operator.resources": object(nil)}, want: true},
		{name: "typed object beside the path", typed: map[string]any{"operator.resources": object(map[string]any{"cpu": "1"})}},
		{name: "typed sibling path", typed: map[string]any{"operator.resources.requests.memory": "1Gi"}},
		{name: "inline value at the path", inner: map[string]any{"operator": map[string]any{"resources": object(map[string]any{"memory": "2Gi"})}}, want: true},
		{name: "inline scalar at an ancestor", inner: map[string]any{"operator": map[string]any{"resources": object("unset")}}, want: true},
		{name: "inline null at an ancestor", inner: map[string]any{"operator": map[string]any{"resources": nil}}, want: true},
		{name: "inline map beside the path", inner: map[string]any{"operator": map[string]any{"resources": object(map[string]any{"cpu": "1"})}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := typedOverrideWrites(tt.typed, path) || setsPathOrAncestor(tt.inner, path); got != tt.want {
				t.Errorf("skip = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestQuantityOf(t *testing.T) {
	tests := []struct {
		name    string
		in      any
		want    string
		wantErr bool
	}{
		{name: "string", in: "1Gi", want: "1Gi"},
		{name: "int is bytes", in: 1024, want: "1024"},
		{name: "int64 is bytes", in: int64(2048), want: "2048"},
		{name: "float64 is bytes", in: float64(4096), want: "4096"},
		{name: "unparseable string", in: "lots", wantErr: true},
		{name: "unsupported type", in: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := quantityOf(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("quantityOf(%v) error = %v, wantErr %v", tt.in, err, tt.wantErr)
			}
			if !tt.wantErr && got.String() != tt.want {
				t.Errorf("quantityOf(%v) = %s, want %s", tt.in, got.String(), tt.want)
			}
		})
	}
}

// TestNodeCountAloneDoesNotSizeMemory fails when a node count without
// WithSizeMemory lowers memory or becomes the argocd-helm default count.
func TestNodeCountAloneDoesNotSizeMemory(t *testing.T) {
	provider := sizingFixtureProvider(t)
	for _, deployer := range []config.DeployerType{config.DeployerHelm, config.DeployerArgoCDHelm} {
		t.Run(string(deployer), func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(config.WithDeployer(deployer), config.WithEstimatedNodeCount(200))))
			if err != nil {
				t.Fatal(err)
			}
			rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: sizingFixtureComponent, Type: "helm",
				ValuesFile: sizingFixtureValues, Source: "https://charts.example.com"}}}
			rr.BindDataProvider(provider)
			values, err := b.extractComponentValues(context.Background(), rr)
			if err != nil {
				t.Fatal(err)
			}
			v := values[sizingFixtureComponent]
			gotReq, _ := component.GetValueByPath(v, "operator.resources.requests.memory")
			gotLim, _ := component.GetValueByPath(v, "operator.resources.limits.memory")
			if gotReq != "300Mi" || gotLim != "8Gi" {
				t.Errorf("got %v/%v, want the values file's 300Mi/8Gi", gotReq, gotLim)
			}
			if deployer != config.DeployerArgoCDHelm {
				return
			}
			d, err := b.buildDeployer(context.Background(), rr, values, nil, "")
			if err != nil {
				t.Fatalf("buildDeployer: %v", err)
			}
			if g := d.(*argocdhelm.Generator); g.SizingNodeCount != 0 || len(g.SizingRows[sizingFixtureComponent]) == 0 {
				t.Errorf("SizingNodeCount = %d with %d rows, want 0 and the rows", g.SizingNodeCount, len(g.SizingRows[sizingFixtureComponent]))
			}
		})
	}
}

// TestBuildDeployerHandsSizingToArgoCDHelm fails when the argocd-helm
// generator does not receive the rows and the default deployer.sizing.nodeCount.
func TestBuildDeployerHandsSizingToArgoCDHelm(t *testing.T) {
	provider := sizingFixtureProvider(t)
	cfg := config.NewConfig(
		config.WithDeployer(config.DeployerArgoCDHelm),
		config.WithEstimatedNodeCount(400),
		config.WithSizeMemory(true),
	)
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatal(err)
	}
	rr := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{Name: sizingFixtureComponent, Type: "helm",
		ValuesFile: sizingFixtureValues, Source: "https://charts.example.com"}}}
	rr.BindDataProvider(provider)
	values, err := b.extractComponentValues(context.Background(), rr)
	if err != nil {
		t.Fatal(err)
	}
	d, err := b.buildDeployer(context.Background(), rr, values, nil, "")
	if err != nil {
		t.Fatalf("buildDeployer: %v", err)
	}
	g, ok := d.(*argocdhelm.Generator)
	if !ok {
		t.Fatalf("want *argocdhelm.Generator, got %T", d)
	}
	if g.SizingNodeCount != 400 {
		t.Errorf("SizingNodeCount = %d, want 400", g.SizingNodeCount)
	}
	want := []argocdhelm.SizingRow{
		{MaxNodes: 250, Values: resourcesValues("256Mi", "768Mi")},
		{MaxNodes: 450, Values: resourcesValues("256Mi", "1Gi")},
	}
	if got := g.SizingRows[sizingFixtureComponent]; !reflect.DeepEqual(got, want) {
		t.Errorf("SizingRows = %+v, want %+v", got, want)
	}
}

// TestBuildRowsSharesBoundsAcrossResources fails when two resources with the
// same bounds produce a row per resource instead of one per bound.
func TestBuildRowsSharesBoundsAcrossResources(t *testing.T) {
	tier := func(maxNodes int, lim string) sizing.Tier {
		return sizing.Tier{MaxNodes: maxNodes, Limits: &sizing.Memory{Memory: lim}}
	}
	sz := &sizing.File{Resources: []sizing.Resource{
		{Path: "a.resources", Tiers: []sizing.Tier{tier(250, "1Gi"), tier(450, "2Gi")}},
		{Path: "b.resources", Tiers: []sizing.Tier{tier(250, "512Mi"), tier(450, "1Gi")}},
	}}
	values := map[string]any{
		"a": map[string]any{"resources": map[string]any{"limits": map[string]any{"memory": "4Gi"}}},
		"b": map[string]any{"resources": map[string]any{"limits": map[string]any{"memory": "4Gi"}}},
	}
	rows, err := buildRows(&recipe.ComponentRef{Name: "x"}, values, nil, sz, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].MaxNodes != 250 || rows[1].MaxNodes != 450 {
		t.Fatalf("rows = %+v, want one row per bound 250 and 450", rows)
	}
	for _, path := range []string{"a.resources.limits.memory", "b.resources.limits.memory"} {
		if _, ok := component.GetValueByPath(rows[0].Values, path); !ok {
			t.Errorf("row 250 is missing %s", path)
		}
	}
}

func TestParseQueryParamsSizeMemory(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		want     bool
		wantCode errors.ErrorCode
	}{
		{name: "unset", query: "nodes=200"},
		{name: "set with nodes", query: "nodes=200&size-memory=true", want: true},
		{name: "false without nodes", query: "size-memory=false"},
		{name: "set without nodes", query: "size-memory=true", wantCode: errors.ErrCodeInvalidRequest},
		{name: "not a bool", query: "nodes=200&size-memory=yes", wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			params, err := parseQueryParams(httptest.NewRequest(http.MethodPost, "/v1/bundle?"+tt.query, nil))
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if params.sizeMemory != tt.want {
				t.Errorf("sizeMemory = %v, want %v", params.sizeMemory, tt.want)
			}
		})
	}
}
