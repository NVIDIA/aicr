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
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	bundleconfig "aicr.run/pkg/bundler/config"
	appconfig "aicr.run/pkg/config"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/validator/catalog"
	"gopkg.in/yaml.v3"
)

// Capture behaves the same on every host filesystem: tests that need a
// case-insensitive --data directory replace newCatalogSnapshot instead.
func init() {
	recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false })
}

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
	files["scripts/hook.sh"] = []byte("#!/bin/sh\n")
	dir := providertest.WriteDir(t, files)
	if chmodErr := os.Chmod(filepath.Join(dir, "scripts", "hook.sh"), 0o755); chmodErr != nil {
		t.Fatalf("chmod hook: %v", chmodErr)
	}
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
	hook, err := os.Stat(filepath.Join(output, "data", "scripts", "hook.sh"))
	if err != nil {
		t.Fatalf("stat bundle data/ hook: %v", err)
	}
	if hook.Mode().Perm()&0o100 == 0 {
		t.Errorf("bundle data/ hook mode = %v, want the owner execute bit kept", hook.Mode().Perm())
	}

	want := result.internal.Metadata.Catalog
	if want == nil {
		t.Fatal("resolved recipe has no metadata.catalog")
	}
	if got := bundledCatalogIdentity(t, output); got == nil || *got != *want {
		t.Errorf("bundle recipe.yaml metadata.catalog = %+v, want the resolved recipe's %+v", got, want)
	}

	// A recipe handed back to a Client, as aicr bundle -r and /v1/bundle do,
	// is deep-copied before bundling; the copy must keep the identity.
	adopted, err := client.AdoptRecipe(t.Context(), result.internal)
	if err != nil {
		t.Fatalf("AdoptRecipe() error = %v", err)
	}
	adoptedOutput := t.TempDir()
	artifact, err = client.MakeBundle(t.Context(), adopted, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: adoptedOutput,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("MakeBundle(adopted) = %+v, %v", artifact, err)
	}
	if got := bundledCatalogIdentity(t, adoptedOutput); got == nil || *got != *want {
		t.Errorf("adopted bundle recipe.yaml metadata.catalog = %+v, want %+v", got, want)
	}
}

func TestClientBundlesExternalRegistryBytes(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := NewClientContext(t.Context(), WithRecipeSource(FilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	output := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: output,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("MakeBundle() = %+v, %v", artifact, err)
	}
	// A layered catalog's merged registry differs from its external file;
	// data/ must hold the external bytes so a reload reproduces the digest.
	copied, err := os.ReadFile(filepath.Join(output, "data", "registry.yaml"))
	if err != nil || string(copied) != providertest.EmptyRegistryYAML {
		t.Fatalf("bundle data/registry.yaml = %q, %v; want the external file's bytes", copied, err)
	}
}

func TestClientLoadsUncapturableCatalog(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	var notices []deprecation.Notice
	t.Cleanup(func() { warnDeprecation = deprecation.Warn })
	warnDeprecation = func(n deprecation.Notice) { notices = append(notices, n) }

	tests := []struct {
		name    string
		prepare func(t *testing.T, dir string)
	}{
		{
			name: "file count over the limit",
			prepare: func(t *testing.T, dir string) {
				extra := filepath.Join(dir, "extra")
				if err := os.MkdirAll(extra, 0o700); err != nil {
					t.Fatal(err)
				}
				for i := range defaults.ArtifactCatalogFiles + 1 {
					if err := os.WriteFile(filepath.Join(extra, strconv.Itoa(i)), nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			},
		},
		{
			name: "unreadable file",
			prepare: func(t *testing.T, dir string) {
				if os.Geteuid() == 0 {
					t.Skip("root reads files regardless of mode")
				}
				name := filepath.Join(dir, "unreferenced.txt")
				if err := os.WriteFile(name, []byte("x"), 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(name, 0o600) })
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs.Reset()
			notices = nil
			dir := providertest.WriteDir(t, standaloneIdentityCatalog())
			tt.prepare(t, dir)
			client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(dir)))
			if err != nil {
				t.Fatalf("NewClientContext() error = %v; a directory v1.4 accepted must still load", err)
			}
			t.Cleanup(func() { _ = client.Close() })
			result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
			if err != nil {
				t.Fatal(err)
			}
			if result.internal.Metadata.Catalog != nil {
				t.Errorf("metadata.catalog = %+v, want none for an uncaptured catalog", result.internal.Metadata.Catalog)
			}
			values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "custom")
			if err != nil || values["externalMarker"] != "captured" {
				t.Fatalf("values = %v, error = %v; want the --data values", values, err)
			}
			if !strings.Contains(logs.String(), "--data catalog not captured") {
				t.Errorf("log = %q, want the not-captured warning", logs.String())
			}
			if len(notices) != 1 || notices[0].RemovedIn != "v2.0.0" || notices[0].Anchor != "--data-directories-the-startup-capture-refuses" {
				t.Errorf("deprecation notices = %+v, want one naming v2.0.0 and the deprecations.md anchor", notices)
			}
		})
	}
}

