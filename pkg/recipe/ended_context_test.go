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

package recipe

import (
	"context"
	"io/fs"
	"testing"

	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// bareWalkErrProvider returns ctx's own error from WalkDir, with no code.
type bareWalkErrProvider struct{ DataProvider }

func (bareWalkErrProvider) WalkDir(ctx context.Context, _ string, _ fs.WalkDirFunc) error {
	return ctx.Err()
}

func TestEndedContextCode(t *testing.T) {
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	store := testProfileStore(testProfileDeclaration())
	criteria := &Criteria{Service: CriteriaServiceAKS}
	profiled, err := store.BuildRecipeResult(t.Context(), criteria)
	if err != nil {
		t.Fatal(err)
	}
	pinned := &RecipeResult{
		ComponentRefs:  []ComponentRef{{Name: "gpu-operator"}},
		resolvedValues: map[string]map[string]any{"gpu-operator": {}},
	}
	// ResolveLeaves reaches its own check only once the catalog is loaded.
	if _, err := LoadMetadataStoreFor(t.Context(), embedded); err != nil {
		t.Fatal(err)
	}
	visit := func(string, fs.DirEntry, error) error { return nil }

	tests := []struct {
		name string
		call func(context.Context) error
	}{
		{"embedded read", func(ctx context.Context) error {
			_, err := embedded.ReadFile(ctx, registryFileName)
			return err
		}},
		{"composed read", func(ctx context.Context) error {
			_, err := (&ComposedDataProvider{}).ReadFile(ctx, registryFileName)
			return err
		}},
		{"composed walk", func(ctx context.Context) error {
			return (&ComposedDataProvider{}).WalkDir(ctx, ".", visit)
		}},
		{"pinned values", func(ctx context.Context) error {
			_, err := pinned.GetValuesForComponentWithContext(ctx, "gpu-operator")
			return err
		}},
		{"metadata walk", func(ctx context.Context) error {
			_, err := buildMetadataStore(ctx, bareWalkErrProvider{embedded})
			return err
		}},
		{"recipe build", func(ctx context.Context) error {
			_, err := NewBuilder(WithDataProvider(embedded)).BuildFromCriteria(ctx, criteria)
			return err
		}},
		{"recipe result", func(ctx context.Context) error {
			_, err := store.BuildRecipeResult(ctx, criteria)
			return err
		}},
		{"recipe result with evaluator", func(ctx context.Context) error {
			_, err := store.BuildRecipeResultWithEvaluator(ctx, criteria, alwaysSatisfiedEvaluator)
			return err
		}},
		{"leaf resolution", func(ctx context.Context) error {
			_, err := ResolveLeaves(ctx, ResolveLeavesOptions{Provider: embedded})
			return err
		}},
		{"catalog profiles", func(ctx context.Context) error {
			_, err := store.ListCatalogWithProfiles(ctx, nil)
			return err
		}},
		{"profile values", profiled.ValidateProfileValuesWithContext},
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errorstest.WantReportedCode(t, tt.call(canceled), aicrerrors.ErrCodeCanceled)
			errorstest.WantReportedCode(t, tt.call(expired), aicrerrors.ErrCodeTimeout)
		})
	}
}

// TestResolveLeavesCanceledMidCatalog covers a cancellation that lands after
// some leaves are resolved.
func TestResolveLeavesCanceledMidCatalog(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	leaves, err := ResolveLeaves(ctx, ResolveLeavesOptions{
		Provider: NewEmbeddedDataProvider(GetEmbeddedFS(), ""),
		ProfileForCriteria: func(*Criteria) string {
			cancel()
			return ""
		},
	})
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
	if leaves != nil {
		t.Errorf("ResolveLeaves() = %d leaves, want none", len(leaves))
	}
}

// TestCanceledAfterFirstCheck covers a cancellation that lands after the
// first context check.
func TestCanceledAfterFirstCheck(t *testing.T) {
	store := testProfileStore(testProfileDeclaration())
	profiled, err := store.BuildRecipeResult(t.Context(), &Criteria{Service: CriteriaServiceAKS})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.ListCatalogWithProfiles(&cancelAfterFirstErrCheck{Context: t.Context()}, nil)
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
	err = profiled.ValidateProfileLock(&cancelAfterFirstErrCheck{Context: t.Context()}, profiled.ComponentRefs, nil, nil)
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
}

// TestLoadMetadataStoreForWaiter covers a caller that waited on a load which
// ended with another caller's context.
func TestLoadMetadataStoreForWaiter(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, tt := range []struct {
		name          string
		first, waiter context.Context
		want          aicrerrors.ErrorCode
	}{
		{"first canceled, waiter live", canceled, t.Context(), ""},
		{"first canceled, waiter expired", canceled, expired, aicrerrors.ErrCodeTimeout},
		{"first expired, waiter live", expired, t.Context(), aicrerrors.ErrCodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dp := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
			t.Cleanup(func() { EvictCachedStore(dp) })
			entry := &storeCacheEntry{}
			entry.once.Do(func() { _, entry.err = buildMetadataStore(tt.first, dp) })
			storeCache.Store(dp, entry)
			store, err := LoadMetadataStoreFor(tt.waiter, dp)
			errorstest.WantReportedCode(t, err, tt.want)
			if (store == nil) != (tt.want != "") {
				t.Errorf("LoadMetadataStoreFor() = %v, %v", store, err)
			}
			if got := CachedStoreContainsForTesting(dp); got != (tt.want == "") {
				t.Errorf("store cached = %t", got)
			}
		})
	}
}
