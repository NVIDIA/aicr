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

package aicr

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/attestation"
	bundleconfig "aicr.run/pkg/bundler/config"
	appconfig "aicr.run/pkg/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

const composedRegistryFmt = `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
metadata:
  name: %s
components:
%s`

func composedComponent(name string) string {
	return "  - name: " + name + "\n    displayName: " + name + "\n    helm:\n      defaultRepository: https://example.invalid/charts\n      defaultChart: " + name + "\n      defaultVersion: 1.2.3\n"
}

func composedRegistry(name string, components ...string) []byte {
	var body strings.Builder
	for _, c := range components {
		body.WriteString(composedComponent(c))
	}
	text := body.String()
	if text == "" {
		return []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\nmetadata:\n  name: " + name + "\ncomponents: []\n")
	}
	return []byte(fmt.Sprintf(composedRegistryFmt, name, text))
}

// composedCatalogDirs writes two directory catalogs: "alpha" owns the base,
// the eks overlay and the "custom" component; "beta" extends alpha's eks
// overlay and adds the "extra" component.
func composedCatalogDirs(t *testing.T) (alpha, beta string) {
	t.Helper()
	alpha = providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": composedRegistry("alpha", "custom"),
		"overlays/base.yaml": []byte(`apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: base
spec:
  componentRefs:
    - name: custom
      type: helm
      valuesFile: components/custom/values.yaml
`),
		"overlays/eks.yaml":             []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: alpha-eks\nspec:\n  base: base\n  criteria:\n    service: eks\n"),
		"components/custom/values.yaml": []byte("alpha: true\n"),
		"validators/catalog.yaml":       []byte("apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators: []\n"),
	})
	beta = providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": composedRegistry("beta", "extra"),
		"overlays/eks-training.yaml": []byte(`apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: beta-eks-training
spec:
  base: alpha-eks
  criteria:
    service: eks
    intent: training
  componentRefs:
    - name: extra
      type: helm
      valuesFile: components/extra/values.yaml
`),
		"components/extra/values.yaml": []byte("beta: true\n"),
	})
	return alpha, beta
}

func resolvedComponentNames(t *testing.T, source RecipeSourceOption) []string {
	t.Helper()
	client, err := NewClientContext(t.Context(), WithRecipeSource(source))
	if err != nil {
		t.Fatalf("NewClientContext: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatalf("ResolveRecipe: %v", err)
	}
	names := make([]string, 0, len(result.internal.ComponentRefs))
	for _, ref := range result.internal.ComponentRefs {
		names = append(names, ref.Name)
	}
	slices.Sort(names)

	values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "extra")
	if err != nil || values["beta"] != true {
		t.Fatalf("beta's values = %v, error = %v", values, err)
	}
	values, err = result.internal.GetValuesForComponentWithContext(t.Context(), "custom")
	if err != nil || values["alpha"] != true {
		t.Fatalf("alpha's values = %v, error = %v", values, err)
	}
	return names
}

