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

package trustpolicy

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const sanBase = "https://github.com/NVIDIA/aicr/.github/workflows/"

func lanes() []string {
	return []string{"uat-aws", "uat-gcp", "uat-azure", "uat-kind"}
}

func TestFirstPartyLanePins(t *testing.T) {
	tests := []struct {
		workflow string
		identity string
	}{
		{"uat-aws", `^https://github\.com/NVIDIA/aicr/\.github/workflows/uat-aws\.yaml@refs/heads/.+$`},
		{"uat-gcp", `^https://github\.com/NVIDIA/aicr/\.github/workflows/uat-gcp\.yaml@refs/heads/.+$`},
		{"uat-azure", `^https://github\.com/NVIDIA/aicr/\.github/workflows/uat-azure\.yaml@refs/heads/.+$`},
		{"uat-kind", `^https://github\.com/NVIDIA/aicr/\.github/workflows/uat-kind\.yaml@refs/heads/.+$`},
	}
	for _, tt := range tests {
		t.Run(tt.workflow, func(t *testing.T) {
			rule, err := FirstParty([]string{tt.workflow}, []string{"*"})
			if err != nil {
				t.Fatalf("FirstParty() error = %v", err)
			}
			if rule.Issuer != FirstPartyIssuer {
				t.Errorf("Issuer = %q, want %q", rule.Issuer, FirstPartyIssuer)
			}
			if rule.Identity != tt.identity {
				t.Errorf("Identity = %q, want %q", rule.Identity, tt.identity)
			}
		})
	}
}

// TestFirstPartySourceRepository pins that every first-party rule also
// requires the run's source repository to be NVIDIA/aicr, as defense in depth
// for reusable workflows.
func TestFirstPartySourceRepository(t *testing.T) {
	// The value the v1.5.0 release certificate records.
	if FirstPartySourceRepository != "https://github.com/NVIDIA/aicr" {
		t.Errorf("FirstPartySourceRepository = %q, want %q", FirstPartySourceRepository, "https://github.com/NVIDIA/aicr")
	}
	tests := []struct {
		name      string
		workflows []string
		branches  []string
	}{
		{"one workflow on any branch", []string{"uat-aws"}, []string{"*"}},
		{"one workflow on a literal branch", []string{"uat-gcp"}, []string{"main"}},
		{"every lane on several branches", lanes(), []string{"main", "release/*"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := FirstParty(tt.workflows, tt.branches)
			if err != nil {
				t.Fatalf("FirstParty() error = %v", err)
			}
			if rule.SourceRepository != FirstPartySourceRepository {
				t.Errorf("SourceRepository = %q, want %q", rule.SourceRepository, FirstPartySourceRepository)
			}
		})
	}
}

