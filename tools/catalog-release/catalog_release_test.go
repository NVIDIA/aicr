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
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	evattest "aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
)

const testDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

type fakePublishDeps struct {
	pkgOpts  oci.PackageOptions
	pushTag  string
	attested *attestation.AttestSubject
	attached *evattest.AttachReferrerOptions
}

func (f *fakePublishDeps) deps() publishDeps {
	return publishDeps{
		pkg: func(_ context.Context, opts oci.PackageOptions) (*oci.PackageResult, error) {
			f.pkgOpts = opts
			return &oci.PackageResult{StorePath: "store", Descriptor: ociv1.Descriptor{
				MediaType: ociv1.MediaTypeImageManifest, Digest: digest.Digest(testDigest), Size: 512}}, nil
		},
		push: func(_ context.Context, _ string, desc ociv1.Descriptor, opts oci.PushOptions) (*oci.PushResult, error) {
			f.pushTag = opts.Tag
			return &oci.PushResult{Digest: desc.Digest.String(), MediaType: desc.MediaType, Size: desc.Size}, nil
		},
		attest: func(_ context.Context, s attestation.AttestSubject) ([]byte, error) {
			f.attested = &s
			return []byte(`{"bundle": true}`), nil
		},
		attach: func(_ context.Context, opts evattest.AttachReferrerOptions) (*evattest.PushResult, error) {
			f.attached = &opts
			return &evattest.PushResult{}, nil
		},
	}
}

func TestPublish(t *testing.T) {
	fake := &fakePublishDeps{}
	out := filepath.Join(t.TempDir(), "publish.json")
	err := publish(context.Background(), publishOptions{
		dir: t.TempDir(), repository: "ghcr.io/nvidia/aicr/catalog", tag: "candidate-42",
		version: "v1.6.0", aicrVersions: ">=1.6.0 <1.7.0", sign: true, out: out,
	}, fake.deps())
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	want := map[string]string{annotationVersion: "v1.6.0", annotationAICRVersions: ">=1.6.0 <1.7.0",
		annotationSchema: metadataSchema}
	for k, v := range want {
		if fake.pkgOpts.Annotations[k] != v {
			t.Errorf("annotation %s = %q, want %q", k, fake.pkgOpts.Annotations[k], v)
		}
	}
	if fake.pkgOpts.Registry != "ghcr.io" || fake.pkgOpts.Repository != "nvidia/aicr/catalog" || fake.pushTag != "candidate-42" {
		t.Errorf("pushed to %s/%s:%s", fake.pkgOpts.Registry, fake.pkgOpts.Repository, fake.pushTag)
	}
	attestedOK := fake.attested != nil && fake.attested.Digest["sha256"] == strings.TrimPrefix(testDigest, "sha256:") &&
		fake.attested.Metadata.BuildType == attestation.CatalogBuildType
	if !attestedOK {
		t.Errorf("attested = %+v, want the manifest digest under the catalog build type", fake.attested)
	}
	attachedOK := fake.attached != nil && fake.attached.MainArtifact.Digest == testDigest &&
		fake.attached.MainArtifact.Size == 512 && string(fake.attached.BundleJSON) == `{"bundle": true}`
	if !attachedOK {
		t.Errorf("attached = %+v, want the bundle on the pushed manifest", fake.attached)
	}
	var result publishResult
	data, err := os.ReadFile(out)
	if err != nil || json.Unmarshal(data, &result) != nil {
		t.Fatalf("read %s: %v", out, err)
	}
	if result.Reference != "ghcr.io/nvidia/aicr/catalog@"+testDigest || !result.Signed {
		t.Errorf("result = %+v", result)
	}
}

func TestPublishUnsignedSkipsSigning(t *testing.T) {
	fake := &fakePublishDeps{}
	err := publish(context.Background(), publishOptions{dir: t.TempDir(), repository: "ghcr.io/nvidia/aicr/catalog",
		tag: "candidate-42", version: "v1.6.0", aicrVersions: ">=1.6.0 <1.7.0",
		out: filepath.Join(t.TempDir(), "publish.json")}, fake.deps())
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if fake.attested != nil || fake.attached != nil {
		t.Error("an unsigned publish signed")
	}
}

