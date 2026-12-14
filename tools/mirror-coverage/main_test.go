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
	stderrors "errors"
	"flag"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe/providertest"
)

const (
	digest     = "sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
	mirrorYAML = `images:
  - nats:2.10.21-alpine
  - example.com/op/locked:2.0@` + digest + `
components: []
`
	natsRef      = "docker.io/library/nats:2.10.21-alpine"
	locked       = "example.com/op/locked:2.0"
	lockedPinned = locked + "@" + digest
	missingRef   = "example.com/op/missing:2.0"
	emptyList    = `{"apiVersion": "v1", "kind": "List", "items": []}`
	// mismatchReason is the reason mirror.CompareImages gives a pull by a tag
	// listed only with a digest.
	mismatchReason = "listed with a digest, so whether the mirror serves the tag depends on the mirror tool"
)

// pod returns a Pod named name in namespace "ns" whose regular containers run
// images.
func pod(name string, images ...string) corev1.Pod {
	p := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
	}
	for i, img := range images {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "c" + strconv.Itoa(i), Image: img})
	}
	return p
}

// podList returns pods as a `kubectl get pods -o json` list.
func podList(pods ...corev1.Pod) string {
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": pods})
	if err != nil {
		panic(err)
	}
	return string(data)
}

// renderedMirrorList returns an `aicr mirror list --format format` export
// listing nats and charts.
func renderedMirrorList(format mirror.Format, charts ...mirror.ChartRef) string {
	var b strings.Builder
	list := &mirror.MirrorList{Images: []string{"nats:2.10.21-alpine"}, Charts: charts}
	if err := mirror.Render(&b, list, format); err != nil {
		panic(err)
	}
	return b.String()
}

// workloadPods requests, in order, an image the list covers, one it lists
// only with a digest, and one it lacks.
var workloadPods = podList(pod("a", "nats:2.10.21-alpine", locked, missingRef))

