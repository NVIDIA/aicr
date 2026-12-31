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
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

// scaleChecksField is the only key validation.scale accepts.
const scaleChecksField = "checks"

// scaleValidation is the validation block of a raw recipe document, reduced
// to the scale key set. K is the key type the decoder can represent (YAML
// keys may be null or non-string scalars) and V its raw value type: the keys
// are read without decoding the values.
type scaleValidation[K comparable, V any] struct {
	Scale map[K]V `json:"scale" yaml:"scale"`
}

// overlayScaleDocument and resultScaleDocument locate validation.scale in a
// RecipeMetadata (under spec) and a RecipeResult (at the top level). Each
// declares only its own path, so a key at the other kind's path, which the
// lenient loader ignores, is not parsed here either.
type overlayScaleDocument[K comparable, V any] struct {
	Spec *struct {
		Validation *scaleValidation[K, V] `json:"validation" yaml:"validation"`
	} `json:"spec" yaml:"spec"`
}

type resultScaleDocument[K comparable, V any] struct {
	Validation *scaleValidation[K, V] `json:"validation" yaml:"validation"`
}

// extraScaleKeys parses data with unmarshal and returns its validation.scale
// keys other than checks. A null key is reported as "null" and any other
// non-string key by its value, so neither passes as checks.
func extraScaleKeys[K comparable, V any](data []byte, unmarshal func([]byte, any) error, overlay bool) ([]string, error) {
	var scale map[K]V
	if overlay {
		var doc overlayScaleDocument[K, V]
		if err := unmarshal(data, &doc); err != nil {
			return nil, err
		}
		if doc.Spec != nil && doc.Spec.Validation != nil {
			scale = doc.Spec.Validation.Scale
		}
	} else {
		var doc resultScaleDocument[K, V]
		if err := unmarshal(data, &doc); err != nil {
			return nil, err
		}
		if doc.Validation != nil {
			scale = doc.Validation.Scale
		}
	}
	var extra []string
	for key := range scale {
		switch k := any(key).(type) {
		case string:
			if k != scaleChecksField {
				extra = append(extra, k)
			}
		case nil:
			extra = append(extra, "null")
		default:
			extra = append(extra, fmt.Sprint(k))
		}
	}
	return extra, nil
}

// rejectScaleExtraFields fails when the raw recipe document declares any
// validation.scale key other than checks. Profile-bearing documents are also
// decoded strictly, but the default track decodes leniently and would drop
// the key without error, so the closed field set is checked on the raw bytes
// for every track. The document is parsed with the decoder that matches its
// format: YAML 1.2 is not a superset of JSON in yaml.v3 (it rejects \/ and
// UTF-16 surrogate escapes), so a JSON document goes through encoding/json,
// the parser the artifact reader uses.
func rejectScaleExtraFields(data []byte, format serializer.Format, overlay bool, source string) error {
	var extra []string
	var parseErr error
	if format == serializer.FormatJSON {
		unmarshal := json.Unmarshal
		if !overlay {
			// json.Unmarshal fails on content after the first value, which a
			// legacy recipe may hold through v1.x.
			unmarshal = func(data []byte, v any) error {
				return json.NewDecoder(bytes.NewReader(data)).Decode(v)
			}
		}
		extra, parseErr = extraScaleKeys[string, json.RawMessage](data, unmarshal, overlay)
	} else {
		extra, parseErr = extraScaleKeys[any, yaml.Node](data, yaml.Unmarshal, overlay)
	}
	if parseErr != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("failed to inspect validation.scale in %s", source), parseErr)
	}
	if len(extra) == 0 {
		return nil
	}
	slices.Sort(extra)
	return errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("validation.scale accepts only %q; unsupported field(s) in %s: %s",
			scaleChecksField, source, strings.Join(extra, ", ")))
}

// normalizeScale drops an effectively empty scale phase so a recipe that
// opted out with `checks: []` resolves, serializes and digests the same as one
// that never mentioned scale, dropping validation altogether when nothing else
// is left in it. The merged spec keeps the empty list until here so a child
// overlay still sees the clear.
func (r *RecipeResult) normalizeScale() {
	if r.Validation == nil || r.Validation.Scale == nil || len(r.Validation.Scale.Checks) > 0 {
		return
	}
	v := *r.Validation
	v.Scale = nil
	if v == (ValidationConfig{}) {
		r.Validation = nil
		return
	}
	r.Validation = &v
}

// validateScaleStructure checks validation.scale.checks without a catalog:
// names are non-empty, trimmed and unique, and no name is also declared in
// another phase. Matching names to catalog entries needs the catalog and is
// done by the validator preflight.
func (r *RecipeResult) validateScaleStructure() error {
	if r == nil || r.Validation == nil || r.Validation.Scale == nil {
		return nil
	}
	other := map[string]string{}
	for phase, p := range map[string]*ValidationPhase{
		"readiness":   r.Validation.Readiness,
		"deployment":  r.Validation.Deployment,
		"performance": r.Validation.Performance,
		"conformance": r.Validation.Conformance,
	} {
		if p == nil {
			continue
		}
		for _, c := range p.Checks {
			other[c] = phase
		}
	}
	seen := make(map[string]bool, len(r.Validation.Scale.Checks))
	for i, name := range r.Validation.Scale.Checks {
		switch {
		case name == "" || strings.TrimSpace(name) != name:
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("validation.scale.checks[%d] must be a non-empty check name without surrounding whitespace", i))
		case seen[name]:
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("validation.scale.checks declares %q more than once", name))
		}
		seen[name] = true
		if phase, ok := other[name]; ok {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("validation.scale check %q is also declared in validation.%s; a check belongs to exactly one phase", name, phase))
		}
	}
	return nil
}
