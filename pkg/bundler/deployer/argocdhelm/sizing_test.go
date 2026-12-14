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

package argocdhelm

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/component"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// Fixture rows only; real tiers are validated empirically, not in unit tests.
func sizingFixtureGenerator(nodeCount int) *Generator {
	rr := newRecipeResult("v1.0.0", []recipe.ComponentRef{
		{
			Name:      "gpu-operator",
			Namespace: "gpu-operator",
			Chart:     "gpu-operator",
			Version:   "v25.3.3",
			Type:      recipe.ComponentTypeHelm,
			Source:    "https://helm.ngc.nvidia.com/nvidia",
		},
		{
			Name:      "cert-manager",
			Namespace: "cert-manager",
			Chart:     "cert-manager",
			Version:   "v1.20.2",
			Type:      recipe.ComponentTypeHelm,
			Source:    "https://charts.jetstack.io",
		},
	})
	rr.DeploymentOrder = []string{"cert-manager", "gpu-operator"}
	return &Generator{
		RecipeResult: rr,
		ComponentValues: map[string]map[string]any{
			"gpu-operator": {"operator": map[string]any{"resources": map[string]any{
				"requests": map[string]any{"memory": "300Mi"},
				"limits":   map[string]any{"memory": "8Gi"},
			}}},
			"cert-manager": {"replicaCount": 1},
		},
		Version: "v0.0.0-golden",
		SizingRows: map[string][]SizingRow{
			"gpu-operator": {
				{MaxNodes: 250, Values: map[string]any{"operator": map[string]any{"resources": map[string]any{
					"requests": map[string]any{"memory": "256Mi"},
					"limits":   map[string]any{"memory": "768Mi"},
				}}}},
				{MaxNodes: 450, Values: map[string]any{}},
				{MaxNodes: 700, Values: map[string]any{"operator": map[string]any{"resources": map[string]any{
					"limits": map[string]any{"memory": "1Gi"},
				}}}},
			},
		},
		SizingNodeCount: nodeCount,
	}
}

// TestBundleGolden_Sizing freezes a sized child Application: the row
// selector, the merge order and both annotations. cert-manager has no rows
// and must render exactly as an unsized child.
//
//	go test ./pkg/bundler/deployer/argocdhelm/... -run TestBundleGolden -args -update
func TestBundleGolden_Sizing(t *testing.T) {
	outputDir := t.TempDir()
	if _, err := sizingFixtureGenerator(0).Generate(context.Background(), outputDir); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	for _, rel := range []string{
		"values.yaml",
		"values.schema.json",
		"templates/gpu-operator.yaml",
		"templates/cert-manager.yaml",
		"static/gpu-operator.yaml",
		"sizing/gpu-operator.yaml",
	} {
		assertGolden(t, outputDir, "testdata/sizing", rel)
	}
	if _, err := os.Stat(filepath.Join(outputDir, sizingDir, "cert-manager.yaml")); !os.IsNotExist(err) {
		t.Errorf("cert-manager has no rows but has a sizing file (stat err %v)", err)
	}
}

// TestGenerate_SizesOnlyThePrimaryApplication fails when a sized component's
// -pre, -post or -readiness Application is treated as sized: those are
// path-based, which sizing rejects.
func TestGenerate_SizesOnlyThePrimaryApplication(t *testing.T) {
	g := sizingFixtureGenerator(200)
	g.RepoURL = "https://github.com/example/repo.git"
	manifest := func(name string) map[string]map[string][]byte {
		return map[string]map[string][]byte{"gpu-operator": {
			"components/gpu-operator/manifests/" + name + ".yaml": []byte(
				"apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: " + name + "\n"),
		}}
	}
	g.ComponentPreManifests = manifest("pre")
	g.ComponentPostManifests = manifest("post")
	g.ComponentReadiness = map[string]map[string][]byte{"gpu-operator": {"readiness.yaml": readinessGateManifest(t)}}

	outputDir := t.TempDir()
	if _, err := g.Generate(context.Background(), outputDir); err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	for name, wantSized := range map[string]bool{
		"gpu-operator":           true,
		"gpu-operator-pre":       false,
		"gpu-operator-post":      false,
		"gpu-operator-readiness": false,
	} {
		tmpl, err := os.ReadFile(filepath.Join(outputDir, "templates", name+".yaml"))
		if err != nil {
			t.Fatalf("read %s template: %v", name, err)
		}
		if got := strings.Contains(string(tmpl), annotationSizingNodeCount); got != wantSized {
			t.Errorf("%s template carries the sizing annotation = %v, want %v", name, got, wantSized)
		}
	}
}

