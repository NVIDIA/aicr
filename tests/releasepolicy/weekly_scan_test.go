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

package releasepolicy

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The weekly scan's extract step writes one result file per image, named for
// the image, with the severity counts the summary reads from its first line.
func TestWeeklyScanExtractWritesOneResultPerImage(t *testing.T) {
	t.Parallel()
	scan := mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "scan")
	steps := sliceValue(t, scan, "steps")
	extract, ok := steps[stepIndex(steps, "Extract severity counts and IDs")].(map[string]any)
	if !ok {
		t.Fatal("the extract step is not a map")
	}
	work := t.TempDir()
	grypeJSON := filepath.Join(work, "grype.json")
	if err := os.WriteFile(grypeJSON, []byte(`{"matches":[{"artifact":{"name":"stdlib"},"vulnerability":{"id":"CVE-0000-0001","severity":"High"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", strings.ReplaceAll(stringValue(t, extract, "run"), "${{ steps.scan.outputs.json }}", grypeJSON))
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "IMAGE=ghcr.io/nvidia/aicr")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("extract: %v\n%s", err, out)
	}
	results, err := filepath.Glob(filepath.Join(work, "scan-results", "*"))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(work, "scan-results", "aicr.txt")
	if !slices.Equal(results, []string{want}) {
		t.Fatalf("extract wrote %v, want only %s", results, want)
	}
	header, _, _ := strings.Cut(string(readFileAt(t, want)), "\n")
	if wantHeader := "aicr: 0 critical, 1 high, 0 medium, 0 low, 0 negligible (0 VEX-suppressed)"; header != wantHeader {
		t.Errorf("result header = %q, want %q", header, wantHeader)
	}
}

// The weekly scan's cleanup deletes this run's scan tags from every GHCR
// package the workflow pushes. A package's name is its path under
// ghcr.io/nvidia, so a name with an "nvidia/" prefix matches no package, and
// the step's error guards would hide the miss while scan tags accumulate.
func TestWeeklyScanCleanupNamesPushedPackages(t *testing.T) {
	t.Parallel()
	jobs := mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs")
	matrix := mapValue(t, mapValue(t, mapValue(t, jobs, "scan"), "strategy"), "matrix")
	pinned := map[string]bool{}
	include, listed := sliceValue(t, matrix, "include"), sliceValue(t, matrix, "image")
	images := make([]string, 0, len(include)+len(listed))
	for _, raw := range include {
		leg, _ := raw.(map[string]any)
		if _, ok := leg["tag"]; ok {
			pinned[fmt.Sprint(leg["image"])] = true
		}
		images = append(images, fmt.Sprint(leg["image"]))
	}
	for _, raw := range listed {
		images = append(images, fmt.Sprint(raw))
	}
	var want []string
	for _, image := range images {
		name, ok := strings.CutPrefix(image, "ghcr.io/nvidia/")
		if pkg := strings.ReplaceAll(name, "/", "%2F"); ok && !pinned[image] && !slices.Contains(want, pkg) {
			want = append(want, pkg)
		}
	}
	slices.Sort(want)

	steps := sliceValue(t, mapValue(t, jobs, "cleanup"), "steps")
	cleanup, ok := steps[stepIndex(steps, "Delete scan images")].(map[string]any)
	if !ok {
		t.Fatal("the cleanup step is not a map")
	}
	work := t.TempDir()
	log := filepath.Join(work, "gh.log")
	if err := os.WriteFile(filepath.Join(work, "gh"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"$*\" >> \"${GH_LOG}\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-c", stringValue(t, cleanup, "run"))
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "PATH="+work+string(os.PathListSeparator)+os.Getenv("PATH"),
		"GH_LOG="+log, "SCAN_TAG=scan-test", "SHA=test")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cleanup: %v\n%s", err, out)
	}
	matches := regexp.MustCompile(`orgs/NVIDIA/packages/container/([^/ ]+)/versions\?`).FindAllStringSubmatch(string(readFileAt(t, log)), -1)
	got := make([]string, 0, len(matches))
	for _, m := range matches {
		got = append(got, m[1])
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("cleanup lists versions of packages %v, want the packages the workflow pushes %v", got, want)
	}
}
