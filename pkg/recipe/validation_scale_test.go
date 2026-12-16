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
	"fmt"
	"io/fs"
	"reflect"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/serializer"
	"aicr.run/recipes"
	"gopkg.in/yaml.v3"
)

func TestMergeScalePhase(t *testing.T) {
	tests := []struct {
		name    string
		base    *ScalePhase
		overlay *ScalePhase
		want    *ScalePhase
	}{
		{"both nil", nil, nil, nil},
		{"base nil, overlay adds", nil, &ScalePhase{Checks: []string{"a"}}, &ScalePhase{Checks: []string{"a"}}},
		{"overlay nil inherits", &ScalePhase{Checks: []string{"a"}}, nil, &ScalePhase{Checks: []string{"a"}}},
		{"overlay empty clears", &ScalePhase{Checks: []string{"a"}}, &ScalePhase{Checks: []string{}}, &ScalePhase{Checks: []string{}}},
		{"overlay with nil checks inherits", &ScalePhase{Checks: []string{"a"}}, &ScalePhase{}, &ScalePhase{Checks: []string{"a"}}},
		{"union base first", &ScalePhase{Checks: []string{"a"}}, &ScalePhase{Checks: []string{"b"}}, &ScalePhase{Checks: []string{"a", "b"}}},
		{"union dedupes", &ScalePhase{Checks: []string{"a", "b"}}, &ScalePhase{Checks: []string{"b", "c"}}, &ScalePhase{Checks: []string{"a", "b", "c"}}},
		{"clear then re-add", &ScalePhase{Checks: []string{}}, &ScalePhase{Checks: []string{"c"}}, &ScalePhase{Checks: []string{"c"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := mergeScalePhase(tt.base, tt.overlay)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("mergeScalePhase() = %+v, want %+v", got, tt.want)
			}
		})
	}

	t.Run("a nil base does not alias the overlay", func(t *testing.T) {
		overlay := &ScalePhase{Checks: []string{"a"}}
		got := mergeScalePhase(nil, overlay)
		got.Checks[0] = "mutated"
		if overlay.Checks[0] != "a" {
			t.Errorf("overlay was mutated through the merge result: %v", overlay.Checks)
		}
	})
}

func TestCloneValidationConfigScale(t *testing.T) {
	src := &ValidationConfig{Scale: &ScalePhase{Checks: []string{"a"}}}
	got := cloneValidationConfig(src)
	got.Scale.Checks[0] = "mutated"
	if src.Scale.Checks[0] != "a" {
		t.Errorf("source scale checks mutated through clone: %v", src.Scale.Checks)
	}

	empty := cloneValidationConfig(&ValidationConfig{Scale: &ScalePhase{Checks: []string{}}})
	if empty.Scale == nil || empty.Scale.Checks == nil || len(empty.Scale.Checks) != 0 {
		t.Errorf("clone must keep an explicit empty list distinct from nil, got %+v", empty.Scale)
	}
	if nilChecks := cloneValidationConfig(&ValidationConfig{Scale: &ScalePhase{}}); nilChecks.Scale.Checks != nil {
		t.Errorf("clone must keep nil checks nil, got %v", nilChecks.Scale.Checks)
	}
}

