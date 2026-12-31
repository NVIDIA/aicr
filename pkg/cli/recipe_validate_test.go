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

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/recipe/providertest"
)

func TestRecipeValidateJSONFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("kind: [invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
	err := cmd.Run(t.Context(), []string{"aicr", "validate", "--format", "json", path})
	if err == nil {
		t.Fatal("expected validation failure")
	}
	var diagnostics []aicr.RecipeDiagnostic
	if err := json.Unmarshal(output.Bytes(), &diagnostics); err != nil {
		t.Fatalf("invalid JSON: %v; output %q", err, output.String())
	}
	if len(diagnostics) == 0 || diagnostics[0].Severity != "error" || diagnostics[0].File == "" {
		t.Fatalf("expected file error diagnostic, got %+v", diagnostics)
	}
}

func TestRecipeValidateArguments(t *testing.T) {
	for _, args := range [][]string{
		{"aicr", "validate"},
		{"aicr", "validate", "--external-only", "input.yaml"},
		{"aicr", "validate", "--external-only", "--data", "recipes", "input.yaml"},
		{"aicr", "validate", "--format", "xml", "input.yaml"},
		{"aicr", "validate", "one.yaml", "two.yaml"},
	} {
		t.Run(args[len(args)-1], func(t *testing.T) {
			cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &bytes.Buffer{}}
			if err := cmd.Run(t.Context(), args); err == nil {
				t.Fatalf("expected argument error for %v", args)
			}
		})
	}
}

func TestRecipeValidateExternalOnly(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":         []byte(providertest.EmptyRegistryYAML),
		"overlays/example.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: example\nspec:\n  base: h100-eks-training\n"),
	})
	for _, externalOnly := range []bool{false, true} {
		t.Run(fmt.Sprint(externalOnly), func(t *testing.T) {
			var output bytes.Buffer
			cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
			args := []string{"aicr", "validate", "--data", dir, "--format", "json"}
			if externalOnly {
				args = append(args, "--external-only")
			}
			err := cmd.Run(t.Context(), args)
			if (err != nil) != externalOnly {
				t.Fatalf("externalOnly=%v err=%v output=%s", externalOnly, err, output.String())
			}
			var diagnostics []aicr.RecipeDiagnostic
			if err := json.Unmarshal(output.Bytes(), &diagnostics); err != nil {
				t.Fatal(err)
			}
			if (len(diagnostics) != 0) != externalOnly {
				t.Fatalf("unexpected diagnostics: %+v", diagnostics)
			}
		})
	}
}

func TestRecipeValidateArtifactConfig(t *testing.T) {
	for _, tt := range []struct {
		name       string
		configOnly bool
		flags      []string
	}{
		{name: "layered"}, {name: "external flag", flags: []string{"--external-only"}}, {name: "external config", configOnly: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, map[string][]byte{
				"registry.yaml":           []byte(providertest.EmptyRegistryYAML),
				"artifacts/bindings.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\ncharts: {}\nimages: {}\n"),
			})
			inventory := filepath.Join(t.TempDir(), "inventory.yaml")
			if err := os.WriteFile(inventory, []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\nartifacts:\n- name: unbound\n  type: other\n  reference: oci://example.test/release\n  version: release\n  manifestDigest: sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(t.TempDir(), "config.json")
			body := fmt.Sprintf(`{"apiVersion":"aicr.run/v1beta1","kind":"AICRConfig","spec":{"recipe":{"data":%q,"externalOnly":%t,"artifacts":{"inventory":%q}}}}`, dir, tt.configOnly, inventory)
			if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
			if err := cmd.Run(t.Context(), append([]string{"aicr", "validate", "--config", config, "--format", "json"}, tt.flags...)); err == nil {
				t.Fatal("unbound configured inventory passed")
			}
			var diagnostics []aicr.RecipeDiagnostic
			if err := json.Unmarshal(output.Bytes(), &diagnostics); err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 1 || diagnostics[0].Field != "" || diagnostics[0].File != "artifacts" {
				t.Fatalf("config was not applied: %s", output.String())
			}
			output.Reset()
			cmd = &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
			if err := cmd.Run(t.Context(), append(append([]string{"aicr", "validate", "--config", config, "--format", "json"}, tt.flags...), filepath.Join(dir, "registry.yaml"))); err == nil {
				t.Fatal("single-file validation ignored the active inventory")
			}
			if err := json.Unmarshal(output.Bytes(), &diagnostics); err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 1 || diagnostics[0].File != "artifacts" {
				t.Fatalf("unexpected file diagnostics: %s", output.String())
			}
		})
	}
}

