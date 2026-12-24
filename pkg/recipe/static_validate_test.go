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
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

func TestExternalInputPathReadAsGiven(t *testing.T) {
	tests := []struct {
		name string
		read func(context.Context, string) error
	}{
		{"validation input", func(ctx context.Context, path string) error {
			_, err := ValidateStatic(ctx, path, "")
			return err
		}},
		{"inventory override", func(ctx context.Context, path string) error {
			_, err := readArtifactOverride(ctx, path)
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "input")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "input"), []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := tt.read(t.Context(), dir+string(filepath.Separator)); err == nil {
				t.Fatalf("read %s/input instead of rejecting the directory %s/", dir, dir)
			}
		})
	}
}

func TestValidateStaticStopsWaitingOnInputAtDeadline(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "input.yaml")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("FIFO unsupported: %v", err)
	}
	// While this writer is open, a read of the empty FIFO blocks in the kernel.
	// Closing it ends the read with EOF, and closing never blocks.
	writer, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	release := func() { _ = writer.Close() }
	guard := time.AfterFunc(10*time.Second, release)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err = ValidateStatic(ctx, fifo, "")
	if !guard.Stop() {
		t.Fatal("validation waited on its input past the deadline")
	}
	release()
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeTimeout)
}

func TestValidateStaticFile(t *testing.T) {
	tests := []struct{ name, input, field, message string }{
		{"unknown component", "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: test\nspec:\n  componentRefs:\n    - name: no-such-component\n", "spec.componentRefs", ""},
		{"invalid measurement", "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: test\nspec:\n  constraints:\n    - name: K8s.server.versionn\n      value: '1'\n", "spec.constraints", ""},
		{"missing base", "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: test\nspec:\n  base: missing-parent\n", "spec.base", ""},
		{"missing mixin", "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: test\nspec:\n  mixins: [missing-mixin]\n", "spec.mixins", ""},
		{"unpinned", "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n  - name: example\n    displayName: Example\n    helm:\n      defaultChart: example/chart\n", "components.helm.defaultVersion", ""},
		{"second document", "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: test\nspec: {}\n---\nkind: RecipeMixin\n", "spec", "multiple YAML documents are not supported"},
		{"malformed second document", "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: test\nspec: {}\n---\nkind: [\n", "spec", "invalid trailing YAML"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "input.yaml")
			if err := os.WriteFile(path, []byte(tt.input), 0600); err != nil {
				t.Fatal(err)
			}
			diagnostics, err := ValidateStatic(t.Context(), path, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range diagnostics {
				if d.Field == tt.field && d.File == path && d.Severity == "error" && strings.Contains(d.Message, tt.message) {
					return
				}
			}
			t.Fatalf("missing %s diagnostic containing %q: %+v", tt.field, tt.message, diagnostics)
		})
	}
}

func TestValidateStaticRejectsMalformedYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(path, []byte("kind: ["), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), path, "")
	if err != nil || len(diagnostics) == 0 || !strings.Contains(diagnostics[0].Message, "yaml") {
		t.Fatalf("diagnostics=%+v err=%v", diagnostics, err)
	}
}

