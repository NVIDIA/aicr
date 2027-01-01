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
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	recipecat "aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/providertest"
)

const verifyCatalogPinnedRef = "ghcr.io/partner/catalogs/x@sha256:" +
	"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// runVerifyCatalog runs `verify-catalog args...` and returns what it wrote to
// the root writer.
func runVerifyCatalog(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := recipeVerifyCatalogCmd()
	var out bytes.Buffer
	cmd.Writer = &out
	err := cmd.Run(t.Context(), append([]string{"verify-catalog"}, args...))
	return out.String(), err
}

// teamOverlayCatalog writes a catalog directory named team-overlay and a
// policy whose dir rule pins its content digest, and returns both paths and
// the digest. Capture runs as on a case-sensitive filesystem on every host,
// so callers must not run in parallel.
func teamOverlayCatalog(t *testing.T) (dir, policy, digest string) {
	t.Helper()
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
	dir = providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(
		"apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\nmetadata:\n  name: team-overlay\ncomponents: []\n")})
	digest, err := recipecat.ContentDigest(t.Context(), dir)
	if err != nil {
		t.Fatalf("ContentDigest() error = %v", err)
	}
	policy = filepath.Join(t.TempDir(), "policy.yaml")
	body := "kind: EvidenceTrustPolicy\napiVersion: aicr.run/v1beta1\nmetadata: {name: cli-dir-test}\nspec:\n" +
		"  catalogs:\n    - match: {name: team-overlay, source: dir, digest: \"" + digest + "\"}\n"
	if err = os.WriteFile(policy, []byte(body), 0o600); err != nil {
		t.Fatalf("write policy: %v", err)
	}
	return dir, policy, digest
}

func TestRecipeVerifyCatalogConflicts(t *testing.T) {
	t.Setenv(envCatalogIdentityPattern, "")
	dir, policy, _ := teamOverlayCatalog(t)
	bundle := filepath.Join(t.TempDir(), "recipe-catalog.sigstore.json")
	dirAlias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, dirAlias); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	tests := []struct {
		name string
		env  string
		args []string
		want []string
	}{
		{name: "bundle path and --ref", args: []string{"--ref", verifyCatalogPinnedRef, bundle},
			want: []string{"<bundle-path>", "--ref"}},
		{name: "bundle path and --dir", args: []string{"--dir", dir, "--policy", policy, bundle},
			want: []string{"<bundle-path>", "--dir"}},
		{name: "--identity-pattern and --ref", args: []string{"--identity-pattern", "^https://github.com/NVIDIA/aicr/.*",
			"--ref", verifyCatalogPinnedRef}, want: []string{"--identity-pattern", "--ref"}},
		{name: "--identity-pattern and --dir", args: []string{"--identity-pattern", "^https://github.com/NVIDIA/aicr/.*",
			"--dir", dir, "--policy", policy}, want: []string{"--identity-pattern", "--dir"}},
		{name: "an identity pattern from the environment and --dir", env: "^https://github.com/NVIDIA/aicr/.*",
			args: []string{"--dir", dir, "--policy", policy}, want: []string{envCatalogIdentityPattern, "--dir"}},
		{name: "--policy and a bundle path", args: []string{"--policy", policy, bundle},
			want: []string{"--policy", "<bundle-path>"}},
		{name: "--report and a bundle path", args: []string{"--report", filepath.Join(t.TempDir(), "r.json"), bundle},
			want: []string{"--report", "<bundle-path>"}},
		{name: "--policy alone", args: []string{"--policy", policy}, want: []string{"--policy requires --ref or --dir"}},
		{name: "--report alone", args: []string{"--report", filepath.Join(t.TempDir(), "r.json")},
			want: []string{"--report requires --ref or --dir"}},
		{name: "--ref and --dir", args: []string{"--ref", verifyCatalogPinnedRef, "--dir", dir, "--policy", policy},
			want: []string{"--ref", "--dir"}},
		{name: "--dir without --policy", args: []string{"--dir", dir}, want: []string{"--dir", "--policy"}},
		{name: "an empty --policy", args: []string{"--dir", dir, "--policy", ""},
			want: []string{"--policy requires a path to an EvidenceTrustPolicy file"}},
		{name: "a whitespace --policy", args: []string{"--ref", verifyCatalogPinnedRef, "--policy", "  "},
			want: []string{"--policy requires a path to an EvidenceTrustPolicy file"}},
		{name: "an empty --ref", args: []string{"--ref", ""}, want: []string{"--ref requires"}},
		{name: "an empty --dir", args: []string{"--dir", "", "--policy", policy}, want: []string{"--dir requires"}},
		{name: "an empty --report", args: []string{"--dir", dir, "--policy", policy, "--report", ""},
			want: []string{"--report requires"}},
		{name: "--report inside --dir", args: []string{"--dir", dir, "--policy", policy, "--report",
			filepath.Join(dir, "report.json")}, want: []string{"--report cannot be inside --dir"}},
		{name: "--report inside --dir through a symlink", args: []string{"--dir", dir, "--policy", policy, "--report",
			filepath.Join(dirAlias, "report.json")}, want: []string{"--report cannot be inside --dir"}},
		{name: "--ref twice", args: []string{"--ref", verifyCatalogPinnedRef, "--ref", verifyCatalogPinnedRef},
			want: []string{"flag --ref can only be specified once"}},
		{name: "a tag-only --ref", args: []string{"--ref", "ghcr.io/partner/catalogs/x:v1.0.0"},
			want: []string{"must pin a digest"}},
		{name: "no input", want: []string{"usage"}},
		{name: "two bundle paths", args: []string{bundle, bundle}, want: []string{"usage"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(envCatalogIdentityPattern, tt.env)
			out, err := runVerifyCatalog(t, tt.args...)
			for _, want := range tt.want {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, want)
			}
			if out != "" {
				t.Errorf("output = %q, want none", out)
			}
		})
	}
}

