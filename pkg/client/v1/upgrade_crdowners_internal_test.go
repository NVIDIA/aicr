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
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/bundleinfo"
	bundleconfig "aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/upgrade"
)

const (
	crdsOnlyManifest = "components/example-crds/manifests/crds.yaml"
	gatewayManifest  = "components/example-gateway/manifests/crds.yaml"
)

func crdManifest(name string) []byte {
	return []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: " +
		name + "\nspec:\n  group: example.io\n")
}

// manifestSource is a recipe source that adds files to the embedded catalog.
// An external directory has to carry a registry, so it copies the embedded one,
// with any registry entries files gives under recipe.RegistryFileName appended
// to its component list.
func manifestSource(t *testing.T, files map[string][]byte) *RecipeSourceOption {
	t.Helper()
	registry, err := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "").
		ReadFile(t.Context(), recipe.RegistryFileName)
	if err != nil {
		t.Fatalf("setup: read registry: %v", err)
	}
	files[recipe.RegistryFileName] = append(registry, files[recipe.RegistryFileName]...)
	source := FilesystemSource(providertest.WriteDir(t, files))

	return &source
}

// crdOwnerCluster is a fake cluster whose client reads two manifest files of
// its own, and a target recipe that installs one from a component with no
// chart and the other beside a chart.
func crdOwnerCluster(t *testing.T) (f *fakeCluster, to string) {
	t.Helper()
	source := manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
		gatewayManifest:  crdManifest("routes.example.io"),
	})
	to = filepath.Join(t.TempDir(), "to.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n" +
		"    manifestFiles:\n      - " + crdsOnlyManifest + "\n" +
		"  - name: example-gateway\n    type: Helm\n    source: https://charts.invalid/synthetic\n" +
		"    version: 1.0.0\n    namespace: gateway-system\n    manifestFiles:\n      - " + gatewayManifest + "\n"
	if err := os.WriteFile(to, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", to, err)
	}

	return &fakeCluster{source: source}, to
}

// A recipe target is rendered as the asked deployer would render it. Flux
// takes Helm's default, under which a false installCRDs reads as unset, and
// names the chart of a component's manifest files after its release.
func TestUpgradeCheckCRDOwnersRendersARecipeAsTheDeployerWould(t *testing.T) {
	t.Parallel()

	gated := []byte("{{- if default true (index .Values \"example-gateway\").installCRDs }}\n" +
		"apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
		"metadata:\n  name: {{ .Chart.Name }}.example.io\n{{- end }}\n")
	widgets := inventory.CRDOwner{Name: "widgets.example.io", Component: "example-crds", Namespace: "example-system"}
	tests := []struct {
		deployer string
		want     []inventory.CRDOwner
	}{
		{deployer: "helm", want: []inventory.CRDOwner{{Name: widgets.Name, Component: widgets.Component,
			Release: "example-crds", Namespace: widgets.Namespace}}},
		{deployer: "flux", want: []inventory.CRDOwner{
			{Name: widgets.Name, Component: widgets.Component, Release: "example-system-example-crds",
				Namespace: widgets.Namespace},
			{Name: "example-gateway-post.example.io", Component: "example-gateway",
				Release: "gateway-system-example-gateway-post", Namespace: "gateway-system"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.deployer, func(t *testing.T) {
			t.Parallel()

			f := &fakeCluster{source: manifestSource(t, map[string][]byte{
				crdsOnlyManifest: crdManifest("widgets.example.io"),
				gatewayManifest:  gated,
			})}
			to := filepath.Join(t.TempDir(), "to.yaml")
			doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
				"  - name: example-crds\n    type: Helm\n    namespace: example-system\n" +
				"    manifestFiles:\n      - " + crdsOnlyManifest + "\n" +
				"  - name: example-gateway\n    type: Helm\n    source: https://charts.invalid/synthetic\n" +
				"    version: 1.0.0\n    namespace: gateway-system\n    overrides:\n      installCRDs: false\n" +
				"    manifestFiles:\n      - " + gatewayManifest + "\n"
			if err := os.WriteFile(to, []byte(doc), 0o600); err != nil {
				t.Fatalf("setup: write %s: %v", to, err)
			}

			report, err := f.client(t).UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: to, Deployer: tt.deployer})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if !report.CRDOwners.Checked {
				t.Fatalf("CRDOwners = %+v, want checked", report.CRDOwners)
			}
			if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, tt.want) {
				t.Errorf("CRD owner reads = %+v, want one for %+v", f.crdOpts, tt.want)
			}
		})
	}
}

func TestUpgradeCheckFromClusterReportsCRDOwners(t *testing.T) {
	t.Parallel()

	tests := []struct {
		deployer string
		// wantReleases are the releases the two CRDs are installed from.
		wantReleases [2]string
	}{
		{"helm", [2]string{"example-crds", "example-gateway-post"}},
		{"flux", [2]string{"example-system-example-crds", "gateway-system-example-gateway-post"}},
	}
	for _, tt := range tests {
		t.Run(tt.deployer, func(t *testing.T) {
			t.Parallel()

			f, to := crdOwnerCluster(t)
			widgets := inventory.CRDOwner{Name: "widgets.example.io", Component: "example-crds",
				Release: tt.wantReleases[0], Namespace: "example-system"}
			routes := inventory.CRDOwner{Name: "routes.example.io", Component: "example-gateway",
				Release: tt.wantReleases[1], Namespace: "gateway-system"}
			f.crdResult = inventory.CRDOwnersResult{Compared: 2, Installed: 1, Findings: []inventory.CRDOwnerMismatch{
				{CRDOwner: widgets, LiveRelease: "old-post", LiveNamespace: "old-system"},
			}}
			kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")

			report, err := f.client(t).UpgradeCheck(t.Context(), UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: tt.deployer, Kubeconfig: kubeconfig,
			})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if len(f.crdOpts) != 1 {
				t.Fatalf("CRD owner read called %d times, want once", len(f.crdOpts))
			}
			if got := f.crdOpts[0].Kubeconfig; got != kubeconfig {
				t.Errorf("read Kubeconfig = %q, want %q: the report must come from one cluster", got, kubeconfig)
			}
			if want := []inventory.CRDOwner{widgets, routes}; !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
				t.Errorf("read Owners = %+v, want %+v", f.crdOpts[0].Owners, want)
			}

			want := upgrade.CRDOwnersReport{Checked: true, Expected: 2, Installed: 1,
				Findings: []upgrade.CRDOwnerFinding{{
					Name: "widgets.example.io", Component: "example-crds",
					Release: tt.wantReleases[0], Namespace: "example-system",
					LiveRelease: "old-post", LiveNamespace: "old-system",
				}}}
			if !reflect.DeepEqual(report.CRDOwners, want) {
				t.Errorf("CRDOwners = %+v, want %+v", report.CRDOwners, want)
			}
			if failing := rowsFailing(report); report.Summary.Failing != failing {
				t.Errorf("Summary.Failing = %d, want %d: a CRD owner finding must not move the exit code",
					report.Summary.Failing, failing)
			}
		})
	}
}

func TestUpgradeCheckCRDOwnersNotChecked(t *testing.T) {
	t.Parallel()

	refuse, request := false, true
	tests := []struct {
		name       string
		req        UpgradeCheckRequest
		wantReason string
	}{
		{"argo cd runs no ownership check", UpgradeCheckRequest{From: FromCluster, Deployer: "argocd"},
			upgrade.CRDOwnersNoHelmRelease},
		{"the scan was turned off", UpgradeCheckRequest{From: FromCluster, Deployer: "helm", ScanAtRisk: &refuse},
			upgrade.CRDOwnersDeclined},
		{"an artifact comparison scans with no deployer named", UpgradeCheckRequest{ScanAtRisk: &request},
			upgrade.CRDOwnersNoDeployer},
		{"an artifact comparison asks for no cluster", UpgradeCheckRequest{}, upgrade.NotScannedOffline},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, to := crdOwnerCluster(t)
			req := tt.req
			req.To = to
			if req.From == "" {
				req.From = to
			}
			report, err := f.client(t).UpgradeCheck(t.Context(), req)
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if len(f.crdOpts) != 0 {
				t.Errorf("CRD owner read called %d times, want none", len(f.crdOpts))
			}
			if want := (upgrade.CRDOwnersReport{Reason: tt.wantReason}); !reflect.DeepEqual(report.CRDOwners, want) {
				t.Errorf("CRDOwners = %+v, want %+v", report.CRDOwners, want)
			}
		})
	}
}

