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
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"aicr.run/pkg/errors"
)

// FirstPartyIssuer is the OIDC issuer of GitHub Actions, which signs
// first-party evidence.
const FirstPartyIssuer = "https://token.actions.githubusercontent.com"

// FirstPartySourceRepository is the source repository of a first-party run, as
// the Fulcio Source Repository URI certificate extension
// (1.3.6.1.4.1.57264.1.12) records it.
const FirstPartySourceRepository = "https://github.com/NVIDIA/aicr"

const (
	firstPartyPrefix = `^https://github\.com/NVIDIA/aicr/\.github/workflows/`
	firstPartyRef    = `\.yaml@refs/heads/`

	anyBranch       = "*"
	forbiddenBranch = `?[]{}()|\^$+`
)

var workflowName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// KeylessRule pins a keyless signer: an exact OIDC issuer, an anchored SAN
// regexp and, optionally, an exact source repository, which only FirstParty
// sets and the policy format does not carry.
type KeylessRule struct {
	Issuer   string `json:"issuer" yaml:"issuer"`
	Identity string `json:"identity" yaml:"identity"`

	// SourceRepository, when set, must equal the signing certificate's Source
	// Repository URI extension exactly.
	SourceRepository string `json:"-" yaml:"-"`
}

// FirstPartyRule names the NVIDIA/aicr workflows, and the branches they run
// from, that sign as first party.
type FirstPartyRule struct {
	Workflows []string `json:"workflows" yaml:"workflows"`
	Branches  []string `json:"branches" yaml:"branches"`
}

// FirstParty returns the rule admitting any of workflows run from any of
// branches in NVIDIA/aicr. A workflow is a file name without its .yaml
// extension. A branch is a literal name, a prefix ending in "*", or "*" alone
// for every branch. It returns ErrCodeInvalidRequest for an empty list, a
// duplicate entry, or a malformed name.
//
// As defense in depth for reusable workflows, the rule also requires the
// run's source repository to be NVIDIA/aicr: its SourceRepository is
// FirstPartySourceRepository.
func FirstParty(workflows, branches []string) (KeylessRule, error) {
	workflowPart, err := alternation("workflows", workflows, func(name string) (string, error) {
		if !workflowName.MatchString(name) {
			return "", errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("workflows: %q does not match %s", name, workflowName))
		}
		return name, nil
	})
	if err != nil {
		return KeylessRule{}, err
	}
	branchPart, err := alternation("branches", branches, func(branch string) (string, error) {
		if branch == anyBranch && len(branches) > 1 {
			return "", errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("branches: %q must be the only entry", branch))
		}
		return branchPattern(branch)
	})
	if err != nil {
		return KeylessRule{}, err
	}
	return KeylessRule{
		Issuer:           FirstPartyIssuer,
		Identity:         firstPartyPrefix + workflowPart + firstPartyRef + branchPart + "$",
		SourceRepository: FirstPartySourceRepository,
	}, nil
}

// alternation joins the patterns of entries into one regexp group, in input
// order.
func alternation(list string, entries []string, pattern func(string) (string, error)) (string, error) {
	if len(entries) == 0 {
		return "", errors.New(errors.ErrCodeInvalidRequest, list+": must not be empty")
	}
	seen := make(map[string]bool, len(entries))
	parts := make([]string, 0, len(entries))
	for _, entry := range entries {
		if seen[entry] {
			return "", errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("%s: duplicate entry %q", list, entry))
		}
		seen[entry] = true
		part, err := pattern(entry)
		if err != nil {
			return "", err
		}
		parts = append(parts, part)
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return "(?:" + strings.Join(parts, "|") + ")", nil
}

func branchPattern(branch string) (string, error) {
	prefix, wildcard := strings.CutSuffix(branch, anyBranch)
	var reason string
	switch {
	case branch == "":
		reason = "is empty"
	case strings.HasPrefix(branch, "refs/"):
		reason = "is a full ref; give the branch name"
	case !utf8.ValidString(branch) || strings.ContainsFunc(branch, isSpaceOrControl):
		reason = "contains whitespace, a control character or invalid UTF-8"
	case strings.ContainsAny(branch, forbiddenBranch):
		reason = "contains one of " + forbiddenBranch
	case strings.Contains(prefix, anyBranch):
		reason = `has "*" before the end`
	}
	if reason != "" {
		return "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("branches: %q %s", branch, reason))
	}
	if wildcard {
		return regexp.QuoteMeta(prefix) + ".+", nil
	}
	return regexp.QuoteMeta(branch), nil
}

func isSpaceOrControl(r rune) bool {
	return unicode.IsSpace(r) || unicode.IsControl(r)
}