func TestRecipeVerifyCatalogDir(t *testing.T) {
	t.Setenv(envCatalogIdentityPattern, "")
	dir, policy, digest := teamOverlayCatalog(t)
	report := filepath.Join(t.TempDir(), "record.json")

	out, err := runVerifyCatalog(t, "--dir", dir, "--policy", policy, "--report", report)
	if err != nil {
		t.Fatalf("verify-catalog --dir error = %v", err)
	}
	want := "catalog verified\n" +
		"  rule:            team-overlay (dir " + digest + ")\n" +
		"  content digest:  " + digest + "\n"
	if out != want {
		t.Errorf("output =\n%s\nwant\n%s", out, want)
	}

	data, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read the report: %v", err)
	}
	var record map[string]any
	if err = json.Unmarshal(data, &record); err != nil {
		t.Fatalf("decode the report: %v", err)
	}
	wantRecord := map[string]any{"reference": dir, "contentDigest": digest, "catalogName": "team-overlay",
		"admitted": true, "rule": "team-overlay (dir " + digest + ")"}
	if len(record) != len(wantRecord) {
		t.Errorf("report = %v, want %v", record, wantRecord)
	}
	for k, v := range wantRecord {
		if record[k] != v {
			t.Errorf("report %s = %v, want %v", k, record[k], v)
		}
	}
}

// A refused directory writes neither the summary nor the report.
func TestRecipeVerifyCatalogDirRefused(t *testing.T) {
	t.Setenv(envCatalogIdentityPattern, "")
	dir, policy, _ := teamOverlayCatalog(t)
	if err := os.WriteFile(filepath.Join(dir, "overlays.yaml"), []byte("kind: RecipeMetadata\n"), 0o600); err != nil {
		t.Fatalf("change the catalog: %v", err)
	}
	report := filepath.Join(t.TempDir(), "record.json")

	out, err := runVerifyCatalog(t, "--dir", dir, "--policy", policy, "--report", report)
	errorstest.WantError(t, err, errors.ErrCodeUnauthorized, "match.digest")
	if out != "" {
		t.Errorf("output = %q, want none", out)
	}
	if _, statErr := os.Stat(report); !os.IsNotExist(statErr) {
		t.Errorf("report %s written for a refused catalog (stat error %v)", report, statErr)
	}
}

// The positional mode still verifies the embedded catalog against the bundle.
func TestRecipeVerifyCatalogEmbedded(t *testing.T) {
	t.Setenv(envCatalogIdentityPattern, "")
	missing := filepath.Join(t.TempDir(), "recipe-catalog.sigstore.json")
	garbage := filepath.Join(t.TempDir(), "garbage.sigstore.json")
	if err := os.WriteFile(garbage, []byte(`{"not":"a real bundle"}`), 0o600); err != nil {
		t.Fatalf("write bundle: %v", err)
	}

	tests := []struct {
		name     string
		args     []string
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "a missing bundle", args: []string{missing}, wantCode: errors.ErrCodeNotFound,
			wantMsg: "catalog bundle not found"},
		{name: "an identity pattern outside NVIDIA/aicr", args: []string{"--identity-pattern", ".*", garbage},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "NVIDIA/aicr"},
		{name: "a bundle that does not parse", args: []string{garbage}, wantCode: errors.ErrCodeInvalidRequest,
			wantMsg: "failed to parse sigstore bundle"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runVerifyCatalog(t, tt.args...)
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			if strings.Contains(out, "catalog verified") {
				t.Errorf("output = %q for a failed verification", out)
			}
		})
	}
}

