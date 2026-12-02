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

package dynamoimage

import (
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	validatorv1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// testRecipeVersion is a synthetic dynamo-platform version that differs from
// defaults.DynamoRuntimeImageTag.
const testRecipeVersion = "0.0.0-test"

func TestRuntimeTag(t *testing.T) {
	refsCtx := func(refs ...recipe.ComponentRef) *validators.Context {
		return &validators.Context{
			ValidationInput: validatorv1.ToValidationInput(&recipe.RecipeResult{ComponentRefs: refs}),
		}
	}
	dynamo := func(version string) recipe.ComponentRef {
		return recipe.ComponentRef{Name: PlatformComponent, Version: version}
	}

	tests := []struct {
		name    string
		ctx     *validators.Context
		want    string
		wantErr string
	}{
		{name: "nil context", ctx: nil, want: defaults.DynamoRuntimeImageTag},
		{name: "nil validation input", ctx: &validators.Context{}, want: defaults.DynamoRuntimeImageTag},
		{name: "no dynamo-platform ref", ctx: refsCtx(recipe.ComponentRef{Name: "gpu-operator", Version: "v26.3.0"}),
			want: defaults.DynamoRuntimeImageTag},
		{name: "ref without version falls back to the default", ctx: refsCtx(dynamo("  ")), want: defaults.DynamoRuntimeImageTag},
		{name: "recipe version", ctx: refsCtx(dynamo(testRecipeVersion)), want: testRecipeVersion},
		{name: "recipe version with surrounding space", ctx: refsCtx(dynamo(" 1.6.2 ")), want: "1.6.2"},
		{name: "v prefix is dropped", ctx: refsCtx(dynamo("v" + testRecipeVersion)), want: testRecipeVersion},
		{name: "not semver", ctx: refsCtx(dynamo("latest")), wantErr: `invalid dynamo-platform version "latest" from recipe component dynamo-platform`},
		{name: "partial version", ctx: refsCtx(dynamo("1.6")), wantErr: "not usable as a Dynamo runtime image tag"},
		{name: "build metadata", ctx: refsCtx(dynamo(testRecipeVersion + "+build.7")), wantErr: "build metadata is not valid in an image tag"},
		{name: "path injection", ctx: refsCtx(dynamo(testRecipeVersion + "/../evil")), wantErr: "not usable as a Dynamo runtime image tag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RuntimeTag(tt.ctx)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("RuntimeTag() = %q, want an error containing %q", got, tt.wantErr)
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("RuntimeTag() error = %q, want it to contain %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("RuntimeTag() error: %v", err)
			}
			if got != tt.want {
				t.Errorf("RuntimeTag() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRuntimeTag_DefaultIsAValidTag keeps the fallback usable: a default that
// does not parse would fail every recipe whose ref carries no version.
func TestRuntimeTag_DefaultIsAValidTag(t *testing.T) {
	got, err := RuntimeTag(nil)
	if err != nil {
		t.Fatalf("RuntimeTag(nil) error: %v: defaults.DynamoRuntimeImageTag must be a strict semver version", err)
	}
	if want := strings.TrimPrefix(defaults.DynamoRuntimeImageTag, "v"); got != want {
		t.Errorf("RuntimeTag(nil) = %q, want %q", got, want)
	}
}

func TestRuntimeImage(t *testing.T) {
	tests := []struct {
		name     string
		image    string
		tag      string
		registry string
		retag    string
		want     string
	}{
		{name: "vllm runtime", image: VLLMRuntime, tag: "1.6.2", want: "nvcr.io/nvidia/ai-dynamo/vllm-runtime:1.6.2"},
		{name: "frontend", image: Frontend, tag: "1.6.2", want: "nvcr.io/nvidia/ai-dynamo/dynamo-frontend:1.6.2"},
		{name: "registry override", image: VLLMRuntime, tag: "1.6.2", registry: "registry.example.com/mirror",
			want: "registry.example.com/mirror/ai-dynamo/vllm-runtime:1.6.2"},
		{name: "the validator tag override does not retag it", image: VLLMRuntime, tag: "1.6.2", retag: "latest",
			want: "nvcr.io/nvidia/ai-dynamo/vllm-runtime:1.6.2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", tt.registry)
			t.Setenv("AICR_VALIDATOR_IMAGE_TAG", tt.retag)
			if got := RuntimeImage(tt.image, tt.tag); got != tt.want {
				t.Errorf("RuntimeImage(%q, %q) = %q, want %q", tt.image, tt.tag, got, tt.want)
			}
		})
	}
}

// TestNames pins the names the validators share: the recipe component whose
// version is the tag, and the published image names.
func TestNames(t *testing.T) {
	for _, tt := range []struct{ got, want string }{
		{PlatformComponent, "dynamo-platform"},
		{VLLMRuntime, "vllm-runtime"},
		{Frontend, "dynamo-frontend"},
		{defaults.DynamoImageRepository, "nvcr.io/nvidia/ai-dynamo"},
	} {
		if tt.got != tt.want {
			t.Errorf("name = %q, want %q", tt.got, tt.want)
		}
	}
}
