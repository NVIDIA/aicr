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

package sizing

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/api/resource"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// validSizing is a fixture; its values are not real tiers.
const validSizing = `apiVersion: aicr.run/v1beta1
kind: ComponentSizing
basis: gpuNodes
resources:
  - path: operator.resources
    tiers:
      - maxNodes: 100
        requests: {memory: 100Mi}
        limits: {memory: 200Mi}
        measurements:
          - sets: [requests, limits]
            kind: windowed
            window: 24h
            gpuNodes: 90
            nodes: 95
            pods: 1000
            p90: 80Mi
            max: 150Mi
            date: 2026-01-02
            ref: https://example.com/1
          - sets: []
            kind: instantaneous
            gpuNodes: 50
            max: 140Mi
            truncatedAt: 150Mi
            date: 2026-01-03
            ref: https://example.com/2
      - maxNodes: 200
        requests: {memory: 100Mi}
        limits: {memory: 400Mi}
        measurements:
          - sets: [requests, limits]
            kind: windowed
            window: 7d
            gpuNodes: 210
            nodes: 215
            max: 300Mi
            date: 2026-01-04
            ref: https://example.com/3
      - maxNodes: 300
`

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		old     string
		new     string
		wantErr string
	}{
		{name: "valid"},
		{name: "unknown field", old: "basis: gpuNodes", new: "basis: gpuNodes\nbogus: 1", wantErr: "failed to parse"},
		{name: "second document", old: "kind: ComponentSizing", new: "kind: ComponentSizing\n---\nkind: x", wantErr: "more than one YAML document"},
		{name: "malformed second document", old: "      - maxNodes: 300\n", new: "      - maxNodes: 300\n---\nkind: [\n", wantErr: "past its first document"},
		{name: "wrong kind", old: "kind: ComponentSizing", new: "kind: ComponentUpgrades", wantErr: "has kind"},
		{name: "wrong apiVersion", old: "aicr.run/v1beta1", new: "aicr.run/v1alpha1", wantErr: "has apiVersion"},
		{name: "newer apiVersion with an unknown field names the header", old: "aicr.run/v1beta1\nkind: ComponentSizing", new: "aicr.run/v1beta2\nkind: ComponentSizing\nbogus: 1", wantErr: "has apiVersion"},
		{name: "wrong kind with an unknown field names the header", old: "kind: ComponentSizing", new: "kind: ComponentUpgrades\nbogus: 1", wantErr: "has kind"},
		{name: "wrong basis", old: "basis: gpuNodes", new: "basis: nodes", wantErr: "has basis"},
		{name: "malformed path", old: "path: operator.resources", new: "path: operator..resources", wantErr: "not a well-formed"},
		{name: "non-positive maxNodes", old: "maxNodes: 100", new: "maxNodes: 0", wantErr: "must be positive"},
		{name: "maxNodes not ascending", old: "maxNodes: 300", new: "maxNodes: 200", wantErr: "ascend strictly"},
		{name: "unparseable quantity", old: "requests: {memory: 100Mi}\n        limits: {memory: 200Mi}", new: "requests: {memory: lots}\n        limits: {memory: 200Mi}", wantErr: "not a quantity"},
		{name: "limit below request", old: "limits: {memory: 200Mi}", new: "limits: {memory: 50Mi}", wantErr: "below requests"},
		{name: "negative request", old: "requests: {memory: 100Mi}\n        limits: {memory: 200Mi}", new: "requests: {memory: -100Mi}\n        limits: {memory: 200Mi}", wantErr: "must be positive"},
		{name: "zero request", old: "requests: {memory: 100Mi}\n        limits: {memory: 200Mi}", new: "requests: {memory: \"0\"}\n        limits: {memory: 200Mi}", wantErr: "must be positive"},
		{name: "tier above the next higher tier", old: "limits: {memory: 200Mi}", new: "limits: {memory: 500Mi}", wantErr: "above the next higher tier"},
		{name: "field set above a tier that leaves it out", old: "requests: {memory: 100Mi}\n        limits: {memory: 200Mi}\n        measurements:\n          - sets: [requests, limits]\n            kind: windowed\n            window: 24h", new: "limits: {memory: 200Mi}\n        measurements:\n          - sets: [limits]\n            kind: windowed\n            window: 24h", wantErr: "below it leaves out"},
		{name: "field set with no measurement", old: "          - sets: [requests, limits]\n            kind: windowed\n            window: 7d", new: "          - sets: [limits]\n            kind: windowed\n            window: 7d", wantErr: "no measurement naming it"},
		{name: "measurement sets an unset field", old: "      - maxNodes: 300\n", new: "      - maxNodes: 300\n        measurements:\n          - sets: [limits]\n            kind: instantaneous\n            gpuNodes: 1\n            max: 1Mi\n            date: 2026-01-01\n            ref: x\n", wantErr: "which the tier does not set"},
		{name: "unknown sets entry", old: "sets: []", new: "sets: [cpu]", wantErr: "sets entry"},
		{name: "unknown kind", old: "kind: instantaneous", new: "kind: sampled", wantErr: "kind \"sampled\""},
		{name: "windowed without window", old: "            window: 7d\n", new: "", wantErr: "needs window"},
		{name: "missing gpuNodes", old: "            gpuNodes: 50\n", new: "", wantErr: "gpuNodes must be positive"},
		{name: "missing max", old: "            max: 300Mi\n", new: "", wantErr: "max is required"},
		{name: "unparseable p90", old: "p90: 80Mi", new: "p90: most", wantErr: "p90 \"most\""},
		{name: "both fields above the next tier name requests", old: "requests: {memory: 100Mi}\n        limits: {memory: 200Mi}", new: "requests: {memory: 150Mi}\n        limits: {memory: 500Mi}", wantErr: "requests memory 150Mi is above"},
		{name: "wrong kind names a remedy", old: "kind: ComponentSizing", new: "kind: ComponentUpgrades", wantErr: "use a ComponentSizing document"},
		{name: "wrong apiVersion names a remedy", old: "aicr.run/v1beta1", new: "aicr.run/v1alpha1", wantErr: "update the file header"},
		{name: "unparseable max", old: "max: 300Mi", new: "max: big", wantErr: "max \"big\""},
		{name: "unparseable truncatedAt", old: "truncatedAt: 150Mi", new: "truncatedAt: x", wantErr: "truncatedAt"},
		{name: "limit not above truncatedAt", old: "truncatedAt: 150Mi", new: "truncatedAt: 200Mi", wantErr: "is not above measurement"},
		{name: "negative truncatedAt", old: "truncatedAt: 150Mi", new: "truncatedAt: -150Mi", wantErr: "truncatedAt -150Mi must be positive"},
		{name: "zero max", old: "max: 300Mi", new: "max: \"0\"", wantErr: "max 0 must be positive"},
		{name: "negative p90", old: "p90: 80Mi", new: "p90: -80Mi", wantErr: "p90 -80Mi must be positive"},
		{name: "windowed limit reading without nodes", old: "            nodes: 95\n", new: "", wantErr: "needs nodes"},
		{name: "version is optional", old: "            date: 2026-01-02\n", new: "            date: 2026-01-02\n            version: v1.2.3\n"},
		{name: "bad date", old: "date: 2026-01-04", new: "date: Jan 4", wantErr: "YYYY-MM-DD"},
		{name: "ref is optional", old: "            ref: https://example.com/3\n", new: ""},
		{name: "request equal to its limit", old: "requests: {memory: 100Mi}\n        limits: {memory: 400Mi}", new: "requests: {memory: 400Mi}\n        limits: {memory: 400Mi}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := validSizing
			if tt.old != "" {
				if !strings.Contains(doc, tt.old) {
					t.Fatalf("fixture does not contain %q", tt.old)
				}
				doc = strings.Replace(doc, tt.old, tt.new, 1)
			}
			s, err := parse([]byte(doc), "sizing.yaml")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if len(s.Resources) != 1 || len(s.Resources[0].Tiers) != 3 {
					t.Fatalf("unexpected parse: %+v", s)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q", tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestParseRejectsStructure(t *testing.T) {
	tests := []struct {
		name    string
		doc     string
		wantErr string
	}{
		{
			name:    "no resources",
			doc:     "apiVersion: aicr.run/v1beta1\nkind: ComponentSizing\nbasis: gpuNodes\nresources: []\n",
			wantErr: "declares no resources",
		},
		{
			name:    "no tiers",
			doc:     "apiVersion: aicr.run/v1beta1\nkind: ComponentSizing\nbasis: gpuNodes\nresources:\n  - path: a.resources\n",
			wantErr: "declares no tiers",
		},
		{
			name: "overlapping paths",
			doc: "apiVersion: aicr.run/v1beta1\nkind: ComponentSizing\nbasis: gpuNodes\nresources:\n" +
				"  - path: a\n    tiers: [{maxNodes: 1}]\n  - path: a.resources\n    tiers: [{maxNodes: 1}]\n",
			wantErr: "overlap",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := parse([]byte(tt.doc), "sizing.yaml")
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		})
	}
}

func TestResourceTierFor(t *testing.T) {
	s, err := parse([]byte(validSizing), "sizing.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := &s.Resources[0]
	tests := []struct {
		n      int
		wantOK bool
		want   int
	}{
		{-1, false, 0}, {0, false, 0}, {1, true, 100}, {100, true, 100}, {101, true, 200},
		{300, true, 300}, {301, false, 0},
	}
	for _, tt := range tests {
		tier, ok := r.TierFor(tt.n)
		if ok != tt.wantOK {
			t.Fatalf("TierFor(%d) ok = %v, want %v", tt.n, ok, tt.wantOK)
		}
		if ok && tier.MaxNodes != tt.want {
			t.Fatalf("TierFor(%d) = %d, want %d", tt.n, tier.MaxNodes, tt.want)
		}
	}
}

func TestLoad(t *testing.T) {
	dp := providertest.NewMap(map[string][]byte{"components/x/sizing.yaml": []byte(validSizing)})
	s, err := Load(context.Background(), dp, "x", "components/x/sizing.yaml")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if s.Resources[0].Path != "operator.resources" {
		t.Fatalf("unexpected document: %+v", s)
	}
	if _, err := Load(context.Background(), dp, "x", "components/x/missing.yaml"); err == nil {
		t.Fatal("expected an error for a missing file")
	}
}

// TestRegistrySizingFilesLoad loads every sizing file the embedded registry
// references; the tier values themselves are validated empirically, not here.
func TestRegistrySizingFilesLoad(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range registry.Components {
		if c.Sizing.File == "" {
			continue
		}
		if _, err := Load(context.Background(), nil, c.Name, c.Sizing.File); err != nil {
			t.Errorf("component %q: %v", c.Name, err)
		}
	}
}

// TestRegistrySizingFilesShareBounds fails when two sizing files declare
// different maxNodes sets, so one count selects the same row in each.
func TestRegistrySizingFilesShareBounds(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	var all []resourceBounds
	for _, c := range registry.Components {
		if c.Sizing.File == "" {
			continue
		}
		sz, err := Load(context.Background(), nil, c.Name, c.Sizing.File)
		if err != nil {
			t.Fatalf("component %q: %v", c.Name, err)
		}
		all = append(all, boundsOf(c.Name, sz)...)
	}
	for _, msg := range differingBounds(all) {
		t.Error(msg)
	}
}

// The embedded registry may hold a single sizing file, which compares
// nothing, so the comparison is exercised on fixtures.
func TestDifferingBounds(t *testing.T) {
	parsed := func(doc string) *File {
		t.Helper()
		sz, err := parse([]byte(doc), "sizing.yaml")
		if err != nil {
			t.Fatal(err)
		}
		return sz
	}
	tests := []struct {
		name   string
		second string
		want   int
	}{
		{name: "equal bounds", second: validSizing},
		{name: "differing bounds", second: strings.Replace(validSizing, "maxNodes: 300", "maxNodes: 350", 1), want: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			all := append(boundsOf("first", parsed(validSizing)), boundsOf("second", parsed(tt.second))...)
			got := differingBounds(all)
			if len(got) != tt.want {
				t.Fatalf("differingBounds() = %v, want %d message(s)", got, tt.want)
			}
			if tt.want > 0 && (!strings.Contains(got[0], "second") || !strings.Contains(got[0], "350")) {
				t.Errorf("message %q does not name the differing resource and its bounds", got[0])
			}
		})
	}
}

type resourceBounds struct {
	name   string
	bounds []int
}

func boundsOf(component string, sz *File) []resourceBounds {
	out := make([]resourceBounds, 0, len(sz.Resources))
	for _, r := range sz.Resources {
		bounds := make([]int, 0, len(r.Tiers))
		for _, tier := range r.Tiers {
			bounds = append(bounds, tier.MaxNodes)
		}
		out = append(out, resourceBounds{name: component + " " + r.Path, bounds: bounds})
	}
	return out
}

// differingBounds names every entry whose bounds differ from the first's.
func differingBounds(all []resourceBounds) []string {
	var out []string
	for _, rb := range all {
		if !slices.Equal(rb.bounds, all[0].bounds) {
			out = append(out, fmt.Sprintf("%s declares bounds %v, but %s declares %v",
				rb.name, rb.bounds, all[0].name, all[0].bounds))
		}
	}
	return out
}

// TestRegistrySizingPathsAreSet fails when a request or limit a tier sets is
// set by none of its component's values files, so a typo, a key renamed by a
// chart bump or a dropped default cannot turn sizing into a silent no-op.
func TestRegistrySizingPathsAreSet(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	fsys := recipe.GetEmbeddedFS()
	for _, c := range registry.Components {
		if c.Sizing.File == "" {
			continue
		}
		sz, err := Load(context.Background(), nil, c.Name, c.Sizing.File)
		if err != nil {
			t.Fatalf("component %q: %v", c.Name, err)
		}
		files, err := fs.Glob(fsys, path.Join("components", c.Name, "values*.yaml"))
		if err != nil || len(files) == 0 {
			t.Fatalf("component %q: no values files (%v)", c.Name, err)
		}
		all := make([]map[string]any, 0, len(files))
		for _, f := range files {
			data, readErr := fs.ReadFile(fsys, f)
			if readErr != nil {
				t.Fatal(readErr)
			}
			var values map[string]any
			if yamlErr := yaml.Unmarshal(data, &values); yamlErr != nil {
				t.Fatalf("%s: %v", f, yamlErr)
			}
			all = append(all, values)
		}
		for _, missing := range unsetSizedFields(sz, all) {
			t.Errorf("component %q: no values file in %v sets %s", c.Name, files, missing)
		}
	}
}

// TestUnsetSizedFields pins the check on a limit the tiers set and no values
// file does.
func TestUnsetSizedFields(t *testing.T) {
	sz, err := parse([]byte(validSizing), "sizing.yaml")
	if err != nil {
		t.Fatal(err)
	}
	memory := func(fields ...string) map[string]any {
		resources := map[string]any{}
		for _, f := range fields {
			resources[f] = map[string]any{"memory": "1Gi"}
		}
		return map[string]any{"operator": map[string]any{"resources": resources}}
	}
	tests := []struct {
		name   string
		values []map[string]any
		want   []string
	}{
		{name: "both set in one file", values: []map[string]any{memory(Requests, Limits)}},
		{name: "set across files", values: []map[string]any{memory(Requests), memory(Limits)}},
		{name: "limit set nowhere", values: []map[string]any{memory(Requests)}, want: []string{"operator.resources.limits.memory"}},
		{name: "neither set", values: []map[string]any{{}},
			want: []string{"operator.resources.requests.memory", "operator.resources.limits.memory"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := unsetSizedFields(sz, tt.values); !slices.Equal(got, tt.want) {
				t.Errorf("unsetSizedFields() = %v, want %v", got, tt.want)
			}
		})
	}
}

// unsetSizedFields returns each <path>.<field>.memory a tier of sz sets that
// none of values sets.
func unsetSizedFields(sz *File, values []map[string]any) []string {
	var out []string
	for _, r := range sz.Resources {
		for _, field := range []string{Requests, Limits} {
			sized := false
			for i := range r.Tiers {
				if _, ok := r.Tiers[i].quantities()[field]; ok {
					sized = true
				}
			}
			dotted := r.Path + "." + field + ".memory"
			if sized && !slices.ContainsFunc(values, func(v map[string]any) bool { return hasPath(v, dotted) }) {
				out = append(out, dotted)
			}
		}
	}
	return out
}

func hasPath(m map[string]any, dotted string) bool {
	_, ok := valueAt(m, dotted)
	return ok
}

func valueAt(m map[string]any, dotted string) (any, bool) {
	var cur any = m
	for _, k := range strings.Split(dotted, ".") {
		next, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = next[k]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// TestRegistrySizingKeepsRequestsWithinLimits fails when a values file,
// merged over values.yaml as an overlay is, would end with its memory request
// above a tier's limit: every bundle of that file at a count in the tier would
// fail the request-within-limit check.
func TestRegistrySizingKeepsRequestsWithinLimits(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatal(err)
	}
	fsys := recipe.GetEmbeddedFS()
	quantity := func(m map[string]any, dotted string) (resource.Quantity, bool) {
		v, ok := valueAt(m, dotted)
		if !ok {
			return resource.Quantity{}, false
		}
		q, parseErr := resource.ParseQuantity(fmt.Sprint(v))
		return q, parseErr == nil
	}
	for _, c := range registry.Components {
		if c.Sizing.File == "" {
			continue
		}
		sz, err := Load(context.Background(), nil, c.Name, c.Sizing.File)
		if err != nil {
			t.Fatalf("component %q: %v", c.Name, err)
		}
		files, err := fs.Glob(fsys, path.Join("components", c.Name, "values*.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			// An overlay values file merges over values.yaml, as in a bundle.
			values, valErr := recipe.GetComponentValuesWithContext(context.Background(), nil,
				&recipe.ComponentRef{Name: c.Name, ValuesFile: f})
			if valErr != nil {
				t.Fatalf("%s: %v", f, valErr)
			}
			for _, r := range sz.Resources {
				req, hasReq := quantity(values, r.Path+"."+Requests+".memory")
				lim, hasLim := quantity(values, r.Path+"."+Limits+".memory")
				if !hasReq || !hasLim {
					continue
				}
				for i := range r.Tiers {
					set := r.Tiers[i].quantities()
					sizedReq, sizedLim := req, lim
					if q, ok := set[Requests]; ok && q.Cmp(sizedReq) < 0 {
						sizedReq = q
					}
					if q, ok := set[Limits]; ok && q.Cmp(sizedLim) < 0 {
						sizedLim = q
					}
					if sizedReq.Cmp(sizedLim) > 0 {
						t.Errorf("%s: %s request %s is above the limit %s at tier maxNodes %d",
							f, r.Path, sizedReq.String(), sizedLim.String(), r.Tiers[i].MaxNodes)
					}
				}
			}
		}
	}
}
