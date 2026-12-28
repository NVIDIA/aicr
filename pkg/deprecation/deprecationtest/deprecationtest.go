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

// Package deprecationtest reads docs/user/deprecations.md for tests that
// check a deprecation notice links to its entry there. It imports only the
// standard library, so that a test of any package of this module can import
// it without a cycle.
package deprecationtest

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Entries returns the entries of docs/user/deprecations.md, keyed by anchor.
// An entry is a "### " heading. Its anchor is the heading lower-cased, with
// every character other than a-z, 0-9, space, "_" and "-" dropped and each
// space turned into "-". That is GitHub's anchor for a heading of ASCII
// characters that appears once. It drops letters outside ASCII, which GitHub
// keeps, and adds no "-1" suffix to a repeated heading. Its value is the first
// word after "**Removed in:** " on the first such line under the heading, or ""
// when there is no such line, so an entry that says "not scheduled" has the
// value "not".
//
// Entries finds the page below the directory of go.mod, walking up from the
// working directory. It fails t when it cannot find or read the page.
func Entries(t testing.TB) map[string]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(moduleRoot(t), "docs", "user", "deprecations.md"))
	if err != nil {
		t.Fatal(err)
	}
	drop := regexp.MustCompile(`[^a-z0-9 _-]`)
	removal := regexp.MustCompile(`\*\*Removed in:\*\* (\S+)`)
	removedIn := map[string]string{}
	slug := ""
	for _, line := range strings.Split(string(data), "\n") {
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			slug = strings.ReplaceAll(drop.ReplaceAllString(strings.ToLower(heading), ""), " ", "-")
			removedIn[slug] = ""
			continue
		}
		if m := removal.FindStringSubmatch(line); m != nil && slug != "" && removedIn[slug] == "" {
			removedIn[slug] = m[1]
		}
	}
	return removedIn
}

func moduleRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("could not locate go.mod walking up from the test working directory")
		}
		dir = parent
	}
}
