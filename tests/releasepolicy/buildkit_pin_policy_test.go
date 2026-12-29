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
	"strconv"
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

// TestBuildKitPinIsRenovateTracked runs the `# renovate-image:` matchString from
// .github/renovate.json5 over .settings.yaml. A pin Renovate cannot see is never
// moved, and the daemon then misses security fixes with nothing reporting it.
func TestBuildKitPinIsRenovateTracked(t *testing.T) {
	t.Parallel()

	var matchers []*regexp.Regexp
	files := ""
	for _, line := range strings.Split(string(readFile(t, ".github/renovate.json5")), "\n") {
		if strings.Contains(line, "managerFilePatterns:") {
			files = strings.TrimSpace(line)
		}
		literal := strings.TrimSuffix(strings.TrimSpace(line), ",")
		if !strings.HasPrefix(literal, `"# renovate-image: `) {
			continue
		}
		pattern, err := strconv.Unquote(literal)
		if err != nil {
			t.Fatalf("unquote matchString %s: %v", literal, err)
		}
		matcher, err := regexp.Compile(pattern)
		if err != nil {
			t.Fatalf("compile matchString %q: %v", pattern, err)
		}
		matchers = append(matchers, matcher)
		if want := `managerFilePatterns: ["/^\\.settings\\.yaml$/"],`; files != want {
			t.Errorf("the renovate-image manager reads %s, want %s", files, want)
		}
	}
	if len(matchers) != 1 {
		t.Fatalf("renovate.json5 has %d renovate-image matchStrings, want 1", len(matchers))
	}

	matcher := matchers[0]
	groupOf := func(match []string, name string) string {
		index := matcher.SubexpIndex(name)
		if index < 0 {
			t.Fatalf("the renovate-image matchString has no %s group", name)
		}
		return match[index]
	}
	// Other images may use the same annotation, so only BuildKit's is counted.
	var matches [][]string
	for _, match := range matcher.FindAllStringSubmatch(string(readFile(t, ".settings.yaml")), -1) {
		if groupOf(match, "depName") == "moby/buildkit" {
			matches = append(matches, match)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("the renovate-image matchString finds moby/buildkit in .settings.yaml %d times, want 1", len(matches))
	}
	group := func(name string) string { return groupOf(matches[0], name) }
	for name, want := range map[string]string{"datasource": "docker", "depType": "build_tools"} {
		if got := group(name); got != want {
			t.Errorf("Renovate reads %s %q, want %q", name, got, want)
		}
	}
	pin := stringValue(t, mapValue(t, loadYAML(t, ".settings.yaml"), "build_tools"), "buildkit_image")
	if got := "moby/buildkit:" + group("currentValue") + "@" + group("currentDigest"); got != pin {
		t.Errorf("Renovate reads the pin as %s, want %s", got, pin)
	}
}

// TestSetupBuildxWiring checks that the script reads the .settings.yaml pin and
// the caller's input, and that buildx gets what the script resolved. The step
// ids matter as much as the expressions: a reference to a missing id is empty.
// Without the buildkit id, buildx falls back to its mutable default image;
// without the versions id, the resolve step fails.
func TestSetupBuildxWiring(t *testing.T) {
	t.Parallel()

	steps := sliceValue(t, mapValue(t, loadYAML(t, setupBuildxFile), "runs"), "steps")
	for name, want := range map[string]string{"Load versions": "versions", "Resolve BuildKit configuration": "buildkit"} {
		index := stepIndex(steps, name)
		if index < 0 {
			t.Fatalf("%s has no step %q", setupBuildxFile, name)
		}
		if got := steps[index].(map[string]any)["id"]; got != want {
			t.Errorf("%s step %q id = %v, want %q", setupBuildxFile, name, got, want)
		}
	}
	for _, tt := range []struct {
		step, section string
		want          map[string]string
	}{
		{"Resolve BuildKit configuration", "env", map[string]string{
			"BUILDKIT_IMAGE": "${{ steps.versions.outputs.buildkit_image }}",
			"MIRROR_HOST":    "${{ steps.versions.outputs.dockerhub_mirror_host }}",
			"USE_MIRROR":     "${{ inputs.dockerhub_mirror }}",
		}},
		{"Setup Docker Buildx", "with", map[string]string{
			"driver-opts":             "image=${{ steps.buildkit.outputs.image }}",
			"buildkitd-config-inline": "${{ steps.buildkit.outputs.config }}",
		}},
	} {
		index := stepIndex(steps, tt.step)
		if index < 0 {
			t.Fatalf("%s has no step %q", setupBuildxFile, tt.step)
		}
		section := mapValue(t, steps[index].(map[string]any), tt.section)
		for key, want := range tt.want {
			if section[key] != want {
				t.Errorf("%s step %q %s = %v, want %q", setupBuildxFile, tt.step, key, section[key], want)
			}
		}
	}
}

// TestSetupBuildxResolvesPinnedImage runs the setup-buildx script: the daemon
// image is the pin, from Docker Hub or the mirror as asked, and anything but a
// version tag with a digest is refused.
func TestSetupBuildxResolvesPinnedImage(t *testing.T) {
	t.Parallel()

	const (
		mirror = "mirror.example"
		digest = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		pin    = "moby/buildkit:v1.2.3" + digest
	)
	script := compositeStep(t, setupBuildxFile, "Resolve BuildKit configuration")
	tests := []struct {
		name, image, useMirror string
		wantImage, wantConfig  string
		wantError              string
	}{
		{name: "docker hub", image: pin, useMirror: "false", wantImage: "docker.io/" + pin},
		{name: "mirror", image: pin, useMirror: "true", wantImage: mirror + "/" + pin,
			wantConfig: "[registry.\"docker.io\"]\n  mirrors = [\"" + mirror + "\"]"},
		{name: "missing pin", image: "null", useMirror: "false", wantError: "build_tools.buildkit_image must be"},
		{name: "empty pin", image: "", useMirror: "false", wantError: "build_tools.buildkit_image must be"},
		{name: "no digest", image: "moby/buildkit:v1.2.3", useMirror: "true", wantError: "build_tools.buildkit_image must be"},
		{name: "short digest", image: "moby/buildkit:v1.2.3@sha256:0123", useMirror: "false", wantError: "build_tools.buildkit_image must be"},
		{name: "moving tag", image: "moby/buildkit:buildx-stable-1" + digest, useMirror: "false", wantError: "build_tools.buildkit_image must be"},
		{name: "registry host", image: "docker.io/" + pin, useMirror: "false", wantError: "build_tools.buildkit_image must be"},
		{name: "another repository", image: "example/buildkit:v1.2.3" + digest, useMirror: "false", wantError: "build_tools.buildkit_image must be"},
		{name: "unknown mirror value", image: pin, useMirror: "yes", wantError: "dockerhub_mirror must be true or false"},
		{name: "empty mirror value", image: pin, useMirror: "", wantError: "dockerhub_mirror must be true or false"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			outputs, log, err := runStep(t, script, t.TempDir(),
				"BUILDKIT_IMAGE="+tt.image, "MIRROR_HOST="+mirror, "USE_MIRROR="+tt.useMirror)
			if tt.wantError != "" {
				if err == nil || !strings.Contains(log, tt.wantError) {
					t.Errorf("error = %v, log %q, want a failure naming %q", err, log, tt.wantError)
				}
				if len(outputs) != 0 {
					t.Errorf("outputs = %v, want none", outputs)
				}
				return
			}
			if err != nil {
				t.Fatalf("script failed: %v\n%s", err, log)
			}
			if outputs["image"] != tt.wantImage {
				t.Errorf("image = %q, want %q", outputs["image"], tt.wantImage)
			}
			if config, ok := outputs["config"]; !ok || config != tt.wantConfig {
				t.Errorf("config = %q (set %v), want %q", config, ok, tt.wantConfig)
			}
		})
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
