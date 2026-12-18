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

package helm

import "text/template"

// Truthy reports whether a chart template's {{ if }} would treat value as
// true. Helm applies the text/template truth rule:
//   - A bool is its own value.
//   - A number is true when it is non-zero.
//   - A string, map, slice or array is true when it is non-empty, so the
//     string "false" is true and an empty map is false.
//   - A nil value, including a nil pointer, is false.
//   - Any other value, such as a struct or a non-nil pointer, is true.
//
// A value with no meaningful truth value reports false.
func Truthy(value any) bool {
	truth, ok := template.IsTrue(value)
	return ok && truth
}
