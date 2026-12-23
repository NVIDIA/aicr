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
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func writeTemp(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestPinnedChartVersion(t *testing.T) {
	tests := []struct {
		name     string
		registry string
		want     string
		wantErr  bool
	}{
		{
			name: "reads the component's pinned version",
			registry: "components:\n  - name: other\n    helm:\n      defaultVersion: v9.9.9\n" +
				"  - name: nvcre\n    helm:\n      defaultVersion: v0.2.0\n",
			want: "v0.2.0",
		},
		{
			name:     "component absent",
			registry: "components:\n  - name: other\n    helm:\n      defaultVersion: v1.0.0\n",
			wantErr:  true,
		},
		{
			// An unpinned chart must not silently resolve to the default
			// branch: the closure would describe whatever upstream had at
			// generation time rather than what AICR ships.
			name:     "component present but unpinned",
			registry: "components:\n  - name: nvcre\n    helm: {}\n",
			wantErr:  true,
		},
		{
			name:     "malformed registry",
			registry: "components: [this is: not: valid\n",
			wantErr:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := pinnedChartVersion(writeTemp(t, "registry.yaml", tt.registry))
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPinnedChartVersionMissingFile(t *testing.T) {
	if _, err := pinnedChartVersion(filepath.Join(t.TempDir(), "absent.yaml")); err == nil {
		t.Error("pinnedChartVersion on a missing registry = nil error, want failure")
	}
}

// TestRenderIsDeterministic guards the -check comparison: if marshaling walked
// randomized map order, a regeneration with identical inputs would report the
// committed file as stale.
func TestRenderIsDeterministic(t *testing.T) {
	doc := &closure{
		Component:     "nvcre",
		SourceVersion: "v0.2.0",
		SourceCommit:  "0123456789abcdef0123456789abcdef01234567",
		Platform:      "aws",
		Architecture:  "h100",
		Entries:       []string{"communication/nccl-all-reduce"},
		Images: []closureImage{
			{Image: "example.invalid/b:v1", Digest: "sha256:bb"},
			{Image: "example.invalid/a:v1", Digest: "sha256:aa"},
		},
		RuntimeFetch: []runtimeFetch{{URL: "https://example.invalid/x.git", Ref: "v1"}},
	}

	first, err := render(doc)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	for i := range 5 {
		again, rerr := render(doc)
		if rerr != nil {
			t.Fatalf("render %d: %v", i, rerr)
		}
		if string(again) != string(first) {
			t.Fatalf("render is not deterministic on pass %d", i)
		}
	}

	out := string(first)
	if !strings.Contains(out, "GENERATED FILE - DO NOT EDIT") {
		t.Error("rendered output is missing the generated-file marker")
	}
	if !strings.Contains(out, "sha256:aa") || !strings.Contains(out, "sha256:bb") {
		t.Errorf("rendered output dropped an image digest:\n%s", out)
	}
	if !strings.Contains(out, "sourceCommit: "+doc.SourceCommit) {
		t.Errorf("rendered output dropped the source commit:\n%s", out)
	}
	if !strings.Contains(out, "options.image pulls by tag, not by digest") {
		t.Errorf("rendered header no longer states that an unpinned Certification pulls by tag:\n%s", out)
	}
	if !strings.Contains(out, "nccl-cre-all-reduce-bw and cre-training-goodput checks pin") {
		t.Errorf("rendered header no longer states that AICR's CRE checks pin the recorded digests:\n%s", out)
	}
}

// gitRepo returns a new repository dir whose single commit, commit, adds
// entries/a.yaml.
func gitRepo(t *testing.T) (dir, commit string) {
	t.Helper()
	dir = t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
		// Isolated from the caller's git configuration and hooks.
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "--quiet", "--template=")
	if err := os.MkdirAll(filepath.Join(dir, "entries"), 0o750); err != nil {
		t.Fatalf("mkdir entries: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "entries", "a.yaml"), []byte("dependencies: []\n"), 0o600); err != nil {
		t.Fatalf("write entry: %v", err)
	}
	git("add", ".")
	git("-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "fixture")
	git("tag", "-f", "v0.16.0")
	return dir, git("rev-parse", "HEAD")
}

func TestSourceCommit(t *testing.T) {
	t.Parallel()

	t.Run("clean checkout records HEAD", func(t *testing.T) {
		t.Parallel()

		dir, want := gitRepo(t)
		got, err := sourceCommit(t.Context(), filepath.Join(dir, "entries"))
		if err != nil {
			t.Fatalf("sourceCommit: %v", err)
		}
		if got != want {
			t.Errorf("sourceCommit = %q, want %q", got, want)
		}
	})

	// An edit under the entries directory means HEAD no longer describes the
	// files read.
	for _, tt := range []struct {
		name string
		path string
	}{
		{"modified tracked file", "a.yaml"},
		{"untracked file", "b.yaml"},
	} {
		t.Run(tt.name+" is rejected", func(t *testing.T) {
			t.Parallel()

			dir, _ := gitRepo(t)
			// A global excludes file could hide the untracked row.
			gitIn(t, dir, "config", "core.excludesFile", os.DevNull)
			entries := filepath.Join(dir, "entries")
			if err := os.WriteFile(filepath.Join(entries, tt.path), []byte("image: x\n"), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, err := sourceCommit(t.Context(), entries); err == nil {
				t.Error("sourceCommit on a dirty catalog = nil error, want rejection")
			}
		})
	}

	t.Run("directory outside a git checkout is rejected", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		if _, err := sourceCommit(t.Context(), dir); err == nil {
			t.Error("sourceCommit outside a checkout = nil error, want rejection")
		}
	})
}

func TestDedupeFetches(t *testing.T) {
	in := []runtimeFetch{
		{URL: "https://example.invalid/b.git", Ref: "v2"},
		{URL: "https://example.invalid/a.git", Ref: "v1"},
		{URL: "https://example.invalid/b.git", Ref: "v2"},
		// Same repository at a different ref is a distinct fetch, not a dupe.
		{URL: "https://example.invalid/a.git", Ref: "v2"},
	}
	got := dedupeFetches(in)
	if len(got) != 3 {
		t.Fatalf("got %d fetches, want 3: %v", len(got), got)
	}
	if got[0].URL != "https://example.invalid/a.git" || got[0].Ref != "v1" {
		t.Errorf("not sorted by URL then ref: %v", got)
	}
}

func TestSortedUnique(t *testing.T) {
	got := sortedUnique([]string{"c", "a", "b", "a"})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// TestNormalizeEntries pins the review follow-up on #3087: trimming happened
// inside the resolution loop, so the scope recorded in the committed closure
// kept whatever the flag was given.
func TestNormalizeEntries(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		input []string
		want  []string
	}{
		{
			// The flag value CodeRabbit named: a space after the comma and a
			// trailing one wrote " b" and "" into the file, and " b" sorted
			// ahead of "a".
			name:  "trailing and interior whitespace",
			input: []string{"training/b", " communication/a", ""},
			want:  []string{"communication/a", "training/b"},
		},
		{
			name:  "already normalized",
			input: []string{"communication/a", "training/b"},
			want:  []string{"communication/a", "training/b"},
		},
		{
			name:  "all empty",
			input: []string{"", "  "},
			want:  []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := normalizeEntries(tt.input)
			if len(got) != len(tt.want) {
				t.Fatalf("normalizeEntries(%q) = %q, want %q", tt.input, got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("entry %d = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// fakeLookup resolves public tags to a fixed digest, records every call and
// fails any lookup on the auth-gated registry.
type fakeLookup struct {
	mu    sync.Mutex
	calls []string
	err   error
}

func (f *fakeLookup) lookup(_ context.Context, image string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, image)
	if strings.HasPrefix(image, gatedRegistryPrefix) {
		return "", errors.New(errors.ErrCodeUnauthorized, "gated registry contacted")
	}
	if f.err != nil {
		return "", f.err
	}
	return "sha256:public", nil
}

// tcpxoFixture is a catalog root with an entries directory and the profile
// source beside it, plus the AICR installer and pin manifests.
type tcpxoFixture struct {
	entries   string
	installer string
	pins      []gatedManifest
}

func newTCPXOFixture(t *testing.T, files map[string]string) tcpxoFixture {
	t.Helper()
	root := t.TempDir()
	base := map[string]string{
		"entries/communication/nccl.yaml":    tcpxoEntry,
		"entries/_lib/deps/tcpxo-patch.yaml": tcpxoPatch,
		"entries/training/train.yaml": strings.Replace(
			strings.Replace(tcpxoEntry, "GCPH100NCCLImage", "GCPH100TrainingImage", 1),
			"{{ lib \"deps/tcpxo-patch.yaml\" . | indent 2 }}\n", "", 1),
		"tcpxo.go":       testProfileSource,
		"installer.yaml": testInstaller("v1.0.15@sha256:4c9f0de3f39455a2ea35e844e0fc92564ca5629f6b03250fde40e8160719dae4"),
		"runtime.yaml":   installerManifest("", "", testDaemonRef+"@"+testDaemonDigest),
	}
	maps.Copy(base, files)
	for rel, body := range base {
		if body == "" {
			continue
		}
		writeFile(t, filepath.Join(root, rel), body)
	}
	return tcpxoFixture{
		entries:   filepath.Join(root, "entries"),
		installer: filepath.Join(root, "installer.yaml"),
		pins:      []gatedManifest{{path: filepath.Join(root, "runtime.yaml")}},
	}
}

func (f tcpxoFixture) config(l *fakeLookup) deriveConfig {
	return deriveConfig{supported: acceptAnyVersion, lookupDigest: l.lookup, installerPath: f.installer, pinFiles: f.pins}
}

// acceptAnyVersion is a supported-version check that accepts every fixture
// checkout, for tests of what run reads rather than of the check itself.
func acceptAnyVersion(string, string) error { return nil }

func TestDerive(t *testing.T) {
	t.Parallel()

	scope := []string{"communication/nccl", "training/train"}

	t.Run("gcp adds the profile images and takes the daemon digest from the pin", func(t *testing.T) {
		t.Parallel()
		f := newTCPXOFixture(t, nil)
		l := &fakeLookup{}
		doc, err := derive(t.Context(), f.config(l), f.entries, "v0.16.0", "abc", "gcp", "h100", scope)
		if err != nil {
			t.Fatalf("derive: %v", err)
		}
		want := []closureImage{
			{Image: "example.invalid/base:v1", Digest: "sha256:public"},
			{Image: "nvcr.io/nvidia/pytorch:25.06-py3", Digest: "sha256:public"},
			{Image: testDaemonRef, Digest: testDaemonDigest},
		}
		if !slices.Equal(doc.Images, want) {
			t.Errorf("images = %v, want %v", doc.Images, want)
		}
		if doc.TCPXOPluginVersion != "v1.0.15" {
			t.Errorf("TCPXOPluginVersion = %q, want v1.0.15", doc.TCPXOPluginVersion)
		}
		for _, c := range l.calls {
			if strings.HasPrefix(c, gatedRegistryPrefix) {
				t.Errorf("lookupDigest called for gated image %s", c)
			}
		}
	})

	t.Run("the installer's release selects the profile", func(t *testing.T) {
		t.Parallel()
		f := newTCPXOFixture(t, map[string]string{
			"installer.yaml": testInstaller("v1.0.17"),
			"runtime.yaml":   installerManifest("", "", "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.23@"+testOtherDigest),
		})
		doc, err := derive(t.Context(), f.config(&fakeLookup{}), f.entries, "v0.16.0", "abc", "gcp", "h100", scope)
		if err != nil {
			t.Fatalf("derive: %v", err)
		}
		if doc.TCPXOPluginVersion != "v1.0.17" {
			t.Errorf("TCPXOPluginVersion = %q", doc.TCPXOPluginVersion)
		}
		// Each entry alone, so a swapped NCCL and training mapping shows.
		for _, tt := range []struct{ entry, want, notWant string }{
			{"communication/nccl", "nvcr.io/nvidia/pytorch:26.01-py3", "nvcr.io/nvidia/pytorch:25.08-py3"},
			{"training/train", "nvcr.io/nvidia/pytorch:25.08-py3", "nvcr.io/nvidia/pytorch:26.01-py3"},
		} {
			one, err := derive(t.Context(), f.config(&fakeLookup{}), f.entries, "v0.16.0", "abc", "gcp", "h100", []string{tt.entry})
			if err != nil {
				t.Fatalf("derive %s: %v", tt.entry, err)
			}
			got := make([]string, 0, len(one.Images))
			for _, img := range one.Images {
				got = append(got, img.Image)
			}
			if !slices.Contains(got, tt.want) || slices.Contains(got, tt.notWant) {
				t.Errorf("%s images = %v, want %s and not %s", tt.entry, got, tt.want, tt.notWant)
			}
		}
	})

	t.Run("aws never reads the TCPXO inputs", func(t *testing.T) {
		t.Parallel()
		f := newTCPXOFixture(t, nil)
		absent := filepath.Join(t.TempDir(), "absent")
		cfg := deriveConfig{supported: acceptAnyVersion, lookupDigest: (&fakeLookup{}).lookup, installerPath: absent, pinFiles: []gatedManifest{{path: absent}}}
		doc, err := derive(t.Context(), cfg, f.entries, "v0.16.0", "abc", "aws", "h100", scope)
		if err != nil {
			t.Fatalf("derive: %v", err)
		}
		if doc.TCPXOPluginVersion != "" {
			t.Errorf("TCPXOPluginVersion = %q, want empty", doc.TCPXOPluginVersion)
		}
		if len(doc.Images) != 1 || doc.Images[0].Image != "example.invalid/base:v1" {
			t.Errorf("images = %v, want the base image only", doc.Images)
		}
	})

	errCases := []struct {
		name     string
		files    map[string]string
		platform string
		lookup   *fakeLookup
		substr   string
		wantCode errors.ErrorCode
	}{
		{
			name:     "template field on a non-gcp target",
			files:    map[string]string{"entries/communication/nccl.yaml": "dependencies:\n- image: {{ .GCPH100NCCLImage }}\n"},
			platform: "aws",
			wantCode: errors.ErrCodeInvalidRequest,
			substr:   "entry communication/nccl has template image fields GCPH100NCCLImage on aws x h100",
		},
		{
			name: "gcp entry reaching no field",
			files: map[string]string{"entries/training/train.yaml": strings.NewReplacer(
				"image: {{ .GCPH100NCCLImage }}", "image: example.invalid/tcpxo:v2",
				"{{ lib \"deps/tcpxo-patch.yaml\" . | indent 2 }}\n", "").Replace(tcpxoEntry)},
			platform: "gcp",
			wantCode: errors.ErrCodeInvalidRequest,
			substr:   "entry training/train: gcp x h100 blocks reached no TCPXO template field",
		},
		{
			name: "unknown template field",
			files: map[string]string{"entries/communication/nccl.yaml": strings.Replace(tcpxoEntry,
				"GCPH100NCCLImage", "GCPH100OtherImage", 1)},
			platform: "gcp",
			wantCode: errors.ErrCodeInvalidRequest,
			substr:   "GCPH100OtherImage maps to no TCPXO profile field",
		},
		{
			name:     "gated image with no pin",
			files:    map[string]string{"runtime.yaml": installerManifest("", "", "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.20@"+testDaemonDigest)},
			platform: "gcp",
			wantCode: errors.ErrCodeNotFound,
			substr:   "has no digest pinned in",
		},
		{
			name:     "gated image with no pin names the pins there are",
			files:    map[string]string{"runtime.yaml": installerManifest("", "", "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.20@"+testDaemonDigest)},
			platform: "gcp",
			wantCode: errors.ErrCodeNotFound,
			substr:   "(pinned: us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.20)",
		},
		{
			name:     "digest-pinned catalog literal",
			files:    map[string]string{"entries/communication/nccl.yaml": strings.Replace(tcpxoEntry, "- image: example.invalid/base:v1", "- image: example.invalid/base:v1@sha256:"+strings.Repeat("b", 64), 1)},
			platform: "gcp",
			wantCode: errors.ErrCodeInvalidRequest,
			substr:   "repository:tag with no digest",
		},
		{
			name:     "untagged catalog literal",
			files:    map[string]string{"entries/communication/nccl.yaml": strings.Replace(tcpxoEntry, "- image: example.invalid/base:v1", "- image: example.invalid/base", 1)},
			platform: "aws",
			wantCode: errors.ErrCodeInvalidRequest,
			substr:   "closure image example.invalid/base must be repository:tag with no digest",
		},
		{
			name: "profile image pinned by digest",
			files: map[string]string{"tcpxo.go": strings.Replace(testProfileSource, `pytorchCUDA12Image = "nvcr.io/nvidia/pytorch:25.06-py3"`,
				`pytorchCUDA12Image = "nvcr.io/nvidia/pytorch:25.06-py3@sha256:`+strings.Repeat("a", 64)+`"`, 1)},
			platform: "gcp",
			wantCode: errors.ErrCodeInvalidRequest,
			substr:   "TCPXO profile field NCCLImage image nvcr.io/nvidia/pytorch:25.06-py3@sha256:",
		},
		{
			name:     "installer with no plugin",
			files:    map[string]string{"installer.yaml": installerManifest("", "", "ubuntu:26.04")},
			platform: "gcp",
			wantCode: errors.ErrCodeNotFound,
		},
		{
			name:     "installer release missing from the profile table",
			files:    map[string]string{"installer.yaml": testInstaller("v1.0.16")},
			platform: "gcp",
			wantCode: errors.ErrCodeNotFound,
			substr:   "has no entry for the installer's plugin release v1.0.16",
		},
		{
			name:     "lookup error propagates unwrapped",
			platform: "gcp",
			lookup:   &fakeLookup{err: errors.New(errors.ErrCodeUnavailable, "registry down")},
			wantCode: errors.ErrCodeUnavailable,
			substr:   "registry down",
		},
	}
	for _, tt := range errCases {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newTCPXOFixture(t, tt.files)
			l := tt.lookup
			if l == nil {
				l = &fakeLookup{}
			}
			_, err := derive(t.Context(), f.config(l), f.entries, "v0.16.0", "abc", tt.platform, "h100", scope)
			errorstest.WantError(t, err, tt.wantCode, tt.substr)
		})
	}

	t.Run("canceled context stops the digest loop", func(t *testing.T) {
		t.Parallel()
		f := newTCPXOFixture(t, nil)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		l := &fakeLookup{}
		_, err := derive(ctx, f.config(l), f.entries, "v0.16.0", "abc", "gcp", "h100", scope)
		errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
		if len(l.calls) != 0 {
			t.Errorf("lookupDigest called %d times after cancellation", len(l.calls))
		}
	})

	t.Run("no images is an error", func(t *testing.T) {
		t.Parallel()
		f := newTCPXOFixture(t, map[string]string{"entries/communication/empty.yaml": "dependencies: []\n"})
		_, err := derive(t.Context(), f.config(&fakeLookup{}), f.entries, "v0.16.0", "abc", "aws", "h100",
			[]string{"communication/empty"})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	})
}

func TestRenderTCPXOHeader(t *testing.T) {
	t.Parallel()

	doc := &closure{
		Component: "nvcre", SourceVersion: "v0.16.0", SourceCommit: "abc", Platform: "gcp", Architecture: "h100",
		Entries:            []string{"communication/nccl-all-reduce"},
		Images:             []closureImage{{Image: testDaemonRef, Digest: testDaemonDigest}},
		TCPXOPluginVersion: "v1.0.15",
	}
	out, err := render(doc)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	s := string(out)
	for _, want := range []string{tcpxoDigestParagraph, sourceCommitParagraph, "tcpxoPluginVersion: v1.0.15\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("rendered gcp closure missing %q", want)
		}
	}
	if strings.Contains(s, "nccl-cre-all-reduce-bw and cre-training-goodput checks pin") {
		t.Error("rendered gcp closure claims the CRE checks pin its digests")
	}
	if !strings.HasSuffix(s, "tcpxoPluginVersion: v1.0.15\n") {
		t.Error("tcpxoPluginVersion is not the last key")
	}
}

// TestRenderReproducesCommittedClosures checks that every committed closure is
// byte for byte what render emits for its own content: header and
// serialization only, not whether the content is current.
func TestRenderReproducesCommittedClosures(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob("../../recipes/components/nvcre/workload-images*.yaml")
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(paths) < 4 {
		t.Fatalf("found %d committed closures, want at least 4: %v", len(paths), paths)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			t.Parallel()
			committed, err := os.ReadFile(path) //nolint:gosec // fixed repo glob
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			var doc closure
			if err = yaml.Unmarshal(committed, &doc); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			rendered, err := render(&doc)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			if string(rendered) != string(committed) {
				t.Errorf("render does not reproduce %s", path)
			}
		})
	}
}

func TestRequireClean(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		edit     string
		wantCode errors.ErrorCode
	}{
		{name: "clean"},
		{name: "modified", edit: "entries/a.yaml", wantCode: errors.ErrCodeConflict},
		{name: "untracked", edit: "entries/b.yaml", wantCode: errors.ErrCodeConflict},
		{name: "change outside the pathspec", edit: "other.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir, _ := gitRepo(t)
			// requireClean runs git with the caller's configuration; a global
			// excludes file could hide the untracked row.
			gitIn(t, dir, "config", "core.excludesFile", os.DevNull)
			if tt.edit != "" {
				writeFile(t, filepath.Join(dir, tt.edit), "x\n")
			}
			err := requireClean(t.Context(), dir, "entries")
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("requireClean: %v", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
		})
	}

	t.Run("not a checkout", func(t *testing.T) {
		t.Parallel()
		errorstest.WantReportedCode(t, requireClean(t.Context(), t.TempDir(), "."), errors.ErrCodeInternal)
	})
}

// profileRepo returns a checkout holding entries/ and tcpxo.go, and its commit.
func profileRepo(t *testing.T) (dir, commit string) {
	t.Helper()
	dir, _ = gitRepo(t)
	writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "profile")
	gitIn(t, dir, "tag", "-f", "v0.16.0")
	return dir, gitIn(t, dir, "rev-parse", "HEAD")
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func checkProfileSourceErr(t *testing.T, entriesDir, commit string) error {
	t.Helper()
	_, err := checkProfileSource(t.Context(), entriesDir, commit)
	return err
}

func TestCheckProfileSource(t *testing.T) {
	t.Parallel()

	t.Run("clean regular file in the same checkout", func(t *testing.T) {
		t.Parallel()
		dir, commit := profileRepo(t)
		if err := checkProfileSourceErr(t, filepath.Join(dir, "entries"), commit); err != nil {
			t.Fatalf("checkProfileSource: %v", err)
		}
	})

	t.Run("modified", func(t *testing.T) {
		t.Parallel()
		dir, commit := profileRepo(t)
		writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource+"\n// edit\n")
		errorstest.WantReportedCode(t, checkProfileSourceErr(t, filepath.Join(dir, "entries"), commit),
			errors.ErrCodeConflict)
	})

	t.Run("untracked", func(t *testing.T) {
		t.Parallel()
		dir, commit := gitRepo(t)
		writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource)
		errorstest.WantReportedCode(t, checkProfileSourceErr(t, filepath.Join(dir, "entries"), commit),
			errors.ErrCodeConflict)
	})

	t.Run("missing", func(t *testing.T) {
		t.Parallel()
		dir, commit := gitRepo(t)
		errorstest.WantReportedCode(t, checkProfileSourceErr(t, filepath.Join(dir, "entries"), commit),
			errors.ErrCodeNotFound)
	})

	t.Run("symlink", func(t *testing.T) {
		t.Parallel()
		dir, commit := gitRepo(t)
		target := writeTemp(t, tcpxoSourceFile, testProfileSource)
		if err := os.Symlink(target, filepath.Join(dir, tcpxoSourceFile)); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		errorstest.WantReportedCode(t, checkProfileSourceErr(t, filepath.Join(dir, "entries"), commit),
			errors.ErrCodeInvalidRequest)
	})

	t.Run("different commit", func(t *testing.T) {
		t.Parallel()
		dir, _ := profileRepo(t)
		errorstest.WantReportedCode(t,
			checkProfileSourceErr(t, filepath.Join(dir, "entries"), "0000000000000000000000000000000000000000"),
			errors.ErrCodeConflict)
	})
}

func TestCanonicalCatalog(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	real := filepath.Join(root, "real", "entries")
	writeFile(t, filepath.Join(real, "a.yaml"), "x\n")
	link := filepath.Join(root, "link")
	if err := os.Symlink(filepath.Join(root, "real"), link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	for _, in := range []string{real, real + "/", filepath.Join(link, "entries"), filepath.Join(link, "entries") + "/."} {
		got, cerr := canonicalCatalog(in)
		if cerr != nil {
			t.Fatalf("canonicalCatalog(%q): %v", in, cerr)
		}
		if got != want {
			t.Errorf("canonicalCatalog(%q) = %q, want %q", in, got, want)
		}
	}
	_, err = canonicalCatalog(filepath.Join(root, "absent"))
	errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
}

func TestCheckOut(t *testing.T) {
	t.Parallel()

	tests := []struct {
		platform, arch string
		outSet         bool
		wantErr        bool
	}{
		{platform: "aws", arch: "h100"},
		{platform: "aws", arch: "h100", outSet: true},
		{platform: "aws", arch: "gb300", wantErr: true},
		{platform: "azure", arch: "h100", wantErr: true},
		{platform: "gcp", arch: "h100", wantErr: true},
		{platform: "gcp", arch: "h100", outSet: true},
		{platform: "azure", arch: "h100", outSet: true},
		{platform: "AWS", arch: "h100", wantErr: true},
		{platform: "aws", arch: "H100", wantErr: true},
	}
	for _, tt := range tests {
		err := checkOut(tt.platform, tt.arch, tt.outSet)
		if tt.wantErr {
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "-out")
		} else if err != nil {
			t.Errorf("checkOut(%s, %s, %v) = %v", tt.platform, tt.arch, tt.outSet, err)
		}
	}
}

// TestRunGCP drives run end to end over a local checkout: the profile source
// is checked, the closure written, and -check accepts it.
func TestRunGCP(t *testing.T) {
	t.Parallel()

	dir, _ := gitRepo(t)
	f := newTCPXOFixture(t, nil)
	for _, rel := range []string{"communication/nccl.yaml", "_lib/deps/tcpxo-patch.yaml", "training/train.yaml"} {
		body, err := os.ReadFile(filepath.Join(f.entries, rel)) //nolint:gosec // test fixture
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		writeFile(t, filepath.Join(dir, "entries", rel), string(body))
	}
	writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource)
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "gcp")
	gitIn(t, dir, "tag", "-f", "v0.16.0")

	cfg := f.config(&fakeLookup{})
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	scope := []string{"communication/nccl", "training/train"}
	if err := run(t.Context(), cfg, "v0.16.0", "gcp", "h100", scope, out, filepath.Join(dir, "entries"), false); err != nil {
		t.Fatalf("run: %v", err)
	}
	if err := run(t.Context(), cfg, "v0.16.0", "gcp", "h100", scope, out, filepath.Join(dir, "entries"), true); err != nil {
		t.Fatalf("run -check: %v", err)
	}

	writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource+"\n// local edit\n")
	err := run(t.Context(), cfg, "v0.16.0", "gcp", "h100", scope, out, filepath.Join(dir, "entries"), true)
	errorstest.WantReportedCode(t, err, errors.ErrCodeConflict)
}