// TestRecipeVerifyEmbeddedCatalogEscapesIdentity swaps verifyCatalogCall, so it
// must not run in parallel.
func TestRecipeVerifyEmbeddedCatalogEscapesIdentity(t *testing.T) {
	prev := verifyCatalogCall
	t.Cleanup(func() { verifyCatalogCall = prev })
	verifyCatalogCall = func(*aicr.Client, context.Context, string, aicr.CatalogVerifyOptions) (*aicr.CatalogVerification, error) {
		return &aicr.CatalogVerification{Digest: "d", Identity: "https://example.com/release\x1b[2K\nforged"}, nil
	}
	out, err := runVerifyCatalog(t, "recipe-catalog.sigstore.json")
	if err != nil {
		t.Fatalf("verify-catalog error = %v", err)
	}
	want := "catalog verified\n  digest:   sha256:d\n" + `  identity: https://example.com/release\x1b[2K\nforged` + "\n"
	if out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
}

func TestPrintCatalogArtifactVerification(t *testing.T) {
	tests := []struct {
		name   string
		record aicr.CatalogArtifactVerification
		want   string
	}{
		{name: "an OCI catalog", record: aicr.CatalogArtifactVerification{
			Rule: "partner-x (oci ghcr.io/example/catalogs/)", SignerIdentity: "https://example.com/release",
			Class: "partner", ManifestDigest: "sha256:m", ContentDigest: "sha256:c",
		}, want: "catalog verified\n" +
			"  rule:            partner-x (oci ghcr.io/example/catalogs/)\n" +
			"  signer:          https://example.com/release\n" +
			"  class:           partner\n" +
			"  manifest digest: sha256:m\n" +
			"  content digest:  sha256:c\n"},
		{name: "an OCI catalog whose content digest was not recorded", record: aicr.CatalogArtifactVerification{
			Rule: "built-in nvidia", SignerIdentity: "https://example.com/release", Class: "first-party",
			ManifestDigest: "sha256:m",
		}, want: "catalog verified\n" +
			"  rule:            built-in nvidia\n" +
			"  signer:          https://example.com/release\n" +
			"  class:           first-party\n" +
			"  manifest digest: sha256:m\n" +
			"  content digest:  not recorded\n"},
		{name: "a directory", record: aicr.CatalogArtifactVerification{
			Rule: "team-overlay (dir sha256:c)", ContentDigest: "sha256:c",
		}, want: "catalog verified\n" +
			"  rule:            team-overlay (dir sha256:c)\n" +
			"  content digest:  sha256:c\n"},
		{name: "a crafted signer", record: aicr.CatalogArtifactVerification{
			SignerIdentity: "a@example.com\x1b[2K\nforged", ContentDigest: "sha256:c",
		}, want: "catalog verified\n" +
			`  signer:          a@example.com\x1b[2K\nforged` + "\n" +
			"  content digest:  sha256:c\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			printCatalogArtifactVerification(&out, &tt.record)
			if out.String() != tt.want {
				t.Errorf("output =\n%s\nwant\n%s", out.String(), tt.want)
			}
		})
	}
}

// Each warning in the record is logged once. It swaps the default logger, so
// it must not run in parallel.
func TestLogCatalogWarnings(t *testing.T) {
	tests := []struct {
		name     string
		warnings []string
	}{
		{name: "none"},
		{name: "two", warnings: []string{"first warning", "second warning"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			logCatalogWarnings(&aicr.CatalogArtifactVerification{Warnings: tt.warnings})
			lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
			if len(tt.warnings) == 0 {
				if logs.Len() != 0 {
					t.Errorf("logs = %q, want none", logs.String())
				}
				return
			}
			if len(lines) != len(tt.warnings) {
				t.Fatalf("logged %d lines, want %d: %q", len(lines), len(tt.warnings), logs.String())
			}
			for i, w := range tt.warnings {
				if !strings.Contains(lines[i], "level=WARN") || !strings.Contains(lines[i], `msg="`+w+`"`) {
					t.Errorf("line %d = %q, want a warning %q", i, lines[i], w)
				}
			}
		})
	}
}
