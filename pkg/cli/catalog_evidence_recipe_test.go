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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	evidenceindex "aicr.run/pkg/evidence/index"
)

var catalogEvidenceRecipeArgs = []string{"--service", "eks", "--accelerator", "gb200", "--os", "ubuntu", "--intent", "training"}

var catalogEvidenceGateArgs = []string{"--require-catalog-evidence", "--evidence-index", "index.yaml", "--policy", "policy.yaml"}

// runCatalogEvidenceRecipe runs `aicr recipe` for one eks criteria set with
// args, and returns stderr and the path the recipe is written to.
func runCatalogEvidenceRecipe(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := &cli.Command{Name: "aicr", Commands: []*cli.Command{recipeCmd()}, Writer: &stdout, ErrWriter: &stderr}
	out := filepath.Join(t.TempDir(), "recipe.yaml")
	full := append([]string{"aicr", "recipe", "--output", out}, catalogEvidenceRecipeArgs...)
	err := root.Run(t.Context(), append(full, args...))
	return stderr.String(), out, err
}

// stubCatalogEvidenceGate replaces the SDK gate for the test and returns the
// options it was called with.
func stubCatalogEvidenceGate(t *testing.T, v *aicr.CatalogEvidenceVerification, gateErr error) *[]aicr.CatalogEvidenceOptions {
	t.Helper()
	calls := &[]aicr.CatalogEvidenceOptions{}
	prev := requireCatalogEvidenceCall
	t.Cleanup(func() { requireCatalogEvidenceCall = prev })
	requireCatalogEvidenceCall = func(_ *aicr.Client, _ context.Context, result *aicr.RecipeResult,
		opts aicr.CatalogEvidenceOptions) (*aicr.CatalogEvidenceVerification, error) {

		if result == nil || result.Resolved() == nil {
			t.Error("gate called without a resolved recipe")
		}
		*calls = append(*calls, opts)
		return v, gateErr
	}
	return calls
}

func TestRecipeCatalogEvidenceConflicts(t *testing.T) {
	configOn := writeRequireEvidenceConfig(t, true)
	gate := catalogEvidenceGateArgs
	with := func(extra ...string) []string { return append(append([]string{}, gate...), extra...) }

	tests := []struct {
		name string
		env  string
		args []string
		want []string
	}{
		{name: "no index", args: []string{"--require-catalog-evidence", "--policy", "p.yaml"},
			want: []string{"--require-catalog-evidence", "--evidence-index"}},
		{name: "no policy", args: []string{"--require-catalog-evidence", "--evidence-index", "i.yaml"},
			want: []string{"--require-catalog-evidence", "--policy"}},
		{name: "index alone", args: []string{"--evidence-index", "i.yaml"},
			want: []string{"--evidence-index", "--require-catalog-evidence"}},
		{name: "policy alone", args: []string{"--policy", "p.yaml"},
			want: []string{"--policy", "--require-catalog-evidence"}},
		{name: "trust root alone", args: []string{"--trust-root", "r.json"},
			want: []string{"--trust-root", "--require-catalog-evidence"}},
		{name: "gate set false", args: []string{"--require-catalog-evidence=false", "--policy", "p.yaml"},
			want: []string{"--policy", "--require-catalog-evidence"}},
		{name: "published evidence flag", args: with("--require-evidence"),
			want: []string{"--require-catalog-evidence", "--require-evidence"}},
		{name: "published evidence env", env: "1", args: gate,
			want: []string{"--require-catalog-evidence", "unset AICR_REQUIRE_EVIDENCE"}},
		{name: "published evidence config", args: with("--config", configOn),
			want: []string{"--require-catalog-evidence", "unset spec.recipe.requireEvidence"}},
		{name: "empty index", args: []string{"--require-catalog-evidence", "--evidence-index", "", "--policy", "p.yaml"},
			want: []string{"--evidence-index"}},
		{name: "blank policy", args: []string{"--require-catalog-evidence", "--evidence-index", "i.yaml", "--policy", " "},
			want: []string{"--policy"}},
		{name: "empty trust root", args: with("--trust-root", ""), want: []string{"--trust-root"}},
		{name: "repeated gate", args: with("--require-catalog-evidence"),
			want: []string{"--require-catalog-evidence", "once"}},
		{name: "repeated index", args: with("--evidence-index", "j.yaml"), want: []string{"--evidence-index", "once"}},
		{name: "repeated policy", args: with("--policy", "q.yaml"), want: []string{"--policy", "once"}},
		{name: "repeated trust root", args: with("--trust-root", "a", "--trust-root", "b"),
			want: []string{"--trust-root", "once"}},
		// The SDK refuses the embedded catalog; the CLI adds no check of its own.
		{name: "embedded catalog", args: gate, want: []string{"--require-evidence"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(evidenceindex.EnvVar, tt.env)
			_, out, err := runCatalogEvidenceRecipe(t, tt.args...)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			for _, want := range tt.want {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want it to contain %q", err, want)
				}
			}
			if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
				t.Errorf("recipe written despite the refusal: %v", statErr)
			}
		})
	}
}

