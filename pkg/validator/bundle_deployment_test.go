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
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/derive"
	v1 "aicr.run/pkg/validator/v1"
)

// deployedNetworkManifest is a network manifest whose networks depend on the
// two inputs only the deploying bundle knows (#4260): its NAD's name changes
// when the release namespace ends in -gpu, which neither probe namespace
// does, and a second NAD exists only at a chart version 1.x, which neither
// probe version is.
const deployedNetworkManifest = `---
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: {{ if ne (trimSuffix "-gpu" .Release.Namespace) .Release.Namespace }}fixture-gpu-net{{ else }}fixture-rdma-net{{ end }}
  namespace: site-networks
spec:
  config: '{"cniVersion":"0.3.1","type":"macvlan","ipam":{"type":"host-local","subnet":"10.77.0.0/24"}}'
{{- if eq (trunc 2 .Chart.Version) "1." }}
---
apiVersion: k8s.cni.cncf.io/v1
kind: NetworkAttachmentDefinition
metadata:
  name: fixture-v1-net
  namespace: site-networks
spec:
  config: '{"cniVersion":"0.3.1","type":"macvlan","ipam":{"type":"host-local","subnet":"10.78.0.0/24"}}'
{{- end }}
`

// deployedNetworkFixture copies the standalone fixture catalog, gives
// site-operator no namespace so Flux installs it into its own, and replaces
// its network manifest with deployedNetworkManifest. It returns the provider,
// validator catalog and recipe for the copy.
func deployedNetworkFixture(t *testing.T) (recipe.DataProvider, *catalog.ValidatorCatalog, *recipe.RecipeResult) {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(standaloneFixtureDir(t))); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "overlays", "base.yaml")
	content, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	const siteNamespace = "      namespace: site-system\n"
	if !strings.Contains(string(content), siteNamespace) {
		t.Fatalf("%s no longer gives site-operator the namespace site-system", base)
	}
	if err = os.WriteFile(base, []byte(strings.Replace(string(content), siteNamespace, "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	nad := filepath.Join(dir, "components", "site-operator", "manifests", "fixture-rdma-net.yaml")
	if err = os.WriteFile(nad, []byte(deployedNetworkManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	dp, err := recipe.NewLayeredDataProvider(t.Context(), recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	cat, err := catalog.LoadWithDataProvider(t.Context(), dp, "dev", "")
	if err != nil {
		t.Fatal(err)
	}
	criteria := recipe.NewCriteria()
	criteria.Service = recipe.CriteriaServiceEKS
	criteria.Intent = recipe.CriteriaIntentTraining
	rec, err := recipe.NewBuilder(recipe.WithDataProvider(dp)).BuildFromCriteria(t.Context(), criteria)
	if err != nil {
		t.Fatalf("build the fixture recipe: %v", err)
	}
	return dp, cat, rec
}

// writeBundle bundles rec with the given deployer into a new directory and
// returns it.
func writeBundle(t *testing.T, rec *recipe.RecipeResult, opts ...config.Option) string {
	t.Helper()
	dir := t.TempDir()
	opts = append([]config.Option{config.WithVersion("v1.7.0"), config.WithIncludeChecksums(false)}, opts...)
	b, err := bundler.New(bundler.WithConfig(config.NewConfig(opts...)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = b.Make(t.Context(), rec, dir); err != nil {
		t.Fatalf("bundle the fixture recipe: %v", err)
	}
	return dir
}

// derivedNetworkKeys derives the fixture recipe's secondary networks with v
// and returns them as namespace/name.
func derivedNetworkKeys(t *testing.T, v *Validator, cat *catalog.ValidatorCatalog, rec *recipe.RecipeResult) ([]string, error) {
	t.Helper()
	vi, err := v1.ToValidationInputWithContext(t.Context(), rec)
	if err != nil {
		t.Fatal(err)
	}
	if err = v.deriveCatalogInputs(t.Context(), cat, []Phase{PhaseDeployment}, vi); err != nil {
		return nil, err
	}
	var keys []string
	for _, n := range vi.Catalog.SecondaryNetworks.Networks {
		keys = append(keys, n.Namespace+"/"+n.Name)
	}
	return keys, nil
}

// With the bundle that deployed the recipe, validation derives the networks
// that bundle's deployer rendered, including the two cases the probe
// comparison cannot see (#4260).
func TestDeriveCatalogInputsWithTheDeployingBundle(t *testing.T) {
	dp, cat, rec := deployedNetworkFixture(t)
	const repo = "https://github.com/example/bundles.git"

	tests := []struct {
		name   string
		bundle string
		want   []string
	}{
		// The control: both cases pass the probe comparison, so without a
		// bundle validation probes a network Flux did not deploy and misses
		// one it did.
		{name: "no bundle", want: []string{"site-networks/fixture-rdma-net"}},
		{name: "flux bundle in a -gpu namespace at version 1.7.0",
			bundle: writeBundle(t, rec, config.WithDeployer(config.DeployerFlux), config.WithRepoURL(repo),
				config.WithFluxNamespace("flux-gpu")),
			want: []string{"site-networks/fixture-gpu-net", "site-networks/fixture-v1-net"}},
		{name: "flux bundle in the default namespace",
			bundle: writeBundle(t, rec, config.WithDeployer(config.DeployerFlux), config.WithRepoURL(repo)),
			want:   []string{"site-networks/fixture-rdma-net", "site-networks/fixture-v1-net"}},
		{name: "flux bundle pulled from an OCI artifact",
			bundle: writeBundle(t, rec, config.WithDeployer(config.DeployerFlux), config.WithRepoURL(repo),
				config.WithOCISourceName("aicr-bundle")),
			want: []string{"site-networks/fixture-rdma-net", "site-networks/fixture-v1-net"}},
		{name: "helm bundle renders locally",
			bundle: writeBundle(t, rec, config.WithDeployer(config.DeployerHelm)),
			want:   []string{"site-networks/fixture-rdma-net"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := derivedNetworkKeys(t, New(WithDataProvider(dp), WithBundle(tt.bundle)), cat, rec)
			if err != nil {
				t.Fatalf("deriveCatalogInputs() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("networks = %v, want %v", got, tt.want)
			}
		})
	}
}

// A bundle that cannot have deployed the recipe fails the run before any
// cluster work instead of being ignored.
func TestDeriveCatalogInputsRejectsAForeignBundle(t *testing.T) {
	dp, cat, rec := deployedNetworkFixture(t)
	flux := writeBundle(t, rec, config.WithDeployer(config.DeployerFlux),
		config.WithRepoURL("https://github.com/example/bundles.git"))
	if err := os.RemoveAll(filepath.Join(flux, "site-operator-post")); err != nil {
		t.Fatal(err)
	}
	notABundle := t.TempDir()

	tests := []struct {
		name     string
		bundle   string
		wantCode errors.ErrorCode
		wantSub  string
	}{
		{"flux bundle without the component's manifest chart", flux, errors.ErrCodeInvalidRequest, "builds no Flux chart site-operator-post"},
		{"directory that is not a bundle", notABundle, errors.ErrCodeNotFound, "bundle-info.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := derivedNetworkKeys(t, New(WithDataProvider(dp), WithBundle(tt.bundle)), cat, rec)
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if err == nil || !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("deriveCatalogInputs() error = %v, want it to mention %q", err, tt.wantSub)
			}
		})
	}
}

// The Flux deployer's own output is what ReadDeployment reads: the chart
// version it stamps, the namespace it installs into, and, for an OCI source,
// the ExternalArtifact chartRef.
func TestReadDeploymentOfARealFluxBundle(t *testing.T) {
	_, _, rec := deployedNetworkFixture(t)
	const repo = "https://github.com/example/bundles.git"
	tests := []struct {
		name string
		opts []config.Option
		want derive.FluxChart
	}{
		{"git source", []config.Option{config.WithFluxNamespace("flux-gpu")},
			derive.FluxChart{Version: "1.7.0", Namespace: "flux-gpu"}},
		{"oci source", []config.Option{config.WithOCISourceName("aicr-bundle")},
			derive.FluxChart{Version: "1.7.0", Namespace: config.DefaultFluxNamespace, OCI: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts := append([]config.Option{config.WithDeployer(config.DeployerFlux), config.WithRepoURL(repo)}, tt.opts...)
			d, err := derive.ReadDeployment(t.Context(), writeBundle(t, rec, opts...))
			if err != nil {
				t.Fatalf("ReadDeployment() error = %v", err)
			}
			if got := d.FluxCharts["site-operator-post"]; got != tt.want {
				t.Errorf("site-operator-post = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// Every shipped recipe that runs the attachment check validates against its
// own Flux bundle, although the bundler leaves some of the recipe's
// components out of it (dra-node-labeler without DRA eviction).
func TestShippedLeavesValidateAgainstTheirFluxBundle(t *testing.T) {
	leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{})
	if err != nil {
		t.Fatalf("ResolveLeaves() error = %v", err)
	}
	var checked []string
	for _, leaf := range leaves {
		if leaf.Err != nil {
			t.Fatalf("leaf %s failed to resolve: %v", leaf.Entry.Name, leaf.Err)
		}
		v := leaf.Result.Validation
		if v == nil || v.Deployment == nil || !slices.Contains(v.Deployment.Checks, v1.SecondaryNetworkAttachmentCheckName) {
			continue
		}
		checked = append(checked, leaf.Entry.Name)
		t.Run(leaf.Entry.Name, func(t *testing.T) {
			bundle := writeBundle(t, leaf.Result, config.WithDeployer(config.DeployerFlux),
				config.WithRepoURL("https://github.com/example/bundles.git"),
				config.WithAcceleratedNodeSelector(map[string]string{"example.com/gpu-pool": "true"}))
			d, err := derive.ReadDeployment(t.Context(), bundle)
			if err != nil {
				t.Fatalf("ReadDeployment() error = %v", err)
			}
			networks, err := derive.SecondaryNetworksDeployed(t.Context(), nil, leaf.Result.ComponentRefs, d)
			if err != nil {
				t.Fatalf("SecondaryNetworksDeployed() error = %v", err)
			}
			if len(networks.Networks) == 0 {
				t.Error("no secondary network derived from the recipe's own Flux bundle")
			}
		})
	}
	if len(checked) == 0 {
		t.Fatal("no shipped leaf runs the attachment check; this test proves nothing")
	}
}

// A directory that is not a bundle fails both entry points before the
// --no-cluster short-circuit, so a wrong bundle is never ignored.
func TestValidateRejectsANonBundleWithoutACluster(t *testing.T) {
	entryPoints := map[string]func(*Validator) error{
		"ValidatePhases": func(v *Validator) error {
			_, err := v.ValidatePhases(t.Context(), []Phase{PhaseDeployment}, installerInput(), nil)
			return err
		},
		"ValidatePhase": func(v *Validator) error {
			_, err := v.ValidatePhase(t.Context(), PhaseDeployment, installerInput(), nil)
			return err
		},
	}
	for name, run := range entryPoints {
		t.Run(name, func(t *testing.T) {
			if err := run(New(WithNoCluster(true))); err != nil {
				t.Fatalf("without a bundle: %v; the input must pass for this case to test the bundle", err)
			}
			err := run(New(WithNoCluster(true), WithBundle(t.TempDir())))
			errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		})
	}
}

// WithBundle reaches the version guard: an image below the input version
// that carries the networks has its attachment verdict reported other, with
// the embedded catalog, and is credited without a bundle.
func TestWithBundleWithholdsAnOlderImagesAttachmentVerdict(t *testing.T) {
	attachment := v1.SecondaryNetworkAttachmentCheckName
	for _, tt := range []struct {
		name   string
		opts   []Option
		status string
	}{
		{"with a bundle", []Option{WithBundle(t.TempDir())}, ctrf.StatusOther},
		{"without a bundle", nil, ctrf.StatusPassed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := &ctrf.ValidatorResult{Name: attachment, FromContainer: true}
			requireCatalogInputVersion(New(tt.opts...).selectedCatalog(), attachment, result)
			if got := result.CTRFStatus(); got != tt.status {
				t.Errorf("status = %s, want %s", got, tt.status)
			}
		})
	}
}
