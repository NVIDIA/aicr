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
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The leaf whose file the probe substitutes. A probe built from its criteria
// resolves the real base and registry; the probe drops the leaf's
// platform-kubeflow mixin, as the fragment instructs, and keeps its others.
const (
	nvcreProbeOverlay     = "h100-eks-ubuntu-training-kubeflow"
	nvcreProbeOverlayPath = "overlays/" + nvcreProbeOverlay + ".yaml"
	nvcreTrainerComponent = "kubeflow-trainer"
	nvcrePrometheusCRDs   = "prometheus-operator-crds"
	catalogPath           = "../../docs/user/component-catalog.md"
	catalogHeading        = "## Enabling NVCRE"
)

// nvcreWiringProblems reports what a resolved recipe is missing for nvcre to
// install as documented. It reads the resolved spec rather than overlay
// source because a requirement can be satisfied indirectly: values arrive
// by file reference, and Trainer can arrive from a base or mixin as well as
// from the overlay's own ref.
//
// A recipe that does not reference nvcre has nothing to answer for and
// reports nothing, which is what lets this run over every overlay.
//
// Each problem names the missing piece, because all three failures are quiet
// at install time. The component comes up either way and then reports
// unhealthy for a reason that points somewhere else entirely.
func nvcreWiringProblems(ctx context.Context, result *RecipeResult) []string {
	ref := result.GetComponentRef("nvcre")
	if ref == nil {
		return nil
	}

	var problems []string
	if ref.ValuesFile != nvcreValuesFile {
		problems = append(problems, "componentRef nvcre must set valuesFile: "+nvcreValuesFile+
			" (got "+orNone(ref.ValuesFile)+"); component values are never discovered from the "+
			"component name, so without it the chart defaults render")
	}
	if !slices.Contains(result.DeploymentOrder, nvcreTrainerComponent) {
		problems = append(problems, "no "+nvcreTrainerComponent+" in the resolved recipe; nvcre drives "+
			"its benchmarks through Kubeflow Trainer and the chart does not install it, so the overlay "+
			"must declare it at a version NVCRE supports, as the Enabling NVCRE fragment in "+
			"docs/user/component-catalog.md does")
	}
	if !slices.Contains(ref.DependencyRefs, nvcreTrainerComponent) {
		problems = append(problems, "componentRef nvcre must list "+nvcreTrainerComponent+
			" in dependencyRefs (got "+orNone(strings.Join(ref.DependencyRefs, ", "))+
			"); without the edge nvcre can deploy before the Trainer CRDs establish")
	}

	// Only ask for the CRDs when the monitor is actually on. The shipped
	// values file turns it off, so the usual answer is that this does not
	// apply — but a --set or an inline override can turn it back on, and then
	// install fails on a missing CRD rather than on anything named nvcre.
	values, err := result.GetValuesForComponentWithContext(ctx, "nvcre")
	if err != nil {
		return append(problems, "cannot resolve nvcre values: "+err.Error())
	}
	if nvcreServiceMonitorEnabled(values) && !slices.Contains(ref.DependencyRefs, nvcrePrometheusCRDs) {
		problems = append(problems, "the chart's ServiceMonitor is left on (metrics.serviceMonitor.enabled "+
			"is not explicitly false), so componentRef nvcre must "+
			"list "+nvcrePrometheusCRDs+" in dependencyRefs (got "+
			orNone(strings.Join(ref.DependencyRefs, ", "))+"); the ServiceMonitor kind does not exist "+
			"without them and install fails rendering it")
	}
	return problems
}

