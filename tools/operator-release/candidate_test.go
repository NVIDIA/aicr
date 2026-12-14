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
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"go.yaml.in/yaml/v4"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/registry/remote"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/operator/registry"
	"aicr.run/pkg/operator/registry/registrytest"
)

const demoValues = `# Installation values.

aicr:
  # Declared AICR release.
  version: v1.0.0
  image: ""
  validatorImages: []

operator:
  image: ""
  logLevel: info

registry:
  mode: inCluster
  inCluster:
    image: ""
`

const demoRegistry = "public.ecr.aws/docker/library/registry:3.1.1@sha256:dd"

var demoAICR = AICR{
	Version:         "v1.1.0",
	Image:           "ghcr.io/nvidia/aicr:v1.1.0@sha256:aa",
	ValidatorImages: []string{"ghcr.io/nvidia/aicr-validators/deployment:v1.1.0@sha256:bb"},
}

func chartFS() fstest.MapFS {
	return fstest.MapFS{
		"Chart.yaml":             {Data: []byte("apiVersion: v2\nname: demo\nversion: 0.1.0\nappVersion: 0.1.0\n")},
		"values.yaml":            {Data: []byte(demoValues)},
		"templates/cm.yaml":      {Data: []byte("kind: ConfigMap\n")},
		"files/crds/x.yaml":      {Data: []byte("kind: CRD\n")},
		".helmignore":            {Data: []byte("# comment\n.claude/\n*.swp\nNOTES.md\n")},
		".claude/settings.json":  {Data: []byte("{}")},
		"templates/cm.yaml.swp":  {Data: []byte("x")},
		"NOTES.md":               {Data: []byte("x")},
		"templates/.claude/keep": {Data: []byte("x")},
	}
}

func entries(t *testing.T, archive []byte) map[string]string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if gz.Name != "" || !gz.ModTime.IsZero() {
		t.Errorf("gzip header carries name %q, time %v", gz.Name, gz.ModTime)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.ModTime.Unix() != 0 || h.Mode != 0o644 || h.Uid != 0 || h.Uname != "" {
			t.Errorf("%s: mtime %v mode %o owner %d %q", h.Name, h.ModTime, h.Mode, h.Uid, h.Uname)
		}
		data, _ := io.ReadAll(tr)
		out[h.Name] = string(data)
	}
}

