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

package constraints

import (
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/snapshotter"
)

// A collapsed label key is present on the cluster but summarized, so it has no
// data entry. Reading it as NotFound would be graceful exclusion (fail open);
// scalar constraints on it must fail closed instead (issue #3253).
func TestEvaluate_CollapsedTopologyLabelFailsClosed(t *testing.T) {
	t.Parallel()

	collapsedItem := func(key string) measurement.ItemEntry {
		return measurement.ItemEntry{
			Context: map[string]string{"key": key},
			Data: map[string]measurement.Reading{
				"collapsed":           measurement.Bool(true),
				"node-count":          measurement.Int(300),
				"distinct-values":     measurement.Int(300),
				"min-nodes-per-value": measurement.Int(1),
				"max-nodes-per-value": measurement.Int(1),
			},
		}
	}
	plainItem := measurement.ItemEntry{
		Context: map[string]string{"key": "kubernetes.io/os", "value": "linux"},
		Data: map[string]measurement.Reading{
			"node-count": measurement.Int(300),
			"node-list":  measurement.Str("n1"),
			"truncated":  measurement.Bool(false),
		},
	}
	snap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{{
			Type: measurement.TypeNodeTopology,
			Subtypes: []measurement.Subtype{{
				Name: "label",
				Data: map[string]measurement.Reading{
					"kubernetes.io/os":              measurement.Str("linux|n1"),
					"kubernetes.io/hostname.custom": measurement.Str("keep|n1"),
				},
				Items: []measurement.ItemEntry{
					collapsedItem("kubernetes.io/hostname"),
					plainItem,
				},
			}},
		}},
	}

	for _, name := range []string{
		"NodeTopology.label.kubernetes.io/hostname",
		"NodeTopology.label[key=kubernetes.io/hostname].node-count",
		"NodeTopology.label[0].node-count",
		"NodeTopology.label.kubernetes.io/hostname.gpu-0001",
	} {
		res := Evaluate(recipe.Constraint{Name: name, Value: "node-0001"}, snap)
		if res.Error == nil {
			t.Errorf("%s: error = nil, want fail-closed (passed=%v)", name, res.Passed)
			continue
		}
		if code := errorstest.ReportedCode(res.Error); code != errors.ErrCodeInvalidRequest {
			t.Errorf("%s: error code = %v, want %s", name, code, errors.ErrCodeInvalidRequest)
		}
	}

	// A key that is genuinely absent stays NotFound (graceful exclusion).
	res := Evaluate(recipe.Constraint{Name: "NodeTopology.label.absent/key", Value: "x"}, snap)
	if res.Error == nil || errorstest.ReportedCode(res.Error) != errors.ErrCodeNotFound {
		t.Errorf("absent key: error = %v, want ErrCodeNotFound", res.Error)
	}

	// A literal label whose name starts with "<collapsed-key>." and has its
	// own Data entry must remain readable.
	res = Evaluate(recipe.Constraint{Name: "NodeTopology.label.kubernetes.io/hostname.custom", Value: "keep|n1"}, snap)
	if res.Error != nil || !res.Passed {
		t.Errorf("literal dotted label: passed=%v err=%v, want passed", res.Passed, res.Error)
	}

	// A non-collapsed key still evaluates normally.
	res = Evaluate(recipe.Constraint{Name: "NodeTopology.label.kubernetes.io/os", Value: "linux|n1"}, snap)
	if res.Error != nil || !res.Passed {
		t.Errorf("non-collapsed key: passed=%v err=%v, want passed", res.Passed, res.Error)
	}
}