// nvcreServiceMonitorEnabled reports whether resolved values leave the chart's
// ServiceMonitor on. The chart defaults it to true, so only an explicit false
// counts as off: values that drop the setting render the monitor just as surely
// as values that ask for it, and need the same CRDs present to install.
func nvcreServiceMonitorEnabled(values map[string]any) bool {
	metrics, ok := values["metrics"].(map[string]any)
	if !ok {
		return true
	}
	serviceMonitor, ok := metrics["serviceMonitor"].(map[string]any)
	if !ok {
		return true
	}
	enabled, ok := serviceMonitor["enabled"].(bool)
	if !ok {
		return true
	}
	return enabled
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// TestNVCREDocumentedWiringResolves runs the guard over the fragment the
// catalog tells adopters to copy, resolved through the real resolver rather
// than read as text. The fragment is extracted from the document instead of
// restated here, so the thing under test is the thing a reader copies: the
// review that prompted this found the documentation itself wrong for several
// revisions, which a hand-copied duplicate would have reproduced rather than
// caught.
func TestNVCREDocumentedWiringResolves(t *testing.T) {
	t.Cleanup(ResetMetadataStoreForTesting)
	t.Cleanup(ResetComponentRegistryForTesting)

	ctx := t.Context()
	fragment := readEnablingNVCREFragment(t)

	result := buildNVCREProbe(t, ctx, fragment)
	if problems := nvcreWiringProblems(ctx, result); len(problems) > 0 {
		t.Errorf("the Enabling NVCRE fragment in %s does not resolve to a working wiring:\n  - %s",
			catalogPath, strings.Join(problems, "\n  - "))
	}

	// The fragment exists to hold a Trainer version, so the resolved recipe
	// must carry the fragment's version and manifests rather than the
	// mixin's or the registry's.
	i := slices.IndexFunc(fragment.ComponentRefs, func(r nvcreFragmentRef) bool { return r.Name == nvcreTrainerComponent })
	if i < 0 {
		t.Fatalf("the fragment in %s declares no %s componentRef", catalogPath, nvcreTrainerComponent)
	}
	want := fragment.ComponentRefs[i]
	got := result.GetComponentRef(nvcreTrainerComponent)
	if got == nil {
		t.Fatalf("the resolved recipe has no %s componentRef", nvcreTrainerComponent)
	}
	if got.Version != want.Version {
		t.Errorf("resolved %s version = %q, want the fragment's %q", nvcreTrainerComponent, got.Version, want.Version)
	}
	if !slices.Equal(got.ManifestFiles, want.ManifestFiles) {
		t.Errorf("resolved %s manifestFiles = %v, want the fragment's %v",
			nvcreTrainerComponent, got.ManifestFiles, want.ManifestFiles)
	}
}

// TestNVCREWiringGuardNamesTheMissingPiece pins that each way of getting the
// wiring wrong is reported, and reported specifically. A guard that only said
// "nvcre is misconfigured" would leave the adopter where they started, since
// all three mistakes present identically on the cluster.
func TestNVCREWiringGuardNamesTheMissingPiece(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(spec *nvcreFragmentSpec)
		wantMsg string
	}{
		{
			// The dangerous one, because resolution succeeds. The chart
			// defaults render: a ServiceMonitor the catalog says is off, and
			// a release-prefixed Deployment the health check cannot match.
			name:    "no valuesFile",
			mutate:  func(s *nvcreFragmentSpec) { s.ComponentRefs[0].ValuesFile = "" },
			wantMsg: "must set valuesFile",
		},
		{
			name: "no Trainer source",
			mutate: func(s *nvcreFragmentSpec) {
				s.ComponentRefs = slices.DeleteFunc(s.ComponentRefs, func(r nvcreFragmentRef) bool {
					return r.Name == nvcreTrainerComponent
				})
			},
			wantMsg: "no kubeflow-trainer in the resolved recipe",
		},
		{
			name:    "no Trainer dependency edge",
			mutate:  func(s *nvcreFragmentSpec) { s.ComponentRefs[0].DependencyRefs = nil },
			wantMsg: "must list kubeflow-trainer in dependencyRefs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(ResetMetadataStoreForTesting)
			t.Cleanup(ResetComponentRegistryForTesting)

			ctx := t.Context()
			fragment := readEnablingNVCREFragment(t)
			tt.mutate(&fragment)

			result, err := buildNVCREProbeOrErr(ctx, t, fragment)
			if err != nil {
				// Dropping the Trainer source can fail resolution outright
				// rather than resolve to a recipe missing it, because
				// dependencyRefs naming an absent component is an error. Both
				// are a caught mistake; only silence would be a failure.
				if !strings.Contains(err.Error(), nvcreTrainerComponent) {
					t.Fatalf("resolution failed without naming %s: %v", nvcreTrainerComponent, err)
				}
				return
			}

			problems := nvcreWiringProblems(ctx, result)
			if len(problems) == 0 {
				t.Fatalf("guard accepted a recipe with %s", tt.name)
			}
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, tt.wantMsg) }) {
				t.Errorf("no problem mentioned %q; got:\n  - %s", tt.wantMsg, strings.Join(problems, "\n  - "))
			}
		})
	}
}

