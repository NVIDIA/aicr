// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe/providertest"
	"github.com/urfave/cli/v3"
)

const outputInsideDataWarning = "output path is inside the --data directory"

// captureWarnings returns the warnings logged until the test ends.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// warnedOutputs returns the output path of each inside-the-catalog warning.
func warnedOutputs(t *testing.T, logs *bytes.Buffer) []string {
	t.Helper()
	var outputs []string
	for line := range strings.SplitSeq(logs.String(), "\n") {
		if !strings.Contains(line, outputInsideDataWarning) {
			continue
		}
		_, rest, found := strings.Cut(line, " output=")
		if !found {
			t.Fatalf("warning without an output attribute: %s", line)
		}
		output, _, found := strings.Cut(rest, " dataDir=")
		if !found {
			t.Fatalf("warning without a dataDir attribute: %s", line)
		}
		outputs = append(outputs, strings.Trim(output, `"`))
	}
	return outputs
}

func emptyCatalogDir(t *testing.T) string {
	t.Helper()
	return providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
}

func TestCheckOutputPaths(t *testing.T) {
	dir := emptyCatalogDir(t)
	client, err := aicr.NewClientContext(t.Context(), aicr.WithRecipeSource(aicr.FilesystemSource(dir)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	inside := filepath.Join(dir, "recipe.yaml")
	outside := filepath.Join(t.TempDir(), "recipe.yaml")

	tests := []struct {
		name  string
		paths []string
		want  []string
	}{
		{"a file inside", []string{inside}, []string{inside}},
		{"a file outside", []string{outside}, nil},
		{"every path is checked", []string{outside, inside, dir}, []string{inside, dir}},
		{"an empty path is not an output", []string{""}, nil},
		{"a file named -", []string{"-"}, []string{"-"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// With the working directory inside the catalog, a relative
			// name such as "-" is a file in it.
			t.Chdir(dir)
			logs := captureWarnings(t)
			if err := checkOutputPaths(client, tt.paths...); err != nil {
				t.Fatalf("checkOutputPaths(%q) = %v, want nil through v1.x", tt.paths, err)
			}
			if got := warnedOutputs(t, logs); !slices.Equal(got, tt.want) {
				t.Fatalf("warned outputs = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSerializerOutputPath(t *testing.T) {
	tests := []struct {
		name        string
		destination string
		want        string
	}{
		{"a file", "out/recipe.yaml", "out/recipe.yaml"},
		{"surrounding space is trimmed", " out/recipe.yaml ", "out/recipe.yaml"},
		{"not set", "", ""},
		{"standard output", "-", ""},
		{"standard output with space", " - ", ""},
		{"a ConfigMap", "cm://gpu-operator/aicr-recipe", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := serializerOutputPath(tt.destination); got != tt.want {
				t.Errorf("serializerOutputPath(%q) = %q, want %q", tt.destination, got, tt.want)
			}
		})
	}
}

// TestDataCommandsCheckOutputPaths pins that each command taking --data
// checks the files it writes itself. The bundle directory and the evidence
// directories are checked by the Client methods that write them.
func TestDataCommandsCheckOutputPaths(t *testing.T) {
	t.Run("recipe --output", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		output := filepath.Join(dir, "recipe.yaml")
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeCmd()}}
		if err := cmd.Run(t.Context(), []string{"aicr", "recipe", "--data", dir, "--service", "eks", "--output", output}); err != nil {
			t.Fatalf("recipe: %v; want the file written through v1.x", err)
		}
		if _, err := os.Stat(output); err != nil {
			t.Fatalf("recipe output not written: %v", err)
		}
		if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != output {
			t.Fatalf("warned outputs = %q, want %q", got, output)
		}
	})

	t.Run("mirror list --output", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		output := filepath.Join(dir, "mirror.yaml")
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{mirrorCmd()}}
		// The recipe does not exist: the check precedes loading it.
		_ = cmd.Run(t.Context(), []string{"aicr", "mirror", "list", "--data", dir,
			"--recipe", filepath.Join(t.TempDir(), "absent.yaml"), "--output", output})
		if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != output {
			t.Fatalf("warned outputs = %q, want %q", got, output)
		}
	})

	t.Run("mirror list --output names a file -", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		t.Chdir(dir)
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{mirrorCmd()}}
		// mirror list creates the file it is given, whatever its name.
		_ = cmd.Run(t.Context(), []string{"aicr", "mirror", "list", "--data", dir,
			"--recipe", filepath.Join(t.TempDir(), "absent.yaml"), "--output", "-"})
		if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != "-" {
			t.Fatalf("warned outputs = %q, want %q", got, "-")
		}
	})

	t.Run("recipe to standard output", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		t.Chdir(dir)
		logs := captureWarnings(t)
		var stdout bytes.Buffer
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeCmd()}, Writer: &stdout}
		if err := cmd.Run(t.Context(), []string{"aicr", "recipe", "--data", dir, "--service", "eks", "--output", "-"}); err != nil {
			t.Fatalf("recipe: %v", err)
		}
		if got := warnedOutputs(t, logs); len(got) != 0 {
			t.Fatalf("warned outputs = %q, want none for standard output", got)
		}
	})

	t.Run("validate --output", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		output := filepath.Join(dir, "results.json")
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}
		// The recipe does not exist: the check precedes loading it.
		_ = cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir, "--no-cluster",
			"--recipe", filepath.Join(t.TempDir(), "absent.yaml"),
			"--snapshot", filepath.Join(t.TempDir(), "absent.yaml"), "--output", output})
		if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != output {
			t.Fatalf("warned outputs = %q, want %q", got, output)
		}
	})

	t.Run("validate to standard output", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		t.Chdir(dir)
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}
		err := cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir, "--no-cluster",
			"--recipe", filepath.Join(t.TempDir(), "absent.yaml"),
			"--snapshot", filepath.Join(t.TempDir(), "absent.yaml"), "--output", "-"})
		// The absent recipe is read after the check, so this error shows
		// the command got past it.
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		if got := warnedOutputs(t, logs); len(got) != 0 {
			t.Fatalf("warned outputs = %q, want none for standard output", got)
		}
	})

	t.Run("validate --image-refs", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(emptyCatalogDir(t))
		if err != nil {
			t.Fatal(err)
		}
		refs := filepath.Join(dir, "refs.txt")
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}
		// --image-refs needs a pushed evidence bundle; the absent recipe
		// stops the run before any cluster work. Its writer makes the path
		// absolute, so this spelling collapses to refs.
		_ = cmd.Run(t.Context(), []string{"aicr", "validate", "--data", dir,
			"--recipe", filepath.Join(t.TempDir(), "absent.yaml"),
			"--emit-attestation", t.TempDir(), "--push", "oci://registry.example.com/team/evidence",
			"--image-refs", filepath.Dir(dir) + "/missing/../" + filepath.Base(dir) + "/refs.txt"})
		if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != refs {
			t.Fatalf("warned outputs = %q, want %q", got, refs)
		}
	})

	t.Run("bundle OCI layout and --image-refs", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		layout := filepath.Join(dir, "layout")
		refs := filepath.Join(dir, "refs.txt")
		logs := captureWarnings(t)
		if err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(),
			"--data", dir, "--recipe", layoutTestRecipe(t), "--deployer", "helm",
			"--output", oci.LayoutScheme+layout+":"+layoutTestTag, "--image-refs", refs); err != nil {
			t.Fatalf("bundle: %v; want the layout written through v1.x", err)
		}
		if got := warnedOutputs(t, logs); len(got) != 2 || got[0] != refs || got[1] != layout {
			t.Fatalf("warned outputs = %q, want %q", got, []string{refs, layout})
		}
		for _, path := range []string{refs, filepath.Join(layout, "index.json")} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("bundle output not written: %v", err)
			}
		}
	})

	// The layout and --image-refs writers make their path absolute, which
	// applies ".." by name, so a missing segment before ".." collapses.
	t.Run("bundle paths that collapse into the directory", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(emptyCatalogDir(t))
		if err != nil {
			t.Fatal(err)
		}
		collapsing := filepath.Dir(dir) + "/missing/../" + filepath.Base(dir) + "/"
		logs := captureWarnings(t)
		if err := runBundleInWorkDir(t, realTempDir(t), defaultBundleCommandDependencies(),
			"--data", dir, "--recipe", layoutTestRecipe(t), "--deployer", "helm",
			"--output", oci.LayoutScheme+collapsing+"layout:"+layoutTestTag, "--image-refs", collapsing+"refs.txt"); err != nil {
			t.Fatalf("bundle: %v; want the layout written through v1.x", err)
		}
		refs, layout := filepath.Join(dir, "refs.txt"), filepath.Join(dir, "layout")
		if got := warnedOutputs(t, logs); len(got) != 2 || got[0] != refs || got[1] != layout {
			t.Fatalf("warned outputs = %q, want %q", got, []string{refs, layout})
		}
		for _, path := range []string{refs, filepath.Join(layout, "index.json")} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("bundle output not written inside the directory: %v", err)
			}
		}
	})

	// mirror list creates the file it is given, and the filesystem cannot
	// resolve ".." below a missing directory, so the path is not one inside
	// the catalog. The absent recipe stops the run before the write.
	t.Run("mirror list path the filesystem cannot resolve", func(t *testing.T) {
		dir := emptyCatalogDir(t)
		logs := captureWarnings(t)
		cmd := &cli.Command{Name: "aicr", Commands: []*cli.Command{mirrorCmd()}}
		err := cmd.Run(t.Context(), []string{"aicr", "mirror", "list", "--data", dir,
			"--recipe", filepath.Join(t.TempDir(), "absent.yaml"),
			"--output", filepath.Dir(dir) + "/missing/../" + filepath.Base(dir) + "/mirror.yaml"})
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		if got := warnedOutputs(t, logs); len(got) != 0 {
			t.Fatalf("warned outputs = %q, want none", got)
		}
	})

	t.Run("bundle OCI staging directory", func(t *testing.T) {
		dir, err := filepath.EvalSymlinks(emptyCatalogDir(t))
		if err != nil {
			t.Fatal(err)
		}
		// An OCI output stages the bundle in <working directory>/bundle.
		logs := captureWarnings(t)
		if err := runBundleInWorkDir(t, dir, defaultBundleCommandDependencies(),
			"--data", dir, "--recipe", layoutTestRecipe(t), "--deployer", "helm",
			"--output", oci.LayoutScheme+filepath.Join(realTempDir(t), "layout")+":"+layoutTestTag); err != nil {
			t.Fatalf("bundle: %v; want the layout written through v1.x", err)
		}
		staging := filepath.Join(dir, "bundle")
		if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != staging {
			t.Fatalf("warned outputs = %q, want %q", got, staging)
		}
	})
}
