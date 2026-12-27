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
	stderrors "errors"
	"io/fs"
	"reflect"
	"strings"
	"sync"
	"testing"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/deprecation/deprecationtest"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// TestHydrateHealthCheckAsserts exercises the hydration step that loads
// registry-declared healthCheck.assertFile content onto each ComponentRef
// during recipe resolution. See issue #1219.
func TestHydrateHealthCheckAsserts(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	registry, err := GetComponentRegistryFor(provider)
	if err != nil {
		t.Fatalf("GetComponentRegistryFor: %v", err)
	}

	// nfd is one of the components with a registry-declared assertFile.
	if cfg := registry.Get("nfd"); cfg == nil || cfg.HealthCheck.AssertFile == "" {
		t.Fatalf("test precondition: nfd must have healthCheck.assertFile in registry")
	}

	tests := []struct {
		name        string
		refs        []ComponentRef
		wantContent func(string) bool
		wantSkip    bool // expect HealthCheckAsserts to remain empty
	}{
		{
			name: "hydrates from registry assertFile",
			refs: []ComponentRef{{Name: "nfd"}},
			wantContent: func(s string) bool {
				return strings.Contains(s, "apiVersion:") && strings.Contains(s, "chainsaw")
			},
		},
		{
			name:     "skip sentinel suppresses hydration",
			refs:     []ComponentRef{{Name: "nfd", HealthCheckSkip: true}},
			wantSkip: true,
		},
		{
			name: "inline HealthCheckAsserts is preserved (overlay wins)",
			refs: []ComponentRef{{
				Name:               "nfd",
				HealthCheckAsserts: "inline-overlay-content",
			}},
			wantContent: func(s string) bool { return s == "inline-overlay-content" },
		},
		{
			name:     "unknown component is a no-op",
			refs:     []ComponentRef{{Name: "does-not-exist-in-registry"}},
			wantSkip: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			refs := tt.refs
			if err := hydrateHealthCheckAsserts(provider, registry, refs); err != nil {
				t.Fatalf("hydrateHealthCheckAsserts: %v", err)
			}
			got := refs[0].HealthCheckAsserts
			if tt.wantSkip {
				if got != "" {
					t.Fatalf("expected empty HealthCheckAsserts, got %q", got)
				}
				return
			}
			if got == "" {
				t.Fatalf("expected hydrated HealthCheckAsserts, got empty")
			}
			if !tt.wantContent(got) {
				t.Fatalf("HealthCheckAsserts content did not satisfy predicate; got: %q", got)
			}
		})
	}
}

// TestHydrateHealthCheckAsserts_NilProvider verifies hydration falls back
// to the embedded default provider when nil is passed, matching the
// nil-fallback contract documented on applyRegistryDefaults.
func TestHydrateHealthCheckAsserts_NilProvider(t *testing.T) {
	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	refs := []ComponentRef{{Name: "nfd"}}
	if err := hydrateHealthCheckAsserts(nil, registry, refs); err != nil {
		t.Fatalf("hydrateHealthCheckAsserts(nil provider): %v", err)
	}
	if refs[0].HealthCheckAsserts == "" {
		t.Fatalf("expected hydrated HealthCheckAsserts with nil provider fallback")
	}
}

// TestMergeComponentRef_HealthCheckSkip verifies the suppression sentinel
// propagates through overlay merge with set-if-true semantics (mirrors
// Cleanup).
func TestMergeComponentRef_HealthCheckSkip(t *testing.T) {
	tests := []struct {
		name     string
		base     ComponentRef
		overlay  ComponentRef
		wantSkip bool
	}{
		{
			name:     "overlay sets skip",
			base:     ComponentRef{Name: "x"},
			overlay:  ComponentRef{Name: "x", HealthCheckSkip: true},
			wantSkip: true,
		},
		{
			name:     "base set, overlay unset preserves",
			base:     ComponentRef{Name: "x", HealthCheckSkip: true},
			overlay:  ComponentRef{Name: "x"},
			wantSkip: true,
		},
		{
			name:     "neither set",
			base:     ComponentRef{Name: "x"},
			overlay:  ComponentRef{Name: "x"},
			wantSkip: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeComponentRef(tt.base, tt.overlay)
			if got.HealthCheckSkip != tt.wantSkip {
				t.Fatalf("HealthCheckSkip = %v, want %v", got.HealthCheckSkip, tt.wantSkip)
			}
		})
	}
}