// gcpRepo returns a committed catalog checkout laid out like upstream: entries/
// with a gcp x h100 entry and the TCPXO patch, and tcpxo.go beside it. edit, if
// set, changes the tree before the commit.
func gcpRepo(t *testing.T, edit func(dir string)) (dir, commit string, f tcpxoFixture) {
	t.Helper()
	dir, _ = gitRepo(t)
	f = newTCPXOFixture(t, nil)
	writeFile(t, filepath.Join(dir, "entries", "communication", "nccl.yaml"), tcpxoEntry)
	writeFile(t, filepath.Join(dir, "entries", "_lib", "deps", "tcpxo-patch.yaml"), tcpxoPatch)
	writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource)
	if edit != nil {
		edit(dir)
	}
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "gcp")
	gitIn(t, dir, "tag", "-f", "v0.16.0")
	return dir, gitIn(t, dir, "rev-parse", "HEAD"), f
}

func runGCP(t *testing.T, cfg deriveConfig, dir, out string, check bool) error {
	t.Helper()
	return run(t.Context(), cfg, "v0.16.0", "gcp", "h100", []string{"communication/nccl"}, out,
		filepath.Join(dir, "entries"), check)
}

func wantNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s exists after a failed run (stat err %v)", path, err)
	}
}

// TestRequireCleanHostileGit covers git states in which status reports the
// profile source clean although its working-tree bytes are not the commit's.
// A change git status hides is harmless, because the profile is read from the
// commit; any other such state fails the run.
func TestRequireCleanHostileGit(t *testing.T) {
	const edited = testProfileSource + "\n// local edit\n"
	hiddenEdit := strings.Replace(testProfileSource, "nvcr.io/nvidia/pytorch:25.06-py3", "example.invalid/EDITED:v1", 1)
	tests := []struct {
		name        string
		untracked   bool
		gitignore   bool
		gitConfig   string
		mutate      func(t *testing.T, dir string)
		wantCode    errors.ErrorCode
		committedOK bool
	}{
		{name: "skip-worktree", committedOK: true, mutate: func(t *testing.T, dir string) {
			gitIn(t, dir, "update-index", "--skip-worktree", tcpxoSourceFile)
			writeFile(t, filepath.Join(dir, tcpxoSourceFile), hiddenEdit)
		}},
		{name: "assume-unchanged", committedOK: true, mutate: func(t *testing.T, dir string) {
			gitIn(t, dir, "update-index", "--assume-unchanged", tcpxoSourceFile)
			writeFile(t, filepath.Join(dir, tcpxoSourceFile), hiddenEdit)
		}},
		{name: "line-ending conversion", committedOK: true, mutate: func(t *testing.T, dir string) {
			gitIn(t, dir, "config", "core.autocrlf", "true")
			if err := os.Remove(filepath.Join(dir, tcpxoSourceFile)); err != nil {
				t.Fatalf("remove: %v", err)
			}
			gitIn(t, dir, "checkout", "--", tcpxoSourceFile)
			data, err := os.ReadFile(filepath.Join(dir, tcpxoSourceFile)) //nolint:gosec // test fixture
			if err != nil || !strings.Contains(string(data), "\r\n") {
				t.Fatalf("checkout did not convert line endings (err %v)", err)
			}
		}},
		{name: "untracked with untracked files hidden", untracked: true, gitConfig: "[status]\n\tshowUntrackedFiles = no\n"},
		{name: "untracked and globally excluded", untracked: true, gitConfig: "[core]\n\texcludesFile = EXCLUDES\n"},
		{name: "untracked and ignored by a committed .gitignore", untracked: true, gitignore: true},
		{name: "mode-only change", mutate: func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, tcpxoSourceFile), 0o700); err != nil {
				t.Fatalf("chmod: %v", err)
			}
		}},
		{name: "fifo", mutate: func(t *testing.T, dir string) {
			p := filepath.Join(dir, tcpxoSourceFile)
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Fatalf("mkfifo: %v", err)
			}
		}},
		{name: "directory", mutate: func(t *testing.T, dir string) {
			p := filepath.Join(dir, tcpxoSourceFile)
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if err := os.Mkdir(p, 0o750); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
		}},
		{name: "plain edit", wantCode: errors.ErrCodeConflict, mutate: func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, tcpxoSourceFile), edited)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.gitConfig != "" {
				cfgDir := t.TempDir()
				excludes := filepath.Join(cfgDir, "excludes")
				writeFile(t, excludes, tcpxoSourceFile+"\n")
				cfg := filepath.Join(cfgDir, "gitconfig")
				writeFile(t, cfg, strings.ReplaceAll(tt.gitConfig, "EXCLUDES", excludes))
				t.Setenv("GIT_CONFIG_GLOBAL", cfg)
			}
			dir, _, f := gcpRepo(t, func(dir string) {
				if tt.gitignore {
					writeFile(t, filepath.Join(dir, ".gitignore"), tcpxoSourceFile+"\n")
				}
				if tt.untracked {
					if err := os.Remove(filepath.Join(dir, tcpxoSourceFile)); err != nil {
						t.Fatalf("remove: %v", err)
					}
				}
			})
			if tt.untracked {
				writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource)
			}
			if tt.mutate != nil {
				tt.mutate(t, dir)
			}
			l := &fakeLookup{}
			out := filepath.Join(t.TempDir(), "gcp.yaml")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err := run(ctx, f.config(l), "v0.16.0", "gcp", "h100", []string{"communication/nccl"}, out,
				filepath.Join(dir, "entries"), false)
			if tt.committedOK {
				if err != nil {
					t.Fatalf("run = %v, want the committed profile read", err)
				}
				data, readErr := os.ReadFile(out) //nolint:gosec // test output
				if readErr != nil {
					t.Fatalf("read: %v", readErr)
				}
				if strings.Contains(string(data), "EDITED") || !strings.Contains(string(data), "pytorch:25.06-py3") {
					t.Errorf("closure does not reflect the committed profile:\n%s", data)
				}
				return
			}
			code := errorstest.ReportedCode(err)
			switch {
			case tt.wantCode != "" && code != tt.wantCode:
				t.Fatalf("run = %v, want %s", err, tt.wantCode)
			case code != errors.ErrCodeConflict && code != errors.ErrCodeInvalidRequest:
				t.Fatalf("run = %v, want Conflict or InvalidRequest", err)
			}
			if len(l.calls) != 0 {
				t.Errorf("lookupDigest called %d times", len(l.calls))
			}
			wantNoFile(t, out)
		})
	}

	t.Run("committed and unchanged control", func(t *testing.T) {
		dir, commit, f := gcpRepo(t, nil)
		out := filepath.Join(t.TempDir(), "gcp.yaml")
		if err := runGCP(t, f.config(&fakeLookup{}), dir, out, false); err != nil {
			t.Fatalf("run: %v", err)
		}
		data, err := os.ReadFile(out) //nolint:gosec // test output
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !strings.Contains(string(data), "sourceCommit: "+commit) {
			t.Errorf("output does not record HEAD %s", commit)
		}
	})
}