func TestRun(t *testing.T) {
	initAndEphemeral := pod("ie", lockedPinned)
	initAndEphemeral.Spec.InitContainers = []corev1.Container{{Name: "init", Image: missingRef}}
	initAndEphemeral.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "example.com/op/debug:1"}}}

	tests := []struct {
		name      string
		mirror    string
		pods      []string
		want      []mirror.ImageCoverage
		wantEmpty []string // base names of the pods files holding no container
		wantCode  errors.ErrorCode
		wantMsg   string // empty when no error is expected
		exactMsg  bool   // wantMsg is the error's whole message, not a substring
	}{
		{
			name:   "images of several pods files are classified",
			mirror: mirrorYAML, pods: []string{workloadPods, podList(pod("b", "nats:2.10.21-alpine"))},
			want: []mirror.ImageCoverage{
				{Image: natsRef, Coverage: mirror.CoverageCovered},
				{Image: locked, Coverage: mirror.CoverageMismatch, Reason: mismatchReason},
				{Image: missingRef, Coverage: mirror.CoverageMissing},
			},
		},
		{
			name:   "init and ephemeral containers are compared",
			mirror: mirrorYAML, pods: []string{podList(initAndEphemeral)},
			want: []mirror.ImageCoverage{
				{Image: "example.com/op/debug:1", Coverage: mirror.CoverageMissing},
				{Image: lockedPinned, Coverage: mirror.CoverageCovered},
				{Image: missingRef, Coverage: mirror.CoverageMissing},
			},
		},
		{
			name:   "yaml mirror list export",
			mirror: renderedMirrorList(mirror.FormatYAML), pods: []string{podList(pod("a", "nats:2.10.21-alpine"))},
			want: []mirror.ImageCoverage{{Image: natsRef, Coverage: mirror.CoverageCovered}},
		},
		{
			name:   "json mirror list export",
			mirror: renderedMirrorList(mirror.FormatJSON), pods: []string{podList(pod("a", "nats:2.10.21-alpine"))},
			want: []mirror.ImageCoverage{{Image: natsRef, Coverage: mirror.CoverageCovered}},
		},
		{
			name:   "an input without containers among several is compared",
			mirror: mirrorYAML, pods: []string{emptyList, podList(pod("a", "nats:2.10.21-alpine"))},
			want:      []mirror.ImageCoverage{{Image: natsRef, Coverage: mirror.CoverageCovered}},
			wantEmpty: []string{"pods0.json"},
		},
		{
			name:   "every input without containers fails closed",
			mirror: mirrorYAML, pods: []string{emptyList, emptyList},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no -pods input holds a container",
		},
		{
			name:   "list item that is not a Pod",
			mirror: mirrorYAML, pods: []string{`{"kind": "List", "items": [{"kind": "Deployment"}]}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `item 0 is a "Deployment", not a Pod`,
		},
		{
			name:   "single object instead of a list",
			mirror: mirrorYAML, pods: []string{`{"kind": "Pod"}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a list of pods",
		},
		{
			name:   "parse error names the file",
			mirror: mirrorYAML, pods: []string{workloadPods, "images: []"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "pods1.json",
		},
		{
			name:   "invalid requested image",
			mirror: mirrorYAML, pods: []string{podList(pod("a", "Bad:Ref:1"))},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `requested image "Bad:Ref:1"`,
		},
		{
			name:   "invalid mirror list image",
			mirror: "images: [\"Bad:Ref:1\"]\n", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `mirror list image "Bad:Ref:1"`,
		},
		{
			name:   "empty mirror list",
			mirror: "images: []\n", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "mirror list has no images", exactMsg: true,
		},
		{
			name:   "zarf mirror list",
			mirror: renderedMirrorList(mirror.FormatZarf), pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, exactMsg: true,
			wantMsg: "mirror list is a zarf.dev/v1alpha1 document. Export it with --format yaml or json",
		},
		{
			name:   "hauler mirror list without charts",
			mirror: renderedMirrorList(mirror.FormatHauler), pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, exactMsg: true,
			wantMsg: "mirror list is a content.hauler.cattle.io/v1 document. Export it with --format yaml or json",
		},
		{
			name: "hauler mirror list with charts",
			mirror: renderedMirrorList(mirror.FormatHauler, mirror.ChartRef{Name: "gpu-operator",
				Repository: "https://helm.ngc.nvidia.com/nvidia", Chart: "gpu-operator", Version: "v25.3.0"}),
			pods:     []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, exactMsg: true,
			wantMsg: "mirror list holds more than one document. Export it with --format yaml or json",
		},
		{
			name:   "pods export passed as the mirror list",
			mirror: workloadPods, pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "mirror list has no images", exactMsg: true,
		},
		{
			name: "mirror list whose every component warned",
			mirror: "images: []\ncomponents:\n  - component: gpu-operator\n    type: helm\n    images: []\n" +
				"    warnings: [\"helm template failed: boom\"]\n" +
				"  - component: network-operator\n    type: helm\n    images: []\n" +
				"    warnings: [\"helm template failed: bang\"]\n",
			pods:     []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, exactMsg: true,
			wantMsg: `mirror list has no images, and its discovery warned ` +
				`["gpu-operator: helm template failed: boom" "network-operator: helm template failed: bang"]`,
		},
		{
			name:   "malformed mirror list",
			mirror: "images: {", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse mirror list",
		},
		{
			name:   "mirror list followed by a malformed document",
			mirror: mirrorYAML + "---\nimages: {", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "more than one document",
		},
		{
			name:   "mirror list followed by another document",
			mirror: mirrorYAML + "---\nimages: [busybox]\n", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "more than one document",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{"mirror.yaml": []byte(tt.mirror)}
			var pods []string
			for i, p := range tt.pods {
				name := "pods" + strconv.Itoa(i) + ".json"
				files[name] = []byte(p)
				pods = append(pods, name)
			}
			dir := providertest.WriteDir(t, files)
			for i := range pods {
				pods[i] = filepath.Join(dir, pods[i])
			}
			got, err := run(t.Context(), options{mirrorList: filepath.Join(dir, "mirror.yaml"), pods: pods})
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				se, ok := stderrors.AsType[*errors.StructuredError](err)
				if tt.exactMsg && (!ok || se.Message != tt.wantMsg || se.Cause != nil) {
					t.Errorf("run() error = %q, want exactly %q", err, tt.wantMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !slices.Equal(got.images, tt.want) {
				t.Errorf("run() images = %+v, want %+v", got.images, tt.want)
			}
			var empty []string
			for _, p := range got.emptyInputs {
				empty = append(empty, filepath.Base(p))
			}
			if !slices.Equal(empty, tt.wantEmpty) {
				t.Errorf("run() emptyInputs = %v, want %v", empty, tt.wantEmpty)
			}
		})
	}
}

func TestRunInputErrors(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"mirror.yaml": []byte(mirrorYAML), "pods.json": []byte(workloadPods)})
	mirrorList, pods := filepath.Join(dir, "mirror.yaml"), filepath.Join(dir, "pods.json")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now())
	defer cancelExpired()

	tests := []struct {
		name     string
		ctx      context.Context
		opts     options
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{"no inputs", t.Context(), options{}, errors.ErrCodeInvalidRequest, "are required"},
		{"no pods", t.Context(), options{mirrorList: mirrorList}, errors.ErrCodeInvalidRequest, "are required"},
		{"missing mirror list", t.Context(), options{mirrorList: filepath.Join(dir, "absent.yaml"), pods: []string{pods}},
			errors.ErrCodeInvalidRequest, "read " + filepath.Join(dir, "absent.yaml")},
		{"missing pods file", t.Context(), options{mirrorList: mirrorList, pods: []string{filepath.Join(dir, "absent.json")}},
			errors.ErrCodeInvalidRequest, "read " + filepath.Join(dir, "absent.json")},
		{"pods path is a directory", t.Context(), options{mirrorList: mirrorList, pods: []string{dir}},
			errors.ErrCodeInvalidRequest, "read " + dir},
		{"read past its deadline", expired, options{mirrorList: mirrorList, pods: []string{pods}},
			errors.ErrCodeTimeout, "read " + mirrorList + " within 30s"},
		{"read after a cancel", canceled, options{mirrorList: mirrorList, pods: []string{pods}},
			errors.ErrCodeCanceled, "read " + mirrorList},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(tt.ctx, tt.opts)
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
		})
	}
}