// fakeFailingProvider is a DataProvider stub whose ReadFile always fails.
// Used to exercise the wrapped-error path in hydrateHealthCheckAsserts.
type fakeFailingProvider struct {
	delegate DataProvider // registry reads still need to work
}

func (f *fakeFailingProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	// Allow registry.yaml reads through the delegate so the test can build
	// the registry; only fail when the hydrator tries to read the
	// assertFile path.
	if path == "registry.yaml" {
		return f.delegate.ReadFile(ctx, path)
	}
	return nil, fs.ErrNotExist
}

func (f *fakeFailingProvider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	return f.delegate.WalkDir(ctx, root, fn)
}

func (f *fakeFailingProvider) Source(path string) string { return f.delegate.Source(path) }

// TestHydrateHealthCheckAsserts_ReadError verifies the function wraps
// provider read errors with structured context (component name + path) so
// operators can pinpoint the offending registry entry.
func TestHydrateHealthCheckAsserts_ReadError(t *testing.T) {
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	registry, err := GetComponentRegistryFor(embedded)
	if err != nil {
		t.Fatalf("GetComponentRegistryFor: %v", err)
	}

	provider := &fakeFailingProvider{delegate: embedded}
	refs := []ComponentRef{{Name: "nfd"}}
	err = hydrateHealthCheckAsserts(provider, registry, refs)
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}
	// fs.ErrNotExist is not structured, so PropagateOrWrap falls back to
	// the supplied ErrCodeInternal fallback. A structured ReadFile error
	// (e.g., ErrCodeTimeout from a bounded ctx) would surface its inner
	// code instead — that path is exercised in the pkg/errors tests.
	if se.Code != errors.ErrCodeInternal {
		t.Fatalf("error code = %v, want ErrCodeInternal", se.Code)
	}
	// Component name + path are embedded in the message string so they
	// survive both the propagate and wrap branches of PropagateOrWrap
	// (the structured Context map is only populated by WrapWithContext,
	// which we deliberately don't use here).
	msg := se.Error()
	if !strings.Contains(msg, "nfd") {
		t.Fatalf("error message %q missing component name", msg)
	}
	if !strings.Contains(msg, "checks/nfd/health-check.yaml") {
		t.Fatalf("error message %q missing assertFile path", msg)
	}
}

// TestHydrateHealthCheckAsserts_RunsAlongsideExpectedResources verifies
// hydration is NOT skipped when the overlay also declared
// ExpectedResources. PR #1220 dropped the deployment validator's
// previous mutex (the chainsaw path used to only run when
// ExpectedResources was empty) so both paths now execute side-by-side
// with source-tagged output. The transitional skip added in PR #1234
// was removed in lockstep.
func TestHydrateHealthCheckAsserts_RunsAlongsideExpectedResources(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	registry, err := GetComponentRegistryFor(provider)
	if err != nil {
		t.Fatalf("GetComponentRegistryFor: %v", err)
	}
	refs := []ComponentRef{{
		Name: "nfd",
		ExpectedResources: []ExpectedResource{
			{Kind: "Deployment", Namespace: "node-feature-discovery", Name: "nfd-master"},
		},
	}}
	if err := hydrateHealthCheckAsserts(provider, registry, refs); err != nil {
		t.Fatalf("hydrateHealthCheckAsserts: %v", err)
	}
	if refs[0].HealthCheckAsserts == "" {
		t.Fatal("HealthCheckAsserts should be hydrated even when ExpectedResources is set " +
			"(both paths run side-by-side under the deployment validator's PR #1220 contract)")
	}
}

// TestHydrateHealthCheckAsserts_NoAssertFile verifies the no-op branch when
// a component is in the registry but has no healthCheck.assertFile declared.
// Uses a synthetic ComponentRegistry to isolate the branch from in-tree
// registry contents (every embedded component currently has an assertFile,
// so this branch is otherwise unreachable from the embedded fixture).
func TestHydrateHealthCheckAsserts_NoAssertFile(t *testing.T) {
	registry := &ComponentRegistry{
		Components: []ComponentConfig{{Name: "no-check-component"}},
		byName: map[string]*ComponentConfig{
			"no-check-component": {Name: "no-check-component"},
		},
	}
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	refs := []ComponentRef{{Name: "no-check-component"}}
	if err := hydrateHealthCheckAsserts(provider, registry, refs); err != nil {
		t.Fatalf("hydrateHealthCheckAsserts: %v", err)
	}
	if refs[0].HealthCheckAsserts != "" {
		t.Fatalf("HealthCheckAsserts should remain empty when registry has no assertFile, got %q",
			refs[0].HealthCheckAsserts)
	}
}