// TestRunRejectsDecoys checks that inputs built to slip past one check fail the
// run before any digest lookup or write.
func TestRunRejectsDecoys(t *testing.T) {
	t.Parallel()

	gcpBlock := func(line string) func(dir string) {
		return func(dir string) {
			writeFile(t, filepath.Join(dir, "entries", "communication", "nccl.yaml"),
				strings.Replace(tcpxoEntry, "    trainer:\n", "    trainer:\n      "+line+"\n", 1))
		}
	}
	tests := []struct {
		name      string
		edit      func(dir string)
		installer string
		substr    string
	}{
		{
			name:      "commented release beside a live pre-release",
			installer: installerManifest("# "+testPluginRef+"v1.0.15", "", testPluginRef+"v1.0.15-rc1"),
		},
		{
			name: "profile sets a field twice",
			edit: func(dir string) {
				writeFile(t, filepath.Join(dir, tcpxoSourceFile), strings.Replace(testProfileSource,
					"\t\tNCCLImage:     pytorchCUDA12Image,\n",
					"\t\tNCCLImage:     pytorchCUDA12Image,\n\t\tNCCLImage:     \"example.invalid/other:v1\",\n", 1))
			},
		},
		{name: "escaped image key", edit: gcpBlock(`"im\u0061ge": nvcr.io/x:1`), substr: `im\\u0061ge`},
		{name: "space before the colon", edit: gcpBlock("image : nvcr.io/x:1"), substr: "image : nvcr.io/x:1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir, _, f := gcpRepo(t, tt.edit)
			if tt.installer != "" {
				writeFile(t, f.installer, tt.installer)
			}
			l := &fakeLookup{}
			outDir := t.TempDir()
			absent := filepath.Join(outDir, "absent.yaml")
			sentinel := filepath.Join(outDir, "sentinel.yaml")
			writeFile(t, sentinel, "SENTINEL\n")
			for _, out := range []string{absent, sentinel} {
				err := runGCP(t, f.config(l), dir, out, false)
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "")
				if tt.substr != "" && !strings.Contains(fmt.Sprint(err), tt.substr) {
					t.Errorf("error does not name the line %q: %v", tt.substr, err)
				}
			}
			if len(l.calls) != 0 {
				t.Errorf("lookupDigest called %d times", len(l.calls))
			}
			wantNoFile(t, absent)
			if data, _ := os.ReadFile(sentinel); string(data) != "SENTINEL\n" { //nolint:gosec // test output
				t.Errorf("sentinel overwritten: %q", data)
			}
		})
	}
}