func TestRecipeValidateEmbeddedArtifactOverride(t *testing.T) {
	inventory := filepath.Join(t.TempDir(), "inventory.yaml")
	if err := os.WriteFile(inventory, []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\nartifacts: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(t.TempDir(), "config.json")
	body := fmt.Sprintf(`{"apiVersion":"aicr.run/v1beta1","kind":"AICRConfig","spec":{"recipe":{"artifacts":{"inventory":%q}}}}`, inventory)
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
	if err := cmd.Run(t.Context(), []string{"aicr", "validate", "--config", config, "--format", "json"}); err != nil {
		t.Fatalf("embedded static inventory: %v; %s", err, output.String())
	}
}

func TestRecipeValidateExternalOnlyFile(t *testing.T) {
	for _, base := range []string{"base", "h100-eks-training"} {
		t.Run(base, func(t *testing.T) {
			dir := providertest.WriteDir(t, map[string][]byte{
				"registry.yaml":        []byte(providertest.EmptyRegistryYAML),
				"overlays/base.yaml":   []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: base\nspec: {}\n"),
				"overlays/custom.yaml": []byte(fmt.Sprintf("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: custom\nspec:\n  base: %s\n", base)),
			})
			var output bytes.Buffer
			cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
			err := cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir, "--external-only", "--format", "json", filepath.Join(dir, "overlays/custom.yaml")})
			if (err != nil) != (base != "base") {
				t.Fatalf("error %v, output %s", err, output.String())
			}
			if base != "base" && !strings.Contains(output.String(), base) {
				t.Fatalf("missing base not named: %s", output.String())
			}
		})
	}
}

// referenceCatalog returns a small standalone catalog: one component, a base
// recipe that names its values file, and one selectable leaf.
func referenceCatalog() map[string][]byte {
	const header = "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: "
	return map[string][]byte{
		"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: custom\n    displayName: Custom\n    class: ops\n    helm:\n      defaultRepository: https://example.invalid/charts\n" +
			"      defaultChart: custom\n      defaultVersion: 1.2.3\n"),
		"overlays/base.yaml": []byte(header + "base\nspec:\n  componentRefs:\n    - name: custom\n      type: helm\n" +
			"      valuesFile: components/custom/values.yaml\n"),
		"overlays/eks.yaml":             []byte(header + "small-eks\nspec:\n  base: base\n  criteria:\n    service: eks\n"),
		"components/custom/values.yaml": []byte("marker: small\n"),
	}
}

// A values file that a resolved recipe reads and the catalog lacks fails the
// command and is named in both output formats.
func TestRecipeValidateReportsMissingReference(t *testing.T) {
	const absent = "components/custom/values.yaml"
	files := referenceCatalog()
	delete(files, absent)
	dir := providertest.WriteDir(t, files)
	for _, format := range []string{"json", "text"} {
		t.Run(format, func(t *testing.T) {
			var output bytes.Buffer
			cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
			err := cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir, "--external-only", "--format", format})
			if err == nil {
				t.Fatalf("validation passed; output %s", output.String())
			}
			const field = "spec.componentRefs[0].valuesFile"
			if format == "text" {
				want := "error: overlays/base.yaml: " + field + ": "
				if !strings.Contains(output.String(), want) || !strings.Contains(output.String(), absent) {
					t.Errorf("output %q lacks %q naming %s", output.String(), want, absent)
				}
				return
			}
			var diagnostics []aicr.RecipeDiagnostic
			if err := json.Unmarshal(output.Bytes(), &diagnostics); err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 1 || diagnostics[0].File != "overlays/base.yaml" || diagnostics[0].Field != field ||
				diagnostics[0].Severity != "error" || !strings.Contains(diagnostics[0].Message, absent) {

				t.Errorf("diagnostics = %+v, want one error on %s naming %s", diagnostics, field, absent)
			}
		})
	}
}

// A missing file that no resolved recipe reads, here the values file of a
// component the leaf disables, is reported and does not fail the command.
func TestRecipeValidateReportsUnreadReferenceWithoutFailing(t *testing.T) {
	const absent = "components/custom/absent-values.yaml"
	files := referenceCatalog()
	files["overlays/off.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: off\nspec:\n  base: base\n" +
		"  criteria:\n    service: gke\n  componentRefs:\n    - name: custom\n      valuesFile: " + absent + "\n      overrides:\n        enabled: false\n")
	dir := providertest.WriteDir(t, files)
	var output bytes.Buffer
	cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
	if err := cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir, "--external-only"}); err != nil {
		t.Fatalf("validation failed: %v; output %s", err, output.String())
	}
	want := "info: overlays/off.yaml: spec.componentRefs[0].valuesFile: "
	if !strings.Contains(output.String(), want) || !strings.Contains(output.String(), absent) {
		t.Errorf("output %q lacks %q naming %s", output.String(), want, absent)
	}
}

func TestRecipeValidateEscapesFileText(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		"overlays/example.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: example\n" +
			"spec:\n  base: base\n  " + `"x\e[2K\nerror: forged": 1` + "\n"),
	})
	var output bytes.Buffer
	cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeValidateCmd()}, Writer: &output}
	if err := cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir}); err == nil {
		t.Fatal("expected validation failure")
	}
	const want = `field x\x1b[2K` + "\n    error: forged not found in type "
	if !strings.Contains(output.String(), want) {
		t.Errorf("report does not contain %q:\n%q", want, output.String())
	}
}