func TestRecipeMetadataSpecMergeScaleInheritance(t *testing.T) {
	parent := &RecipeMetadataSpec{Validation: &ValidationConfig{Scale: &ScalePhase{Checks: []string{"a"}}}}

	t.Run("child without scale inherits", func(t *testing.T) {
		spec := RecipeMetadataSpec{}
		spec.Merge(parent)
		spec.Merge(&RecipeMetadataSpec{Validation: &ValidationConfig{Deployment: &ValidationPhase{Checks: []string{"x"}}}})
		if got := spec.Validation.Scale.Checks; !reflect.DeepEqual(got, []string{"a"}) {
			t.Errorf("inherited checks = %v, want [a]", got)
		}
	})

	t.Run("leaf checks [] opts out and a grandchild re-adds", func(t *testing.T) {
		spec := RecipeMetadataSpec{}
		spec.Merge(parent)
		spec.Merge(&RecipeMetadataSpec{Validation: &ValidationConfig{Scale: &ScalePhase{Checks: []string{}}}})
		if got := spec.Validation.Scale.Checks; got == nil || len(got) != 0 {
			t.Fatalf("opt-out checks = %v, want non-nil empty", got)
		}
		spec.Merge(&RecipeMetadataSpec{Validation: &ValidationConfig{Scale: &ScalePhase{Checks: []string{"c"}}}})
		if got := spec.Validation.Scale.Checks; !reflect.DeepEqual(got, []string{"c"}) {
			t.Errorf("re-added checks = %v, want [c]", got)
		}
	})

	t.Run("merging does not mutate the source overlay", func(t *testing.T) {
		spec := RecipeMetadataSpec{}
		spec.Merge(parent)
		spec.Merge(&RecipeMetadataSpec{Validation: &ValidationConfig{Scale: &ScalePhase{Checks: []string{"b"}}}})
		if !reflect.DeepEqual(parent.Validation.Scale.Checks, []string{"a"}) {
			t.Errorf("parent checks mutated: %v", parent.Validation.Scale.Checks)
		}
	})
}

const (
	scaleTestRegistry = providertest.EmptyRegistryYAML
	scaleTestBase     = "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: base\nspec:\n  componentRefs: []\n"
)

// scaleOverlay builds an eks overlay on scaleTestBase.
func scaleOverlay(name, validation string) []byte {
	return fmt.Appendf(nil, `kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: %s
spec:
  base: base
  criteria:
    service: eks
  componentRefs: []
%s`, name, validation)
}