func TestPublishRejects(t *testing.T) {
	base := publishOptions{repository: "ghcr.io/nvidia/aicr/catalog", tag: "candidate-42",
		version: "v1.6.0", aicrVersions: ">=1.6.0 <1.7.0"}
	tests := []struct {
		name string
		edit func(*publishOptions)
	}{
		{"version that is not SemVer", func(o *publishOptions) { o.version = "latest" }},
		{"range that does not parse", func(o *publishOptions) { o.aicrVersions = ">=one" }},
		{"repository without a registry", func(o *publishOptions) { o.repository = "catalog" }},
		{"no tag", func(o *publishOptions) { o.tag = "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakePublishDeps{}
			opts := base
			opts.dir, opts.out = t.TempDir(), filepath.Join(t.TempDir(), "publish.json")
			tt.edit(&opts)
			err := publish(context.Background(), opts, fake.deps())
			if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
				t.Errorf("error = %v, want invalid request", err)
			}
			if fake.pkgOpts.SourceDir != "" {
				t.Error("packaged despite invalid input")
			}
		})
	}
}

type fakeStaged struct {
	annotations  map[string]string
	bundles      [][]byte
	authorized   bool
	materialized bool
	dir          string
}

func (f *fakeStaged) Descriptor() ociv1.Descriptor {
	return ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest, Digest: digest.Digest(testDigest), Size: 512}
}
func (f *fakeStaged) Annotations() map[string]string { return f.annotations }
func (f *fakeStaged) ReferrerLayers(context.Context, string, int64) ([][]byte, error) {
	return f.bundles, nil
}
func (f *fakeStaged) AuthorizeDigestMaterialization(context.Context) error {
	f.authorized = true
	return nil
}
func (f *fakeStaged) Materialize(context.Context) (string, error) {
	f.materialized = true
	return f.dir, nil
}
func (f *fakeStaged) Close() error { return nil }

func newFakeStaged(t *testing.T) *fakeStaged {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "registry.yaml"), []byte("components: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &fakeStaged{
		annotations: map[string]string{annotationSchema: metadataSchema, annotationVersion: "v1.6.0",
			annotationAICRVersions: ">=1.6.0 <1.7.0"},
		bundles: [][]byte{[]byte("bad"), []byte("good")},
		dir:     dir,
	}
}

func fetchDepsFor(staged *fakeStaged) fetchDeps {
	return fetchDeps{
		stage: func(context.Context, oci.RecipePullOptions) (stagedCatalog, error) { return staged, nil },
		verify: func(_ context.Context, bundle []byte, identity string, sum []byte) (string, error) {
			if string(bundle) != "good" || hex.EncodeToString(sum) != strings.TrimPrefix(testDigest, "sha256:") {
				return "", errors.New(errors.ErrCodeUnauthorized, "signature does not verify")
			}
			return "https://github.com/NVIDIA/aicr/.github/workflows/catalog-release.yaml@refs/tags/v1.6.0", nil
		},
		identify: func(context.Context, string) (string, error) { return "sha256:content", nil },
	}
}

const testIdentity = `^https://github\.com/NVIDIA/aicr/\.github/workflows/catalog-release\.yaml@refs/tags/.*`

func TestFetch(t *testing.T) {
	staged := newFakeStaged(t)
	t.Chdir(t.TempDir())
	out, report := "catalog", "catalog-report.json"
	err := fetch(context.Background(), fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest,
		identity: testIdentity, aicrVersion: "v1.6.2", out: out, report: report}, fetchDepsFor(staged))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !staged.authorized || !staged.materialized {
		t.Error("fetch did not authorize and materialize the digest")
	}
	if _, err = os.Stat(filepath.Join(out, "registry.yaml")); err != nil {
		t.Errorf("catalog not extracted to %s: %v", out, err)
	}
	var r fetchReport
	data, err := os.ReadFile(report)
	if err != nil || json.Unmarshal(data, &r) != nil {
		t.Fatalf("read report: %v", err)
	}
	reportOK := r.ManifestDigest == testDigest && r.ContentDigest == "sha256:content" && r.CatalogVersion == "v1.6.0" &&
		r.AICRVersion == "v1.6.2" && strings.Contains(r.Signer, "catalog-release.yaml")
	if !reportOK {
		t.Errorf("report = %+v", r)
	}
}

