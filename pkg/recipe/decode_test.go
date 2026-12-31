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

package recipe

import (
	"strings"
	"testing"

	"aicr.run/pkg/recipe/providertest"
)

// TestUnreadableCatalogDocument checks the verdict for each file, and that
// LoadMetadataStoreFor refuses a catalog with the file exactly when it is
// reported.
func TestUnreadableCatalogDocument(t *testing.T) {
	overlay := overlayDoc("other", "base", "gke")
	profile := strings.Replace(overlay, "v1beta1", "v1beta2", 1) +
		"  profile:\n    name: gpuStack\n    default: a\n    values:\n      a: {}\n"
	const (
		mixin     = "apiVersion: aicr.run/v1beta1\nkind: RecipeMixin\nmetadata:\n  name: other\nspec: {}\n"
		configMap = "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: other\n"
	)
	tests := []struct {
		name string
		path string
		data string
		want bool
	}{
		{"overlay", "overlays/other.yaml", overlay, false},
		{"overlay with a syntax error", "overlays/other.yaml", overlay + "  bad: [\n", true},
		{"overlay with a second document", "site/other.yaml", overlay + "---\n" + overlay, true},
		{"overlay with a repeated key", "overlays/other.yaml",
			overlay + "  componentRefs:\n    - name: a\n      source: b\n      source: c\n", true},
		{"overlay with an unknown field", "overlays/other.yaml", overlay + "  unknown: true\n", false},
		{"profile overlay", "overlays/other.yaml", profile, false},
		{"profile overlay with an unknown field", "overlays/other.yaml", profile + "  unknown: true\n", true},
		{"mixin", "mixins/other.yaml", mixin, false},
		{"mixin with a syntax error", "mixins/other.yaml", mixin + "bad: [\n", true},
		{"mixin with an unknown field", "mixins/other.yaml", mixin + "unknown: true\n", true},
		{"mixin with a second document", "mixins/other.yaml", mixin + "---\n" + mixin, true},
		{"another kind with a second document", "overlays/other.yaml", configMap + "---\n" + configMap, false},
		{"manifest template", "components/x/manifests/a.yaml", "{{- if .Values.on }}\n", false},
		{"list outside components", "site/list.yaml", "- a\n", true},
		{"chart template outside components", "chart/templates/a.yaml", "{{- if .Values.on }}\n", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := UnreadableCatalogDocument(tt.path, []byte(tt.data)); got != tt.want {
				t.Errorf("UnreadableCatalogDocument() = %v, want %v", got, tt.want)
			}
			dp := providertest.NewMap(map[string][]byte{
				"overlays/base.yaml": []byte(overlayDoc("base", "", "")),
				tt.path:              []byte(tt.data),
			})
			t.Cleanup(func() { EvictCachedStore(dp); EvictCachedCriteriaRegistry(dp) })
			if _, err := LoadMetadataStoreFor(t.Context(), dp); (err != nil) != tt.want {
				t.Errorf("LoadMetadataStoreFor() error = %v, want an error is %v", err, tt.want)
			}
		})
	}
}