func TestHelmTemplate_Sizing(t *testing.T) {
	helmtest.RequireBinary(t)

	tests := []struct {
		name         string
		bundleNodes  int
		unsized      bool
		args         []string
		valuesFile   string
		wantReq      string
		wantLim      string
		wantCount    string
		wantTier     string
		wantErrMatch string
	}{
		{name: "no count keeps static values", wantReq: "300Mi", wantLim: "8Gi", wantCount: "0"},
		{name: "count in the lowest row", args: []string{"--set", "deployer.sizing.nodeCount=200"},
			wantReq: "256Mi", wantLim: "768Mi", wantCount: "200", wantTier: "250"},
		{name: "count on a bound", args: []string{"--set", "deployer.sizing.nodeCount=250"},
			wantReq: "256Mi", wantLim: "768Mi", wantCount: "250", wantTier: "250"},
		{name: "row that changes nothing", args: []string{"--set", "deployer.sizing.nodeCount=300"},
			wantReq: "300Mi", wantLim: "8Gi", wantCount: "300"},
		{name: "count in a higher row", args: []string{"--set", "deployer.sizing.nodeCount=500"},
			wantReq: "300Mi", wantLim: "1Gi", wantCount: "500", wantTier: "700"},
		{name: "count above every row", args: []string{"--set", "deployer.sizing.nodeCount=2500"},
			wantReq: "300Mi", wantLim: "8Gi", wantCount: "2500"},
		{name: "count from a values file", valuesFile: "deployer:\n  sizing:\n    nodeCount: 200\n",
			wantReq: "256Mi", wantLim: "768Mi", wantCount: "200", wantTier: "250"},
		{name: "bundle count is the default", bundleNodes: 500,
			wantReq: "300Mi", wantLim: "1Gi", wantCount: "500", wantTier: "700"},
		{name: "install count replaces the bundle count", bundleNodes: 500, args: []string{"--set", "deployer.sizing.nodeCount=0"},
			wantReq: "300Mi", wantLim: "8Gi", wantCount: "0"},
		{name: "root-chart value beats the row",
			args:    []string{"--set", "deployer.sizing.nodeCount=200", "--set", "gpuoperator.operator.resources.limits.memory=4Gi"},
			wantReq: "256Mi", wantLim: "4Gi", wantCount: "200", wantTier: "250"},
		{name: "negative count fails", args: []string{"--set", "deployer.sizing.nodeCount=-1"}, wantErrMatch: "minimum: got -1"},
		{name: "fractional count fails", valuesFile: "deployer:\n  sizing:\n    nodeCount: 250.5\n", wantErrMatch: "want integer"},
		{name: "negative count fails with the schema skipped", args: []string{"--skip-schema-validation", "--set", "deployer.sizing.nodeCount=-1"},
			wantErrMatch: "must be a whole number"},
		{name: "fractional count fails with the schema skipped", args: []string{"--skip-schema-validation"},
			valuesFile: "deployer:\n  sizing:\n    nodeCount: 250.5\n", wantErrMatch: "must be a whole number"},
		// int64 would turn each of these into a number the guard accepts.
		{name: "boolean count fails with the schema skipped", args: []string{"--skip-schema-validation", "--set", "deployer.sizing.nodeCount=true"},
			wantErrMatch: "got true (bool)"},
		{name: "false count fails with the schema skipped", args: []string{"--skip-schema-validation", "--set", "deployer.sizing.nodeCount=false"},
			wantErrMatch: "got false (bool)"},
		{name: "string count fails with the schema skipped", args: []string{"--skip-schema-validation", "--set-string", "deployer.sizing.nodeCount=200"},
			wantErrMatch: "got 200 (string)"},
		{name: "null count is no count", bundleNodes: 500, args: []string{"--set", "deployer.sizing.nodeCount=null"},
			wantReq: "300Mi", wantLim: "8Gi", wantCount: "0"},
		// A bundle with no sized component still carries the count.
		{name: "unsized bundle: valid count renders", unsized: true, args: []string{"--set", "deployer.sizing.nodeCount=200"}},
		{name: "unsized bundle: negative count fails with the schema skipped", unsized: true,
			args: []string{"--skip-schema-validation", "--set", "deployer.sizing.nodeCount=-1"}, wantErrMatch: "must be a whole number"},
		{name: "unsized bundle: fractional count fails with the schema skipped", unsized: true, args: []string{"--skip-schema-validation"},
			valuesFile: "deployer:\n  sizing:\n    nodeCount: 250.5\n", wantErrMatch: "must be a whole number"},
		{name: "unsized bundle: boolean count fails with the schema skipped", unsized: true,
			args: []string{"--skip-schema-validation", "--set", "deployer.sizing.nodeCount=true"}, wantErrMatch: "got true (bool)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			outputDir := t.TempDir()
			g := sizingFixtureGenerator(tt.bundleNodes)
			if tt.unsized {
				g.SizingRows = nil
			}
			if _, err := g.Generate(context.Background(), outputDir); err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			args := append([]string{"template", "test-release", outputDir, "--set", "repoURL=oci://example.test/org"}, tt.args...)
			if tt.valuesFile != "" {
				path := filepath.Join(t.TempDir(), "values.yaml")
				if err := os.WriteFile(path, []byte(tt.valuesFile), 0o600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "-f", path)
			}
			cmdCtx, cancel := context.WithTimeout(context.Background(), helmTemplateTimeout)
			defer cancel()
			out, err := exec.CommandContext(cmdCtx, "helm", args...).CombinedOutput() //nolint:gosec // controlled args
			if tt.wantErrMatch != "" {
				if err == nil || !strings.Contains(string(out), tt.wantErrMatch) {
					t.Fatalf("helm template err = %v, want a failure naming %q:\n%s", err, tt.wantErrMatch, out)
				}
				return
			}
			if err != nil {
				t.Fatalf("helm template failed: %v\n%s", err, out)
			}
			if tt.unsized {
				for _, name := range []string{"gpu-operator", "cert-manager"} {
					annotations := mapAt(t, renderedApplication(t, out, name), "metadata", "annotations")
					if _, ok := annotations[annotationSizingNodeCount]; ok {
						t.Errorf("unsized %s child carries a sizing annotation", name)
					}
				}
				return
			}

			app := renderedApplication(t, out, "gpu-operator")
			annotations := mapAt(t, app, "metadata", "annotations")
			if got := annotations[annotationSizingNodeCount]; got != tt.wantCount {
				t.Errorf("%s = %v, want %q", annotationSizingNodeCount, got, tt.wantCount)
			}
			gotTier, hasTier := annotations[annotationSizingTier]
			if (tt.wantTier == "") == hasTier || (hasTier && gotTier != tt.wantTier) {
				t.Errorf("%s = %v (present %v), want %q", annotationSizingTier, gotTier, hasTier, tt.wantTier)
			}
			var values map[string]any
			valuesText, _ := mapAt(t, app, "spec", "source", "helm")["values"].(string)
			if err := yaml.Unmarshal([]byte(valuesText), &values); err != nil {
				t.Fatalf("child values: %v", err)
			}
			gotReq, _ := component.GetValueByPath(values, "operator.resources.requests.memory")
			gotLim, _ := component.GetValueByPath(values, "operator.resources.limits.memory")
			if gotReq != tt.wantReq || gotLim != tt.wantLim {
				t.Errorf("rendered %v/%v, want %s/%s", gotReq, gotLim, tt.wantReq, tt.wantLim)
			}

			unsized := mapAt(t, renderedApplication(t, out, "cert-manager"), "metadata", "annotations")
			if _, ok := unsized[annotationSizingNodeCount]; ok {
				t.Error("unsized cert-manager child carries a sizing annotation")
			}
		})
	}
}