// TestMixinComponentRefSafeForMerge_RejectsHealthCheckSkip ensures a mixin
// cannot silently suppress hydration of an inherited check. The merge
// resolver must reject the offending field by name.
func TestMixinComponentRefSafeForMerge_RejectsHealthCheckSkip(t *testing.T) {
	ref := ComponentRef{Name: "x", HealthCheckSkip: true}
	field, ok := mixinComponentRefSafeForMerge(ref)
	if ok {
		t.Fatalf("expected mixin with HealthCheckSkip to be rejected")
	}
	if field != "healthCheckSkip" {
		t.Fatalf("expected offending field name 'healthCheckSkip', got %q", field)
	}
}

// editableAssertProvider serves one path from a content field that tests can
// edit between resolutions, counts its reads, and fails the first failFirst
// of them. Every other path reads from the embedded catalog.
type editableAssertProvider struct {
	delegate  DataProvider
	path      string
	failFirst int
	mu        sync.Mutex
	content   string
	reads     int
}

func (p *editableAssertProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if path != p.path {
		return p.delegate.ReadFile(ctx, path)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	if p.reads <= p.failFirst {
		return nil, fs.ErrNotExist
	}
	return []byte(p.content), nil
}

func (p *editableAssertProvider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	return p.delegate.WalkDir(ctx, root, fn)
}

func (p *editableAssertProvider) Source(path string) string { return p.delegate.Source(path) }

func (p *editableAssertProvider) edit(content string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.content = content
}

func (p *editableAssertProvider) readCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

// TestHydrateHealthCheckAsserts_AssertFileScope covers the assertFile cache:
// outside static validation every resolution reads through the provider, so
// an edit between two resolutions on one provider is seen; inside a scope
// hydration reads each check once, a failed read is retried, and the cache
// ends with the last scope on the provider.
func TestHydrateHealthCheckAsserts_AssertFileScope(t *testing.T) {
	const assertFile = "checks/nfd/health-check.yaml"
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")

	type step struct {
		edit    string // new content before resolving; empty keeps it
		begin   bool   // open a scope before resolving
		end     bool   // close the most recent open scope before resolving
		wantErr bool
		want    string
	}
	tests := []struct {
		name      string
		failFirst int
		steps     []step
		wantReads int
	}{
		{
			name: "no scope: edit between resolutions is seen",
			steps: []step{
				{edit: "v1", want: "v1"},
				{edit: "v2", want: "v2"},
			},
			wantReads: 2,
		},
		{
			name: "scope: repeated resolutions read once",
			steps: []step{
				{edit: "v1", begin: true, want: "v1"},
				{want: "v1"},
				{edit: "v2", want: "v1"},
			},
			wantReads: 1,
		},
		{
			name:      "scope: failed read is not cached",
			failFirst: 1,
			steps: []step{
				{edit: "v1", begin: true, wantErr: true},
				{want: "v1"},
				{want: "v1"},
			},
			wantReads: 2,
		},
		{
			name: "closing the scope reads through again",
			steps: []step{
				{edit: "v1", begin: true, want: "v1"},
				{edit: "v2", end: true, want: "v2"},
			},
			wantReads: 2,
		},
		{
			name: "scope stays open until its last user ends",
			steps: []step{
				{edit: "v1", begin: true, want: "v1"},
				{begin: true, want: "v1"},
				{edit: "v2", end: true, want: "v1"},
				{end: true, want: "v2"},
			},
			wantReads: 2,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			provider := &editableAssertProvider{delegate: embedded, path: assertFile, failFirst: tt.failFirst}
			t.Cleanup(func() { EvictCachedRegistry(provider) })
			var open []func()
			t.Cleanup(func() {
				for _, end := range open {
					end()
				}
			})

			for i, s := range tt.steps {
				if s.edit != "" {
					provider.edit(s.edit)
				}
				if s.end {
					open[len(open)-1]()
					open = open[:len(open)-1]
				}
				if s.begin {
					open = append(open, beginAssertFileScope(provider))
				}
				refs := []ComponentRef{{Name: "nfd"}}
				err := applyRegistryDefaults(provider, refs)
				if s.wantErr {
					if err == nil {
						t.Fatalf("step %d: applyRegistryDefaults() error = nil, want read failure", i)
					}
					continue
				}
				if err != nil {
					t.Fatalf("step %d: applyRegistryDefaults() error = %v", i, err)
				}
				if got := refs[0].HealthCheckAsserts; got != s.want {
					t.Fatalf("step %d: HealthCheckAsserts = %q, want %q", i, got, s.want)
				}
			}
			if got := provider.readCount(); got != tt.wantReads {
				t.Fatalf("reads of %s = %d, want %d", assertFile, got, tt.wantReads)
			}
			if len(open) == 0 && assertFileScopeFor(provider) != nil {
				t.Fatal("assertFile scope still open after every user ended")
			}
		})
	}
}