// crdOwnerBundle writes the target of crdOwnerCluster out as a bundle built
// for deployer: the recipe, a record of two releases, and the two manifest
// files under the names given, each holding one CRD named for its release.
// The record leaves out each release named in unrecorded.
func crdOwnerBundle(t *testing.T, recipePath, deployer string, files [2]string, unrecorded ...string) string {
	t.Helper()
	doc, err := os.ReadFile(recipePath)
	if err != nil {
		t.Fatalf("setup: read %s: %v", recipePath, err)
	}
	dir := t.TempDir()
	if err = os.WriteFile(filepath.Join(dir, bundler.RecipeFileName), doc, 0o600); err != nil {
		t.Fatalf("setup: write bundle recipe: %v", err)
	}
	if deployer == "" {
		return dir
	}
	releases := []bundleinfo.Release{
		{Name: "example-crds", Component: "example-crds", Namespace: "bundled-crds", Path: "001-example-crds"},
		{Name: "example-gateway", Component: "example-gateway", Namespace: "bundled-gateway", Path: "002-example-gateway"},
		{Name: "example-gateway-post", Component: "example-gateway", Namespace: "bundled-gateway",
			Path: "003-example-gateway-post"},
	}
	if deployer == "flux" {
		// Every release of a Flux bundle has a HelmRelease, and one that
		// installs manifest files also the chart helm-controller renders
		// them from. example-gateway installs an upstream chart.
		for i := range releases {
			releases[i].Manifest = path.Join(releases[i].Path, "helmrelease.yaml")
			writeFluxRelease(t, dir, releases[i], releases[i].Name != "example-gateway")
		}
	}
	for i, release := range []bundleinfo.Release{releases[0], releases[2]} {
		if files[i] == "" {
			continue
		}
		file := filepath.Join(dir, release.Path, "templates", filepath.FromSlash(files[i]))
		if err = os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err = os.WriteFile(file, crdManifest("bundled."+release.Name+".example.io"), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	info := &bundleinfo.BundleInfo{
		Build: bundleinfo.Build{Deployer: deployer, Recipe: bundleinfo.Recipe{
			Path: bundler.RecipeFileName, Digest: "sha256:" + strings.Repeat("0", 64)}},
		Layout: bundleinfo.Layout{Entrypoint: "deploy.sh", Releases: slices.DeleteFunc(releases,
			func(r bundleinfo.Release) bool { return slices.Contains(unrecorded, r.Name) })},
	}
	if _, err = bundleinfo.Write(t.Context(), dir, info); err != nil {
		t.Fatalf("setup: write bundle record: %v", err)
	}

	return dir
}

// writeFluxRelease writes the HelmRelease of a Flux bundle's release into the
// bundle at dir and, with chart, the Chart.yaml of the chart built for it.
func writeFluxRelease(t *testing.T, dir string, release bundleinfo.Release, chart bool) {
	t.Helper()
	files := map[string]string{"helmrelease.yaml": "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\n" +
		"metadata:\n  name: " + release.Name + "\n  namespace: flux-system\n" +
		"spec:\n  targetNamespace: " + release.Namespace + "\n"}
	if chart {
		files["Chart.yaml"] = "apiVersion: v2\nname: " + release.Name + "\nversion: 0.0.0-dev\n"
	}
	for name, content := range files {
		file := filepath.Join(dir, release.Path, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
}

// makeBundle builds the recipe at recipePath into a bundle with opts and
// returns its directory.
func makeBundle(t *testing.T, client *Client, recipePath string, opts ...bundleconfig.Option) string {
	t.Helper()
	loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("setup: LoadRecipe: %v", err)
	}
	dir := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
		Config: bundleconfig.NewConfig(opts...), OutputDir: dir})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
	}
	return dir
}

// A bundle carries its own copy of every manifest file and its own record of
// the release each one installs from, and the check reads those: this
// client's file at the same path may hold other CRDs.
func TestUpgradeCheckCRDOwnersReadsABundleTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		deployer string
		files    [2]string
		want     [2]string
	}{
		{"files under their base name", "helm", [2]string{"crds.yaml", "crds.yaml"},
			[2]string{"example-crds", "example-gateway-post"}},
		{"files under their catalog path", "flux", [2]string{crdsOnlyManifest, gatewayManifest},
			[2]string{"bundled-crds-example-crds", "bundled-gateway-example-gateway-post"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, recipePath := crdOwnerCluster(t)
			// A disabled component installs nothing, so its manifest files
			// have no release in the record and must not refuse the check.
			disabled := "  - name: example-disabled\n    type: Helm\n    namespace: disabled-system\n" +
				"    overrides:\n      enabled: false\n    manifestFiles:\n      - " + crdsOnlyManifest + "\n"
			appendFile(t, recipePath, disabled)
			bundle := crdOwnerBundle(t, recipePath, tt.deployer, tt.files)
			if _, err := f.client(t).UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: tt.deployer}); err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if len(f.crdOpts) != 1 {
				t.Fatalf("CRD owner read called %d times, want 1", len(f.crdOpts))
			}
			want := []inventory.CRDOwner{
				{Name: "bundled.example-crds.example.io", Component: "example-crds",
					Release: tt.want[0], Namespace: "bundled-crds"},
				{Name: "bundled.example-gateway-post.example.io", Component: "example-gateway",
					Release: tt.want[1], Namespace: "bundled-gateway"},
			}
			if got := f.crdOpts[0].Owners; !reflect.DeepEqual(got, want) {
				t.Errorf("owners = %+v, want %+v", got, want)
			}
		})
	}
}

// The lookup finds each manifest file where the bundler puts it. A file whose
// render is empty is never written, and a component whose pre-manifests all
// render empty gets no "-pre" release at all. Both install no CRD: neither is
// a bundle the check could not read. A flux bundle holds the files unrendered,
// so the check renders them with the values its HelmRelease states, and leaves
// a release that also takes values from a ConfigMap unread.
func TestUpgradeCheckCRDOwnersReadsWhatTheBundlerWrites(t *testing.T) {
	t.Parallel()

	const (
		conditionalManifest    = "components/example-crds/manifests/conditional.yaml"
		conditionalPreManifest = "components/example-crds/manifests/conditional-pre.yaml"
	)
	tests := []struct {
		name     string
		deployer bundleconfig.DeployerType
		want     [2]string
		// static gives the conditional files no template action.
		static bool
		// dynamic hands the bundler --dynamic paths, which Flux moves into a
		// ConfigMap the HelmRelease reads through valuesFrom.
		dynamic map[string][]string
		// unread is the reason a bundle leaves the section unchecked.
		unread string
	}{
		{name: "helm", deployer: bundleconfig.DeployerHelm, want: [2]string{"example-crds", "example-gateway-post"}},
		{name: "helmfile", deployer: bundleconfig.DeployerHelmfile,
			want: [2]string{"example-crds", "example-gateway-post"}},
		{name: "terraform", deployer: bundleconfig.DeployerTerraform,
			want: [2]string{"example-crds", "example-gateway-post"}},
		{name: "fleet", deployer: bundleconfig.DeployerFleet, want: [2]string{"example-crds", "example-gateway-post"}},
		{name: "flux", deployer: bundleconfig.DeployerFlux, static: true,
			want: [2]string{"example-system-example-crds", "gateway-system-example-gateway-post"}},
		{name: "flux with a templated CRD file", deployer: bundleconfig.DeployerFlux,
			want: [2]string{"example-system-example-crds", "gateway-system-example-gateway-post"}},
		{name: "flux with values a ConfigMap supplies", deployer: bundleconfig.DeployerFlux,
			want:    [2]string{"example-system-example-crds", "gateway-system-example-gateway-post"},
			dynamic: map[string][]string{"example-crds": {"region"}},
			unread:  "which helm-controller reads from a ConfigMap or Secret"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			conditional := append(append([]byte("{{- if .Values.neverSet }}\n"),
				crdManifest("conditional.example.io")...), []byte("{{- end }}\n")...)
			if tt.static {
				conditional = []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: conditional\n")
			}
			files := map[string][]byte{
				crdsOnlyManifest:       crdManifest("widgets.example.io"),
				conditionalManifest:    conditional,
				conditionalPreManifest: conditional,
				// The name comes from the component's values, so the CRD is
				// found only when they reach the render.
				gatewayManifest: []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
					"metadata:\n  name: {{ (index .Values \"example-gateway\").crdName }}\n"),
			}
			if tt.dynamic != nil {
				// The bundler takes --dynamic paths of registry components only.
				files[recipe.RegistryFileName] = []byte("  - name: example-crds\n    displayName: Example CRDs\n" +
					"    class: ops\n    helm:\n      defaultNamespace: example-system\n")
			}
			f := &fakeCluster{source: manifestSource(t, files)}
			recipePath := filepath.Join(t.TempDir(), "to.yaml")
			doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
				"  - name: example-crds\n    type: Helm\n    namespace: example-system\n" +
				"    manifestFiles:\n      - " + crdsOnlyManifest + "\n      - " + conditionalManifest + "\n" +
				"    preManifestFiles:\n      - " + conditionalPreManifest + "\n" +
				"  - name: example-gateway\n    type: Helm\n    source: https://charts.invalid/synthetic\n" +
				"    chart: synthetic\n    version: 1.0.0\n    namespace: gateway-system\n" +
				"    overrides:\n      crdName: routes.example.io\n" +
				"    manifestFiles:\n      - " + gatewayManifest + "\n"
			if err := os.WriteFile(recipePath, []byte(doc), 0o600); err != nil {
				t.Fatalf("setup: write %s: %v", recipePath, err)
			}
			client := f.client(t)
			loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
			if err != nil {
				t.Fatalf("setup: LoadRecipe: %v", err)
			}
			bundle := t.TempDir()
			artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
				Config: bundleconfig.NewConfig(bundleconfig.WithDeployer(tt.deployer),
					bundleconfig.WithDynamicValues(tt.dynamic)), OutputDir: bundle,
			})
			if err != nil || artifact.HasErrors() {
				t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
			}

			report, err := client.UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: string(tt.deployer)})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if tt.unread != "" {
				// Both releases whose values helm-controller reads later are
				// unknown. The other component's CRD is still compared, and so
				// is widgets.example.io: its file has no template action, so it
				// installs that CRD whatever the values.
				gaps := report.CRDOwners.Unchecked
				unread := report.CRDOwners.Reason == upgrade.CRDOwnersPartial && len(gaps) == 2
				for _, gap := range gaps {
					unread = unread && gap.Component == "example-crds" && strings.Contains(gap.Reason, tt.unread)
				}
				want := []inventory.CRDOwner{
					{Name: "widgets.example.io", Component: "example-crds", Release: tt.want[0], Namespace: "example-system"},
					{Name: "routes.example.io", Component: "example-gateway", Release: tt.want[1], Namespace: "gateway-system"},
				}
				if report.CRDOwners.Checked || !unread || len(f.crdOpts) != 1 ||
					!reflect.DeepEqual(f.crdOpts[0].Owners, want) {

					t.Errorf("CRDOwners = %+v after reads %+v, want partly checked naming %q, reading %+v",
						report.CRDOwners, f.crdOpts, tt.unread, want)
				}
				return
			}
			if !report.CRDOwners.Checked {
				t.Fatalf("CRDOwners = %+v, want checked", report.CRDOwners)
			}
			want := []inventory.CRDOwner{
				{Name: "widgets.example.io", Component: "example-crds", Release: tt.want[0], Namespace: "example-system"},
				{Name: "routes.example.io", Component: "example-gateway", Release: tt.want[1], Namespace: "gateway-system"},
			}
			if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
				t.Errorf("CRD owner reads = %+v, want one for %+v", f.crdOpts, want)
			}
		})
	}
}