func TestRecipeCatalogEvidenceFlagsReachSDK(t *testing.T) {
	t.Setenv(evidenceindex.EnvVar, "")
	admitted := &aicr.CatalogEvidenceVerification{SignerIdentity: "ci@example.com", Class: "community"}
	admitted.Recipe = "gb200-eks-ubuntu-training"
	admitted.Entry.Recipe = "a-name-only-the-index-says"
	admitted.Entry.RecipeDigest = "sha256:" + strings.Repeat("a", 64)
	admitted.Entry.Bundle.OCI = "ghcr.io/partner/evidence:run-1"
	admitted.Entry.Bundle.Digest = "sha256:" + strings.Repeat("1", 64)
	forged := *admitted
	forged.Entry.Recipe = "x\ncatalog evidence: y"
	crafted := *admitted
	crafted.SignerIdentity += "\x1b[2K\nforged"
	line := func(recipe string) string {
		return "catalog evidence: " + recipe + " admitted by " + admitted.Entry.Bundle.OCI + "@" +
			admitted.Entry.Bundle.Digest + " (signer ci@example.com, community)\n"
	}

	tests := []struct {
		name     string
		extra    []string
		result   *aicr.CatalogEvidenceVerification
		gateErr  error
		want     aicr.CatalogEvidenceOptions
		wantLine string
		wantCode errors.ErrorCode
	}{
		{name: "admitted", result: admitted,
			want:     aicr.CatalogEvidenceOptions{Index: "index.yaml", Policy: "policy.yaml"},
			wantLine: line("gb200-eks-ubuntu-training")},
		{name: "trust root", result: admitted, extra: []string{"--trust-root", "root.json"},
			want:     aicr.CatalogEvidenceOptions{Index: "index.yaml", Policy: "policy.yaml", TrustRoot: "root.json"},
			wantLine: line("gb200-eks-ubuntu-training")},
		{name: "index entry's recipe name is not printed", result: &forged,
			want:     aicr.CatalogEvidenceOptions{Index: "index.yaml", Policy: "policy.yaml"},
			wantLine: line("gb200-eks-ubuntu-training")},
		{name: "signer is escaped", result: &crafted,
			want:     aicr.CatalogEvidenceOptions{Index: "index.yaml", Policy: "policy.yaml"},
			wantLine: strings.Replace(line("gb200-eks-ubuntu-training"), "ci@example.com", `ci@example.com\x1b[2K\nforged`, 1)},
		{name: "refused", gateErr: errors.New(errors.ErrCodeUnauthorized, "no entry"),
			want:     aicr.CatalogEvidenceOptions{Index: "index.yaml", Policy: "policy.yaml"},
			wantCode: errors.ErrCodeUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			calls := stubCatalogEvidenceGate(t, tt.result, tt.gateErr)
			stderr, out, err := runCatalogEvidenceRecipe(t, append(append([]string{}, catalogEvidenceGateArgs...), tt.extra...)...)
			if len(*calls) != 1 || (*calls)[0] != tt.want {
				t.Fatalf("gate calls = %+v, want one with %+v", *calls, tt.want)
			}
			if stderr != tt.wantLine {
				t.Errorf("stderr = %q, want %q", stderr, tt.wantLine)
			}
			_, statErr := os.Stat(out)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if !os.IsNotExist(statErr) {
					t.Errorf("recipe written despite the refusal: %v", statErr)
				}
				return
			}
			if err != nil || statErr != nil {
				t.Fatalf("command error = %v, output stat = %v", err, statErr)
			}
		})
	}
}

// The gate flags belong to recipe alone: query and mirror do not apply them,
// so they must refuse them.
func TestCatalogEvidenceFlagsOnRecipeOnly(t *testing.T) {
	for _, cmd := range []*cli.Command{queryCmd(), mirrorCmd()} {
		for _, c := range append([]*cli.Command{cmd}, cmd.Commands...) {
			for _, f := range c.Flags {
				switch name := f.Names()[0]; name {
				case flagRequireCatalogEvidence, flagEvidenceIndex, flagEvidencePolicy, flagTrustRoot:
					t.Errorf("%s declares --%s without applying the gate", c.Name, name)
				}
			}
		}
	}
}

// The gate flags apply to `aicr recipe` alone. At either position around a
// subcommand they are refused, never accepted and dropped.
func TestCatalogEvidenceFlagsRejectedBySubcommands(t *testing.T) {
	flags := []struct {
		name string
		args []string
	}{
		{flagRequireCatalogEvidence, []string{"--require-catalog-evidence"}},
		{flagEvidenceIndex, []string{"--evidence-index", "i.yaml"}},
		{flagEvidencePolicy, []string{"--policy", "p.yaml"}},
		{flagTrustRoot, []string{"--trust-root", "r.json"}},
	}
	for _, sub := range []string{"list", "validate", "sign-catalog", "verify-catalog"} {
		for _, flag := range flags {
			t.Run(sub+" after --"+flag.name, func(t *testing.T) {
				_, err := runFresh(t, append(append([]string{"aicr", "recipe"}, flag.args...), sub)...)
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "--"+flag.name+" was given before")
			})
			// verify-catalog declares its own --policy.
			if sub == "verify-catalog" && flag.name == flagEvidencePolicy {
				continue
			}
			t.Run(sub+" with --"+flag.name, func(t *testing.T) {
				_, err := runFresh(t, append([]string{"aicr", "recipe", sub}, flag.args...)...)
				if err == nil || !strings.Contains(err.Error(), "flag provided but not defined: -"+flag.name) {
					t.Errorf("error = %v, want --%s unknown to %s", err, flag.name, sub)
				}
			})
		}
	}
}

func TestVerifyCatalogKeepsItsOwnPolicyFlag(t *testing.T) {
	t.Setenv(envCatalogIdentityPattern, "")
	dir, policy, _ := teamOverlayCatalog(t)
	if _, err := runFresh(t, "aicr", "recipe", "verify-catalog", "--dir", dir, "--policy", policy); err != nil {
		t.Errorf("verify-catalog --policy: %v", err)
	}
}