func TestValidateSizing(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*Generator)
		wantCode errors.ErrorCode
	}{
		{name: "valid", mutate: func(*Generator) {}},
		{name: "negative default count", mutate: func(g *Generator) { g.SizingNodeCount = -1 },
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "rows for an unknown component", mutate: func(g *Generator) {
			g.SizingRows["missing"] = []SizingRow{{MaxNodes: 1}}
		}, wantCode: errors.ErrCodeInternal},
		{name: "rows for a local chart", mutate: func(g *Generator) {
			g.RecipeResult.ComponentRefs[0].Source = ""
		}, wantCode: errors.ErrCodeInternal},
		{name: "rows with vendored charts", mutate: func(g *Generator) { g.VendorCharts = true },
			wantCode: errors.ErrCodeInternal},
		{name: "rows out of order", mutate: func(g *Generator) {
			rows := g.SizingRows["gpu-operator"]
			rows[1].MaxNodes = 100
		}, wantCode: errors.ErrCodeInternal},
		{name: "first row without a positive bound", mutate: func(g *Generator) {
			g.SizingRows["gpu-operator"][0].MaxNodes = 0
		}, wantCode: errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := sizingFixtureGenerator(0)
			tt.mutate(g)
			err := g.validateSizing()
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("validateSizing() error = %v", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
		})
	}
}

