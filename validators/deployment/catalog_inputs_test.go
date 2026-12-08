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

package main

import (
	"testing"

	"aicr.run/pkg/validator/derive"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// withDerivedInputs gives ctx's validation input what a current caller
// writes: its version, and what the caller derives from the embedded catalog
// for the input's ComponentRefs. It derives for every ref, enabled or not,
// because tests call the check's helpers directly on refs the check itself
// would filter out. It returns the first derivation error.
func withDerivedInputs(ctx *validators.Context) error {
	refs := ctx.ValidationInput.ComponentRefs
	components := map[string]v1.ComponentInputs{}
	var firstErr error
	for _, ref := range refs {
		inputs, derives, err := derive.Component(ctx.Ctx, nil, ref, refs)
		switch {
		case err != nil && firstErr == nil:
			firstErr = err
		case err == nil && derives:
			components[ref.Name] = inputs
		}
	}
	ctx.ValidationInput.InputVersion = v1.ValidationInputVersion
	ctx.ValidationInput.Catalog = &v1.CatalogInputs{Components: components}
	return firstErr
}

// mustDeriveInputs is withDerivedInputs for a test whose refs derive cleanly.
func mustDeriveInputs(t *testing.T, ctx *validators.Context) *validators.Context {
	t.Helper()
	if err := withDerivedInputs(ctx); err != nil {
		t.Fatalf("deriving check inputs from the embedded catalog: %v", err)
	}
	return ctx
}

// deriveWhereReadable is withDerivedInputs for a shared fixture whose refs
// may name a manifest the embedded catalog lacks. Such a ref gets no entry,
// so a test that reads it fails on the missing entry.
func deriveWhereReadable(ctx *validators.Context) *validators.Context {
	_ = withDerivedInputs(ctx) //nolint:errcheck // see the comment above
	return ctx
}
