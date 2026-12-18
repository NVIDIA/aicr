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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/corroborate"
	"aicr.run/pkg/errors"
)

// fixtureGCS is the package's evidence fixture tree, reached from tools/corroborate.
var fixtureGCS = filepath.Join("..", "..", "pkg", "corroborate", "testdata", "gcs")

func TestRunMissingInput(t *testing.T) {
	if err := run(t.Context(), corroborate.Options{OutputDir: t.TempDir()}); err == nil {
		t.Fatal("expected error when -in is empty")
	}
}

func TestRunBadInput(t *testing.T) {
	if err := run(t.Context(), corroborate.Options{InputDir: filepath.Join(t.TempDir(), "nope"), OutputDir: t.TempDir()}); err == nil {
		t.Fatal("expected error for nonexistent input dir")
	}
}

func TestRunHappyPath(t *testing.T) {
	out := t.TempDir()
	if err := run(t.Context(), corroborate.Options{InputDir: fixtureGCS, OutputDir: out}); err != nil {
		t.Fatalf("run: %v", err)
	}
	for _, rel := range []string{"index.html", filepath.Join("data", "index.json")} {
		if _, err := os.Stat(filepath.Join(out, rel)); err != nil {
			t.Errorf("expected %s: %v", rel, err)
		}
	}
	// The per-recipe drilldown series are part of the emit contract; a fixture
	// with recipes must produce at least one series/<recipe>.json.
	series, err := filepath.Glob(filepath.Join(out, "data", "series", "*.json"))
	if err != nil {
		t.Fatalf("glob series: %v", err)
	}
	if len(series) == 0 {
		t.Error("expected at least one data/series/*.json artifact, got none")
	}
}

func TestDashboardLinks(t *testing.T) {
	defaults := corroborate.Links{
		GitHub: "https://github.com/NVIDIA/aicr", Docs: "https://docs.aicr.run/",
		Install: "curl -sfL https://get.aicr.run | bash", CommitBase: "https://github.com/NVIDIA/aicr/commit/",
	}
	partial := defaults
	partial.Docs = "https://docs.example.org/start"
	for _, tt := range []struct {
		name string
		args []string
		want corroborate.Links
	}{
		{"default", nil, defaults},
		{"docs only", []string{"-docs-url", partial.Docs, "-project-url", ""}, partial},
		{"alternate", []string{
			"-project-url", "https://project.example.org/",
			"-docs-url", "https://docs.example.org/start",
			"-install-command", "curl -fsSL https://get.example.org | sh",
			"-commit-base-url", "https://git.example.org/team/repo/-/commit",
		}, corroborate.Links{
			GitHub: "https://project.example.org/", Docs: "https://docs.example.org/start",
			Install: "curl -fsSL https://get.example.org | sh", CommitBase: "https://git.example.org/team/repo/-/commit/",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out := t.TempDir()
			args := append([]string{"-in", fixtureGCS, "-out", out}, tt.args...)
			if code := parseAndRun(t.Context(), args, os.Stderr); code != 0 {
				t.Fatalf("corroborate exit code = %d", code)
			}
			data, err := os.ReadFile(filepath.Join(out, "data", "index.json"))
			if err != nil {
				t.Fatal(err)
			}
			var index corroborate.Index
			if err := json.Unmarshal(data, &index); err != nil {
				t.Fatal(err)
			}
			if index.Meta.Links != tt.want {
				t.Errorf("links = %+v, want %+v", index.Meta.Links, tt.want)
			}
		})
	}
}

func TestParseAndRun(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"success", []string{"-in", fixtureGCS, "-out", t.TempDir()}, 0},
		{"with allowlist", []string{
			"-in", fixtureGCS, "-out", t.TempDir(),
			"-allowlist", filepath.Join("..", "..", "pkg", "corroborate", "testdata", "allowlist.yaml"),
		}, 0},
		{"missing -in is an invalid-input run error", []string{"-out", t.TempDir()}, errors.ExitInvalidInput},
		{"relative project", []string{"-in", fixtureGCS, "-out", t.TempDir(), "-project-url", "/repo"}, errors.ExitInvalidInput},
		{"invalid docs", []string{"-in", fixtureGCS, "-out", t.TempDir(), "-docs-url", "javascript:alert(1)"}, errors.ExitInvalidInput},
		{"commit query", []string{"-in", fixtureGCS, "-out", t.TempDir(), "-commit-base-url", "https://example.org/?q="}, errors.ExitInvalidInput},
		{"multiline install", []string{"-in", fixtureGCS, "-out", t.TempDir(), "-install-command", "first\nsecond"}, errors.ExitInvalidInput},
		{"unknown flag is a parse error", []string{"-nope"}, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseAndRun(context.Background(), tt.args, io.Discard); got != tt.want {
				t.Errorf("parseAndRun(%v) = %d, want %d", tt.args, got, tt.want)
			}
		})
	}
}

// resolve supplies the same values at run time, so only -h shows a lost flag default.
func TestUsageShowsLinkDefaults(t *testing.T) {
	var usage strings.Builder
	if got := parseAndRun(t.Context(), []string{"-h"}, &usage); got != 2 {
		t.Fatalf("parseAndRun(-h) = %d, want 2", got)
	}
	for _, v := range []string{corroborate.LinkGitHub, corroborate.LinkDocs, corroborate.LinkInstall, corroborate.LinkCommitBase} {
		if want := fmt.Sprintf("(default %q)", v); !strings.Contains(usage.String(), want) {
			t.Errorf("usage lacks %s:\n%s", want, usage.String())
		}
	}
}