func TestValidateStaticMixinComponentTypes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		ref     ComponentRef
		problem string
		catalog bool
	}{
		{name: "registry defaults", ref: ComponentRef{Name: "kubeflow-trainer"}, catalog: true},
		{name: "Helm", ref: ComponentRef{Name: "kubeflow-trainer", Type: ComponentTypeHelm}},
		{name: "lowercase Helm", ref: ComponentRef{Name: "kubeflow-trainer", Type: "helm"}},
		{name: "Kustomize", ref: ComponentRef{Name: "kubeflow-trainer", Type: ComponentTypeKustomize, Path: "."}},
		{name: "lowercase Kustomize", ref: ComponentRef{Name: "kubeflow-trainer", Type: "kustomize", Path: "."}},
		{name: "misspelled Helm", ref: ComponentRef{Name: "kubeflow-trainer", Type: "Heml"}, problem: `unsupported type "Heml"`, catalog: true},
		{name: "Kustomize with manifests", ref: ComponentRef{Name: "kubeflow-trainer", Type: ComponentTypeKustomize, Path: ".", ManifestFiles: []string{"components/kubeflow-trainer/manifests/torch-distributed-cluster-training-runtime.yaml"}}, problem: "also declares manifestFiles", catalog: true},
		{name: "Kustomize without path", ref: ComponentRef{Name: "kubeflow-trainer", Type: ComponentTypeKustomize}, problem: "has no path"},
		{name: "Helm with path", ref: ComponentRef{Name: "kubeflow-trainer", Type: ComponentTypeHelm, Path: "."}, problem: "carries Kustomize field"},
		{name: "unsupported patches", ref: ComponentRef{Name: "kubeflow-trainer", Patches: []string{"patch.yaml"}}, problem: "declares patches"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
				t.Fatal(err)
			}
			const source = "mixins/unreferenced-static.yaml"
			path := filepath.Join(dir, source)
			mix := RecipeMixin{Kind: RecipeMixinKind, APIVersion: "aicr.run/v1beta1"}
			mix.Metadata.Name = "unreferenced-static"
			mix.Spec.ComponentRefs = []ComponentRef{tt.ref}
			content, err := yaml.Marshal(mix)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, content, 0o600); err != nil {
				t.Fatal(err)
			}
			type validationMode struct {
				name     string
				validate func() ([]StaticDiagnostic, error)
				file     string
			}
			modes := []validationMode{
				{"file embedded", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), path, "") }, path},
				{"file external", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), path, dir) }, path},
			}
			if tt.catalog {
				modes = append(modes,
					validationMode{"catalog layered", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), "", dir) }, source},
					validationMode{"catalog external", func() ([]StaticDiagnostic, error) { return ValidateStaticDirectory(t.Context(), dir) }, source},
				)
			}
			for _, mode := range modes {
				t.Run(mode.name, func(t *testing.T) {
					diagnostics, err := mode.validate()
					if err != nil {
						t.Fatal(err)
					}
					if tt.problem == "" {
						if len(diagnostics) != 0 {
							t.Fatalf("valid component rejected: %+v", diagnostics)
						}
						return
					}
					if len(diagnostics) != 1 || diagnostics[0].File != mode.file ||
						diagnostics[0].Field != "spec.componentRefs[0]" || diagnostics[0].Severity != "error" ||
						!strings.Contains(diagnostics[0].Message, tt.problem) {

						t.Fatalf("missing component coherence diagnostic: %+v", diagnostics)
					}
				})
			}
		})
	}
}

