// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const testEntries = "testdata/entries"

func TestSelectorMatches(t *testing.T) {
	tests := []struct {
		name     string
		sel      selector
		platform string
		arch     string
		want     bool
	}{
		{"empty selector matches everything", selector{}, "aws", "h100", true},
		{"platform match", selector{platformEquals: "aws"}, "aws", "h100", true},
		{"platform mismatch", selector{platformEquals: "gcp"}, "aws", "h100", false},
		{"arch equals match", selector{archEquals: "gb300"}, "aws", "gb300", true},
		{"arch equals mismatch", selector{archEquals: "gb300"}, "aws", "h100", false},
		{"arch in match", selector{archIn: []string{"gb200", "gb300"}}, "aws", "gb300", true},
		{"arch in mismatch", selector{archIn: []string{"gb200", "gb300"}}, "aws", "h100", false},
		{"arch notIn admits h100", selector{archNotIn: []string{"gb200", "gb300"}}, "aws", "h100", true},
		{"arch notIn excludes gb300", selector{archNotIn: []string{"gb200", "gb300"}}, "aws", "gb300", false},
		{
			"both constraints must hold",
			selector{platformEquals: "aws", archNotIn: []string{"gb300"}},
			"gcp", "h100", false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.sel.matches(tt.platform, tt.arch); got != tt.want {
				t.Errorf("matches(%q, %q) = %v, want %v", tt.platform, tt.arch, got, tt.want)
			}
		})
	}
}

func TestSplitBlocks(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		entry string
		want  []string
	}{
		{
			name:  "no overrides key",
			entry: "dependencies:\n- image: a\n",
			want:  []string{"dependencies:\n- image: a\n"},
		},
		{
			name:  "overrides key with no items",
			entry: "dependencies:\n- image: a\noverrides:\n",
			want:  []string{"dependencies:\n- image: a"},
		},
		{
			name:  "single trailing override",
			entry: "base: 1\noverrides:\n- when: {}\n  image: b\n",
			want:  []string{"base: 1", "- when: {}\n  image: b\n"},
		},
		{
			name:  "lines before the first item are dropped and later ones stay with the preceding item",
			entry: "base: 1\noverrides:\n# lead\n- when: {}\n  image: b\n# next\n- when: {}\n  image: c",
			want:  []string{"base: 1", "- when: {}\n  image: b\n# next", "- when: {}\n  image: c"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var got []string
			for _, b := range splitBlocks(tt.entry) {
				got = append(got, b.body)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("splitBlocks(%q) bodies = %q, want %q", tt.entry, got, tt.want)
			}
		})
	}
}

// TestResolveEntryExcludesOtherPlatformPaths is the regression guard for the
// scope ADR-025 draws. The sample entry carries a `:latest` image on its GB300
// block; resolving for h100 must not reach it, and resolving for gb300 must.
// A scanner that ignored selectors would pass the first assertion only by
// accident and fail the second.
func TestResolveEntryExcludesOtherPlatformPaths(t *testing.T) {
	tests := []struct {
		name        string
		arch        string
		want        []string
		notWant     []string
		wantFetches int
	}{
		{
			name:    "h100 takes the EFA path and its lib fragment",
			arch:    "h100",
			want:    []string{"example.invalid/base:v1", "example.invalid/nccl:pinned-tag", "example.invalid/efa-sidecar:v4"},
			notWant: []string{"example.invalid/nccl:latest", "example.invalid/tcpxo:v2"},
		},
		{
			name:    "gb300 takes its own path and does reach the latest tag",
			arch:    "gb300",
			want:    []string{"example.invalid/base:v1", "example.invalid/nccl:latest"},
			notWant: []string{"example.invalid/nccl:pinned-tag", "example.invalid/efa-sidecar:v4"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			images, _, _, err := resolveEntry(testEntries, "communication/sample", "aws", tt.arch)
			if err != nil {
				t.Fatalf("resolveEntry: %v", err)
			}
			for _, w := range tt.want {
				if !slices.Contains(images, w) {
					t.Errorf("missing image %q; got %v", w, images)
				}
			}
			for _, n := range tt.notWant {
				if slices.Contains(images, n) {
					t.Errorf("image %q must not be on the %s path; got %v", n, tt.arch, images)
				}
			}
		})
	}
}

