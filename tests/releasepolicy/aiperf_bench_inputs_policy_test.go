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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// aiperfBenchFilter is the merge gate path filter that decides whether a pull
// request builds the aiperf-bench image.
const aiperfBenchFilter = "aiperf"

// TestMergeGateWatchesAIPerfBenchInputs checks that the merge gate's aiperf
// path filter matches the Dockerfile and every build-context file it COPYs or
// ADDs. A source the filter misses lets a pull request that edits only that
// file skip the build and pass; the break first shows on the push to main.
func TestMergeGateWatchesAIPerfBenchInputs(t *testing.T) {
	patterns := aiperfBenchFilterPatterns(t)
	sources := dockerfileContextSources(t, aiperfBenchDockerfile)
	if len(sources) == 0 {
		t.Fatalf("found no COPY or ADD source in %s; this guard would be vacuous", aiperfBenchDockerfile)
	}

	root := repositoryRoot(t)
	for _, source := range append([]string{aiperfBenchDockerfile}, sources...) {
		probe := source
		if info, err := os.Stat(filepath.Join(root, source)); err == nil && info.IsDir() {
			// A directory source sends everything below it, so the filter
			// must match files under it, not only the directory name.
			probe = strings.TrimSuffix(source, "/") + "/probe"
		}
		matched := false
		for _, re := range patterns {
			if re.MatchString(probe) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("%s builds from %s, which the %s filter in merge-gate.yaml does not match",
				aiperfBenchDockerfile, source, aiperfBenchFilter)
		}
	}
}

// aiperfBenchFilterPatterns returns the aiperf filter's globs, compiled.
func aiperfBenchFilterPatterns(t *testing.T) []*regexp.Regexp {
	t.Helper()
	jobs, ok := loadYAML(t, filepath.Join(".github", "workflows", "merge-gate.yaml"))["jobs"].(map[string]any)
	if !ok {
		t.Fatal("merge-gate.yaml has no jobs map")
	}
	var found []string
	for _, rawJob := range jobs {
		job, _ := rawJob.(map[string]any)
		steps, _ := job["steps"].([]any)
		for _, rawStep := range steps {
			step, _ := rawStep.(map[string]any)
			with, _ := step["with"].(map[string]any)
			text, _ := with["filters"].(string)
			if text == "" {
				continue
			}
			var filters map[string][]string
			if err := yaml.Unmarshal([]byte(text), &filters); err != nil {
				t.Fatalf("parse merge-gate.yaml paths-filter filters: %v", err)
			}
			if f, ok := filters[aiperfBenchFilter]; ok {
				if found != nil {
					t.Fatalf("merge-gate.yaml defines the %s filter more than once", aiperfBenchFilter)
				}
				found = f
			}
		}
	}
	if len(found) == 0 {
		t.Fatalf("merge-gate.yaml has no %s path filter", aiperfBenchFilter)
	}
	patterns := make([]*regexp.Regexp, 0, len(found))
	for _, glob := range found {
		patterns = append(patterns, globRegexp(glob))
	}
	return patterns
}

// dockerfileContextSources returns the build-context sources of every COPY
// and ADD instruction in the Dockerfile, skipping those that copy from
// another stage or image (--from). Forms this parser cannot read fail the
// test rather than being skipped.
func dockerfileContextSources(t *testing.T, dockerfile string) []string {
	t.Helper()
	data := readFile(t, dockerfile)
	joined := strings.ReplaceAll(string(data), "\\\n", " ")

	var sources []string
	for _, line := range strings.Split(joined, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		instruction := strings.ToUpper(fields[0])
		if instruction != "COPY" && instruction != "ADD" {
			continue
		}
		args := fields[1:]
		fromStage := false
		for len(args) > 0 && strings.HasPrefix(args[0], "--") {
			if strings.HasPrefix(args[0], "--from") {
				fromStage = true
			}
			args = args[1:]
		}
		if fromStage {
			continue
		}
		if len(args) < 2 || strings.HasPrefix(args[0], "[") || strings.HasPrefix(args[0], "<<") {
			t.Fatalf("%s: cannot read %q; teach this guard that form", dockerfile, strings.TrimSpace(line))
		}
		for _, source := range args[:len(args)-1] {
			if strings.ContainsAny(source, "*?[") {
				t.Fatalf("%s: wildcard source %q is not supported by this guard", dockerfile, source)
			}
			sources = append(sources, strings.TrimPrefix(source, "./"))
		}
	}
	return sources
}

// globRegexp compiles a paths-filter glob: ** crosses directories, * and ?
// stay within one path segment.
func globRegexp(glob string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(glob); i++ {
		switch {
		case strings.HasPrefix(glob[i:], "**"):
			b.WriteString(".*")
			i++
		case glob[i] == '*':
			b.WriteString("[^/]*")
		case glob[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(string(glob[i])))
		}
	}
	b.WriteString("$")
	return regexp.MustCompile(b.String())
}
