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

package catalog_test

import (
	"context"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/catalog"
	"aicr.run/pkg/recipe/providertest"
)

// stubProvider is an in-memory recipe.DataProvider used for testing
// catalog.ComputeDigest without touching the real embedded data.
type stubProvider struct {
	files map[string][]byte
}

func (p *stubProvider) ReadFile(_ context.Context, path string) ([]byte, error) {
	data, ok := p.files[path]
	if !ok {
		return nil, errors.New(errors.ErrCodeNotFound, "file not found: "+path)
	}
	return data, nil
}

func (p *stubProvider) WalkDir(_ context.Context, _ string, _ fs.WalkDirFunc) error {
	return nil
}

func (p *stubProvider) Source(path string) string {
	return "stub://" + path
}

func newFullProvider() *stubProvider {
	return &stubProvider{
		files: map[string][]byte{
			recipe.RegistryFileName: []byte("components:\n  - name: gpu-operator\n    displayName: GPU Operator\n"),
			recipe.CatalogFileName:  []byte("validators:\n  - id: k8s-version\n    description: Kubernetes version check\n"),
		},
	}
}

func TestComputeDigest_Deterministic(t *testing.T) {
	ctx := context.Background()
	p := newFullProvider()

	first, err := catalog.ComputeDigest(ctx, p)
	if err != nil {
		t.Fatalf("first ComputeDigest failed: %v", err)
	}
	second, err := catalog.ComputeDigest(ctx, p)
	if err != nil {
		t.Fatalf("second ComputeDigest failed: %v", err)
	}

	if first.Digest["sha256"] != second.Digest["sha256"] {
		t.Errorf("digests differ across calls: %q vs %q",
			first.Digest["sha256"], second.Digest["sha256"])
	}
	if len(first.ResolvedDependencies) != len(second.ResolvedDependencies) {
		t.Fatalf("dependency count mismatch: %d vs %d",
			len(first.ResolvedDependencies), len(second.ResolvedDependencies))
	}
	for i := range first.ResolvedDependencies {
		if first.ResolvedDependencies[i].Digest["sha256"] != second.ResolvedDependencies[i].Digest["sha256"] {
			t.Errorf("dependency %d digest differs: %q vs %q", i,
				first.ResolvedDependencies[i].Digest["sha256"],
				second.ResolvedDependencies[i].Digest["sha256"])
		}
	}
}

func TestComputeDigest_MissingRegistry(t *testing.T) {
	ctx := context.Background()
	p := &stubProvider{
		files: map[string][]byte{
			recipe.CatalogFileName: []byte("validators: []\n"),
		},
	}

	_, err := catalog.ComputeDigest(ctx, p)
	if err == nil {
		t.Fatal("expected error for missing registry, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeNotFound {
		t.Errorf("expected ErrCodeNotFound, got %v", err)
	}
}

func TestComputeDigest_MissingCatalog(t *testing.T) {
	ctx := context.Background()
	p := &stubProvider{
		files: map[string][]byte{
			recipe.RegistryFileName: []byte("components: []\n"),
		},
	}

	_, err := catalog.ComputeDigest(ctx, p)
	if err == nil {
		t.Fatal("expected error for missing catalog, got nil")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeNotFound {
		t.Errorf("expected ErrCodeNotFound, got %v", err)
	}
}

func TestComputeDigest_SubjectShape(t *testing.T) {
	ctx := context.Background()
	subject, err := catalog.ComputeDigest(ctx, newFullProvider())
	if err != nil {
		t.Fatalf("ComputeDigest failed: %v", err)
	}

	if subject.Name != "recipe-catalog" {
		t.Errorf("subject.Name = %q, want %q", subject.Name, "recipe-catalog")
	}
	if got := subject.Digest["sha256"]; got == "" {
		t.Error("subject.Digest[sha256] is empty")
	} else if len(got) != 64 {
		t.Errorf("subject.Digest[sha256] length = %d, want 64", len(got))
	}
	if len(subject.ResolvedDependencies) != 2 {
		t.Fatalf("ResolvedDependencies len = %d, want 2", len(subject.ResolvedDependencies))
	}

	wantURIs := map[string]bool{
		"file://" + recipe.RegistryFileName: false,
		"file://" + recipe.CatalogFileName:  false,
	}
	for _, dep := range subject.ResolvedDependencies {
		if _, ok := wantURIs[dep.URI]; !ok {
			t.Errorf("unexpected dependency URI: %q", dep.URI)
			continue
		}
		wantURIs[dep.URI] = true
		if got := dep.Digest["sha256"]; got == "" || len(got) != 64 {
			t.Errorf("dependency %q sha256 invalid: %q", dep.URI, got)
		}
	}
	for uri, seen := range wantURIs {
		if !seen {
			t.Errorf("missing expected dependency URI: %q", uri)
		}
	}
}

// The content digest is the standalone identity of a catalog tree: the same
// tree always gives the same digest, and a changed file another.
func TestContentDigest(t *testing.T) {
	// The tree is read external-only, which NewCatalogSnapshot refuses on a
	// case-insensitive filesystem, so the probe reports a case-sensitive one on
	// every host.
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
	tree := map[string][]byte{recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML)}
	dir := providertest.WriteDir(t, tree)

	first, err := catalog.ContentDigest(t.Context(), dir)
	if err != nil || !strings.HasPrefix(first, "sha256:") {
		t.Fatalf("ContentDigest = %q, %v; want sha256:<hex>", first, err)
	}
	if again, againErr := catalog.ContentDigest(t.Context(), dir); again != first || againErr != nil {
		t.Errorf("second ContentDigest = %q, %v; want %q", again, againErr, first)
	}
	tree["overlays/extra.yaml"] = []byte("kind: RecipeMetadata\n")
	if changed, changedErr := catalog.ContentDigest(t.Context(), providertest.WriteDir(t, tree)); changed == first || changedErr != nil {
		t.Errorf("ContentDigest of a changed tree = %q, %v; want a digest other than %q", changed, changedErr, first)
	}
	repo, err := catalog.ContentDigest(t.Context(), filepath.Join("..", "..", "..", "recipes"))
	if err != nil || !strings.HasPrefix(repo, "sha256:") {
		t.Errorf("ContentDigest of the catalog tree = %q, %v; want sha256:<hex>", repo, err)
	}
	_, err = catalog.ContentDigest(t.Context(), filepath.Join(t.TempDir(), "missing"))
	errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
	// An inventory present when the tree is opened is the tree's content, not
	// a change made while it was read.
	tree["artifacts/inventory.yaml"] = []byte("must not be interpreted\n")
	_, err = catalog.ContentDigest(t.Context(), providertest.WriteDir(t, tree))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "holds artifacts/inventory.yaml")
}

func TestCaptureDirStalledInventoryLookup(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:    nil,
		"Artifacts/Inventory.yaml": nil,
	})
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		catalog.SetLstat(t, func(string) (fs.FileInfo, error) {
			<-release
			return nil, fs.ErrNotExist
		})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := catalog.CaptureDir(ctx, dir)
		errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
	})
}