func TestResolveEntryCapturesRuntimeFetches(t *testing.T) {
	images, _, fetches, err := resolveEntry(testEntries, "training/fetches", "aws", "h100")
	if err != nil {
		t.Fatalf("resolveEntry: %v", err)
	}
	if !slices.Contains(images, "example.invalid/torch:v3") {
		t.Errorf("missing trainer image; got %v", images)
	}
	if len(fetches) != 1 {
		t.Fatalf("got %d runtime fetches, want 1: %v", len(fetches), fetches)
	}
	if fetches[0].URL != "https://example.invalid/Megatron-LM.git" {
		t.Errorf("fetch URL = %q", fetches[0].URL)
	}
	// The branch matters as much as the URL: a clone pinned to a tag is a
	// different exposure from one tracking a branch, and both are recorded so
	// the distinction survives into the generated file.
	if fetches[0].Ref != "core_v9.9.9" {
		t.Errorf("fetch ref = %q, want core_v9.9.9", fetches[0].Ref)
	}
}

func TestIncludeRejectsEscapingReference(t *testing.T) {
	t.Parallel()

	for _, fn := range []string{directiveLib, directiveIncludeTemplate, directiveIncludeFile} {
		for _, ref := range []string{"../../../etc/passwd", "/etc/passwd", ""} {
			t.Run(fn+" "+ref, func(t *testing.T) {
				t.Parallel()

				s := &entryScan{root: testEntries, entry: "training/nested", seen: map[string]struct{}{}}
				if err := s.include(directive{fn: fn, ref: ref}); err == nil {
					t.Errorf("include(%s %q) = nil error, want rejection", fn, ref)
				}
			})
		}
	}
}

// writeCatalog writes files, keyed by relative path, under a new temporary
// directory and returns the directory.
func writeCatalog(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, body := range files {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

func TestScanDirectives(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		want    []directive
		wantErr bool
	}{
		{
			name: "lib piped through indent",
			body: `{{ lib "deps/a.yaml" . | indent 2 }}`,
			want: []directive{{fn: directiveLib, ref: "deps/a.yaml"}},
		},
		{
			name: "trim markers and includeTemplate",
			body: `{{- includeTemplate "configs/train.sh" . -}}`,
			want: []directive{{fn: directiveIncludeTemplate, ref: "configs/train.sh"}},
		},
		{
			name: "call nested in parentheses",
			body: `{{ indent 2 (lib "deps/a.yaml" .) }}`,
			want: []directive{{fn: directiveLib, ref: "deps/a.yaml"}},
		},
		{
			name: "includeFile and lib in separate actions",
			body: "{{ includeFile \"raw.txt\" }}\nkey: v\n{{ lib \"nccl/b.yaml\" . }}",
			want: []directive{
				{fn: directiveIncludeFile, ref: "raw.txt"},
				{fn: directiveLib, ref: "nccl/b.yaml"},
			},
		},
		{
			name: "field and conditional actions are not directives",
			body: `{{ .Values.library }} {{ if .SourceRepo }}{{ .SourceRepo }}{{ end }}`,
		},
		{
			name: "directive words outside an action are text",
			body: `echo lib "deps/a.yaml" includeTemplate "x"`,
		},
		{
			name: "directive word inside a string argument",
			body: `{{ printf "some lib text" }}`,
		},
		{
			name: "directive word inside a raw string argument",
			body: "{{ printf `uses includeFile here` }}",
		},
		{
			name: "template comments naming directives",
			body: `{{/* lib is spliced below */}} {{- /* includeTemplate "x" */ -}}`,
		},
		{
			name: "string argument ahead of a directive",
			body: `{{ printf "%s lib" (lib "deps/a.yaml" .) }}`,
			want: []directive{{fn: directiveLib, ref: "deps/a.yaml"}},
		},
		{
			name: "raw string target",
			body: "{{ lib `deps/a.yaml` . }}",
			want: []directive{{fn: directiveLib, ref: "deps/a.yaml"}},
		},
		{
			name: "escaped quote in target",
			body: `{{ lib "deps/a\"b.yaml" . }}`,
			want: []directive{{fn: directiveLib, ref: `deps/a"b.yaml`}},
		},
		{
			name:    "lib with a field argument",
			body:    `{{ lib .LibPath . }}`,
			wantErr: true,
		},
		{
			name:    "includeTemplate with a computed argument",
			body:    `{{ includeTemplate (printf "configs/%s.sh" .Name) . }}`,
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := scanDirectives(tt.body)
			if (err != nil) != tt.wantErr {
				t.Fatalf("scanDirectives(%q) error = %v, wantErr %v", tt.body, err, tt.wantErr)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("scanDirectives(%q) = %+v, want %+v", tt.body, got, tt.want)
			}
		})
	}
}

