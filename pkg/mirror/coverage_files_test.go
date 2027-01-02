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

package mirror

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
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
	// mismatchReason is the reason CompareImages gives a pull by a tag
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
func renderedMirrorList(format Format, charts ...ChartRef) string {
	var b strings.Builder
	list := &MirrorList{Images: []string{"nats:2.10.21-alpine"}, Charts: charts}
	if err := Render(&b, list, format); err != nil {
		panic(err)
	}
	return b.String()
}

// workloadPods requests, in order, an image the list covers, one it lists
// only with a digest, and one it lacks.
var workloadPods = podList(pod("a", "nats:2.10.21-alpine", locked, missingRef))

func TestCompareFiles(t *testing.T) {
	initAndEphemeral := pod("ie", lockedPinned)
	initAndEphemeral.Spec.InitContainers = []corev1.Container{{Name: "init", Image: missingRef}}
	initAndEphemeral.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "example.com/op/debug:1"}}}

	tests := []struct {
		name      string
		mirror    string
		pods      []string
		want      []ImageCoverage
		wantEmpty []string // base names of the pods files holding no container
		wantCode  errors.ErrorCode
		wantMsg   string // empty when no error is expected
		exactMsg  bool   // wantMsg is the error's whole message, not a substring
	}{
		{
			name:   "images of several pods files are classified",
			mirror: mirrorYAML, pods: []string{workloadPods, podList(pod("b", "nats:2.10.21-alpine"))},
			want: []ImageCoverage{
				{Image: natsRef, Coverage: CoverageCovered},
				{Image: locked, Coverage: CoverageMismatch, Reason: mismatchReason},
				{Image: missingRef, Coverage: CoverageMissing},
			},
		},
		{
			name:   "init and ephemeral containers are compared",
			mirror: mirrorYAML, pods: []string{podList(initAndEphemeral)},
			want: []ImageCoverage{
				{Image: "example.com/op/debug:1", Coverage: CoverageMissing},
				{Image: lockedPinned, Coverage: CoverageCovered},
				{Image: missingRef, Coverage: CoverageMissing},
			},
		},
		{
			name:   "yaml mirror list export",
			mirror: renderedMirrorList(FormatYAML), pods: []string{podList(pod("a", "nats:2.10.21-alpine"))},
			want: []ImageCoverage{{Image: natsRef, Coverage: CoverageCovered}},
		},
		{
			name:   "json mirror list export",
			mirror: renderedMirrorList(FormatJSON), pods: []string{podList(pod("a", "nats:2.10.21-alpine"))},
			want: []ImageCoverage{{Image: natsRef, Coverage: CoverageCovered}},
		},
		{
			name:   "an input without containers among several is compared",
			mirror: mirrorYAML, pods: []string{emptyList, podList(pod("a", "nats:2.10.21-alpine"))},
			want:      []ImageCoverage{{Image: natsRef, Coverage: CoverageCovered}},
			wantEmpty: []string{"pods0.json"},
		},
		{
			name:   "every input without containers fails closed",
			mirror: mirrorYAML, pods: []string{emptyList, emptyList},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no pods file holds a container",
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
			mirror: renderedMirrorList(FormatZarf), pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, exactMsg: true,
			wantMsg: "mirror list is a zarf.dev/v1alpha1 document. Export it with --format yaml or json",
		},
		{
			name:   "hauler mirror list without charts",
			mirror: renderedMirrorList(FormatHauler), pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, exactMsg: true,
			wantMsg: "mirror list is a content.hauler.cattle.io/v1 document. Export it with --format yaml or json",
		},
		{
			name: "hauler mirror list with charts",
			mirror: renderedMirrorList(FormatHauler, ChartRef{Name: "gpu-operator",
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
			got, err := CompareFiles(t.Context(), filepath.Join(dir, "mirror.yaml"), pods)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				se, ok := stderrors.AsType[*errors.StructuredError](err)
				if tt.exactMsg && (!ok || se.Message != tt.wantMsg || se.Cause != nil) {
					t.Errorf("CompareFiles() error = %q, want exactly %q", err, tt.wantMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompareFiles() error = %v", err)
			}
			if !slices.Equal(got.Images, tt.want) {
				t.Errorf("CompareFiles() Images = %+v, want %+v", got.Images, tt.want)
			}
			var empty []string
			for _, p := range got.EmptyInputs {
				empty = append(empty, filepath.Base(p))
			}
			if !slices.Equal(empty, tt.wantEmpty) {
				t.Errorf("CompareFiles() EmptyInputs = %v, want %v", empty, tt.wantEmpty)
			}
		})
	}
}

func TestCompareFilesInputErrors(t *testing.T) {
	const (
		secretURL = "https://zuser:ZFAKESECRET@host.example/export"
		query     = "?token=ZFAKESECRET"
		withheld  = "(not shown because it can carry a credential)"
	)
	dir := providertest.WriteDir(t, map[string][]byte{"mirror.yaml": []byte(mirrorYAML), "pods.json": []byte(workloadPods),
		"bad.json" + query: []byte("images: []"), "dir" + query + "/pods.json": []byte(workloadPods)})
	mirrorList, pods := filepath.Join(dir, "mirror.yaml"), filepath.Join(dir, "pods.json")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now())
	defer cancelExpired()

	tests := []struct {
		name     string
		ctx      context.Context
		mirror   string
		pods     []string
		wantCode errors.ErrorCode
		wantMsg  string
	}{
		{"no inputs", t.Context(), "", nil, errors.ErrCodeInvalidRequest, "are required"},
		{"no pods", t.Context(), mirrorList, nil, errors.ErrCodeInvalidRequest, "are required"},
		{"missing mirror list", t.Context(), filepath.Join(dir, "absent.yaml"), []string{pods},
			errors.ErrCodeInvalidRequest, "read " + filepath.Join(dir, "absent.yaml")},
		{"missing pods file", t.Context(), mirrorList, []string{filepath.Join(dir, "absent.json")},
			errors.ErrCodeInvalidRequest, "read " + filepath.Join(dir, "absent.json")},
		{"pods path is a directory", t.Context(), mirrorList, []string{dir},
			errors.ErrCodeInvalidRequest, "read " + dir},
		{"read past its deadline", expired, mirrorList, []string{pods},
			errors.ErrCodeTimeout, "timed out reading " + mirrorList},
		{"read after a cancel", canceled, mirrorList, []string{pods},
			errors.ErrCodeCanceled, "canceled while reading " + mirrorList},
		{"missing file with a credential", t.Context(), secretURL, []string{pods},
			errors.ErrCodeInvalidRequest, "read " + withheld + ": no such file"},
		{"directory with a credential", t.Context(), mirrorList, []string{filepath.Join(dir, "dir"+query)},
			errors.ErrCodeInvalidRequest, "read " + withheld + ": is a directory"},
		{"malformed pods file with a credential", t.Context(), mirrorList, []string{filepath.Join(dir, "bad.json"+query)},
			errors.ErrCodeInvalidRequest, "read " + withheld + ": "},
		{"canceled read with a credential", canceled, secretURL, []string{pods},
			errors.ErrCodeCanceled, "canceled while reading " + withheld},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := CompareFiles(tt.ctx, tt.mirror, tt.pods)
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			if err != nil && strings.Contains(err.Error(), "ZFAKESECRET") {
				t.Errorf("CompareFiles() error %q holds the credential", err)
			}
		})
	}
}

func TestReadFileLimit(t *testing.T) {
	const secretName = "in.json?token=ZFAKESECRET"
	dir := providertest.WriteDir(t, map[string][]byte{"in.json": []byte("12345"), secretName: []byte("12345")})
	path := filepath.Join(dir, "in.json")
	tests := []struct {
		name    string
		path    string
		limit   int64
		wantMsg string // empty when no error is expected
	}{
		{name: "input at the limit is read", path: path, limit: 5},
		{name: "input over the limit", path: path, limit: 4, wantMsg: path + " exceeds 4 bytes"},
		{name: "input with a credential over the limit", path: filepath.Join(dir, secretName), limit: 4,
			wantMsg: "(not shown because it can carry a credential) exceeds 4 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readFile(t.Context(), tt.path, tt.limit)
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

func TestReadFilePipe(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err = w.WriteString("12345"); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	// The path a shell gives a command for <(kubectl get pods -o json).
	got, err := readFile(t.Context(), fmt.Sprintf("/dev/fd/%d", r.Fd()), 5)
	if err != nil || string(got) != "12345" {
		t.Errorf("readFile() = %q, %v, want %q", got, err, "12345")
	}
}