// TestRunOutputPaths checks the code each failed -check or write reports, and
// that a run failing before the write (a missing installer) leaves an existing
// output file alone.
func TestRunOutputPaths(t *testing.T) {
	t.Parallel()

	t.Run("check against a missing file", func(t *testing.T) {
		t.Parallel()
		dir, _, f := gcpRepo(t, nil)
		err := runGCP(t, f.config(&fakeLookup{}), dir, filepath.Join(t.TempDir(), "absent.yaml"), true)
		errorstest.WantError(t, err, errors.ErrCodeNotFound, "read committed closure")
	})

	t.Run("check against a stale file", func(t *testing.T) {
		t.Parallel()
		dir, _, f := gcpRepo(t, nil)
		out := filepath.Join(t.TempDir(), "gcp.yaml")
		if err := runGCP(t, f.config(&fakeLookup{}), dir, out, false); err != nil {
			t.Fatalf("run: %v", err)
		}
		data, err := os.ReadFile(out) //nolint:gosec // test output
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		writeFile(t, out, strings.Replace(string(data), "sha256:public", "sha256:stale", 1))
		errorstest.WantError(t, runGCP(t, f.config(&fakeLookup{}), dir, out, true), errors.ErrCodeConflict, "is stale")
	})

	t.Run("unwritable output", func(t *testing.T) {
		t.Parallel()
		dir, _, f := gcpRepo(t, nil)
		// A path under a regular file cannot be created, even by root.
		notDir := writeTemp(t, "file", "x\n")
		err := runGCP(t, f.config(&fakeLookup{}), dir, filepath.Join(notDir, "x.yaml"), false)
		errorstest.WantError(t, err, errors.ErrCodeInternal, "write closure")
	})

	t.Run("missing installer leaves an existing file untouched", func(t *testing.T) {
		t.Parallel()
		dir, _, f := gcpRepo(t, nil)
		cfg := f.config(&fakeLookup{})
		cfg.installerPath = filepath.Join(t.TempDir(), "absent.yaml")
		out := filepath.Join(t.TempDir(), "sent.yaml")
		writeFile(t, out, "SENTINEL\n")
		errorstest.WantReportedCode(t, runGCP(t, cfg, dir, out, false), errors.ErrCodeNotFound)
		if data, _ := os.ReadFile(out); string(data) != "SENTINEL\n" { //nolint:gosec // test output
			t.Errorf("sentinel overwritten: %q", data)
		}
	})

	t.Run("missing catalog", func(t *testing.T) {
		t.Parallel()
		err := runGCP(t, deriveConfig{}, filepath.Join(t.TempDir(), "absent"), filepath.Join(t.TempDir(), "x.yaml"), false)
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
	})

	t.Run("aws ignores a dirty profile source and absent TCPXO inputs", func(t *testing.T) {
		t.Parallel()
		dir, _, _ := gcpRepo(t, nil)
		writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource+"\n// edit\n")
		absent := filepath.Join(t.TempDir(), "absent")
		cfg := deriveConfig{supported: acceptAnyVersion, lookupDigest: (&fakeLookup{}).lookup, installerPath: absent, pinFiles: []gatedManifest{{path: absent}}}
		out := filepath.Join(t.TempDir(), "aws.yaml")
		if err := run(t.Context(), cfg, "v0.16.0", "aws", "h100", []string{"communication/nccl"}, out,
			filepath.Join(dir, "entries"), false); err != nil {
			t.Fatalf("run: %v", err)
		}
		data, err := os.ReadFile(out) //nolint:gosec // test output
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if strings.Contains(string(data), "tcpxoPluginVersion") {
			t.Error("aws closure carries tcpxoPluginVersion")
		}
	})

	t.Run("committed CRLF entry resolves like LF", func(t *testing.T) {
		t.Parallel()
		awsRun := func(crlf bool) string {
			dir, commit, f := gcpRepo(t, func(dir string) {
				if crlf {
					gitIn(t, dir, "config", "core.autocrlf", "false")
					writeFile(t, filepath.Join(dir, "entries", "communication", "nccl.yaml"), strings.ReplaceAll(tcpxoEntry, "\n", "\r\n"))
				}
			})
			if crlf && !strings.Contains(gitIn(t, dir, "cat-file", "-p", "HEAD:entries/communication/nccl.yaml"), "\r\n") {
				t.Fatal("committed entry has no CRLF")
			}
			out := filepath.Join(t.TempDir(), "aws.yaml")
			if err := run(t.Context(), f.config(&fakeLookup{}), "v0.16.0", "aws", "h100", []string{"communication/nccl"}, out,
				filepath.Join(dir, "entries"), false); err != nil {
				t.Fatalf("run (crlf=%v): %v", crlf, err)
			}
			data, err := os.ReadFile(out) //nolint:gosec // test output
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			return strings.ReplaceAll(string(data), commit, "COMMIT")
		}
		if lf, crlf := awsRun(false), awsRun(true); crlf != lf {
			t.Errorf("CRLF closure differs from LF:\n--- LF\n%s\n--- CRLF\n%s", lf, crlf)
		}
	})

	t.Run("nested checkout is rejected", func(t *testing.T) {
		t.Parallel()
		outer, _, f := gcpRepo(t, nil)
		inner := filepath.Join(outer, "entries")
		gitIn(t, inner, "init", "--quiet", "--template=")
		gitIn(t, inner, "add", ".")
		gitIn(t, inner, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "inner")
		gitIn(t, inner, "tag", "-f", "v0.16.0")
		l := &fakeLookup{}
		out := filepath.Join(t.TempDir(), "x.yaml")
		err := runGCP(t, f.config(l), outer, out, false)
		errorstest.WantError(t, err, errors.ErrCodeConflict, "not in the catalog's checkout")
		if len(l.calls) != 0 {
			t.Errorf("lookupDigest called %d times", len(l.calls))
		}
		wantNoFile(t, out)
	})

	t.Run("linked worktree", func(t *testing.T) {
		t.Parallel()
		dir, commit, f := gcpRepo(t, nil)
		wt := filepath.Join(t.TempDir(), "wt")
		gitIn(t, dir, "worktree", "add", "--quiet", "--detach", wt, "HEAD")
		out := filepath.Join(t.TempDir(), "x.yaml")
		if err := runGCP(t, f.config(&fakeLookup{}), wt, out, false); err != nil {
			t.Fatalf("run in a linked worktree: %v", err)
		}
		data, err := os.ReadFile(out) //nolint:gosec // test output
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if !strings.Contains(string(data), "sourceCommit: "+commit) {
			t.Error("linked worktree output does not record HEAD")
		}
	})
}

