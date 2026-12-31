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
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/catalog"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

const (
	installerComponent = "gcp-driver-installer"
	installerManifest  = "components/gcp-driver-installer/manifests/nvidia-driver-installer.yaml"
	// otherCatalogTrainerPin is a kubeflow-trainer pin the embedded registry
	// does not carry.
	otherCatalogTrainerPin = "9.8.7"
)

// overlayProvider serves files in place of the wrapped provider's, as a
// --data directory does over the embedded catalog.
type overlayProvider struct {
	recipe.DataProvider
	files map[string][]byte
}

func (p *overlayProvider) ReadFile(ctx context.Context, path string) ([]byte, error) {
	if data, ok := p.files[path]; ok {
		return data, nil
	}
	return p.DataProvider.ReadFile(ctx, path)
}

// otherCatalog returns a catalog that differs from the embedded one in the
// kubeflow-trainer pin and in the installer manifest, which here renders an
// object whatever the values say.
func otherCatalog(t *testing.T) recipe.DataProvider {
	t.Helper()
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	registry, err := embedded.ReadFile(t.Context(), "registry.yaml")
	if err != nil {
		t.Fatal(err)
	}
	pin := regexp.MustCompile(`(?s)(- name: kubeflow-trainer\n.*?defaultVersion: )\S+`)
	edited := pin.ReplaceAll(registry, []byte("${1}"+otherCatalogTrainerPin))
	if string(edited) == string(registry) {
		t.Fatal("the embedded registry's kubeflow-trainer pin was not found")
	}
	return &overlayProvider{DataProvider: embedded, files: map[string][]byte{
		"registry.yaml":   edited,
		installerManifest: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: always-rendered\n"),
	}}
}

// deploymentCatalog is a validator catalog with expected-resources, entries
// that run it under another name in the deployment and conformance phases,
// and another deployment check.
func deploymentCatalog() *catalog.ValidatorCatalog {
	return &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: v1.ExpectedResourcesCheckName, Phase: "deployment", Args: []string{v1.ExpectedResourcesCheckName}},
		{Name: "site-resources", Phase: "deployment", Args: []string{v1.ExpectedResourcesCheckName}},
		{Name: "operator-health", Phase: "deployment", Args: []string{"operator-health"}},
		{Name: "site-conformance-resources", Phase: "conformance", Args: []string{v1.ExpectedResourcesCheckName}},
	}}
}

func installerInput() *v1.ValidationInput {
	vi := validationWithChecks(map[Phase][]string{PhaseDeployment: {v1.ExpectedResourcesCheckName}})
	vi.ComponentRefs = []recipe.ComponentRef{{
		Name: installerComponent, Type: recipe.ComponentTypeHelm, ManifestFiles: []string{installerManifest},
	}}
	return vi
}

// The checks' expectations come from the catalog the Validator was given,
// not from the embedded one: the same recipe derives different inputs.
func TestDeriveCatalogInputsReadsTheSelectedCatalog(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	registry, err := recipe.GetComponentRegistryFor(embedded)
	if err != nil {
		t.Fatal(err)
	}
	embeddedPin := registry.Get(kubeflowTrainerComponent).Helm.DefaultVersion
	if embeddedPin == "" || embeddedPin == otherCatalogTrainerPin {
		t.Fatalf("embedded kubeflow-trainer pin = %q, want a pin other than %s", embeddedPin, otherCatalogTrainerPin)
	}

	tests := []struct {
		name          string
		provider      recipe.DataProvider
		wantPin       string
		wantNoObjects bool
	}{
		{"no provider reads the embedded catalog", nil, embeddedPin, true},
		{"embedded catalog", embedded, embeddedPin, true},
		{"another catalog", otherCatalog(t), otherCatalogTrainerPin, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vi := installerInput()
			// A value the recipe or a hand-written input carried is replaced.
			vi.Catalog = &v1.CatalogInputs{KubeflowTrainerVersion: "0.0.1"}

			if err := New(WithDataProvider(tt.provider)).deriveCatalogInputs(t.Context(), deploymentCatalog(), []Phase{PhaseDeployment}, vi); err != nil {
				t.Fatalf("deriveCatalogInputs() error = %v", err)
			}
			if got := vi.Catalog.KubeflowTrainerVersion; got != tt.wantPin {
				t.Errorf("kubeflowTrainerVersion = %q, want %q", got, tt.wantPin)
			}
			derived, ok := vi.Catalog.Components[installerComponent]
			if !ok || derived.RendersNoObjects != tt.wantNoObjects {
				t.Errorf("components[%s] = %+v, present %v; want rendersNoObjects %v", installerComponent, derived, ok, tt.wantNoObjects)
			}
		})
	}
}