// TestResolveEntryFollowsNestedDirectives checks that resolveEntry reaches a
// lib spliced in by a lib, a lib spliced in by an includeTemplate script, and a
// clone inside that script, and does not follow directives in includeFile content.
func TestResolveEntryFollowsNestedDirectives(t *testing.T) {
	t.Parallel()

	images, _, fetches, err := resolveEntry(testEntries, "training/nested", "aws", "h100")
	// raw.txt, spliced in by includeFile, names a lib that does not exist.
	if err != nil {
		t.Fatalf("resolveEntry: %v", err)
	}
	for _, want := range []string{
		"example.invalid/torch:v3",
		"example.invalid/nested-sidecar:v5",
		"example.invalid/raw-noted:v6",
	} {
		if !slices.Contains(images, want) {
			t.Errorf("missing image %q; got %v", want, images)
		}
	}

	got := dedupeFetches(fetches)
	want := []runtimeFetch{
		{URL: "https://example.invalid/Trainer.git", Ref: "v1.0.0"},
		{URL: "https://example.invalid/dataset.tar.gz"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("fetches = %+v, want %+v", got, want)
	}
}

func TestResolveEntryTerminatesOnLibCycle(t *testing.T) {
	t.Parallel()

	dir := writeCatalog(t, map[string]string{
		"communication/loop.yaml": "dependencies:\n{{ lib \"deps/a.yaml\" . }}\n",
		"_lib/deps/a.yaml":        "image: example.invalid/a:v1\n{{ lib \"deps/b.yaml\" . }}\n",
		"_lib/deps/b.yaml":        "image: example.invalid/b:v1\n{{ lib \"deps/a.yaml\" . }}\n",
	})

	images, _, _, err := resolveEntry(dir, "communication/loop", "aws", "h100")
	if err != nil {
		t.Fatalf("resolveEntry: %v", err)
	}
	slices.Sort(images)
	if want := []string{"example.invalid/a:v1", "example.invalid/b:v1"}; !slices.Equal(images, want) {
		t.Errorf("images = %v, want %v", images, want)
	}
}

func TestResolveEntryMissingIncludeIsAnError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		entry string
	}{
		{"missing nested lib", "dependencies:\n{{ lib \"deps/outer.yaml\" . }}\n"},
		{"missing includeTemplate", "dependencies:\n{{ includeTemplate \"configs/train.sh\" . }}\n"},
		{"missing includeFile", "dependencies:\n{{ includeFile \"raw.txt\" }}\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := writeCatalog(t, map[string]string{
				"training/e.yaml":      tt.entry,
				"_lib/deps/outer.yaml": "{{ lib \"nccl/absent.yaml\" . }}\n",
			})
			if _, _, _, err := resolveEntry(dir, "training/e", "aws", "h100"); err == nil {
				t.Error("resolveEntry = nil error, want failure on the missing target")
			}
		})
	}
}

func TestResolveEntryScanErrorNamesTheFile(t *testing.T) {
	t.Parallel()

	const bad = "image: example.invalid/x:v1 # pinned\n"
	tests := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"entry", map[string]string{"training/e.yaml": "dependencies:\n" + bad}, "training/e.yaml"},
		{"nested lib", map[string]string{
			"training/e.yaml":      "dependencies:\n{{ lib \"deps/outer.yaml\" . }}\n",
			"_lib/deps/outer.yaml": "{{ lib \"nccl/inner.yaml\" . }}\n",
			"_lib/nccl/inner.yaml": bad,
		}, "_lib/nccl/inner.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, _, _, err := resolveEntry(writeCatalog(t, tt.files), "training/e", "aws", "h100")
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "scan catalog file "+tt.want+":")
		})
	}
}

func TestResolveEntrySymlinks(t *testing.T) {
	t.Parallel()

	symlink := func(t *testing.T, target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, target, err)
		}
	}

	t.Run("lib target escaping the catalog is rejected", func(t *testing.T) {
		t.Parallel()

		outside := writeCatalog(t, map[string]string{"secret.yaml": "image: example.invalid/outside:v1\n"})
		dir := writeCatalog(t, map[string]string{
			"training/e.yaml": "dependencies:\n{{ lib \"deps/escape.yaml\" . }}\n",
			"_lib/deps/.keep": "",
		})
		symlink(t, filepath.Join(outside, "secret.yaml"), filepath.Join(dir, "_lib", "deps", "escape.yaml"))

		_, _, _, err := resolveEntry(dir, "training/e", "aws", "h100")
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})

	t.Run("entry escaping the catalog is rejected", func(t *testing.T) {
		t.Parallel()

		outside := writeCatalog(t, map[string]string{"entry.yaml": "image: example.invalid/outside:v1\n"})
		dir := writeCatalog(t, map[string]string{"training/.keep": ""})
		symlink(t, filepath.Join(outside, "entry.yaml"), filepath.Join(dir, "training", "e.yaml"))

		_, _, _, err := resolveEntry(dir, "training/e", "aws", "h100")
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})

	t.Run("lib target symlinked within the catalog is read", func(t *testing.T) {
		t.Parallel()

		dir := writeCatalog(t, map[string]string{
			"training/e.yaml":     "dependencies:\n{{ lib \"deps/alias.yaml\" . }}\n",
			"_lib/deps/real.yaml": "image: example.invalid/inside:v1\n",
		})
		symlink(t, "real.yaml", filepath.Join(dir, "_lib", "deps", "alias.yaml"))

		images, _, _, err := resolveEntry(dir, "training/e", "aws", "h100")
		if err != nil {
			t.Fatalf("resolveEntry: %v", err)
		}
		if !slices.Equal(images, []string{"example.invalid/inside:v1"}) {
			t.Errorf("images = %v, want the symlinked lib's image", images)
		}
	})

	t.Run("catalog reached through a symlink is read", func(t *testing.T) {
		t.Parallel()

		dir := writeCatalog(t, map[string]string{
			"training/e.yaml":  "dependencies:\n{{ lib \"deps/a.yaml\" . }}\n",
			"_lib/deps/a.yaml": "image: example.invalid/a:v1\n",
		})
		link := filepath.Join(t.TempDir(), "entries")
		symlink(t, dir, link)

		images, _, _, err := resolveEntry(link, "training/e", "aws", "h100")
		if err != nil {
			t.Fatalf("resolveEntry: %v", err)
		}
		if !slices.Equal(images, []string{"example.invalid/a:v1"}) {
			t.Errorf("images = %v, want the lib's image", images)
		}
	})
}