func TestReadFileLimit(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"in.json": []byte("12345")})
	path := filepath.Join(dir, "in.json")
	tests := []struct {
		name    string
		limit   int64
		wantMsg string // empty when no error is expected
	}{
		{name: "input at the limit is read", limit: 5},
		{name: "input over the limit", limit: 4, wantMsg: path + " exceeds 4 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readFile(t.Context(), path, tt.limit)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil || string(got) != "12345" {
				t.Errorf("readFile() = %q, %v, want %q", got, err, "12345")
			}
		})
	}
}

// Log messages realMain writes.
const (
	msgWarned   = "mirror list discovery warned, so the component's images may print as missing"
	msgEmpty    = "input holds no container, so it adds nothing to the comparison"
	msgMismatch = "mirror list names the image only in another form"
	msgFailed   = "images not covered by the mirror list"
	msgPassed   = "no image is missing from the mirror list"
)

// logRecord is a log record a test expects, by its message and some of its
// attributes.
type logRecord struct {
	msg   string
	attrs map[string]string
}

func TestRealMain(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml": []byte(mirrorYAML),
		"mirror-warned.yaml": []byte(strings.Replace(mirrorYAML, "components: []",
			"components:\n  - component: gpu-operator\n    type: helm\n    images: []\n    warnings: [\"helm template failed\"]", 1)),
		"covered.json":  []byte(podList(pod("a", lockedPinned, "nats:2.10.21-alpine"))),
		"mismatch.json": []byte(podList(pod("a", locked))),
		"workload.json": []byte(workloadPods),
		"sorted.json":   []byte(podList(pod("a", locked, "example.com/op/aaa:1"))),
		"empty.json":    []byte(emptyList),
	})
	mirrorList := filepath.Join(dir, "mirror.yaml")
	pods := func(name string) []string {
		return []string{"-mirror-list", mirrorList, "-pods", filepath.Join(dir, name)}
	}

	mismatchLine := "mismatch\t" + locked + "\t" + mismatchReason + "\n"
	mismatchLog := logRecord{msgMismatch, map[string]string{"image": locked, "reason": mismatchReason}}
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantLogs   []logRecord
		noLogs     []string // messages that must not be logged
	}{
		{
			name: "every image covered", args: pods("covered.json"), wantCode: exitCovered,
			wantLogs: []logRecord{{msgPassed, map[string]string{"mismatch": "0"}}},
			noLogs:   []string{msgMismatch, msgWarned, msgEmpty},
		},
		{
			name: "strict passes when every image is covered", args: append(pods("covered.json"), "-strict"),
			wantCode: exitCovered,
		},
		{
			name: "a mismatch is printed and logged without failing", args: pods("mismatch.json"),
			wantCode: exitCovered, wantStdout: mismatchLine,
			wantLogs: []logRecord{mismatchLog, {msgPassed, map[string]string{"mismatch": "1"}}},
		},
		{
			name: "strict fails on a mismatch", args: append(pods("mismatch.json"), "-strict"),
			wantCode: exitUncovered, wantStdout: mismatchLine,
			wantLogs: []logRecord{mismatchLog,
				{msgFailed, map[string]string{"missing": "0", "mismatch": "1", "strict": "true"}}},
		},
		{
			name: "a missing image fails, and lines sort by outcome", args: pods("workload.json"),
			wantCode: exitUncovered, wantStdout: mismatchLine + "missing\t" + missingRef + "\n",
			wantLogs: []logRecord{{msgFailed, map[string]string{"missing": "1", "mismatch": "1", "strict": "false"}}},
		},
		{
			name: "mismatch lines sort before missing ones whatever the images", args: pods("sorted.json"),
			wantCode: exitUncovered, wantStdout: mismatchLine + "missing\texample.com/op/aaa:1\n",
		},
		{
			name:     "mirror list discovery warnings are logged",
			args:     []string{"-mirror-list", filepath.Join(dir, "mirror-warned.yaml"), "-pods", filepath.Join(dir, "covered.json")},
			wantCode: exitCovered,
			wantLogs: []logRecord{{msgWarned, map[string]string{"component": "gpu-operator", "warning": "helm template failed"}}},
		},
		{
			name:     "an empty input among several is logged",
			args:     append(pods("covered.json"), "-pods", filepath.Join(dir, "empty.json")),
			wantCode: exitCovered,
			wantLogs: []logRecord{{msgEmpty, map[string]string{"pods": filepath.Join(dir, "empty.json")}}},
		},
		{name: "help", args: []string{"-h"}, wantCode: exitCovered},
		{name: "positional argument", args: append(pods("covered.json"), "b.json"), wantCode: exitError},
		{name: "unreadable input", args: pods("absent.json"), wantCode: exitError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
			var stdout strings.Builder
			if got := realMain(tt.args, &stdout); got != tt.wantCode {
				t.Errorf("realMain() = %d, want %d", got, tt.wantCode)
			}
			if stdout.String() != tt.wantStdout {
				t.Errorf("realMain() stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			for _, want := range tt.wantLogs {
				wantAttrs(t, loggingtest.FindRecord(t, logs.Bytes(), want.msg), want.attrs)
			}
			for _, msg := range tt.noLogs {
				if strings.Contains(logs.String(), `"msg":`+strconv.Quote(msg)) {
					t.Errorf("realMain() logged %q; logs:\n%s", msg, logs)
				}
			}
		})
	}
	t.Run("failed write to stdout", func(t *testing.T) {
		logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
		if got := realMain(pods("workload.json"), failingWriter{}); got != exitError {
			t.Errorf("realMain() = %d, want %d", got, exitError)
		}
		// Exit 2 also covers input errors, so the log must show the failed write.
		wantAttrs(t, loggingtest.FindRecord(t, logs.Bytes(), "write images"), map[string]string{"error": "write failed"})
	})
}

