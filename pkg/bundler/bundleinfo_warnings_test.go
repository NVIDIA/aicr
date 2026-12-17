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
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/checksum"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/recipe"
)

var bundleInfoWarningDeployers = []struct {
	name     string
	deployer config.DeployerType
	repoURL  string
}{
	{name: "helm", deployer: config.DeployerHelm},
	{name: "argocd", deployer: config.DeployerArgoCD, repoURL: "https://github.com/example/bundles.git"},
	{name: "argocd-helm", deployer: config.DeployerArgoCDHelm, repoURL: "https://github.com/example/bundles.git"},
	{name: "flux", deployer: config.DeployerFlux, repoURL: "https://github.com/example/bundles.git"},
	{name: "helmfile", deployer: config.DeployerHelmfile},
	{name: "fleet", deployer: config.DeployerFleet, repoURL: "https://github.com/example/bundles.git"},
	{name: "terraform", deployer: config.DeployerTerraform},
}

func makeBundleForWarnings(t *testing.T, deployer config.DeployerType, repoURL string, rr *recipe.RecipeResult, dir string) []string {
	t.Helper()
	b, err := New(WithConfig(config.NewConfig(
		config.WithDeployer(deployer),
		config.WithRepoURL(repoURL),
		config.WithIncludeChecksums(false),
	)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), draBundleMakeTimeout)
	defer cancel()
	out, err := b.Make(ctx, rr, dir)
	if err != nil {
		t.Fatalf("Make: %v", err)
	}
	return out.Deployment.Notes
}

// TestBundleInfoRecordsWarnings covers every deployer in both directions: a
// run that reports warnings records the expected DRA warning, no more
// warnings than it printed and only cataloged codes, and a run that reports
// none writes no warnings key at all.
func TestBundleInfoRecordsWarnings(t *testing.T) {
	for _, d := range bundleInfoWarningDeployers {
		t.Run(d.name+" with warnings", func(t *testing.T) {
			dir := t.TempDir()
			notes := makeBundleForWarnings(t, d.deployer, d.repoURL, testDRAEvictionRecipeResult(), dir)
			info, err := bundleinfo.Read(context.Background(), dir)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			want := bundleinfoWarningFor(warnDRAEvictionNotConfigured, draComponentName)
			if !slices.ContainsFunc(info.Warnings, want) {
				t.Errorf("warnings = %+v, want a %s entry for %s", info.Warnings, warnDRAEvictionNotConfigured, draComponentName)
			}
			consoleWarnings := 0
			for _, n := range notes {
				if strings.HasPrefix(n, warningNotePrefix) {
					consoleWarnings++
				}
			}
			if consoleWarnings == 0 || len(info.Warnings) == 0 || len(info.Warnings) > consoleWarnings {
				t.Errorf("record has %d warnings for %d console warnings", len(info.Warnings), consoleWarnings)
			}
			for _, w := range info.Warnings {
				if _, ok := warningCatalog[warningCode(w.Code)]; !ok {
					t.Errorf("record carries uncataloged code %s", w.Code)
				}
			}
		})
		t.Run(d.name+" without warnings", func(t *testing.T) {
			dir := t.TempDir()
			notes := makeBundleForWarnings(t, d.deployer, d.repoURL, closedWorldRecipeResult(), dir)
			for _, n := range notes {
				if strings.HasPrefix(n, warningNotePrefix) {
					t.Fatalf("the run reported a warning, so this case proves nothing: %s", n)
				}
			}
			raw, err := os.ReadFile(filepath.Join(dir, bundleinfo.FileName))
			if err != nil {
				t.Fatalf("read %s: %v", bundleinfo.FileName, err)
			}
			if bytes.Contains(raw, []byte("warnings:")) {
				t.Errorf("%s carries a warnings key for a run without warnings:\n%s", bundleinfo.FileName, raw)
			}
		})
	}
}

func bundleinfoWarningFor(code warningCode, component string) func(bundleinfo.Warning) bool {
	return func(w bundleinfo.Warning) bool {
		return w.Code == string(code) && w.Component == component && strings.TrimSpace(w.Message) != ""
	}
}

// TestBundleInfoWarningsAreDeterministic bundles the same input twice into
// different directories for every deployer and requires byte-identical
// bundle-info.yaml and checksums.txt: the record feeds checksums.txt, which is
// the attestation subject.
func TestBundleInfoWarningsAreDeterministic(t *testing.T) {
	for _, d := range bundleInfoWarningDeployers {
		t.Run(d.name, func(t *testing.T) {
			render := func() (info, sums []byte) {
				dir := t.TempDir()
				b, err := New(WithConfig(config.NewConfig(
					config.WithDeployer(d.deployer),
					config.WithRepoURL(d.repoURL),
					config.WithIncludeChecksums(true),
				)))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), draBundleMakeTimeout)
				defer cancel()
				if _, err = b.Make(ctx, testDRAEvictionRecipeResult(), dir); err != nil {
					t.Fatalf("Make: %v", err)
				}
				info, err = os.ReadFile(filepath.Join(dir, bundleinfo.FileName))
				if err != nil {
					t.Fatalf("read %s: %v", bundleinfo.FileName, err)
				}
				sums, err = os.ReadFile(filepath.Join(dir, checksum.ChecksumFileName))
				if err != nil {
					t.Fatalf("read %s: %v", checksum.ChecksumFileName, err)
				}
				return info, sums
			}
			firstInfo, firstSums := render()
			secondInfo, secondSums := render()
			if !bytes.Contains(firstInfo, []byte("warnings:")) {
				t.Fatalf("the record carries no warnings, so this case proves nothing:\n%s", firstInfo)
			}
			if !bytes.Equal(firstInfo, secondInfo) {
				t.Errorf("two runs over the same input wrote different records:\n%s\n---\n%s", firstInfo, secondInfo)
			}
			if !bytes.Equal(firstSums, secondSums) {
				t.Errorf("two runs over the same input wrote different %s:\n%s\n---\n%s",
					checksum.ChecksumFileName, firstSums, secondSums)
			}
		})
	}
}

// TestSplitBundleRecordsWarningsOnce checks the split layout's single set-root
// record carries the run's warnings.
func TestSplitBundleRecordsWarningsOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "set")
	ctx, cancel := context.WithTimeout(context.Background(), draBundleMakeTimeout)
	defer cancel()
	if _, err := newSplitBundler(t).Make(ctx, testDRAEvictionRecipeResult(), dir); err != nil {
		t.Fatalf("Make: %v", err)
	}
	info, err := bundleinfo.Read(ctx, dir)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if !slices.ContainsFunc(info.Warnings, bundleinfoWarningFor(warnDRAEvictionNotConfigured, draComponentName)) {
		t.Errorf("set-root warnings = %+v, want a %s entry", info.Warnings, warnDRAEvictionNotConfigured)
	}
	err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && entry.Name() == bundleinfo.FileName && filepath.Dir(path) != dir {
			t.Errorf("found a second %s at %s", bundleinfo.FileName, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
