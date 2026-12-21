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

package assess

import (
	stderrors "errors"
	"io"
	"os"
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
)

const (
	kubectlRef      = "docker.io/alpine/kubectl:1.36.2"
	kubectlIndex    = "sha256:9b053116c5c9b746e466230ea3b8bd381757064ee483e236dbadcf7f798f73cf"
	kubectlArm64    = "sha256:381b818fd722e5cf85157c8b52178e591ff6569e113a711a446634b5439379b3"
	kubectlFixture  = "testdata/grype-kubectl-arm64.json"
	kubectlRepoDigs = "index.docker.io/alpine/kubectl@" + kubectlIndex
)

func readFixture(t *testing.T, path string) *Scan {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	scan, err := ReadGrypeScan(path, f)
	if err != nil {
		t.Fatalf("ReadGrypeScan(%s): %v", path, err)
	}
	return scan
}

// The fixture is a trimmed Grype 0.122.1 scan of the Nodewright pilot's
// kubectl helper on linux/arm64, taken 2026-12-21, with one match moved to
// ignoredMatches under a VEX rule.
func TestReadGrypeScan(t *testing.T) {
	scan := readFixture(t, kubectlFixture)

	identity := Scan{
		Name: kubectlFixture, Scanner: "grype", ScannerVersion: "0.122.1",
		DatabaseBuilt: "2026-12-21T06:26:26Z", ScannedAt: "2026-12-21T20:14:25.627214681Z",
		Reference: kubectlRef, ManifestDigest: kubectlArm64, RepoDigests: []string{kubectlRepoDigs},
		Platform: "linux/arm64",
	}
	got := *scan
	got.Findings, got.Counts = nil, nil
	if !reflect.DeepEqual(got, identity) {
		t.Errorf("identity = %+v\nwant %+v", got, identity)
	}

	byID := map[string]Finding{}
	for _, f := range scan.Findings {
		byID[f.ID] = f
	}
	if len(scan.Findings) != 4 {
		t.Fatalf("findings = %d, want 4 (3 matches, 1 ignored)", len(scan.Findings))
	}
	critical := byID["CVE-2026-111497"]
	wantCritical := critical.Severity == "Critical" && len(critical.Aliases) == 0 &&
		critical.Package.Name == "brotli-libs" && critical.Fix.State == "fixed"
	if f := critical; !wantCritical {
		t.Errorf("CVE-2026-111497 = %+v; want Critical brotli-libs, fixed, no alias repeating its own ID", f)
	}
	if f := byID["GO-2026-4918"]; !reflect.DeepEqual(f.Aliases, []string{"CVE-2026-33814"}) || f.Package.PURL == "" {
		t.Errorf("GO-2026-4918 = %+v; want alias CVE-2026-33814 and a package URL", f)
	}
	ignored := byID["GO-2026-5026"]
	if !ignored.Suppressed || !strings.Contains(strings.Join(ignored.SuppressionReasons, " "), "not_affected") {
		t.Errorf("GO-2026-5026 = %+v; want suppressed by the scanner with its VEX status", ignored)
	}
	if want := map[string]int{"Critical": 1, "High": 2}; !reflect.DeepEqual(scan.Counts, want) {
		t.Errorf("counts = %v, want %v: suppressed findings are not counted", scan.Counts, want)
	}
	for i := 1; i < len(scan.Findings); i++ {
		if findingLess(scan.Findings[i], scan.Findings[i-1]) {
			t.Fatalf("findings out of order at %d: %v", i, scan.Findings)
		}
	}
}

func TestReadGrypeScanRejects(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"not JSON", `{"matches": [`},
		{"a directory scan", `{"matches": [], "source": {"type": "directory", "target": "/src"}}`},
		{"no source", `{"matches": []}`},
		{"an image without a digest", `{"matches": [], "source": {"type": "image",
			"target": {"userInput": "busybox:latest", "architecture": "amd64", "os": "linux"}}}`},
		{"a malformed manifest digest", `{"matches": [], "source": {"type": "image",
			"target": {"userInput": "busybox:latest", "manifestDigest": "garbage", "architecture": "amd64", "os": "linux"}}}`},
		{"a malformed repository digest", `{"matches": [], "source": {"type": "image",
			"target": {"userInput": "busybox:latest", "manifestDigest": "` + kubectlArm64 + `",
			"repoDigests": ["not-a-digest"], "architecture": "amd64", "os": "linux"}}}`},
		{"a match without an ID", `{"matches": [{"vulnerability": {"severity": "High"}, "artifact": {"name": "x"}}],
			"source": {"type": "image", "target": {"userInput": "busybox:latest",
			"manifestDigest": "` + kubectlArm64 + `", "architecture": "amd64", "os": "linux"}}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReadGrypeScan("in.json", strings.NewReader(tt.body))
			if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) {
				t.Errorf("error = %v, want code %s", err, errors.ErrCodeInvalidRequest)
			}
		})
	}
}

type endlessReader struct{}

func (endlessReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func TestReadGrypeScanBoundsTheRead(t *testing.T) {
	const limit = 1024
	src := &countingReader{r: io.LimitReader(endlessReader{}, 1<<20)}
	_, err := readGrypeScan("huge.json", src, limit)
	if !stderrors.Is(err, errors.New(errors.ErrCodeInvalidRequest, "")) || !strings.Contains(err.Error(), "1024") {
		t.Errorf("error = %v, want an invalid-request error naming the cap", err)
	}
	if src.read > limit+1 {
		t.Errorf("read %d bytes, want at most %d: the cap must bound the read, not only the check", src.read, limit+1)
	}
}

// Grype reports one match per package instance, so the same advisory and
// package at two paths are two findings; only an exact repeat is dropped.
func TestReadGrypeScanKeepsDistinctMatches(t *testing.T) {
	match := func(path string) string {
		return `{"vulnerability": {"id": "CVE-2026-1", "severity": "High"},
			"artifact": {"name": "libx", "version": "1.0", "locations": [{"path": "` + path + `"}]}}`
	}
	body := `{"matches": [` + match("/a") + `, ` + match("/b") + `, ` + match("/a") + `],
		"source": {"type": "image", "target": {"manifestDigest": "` + kubectlArm64 + `", "architecture": "amd64", "os": "linux"}}}`
	scan, err := ReadGrypeScan("dupes.json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("ReadGrypeScan: %v", err)
	}
	paths := make([]string, 0, len(scan.Findings))
	for _, f := range scan.Findings {
		paths = append(paths, strings.Join(f.Package.Locations, ","))
	}
	if want := []string{"/a", "/b"}; !reflect.DeepEqual(paths, want) {
		t.Errorf("findings at %v, want %v", paths, want)
	}
}