// wantAttrs fails t unless rec carries each of attrs with its value.
func wantAttrs(t *testing.T, rec map[string]any, attrs map[string]string) {
	t.Helper()
	for k, want := range attrs {
		got, ok := rec[k]
		if !ok {
			t.Errorf("%q record has no %q attribute; record = %v", rec["msg"], k, rec)
			continue
		}
		if fmt.Sprint(got) != want {
			t.Errorf("%q record %q = %v, want %q", rec["msg"], k, got, want)
		}
	}
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, stderrors.New("write failed")
}

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    options
		wantMsg string // empty when no error is expected
	}{
		{
			name: "every flag",
			args: []string{"-mirror-list", "m.json", "-pods", "a.json", "-pods", "b.json", "-strict"},
			want: options{mirrorList: "m.json", pods: []string{"a.json", "b.json"}, strict: true},
		},
		{
			name: "not strict by default",
			args: []string{"-mirror-list", "m.json", "-pods", "a.json"},
			want: options{mirrorList: "m.json", pods: []string{"a.json"}},
		},
		{
			name:    "glob expanded after one -pods",
			args:    []string{"-mirror-list", "m.json", "-pods", "a.json", "b.json", "-strict"},
			wantMsg: `unexpected argument "b.json"`,
		},
		{name: "unknown flag", args: []string{"-nope"}, wantMsg: "parse flags"},
		{
			name:    "repeated mirror list",
			args:    []string{"-mirror-list", "a.json", "-mirror-list", "b.json", "-pods", "x.json"},
			wantMsg: "-mirror-list is set more than once",
		},
		{
			name:    "empty mirror list before another",
			args:    []string{"-mirror-list=", "-mirror-list=m.json", "-pods=x.json"},
			wantMsg: "-mirror-list is empty",
		},
		{
			name:    "empty pods",
			args:    []string{"-mirror-list", "m.json", "-pods", ""},
			wantMsg: "-pods is empty",
		},
	}
	t.Run("help", func(t *testing.T) {
		if _, err := parseFlags([]string{"-h"}); !stderrors.Is(err, flag.ErrHelp) {
			t.Errorf("parseFlags(-h) error = %v, want flag.ErrHelp", err)
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFlags(tt.args)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("parseFlags() error = %v", err)
			}
			if got.mirrorList != tt.want.mirrorList || !slices.Equal(got.pods, tt.want.pods) || got.strict != tt.want.strict {
				t.Errorf("parseFlags() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