// What only expected-resources reads is derived only when that check will
// run, so its manifests cannot fail a run that leaves it out.
func TestDeriveCatalogInputsOnlyForChecksThatRun(t *testing.T) {
	unreadable := func() *v1.ValidationInput {
		vi := installerInput()
		vi.ComponentRefs[0].ManifestFiles = []string{"components/gcp-driver-installer/manifests/no-such-file.yaml"}
		return vi
	}
	notDeclared := unreadable()
	notDeclared.Config.Deployment.Checks = []string{"operator-health"}
	aliased := func() *v1.ValidationInput {
		vi := unreadable()
		vi.Config.Deployment.Checks = []string{"site-resources"}
		return vi
	}
	inConformance := func() *v1.ValidationInput {
		vi := unreadable()
		vi.Config.Deployment.Checks = []string{"operator-health"}
		vi.Config.Conformance = &v1.ValidationPhase{Checks: []string{"site-conformance-resources"}}
		return vi
	}

	tests := []struct {
		name    string
		input   *v1.ValidationInput
		phases  []Phase
		skip    []string
		derives bool
	}{
		{name: "deployment phase with the check declared", input: unreadable(), phases: []Phase{PhaseDeployment}, derives: true},
		{name: "every phase", input: unreadable(), phases: PhaseOrder, derives: true},
		{name: "phase that does not run the check", input: unreadable(), phases: []Phase{PhasePerformance}},
		{name: "check not declared", input: notDeclared, phases: []Phase{PhaseDeployment}},
		{name: "check skipped by the caller", input: unreadable(), phases: []Phase{PhaseDeployment},
			skip: []string{v1.ExpectedResourcesCheckName}},
		{name: "entry that runs the check under another name", input: aliased(), phases: []Phase{PhaseDeployment}, derives: true},
		{name: "that entry skipped by the caller", input: aliased(), phases: []Phase{PhaseDeployment}, skip: []string{"site-resources"}},
		{name: "entry that runs the check in another phase", input: inConformance(), phases: []Phase{PhaseConformance}, derives: true},
		{name: "that entry outside the phases run", input: inConformance(), phases: []Phase{PhaseDeployment}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := New(WithSkipChecks(tt.skip...)).deriveCatalogInputs(t.Context(), deploymentCatalog(), tt.phases, tt.input)
			if tt.derives {
				// The unreadable manifest is how the test sees the derivation ran.
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
				if err == nil || !strings.Contains(err.Error(), "no-such-file.yaml") {
					t.Errorf("error = %v, want it to name the missing manifest", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("deriveCatalogInputs() error = %v, want the check's manifests left unread", err)
			}
			if tt.input.Catalog == nil || tt.input.Catalog.Components != nil {
				t.Errorf("catalog inputs = %+v, want the registry pin and no component inputs", tt.input.Catalog)
			}
			if tt.input.Catalog != nil && tt.input.Catalog.KubeflowTrainerVersion == "" {
				t.Error("kubeflowTrainerVersion is empty, want the registry pin whichever checks run")
			}
		})
	}
}

func TestDeriveCatalogInputsHonorsContext(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err := New().deriveCatalogInputs(canceled, deploymentCatalog(), []Phase{PhaseDeployment}, installerInput())
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)

	// An input whose checks read no component reaches only the entry guard.
	noComponents := installerInput()
	noComponents.Config.Deployment.Checks = []string{"operator-health"}
	err = New().deriveCatalogInputs(canceled, deploymentCatalog(), []Phase{PhaseDeployment}, noComponents)
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)

	if err = New().deriveCatalogInputs(t.Context(), deploymentCatalog(), []Phase{PhaseDeployment}, nil); err != nil {
		t.Errorf("deriveCatalogInputs(nil input) error = %v, want nil", err)
	}
}