func TestClientFallsBackForCaseInsensitiveExternalOnlyCatalog(t *testing.T) {
	var notices []deprecation.Notice
	t.Cleanup(func() {
		newCatalogSnapshot = recipe.NewCatalogSnapshot
		warnDeprecation = deprecation.Warn
	})
	warnDeprecation = func(n deprecation.Notice) { notices = append(notices, n) }
	// The error recipe.NewCatalogSnapshot returns for an external-only
	// catalog on a case-insensitive filesystem.
	newCatalogSnapshot = func(context.Context, *recipe.LayeredDataProvider) (*recipe.CatalogSnapshot, error) {
		return nil, aicrerrors.NewWithContext(aicrerrors.ErrCodeInvalidRequest, "case-insensitive",
			map[string]any{"reason": "catalog-not-captured", "caseInsensitive": true})
	}
	client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(providertest.WriteDir(t, standaloneIdentityCatalog()))))
	if err != nil {
		t.Fatalf("NewClientContext() error = %v, want the uncaptured fallback", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}
	if result.internal.Metadata.Catalog != nil {
		t.Errorf("metadata.catalog = %+v, want none", result.internal.Metadata.Catalog)
	}
	if len(notices) != 0 {
		t.Errorf("deprecation notices = %+v, want none: this fallback is not deprecated", notices)
	}
}

func TestClientFailsOnCaptureErrorThatIsNotARefusal(t *testing.T) {
	t.Cleanup(func() { newCatalogSnapshot = recipe.NewCatalogSnapshot })
	newCatalogSnapshot = func(context.Context, *recipe.LayeredDataProvider) (*recipe.CatalogSnapshot, error) {
		return nil, aicrerrors.New(aicrerrors.ErrCodeConflict, "external catalog gained artifacts/inventory.yaml after the catalog was opened")
	}
	dir := providertest.WriteDir(t, standaloneIdentityCatalog())
	client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(dir)))
	if err == nil {
		_ = client.Close()
		t.Fatal("NewClientContext() succeeded; a capture error that is not a content refusal must fail construction")
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeConflict)
}

// TestCatalogNoticeAnchors keeps each warning's link on its deprecations.md
// entry when the heading changes.
func TestCatalogNoticeAnchors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "user", "deprecations.md"))
	if err != nil {
		t.Fatal(err)
	}
	drop := regexp.MustCompile(`[^a-z0-9 _-]`)
	removal := regexp.MustCompile(`\*\*Removed in:\*\* (\S+)`)
	// removedIn maps each entry's anchor to the release its header names.
	removedIn := map[string]string{}
	slug := ""
	for _, line := range strings.Split(string(data), "\n") {
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			slug = strings.ReplaceAll(drop.ReplaceAllString(strings.ToLower(heading), ""), " ", "-")
			removedIn[slug] = ""
			continue
		}
		if m := removal.FindStringSubmatch(line); m != nil && slug != "" && removedIn[slug] == "" {
			removedIn[slug] = m[1]
		}
	}
	for _, notice := range []deprecation.Notice{uncapturedCatalogNotice, outputInsideCatalogNotice, catalogMismatchNotice} {
		release, ok := removedIn[notice.Anchor]
		if !ok {
			t.Errorf("no deprecations.md heading has anchor %q", notice.Anchor)
			continue
		}
		if notice.RemovedIn == "" || notice.RemovedIn != release {
			t.Errorf("notice %q is removed in %q, but its deprecations.md entry says %q", notice.Anchor, notice.RemovedIn, release)
		}
	}
}

func bundledCatalogIdentity(t *testing.T, bundleDir string) *recipe.CatalogIdentity {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(bundleDir, "recipe.yaml"))
	if err != nil {
		t.Fatalf("read bundle recipe.yaml: %v", err)
	}
	var bundled struct {
		Metadata struct {
			Catalog *recipe.CatalogIdentity `yaml:"catalog"`
		} `yaml:"metadata"`
	}
	if err = yaml.Unmarshal(data, &bundled); err != nil {
		t.Fatalf("decode bundle recipe.yaml: %v", err)
	}
	return bundled.Metadata.Catalog
}

func TestClientMissingManifestNamesDataDirectory(t *testing.T) {
	files := standaloneIdentityCatalog()
	files["overlays/base.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: base\nspec:\n" +
		"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: components/custom/values.yaml\n" +
		"      manifestFiles:\n        - components/custom/manifests/missing.yaml\n")
	client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(providertest.WriteDir(t, files))))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks"})
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: t.TempDir(),
	})
	if err == nil || !strings.Contains(err.Error(), "--data directory") {
		t.Fatalf("MakeBundle() error = %v, want the missing manifest reported against the --data directory", err)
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
