// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const (
	setupBuildxUpstream = "docker/setup-buildx-action"
	setupBuildxLocal    = "./.github/actions/setup-buildx"
	setupBuildxFile     = ".github/actions/setup-buildx/action.yml"
)

// buildKitPin matches the annotated build_tools.buildkit_image line. The
// annotation must sit directly above the value or Renovate stops tracking it.
var buildKitPin = regexp.MustCompile(
	`(?m)^  # renovate-image: datasource=docker depName=moby/buildkit depType=build_tools\n` +
		`  buildkit_image: 'moby/buildkit:v\d+\.\d+\.\d+@sha256:[a-f0-9]{64}'$`)

// buildKitImageOutput matches each line of the setup-buildx script that sets
// the daemon image; group 1 is the reference.
var buildKitImageOutput = regexp.MustCompile(`(?m)^\s*echo "image=([^"]*)"`)

// TestBuildxSetupsPinBuildKit keeps every buildx setup on the BuildKit daemon
// image pinned by digest in .settings.yaml (#4295). Used directly,
// docker/setup-buildx-action starts the daemon from a mutable tag, so a
// repointed tag would change what builds the published images with no diff.
func TestBuildxSetupsPinBuildKit(t *testing.T) {
	t.Parallel()

	if !buildKitPin.Match(readFile(t, ".settings.yaml")) {
		t.Errorf(".settings.yaml build_tools.buildkit_image must be moby/buildkit:vX.Y.Z@sha256:<digest> "+
			"directly below its renovate-image annotation; want a match for %s", buildKitPin)
	}

	root := repositoryRoot(t)
	upstream, local := 0, 0
	for _, dir := range []string{".github/workflows", ".github/actions"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			ext := filepath.Ext(path)
			if entry.IsDir() || (ext != ".yaml" && ext != ".yml") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			for _, step := range stepsUsing(loadYAML(t, rel)) {
				uses, _ := step["uses"].(string)
				if strings.TrimSuffix(uses, "/") == setupBuildxLocal {
					local++
				}
				if !strings.HasPrefix(strings.ToLower(uses), setupBuildxUpstream+"@") {
					continue
				}
				if rel != setupBuildxFile {
					t.Errorf("%s uses %s directly, which starts BuildKit from a mutable tag; use %s",
						rel, setupBuildxUpstream, setupBuildxLocal)
					continue
				}
				upstream++
				with, _ := step["with"].(map[string]any)
				if got, want := with["driver-opts"], "image=${{ steps.buildkit.outputs.image }}"; got != want {
					t.Errorf("%s driver-opts = %v, want %q", rel, got, want)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	if upstream != 1 {
		t.Errorf("%s has %d %s steps, want 1", setupBuildxFile, upstream, setupBuildxUpstream)
	}
	if local == 0 {
		t.Errorf("no workflow uses %s; this guard would be vacuous", setupBuildxLocal)
	}
}

// TestSetupBuildxResolvesPinnedImage checks that the image setup-buildx hands
// to the daemon comes from the .settings.yaml pin on every branch of its
// script, so an edit to the action cannot bring back a mutable tag.
func TestSetupBuildxResolvesPinnedImage(t *testing.T) {
	t.Parallel()

	runs := mapValue(t, loadYAML(t, setupBuildxFile), "runs")
	steps, _ := runs["steps"].([]any)
	found := false
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		if step["id"] != "buildkit" {
			continue
		}
		found = true
		env, _ := step["env"].(map[string]any)
		if got, want := env["BUILDKIT_IMAGE"], "${{ steps.versions.outputs.buildkit_image }}"; got != want {
			t.Errorf("%s BUILDKIT_IMAGE = %v, want %q", setupBuildxFile, got, want)
		}
		script, _ := step["run"].(string)
		images := buildKitImageOutput.FindAllStringSubmatch(script, -1)
		if len(images) == 0 || len(images) != strings.Count(script, "image=") {
			t.Errorf("%s: read %d of %d image= outputs; teach this guard the new form",
				setupBuildxFile, len(images), strings.Count(script, "image="))
		}
		for _, image := range images {
			if !strings.HasSuffix(image[1], "/${BUILDKIT_IMAGE}") {
				t.Errorf("%s sets the daemon image to %q, want <registry>/${BUILDKIT_IMAGE}", setupBuildxFile, image[1])
			}
		}
	}
	if !found {
		t.Errorf("%s has no step with id buildkit", setupBuildxFile)
	}
}

// stepsUsing returns every mapping with a uses key, at any depth, so workflow
// jobs and composite actions are read the same way.
func stepsUsing(node any) []map[string]any {
	var steps []map[string]any
	switch v := node.(type) {
	case map[string]any:
		if _, ok := v["uses"]; ok {
			steps = append(steps, v)
		}
		for _, child := range v {
			steps = append(steps, stepsUsing(child)...)
		}
	case []any:
		for _, child := range v {
			steps = append(steps, stepsUsing(child)...)
		}
	}
	return steps
}
