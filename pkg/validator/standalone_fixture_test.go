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

package validator

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
	v1 "aicr.run/pkg/validator/v1"
)

// standaloneFixtureDir is the standalone catalog the #3921 acceptance tests
// use, kept outside recipes/.
func standaloneFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "tests", "fixtures", "standalone-catalog"))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// fixtureValidationInput builds the fixture's EKS training recipe from dir
// as a standalone catalog and returns the provider, the fixture's validator
// catalog, and the recipe's validation input with the
// secondary-network-attachment check the fixture's overlay declares.
func fixtureValidationInput(t *testing.T, dir string) (recipe.DataProvider, *catalog.ValidatorCatalog, *v1.ValidationInput) {
	t.Helper()
	dp, err := recipe.NewLayeredDataProvider(t.Context(), recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.LoadWithDataProvider(t.Context(), dp, "dev", "")
	if err != nil {
		t.Fatalf("load the fixture's validator catalog: %v", err)
	}
	if cat.Metadata == nil || cat.Metadata.Name != "fixture-validators" {
		t.Fatalf("validator catalog metadata = %+v, want the fixture's fixture-validators", cat.Metadata)
	}
	criteria := recipe.NewCriteria()
	criteria.Service = recipe.CriteriaServiceEKS
	criteria.Intent = recipe.CriteriaIntentTraining
	rec, err := recipe.NewBuilder(recipe.WithDataProvider(dp)).BuildFromCriteria(t.Context(), criteria)
	if err != nil {
		t.Fatalf("build the fixture recipe: %v", err)
	}
	vi, err := v1.ToValidationInputWithContext(t.Context(), rec)
	if err != nil {
		t.Fatal(err)
	}
	return dp, cat, vi
}

// Validation of a recipe from a standalone catalog kept outside the
// repository derives the check's input from that catalog's own manifest, a
// network the embedded catalog does not ship.
func TestDeriveCatalogInputsFromStandaloneFixture(t *testing.T) {
	fixture := standaloneFixtureDir(t)
	dp, cat, vi := fixtureValidationInput(t, fixture)
	if deployment := vi.Config.Deployment; deployment == nil || !slices.Equal(deployment.Checks, []string{v1.SecondaryNetworkAttachmentCheckName}) {
		t.Fatalf("deployment checks = %+v, want the fixture overlay's secondary-network-attachment", deployment)
	}
	if err := DeriveCatalogInputs(t.Context(), dp, cat, vi); err != nil {
		t.Fatalf("DeriveCatalogInputs() error = %v", err)
	}
	want := []v1.SecondaryNetwork{{
		Namespace: "site-networks", Name: "fixture-rdma-net", Kind: v1.SecondaryNetworkKindNAD,
		Source:       "NetworkAttachmentDefinition fixture-rdma-net (component site-operator)",
		IPAMDeclared: true, IPAMSubnets: []string{"10.77.0.0/24"},
	}}
	if got := vi.Catalog.SecondaryNetworks; got == nil || !reflect.DeepEqual(got.Networks, want) {
		t.Errorf("secondary networks = %+v, want the fixture's %+v", got, want)
	}

	// The same recipe over a copy without the manifest fails before any
	// cluster work, naming the file.
	missing := t.TempDir()
	if err := os.CopyFS(missing, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	const manifest = "components/site-operator/manifests/fixture-rdma-net.yaml"
	dp, cat, vi = fixtureValidationInput(t, missing)
	if err := os.Remove(filepath.Join(missing, filepath.FromSlash(manifest))); err != nil {
		t.Fatal(err)
	}
	err := DeriveCatalogInputs(t.Context(), dp, cat, vi)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	if err == nil || !strings.Contains(err.Error(), manifest) {
		t.Errorf("DeriveCatalogInputs() without the manifest = %v, want it to name %s", err, manifest)
	}
}