// The chart archive is the same bytes every time, stamped with the
// candidate version, without ignored files.
func TestPackageChart(t *testing.T) {
	t.Parallel()
	name, first, err := packageChart(chartFS(), "v0.2.0-rc.1", demoAICR, "ghcr.io/nvidia/aicr-operator@sha256:cc", demoRegistry)
	if err != nil {
		t.Fatal(err)
	}
	_, again, err := packageChart(chartFS(), "v0.2.0-rc.1", demoAICR, "ghcr.io/nvidia/aicr-operator@sha256:cc", demoRegistry)
	if err != nil || !bytes.Equal(first, again) {
		t.Fatalf("packaging is not deterministic: %v", err)
	}
	got := entries(t, first)
	names := make([]string, 0, len(got))
	for n := range got {
		names = append(names, n)
	}
	slices.Sort(names)
	want := []string{"demo/Chart.yaml", "demo/files/crds/x.yaml", "demo/templates/cm.yaml", "demo/values.yaml"}
	if name != "demo" || !slices.Equal(names, want) {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	if c := got["demo/Chart.yaml"]; !strings.Contains(c, "\nversion: 0.2.0-rc.1\n") || !strings.Contains(c, "\nappVersion: v0.2.0-rc.1\n") {
		t.Fatalf("Chart.yaml = %q", c)
	}
	wantValues := `# Installation values.

aicr:
  # Declared AICR release.
  version: v1.1.0
  image: "ghcr.io/nvidia/aicr:v1.1.0@sha256:aa"
  validatorImages:
    - "ghcr.io/nvidia/aicr-validators/deployment:v1.1.0@sha256:bb"

operator:
  image: "ghcr.io/nvidia/aicr-operator@sha256:cc"
  logLevel: info

registry:
  mode: inCluster
  inCluster:
    image: "public.ecr.aws/docker/library/registry:3.1.1@sha256:dd"
`
	if v := got["demo/values.yaml"]; v != wantValues {
		t.Fatalf("values.yaml = %q, want %q", v, wantValues)
	}
	if _, other, _ := packageChart(chartFS(), "v0.2.0", demoAICR, "ghcr.io/nvidia/aicr-operator@sha256:cc", demoRegistry); bytes.Equal(first, other) {
		t.Fatal("another version packaged to the same bytes")
	}
	broken := chartFS()
	broken["Chart.yaml"] = &fstest.MapFile{Data: []byte("name: demo\nversion: 1\n")}
	if _, _, err = packageChart(broken, "v0.2.0", demoAICR, "ghcr.io/nvidia/aicr-operator@sha256:cc", demoRegistry); err == nil {
		t.Fatal("a Chart.yaml without appVersion was packaged")
	}
	for name, values := range map[string]string{
		"a pinned operator image":   strings.Replace(demoValues, "operator:\n  image: \"\"", "operator:\n  image: \"x\"", 1),
		"no AICR section":           strings.Replace(demoValues, "aicr:", "other:", 1),
		"two operator image fields": strings.Replace(demoValues, "  logLevel: info\n", "  logLevel: info\n  image: \"\"\n", 1),
		"no registry image field":   strings.Replace(demoValues, "    image: \"\"", "    tag: \"\"", 1),
		"two registry image fields": demoValues + "    image: \"\"\n",
	} {
		broken = chartFS()
		broken["values.yaml"] = &fstest.MapFile{Data: []byte(values)}
		if _, _, err = packageChart(broken, "v0.2.0", demoAICR, "ghcr.io/nvidia/aicr-operator@sha256:cc", demoRegistry); err == nil {
			t.Errorf("%s: values.yaml was stamped", name)
		}
	}
}

// writeLayout writes an OCI layout as ko does, at dir/layout: an index of one
// image index whose platform manifests' last layer holds the binary
// /ko-app/<name>.
func writeLayout(t *testing.T, dir, layout, name string, binary []byte) {
	t.Helper()
	blobs := filepath.Join(dir, layout, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0o755); err != nil {
		t.Fatal(err)
	}
	// put stores a blob and returns its descriptor fields.
	put := func(mediaType string, data []byte) string {
		d := sha256Of(data)
		if err := os.WriteFile(filepath.Join(blobs, strings.TrimPrefix(d, "sha256:")), data, 0o644); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf(`"mediaType":%q,"digest":%q,"size":%d`, mediaType, d, len(data))
	}
	var layer bytes.Buffer
	gz := gzip.NewWriter(&layer)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "/ko-app/" + name, Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg})
	_, _ = tw.Write(binary)
	_ = tw.Close()
	_ = gz.Close()
	const layerType = "application/vnd.oci.image.layer.v1.tar+gzip"
	manifest := put("application/vnd.oci.image.manifest.v1+json", []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{`+put("application/vnd.oci.image.config.v1+json", []byte(`{"architecture":"amd64","os":"linux"}`))+`},`+
		`"layers":[{`+put(layerType, []byte("base"))+`},{`+put(layerType, layer.Bytes())+`}]}`))
	index := put("application/vnd.oci.image.index.v1+json", []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[`+
		`{`+manifest+`,"platform":{"os":"linux","architecture":"amd64"}},`+
		`{`+manifest+`,"platform":{"os":"linux","architecture":"arm64","variant":"v8"}}]}`))
	top := `{"schemaVersion":2,"manifests":[{` + index + `}]}`
	for name, data := range map[string]string{"index.json": top, "oci-layout": `{"imageLayoutVersion":"1.0.0"}`} {
		if err := os.WriteFile(filepath.Join(dir, layout, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// build records every identity, its deployment inputs and a digest over
// them; extract recovers the shipped binary from the image.
func TestBuildAndExtract(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeLayout(t, dir, "image", "aicr-operator", []byte("operator-binary"))
	writeLayout(t, dir, "registry-image", "aicr-registry", []byte("registry-binary"))
	for _, d := range []string{"plugin", "sbom"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin", "kubectl-aicr-linux-amd64"), []byte("plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"build", "-dir", dir, "-version", "v0.1.0-rc.1", "-repository", "ghcr.io/nvidia/aicr-operator",
		"-commit", "abc", "-commit-date", "2026-10-15T00:00:00Z", "-go-version", "go1.27.2",
		"-chart", "../../charts/aicr-operator", "-settings", "../../.settings.yaml", "-ko", "../../.ko.yaml", "-go-sum", "../../go.sum"}
	var out bytes.Buffer
	if err := run(args, &out); err != nil {
		t.Fatalf("build: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "candidate.json"))
	if err != nil {
		t.Fatal(err)
	}
	m := &Manifest{}
	if err = json.Unmarshal(data, m); err != nil {
		t.Fatal(err)
	}
	if m.Version != "v0.1.0-rc.1" || len(m.Operator.Platforms) != 2 || m.Operator.Platforms["linux/arm64/v8"] == "" ||
		m.Chart.Name != "aicr-operator-0.1.0-rc.1.tgz" || m.Plugin["kubectl-aicr-linux-amd64"] != sha256Of([]byte("plugin")) ||
		!strings.Contains(m.AICR.Image, "@sha256:") || len(m.AICR.ValidatorImages) == 0 || m.Inputs["go.sum"] == "" ||
		m.Registry.Repository != "ghcr.io/nvidia/aicr-registry" || len(m.Registry.Platforms) != 2 ||
		!strings.Contains(m.Toolchain.BaseImage, "@sha256:") || !strings.Contains(out.String(), m.Digest) {

		t.Fatalf("candidate.json = %s", data)
	}
	digest := m.Digest
	if err = m.seal(); err != nil || m.Digest != digest {
		t.Fatalf("the recorded digest does not cover the manifest: %s != %s", m.Digest, digest)
	}
	m.Plugin["kubectl-aicr-linux-amd64"] = sha256Of([]byte("other"))
	if err = m.seal(); err != nil || m.Digest == digest {
		t.Fatal("a changed artifact keeps the candidate digest")
	}
	var vals struct {
		AICR     struct{ Version, Image string } `yaml:"aicr"`
		Operator struct{ Image string }          `yaml:"operator"`
		Registry struct {
			InCluster struct{ Image string } `yaml:"inCluster"`
		} `yaml:"registry"`
	}
	raw, err := os.ReadFile(filepath.Join(dir, "candidate-values.yaml"))
	if err != nil || yaml.Unmarshal(raw, &vals) != nil || vals.Operator.Image != "ghcr.io/nvidia/aicr-operator@"+m.Operator.Digest ||
		vals.AICR.Image != m.AICR.Image || vals.Registry.InCluster.Image != m.Registry.Ref() {

		t.Fatalf("candidate-values.yaml = %s (%v)", raw, err)
	}

	archive, err := os.ReadFile(filepath.Join(dir, "chart", m.Chart.Name))
	if err != nil {
		t.Fatal(err)
	}
	if v := entries(t, archive)["aicr-operator/values.yaml"]; !strings.Contains(v, fmt.Sprintf("  image: %q\n", m.Operator.Ref())) ||
		!strings.Contains(v, fmt.Sprintf("  image: %q\n", m.AICR.Image)) || !strings.Contains(v, fmt.Sprintf("    image: %q\n", m.Registry.Ref())) {

		t.Fatalf("the packaged chart does not default to the candidate's images: %s", v)
	}

	bin := filepath.Join(dir, "aicr-operator")
	if err = run([]string{"extract", "-dir", dir, "-platform", "linux/amd64", "-out", bin}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "operator-binary" {
		t.Fatalf("extracted %q", got)
	}
	if err = run([]string{"extract", "-dir", dir, "-image", "registry-image", "-binary", "ko-app/aicr-registry", "-platform", "linux/amd64", "-out", bin}, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "registry-binary" {
		t.Fatalf("extracted %q from the registry image", got)
	}
	if err = run([]string{"extract", "-dir", dir, "-platform", "windows/amd64", "-out", bin}, io.Discard); err == nil {
		t.Fatal("extracted a platform the candidate lacks")
	}
}

func TestBuildRefuses(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{
		"development version": {"build", "-version", "v0.0.0-dev", "-repository", "r", "-commit", "c", "-commit-date", "d", "-go-version", "g"},
		"no repository":       {"build", "-version", "v0.1.0", "-commit", "c", "-commit-date", "d", "-go-version", "g"},
		"no command":          nil,
		"unknown command":     {"publish"},
		"extract without out": {"extract"},
	} {
		if err := run(args, io.Discard); err == nil {
			t.Errorf("%s: run() succeeded", name)
		}
	}
}

// writeCandidate writes a candidate with the given operator image binary,
// published to repository, and a registry image published beside it, whose
// chart defaults to them and to the given AICR image, as candidate.json names
// them.
func writeCandidate(t *testing.T, repository string, binary []byte, aicrImage string) (string, *Manifest) {
	t.Helper()
	aicr := demoAICR
	aicr.Image = aicrImage
	return writeCandidateAICR(t, repository, binary, aicr)
}

// writeCandidateAICR is writeCandidate with the chart defaulting to aicr.
func writeCandidateAICR(t *testing.T, repository string, binary []byte, aicr AICR) (string, *Manifest) {
	t.Helper()
	dir := t.TempDir()
	writeLayout(t, dir, "image", "aicr-operator", binary)
	writeLayout(t, dir, "registry-image", "aicr-registry", []byte("registry-binary"))
	image, err := readImage(filepath.Join(dir, "image"), repository)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := readImage(filepath.Join(dir, "registry-image"), path.Dir(repository)+"/aicr-registry")
	if err != nil {
		t.Fatal(err)
	}
	name, archive, err := packageChart(chartFS(), "v0.1.0-rc.1", aicr, image.Ref(), registry.Ref())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(dir, "chart"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "chart", name), archive, 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Manifest{
		Version:  "v0.1.0-rc.1",
		Source:   Source{CommitDate: "2026-10-16T00:00:00Z"},
		Operator: image,
		Registry: registry,
		Chart:    File{Name: name, Digest: sha256Of(archive)},
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "candidate.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, m
}

// pushed parses push's key=value output.
func pushed(t *testing.T, out string) map[string]string {
	t.Helper()
	kv := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("push printed %q", line)
		}
		kv[k] = v
	}
	return kv
}

// push publishes the candidate unchanged: the image index under the
// candidate version and the chart archive as the one layer of a Helm OCI
// chart under the chart version. Publishing it again is a no-op, and a
// different candidate under the same version is refused.
func TestPush(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(registrytest.New())
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	repository := host + "/nvidia/aicr-operator"
	push := func(dir string) (string, error) {
		var out bytes.Buffer
		err := run([]string{"push", "-dir", dir, "-chart-registry", host + "/nvidia/charts", "-plain-http"}, &out)
		return out.String(), err
	}

	dir, m := writeCandidate(t, repository, []byte("operator-binary"), demoAICR.Image)
	out, err := push(dir)
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	got := pushed(t, out)
	want := map[string]string{
		"image-repository":    repository,
		"image-digest":        m.Operator.Digest,
		"registry-repository": host + "/nvidia/aicr-registry",
		"registry-digest":     m.Registry.Digest,
		"chart-repository":    host + "/nvidia/charts/demo",
		"chart-version":       "0.1.0-rc.1",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}

	ctx := t.Context()
	images, err := remote.NewRepository(repository)
	if err != nil {
		t.Fatal(err)
	}
	images.PlainHTTP = true
	tagged, err := images.Resolve(ctx, m.Version)
	if err != nil || tagged.Digest.String() != m.Operator.Digest {
		t.Fatalf("%s:%s resolves to %v (%v), want %s", repository, m.Version, tagged.Digest, err, m.Operator.Digest)
	}
	registries, err := remote.NewRepository(m.Registry.Repository)
	if err != nil {
		t.Fatal(err)
	}
	registries.PlainHTTP = true
	if tagged, err = registries.Resolve(ctx, m.Version); err != nil || tagged.Digest.String() != m.Registry.Digest {
		t.Fatalf("%s:%s resolves to %v (%v), want %s", m.Registry.Repository, m.Version, tagged.Digest, err, m.Registry.Digest)
	}
	charts, err := remote.NewRepository(got["chart-repository"])
	if err != nil {
		t.Fatal(err)
	}
	charts.PlainHTTP = true
	desc, data, err := oras.FetchBytes(ctx, charts, "0.1.0-rc.1", oras.DefaultFetchBytesOptions)
	if err != nil {
		t.Fatal(err)
	}
	if desc.Digest.String() != got["chart-digest"] {
		t.Fatalf("the chart tag resolves to %s, push printed %s", desc.Digest, got["chart-digest"])
	}
	var manifest ocispec.Manifest
	if err = json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Config.MediaType != registry.ChartConfigMediaType || len(manifest.Layers) != 1 ||
		manifest.Layers[0].MediaType != registry.ChartLayerMediaType || manifest.Layers[0].Digest.String() != m.Chart.Digest {

		t.Fatalf("the chart manifest is %+v; want a Helm chart whose one layer is %s", manifest, m.Chart.Digest)
	}
	config, err := content.FetchAll(ctx, charts, manifest.Config)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(config), `"name":"demo"`) || !strings.Contains(string(config), `"version":"0.1.0-rc.1"`) {
		t.Fatalf("the chart config is %s", config)
	}

	if out, err = push(dir); err != nil {
		t.Fatalf("pushing the same candidate again: %v", err)
	}
	if again := pushed(t, out); again["chart-digest"] != got["chart-digest"] {
		t.Fatalf("the same candidate packed to chart %s, then %s", got["chart-digest"], again["chart-digest"])
	}

	otherImage, _ := writeCandidate(t, repository, []byte("other-binary"), demoAICR.Image)
	if _, err = push(otherImage); err == nil || !strings.Contains(err.Error(), "a version names one candidate") {
		t.Fatalf("a different image under the same version: %v", err)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeConflict)
	otherChart, _ := writeCandidate(t, repository, []byte("operator-binary"), "ghcr.io/nvidia/aicr:v1.1.1@sha256:dd")
	if _, err = push(otherChart); err == nil || !strings.Contains(err.Error(), "a version names one candidate") {
		t.Fatalf("a different chart under the same version: %v", err)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeConflict)
	if err = run([]string{"push", "-dir", t.TempDir()}, io.Discard); err == nil {
		t.Fatal("pushed without a candidate")
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

// A manifest the registry denies, as GHCR denies those that reach a new
// package before it grants the pushing repository access, is pushed again;
// a push denied for good fails after deniedAttempts copies.
func TestPushRetriesDenied(t *testing.T) {
	saved := deniedBackoff
	deniedBackoff = time.Millisecond
	t.Cleanup(func() { deniedBackoff = saved })
	tests := []struct {
		name    string
		deny    int64 // manifest PUTs denied before the registry accepts them
		wantErr bool
	}{
		{"the first manifest is denied", 1, false},
		{"every manifest is denied", math.MaxInt64, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var puts, denials atomic.Int64
			registry := registrytest.New()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") && puts.Add(1) <= tt.deny {
					denials.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusForbidden)
					_, _ = io.WriteString(w, `{"errors":[{"code":"DENIED","message":"requested access to the resource is denied"}]}`)
					return
				}
				registry.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			host := strings.TrimPrefix(srv.URL, "http://")
			dir, _ := writeCandidate(t, host+"/nvidia/aicr-operator", []byte("operator-binary"), demoAICR.Image)

			err := run([]string{"push", "-dir", dir, "-chart-registry", host + "/nvidia/charts", "-plain-http"}, io.Discard)
			if (err != nil) != tt.wantErr || (tt.wantErr && !strings.Contains(err.Error(), "403")) {
				t.Fatalf("push = %v after %d denials; want an error %t", err, denials.Load(), tt.wantErr)
			}
			// Both platforms of the test candidate's index name one manifest,
			// and a copy stops at its first denied manifest: one denial per copy.
			if tt.wantErr && denials.Load() != deniedAttempts {
				t.Fatalf("push gave up after %d denials, want %d copies", denials.Load(), deniedAttempts)
			}
		})
	}
}

// A registry that answers 404 for a manifest it has just accepted, as GHCR
// does, by digest or by tag, does not fail the push: tagging pushes the
// candidate's manifest instead of reading it back, and the tag is resolved
// again while it answers 404. A tag that never becomes readable fails after
// four resolves; any other error fails after one.
func TestPushSurvivesManifestNotYetReadable(t *testing.T) {
	saved := unreadableBackoff
	unreadableBackoff = 20 * time.Millisecond
	t.Cleanup(func() { unreadableBackoff = saved })
	tests := []struct {
		name         string
		lag          int64 // reads of a manifest path refused after a PUT to it
		status       int   // the status those reads are answered with
		wantErr      bool
		wantTagReads int // refused reads of the pushed tag
		wantWaits    int // backoffs between the first and last refused read of the tag
	}{
		{"each manifest is unreadable once", 1, http.StatusNotFound, false, 1, 0},
		{"a pushed manifest is never readable", math.MaxInt64, http.StatusNotFound, true, 4, 6},
		{"a pushed tag answers another error", math.MaxInt64, http.StatusBadRequest, true, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			lag := map[string]int64{}
			refused := map[string][]time.Time{}
			registry := registrytest.New()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				manifest := strings.Contains(r.URL.Path, "/manifests/")
				if manifest && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
					mu.Lock()
					unreadable := lag[r.URL.Path] > 0
					if unreadable {
						lag[r.URL.Path]--
						refused[r.URL.Path] = append(refused[r.URL.Path], time.Now())
					}
					mu.Unlock()
					if unreadable {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(tt.status)
						_, _ = io.WriteString(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`)
						return
					}
				}
				registry.ServeHTTP(w, r)
				if manifest && r.Method == http.MethodPut {
					mu.Lock()
					lag[r.URL.Path] = tt.lag
					mu.Unlock()
				}
			}))
			t.Cleanup(srv.Close)
			host := strings.TrimPrefix(srv.URL, "http://")
			repository := host + "/nvidia/aicr-operator"
			dir, m := writeCandidate(t, repository, []byte("operator-binary"), demoAICR.Image)

			err := run([]string{"push", "-dir", dir, "-chart-registry", host + "/nvidia/charts", "-plain-http"}, io.Discard)
			tagPath := "/v2/nvidia/aicr-operator/manifests/" + m.Version
			mu.Lock()
			tagReads := refused[tagPath]
			mu.Unlock()
			if len(tagReads) != tt.wantTagReads {
				t.Fatalf("the registry refused the pushed tag %d times, want %d", len(tagReads), tt.wantTagReads)
			}
			waited := tagReads[len(tagReads)-1].Sub(tagReads[0])
			if want := time.Duration(tt.wantWaits) * unreadableBackoff; waited < want {
				t.Fatalf("the refused reads of the pushed tag spanned %v, want at least %v", waited, want)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatal("push succeeded although the pushed tag never became readable")
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeUnavailable)
				return
			}
			if err != nil {
				t.Fatalf("push = %v after the registry answered 404 for manifests it had accepted", err)
			}
			images, err := remote.NewRepository(repository)
			if err != nil {
				t.Fatal(err)
			}
			images.PlainHTTP = true
			tagged, err := images.Resolve(t.Context(), m.Version)
			if err != nil || tagged.Digest.String() != m.Operator.Digest {
				t.Fatalf("%s:%s resolves to %v (%v), want %s", repository, m.Version, tagged.Digest, err, m.Operator.Digest)
			}
		})
	}
}

// publishTarget packs a manifest into a new store and returns the store, the
// manifest, and the repository on srv to publish it to.
func publishTarget(t *testing.T, srv *httptest.Server) (*memory.Store, ocispec.Descriptor, *remote.Repository) {
	t.Helper()
	store := memory.New()
	desc, err := oras.PackManifest(t.Context(), store, oras.PackManifestVersion1_1, "application/vnd.aicr.test", oras.PackManifestOptions{})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := remote.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/nvidia/aicr-operator")
	if err != nil {
		t.Fatal(err)
	}
	repo.PlainHTTP = true
	return store, desc, repo
}

// alteredStore serves data for every descriptor it is asked for.
type alteredStore struct {
	content.ReadOnlyStorage
	data []byte
}

func (s alteredStore) Fetch(context.Context, ocispec.Descriptor) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(s.data)), nil
}

// A candidate whose manifest cannot be read locally, or reads back other
// bytes than its digest names, fails publishing as an internal fault, not as
// a registry outage. The registry already holds the manifest, so the copy has
// nothing to read and tagging is the first read.
func TestPublishReportsUnreadableCandidate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  func(desc ocispec.Descriptor) content.ReadOnlyStorage
	}{
		{"missing from the candidate", func(ocispec.Descriptor) content.ReadOnlyStorage { return memory.New() }},
		{"altered in the candidate", func(desc ocispec.Descriptor) content.ReadOnlyStorage {
			return alteredStore{memory.New(), bytes.Repeat([]byte(" "), int(desc.Size))}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(registrytest.New())
			t.Cleanup(srv.Close)
			store, desc, repo := publishTarget(t, srv)
			if err := oras.CopyGraph(t.Context(), store, repo, desc, oras.DefaultCopyGraphOptions); err != nil {
				t.Fatal(err)
			}

			err := publish(t.Context(), tt.src(desc), desc, repo, "v0.1.0")
			if err == nil {
				t.Fatal("published a manifest the candidate does not hold")
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
		})
	}
}

// expiringContext reports its deadline exceeded once expired is set, without
// closing Done, so a request already under way still completes.
type expiringContext struct {
	context.Context
	expired atomic.Bool
}

func (c *expiringContext) Err() error {
	if c.expired.Load() {
		return context.DeadlineExceeded
	}
	return c.Context.Err()
}

// A release whose deadline expires as the pushed tag resolves has published:
// the resolve succeeded, so it is not reported as a timeout.
func TestPublishKeepsResolveThatBeatsDeadline(t *testing.T) {
	t.Parallel()
	ctx := &expiringContext{Context: t.Context()}
	var tagged atomic.Bool
	registry := registrytest.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/manifests/v0.1.0") {
			switch {
			case r.Method == http.MethodPut:
				defer tagged.Store(true)
			case tagged.Load():
				defer ctx.expired.Store(true)
			}
		}
		registry.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	store, desc, repo := publishTarget(t, srv)

	if err := publish(ctx, store, desc, repo, "v0.1.0"); err != nil {
		t.Fatalf("publish = %v although the tag resolved before the deadline", err)
	}
	if !ctx.expired.Load() {
		t.Fatal("the deadline never expired, so the test proved nothing")
	}
}

// A release canceled or out of time while the pushed tag answers 404, during
// the backoff or during a resolve, stops at once and reports why, not a
// registry outage.
func TestPublishStopsRetryingWhenContextEnds(t *testing.T) {
	saved := unreadableBackoff
	unreadableBackoff = 10 * time.Second
	t.Cleanup(func() { unreadableBackoff = saved })
	tests := []struct {
		name        string
		timeout     time.Duration // the release's deadline; zero cancels it instead
		cancelAfter time.Duration // after the registry first answers 404 for the tag
		hang        bool          // reads of the pushed tag answer only once the client gives up
		want        errors.ErrorCode
	}{
		{"canceled during the backoff", 0, 200 * time.Millisecond, false, errors.ErrCodeCanceled},
		{"canceled during a resolve", 0, 0, false, errors.ErrCodeCanceled},
		{"timed out during the backoff", 2 * time.Second, 0, false, errors.ErrCodeTimeout},
		{"timed out during a resolve", 2 * time.Second, 0, true, errors.ErrCodeTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			if tt.timeout > 0 {
				ctx, cancel = context.WithTimeout(t.Context(), tt.timeout)
			}
			defer cancel()
			var tagged atomic.Bool
			var once sync.Once
			registry := registrytest.New()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/manifests/v0.1.0") {
					switch r.Method {
					case http.MethodPut:
						registry.ServeHTTP(w, r)
						tagged.Store(true)
						return
					case http.MethodHead, http.MethodGet:
						if tagged.Load() {
							if tt.hang {
								<-r.Context().Done()
								return
							}
							once.Do(func() {
								switch {
								case tt.timeout > 0:
								case tt.cancelAfter == 0:
									cancel()
								default:
									time.AfterFunc(tt.cancelAfter, cancel)
								}
							})
							w.WriteHeader(http.StatusNotFound)
							return
						}
					}
				}
				registry.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)
			store, desc, repo := publishTarget(t, srv)

			start := time.Now()
			err := publish(ctx, store, desc, repo, "v0.1.0")
			if elapsed := time.Since(start); elapsed >= unreadableBackoff {
				t.Fatalf("publish returned after %v, not before the %v backoff", elapsed, unreadableBackoff)
			}
			if err == nil {
				t.Fatal("publish succeeded although the release ended")
			}
			errorstest.WantReportedCode(t, err, tt.want)
		})
	}
}

// A prerelease AICR release also turns on aicr.allowPrerelease in the real
// chart's values, so a release candidate's chart renders its own AICR; a
// release leaves it off.
func TestStampValuesPrerelease(t *testing.T) {
	t.Parallel()
	values, err := os.ReadFile(filepath.Join("..", "..", "charts", "aicr-operator", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	digest := "@sha256:" + strings.Repeat("a", 64)
	for ver, want := range map[string]string{"v1.3.0-rc.1": "  allowPrerelease: true", "v1.3.0": "  allowPrerelease: false"} {
		aicr := AICR{Version: ver, Image: "ghcr.io/nvidia/aicr:" + ver + digest,
			ValidatorImages: []string{"ghcr.io/nvidia/aicr-validators/deployment:" + ver + digest}}
		out, stampErr := stampValues(values, aicr, "ghcr.io/nvidia/aicr-operator"+digest, "registry.example.com/registry:3"+digest)
		if stampErr != nil {
			t.Fatalf("%s: %v", ver, stampErr)
		}
		if lines := strings.Split(string(out), "\n"); !slices.Contains(lines, want) || !slices.Contains(lines, "  version: "+ver) {
			t.Errorf("%s: stamped values lack %q or the version", ver, want)
		}
	}
}

func TestAICRFlags(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("a", 64)
	image := "ghcr.io/nvidia/aicr:v1.3.0-rc.1" + digest
	deployment := "ghcr.io/nvidia/aicr-validators/deployment:v1.3.0-rc.1" + digest
	conformance := "ghcr.io/nvidia/aicr-validators/conformance:v1.3.0-rc.1" + digest
	got, err := aicrFlags("v1.3.0-rc.1", image, deployment+","+conformance)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != "v1.3.0-rc.1" || got.Image != image || !slices.Equal(got.ValidatorImages, []string{conformance, deployment}) {
		t.Errorf("aicrFlags() = %+v, want the version, the image and the sorted validator images", got)
	}
	for name, args := range map[string][3]string{
		"no image":                     {"v1.3.0", "", deployment},
		"no validator images":          {"v1.3.0", image, ""},
		"no version":                   {"", image, deployment},
		"not semantic":                 {"1.3.0", image, deployment},
		"build metadata":               {"v1.3.0+b.1", image, deployment},
		"image without a digest":       {"v1.3.0", "ghcr.io/nvidia/aicr:v1.3.0", deployment},
		"validator without a tag":      {"v1.3.0-rc.1", image, "ghcr.io/nvidia/aicr-validators/deployment" + digest},
		"an empty validator entry":     {"v1.3.0-rc.1", image, deployment + ","},
		"image of another release":     {"v1.3.0-rc.1", "ghcr.io/nvidia/aicr:v1.2.0" + digest, deployment},
		"validator of another release": {"v1.3.0-rc.1", image, deployment + ",ghcr.io/nvidia/aicr-validators/performance:v1.3.0" + digest},
		"a commit's validator for a release": {"v1.3.0-rc.1", image,
			"ghcr.io/nvidia/aicr-validators/deployment:sha-" + strings.Repeat("1", 40) + digest},
	} {
		if _, err := aicrFlags(args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: aicrFlags(%q) accepted", name, args)
		}
	}
}

// A build from a commit is stamped like a goreleaser snapshot and names its
// validators by the commit, as on-push.yaml publishes them.
func TestAICRFlagsCommitBuild(t *testing.T) {
	t.Parallel()
	digest := "@sha256:" + strings.Repeat("a", 64)
	commit := "sha-" + strings.Repeat("1", 40)
	image := "ghcr.io/nvidia/aicr:v1.3.0-next" + digest
	deployment := "ghcr.io/nvidia/aicr-validators/deployment:" + commit + digest
	conformance := "ghcr.io/nvidia/aicr-validators/conformance:" + commit + digest
	got, err := aicrFlags("v1.3.0-next", image, deployment+","+conformance)
	if err != nil {
		t.Fatal(err)
	}
	if got.Version != "v1.3.0-next" || got.Image != image || !slices.Equal(got.ValidatorImages, []string{conformance, deployment}) {
		t.Errorf("aicrFlags() = %+v, want the version, the image and the sorted validator images", got)
	}
	if _, err = aicrFlags("v1.4.0-rc.1-next", "ghcr.io/nvidia/aicr:v1.4.0-rc.1-next"+digest, deployment); err != nil {
		t.Errorf("a snapshot of a release candidate: %v", err)
	}
	for name, args := range map[string][3]string{
		"two commits": {"v1.3.0-next", image,
			deployment + ",ghcr.io/nvidia/aicr-validators/conformance:sha-" + strings.Repeat("2", 40) + digest},
		"a short commit":          {"v1.3.0-next", image, "ghcr.io/nvidia/aicr-validators/deployment:sha-1111111" + digest},
		"validators by version":   {"v1.3.0-next", image, "ghcr.io/nvidia/aicr-validators/deployment:v1.3.0-next" + digest},
		"image by commit":         {"v1.3.0-next", "ghcr.io/nvidia/aicr:" + commit + digest, deployment},
		"a prerelease named next": {"v1.3.0-nextgen", "ghcr.io/nvidia/aicr:v1.3.0-nextgen" + digest, deployment},
	} {
		if _, err := aicrFlags(args[0], args[1], args[2]); err == nil {
			t.Errorf("%s: aicrFlags(%q) accepted", name, args)
		}
	}
}

// Closing an unrelated test server must not evict this repository's connection.
func TestRepositoryTransportIsolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
		w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("a", 64))
		w.Header().Set("Content-Length", "2")
	}))
	t.Cleanup(srv.Close)
	repo, err := repository(strings.TrimPrefix(srv.URL, "http://")+"/test/image", true)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), pushTimeout)
	defer cancel()
	if _, err = repo.Resolve(ctx, "v1"); err != nil {
		t.Fatal(err)
	}

	other := httptest.NewServer(http.NotFoundHandler())
	other.Close()

	var reused atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	})
	if _, err = repo.Resolve(ctx, "v1"); err != nil {
		t.Fatal(err)
	}
	if !reused.Load() {
		t.Fatal("closing an unrelated server evicted the repository connection")
	}
}