func TestValidateStaticFileOverlayNames(t *testing.T) {
	t.Parallel()
	const original = "h100-eks-ubuntu-training.yaml"
	tests := []struct {
		name, inputFile, overlayName string
		partialCatalog, outside      bool
		symlink                      bool
		duplicate, wantDiagnostic    bool
	}{
		{name: "existing file", inputFile: original},
		{name: "existing file through symlink", inputFile: original, symlink: true},
		{name: "duplicate through symlink", inputFile: original, symlink: true, duplicate: true, wantDiagnostic: true},
		{name: "copied file", inputFile: "dup-copy.yaml", wantDiagnostic: true},
		{name: "original with duplicate", inputFile: original, duplicate: true, wantDiagnostic: true},
		{name: "new overlay", inputFile: "new-leaf.yaml", overlayName: "new-static-leaf"},
		{name: "embedded override", inputFile: original, partialCatalog: true},
		{name: "embedded name collision", inputFile: "dup-copy.yaml", partialCatalog: true, wantDiagnostic: true},
		{name: "file outside catalog", inputFile: original, outside: true, wantDiagnostic: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if tt.partialCatalog {
				if err := os.Mkdir(filepath.Join(dir, "overlays"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, RegistryFileName), []byte(providertest.EmptyRegistryYAML), 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
				t.Fatal(err)
			}
			content, err := defaultEmbeddedProvider.ReadFile(t.Context(), "overlays/"+original)
			if err != nil {
				t.Fatal(err)
			}
			if tt.overlayName != "" {
				content = []byte(strings.Replace(string(content), "name: h100-eks-ubuntu-training", "name: "+tt.overlayName, 1))
			}
			path := filepath.Join(dir, "overlays", tt.inputFile)
			if tt.outside {
				path = filepath.Join(t.TempDir(), tt.inputFile)
			}
			if writeErr := os.WriteFile(path, content, 0o600); writeErr != nil {
				t.Fatal(writeErr)
			}
			if tt.duplicate {
				if writeErr := os.WriteFile(filepath.Join(dir, "overlays", "dup-copy.yaml"), content, 0o600); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			if tt.symlink {
				alias := filepath.Join(t.TempDir(), "catalog")
				if symlinkErr := os.Symlink(dir, alias); symlinkErr != nil {
					t.Fatal(symlinkErr)
				}
				path = filepath.Join(alias, "overlays", tt.inputFile)
			}

			diagnostics, err := ValidateStatic(t.Context(), path, dir)
			if err != nil {
				t.Fatal(err)
			}
			if !tt.wantDiagnostic {
				if len(diagnostics) != 0 {
					t.Fatalf("valid overlay rejected: %+v", diagnostics)
				}
				return
			}
			if len(diagnostics) != 1 || diagnostics[0].File != path || diagnostics[0].Field != "metadata.name" ||
				diagnostics[0].Severity != "error" || !strings.Contains(diagnostics[0].Message, "duplicate overlay name") {

				t.Fatalf("missing duplicate name diagnostic: %+v", diagnostics)
			}
		})
	}
}

func TestValidateStaticCatalogMalformedYAMLFile(t *testing.T) {
	for _, externalOnly := range []bool{false, true} {
		name := "layered"
		if externalOnly {
			name = "external only"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
				t.Fatal(err)
			}
			const source = "overlays/new-leaf.yaml"
			if err := os.WriteFile(filepath.Join(dir, source), []byte("kind: ["), 0o600); err != nil {
				t.Fatal(err)
			}
			var diagnostics []StaticDiagnostic
			var err error
			if externalOnly {
				diagnostics, err = ValidateStaticDirectory(t.Context(), dir)
			} else {
				diagnostics, err = ValidateStatic(t.Context(), "", dir)
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(diagnostics) != 1 || diagnostics[0].File != source || diagnostics[0].Severity != "error" ||
				!strings.Contains(diagnostics[0].Message, "yaml") {

				t.Fatalf("missing YAML source filename: %+v", diagnostics)
			}
		})
	}
}

func TestValidateStaticCatalog(t *testing.T) {
	diagnostics, err := ValidateStatic(t.Context(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("embedded catalog diagnostics: %+v", diagnostics)
	}
}

func TestValidateStaticInheritedProfileValues(t *testing.T) {
	t.Parallel()
	for _, collision := range []bool{false, true} {
		name := "valid"
		if collision {
			name = "leaf constraint collision"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
				t.Fatal(err)
			}
			const source = "overlays/a100-gke-cos-training.yaml"
			path := filepath.Join(dir, source)
			if collision {
				content, err := defaultEmbeddedProvider.ReadFile(t.Context(), source)
				if err != nil {
					t.Fatal(err)
				}
				content = []byte(strings.Replace(string(content), "  constraints:\n",
					"  constraints:\n    - name: K8s.gke-gpu-pools.gpu-driver-installation\n      value: Disabled\n", 1))
				if err := os.WriteFile(path, content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			modes := []struct {
				name     string
				validate func() ([]StaticDiagnostic, error)
				file     string
			}{
				{"file", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), path, dir) }, path},
				{"layered catalog", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), "", dir) }, source},
				{"external catalog", func() ([]StaticDiagnostic, error) { return ValidateStaticDirectory(t.Context(), dir) }, source},
			}
			for _, mode := range modes {
				t.Run(mode.name, func(t *testing.T) {
					diagnostics, err := mode.validate()
					if err != nil {
						t.Fatal(err)
					}
					if !collision {
						if len(diagnostics) != 0 {
							t.Fatalf("valid inherited profile rejected: %+v", diagnostics)
						}
						return
					}
					for _, diagnostic := range diagnostics {
						if diagnostic.File == mode.file && diagnostic.Field == "spec.profile.values.bundle-installer" &&
							strings.Contains(diagnostic.Message, "collides with the composed recipe") {

							return
						}
					}
					t.Fatalf("missing inherited profile collision: %+v", diagnostics)
				})
			}
		})
	}
}