func TestFetchRemovesOutOnFailureAfterExtraction(t *testing.T) {
	deps := fetchDepsFor(newFakeStaged(t))
	deps.identify = func(context.Context, string) (string, error) {
		return "", errors.New(errors.ErrCodeInternal, "catalog does not load")
	}
	out := filepath.Join(t.TempDir(), "catalog")
	err := fetch(context.Background(), fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest,
		identity: testIdentity, aicrVersion: "v1.6.2", out: out, report: filepath.Join(t.TempDir(), "r.json")}, deps)
	if err == nil {
		t.Fatal("fetch succeeded with a catalog that does not load")
	}
	if _, statErr := os.Stat(out); !os.IsNotExist(statErr) {
		t.Errorf("-out %s survived a failed fetch (stat error %v), so the next fetch refuses it", out, statErr)
	}
}

func TestFetchRefusesAReportPath(t *testing.T) {
	earlier := []byte(`{"contentDigest": "sha256:earlier"}` + "\n")
	tests := []struct {
		name         string
		out          string
		outExists    bool
		danglingLink bool
		report       func(dir string) string
		wantMsg      func(out string) string
	}{
		{name: "existing report", report: func(dir string) string { return filepath.Join(dir, "report.json") },
			wantMsg: func(string) string { return " already exists" }},
		{name: "report under a regular file", report: func(dir string) string {
			return filepath.Join(dir, "report.json", "report.json")
		}, wantMsg: func(string) string { return " cannot be checked" }},
		{name: "dangling symlink at report", danglingLink: true, report: func(dir string) string { return filepath.Join(dir, "link.json") },
			wantMsg: func(string) string { return " already exists" }},
		{name: "report inside out", report: func(dir string) string { return filepath.Join(dir, "catalog", "report.json") },
			wantMsg: func(out string) string { return " is inside -out " + out }},
		{name: "report is an existing out", outExists: true, report: func(dir string) string { return filepath.Join(dir, "catalog") },
			wantMsg: func(out string) string { return " is inside -out " + out }},
		{name: "report inside a relative out", out: "catalog", report: func(dir string) string {
			return filepath.Join(dir, "catalog", "report.json")
		}, wantMsg: func(out string) string { return " is inside -out " + out }},
		{name: "relative report inside a relative out", out: "catalog", report: func(string) string { return "catalog/report.json" },
			wantMsg: func(out string) string { return " is inside -out " + out }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			out := cmp.Or(tt.out, filepath.Join(dir, "catalog"))
			if err := os.WriteFile(filepath.Join(dir, "report.json"), earlier, 0o600); err != nil {
				t.Fatal(err)
			}
			if tt.outExists {
				if err := os.Mkdir(out, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			staged := false
			deps := fetchDepsFor(newFakeStaged(t))
			stage := deps.stage
			deps.stage = func(ctx context.Context, o oci.RecipePullOptions) (stagedCatalog, error) {
				staged = true
				return stage(ctx, o)
			}
			deps.identify = func(context.Context, string) (string, error) {
				return "", errors.New(errors.ErrCodeInternal, "catalog does not load")
			}
			report := tt.report(dir)
			if tt.danglingLink {
				if err := os.Symlink(filepath.Join(out, "extra.json"), report); err != nil {
					t.Fatal(err)
				}
			}
			err := fetch(context.Background(), fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest,
				identity: testIdentity, aicrVersion: "v1.6.2", out: out, report: report}, deps)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "-report "+report+tt.wantMsg(out))
			if staged {
				t.Error("staged a catalog for a -report that fetch refuses")
			}
			if data, readErr := os.ReadFile(filepath.Join(dir, "report.json")); readErr != nil || string(data) != string(earlier) {
				t.Errorf("existing report changed: %q, read error %v", data, readErr)
			}
		})
	}
}