// A manifest-only component gets no "-post" release, so a deployed component
// named "<x>-post" is a release of its own and not where <x>'s CRDs go.
func TestUpgradeCheckCRDOwnersReadsAManifestOnlyComponentBesideAPostNamedOne(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
	})}
	recipePath := filepath.Join(t.TempDir(), "to.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n" +
		"    manifestFiles:\n      - " + crdsOnlyManifest + "\n" +
		"  - name: example-crds-post\n    type: Helm\n    source: https://charts.invalid/synthetic\n" +
		"    chart: synthetic\n    version: 1.0.0\n    namespace: other-system\n"
	if err := os.WriteFile(recipePath, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", recipePath, err)
	}
	client := f.client(t)
	loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("setup: LoadRecipe: %v", err)
	}
	bundle := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
		Config: bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)), OutputDir: bundle,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
	}

	report, err := client.UpgradeCheck(t.Context(),
		UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: string(bundleconfig.DeployerHelm)})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if !report.CRDOwners.Checked {
		t.Fatalf("CRDOwners = %+v, want checked", report.CRDOwners)
	}
	want := []inventory.CRDOwner{
		{Name: "widgets.example.io", Component: "example-crds", Release: "example-crds", Namespace: "example-system"},
	}
	if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
		t.Errorf("CRD owner reads = %+v, want one for %+v", f.crdOpts, want)
	}
}

// The bundler deploys a component named "<x>-pre" next to <x> only when every
// pre-manifest of <x> renders empty, so <x> gets no "-pre" release and its
// pre-manifests install no CRD. The check reads such a bundle like any other.
func TestUpgradeCheckCRDOwnersReadsADeployedPreNamedComponent(t *testing.T) {
	t.Parallel()

	const preManifest = "components/example-crds/manifests/pre.yaml"
	empty := append(append([]byte("{{- if .Values.neverSet }}\n"),
		crdManifest("gadgets.example.io")...), []byte("{{- end }}\n")...)
	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
		preManifest:      empty,
	})}
	recipePath := filepath.Join(t.TempDir(), "to.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n" +
		"    manifestFiles:\n      - " + crdsOnlyManifest + "\n" +
		"    preManifestFiles:\n      - " + preManifest + "\n" +
		"  - name: example-crds-pre\n    type: Helm\n    source: https://charts.invalid/synthetic\n" +
		"    chart: synthetic\n    version: 1.0.0\n    namespace: example-system\n"
	if err := os.WriteFile(recipePath, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", recipePath, err)
	}
	client := f.client(t)
	loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("setup: LoadRecipe: %v", err)
	}
	bundle := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
		Config: bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)), OutputDir: bundle,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
	}

	report, err := client.UpgradeCheck(t.Context(),
		UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: string(bundleconfig.DeployerHelm)})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if !report.CRDOwners.Checked {
		t.Fatalf("CRDOwners = %+v, want checked", report.CRDOwners)
	}
	want := []inventory.CRDOwner{
		{Name: "widgets.example.io", Component: "example-crds", Release: "example-crds", Namespace: "example-system"},
	}
	if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
		t.Errorf("CRD owner reads = %+v, want one for %+v", f.crdOpts, want)
	}
}

// A bundle's recipe.yaml keeps a component the selected profile's install gate
// turned off, though the bundle does not deploy it, so its name does not clash
// with the "-pre" release the bundler injects for another component: the check
// reads that release's CRDs instead of giving up on it.
func TestUpgradeCheckCRDOwnersIgnoresAGatedPreNamedComponent(t *testing.T) {
	t.Parallel()

	const preManifest = "components/example-crds/manifests/pre.yaml"
	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
		preManifest:      crdManifest("gadgets.example.io"),
	})}
	recipePath := filepath.Join(t.TempDir(), "to.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n" +
		"    manifestFiles:\n      - " + crdsOnlyManifest + "\n" +
		"    preManifestFiles:\n      - " + preManifest + "\n"
	if err := os.WriteFile(recipePath, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", recipePath, err)
	}
	client := f.client(t)
	loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("setup: LoadRecipe: %v", err)
	}
	bundle := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
		Config: bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerHelm)), OutputDir: bundle,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
	}
	// The bundler appends a gated component to recipe.yaml with its install
	// gate off; it would refuse the recipe if example-crds-pre were deployed.
	bundled := filepath.Join(bundle, bundler.RecipeFileName)
	written, err := os.ReadFile(bundled)
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	gated := strings.Replace(string(written), "componentRefs:\n",
		"componentRefs:\n  - name: example-crds-pre\n    type: Helm\n    source: https://charts.invalid/synthetic\n"+
			"    version: 1.0.0\n    namespace: example-system\n    overrides:\n      install: false\n", 1)
	if err = os.WriteFile(bundled, []byte(gated), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	report, err := client.UpgradeCheck(t.Context(),
		UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: string(bundleconfig.DeployerHelm)})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if !report.CRDOwners.Checked {
		t.Fatalf("CRDOwners = %+v, want checked", report.CRDOwners)
	}
	want := []inventory.CRDOwner{
		{Name: "gadgets.example.io", Component: "example-crds", Release: "example-crds-pre", Namespace: "example-system"},
		{Name: "widgets.example.io", Component: "example-crds", Release: "example-crds", Namespace: "example-system"},
	}
	if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
		t.Errorf("CRD owner reads = %+v, want one for %+v", f.crdOpts, want)
	}
}

// A bundle the check cannot read the CRDs of is never reported clean, and
// never read as this client's data instead.
func TestUpgradeCheckCRDOwnersUnreadableBundleTarget(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		built string
		files [2]string
		// relisted replaces the gateway manifest's path in the bundle's recipe.
		relisted string
		// prelisted adds a pre-manifest file to example-crds in the bundle's
		// recipe.
		prelisted  string
		unrecorded string
		// templated replaces the bundled CRDs file with this content.
		templated string
		// deployer is the one the check is asked about; empty means helm.
		deployer   string
		wantReason string
		// exact compares the whole reason, for one that carries guidance.
		exact bool
		// partial is a reason only example-crds's release is listed with,
		// the other release still being compared.
		partial bool
	}{
		{name: "built before the record existed", wantReason: upgrade.CRDOwnersBundleNoRecord, exact: true},
		{name: "built for another deployer", built: "flux", files: [2]string{crdsOnlyManifest, gatewayManifest},
			wantReason: `built for the "flux" deployer`},
		{name: "recording a release whose folder is not there", built: "helm", files: [2]string{"crds.yaml", ""},
			wantReason: "holds no folder for release example-gateway-post"},
		{name: "listing a manifest file outside its release", built: "helm", files: [2]string{"crds.yaml", "crds.yaml"},
			relisted: "../../001-example-crds/templates/crds.yaml", wantReason: "is not a path inside a release"},
		{name: "recording no release for a component's manifest files", built: "helm",
			files: [2]string{"crds.yaml", "crds.yaml"}, unrecorded: "example-crds",
			wantReason: "the bundle records no release for the manifest files of component example-crds"},
		// Flux writes a "-pre" release whenever a component lists pre-manifest
		// files, so its absence is a broken record, not an empty render.
		{name: "a flux bundle recording no -pre release", built: "flux", deployer: "flux",
			files: [2]string{crdsOnlyManifest, gatewayManifest}, prelisted: crdsOnlyManifest,
			wantReason: "the bundle records no release for the manifest files of component example-crds"},
		// A helm bundle is rendered, so template text left in one is a file
		// that does not parse, not one still to render.
		{name: "holding a file that does not parse", built: "helm", files: [2]string{"crds.yaml", "crds.yaml"},
			templated: "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
				"metadata:\n  name: {{ .Values.crdName }}\n",
			wantReason: "example-crds installs cannot be read", partial: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, recipePath := crdOwnerCluster(t)
			bundle := crdOwnerBundle(t, recipePath, tt.built, tt.files, tt.unrecorded)
			if tt.relisted != "" || tt.prelisted != "" {
				bundled := filepath.Join(bundle, bundler.RecipeFileName)
				doc, err := os.ReadFile(bundled)
				if err != nil {
					t.Fatalf("setup: %v", err)
				}
				text := string(doc)
				if tt.relisted != "" {
					text = strings.Replace(text, gatewayManifest, tt.relisted, 1)
				}
				if tt.prelisted != "" {
					listed := "      - " + crdsOnlyManifest + "\n"
					text = strings.Replace(text, listed,
						listed+"    preManifestFiles:\n      - "+tt.prelisted+"\n", 1)
				}
				if err = os.WriteFile(bundled, []byte(text), 0o600); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			if tt.templated != "" {
				bundled := filepath.Join(bundle, "001-example-crds", "templates", "crds.yaml")
				if err := os.WriteFile(bundled, []byte(tt.templated), 0o600); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			deployer := tt.deployer
			if deployer == "" {
				deployer = "helm"
			}
			report, err := f.client(t).UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: deployer})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if tt.partial {
				gaps := report.CRDOwners.Unchecked
				if report.CRDOwners.Checked || report.CRDOwners.Reason != upgrade.CRDOwnersPartial ||
					len(gaps) != 1 || gaps[0].Release != "example-crds" ||
					!strings.Contains(gaps[0].Reason, tt.wantReason) || len(f.crdOpts) != 1 {

					t.Errorf("CRDOwners = %+v after %d reads, want example-crds unchecked naming %q, "+
						"the other release read", report.CRDOwners, len(f.crdOpts), tt.wantReason)
				}
				return
			}
			if len(f.crdOpts) != 0 {
				t.Errorf("CRD owner read called %d times, want none", len(f.crdOpts))
			}
			matched := strings.Contains(report.CRDOwners.Reason, tt.wantReason)
			if tt.exact {
				matched = report.CRDOwners.Reason == tt.wantReason
			}
			if report.CRDOwners.Checked || !matched {
				t.Errorf("CRDOwners = %+v, want not checked with reason %q (exact: %t)",
					report.CRDOwners, tt.wantReason, tt.exact)
			}
		})
	}
}

