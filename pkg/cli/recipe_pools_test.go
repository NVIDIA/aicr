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

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
)

func TestRecipeCmdPoolConfig(t *testing.T) {
	const source = "../../examples/nvke-multi-pool/aicr-config.yaml"
	for _, tc := range []struct {
		name    string
		flags   []string
		wantErr string
	}{
		{name: "catalog resolution"},
		{name: "flags override global criteria", flags: []string{"--accelerator", "gb300"}, wantErr: "no IB mapping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			output := filepath.Join(dir, "recipe.yaml")
			args := append([]string{"recipe", "--config", source, "--output", output}, tc.flags...)
			err := recipeCmd().Run(t.Context(), args)
			if tc.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tc.wantErr)
				if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
					t.Fatal("failed generation emitted a recipe")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := recipe.DecodeRecipeResult(data, serializer.FormatYAML)
			if err != nil {
				t.Fatal(err)
			}
			if rec.Configuration == nil || rec.Configuration.Pools == nil || len(rec.Configuration.Pools.Effective) != 2 {
				t.Fatal("CLI silently dropped pool options")
			}
			for _, version := range []string{"580.173.02", "595.91.07"} {
				if !strings.Contains(string(data), version) {
					t.Fatal("missing catalog-derived driver " + version)
				}
			}
			// The saved artifact alone must reject validation before reading a kubeconfig.
			err = validateCmd().Run(t.Context(), []string{"validate", "--recipe", output, "--kubeconfig", filepath.Join(dir, "missing-kubeconfig")})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "multi-pool validation is not yet supported")
			err = validateCmd().Run(t.Context(), []string{"validate", "--recipe", output, "--phase", "scale", "--no-cluster", "--kubeconfig", filepath.Join(dir, "missing-kubeconfig")})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "multi-pool validation is not yet supported")
		})
	}
}
