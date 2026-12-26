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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
      matchFileNames: ["recipes/components/*/values.yaml"], // a glob, not a comment
      registryUrls: ["https://example.com/charts"],
      postUpgradeTasks: {
        commands: ["./tools/update-chainsaw-checksums {{{newVersion}}}"],
      },
    },`
	)
	wrap := func(rules ...string) string {
		return "{\n  extends: [\"config:recommended\"],\n  packageRules: [" + strings.Join(rules, "\n") +
			"\n  ],\n  ignoreDeps: [],\n}\n"
	}
	tail := func(cfg, extra string) string {
		return strings.Replace(cfg, "  ignoreDeps: [],", extra+"\n  ignoreDeps: [],", 1)
	}

	tests := []struct {
		name    string
		cfg     string
		wantErr string
	}{
		{"digest rule after the auto-merge rules", wrap(autoMergeRule, digestRule, nestedRule), ""},
		{"digest rule missing", wrap(autoMergeRule, nestedRule), "no packageRules entry"},
		{"digest rule above an auto-merge rule", wrap(digestRule, autoMergeRule), "automerge: true"},
		{"quoted automerge key after the digest rule", wrap(digestRule, "    {\n      \"automerge\": true,\n    },"), "automerge: true"},
		{"single-line auto-merge entry after the digest rule", wrap(digestRule, `    { matchManagers: ["gomod"], automerge: true },`), "automerge: true"},
		{"single-line auto-merge entry above the digest rule", wrap("\n"+`    { matchManagers: ["gomod"], automerge: true },`, digestRule), ""},
		{"group object inside a rule above the digest rule", wrap("\n    {\n      matchManagers: [\"gomod\"],\n      group: {\n        automerge: true,\n      },\n    },", digestRule), "automerge: true"},
		{"one-line group object inside a rule above the digest rule", wrap("\n    {\n      matchManagers: [\"gomod\"],\n      group: { automerge: true },\n    },", digestRule), "automerge: true"},
		{
			"digest rule narrowed to one manager",
			wrap(autoMergeRule, "    {\n      matchUpdateTypes: [\"digest\"],\n      matchManagers: [\"gomod\"],\n      automerge: false,\n    },"),
			"no packageRules entry",
		},
		{"digest rule commented out with //", wrap(autoMergeRule, "    // {\n    //   matchUpdateTypes: [\"digest\"],\n    //   automerge: false,\n    // },"), "no packageRules entry"},
		{"digest rule commented out with /* */", wrap(autoMergeRule, "    /*\n    {\n      matchUpdateTypes: [\"digest\"],\n      automerge: false,\n    },\n    */"), "no packageRules entry"},
		{"top-level automerge", strings.Replace(wrap(digestRule), "  extends:", "  automerge: true,\n  extends:", 1), "automerge: true"},
		{"group config after packageRules", tail(wrap(digestRule), "  group: { automerge: true },"), "automerge: true"},
		{"digest update-type config", tail(wrap(digestRule), "  digest: {\n    automerge: true,\n  },"), "automerge: true"},
		{"auto-merge preset", strings.Replace(wrap(digestRule), `"config:recommended"`, `"config:recommended", ":automergeDigest"`, 1), "reviewedPresets"},
		{"bracket inside a preset ahead of an unreviewed one", strings.Replace(wrap(digestRule), `"config:recommended"`, `"config:recommended", "a]b", ":automergeAll"`, 1), "reviewedPresets"},
		{"unreviewed shared preset", strings.Replace(wrap(digestRule), `"config:recommended"`, `"config:recommended", "github>example/presets"`, 1), "reviewedPresets"},
		{"preset extended inside a rule", wrap(digestRule, `    { matchManagers: ["npm"], extends: [":automergeAll"] },`), "reviewedPresets"},
		{"extends that is not a list", strings.Replace(wrap(digestRule), `extends: ["config:recommended"]`, `extends: "github>example/presets"`, 1), "not a list"},
		{"auto-merge only in comments", tail(wrap(digestRule), "  // automerge: true,\n  /* automerge: true */"), ""},
		{"no packageRules array", "{\n  automerge: false,\n}\n", "no packageRules array"},
		{"unterminated block comment", wrap(digestRule) + "/* automerge: true", "no packageRules array"},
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

// digestAutomergeRule is the packageRules entry, as trimmed lines, that turns
// auto-merge off for every digest update. It takes no other match key, so it
// covers digests from every manager.
var digestAutomergeRule = []string{"{", `matchUpdateTypes: ["digest"],`, "automerge: false,", "}"}

// reviewedPresets are the presets renovate.json5 may extend, each reviewed not
// to turn auto-merge on. Any other preset fails the test until it is reviewed
// and added here.
var reviewedPresets = map[string]bool{
	"config:recommended":            true,
	":semanticCommitTypeAll(chore)": true,
	":semanticCommitScope(deps)":    true,
}

var (
	// automergeTrue matches an automerge: true key, quoted or not; group 1 is
	// the key itself.
	automergeTrue = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])(["']?automerge["']?\s*:\s*true)\b`)
	extendsKey    = regexp.MustCompile(`(?:^|[^A-Za-z0-9_])["']?extends["']?\s*:\s*`)
	stringValue   = regexp.MustCompile(`"([^"\\]*)"|'([^'\\]*)'`)
)

