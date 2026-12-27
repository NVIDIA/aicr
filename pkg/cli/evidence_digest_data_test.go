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
	"path/filepath"
	"strings"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

func runEvidenceDigest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := evidenceDigestCmd()
	var out bytes.Buffer
	cmd.Writer = &out
	err := cmd.Run(t.Context(), append([]string{"digest"}, args...))
	return out.String(), err
}

func TestEvidenceDigestData(t *testing.T) {
	// The leaf adds a constraint, so a digest that ignored --data differs.
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		"overlays/external.yaml": []byte(strings.Replace(externalEvidenceLeaf, "  componentRefs: []\n",
			"  constraints:\n    - name: K8s.server.version\n      value: \">= 1.34\"\n  componentRefs: []\n", 1)),
	})
	input := filepath.Join(dir, "overlays", "external.yaml")
	sdkDigest := func(source aicr.RecipeSourceOption) string {
		t.Helper()
		client, err := aicr.NewClientContext(t.Context(), aicr.WithRecipeSource(source), aicr.WithVersion(version))
		if err != nil {
			t.Fatalf("NewClientContext() error = %v", err)
		}
		t.Cleanup(func() { _ = client.Close() })
		digest, err := client.RecipeDigest(t.Context(), aicr.RecipeDigestOptions{Path: input})
		if err != nil {
			t.Fatalf("RecipeDigest() error = %v", err)
		}
		return digest + "\n"
	}
	embedded, external := sdkDigest(aicr.EmbeddedSource()), sdkDigest(aicr.FilesystemSource(dir))
	if embedded == external {
		t.Fatal("the fixture catalog does not change the digest, so the test proves nothing")
	}

	tests := []struct {
		name     string
		args     []string
		want     string
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "without data", args: []string{"-r", input}, want: embedded},
		{name: "with data", args: []string{"-r", input, "--data", dir}, want: external},
		{name: "external only without data", args: []string{"-r", input, "--external-only"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--external-only"},
		{name: "repeated data", args: []string{"-r", input, "--data", dir, "--data", dir},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "once"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := runEvidenceDigest(t, tt.args...)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("digest = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// --external-only reaches the source: the standalone fixture hydrates the same
// recipe file to the digest the SDK computes for it.
func TestEvidenceDigestExternalOnly(t *testing.T) {
	fixture, err := filepath.Abs(filepath.Join("..", "..", "tests", "fixtures", "standalone-catalog"))
	if err != nil {
		t.Fatal(err)
	}
	recipePath := filepath.Join(t.TempDir(), "recipe.yaml")
	if err = RootCommand().Run(t.Context(), []string{"aicr", "recipe", "--data", fixture, "--external-only",
		"--service", "eks", "--intent", "training", "--output", recipePath}); err != nil {
		t.Fatalf("aicr recipe: %v", err)
	}
	client, err := aicr.NewClientContext(t.Context(),
		aicr.WithRecipeSource(aicr.ExternalFilesystemSource(fixture)), aicr.WithVersion(version))
	if err != nil {
		t.Fatalf("NewClientContext() error = %v", err)
	}
	defer func() { _ = client.Close() }()
	want, err := client.RecipeDigest(t.Context(), aicr.RecipeDigestOptions{Path: recipePath})
	if err != nil {
		t.Fatalf("RecipeDigest() error = %v", err)
	}
	got, err := runEvidenceDigest(t, "-r", recipePath, "--data", fixture, "--external-only")
	if err != nil || got != want+"\n" {
		t.Errorf("digest = %q, %v; want %q", got, err, want)
	}
}