// TestComponentRefInferenceGatewayHandling covers each place a ComponentRef is
// handled field by field: a merged overlay's declaration replaces the base's,
// a mixin may not declare one (it would turn a chained component into the
// recipe's gateway with no signal at the composing leaf), and a clone shares
// no storage with its source.
func TestComponentRefInferenceGatewayHandling(t *testing.T) {
	base := ComponentRef{Name: "gw", InferenceGateway: &InferenceGatewayConfig{GatewayClass: "base"}}

	t.Run("an overlay's declaration replaces the base's", func(t *testing.T) {
		got := mergeComponentRef(base, ComponentRef{Name: "gw",
			InferenceGateway: &InferenceGatewayConfig{GatewayClass: "overlay"}})
		if got.InferenceGateway == nil || got.InferenceGateway.GatewayClass != "overlay" {
			t.Errorf("merged InferenceGateway = %+v, want gatewayClass overlay", got.InferenceGateway)
		}
	})
	t.Run("an overlay without one keeps the base's", func(t *testing.T) {
		got := mergeComponentRef(base, ComponentRef{Name: "gw"})
		if got.InferenceGateway == nil || got.InferenceGateway.GatewayClass != "base" {
			t.Errorf("merged InferenceGateway = %+v, want gatewayClass base", got.InferenceGateway)
		}
	})
	t.Run("a mixin may not declare one on a chained ref", func(t *testing.T) {
		field, ok := mixinComponentRefSafeForMerge(ComponentRef{Name: "gw",
			InferenceGateway: &InferenceGatewayConfig{GatewayClass: "mixin"}})
		if ok || field != "inferenceGateway" {
			t.Errorf("mixinComponentRefSafeForMerge() = %q, %v, want inferenceGateway, false", field, ok)
		}
	})
	t.Run("a clone shares no storage", func(t *testing.T) {
		clone := cloneComponentRef(base)
		clone.InferenceGateway.GatewayClass = "mutated"
		if base.InferenceGateway.GatewayClass != "base" {
			t.Errorf("source gatewayClass = %q after mutating the clone", base.InferenceGateway.GatewayClass)
		}
	})
}

