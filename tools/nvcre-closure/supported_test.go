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
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"golang.org/x/mod/semver"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func TestRequireSupported(t *testing.T) {
	t.Parallel()

	check := requireSupported(map[string]string{"v0.9.0": "nine", "v0.16.0": "aaa"})
	if err := check("v0.16.0", "aaa"); err != nil {
		t.Errorf("supported version at its commit: %v", err)
	}
	errorstest.WantError(t, check("v0.16.0", "bbb"), errors.ErrCodeConflict, "the tag has moved")
	err := check("v0.17.0", "ccc")
	for _, want := range []string{
		"NVCRE v0.17.0 is not a version",
		"(supported: v0.9.0, v0.16.0)",
		"git diff aaa ccc -- pkg/catalog, the changes since v0.16.0",
		"\n\"v0.17.0\": \"ccc\",",
	} {
		errorstest.WantError(t, err, errors.ErrCodeConflict, want)
	}
	errorstest.WantError(t, requireSupported(map[string]string{})("v1.0.0", "ddd"), errors.ErrCodeConflict,
		"git diff <last supported commit> ddd -- pkg/catalog")
}

// TestSupportedVersionsCoverRegistryPin checks offline that the registry's
// NVCRE pin is a supported version and that every committed closure was
// derived from that version at the supported commit.
func TestSupportedVersionsCoverRegistryPin(t *testing.T) {
	t.Parallel()

	version, err := pinnedChartVersion("../../" + registryPath)
	if err != nil {
		t.Fatalf("pinnedChartVersion: %v", err)
	}
	commit, ok := supportedVersions[version]
	if !ok {
		t.Fatalf("supportedVersions has no entry for the registry's nvcre pin %s", version)
	}
	// requireSupported orders the versions by semver to pick the diff baseline.
	for v, c := range supportedVersions {
		if !semver.IsValid(v) || !commitPattern.MatchString(c) {
			t.Errorf("supportedVersions entry %q: %q is not a semver version and a full commit id", v, c)
		}
	}
	if !commitPattern.MatchString(commit) {
		t.Errorf("supportedVersions[%s] = %q, not a full commit id", version, commit)
	}
	paths, err := filepath.Glob("../../recipes/components/nvcre/workload-images*.yaml")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no committed closures found (err %v)", err)
	}
	for _, p := range paths {
		data, err := os.ReadFile(p) //nolint:gosec // repo file
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		var doc struct {
			SourceVersion string `yaml:"sourceVersion"`
			SourceCommit  string `yaml:"sourceCommit"`
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			t.Fatalf("parse %s: %v", p, err)
		}
		if doc.SourceVersion != version || doc.SourceCommit != commit {
			t.Errorf("%s records %s at %s, want %s at %s; run make nvcre-closure",
				filepath.Base(p), doc.SourceVersion, doc.SourceCommit, version, commit)
		}
	}
}

// TestRunRequiresSupportedVersion checks that run stops on a version the tool
// has not been checked against before reading the catalog.
func TestRunRequiresSupportedVersion(t *testing.T) {
	t.Parallel()

	dir, commit, f := gcpRepo(t, nil)
	cfg := f.config(&fakeLookup{})
	cfg.supported = requireSupported(map[string]string{"v0.16.0": commit})
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	if err := runGCP(t, cfg, dir, out, false); err != nil {
		t.Fatalf("run at a supported version: %v", err)
	}

	cfg.supported = requireSupported(map[string]string{"v0.15.0": commit})
	errorstest.WantError(t, runGCP(t, cfg, dir, out, false), errors.ErrCodeConflict, "NVCRE v0.16.0 is not a version")

	cfg.supported = requireSupported(map[string]string{"v0.16.0": strings.Repeat("0", 40)})
	errorstest.WantError(t, runGCP(t, cfg, dir, out, false), errors.ErrCodeConflict, "the tag has moved")

	cfg.supported = nil
	errorstest.WantReportedCode(t, runGCP(t, cfg, dir, out, false), errors.ErrCodeInternal)
}

