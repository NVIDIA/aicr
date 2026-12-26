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
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const (
	testDaemonRef    = "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.21"
	testDaemonDigest = "sha256:8d9e10fd589a34ab8a0aa64f7e70ad075c8f1c69bea176350f8d211367697e3d"
	testOtherDigest  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	testPluginRef    = tcpxoPluginRepo + ":"
)

// testProfileSource is a trimmed copy of upstream pkg/catalog/tcpxo.go at
// v0.16.0: string consts, a + concatenation and an ignored DaemonArgs field.
const testProfileSource = `package catalog

const (
	MinimumTCPXOPluginVersion = "v1.0.15"
	tcpxoDaemonArgs = "--num_hops=2"
	tcpxoDaemonRepo = "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev"
	pytorchCUDA12Image = "nvcr.io/nvidia/pytorch:25.06-py3"
	pytorchNCCLCUDA13Image = "nvcr.io/nvidia/pytorch:26.01-py3"
)

type TCPXOPluginProfile struct {
	NCCLImage, TrainingImage, DaemonImage, DaemonArgs string
}

var tcpxoPluginProfiles = map[string]TCPXOPluginProfile{
	"v1.0.15": {
		NCCLImage:     pytorchCUDA12Image,
		TrainingImage: (pytorchCUDA12Image),
		DaemonImage:   tcpxoDaemonRepo + ":v1.0.21",
		DaemonArgs:    tcpxoDaemonArgs,
	},
	"v1.0.17": {
		NCCLImage:     pytorchNCCLCUDA13Image,
		TrainingImage: "nvcr.io/nvidia/pytorch:25.08-py3",
		DaemonImage:   tcpxoDaemonRepo + ":v1.0.23",
		DaemonArgs:    tcpxoDaemonArgs,
	},
}
`

// installerManifest returns an installer DaemonSet whose init containers run
// images, each inserted verbatim after `image: `. lead is text before the
// document, such as comments, and annotations holds `key: value` lines.
func installerManifest(lead, annotations string, images ...string) string {
	var b strings.Builder
	if lead != "" {
		b.WriteString(lead + "\n")
	}
	b.WriteString("apiVersion: apps/v1\nkind: DaemonSet\nmetadata:\n  name: nccl-tcpxo-installer\n")
	if annotations != "" {
		b.WriteString("  annotations:\n")
		for _, line := range strings.Split(annotations, "\n") {
			b.WriteString("    " + line + "\n")
		}
	}
	b.WriteString("spec:\n  template:\n    spec:\n      initContainers:\n")
	for i, img := range images {
		fmt.Fprintf(&b, "      - name: c%d\n        image: %s\n", i, img)
	}
	return b.String()
}

// testInstaller is an installer manifest running the plugin at tag.
func testInstaller(tag string) string { return installerManifest("", "", testPluginRef+tag) }

