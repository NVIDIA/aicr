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

package yamlaliastest

import "testing"

func TestFanOut(t *testing.T) {
	tests := []struct {
		name string
		f    FanOut
		want string
	}{
		{
			name: "sequences of the default leaf",
			f:    FanOut{Width: 2, Levels: 1},
			want: "a0: &a0 [x, x]\na1: &a1 [*a0, *a0]\n",
		},
		{
			name: "a leaf and a name",
			f:    FanOut{Width: 1, Levels: 1, Name: "l", Leaf: "{image: i}"},
			want: "l0: &l0 {image: i}\nl1: &l1 [*l0]\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.f.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}
