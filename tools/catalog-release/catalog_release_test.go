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
	"encoding/json"
	stderrors "errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/trustpolicy/sigverify/sigverifytest"
)

const testDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

type fakePublishDeps struct {
	resolved *attestation.ResolveOptions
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
		attester: func(_ context.Context, opts attestation.ResolveOptions) (attestation.Attester, error) {
			f.resolved = &opts
			return &fakeAttester{Attester: attestation.NewNoOpAttester(), deps: f}, nil
		},
		attach: func(_ context.Context, opts evattest.AttachReferrerOptions) (*evattest.PushResult, error) {
			f.attached = &opts
			return &evattest.PushResult{}, nil
		},
	}
}

type fakeAttester struct {
	attestation.Attester
	deps *fakePublishDeps
}

func (a *fakeAttester) Attest(_ context.Context, s attestation.AttestSubject) ([]byte, error) {
	a.deps.attested = &s
	return []byte(`{"bundle": true}`), nil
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

func TestPublishSigningKey(t *testing.T) {
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "https://token.example.test")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "fake-request-token")
	tests := []struct {
		name    string
		key     string
		sign    bool
		noTLog  bool
		wantErr string
		wantTUF bool
	}{
		{name: "KMS key", key: "awskms:///alias/x", sign: true, wantTUF: true},
		{name: "KMS key without a transparency log", key: "awskms:///alias/x", sign: true, noTLog: true, wantTUF: true},
		{name: "keyless", sign: true},
		{name: "key file", key: "file.pem", sign: true, wantErr: "KMS key URI"},
		{name: "key without -sign", key: "awskms:///alias/x", wantErr: "-signing-key requires -sign"},
		{name: "keyless without a transparency log", sign: true, noTLog: true, wantErr: "-tlog=false requires -signing-key"},
		{name: "unsigned without a transparency log", noTLog: true, wantErr: "-tlog=false requires -signing-key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &fakePublishDeps{}
			err := publish(context.Background(), publishOptions{
				dir: t.TempDir(), repository: "ghcr.io/nvidia/aicr/catalog", tag: "candidate-42",
				version: "v1.6.0", aicrVersions: ">=1.6.0 <1.7.0", sign: tt.sign, signingKey: tt.key,
				noTLog: tt.noTLog, out: filepath.Join(t.TempDir(), "publish.json"),
			}, fake.deps())
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				if fake.pkgOpts.SourceDir != "" || fake.resolved != nil {
					t.Error("packaged or resolved an attester despite invalid input")
				}
				return
			}
			if err != nil {
				t.Fatalf("publish: %v", err)
			}
			got := fake.resolved
			if got == nil {
				t.Fatal("no attester resolved")
			}
			if !got.Attest || got.SigningKey != tt.key || got.UseTUFSigningConfig != tt.wantTUF ||
				got.DisableTLogUpload != tt.noTLog ||
				got.AmbientURL != "https://token.example.test" || got.AmbientToken != "fake-request-token" {

				t.Errorf("resolve options = Attest %v, SigningKey %q, UseTUFSigningConfig %v, DisableTLogUpload %v, AmbientURL %q",
					got.Attest, got.SigningKey, got.UseTUFSigningConfig, got.DisableTLogUpload, got.AmbientURL)
			}
			if fake.attached == nil {
				t.Error("no signature attached")
			}
		})
	}
}

// The refusals below happen before publish touches a registry, so run can use
// its real dependencies.
func TestRunPublishSigningKeyFlag(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"empty value", []string{"-sign", "-signing-key", " "}, "must not be empty"},
		{"key file", []string{"-sign", "-signing-key", "file.pem"}, "KMS key URI"},
		{"without -sign", []string{"-signing-key", "awskms:///alias/x"}, "-signing-key requires -sign"},
		{"-tlog=false without -signing-key", []string{"-sign", "-tlog=false"}, "-tlog=false requires -signing-key"},
		{"-tlog=false unsigned", []string{"-tlog=false"}, "-tlog=false requires -signing-key"},
		{"-tlog false as two arguments", []string{"-sign", "-tlog", "false", "-signing-key", "awskms:///alias/x"},
			`unexpected publish arguments ["false" "-signing-key" "awskms:///alias/x"]`},
		{"stray positional", []string{"extra"}, `unexpected publish arguments ["extra"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			args := append([]string{"publish", "-repository", "ghcr.io/nvidia/aicr/catalog", "-tag", "t",
				"-version", "v1.6.0", "-aicr-versions", ">=1.6.0"}, tt.args...)
			errorstest.WantError(t, run(context.Background(), args), errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}

func TestRunFetchRefusesPositionalArguments(t *testing.T) {
	args := []string{"fetch", "-reference", "ghcr.io/nvidia/aicr/catalog@" + testDigest, "extra", "-out", "catalog"}
	errorstest.WantError(t, run(context.Background(), args), errors.ErrCodeInvalidRequest,
		`unexpected fetch arguments ["extra" "-out" "catalog"]`)
}

func TestParsePublishFlagsTLog(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantNoTLog bool
	}{
		{name: "omitted uploads to the transparency log"},
		{name: "-tlog=true", args: []string{"-tlog=true"}},
		{name: "-tlog=false", args: []string{"-tlog=false"}, wantNoTLog: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := parsePublishFlags(tt.args)
			if err != nil {
				t.Fatalf("parsePublishFlags() error = %v", err)
			}
			if o.noTLog != tt.wantNoTLog {
				t.Errorf("noTLog = %v, want %v", o.noTLog, tt.wantNoTLog)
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
	keyless      *sigverifytest.Keyless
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

const (
	releaseIdentity = "https://github.com/NVIDIA/aicr/.github/workflows/catalog-release.yaml@refs/tags/v1.6.0"
	branchIdentity  = "https://github.com/NVIDIA/aicr/.github/workflows/catalog-release.yaml@refs/heads/main"
	testIdentity    = `^https://github\.com/NVIDIA/aicr/\.github/workflows/catalog-release\.yaml@refs/tags/.*`
)