func TestResolveEntryMissingEntryIsAnError(t *testing.T) {
	if _, _, _, err := resolveEntry(testEntries, "communication/absent", "aws", "h100"); err == nil {
		t.Error("resolveEntry on a missing entry = nil error, want failure")
	}
}

// TestScanRuntimeFetchesCloneForms pins the review follow-up on #3087: the
// single-regex form required the branch flag ahead of the URL, so the two
// other common spellings recorded no fetch at all and the closure implied the
// path could run from a mirrored registry alone.
func TestScanRuntimeFetchesCloneForms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		wantURL string
		wantRef string
	}{
		{
			name:    "branch flag before the url",
			body:    "git clone -b v1.2.3 https://github.com/o/r.git /src",
			wantURL: "https://github.com/o/r.git",
			wantRef: "v1.2.3",
		},
		{
			name:    "branch flag after the url",
			body:    "git clone https://github.com/o/r.git -b v1.2.3",
			wantURL: "https://github.com/o/r.git",
			wantRef: "v1.2.3",
		},
		{
			name:    "url with a target directory and no ref",
			body:    "git clone https://github.com/o/r.git /src",
			wantURL: "https://github.com/o/r.git",
		},
		{
			name:    "long branch flag after the url",
			body:    "git clone --depth 1 https://github.com/o/r.git --branch main",
			wantURL: "https://github.com/o/r.git",
			wantRef: "main",
		},
		{
			// NVCRE v0.6.0's shape. The remote moved into a variable assigned
			// from a template that makes it overridable, and the clone
			// references only the variable. Unresolved, this recorded no
			// fetch at all and the closure read as air-gap clean.
			name: "remote behind a shell variable assigned from a template",
			body: `repo="{{ if .SourceRepo }}{{ .SourceRepo }}{{ else }}https://github.com/NVIDIA/Megatron-LM.git{{ end }}"
git clone --depth 1 -b core_v0.15.2 "$repo" "$tmp"`,
			wantURL: "https://github.com/NVIDIA/Megatron-LM.git",
			wantRef: "core_v0.15.2",
		},
		{
			// git accepts an https remote with no .git suffix. Before the
			// fallback pattern this resolved to nothing, and since an
			// unresolvable remote fails closed, a valid clone halted the
			// derivation instead of being recorded.
			name:    "remote without a .git suffix",
			body:    "git clone https://github.com/o/r /src",
			wantURL: "https://github.com/o/r",
		},
		{
			name:    "suffixless remote behind a variable",
			body:    "repo=https://github.com/o/r\ngit clone \"$repo\" /src",
			wantURL: "https://github.com/o/r",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := scanRuntimeFetches(tt.body)
			if err != nil {
				t.Fatalf("scanRuntimeFetches(%q): %v", tt.body, err)
			}
			if len(got) != 1 {
				t.Fatalf("scanRuntimeFetches(%q) = %+v, want exactly one fetch", tt.body, got)
			}
			if got[0].URL != tt.wantURL {
				t.Errorf("URL = %q, want %q", got[0].URL, tt.wantURL)
			}
			if got[0].Ref != tt.wantRef {
				t.Errorf("Ref = %q, want %q", got[0].Ref, tt.wantRef)
			}
		})
	}
}