// TestInferenceGatewayRefs covers a recipe file written before componentRefs
// carried inferenceGateway: the validators' copy of its refs takes the
// declaration from the registry the recipe was loaded with, so they do not
// skip a gateway the file names. The registry is read only when no enabled ref
// declares a gateway, and the recipe's own refs are left as they are.
func TestInferenceGatewayRefs(t *testing.T) {
	const registry = "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
		"- name: gw\n  displayName: Gateway\n  inferenceGateway:\n    gatewayClass: registry-class\n" +
		"  helm:\n    defaultRepository: https://charts.example.com\n" +
		"- name: plain\n  displayName: Plain\n  helm:\n    defaultRepository: https://charts.example.com\n"
	dp := newInMemoryProvider("inference-gateway-refs", map[string][]byte{"registry.yaml": []byte(registry)})
	t.Cleanup(func() { EvictCachedRegistry(dp) })

	disabled := ComponentRef{Name: "gw", Overrides: map[string]any{"enabled": false}}
	tests := []struct {
		name string
		refs []ComponentRef
		want []*InferenceGatewayConfig
	}{
		{"filled from the registry", []ComponentRef{{Name: "gw"}, {Name: "plain"}},
			[]*InferenceGatewayConfig{{GatewayClass: "registry-class"}, nil}},
		{"a disabled ref is left alone", []ComponentRef{disabled}, []*InferenceGatewayConfig{nil}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RecipeResult{ComponentRefs: tt.refs}
			r.BindDataProvider(dp)
			got, err := r.InferenceGatewayRefs()
			if err != nil {
				t.Fatalf("InferenceGatewayRefs() = %v", err)
			}
			for i := range got {
				if !reflect.DeepEqual(got[i].InferenceGateway, tt.want[i]) {
					t.Errorf("%s InferenceGateway = %+v, want %+v", got[i].Name, got[i].InferenceGateway, tt.want[i])
				}
				if r.ComponentRefs[i].InferenceGateway != nil {
					t.Errorf("the recipe's own %s ref was changed", r.ComponentRefs[i].Name)
				}
			}
		})
	}

	t.Run("a partial declaration is completed from the registry", func(t *testing.T) {
		r := &RecipeResult{ComponentRefs: []ComponentRef{
			{Name: "gw", InferenceGateway: &InferenceGatewayConfig{Gateway: "edge"}}, {Name: "plain"},
		}}
		r.BindDataProvider(dp)
		got, err := r.InferenceGatewayRefs()
		want := &InferenceGatewayConfig{GatewayClass: "registry-class", Gateway: "edge"}
		if err != nil || !reflect.DeepEqual(got[0].InferenceGateway, want) || got[1].InferenceGateway != nil {
			t.Errorf("InferenceGatewayRefs() = %+v, %v, want gw completed to %+v and plain left alone", got, err, want)
		}
	})
	t.Run("a recipe that carries a declaration still needs its registry", func(t *testing.T) {
		r := &RecipeResult{ComponentRefs: []ComponentRef{
			{Name: "gw", InferenceGateway: &InferenceGatewayConfig{GatewayClass: "own"}},
		}, provider: failingRegistryProvider{}}
		_, err := r.InferenceGatewayRefs()
		errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	})
	t.Run("a deprecated override keeps the registry declaration under it", func(t *testing.T) {
		// An older recipe could set only the Gateway name through the
		// override and rely on the registry for the class.
		partial := map[string]any{InferenceGatewayOverrideKey: map[string]any{"gateway": "edge"}}
		r := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "gw", Overrides: partial}}}
		r.BindDataProvider(dp)
		got, err := r.InferenceGatewayRefs()
		if err != nil || !reflect.DeepEqual(got[0].InferenceGateway, &InferenceGatewayConfig{GatewayClass: "registry-class"}) {
			t.Errorf("InferenceGatewayRefs() = %+v, %v, want the registry declaration beside the override", got, err)
		}
	})
	t.Run("a registry that cannot be read is an error", func(t *testing.T) {
		r := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "gw"}}, provider: failingRegistryProvider{}}
		_, err := r.InferenceGatewayRefs()
		errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	})
	t.Run("the filled declaration shares no storage with the registry", func(t *testing.T) {
		r := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "gw"}}}
		r.BindDataProvider(dp)
		got, err := r.InferenceGatewayRefs()
		if err != nil {
			t.Fatalf("InferenceGatewayRefs() = %v", err)
		}
		got[0].InferenceGateway.GatewayClass = "mutated"
		reg, err := GetComponentRegistryFor(dp)
		if err != nil {
			t.Fatalf("GetComponentRegistryFor() = %v", err)
		}
		if class := reg.Get("gw").InferenceGateway.GatewayClass; class != "registry-class" {
			t.Errorf("registry gatewayClass = %q after mutating the copy", class)
		}
	})
}

// TestInferenceGatewayOverrideIsDeprecated covers the notice the deprecated
// override owes: an enabled ref that uses it warns, at resolution and when a
// recipe's refs are read for the validators, and the typed declaration and a
// disabled ref do not.
func TestInferenceGatewayOverrideIsDeprecated(t *testing.T) {
	var seen []deprecation.Notice
	previous := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) { seen = append(seen, n) }
	t.Cleanup(func() { warnDeprecated = previous })

	override := map[string]any{InferenceGatewayOverrideKey: map[string]any{"gatewayClass": "legacy"}}
	tests := []struct {
		name string
		ref  ComponentRef
		want bool
	}{
		{"an enabled ref with the override", ComponentRef{Name: "gw", Overrides: override}, true},
		{"the typed declaration", ComponentRef{Name: "gw",
			InferenceGateway: &InferenceGatewayConfig{GatewayClass: "typed"}}, false},
		{"a disabled ref with the override", ComponentRef{Name: "gw",
			Overrides: map[string]any{"enabled": false, InferenceGatewayOverrideKey: override[InferenceGatewayOverrideKey]}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen = nil
			warnInferenceGatewayOverride([]ComponentRef{tt.ref})
			if got := len(seen) == 1 && seen[0].RemovedIn == "v2.0.0" &&
				seen[0].Anchor == inferenceGatewayOverrideAnchor; got != tt.want {
				t.Errorf("notices = %+v, want a v2.0.0 notice: %v", seen, tt.want)
			}
		})
	}

	t.Run("the notice links to its deprecations.md entry", func(t *testing.T) {
		if _, ok := deprecationtest.Entries(t)[inferenceGatewayOverrideAnchor]; !ok {
			t.Errorf("anchor %q names no deprecations.md heading", inferenceGatewayOverrideAnchor)
		}
	})
	t.Run("reading a recipe's refs for the validators warns", func(t *testing.T) {
		seen = nil
		r := &RecipeResult{ComponentRefs: []ComponentRef{{Name: "gw", Overrides: override,
			InferenceGateway: &InferenceGatewayConfig{GatewayClass: "typed"}}}}
		if _, err := r.InferenceGatewayRefs(); err != nil || len(seen) != 1 {
			t.Errorf("InferenceGatewayRefs() = %v with notices %+v, want one notice", err, seen)
		}
	})
}

