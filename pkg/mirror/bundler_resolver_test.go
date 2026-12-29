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

package mirror_test

import (
	"testing"

	"aicr.run/pkg/bundler"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/mirror"
)

func init() {
	mirror.WithValueOverridesForTest = func(t *testing.T, overrides []config.ComponentPath) mirror.Option {
		t.Helper()
		b, err := bundler.New(bundler.WithConfig(config.NewConfig(config.WithValueOverridePaths(overrides))))
		if err != nil {
			t.Fatal(err)
		}
		return mirror.WithValueResolver(b)
	}
}
