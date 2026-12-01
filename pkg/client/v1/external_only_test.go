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
	"os"
	"path/filepath"
	"strings"
	"testing"

	bundleconfig "aicr.run/pkg/bundler/config"
	appconfig "aicr.run/pkg/config"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/validator/catalog"
)

func TestExternalOnlyClient(t *testing.T) {
	files := map[string][]byte{
		"registry.yaml": []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: custom
    displayName: Custom
    helm:
      defaultRepository: https://example.invalid/charts
      defaultChart: custom
      defaultVersion: 1.2.3
`),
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
		"overlays/eks.yaml":             []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: external-eks\nspec:\n  base: base\n  criteria:\n    service: eks\n"),
		"components/custom/values.yaml": []byte("externalMarker: true\n"),
		"validators/catalog.yaml":       []byte("apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators: []\n"),
	}
	dir := providertest.WriteDir(t, files)
	cfg := WrapConfig(&appconfig.AICRConfig{Spec: appconfig.Spec{Recipe: &appconfig.RecipeSpec{Data: dir, ExternalOnly: true}}})
	source, ok := cfg.RecipeSource()
	if !ok {
		t.Fatal("config omitted external source")
	}
	client, err := NewClientContext(t.Context(), WithRecipeSource(source))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.internal.ComponentRefs) != 1 || result.internal.ComponentRefs[0].Name != "custom" {
		t.Fatalf("unexpected components: %+v", result.internal.ComponentRefs)
	}
	values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "custom")
	if err != nil || values["externalMarker"] != true || len(values) != 1 {
		t.Fatalf("values = %v, error = %v", values, err)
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
	cat, err := catalog.LoadWithDataProvider(t.Context(), client.dp, "dev", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cat.Validators) != 0 {
		t.Fatalf("embedded validators leaked: %d", len(cat.Validators))
	}
}

func TestExternalOnlyClientMissingValidatorCatalog(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	_, err = catalog.LoadWithDataProvider(t.Context(), client.dp, "dev", "")
	if err == nil || !strings.Contains(err.Error(), "validators/catalog.yaml") {
		t.Fatalf("missing validator catalog error: %v", err)
	}
}

func TestExternalOnlyConfigRequiresDirectory(t *testing.T) {
	cfg := WrapConfig(&appconfig.AICRConfig{Spec: appconfig.Spec{Recipe: &appconfig.RecipeSpec{ExternalOnly: true}}})
	source, ok := cfg.RecipeSource()
	if !ok {
		t.Fatal("external-only config must not silently select embedded source")
	}
	client, err := NewClientContext(t.Context(), WithRecipeSource(source))
	if client != nil {
		_ = client.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "requires an external data directory") {
		t.Fatalf("missing data directory: %v", err)
	}
}

func TestClientRecordsCatalogIdentity(t *testing.T) {
	standaloneFiles := standaloneIdentityCatalog()
	layeredFiles := map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)}

	tests := []struct {
		name     string
		source   func(dir string) RecipeSourceOption
		files    map[string][]byte
		wantMode string
	}{
		{name: "embedded", source: func(string) RecipeSourceOption { return EmbeddedSource() }, wantMode: recipe.CatalogModeEmbedded},
		{name: "layered", source: FilesystemSource, files: layeredFiles, wantMode: recipe.CatalogModeLayered},
		{name: "standalone", source: ExternalFilesystemSource, files: standaloneFiles, wantMode: recipe.CatalogModeStandalone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := ""
			if tt.files != nil {
				dir = providertest.WriteDir(t, tt.files)
			}
			client, err := NewClientContext(t.Context(), WithRecipeSource(tt.source(dir)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
			if err != nil {
				t.Fatal(err)
			}
			identity := result.internal.Metadata.Catalog
			if identity == nil || identity.Mode != tt.wantMode || !strings.HasPrefix(identity.Digest, "sha256:") {
				t.Fatalf("metadata.catalog = %+v, want mode %q with a digest", identity, tt.wantMode)
			}
		})
	}
}

func TestClientReadsCapturedCatalog(t *testing.T) {
	files := standaloneIdentityCatalog()
	dir := providertest.WriteDir(t, files)
	client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	valuesPath := filepath.Join(dir, "components", "custom", "values.yaml")
	if writeErr := os.WriteFile(valuesPath, []byte("externalMarker: edited\n"), 0o600); writeErr != nil {
		t.Fatalf("edit values file: %v", writeErr)
	}
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "custom")
	if err != nil || values["externalMarker"] != "captured" {
		t.Fatalf("values = %v, error = %v; want the bytes captured at client construction", values, err)
	}

	output := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: output,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("MakeBundle() = %+v, %v", artifact, err)
	}
	copied, err := os.ReadFile(filepath.Join(output, "data", "components", "custom", "values.yaml"))
	if err != nil || string(copied) != "externalMarker: captured\n" {
		t.Fatalf("bundle data/ values = %q, %v; want the captured bytes", copied, err)
	}
}

func standaloneIdentityCatalog() map[string][]byte {
	return map[string][]byte{
		"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: custom\n    displayName: Custom\n    helm:\n      defaultRepository: https://example.invalid/charts\n" +
			"      defaultChart: custom\n      defaultVersion: 1.2.3\n"),
		"overlays/base.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: base\nspec:\n" +
			"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: components/custom/values.yaml\n"),
		"overlays/eks.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: external-eks\n" +
			"spec:\n  base: base\n  criteria:\n    service: eks\n"),
		"components/custom/values.yaml": []byte("externalMarker: captured\n"),
	}
}
