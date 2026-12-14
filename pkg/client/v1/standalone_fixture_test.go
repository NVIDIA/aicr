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
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	bundleconfig "aicr.run/pkg/bundler/config"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"gopkg.in/yaml.v3"
)

// standaloneFixtureDir is the standalone catalog the #3921 acceptance tests
// share, maintained outside recipes/.
func standaloneFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "tests", "fixtures", "standalone-catalog"))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// fixtureClient returns a Client over dir as a standalone catalog.
func fixtureClient(t *testing.T, dir string) *Client {
	t.Helper()
	client, err := NewClientContext(t.Context(), WithRecipeSource(ExternalFilesystemSource(dir)), WithVersion("1.2.3"))
	if err != nil {
		t.Fatalf("NewClientContext(%s) error = %v", dir, err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// bundleFiles returns every file under dir by its slash-separated path, with
// its bytes and permission bits.
func bundleFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		files[filepath.ToSlash(rel)] = info.Mode().Perm().String() + "\n" + string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return files
}

func makeFixtureBundle(t *testing.T, client *Client, result *RecipeResult) string {
	t.Helper()
	output := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), result, BundleOptions{
		Config:    bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)),
		OutputDir: output,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("MakeBundle() = %+v, %v", artifact, err)
	}
	return output
}

// A standalone catalog kept outside the repository resolves a recipe that
// carries its own values and records its identity, and identical runs of
// bundling that saved recipe write byte-identical unsigned bundles.
func TestStandaloneFixtureBundlesAreReproducible(t *testing.T) {
	fixture := standaloneFixtureDir(t)
	resolver := fixtureClient(t, fixture)
	result, err := resolver.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatal(err)
	}
	identity, err := resolver.CatalogIdentity()
	if err != nil {
		t.Fatal(err)
	}
	recorded := result.internal.Metadata.Catalog
	if identity == nil || identity.Mode != recipe.CatalogModeStandalone || recorded == nil || *recorded != *identity {
		t.Fatalf("metadata.catalog = %+v, want the standalone catalog's identity %+v", recorded, identity)
	}
	values, err := result.internal.GetValuesForComponentWithContext(t.Context(), "site-operator")
	if err != nil || values["siteMarker"] != "standalone-fixture" {
		t.Fatalf("site-operator values = %v, %v; want the fixture's siteMarker", values, err)
	}

	data, err := yaml.Marshal(result.internal)
	if err != nil {
		t.Fatal(err)
	}
	saved := filepath.Join(t.TempDir(), "recipe.yaml")
	if err = os.WriteFile(saved, data, 0o600); err != nil {
		t.Fatal(err)
	}

	// Each run is what `aicr bundle -r` does: a new Client loads the saved
	// recipe against the same catalog and bundles it.
	runs := make([]map[string]string, 0, 2)
	for run := range 2 {
		if run > 0 {
			// The second run starts in a later second, so output stamped
			// with the time it is written differs between runs.
			time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second)))
		}
		client := fixtureClient(t, fixture)
		loaded, loadErr := client.LoadRecipe(t.Context(), saved, "")
		if loadErr != nil {
			t.Fatalf("LoadRecipe() error = %v", loadErr)
		}
		if notice, mismatch := loaded.CatalogNotice(); mismatch {
			t.Fatalf("reloading against the same catalog reported a mismatch: %+v", notice)
		}
		runs = append(runs, bundleFiles(t, makeFixtureBundle(t, client, loaded)))
	}
	// The chart's values and the bundle's data/ copy both carry the fixture's
	// siteMarker, so the comparison covers external content.
	var marked []string
	for path, content := range runs[0] {
		if strings.HasSuffix(path, "site-operator/values.yaml") && strings.Contains(content, "siteMarker: standalone-fixture") {
			marked = append(marked, path)
		}
	}
	if len(marked) < 2 || !slices.Contains(marked, "data/components/site-operator/values.yaml") {
		t.Fatalf("bundle files carrying the fixture's siteMarker = %v, want the chart values and data/", marked)
	}
	for path, content := range runs[0] {
		if other, ok := runs[1][path]; !ok {
			t.Errorf("%s is in the first bundle only", path)
		} else if other != content {
			t.Errorf("%s differs between identical runs", path)
		}
	}
	for path := range runs[1] {
		if _, ok := runs[0][path]; !ok {
			t.Errorf("%s is in the second bundle only", path)
		}
	}
}

