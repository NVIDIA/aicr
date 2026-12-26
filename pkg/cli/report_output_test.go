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
	"context"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
)

// runRecipeSubcommand runs `aicr recipe <args>` under the real parent command,
// which is where the subcommands inherit --output from.
func runRecipeSubcommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var stdout bytes.Buffer
	root := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeCmd()}, Writer: &stdout}
	err := root.Run(t.Context(), append([]string{"aicr", "recipe"}, args...))
	return stdout.String(), err
}

func TestRecipeListOutput(t *testing.T) {
	for _, format := range []string{"json", "yaml", "table"} {
		t.Run(format, func(t *testing.T) {
			args := []string{"list", "--no-health", "--format", format}
			want, err := runRecipeSubcommand(t, args...)
			if err != nil {
				t.Fatal(err)
			}

			// Longer than the report, so a file that is not truncated differs.
			path := filepath.Join(t.TempDir(), "list")
			if err = os.WriteFile(path, []byte(strings.Repeat("stale\n", len(want))), 0o600); err != nil {
				t.Fatal(err)
			}
			stdout, err := runRecipeSubcommand(t, append(args, "--output", path)...)
			if err != nil {
				t.Fatal(err)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want empty", stdout)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("file differs from the stdout report: got %d bytes, want %d", len(got), len(want))
			}
		})
	}
}

func TestRecipeListOutputStdout(t *testing.T) {
	stdout, err := runRecipeSubcommand(t, "list", "--no-health", "--output", "-")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stdout, "NAME") {
		t.Errorf("stdout does not start with the table header: %q", firstLine(stdout))
	}
}

// TestRecipeListOutputBeforeSubcommand covers `aicr recipe --output FILE list`,
// which works only while list inherits the flag instead of declaring its own.
func TestRecipeListOutputBeforeSubcommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "list")
	stdout, err := runRecipeSubcommand(t, "--output", path, "list", "--no-health")
	if err != nil {
		t.Fatal(err)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("--output before the subcommand wrote no file: %v", err)
	}
}

// TestRecipeListIgnoresConfigOutputPath guards the recipe file named by
// spec.recipe.output.path, which belongs to `aicr recipe`.
func TestRecipeListIgnoresConfigOutputPath(t *testing.T) {
	dir := t.TempDir()
	recipePath := filepath.Join(dir, "recipe.yaml")
	config := filepath.Join(dir, "config.yaml")
	body := "kind: AICRConfig\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: test\nspec:\n  recipe:\n    output:\n      path: " + recipePath + "\n"
	if err := os.WriteFile(config, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, err := runRecipeSubcommand(t, "list", "--no-health", "--config", config)
	if err != nil {
		t.Fatal(err)
	}
	if stdout == "" {
		t.Error("expected the list on stdout")
	}
	if _, err := os.Stat(recipePath); !os.IsNotExist(err) {
		t.Errorf("list wrote to spec.recipe.output.path: %v", err)
	}
}

// TestRecipeValidateOutputOnFailure asserts a failed validation still writes
// its report and still fails.
func TestRecipeValidateOutputOnFailure(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("kind: [invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "report.json")
	stdout, err := runRecipeSubcommand(t, "validate", "--format", "json", "--output", report, bad)
	if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
		t.Fatalf("error = %v, want %s", err, errors.ErrCodeInvalidRequest)
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var diagnostics []aicr.RecipeDiagnostic
	if err := json.Unmarshal(data, &diagnostics); err != nil {
		t.Fatalf("invalid JSON: %v; report %q", err, data)
	}
	if len(diagnostics) == 0 || diagnostics[0].Severity != "error" {
		t.Errorf("expected an error diagnostic, got %+v", diagnostics)
	}
}

func TestWriteCatalogVerificationOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "result.txt")
	var stdout bytes.Buffer
	cmd := &cli.Command{
		Name:   "aicr",
		Writer: &stdout,
		Flags:  []cli.Flag{outputFlag()},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			return writeCatalogVerification(ctx, cmd, "abc", "signer")
		},
	}
	if err := cmd.Run(t.Context(), []string{"aicr", "--output", path}); err != nil {
		t.Fatal(err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := "catalog verified\n  digest:   sha256:abc\n  identity: signer\n"; string(got) != want {
		t.Errorf("file = %q, want %q", got, want)
	}
}

func TestRecipeSubcommandOutputErrors(t *testing.T) {
	invalid := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(invalid, []byte("kind: [invalid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missingDir := filepath.Join(t.TempDir(), "missing", "out")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"list table to ConfigMap", []string{"list", "--no-health", "--output", "cm://ns/name"}, "table output does not support ConfigMap"},
		{"list invalid ConfigMap URI", []string{"list", "--no-health", "--format", "json", "--output", "cm://ns"}, "invalid ConfigMap URI"},
		{"list missing directory", []string{"list", "--no-health", "--output", missingDir}, "failed to create output file"},
		{"list repeated output", []string{"list", "--output", "a", "--output", "b"}, "output"},
		{"validate text to ConfigMap", []string{"validate", "--output", "cm://ns/name", invalid}, "text output does not support ConfigMap"},
		{"validate missing directory", []string{"validate", "--output", missingDir, invalid}, "failed to create output file"},
		{"verify-catalog repeated output", []string{"verify-catalog", "--output", "a", "--output", "b", "bundle"}, "output"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, err := runRecipeSubcommand(t, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.want)
			}
			if stdout != "" {
				t.Errorf("stdout = %q, want empty", stdout)
			}
		})
	}
}

// TestRecipeOutputOverInputRejected asserts --output cannot destroy the file a
// command reads, by its own name or through a link.
func TestRecipeOutputOverInputRejected(t *testing.T) {
	const content = "kind: [invalid\n"
	links := map[string]func(oldname, newname string) error{
		"same path": nil,
		"symlink":   os.Symlink,
		"hard link": os.Link,
	}
	for _, subcommand := range []string{"validate", "verify-catalog"} {
		for name, link := range links {
			t.Run(subcommand+" "+name, func(t *testing.T) {
				dir := t.TempDir()
				input := filepath.Join(dir, "input")
				if err := os.WriteFile(input, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				output := input
				if link != nil {
					output = filepath.Join(dir, "link")
					if err := link(input, output); err != nil {
						t.Fatal(err)
					}
				}
				_, err := runRecipeSubcommand(t, subcommand, "--output", output, input)
				if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) || !strings.Contains(err.Error(), "is the input file") {
					t.Errorf("error = %v, want the output rejected as the input file", err)
				}
				got, err := os.ReadFile(input)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != content {
					t.Errorf("input was overwritten with %q", got)
				}
			})
		}
	}
}

func TestRecipeSubcommandsWarnOnOutputInsideData(t *testing.T) {
	for _, args := range [][]string{{"list", "--no-health"}, {"validate"}} {
		t.Run(args[0], func(t *testing.T) {
			dir := emptyCatalogDir(t)
			output := filepath.Join(dir, "report.txt")
			logs := captureWarnings(t)
			if _, err := runRecipeSubcommand(t, append(args, "--data", dir, "--output", output)...); err != nil {
				t.Fatal(err)
			}
			if got := warnedOutputs(t, logs); len(got) != 1 || got[0] != output {
				t.Errorf("warned outputs = %q, want %q", got, output)
			}
		})
	}
}
