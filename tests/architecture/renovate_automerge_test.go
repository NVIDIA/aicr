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

package architecture

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRenovateDigestUpdatesNeverAutomerge keeps digest updates in
// .github/renovate.json5 out of GitHub auto-merge. Their
// renovate/stability-days check never passes and is not required on main, so
// an auto-merged digest PR lands as soon as its gate passes, before its
// cooldown (#3784, #4232).
func TestRenovateDigestUpdatesNeverAutomerge(t *testing.T) {
	path := filepath.Join(repoRoot(t), ".github", "renovate.json5")
	cfg, err := os.ReadFile(path) //nolint:gosec // repo-relative path
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if problem := digestAutomergeProblem(string(cfg)); problem != "" {
		t.Error(problem)
	}
}

func TestDigestAutomergeProblem(t *testing.T) {
	const (
		autoMergeRule = `
    {
      matchUpdateTypes: ["patch", "pin", "digest"],
      matchManagers: ["gomod"],
      automerge: true,
    },`
		digestRule = `
    // Digest updates never auto-merge.
    {
      matchUpdateTypes: ["digest"],
      automerge: false,
    },`
		nestedRule = `
    {
      matchDepNames: ["kyverno/chainsaw"],
      postUpgradeTasks: {
        commands: ["./tools/update-chainsaw-checksums {{{newVersion}}}"],
      },
    },`
	)
	wrap := func(rules ...string) string {
		return "{\n  automerge: false,\n  packageRules: [" + strings.Join(rules, "\n") + "\n  ],\n  ignoreDeps: [],\n}\n"
	}

	tests := []struct {
		name    string
		cfg     string
		wantErr string
	}{
		{"digest rule after the auto-merge rules", wrap(autoMergeRule, digestRule, nestedRule), ""},
		{"digest rule missing", wrap(autoMergeRule, nestedRule), "no packageRules entry"},
		{"digest rule above an auto-merge rule", wrap(digestRule, autoMergeRule), "a later packageRules entry"},
		{"quoted automerge key after the digest rule", wrap(digestRule, "    {\n      \"automerge\": true,\n    },"), "a later packageRules entry"},
		{
			"digest rule narrowed to one manager",
			wrap(autoMergeRule, "    {\n      matchUpdateTypes: [\"digest\"],\n      matchManagers: [\"gomod\"],\n      automerge: false,\n    },"),
			"no packageRules entry",
		},
		{"commented-out digest rule", wrap(autoMergeRule, "    // {\n    //   matchUpdateTypes: [\"digest\"],\n    //   automerge: false,\n    // },"), "no packageRules entry"},
		{"auto-merge outside packageRules", strings.Replace(wrap(digestRule), "automerge: false", "automerge: true", 1), ""},
		{"no packageRules array", "{\n  automerge: false,\n}\n", "no packageRules array"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := digestAutomergeProblem(tt.cfg)
			if tt.wantErr == "" {
				if got != "" {
					t.Errorf("want no problem, got %q", got)
				}
				return
			}
			if !strings.Contains(got, tt.wantErr) {
				t.Errorf("want a problem containing %q, got %q", tt.wantErr, got)
			}
		})
	}
}

// digestAutomergeRule is the packageRules entry, as non-comment trimmed lines,
// that turns auto-merge off for every digest update. It takes no other match
// key, so it covers digests from every manager.
var digestAutomergeRule = []string{"{", `matchUpdateTypes: ["digest"],`, "automerge: false,"}

// digestAutomergeProblem reports what is wrong with the rule that keeps
// Renovate digest updates out of GitHub auto-merge, or "" when it holds.
// Renovate applies packageRules in order, so the rule must exist and no later
// entry may set automerge: true. The scan is line-based like kustomizeRules
// and relies on the same layout: packageRules opens on its own line at
// two-space indent, closes on a "  ]," line, and each key sits on its own line.
func digestAutomergeProblem(renovateCfg string) string {
	lines, ok := packageRulesLines(renovateCfg)
	if !ok {
		return ".github/renovate.json5 has no packageRules array opening with a \"  packageRules: [\" line " +
			"and closing with a \"  ],\" line. Update packageRulesLines if the file was only reformatted."
	}
	end := -1
	for i := 0; i+len(digestAutomergeRule) < len(lines); i++ {
		next := lines[i+len(digestAutomergeRule)]
		if slices.Equal(lines[i:i+len(digestAutomergeRule)], digestAutomergeRule) && strings.HasPrefix(next, "}") {
			end = i + len(digestAutomergeRule)
		}
	}
	if end < 0 {
		return ".github/renovate.json5 has no packageRules entry that is exactly " +
			"{ matchUpdateTypes: [\"digest\"], automerge: false }. Without it the auto-merge rules arm " +
			"GitHub auto-merge on digest PRs, whose renovate/stability-days check never passes and is not " +
			"required, so they merge before their cooldown (#3784, #4232). Restore the rule, or update " +
			"digestAutomergeRule if it was only reformatted."
	}
	for _, line := range lines[end+1:] {
		key := strings.NewReplacer(" ", "", `"`, "", "'", "").Replace(line)
		if strings.HasPrefix(key, "automerge:true") {
			return ".github/renovate.json5 has a later packageRules entry with automerge: true after the rule " +
				"that turns auto-merge off for digest updates. Renovate applies rules in order, so that entry " +
				"can arm auto-merge on digest PRs again. Move the digest rule below it."
		}
	}
	return ""
}

// packageRulesLines returns the trimmed non-comment, non-blank lines of the
// packageRules array, and whether the array was found and closed.
func packageRulesLines(cfg string) ([]string, bool) {
	var out []string
	in := false
	for line := range strings.SplitSeq(cfg, "\n") {
		switch {
		case !in && line == "  packageRules: [":
			in = true
		case in && line == "  ],":
			return out, true
		case in:
			trimmed := strings.TrimSpace(line)
			if trimmed != "" && !strings.HasPrefix(trimmed, "//") {
				out = append(out, trimmed)
			}
		}
	}
	return nil, false
}