func TestTransformApplicationRejectsSizedPathBasedApplication(t *testing.T) {
	srcDir, templatesDir := t.TempDir(), t.TempDir()
	const folderName, componentName = "001-local", "local"
	if err := os.MkdirAll(filepath.Join(srcDir, folderName), 0o755); err != nil {
		t.Fatal(err)
	}
	app := "apiVersion: argoproj.io/v1alpha1\nkind: Application\nmetadata:\n  name: local\nspec:\n" +
		"  destination:\n    namespace: argocd\n    server: https://kubernetes.default.svc\n" +
		"  source:\n    repoURL: https://example.test/repository\n    path: 001-local\n    targetRevision: main\n"
	if err := os.WriteFile(filepath.Join(srcDir, folderName, "application.yaml"), []byte(app), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := transformApplication(srcDir, templatesDir, folderName, componentName, "local", nil, true)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	if !strings.Contains(err.Error(), "path-based Application") {
		t.Errorf("error = %v, want the path-based rejection", err)
	}
	if _, _, err := transformApplication(srcDir, templatesDir, folderName, componentName, "local", nil, false); err != nil {
		t.Errorf("unsized transformApplication() error = %v", err)
	}
}

func TestRenderSizingTierAnnotationRequiresOnePlaceholder(t *testing.T) {
	line := annotationSizingTier + ": " + tierSentinel + "\n"
	for _, in := range []string{"metadata: {}\n", line + line} {
		if _, err := renderSizingTierAnnotation([]byte(in)); err == nil {
			t.Errorf("renderSizingTierAnnotation(%q) error = nil, want one", in)
		}
	}
}

// renderedApplication returns the rendered child Application for component.
func renderedApplication(t *testing.T, out []byte, componentName string) map[string]any {
	t.Helper()
	dec := yaml.NewDecoder(bytes.NewReader(out))
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		if doc["kind"] != "Application" {
			continue
		}
		if name, _ := mapAt(t, doc, "metadata")["name"].(string); name == componentName {
			return doc
		}
	}
	t.Fatalf("no rendered Application %q in:\n%s", componentName, out)
	return nil
}

func mapAt(t *testing.T, m map[string]any, keys ...string) map[string]any {
	t.Helper()
	for _, k := range keys {
		next, ok := m[k].(map[string]any)
		if !ok {
			return map[string]any{}
		}
		m = next
	}
	return m
}