// TestScanRuntimeFetchesRejectsUnresolvableClone pins the fail-closed half:
// a clone whose remote cannot be resolved must stop the derivation rather
// than drop out of the inventory. An omitted clone is not a smaller closure,
// it is a closure that says the path needs no network at pod start.
func TestScanRuntimeFetchesRejectsUnresolvableClone(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
	}{
		{
			name: "remote in an unassigned variable",
			body: `git clone --depth 1 "$repo" /src`,
		},
		{
			name: "variable assigned something that is not a git url",
			body: "repo=/mnt/local/mirror\ngit clone --depth 1 \"$repo\" /src",
		},
		{
			name: "ssh remote",
			body: "git clone git@github.com:o/r.git /src",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := scanRuntimeFetches(tt.body)
			if err == nil {
				t.Fatalf("scanRuntimeFetches(%q) = %+v, want an error", tt.body, got)
			}
		})
	}
}

// TestScanRuntimeFetchesReassignedRemote pins the second half of the
// preceding-assignments rule: a block that reassigns the remote between two
// clones must record both repositories. Resolving against the whole body gave
// each clone the last assignment, and because the refs then matched too,
// dedupeFetches collapsed the pair and the first repository left no trace.
func TestScanRuntimeFetchesReassignedRemote(t *testing.T) {
	t.Parallel()

	body := `repo=https://github.com/o/first.git
git clone --depth 1 -b v1 "$repo" /src/first
repo=https://github.com/o/second.git
git clone --depth 1 -b v1 "$repo" /src/second`

	got, err := scanRuntimeFetches(body)
	if err != nil {
		t.Fatalf("scanRuntimeFetches: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d fetches (%+v), want 2", len(got), got)
	}
	for i, want := range []string{
		"https://github.com/o/first.git",
		"https://github.com/o/second.git",
	} {
		if got[i].URL != want {
			t.Errorf("fetch %d URL = %q, want %q", i, got[i].URL, want)
		}
	}
}

