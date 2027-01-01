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
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
	"gopkg.in/yaml.v3"
)

func artifactCatalogFixture() (map[string][]byte, []byte) {
	files := map[string][]byte{
		"registry.yaml": []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
- name: runner
  class: ops
  ownsCRDs: true
  helm:
    defaultRepository: https://old.test
    defaultChart: old/runner
    defaultVersion: v1.0.0
- name: other
  class: ops
  ownsCRDs: true
  helm:
    defaultRepository: https://old.test
    defaultChart: other
    defaultVersion: v1.0.0
`),
		"overlays/runner.yaml": []byte(`apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata: {name: runner}
spec:
  componentRefs:
  - name: runner
    source: https://old.test
    chart: runner
    version: v1.0.0
    valuesFile: components/runner/values.yaml
`),
		"components/runner/values.yaml": []byte("image:\n  repository: old.test/runner\n  digest: old\n  tag: old\ncontroller:\n  image: old.test/runner:old\n"),
		artifactBindingsPath: []byte(`apiVersion: aicr.run/v1beta1
kind: ArtifactBindings
charts:
  runner-chart: {component: runner}
  absent-chart: {component: stale-component}
images:
  runner-image:
    targets:
    - component: runner
      valuesFile: components/runner/values.yaml
      write: {repository: /image/repository, digest: /image/digest, clearTag: /image/tag}
  absent-image:
    targets:
    - component: stale-component
      valuesFile: absent.yaml
      write: {reference: /not-present}
`),
	}
	inventory := []byte(`apiVersion: aicr.run/v1beta1
kind: ArtifactInventory
artifacts:
- name: runner-chart
  type: chart
  reference: oci://new.test/charts/runner
  version: v2.0.0_build.1
  manifestDigest: sha256:` + strings.Repeat("a", 64) + `
  archiveDigest: sha256:` + strings.Repeat("b", 64) + `
- name: runner-image
  type: image
  reference: oci://new.test/images/runner
  version: release-2
  manifestDigest: sha256:` + strings.Repeat("c", 64) + "\n")
	return files, inventory
}

func TestArtifactComposition(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	original := string(files["components/runner/values.yaml"])
	p, composeErr := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	data, composeErr := p.ReadFile(t.Context(), "registry.yaml")
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	var registry ComponentRegistry
	if err := yaml.Unmarshal(data, &registry); err != nil {
		t.Fatal(err)
	}
	got := registry.Components[0].Helm
	if got.DefaultRepository != "oci://new.test/charts" || got.DefaultChart != "runner" || got.DefaultVersion != "v2.0.0_build.1" || got.DefaultDigest != "sha256:"+strings.Repeat("b", 64) {
		t.Fatalf("wrong chart: %+v", got)
	}
	for _, component := range registry.Components {
		if component.OwnsCRDs {
			t.Fatal("ownership survived changed chart")
		}
	}
	values, composeErr := p.ReadFile(t.Context(), "components/runner/values.yaml")
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	if !strings.Contains(string(values), "new.test/images/runner") || !strings.Contains(string(values), `tag: ""`) {
		t.Fatalf("wrong values: %s", values)
	}
	overlay, composeErr := p.ReadFile(t.Context(), "overlays/runner.yaml")
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	if !strings.Contains(string(overlay), "oci://new.test/charts") || !strings.Contains(string(overlay), "v2.0.0_build.1") {
		t.Fatalf("default restatement not rebound: %s", overlay)
	}
	if string(files["components/runner/values.yaml"]) != original {
		t.Fatal("raw snapshot mutated")
	}
	inputs := p.ArtifactInputs()
	if string(inputs["components/runner/values.yaml"]) != original || string(inputs[artifactInventoryPath]) != string(inventory) {
		t.Fatal("bundle inputs differ from retained bytes")
	}
	values[0] = 'x'
	fresh, composeErr := p.ReadFile(t.Context(), "components/runner/values.yaml")
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	if fresh[0] == 'x' {
		t.Fatal("ReadFile exposed mutable storage")
	}
	if p.provenance.Verification != "metadata-only" || len(p.provenance.Applied) != 2 {
		t.Fatalf("bad provenance: %+v", p.provenance)
	}
}

func TestArtifactActiveTargets(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(map[string][]byte, *[]byte)
		valid  bool
	}{
		{"inactive stale target", func(map[string][]byte, *[]byte) {}, true},
		{"missing active file", func(files map[string][]byte, _ *[]byte) { delete(files, "components/runner/values.yaml") }, false},
		{"nonstring leaf", func(files map[string][]byte, _ *[]byte) {
			files["components/runner/values.yaml"] = []byte("image: {repository: 12, digest: old, tag: old}")
		}, false},
		{"array traversal", func(files map[string][]byte, _ *[]byte) {
			files["components/runner/values.yaml"] = []byte("image: [a,b]")
		}, false},
		{"overlapping writes", func(files map[string][]byte, _ *[]byte) {
			files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "clearTag: /image/tag", "clearTag: /image/digest", 1))
		}, false},
		{"missing active component", func(files map[string][]byte, _ *[]byte) {
			files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "{component: runner}", "{component: missing}", 1))
		}, false},
		{"asserted platform missing", func(files map[string][]byte, _ *[]byte) {
			files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "    - component: runner", "    - component: runner\n      platform: {os: linux, architecture: amd64}", 1))
		}, false},
		{"matching explicit platform", func(files map[string][]byte, inventory *[]byte) {
			files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "    - component: runner", "    - component: runner\n      platform: {os: linux, architecture: arm64, variant: v8}", 1))
			*inventory = []byte(strings.Replace(string(*inventory), "  version: release-2", "  platform: {os: linux, architecture: arm64, variant: v8}\n  version: release-2", 1))
		}, true},
		{"platform variant mismatch", func(files map[string][]byte, inventory *[]byte) {
			files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "    - component: runner", "    - component: runner\n      platform: {os: linux, architecture: arm64}", 1))
			*inventory = []byte(strings.Replace(string(*inventory), "  version: release-2", "  platform: {os: linux, architecture: arm64, variant: v8}\n  version: release-2", 1))
		}, false},
		{"GPU operator image layout", func(files map[string][]byte, _ *[]byte) {
			files["registry.yaml"] = []byte(strings.Replace(string(files["registry.yaml"]), "name: runner", "name: gpu-operator", 1))
			files[artifactBindingsPath] = []byte(strings.ReplaceAll(string(files[artifactBindingsPath]), "component: runner", "component: gpu-operator"))
		}, false},
		{"Network operator image layout", func(files map[string][]byte, _ *[]byte) {
			files["registry.yaml"] = []byte(strings.Replace(string(files["registry.yaml"]), "name: runner", "name: network-operator", 1))
			files[artifactBindingsPath] = []byte(strings.ReplaceAll(string(files[artifactBindingsPath]), "component: runner", "component: network-operator"))
		}, false},
		{"unbound artifact", func(_ map[string][]byte, inventory *[]byte) {
			*inventory = []byte(strings.Replace(string(*inventory), "name: runner-image", "name: misspelled-image", 1))
		}, false},
		{"chart without archive", func(_ map[string][]byte, inventory *[]byte) {
			*inventory = []byte(strings.Replace(string(*inventory), "  archiveDigest: sha256:"+strings.Repeat("b", 64)+"\n", "", 1))
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			tt.mutate(files, &inventory)
			_, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
			if tt.valid {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

func TestArtifactActiveTargetValuesFileDocuments(t *testing.T) {
	const valuesFile = "components/runner/values.yaml"
	t.Run("second document", func(t *testing.T) {
		files, inventory := artifactCatalogFixture()
		files[valuesFile] = append(files[valuesFile], "---\nextra: true\n"...)
		seen := observeDeprecations(t)
		if _, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{}); err != nil {
			t.Fatalf("composeCapturedArtifacts() error = %v", err)
		}
		want := []deprecation.Notice{multiDocumentValuesNotice(valuesFile)}
		if !slices.Equal(*seen, want) {
			t.Fatalf("warned %v, want %v", *seen, want)
		}
	})
	t.Run("first document does not parse", func(t *testing.T) {
		files, inventory := artifactCatalogFixture()
		files[valuesFile] = []byte("image: [a\n")
		_, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "failed to parse values file "+valuesFile)
		if structured, ok := stderrors.AsType[*errors.StructuredError](err); !ok || structured.Context[errorReasonKey] != "artifact-target-invalid" {
			t.Fatalf("reason = %v, want artifact-target-invalid", err)
		}
		if stderrors.Is(err, errors.New(errors.ErrCodeInternal, "")) {
			t.Fatalf("error chain of %v holds an internal error", err)
		}
	})
}

func writeArtifactCatalog(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		filename := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(filename), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestArtifactActivationAndSnapshot(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	dir := writeArtifactCatalog(t, files)
	provider, providerErr := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if providerErr != nil {
		t.Fatal(providerErr)
	}
	got, providerErr := ComposeArtifacts(t.Context(), provider, artifact.Options{})
	if providerErr != nil {
		t.Fatal(providerErr)
	}
	if got != provider {
		t.Fatal("no inventory changed provider")
	}
	// A malformed binding is ignored until an inventory activates composition.
	if err := os.WriteFile(filepath.Join(dir, artifactBindingsPath), []byte("invalid"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ComposeArtifacts(t.Context(), provider, artifact.Options{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, artifactBindingsPath), files[artifactBindingsPath], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, artifactInventoryPath), inventory, 0o600); err != nil {
		t.Fatal(err)
	}
	composed, providerErr := ComposeArtifacts(t.Context(), provider, artifact.Options{})
	if providerErr != nil {
		t.Fatal(providerErr)
	}
	if err := os.WriteFile(filepath.Join(dir, "components/runner/values.yaml"), []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, providerErr := composed.ReadFile(t.Context(), "components/runner/values.yaml")
	if providerErr != nil {
		t.Fatal(providerErr)
	}
	if !strings.Contains(string(data), "new.test/images/runner") {
		t.Fatal("read live directory")
	}
	snapshot := composed.(*ArtifactProvider)
	if string(snapshot.ArtifactInputs()["components/runner/values.yaml"]) != string(files["components/runner/values.yaml"]) {
		t.Fatal("bundle capture read live directory")
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := composed.ReadFile(canceled, "registry.yaml"); err == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestArtifactDigests(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	first, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	files[artifactBindingsPath] = append([]byte("# formatting\n"), files[artifactBindingsPath]...)
	second, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if first.provenance.BindingsDigest != second.provenance.BindingsDigest || first.provenance.BaseCatalogDigest != second.provenance.BaseCatalogDigest {
		t.Fatal("bindings formatting affected canonical digest")
	}
	files["unused.yaml"] = []byte("test: value\n")
	third, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if first.provenance.BaseCatalogDigest == third.provenance.BaseCatalogDigest {
		t.Fatal("unselected file omitted from digest")
	}
}

func TestStaticArtifactValidation(t *testing.T) {
	tests := []struct {
		name      string
		inventory bool
		modify    func(map[string][]byte)
		wantError bool
	}{
		{"without inventory", false, func(map[string][]byte) {}, false},
		{"schema without inventory", false, func(files map[string][]byte) { files[artifactBindingsPath] = []byte("kind: invalid\n") }, true},
		{"partial inventory", true, func(map[string][]byte) {}, false},
		{"accounting", true, func(files map[string][]byte) {
			files[artifactBindingsPath] = []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\ncharts: {}\nimages: {}\n")
		}, true},
		{"active target", true, func(files map[string][]byte) { delete(files, "components/runner/values.yaml") }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			tt.modify(files)
			if tt.inventory {
				files[artifactInventoryPath] = inventory
			}
			dir := writeArtifactCatalog(t, files)
			provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			err = validateStaticArtifacts(t.Context(), provider, artifact.Options{})
			if tt.wantError {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			} else if err != nil {
				t.Fatal(err)
			}
		})
	}
	files, inventory := artifactCatalogFixture()
	for name, data := range map[string][]byte{"inventory.yaml": inventory, "bindings.yaml": files[artifactBindingsPath]} {
		t.Run("standalone "+name, func(t *testing.T) {
			dir := writeArtifactCatalog(t, map[string][]byte{name: data})
			diagnostics, err := ValidateStatic(t.Context(), filepath.Join(dir, name), "")
			if err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 1 || diagnostics[0].Severity != "info" || !strings.Contains(diagnostics[0].Message, "schema") {
				t.Fatalf("standalone validation must distinguish schema-only result: %+v", diagnostics)
			}
		})
	}
}

func TestArtifactExceptionsAndFullReference(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	tests := []struct {
		name       string
		exceptions []string
		valid      bool
	}{
		{"none", nil, true}, {"known", []string{"other", "runner"}, true}, {"unknown", []string{"missing"}, false}, {"duplicate", []string{"runner", "runner"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{AllowCatalogPins: tt.exceptions})
			if tt.valid {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			}
		})
	}
	files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "{repository: /image/repository, digest: /image/digest, clearTag: /image/tag}", "{reference: /controller/image}", 1))
	p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := p.ReadFile(t.Context(), "components/runner/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "new.test/images/runner@sha256:"+strings.Repeat("c", 64)) {
		t.Fatalf("full reference not bound: %s", data)
	}
}

func TestArtifactCoverageAndIdentityGuards(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	p, composeErr := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	ref := ComponentRef{Name: "runner", Type: ComponentTypeHelm, Source: "oci://new.test/charts", Chart: "runner", Version: "v2.0.0_build.1", ValuesFile: "components/runner/values.yaml"}
	tests := []struct {
		name               string
		ref                ComponentRef
		coverage, identity bool
	}{
		{"matching", ref, true, true},
		{"uncovered", ComponentRef{Name: "other", Type: ComponentTypeHelm}, false, true},
		{"chart conflict", func() ComponentRef { copyRef := ref; copyRef.Source = "https://old.test"; return copyRef }(), true, false},
		{"build metadata conflict", func() ComponentRef { copyRef := ref; copyRef.Version = "v2.0.0_build.2"; return copyRef }(), true, false},
		{"missing participation", func() ComponentRef { copyRef := ref; copyRef.ValuesFile = ""; return copyRef }(), false, false},
		{"image override", func() ComponentRef {
			copyRef := ref
			copyRef.Overrides = map[string]any{"image": map[string]any{"repository": "changed"}}
			return copyRef
		}(), true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := p.CheckSelection(t.Context(), []ComponentRef{tt.ref}); (err == nil) != tt.coverage {
				t.Fatalf("coverage: %v", err)
			}
			if err := p.CheckIdentities(t.Context(), []ComponentRef{tt.ref}, nil, nil); (err == nil) != tt.identity {
				t.Fatalf("identity: %v", err)
			}
		})
	}
	if err := p.CheckIdentities(t.Context(), []ComponentRef{ref}, nil, map[string][]string{"runner": {"image"}}); err == nil {
		t.Fatal("dynamic parent accepted")
	}
	partial := []byte(strings.Split(string(inventory), "- name: runner-image")[0])
	p, composeErr = composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, partial, artifact.Options{})
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	if err := p.CheckSelection(t.Context(), []ComponentRef{ref}); err == nil {
		t.Fatal("partial image coverage accepted")
	}
	p, composeErr = composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, partial, artifact.Options{AllowCatalogPins: []string{"runner"}})
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	if err := p.CheckSelection(t.Context(), []ComponentRef{ref}); err != nil {
		t.Fatal(err)
	}
	ref.Source = "https://old.test"
	if err := p.CheckIdentities(t.Context(), []ComponentRef{ref}, nil, nil); err == nil {
		t.Fatal("exception waived active binding")
	}
}

func TestArtifactCanonicalJSON(t *testing.T) {
	got, err := canonicalArtifactDigest(map[string]any{"\ue000": "<>&", "😀": 1})
	if err != nil {
		t.Fatal(err)
	}
	want := digestArtifactBytes([]byte("{\"😀\":1,\"\ue000\":\"<>&\"}"))
	if got != want {
		t.Fatalf("digest is not JCS UTF-16 ordering and unescaped HTML: %s != %s", got, want)
	}
}

func TestArtifactSavedInputChecks(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	changed := p.ArtifactProvenance()
	changed.InventoryDigest = "sha256:" + strings.Repeat("f", 64)
	oldRecord := p.ArtifactProvenance()
	oldRecord.CRDOwnership = nil
	retainedRecord := p.ArtifactProvenance()
	retainedRecord.Applied[0].Chart.CRDOwnership = "retain"
	tests := []struct {
		name     string
		record   *artifact.Provenance
		provider DataProvider
		reason   string
	}{
		{"legacy inactive", nil, nil, ""},
		{"legacy active", nil, p, "artifact-provenance-required"},
		{"missing inputs", p.ArtifactProvenance(), nil, "artifact-inputs-required"},
		{"matching", p.ArtifactProvenance(), p, ""},
		{"mismatch", changed, p, "artifact-inputs-mismatch"},
		{"older provenance", oldRecord, p, "artifact-inputs-mismatch"},
		{"retention changed", retainedRecord, p, "artifact-inputs-mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckArtifactInputs(tt.record, tt.provider)
			if tt.reason == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), tt.reason) {
				t.Fatalf("wrong reason: %v", err)
			}
		})
	}
	copyRecord := p.ArtifactProvenance()
	copyRecord.Applied[1].Image.Targets[0].ValuesFile = "changed.yaml"
	if p.ArtifactProvenance().Applied[1].Image.Targets[0].ValuesFile == "changed.yaml" {
		t.Fatal("provenance aliases provider")
	}
}

func TestArtifactStaticInputWithContext(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	dir := writeArtifactCatalog(t, files)
	input := filepath.Join(t.TempDir(), "inventory.yaml")
	if err := os.WriteFile(input, []byte(strings.Replace(string(inventory), "runner-chart", "unbound-chart", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	findings, err := ValidateStatic(t.Context(), input, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Severity != "error" || !strings.Contains(findings[0].Message, "artifact-unbound") {
		t.Fatalf("inventory with catalog context did not check accounting: %+v", findings)
	}
}

// TestValidateStaticInventoryCachesAssertFiles checks that a static
// validation run with an active inventory hydrates each assertFile with one
// read through the composed provider, across every leaf overlay it resolves,
// and closes that provider's cache when the run ends. Registry validation
// reads the file separately and is not counted.
func TestValidateStaticInventoryCachesAssertFiles(t *testing.T) {
	const assertFile = "checks/runner/health-check.yaml"
	files, inventory := artifactCatalogFixture()
	files[artifactInventoryPath] = inventory
	registry := strings.Replace(string(files["registry.yaml"]), "- name: runner\n  class: ops\n",
		"- name: runner\n  displayName: Runner\n  class: ops\n  healthCheck:\n    assertFile: "+assertFile+"\n", 1)
	files["registry.yaml"] = []byte(strings.Replace(registry, "- name: other\n  class: ops\n",
		"- name: other\n  displayName: Other\n  class: ops\n", 1))
	check, err := GetEmbeddedFS().ReadFile("checks/nfd/health-check.yaml")
	if err != nil {
		t.Fatal(err)
	}
	files[assertFile] = check
	files["overlays/base.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata: {name: base}\nspec:\n  componentRefs: []\n")
	for name, criteria := range map[string]string{
		"runner-training":  "{intent: training}",
		"runner-inference": "{intent: inference}",
		"runner-eks":       "{service: eks}",
	} {
		files["overlays/"+name+".yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata: {name: " + name +
			"}\nspec:\n  base: runner\n  criteria: " + criteria + "\n  componentRefs:\n  - name: runner\n")
	}
	dir := writeArtifactCatalog(t, files)

	var (
		reads    int
		provider DataProvider
	)
	saved := afterAssertFileRead
	t.Cleanup(func() { afterAssertFileRead = saved })
	afterAssertFileRead = func(dp DataProvider, path string) {
		if path == assertFile {
			reads++
			provider = dp
		}
	}

	diagnostics, err := ValidateStaticDirectory(t.Context(), dir)
	if err != nil || len(diagnostics) != 0 {
		t.Fatalf("ValidateStaticDirectory() diagnostics = %+v, err = %v", diagnostics, err)
	}
	if _, ok := provider.(*ArtifactProvider); !ok {
		t.Fatalf("%s read through %T, want the inventory's *ArtifactProvider", assertFile, provider)
	}
	if reads != 1 {
		t.Fatalf("hydration reads of %s = %d, want 1 across three leaf overlays", assertFile, reads)
	}
	if assertFileScopeFor(provider) != nil {
		t.Fatal("assertFile scope still open after ValidateStaticDirectory returned")
	}
}

func TestArtifactBindingLayerReplacement(t *testing.T) {
	embedded, inventory := artifactCatalogFixture()
	external := map[string][]byte{artifactBindingsPath: []byte(`apiVersion: aicr.run/v1beta1
kind: ArtifactBindings
charts: {}
images: {}
ignoredArtifacts:
  runner-image: {reason: Image remains managed by catalog policy}
`)}
	p, err := composeCapturedArtifacts(t.Context(), embedded, external, inventory, artifact.Options{AllowCatalogPins: []string{"runner"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.provenance.Ignored) != 1 || len(p.provenance.Applied) != 1 {
		t.Fatalf("not replaced by artifact name: %+v", p.provenance)
	}
	if _, ok := p.bindings.Charts["absent-chart"]; !ok {
		t.Fatal("unrelated embedded binding lost")
	}
	if _, ok := p.bindings.Images["runner-image"]; ok {
		t.Fatal("old disposition survived replacement")
	}
}

func TestArtifactSnapshotRejectsSymlink(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	files[artifactInventoryPath] = inventory
	dir := writeArtifactCatalog(t, files)
	provider, providerErr := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if providerErr != nil {
		t.Fatal(providerErr)
	}
	name := filepath.Join(dir, "components/runner/values.yaml")
	if err := os.Rename(name, name+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("values.yaml.original", name); err != nil {
		t.Fatal(err)
	}
	_, providerErr = ComposeArtifacts(t.Context(), provider, artifact.Options{})
	errorstest.WantReportedCode(t, providerErr, errors.ErrCodeInvalidRequest)
}

func TestArtifactInventoryOverrideCapture(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	files["release.yaml"] = inventory
	files[artifactInventoryPath] = []byte("this default must not override the explicit choice")
	dir := writeArtifactCatalog(t, files)
	provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	composed, err := ComposeArtifacts(t.Context(), provider, artifact.Options{Inventory: filepath.Join(dir, "release.yaml")})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := composed.(*ArtifactProvider)
	if string(snapshot.ArtifactInputs()[artifactInventoryPath]) != string(inventory) {
		t.Fatal("explicit inventory bytes not retained")
	}
	if _, exists := snapshot.ArtifactInputs()["release.yaml"]; exists {
		t.Fatal("relocated inventory duplicated as an untracked base file")
	}
	replay, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, snapshot.ArtifactInputs(), inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if replay.provenance.BaseCatalogDigest != snapshot.provenance.BaseCatalogDigest {
		t.Fatal("relocating the inventory changed base catalog identity")
	}
	hdr := &RecipeMetadataHeader{Kind: artifact.InventoryKind, APIVersion: artifact.APIVersion}
	if metadata, _, err := classifyRecipeMetadataCatalogHeader(hdr, "release.yaml"); err != nil || metadata {
		t.Fatalf("inventory treated as recipe metadata: %v", err)
	}
	excluded := artifactExcludedFiles(files, "release.yaml")
	if !excluded["release.yaml"] {
		t.Fatal("inventory-only file included in base digest")
	}
	files["overlays/uses-inventory.yaml"] = []byte("spec: {componentRefs: [{name: runner, valuesFile: release.yaml}]}")
	if artifactExcludedFiles(files, "release.yaml")["release.yaml"] {
		t.Fatal("catalog data file excluded from base digest")
	}
}

func TestArtifactRebindsCatalogDocumentsOutsideConventionalDirectories(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	files["custom.yaml"] = files["overlays/runner.yaml"]
	delete(files, "overlays/runner.yaml")
	p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := p.ReadFile(t.Context(), "custom.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "oci://new.test/charts") || !strings.Contains(string(data), "v2.0.0_build.1") {
		t.Fatalf("catalog defaults were not rebound: %s", data)
	}
}

func TestArtifactRebindingSkipsFilesTheStoreDoesNotLoadAsNodes(t *testing.T) {
	files, _ := artifactCatalogFixture()
	node := files["overlays/runner.yaml"]
	tests := []struct {
		name string
		data []byte
	}{
		{"components/other/manifest.yaml", node},
		{"components/other/manifests.yaml", append(slices.Clone(node), "---\n{}\n"...)},
		{"checks/runner/health-check.yaml", node},
		{"overlays/runner-copy.yml", node},
		{"registry-notes/data-v1.yaml", node},
		{"overlays/runner-mixin.yaml", append(bytes.Replace(slices.Clone(node), []byte("kind: RecipeMetadata"), []byte("kind: RecipeMixin"), 1), "---\n{}\n"...)},
		{"mixins/runner-metadata.yaml", node},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			files[tt.name] = tt.data
			p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
			if err != nil {
				t.Fatal(err)
			}
			data, err := p.ReadFile(t.Context(), tt.name)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != string(tt.data) {
				t.Fatalf("a file the metadata store does not load as a node was rewritten:\n%s", data)
			}
		})
	}
}

func TestArtifactCaptureStatsClassifyErrors(t *testing.T) {
	inventoryLookup := func(ctx context.Context, layered *LayeredDataProvider) error {
		_, err := artifactInventoryActive(ctx, layered, artifact.Options{})
		return err
	}
	directoryCheck := func(ctx context.Context, layered *LayeredDataProvider) error {
		_, err := captureExternalLayer(ctx, layered, nil)
		return err
	}
	replaceWithFile := func(t *testing.T, path string) {
		t.Helper()
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("not a directory\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name     string
		canceled bool
		change   func(t *testing.T, dir string)
		call     func(context.Context, *LayeredDataProvider) error
		wantCode errors.ErrorCode
		wantText func(dir string) string
	}{
		{
			name:     "inventory lookup returns once the context ends",
			canceled: true,
			call:     inventoryLookup,
			wantCode: errors.ErrCodeCanceled,
			wantText: func(dir string) string {
				return "external path " + strconv.Quote(filepath.Join(dir, artifactInventoryPath))
			},
		},
		{
			name:     "inventory lookup under a file is an invalid request",
			change:   func(t *testing.T, dir string) { replaceWithFile(t, filepath.Join(dir, "artifacts")) },
			call:     inventoryLookup,
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: func(string) string { return "locate artifact inventory" },
		},
		{
			name:     "directory check returns once the context ends",
			canceled: true,
			call:     directoryCheck,
			wantCode: errors.ErrCodeCanceled,
			wantText: func(dir string) string { return "external path " + strconv.Quote(dir) },
		},
		{
			name: "removed directory is an invalid request",
			change: func(t *testing.T, dir string) {
				if err := os.RemoveAll(dir); err != nil {
					t.Fatal(err)
				}
			},
			call:     directoryCheck,
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: func(string) string { return "external catalog directory unavailable during capture" },
		},
		{
			name:     "directory replaced by a file is an invalid request",
			change:   replaceWithFile,
			call:     directoryCheck,
			wantCode: errors.ErrCodeInvalidRequest,
			wantText: func(string) string { return "external catalog directory unavailable during capture" },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, _ := artifactCatalogFixture()
			dir := writeArtifactCatalog(t, files)
			layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			if tt.change != nil {
				tt.change(t, dir)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tt.canceled {
				cancel()
			}
			errorstest.WantError(t, tt.call(ctx, layered), tt.wantCode, tt.wantText(dir))
		})
	}
}

func TestArtifactRebindsMixinAndBaseDocuments(t *testing.T) {
	files, _ := artifactCatalogFixture()
	overlay := files["overlays/runner.yaml"]
	tests := []struct {
		name string
		data []byte
	}{
		{"mixins/runner.yaml", bytes.Replace(slices.Clone(overlay), []byte("kind: RecipeMetadata"), []byte("kind: RecipeMixin"), 1)},
		{"overlays/base.yaml", overlay},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			files[tt.name] = tt.data
			p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
			if err != nil {
				t.Fatal(err)
			}
			data, err := p.ReadFile(t.Context(), tt.name)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), "oci://new.test/charts") || !strings.Contains(string(data), "v2.0.0_build.1") {
				t.Fatalf("catalog defaults were not rebound: %s", data)
			}
		})
	}
}

func TestArtifactCompositionPreservesJSONValues(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	files["components/runner/values.json"] = []byte(`{"image":{"repository":"old.test/runner","digest":"old","tag":"old"}}`)
	files[artifactBindingsPath] = []byte(strings.ReplaceAll(string(files[artifactBindingsPath]), "components/runner/values.yaml", "components/runner/values.json"))
	p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := p.ReadFile(t.Context(), "components/runner/values.json")
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(data) {
		t.Fatalf("JSON values became a different format: %s", data)
	}
	if !strings.Contains(string(data), "new.test/images/runner") {
		t.Fatalf("binding was not applied: %s", data)
	}
}

func TestArtifactEmbeddedOnlyBindings(t *testing.T) {
	inventory := filepath.Join(t.TempDir(), "inventory.yaml")
	data := []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\nartifacts:\n- name: slurm-accounting-mariadb-image\n  type: image\n  reference: oci://example.test/mariadb\n  version: release\n  manifestDigest: sha256:" + strings.Repeat("a", 64) + "\n")
	if err := os.WriteFile(inventory, data, 0o600); err != nil {
		t.Fatal(err)
	}
	provider, err := ComposeArtifacts(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), artifact.Options{Inventory: inventory})
	if err != nil {
		t.Fatal(err)
	}
	values, err := provider.ReadFile(t.Context(), "components/slurm-accounting-mariadb/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(values), "example.test/mariadb@sha256:"+strings.Repeat("a", 64)) {
		t.Fatalf("embedded image binding missing: %s", values)
	}
	record := provider.(*ArtifactProvider).ArtifactProvenance()
	if len(record.Applied) != 1 || record.Applied[0].Image == nil {
		t.Fatalf("wrong provenance: %+v", record)
	}
}

func TestArtifactCapturePreservesDualUseInputs(t *testing.T) {
	for _, name := range []string{artifactBindingsPath, artifactInventoryPath} {
		t.Run(name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			files[artifactInventoryPath] = append([]byte("# original default\n"), inventory...)
			files["selected.yaml"] = inventory
			files["overlays/dual-use.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata: {name: dual-use}\nspec:\n  componentRefs:\n  - name: other\n    valuesFile: " + name + "\n")
			original := string(files[name])
			p, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{}, "selected.yaml")
			if err != nil {
				t.Fatal(err)
			}
			captured := p.ArtifactInputs()
			if string(captured[name]) != original {
				t.Fatalf("dual-use input bytes changed: %s", name)
			}
			replay, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, captured, captured[p.inventoryCapturePath], artifact.Options{}, p.inventoryCapturePath)
			if err != nil {
				t.Fatal(err)
			}
			if err := CheckArtifactInputs(p.ArtifactProvenance(), replay); err != nil {
				t.Fatalf("captured dual-use inputs cannot replay: %v", err)
			}
		})
	}
}

func TestArtifactExistingCapturePathReplay(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	files[artifactInventoryPath] = append([]byte("# default\n"), inventory...)
	files["overlays/dual.yaml"] = []byte("spec: {componentRefs: [{name: other, valuesFile: artifacts/inventory.yaml}]}\n")
	capturePath := "artifacts/selected-inventory-" + strings.TrimPrefix(digestArtifactBytes(inventory), "sha256:") + ".yaml"
	files[capturePath] = inventory
	p, composeErr := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	replay, replayErr := composeCapturedArtifacts(t.Context(), map[string][]byte{}, p.ArtifactInputs(), inventory, artifact.Options{}, capturePath)
	if replayErr != nil {
		t.Fatal(replayErr)
	}
	if inputErr := CheckArtifactInputs(p.ArtifactProvenance(), replay); inputErr != nil {
		t.Fatal(inputErr)
	}
}

func TestArtifactRebindingRejectsTrailingDocuments(t *testing.T) {
	embeddedNone := map[string][]byte{}
	embeddedRegistry := map[string][]byte{registryFileName: []byte(providertest.EmptyRegistryYAML)}
	for _, tt := range []struct {
		name     string
		embedded map[string][]byte
		file     string
		tail     string
	}{
		{"overlay", embeddedNone, "overlays/runner.yaml", "---\n{}\n"},
		{"overlay, malformed", embeddedNone, "overlays/runner.yaml", "---\ninvalid: ["},
		{"external-only registry", embeddedNone, registryFileName, "---\n{}\n"},
		{"layered registry", embeddedRegistry, registryFileName, "---\n{}\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			files[tt.file] = append(files[tt.file], []byte(tt.tail)...)
			_, composeErr := composeCapturedArtifacts(t.Context(), tt.embedded, files, inventory, artifact.Options{})
			errorstest.WantReportedCode(t, composeErr, errors.ErrCodeInvalidRequest)
		})
	}
}

func TestArtifactCapturedOriginsAndPaths(t *testing.T) {
	embedded, inventory := artifactCatalogFixture()
	embedded["overlays/profile.yaml"] = []byte(`apiVersion: aicr.run/v1beta2
kind: RecipeMetadata
metadata: {name: profile}
spec:
  profile:
    name: mode
    default: original
    values:
      original: {}
`)
	external := map[string][]byte{"overlays/profile.yaml": []byte(`apiVersion: aicr.run/v1beta2
kind: RecipeMetadata
metadata: {name: profile}
spec:
  profile:
    name: mode
    values:
      extra: {}
`)}
	p, composeErr := composeCapturedArtifacts(t.Context(), embedded, external, inventory, artifact.Options{})
	if composeErr != nil {
		t.Fatal(composeErr)
	}
	if p.Source("overlays/profile.yaml") != sourceEmbedded {
		t.Fatal("profile patch changed embedded origin")
	}
	for _, name := range []string{"./components/runner/values.yaml", "components/runner/../runner/values.yaml"} {
		if _, readErr := p.ReadFile(t.Context(), name); readErr != nil {
			t.Fatal(readErr)
		}
	}
}

func TestStaticArtifactInactiveDoesNotCaptureCatalog(t *testing.T) {
	files, _ := artifactCatalogFixture()
	files["unrelated.bin"] = []byte("not catalog YAML")
	dir := writeArtifactCatalog(t, files)
	if truncateErr := os.Truncate(filepath.Join(dir, "unrelated.bin"), defaults.ArtifactCatalogBytes+1); truncateErr != nil {
		t.Fatal(truncateErr)
	}
	provider, providerErr := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true, MaxFileSize: defaults.ArtifactCatalogBytes + 1})
	if providerErr != nil {
		t.Fatal(providerErr)
	}
	got, validateErr := staticArtifactProvider(t.Context(), provider, artifact.Options{})
	if validateErr != nil {
		t.Fatal(validateErr)
	}
	if got != provider {
		t.Fatal("inactive catalog was composed")
	}
	if inputErr := validateStaticArtifactInput(t.Context(), provider, artifact.Options{}, artifact.BindingsKind, files[artifactBindingsPath]); inputErr != nil {
		t.Fatal(inputErr)
	}
	if writeErr := os.WriteFile(filepath.Join(dir, artifactBindingsPath), []byte("invalid"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	_, invalidErr := staticArtifactProvider(t.Context(), provider, artifact.Options{})
	errorstest.WantReportedCode(t, invalidErr, errors.ErrCodeInvalidRequest)
}

func TestStaticArtifactInactiveEnforcesCRDOwnershipLayer(t *testing.T) {
	tests := []struct {
		name, binding string
		valid         bool
	}{
		{"external entry", "runner-chart: {component: runner, crdOwnership: retain}", true},
		{"embedded-only entry", "runner-chart: {component: nvsentinel, crdOwnership: retain}", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, _ := artifactCatalogFixture()
			bindings := []byte(strings.Replace(string(files[artifactBindingsPath]), "runner-chart: {component: runner}", tt.binding, 1))
			if string(bindings) == string(files[artifactBindingsPath]) {
				t.Fatal("fixture binding not replaced")
			}
			check := func(err error) {
				t.Helper()
				if tt.valid {
					if err != nil {
						t.Fatal(err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), "artifact-target-invalid") {
					t.Fatalf("got %v", err)
				}
			}
			newProvider := func(files map[string][]byte) DataProvider {
				provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: writeArtifactCatalog(t, files)})
				if err != nil {
					t.Fatal(err)
				}
				return provider
			}
			check(validateStaticArtifactInput(t.Context(), newProvider(files), artifact.Options{}, artifact.BindingsKind, bindings))
			files[artifactBindingsPath] = bindings
			check(validateStaticArtifacts(t.Context(), newProvider(files), artifact.Options{}))
		})
	}
}

func TestStaticArtifactCandidateMergesEmbeddedBindings(t *testing.T) {
	candidate := []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\ncharts:\n  duplicate-cert-manager: {component: cert-manager}\nimages: {}\n")
	for _, externalOnly := range []bool{false, true} {
		t.Run(map[bool]string{false: "embedded collision", true: "external only"}[externalOnly], func(t *testing.T) {
			files, _ := artifactCatalogFixture()
			files[artifactBindingsPath] = []byte("invalid replaced candidate")
			dir := writeArtifactCatalog(t, files)
			provider, providerErr := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: externalOnly})
			if providerErr != nil {
				t.Fatal(providerErr)
			}
			validateErr := validateStaticArtifactInput(t.Context(), provider, artifact.Options{}, artifact.BindingsKind, candidate)
			if externalOnly {
				if validateErr != nil {
					t.Fatal(validateErr)
				}
			} else {
				errorstest.WantReportedCode(t, validateErr, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

func TestArtifactExternalOnlyExcludesEmbeddedInputs(t *testing.T) {
	files, inventory := artifactCatalogFixture()
	files[artifactInventoryPath] = inventory
	dir := writeArtifactCatalog(t, files)
	provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), ""), LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	composed, err := ComposeArtifacts(t.Context(), provider, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := composeCapturedArtifacts(t.Context(), map[string][]byte{}, files, inventory, artifact.Options{})
	if err != nil {
		t.Fatal(err)
	}
	snapshot := composed.(*ArtifactProvider)
	if snapshot.ArtifactProvenance().BaseCatalogDigest != expected.ArtifactProvenance().BaseCatalogDigest || snapshot.ArtifactProvenance().BindingsDigest != expected.ArtifactProvenance().BindingsDigest {
		t.Fatal("external-only provenance included embedded catalog or bindings")
	}
	if _, err := snapshot.ReadFile(t.Context(), "components/gpu-operator/values.yaml"); err == nil {
		t.Fatal("external-only composition exposed embedded values")
	}
}

func TestArtifactCRDOwnership(t *testing.T) {
	for _, tt := range []struct {
		name, retain, policy                                      string
		exact, relocate, embeddedBinding, embeddedEntry, inactive bool
	}{
		{name: "changed", policy: "disabled"},
		{name: "retained", retain: "retain", policy: "retained"},
		{name: "mixed", retain: "retain", policy: "disabled"},
		{name: "unchanged", exact: true, policy: "unchanged"},
		{name: "unchanged retain", exact: true, retain: "retain", policy: "unchanged"},
		{name: "relocated retain", exact: true, relocate: true, retain: "retain", policy: "retained"},
		{name: "relocated default", exact: true, relocate: true, policy: "disabled"},
		{name: "embedded binding", retain: "retain", embeddedBinding: true},
		{name: "embedded entry", retain: "retain", embeddedEntry: true},
		{name: "inactive retain", retain: "retain", inactive: true, policy: "disabled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			embedded := map[string][]byte{}
			var registry ComponentRegistry
			if err := yaml.Unmarshal(files[registryFileName], &registry); err != nil {
				t.Fatal(err)
			}
			registry.Components[0].OwnsCRDsExcludeSubcharts = []string{"shared"}
			if tt.exact {
				registry.Components[0].Helm = HelmConfig{DefaultRepository: "oci://new.test/charts", DefaultChart: "runner", DefaultVersion: "v2.0.0_build.1", DefaultDigest: "sha256:" + strings.Repeat("b", 64)}
			}
			if tt.relocate {
				registry.Components[0].Helm.DefaultRepository = "oci://old.test/charts"
			}
			var err error
			files[registryFileName], err = yaml.Marshal(registry)
			if err != nil {
				t.Fatal(err)
			}
			if tt.retain != "" {
				target := "runner-chart: {component: runner}"
				replacement := "runner-chart: {component: runner, crdOwnership: retain}"
				if tt.inactive {
					target = "absent-chart: {component: stale-component}"
					replacement = "absent-chart: {component: other, crdOwnership: retain}"
				}
				files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), target, replacement, 1))
			}
			if tt.name == "mixed" {
				files[artifactBindingsPath] = []byte(strings.Replace(string(files[artifactBindingsPath]), "absent-chart: {component: stale-component}", "absent-chart: {component: other}", 1))
				inventory = append(inventory, []byte("- name: absent-chart\n  type: chart\n  reference: oci://new.test/charts/other\n  version: v1.0.0\n  manifestDigest: sha256:"+strings.Repeat("a", 64)+"\n  archiveDigest: sha256:"+strings.Repeat("b", 64)+"\n")...)
			}
			if tt.embeddedBinding {
				embedded[artifactBindingsPath] = files[artifactBindingsPath]
				delete(files, artifactBindingsPath)
			}
			if tt.embeddedEntry {
				embedded[registryFileName] = files[registryFileName]
				files[registryFileName] = []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents: []\n")
			}
			p, err := composeCapturedArtifacts(t.Context(), embedded, files, inventory, artifact.Options{})
			if tt.policy == "" {
				if err == nil || !strings.Contains(err.Error(), "artifact-target-invalid") {
					t.Fatalf("got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			policy := p.provenance.CRDOwnership
			if policy.Policy != tt.policy || strings.Join(policy.Owners, ",") != "other,runner" {
				t.Fatalf("policy = %+v", policy)
			}
			if err := artifact.ValidateProvenance(&p.provenance); err != nil {
				t.Fatal(err)
			}
			if err := yaml.Unmarshal(p.files[registryFileName], &registry); err != nil {
				t.Fatal(err)
			}
			for _, component := range registry.Components {
				if component.OwnsCRDs != (tt.policy != "disabled") {
					t.Fatalf("owner %s = %v", component.Name, component.OwnsCRDs)
				}
			}
			if tt.policy != "disabled" && len(registry.Components[0].OwnsCRDsExcludeSubcharts) != 1 {
				t.Fatal("lost exclusions")
			}
		})
	}
}