// An input the caller cannot derive stops the run before it touches the
// cluster, through both entry points.
func TestValidateFailsBeforeClusterWorkWhenInputsCannotBeDerived(t *testing.T) {
	input := installerInput()
	input.ComponentRefs[0].ManifestFiles = []string{"components/gcp-driver-installer/manifests/no-such-file.yaml"}

	entryPoints := map[string]func(*Validator) error{
		"ValidatePhases": func(v *Validator) error {
			_, err := v.ValidatePhases(t.Context(), []Phase{PhaseDeployment}, input, nil)
			return err
		},
		"ValidatePhase": func(v *Validator) error {
			_, err := v.ValidatePhase(t.Context(), PhaseDeployment, input, nil)
			return err
		},
	}
	for name, run := range entryPoints {
		t.Run(name, func(t *testing.T) {
			v := New(WithRunID(testRunID), WithKubeconfig("in-memory"))
			clientBuilt := false
			v.kubeClientFactory = func(string) (kubernetes.Interface, error) {
				clientBuilt = true
				return newFakeClusterClient(), nil
			}
			err := run(v)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
			if err == nil || !strings.Contains(err.Error(), "no-such-file.yaml") {
				t.Errorf("error = %v, want it to name the missing manifest", err)
			}
			if clientBuilt {
				t.Error("a cluster client was built before the inputs were derived")
			}
		})
	}
}

// composeInventory composes, over the embedded catalog, an inventory that
// binds cert-manager's chart at version.
func composeInventory(t *testing.T, version string) *recipe.ArtifactProvider {
	t.Helper()
	return composeInventoryOver(t, recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""), version)
}

