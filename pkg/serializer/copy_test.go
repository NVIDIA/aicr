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

package serializer

import (
	"testing"

	"gopkg.in/yaml.v3"
)

// TestDeepCopyAnyCopiesANonStringKeyedSubtree pins the subtree yaml.v3 hands
// back as map[any]any rather than map[string]any: any mapping whose keys are
// not all strings. Returned by reference it would alias the loaded document,
// so a caller mutating its own copy would rewrite the original.
func TestDeepCopyAnyCopiesANonStringKeyedSubtree(t *testing.T) {
	var loaded map[string]any
	if err := yaml.Unmarshal([]byte("load:\n  objects:\n    1: pods\n"), &loaded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	inner, ok := loaded["load"].(map[string]any)["objects"].(map[any]any)
	if !ok {
		t.Fatalf("fixture no longer decodes to map[any]any: %T", loaded["load"].(map[string]any)["objects"])
	}

	cp, ok := DeepCopyAny(loaded).(map[string]any)
	if !ok {
		t.Fatalf("DeepCopyAny returned %T, want map[string]any", DeepCopyAny(loaded))
	}
	cp["load"].(map[string]any)["objects"].(map[any]any)[1] = "mutated"

	if got := inner[1]; got != "pods" {
		t.Errorf("original subtree = %q after mutating the copy, want %q: the copy aliases it", got, "pods")
	}
}
