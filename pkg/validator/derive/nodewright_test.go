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

	"aicr.run/pkg/recipe"
)

// TestExtractNodewrightNamesFromManifest exercises the narrow manifest parser
// directly. The most important case is Codex's: tuning-gke.yaml's filename
// suggests "tuning-gke" but the actual metadata.name is "tuning".
func TestExtractNodewrightNamesFromManifest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		content []byte
		want    []string
	}{
		{
			name: "simple single-document manifest",
			content: []byte(`---
apiVersion: skyhook.nvidia.com/v1alpha1
kind: Skyhook
metadata:
  name: tuning
spec:
  runtimeRequired: true
`),
			want: []string{"tuning"},
		},
		{
			name: "renamed kind (nodewright-operator v0.18.0) is captured too",
			content: []byte(`---
apiVersion: nodewright.nvidia.com/v1alpha1
kind: NodeWright
metadata:
  name: tuning
spec:
  runtimeRequired: true
`),
			want: []string{"tuning"},
		},
		{
			name: "multi-document manifest — both Skyhook names captured",
			content: []byte(`---
apiVersion: skyhook.nvidia.com/v1alpha1
kind: Skyhook
metadata:
  name: first
---
apiVersion: skyhook.nvidia.com/v1alpha1
kind: Skyhook
metadata:
  name: second
`),
			want: []string{"first", "second"},
		},
		{
			name: "mixed kinds — non-Skyhook documents ignored",
			content: []byte(`---
apiVersion: v1
kind: ConfigMap
metadata:
  name: my-cm
---
apiVersion: skyhook.nvidia.com/v1alpha1
kind: Skyhook
metadata:
  name: tuning
`),
			want: []string{"tuning"},
		},
		{
			name: "Helm template preamble — not-valid-YAML lines do not break extraction",
			content: []byte(`{{- $cust := index .Values "nodewright-customizations" }}
{{- if ne (toString (index $cust "enabled")) "false" }}
---
apiVersion: skyhook.nvidia.com/v1alpha1
kind: Skyhook
metadata:
  annotations:
    "helm.sh/hook": post-install,post-upgrade
  labels:
    app.kubernetes.io/part-of: nodewright-operator
  name: tuning
  namespace: {{ .Release.Namespace }}
spec:
  runtimeRequired: true
  additionalTolerations:
    {{- if $cust.acceleratedTolerations }}
    {{- toYaml $cust.acceleratedTolerations | nindent 4 }}
    {{- end }}
{{- end }}
`),
			want: []string{"tuning"},
		},
		{
			name:    "empty content",
			content: []byte(""),
			want:    nil,
		},
		{
			name: "templated name — skipped (validator cannot evaluate Helm at validate time)",
			content: []byte(`---
apiVersion: skyhook.nvidia.com/v1alpha1
kind: Skyhook
metadata:
  name: {{ .Chart.Name }}
`),
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extractNodewrightNamesFromManifest(tc.content)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("extractNodewrightNamesFromManifest(...) = %v, want %v", got, tc.want)
				return
			}
		})
	}
}

// TestExtractNodewrightNamesFromManifest_TuningGke is the regression test for
// Codex's explicit ask: tuning-gke.yaml's metadata.name is "tuning", not
// "tuning-gke". A basename-derived heuristic would get this wrong.
func TestExtractNodewrightNamesFromManifest_TuningGke(t *testing.T) {
	t.Parallel()

	content, err := recipe.GetManifestContent("components/nodewright-customizations/manifests/tuning-gke.yaml")
	if err != nil {
		t.Fatalf("failed to load tuning-gke manifest: %v", err)
		return
	}

	got := extractNodewrightNamesFromManifest(content)
	want := []string{"tuning"}
	if !slices.Equal(got, want) {
		t.Fatalf("extractNodewrightNamesFromManifest(tuning-gke.yaml) = %v, want %v (metadata.name is 'tuning', not the filename basename)", got, want)
		return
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