func TestScanImages(t *testing.T) {
	t.Parallel()

	const lit = "nvcr.io/x:1"
	type row struct {
		name       string
		body       string
		render     bool
		wantImages []string
		wantFields []string
		wantErr    bool
		errSubstr  string
	}
	tests := make([]row, 0, 80)
	for _, render := range []bool{true, false} {
		for _, l := range []struct{ name, body, want string }{
			{"literal", "image: nvcr.io/nvidia/pytorch:26.01-py3", "nvcr.io/nvidia/pytorch:26.01-py3"},
			{"indented sequence item", "        - image: " + lit, lit},
			{"double-quoted", `image: "` + lit + `"`, lit},
			{"single-quoted", `image: '` + lit + `'`, lit},
			{"no space after colon", "image:" + lit, lit},
			{"double-quoted key", `"image": "` + lit + `"`, lit},
			{"single-quoted key", `'image': ` + lit, lit},
			{"quoted key sequence item", `- "image": ` + lit, lit},
			{"CRLF", "image: " + lit + "\r", lit},
			{"tab indent", "\t\timage: " + lit, lit},
			{"trailing spaces", "image: " + lit + "   ", lit},
			{"digest literal", "image: " + lit + "@sha256:" + strings.Repeat("a", 64), lit + "@sha256:" + strings.Repeat("a", 64)},
		} {
			tests = append(tests, row{name: l.name + fmt.Sprintf(" render=%v", render), body: l.body, render: render, wantImages: []string{l.want}})
		}
	}
	for _, f := range []struct{ name, body, field string }{
		{"spaced field", "image: {{ .GCPH100NCCLImage }}", "GCPH100NCCLImage"},
		{"trimmed field", "image: {{- .F -}}", "F"},
		{"compact field", "image: {{.F}}", "F"},
		{"double-quoted field", `image: "{{ .F }}"`, "F"},
		{"single-quoted field", `image: '{{ .F }}'`, "F"},
		{"sequence item field", "- image: {{ .F }}", "F"},
		{"quoted key field", `"image": {{ .F }}`, "F"},
	} {
		tests = append(tests,
			row{name: f.name, body: f.body, render: true, wantFields: []string{f.field}},
			row{name: f.name + " in verbatim content", body: f.body, render: false, wantErr: true})
	}
	for _, ig := range []struct{ name, body string }{
		{"pull policy", "imagePullPolicy: IfNotPresent"},
		{"commented field", "# image: {{ .F }}"},
		{"indented commented literal", "    # - image: foo # c"},
		{"pull secrets", "imagePullSecrets:"},
		{"other key ending in Image", "containerImage: x"},
		{"images list key", "images:"},
		{"image in an argument value", `args: ["--registry=nvcr.io/image:1"]`},
		{"lib directive", `{{ lib "x.yaml" . | indent 2 }}`},
		{"empty body", ""},
		{"commented explicit key", "# ? image"},
		{"template action as a value", "- name: {{ .Name }}"},
		{"key from a template field", "{{ .Key }}: nvcr.io/x:1"},
		{"range over a map", `{{ $k }}: "{{ $v }}"`},
		{"key from an unrelated string literal", `{{ or .NicResourceName "nvidia.com/mlnxnics" }}: "{{ .MlnxPerNode }}"`},
		{"template action under another key", "{{ .Prefix }}name: x"},
		{"control action without a key", "{{- if .X }}"},
		{"question mark inside a value", "args: [\"--help?\"]"},
		{"alias as a value", "base: *defaults"},
		{"glob in a value", "path: /tmp/*.log"},
	} {
		tests = append(tests, row{name: ig.name, body: ig.body, render: true})
	}
	for _, bad := range []struct{ name, body string }{
		{"pipeline", `image: {{ .F | default "x" }}`},
		{"template tag", "image: repo:{{ .Tag }}"},
		{"template repo", "image: {{ .Repo }}:v1"},
		{"two fields", "image: {{ .F }}{{ .G }}"},
		{"conditional", "image: {{ if .X }}a{{ end }}"},
		{"nested field", "image: {{ .F.Sub }}"},
		{"variable", "image: {{ $x }}"},
		{"field with comment", "image: {{ .F }} # c"},
		{"mismatched field quotes", `image: "{{ .F }}'`},
		{"double then single quote", `image: "` + lit + `'`},
		{"single then double quote", `image: '` + lit + `"`},
		{"open quote only", `image: "` + lit},
		{"close quote only", "image: " + lit + `"`},
		{"trailing comment", "image: foo # c"},
		{"empty value", "image:"},
		{"empty double-quoted", `image: ""`},
		{"empty single-quoted", `image: ''`},
		{"literal block scalar", "image: |"},
		{"folded block scalar", "image: >-"},
		{"two words", "image: a b"},
		{"comment only", "image:  # only a comment"},
		{"space before colon", "image : " + lit},
		{"space before colon quoted", `image : "` + lit + `"`},
		{"anchor", "image: &a " + lit},
		{"alias", "image: *a"},
		{"tag", "image: !!str " + lit},
		{"nested sequence item", "- - image: " + lit},
		{"byte order mark", "\uFEFFimage: " + lit},
		{"flow mapping", "- {name: c, image: " + lit + "}"},
		{"unicode-escaped key", `"im\u0061ge": ` + lit},
		{"hex-escaped key", `"\x69mage": ` + lit},
		{"image key in a trailing comment", "name: c # image: x"},
		{"explicit key", "? image"},
		{"explicit quoted key", `? "image"`},
		{"explicit key in a sequence item", "- ? 'image'"},
		{"explicit key with a trailing comment", "? image # workload image"},
		{"explicit key with a tag", "? !!str image"},
		{"explicit key with an anchor", "? &a image"},
		{"explicit sequence key with a comment", `- ? "image" # c`},
		{"explicit escaped key", `? "im\u0061ge"`},
		{"explicit block-scalar key", "? |"},
		{"bare explicit key indicator", "?"},
		{"explicit non-image key", "- ? name"},
		{"explicit key behind a template comment", "{{/* sidecar */}}? image"},
		{"template comment between key and colon", "image{{/* workload */}}: {{ .GCPH100TrainingImage }}"},
		{"template action between key and colon", `image{{ "" }}: nvcr.io/x:1`},
		{"template action inside the key", `ima{{ "g" }}e: nvcr.io/x:1`},
		{"field action inside the key", "- im{{ .X }}e: nvcr.io/x:1"},
		{"key printed by a template action", `{{ "image" }}: nvcr.io/x:1`},
		{"key built by print", `{{ print "ima" "ge" }}: nvcr.io/x:1`},
		{"templated key after another flow-mapping key", `- {name: helper, {{ "image" }}: nvcr.io/x:1}`},
		{"key printed from an escaped literal", `{{ "im\u0061ge" }}: nvcr.io/x:1`},
		{"key printed from a hex-escaped literal", `{{ "\x69mage" }}: nvcr.io/x:1`},
		{"key action with a literal that will not decode", `{{ "\q" }}: nvcr.io/x:1`},
		{"NUL byte as the key", "\x00: nvcr.io/x:1"},
		{"NUL byte in a templated key", "\x00{{ $k }}: nvcr.io/x:1"},
		{"key action spanning two lines", "{{ or $patchKey\n\"image\" }}: nvcr.io/x:1"},
		{"explicit key inside a flow mapping", `- {name: sidecar, ? "image"`},
		{"explicit key opening a flow sequence", "[? image"},
		{"image key opening a flow sequence", "containers: [image: foo]"},
		{"image key in a nested flow sequence", "- [image: foo]"},
		{"alias key", "*k : nvcr.io/x:1"},
		{"alias key in a sequence item", "- *k: nvcr.io/x:1"},
		{"alias key in a flow mapping", "- {name: c, *k: nvcr.io/x:1}"},
		{"image key behind an inline action", "{{ if true }}image: " + lit + "{{ end }}"},
		{"quoted hash before a flow-mapping key", `- {name: c, args: ["a # b"], image: "{{ .F }}"}`},
	} {
		tests = append(tests, row{name: bad.name, body: bad.body, render: true, wantErr: true})
	}
	tests = append(tests, row{
		name:   "valid literal then an unreadable line",
		body:   "image: " + lit + "\nname: c\nimage: foo # c\n",
		render: true, wantErr: true, errSubstr: "image: foo # c",
	})

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			images, fields, err := scanImages(tt.body, tt.render)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if tt.errSubstr != "" {
					var se *errors.StructuredError
					if !stderrors.As(err, &se) || se.Context["line"] != tt.errSubstr {
						t.Errorf("error does not name the line %q: %v", tt.errSubstr, err)
					}
				}
				if images != nil || fields != nil {
					t.Errorf("images = %v, fields = %v with an error, want nil", images, fields)
				}
				return
			}
			if err != nil {
				t.Fatalf("scanImages: %v", err)
			}
			if !slices.Equal(images, tt.wantImages) {
				t.Errorf("images = %v, want %v", images, tt.wantImages)
			}
			if !slices.Equal(fields, tt.wantFields) {
				t.Errorf("fields = %v, want %v", fields, tt.wantFields)
			}
		})
	}
}