// digestAutomergeProblem reports what is wrong with the rule that keeps
// Renovate digest updates out of GitHub auto-merge, or "" when it holds.
//
// Renovate applies packageRules in order, and merges group config over them
// when it builds a branch (lib/workers/repository/updates/generate.ts). So the
// only safe place for automerge: true is a direct key of a packageRules entry
// above the digest rule, not a nested object such as group, and every preset
// it extends must be one in reviewedPresets. A scan rather than a parse,
// because this module has no JSON5 decoder: it relies on packageRules opening
// on its own "  packageRules: [" line and closing on a "  ]," line, and on the
// digest rule having one key per line. Any other layout fails rather than
// passes.
func digestAutomergeProblem(renovateCfg string) string {
	text := stripJSON5Comments(renovateCfg)
	lines := strings.Split(text, "\n")
	start, end := -1, -1
	for i, line := range lines {
		if start < 0 && line == "  packageRules: [" {
			start = i
		} else if start >= 0 && line == "  ]," {
			end = i
			break
		}
	}
	if start < 0 || end < 0 {
		return ".github/renovate.json5 has no packageRules array opening with a \"  packageRules: [\" line " +
			"and closing with a \"  ],\" line. Update digestAutomergeProblem if the file was only reformatted."
	}

	var body []int
	for i := start + 1; i < end; i++ {
		if strings.TrimSpace(lines[i]) != "" {
			body = append(body, i)
		}
	}
	ruleEnd := -1
	for k := 0; k+len(digestAutomergeRule) <= len(body); k++ {
		match := true
		for j, want := range digestAutomergeRule {
			got := strings.TrimSpace(lines[body[k+j]])
			if got != want && (want != "}" || !strings.HasPrefix(got, want)) {
				match = false
				break
			}
		}
		if match {
			ruleEnd = body[k+len(digestAutomergeRule)-1]
		}
	}
	if ruleEnd < 0 {
		return ".github/renovate.json5 has no packageRules entry that is exactly " +
			"{ matchUpdateTypes: [\"digest\"], automerge: false }. Without it the auto-merge rules arm " +
			"GitHub auto-merge on digest PRs, whose renovate/stability-days check never passes and is not " +
			"required, so they merge before their cooldown (#3784, #4232). Restore the rule, or update " +
			"digestAutomergeRule if it was only reformatted."
	}

	// String contents are blanked in skeleton, so a bracket or brace inside
	// a value such as "{{{newVersion}}}" does not count.
	skeleton := blankStrings(text)
	for _, m := range extendsKey.FindAllStringIndex(text, -1) {
		line := strings.Count(text[:m[1]], "\n") + 1
		rest := text[m[1]:]
		end := strings.IndexByte(skeleton[m[1]:], ']')
		if !strings.HasPrefix(rest, "[") || end < 0 {
			return fmt.Sprintf(".github/renovate.json5 line %d has an extends value that is not a list of "+
				"presets. Update digestAutomergeProblem if the file was only reformatted.", line)
		}
		for _, v := range stringValue.FindAllStringSubmatch(rest[1:end], -1) {
			if preset := v[1] + v[2]; !reviewedPresets[preset] {
				return fmt.Sprintf(".github/renovate.json5 line %d extends %q, which is not in "+
					"reviewedPresets. A preset can arm auto-merge on digest PRs that the digest rule does "+
					"not reach: review it and add it to reviewedPresets, or set what it does in "+
					"packageRules instead.", line, preset)
			}
		}
	}

	// Brace depth 2 is a direct key of a packageRules entry: depth 1 is the
	// top-level object.
	for _, m := range automergeTrue.FindAllStringSubmatchIndex(text, -1) {
		line := strings.Count(text[:m[2]], "\n")
		depth := strings.Count(skeleton[:m[2]], "{") - strings.Count(skeleton[:m[2]], "}")
		if line <= start || line >= ruleEnd || depth != 2 {
			return fmt.Sprintf(".github/renovate.json5 line %d sets automerge: true somewhere other than a "+
				"direct key of a packageRules entry above the rule that turns auto-merge off for digest "+
				"updates. Renovate applies packageRules in order and merges group config over them, so "+
				"that setting can arm auto-merge on digest PRs again. Move it into a packageRules entry "+
				"above the digest rule.", line+1)
		}
	}
	return ""
}

// blankStrings replaces the contents of every string literal with spaces,
// keeping its quotes, newlines and length, so offsets match the input.
func blankStrings(s string) string {
	b := []byte(s)
	var quote byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case quote != 0 && c == '\\' && i+1 < len(b):
			b[i] = ' '
			i++
			if b[i] != '\n' {
				b[i] = ' '
			}
		case quote != 0 && c == quote:
			quote = 0
		case quote != 0:
			if c != '\n' {
				b[i] = ' '
			}
		case c == '"' || c == '\'':
			quote = c
		}
	}
	return string(b)
}

// stripJSON5Comments blanks // and /* */ comments outside string literals,
// keeping every newline so line numbers survive. An unterminated block
// comment returns "", which no layout check accepts.
func stripJSON5Comments(s string) string {
	var b strings.Builder
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			b.WriteByte(c)
			if c == '\\' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
			b.WriteByte(c)
		case strings.HasPrefix(s[i:], "//"):
			for i+1 < len(s) && s[i+1] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			n := strings.Index(s[i+2:], "*/")
			if n < 0 {
				return ""
			}
			b.WriteString(strings.Repeat("\n", strings.Count(s[i:i+2+n], "\n")))
			i += n + 3
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}
