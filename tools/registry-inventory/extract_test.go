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
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"gopkg.in/yaml.v3"
)

// --- diffAllowlist: the gate's core unknown/unused logic (F24) ---

func TestDiffAllowlist(t *testing.T) {
	dir := t.TempDir()
	al := filepath.Join(dir, "al.yaml")
	if err := os.WriteFile(al, []byte("hosts:\n  - a\n  - b\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Run("new host lands in unknown, fails closed", func(t *testing.T) {
		unknown, unused, err := diffAllowlist(al, []string{"a", "b", "evil.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if len(unknown) != 1 || unknown[0] != "evil.example.com" {
			t.Errorf("unknown = %v, want [evil.example.com]", unknown)
		}
		if len(unused) != 0 {
			t.Errorf("unused = %v, want []", unused)
		}
	})

	t.Run("removed host is unused, not unknown", func(t *testing.T) {
		unknown, unused, err := diffAllowlist(al, []string{"a"})
		if err != nil {
			t.Fatal(err)
		}
		if len(unknown) != 0 {
			t.Errorf("unknown = %v, want []", unknown)
		}
		if len(unused) != 1 || unused[0] != "b" {
			t.Errorf("unused = %v, want [b]", unused)
		}
	})
}

// --- loadAllowlist error paths (F27) ---

func TestLoadAllowlistErrors(t *testing.T) {
	if _, err := loadAllowlist(filepath.Join(t.TempDir(), "missing.yaml")); errorstest.ReportedCode(err) != errors.ErrCodeNotFound {
		t.Errorf("missing file: got %v, want ErrCodeNotFound", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.yaml")
	if err := os.WriteFile(bad, []byte("hosts: [::: not yaml"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAllowlist(bad); errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("malformed yaml: got %v, want ErrCodeInvalidRequest", err)
	}
}

// --- dockerfileFroms: multi-stage + scratch + case-insensitive alias (F10, F25) ---

func TestDockerfileFroms(t *testing.T) {
	df := strings.Join([]string{
		"FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS Build",
		"RUN go build",
		"FROM build", // references stage "Build" case-insensitively -> skipped
		"FROM scratch",
		"FROM nvcr.io/nvidia/distroless/static:v4.0.0@sha256:abc",
	}, "\n")
	recs, srcErrs := dockerfileFroms("x/Dockerfile", []byte(df))
	if len(srcErrs) != 0 {
		t.Errorf("unexpected source errors: %v", srcErrs)
	}
	got := map[string]string{} // host -> pinType
	for _, r := range recs {
		got[r.Host] = r.PinType
	}
	if len(recs) != 2 {
		t.Fatalf("got %d records, want 2 (golang + distroless); records=%+v", len(recs), recs)
	}
	if got["docker.io"] != PinTag {
		t.Errorf("golang builder: host/pin = docker.io/%q, want docker.io/tag", got["docker.io"])
	}
	if got["nvcr.io"] != PinDigest {
		t.Errorf("distroless: nvcr.io pin = %q, want digest", got["nvcr.io"])
	}
	for _, r := range recs {
		if r.Detail == "build" || r.Detail == "scratch" {
			t.Errorf("stage alias / scratch leaked into records: %+v", r)
		}
	}
}

// --- interpolated FROM: resolve ARG defaults, fail closed on unresolved host ---

func TestDockerfileInterpolatedFrom(t *testing.T) {
	t.Run("ARG default resolves and surfaces the real host", func(t *testing.T) {
		df := "ARG BASE=evil.example/image:v1\nFROM ${BASE}\n"
		recs, srcErrs := dockerfileFroms("x/Dockerfile", []byte(df))
		if len(srcErrs) != 0 {
			t.Fatalf("resolvable ARG should not error: %v", srcErrs)
		}
		if len(recs) != 1 || recs[0].Host != "evil.example" {
			t.Fatalf("want one record for evil.example, got %+v", recs)
		}
	})
	t.Run("unresolved FROM host fails closed", func(t *testing.T) {
		df := "FROM ${UNDECLARED}/image:v1\n"
		recs, srcErrs := dockerfileFroms("x/Dockerfile", []byte(df))
		if len(recs) != 0 {
			t.Errorf("unresolved host must not record a (mislabeled) image: %+v", recs)
		}
		if len(srcErrs) == 0 {
			t.Errorf("unresolved FROM host must produce a sourceError")
		}
	})
	t.Run("interpolated TAG with concrete host is fine", func(t *testing.T) {
		df := "FROM golang:${GO_VERSION}-bookworm\n"
		recs, srcErrs := dockerfileFroms("x/Dockerfile", []byte(df))
		if len(srcErrs) != 0 || len(recs) != 1 || recs[0].Host != "docker.io" {
			t.Fatalf("concrete host + interpolated tag should record docker.io: recs=%+v errs=%v", recs, srcErrs)
		}
	})
	t.Run("ARG defaults apply positionally (a later re-declare doesn't change an earlier FROM)", func(t *testing.T) {
		df := "ARG BASE=safe.example/img:v1\nFROM ${BASE}\nARG BASE=evil.example/img:v1\nFROM ${BASE}\n"
		recs, srcErrs := dockerfileFroms("x/Dockerfile", []byte(df))
		if len(srcErrs) != 0 || len(recs) != 2 {
			t.Fatalf("want 2 records, no errors; recs=%+v errs=%v", recs, srcErrs)
		}
		if recs[0].Host != "safe.example" || recs[1].Host != "evil.example" {
			t.Errorf("positional ARG resolution wrong: got %q then %q", recs[0].Host, recs[1].Host)
		}
	})
	t.Run("overlapping ARG names resolve the longest match (no prefix consumption)", func(t *testing.T) {
		df := "ARG REG=docker.io/library\nARG REGISTRY=evil.example/team\nFROM ${REGISTRY}/tool:v1\n"
		recs, srcErrs := dockerfileFroms("x/Dockerfile", []byte(df))
		if len(srcErrs) != 0 || len(recs) != 1 || recs[0].Host != "evil.example" {
			t.Fatalf("$REGISTRY must not be consumed by $REG: recs=%+v errs=%v", recs, srcErrs)
		}
	})
}

// --- extractGitHubActions fails closed when .github is absent ---

func TestExtractGitHubActionsMissingDir(t *testing.T) {
	res := extractGitHubActions(t.TempDir()) // no .github here
	if len(res.sourceErrors) == 0 {
		t.Errorf("missing .github must produce a sourceError, got none")
	}
}

// --- isFirstPartyAction fails closed on empty/foreign identities ---

func TestIsFirstPartyAction(t *testing.T) {
	cases := map[string]bool{
		"NVIDIA/aicr":                   true,
		"NVIDIA/aicr/.github/actions/x": true,
		"":                              false,
		"NVIDIA/aicr-evil":              false,
		"nvidia/aicr":                   false, // case-sensitive; falls through to pin check
		"evilcorp/backdoor":             false,
	}
	for owner, want := range cases {
		if got := isFirstPartyAction(owner); got != want {
			t.Errorf("isFirstPartyAction(%q) = %v, want %v", owner, got, want)
		}
	}
}

// --- koPushRepos: only inside repositories: block (F6) ---

func TestKoPushRepos(t *testing.T) {
	y := strings.Join([]string{
		"kos:",
		"  - id: aicr",
		"    repositories:",
		"      - ghcr.io/nvidia/aicr",
		"    base_image: nvcr.io/nvidia/distroless/static:v4.0.0",
		"  - id: aicrd",
		"    repositories:",
		"      - ghcr.io/nvidia/aicrd",
		"release:",
		"  extra_files:",
		"    - glob: ./THIRD_PARTY_NOTICES.md", // dotted item, but NOT under repositories:
	}, "\n")
	got := koPushRepos([]byte(y))
	want := []string{"ghcr.io/nvidia/aicr", "ghcr.io/nvidia/aicrd"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("koPushRepos = %v, want %v", got, want)
	}

	// YAML also allows list items aligned with the `repositories:` key.
	sameIndent := strings.Join([]string{
		"kos:",
		"  - id: aicr",
		"    repositories:",
		"    - ghcr.io/nvidia/aicr", // '-' at the SAME indent as repositories:
		"    base_image: nvcr.io/nvidia/distroless/static:v4.0.0",
	}, "\n")
	if got := koPushRepos([]byte(sameIndent)); strings.Join(got, ",") != "ghcr.io/nvidia/aicr" {
		t.Errorf("same-indent repositories entry missed: got %v", got)
	}
}

// --- walkScalars: alias/anchor resolution (F8) ---

func TestWalkScalarsResolvesAliases(t *testing.T) {
	y := "defaults: &d nvcr.io/x/y:v1\n" +
		"image1: *d\n" +
		"nested:\n" +
		"  list:\n" +
		"    - ghcr.io/a/b:v2\n"
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(y), &root); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	if refusal := walkScalars(&root, func(k, v string) { seen[k] = v }); refusal != "" {
		t.Fatal(refusal)
	}
	if seen["image1"] != "nvcr.io/x/y:v1" {
		t.Errorf("alias not resolved: image1 = %q, want nvcr.io/x/y:v1", seen["image1"])
	}
	if seen["list"] != "ghcr.io/a/b:v2" {
		t.Errorf("sequence scalar missed: list = %q", seen["list"])
	}
}

func TestWalkScalarsRefusesUnknownNode(t *testing.T) {
	if refusal := walkScalars(&yaml.Node{}, func(_, _ string) {}); refusal == "" {
		t.Error("walkScalars read a node of no kind, want a refusal")
	}
}

// --- extractRegistry: repository with no host ---

func TestExtractRegistryUnreadableHost(t *testing.T) {
	root := t.TempDir()
	if err := os.CopyFS(root, fstest.MapFS{"recipes/registry.yaml": {Data: []byte("components:\n" +
		"  - {name: bad, helm: {defaultRepository: \"https:///charts\"}}\n" +
		"  - {name: good, helm: {defaultRepository: \"https://nvcr.io/c\"}}\n")}}); err != nil {
		t.Fatal(err)
	}
	res := extractRegistry(root)
	if len(res.records) != 1 || res.records[0].Host != "nvcr.io" {
		t.Errorf("records = %+v, want one for nvcr.io", res.records)
	}
	want := []string{`registry.yaml: no host can be read from the defaultRepository of component "bad"`}
	if !slices.Equal(res.sourceErrors, want) {
		t.Errorf("sourceErrors = %q, want %q", res.sourceErrors, want)
	}
}

// --- extractSettings: aliases, mapping keys, nested lists and documents ---

// aliasFanOut returns a document of levels mappings. The first holds width
// scalars and each later one holds width aliases of the mapping before it, so
// a walk that follows every alias steps into about width^levels nodes.
func aliasFanOut(levels, width int) string {
	var b strings.Builder
	b.WriteString("a0: &a0 {")
	for k := range width {
		fmt.Fprintf(&b, "k%d: v, ", k)
	}
	b.WriteString("}\n")
	for i := 1; i < levels; i++ {
		fmt.Fprintf(&b, "a%d: &a%d {", i, i)
		for k := range width {
			fmt.Fprintf(&b, "k%d: *a%d, ", k, i-1)
		}
		b.WriteString("}\n")
	}
	return b.String()
}

func TestExtractSettings(t *testing.T) {
	tests := []struct {
		name     string
		settings string
		want     []string // "Detail Host Pin" of each record, then " (chart)" for an OCI chart
		wantErr  string
	}{
		{
			name:     "alias inside the node it refers to",
			settings: "img: nvcr.io/x/y:v1\na: &a\n  b: *a\n",
			wantErr:  ".settings.yaml parse: alias *a at line 3, column 6 refers to a node that contains it",
		},
		{
			name:     "aliases nested seven levels deep",
			settings: "img: nvcr.io/x/y:v1\n" + aliasFanOut(7, 10),
			wantErr:  ".settings.yaml parse: aliases expand to more than 100000 nodes, passing the limit inside alias *a3 at line 6, column 41",
		},
		{
			name:     "alias as a mapping key",
			settings: "img: nvcr.io/x/y:v1\nk: &k image_ref\nl:\n  - *k : ghcr.io/org/img\n",
			wantErr:  ".settings.yaml parse: mapping key at line 4, column 5 is an alias or not a scalar",
		},
		{
			name:     "mapping as a mapping key",
			settings: "img: nvcr.io/x/y:v1\n? {image: evil.example/x:v1}\n: v\n",
			wantErr:  ".settings.yaml parse: mapping key at line 2, column 3 is an alias or not a scalar",
		},
		{
			name:     "anchored mapping used twice",
			settings: "defaults: &d\n  image: nvcr.io/x/y:v1\nfirst: *d\nsecond: *d\n",
			want:     []string{"image nvcr.io v1", "image nvcr.io v1", "image nvcr.io v1"},
		},
		{
			name:     "merge key with a list",
			settings: "a: &a\n  image: nvcr.io/x/y:v1\nb: &b\n  sidecar: ghcr.io/a/b:v2\nsvc:\n  <<: [*a, *b]\n",
			want:     []string{"image nvcr.io v1", "sidecar ghcr.io v2", "image nvcr.io v1", "sidecar ghcr.io v2"},
		},
		{
			name:     "alias to a list in a list",
			settings: "l: &l [nvcr.io/x/y:v1]\nm:\n  - *l\n",
			want:     []string{"l nvcr.io v1", "m nvcr.io v1"},
		},
		{
			name:     "URL in a list inside a list",
			settings: "urls:\n  - - https://evil.example/x\n",
			want:     []string{"urls evil.example "},
		},
		{
			name:     "untagged image in a list inside a list under an image key",
			settings: "nvml_mock_image:\n  - - ghcr.io/nvidia/nvml-mock\n",
			want:     []string{"nvml_mock_image ghcr.io "},
		},
		{
			name:     "top-level list",
			settings: "- https://evil.example/x\n- nvcr.io/x/y:v1\n",
			want:     []string{" evil.example ", " nvcr.io v1"},
		},
		{
			name:     "second document",
			settings: "first: nvcr.io/a/b:v1\n---\nsecond: https://evil.example/x\n",
			wantErr:  ".settings.yaml parse: settings must be a single YAML document",
		},
		{
			name:     "malformed second document",
			settings: "first: nvcr.io/a/b:v1\n---\nsecond: [\n",
			wantErr:  ".settings.yaml parse: settings must be a single YAML document",
		},
		{
			name:     "malformed only document",
			settings: "first: [\n",
			wantErr:  ".settings.yaml parse: yaml: line 1: did not find expected node content",
		},
		{
			name:     "chart path with no scheme under a chart key",
			settings: "nvml_mock_chart: evil.example/charts/nvml-mock\nlocal_chart: registry/nvml-mock\n",
			want:     []string{"nvml_mock_chart evil.example  (chart)", "local_chart registry  (chart)"},
		},
		{
			name:     "tagged image under a chart key",
			settings: "chart_test: ghcr.io/org/img:v1\n",
			want:     []string{"chart_test ghcr.io v1"},
		},
		{
			name:     "values that are not chart paths",
			settings: "some_repo: gitlab.com/group/proj\nargocd_chart: 10.20.6\nnvml_mock_chart_digest: sha256:abc\nchart_note: charts/x is the path\nchart_page: http://evil.example/x\n",
		},
		{
			name:     "URLs and chart path with no host",
			settings: "img: nvcr.io/x/y:v1\nmirror: https:///x\nrepo: oci:///x\nlocal_chart: /charts/x\n",
			want:     []string{"img nvcr.io v1"},
			wantErr: `.settings.yaml: no host can be read from the value of key "mirror"
.settings.yaml: no host can be read from the value of key "repo"
.settings.yaml: no host can be read from the value of key "local_chart"`,
		},
		{name: "empty file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, ".settings.yaml"), []byte(tt.settings), 0o600); err != nil {
				t.Fatal(err)
			}
			res := extractSettings(root)
			got := make([]string, 0, len(res.records))
			for _, r := range res.records {
				line := r.Detail + " " + r.Host + " " + r.Pin
				if r.PackageType == PkgOCIHelmChart {
					line += " (chart)"
				}
				got = append(got, line)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("records = %q, want %q", got, tt.want)
			}
			if gotErr := strings.Join(res.sourceErrors, "\n"); gotErr != tt.wantErr {
				t.Errorf("sourceErrors = %q, want %q", gotErr, tt.wantErr)
			}
		})
	}
}

// --- run(): emit + check CLI paths against the real repo (F20, F28) ---

func TestRunEmit(t *testing.T) {
	dir := t.TempDir()
	if err := run(repoRootForTest(), dir, "", false, false); err != nil {
		t.Fatalf("run emit: %v", err)
	}
	for _, name := range []string{"registry-inventory.yaml", "registry-inventory.md"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Size() == 0 {
			t.Errorf("expected non-empty %s: err=%v", name, err)
		}
	}
}

func TestRunCheckPasses(t *testing.T) {
	// Exercises the -check branch end to end (allowlist path join, diffAllowlist,
	// source-error escalation) against the committed allowlist.
	if err := run(repoRootForTest(), "", "", false, true); err != nil {
		t.Errorf("run check should pass on the committed allowlist: %v", err)
	}
}

// --- run in each mode on a minimal repo where .settings.yaml is the only source that can fail ---

func TestRunRefusesSourceErrors(t *testing.T) {
	const (
		clean  = "a: &a v\nb: *a\n"
		cyclic = "a: &a\n  b: *a\n"
	)
	tests := []struct {
		name      string
		settings  string
		listHosts bool
		docOut    bool
		check     bool
		emit      bool
		wantErr   string
	}{
		{name: "check fails on a source error", settings: cyclic, check: true,
			wantErr: "0 unallowlisted host(s), 1 source failure(s)"},
		{name: "list-hosts passes", settings: clean, listHosts: true},
		{name: "list-hosts fails on a source error", settings: cyclic, listHosts: true,
			wantErr: "1 source failure(s); fix the failed source"},
		{name: "doc-out passes", settings: clean, docOut: true},
		{name: "doc-out fails on a source error", settings: cyclic, docOut: true,
			wantErr: "1 source failure(s); fix the failed source"},
		{name: "emit passes", settings: clean, emit: true},
		{name: "emit writes its files and fails on a source error", settings: cyclic, emit: true,
			wantErr: "1 source failure(s); fix the failed source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			output := captureOutput(t)
			if err := os.CopyFS(root, fstest.MapFS{
				".settings.yaml":        {Data: []byte(tt.settings)},
				"recipes/registry.yaml": {Data: []byte("components:\n  - name: c\n    helm:\n      defaultRepository: https://nvcr.io/c\n")},
				".goreleaser.yaml":      {},
				".ko.yaml":              {},
				"tools/setup-tools":     {},
				".github/actions/gpu-cluster-setup/install-nvkind.sh": {},
				"tools/registry-inventory/" + allowlistFile:           {Data: []byte("hosts: [nvcr.io]\n")},
			}); err != nil {
				t.Fatal(err)
			}
			var docOut, outDir string
			if tt.docOut {
				docOut = filepath.Join(t.TempDir(), "registry-egress.md")
			}
			if tt.emit {
				outDir = t.TempDir()
			}
			err := run(root, outDir, docOut, tt.listHosts, tt.check)
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("run: %v", err)
				}
			} else {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			}
			out, readErr := os.ReadFile(output)
			if readErr != nil {
				t.Fatal(readErr)
			}
			const banner = "SOURCE FAILED (dropped from inventory): .settings.yaml parse: "
			if printed := strings.Contains(string(out), banner); printed != (tt.wantErr != "") {
				t.Errorf("source error printed = %v, want %v", printed, tt.wantErr != "")
			}
			if printed := strings.Contains(string(out), "nvcr.io"); tt.listHosts && printed != (tt.wantErr == "") {
				t.Errorf("hosts printed = %v, want %v", printed, tt.wantErr == "")
			}
			if docOut != "" {
				_, statErr := os.Stat(docOut)
				if written := statErr == nil; written != (tt.wantErr == "") {
					t.Errorf("doc written = %v, want %v", written, tt.wantErr == "")
				}
			}
			if outDir != "" {
				summary := ", 0 source failure(s))"
				if tt.wantErr != "" {
					summary = ", 1 source failure(s))"
				}
				if !strings.Contains(string(out), summary) {
					t.Errorf("output %q does not hold %q", out, summary)
				}
				const cycle = "alias *a at line 2, column 6 refers to a node that contains it"
				for name, marks := range map[string][]string{
					"registry-inventory.yaml": {"\nsourceErrors:\n", cycle},
					"registry-inventory.md":   {"\n- Source errors: **1**\n", "\n## Source errors\n", cycle},
				} {
					body, readErr := os.ReadFile(filepath.Join(outDir, name))
					if readErr != nil {
						t.Errorf("read %s: %v", name, readErr)
						continue
					}
					for _, mark := range marks {
						if got := strings.Contains(string(body), mark); got != (tt.wantErr != "") {
							t.Errorf("%s holds %q = %v, want %v", name, mark, got, tt.wantErr != "")
						}
					}
				}
			}
		})
	}
}

