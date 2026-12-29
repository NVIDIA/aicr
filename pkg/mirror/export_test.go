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

package mirror

import (
	"testing"

	"aicr.run/pkg/bundler/config"
)

// WithValueOverridesForTest returns the Option that resolves component values
// with a bundler that applies overrides. The external test package sets it,
// since pkg/bundler imports this package.
var WithValueOverridesForTest func(t *testing.T, overrides []config.ComponentPath) Option