// A target that installs no CRD from a manifest file has nothing to look for,
// which is a check that ran and not one that was skipped.
func TestUpgradeCheckCRDOwnersWithNothingToLookFor(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{}
	to := clusterRecipe(t, filepath.Join(t.TempDir(), "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})
	report, err := f.client(t).UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if len(f.crdOpts) != 0 {
		t.Errorf("CRD owner read called %d times, want none", len(f.crdOpts))
	}
	if want := (upgrade.CRDOwnersReport{Checked: true}); !reflect.DeepEqual(report.CRDOwners, want) {
		t.Errorf("CRDOwners = %+v, want %+v", report.CRDOwners, want)
	}
}

func TestUpgradeCheckCRDOwnersFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// abort is what the caller's context reports once the read returns.
		abort    error
		crdErr   error
		wantCode errors.ErrorCode
	}{
		{name: "RBAC denies the read",
			crdErr: errors.New(errors.ErrCodeUnavailable, "customresourcedefinitions is forbidden")},
		{name: "the operator cancels during the read", abort: context.Canceled, crdErr: context.Canceled,
			wantCode: errors.ErrCodeCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f, to := crdOwnerCluster(t)
			f.crdErr = tt.crdErr
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			if tt.abort != nil {
				f.onCRDs = func() { cancel(tt.abort) }
			}

			report, err := f.client(t).UpgradeCheck(ctx, UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"})
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("UpgradeCheck failed on an advisory check's error: %v", err)
			}
			reason := report.CRDOwners.Reason
			if report.CRDOwners.Checked || !strings.HasPrefix(reason, "the check failed: ") || !strings.Contains(reason, "forbidden") {
				t.Errorf("CRDOwners = %+v, want it unchecked with the cause named", report.CRDOwners)
			}
			if failing := rowsFailing(report); report.Summary.Failing != failing {
				t.Errorf("Summary.Failing = %d, want %d", report.Summary.Failing, failing)
			}
		})
	}
}

// A target the check cannot read in full is reported unchecked with the cause
// named, and never as a clean check of the part it could read: a release whose
// CRDs cannot all be known is listed with its reason.
func TestUpgradeCheckCRDOwnersUnreadableTarget(t *testing.T) {
	t.Parallel()

	const ref = "  - name: example-crds\n    type: Helm\n"
	tests := []struct {
		name       string
		files      map[string][]byte
		ref        string
		wantReads  int
		wantReason string
		// gap is a reason the release is listed with, not the section's.
		gap bool
	}{
		{
			name: "a CRD whose name cannot be read",
			files: map[string][]byte{
				crdsOnlyManifest: []byte("kind: CustomResourceDefinition\nmetadata: {name: [unclosed\n"),
			},
			ref:        ref + "    namespace: example-system\n",
			wantReason: crdsOnlyManifest,
			gap:        true,
		},
		{
			// A bundle built from other data names files this client lacks.
			name:       "a manifest file this client's data does not hold",
			files:      map[string][]byte{},
			ref:        ref + "    namespace: example-system\n",
			wantReason: crdsOnlyManifest + " of component example-crds is not in the data",
			gap:        true,
		},
		{
			name:       "a component with no namespace",
			files:      map[string][]byte{crdsOnlyManifest: crdManifest("widgets.example.io")},
			ref:        ref,
			wantReason: "component example-crds sets no namespace",
			gap:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			to := filepath.Join(t.TempDir(), "to.yaml")
			doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
				tt.ref + "    manifestFiles:\n      - " + crdsOnlyManifest + "\n"
			if err := os.WriteFile(to, []byte(doc), 0o600); err != nil {
				t.Fatalf("setup: write %s: %v", to, err)
			}
			f := &fakeCluster{source: manifestSource(t, tt.files)}
			// The real read, for the validation it runs ahead of any cluster
			// call, pointed at a kubeconfig that reaches none.
			absent := filepath.Join(t.TempDir(), "absent")
			f.crdRead = func(ctx context.Context, opts inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error) {
				opts.Kubeconfig = absent
				return inventory.ScanCRDOwners(ctx, opts)
			}

			report, err := f.client(t).UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			reason := report.CRDOwners.Reason
			if tt.gap {
				if reason != upgrade.CRDOwnersPartial || len(report.CRDOwners.Unchecked) != 1 {
					t.Fatalf("CRDOwners = %+v, want one release unchecked", report.CRDOwners)
				}
				reason = report.CRDOwners.Unchecked[0].Reason
			}
			if report.CRDOwners.Checked || !strings.Contains(reason, tt.wantReason) {
				t.Errorf("CRDOwners = %+v, want it unchecked with a reason containing %q",
					report.CRDOwners, tt.wantReason)
			}
			if len(f.crdOpts) != tt.wantReads {
				t.Errorf("CRD owner read called %d times, want %d", len(f.crdOpts), tt.wantReads)
			}
		})
	}
}

// A Flux release keeps each manifest file under its whole catalog path and a
// localformat release under its file name, so a file named like another
// listed file's path must not be read for it.
func TestBundledManifestReadsTheDeployersPath(t *testing.T) {
	t.Parallel()

	const nested = "components/example-gateway/manifests/crds.yaml"
	tests := []struct {
		name     string
		deployer inventory.Deployer
		file     string
		want     string
	}{
		{name: "flux reads the nested file by its catalog path", deployer: inventory.DeployerFlux,
			file: nested, want: "nested.example.io"},
		{name: "flux reads the top-level file by its catalog path", deployer: inventory.DeployerFlux,
			file: "crds.yaml", want: "top.example.io"},
		{name: "helm reads the file by its name", deployer: inventory.DeployerHelm,
			file: nested, want: "top.example.io"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			release := &bundleinfo.Release{Name: "example-gateway-post", Path: "003-example-gateway-post"}
			for file, crd := range map[string]string{"crds.yaml": "top.example.io", nested: "nested.example.io"} {
				path := filepath.Join(dir, release.Path, "templates", filepath.FromSlash(file))
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatalf("setup: %v", err)
				}
				if err := os.WriteFile(path, crdManifest(crd), 0o600); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}

			data, err := bundledManifest(t.Context(), dir, tt.deployer, release, "example-gateway", tt.file)
			if err != nil {
				t.Fatalf("bundledManifest: %v", err)
			}
			if got, err := manifest.CRDNames(data); err != nil || len(got) != 1 || got[0] != tt.want {
				t.Errorf("CRDs of bundledManifest = %v, %v, want [%s]", got, err, tt.want)
			}
		})
	}
}

// helm-controller renders a Flux release's files as one chart: a template can
// include a define from a partial beside it, and neither the partial nor a
// NOTES.txt installs anything.
func TestFluxCRDNamesRendersTheReleaseAsOneChart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	release := &bundleinfo.Release{Name: "example-gateway-post", Namespace: "gateway-system",
		Path: "003-example-gateway-post", Manifest: "003-example-gateway-post/helmrelease.yaml"}
	writeFluxRelease(t, dir, *release, true)
	appendFile(t, filepath.Join(dir, release.Manifest), "  values:\n    example-gateway:\n      group: example.io\n")
	const (
		helpers = "components/example-gateway/manifests/_helpers.tpl"
		crds    = "components/example-gateway/manifests/crds.yaml"
		notes   = "components/example-gateway/manifests/NOTES.txt"
	)
	for file, content := range map[string]string{
		helpers: `{{- define "example.crdName" -}}{{ (index .Values "example-gateway").group }}{{- end -}}`,
		crds: "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
			"metadata:\n  name: routes.{{ include \"example.crdName\" . }}\n",
		notes: "kind: CustomResourceDefinition\nmetadata:\n  name: notes.example.io\n",
	} {
		path := filepath.Join(dir, release.Path, "templates", filepath.FromSlash(file))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}

	got, unknown, err := fluxCRDNames(t.Context(), dir, release, "example-gateway", []string{helpers, crds, notes})
	if err != nil || unknown != "" {
		t.Fatalf("fluxCRDNames: %q, %v", unknown, err)
	}
	if want := []string{"routes.example.io"}; !reflect.DeepEqual(got, want) {
		t.Errorf("fluxCRDNames = %v, want %v", got, want)
	}
}

// The bundler drops a component's manifest files by value, as it does
// dynamo-platform's a4x storage class when a4xStorageClass.create is false,
// and then writes no "-post" release for a component with a chart. Its
// absence installs no CRD, so the check still runs.
func TestUpgradeCheckCRDOwnersWithNoPostRelease(t *testing.T) {
	t.Parallel()

	for deployer, release := range map[string]string{"helm": "example-crds", "flux": "bundled-crds-example-crds"} {
		t.Run(deployer, func(t *testing.T) {
			t.Parallel()

			f, recipePath := crdOwnerCluster(t)
			crds := path.Base(crdsOnlyManifest)
			if deployer == "flux" {
				crds = crdsOnlyManifest
			}
			bundle := crdOwnerBundle(t, recipePath, deployer, [2]string{crds, ""}, "example-gateway-post")
			f.crdResult = inventory.CRDOwnersResult{Compared: 1}
			if err := os.MkdirAll(filepath.Join(bundle, "002-example-gateway", "templates"), 0o750); err != nil {
				t.Fatalf("setup: %v", err)
			}

			report, err := f.client(t).UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: deployer})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if !report.CRDOwners.Checked || report.CRDOwners.Expected != 1 {
				t.Errorf("CRDOwners = %+v, want checked with 1 expected", report.CRDOwners)
			}
			// The chart component adds no owner; the other is still read under
			// its own release.
			want := []inventory.CRDOwner{{Name: "bundled.example-crds.example.io", Component: "example-crds",
				Release: release, Namespace: "bundled-crds"}}
			if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
				t.Errorf("CRD owner reads = %+v, want one with Owners %+v", f.crdOpts, want)
			}
		})
	}
}