// composeInventoryOver is composeInventory over base.
func composeInventoryOver(t *testing.T, base recipe.DataProvider, version string) *recipe.ArtifactProvider {
	t.Helper()
	inventory := "apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\nartifacts:\n" +
		"- name: cert-manager-chart\n  type: chart\n  reference: oci://mirror.test/charts/cert-manager\n  version: " + version + "\n" +
		"  manifestDigest: sha256:" + strings.Repeat("a", 64) + "\n  archiveDigest: sha256:" + strings.Repeat("b", 64) + "\n"
	path := filepath.Join(t.TempDir(), "inventory.yaml")
	if err := os.WriteFile(path, []byte(inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	composed, err := recipe.ComposeArtifacts(t.Context(), base, artifact.Options{Inventory: path})
	if err != nil {
		t.Fatalf("ComposeArtifacts() error = %v", err)
	}
	provider, ok := composed.(*recipe.ArtifactProvider)
	if !ok {
		t.Fatalf("ComposeArtifacts() = %T, want *recipe.ArtifactProvider", composed)
	}
	return provider
}

// An artifact inventory over the embedded catalog keeps the embedded mode
// but rewrites pins and values, so it is held to the external rule.
func TestSelectedCatalogTreatsAnInventoryAsExternal(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	composed := composeInventory(t, "v9.9.9")

	got := New(WithDataProvider(composed)).selectedCatalog()

	if got.identity == nil || got.identity.Mode != recipe.CatalogModeEmbedded {
		t.Errorf("identity = %+v, want the embedded base catalog", got.identity)
	}
	if !got.external {
		t.Error("external = false, want an inventory-composed catalog held to the external rule")
	}
	if plain := New(WithDataProvider(embedded)).selectedCatalog(); plain.external {
		t.Error("the embedded catalog without an inventory is external")
	}
}

// The base catalog digest leaves the inventory and bindings out, so each
// phase's report names them as the recipe's metadata.artifacts does. Two
// inventories over the same base report the same catalog and different
// inventory digests, other bindings report another bindings digest, and a
// run without an inventory reports none.
func TestReportNamesTheArtifactComposition(t *testing.T) {
	const check = "operator-health"
	cat := &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: check, Phase: "deployment", Image: "example.com/check:v1"},
	}}
	report := func(t *testing.T, provider recipe.DataProvider) *ctrf.Environment {
		t.Helper()
		v := New(WithRunID(testRunID), WithCleanup(false), WithDataProvider(provider))
		got, err := v.runPhase(t.Context(), abandonClient(t, false), nil, cat, v.selectedCatalog(), PhaseDeployment,
			validationWithChecks(map[Phase][]string{PhaseDeployment: {check}}))
		if err != nil {
			t.Fatalf("runPhase: %v", err)
		}
		env := got.Report.Results.Environment
		if env == nil || env.Extra == nil || env.Extra.Catalog == nil {
			t.Fatalf("environment = %+v, want the catalog named", env)
		}
		return env
	}

	versions := []string{"v9.9.9", "v9.9.10"}
	reported := make([]*ctrf.ArtifactComposition, 0, len(versions))
	catalogs := make([]ctrf.CatalogIdentity, 0, len(versions))
	for _, version := range versions {
		composed := composeInventory(t, version)
		env := report(t, composed)
		provenance := composed.ArtifactProvenance()
		want := ctrf.ArtifactComposition{InventoryDigest: provenance.InventoryDigest, BindingsDigest: provenance.BindingsDigest}
		if got := env.Extra.Artifacts; got == nil || *got != want {
			t.Fatalf("inventory %s: artifacts = %+v, want %+v", version, got, want)
		}
		if want.InventoryDigest == want.BindingsDigest {
			t.Fatalf("inventory and bindings digests are both %s", want.InventoryDigest)
		}
		reported = append(reported, env.Extra.Artifacts)
		catalogs = append(catalogs, *env.Extra.Catalog)
	}
	if catalogs[0] != catalogs[1] {
		t.Errorf("catalogs = %+v, want one base catalog for both inventories", catalogs)
	}
	if reported[0].InventoryDigest == reported[1].InventoryDigest {
		t.Errorf("both inventories report inventory digest %s", reported[0].InventoryDigest)
	}

	// Two --data layers with the same registry.yaml differ only in their
	// bindings, which the base digest leaves out: the reports name one base
	// catalog and one inventory, and different bindings.
	layer := func(t *testing.T, ignored string) recipe.DataProvider {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "artifacts"), 0o755); err != nil {
			t.Fatal(err)
		}
		registry := "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\nmetadata:\n  name: nvidia\ncomponents: []\n"
		bindings := "apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\ncharts: {}\nimages: {}\n" +
			"ignoredArtifacts:\n  " + ignored + ":\n    reason: not mirrored\n"
		for name, data := range map[string]string{"registry.yaml": registry, "artifacts/bindings.yaml": bindings} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		layered, err := recipe.NewLayeredDataProvider(t.Context(), recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
			recipe.LayeredProviderConfig{ExternalDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		return layered
	}
	first := report(t, composeInventoryOver(t, layer(t, "unused-chart"), "v9.9.9"))
	second := report(t, composeInventoryOver(t, layer(t, "other-unused-chart"), "v9.9.9"))
	if *first.Extra.Catalog != *second.Extra.Catalog {
		t.Errorf("catalogs = %+v and %+v, want one base catalog", *first.Extra.Catalog, *second.Extra.Catalog)
	}
	if first.Extra.Artifacts.InventoryDigest != second.Extra.Artifacts.InventoryDigest {
		t.Errorf("inventory digests = %s and %s, want one inventory",
			first.Extra.Artifacts.InventoryDigest, second.Extra.Artifacts.InventoryDigest)
	}
	if first.Extra.Artifacts.BindingsDigest == second.Extra.Artifacts.BindingsDigest {
		t.Errorf("both bindings report bindings digest %s", first.Extra.Artifacts.BindingsDigest)
	}

	plain := report(t, recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""))
	if plain.Extra.Artifacts != nil {
		t.Errorf("artifacts = %+v, want none without an inventory", plain.Extra.Artifacts)
	}
}

