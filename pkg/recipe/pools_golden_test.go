// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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
	stderrors "errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"aicr.run/pkg/manifest"
	"gopkg.in/yaml.v3"
)

// TestPoolGenerationGolden keeps reviewable native output in sync with the
// actual catalog/criteria path. It follows AICR_UPDATE_GOLDEN conventions.
func TestPoolGenerationGolden(t *testing.T) {
	c, p := poolTestRequest(t)
	r := buildTestPools(t, NewBuilder(), c, p)
	for _, name := range []string{"gpu-operator", "network-operator", "rdma-modules", "sriov-ib-networks"} {
		ref := r.GetComponentRef(name)
		values, err := r.GetValuesForComponentWithContext(t.Context(), name)
		if err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		output.WriteString("# Generated from ../aicr-config.yaml; do not edit.\n# Regenerate: AICR_UPDATE_GOLDEN=1 go test ./pkg/recipe -run '^TestPoolGenerationGolden$'\n# Generation fixture only; deployment and runtime sharing are unqualified.\n")
		for _, file := range ref.ManifestFiles {
			raw, readErr := defaultEmbeddedProvider.ReadFile(t.Context(), file)
			if readErr != nil {
				t.Fatal(readErr)
			}
			rendered, renderErr := manifest.Render(raw, poolManifestInput(*ref, values))
			if renderErr != nil {
				t.Fatal(renderErr)
			}
			decoder := yaml.NewDecoder(bytes.NewReader(rendered))
			for {
				var object map[string]any
				decodeErr := decoder.Decode(&object)
				if stderrors.Is(decodeErr, io.EOF) {
					break
				}
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				if len(object) == 0 {
					continue
				}
				data, marshalErr := yaml.Marshal(object)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				output.WriteString("---\n")
				output.Write(data)
			}
		}
		file := filepath.Join("../../examples/nvke-multi-pool/generated", name+".yaml")
		if os.Getenv("AICR_UPDATE_GOLDEN") == "1" {
			if mkdirErr := os.MkdirAll(filepath.Dir(file), 0750); mkdirErr != nil {
				t.Fatal(mkdirErr)
			}
			if writeErr := os.WriteFile(file, output.Bytes(), 0600); writeErr != nil {
				t.Fatal(writeErr)
			}
		}
		expected, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(expected, output.Bytes()) {
			t.Fatalf("%s differs; regenerate deliberately with AICR_UPDATE_GOLDEN=1", file)
		}
	}
}