// The chart turns the ServiceMonitor on by default, so every way of not saying
// "false" has to read as on. Reading an absent setting as off would let a
// values file that quietly drops it satisfy the guard while the cluster still
// renders a ServiceMonitor whose CRDs were never required.
func TestNVCREServiceMonitorDefaultsToEnabled(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]any
		want   bool
	}{
		{"explicitly disabled", map[string]any{"metrics": map[string]any{
			"serviceMonitor": map[string]any{"enabled": false}}}, false},
		{"explicitly enabled", map[string]any{"metrics": map[string]any{
			"serviceMonitor": map[string]any{"enabled": true}}}, true},
		{"enabled key dropped", map[string]any{"metrics": map[string]any{
			"serviceMonitor": map[string]any{}}}, true},
		{"serviceMonitor block dropped", map[string]any{"metrics": map[string]any{}}, true},
		{"metrics block dropped", map[string]any{}, true},
		{"values never applied", nil, true},
		{"enabled is not a bool", map[string]any{"metrics": map[string]any{
			"serviceMonitor": map[string]any{"enabled": "false"}}}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := nvcreServiceMonitorEnabled(tt.values); got != tt.want {
				t.Errorf("nvcreServiceMonitorEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestNVCREServiceMonitorRequiresPrometheusCRDs covers the fourth requirement,
// which the documented fragment cannot exercise because the shipped values
// file keeps the monitor off. Turning it on is the documented escape hatch, so
// the guard has to hold for the recipe that takes it.
func TestNVCREServiceMonitorRequiresPrometheusCRDs(t *testing.T) {
	t.Cleanup(ResetMetadataStoreForTesting)
	t.Cleanup(ResetComponentRegistryForTesting)

	ctx := t.Context()
	fragment := readEnablingNVCREFragment(t)
	// overrides, not a values file: merge order is base values -> valuesFile
	// -> overrides, so this is the recipe-level equivalent of the
	// `--set cre:metrics.serviceMonitor.enabled=true` the catalog documents.
	fragment.ComponentRefs[0].Overrides = map[string]any{
		"metrics": map[string]any{"serviceMonitor": map[string]any{"enabled": true}},
	}

	result := buildNVCREProbe(t, ctx, fragment)

	values, err := result.GetValuesForComponentWithContext(ctx, "nvcre")
	if err != nil {
		t.Fatalf("GetValuesForComponentWithContext: %v", err)
	}
	if !nvcreServiceMonitorEnabled(values) {
		t.Fatal("fixture no longer enables the ServiceMonitor, so the guard below proves nothing")
	}

	problems := nvcreWiringProblems(ctx, result)
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, nvcrePrometheusCRDs) }) {
		t.Errorf("enabling the ServiceMonitor without %s was accepted; got:\n  - %s",
			nvcrePrometheusCRDs, strings.Join(problems, "\n  - "))
	}

	fragment.ComponentRefs[0].DependencyRefs = append(fragment.ComponentRefs[0].DependencyRefs, nvcrePrometheusCRDs)
	withCRDs := buildNVCREProbe(t, ctx, fragment)
	for _, p := range nvcreWiringProblems(ctx, withCRDs) {
		if strings.Contains(p, nvcrePrometheusCRDs) {
			t.Errorf("declaring %s did not satisfy the guard: %s", nvcrePrometheusCRDs, p)
		}
	}
}

// nvcreFragmentSpec is the documented fragment's shape: the spec keys it sets
// on an overlay that already inherits a stock base.
type nvcreFragmentSpec struct {
	Mixins        []string           `yaml:"mixins"`
	ComponentRefs []nvcreFragmentRef `yaml:"componentRefs"`
}

type nvcreFragmentRef struct {
	Name           string         `yaml:"name"`
	Type           string         `yaml:"type"`
	Version        string         `yaml:"version,omitempty"`
	ValuesFile     string         `yaml:"valuesFile,omitempty"`
	ManifestFiles  []string       `yaml:"manifestFiles,omitempty"`
	DependencyRefs []string       `yaml:"dependencyRefs,omitempty"`
	Overrides      map[string]any `yaml:"overrides,omitempty"`
}

// readEnablingNVCREFragment returns the first YAML block under the catalog's
// Enabling NVCRE heading.
func readEnablingNVCREFragment(t *testing.T) nvcreFragmentSpec {
	t.Helper()

	// Strict, because buildNVCREProbeOrErr re-encodes only the fields
	// nvcreFragmentRef models: a key the fragment gains, such as one
	// TestNVCRETrainerRefMatchesMixin makes it copy from the mixin, must fail
	// here rather than be dropped before the resolver sees it.
	var doc struct {
		Spec nvcreFragmentSpec `yaml:"spec"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(readEnablingNVCREFragmentYAML(t)))
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("%s: the documented fragment does not decode into the shape the probe resolves "+
			"(add any new field to nvcreFragmentRef and buildNVCREProbeOrErr): %v", catalogPath, err)
	}
	if len(doc.Spec.ComponentRefs) == 0 || doc.Spec.ComponentRefs[0].Name != "nvcre" {
		t.Fatalf("%s: the fragment under %q no longer declares an nvcre componentRef first",
			catalogPath, catalogHeading)
	}
	return doc.Spec
}

// readEnablingNVCREFragmentYAML returns the raw text of that block.
func readEnablingNVCREFragmentYAML(t *testing.T) []byte {
	t.Helper()

	raw, err := os.ReadFile(filepath.Clean(catalogPath))
	if err != nil {
		t.Fatalf("read %s: %v", catalogPath, err)
	}
	_, after, found := strings.Cut(string(raw), catalogHeading)
	if !found {
		t.Fatalf("%s has no %q heading; the fragment this test reads has moved", catalogPath, catalogHeading)
	}
	_, after, found = strings.Cut(after, "```yaml\n")
	if !found {
		t.Fatalf("%s: no YAML block under %q", catalogPath, catalogHeading)
	}
	body, _, found := strings.Cut(after, "```")
	if !found {
		t.Fatalf("%s: unterminated YAML block under %q", catalogPath, catalogHeading)
	}
	return []byte(body)
}

// buildNVCREProbe resolves the fragment and fails the test if it cannot.
func buildNVCREProbe(t *testing.T, ctx context.Context, fragment nvcreFragmentSpec) *RecipeResult {
	t.Helper()

	result, err := buildNVCREProbeOrErr(ctx, t, fragment)
	if err != nil {
		t.Fatalf("resolving the nvcre probe overlay: %v", err)
	}
	return result
}

// buildNVCREProbeOrErr splices the fragment into a real leaf overlay and
// resolves it. Substituting one file rather than synthesizing a whole data set
// is what keeps the real base, mixins, and registry in play — the guard is
// meant to catch a wiring mistake against the catalog AICR actually ships, not
// against a fixture that agrees with it by construction.
func buildNVCREProbeOrErr(ctx context.Context, t *testing.T, fragment nvcreFragmentSpec) (*RecipeResult, error) {
	t.Helper()

	base := map[string]any{}
	raw, err := GetEmbeddedFS().ReadFile(nvcreProbeOverlayPath)
	if err != nil {
		t.Fatalf("read %s: %v", nvcreProbeOverlayPath, err)
	}
	if err = yaml.Unmarshal(raw, &base); err != nil {
		t.Fatalf("parse %s: %v", nvcreProbeOverlayPath, err)
	}

	spec, ok := base["spec"].(map[string]any)
	if !ok {
		t.Fatalf("%s has no spec block", nvcreProbeOverlayPath)
	}
	// The fragment tells the reader to leave platform-kubeflow out, since it
	// declares kubeflow-trainer itself; the probe leaf's other mixins stay.
	var mixins []any
	if baseMixins, ok := spec["mixins"].([]any); ok {
		for _, m := range baseMixins {
			if m != "platform-kubeflow" {
				mixins = append(mixins, m)
			}
		}
	}
	for _, m := range fragment.Mixins {
		if !slices.Contains(mixins, any(m)) {
			mixins = append(mixins, m)
		}
	}
	spec["mixins"] = mixins
	refs := make([]any, 0, len(fragment.ComponentRefs))
	for _, ref := range fragment.ComponentRefs {
		encoded := map[string]any{"name": ref.Name, "type": ref.Type}
		if ref.Version != "" {
			encoded["version"] = ref.Version
		}
		if ref.ValuesFile != "" {
			encoded["valuesFile"] = ref.ValuesFile
		}
		if len(ref.ManifestFiles) > 0 {
			encoded["manifestFiles"] = ref.ManifestFiles
		}
		if len(ref.DependencyRefs) > 0 {
			encoded["dependencyRefs"] = ref.DependencyRefs
		}
		if len(ref.Overrides) > 0 {
			encoded["overrides"] = ref.Overrides
		}
		refs = append(refs, encoded)
	}
	spec["componentRefs"] = refs

	patched, err := yaml.Marshal(base)
	if err != nil {
		t.Fatalf("marshal probe overlay: %v", err)
	}

	criteria := NewCriteria()
	criteria.Service = CriteriaServiceEKS
	criteria.Accelerator = CriteriaAcceleratorH100
	criteria.OS = CriteriaOSUbuntu
	criteria.Intent = CriteriaIntentTraining
	criteria.Platform = CriteriaPlatformKubeflow

	provider := &fileOverrideProvider{
		base:      NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
		overrides: map[string][]byte{nvcreProbeOverlayPath: patched},
	}
	return NewBuilder(WithDataProvider(provider)).BuildFromCriteria(ctx, criteria)
}

// fileOverrideProvider serves a few files from memory and delegates the rest,
// so a test can change one overlay without restating the catalog around it.
type fileOverrideProvider struct {
	base      DataProvider
	overrides map[string][]byte
}

func (p *fileOverrideProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if content, ok := p.overrides[path]; ok {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return content, nil
	}
	return p.base.ReadFile(ctx, path)
}

// WalkDir delegates unchanged. Every override replaces a file the base already
// walks, so the walk needs no entries added; an override at a new path would
// be invisible to callers that discover files by walking.
func (p *fileOverrideProvider) WalkDir(ctx context.Context, root string, fn fs.WalkDirFunc) error {
	return p.base.WalkDir(ctx, root, fn)
}

func (p *fileOverrideProvider) Source(path string) string {
	if _, ok := p.overrides[path]; ok {
		return "test override: " + path
	}
	return p.base.Source(path)
}

// TestNVCRETrainerRefMatchesMixin keeps every copy of platform-kubeflow's
// kubeflow-trainer ref, in an NVCRE-adopting overlay and in the catalog
// fragment, in step with the mixin. A copy exists only to hold the Trainer
// version NVCRE supports (#3949), so the version is the one field allowed to
// differ from the mixin, and every copy must hold the same one. An adopting
// overlay that composes the mixin instead carries no copy.
func TestNVCRETrainerRefMatchesMixin(t *testing.T) {
	const (
		mixinName = "platform-kubeflow"
		mixinPath = "mixins/" + mixinName + ".yaml"
	)

	embedded := func(t *testing.T, path string) []byte {
		t.Helper()
		raw, err := GetEmbeddedFS().ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return raw
	}

	mixin := rawTrainerRef(t, mixinPath, embedded(t, mixinPath))
	copies := map[string]map[string]any{
		catalogPath: rawTrainerRef(t, catalogPath, readEnablingNVCREFragmentYAML(t)),
	}
	for _, path := range nvcreAdoptingOverlays {
		raw := embedded(t, path)
		var doc struct {
			Spec struct {
				Mixins        []string         `yaml:"mixins"`
				ComponentRefs []map[string]any `yaml:"componentRefs"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		declares := slices.ContainsFunc(doc.Spec.ComponentRefs, func(r map[string]any) bool {
			return r["name"] == nvcreTrainerComponent
		})
		switch {
		case declares:
			copies[path] = rawTrainerRef(t, path, raw)
		case !slices.Contains(doc.Spec.Mixins, mixinName):
			t.Errorf("%s adopts nvcre but neither composes %s nor declares %s",
				path, mixinName, nvcreTrainerComponent)
		}
	}
	for _, p := range nvcreTrainerRefDrift(mixin, copies) {
		t.Error(p)
	}
}

// TestNVCRETrainerRefDrift pins that the comparison sees every key, not only
// the ones the documented fragment happens to use.
func TestNVCRETrainerRefDrift(t *testing.T) {
	mixinRef := func() map[string]any {
		return map[string]any{
			"name":           nvcreTrainerComponent,
			"type":           "Helm",
			"valuesFile":     "components/kubeflow-trainer/values.yaml",
			"manifestFiles":  []any{"components/kubeflow-trainer/manifests/runtime.yaml"},
			"dependencyRefs": []any{"cert-manager"},
		}
	}
	held := func(version string) map[string]any {
		ref := mixinRef()
		ref["version"] = version
		return ref
	}

	tests := []struct {
		name    string
		mixin   map[string]any
		leaf    map[string]any
		catalog map[string]any
		wantMsg string
	}{
		{"in step", mixinRef(), held("2.2.1"), held("2.2.1"), ""},
		{
			name: "mixin-only preManifestFiles",
			mixin: func() map[string]any {
				ref := mixinRef()
				ref["preManifestFiles"] = []any{"components/kubeflow-trainer/manifests/pre.yaml"}
				return ref
			}(),
			leaf:    held("2.2.1"),
			catalog: held("2.2.1"),
			wantMsg: "preManifestFiles",
		},
		{
			name:  "copy-only key",
			mixin: mixinRef(),
			leaf: func() map[string]any {
				ref := held("2.2.1")
				ref["namespace"] = "trainer"
				return ref
			}(),
			catalog: held("2.2.1"),
			wantMsg: "namespace",
		},
		{"catalog version differs from leaf", mixinRef(), held("2.2.1"), held("2.4.0"), "hold different versions"},
		{"copy sets no version", mixinRef(), held("2.2.1"), mixinRef(), "sets no version"},
		{"copy sets a null version", mixinRef(), held("2.2.1"), func() map[string]any {
			ref := mixinRef()
			ref["version"] = nil
			return ref
		}(), "sets no version"},
		{"copy sets an empty version", mixinRef(), held("2.2.1"), held(""), "sets no version"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problems := nvcreTrainerRefDrift(tt.mixin, map[string]map[string]any{
				"leaf": tt.leaf, "catalog": tt.catalog,
			})
			if tt.wantMsg == "" {
				if len(problems) > 0 {
					t.Errorf("unexpected drift:\n  - %s", strings.Join(problems, "\n  - "))
				}
				return
			}
			if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, tt.wantMsg) }) {
				t.Errorf("no problem mentioned %q; got:\n  - %s", tt.wantMsg, strings.Join(problems, "\n  - "))
			}
		})
	}
}

// rawTrainerRef returns the kubeflow-trainer componentRef of a YAML document
// with every key it sets, so a field the typed fragment does not model still
// counts.
func rawTrainerRef(t *testing.T, where string, raw []byte) map[string]any {
	t.Helper()

	var doc struct {
		Spec struct {
			ComponentRefs []map[string]any `yaml:"componentRefs"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", where, err)
	}
	i := slices.IndexFunc(doc.Spec.ComponentRefs, func(r map[string]any) bool { return r["name"] == nvcreTrainerComponent })
	if i < 0 {
		t.Fatalf("%s declares no %s componentRef", where, nvcreTrainerComponent)
	}
	return doc.Spec.ComponentRefs[i]
}

// nvcreTrainerRefDrift reports how each copy departs from the mixin's ref: a
// key other than version that differs, a missing version, or copies that hold
// different versions.
func nvcreTrainerRefDrift(mixin map[string]any, copies map[string]map[string]any) []string {
	var problems []string
	versions := map[string]string{}
	for _, where := range slices.Sorted(maps.Keys(copies)) {
		ref := copies[where]
		if v, ok := ref["version"]; ok && v != nil && fmt.Sprint(v) != "" {
			versions[where] = fmt.Sprint(v)
		} else {
			problems = append(problems, fmt.Sprintf("%s: the %s ref sets no version; it exists only to hold one",
				where, nvcreTrainerComponent))
		}

		keys := map[string]bool{}
		for k := range mixin {
			keys[k] = true
		}
		for k := range ref {
			keys[k] = true
		}
		delete(keys, "version")
		var differ []string
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			if !reflect.DeepEqual(ref[k], mixin[k]) {
				differ = append(differ, fmt.Sprintf("%s (got %v, mixin %v)", k, ref[k], mixin[k]))
			}
		}
		if len(differ) > 0 {
			problems = append(problems, fmt.Sprintf("%s: the %s ref differs from the mixin's other than in version: %s",
				where, nvcreTrainerComponent, strings.Join(differ, "; ")))
		}
	}

	distinct := map[string]bool{}
	for _, v := range versions {
		distinct[v] = true
	}
	if len(distinct) > 1 {
		held := make([]string, 0, len(versions))
		for _, where := range slices.Sorted(maps.Keys(versions)) {
			held = append(held, where+"="+versions[where])
		}
		problems = append(problems, fmt.Sprintf("the %s copies hold different versions: %s",
			nvcreTrainerComponent, strings.Join(held, ", ")))
	}
	return problems
}