func TestValidateStaticEvictsCriteriaRegistry(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
		t.Fatal(err)
	}
	modes := []struct {
		name     string
		validate func() ([]StaticDiagnostic, error)
	}{
		{"layered catalog", func() ([]StaticDiagnostic, error) { return ValidateStatic(t.Context(), "", dir) }},
		{"external catalog", func() ([]StaticDiagnostic, error) { return ValidateStaticDirectory(t.Context(), dir) }},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			diagnostics, err := mode.validate()
			if err != nil || len(diagnostics) != 0 {
				t.Fatalf("diagnostics=%+v err=%v", diagnostics, err)
			}
			criteriaRegistryCache.Range(func(key, _ any) bool {
				if provider, ok := key.(*LayeredDataProvider); ok && provider.externalDir == dir {
					t.Error("static validation retained its criteria registry cache entry")
				}
				return true
			})
		})
	}
}

func TestValidateStaticNewLeaf(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leaf.yaml")
	content := `kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: new-h100-eks-ubuntu-training
spec:
  base: h100-eks-training
  criteria:
    service: eks
    accelerator: h100
    os: ubuntu
    intent: training
  mixins: [os-ubuntu]
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(diagnostics) != 0 {
		t.Fatalf("new leaf diagnostics: %+v", diagnostics)
	}
}

func TestValidateStaticProfilePatch(t *testing.T) {
	valid := `spec: {profile: {values: {custom: {advertiser: external, componentRefs: [
  {name: gcp-driver-installer, overrides: {installer: {enabled: false}}},
  {name: gpu-operator, overrides: {devicePlugin: {enabled: false}}},
  {name: nvidia-dra-driver-gpu, overrides: {gpuResourcesEnabledOverride: false, resources: {gpus: {enabled: false}}}},
  {name: nvsentinel, optional: true, overrides: {labeler: {assumeDriverInstalled: true}}}]}}}}`
	tests := []struct {
		name, patch, wantDiagnostic string
	}{
		{name: "inherits default and existing values", patch: valid},
		{name: "cannot replace default", patch: "spec: {profile: {default: custom, values: {custom: {}}}}", wantDiagnostic: "not set default or description"},
		{name: "cannot redeclare value", patch: "spec: {profile: {values: {bundle-installer: {}}}}", wantDiagnostic: "already declares"},
		{name: "merged profile requires totality", patch: "spec: {profile: {values: {custom: {}}}}", wantDiagnostic: "union totality"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, map[string][]byte{
				RegistryFileName:        []byte(providertest.EmptyRegistryYAML),
				"overlays/gke-cos.yaml": []byte(withPatch(t, "gke-cos.yaml", tt.patch)),
			})
			path := filepath.Join(dir, "overlays", "gke-cos.yaml")
			diagnostics, err := ValidateStatic(t.Context(), path, dir)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantDiagnostic == "" {
				if len(diagnostics) != 0 {
					t.Fatalf("valid patch rejected: %+v", diagnostics)
				}
				return
			}
			for _, d := range diagnostics {
				if strings.Contains(d.Message, tt.wantDiagnostic) {
					return
				}
			}
			t.Fatalf("missing %q diagnostic: %+v", tt.wantDiagnostic, diagnostics)
		})
	}
}

func TestValidateStaticRejectsUnknownRegistryFields(t *testing.T) {
	for _, catalog := range []bool{false, true} {
		name := "file"
		if catalog {
			name = "catalog"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, RegistryFileName)
			content := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: example
    displayName: Example
    helm:
      defaultRepositroy: https://example.com/charts
      defaultChart: example/chart
      defaultVersion: 1.0.0
`
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			var diagnostics []StaticDiagnostic
			var err error
			if catalog {
				diagnostics, err = ValidateStaticDirectory(t.Context(), dir)
			} else {
				diagnostics, err = ValidateStatic(t.Context(), path, "")
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range diagnostics {
				if strings.Contains(d.Message, "field defaultRepositroy not found") {
					return
				}
			}
			t.Fatalf("unknown registry field accepted: %+v", diagnostics)
		})
	}
}