func TestFirstPartyRejects(t *testing.T) {
	workflow := []string{"uat-aws"}
	branch := []string{"main"}
	tests := []struct {
		name      string
		workflows []string
		branches  []string
		want      string
	}{
		{"nil workflows", nil, branch, "workflows"},
		{"empty workflows", []string{}, branch, "workflows"},
		{"nil branches", workflow, nil, "branches"},
		{"empty branches", workflow, []string{}, "branches"},
		{"duplicate workflow", []string{"uat-aws", "uat-aws"}, branch, `"uat-aws"`},
		{"duplicate branch", workflow, []string{"main", "main"}, `"main"`},
		{"empty workflow", []string{""}, branch, `""`},
		{"uppercase workflow", []string{"UAT-aws"}, branch, `"UAT-aws"`},
		{"workflow with extension", []string{"uat-aws.yaml"}, branch, `"uat-aws.yaml"`},
		{"workflow with regexp", []string{"uat-.*"}, branch, `"uat-.*"`},
		{"workflow with leading hyphen", []string{"-uat"}, branch, `"-uat"`},
		{"workflow with trailing hyphen", []string{"uat-"}, branch, `"uat-"`},
		{"workflow with double hyphen", []string{"uat--aws"}, branch, `"uat--aws"`},
		{"workflow with trailing newline", []string{"uat-aws\n"}, branch, `"uat-aws\n"`},
		{"second workflow bad", []string{"uat-aws", "a/b"}, branch, `"a/b"`},
		{"empty branch", workflow, []string{""}, `""`},
		{"full ref", workflow, []string{"refs/heads/main"}, `"refs/heads/main"`},
		{"space", workflow, []string{"ma in"}, `"ma in"`},
		{"tab", workflow, []string{"main\t"}, `"main\t"`},
		{"unicode space", workflow, []string{"main\u00a0"}, `"main\u00a0"`},
		{"control character", workflow, []string{"main\x01"}, `"main\x01"`},
		{"invalid UTF-8", workflow, []string{"main\xff"}, `"main\xff"`},
		{"question mark", workflow, []string{"main?"}, `"main?"`},
		{"open bracket", workflow, []string{"a["}, `"a["`},
		{"close bracket", workflow, []string{"a]"}, `"a]"`},
		{"open brace", workflow, []string{"a{"}, `"a{"`},
		{"close brace", workflow, []string{"a}"}, `"a}"`},
		{"open paren", workflow, []string{"a("}, `"a("`},
		{"close paren", workflow, []string{"a)"}, `"a)"`},
		{"pipe", workflow, []string{"a|b"}, `"a|b"`},
		{"backslash", workflow, []string{`a\b`}, `"a\\b"`},
		{"caret", workflow, []string{"^main"}, `"^main"`},
		{"dollar", workflow, []string{"main$"}, `"main$"`},
		{"plus", workflow, []string{"a+"}, `"a+"`},
		{"leading star", workflow, []string{"*-rc"}, `"*-rc"`},
		{"middle star", workflow, []string{"release/*/x"}, `"release/*/x"`},
		{"double star", workflow, []string{"release/**"}, `"release/**"`},
		{"star after another branch", workflow, []string{"main", "*"}, `"*"`},
		{"star before another branch", workflow, []string{"*", "main"}, `"*"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := FirstParty(tt.workflows, tt.branches)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
			if rule != (KeylessRule{}) {
				t.Errorf("rule = %+v, want zero value", rule)
			}
		})
	}
}

func TestFirstPartyBoundaries(t *testing.T) {
	tests := []struct {
		name   string
		branch string
		san    string
		want   bool
	}{
		{"prefix admits child", "release/*", "uat-aws.yaml@refs/heads/release/1.6", true},
		{"prefix refuses bare prefix", "release/*", "uat-aws.yaml@refs/heads/release/", false},
		{"prefix refuses other branch", "release/*", "uat-aws.yaml@refs/heads/main", false},
		{"prefix refuses other workflow", "release/*", "uat-awsx.yaml@refs/heads/release/1.6", false},
		{"literal admits itself", "release/1.6", "uat-aws.yaml@refs/heads/release/1.6", true},
		{"literal dot is quoted", "release/1.6", "uat-aws.yaml@refs/heads/release/1x6", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := FirstParty([]string{"uat-aws"}, []string{tt.branch})
			if err != nil {
				t.Fatalf("FirstParty() error = %v", err)
			}
			if got := regexp.MustCompile(rule.Identity).MatchString(sanBase + tt.san); got != tt.want {
				t.Errorf("%q matches %q = %v, want %v", rule.Identity, tt.san, got, tt.want)
			}
		})
	}
}

func sampleSANs() []string {
	prefixes := []string{
		"https://github.com/NVIDIA/aicr",
		"https://github.com/nvidia/aicr",
		"https://github.com/NVIDIA/aicr-fork",
	}
	workflows := []string{"uat-aws", "uat-gcp", "uat-azure", "uat-kind", "uat-kind-sim", "uat-awsx", "xuat-aws"}
	suffixes := []string{".yaml", ".yml"}
	refs := []string{
		"refs/heads/main", "refs/heads/mainx", "refs/heads/release/1.6",
		"refs/heads/release/", "refs/heads/feature/x", "refs/tags/v1.6.0",
	}
	sans := make([]string, 0, len(prefixes)*len(workflows)*len(suffixes)*len(refs))
	for _, prefix := range prefixes {
		for _, workflow := range workflows {
			for _, suffix := range suffixes {
				for _, ref := range refs {
					sans = append(sans, prefix+"/.github/workflows/"+workflow+suffix+"@"+ref)
				}
			}
		}
	}
	return sans
}

func readRepoFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(path)))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func workflowPin(t *testing.T, path string) string {
	t.Helper()
	line := regexp.MustCompile(`^\s*FIRST_PARTY_IDENTITY:\s*'(.+)'\s*$`)
	var found []string
	for _, l := range strings.Split(string(readRepoFile(t, path)), "\n") {
		if m := line.FindStringSubmatch(l); m != nil {
			found = append(found, m[1])
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: found %d FIRST_PARTY_IDENTITY lines, want 1", path, len(found))
	}
	return found[0]
}

func TestFirstPartyEquivalence(t *testing.T) {
	type pinCopy struct {
		name      string
		pattern   string
		workflows []string
		branches  []string
	}
	var allowlist struct {
		FirstParty []struct {
			Label           string `yaml:"label"`
			IdentityPattern string `yaml:"identityPattern"`
		} `yaml:"firstParty"`
	}
	if err := yaml.Unmarshal(readRepoFile(t, "recipes/evidence/allowlist.yaml"), &allowlist); err != nil {
		t.Fatalf("decode allowlist: %v", err)
	}
	if len(allowlist.FirstParty) == 0 {
		t.Fatal("allowlist has no firstParty entries")
	}

	fixed := []pinCopy{
		{
			name: "classify.go",
			// Unexported in pkg/evidence/project/classify.go.
			pattern:   `^https://github\.com/NVIDIA/aicr/\.github/workflows/uat-(aws|gcp|azure)\.yaml@refs/heads/.+$`,
			workflows: []string{"uat-aws", "uat-gcp", "uat-azure"},
			branches:  []string{"*"},
		},
		{
			name:      "evidence-ingest.yaml",
			pattern:   workflowPin(t, ".github/workflows/evidence-ingest.yaml"),
			workflows: lanes(),
			branches:  []string{"*"},
		},
		{
			name:      "testgrid-publish.yml",
			pattern:   workflowPin(t, ".github/workflows/testgrid-publish.yml"),
			workflows: lanes(),
			branches:  []string{"main", "release/*"},
		},
	}
	copies := make([]pinCopy, 0, len(fixed)+len(allowlist.FirstParty))
	copies = append(copies, fixed...)
	for _, entry := range allowlist.FirstParty {
		copies = append(copies, pinCopy{
			name:      "allowlist.yaml " + entry.Label,
			pattern:   entry.IdentityPattern,
			workflows: []string{strings.TrimPrefix(entry.Label, "aicr-")},
			branches:  []string{"*"},
		})
	}

	sans := sampleSANs()
	for _, tt := range copies {
		t.Run(tt.name, func(t *testing.T) {
			rule, err := FirstParty(tt.workflows, tt.branches)
			if err != nil {
				t.Fatalf("FirstParty() error = %v", err)
			}
			existing := regexp.MustCompile(tt.pattern)
			built := regexp.MustCompile(rule.Identity)
			matched := 0
			for _, san := range sans {
				want := existing.MatchString(san)
				if got := built.MatchString(san); got != want {
					t.Errorf("%s: built %q = %v, existing %q = %v", san, rule.Identity, got, tt.pattern, want)
				}
				if want {
					matched++
				}
			}
			if matched == 0 {
				t.Errorf("%q matches no sample", tt.pattern)
			}
		})
	}
}