func TestFetchRefusesAnOutPath(t *testing.T) {
	tests := []struct {
		name         string
		out          func(dir string) string
		danglingLink bool
		report       func(dir string) string
		wantMsg      func(out, report string) string
	}{
		{name: "out inside report", out: func(dir string) string { return filepath.Join(dir, "r", "catalog") },
			report:  func(dir string) string { return filepath.Join(dir, "r") },
			wantMsg: func(out, report string) string { return "-out " + out + " is inside -report " + report }},
		{name: "relative out inside a relative report", out: func(string) string { return "r/catalog" },
			report:  func(string) string { return "r" },
			wantMsg: func(out, report string) string { return "-out " + out + " is inside -report " + report }},
		{name: "dangling symlink at out", out: func(dir string) string { return filepath.Join(dir, "catalog") }, danglingLink: true,
			report:  func(dir string) string { return filepath.Join(dir, "report.json") },
			wantMsg: func(out, _ string) string { return "-out " + out + " already exists" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			out, report := tt.out(dir), tt.report(dir)
			if tt.danglingLink {
				if err := os.Symlink(filepath.Join(dir, "missing"), out); err != nil {
					t.Fatal(err)
				}
			}
			staged := false
			deps := fetchDepsFor(newFakeStaged(t))
			stage := deps.stage
			deps.stage = func(ctx context.Context, o oci.RecipePullOptions) (stagedCatalog, error) {
				staged = true
				return stage(ctx, o)
			}
			err := fetch(context.Background(), fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest,
				identity: testIdentity, aicrVersion: "v1.6.2", out: out, report: report}, deps)
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg(out, report))
			if staged {
				t.Error("staged a catalog for an -out that fetch refuses")
			}
			if info, lstatErr := os.Lstat(out); tt.danglingLink && (lstatErr != nil || info.Mode()&os.ModeSymlink == 0) {
				t.Errorf("symlink at -out is gone: %v", lstatErr)
			}
		})
	}
}

func TestFetchNamesOutOnACaseInsensitiveFilesystem(t *testing.T) {
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
	deps := fetchDepsFor(newFakeStaged(t))
	deps.identify = contentDigest
	out := filepath.Join(t.TempDir(), "catalog")
	report := filepath.Join(t.TempDir(), "r.json")
	err := fetch(context.Background(), fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest,
		identity: testIdentity, aicrVersion: "v1.6.2", out: out, report: report}, deps)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "-out "+out+" must be on a case-sensitive filesystem")
	if !recipe.IsCatalogCaseInsensitive(stderrors.Unwrap(err)) {
		t.Errorf("error = %v, want the case-insensitive refusal as its cause", err)
	}
	for _, path := range []string{out, report} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("%s exists after the refusal (stat error %v)", path, statErr)
		}
	}
}

func TestFetchRejects(t *testing.T) {
	tests := []struct {
		name     string
		ref      string
		identity string
		aicr     string
		edit     func(*fakeStaged)
		wantCode errors.ErrorCode
	}{
		{name: "tag instead of a digest", ref: "ghcr.io/nvidia/aicr/catalog:v1.6.0", wantCode: errors.ErrCodeInvalidRequest},
		{name: "identity outside NVIDIA/aicr", identity: `^https://github\.com/evil/.*`, wantCode: errors.ErrCodeInvalidRequest},
		{name: "unsigned", edit: func(f *fakeStaged) { f.bundles = nil }, wantCode: errors.ErrCodeUnauthorized},
		{name: "no signature verifies", edit: func(f *fakeStaged) { f.bundles = [][]byte{[]byte("bad")} },
			wantCode: errors.ErrCodeUnauthorized},
		{name: "AICR version outside the range", aicr: "v1.7.0", wantCode: errors.ErrCodeInvalidRequest},
		{name: "unknown metadata schema", edit: func(f *fakeStaged) { f.annotations[annotationSchema] = "9" },
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "no supported range", edit: func(f *fakeStaged) { delete(f.annotations, annotationAICRVersions) },
			wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newFakeStaged(t)
			if tt.edit != nil {
				tt.edit(staged)
			}
			opts := fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest, identity: testIdentity,
				aicrVersion: "v1.6.2", out: filepath.Join(t.TempDir(), "catalog"), report: filepath.Join(t.TempDir(), "r.json")}
			if tt.ref != "" {
				opts.reference = tt.ref
			}
			if tt.identity != "" {
				opts.identity = tt.identity
			}
			if tt.aicr != "" {
				opts.aicrVersion = tt.aicr
			}
			err := fetch(context.Background(), opts, fetchDepsFor(staged))
			if !stderrors.Is(err, errors.New(tt.wantCode, "")) {
				t.Errorf("error = %v, want %s", err, tt.wantCode)
			}
			if staged.materialized {
				t.Error("materialized a catalog that should have been refused")
			}
		})
	}
}

