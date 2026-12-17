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

package oci_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
)

// TestOCIPackagingIntegration packages the output of the real DefaultBundler with
// Package. It checks the files the bundler wrote, the manifest's artifact type,
// its single layer and the files that layer holds.
func TestOCIPackagingIntegration(t *testing.T) {
	ctx := context.Background()

	bundleOutputDir := t.TempDir()

	rec := &recipe.RecipeResult{
		Kind:       "RecipeResult",
		APIVersion: recipe.RecipeResultAPIVersion,
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:       "cert-manager",
				Type:       "Helm",
				Source:     "https://charts.jetstack.io",
				Version:    "v1.14.0",
				ValuesFile: "components/cert-manager/values.yaml",
			},
		},
	}

	cfg := config.NewConfig(
		config.WithIncludeChecksums(true),
	)
	b, err := bundler.NewWithConfig(cfg)
	if err != nil {
		t.Fatalf("bundler.NewWithConfig() error = %v", err)
	}

	output, err := b.Make(ctx, rec, bundleOutputDir)
	if err != nil {
		t.Fatalf("Bundler.Make() error = %v", err)
	}

	if output.HasErrors() {
		t.Fatalf("Bundler.Make() had errors: %v", output.Errors)
	}

	expectedFiles := []string{
		"README.md",
		"deploy.sh",
		"checksums.txt",
	}

	for _, name := range expectedFiles {
		if _, statErr := os.Stat(filepath.Join(bundleOutputDir, name)); statErr != nil {
			t.Fatalf("Bundler did not write %s: %v", name, statErr)
		}
	}

	t.Logf("Bundler created %d files in %s", output.TotalFiles, bundleOutputDir)

	ociResult, err := oci.Package(ctx, oci.PackageOptions{
		SourceDir:  bundleOutputDir,
		OutputDir:  t.TempDir(),
		Registry:   "ghcr.io",
		Repository: "test/repo",
		Tag:        "v1.0.0-integration-test",
	})
	if err != nil {
		t.Fatalf("Package() error = %v", err)
	}

	if ociResult.Digest == "" || ociResult.Descriptor.Digest.String() != ociResult.Digest {
		t.Fatalf("Package() result digest = %q, descriptor digest = %q", ociResult.Digest, ociResult.Descriptor.Digest)
	}

	manifestPath := filepath.Join(ociResult.StorePath, "blobs", "sha256", ociResult.Descriptor.Digest.Encoded())
	manifestData, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("Failed to read manifest: %v", err)
	}

	var manifest ociv1.Manifest
	if unmarshalErr := json.Unmarshal(manifestData, &manifest); unmarshalErr != nil {
		t.Fatalf("Failed to unmarshal manifest: %v", unmarshalErr)
	}

	const wantArtifactType = "application/vnd.nvidia.aicr.artifact"
	if manifest.ArtifactType != wantArtifactType {
		t.Errorf("Manifest artifactType = %q, want %q", manifest.ArtifactType, wantArtifactType)
	}

	if len(manifest.Layers) != 1 {
		t.Fatalf("Manifest has %d layers, want 1", len(manifest.Layers))
	}

	extractedFiles := oci.ExtractFilesFromOCIArtifactForTest(t, ociResult.StorePath, ociResult.Digest)

	fileNames := make([]string, 0, len(extractedFiles))
	for name := range extractedFiles {
		fileNames = append(fileNames, name)
	}

	sort.Strings(fileNames)
	sort.Strings(expectedFiles)

	for _, expected := range expectedFiles {
		found := slices.Contains(fileNames, expected)
		if !found {
			t.Errorf("Expected file %q not found in OCI artifact. Got files: %v", expected, fileNames)
		}
	}

	t.Logf("Integration test passed: OCI artifact contains %d files from real bundler output, digest: %s",
		len(fileNames), ociResult.Digest)
}
