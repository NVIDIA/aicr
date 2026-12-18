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

package derive

import (
	"context"
	"slices"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

// TestNodewrightNamesFromRendered exercises the extraction on rendered
// documents.
func TestNodewrightNamesFromRendered(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content string
		want    []string
		wantErr bool
	}{
		{
			name:    "simple single-document manifest",
			content: "---\napiVersion: skyhook.nvidia.com/v1alpha1\nkind: Skyhook\nmetadata:\n  name: tuning\nspec:\n  runtimeRequired: true\n",
			want:    []string{"tuning"},
		},
		{
			name:    "renamed kind (nodewright-operator v0.18.0) is captured too",
			content: "---\napiVersion: nodewright.nvidia.com/v1alpha1\nkind: NodeWright\nmetadata:\n  name: tuning\n",
			want:    []string{"tuning"},
		},
		{
			name: "multi-document manifest — both names captured",
			content: "---\nkind: Skyhook\nmetadata:\n  name: first\n" +
				"---\nkind: Skyhook\nmetadata:\n  name: second\n",
			want: []string{"first", "second"},
		},
		{
			name: "mixed kinds — other documents ignored",
			content: "---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: my-cm\n" +
				"---\nkind: Skyhook\nmetadata:\n  name: tuning\n",
			want: []string{"tuning"},
		},
		{
			name:    "name under metadata.labels is not the CR's name",
			content: "metadata:\n  labels:\n    name: not-this\n  name: tuning\nkind: Skyhook\n",
			want:    []string{"tuning"},
		},
		{name: "name that is not a string", content: "kind: Skyhook\nmetadata:\n  name: [a, b]\n", wantErr: true},
		{name: "CR without a name", content: "kind: Skyhook\nmetadata:\n  namespace: skyhook\n", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := nodewrightNamesFromRendered([]byte(tc.content))
			if tc.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
				if got != nil {
					t.Errorf("names = %v with an error, want none: an unreadable CR must not read as no CR", got)
				}
				return
			}
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("nodewrightNamesFromRendered() = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestNodewrightCRNames_TuningGke is the regression test for the name of the
// CR in tuning-gke.yaml: it is "tuning", not the file's basename.
func TestNodewrightCRNames_TuningGke(t *testing.T) {
	t.Parallel()

	ref := recipe.ComponentRef{
		Name:          nodewrightCustomizationsComponent,
		Namespace:     "skyhook",
		ManifestFiles: []string{"components/nodewright-customizations/manifests/tuning-gke.yaml"},
	}
	got, err := NodewrightCRNames(context.Background(), nil, ref)
	if want := []string{"tuning"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("NodewrightCRNames(tuning-gke.yaml) = %v, %v; want %v (metadata.name is 'tuning', not the filename basename)", got, err, want)
	}
}

// TestNodewrightCRNames_RenderAware pins the value-aware behavior added
// for #1844: NodewrightCRNames renders each manifest with the component's
// effective values, so a CR gated off by those values drops out of the
// extracted set. The `enabled: false` override exercises the same value-gate
// mechanism the tuningEnabled=false gate will use on the single-package tuning
// manifests — the whole Skyhook CR is suppressed, and the check tolerates its
// absence rather than asserting a CR that was deliberately not rendered.
func TestNodewrightCRNames_RenderAware(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		manifests []string
		overrides map[string]any
		want      []string
	}{
		{
			name:      "tuning.yaml, default values → CR expected",
			manifests: []string{"components/nodewright-customizations/manifests/tuning.yaml"},
			overrides: nil,
			want:      []string{"tuning"},
		},
		{
			name:      "single-package tuning-generic.yaml, default values → CR expected",
			manifests: []string{"components/nodewright-customizations/manifests/tuning-generic.yaml"},
			overrides: nil,
			want:      []string{"tuning"},
		},
		{
			name:      "value gate suppresses the whole CR → nothing expected",
			manifests: []string{"components/nodewright-customizations/manifests/tuning-generic.yaml"},
			overrides: map[string]any{"enabled": false},
			want:      nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ref := recipe.ComponentRef{
				Name:          nodewrightCustomizationsComponent,
				Namespace:     "skyhook",
				ManifestFiles: tc.manifests,
				Overrides:     tc.overrides,
			}
			got, err := NodewrightCRNames(context.Background(), nil, ref)
			if err != nil {
				t.Fatalf("NodewrightCRNames() error = %v, want nil", err)
				return
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("NodewrightCRNames() = %v, want %v", got, tc.want)
				return
			}
		})
	}
}

// A manifest whose Nodewright CR cannot be read stops the derivation. If it
// produced no names instead, the check would take every CR as suppressed and
// pass without looking at the cluster.
func TestNodewrightCRNamesFailsOnAnUnreadableCR(t *testing.T) {
	ref := recipe.ComponentRef{Name: nodewrightCustomizationsComponent, Namespace: "skyhook", ManifestFiles: []string{tuningManifest}}
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	const nameless = "apiVersion: skyhook.nvidia.com/v1alpha1\nkind: Skyhook\nmetadata:\n  namespace: skyhook\n"
	dp := &replacingProvider{DataProvider: embedded, path: tuningManifest, content: nameless}
	got, err := NodewrightCRNames(t.Context(), dp, ref)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	if got != nil {
		t.Errorf("names = %v with an error, want none", got)
	}
}

// The bundler renders manifests with the chart version as deployed, defaulted
// when the ref pins none, so a CR named after .Chart.Version derives the name
// the deployed CR carries.
func TestNodewrightCRNamesUsesTheDeployedChartVersion(t *testing.T) {
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	content := "kind: Skyhook\nmetadata:\n  name: no-op-{{ .Chart.Version | default \"dev\" }}\n"
	dp := &replacingProvider{DataProvider: embedded, path: tuningManifest, content: content}
	tests := []struct {
		name    string
		version string
		source  string
		want    string
	}{
		{"no pinned version", "", "", "no-op-0.1.0"},
		{"leading v", "v1.2.3", "", "no-op-1.2.3"},
		{"OCI build metadata", "1.2.3_build.4", "oci://registry.test/charts", "no-op-1.2.3+build.4"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ref := recipe.ComponentRef{Name: nodewrightCustomizationsComponent, Namespace: "skyhook",
				Version: tt.version, Source: tt.source, ManifestFiles: []string{tuningManifest}}
			got, err := NodewrightCRNames(t.Context(), dp, ref)
			if err != nil || !slices.Equal(got, []string{tt.want}) {
				t.Errorf("NodewrightCRNames() = %v, %v; want [%s]", got, err, tt.want)
			}
		})
	}
}