func TestReadmeDocumentsSizingOnlyWhenSized(t *testing.T) {
	for _, tt := range []struct {
		name string
		rows bool
	}{{"sized", true}, {"unsized", false}} {
		t.Run(tt.name, func(t *testing.T) {
			g := sizingFixtureGenerator(300)
			if !tt.rows {
				g.SizingRows = nil
			}
			outputDir := t.TempDir()
			if _, err := g.Generate(context.Background(), outputDir); err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			readme, err := os.ReadFile(filepath.Join(outputDir, "README.md"))
			if err != nil {
				t.Fatal(err)
			}
			has := strings.Contains(string(readme), "## Memory Sizing")
			if has != tt.rows {
				t.Errorf("README has a Memory Sizing section = %v, want %v", has, tt.rows)
			}
			if tt.rows && !strings.Contains(string(readme), "here 300") {
				t.Error("README does not name the bundle's default count")
			}
			if tt.rows && !strings.Contains(string(readme), "--set deployer.sizing.nodeCount=") {
				t.Error("README does not show how to set deployer.sizing.nodeCount")
			}
		})
	}
}

// TestGenerateRejectsNonDirectorySizingPath fails when a stale rows file is
// removed before the sizing path is checked: cert-manager has no rows, and
// comes first so no component with rows checks the path ahead of it.
func TestGenerateRejectsNonDirectorySizingPath(t *testing.T) {
	unsizedFirst := func() *Generator {
		g := sizingFixtureGenerator(300)
		refs := g.RecipeResult.ComponentRefs
		refs[0], refs[1] = refs[1], refs[0]
		return g
	}
	t.Run("regular file", func(t *testing.T) {
		outputDir := t.TempDir()
		sizingPath := filepath.Join(outputDir, "sizing")
		if err := os.WriteFile(sizingPath, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := unsizedFirst().Generate(context.Background(), outputDir)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if got, readErr := os.ReadFile(sizingPath); readErr != nil || string(got) != "keep" {
			t.Errorf("file at the sizing path = %q, %v; want it untouched", got, readErr)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		outputDir := t.TempDir()
		target := t.TempDir()
		outside := filepath.Join(target, "cert-manager.yaml")
		if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(outputDir, "sizing")); err != nil {
			t.Skipf("symlinks unsupported here: %v", err)
		}
		_, err := unsizedFirst().Generate(context.Background(), outputDir)
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != "keep" {
			t.Errorf("file behind the symlink = %q, %v; want it untouched", got, readErr)
		}
	})
}

// TestGenerateRejectsNegativeSizingCount fails when Generate stops calling
// validateSizing.
func TestGenerateRejectsNegativeSizingCount(t *testing.T) {
	_, err := sizingFixtureGenerator(-1).Generate(context.Background(), t.TempDir())
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

// TestGenerateLeavesSizingNamesToComponents fails when sizing takes a root
// values key or a static values path a component can hold: one component
// here is keyed "sizing", another is named after a sized one plus "-sizing".
func TestGenerateLeavesSizingNamesToComponents(t *testing.T) {
	ref := func(name string) recipe.ComponentRef {
		return recipe.ComponentRef{Name: name, Namespace: name, Chart: name, Version: "v1.0.0",
			Type: recipe.ComponentTypeHelm, Source: "https://charts.example.com"}
	}
	entry := func(name, key string) string {
		return `  - name: ` + name + `
    displayName: ` + name + `
    class: ops
    valueOverrideKeys: [` + key + `]
    helm:
      defaultRepository: https://charts.example.com
      defaultChart: example/` + name + `
      defaultVersion: v1.0.0
`
	}
	registryYAML := "apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
		entry("foo-sizing", "sizing") + entry("foo", "foo")
	dataDir := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(registryYAML)})
	layered, err := recipe.NewLayeredDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: dataDir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	rr := newRecipeResult("v1.0.0", []recipe.ComponentRef{ref("foo-sizing"), ref("foo")})
	rr.DeploymentOrder = []string{"foo-sizing", "foo"}
	rr.BindDataProvider(layered)
	g := &Generator{
		RecipeResult: rr,
		ComponentValues: map[string]map[string]any{
			"foo-sizing": {"replicaCount": 2},
			"foo":        {"replicaCount": 1},
		},
		Version:         "v0.0.0-test",
		SizingNodeCount: 200,
		SizingRows: map[string][]SizingRow{"foo": {{MaxNodes: 250, Values: map[string]any{
			"resources": map[string]any{"limits": map[string]any{"memory": "768Mi"}},
		}}}},
	}
	outputDir := t.TempDir()
	out, err := g.Generate(context.Background(), outputDir)
	if err != nil {
		t.Fatalf("Generate() error = %v", err)
	}
	static := filepath.Join(outputDir, "static", "foo-sizing.yaml")
	data, err := os.ReadFile(static)
	if err != nil {
		t.Fatalf("static values of foo-sizing: %v", err)
	}
	if !strings.Contains(string(data), "replicaCount: 2") {
		t.Errorf("%s does not hold foo-sizing's values:\n%s", static, data)
	}
	rows := filepath.Join(outputDir, sizingDir, "foo.yaml")
	for _, f := range []string{static, rows} {
		if !slices.Contains(out.Files, f) {
			t.Errorf("output does not list %s", f)
		}
	}
	root, err := os.ReadFile(filepath.Join(outputDir, "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Deployer struct {
			Sizing struct {
				NodeCount int `yaml:"nodeCount"`
			} `yaml:"sizing"`
		} `yaml:"deployer"`
	}
	if err := yaml.Unmarshal(root, &values); err != nil {
		t.Fatal(err)
	}
	if values.Deployer.Sizing.NodeCount != 200 {
		t.Errorf("deployer.sizing.nodeCount = %d, want 200", values.Deployer.Sizing.NodeCount)
	}
}