func TestComposedSourceSnapshot(t *testing.T) {
	for _, override := range []bool{false, true} {
		t.Run(fmt.Sprintf("override=%t", override), func(t *testing.T) {
			alpha, beta := composedCatalogDirs(t)
			source := ComposedSource(CatalogSource(alpha), CatalogSource(beta))
			dir := beta
			var want any = true
			if override {
				want = "override"
				dir = providertest.WriteDir(t, map[string][]byte{
					"registry.yaml":                []byte(providertest.EmptyRegistryYAML),
					"components/extra/values.yaml": []byte("beta: override\n"),
				})
				source = source.WithOverride(dir)
			}
			client, err := NewClientContext(t.Context(), WithRecipeSource(source))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if err = os.WriteFile(filepath.Join(dir, "components/extra/values.yaml"), []byte("beta: false\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
			if err != nil {
				t.Fatal(err)
			}
			values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "extra")
			if err != nil || values["beta"] != want {
				t.Errorf("values after edit = %v, error = %v, want original beta: %v", values, err, want)
			}
		})
	}
}

// TestComposedSourceResolvesAcrossCatalogs composes two directory catalogs
// without the embedded one: beta's overlay extends alpha's, and each
// catalog's component values resolve from its own files.
func TestComposedSourceResolvesAcrossCatalogs(t *testing.T) {
	alpha, beta := composedCatalogDirs(t)

	forward := resolvedComponentNames(t, ComposedSource(ExternalFilesystemSource(alpha), ExternalFilesystemSource(beta)))
	reverse := resolvedComponentNames(t, ComposedSource(ExternalFilesystemSource(beta), ExternalFilesystemSource(alpha)))
	if want := []string{"custom", "extra"}; !slices.Equal(forward, want) {
		t.Fatalf("components = %v, want %v", forward, want)
	}
	if !slices.Equal(forward, reverse) {
		t.Errorf("components depend on catalog order: %v vs %v", forward, reverse)
	}

	client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(
		ExternalFilesystemSource(alpha), ExternalFilesystemSource(beta))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if artifact.HasErrors() || artifact.TotalFiles == 0 {
		t.Fatalf("bundle failed: %+v", artifact)
	}
}

func TestComposedSourceCollisionFailsConstruction(t *testing.T) {
	alpha, _ := composedCatalogDirs(t)
	twin := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": composedRegistry("twin", "custom"), // alpha also defines "custom"
	})
	client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(
		ExternalFilesystemSource(alpha), ExternalFilesystemSource(twin))))
	if client != nil {
		_ = client.Close()
	}
	if err == nil {
		t.Fatal("expected a collision error")
	}
	for _, want := range []string{`component "custom"`, `"alpha"`, `"twin"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestComposedSourceRejectsUnsupportedChildren(t *testing.T) {
	client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(
		OCISource("oci://example.invalid/catalog", "sha256:"+strings.Repeat("0", 64)))))
	if client != nil {
		_ = client.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "can be composed") {
		t.Fatalf("error = %v, want one saying only embedded and filesystem sources compose", err)
	}
}

// TestComposedSourceWithEmbeddedCatalog composes the real built-in catalog
// with a partner catalog whose overlay extends an embedded overlay.
func TestComposedSourceWithEmbeddedCatalog(t *testing.T) {
	partner := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": composedRegistry("partner"),
		"overlays/partner-leaf.yaml": []byte(`apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: partner-leaf
spec:
  base: h100-eks-ubuntu-training
  criteria:
    service: eks
    accelerator: h100
    os: ubuntu
    intent: training
    platform: partner-platform
`),
	})
	client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(
		CatalogSource("nvidia"), CatalogSource(partner))))
	if err != nil {
		t.Fatalf("NewClientContext: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	entries, err := client.ListCatalog(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, e := range entries {
		sources[e.Name] = e.Source
	}
	if sources["partner-leaf"] != CatalogSourceExternal {
		t.Errorf("partner-leaf source = %q, want %q", sources["partner-leaf"], CatalogSourceExternal)
	}
	if sources["h100-eks-ubuntu-training"] != CatalogSourceEmbedded {
		t.Errorf("h100-eks-ubuntu-training source = %q, want %q", sources["h100-eks-ubuntu-training"], CatalogSourceEmbedded)
	}

	// The same partner catalog without nvidia names the missing base.
	client2, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(CatalogSource(partner))))
	if client2 != nil {
		_ = client2.Close()
	}
	if err == nil || !strings.Contains(err.Error(), `"h100-eks-ubuntu-training"`) {
		t.Fatalf("error = %v, want one naming the missing base overlay", err)
	}
}

// TestComposedSourceCapture pins that a --data directory over a composition
// loads without a captured identity, and that WithRequiredCatalogCapture, which
// promises a captured catalog, refuses a composition instead of loading it
// uncaptured.
func TestComposedSourceCapture(t *testing.T) {
	alpha, beta := composedCatalogDirs(t)
	override := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	source := ComposedSource(CatalogSource(alpha), CatalogSource(beta)).WithOverride(override)

	client, err := NewClientContext(t.Context(), WithRecipeSource(source))
	if err != nil {
		t.Fatalf("a --data directory over a composition must load: %v", err)
	}
	_ = client.Close()

	client, err = NewClientContext(t.Context(), WithRecipeSource(source), WithRequiredCatalogCapture())
	if client != nil {
		_ = client.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "cannot be captured") {
		t.Fatalf("error = %v, want a refusal to capture a composition", err)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

func TestCatalogSourceAndConfig(t *testing.T) {
	if got := CatalogSource("nvidia").internal.kind; got != sourceKindEmbedded {
		t.Errorf(`CatalogSource("nvidia") kind = %v, want embedded`, got)
	}
	// The CLI trims a reference before it reaches CatalogSource; the SDK must
	// give the same answer for a config entry that has stray whitespace.
	if got := CatalogSource("  nvidia\t").internal.kind; got != sourceKindEmbedded {
		t.Errorf("CatalogSource with surrounding whitespace kind = %v, want embedded", got)
	}
	if got := CatalogSource(" ./partner ").internal; got.kind != sourceKindFilesystem || got.path != "./partner" {
		t.Errorf("CatalogSource(%q) = kind %v, path %q; want a filesystem source at ./partner", " ./partner ", got.kind, got.path)
	}
	alpha, beta := composedCatalogDirs(t)
	cfg := WrapConfig(&appconfig.AICRConfig{Spec: appconfig.Spec{Recipe: &appconfig.RecipeSpec{Catalogs: []string{alpha, beta}}}})
	source, ok := cfg.RecipeSource()
	if !ok || source.internal.kind != sourceKindComposed || source.internal.composed == nil || len(source.internal.composed.children) != 2 {
		t.Fatalf("RecipeSource = %+v, %v; want a composed source of two catalogs", source.internal, ok)
	}
	if names := resolvedComponentNames(t, source); !slices.Equal(names, []string{"custom", "extra"}) {
		t.Errorf("components = %v", names)
	}
}

func TestConfigCatalogList(t *testing.T) {
	var nilConfig *Config
	if got := nilConfig.CatalogList(); got != nil {
		t.Errorf("nil Config CatalogList = %v, want nil", got)
	}
	if got := WrapConfig(&appconfig.AICRConfig{}).CatalogList(); len(got) != 0 {
		t.Errorf("empty Config CatalogList = %v, want none", got)
	}
	want := []string{"nvidia", "./partner,with-comma"}
	cfg := WrapConfig(&appconfig.AICRConfig{Spec: appconfig.Spec{Recipe: &appconfig.RecipeSpec{Catalogs: want}}})
	if got := cfg.CatalogList(); !slices.Equal(got, want) {
		t.Errorf("CatalogList = %v, want %v: entries must come back whole, commas included", got, want)
	}
}

func TestIncludesDirectoryCatalog(t *testing.T) {
	dir := t.TempDir()
	tests := []struct {
		name   string
		source RecipeSourceOption
		want   bool
	}{
		{"built-in catalog alone", ComposedSource(CatalogSource("nvidia")), false},
		{"directory catalog", ComposedSource(CatalogSource(dir)), true},
		{"built-in and directory", ComposedSource(CatalogSource("nvidia"), CatalogSource(dir)), true},
		{"not a composition: embedded", EmbeddedSource(), false},
		{"not a composition: filesystem", ExternalFilesystemSource(dir), false},
	}
	for _, tt := range tests {
		if got := tt.source.IncludesDirectoryCatalog(); got != tt.want {
			t.Errorf("%s: IncludesDirectoryCatalog = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// composedStubAttester signs nothing; it records whether it was asked to, so
// the test can tell a rejection from a signed bundle.
type composedStubAttester struct{ called bool }

func (a *composedStubAttester) Attest(context.Context, attestation.AttestSubject) ([]byte, error) {
	a.called = true
	return []byte(`{"bundle":true}`), nil
}
func (a *composedStubAttester) Identity() string    { return "stub" }
func (a *composedStubAttester) HasRekorEntry() bool { return false }

// TestMakeBundleAttestRejectsComposedDirectoryCatalogs pins the SDK path of the
// attestation guard: a bundle built from a composition of catalog directories
// does not carry their files in data/, so signing it would record the recipe
// source as embedded. The same MakeBundle call without Attest still succeeds.
func TestMakeBundleAttestRejectsComposedDirectoryCatalogs(t *testing.T) {
	alpha, beta := composedCatalogDirs(t)
	client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(
		ExternalFilesystemSource(alpha), ExternalFilesystemSource(beta))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatal(err)
	}

	att := &composedStubAttester{}
	outDir := filepath.Join(t.TempDir(), "attested")
	_, err = client.MakeBundle(t.Context(), result, BundleOptions{
		Config: bundleconfig.NewConfig(
			bundleconfig.WithDeployer(bundleconfig.DeployerHelm),
			bundleconfig.WithAttest(true),
		),
		Attester:          att,
		BinaryAttestation: []byte(`{"pre-verified":true}`),
		OutputDir:         outDir,
	})
	if err == nil || !strings.Contains(err.Error(), "composed catalog") {
		t.Fatalf("MakeBundle error = %v, want the composed-catalog attestation rejection", err)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if att.called {
		t.Error("the attester was called for a bundle the guard rejects")
	}
	if _, statErr := os.Stat(outDir); statErr == nil {
		t.Error("the output directory was created for a rejected bundle")
	}

	artifact, err := client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: t.TempDir(),
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("MakeBundle without Attest: %v, %+v", err, artifact)
	}
}

// TestComposedSourceResolvesRelativeDirsAtConstruction pins that relative
// catalog directories mean the directories they named when the client was
// built, not whatever they name after a later change of working directory.
// It changes the process working directory, so it does not run in parallel.
func TestComposedSourceResolvesRelativeDirsAtConstruction(t *testing.T) {
	alpha, beta := composedCatalogDirs(t)
	t.Chdir(filepath.Dir(alpha))
	relAlpha, relBeta := "./"+filepath.Base(alpha), "./"+filepath.Base(beta)
	if filepath.Dir(beta) != filepath.Dir(alpha) {
		var err error
		if relBeta, err = filepath.Rel(filepath.Dir(alpha), beta); err != nil {
			t.Fatal(err)
		}
	}

	client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(
		CatalogSource(relAlpha), CatalogSource(relBeta))))
	if err != nil {
		t.Fatalf("NewClientContext: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	t.Chdir(t.TempDir())
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatalf("ResolveRecipe after a change of working directory: %v", err)
	}
	values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "extra")
	if err != nil || values["beta"] != true {
		t.Fatalf("beta's values = %v, error = %v", values, err)
	}
}

// TestComposedSourceRejectsEmptyCatalogDir pins that an empty catalog path is
// refused rather than resolved to the working directory. It runs inside a
// valid catalog directory, which an empty path would otherwise compose. It
// changes the working directory, so it does not run in parallel.
func TestComposedSourceRejectsEmptyCatalogDir(t *testing.T) {
	alpha, _ := composedCatalogDirs(t)
	t.Chdir(alpha)
	for _, dir := range []string{"", "  "} {
		client, err := NewClientContext(t.Context(), WithRecipeSource(ComposedSource(CatalogSource(dir))))
		if err == nil {
			_ = client.Close()
			t.Fatalf("CatalogSource(%q) composed, want an error", dir)
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	}
}
