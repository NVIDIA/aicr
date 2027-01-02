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
	stderrors "errors"
	"strings"
	"testing"

	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
)

// TestDiscover_Gaps checks which warnings are gaps, which of those are
// enforced, and that each gap names the component and keeps its cause.
func TestDiscover_Gaps(t *testing.T) {
	errCause := errors.New(errors.ErrCodeUnavailable, "the cause")
	chart := declaredHelmRef("oci://example.com/charts", "1.0.0")
	manifests := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeHelm, Namespace: "op-system",
		ManifestFiles: []string{renderedPath}}
	gated := chart
	gated.Overrides = map[string]any{"agent": map[string]any{"enabled": "maybe"}}
	kustomize := recipe.ComponentRef{Name: "op", Type: recipe.ComponentTypeKustomize,
		Source: "https://github.com/example/op", Path: "deploy", Tag: "v1.0.0"}
	type gap struct {
		msg      string
		enforced bool
		cause    error // nil when the test does not supply it
	}
	tests := []struct {
		name         string
		ref          recipe.ComponentRef
		file         string // images.yaml, absent when empty
		render       string
		renderErr    error
		manifest     string // of renderedPath, absent when empty
		failRead     string // path whose read fails with errCause
		wantGaps     []gap
		wantWarnings int // beside those of wantGaps
	}{
		{name: "complete", ref: chart, file: declaredFixture, render: defaultPod},
		{name: "chart that does not render", ref: chart, renderErr: errCause,
			wantGaps: []gap{{msg: "helm template failed", cause: errCause}}},
		{name: "chart that does not render, with templated images", ref: chart, file: templated(initcTemplate, ""), renderErr: errCause,
			wantGaps: []gap{{msg: "helm template failed", cause: errCause}, {msg: "declared images listed at their default references"}}},
		{name: "chart render that does not parse", ref: chart, render: "a: [\n",
			wantGaps: []gap{{msg: "image extraction failed"}}},
		{name: "driver tag the recipe does not determine", ref: chart, render: strings.Replace(testClusterPolicyYAML, "%s", "true", 1),
			wantGaps: []gap{{msg: "driver image nvcr.io/nvidia/driver:580.173.02 not listed"}}},
		{name: "template that does not resolve", ref: chart, file: templated(initcTemplate, ""), render: defaultPod,
			wantGaps: []gap{{msg: "declared image example.com/op/initc:1.0.0 listed at its default reference"}}},
		{name: "images.yaml that cannot be read", ref: chart, render: defaultPod, failRead: declaredPath,
			wantGaps: []gap{{msg: "declared images omitted", cause: errCause}}},
		{name: "chart version with no entry", ref: declaredHelmRef("oci://example.com/charts", "2.0.0"), file: declaredFixture,
			render: defaultPod, wantGaps: []gap{{msg: "declared images omitted"}}},
		{name: "charts entries on a component with no chart", ref: manifests, file: declaredFixture, manifest: defaultPod,
			wantGaps: []gap{{msg: "declared images omitted"}}},
		{name: "operator image with no entry", ref: manifests, file: manifestsFixture, manifest: defaultPod,
			wantGaps: []gap{{msg: "declared images omitted"}}},
		{name: "Kustomize source", ref: kustomize,
			wantGaps: []gap{{msg: "images of the Kustomize source not listed"}}},
		{name: "manifest that cannot be read", ref: manifests, failRead: renderedPath,
			wantGaps: []gap{{msg: "manifest read failed " + renderedPath, enforced: true, cause: errCause}}},
		{name: "manifest that is not there", ref: manifests,
			wantGaps: []gap{{msg: "manifest read failed " + renderedPath, enforced: true}}},
		{name: "manifest that does not parse", ref: manifests, manifest: "a: [\n",
			wantGaps: []gap{{msg: "manifest image extraction failed " + renderedPath}}},
		{name: "enabledBy that is not a bool", ref: gated, file: gatedFixture, render: defaultPod, wantWarnings: 1},
		{name: "manifest image that is not valid", ref: manifests, manifest: podManifest("image: Nvidia/App"), wantWarnings: 1},
		{name: "image fields the values make invalid", ref: manifests, wantWarnings: 1,
			manifest: "kind: Op\nspec:\n  image:\n    repository: '{{ .Values.op.repository }}'\n    tag: v1\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			previous := warnDeprecated
			warnDeprecated = func(deprecation.Notice) {}
			t.Cleanup(func() { warnDeprecated = previous })

			stored := &inMemoryDataProvider{files: map[string][]byte{}}
			for p, content := range map[string]string{declaredPath: tt.file, renderedPath: tt.manifest} {
				if content != "" {
					stored.files[p] = []byte(content)
				}
			}
			rec := &recipe.RecipeResult{APIVersion: recipe.RecipeResultAPIVersion, ComponentRefs: []recipe.ComponentRef{tt.ref}}
			rec.BindDataProvider(&inMemoryDataProvider{readFile: func(ctx context.Context, p string) ([]byte, error) {
				if p == tt.failRead {
					return nil, errCause
				}
				return stored.ReadFile(ctx, p)
			}})
			renderer := &helmtest.MockRenderer{Rendered: map[string][]byte{"op": []byte(tt.render)}}
			if tt.renderErr != nil {
				renderer.Errs = map[string]error{"op": tt.renderErr}
			}

			got, err := NewLister(WithHelmRenderer(renderer)).Discover(t.Context(), rec)
			if err != nil {
				t.Fatalf("Discover() error = %v", err)
			}
			ci := got.Components[0]
			if len(ci.Gaps) != len(tt.wantGaps) {
				t.Fatalf("gaps = %v, want %d", ci.Gaps, len(tt.wantGaps))
			}
			if want := len(tt.wantGaps) + tt.wantWarnings; len(ci.Warnings) != want {
				t.Errorf("warnings = %q, want %d", ci.Warnings, want)
			}
			for i, want := range tt.wantGaps {
				errorstest.WantError(t, ci.Gaps[i].Err, errors.ErrCodeInvalidRequest, `component "op": `+want.msg)
				if ci.Gaps[i].Enforced != want.enforced {
					t.Errorf("gap %d enforced = %t, want %t", i, ci.Gaps[i].Enforced, want.enforced)
				}
				if want.cause != nil && !stderrors.Is(ci.Gaps[i].Err, want.cause) {
					t.Errorf("gap %d = %v, want it to wrap %v", i, ci.Gaps[i].Err, want.cause)
				}
				if !strings.HasPrefix(ci.Warnings[i], want.msg) {
					t.Errorf("warning %d = %q, want it to start with %q", i, ci.Warnings[i], want.msg)
				}
			}
		})
	}
}