// Helm deploys neither a chart's notes nor its partials, so a plain-text
// NOTES.txt does not fail derivation and a CR in a partial is not expected.
func TestNodewrightCRNamesSkipsHelmNotesAndPartials(t *testing.T) {
	const tuning = "components/nodewright-customizations/manifests/tuning-gke.yaml"
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	for name, tt := range map[string]struct{ path, content string }{
		"notes": {"components/nodewright-customizations/manifests/NOTES.txt",
			"Thank you for installing {{ .Chart.Name }}.\nRun kubectl get skyhooks to see the tuning.\n"},
		"partial": {"components/nodewright-customizations/manifests/_partial.yaml",
			"apiVersion: skyhook.nvidia.com/v1alpha1\nkind: Skyhook\nmetadata:\n  name: partial\n"},
	} {
		t.Run(name, func(t *testing.T) {
			dp := &addingProvider{DataProvider: embedded, files: map[string]string{tt.path: tt.content}}
			ref := recipe.ComponentRef{Name: nodewrightCustomizationsComponent, Namespace: "skyhook",
				ManifestFiles: []string{tuning, tt.path}}
			got, err := NodewrightCRNames(t.Context(), dp, ref)
			if want := []string{"tuning"}; err != nil || !slices.Equal(got, want) {
				t.Errorf("NodewrightCRNames() = %v, %v; want %v", got, err, want)
			}
		})
	}
}
