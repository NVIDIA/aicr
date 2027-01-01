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

package cli

import (
	"bytes"
	"context"
	stderrors "errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe/providertest"
)

const (
	kustomizeRef = "    type: Kustomize\n    source: https://github.com/example/op\n    path: deploy\n    tag: v1.0.0\n"
	manifestRef  = "    type: Helm\n    manifestFiles: [components/op/manifests/op.yaml]\n"
	missingRef   = "    type: Helm\n    manifestFiles: [components/op/manifests/missing.yaml]\n"
)

// chartRef returns the fields of a componentRef that deploys a chart from
// repository.
func chartRef(repository string) string {
	return "    type: Helm\n    source: " + repository + "\n    chart: op\n    version: 1.0.0\n"
}

// mirrorGapArgs returns the arguments that select a recipe whose only component,
// op, has the given componentRef fields, over a catalog with the given content
// of its manifest file.
func mirrorGapArgs(t *testing.T, ref, manifest string) []string {
	t.Helper()
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: op\n    displayName: Op\n    helm:\n      defaultNamespace: op-system\n"),
		"components/op/manifests/op.yaml": []byte(manifest),
	})
	recipeDir := providertest.WriteDir(t, map[string][]byte{"recipe.yaml": []byte(
		"apiVersion: aicr.run/v1\nkind: RecipeResult\ncomponentRefs:\n  - name: op\n    namespace: op-system\n" + ref)})
	return []string{"--recipe", filepath.Join(recipeDir, "recipe.yaml"), "--data", dir, "--external-only"}
}

// runMirrorList runs aicr mirror list with args and returns what it writes to
// stdout.
func runMirrorList(ctx context.Context, args ...string) (string, error) {
	var out bytes.Buffer
	root := newRootCmd()
	root.Writer = &out
	err := root.Run(ctx, append([]string{"aicr", "mirror", "list"}, args...))
	return out.String(), err
}

// captureMirrorNotices returns the notices aicr mirror list gives until t ends.
func captureMirrorNotices(t *testing.T) *[]deprecation.Notice {
	t.Helper()
	notices := &[]deprecation.Notice{}
	previous := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) { *notices = append(*notices, n) }
	t.Cleanup(func() { warnDeprecated = previous })
	return notices
}

// TestMirrorListAllowIncomplete checks, for each output format, which gaps fail
// the command at each setting of --allow-incomplete, and that a failed command
// writes no list.
func TestMirrorListAllowIncomplete(t *testing.T) {
	const complete = "apiVersion: v1\nkind: Pod\nspec:\n  containers:\n  - image: example.com/op/app:v1\n"
	tests := []struct {
		name       string
		args       []string
		wantMsg    string // of the error of a run that fails
		failsUnset bool
		wantNotice bool // with the flag not set
	}{
		{"no gap", mirrorGapArgs(t, manifestRef, complete), "", false, false},
		{"gap that is not enforced", mirrorGapArgs(t, kustomizeRef, ""), "images of the Kustomize source not listed", false, true},
		{"enforced gap", mirrorGapArgs(t, missingRef, ""), "manifest read failed", true, false},
	}
	for _, tt := range tests {
		for _, format := range mirror.SupportedFormats() {
			for _, flag := range []string{"", "--allow-incomplete", "--allow-incomplete=false"} {
				t.Run(strings.Join([]string{tt.name, format, flag}, "/"), func(t *testing.T) {
					notices := captureMirrorNotices(t)
					args := append(slices.Clone(tt.args), "--format", format)
					if flag != "" {
						args = append(args, flag)
					}
					wantFail := flag == "" && tt.failsUnset || flag == "--allow-incomplete=false" && tt.wantMsg != ""

					out, err := runMirrorList(t.Context(), args...)
					var want []deprecation.Notice
					if flag == "" && tt.wantNotice {
						want = []deprecation.Notice{incompleteListNotice}
					}
					if !slices.Equal(*notices, want) {
						t.Errorf("notices = %+v, want %+v", *notices, want)
					}
					file := filepath.Join(t.TempDir(), "list")
					_, fileErr := runMirrorList(t.Context(), append(args, "--output", file)...)
					_, statErr := os.Stat(file)
					if !wantFail {
						if err != nil || fileErr != nil || statErr != nil || out == "" {
							t.Errorf("stdout = %q, error = %v, with --output = %v, %v, want a list", out, err, fileErr, statErr)
						}
						return
					}
					for _, failed := range []error{err, fileErr} {
						for _, msg := range []string{tt.wantMsg, `component "op"`, "pass --allow-incomplete"} {
							errorstest.WantError(t, failed, errors.ErrCodeInvalidRequest, msg)
						}
					}
					if code := errors.ExitCodeFromError(err); code != 2 {
						t.Errorf("exit code = %d, want 2", code)
					}
					if out != "" || !stderrors.Is(statErr, fs.ErrNotExist) {
						t.Errorf("stdout = %q, stat of --output = %v, want neither written", out, statErr)
					}
				})
			}
		}
	}
}

// TestMirrorListChartThatDoesNotRender checks a chart whose repository refuses
// the connection. The render fails the same way with no helm on PATH.
func TestMirrorListChartThatDoesNotRender(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	notices := captureMirrorNotices(t)
	args := mirrorGapArgs(t, chartRef(server.URL), "")

	if out, err := runMirrorList(t.Context(), args...); err != nil || !strings.Contains(out, "helm template failed") {
		t.Errorf("stdout = %q, error = %v, want a list with the warning", out, err)
	}
	if len(*notices) != 1 {
		t.Errorf("notices = %+v, want one", *notices)
	}
	out, err := runMirrorList(t.Context(), append(args, "--allow-incomplete=false")...)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `component "op": helm template failed`)
	if out != "" {
		t.Errorf("stdout = %q, want none", out)
	}
}

func TestMirrorListAllowIncompleteRejectsSeparateValue(t *testing.T) {
	_, err := runMirrorList(t.Context(), "--allow-incomplete", "false")
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `unexpected argument "false"`)
}

// TestMirrorListStalledChartHost checks that --allow-incomplete does not accept
// a run that is canceled or times out while a chart repository does not answer.
func TestMirrorListStalledChartHost(t *testing.T) {
	helmtest.RequireBinary(t)
	tests := []struct {
		name   string
		cancel bool
		want   errors.ErrorCode
	}{
		{"canceled", true, errors.ErrCodeCanceled},
		{"timed out", false, errors.ErrCodeTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit := time.Minute
			if !tt.cancel {
				limit = time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), limit)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if tt.cancel {
					cancel()
				}
				<-r.Context().Done()
			}))
			t.Cleanup(server.Close)

			out, err := runMirrorList(ctx, append(mirrorGapArgs(t, chartRef(server.URL), ""), "--allow-incomplete")...)
			errorstest.WantReportedCode(t, err, tt.want)
			if out != "" {
				t.Errorf("stdout = %q, want none", out)
			}
		})
	}
}