func TestFillInferenceGateways(t *testing.T) {
	registry := &ComponentRegistry{byName: map[string]*ComponentConfig{
		"edge": {Name: "edge", Helm: HelmConfig{DefaultNamespace: "edge-system"},
			InferenceGateway: &InferenceGatewayConfig{GatewayClass: "edge-class", Gateway: "edge-gateway"}},
		"other": {Name: "other", Helm: HelmConfig{DefaultNamespace: "other-system"}},
	}}

	t.Run("a declaration on any ref fills no other ref", func(t *testing.T) {
		refs := []ComponentRef{{Name: "other", InferenceGateway: &InferenceGatewayConfig{GatewayClass: "other-class"}}, {Name: "edge"}}
		got := FillInferenceGateways(registry, refs)
		if got[0].InferenceGateway == nil || got[0].InferenceGateway.GatewayClass != "other-class" {
			t.Errorf("other's InferenceGateway = %+v, want its own other-class", got[0].InferenceGateway)
		}
		if got[1].InferenceGateway != nil {
			t.Errorf("edge's InferenceGateway = %+v, want none beside the declared gateway", got[1].InferenceGateway)
		}
	})

	t.Run("a declaration on a disabled ref fills as if absent", func(t *testing.T) {
		refs := []ComponentRef{{Name: "other", InferenceGateway: &InferenceGatewayConfig{GatewayClass: "other-class"},
			Overrides: map[string]any{componentEnabledOverrideKey: false}}, {Name: "edge"}}
		got := FillInferenceGateways(registry, refs)
		if got[1].InferenceGateway == nil || got[1].InferenceGateway.GatewayClass != "edge-class" {
			t.Errorf("edge's InferenceGateway = %+v, want edge-class from the registry", got[1].InferenceGateway)
		}
	})

	t.Run("the result does not alias the input", func(t *testing.T) {
		refs := []ComponentRef{{Name: "other", InferenceGateway: &InferenceGatewayConfig{GatewayClass: "other-class"}}}
		got := FillInferenceGateways(nil, refs)
		got[0].InferenceGateway.GatewayClass = "changed"
		if refs[0].InferenceGateway.GatewayClass != "other-class" {
			t.Errorf("input GatewayClass = %q after changing the result, want other-class", refs[0].InferenceGateway.GatewayClass)
		}
	})

	t.Run("an undeclared ref takes the registry's declaration and nothing else", func(t *testing.T) {
		got := FillInferenceGateways(registry, []ComponentRef{{Name: "edge"}, {Name: "other"}})
		if got[0].InferenceGateway == nil || got[0].InferenceGateway.GatewayClass != "edge-class" {
			t.Errorf("InferenceGateway = %+v, want edge-class", got[0].InferenceGateway)
		}
		if got[0].Namespace != "" || got[1].Namespace != "" || got[1].InferenceGateway != nil {
			t.Errorf("refs = %+v, want no namespace filled and other left alone", got)
		}
	})

	t.Run("a partial declaration is completed field-wise", func(t *testing.T) {
		got := FillInferenceGateways(registry, []ComponentRef{{Name: "edge", InferenceGateway: &InferenceGatewayConfig{Gateway: "other"}}})
		want := &InferenceGatewayConfig{GatewayClass: "edge-class", Gateway: "other"}
		if !reflect.DeepEqual(got[0].InferenceGateway, want) {
			t.Errorf("InferenceGateway = %+v, want %+v", got[0].InferenceGateway, want)
		}
	})
}