// tcpxoEntry is a catalog entry whose gcp x h100 block names its workload
// image by template field and lib-includes a patch naming the daemon's.
const tcpxoEntry = `dependencies:
- image: example.invalid/base:v1
overrides:
- when:
    platform:
      equals: gcp
    gpuArchitecture:
      equals: h100
  dependencies:
{{ lib "deps/tcpxo-patch.yaml" . | indent 2 }}
  jobTemplate:
    trainer:
      image: {{ .GCPH100NCCLImage }}
`

const tcpxoPatch = "containers:\n- name: tcpxo-daemon\n  image: \"{{ .TCPXODaemonImage }}\"\n"

func TestResolveEntryTemplateFields(t *testing.T) {
	t.Parallel()

	dir := writeCatalog(t, map[string]string{
		"communication/nccl.yaml":       tcpxoEntry,
		"_lib/deps/tcpxo-patch.yaml":    tcpxoPatch,
		"training/verbatim.yaml":        "dependencies:\n{{ includeFile \"raw.txt\" }}\n",
		"training/verbatim/raw.txt":     "image: {{ .GCPH100TrainingImage }}\n",
		"training/verbatim-lit.yaml":    "dependencies:\n{{ includeFile \"raw.txt\" }}\n",
		"training/verbatim-lit/raw.txt": "image: example.invalid/raw:v1\n",
	})

	t.Run("gcp h100 reaches both fields, including the nested one", func(t *testing.T) {
		t.Parallel()
		images, fields, _, err := resolveEntry(dir, "communication/nccl", "gcp", "h100")
		if err != nil {
			t.Fatalf("resolveEntry: %v", err)
		}
		slices.Sort(fields)
		if want := []string{"GCPH100NCCLImage", "TCPXODaemonImage"}; !slices.Equal(fields, want) {
			t.Errorf("fields = %v, want %v", fields, want)
		}
		if !slices.Equal(images, []string{"example.invalid/base:v1"}) {
			t.Errorf("images = %v, want the base image only", images)
		}
	})

	t.Run("aws h100 reaches no field", func(t *testing.T) {
		t.Parallel()
		_, fields, _, err := resolveEntry(dir, "communication/nccl", "aws", "h100")
		if err != nil {
			t.Fatalf("resolveEntry: %v", err)
		}
		if len(fields) != 0 {
			t.Errorf("fields = %v, want none", fields)
		}
	})

	t.Run("template in includeFile content is rejected", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := resolveEntry(dir, "training/verbatim", "aws", "h100")
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})

	t.Run("literal in includeFile content is recorded", func(t *testing.T) {
		t.Parallel()
		images, _, _, err := resolveEntry(dir, "training/verbatim-lit", "aws", "h100")
		if err != nil {
			t.Fatalf("resolveEntry: %v", err)
		}
		if !slices.Equal(images, []string{"example.invalid/raw:v1"}) {
			t.Errorf("images = %v", images)
		}
	})
}