func TestResolveRecipeScaleOptIn(t *testing.T) {
	base := []byte(scaleTestBase)
	tests := []struct {
		name       string
		validation string
		want       *ScalePhase
	}{
		{"no scale anywhere", "", nil},
		{"opt in", "  validation:\n    scale:\n      checks: [alpha, beta]\n", &ScalePhase{Checks: []string{"alpha", "beta"}}},
		{"leaf opt-out normalizes to nil", "  validation:\n    scale:\n      checks: []\n", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(ResetMetadataStoreForTesting)
			dp := newInMemoryProvider("scale-"+tt.name, map[string][]byte{
				"registry.yaml":      []byte(scaleTestRegistry),
				"overlays/base.yaml": base,
				"overlays/leaf.yaml": scaleOverlay("leaf", tt.validation),
			})
			store, err := LoadMetadataStoreFor(t.Context(), dp)
			if err != nil {
				t.Fatalf("LoadMetadataStoreFor: %v", err)
			}
			result, err := store.BuildRecipeResult(t.Context(), &Criteria{Service: "eks"})
			if err != nil {
				t.Fatalf("BuildRecipeResult: %v", err)
			}
			var got *ScalePhase
			if result.Validation != nil {
				got = result.Validation.Scale
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Validation.Scale = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestResolveRecipeScaleInheritedAndOptedOut(t *testing.T) {
	t.Cleanup(ResetMetadataStoreForTesting)
	dp := newInMemoryProvider("scale-chain", map[string][]byte{
		"registry.yaml":        []byte(scaleTestRegistry),
		"overlays/base.yaml":   []byte(scaleTestBase),
		"overlays/parent.yaml": scaleOverlay("parent", "  validation:\n    scale:\n      checks: [alpha]\n"),
		"overlays/child.yaml": []byte(`kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: child
spec:
  base: parent
  criteria:
    service: eks
    accelerator: h100
  componentRefs: []
`),
		"overlays/optout.yaml": []byte(`kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: optout
spec:
  base: parent
  criteria:
    service: eks
    accelerator: gb200
  componentRefs: []
  validation:
    scale:
      checks: []
`),
	})
	store, err := LoadMetadataStoreFor(t.Context(), dp)
	if err != nil {
		t.Fatalf("LoadMetadataStoreFor: %v", err)
	}

	inherited, err := store.BuildRecipeResult(t.Context(), &Criteria{Service: "eks", Accelerator: "h100"})
	if err != nil {
		t.Fatalf("BuildRecipeResult(h100): %v", err)
	}
	if got := inherited.Validation.Scale.Checks; !reflect.DeepEqual(got, []string{"alpha"}) {
		t.Errorf("inherited scale checks = %v, want [alpha]", got)
	}

	optedOut, err := store.BuildRecipeResult(t.Context(), &Criteria{Service: "eks", Accelerator: "gb200"})
	if err != nil {
		t.Fatalf("BuildRecipeResult(gb200): %v", err)
	}
	if optedOut.Validation != nil && optedOut.Validation.Scale != nil {
		t.Errorf("leaf opt-out left Validation.Scale = %+v, want nil", optedOut.Validation.Scale)
	}
	again, err := store.BuildRecipeResult(t.Context(), &Criteria{Service: "eks", Accelerator: "h100"})
	if err != nil || !reflect.DeepEqual(again.Validation.Scale.Checks, []string{"alpha"}) {
		t.Errorf("resolving the opted-out leaf leaked into the cached parent overlay: %v", err)
	}
}

// TestResolveRecipeRejectsScaleStructure pins the resolve-time structure
// check: each overlay loads cleanly, and only the merged result is invalid.
func TestResolveRecipeRejectsScaleStructure(t *testing.T) {
	child := []byte(`kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: child
spec:
  base: parent
  criteria:
    service: eks
    accelerator: h100
  componentRefs: []
  validation:
    scale:
      checks: [a]
`)
	tests := []struct {
		name     string
		overlays map[string][]byte
		criteria *Criteria
		want     string
	}{
		{
			name: "duplicate",
			overlays: map[string][]byte{
				"overlays/leaf.yaml": scaleOverlay("leaf", "  validation:\n    scale:\n      checks: [a, a]\n"),
			},
			criteria: &Criteria{Service: "eks"},
			want:     "more than once",
		},
		{
			name: "also deployment",
			overlays: map[string][]byte{
				"overlays/leaf.yaml": scaleOverlay("leaf",
					"  validation:\n    deployment:\n      checks: [a]\n    scale:\n      checks: [a]\n"),
			},
			criteria: &Criteria{Service: "eks"},
			want:     "also declared in validation.deployment",
		},
		{
			name: "deployment in parent, scale in child",
			overlays: map[string][]byte{
				"overlays/parent.yaml": scaleOverlay("parent", "  validation:\n    deployment:\n      checks: [a]\n"),
				"overlays/child.yaml":  child,
			},
			criteria: &Criteria{Service: "eks", Accelerator: "h100"},
			want:     "also declared in validation.deployment",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Cleanup(ResetMetadataStoreForTesting)
			files := map[string][]byte{
				"registry.yaml":      []byte(scaleTestRegistry),
				"overlays/base.yaml": []byte(scaleTestBase),
			}
			for k, v := range tt.overlays {
				files[k] = v
			}
			store, err := LoadMetadataStoreFor(t.Context(), newInMemoryProvider("scale-reject-"+tt.name, files))
			if err != nil {
				t.Fatalf("LoadMetadataStoreFor: %v", err)
			}
			_, err = store.BuildRecipeResult(t.Context(), tt.criteria)
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

func TestScaleFieldClosure(t *testing.T) {
	overlayDoc := func(apiVersion, body string) string {
		return "kind: RecipeMetadata\napiVersion: " + apiVersion + "\nmetadata:\n  name: leaf\nspec:\n  criteria:\n    service: eks\n  componentRefs: []\n  validation:\n    scale:\n" + body
	}
	resultDoc := func(apiVersion, body string) string {
		return "kind: RecipeResult\napiVersion: " + apiVersion + "\nmetadata: {}\ncriteria:\n  service: eks\ncomponentRefs: []\nvalidation:\n  scale:\n" + body
	}
	fields := map[string]string{
		"constraints":    "      constraints:\n        - name: K8s.server.version\n          value: \">= 1.30\"\n",
		"infrastructure": "      infrastructure: nccl-doctor\n",
		"timeout":        "      timeout: 10m\n",
		"nodeSelection":  "      nodeSelection:\n        maxNodes: 2\n",
		"bogus":          "      bogus: true\n",
		"null":           "      ~: true\n",
		"1":              "      1: true\n",
	}
	for field, body := range fields {
		t.Run("overlay v1beta1/"+field, func(t *testing.T) {
			t.Cleanup(ResetMetadataStoreForTesting)
			dp := newInMemoryProvider("closure-"+field, map[string][]byte{
				"overlays/base.yaml": []byte(scaleTestBase),
				"overlays/leaf.yaml": []byte(overlayDoc("aicr.run/v1beta1", "      checks: [alpha]\n"+body)),
			})
			_, err := LoadMetadataStoreFor(t.Context(), dp)
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, field)
		})
		t.Run("hydrated result yaml/"+field, func(t *testing.T) {
			_, err := DecodeRecipeResult([]byte(resultDoc("aicr.run/v1", "    checks: [alpha]\n"+strings.ReplaceAll(body, "\n      ", "\n    ")[2:])), serializer.FormatYAML)
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, field)
		})
	}

	t.Run("hydrated result json", func(t *testing.T) {
		doc := `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","metadata":{},"criteria":{"service":"eks"},"componentRefs":[],"validation":{"scale":{"checks":["alpha"],"timeout":"10m"}}}`
		_, err := DecodeRecipeResult([]byte(doc), serializer.FormatJSON)
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "timeout")
	})

	// Valid JSON that yaml.v3 cannot parse must not be refused by the guard.
	for _, tt := range []struct{ name, source, version, scale string }{
		{"spec extension field", `https://helm.ngc.nvidia.com/nvidia`, "v1", `,"spec":"extension"`},
		{"escaped slash", `https:\/\/helm.ngc.nvidia.com\/nvidia`, "v1", ``},
		{"surrogate pair escape", `https://helm.ngc.nvidia.com/nvidia`, `\ud83d\ude00`, ``},
		{"escaped checks", `https://helm.ngc.nvidia.com/nvidia`, "v1", `,"validation":{"scale":{"\u0063hecks":["al\/pha"]}}`},
		{"duplicate key", `https://helm.ngc.nvidia.com/nvidia`, "v1", `,"criteria":{"service":"eks"}`},
	} {
		t.Run("hydrated result json accepts "+tt.name, func(t *testing.T) {
			doc := `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","metadata":{"version":"` + tt.version + `"},"criteria":{"service":"eks"},` +
				`"componentRefs":[{"name":"gpu-operator","type":"Helm","source":"` + tt.source + `"}]` + tt.scale + `}`
			if _, err := DecodeRecipeResult([]byte(doc), serializer.FormatJSON); err != nil {
				t.Fatalf("DecodeRecipeResult() = %v, want nil", err)
			}
		})
	}

	t.Run("checks alone is accepted", func(t *testing.T) {
		t.Cleanup(ResetMetadataStoreForTesting)
		dp := newInMemoryProvider("closure-ok", map[string][]byte{
			"overlays/base.yaml": []byte(scaleTestBase),
			"overlays/leaf.yaml": []byte(overlayDoc("aicr.run/v1beta1", "      checks: [alpha]\n")),
		})
		if _, err := LoadMetadataStoreFor(t.Context(), dp); err != nil {
			t.Fatalf("LoadMetadataStoreFor: %v", err)
		}
		rec, err := DecodeRecipeResult([]byte(resultDoc("aicr.run/v1", "    checks: [alpha]\n")), serializer.FormatYAML)
		if err != nil {
			t.Fatalf("DecodeRecipeResult: %v", err)
		}
		if got := rec.Validation.Scale.Checks; !reflect.DeepEqual(got, []string{"alpha"}) {
			t.Errorf("decoded checks = %v, want [alpha]", got)
		}
	})

	// The lenient loader ignores an overlay's top-level validation key, so the
	// guard must inspect only spec.validation.scale. The scalar case fails if
	// the guard decodes the top-level key into a struct.
	for _, tt := range []struct{ name, top string }{
		{"scalar", "validation: extension\n"},
		{"scale timeout", "validation:\n  scale:\n    timeout: 5m\n"},
	} {
		t.Run("overlay ignores top-level validation "+tt.name, func(t *testing.T) {
			t.Cleanup(ResetMetadataStoreForTesting)
			dp := newInMemoryProvider("closure-top-"+tt.name, map[string][]byte{
				"overlays/base.yaml": []byte(scaleTestBase),
				"overlays/leaf.yaml": []byte(tt.top + overlayDoc("aicr.run/v1beta1", "      checks: [alpha]\n")),
			})
			if _, err := LoadMetadataStoreFor(t.Context(), dp); err != nil {
				t.Fatalf("LoadMetadataStoreFor: %v", err)
			}
		})
	}
}

func TestScaleFieldClosureProfileBearingStrict(t *testing.T) {
	t.Cleanup(ResetMetadataStoreForTesting)
	doc := func(body string) []byte {
		return []byte("kind: RecipeMetadata\napiVersion: aicr.run/v1beta2\nmetadata:\n  name: leaf\nspec:\n  criteria:\n    service: eks\n  componentRefs: []\n  profile:\n    name: gpuStack\n    default: a\n    values:\n      a: {}\n  validation:\n    scale:\n" + body)
	}
	dp := newInMemoryProvider("closure-strict-ok", map[string][]byte{"overlays/base.yaml": []byte(scaleTestBase), "overlays/leaf.yaml": doc("      checks: [alpha]\n")})
	if _, err := LoadMetadataStoreFor(t.Context(), dp); err != nil {
		t.Fatalf("a profile-bearing overlay carrying validation.scale.checks must load: %v", err)
	}

	ResetMetadataStoreForTesting()
	dp = newInMemoryProvider("closure-strict-bad", map[string][]byte{"overlays/base.yaml": []byte(scaleTestBase), "overlays/leaf.yaml": doc("      checks: [alpha]\n      timeout: 5m\n")})
	_, err := LoadMetadataStoreFor(t.Context(), dp)
	errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "timeout")
}

func TestValidateScaleStructure(t *testing.T) {
	tests := []struct {
		name string
		val  *ValidationConfig
		want string
	}{
		{"nil validation", nil, ""},
		{"valid", &ValidationConfig{Scale: &ScalePhase{Checks: []string{"a", "b"}}}, ""},
		{"empty name", &ValidationConfig{Scale: &ScalePhase{Checks: []string{""}}}, "non-empty check name"},
		{"whitespace name", &ValidationConfig{Scale: &ScalePhase{Checks: []string{" a"}}}, "non-empty check name"},
		{"duplicate", &ValidationConfig{Scale: &ScalePhase{Checks: []string{"a", "a"}}}, "more than once"},
		{"also in deployment", &ValidationConfig{
			Deployment: &ValidationPhase{Checks: []string{"a"}},
			Scale:      &ScalePhase{Checks: []string{"a"}},
		}, "also declared in validation.deployment"},
		{"also in readiness", &ValidationConfig{
			Readiness: &ValidationPhase{Checks: []string{"a"}},
			Scale:     &ScalePhase{Checks: []string{"a"}},
		}, "also declared in validation.readiness"},
		{"also in performance", &ValidationConfig{
			Performance: &ValidationPhase{Checks: []string{"a"}},
			Scale:       &ScalePhase{Checks: []string{"a"}},
		}, "also declared in validation.performance"},
		{"also in conformance", &ValidationConfig{
			Conformance: &ValidationPhase{Checks: []string{"a"}},
			Scale:       &ScalePhase{Checks: []string{"a"}},
		}, "also declared in validation.conformance"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RecipeResult{Validation: tt.val}
			err := r.validateScaleStructure()
			if tt.want == "" {
				if err != nil {
					t.Fatalf("validateScaleStructure() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

func TestPrepareAndValidateRejectsScaleDuplicate(t *testing.T) {
	r := &RecipeResult{
		APIVersion: RecipeResultAPIVersion,
		Validation: &ValidationConfig{Scale: &ScalePhase{Checks: []string{"a", "a"}}},
	}
	errorstest.WantError(t, r.PrepareAndValidate(), aicrerrors.ErrCodeInvalidRequest, "more than once")
}

func TestNormalizeScaleKeepsSourceUntouched(t *testing.T) {
	merged := &ValidationConfig{
		Deployment: &ValidationPhase{Checks: []string{"operator-health"}},
		Scale:      &ScalePhase{Checks: []string{}},
	}
	r := &RecipeResult{Validation: merged}
	r.normalizeScale()
	if r.Validation == nil || r.Validation.Scale != nil || r.Validation.Deployment == nil {
		t.Errorf("normalizeScale left Validation = %+v", r.Validation)
	}
	if merged.Scale == nil {
		t.Error("normalizeScale mutated the shared merged ValidationConfig")
	}
}

// TestNormalizeScaleDropsOtherwiseEmptyValidation pins that an opt-out that
// was the only validation content leaves no `validation: {}` behind, so the
// recipe serializes like one that never mentioned validation.
func TestNormalizeScaleDropsOtherwiseEmptyValidation(t *testing.T) {
	merged := &ValidationConfig{Scale: &ScalePhase{Checks: []string{}}}
	r := &RecipeResult{Validation: merged}
	r.normalizeScale()
	if r.Validation != nil {
		t.Errorf("normalizeScale left Validation = %+v, want nil", r.Validation)
	}
	if merged.Scale == nil {
		t.Error("normalizeScale mutated the shared merged ValidationConfig")
	}
}

// TestPrepareAndValidateNormalizesLoadedScaleOptOut pins that a loaded recipe
// carrying an empty scale opt-out serializes the same as one without scale.
func TestPrepareAndValidateNormalizesLoadedScaleOptOut(t *testing.T) {
	for _, scale := range []*ScalePhase{{Checks: []string{}}, {}} {
		r := &RecipeResult{
			Kind:       RecipeResultKind,
			APIVersion: RecipeResultAPIVersion,
			Validation: &ValidationConfig{Scale: scale},
		}
		if err := r.PrepareAndValidate(); err != nil {
			t.Fatalf("PrepareAndValidate: %v", err)
		}
		if r.Validation != nil {
			t.Errorf("PrepareAndValidate left Validation = %+v, want nil", r.Validation)
		}
	}
}

func TestScaleRecipeDigestInputs(t *testing.T) {
	marshal := func(v *ValidationConfig) string {
		out, err := serializer.MarshalYAMLDeterministic(&RecipeResult{Kind: RecipeResultKind, Validation: v})
		if err != nil {
			t.Fatalf("MarshalYAMLDeterministic: %v", err)
		}
		return string(out)
	}
	absent := marshal(&ValidationConfig{Deployment: &ValidationPhase{Checks: []string{"x"}}})
	if strings.Contains(absent, "scale") {
		t.Errorf("a recipe without scale serialized a scale key:\n%s", absent)
	}
	a := marshal(&ValidationConfig{Scale: &ScalePhase{Checks: []string{"a"}}})
	b := marshal(&ValidationConfig{Scale: &ScalePhase{Checks: []string{"b"}}})
	if a == b || a == absent {
		t.Error("scale checks must change the serialized recipe")
	}
	if again := marshal(&ValidationConfig{Scale: &ScalePhase{Checks: []string{"a"}}}); again != a {
		t.Error("serialization is not deterministic")
	}
}

// TestNoShippedRecipeDeclaresScaleYet guards the ADR-022 section 3 sequence:
// the reader for validation.scale ships before any overlay or mixin uses it.
// Delete it with the first scale opt-in (ADR-033 adoption step 5).
func TestNoShippedRecipeDeclaresScaleYet(t *testing.T) {
	for _, dir := range []string{"overlays", "mixins"} {
		entries, err := fs.ReadDir(recipes.FS, dir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", dir, err)
		}
		for _, e := range entries {
			data, err := fs.ReadFile(recipes.FS, dir+"/"+e.Name())
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			var doc struct {
				Spec struct {
					Validation struct {
						Scale yaml.Node `yaml:"scale"`
					} `yaml:"validation"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatalf("%s/%s: %v", dir, e.Name(), err)
			}
			if !doc.Spec.Validation.Scale.IsZero() {
				t.Errorf("%s/%s declares validation.scale before the reader has shipped", dir, e.Name())
			}
		}
	}
}
