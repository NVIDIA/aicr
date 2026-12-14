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

package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
)

// Decision says whether one workflow should run its jobs for a pull request.
type Decision struct {
	// Run is false only when the PR changed .settings.yaml, nothing else
	// that triggers the workflow, and no pin any of its groups reads.
	Run bool
	// Full means run as if routing did not exist. When it is false, Groups
	// names the workflow's groups the change selected, so a workflow whose
	// cells belong to different groups can run only those cells.
	Full   bool
	Groups []string
	Reason string
}

// Decide combines the two reasons a workflow runs on a pull request: a
// changed file other than .settings.yaml that matches the workflow's own
// pull_request paths, or a changed pin that one of its groups reads.
//
// changed lists the PR's changed files; workflowPaths is the workflow's
// on.pull_request.paths list, in order, as GitHub evaluates it;
// workflowGroups are the routing groups the workflow serves.
func Decide(t *Table, changed, workflowPaths, workflowGroups []string, base, head []byte) (*Decision, error) {
	for _, g := range workflowGroups {
		if !slices.Contains(t.Groups, g) {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("workflow group %q is not declared in the routing table", g))
		}
	}
	if len(workflowGroups) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "a workflow must serve at least one group")
	}

	if !slices.Contains(changed, settingsPath) {
		return &Decision{Run: true, Full: true, Groups: []string{}, Reason: settingsPath + " unchanged; another path triggered the workflow"}, nil
	}

	others := make([]string, 0, len(changed))
	for _, f := range changed {
		if f != settingsPath {
			others = append(others, f)
		}
	}
	if f, ok, err := firstTriggering(workflowPaths, others); err != nil {
		return nil, err
	} else if ok {
		return &Decision{Run: true, Full: true, Groups: []string{}, Reason: f + " matches the workflow's paths"}, nil
	}

	res, err := Classify(t, base, head)
	if err != nil {
		return nil, err
	}
	applySelfChange(t, res, changed)
	if res.All {
		return &Decision{Run: true, Full: true, Groups: []string{}, Reason: "the change selects every group"}, nil
	}

	var hit []string
	for _, g := range workflowGroups {
		if slices.Contains(res.Groups, g) {
			hit = append(hit, g)
		}
	}
	slices.Sort(hit)
	if len(hit) == 0 {
		return &Decision{Run: false, Groups: []string{}, Reason: "no changed pin is read by " + strings.Join(workflowGroups, ",")}, nil
	}
	return &Decision{Run: true, Groups: hit, Reason: "changed pins select " + strings.Join(hit, ",")}, nil
}

// firstTriggering returns the first file that GitHub's path filter would
// accept under patterns, evaluated in order with `!` negations.
func firstTriggering(patterns, files []string) (string, bool, error) {
	type rule struct {
		neg bool
		re  *regexp.Regexp
	}
	rules := make([]rule, 0, len(patterns))
	for _, p := range patterns {
		neg := strings.HasPrefix(p, "!")
		re, err := globRegexp(strings.TrimPrefix(p, "!"))
		if err != nil {
			return "", false, err
		}
		rules = append(rules, rule{neg: neg, re: re})
	}
	for _, f := range files {
		matched := false
		for _, r := range rules {
			if r.re.MatchString(f) {
				matched = !r.neg
			}
		}
		if matched {
			return f, true, nil
		}
	}
	return "", false, nil
}

// globRegexp translates a GitHub workflow path pattern into a regexp: `**`
// matches across directories, `*` within one, and a leading `**/` also
// matches at the root. Other glob syntax (`?`, `+`, `[...]`) is rejected
// rather than approximated, so the caller can fail safe.
func globRegexp(p string) (*regexp.Regexp, error) {
	if p == "" || strings.ContainsAny(p, "?+[]") {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unsupported path pattern %q", p))
	}
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); {
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 3
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i += 2
		case p[i] == '*':
			b.WriteString("[^/]*")
			i++
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
			i++
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("compile path pattern %q", p), err)
	}
	return re, nil
}