func appendFile(t *testing.T, name, text string) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("setup: open %s: %v", name, err)
	}
	if _, err = f.WriteString(text); err != nil {
		t.Fatalf("setup: append to %s: %v", name, err)
	}
	if err = f.Close(); err != nil {
		t.Fatalf("setup: close %s: %v", name, err)
	}
}

// fluxTarget writes a recipe whose manifest-only example-crds component has
// one pre and one post manifest file and installCRDs set false, and returns
// what the check reads for a Flux target: the recipe itself or, with bundled,
// the Flux bundle built from it by AICR fluxBundleVersion.
func fluxTarget(t *testing.T, client *Client, bundled bool, namespace string) string {
	t.Helper()
	recipePath := filepath.Join(t.TempDir(), "to.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
		"  - name: example-crds\n    type: Helm\n    namespace: " + namespace + "\n" +
		"    overrides:\n      installCRDs: false\n" +
		"    preManifestFiles:\n      - " + fluxPreManifest + "\n" +
		"    manifestFiles:\n      - " + crdsOnlyManifest + "\n"
	if err := os.WriteFile(recipePath, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", recipePath, err)
	}
	if !bundled {
		return recipePath
	}
	loaded, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("setup: LoadRecipe: %v", err)
	}
	dir := t.TempDir()
	artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
		Config: bundleconfig.NewConfig(bundleconfig.WithDeployer(bundleconfig.DeployerFlux),
			bundleconfig.WithVersion(fluxBundleVersion)), OutputDir: dir,
	})
	if err != nil || artifact.HasErrors() {
		t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
	}
	return dir
}

const (
	fluxPreManifest = "components/example-crds/manifests/crds-pre.yaml"
	// fluxBundleVersion differs from the client's version, so a bundle
	// target is seen to render with the chart version its Chart.yaml records.
	fluxBundleVersion = "v4.5.6"
)

// A Flux target renders each release's files in the context helm-controller
// renders them in: the release's chart name (-pre for the pre-manifests), the
// chart version (the AICR build's for a recipe, the bundle's Chart.yaml for a
// bundle), the release namespace, and Helm's default. The template cuts the
// version before any build metadata, where an OCI chart's digest would be.
func TestUpgradeCheckCRDOwnersPinsTheFluxRenderContext(t *testing.T) {
	t.Parallel()

	contextual := []byte("{{- if default true (index .Values \"example-crds\").installCRDs }}\n" +
		"apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\n" +
		"metadata:\n  name: {{ .Chart.Name }}.{{ trunc 5 .Chart.Version }}.{{ .Release.Namespace }}.example.io\n{{- end }}\n")
	for _, bundled := range []bool{false, true} {
		name, version := "recipe", "1.2.3"
		if bundled {
			name, version = "bundle", "4.5.6"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := &fakeCluster{version: "v1.2.3", source: manifestSource(t, map[string][]byte{
				fluxPreManifest: contextual, crdsOnlyManifest: contextual})}
			client := f.client(t)
			to := fluxTarget(t, client, bundled, "example-system")
			report, err := client.UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "flux"})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if !report.CRDOwners.Checked || len(f.crdOpts) != 1 {
				t.Fatalf("CRDOwners = %+v after %d reads, want checked", report.CRDOwners, len(f.crdOpts))
			}
			got := make([]string, 0, len(f.crdOpts[0].Owners))
			for _, owner := range f.crdOpts[0].Owners {
				got = append(got, owner.Name)
			}
			want := []string{
				"example-crds-pre." + version + ".example-system.example.io",
				"example-crds." + version + ".example-system.example.io",
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("CRDs read = %v, want %v", got, want)
			}
		})
	}
}

// A Flux bundle's manifest files render with their HelmRelease's whole
// spec.values as .Values, as helm-controller renders them, so a key an
// edited bundle sets at the root of spec.values steers a template there too.
func TestUpgradeCheckCRDOwnersRendersAFluxBundleWithItsWholeValues(t *testing.T) {
	t.Parallel()

	gated := []byte("{{- if .Values.installCRDs }}\n" + string(crdManifest("rooted.example.io")) + "{{- end }}\n")
	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		fluxPreManifest: crdManifest("early.example.io"), crdsOnlyManifest: gated})}
	client := f.client(t)
	to := fluxTarget(t, client, true, "example-system")
	releases, _ := filepath.Glob(filepath.Join(to, "*example-crds", "helmrelease.yaml"))
	if len(releases) != 1 {
		t.Fatalf("setup: HelmRelease of the example-crds release = %v, want one", releases)
	}
	appendFile(t, releases[0], "\n    installCRDs: true\n")

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "flux"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if !report.CRDOwners.Checked || len(f.crdOpts) != 1 {
		t.Fatalf("CRDOwners = %+v after %d reads, want checked", report.CRDOwners, len(f.crdOpts))
	}
	got := make([]string, 0, len(f.crdOpts[0].Owners))
	for _, owner := range f.crdOpts[0].Owners {
		got = append(got, owner.Name)
	}
	if want := []string{"early.example.io", "rooted.example.io"}; !reflect.DeepEqual(got, want) {
		t.Errorf("CRDs read = %v, want %v", got, want)
	}
}

// A Flux target whose files do not render, or render a CRD without a name,
// lists the release unchecked and still compares the -pre release beside it,
// and a Flux bundle whose chart cannot be read leaves the section unchecked
// and reads no CRD, where swallowing the failure would read as no CRDs.
func TestUpgradeCheckCRDOwnersFluxRenderFailures(t *testing.T) {
	t.Parallel()

	fails := []byte("{{ fail \"not configured\" }}\n")
	// helm-controller fails a field read through a missing key; a render
	// that dropped the block would read as installing no CRD.
	missingKey := []byte("{{- if .Values.absent.crds.enabled }}\n" + string(crdManifest("gated.example.io")) +
		"{{- end }}\n")
	nameless := []byte("{{- /* rendered */ -}}\napiVersion: apiextensions.k8s.io/v1\n" +
		"kind: CustomResourceDefinition\nmetadata:\n  labels: {}\n")
	tests := []struct {
		name    string
		file    []byte
		bundled bool
		// edit holds file in the bundle in place of the one it was built
		// from, for a file the bundler refuses.
		edit bool
		// chart replaces the bundle's Chart.yaml for the example-crds
		// release; remove deletes it.
		chart  []byte
		remove bool
		// namespace is the component's, written into the recipe as is;
		// empty means example-system.
		namespace  string
		wantReason string
		// gaps is how many releases are listed unchecked, and the section
		// reason is wantReason when there are none.
		gaps int
	}{
		{name: "recipe that fails", file: fails, wantReason: "do not render as Flux renders release", gaps: 1},
		{name: "recipe with a nameless CRD", file: nameless, wantReason: "no metadata.name", gaps: 1},
		{name: "recipe component without a namespace", file: append([]byte("# {{ .Release.Namespace }}\n"),
			crdManifest("widgets.example.io")...), namespace: `""`, wantReason: "bundle's Flux namespace", gaps: 2},
		{name: "static recipe component without a namespace", file: crdManifest("widgets.example.io"),
			namespace: `""`, wantReason: "sets no namespace, so the CRDs its manifest files install", gaps: 2},
		{name: "bundle that fails", file: fails, bundled: true, edit: true, wantReason: "do not render with release", gaps: 1},
		{name: "bundle reading through a missing key", file: missingKey, bundled: true,
			wantReason: "do not render with release", gaps: 1},
		{name: "bundle with a nameless CRD", file: nameless, bundled: true, wantReason: "no metadata.name",
			gaps: 1},
		{name: "bundle without a Chart.yaml", file: crdManifest("widgets.example.io"), bundled: true,
			remove: true, wantReason: "holds no Chart.yaml"},
		{name: "bundle with an unparsable Chart.yaml", file: crdManifest("widgets.example.io"), bundled: true,
			chart: []byte("name: [unclosed\n"), wantReason: "failed to parse"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// The Flux bundler refuses only a template that reaches fail, so
			// that case builds from a valid file and then holds tt.file in
			// its place, as a bundle edited after it was built does.
			catalog := tt.file
			if tt.edit {
				catalog = crdManifest("widgets.example.io")
			}
			f := &fakeCluster{source: manifestSource(t, map[string][]byte{
				fluxPreManifest: crdManifest("early.example.io"), crdsOnlyManifest: catalog})}
			client := f.client(t)
			namespace := tt.namespace
			if namespace == "" {
				namespace = "example-system"
			}
			to := fluxTarget(t, client, tt.bundled, namespace)
			if tt.edit {
				copies, _ := filepath.Glob(filepath.Join(to, "*example-crds", "templates", crdsOnlyManifest))
				if len(copies) != 1 {
					t.Fatalf("setup: bundled copies of %s = %v, want one", crdsOnlyManifest, copies)
				}
				if err := os.WriteFile(copies[0], tt.file, 0o600); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			if tt.remove || tt.chart != nil {
				charts, _ := filepath.Glob(filepath.Join(to, "*example-crds", "Chart.yaml"))
				if len(charts) != 1 {
					t.Fatalf("setup: Chart.yaml of the example-crds release = %v, want one", charts)
				}
				var err error
				if tt.remove {
					err = os.Remove(charts[0])
				} else {
					err = os.WriteFile(charts[0], tt.chart, 0o600)
				}
				if err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			report, err := client.UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "flux"})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if tt.gaps == 0 {
				if report.CRDOwners.Checked || len(f.crdOpts) != 0 ||
					!strings.Contains(report.CRDOwners.Reason, tt.wantReason) {

					t.Errorf("CRDOwners = %+v after %d reads, want not checked naming %q and no read",
						report.CRDOwners, len(f.crdOpts), tt.wantReason)
				}
				return
			}
			gaps := report.CRDOwners.Unchecked
			// The -pre release still renders, unless neither has a namespace.
			wantReads := 2 - tt.gaps
			if report.CRDOwners.Checked || report.CRDOwners.Reason != upgrade.CRDOwnersPartial ||
				len(gaps) != tt.gaps || !strings.Contains(gaps[len(gaps)-1].Reason, tt.wantReason) ||
				errorCode.MatchString(gaps[len(gaps)-1].Reason) ||
				len(f.crdOpts) != wantReads {

				t.Errorf("CRDOwners = %+v after %d reads, want %d releases unchecked naming %q and %d reads",
					report.CRDOwners, len(f.crdOpts), tt.gaps, tt.wantReason, wantReads)
			}
		})
	}
}

