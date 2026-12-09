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

package bundler

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/recipe"
)

// bundleTree maps each bundle file to its content. Files that embed the
// recipe's digest are named in the result so a caller can set them aside.
func bundleTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		rel, _ := filepath.Rel(root, path)
		tree[rel] = string(data)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return tree
}

func makeScaleTestBundle(t *testing.T, scale *recipe.ScalePhase) map[string]string {
	t.Helper()
	b, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	input := testDRANodeLabelerRecipeResult()
	input.Kind = recipe.RecipeResultKind
	input.APIVersion = recipe.RecipeResultAPIVersion
	input.Validation = &recipe.ValidationConfig{
		Deployment: &recipe.ValidationPhase{Checks: []string{"operator-health"}},
		Scale:      scale,
	}
	outputDir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), draBundleMakeTimeout)
	defer cancel()
	if _, err := b.Make(ctx, input, outputDir); err != nil {
		t.Fatalf("Make() error = %v", err)
	}
	return bundleTree(t, outputDir)
}

// TestMake_ScaleOptInOnlyChangesRecipeFile pins that validation.scale is
// recorded in the bundle's recipe.yaml and changes nothing that is deployed:
// every other bundle file is identical to the bundle of the same recipe
// without the opt-in, except the files that carry the recipe's digest.
func TestMake_ScaleOptInOnlyChangesRecipeFile(t *testing.T) {
	without := makeScaleTestBundle(t, nil)
	with := makeScaleTestBundle(t, &recipe.ScalePhase{Checks: []string{"alpha"}})

	if !strings.Contains(with[RecipeFileName], "scale:") || !strings.Contains(with[RecipeFileName], "alpha") {
		t.Errorf("%s lacks validation.scale.checks:\n%s", RecipeFileName, with[RecipeFileName])
	}
	if strings.Contains(without[RecipeFileName], "scale") {
		t.Errorf("%s of a recipe without the opt-in mentions scale:\n%s", RecipeFileName, without[RecipeFileName])
	}

	if len(with) != len(without) {
		t.Fatalf("bundle file sets differ: %d files with the opt-in, %d without", len(with), len(without))
	}
	for name, want := range without {
		got, ok := with[name]
		if !ok {
			t.Errorf("file %s missing from the bundle with the opt-in", name)
			continue
		}
		if got == want || name == RecipeFileName {
			continue
		}
		// A file that records the recipe's digest or the bundle checksums may
		// differ; a deployed file may not.
		if strings.Contains(name, "checksums") || strings.Contains(name, "attestation") || strings.Contains(name, "bundle-info") {
			continue
		}
		t.Errorf("deployed file %s changed with the scale opt-in", name)
	}
}
