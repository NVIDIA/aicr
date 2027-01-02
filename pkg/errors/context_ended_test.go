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

package errors

import (
	"context"
	"testing"
)

func TestIsContextEnded(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"canceled code", New(ErrCodeCanceled, "stopped"), true},
		{"timeout code", New(ErrCodeTimeout, "slow"), true},
		{"canceled code below another code", Wrap(ErrCodeInternal, "outer", New(ErrCodeCanceled, "inner")), true},
		{"timeout code below another code", Wrap(ErrCodeInternal, "outer", New(ErrCodeTimeout, "inner")), true},
		{"another code", New(ErrCodeUnavailable, "down"), false},
		{"bare cancellation", context.Canceled, false},
		{"bare deadline", context.DeadlineExceeded, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsContextEnded(tt.err); got != tt.want {
				t.Errorf("IsContextEnded(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