// A controller that writes the input and plans the Jobs itself derives with
// DeriveCatalogInputs. What it derives survives the ConfigMap: an entry with
// nothing set still reads back as an entry, which the check tells from none.
func TestDeriveCatalogInputsSurvivesTheConfigMap(t *testing.T) {
	vi := installerInput()
	vi.ComponentRefs = append(vi.ComponentRefs, recipe.ComponentRef{Name: "dra-node-labeler"})
	if err := DeriveCatalogInputs(t.Context(), otherCatalog(t), deploymentCatalog(), vi); err != nil {
		t.Fatalf("DeriveCatalogInputs() error = %v", err)
	}
	if vi.Catalog == nil || vi.Catalog.KubeflowTrainerVersion != otherCatalogTrainerPin {
		t.Fatalf("catalog inputs = %+v, want the given catalog's pin", vi.Catalog)
	}

	cs := newFakeClusterClient()
	if err := EnsureDataConfigMaps(t.Context(), cs, "ns", "run", &snapshotter.Snapshot{}, vi); err != nil {
		t.Fatalf("EnsureDataConfigMaps() error = %v", err)
	}
	cm, err := cs.CoreV1().ConfigMaps("ns").Get(t.Context(), defaults.ValidationConfigMapPrefix+"run", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var read v1.ValidationInput
	if err = yaml.Unmarshal([]byte(cm.Data[validationInputKey]), &read); err != nil {
		t.Fatal(err)
	}
	inputs, err := v1.RequireCatalogInputs(&read, v1.ValidationInputVersion)
	if err != nil {
		t.Fatalf("the written input does not satisfy the checks: %v", err)
	}
	if inputs.KubeflowTrainerVersion != otherCatalogTrainerPin {
		t.Errorf("kubeflowTrainerVersion = %q after the round trip", inputs.KubeflowTrainerVersion)
	}
	// dra-node-labeler has no manifests here, so its entry sets nothing.
	if labeler, ok := inputs.Components["dra-node-labeler"]; !ok || labeler.RendersNoObjects {
		t.Errorf("components[dra-node-labeler] = %+v, present %v; want an entry with nothing set", labeler, ok)
	}
	if _, ok := inputs.Components[installerComponent]; !ok {
		t.Errorf("components lacks %s after the round trip", installerComponent)
	}
}

// DeriveCatalogInputs derives the component inputs when the input declares
// expected-resources, whatever phases a Validator would run.
func TestDeriveCatalogInputsFollowsTheDeclaration(t *testing.T) {
	declared := installerInput()
	if err := DeriveCatalogInputs(t.Context(), nil, deploymentCatalog(), declared); err != nil || declared.Catalog.Components == nil {
		t.Errorf("declared: catalog = %+v, err = %v; want component inputs", declared.Catalog, err)
	}
	undeclared := installerInput()
	undeclared.Config.Deployment.Checks = []string{"operator-health"}
	if err := DeriveCatalogInputs(t.Context(), nil, deploymentCatalog(), undeclared); err != nil || undeclared.Catalog.Components != nil {
		t.Errorf("undeclared: catalog = %+v, err = %v; want no component inputs", undeclared.Catalog, err)
	}
}

func TestDeriveCatalogInputsRequiresTheCatalog(t *testing.T) {
	err := DeriveCatalogInputs(t.Context(), nil, nil, installerInput())
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

const rdmaNetManifest = "components/network-operator/manifests/rdma-net-oke-gb300.yaml"

// networkCatalog is a validator catalog with secondary-network-attachment,
// an entry that runs it under another name, and another deployment check.
func networkCatalog() *catalog.ValidatorCatalog {
	return &catalog.ValidatorCatalog{Validators: []catalog.ValidatorEntry{
		{Name: v1.SecondaryNetworkAttachmentCheckName, Phase: "deployment", Args: []string{v1.SecondaryNetworkAttachmentCheckName}},
		{Name: "site-networks", Phase: "deployment", Args: []string{v1.SecondaryNetworkAttachmentCheckName}},
		{Name: "operator-health", Phase: "deployment", Args: []string{"operator-health"}},
	}}
}

// networkInput declares checks for the OKE GB300 network-operator, which
// ships the rdma-net NAD.
func networkInput(checks ...string) *v1.ValidationInput {
	vi := validationWithChecks(map[Phase][]string{PhaseDeployment: checks})
	vi.ComponentRefs = []recipe.ComponentRef{{
		Name: "network-operator", Namespace: "nvidia-network-operator", Type: recipe.ComponentTypeHelm,
		ValuesFile:    "components/network-operator/values-oke-gb300.yaml",
		ManifestFiles: []string{rdmaNetManifest},
	}}
	return vi
}

// renamedNADCatalog serves the OKE GB300 NAD manifest under another name, as
// a --data directory overriding it at the same path does.
func renamedNADCatalog(t *testing.T) recipe.DataProvider {
	t.Helper()
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	content, err := embedded.ReadFile(t.Context(), rdmaNetManifest)
	if err != nil {
		t.Fatal(err)
	}
	renamed := strings.Replace(string(content), "\n  name: rdma-net\n", "\n  name: site-rdma-net\n", 1)
	if renamed == string(content) {
		t.Fatal("the embedded NAD's name was not found")
	}
	return &overlayProvider{DataProvider: embedded, files: map[string][]byte{rdmaNetManifest: []byte(renamed)}}
}

// The secondary networks come from the selected catalog: a NAD the catalog
// renames is the one the check probes, so a stale NAD of the embedded name
// cannot stand in for it.
func TestDeriveSecondaryNetworksReadsTheSelectedCatalog(t *testing.T) {
	for name, tt := range map[string]struct {
		provider recipe.DataProvider
		want     string
	}{
		"embedded catalog": {nil, "rdma-net"},
		"another catalog":  {renamedNADCatalog(t), "site-rdma-net"},
	} {
		t.Run(name, func(t *testing.T) {
			vi := networkInput(v1.SecondaryNetworkAttachmentCheckName)
			if err := New(WithDataProvider(tt.provider)).deriveCatalogInputs(t.Context(), networkCatalog(), []Phase{PhaseDeployment}, vi); err != nil {
				t.Fatalf("deriveCatalogInputs() error = %v", err)
			}
			networks := vi.Catalog.SecondaryNetworks
			if networks == nil || len(networks.Networks) != 1 || networks.Networks[0].Name != tt.want ||
				networks.Networks[0].Namespace != "nvidia-network-operator" {

				t.Errorf("secondary networks = %+v, want nvidia-network-operator/%s", networks, tt.want)
			}
		})
	}
}

// The secondary networks are derived only when an entry that runs the check
// will run, so a manifest only that check reads cannot fail a run without it.
func TestDeriveSecondaryNetworksOnlyWhenTheCheckRuns(t *testing.T) {
	unreadable := func(checks ...string) *v1.ValidationInput {
		vi := networkInput(checks...)
		vi.ComponentRefs[0].ManifestFiles = []string{"components/network-operator/manifests/no-such-file.yaml"}
		return vi
	}
	tests := []struct {
		name    string
		input   *v1.ValidationInput
		skip    []string
		derives bool
	}{
		{name: "check declared", input: unreadable(v1.SecondaryNetworkAttachmentCheckName), derives: true},
		{name: "entry that runs the check under another name", input: unreadable("site-networks"), derives: true},
		{name: "check not declared", input: unreadable("operator-health")},
		{name: "check skipped by the caller", input: unreadable(v1.SecondaryNetworkAttachmentCheckName),
			skip: []string{v1.SecondaryNetworkAttachmentCheckName}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := New(WithSkipChecks(tt.skip...)).deriveCatalogInputs(t.Context(), networkCatalog(), []Phase{PhaseDeployment}, tt.input)
			if tt.derives {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
				if err == nil || !strings.Contains(err.Error(), "no-such-file.yaml") {
					t.Errorf("error = %v, want it to name the missing manifest", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("deriveCatalogInputs() error = %v, want the manifest left unread", err)
			}
			if tt.input.Catalog == nil || tt.input.Catalog.SecondaryNetworks != nil {
				t.Errorf("catalog inputs = %+v, want no secondary networks", tt.input.Catalog)
			}
		})
	}

	declared := networkInput(v1.SecondaryNetworkAttachmentCheckName)
	if err := DeriveCatalogInputs(t.Context(), nil, networkCatalog(), declared); err != nil || declared.Catalog.SecondaryNetworks == nil {
		t.Errorf("DeriveCatalogInputs: catalog = %+v, err = %v; want secondary networks", declared.Catalog, err)
	}
}

// What the caller derives survives the ConfigMap, including a recipe that
// ships no secondary network, which reads back as an empty value and not as
// one the caller did not derive.
func TestDerivedSecondaryNetworksSurviveTheConfigMap(t *testing.T) {
	for name, vi := range map[string]*v1.ValidationInput{
		"a shipped NAD": networkInput(v1.SecondaryNetworkAttachmentCheckName),
		"no network":    validationWithChecks(map[Phase][]string{PhaseDeployment: {v1.SecondaryNetworkAttachmentCheckName}}),
	} {
		t.Run(name, func(t *testing.T) {
			if err := DeriveCatalogInputs(t.Context(), nil, networkCatalog(), vi); err != nil {
				t.Fatalf("DeriveCatalogInputs() error = %v", err)
			}
			cs := newFakeClusterClient()
			if err := EnsureDataConfigMaps(t.Context(), cs, "ns", "run", &snapshotter.Snapshot{}, vi); err != nil {
				t.Fatalf("EnsureDataConfigMaps() error = %v", err)
			}
			cm, err := cs.CoreV1().ConfigMaps("ns").Get(t.Context(), defaults.ValidationConfigMapPrefix+"run", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var read v1.ValidationInput
			if err = yaml.Unmarshal([]byte(cm.Data[validationInputKey]), &read); err != nil {
				t.Fatal(err)
			}
			inputs, err := v1.RequireCatalogInputs(&read, v1.ValidationInputVersion)
			if err != nil {
				t.Fatalf("the written input does not satisfy the checks: %v", err)
			}
			if inputs.SecondaryNetworks == nil || !reflect.DeepEqual(inputs.SecondaryNetworks, vi.Catalog.SecondaryNetworks) {
				t.Errorf("secondary networks after the round trip = %+v, want %+v", inputs.SecondaryNetworks, vi.Catalog.SecondaryNetworks)
			}
		})
	}
}

// A controller that builds its input from refs written before componentRefs
// carried the inference gateway declaration still finds a gateway that only
// the catalog's registry declares.
func TestDeriveCatalogInputsFillsTheInferenceGateway(t *testing.T) {
	const registry = "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
		"- name: edge\n  displayName: edge\n  inferenceGateway:\n    gatewayClass: edge-class\n" +
		"  helm:\n    defaultRepository: https://charts.example.com\n"
	dp := providertest.NewMap(map[string][]byte{"registry.yaml": []byte(registry)})
	t.Cleanup(func() { recipe.EvictCachedRegistry(dp) })
	vi := validationWithChecks(nil)
	vi.InputVersion = v1.ValidationInputVersion
	vi.ComponentRefs = []recipe.ComponentRef{{Name: "edge", Namespace: "edge-system"}}

	if err := DeriveCatalogInputs(t.Context(), dp, deploymentCatalog(), vi); err != nil {
		t.Fatalf("DeriveCatalogInputs() error = %v", err)
	}
	profile, found, err := v1.ResolveInputInferenceGatewayProfile(vi)
	if err != nil || !found || profile.Component != "edge" || profile.GatewayClass != "edge-class" {
		t.Errorf("ResolveInputInferenceGatewayProfile() = %+v, %v, %v, want edge with gatewayClass edge-class", profile, found, err)
	}
}
