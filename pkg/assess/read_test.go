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

package assess

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestReadAssessmentRoundTrip(t *testing.T) {
	list, res, scans := scanSetup(t)
	want, err := newTestAssessor(fakeDiscoverer{list: list}, res, WithScans(scans...)).Assess(context.Background(), gb300Recipe())
	if err != nil {
		t.Fatalf("Assess: %v", err)
	}
	jsonDoc, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal JSON: %v", err)
	}
	yamlDoc, err := yaml.Marshal(want)
	if err != nil {
		t.Fatalf("marshal YAML: %v", err)
	}
	// omitempty writes an empty list as an absent one, so the document, not
	// the Go value, is what must survive.
	tests := []struct {
		name    string
		doc     []byte
		marshal func(any) ([]byte, error)
	}{
		{"json", jsonDoc, json.Marshal},
		{"yaml", yamlDoc, yaml.Marshal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadAssessment("inventory."+tt.name, bytes.NewReader(tt.doc))
			if err != nil {
				t.Fatalf("ReadAssessment: %v", err)
			}
			if !got.ResolvedAt.Equal(want.ResolvedAt) || len(got.Images) != len(want.Images) {
				t.Errorf("read %d images resolved at %v, want %d at %v",
					len(got.Images), got.ResolvedAt, len(want.Images), want.ResolvedAt)
			}
			again, err := tt.marshal(got)
			if err != nil {
				t.Fatalf("marshal again: %v", err)
			}
			if !bytes.Equal(again, tt.doc) {
				t.Errorf("read back\n%s\nwant\n%s", again, tt.doc)
			}
		})
	}
}

// The header is checked before anything else is decoded (ADR-022 §8), and
// every refusal names what it read and what it accepts.
func TestReadAssessmentRejects(t *testing.T) {
	tests := []struct {
		name  string
		doc   string
		limit int64
		want  string
	}{
		{"empty apiVersion", `{"kind": "ImageAssessment", "images": "not decoded"}`, 0,
			`apiVersion "" (want "aicr.run/v1beta1")`},
		{"retired apiVersion", `{"apiVersion": "aicr.run/v1alpha3", "kind": "ImageAssessment"}`, 0,
			`apiVersion "aicr.run/v1alpha3"`},
		{"wrong kind", "apiVersion: aicr.run/v1beta1\nkind: ArtifactInventory\n", 0,
			`kind "ArtifactInventory" (want "ImageAssessment")`},
		{"empty kind", `{"apiVersion": "aicr.run/v1beta1"}`, 0, `kind ""`},
		{"unknown JSON field", `{"apiVersion": "aicr.run/v1beta1", "kind": "ImageAssessment", "imagez": []}`, 0, "imagez"},
		{"unknown YAML field", "apiVersion: aicr.run/v1beta1\nkind: ImageAssessment\nimagez: []\n", 0, "imagez"},
		{"two YAML documents", "apiVersion: aicr.run/v1beta1\nkind: ImageAssessment\n---\nkind: x\n", 0, "one document"},
		{"malformed second YAML document", "apiVersion: aicr.run/v1beta1\nkind: ImageAssessment\n---\nkind: [\n", 0, "one document"},
		{"two JSON documents", `{"apiVersion": "aicr.run/v1beta1", "kind": "ImageAssessment"} {}`, 0, "one document"},
		{"malformed trailing JSON", `{"apiVersion": "aicr.run/v1beta1", "kind": "ImageAssessment"} ]`, 0, "one document"},
		{"not a document", "{", 0, "decode"},
		{"empty input", "", 0, "decode assessment"},
		{"too large", `{"apiVersion": "aicr.run/v1beta1", "kind": "ImageAssessment"}`, 16, "exceeds 16 bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limit := tt.limit
			if limit == 0 {
				limit = 1 << 20
			}
			got, err := readAssessment("inventory.json", strings.NewReader(tt.doc), limit)
			if got != nil {
				t.Errorf("read %+v, want nothing", got)
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}