// TestProfileSourceIsParsedFromVerifiedBytes checks that derive parses the
// bytes checkProfileSource verified, not whatever is on disk afterwards.
func TestProfileSourceIsParsedFromVerifiedBytes(t *testing.T) {
	t.Parallel()

	dir, commit := profileRepo(t)
	verified, err := checkProfileSource(t.Context(), filepath.Join(dir, "entries"), commit)
	if err != nil {
		t.Fatalf("checkProfileSource: %v", err)
	}
	if string(verified) != testProfileSource {
		t.Fatal("checkProfileSource did not return the committed bytes")
	}

	f := newTCPXOFixture(t, map[string]string{
		"tcpxo.go": strings.Replace(testProfileSource, "nvcr.io/nvidia/pytorch:25.06-py3", "example.invalid/swapped:v1", 1),
	})
	cfg := f.config(&fakeLookup{})
	cfg.profileSource = verified
	doc, err := derive(t.Context(), cfg, f.entries, "v0.16.0", "abc", "gcp", "h100",
		[]string{"communication/nccl", "training/train"})
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	for _, img := range doc.Images {
		if strings.Contains(img.Image, "swapped") {
			t.Errorf("derive read the on-disk file instead of the verified bytes: %s", img.Image)
		}
	}
}

// TestReadCommitBlob checks that the profile bytes come from the recorded
// commit's object, whatever HEAD or the working tree hold.
func TestReadCommitBlob(t *testing.T) {
	t.Parallel()

	dir, first := profileRepo(t)
	writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource+"\n// second\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "second")
	gitIn(t, dir, "tag", "-f", "v0.16.0")
	second := gitIn(t, dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(dir, tcpxoSourceFile), "package catalog // working-tree edit\n")

	for _, tt := range []struct {
		commit, want string
	}{
		{first, testProfileSource},
		{second, testProfileSource + "\n// second\n"},
	} {
		data, err := readCommitBlob(t.Context(), dir, tt.commit, tcpxoSourceFile)
		if err != nil {
			t.Fatalf("readCommitBlob(%s): %v", tt.commit, err)
		}
		if string(data) != tt.want {
			t.Errorf("readCommitBlob(%s) returned other bytes than the commit records", tt.commit)
		}
	}
	_, err := readCommitBlob(t.Context(), dir, first, "absent.go")
	errorstest.WantReportedCode(t, err, errors.ErrCodeConflict)

	writeFile(t, filepath.Join(dir, "limit.txt"), strings.Repeat("x", maxSourceBytes))
	writeFile(t, filepath.Join(dir, "big.txt"), strings.Repeat("x", maxSourceBytes+1))
	gitIn(t, dir, "add", "limit.txt", "big.txt")
	gitIn(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "sizes")
	third := gitIn(t, dir, "rev-parse", "HEAD")
	if data, limitErr := readCommitBlob(t.Context(), dir, third, "limit.txt"); limitErr != nil || len(data) != maxSourceBytes {
		t.Errorf("readCommitBlob(limit.txt) = %d bytes, %v; want %d bytes", len(data), limitErr, maxSourceBytes)
	}
	_, err = readCommitBlob(t.Context(), dir, third, "big.txt")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "exceeds the size limit")
}