func TestRequireTaggedRef(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		image string
		ok    bool
	}{
		{"nvcr.io/nvidia/pytorch:25.06-py3", true},
		{"us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21", true},
		{"nvcr.io/nvidia/pytorch", false},
		{"nvcr.io/nvidia/pytorch:25.06-py3@sha256:" + strings.Repeat("a", 64), false},
		{"us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21+build1", false},
		{"registry:5000/repo", false},
		{"nvcr.io/nvidia/Pytorch:25.06-py3", false},
	} {
		err := requireTaggedRef(tt.image)
		if tt.ok && err != nil {
			t.Errorf("requireTaggedRef(%q) = %v, want nil", tt.image, err)
		}
		if !tt.ok {
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.image)
		}
	}
}

// TestGitHelpersReportCancellation checks that a git command killed by its
// context is reported as canceled, not as a missing file or a bad checkout.
func TestGitHelpersReportCancellation(t *testing.T) {
	t.Parallel()

	dir, commit := gitRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for name, call := range map[string]func() error{
		"readCommitBlob": func() error { _, err := readCommitBlob(ctx, dir, commit, "entries/a.yaml"); return err },
		"headCommit":     func() error { _, err := headCommit(ctx, dir); return err },
		"requireClean":   func() error { return requireClean(ctx, dir, ".") },
		"requireTagAt":   func() error { return requireTagAt(ctx, dir, "v0.16.0", commit) },
	} {
		err := call()
		if got := errorstest.ReportedCode(err); got != errors.ErrCodeCanceled {
			t.Errorf("%s on a canceled context reported %q, want %q", name, got, errors.ErrCodeCanceled)
		}
		if err != nil && (strings.Contains(err.Error(), "does not contain") || strings.Contains(err.Error(), "requires the catalog")) {
			t.Errorf("%s on a canceled context blames the catalog: %v", name, err)
		}
	}
}

// TestRequireTagAt checks that a local catalog checkout records a
// tag-to-commit pairing only when the tag points at its HEAD.
func TestRequireTagAt(t *testing.T) {
	t.Parallel()

	dir, commit := gitRepo(t)
	if err := requireTagAt(t.Context(), dir, "v0.16.0", commit); err != nil {
		t.Errorf("tag at HEAD: %v", err)
	}
	errorstest.WantError(t, requireTagAt(t.Context(), dir, "v9.9.9", commit), errors.ErrCodeConflict, "has no tag v9.9.9")

	writeFile(t, filepath.Join(dir, "entries", "b.yaml"), "dependencies: []\n")
	gitIn(t, dir, "add", ".")
	gitIn(t, dir, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--quiet", "-m", "after the tag")
	head := gitIn(t, dir, "rev-parse", "HEAD")
	errorstest.WantError(t, requireTagAt(t.Context(), dir, "v0.16.0", head), errors.ErrCodeConflict, "but tag v0.16.0 points to "+commit)

	// A branch named like the version is not its tag.
	gitIn(t, dir, "branch", "v9.9.8", head)
	errorstest.WantError(t, requireTagAt(t.Context(), dir, "v9.9.8", head), errors.ErrCodeConflict, "has no tag v9.9.8")
}

// TestRunChecksVersionBeforeReading checks that an unsupported version stops
// run before it scans the catalog, looks up a digest or writes a file: a
// catalog the scanner would reject still reports the version.
func TestRunChecksVersionBeforeReading(t *testing.T) {
	t.Parallel()

	dir, _, f := gcpRepo(t, func(dir string) {
		writeFile(t, filepath.Join(dir, "entries", "communication", "nccl.yaml"), "image: [unreadable\n")
	})
	l := &fakeLookup{}
	cfg := f.config(l)
	cfg.supported = requireSupported(map[string]string{})
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	errorstest.WantError(t, runGCP(t, cfg, dir, out, false), errors.ErrCodeConflict, "is not a version")
	if len(l.calls) != 0 {
		t.Errorf("looked up %v before the version check", l.calls)
	}
	wantNoFile(t, out)
}

// TestRunReadsCatalogFromCommit checks that an entry edit git status does not
// show cannot reach the closure: entries are read from the recorded commit.
func TestRunReadsCatalogFromCommit(t *testing.T) {
	t.Parallel()

	dir, _, f := gcpRepo(t, nil)
	entry := filepath.Join(dir, "entries", "communication", "nccl.yaml")
	gitIn(t, dir, "update-index", "--skip-worktree", "entries/communication/nccl.yaml")
	writeFile(t, entry, strings.Replace(tcpxoEntry, "example.invalid/base:v1", "example.invalid/edited:v1", 1))
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	if err := runGCP(t, f.config(&fakeLookup{}), dir, out, false); err != nil {
		t.Fatalf("run: %v", err)
	}
	data, err := os.ReadFile(out) //nolint:gosec // test output
	if err != nil {
		t.Fatalf("read closure: %v", err)
	}
	if strings.Contains(string(data), "example.invalid/edited") || !strings.Contains(string(data), "example.invalid/base:v1") {
		t.Errorf("closure was not derived from the committed entry:\n%s", data)
	}
}

// TestRunRejectsRedirectedInclude checks that a working-tree symlink git
// status does not show cannot choose which committed file an include reads.
func TestRunRejectsRedirectedInclude(t *testing.T) {
	t.Parallel()

	dir, _, f := gcpRepo(t, nil)
	patch := filepath.Join(dir, "entries", "_lib", "deps", "tcpxo-patch.yaml")
	gitIn(t, dir, "update-index", "--skip-worktree", "entries/_lib/deps/tcpxo-patch.yaml")
	if err := os.Remove(patch); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.Symlink("../../a.yaml", patch); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	err := runGCP(t, f.config(&fakeLookup{}), dir, out, false)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "is reached through a symlink in the working tree")
	wantNoFile(t, out)
}