// signedBy returns a keyless Sigstore bundle over the statement publish signs
// for testDigest.
func (f *fakeStaged) signedBy(t *testing.T, identity string) []byte {
	t.Helper()
	statement, err := attestation.BuildStatement(attestation.AttestSubject{
		Name:   "ghcr.io/nvidia/aicr/catalog",
		Digest: map[string]string{"sha256": strings.TrimPrefix(testDigest, "sha256:")},
	}, attestation.StatementMetadata{
		Recipe: "recipe-catalog", BuildType: attestation.CatalogBuildType, BuilderID: identity,
		ToolVersion: "v1.6.0", Deterministic: true,
	})
	if err != nil {
		t.Fatalf("BuildStatement: %v", err)
	}
	return f.keyless.Sign(t, statement, identity, "https://token.actions.githubusercontent.com",
		"https://github.com/NVIDIA/aicr")
}

// newFakeStaged returns a signed catalog. Its content digest is read as on a
// case-sensitive filesystem on every host, so its users must not run in parallel.
func newFakeStaged(t *testing.T) *fakeStaged {
	t.Helper()
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
	staged := &fakeStaged{
		annotations: map[string]string{annotationSchema: metadataSchema, annotationVersion: "v1.6.0",
			annotationAICRVersions: ">=1.6.0 <1.7.0"},
		dir: providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(
			"apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\nmetadata:\n  name: nvidia\ncomponents: []\n")}),
		keyless: sigverifytest.NewKeyless(t),
	}
	staged.bundles = [][]byte{[]byte("not a bundle"), staged.signedBy(t, releaseIdentity)}
	return staged
}

func fetchDepsFor(staged *fakeStaged) fetchDeps {
	return fetchDeps{
		stage:       func(context.Context, oci.RecipePullOptions) (stagedCatalog, error) { return staged, nil },
		trustedRoot: staged.keyless.TrustedRoot(),
	}
}

func fetchOptionsFor(t *testing.T) fetchOptions {
	t.Helper()
	return fetchOptions{reference: "ghcr.io/nvidia/aicr/catalog@" + testDigest, identity: testIdentity,
		aicrVersion: "v1.6.2", out: filepath.Join(t.TempDir(), "catalog"), report: filepath.Join(t.TempDir(), "r.json")}
}

func readReport(t *testing.T, path string) map[string]string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var r map[string]string
	if err = json.Unmarshal(data, &r); err != nil {
		t.Fatalf("decode report: %v", err)
	}
	return r
}

func TestFetch(t *testing.T) {
	staged := newFakeStaged(t)
	t.Chdir(t.TempDir())
	opts := fetchOptionsFor(t)
	opts.out, opts.report = "catalog", "catalog-report.json"
	if err := fetch(context.Background(), opts, fetchDepsFor(staged)); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if !staged.authorized || !staged.materialized {
		t.Error("fetch did not authorize and materialize the digest")
	}
	if _, err := os.Stat(filepath.Join(opts.out, "registry.yaml")); err != nil {
		t.Errorf("catalog not extracted to %s: %v", opts.out, err)
	}
	r := readReport(t, opts.report)
	want := map[string]string{"manifestDigest": testDigest, "catalogVersion": "v1.6.0", "aicrVersion": "v1.6.2",
		"signer": releaseIdentity, "rule": "built-in nvidia"}
	for k, v := range want {
		if r[k] != v {
			t.Errorf("report %s = %q, want %q", k, r[k], v)
		}
	}
	if !strings.HasPrefix(r["contentDigest"], "sha256:") || r["contentDigest"] == testDigest {
		t.Errorf("report contentDigest = %q, want the extracted tree's identity", r["contentDigest"])
	}
}