// Every embedded overlay's manifest files render as a Flux bundle would have
// helm-controller render them, which TestEveryLeafManifestCRDsRender in
// pkg/recipe does not cover: it renders each file on its own, as the other
// deployers do. Intermediate overlays are kept, as that test keeps them,
// because a query can resolve to one.
func TestEveryLeafManifestCRDsRenderUnderFlux(t *testing.T) {
	t.Parallel()

	leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{
		Version:       "v1.0.0",
		RetainNonLeaf: func(recipe.CatalogEntry) bool { return true },
	})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	if len(leaves) == 0 {
		t.Fatal("no leaves resolved")
	}
	render := fluxManifestRender("v1.0.0")
	for _, leaf := range leaves {
		if leaf.Err != nil {
			t.Errorf("leaf %s failed to resolve: %v", leaf.Entry.Name, leaf.Err)
			continue
		}
		comps, err := leaf.Result.ManifestCRDs(t.Context(), render)
		if err != nil {
			t.Errorf("ManifestCRDs(%s) under Flux: %v", leaf.Entry.Name, err)
			continue
		}
		for _, c := range comps {
			if c.PreUnknown != "" || c.PostUnknown != "" {
				t.Errorf("ManifestCRDs(%s) under Flux, %s: %q %q",
					leaf.Entry.Name, c.Component, c.PreUnknown, c.PostUnknown)
			}
		}
	}
}

// A recipe's manifest files render as helm-controller renders them, with
// Helm's missing-key rule: a field read through a key the values do not set
// fails the render, as it fails the release, instead of dropping the block it
// guards.
func TestFluxManifestRenderReadsMissingKeyAsHelm(t *testing.T) {
	t.Parallel()

	ref := &recipe.ComponentRef{Name: "example", Namespace: "example-system"}
	files := map[string][]byte{
		"crds.yaml": []byte("{{ if .Values.example.crds.enabled }}kind: CustomResourceDefinition{{ end }}\n"),
	}
	tests := []struct {
		name    string
		values  map[string]any
		wantErr bool
	}{
		{name: "key set", values: map[string]any{"crds": map[string]any{"enabled": true}}},
		{name: "parent key unset", values: map[string]any{}, wantErr: true},
		{name: "no values", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := fluxManifestRender("v1.0.0")(ref, false, tt.values, files)
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "do not render as Flux renders release")
				return
			}
			if err != nil {
				t.Fatalf("render: %v", err)
			}
		})
	}
}

// writeRecipe writes a recipe with componentRefs, as YAML list entries.
func writeRecipe(t *testing.T, componentRefs string) string {
	t.Helper()
	to := filepath.Join(t.TempDir(), "to.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" + componentRefs
	if err := os.WriteFile(to, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", to, err)
	}

	return to
}

// Two components that install one CRD from different releases are reported
// as a conflict, and no handover row is made for it: no owner on the cluster
// could satisfy both releases. The section is not checked, so a consumer that
// reads checked with no findings as clean does not. With nothing else to
// compare no cluster is read.
func TestUpgradeCheckCRDOwnersReportsConflictingReleases(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
		gatewayManifest:  crdManifest("widgets.example.io"),
	})}
	absent := filepath.Join(t.TempDir(), "absent")
	f.crdRead = func(ctx context.Context, opts inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error) {
		opts.Kubeconfig = absent
		return inventory.ScanCRDOwners(ctx, opts)
	}
	to := writeRecipe(t,
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
			"    manifestFiles:\n      - "+crdsOnlyManifest+"\n"+
			"  - name: example-gateway\n    type: Helm\n    namespace: gateway-system\n"+
			"    manifestFiles:\n      - "+gatewayManifest+"\n")

	report, err := f.client(t).UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	want := upgrade.CRDOwnersReport{Reason: upgrade.CRDOwnersConflicting, Conflicts: []upgrade.CRDOwnerConflict{{
		Name: "widgets.example.io", InstalledFrom: []upgrade.CRDOwnerRelease{
			{Component: "example-crds", Release: "example-crds", Namespace: "example-system"},
			{Component: "example-gateway", Release: "example-gateway", Namespace: "gateway-system"},
		},
	}}}
	if !reflect.DeepEqual(report.CRDOwners, want) {
		t.Errorf("CRDOwners = %+v, want %+v", report.CRDOwners, want)
	}
}

// A release whose CRDs cannot all be known leaves the section unchecked, and the
// mismatch found among the others is still reported.
func TestUpgradeCheckCRDOwnersReportsFindingsBesideAnUncheckedRelease(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{source: manifestSource(t, map[string][]byte{gatewayManifest: crdManifest("routes.example.io")})}
	routes := inventory.CRDOwner{Name: "routes.example.io", Component: "example-gateway",
		Release: "example-gateway", Namespace: "gateway-system"}
	f.crdResult = inventory.CRDOwnersResult{Compared: 1, Installed: 1,
		Findings: []inventory.CRDOwnerMismatch{{CRDOwner: routes, LiveRelease: "old", LiveNamespace: "old-system"}}}
	to := writeRecipe(t,
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
			"    manifestFiles:\n      - "+crdsOnlyManifest+"\n"+
			"  - name: example-gateway\n    type: Helm\n    namespace: gateway-system\n"+
			"    manifestFiles:\n      - "+gatewayManifest+"\n")

	report, err := f.client(t).UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	got := report.CRDOwners
	if len(got.Unchecked) != 1 || !strings.Contains(got.Unchecked[0].Reason, crdsOnlyManifest) {
		t.Fatalf("Unchecked = %+v, want example-crds listed with its missing file", got.Unchecked)
	}
	got.Unchecked = nil
	want := upgrade.CRDOwnersReport{Reason: upgrade.CRDOwnersPartial, Expected: 1, Installed: 1,
		Findings: []upgrade.CRDOwnerFinding{{Name: routes.Name, Component: routes.Component, Release: routes.Release,
			Namespace: routes.Namespace, LiveRelease: "old", LiveNamespace: "old-system"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CRDOwners = %+v, want %+v", got, want)
	}
	if !reflect.DeepEqual(f.crdOpts[0].Owners, []inventory.CRDOwner{routes}) {
		t.Errorf("read Owners = %+v, want only %+v", f.crdOpts[0].Owners, routes)
	}
}

// A Flux release whose files do not all render, here a template calling
// Helm's required, which the check's renderer does not provide, still has its
// plain CRD compared: a file with no template action installs the same CRD
// whatever the values. The release is listed unchecked, and the plain CRD's
// mismatch is reported.
func TestUpgradeCheckCRDOwnersComparesAPlainCRDBesideAnUnrenderedTemplate(t *testing.T) {
	t.Parallel()

	const requiredManifest = "components/example-crds/manifests/required.yaml"
	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
		requiredManifest: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ required \"name\" .Values.name }}\n"),
	})}
	client := f.client(t)
	// The Flux bundler logs a template it cannot render and ships it.
	bundle := makeBundle(t, client, writeRecipe(t,
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
			"    manifestFiles:\n      - "+crdsOnlyManifest+"\n      - "+requiredManifest+"\n"),
		bundleconfig.WithDeployer(bundleconfig.DeployerFlux))
	widgets := inventory.CRDOwner{Name: "widgets.example.io", Component: "example-crds",
		Release: "example-system-example-crds", Namespace: "example-system"}
	f.crdResult = inventory.CRDOwnersResult{Compared: 1, Installed: 1,
		Findings: []inventory.CRDOwnerMismatch{{CRDOwner: widgets, LiveRelease: "old", LiveNamespace: "old-system"}}}

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: "flux"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	got := report.CRDOwners
	if len(got.Unchecked) != 1 || got.Unchecked[0].Release != widgets.Release ||
		!strings.Contains(got.Unchecked[0].Reason, "do not render with release") {

		t.Fatalf("Unchecked = %+v, want release %s listed as not rendering", got.Unchecked, widgets.Release)
	}
	got.Unchecked = nil
	want := upgrade.CRDOwnersReport{Reason: upgrade.CRDOwnersPartial, Expected: 1, Installed: 1,
		Findings: []upgrade.CRDOwnerFinding{{Name: widgets.Name, Component: widgets.Component,
			Release: widgets.Release, Namespace: widgets.Namespace, LiveRelease: "old", LiveNamespace: "old-system"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("CRDOwners = %+v, want %+v", got, want)
	}
	if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, []inventory.CRDOwner{widgets}) {
		t.Errorf("reads = %+v, want one reading %+v", f.crdOpts, widgets)
	}
}