func TestValidateStaticRejectsUnsafeAssertFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.yaml")
	content := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: example
    displayName: Example
    healthCheck:
      assertFile: ../checks/nfd/health-check.yaml
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diagnostics {
		if d.Field == "components.healthCheck.assertFile" {
			return
		}
	}
	t.Fatalf("unsafe path was accepted: %+v", diagnostics)
}

func TestValidateStaticChecksNondefaultProfileRefs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profile.yaml")
	content := `apiVersion: aicr.run/v1beta2
kind: RecipeMetadata
metadata:
  name: profile-test
spec:
  profile:
    name: stack
    default: one
    values:
      one: {}
      two:
        componentRefs:
          - name: no-such-component
            overrides: {enabled: true}
`
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diagnostics {
		if d.Field == "spec.profile.values.two.componentRefs" {
			return
		}
	}
	t.Fatalf("unknown nondefault profile ref was accepted: %+v", diagnostics)
}

func TestValidateStaticRejectsMutatingHealthCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "registry.yaml")
	registry := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: example
    displayName: Example
    healthCheck:
      assertFile: check.yaml
`
	check := `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: example
spec:
  steps:
    - try:
        - delete:
            ref:
              apiVersion: v1
              kind: Pod
              name: example
`
	if err := os.WriteFile(path, []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "check.yaml"), []byte(check), 0600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), path, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range diagnostics {
		if d.Field == "components.healthCheck.assertFile" {
			return
		}
	}
	t.Fatalf("mutating health check was accepted: %+v", diagnostics)
}

func TestValidateStaticCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	diagnostics, err := ValidateStatic(ctx, "", "")
	if !stderrors.Is(err, context.Canceled) || len(diagnostics) != 0 {
		t.Fatalf("diagnostics=%+v err=%v", diagnostics, err)
	}
}

func TestValidateStaticCatalogReportsOverlayDiagnostics(t *testing.T) {
	dir := t.TempDir()
	registry, readErr := defaultEmbeddedProvider.ReadFile(t.Context(), RegistryFileName)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if err := os.WriteFile(filepath.Join(dir, RegistryFileName), registry, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "overlays"), 0o700); err != nil {
		t.Fatal(err)
	}
	overlay := `apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: invalid-static-validation-leaf
spec:
  base: h100-eks-training
  criteria:
    service: eks
    accelerator: h100
    os: ubuntu
    intent: training
  mixins: [os-ubuntu]
  componentRefs:
    - name: no-such-component
