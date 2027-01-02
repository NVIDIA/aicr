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

package fleet

import (
	"context"
	"slices"
	"testing"
)

// The deployment step names what to push, so it must not call a tag a branch.
func TestGenerate_DeploymentStepNamesPinnedRevision(t *testing.T) {
	for _, tt := range []struct {
		name, branch, tag, want string
	}{
		{name: "default", want: "(branch main)"},
		{name: "branch", branch: "release", want: "(branch release)"},
		{name: "tag", tag: "v1", want: "(tag v1)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g := &Generator{
				RecipeResult: recipeWith(
					ref("cert-manager", "cert-manager", "cert-manager", "v1.17.2", "https://charts.jetstack.io"),
				),
				Version:    testBundlerVersion,
				RepoURL:    "https://example.com/fleet.git",
				RepoBranch: tt.branch,
				RepoTag:    tt.tag,
			}
			out, err := g.Generate(context.Background(), t.TempDir())
			if err != nil {
				t.Fatalf("Generate() error = %v", err)
			}
			want := "Push this bundle to https://example.com/fleet.git " + tt.want
			if !slices.Contains(out.DeploymentSteps, want) {
				t.Errorf("DeploymentSteps = %q, want %q", out.DeploymentSteps, want)
			}
		})
	}
}