// A file whose CRDs cannot be read does not hide those of the files beside it
// in the same release: each helper returns them with the reason.
func TestBundleCRDNamesKeepTheOtherFiles(t *testing.T) {
	t.Parallel()

	nameless := []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  labels: {}\n")
	files := []string{"components/example-crds/manifests/nameless.yaml", crdsOnlyManifest}
	write := func(t *testing.T, dir, name string, data []byte) {
		t.Helper()
		path := filepath.Join(dir, "001-example-crds", "templates", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("setup: %v", err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}
	release := &bundleinfo.Release{Name: "example-crds", Namespace: "example-system", Path: "001-example-crds",
		Manifest: "001-example-crds/helmrelease.yaml"}
	want := []string{"widgets.example.io"}

	t.Run("rendered bundle", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write(t, dir, path.Base(files[0]), nameless)
		write(t, dir, path.Base(files[1]), crdManifest("widgets.example.io"))
		got, unread, err := bundledCRDNames(t.Context(), dir, inventory.DeployerHelm, release, "example-crds", files)
		if err != nil || !strings.Contains(unread, files[0]) || errorCode.MatchString(unread) ||
			!reflect.DeepEqual(got, want) {

			t.Errorf("bundledCRDNames = %v, %q, %v; want %v with a reason naming %s", got, unread, err, want, files[0])
		}
	})
	t.Run("flux bundle", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		write(t, dir, files[0], nameless)
		write(t, dir, files[1], crdManifest("widgets.example.io"))
		writeFluxRelease(t, dir, *release, true)
		got, unread, err := fluxCRDNames(t.Context(), dir, release, "example-crds", files)
		if err != nil || !strings.Contains(unread, files[0]) || errorCode.MatchString(unread) ||
			!reflect.DeepEqual(got, want) {

			t.Errorf("fluxCRDNames = %v, %q, %v; want %v with a reason naming %s",
				got, unread, err, want, files[0])
		}
	})
}

// A release with no namespace has nowhere to compare a CRD in, so when it is
// also listed unchecked it adds none of its known CRDs: the section stays
// partly checked, and another release's finding is kept, rather than the
// whole scan refusing an owner without a namespace. Under flux the gap names
// no release either: helm-controller names it from the bundle's Flux
// namespace. A bundled release with no namespace is listed even when every
// CRD it installs was read.
func TestUpgradeCheckCRDOwnersKeepsFindingsBesideAnUncheckedReleaseWithoutNamespace(t *testing.T) {
	t.Parallel()

	const brokenManifest = "components/example-crds/manifests/broken.yaml"
	nameless := []byte("apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  labels: {}\n")
	recipeDoc := "  - name: example-crds\n    type: Helm\n" +
		"    manifestFiles:\n      - " + crdsOnlyManifest + "\n      - " + brokenManifest + "\n" +
		"  - name: example-gateway\n    type: Helm\n    namespace: gateway-system\n" +
		"    manifestFiles:\n      - " + gatewayManifest + "\n"
	tests := []struct {
		name     string
		deployer bundleconfig.DeployerType
		bundled  bool
		// allRead gives the broken file's CRD a name.
		allRead bool
		// release is the one the gap names, and reason part of its reason.
		release string
		reason  string
	}{
		{name: "recipe", deployer: bundleconfig.DeployerHelm, release: "example-crds", reason: "no metadata.name"},
		{name: "helm bundle", deployer: bundleconfig.DeployerHelm, bundled: true, release: "example-crds",
			reason: "no metadata.name"},
		{name: "flux bundle", deployer: bundleconfig.DeployerFlux, bundled: true, reason: "no metadata.name"},
		{name: "helm bundle with every CRD read", deployer: bundleconfig.DeployerHelm, bundled: true,
			allRead: true, release: "example-crds", reason: "records no namespace for release example-crds"},
		{name: "flux bundle with every CRD read", deployer: bundleconfig.DeployerFlux, bundled: true,
			allRead: true, reason: "records no namespace for release example-crds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			broken := nameless
			if tt.allRead {
				broken = crdManifest("other.example.io")
			}
			f := &fakeCluster{source: manifestSource(t, map[string][]byte{
				crdsOnlyManifest: crdManifest("widgets.example.io"),
				brokenManifest:   broken,
				gatewayManifest:  crdManifest("routes.example.io"),
			})}
			client := f.client(t)
			to := writeRecipe(t, recipeDoc)
			if tt.bundled {
				to = makeBundle(t, client, to, bundleconfig.WithDeployer(tt.deployer))
			}
			release, _ := inventory.HelmReleaseName(inventory.Deployer(tt.deployer), "example-gateway", "gateway-system")
			routes := inventory.CRDOwner{Name: "routes.example.io", Component: "example-gateway",
				Release: release, Namespace: "gateway-system"}
			f.crdRead = func(ctx context.Context, opts inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error) {
				// None of example-crds' CRDs: it has no namespace to compare them in.
				if want := []inventory.CRDOwner{routes}; !reflect.DeepEqual(opts.Owners, want) {
					return inventory.CRDOwnersResult{}, errors.New(errors.ErrCodeInvalidRequest,
						fmt.Sprintf("owners %+v, want %+v", opts.Owners, want))
				}
				return inventory.CRDOwnersResult{Compared: 1, Installed: 1, Findings: []inventory.CRDOwnerMismatch{
					{CRDOwner: routes, LiveRelease: "old", LiveNamespace: "old-system"}}}, nil
			}

			report, err := client.UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: to, Deployer: string(tt.deployer)})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			got := report.CRDOwners
			if got.Reason != upgrade.CRDOwnersPartial || len(got.Unchecked) != 1 ||
				got.Unchecked[0].Component != "example-crds" || got.Unchecked[0].Release != tt.release ||
				!strings.Contains(got.Unchecked[0].Reason, tt.reason) ||
				len(got.Findings) != 1 || got.Findings[0].Name != routes.Name {

				t.Errorf("CRDOwners = %+v, want partly checked listing example-crds as release %q for %q with "+
					"the routes finding", got, tt.release, tt.reason)
			}
		})
	}
}

// A bundled release with no namespace that installs no CRD has nothing to
// compare, so it is not listed unchecked and leaves the section checked.
func TestUpgradeCheckCRDOwnersChecksBesideAReleaseWithoutNamespaceOrCRDs(t *testing.T) {
	t.Parallel()

	const configMapManifest = "components/example-crds/manifests/config.yaml"
	recipeDoc := "  - name: example-crds\n    type: Helm\n" +
		"    manifestFiles:\n      - " + configMapManifest + "\n" +
		"  - name: example-gateway\n    type: Helm\n    namespace: gateway-system\n" +
		"    manifestFiles:\n      - " + gatewayManifest + "\n"
	for _, deployer := range []bundleconfig.DeployerType{bundleconfig.DeployerHelm, bundleconfig.DeployerFlux} {
		t.Run(string(deployer), func(t *testing.T) {
			t.Parallel()

			f := &fakeCluster{source: manifestSource(t, map[string][]byte{
				configMapManifest: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n"),
				gatewayManifest:   crdManifest("routes.example.io"),
			})}
			client := f.client(t)
			loaded, err := client.LoadRecipe(t.Context(), writeRecipe(t, recipeDoc), "")
			if err != nil {
				t.Fatalf("setup: LoadRecipe: %v", err)
			}
			bundle := t.TempDir()
			artifact, err := client.MakeBundle(t.Context(), loaded, BundleOptions{
				Config: bundleconfig.NewConfig(bundleconfig.WithDeployer(deployer)), OutputDir: bundle,
			})
			if err != nil || artifact.HasErrors() {
				t.Fatalf("setup: MakeBundle() = %+v, %v", artifact, err)
			}

			report, err := client.UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: string(deployer)})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if !report.CRDOwners.Checked || len(report.CRDOwners.Unchecked) != 0 {
				t.Fatalf("CRDOwners = %+v, want checked with nothing unchecked", report.CRDOwners)
			}
			release, _ := inventory.HelmReleaseName(inventory.Deployer(deployer), "example-gateway", "gateway-system")
			want := []inventory.CRDOwner{{Name: "routes.example.io", Component: "example-gateway",
				Release: release, Namespace: "gateway-system"}}
			if len(f.crdOpts) != 1 || !reflect.DeepEqual(f.crdOpts[0].Owners, want) {
				t.Errorf("CRD owner reads = %+v, want one for %+v", f.crdOpts, want)
			}
		})
	}
}

// errorCode matches the "[CODE]" a structured error's text carries, which a
// reason a person reads leaves out.
var errorCode = regexp.MustCompile(`\[[A-Z_]+\]`)

// A target with both an unchecked release and a conflict reads partly
// checked, the reason that says the most is missing, and lists both.
func TestUpgradeCheckCRDOwnersPartialOutranksConflicting(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: crdManifest("widgets.example.io"),
		gatewayManifest:  crdManifest("widgets.example.io"),
	})}
	// The real scan sets the conflict aside, and with nothing else to compare
	// reads no cluster.
	absent := filepath.Join(t.TempDir(), "absent")
	f.crdRead = func(ctx context.Context, opts inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error) {
		opts.Kubeconfig = absent
		return inventory.ScanCRDOwners(ctx, opts)
	}
	to := writeRecipe(t,
		"  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
			"    manifestFiles:\n      - "+crdsOnlyManifest+"\n"+
			"  - name: example-gateway\n    type: Helm\n    namespace: gateway-system\n"+
			"    manifestFiles:\n      - "+gatewayManifest+"\n"+
			"  - name: example-missing\n    type: Helm\n    namespace: missing-system\n"+
			"    manifestFiles:\n      - components/example-missing/manifests/absent.yaml\n")

	report, err := f.client(t).UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	got := report.CRDOwners
	if got.Checked || got.Reason != upgrade.CRDOwnersPartial || len(got.Unchecked) != 1 ||
		got.Unchecked[0].Component != "example-missing" || len(got.Conflicts) != 1 ||
		got.Conflicts[0].Name != "widgets.example.io" {

		t.Errorf("CRDOwners = %+v, want partly checked with example-missing unchecked and one conflict", got)
	}
}

