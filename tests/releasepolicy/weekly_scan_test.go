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

// The weekly scan reads each operator image once per architecture, as the
// release's operator checks do, and keeps the two results apart, so a finding
// in either platform's image reaches the run's artifacts and the summary.
func TestWeeklyScanCoversOperatorImagesPerArch(t *testing.T) {
	t.Parallel()
	scan := mapValue(t, mapValue(t, loadYAML(t, ".github/workflows/vuln-scan-images.yaml"), "jobs"), "scan")
	matrix := mapValue(t, mapValue(t, scan, "strategy"), "matrix")
	images := sliceValue(t, matrix, "image")
	include := sliceValue(t, matrix, "include")
	for _, image := range []string{"ghcr.io/nvidia/aicr-operator", "ghcr.io/nvidia/aicr-registry"} {
		for _, raw := range images {
			if fmt.Sprint(raw) == image {
				t.Errorf("%s has a leg with no architecture; list it per architecture under include", image)
			}
		}
		var arches []string
		for _, raw := range include {
			leg, ok := raw.(map[string]any)
			if ok && fmt.Sprint(leg["image"]) == image {
				arches = append(arches, fmt.Sprint(leg["arch"]))
			}
		}
		slices.Sort(arches)
		if !slices.Equal(arches, []string{"amd64", "arm64"}) {
			t.Errorf("%s is scanned on %v, want [amd64 arm64]", image, arches)
		}
	}

	steps := sliceValue(t, scan, "steps")
	scanStep, ok := steps[stepIndex(steps, "Scan container image")].(map[string]any)
	if !ok {
		t.Fatal("the scan step is not a map")
	}
	env, _ := scanStep["env"].(map[string]any)
	if !strings.Contains(fmt.Sprint(env["GRYPE_PLATFORM"]), "matrix.arch") {
		t.Errorf("the scan step must pass matrix.arch to grype as GRYPE_PLATFORM, got %q", env["GRYPE_PLATFORM"])
	}
	with, _ := scanStep["with"].(map[string]any)
	if !strings.Contains(fmt.Sprint(with["image"]), "matrix.arch") {
		t.Errorf("an architecture's leg must read the image from the registry, which selects the platform; image input is %q", with["image"])
	}

	extract, ok := steps[stepIndex(steps, "Extract severity counts and IDs")].(map[string]any)
	if !ok {
		t.Fatal("the extract step is not a map")
	}
	work := t.TempDir()
	grypeJSON := filepath.Join(work, "grype.json")
	if err := os.WriteFile(grypeJSON, []byte(`{"matches":[{"artifact":{"name":"stdlib"},"vulnerability":{"id":"CVE-0000-0001","severity":"High"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(stringValue(t, extract, "run"), "${{ steps.scan.outputs.json }}", grypeJSON)
	for _, arch := range []string{"amd64", "arm64"} {
		cmd := exec.Command("bash", "-c", script)
		cmd.Dir = work
		cmd.Env = append(os.Environ(), "IMAGE=ghcr.io/nvidia/aicr-operator", "ARCH="+arch)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("extract for %s: %v\n%s", arch, err, out)
		}
	}
	results, err := filepath.Glob(filepath.Join(work, "scan-results", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	headers := make([]string, 0, len(results))
	for _, f := range results {
		headers = append(headers, strings.SplitN(string(readFileAt(t, f)), ":", 2)[0])
	}
	slices.Sort(headers)
	if want := []string{"aicr-operator amd64", "aicr-operator arm64"}; !slices.Equal(headers, want) {
		t.Errorf("per-architecture results are %v, want %v", headers, want)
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