// TestReadCommitBlobIgnoresReplaceRefs checks that a local refs/replace entry
// cannot change the bytes a recorded commit reads as.
func TestReadCommitBlobIgnoresReplaceRefs(t *testing.T) {
	t.Parallel()

	dir, commit := gitRepo(t)
	original := gitIn(t, dir, "rev-parse", commit+":entries/a.yaml")
	writeFile(t, filepath.Join(dir, "swap.yaml"), "image: example.invalid/swapped:v1\n")
	swapped := gitIn(t, dir, "hash-object", "-w", filepath.Join(dir, "swap.yaml"))
	gitIn(t, dir, "replace", original, swapped)
	got, err := readCommitBlob(t.Context(), dir, commit, "entries/a.yaml")
	if err != nil {
		t.Fatalf("readCommitBlob: %v", err)
	}
	if string(got) != "dependencies: []\n" {
		t.Errorf("readCommitBlob = %q, want the committed bytes despite the replace ref", got)
	}
}

// TestManifestErrorsNameTheFile checks that a parse or render failure in an
// AICR manifest names the file, which the underlying error does not.
func TestManifestErrorsNameTheFile(t *testing.T) {
	t.Parallel()

	installer := writeTemp(t, "installer.yaml", "image: [\n")
	_, err := pinnedTCPXOPlugin(installer)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, installer)

	runtime := writeTemp(t, "runtime.yaml", installerManifest(`{{ template "nope" }}`, "", testDaemonRef+"@"+testDaemonDigest))
	err = requireContainerRuns(runtime, []byte(`{{ template "nope" }}`), testDaemonRef+"@"+testDaemonDigest)
	if err == nil || !strings.Contains(err.Error(), "render runtime manifest "+runtime) {
		t.Errorf("render failure = %v, want it to name %s", err, runtime)
	}
}

// TestRunNeverReadsAnEmptyCommittedProfileFromTheWorkTree checks that an empty
// committed tcpxo.go is parsed as empty, not replaced by a hidden local copy.
func TestRunNeverReadsAnEmptyCommittedProfileFromTheWorkTree(t *testing.T) {
	t.Parallel()

	dir, _, f := gcpRepo(t, func(dir string) {
		writeFile(t, filepath.Join(dir, tcpxoSourceFile), "")
	})
	gitIn(t, dir, "update-index", "--skip-worktree", tcpxoSourceFile)
	writeFile(t, filepath.Join(dir, tcpxoSourceFile), testProfileSource)
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	err := runGCP(t, f.config(&fakeLookup{}), dir, out, false)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	wantNoFile(t, out)
}

// TestRunRequiresTheVersionTag checks that run refuses a checkout whose
// version tag is missing, so the closure never pairs a version with a commit
// the tag does not name.
func TestRunRequiresTheVersionTag(t *testing.T) {
	t.Parallel()

	dir, _, f := gcpRepo(t, nil)
	gitIn(t, dir, "tag", "-d", "v0.16.0")
	out := filepath.Join(t.TempDir(), "gcp.yaml")
	errorstest.WantError(t, runGCP(t, f.config(&fakeLookup{}), dir, out, false), errors.ErrCodeConflict, "has no tag v0.16.0")
	wantNoFile(t, out)
}