// TestGenerateRemovesStaleSizingRows fails when a regeneration into the same
// directory keeps a sizing file the new run did not write.
func TestGenerateRemovesStaleSizingRows(t *testing.T) {
	outputDir := t.TempDir()
	if _, err := sizingFixtureGenerator(0).Generate(context.Background(), outputDir); err != nil {
		t.Fatalf("first Generate() error = %v", err)
	}
	stale := filepath.Join(outputDir, sizingDir, "gpu-operator.yaml")
	if _, err := os.Stat(stale); err != nil {
		t.Fatalf("first run did not write %s: %v", stale, err)
	}
	g := sizingFixtureGenerator(0)
	g.SizingRows = nil
	out, err := g.Generate(context.Background(), outputDir)
	if err != nil {
		t.Fatalf("second Generate() error = %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("%s still present after a run with no sizing rows (stat error = %v)", stale, err)
	}
	for _, f := range out.Files {
		if f == stale {
			t.Errorf("output lists %s", stale)
		}
	}
	if _, err := os.Stat(filepath.Dir(stale)); !os.IsNotExist(err) {
		t.Errorf("empty %s directory left behind (stat error = %v)", sizingDir, err)
	}
}

// TestRootValuesDocumentSizingOnlyWhenSized fails when the root values.yaml
// documents deployer.sizing.nodeCount for a bundle where nothing reads it.
func TestRootValuesDocumentSizingOnlyWhenSized(t *testing.T) {
	for _, tt := range []struct {
		name  string
		sized bool
	}{{"sized", true}, {"not sized", false}} {
		t.Run(tt.name, func(t *testing.T) {
			g := sizingFixtureGenerator(0)
			if !tt.sized {
				g.SizingRows = nil
			}
			outputDir := t.TempDir()
			if _, err := g.Generate(context.Background(), outputDir); err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			data, err := os.ReadFile(filepath.Join(outputDir, "values.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(data), "#   deployer.sizing.nodeCount"); got != tt.sized {
				t.Errorf("values.yaml documents deployer.sizing.nodeCount = %v, want %v", got, tt.sized)
			}
			if !strings.Contains(string(data), "deployer.cascadeDelete is intentionally NOT") {
				t.Error("values.yaml lost the header text after the sizing paragraph")
			}
		})
	}
}