// A Flux release that takes values through valuesFrom leaves only its
// templated files unknown: one whose files are all static installs the same
// objects whatever the values, so it is compared like any other.
func TestUpgradeCheckCRDOwnersFluxDynamicValues(t *testing.T) {
	t.Parallel()

	const extraManifest = "components/example-crds/manifests/extra.yaml"
	static := "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n"
	tests := []struct {
		name  string
		extra string
		gaps  int
	}{
		{name: "static files", extra: static},
		{name: "templated file", extra: static + "data:\n  v: \"{{ .Values.example }}\"\n", gaps: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := &fakeCluster{source: manifestSource(t, map[string][]byte{
				crdsOnlyManifest: crdManifest("widgets.example.io"), extraManifest: []byte(tt.extra),
				recipe.RegistryFileName: []byte("  - name: example-crds\n    displayName: example-crds\n" +
					"    valueOverrideKeys: [examplecrds]\n    helm:\n      defaultNamespace: example-system\n")})}
			client := f.client(t)
			bundle := makeBundle(t, client, writeRecipe(t,
				"  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
					"    overrides:\n      replicas: 1\n"+
					"    manifestFiles:\n      - "+crdsOnlyManifest+"\n      - "+extraManifest+"\n"),
				bundleconfig.WithDeployer(bundleconfig.DeployerFlux),
				bundleconfig.WithDynamicValues(map[string][]string{"example-crds": {"replicas"}}))

			report, err := client.UpgradeCheck(t.Context(),
				UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: "flux"})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if got := report.CRDOwners; got.Checked != (tt.gaps == 0) || len(got.Unchecked) != tt.gaps {
				t.Errorf("CRDOwners = %+v, want %d releases unchecked", got, tt.gaps)
			}
			for _, gap := range report.CRDOwners.Unchecked {
				if !strings.Contains(gap.Reason, "spec.valuesFrom") {
					t.Errorf("reason = %q, want it to name spec.valuesFrom", gap.Reason)
				}
			}
			if len(f.crdOpts) != 1 || len(f.crdOpts[0].Owners) != 1 || f.crdOpts[0].Owners[0].Name != "widgets.example.io" {
				t.Errorf("CRD owner reads = %+v, want one for widgets.example.io", f.crdOpts)
			}
		})
	}
}

// helm-controller renders a release with no target namespace in its
// HelmRelease's own, so a CRD gated on the namespace is installed, and the
// release is listed for having no namespace to compare it in.
func TestUpgradeCheckCRDOwnersFluxBundleFallsBackToTheHelmReleaseNamespace(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: []byte("{{- if eq .Release.Namespace \"flux-system\" }}\n" +
			string(crdManifest("gated.example.io")) + "{{- end }}\n")})}
	client := f.client(t)
	bundle := makeBundle(t, client, writeRecipe(t,
		"  - name: example-crds\n    type: Helm\n    manifestFiles:\n      - "+crdsOnlyManifest+"\n"),
		bundleconfig.WithDeployer(bundleconfig.DeployerFlux))

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: bundle, Deployer: "flux"})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if got := report.CRDOwners; got.Checked || len(got.Unchecked) != 1 ||
		!strings.Contains(got.Unchecked[0].Reason, "records no namespace") {

		t.Errorf("CRDOwners = %+v, want example-crds unchecked for having no namespace", got)
	}
}

// A component with no namespace whose static files install no CRD leaves a
// Flux recipe target checked.
func TestUpgradeCheckCRDOwnersFluxRecipeWithoutNamespaceOrCRDs(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{source: manifestSource(t, map[string][]byte{
		crdsOnlyManifest: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n")})}
	report, err := f.client(t).UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, Deployer: "flux",
		To: writeRecipe(t, "  - name: example-crds\n    type: Helm\n    manifestFiles:\n      - "+crdsOnlyManifest+"\n")})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if got := report.CRDOwners; !got.Checked || len(got.Unchecked) != 0 {
		t.Errorf("CRDOwners = %+v, want checked", got)
	}
}

// helm-controller adds an artifact digest to the version of a chart it pulls
// from an OCI registry. A CRD that depends on it is not known from a bundle
// for a registry, nor from a recipe, which does not say where its bundle will
// be pulled from; a bundle for Git has no digest. One that only prints the
// version in a label is known from all three.
func TestUpgradeCheckCRDOwnersFluxChartDigest(t *testing.T) {
	t.Parallel()

	named := "apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n"
	onDigest := named + "  name: widgets{{ .Chart.Version | replace \"+\" \"-\" }}.example.io\n"
	nameless := named + "  labels: {}\n"
	onLabel := named + "  name: widgets.example.io\n  labels:\n    chart: \"{{ .Chart.Version }}\"\n"
	onOrder := "{{- if eq .Chart.Version (trunc 5 .Chart.Version) }}\n" + string(crdManifest("a.example.io")) + "---\n" +
		string(crdManifest("b.example.io")) + "{{- else }}\n" + string(crdManifest("b.example.io")) + "---\n" +
		string(crdManifest("a.example.io")) + "{{- end }}\n"
	git := []bundleconfig.Option{bundleconfig.WithDeployer(bundleconfig.DeployerFlux), bundleconfig.WithVersion("v1.2.3")}
	oci := append(slices.Clone(git), bundleconfig.WithOCISourceName("aicr-bundle"),
		bundleconfig.WithRepoURL("oci://registry.example.com/bundles"))
	tests := []struct {
		name    string
		file    string
		extra   string
		bundle  []bundleconfig.Option
		checked bool
	}{
		{name: "git bundle", file: onDigest, bundle: git, checked: true},
		{name: "oci bundle", file: onDigest, bundle: oci},
		{name: "recipe", file: onDigest},
		{name: "oci bundle with the version in a label", file: onLabel, bundle: oci, checked: true},
		{name: "recipe with the version in a label", file: onLabel, checked: true},
		{name: "oci bundle with the order changing", file: onOrder, bundle: oci, checked: true},
		{name: "recipe with the order changing", file: onOrder, checked: true},
		{name: "oci bundle beside a nameless CRD", file: onDigest, extra: nameless, bundle: oci},
		{name: "recipe beside a nameless CRD", file: onDigest, extra: nameless},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := &fakeCluster{version: "v1.2.3", source: manifestSource(t, map[string][]byte{
				crdsOnlyManifest: []byte(tt.file), fluxPreManifest: []byte(tt.extra)})}
			client := f.client(t)
			to := writeRecipe(t, "  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
				"    manifestFiles:\n      - "+fluxPreManifest+"\n      - "+crdsOnlyManifest+"\n")
			if tt.bundle != nil {
				to = makeBundle(t, client, to, tt.bundle...)
			}
			report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "flux"})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			got := report.CRDOwners
			if got.Checked != tt.checked {
				t.Errorf("CRDOwners = %+v, want checked %t", got, tt.checked)
			}
			if !tt.checked && (len(got.Unchecked) != 1 || !strings.Contains(got.Unchecked[0].Reason, "artifact digest")) {
				t.Errorf("Unchecked = %+v, want example-crds listed for the artifact digest", got.Unchecked)
			}
			if !tt.checked && len(f.crdOpts) != 0 {
				t.Errorf("CRD owner reads = %+v, want none for CRDs that depend on the digest", f.crdOpts)
			}
		})
	}
}

// Helm deploys no partial or notes, so neither a CRD in one nor text that is
// not YAML counts, whichever deployer installs the component.
func TestUpgradeCheckCRDOwnersPassesOverPartialsAndNotes(t *testing.T) {
	t.Parallel()

	const (
		partial = "components/example-crds/manifests/_crds.yaml"
		helpers = "components/example-crds/manifests/_helpers.tpl"
		notes   = "components/example-crds/manifests/NOTES.txt"
	)
	for _, deployer := range []bundleconfig.DeployerType{bundleconfig.DeployerHelm, bundleconfig.DeployerFlux} {
		for _, bundled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s bundled=%t", deployer, bundled), func(t *testing.T) {
				t.Parallel()

				f := &fakeCluster{source: manifestSource(t, map[string][]byte{
					crdsOnlyManifest: crdManifest("widgets.example.io"),
					partial:          crdManifest("partial.example.io"),
					// Helm has tpl and upper, and pkg/manifest does not.
					helpers: []byte("{{ define \"example\" }}{{ tpl \"a\" . }}{{ end }}"),
					notes:   []byte("Installed: see the {{ \"docs\" | upper }}.\n"),
				})}
				client := f.client(t)
				to := writeRecipe(t, "  - name: example-crds\n    type: Helm\n    namespace: example-system\n"+
					"    manifestFiles:\n      - "+partial+"\n      - "+crdsOnlyManifest+"\n")
				if deployer == bundleconfig.DeployerFlux {
					// The helm bundler renders every file, and refuses these.
					appendFile(t, to, "      - "+helpers+"\n      - "+notes+"\n")
				}
				if bundled {
					to = makeBundle(t, client, to, bundleconfig.WithDeployer(deployer))
				}
				report, err := client.UpgradeCheck(t.Context(),
					UpgradeCheckRequest{From: FromCluster, To: to, Deployer: string(deployer)})
				if err != nil {
					t.Fatalf("UpgradeCheck: %v", err)
				}
				if !report.CRDOwners.Checked || len(f.crdOpts) != 1 || len(f.crdOpts[0].Owners) != 1 ||
					f.crdOpts[0].Owners[0].Name != "widgets.example.io" {

					t.Errorf("CRDOwners = %+v after reads %+v, want checked for widgets.example.io only",
						report.CRDOwners, f.crdOpts)
				}
			})
		}
	}
}
