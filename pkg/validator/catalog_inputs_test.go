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
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/catalog"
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

// An artifact inventory over the embedded catalog keeps the embedded mode
// but rewrites pins and values, so it is held to the external rule.
func TestSelectedCatalogTreatsAnInventoryAsExternal(t *testing.T) {
	inventory := "apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\nartifacts:\n" +
		"- name: cert-manager-chart\n  type: chart\n  reference: oci://mirror.test/charts/cert-manager\n  version: v9.9.9\n" +
		"  manifestDigest: sha256:" + strings.Repeat("a", 64) + "\n  archiveDigest: sha256:" + strings.Repeat("b", 64) + "\n"
	path := filepath.Join(t.TempDir(), "inventory.yaml")
	if err := os.WriteFile(path, []byte(inventory), 0o600); err != nil {
		t.Fatal(err)
	}
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	composed, err := recipe.ComposeArtifacts(t.Context(), embedded, artifact.Options{Inventory: path})
	if err != nil {
		t.Fatalf("ComposeArtifacts() error = %v", err)
	}
	if _, ok := composed.(*recipe.ArtifactProvider); !ok {
		t.Fatalf("ComposeArtifacts() = %T, want *recipe.ArtifactProvider", composed)
	}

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