// The release workflow reads the report, so its v1 keys do not change.
func TestFetchReportKeys(t *testing.T) {
	opts := fetchOptionsFor(t)
	if err := fetch(context.Background(), opts, fetchDepsFor(newFakeStaged(t))); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	got := slices.Sorted(maps.Keys(readReport(t, opts.report)))
	want := []string{"aicrVersion", "aicrVersions", "catalogVersion", "contentDigest", "manifestDigest",
		"reference", "rule", "signer"}
	if !slices.Equal(got, want) {
		t.Errorf("report keys = %q, want %q", got, want)
	}
}

func TestFetchSchemePrefixedReference(t *testing.T) {
	staged := newFakeStaged(t)
	deps := fetchDepsFor(staged)
	var pulled oci.RecipePullOptions
	deps.stage = func(_ context.Context, o oci.RecipePullOptions) (stagedCatalog, error) {
		pulled = o
		return staged, nil
	}
	opts := fetchOptionsFor(t)
	opts.reference = "oci://" + opts.reference
	if err := fetch(context.Background(), opts, deps); err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if pulled.Repository != "oci://ghcr.io/nvidia/aicr/catalog" || pulled.Selector != testDigest {
		t.Errorf("staged %s %s", pulled.Repository, pulled.Selector)
	}
	if got := readReport(t, opts.report)["reference"]; got != opts.reference {
		t.Errorf("report reference = %q, want %q as given", got, opts.reference)
	}
}

func TestFetchRemovesOutOnFailureAfterExtraction(t *testing.T) {
	deps := fetchDepsFor(newFakeStaged(t))
	opts := fetchOptionsFor(t)
	opts.report = filepath.Join(t.TempDir(), "missing", "r.json")
	errorstest.WantError(t, fetch(context.Background(), opts, deps), errors.ErrCodeInternal, "write ")
	if _, statErr := os.Stat(opts.out); !os.IsNotExist(statErr) {
		t.Errorf("-out %s survived a failed fetch (stat error %v), so the next fetch refuses it", opts.out, statErr)
	}
}

// The release workflow compares contentDigest, so a report without one must
// not be written.
func TestFetchRefusesWithoutAContentDigest(t *testing.T) {
	staged := newFakeStaged(t)
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
	opts := fetchOptionsFor(t)
	err := fetch(context.Background(), opts, fetchDepsFor(staged))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "content digest")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "set TMPDIR to a directory on a case-sensitive filesystem")
	for _, path := range []string{opts.out, opts.report} {
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Errorf("%s exists after a refused fetch (stat error %v)", path, statErr)
		}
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

func TestFetchRejects(t *testing.T) {
	tests := []struct {
		name     string
		ref      string
		identity string
		aicr     string
		edit     func(*testing.T, *fakeStaged)
		wantCode errors.ErrorCode
	}{
		{name: "tag instead of a digest", ref: "ghcr.io/nvidia/aicr/catalog:v1.6.0", wantCode: errors.ErrCodeInvalidRequest},
		{name: "repository that does not parse", ref: "ghcr.io/NVIDIA/aicr/catalog@" + testDigest,
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "identity outside NVIDIA/aicr", identity: `^https://github\.com/other/.*`, wantCode: errors.ErrCodeInvalidRequest},
		{name: "unsigned", edit: func(_ *testing.T, f *fakeStaged) { f.bundles = nil }, wantCode: errors.ErrCodeUnauthorized},
		{name: "wrong signer identity", edit: func(t *testing.T, f *fakeStaged) {
			f.bundles = [][]byte{f.signedBy(t, branchIdentity)}
		}, wantCode: errors.ErrCodeUnauthorized},
		{name: "AICR version outside the range", aicr: "v1.7.0", wantCode: errors.ErrCodeInvalidRequest},
		{name: "unknown metadata schema", edit: func(_ *testing.T, f *fakeStaged) { f.annotations[annotationSchema] = "9" },
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "no supported range", edit: func(_ *testing.T, f *fakeStaged) { delete(f.annotations, annotationAICRVersions) },
			wantCode: errors.ErrCodeInvalidRequest},
		{name: "unsigned, with an unknown metadata schema", edit: func(_ *testing.T, f *fakeStaged) {
			f.bundles = nil
			f.annotations[annotationSchema] = "9"
		}, wantCode: errors.ErrCodeUnauthorized},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged := newFakeStaged(t)
			if tt.edit != nil {
				tt.edit(t, staged)
			}
			opts := fetchOptionsFor(t)
			if tt.ref != "" {
				opts.reference = tt.ref
			}
			if tt.identity != "" {
				opts.identity = tt.identity
			}
			if tt.aicr != "" {
				opts.aicrVersion = tt.aicr
			}
			errorstest.WantReportedCode(t, fetch(context.Background(), opts, fetchDepsFor(staged)), tt.wantCode)
			if staged.materialized {
				t.Error("materialized a catalog that should have been refused")
			}
			if _, statErr := os.Stat(opts.out); !os.IsNotExist(statErr) {
				t.Errorf("-out %s exists after a refusal (stat error %v)", opts.out, statErr)
			}
		})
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