`
	if err := os.WriteFile(filepath.Join(dir, "overlays", "invalid.yaml"), []byte(overlay), 0o600); err != nil {
		t.Fatal(err)
	}
	diagnostics, err := ValidateStatic(t.Context(), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, diagnostic := range diagnostics {
		if diagnostic.Field == "spec.componentRefs" && strings.Contains(diagnostic.Message, "no-such-component") {
			return
		}
	}
	t.Fatalf("missing overlay component diagnostic: %+v", diagnostics)
}

func TestValidateStaticRejectsUnknownOverlayFields(t *testing.T) {
	for _, version := range []string{"aicr.run/v1beta1", "aicr.run/v1beta2"} {
		for _, catalog := range []bool{false, true} {
			name := version + "/file"
			if catalog {
				name = version + "/catalog"
			}
			t.Run(name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, "overlays", "typo.yaml")
				content := "apiVersion: " + version + "\nkind: RecipeMetadata\nmetadata:\n  name: typo\nspec:\n  mixin: [missing-mixin]\n"
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				var diagnostics []StaticDiagnostic
				var err error
				if catalog {
					diagnostics, err = ValidateStaticDirectory(t.Context(), dir)
				} else {
					diagnostics, err = ValidateStatic(t.Context(), path, "")
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range diagnostics {
					if strings.Contains(d.Message, "field mixin not found") {
						return
					}
				}
				t.Fatalf("unknown field accepted: %+v", diagnostics)
			})
		}
	}
}

func TestValidateStaticDirectoryDoesNotMaskDeletions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		removeFile      string
		removeComponent string
		wantDiagnostic  string
	}{
		{name: "complete catalog"},
		{name: "deleted parent", removeFile: "overlays/h100-eks-training.yaml", wantDiagnostic: "h100-eks-training"},
		{name: "deleted mixin", removeFile: "mixins/os-ubuntu.yaml", wantDiagnostic: "os-ubuntu"},
		{name: "deleted component", removeComponent: "gpu-operator", wantDiagnostic: "gpu-operator"},
		{name: "deleted assertion", removeFile: "checks/nfd/health-check.yaml", wantDiagnostic: "checks/nfd/health-check.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
				t.Fatal(err)
			}
			if tt.removeFile != "" {
				if err := os.Remove(filepath.Join(dir, tt.removeFile)); err != nil {
					t.Fatal(err)
				}
			}
			if tt.removeComponent != "" {
				path := filepath.Join(dir, RegistryFileName)
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var registry ComponentRegistry
				if decodeErr := yaml.Unmarshal(data, &registry); decodeErr != nil {
					t.Fatal(decodeErr)
				}
				var kept []ComponentConfig
				for _, comp := range registry.Components {
					if comp.Name != tt.removeComponent {
						kept = append(kept, comp)
					}
				}
				registry.Components = kept
				data, err = yaml.Marshal(registry)
				if err != nil {
					t.Fatal(err)
				}
				if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
					t.Fatal(writeErr)
				}
			}
			diagnostics, err := ValidateStaticDirectory(t.Context(), dir)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantDiagnostic == "" {
				if len(diagnostics) != 0 {
					t.Fatalf("complete catalog rejected: %+v", diagnostics)
				}
			} else {
				found := false
				for _, d := range diagnostics {
					found = found || strings.Contains(d.Message, tt.wantDiagnostic)
				}
				if !found {
					t.Fatalf("missing deletion diagnostic for %s: %+v", tt.wantDiagnostic, diagnostics)
				}
			}
			diagnostics, err = ValidateStatic(t.Context(), "", dir)
			if err != nil || len(diagnostics) != 0 {
				t.Fatalf("layered catalog changed behavior: diagnostics=%+v err=%v", diagnostics, err)
			}
		})
	}
}

// Standalone validation reports an overlay or mixin that names one renamed
// manifest by both paths, as loading the catalog and bundling do.
func TestValidateStaticRenamedManifestNamedTwice(t *testing.T) {
	const (
		earlier = "components/network-operator/manifests/nic-cluster-policy-nvke-vr200.yaml"
		current = "components/network-operator/manifests/nic-cluster-policy-nvke-vera-rubin-nvl72.yaml"
	)
	refs := func(files ...string) string {
		block := "  componentRefs:\n    - name: network-operator\n      manifestFiles:\n"
		for _, file := range files {
			block += "        - " + file + "\n"
		}
		return block
	}
	overlay := "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: site-nvke\nspec:\n  base: nvke\n" +
		"  criteria:\n    service: nvke\n    accelerator: h100\n    os: ubuntu\n    intent: training\n    platform: kubeflow\n"
	mixin := "kind: RecipeMixin\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: site-policy\nspec:\n"

	tests := []struct {
		name    string
		file    string
		content string
		twice   bool
	}{
		{"an overlay naming both paths", "overlays/site-nvke.yaml", overlay + refs(earlier, current), true},
		{"an overlay naming the current path", "overlays/site-nvke.yaml", overlay + refs(current), false},
		{"a mixin naming both paths", "mixins/site-policy.yaml", mixin + refs(current, "./"+earlier), true},
		{"a mixin naming the current path", "mixins/site-policy.yaml", mixin + refs(current), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), filepath.FromSlash(tt.file))
			if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			diagnostics, err := ValidateStatic(t.Context(), path, "")
			if err != nil {
				t.Fatalf("ValidateStatic: %v", err)
			}
			reported := false
			for _, d := range diagnostics {
				if strings.Contains(d.Message, earlier) && strings.Contains(d.Message, current) {
					reported = true
				}
			}
			if reported != tt.twice {
				t.Errorf("both paths reported = %v, want %v; diagnostics: %+v", reported, tt.twice, diagnostics)
			}
		})
	}
}

// TestValidateStaticMixinRequiredComponents covers requiredComponents in a
// mixin file and in a --data catalog: an empty, repeated or unknown name is
// an error, and a registry component is accepted.
func TestValidateStaticMixinRequiredComponents(t *testing.T) {
	t.Parallel()
	const header = "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: test-required\nspec:\n  requiredComponents:\n"
	tests := []struct{ name, list, want string }{
		{"empty name", "    - \"\"\n", "required component name is empty"},
		{"listed twice", "    - dynamo-platform\n    - dynamo-platform\n", `required component "dynamo-platform" is listed more than once`},
		{"unknown component", "    - no-such-component\n", `unknown component "no-such-component"`},
		{"registry component", "    - dynamo-platform\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "input.yaml")
			if err := os.WriteFile(path, []byte(header+tt.list), 0o600); err != nil {
				t.Fatal(err)
			}
			fileDiagnostics, err := ValidateStatic(t.Context(), path, "")
			if err != nil {
				t.Fatal(err)
			}

			dir := t.TempDir()
			registry, readErr := defaultEmbeddedProvider.ReadFile(t.Context(), RegistryFileName)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if err = os.WriteFile(filepath.Join(dir, RegistryFileName), registry, 0o600); err != nil {
				t.Fatal(err)
			}
			if err = os.Mkdir(filepath.Join(dir, "mixins"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, "mixins", "test-required.yaml"), []byte(header+tt.list), 0o600); err != nil {
				t.Fatal(err)
			}
			catalogDiagnostics, err := ValidateStatic(t.Context(), "", dir)
			if err != nil {
				t.Fatal(err)
			}

			for source, diagnostics := range map[string][]StaticDiagnostic{"file": fileDiagnostics, "catalog": catalogDiagnostics} {
				var found []string
				for _, d := range diagnostics {
					if d.Field == "spec.requiredComponents" {
						found = append(found, d.Message)
					}
				}
				if tt.want == "" {
					if len(found) != 0 {
						t.Errorf("%s: requiredComponents diagnostics = %q, want none", source, found)
					}
					continue
				}
				if len(found) != 1 || !strings.Contains(found[0], tt.want) {
					t.Errorf("%s: requiredComponents diagnostics = %q, want one containing %q", source, found, tt.want)
				}
			}
		})
	}
}

func TestValidateStaticReportsScaleContract(t *testing.T) {
	tests := []struct {
		name       string
		validation string
		want       string
	}{
		{"duplicate check", "    scale:\n      checks: [a, a]\n", "more than once"},
		{"extra field", "    scale:\n      checks: [a]\n      timeout: 5m\n", "field timeout not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.CopyFS(dir, GetEmbeddedFS()); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "overlays", "scale-typo.yaml")
			content := "apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: scale-typo\nspec:\n  componentRefs: []\n  validation:\n" + tt.validation
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			diagnostics, err := ValidateStatic(t.Context(), path, "")
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range diagnostics {
				if strings.Contains(d.Message, tt.want) {
					return
				}
			}
			t.Fatalf("no diagnostic containing %q: %+v", tt.want, diagnostics)
		})
	}
}