func TestResolveEntryTemplateFieldPaths(t *testing.T) {
	t.Parallel()

	verbatim := "image: {{ .GCPH100TrainingImage }}\n"
	tests := []struct {
		name       string
		files      map[string]string
		symlink    [2]string
		platform   string
		wantFields []string
		wantImages []string
		wantErr    bool
	}{
		{
			name: "two-level lib nesting reaches the inner field",
			files: map[string]string{
				"communication/e.yaml": "dependencies:\n{{ lib \"deps/outer.yaml\" . }}\n",
				"_lib/deps/outer.yaml": "{{ lib \"deps/inner.yaml\" . }}\n",
				"_lib/deps/inner.yaml": "image: {{ .TCPXODaemonImage }}\n",
			},
			platform: "gcp", wantFields: []string{"TCPXODaemonImage"},
		},
		{
			name: "includeTemplate renders its target",
			files: map[string]string{
				"communication/e.yaml":     "dependencies:\n{{ includeTemplate \"job.yaml\" . }}\n",
				"communication/e/job.yaml": "image: {{ .GCPH100NCCLImage }}\n",
			},
			platform: "gcp", wantFields: []string{"GCPH100NCCLImage"},
		},
		{
			name: "azure block reaching a field reports it",
			files: map[string]string{
				"communication/e.yaml": "dependencies: []\noverrides:\n- when:\n    platform:\n      equals: azure\n  image: {{ .GCPH100NCCLImage }}\n",
			},
			platform: "azure", wantFields: []string{"GCPH100NCCLImage"},
		},
		{
			name: "templated before verbatim visit of the same file",
			files: map[string]string{
				"training/e.yaml":    "dependencies:\n{{ includeTemplate \"raw.txt\" . }}\n{{ includeFile \"raw.txt\" }}\n",
				"training/e/raw.txt": verbatim,
			},
			platform: "gcp", wantErr: true,
		},
		{
			name: "verbatim before templated visit of the same file",
			files: map[string]string{
				"training/e.yaml":    "dependencies:\n{{ includeFile \"raw.txt\" }}\n{{ includeTemplate \"raw.txt\" . }}\n",
				"training/e/raw.txt": verbatim,
			},
			platform: "gcp", wantErr: true,
		},
		{
			name: "template comment wrapping a whole override",
			files: map[string]string{
				"communication/e.yaml": "dependencies:\n- image: example.invalid/base:v1\noverrides:\n{{/*\n- when:\n    platform:\n      equals: gcp\n  image: {{ .GCPH100NCCLImage }}\n*/}}\n",
			},
			platform: "gcp",
		},
		{
			name: "CRLF entry keeps its gcp override out of aws",
			files: map[string]string{
				"communication/e.yaml": strings.ReplaceAll("dependencies:\n- image: example.invalid/base:v1\noverrides:\n- when:\n    platform:\n      equals: gcp\n  image: {{ .GCPH100NCCLImage }}\n", "\n", "\r\n"),
			},
			platform: "aws",
		},
		{
			name: "verbatim content keeps literals between editor fold markers",
			files: map[string]string{
				"communication/e.yaml":    "dependencies:\n{{ includeFile \"raw.txt\" }}\n",
				"communication/e/raw.txt": "# {{{\nimage: example.invalid/helper:v1\n# }}}\n",
			},
			platform:   "aws",
			wantImages: []string{"example.invalid/helper:v1"},
		},
		{
			name: "field inside a multi-line template comment does not count",
			files: map[string]string{
				"communication/e.yaml": "dependencies:\n{{/*\n  image: {{ .GCPH100NCCLImage }}\n*/}}\n- image: example.invalid/real:v1\n",
			},
			platform: "gcp",
		},
		{
			name: "verbatim visit through a symlink alias",
			files: map[string]string{
				"training/e.yaml":    "dependencies:\n{{ includeTemplate \"raw.txt\" . }}\n{{ includeFile \"alias.txt\" }}\n",
				"training/e/raw.txt": verbatim,
			},
			symlink:  [2]string{"raw.txt", "training/e/alias.txt"},
			platform: "gcp", wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := writeCatalog(t, tt.files)
			if tt.symlink[0] != "" {
				if err := os.Symlink(tt.symlink[0], filepath.Join(dir, tt.symlink[1])); err != nil {
					t.Fatalf("symlink: %v", err)
				}
			}
			entry := "communication/e"
			if _, err := os.Stat(filepath.Join(dir, "training/e.yaml")); err == nil {
				entry = "training/e"
			}
			images, fields, _, err := resolveEntry(dir, entry, tt.platform, "h100")
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("resolveEntry: %v", err)
			}
			if !slices.Equal(fields, tt.wantFields) {
				t.Errorf("fields = %v, want %v", fields, tt.wantFields)
			}
			if tt.wantImages != nil && !slices.Equal(images, tt.wantImages) {
				t.Errorf("images = %v, want %v", images, tt.wantImages)
			}
		})
	}
}