func TestPinnedTCPXOPlugin(t *testing.T) {
	t.Parallel()

	const digest = "@sha256:4c9f0de3f39455a2ea35e844e0fc92564ca5629f6b03250fde40e8160719dae4"
	p15 := testPluginRef + "v1.0.15"
	const other = "example.invalid/replacement:v1"
	m := installerManifest
	tests := []struct {
		name     string
		body     string
		path     string
		want     string
		wantCode errors.ErrorCode
	}{
		{name: "real installer manifest", path: "../../" + tcpxoInstallerPath, want: "v1.0.15"},
		{name: "digest-pinned tag", body: m("", "", p15+digest), want: "v1.0.15"},
		{name: "double-quoted", body: m("", "", `"`+p15+`"`), want: "v1.0.15"},
		{name: "tag at EOF without newline", body: strings.TrimSuffix(m("", "", p15), "\n"), want: "v1.0.15"},
		{name: "same tag on two containers", body: m("", "", p15, p15), want: "v1.0.15"},
		{name: "two releases", body: m("", "", p15, testPluginRef+"v1.0.16"), wantCode: errors.ErrCodeConflict},
		{name: "commented older release is ignored", body: m("# was "+testPluginRef+"v1.0.14", "", p15), want: "v1.0.15"},
		{name: "comment naming the plugin with a colon", body: m("# nccl-plugin-gpudirecttcpx-dev: installs the NCCL plugin", "", p15), want: "v1.0.15"},
		{name: "flow-style container", body: strings.Replace(m("", "", p15), "      - name: c0\n        image: "+p15+"\n", "      - {image: "+p15+", name: installer}\n", 1), want: "v1.0.15"},
		{name: "comment naming the plugin without a reference", body: m("# nccl-plugin-gpudirecttcpx-dev installs the NCCL plugin", "", p15), want: "v1.0.15"},
		{name: "older release in a template comment is ignored", body: m("{{/* was "+testPluginRef+"v1.0.14 */}}", "", p15), want: "v1.0.15"},
		{name: "commented release masks live pre-release", body: m("# "+p15, "", testPluginRef+"v1.0.15-rc1"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "pre-release only", body: m("", "", testPluginRef+"v1.0.15-rc1"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "rebuild suffix only", body: m("", "", testPluginRef+"v1.0.15-1"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "two-part version", body: m("", "", testPluginRef+"v1.0"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "four-part version", body: m("", "", testPluginRef+"v1.0.15.1"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "commented tag beside a digest-only live image", body: m("# "+p15, "", tcpxoPluginRepo+digest), wantCode: errors.ErrCodeInvalidRequest},
		{name: "commented pre-release is ignored", body: m("# "+testPluginRef+"v1.0.15-rc1", "", p15), want: "v1.0.15"},
		{name: "commented digest-only reference is ignored", body: m("# "+tcpxoPluginRepo+digest, "", p15), want: "v1.0.15"},
		{name: "only an inline-comment reference", body: m("", "", other+" # previous "+p15), wantCode: errors.ErrCodeNotFound},
		{name: "apostrophe before a comment naming the plugin", body: m("", "description: AICR's installer # was "+p15, p15), want: "v1.0.15"},
		{name: "quoted live reference with a trailing comment", body: m("", "", `"`+p15+`" # pinned`), want: "v1.0.15"},
		{name: "live reference with a trailing comment", body: m("", "", p15+" # pinned by AICR"), want: "v1.0.15"},
		{name: "same image name on another registry", body: m("", "", "example.invalid/nccl-plugin-gpudirecttcpx-dev:v1.0.15"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "lookalike repository", body: m("", "", "example.invalid/evil-nccl-plugin-gpudirecttcpx-dev:v1.0.15"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "only an annotation reference", body: m("", "previous-installer-image: "+p15, other), wantCode: errors.ErrCodeNotFound},
		{name: "annotation keyed image", body: m("", "image: "+p15, other), wantCode: errors.ErrCodeNotFound},
		{name: "image line only inside a template comment", body: m("{{/*\n  image: "+p15+"\n*/}}", "", other), wantCode: errors.ErrCodeNotFound},
		{name: "template action in the plugin image value", body: m("", "", "{{ .Registry }}/"+p15), wantCode: errors.ErrCodeInvalidRequest},
		{name: "escaped live image beside a stale annotation", body: m("", "note: "+p15, `"`+strings.Replace(testPluginRef, "-dev:", "-\\x64ev:", 1)+`v1.0.16"`), want: "v1.0.16"},
		{name: "live image plus an annotation of the same release", body: m("", "note: "+p15, p15), want: "v1.0.15"},
		{name: "only a commented reference", body: m("# "+p15, "", other), wantCode: errors.ErrCodeNotFound},
		{name: "no plugin image", body: m("", "", "ubuntu:26.04"), wantCode: errors.ErrCodeNotFound},
		{name: "truncated digest", body: m("", "", p15+"@sha256:4c9f"), wantCode: errors.ErrCodeInvalidRequest},
		{name: "uppercase digest", body: m("", "", p15+"@sha256:"+strings.Repeat("A", 64)), wantCode: errors.ErrCodeInvalidRequest},
		{name: "quoted value with a trailing space", body: m("", "", `"`+p15+` "`), wantCode: errors.ErrCodeInvalidRequest},
		{name: "not YAML", body: "image: [\n", wantCode: errors.ErrCodeInvalidRequest},
		{name: "trimming template comment joins the plugin image onto a comment", body: strings.Replace(m("", "", p15), "        image: ", "        # pin {{/* source */ -}}\n        image: ", 1), wantCode: errors.ErrCodeNotFound},
		{name: "template action inside a YAML comment", body: m("# {{ if .Values.installPlugin }}", "", p15), wantCode: errors.ErrCodeInvalidRequest},
		{name: "template action in a value", body: m("", "note: {{ .Values.x }}", p15), wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := tt.path
			if path == "" {
				path = writeTemp(t, "installer.yaml", tt.body)
			}
			got, err := pinnedTCPXOPlugin(path)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("pinnedTCPXOPlugin: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		_, err := pinnedTCPXOPlugin(filepath.Join(t.TempDir(), "absent.yaml"))
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
	})
}

func TestGatedPins(t *testing.T) {
	t.Parallel()

	pin := testDaemonRef + "@" + testDaemonDigest
	c := installerManifest
	live := c("", "", pin)
	want := map[string]string{testDaemonRef: testDaemonDigest}
	const nv = "nvcr.io/x:v1"
	branched := func(container string) string {
		return "apiVersion: apps/v1\nkind: DaemonSet\nmetadata:\n  name: d\nspec:\n  template:\n    spec:\n" +
			"      initContainers:\n      - name: c0\n        " + container + "\n"
	}
	tests := []struct {
		name     string
		files    []string
		shape    []string
		paths    []gatedManifest
		want     map[string]string
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{name: "real runtime manifest", paths: gatedPinFilesFromRepo(), want: want},
		{name: "unquoted", files: []string{live}, want: want},
		{name: "double-quoted", files: []string{c("", "", `"`+pin+`"`)}, want: want},
		{name: "single-quoted", files: []string{c("", "", `'`+pin+`'`)}, want: want},
		{name: "commented older pin plus live pin", files: []string{c("# image: "+testDaemonRef+"@"+testOtherDigest, "", pin)}, want: want},
		{name: "same pin on two containers", files: []string{c("", "", pin, pin)}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "exactly one line"},
		{name: "same pin in two files", files: []string{live, live}, want: want},
		{name: "valid pin only in a comment", files: []string{c("# image: "+pin, "", nv)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "no gated ref", files: []string{c("", "", nv)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "two different gated refs", files: []string{c("", "", pin, "us-docker.pkg.dev/gce-ai-infra/x/y:v1@"+testOtherDigest)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "gated ref without digest", files: []string{c("", "", testDaemonRef)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "pin plus an unpinned gated container", files: []string{c("", "", pin, testDaemonRef)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "pin plus an uppercase-hex container", files: []string{c("", "", pin, testDaemonRef+"@sha256:"+strings.Repeat("A", 64))}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "63-hex digest", files: []string{c("", "", testDaemonRef+"@sha256:"+strings.Repeat("a", 63))}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "uppercase-hex digest", files: []string{c("", "", testDaemonRef+"@sha256:"+strings.Repeat("A", 64))}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "sha512 digest", files: []string{c("", "", testDaemonRef+"@sha512:"+strings.Repeat("a", 128))}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "pin only inside a template comment", files: []string{c("{{/*\n      image: "+pin+"\n*/}}", "", nv)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "live pin plus an old pin in a template comment", files: []string{c("{{/* image: "+testDaemonRef+"@"+testOtherDigest+" */}}", "", pin)}, want: want},
		{name: "unmatched closing quote", files: []string{c("", "", pin+"'")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "unmatched opening quote", files: []string{c("", "", `"`+pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "mismatched quotes", files: []string{c("", "", `"`+pin+"'")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "trailing comment", files: []string{c("", "", pin+" # daemon")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "lookalike registry only", files: []string{c("", "", "us-docker.pkg.dev/gce-ai-infra-evil/x:v1@"+testDaemonDigest)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "pin plus an unpinned gated annotation", files: []string{c("", "note: "+testDaemonRef, pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "annotation image with an unmatched quote beside the live pin", files: []string{c("", "image: "+pin+"'", pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "pin only in an annotation", files: []string{c("", "image: "+pin, "example.invalid/other:v1")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "annotation pin beside an escaped container image", files: []string{c("", "image: "+pin, `"`+strings.Replace(pin, "-dev:", "-\\x64ev:", 1)+`"`)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "live pin beside an escaped container running another gated tag", files: []string{c("", "", pin, `"`+strings.Replace(strings.Replace(testDaemonRef, ":v1.0.21", ":v9.9.9", 1), "us-docker", "u\\x73-docker", 1)+`"`)}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "is not what a container runs"},
		{name: "container image set by a value with the pin as fallback", files: []string{c("# image: "+pin, "pin: "+pin, `{{ index .Values "kubeflow-trainer" "daemon" | default "`+pin+`" }}`)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "image chosen by a with branch, pin in else", files: []string{branched("{{- with .Values.daemon }}\n        image: " + nv + "\n        {{- else }}\n        image: " + pin + "\n        {{- end }}")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "image chosen by the chart version", files: []string{branched(`{{- if eq .Chart.Version "2.2.0" }}` + "\n        image: " + nv + "\n        {{- else }}\n        image: " + pin + "\n        {{- end }}")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "image inside a single-line branch", files: []string{branched("{{- if .Values.x }}image: " + nv + "{{ end }}\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "folded image scalar", files: []string{branched("image: >-\n          " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "templated folded image beside the pin", files: []string{branched("image: >-\n          {{ .Values.daemon }}\n      - name: c1\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "literal image scalar", files: []string{branched("image: |\n          " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "branch opener split across lines", files: []string{branched("{{- if\n          .Values.alt }}\n        image: " + nv + "\n        {{- else }}\n        image: " + pin + "\n        {{- end }}")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "branch opener with a tab", files: []string{branched("{{- if\t.Values.alt }}\n        image: " + nv + "\n        {{- else }}\n        image: " + pin + "\n        {{- end }}")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "branch opener with a paren", files: []string{branched(`{{- if(eq .Chart.Version "2.2.0") }}` + "\n        image: " + nv + "\n        {{- else }}\n        image: " + pin + "\n        {{- end }}")}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "end with no open branch", files: []string{branched("{{- end }}\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "branch left open", files: []string{branched("{{- with .Values.x }}\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "templated image on the next line beside the pin", files: []string{branched("image:\n          {{ .Values.daemon }}\n      - name: c1\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "tagged image value", files: []string{branched("image: !!str\n          {{ .Values.daemon }}\n      - name: c1\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "image value after a comment", files: []string{branched("image: # set below\n          {{ .Values.daemon }}\n      - name: c1\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest},
		{name: "image after a closed branch", files: []string{branched("{{- with .Values.env }}\n        env: {{ toYaml . }}\n        {{- end }}\n        image: " + pin)}, shape: []string{"with .Values.env", "{{toYaml .}}", "end"}, want: want},
		{name: "image after a closed branch, shape not reviewed", files: []string{branched("{{- with .Values.env }}\n        env: {{ toYaml . }}\n        {{- end }}\n        image: " + pin)}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "template shape changed"},
		{name: "pin after reviewed branches", files: []string{branched("{{- with .Values.env }}\n        env: []\n        {{- end }}\n        {{- if true }}\n        x: 1\n        {{- end }}\n        image: " + pin)}, shape: []string{"with .Values.env", "end", "if true", "end"}, want: want},
		{name: "pin inside a reviewed branch", files: []string{branched("{{- if true }}\n        image: " + pin + "\n        {{- end }}")}, shape: []string{"if true", "end"}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "text inside a template control node"},
		{name: "gated ref under another key inside a reviewed branch", files: []string{branched("image: " + pin + "\n        {{- if true }}\n        env: [{name: X, value: " + pin + "}]\n        {{- end }}")}, shape: []string{"if true", "end"}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "root-level template text"},
		{name: "pin pulled onto the previous line by a trim marker", files: []string{branched("env: {{ \"a\" -}}\n        image: " + pin)}, shape: []string{`{{"a"}}`}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "root-level template text"},
		{name: "pin after an action on its line", files: []string{branched("{{ \"\" }}image: " + pin)}, shape: []string{`{{""}}`}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "root-level template text"},
		{name: "image text inside a reviewed branch", files: []string{branched("{{- with .Values.x }}\n        image: " + nv + "\n        {{- end }}\n        image: " + pin)}, shape: []string{"with .Values.x", "end"}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "text inside a template control node"},
		{name: "action mentioning image", files: []string{branched("image: {{ .Values.image }}\n      - name: c1\n        image: " + pin)}, shape: []string{"{{.Values.image}}"}, wantCode: errors.ErrCodeInvalidRequest, wantMsg: "template action mentions image"},
		{name: "one ref at two digests across files", files: []string{live, c("", "", testDaemonRef+"@"+testOtherDigest)}, wantCode: errors.ErrCodeConflict},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			paths := tt.paths
			dir := t.TempDir()
			for i, body := range tt.files {
				p := filepath.Join(dir, string(rune('a'+i))+".yaml")
				writeFile(t, p, body)
				paths = append(paths, gatedManifest{path: p, shape: tt.shape})
			}
			got, err := gatedPins(paths)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if tt.wantMsg != "" {
					errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				}
				if got != nil {
					t.Errorf("got %v with an error, want nil", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("gatedPins: %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("render failure keeps its own code", func(t *testing.T) {
		t.Parallel()
		p := writeTemp(t, "runtime.yaml", installerManifest(`{{ template "nope" }}`, "", pin))
		_, err := gatedPins([]gatedManifest{{path: p, shape: []string{`{{template "nope"}}`}}})
		if code := errorstest.ReportedCode(err); code == "" || code == errors.ErrCodeInvalidRequest {
			t.Errorf("gatedPins on an unrenderable manifest = %v, want the renderer's own code", err)
		}
	})

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		got, err := gatedPins([]gatedManifest{{path: filepath.Join(t.TempDir(), "absent.yaml")}})
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		if got != nil {
			t.Errorf("got %v with an error, want nil", got)
		}
	})
}

func gatedPinFilesFromRepo() []gatedManifest {
	out := make([]gatedManifest, 0, len(gatedPinFiles))
	for _, f := range gatedPinFiles {
		out = append(out, gatedManifest{path: "../../" + f.path, shape: f.shape})
	}
	return out
}

func TestLoadTCPXOProfile(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		source   string
		release  string
		want     map[string]string
		wantCode errors.ErrorCode
	}{
		{
			name:    "exact release",
			source:  testProfileSource,
			release: "v1.0.15",
			want: map[string]string{
				"NCCLImage":     "nvcr.io/nvidia/pytorch:25.06-py3",
				"TrainingImage": "nvcr.io/nvidia/pytorch:25.06-py3",
				"DaemonImage":   testDaemonRef,
			},
		},
		{
			name:    "another release",
			source:  testProfileSource,
			release: "v1.0.17",
			want: map[string]string{
				"NCCLImage":     "nvcr.io/nvidia/pytorch:26.01-py3",
				"TrainingImage": "nvcr.io/nvidia/pytorch:25.08-py3",
				"DaemonImage":   "us-docker.pkg.dev/gce-ai-infra/gpudirect-tcpxo/tcpgpudmarxd-dev:v1.0.23",
			},
		},
		{name: "unmapped release has no fallback", source: testProfileSource, release: "v1.0.16", wantCode: errors.ErrCodeNotFound},
		{name: "rebuild suffix is not a key", source: testProfileSource, release: "v1.0.15-1", wantCode: errors.ErrCodeNotFound},
		{
			name:     "function call value",
			source:   strings.Replace(testProfileSource, "NCCLImage:     pytorchCUDA12Image,", "NCCLImage: image(),", 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "non-string literal",
			source:   strings.Replace(testProfileSource, "NCCLImage:     pytorchCUDA12Image,", "NCCLImage: 1,", 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "non-concatenation operator",
			source:   strings.Replace(testProfileSource, `tcpxoDaemonRepo + ":v1.0.21"`, `tcpxoDaemonRepo - ":v1.0.21"`, 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "unknown identifier",
			source:   strings.Replace(testProfileSource, "NCCLImage:     pytorchCUDA12Image,", "NCCLImage: otherImage,", 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "missing required field",
			source:   strings.Replace(testProfileSource, "\t\tTrainingImage: (pytorchCUDA12Image),\n", "", 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "empty required field",
			source:   strings.Replace(testProfileSource, "NCCLImage:     pytorchCUDA12Image,", `NCCLImage: "",`, 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "missing var",
			source:   strings.Replace(testProfileSource, "var tcpxoPluginProfiles", "var renamedProfiles", 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "var is not a map",
			source:   "package catalog\n\nvar tcpxoPluginProfiles = []string{\"v1.0.15\"}\n",
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "var is not a literal",
			source:   "package catalog\n\nvar tcpxoPluginProfiles = load()\n",
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "profile is not a literal",
			source:   "package catalog\n\nvar tcpxoPluginProfiles = map[string]P{\"v1.0.15\": p}\n",
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "constant cycle",
			source:   strings.Replace(testProfileSource, `pytorchCUDA12Image = "nvcr.io/nvidia/pytorch:25.06-py3"`, "pytorchCUDA12Image = loopImage\n\tloopImage = pytorchCUDA12Image", 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "var declared twice",
			source:   testProfileSource + "\nvar tcpxoPluginProfiles = map[string]TCPXOPluginProfile{}\n",
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "constant map key",
			source:   strings.Replace(testProfileSource, `"v1.0.15": {`, `MinimumTCPXOPluginVersion: {`, 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name:     "non-string map key",
			source:   strings.Replace(testProfileSource, `"v1.0.15": {`, `1015: {`, 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			name: "constant expansion past an image reference length",
			source: "package catalog\n\nconst (\n\ta = \"0123456789abcdef\"\n\tb = a + a + a + a + a + a + a + a + a + a + a + a + a + a + a + a\n" +
				"\tc = b + b + b + b + b + b + b + b + b + b + b + b + b + b + b + b\n)\n\n" +
				"var tcpxoPluginProfiles = map[string]P{\"v1.0.15\": {NCCLImage: c, TrainingImage: c, DaemonImage: c}}\n",
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{
			// Empty leaves never reach the length cap; without memoization
			// this is 16^7 evaluations per reference.
			name: "repeated empty constants evaluate once each",
			source: "package catalog\n\nconst (\n\th = \"\"\n" +
				"\tg = h + h + h + h + h + h + h + h + h + h + h + h + h + h + h + h\n" +
				"\tf = g + g + g + g + g + g + g + g + g + g + g + g + g + g + g + g\n" +
				"\te = f + f + f + f + f + f + f + f + f + f + f + f + f + f + f + f\n" +
				"\td = e + e + e + e + e + e + e + e + e + e + e + e + e + e + e + e\n" +
				"\tc = d + d + d + d + d + d + d + d + d + d + d + d + d + d + d + d\n" +
				"\tb = c + c + c + c + c + c + c + c + c + c + c + c + c + c + c + c\n" +
				"\ta = b + b + b + b + b + b + b + b + b + b + b + b + b + b + b + b + \"x\"\n)\n\n" +
				"var tcpxoPluginProfiles = map[string]P{\"v1.0.15\": {NCCLImage: a, TrainingImage: a, DaemonImage: a}}\n",
			release: "v1.0.15",
			want:    map[string]string{"NCCLImage": "x", "TrainingImage": "x", "DaemonImage": "x"},
		},
		{
			name:     "literal longer than an image reference",
			source:   strings.Replace(testProfileSource, `"nvcr.io/nvidia/pytorch:25.06-py3"`, `"`+strings.Repeat("x", maxImageRefLen+1)+`"`, 1),
			release:  "v1.0.15",
			wantCode: errors.ErrCodeInvalidRequest,
		},
		{name: "not Go", source: "package catalog\nvar = {", release: "v1.0.15", wantCode: errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			defer func() {
				if d := time.Since(start); d > 5*time.Second {
					t.Errorf("took %v", d)
				}
			}()
			got, err := loadTCPXOProfile(writeTemp(t, tcpxoSourceFile, tt.source), tt.release)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("loadTCPXOProfile: %v", err)
			}
			if !maps.Equal(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}

	t.Run("shape error names the file and the change", func(t *testing.T) {
		t.Parallel()
		path := writeTemp(t, tcpxoSourceFile, "package catalog\n")
		_, err := loadTCPXOProfile(path, "v1.0.15")
		errorstest.WantError(t, err, errors.ErrCodeInvalidRequest,
			"upstream TCPXO profile table in "+path+" changed shape: var tcpxoPluginProfiles not found")
	})

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()
		_, err := loadTCPXOProfile(filepath.Join(t.TempDir(), tcpxoSourceFile), "v1.0.15")
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
	})
}

func TestReadSourceRejectsOversizedFile(t *testing.T) {
	t.Parallel()
	_, err := readSource(writeTemp(t, "big", strings.Repeat("x", maxSourceBytes+1)))
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}

func TestReviewedShape(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		body    string
		want    []string
		wantErr string
	}{
		{name: "reviewed shape", body: "{{ with .X }}\na: 1\n{{ end }}\nimage: x:v1", want: []string{"with .X", "end"}},
		{name: "image text in a branch", body: "{{ if .X }}\nimage: a:v1\n{{ end }}", want: []string{"if .X", "end"}, wantErr: "text inside a template control node"},
		{name: "image text in else", body: "{{ with .X }}{{ else }}\nIMAGE: a:v1\n{{ end }}", want: []string{"with .X", "else", "end"}, wantErr: "text inside a template control node"},
		{name: "action mentions image", body: `{{ "image: a:v1" }}`, want: []string{`{{"image: a:v1"}}`}, wantErr: "template action mentions image"},
		{name: "pipeline mentions image", body: "{{ if .Values.image }}\na\n{{ end }}", want: []string{"if .Values.image", "end"}, wantErr: "template action mentions image"},
		{name: "action spliced into a key", body: `ima{{ "ge" }}: a:v1`, wantErr: "template shape changed"},
		{name: "added branch", body: "{{ if .X }}\na\n{{ end }}", wantErr: `r.yaml: template shape changed; check the change cannot alter which image a container runs, then set its shape in gatedPinFiles to: "if .X", "end"`},
		{name: "does not parse", body: "{{ end }}", wantErr: "parse manifest template"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := reviewedShape("r.yaml", []byte(tt.body), tt.want)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("reviewedShape: %v", err)
			}
		})
	}
}