// The content digest is the standalone identity of the extracted tree, so the
// same tree always gives the same digest.
func TestContentDigestOfTheCatalogTree(t *testing.T) {
	// contentDigest reads the tree external-only, which NewCatalogSnapshot
	// refuses on a case-insensitive filesystem, so the probe reports a
	// case-sensitive one on every host.
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
	first, err := contentDigest(context.Background(), filepath.Join("..", "..", "recipes"))
	if err != nil {
		t.Fatalf("contentDigest: %v", err)
	}
	if !strings.HasPrefix(first, "sha256:") {
		t.Errorf("digest = %q, want sha256:<hex>", first)
	}
	second, err := contentDigest(context.Background(), filepath.Join("..", "..", "recipes"))
	if err != nil || second != first {
		t.Errorf("second digest = %q, err %v; want %q", second, err, first)
	}
}

// TestPublishWithTheRealPackager runs oci.Package itself, which creates its
// layout inside an output directory that must already exist.
func TestPublishWithTheRealPackager(t *testing.T) {
	fake := &fakePublishDeps{}
	deps := fake.deps()
	deps.pkg = oci.Package
	var storeErr error
	push := deps.push
	deps.push = func(ctx context.Context, store string, desc ociv1.Descriptor, opts oci.PushOptions) (*oci.PushResult, error) {
		_, storeErr = os.Stat(filepath.Join(store, "index.json"))
		return push(ctx, store, desc, opts)
	}
	err := publish(context.Background(), publishOptions{repository: "ghcr.io/nvidia/aicr/catalog", tag: "candidate-42",
		version: "v1.6.0", aicrVersions: ">=1.6.0 <1.7.0", out: filepath.Join(t.TempDir(), "publish.json")}, deps)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if storeErr != nil {
		t.Errorf("push was handed no OCI layout: %v", storeErr)
	}
}

// Without -dir, publish packages exactly what the binary embeds: the catalog
// files, not the Go sources and docs beside them in recipes/.
func TestPublishEmbeddedCatalog(t *testing.T) {
	fake := &fakePublishDeps{}
	deps := fake.deps()
	var sawRegistry, sawGo bool
	pkg := deps.pkg
	deps.pkg = func(ctx context.Context, opts oci.PackageOptions) (*oci.PackageResult, error) {
		_, err := os.Stat(filepath.Join(opts.SourceDir, "registry.yaml"))
		sawRegistry = err == nil
		_, err = os.Stat(filepath.Join(opts.SourceDir, "data.go"))
		sawGo = err == nil
		return pkg(ctx, opts)
	}
	err := publish(context.Background(), publishOptions{repository: "ghcr.io/nvidia/aicr/catalog", tag: "candidate-42",
		version: "v1.6.0", aicrVersions: ">=1.6.0 <1.7.0", out: filepath.Join(t.TempDir(), "publish.json")}, deps)
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if !sawRegistry || sawGo {
		t.Errorf("packaged tree has registry.yaml=%v data.go=%v; want the embedded catalog only", sawRegistry, sawGo)
	}
}