// --- writeMarkdown / writeYAML output hygiene (F28) ---

func TestWriteMarkdownEscapesAndSorts(t *testing.T) {
	inv := &Inventory{
		Records: []Record{
			{Host: "z.io", PackageType: PkgContainerImage, Direction: DirPull, Detail: "a|b", Source: "s"},
		},
		Hosts:            []string{"z.io", "a.io"},
		UncoveredSources: []string{"note"},
	}
	dir := t.TempDir()
	md := filepath.Join(dir, "out.md")
	if err := writeMarkdown(md, inv); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(md) //nolint:gosec // test temp path
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	if !strings.Contains(s, `a\|b`) {
		t.Errorf("pipe in Detail not escaped in markdown")
	}
	ia, iz := strings.Index(s, "`a.io`"), strings.Index(s, "`z.io`")
	if ia < 0 || iz < 0 {
		t.Fatalf("both hosts must appear in markdown (a.io=%d z.io=%d)", ia, iz)
	}
	if ia > iz {
		t.Errorf("hosts not rendered in sorted order")
	}

	yml := filepath.Join(dir, "out.yaml")
	if err := writeYAML(yml, inv); err != nil {
		t.Fatal(err)
	}
	if info, statErr := os.Stat(yml); statErr != nil || info.Size() == 0 {
		t.Errorf("writeYAML produced no output: %v", statErr)
	}
}

// --- installTokens: trailing tokens + multi-package (F1, F3) ---

func TestInstallTokens(t *testing.T) {
	tests := []struct {
		name string
		rest string
		want []string
	}{
		{"apt with redirect + continuation", `-y "python${PY_VER}-venv" 2>/dev/null \`, []string{"python${PY_VER}-venv"}},
		{"multi package", "-y foo bar baz", []string{"foo", "bar", "baz"}},
		{"stops at &&", "ca-certificates && update-ca", []string{"ca-certificates"}},
		{"stops at semicolon", "pkg; echo done", []string{"pkg"}},
		{"only flags", "-y --no-install-recommends", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := installTokens(tt.rest)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Errorf("installTokens(%q) = %v, want %v", tt.rest, got, tt.want)
			}
		})
	}
}

// captureOutput sends os.Stdout and os.Stderr to one file until the test ends
// and returns the file's path.
func captureOutput(t *testing.T) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "output"))
	if err != nil {
		t.Fatal(err)
	}
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = f, f
	t.Cleanup(func() {
		os.Stdout, os.Stderr = stdout, stderr
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	return f.Name()
}