// A bundle's recipe.yaml reloads against the bundle's own data/ directory
// as the catalog it was resolved from, and a saved recipe loaded against the
// catalog after an edit is reported as resolved from a different catalog.
func TestStandaloneFixtureBundleReloadsAgainstItsData(t *testing.T) {
	fixture := standaloneFixtureDir(t)
	client := fixtureClient(t, fixture)
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatal(err)
	}
	output := makeFixtureBundle(t, client, result)

	bundleData := fixtureClient(t, filepath.Join(output, "data"))
	reloaded, err := bundleData.LoadRecipe(t.Context(), filepath.Join(output, "recipe.yaml"), "")
	if err != nil {
		t.Fatalf("LoadRecipe(bundle recipe.yaml) against the bundle's data/ error = %v", err)
	}
	if notice, mismatched := reloaded.CatalogNotice(); mismatched {
		t.Errorf("reloading against the bundle's data/ reported %+v, want the same catalog", notice)
	}
	dataIdentity, err := bundleData.CatalogIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if recorded := result.internal.Metadata.Catalog; dataIdentity == nil || recorded == nil || *dataIdentity != *recorded {
		t.Errorf("bundle data/ identity = %+v, want the recorded %+v", dataIdentity, recorded)
	}

	edited := t.TempDir()
	if err = os.CopyFS(edited, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	valuesPath := filepath.Join(edited, "components", "site-operator", "values.yaml")
	values, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(valuesPath, bytes.ReplaceAll(values, []byte("replicas: 3"), []byte("replicas: 5")), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := fixtureClient(t, edited).LoadRecipe(t.Context(), filepath.Join(output, "recipe.yaml"), "")
	if err != nil {
		t.Fatalf("LoadRecipe() against the edited catalog error = %v, want the recipe accepted with a notice through v1.x", err)
	}
	if notice, mismatched := changed.CatalogNotice(); !mismatched || notice != catalogMismatchNotice {
		t.Errorf("CatalogNotice() after an edit = %+v, %v; want the catalog-mismatch notice", notice, mismatched)
	}
}

// ValidateState hands the Client's catalog to the validator, so a no-cluster
// run reports the deployment checks of the fixture's validator catalog, not
// the embedded catalog's.
func TestStandaloneFixtureValidateStateUsesTheFixtureCatalog(t *testing.T) {
	client := fixtureClient(t, standaloneFixtureDir(t))
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatalf("ResolveRecipe() error = %v", err)
	}
	phases, err := client.ValidateState(t.Context(), result, &Snapshot{},
		WithValidationNoCluster(true), WithValidationPhases(PhaseDeployment))
	if err != nil {
		t.Fatalf("ValidateState() error = %v", err)
	}
	var checks []string
	for _, phase := range phases {
		if phase == nil || phase.Phase != PhaseDeployment || phase.Report == nil {
			continue
		}
		for _, test := range phase.Report.Results.Tests {
			checks = append(checks, test.Name)
		}
	}
	if !slices.Equal(checks, []string{"secondary-network-attachment"}) {
		t.Errorf("deployment checks = %v, want only the fixture's secondary-network-attachment", checks)
	}
}

// WithValidationBundle reaches the validator: a directory that is not a
// bundle fails the run, without a cluster, where the same run without the
// option passes.
func TestStandaloneFixtureValidateStateReadsTheBundle(t *testing.T) {
	client := fixtureClient(t, standaloneFixtureDir(t))
	result, err := client.ResolveRecipe(t.Context(), RecipeRequest{Service: "eks", Intent: "training"})
	if err != nil {
		t.Fatalf("ResolveRecipe() error = %v", err)
	}
	validate := func(opts ...ValidateOption) error {
		opts = append([]ValidateOption{WithValidationNoCluster(true), WithValidationPhases(PhaseDeployment)}, opts...)
		_, verr := client.ValidateState(t.Context(), result, &Snapshot{}, opts...)
		return verr
	}
	if err = validate(); err != nil {
		t.Fatalf("ValidateState() without a bundle error = %v", err)
	}
	err = validate(WithValidationBundle(t.TempDir()))
	if errorstest.ReportedCode(err) != aicrerrors.ErrCodeNotFound || !strings.Contains(err.Error(), "bundle-info.yaml") {
		t.Errorf("ValidateState() with a directory that is not a bundle error = %v, want NOT_FOUND naming bundle-info.yaml", err)
	}
}
