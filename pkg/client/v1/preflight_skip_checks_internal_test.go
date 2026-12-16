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

package aicr

import (
	"context"
	stderrors "errors"
	"strings"
	"testing"

	aicrerrors "aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

// TestPreflightSkipChecks_RejectsBadInput locks in the same facade-side guards
// ValidateState has, on the method a caller reaches FIRST. The CLI calls this
// before it captures a snapshot, so a caller whose Client is unusable has to
// learn it here rather than several cluster operations later.
func TestPreflightSkipChecks_RejectsBadInput(t *testing.T) {
	t.Parallel()

	validClient := newClientForBundleTest(t)
	validRecipe := newRecipeResultForBundleTest(validClient,
		[]recipe.ComponentRef{{Name: "c1", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "c1", Kind: "Helm"}},
	)

	tests := []struct {
		name   string
		client *Client
		recipe *RecipeResult
	}{
		{"nil client", nil, validRecipe},
		{"nil recipe", validClient, nil},
		{"recipe missing internal", validClient, &RecipeResult{Name: "no-internal"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.client.PreflightSkipChecks(context.Background(), tt.recipe,
				WithValidationSkipChecks("dra-support"))
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			var se *aicrerrors.StructuredError
			if !stderrors.As(err, &se) {
				t.Fatalf("expected *aicrerrors.StructuredError, got %T: %v", err, err)
			}
			if se.Code != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("expected ErrCodeInvalidRequest, got %s", se.Code)
			}
		})
	}
}

// TestPreflightSkipChecks_RejectsClosedClient pins that the Client guard runs
// BEFORE the empty-list short-circuit. Without the ordering, a caller that
// passed no skip list would get nil back from a Client it had already closed,
// and would find out only on the next call.
func TestPreflightSkipChecks_RejectsClosedClient(t *testing.T) {
	t.Parallel()

	c := newClientForBundleTest(t)
	r := newRecipeResultForBundleTest(c,
		[]recipe.ComponentRef{{Name: "c1", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "c1", Kind: "Helm"}},
	)
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, name := range []string{"with a skip list", "with no skip list"} {
		opts := []ValidateOption{WithValidationSkipChecks("dra-support")}
		if name == "with no skip list" {
			opts = nil
		}
		err := c.PreflightSkipChecks(context.Background(), r, opts...)
		if err == nil {
			t.Errorf("%s: expected an error from a closed Client, got nil", name)
			continue
		}
		if !strings.Contains(err.Error(), "already closed") {
			t.Errorf("%s: error = %v, want the closed-Client message", name, err)
		}
	}
}

// TestPreflightSkipChecks_JudgesNamesAgainstTheCatalog is the behavioral half:
// an unknown name is refused and a real one is not. Both run through the
// Client's own DataProvider, which is what makes this worth having on the
// facade rather than only on pkg/validator: a Client built from a different
// recipe source must judge the names against THAT source's catalog.
func TestPreflightSkipChecks_JudgesNamesAgainstTheCatalog(t *testing.T) {
	t.Parallel()

	c := newClientForBundleTest(t)
	r := newRecipeResultForBundleTest(c,
		[]recipe.ComponentRef{{Name: "gpu-operator", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "gpu-operator", Kind: "Helm"}},
	)

	if err := c.PreflightSkipChecks(context.Background(), r,
		WithValidationSkipChecks("dra-support")); err != nil {
		t.Errorf("dra-support is in the catalog and must be accepted, got %v", err)
	}

	err := c.PreflightSkipChecks(context.Background(), r,
		WithValidationSkipChecks("dra-suport"))
	if err == nil {
		t.Fatal("a name matching no catalog entry must be refused, got nil")
	}
	if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want code ErrCodeInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), `skipChecks entry "dra-suport" matches no validator in the catalog`) {
		t.Errorf("error = %v, want it to name the offending entry", err)
	}
}

// TestPreflightSkipChecks_EmptyListIsANoOp pins the default path: a caller that
// passed no skip list gets nil, so `aicr validate` without --skip-check does no
// extra work.
func TestPreflightSkipChecks_EmptyListIsANoOp(t *testing.T) {
	t.Parallel()

	c := newClientForBundleTest(t)
	r := newRecipeResultForBundleTest(c,
		[]recipe.ComponentRef{{Name: "gpu-operator", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "gpu-operator", Kind: "Helm"}},
	)

	if err := c.PreflightSkipChecks(context.Background(), r); err != nil {
		t.Errorf("no options must be a no-op, got %v", err)
	}
	if err := c.PreflightSkipChecks(context.Background(), r,
		WithValidationSkipChecks()); err != nil {
		t.Errorf("an explicitly empty skip list must be a no-op, got %v", err)
	}
}

func TestPreflightScale_RejectsBadInput(t *testing.T) {
	t.Parallel()

	validClient := newClientForBundleTest(t)
	validRecipe := newRecipeResultForBundleTest(validClient,
		[]recipe.ComponentRef{{Name: "c1", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "c1", Kind: "Helm"}},
	)
	closed := newClientForBundleTest(t)
	closedRecipe := newRecipeResultForBundleTest(closed,
		[]recipe.ComponentRef{{Name: "c1", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "c1", Kind: "Helm"}},
	)
	if err := closed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// The c1 recipe fails GPU allocation resolution before the opt-in rule,
	// so the opt-in case needs a device-plugin advertiser to reach it.
	noOptIn := newRecipeResultForBundleTest(validClient,
		[]recipe.ComponentRef{{Name: "gpu-operator", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "gpu-operator", Kind: "Helm"}},
	)
	noOptIn.internal = noOptIn.internal.WithResolvedValues(map[string]map[string]any{
		"gpu-operator": {"devicePlugin": map[string]any{"enabled": true}},
	})

	tests := []struct {
		name    string
		client  *Client
		recipe  *RecipeResult
		wantMsg string
		opts    []ValidateOption
	}{
		{"nil client", nil, validRecipe, "", nil},
		{"nil recipe", validClient, nil, "", nil},
		{"recipe missing internal", validClient, &RecipeResult{Name: "no-internal"}, "", nil},
		{"closed client", closed, closedRecipe, "", nil},
		{"recipe without a scale opt-in", validClient, noOptIn, "explicit opt-in", nil},
		// The validator rejects a skip list before the opt-in rule, so this
		// message proves the options reach it.
		{"options are forwarded", validClient, noOptIn, "skipChecks is not supported with the scale phase",
			[]ValidateOption{WithValidationSkipChecks("x")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.client.PreflightScale(context.Background(), tt.recipe, tt.opts...)
			if tt.wantMsg == "" {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				return
			}
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}

	t.Run("nil context", func(t *testing.T) {
		t.Parallel()
		//nolint:staticcheck // SA1012: a nil context is the case under test.
		err := validClient.PreflightScale(nil, validRecipe)
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	})

	// A foreign recipe would also fail the missing-opt-in rule with the same
	// code, so only the message proves the ownership guard fired.
	t.Run("recipe owned by another client", func(t *testing.T) {
		t.Parallel()
		other := newClientForBundleTest(t)
		err := other.PreflightScale(context.Background(), validRecipe)
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "different Client")
	})
}

// TestPreflightScale_BoundsProviderIO pins the deadline PreflightScale puts on
// its catalog read: a provider that fails without a deadline must not be the
// reported failure when the caller passes an unbounded context.
func TestPreflightScale_BoundsProviderIO(t *testing.T) {
	t.Parallel()

	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ".")
	dp := &deadlineRequiredProvider{underlying: embedded}
	c := &Client{
		builder: recipe.NewBuilder(recipe.WithDataProvider(dp)),
		dp:      dp,
	}
	t.Cleanup(func() { _ = c.Close() })
	// A device-plugin advertiser lets the GPU allocation policy resolve, so
	// the facade reaches the catalog read; pinning its values keeps that
	// resolution off the provider.
	r := newRecipeResultForBundleTest(c,
		[]recipe.ComponentRef{{Name: "gpu-operator", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "gpu-operator", Kind: "Helm"}},
	)
	r.internal = r.internal.WithResolvedValues(map[string]map[string]any{
		"gpu-operator": {"devicePlugin": map[string]any{"enabled": true}},
	})

	err := c.PreflightScale(context.Background(), r)
	if dp.calls.Load() == 0 {
		t.Fatalf("PreflightScale() did not exercise provider I/O (err = %v)", err)
	}
	// The catalog read succeeds under the bound, so the recipe's missing
	// scale opt-in is what fails, not the provider's ErrCodeInternal.
	errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "explicit opt-in")
}

// TestValidateScale_RejectsBadInput pins the guards ValidateScale applies
// before any cluster work: the same nil/closed/ownership rules PreflightScale
// has, plus a phase selection that would silently mean something other than
// what the method does.
func TestValidateScale_RejectsBadInput(t *testing.T) {
	t.Parallel()

	validClient := newClientForBundleTest(t)
	validRecipe := newRecipeResultForBundleTest(validClient,
		[]recipe.ComponentRef{{Name: "c1", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "c1", Kind: "Helm"}},
	)
	closed := newClientForBundleTest(t)
	closedRecipe := newRecipeResultForBundleTest(closed,
		[]recipe.ComponentRef{{Name: "c1", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "c1", Kind: "Helm"}},
	)
	if err := closed.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	noOptIn := newRecipeResultForBundleTest(validClient,
		[]recipe.ComponentRef{{Name: "gpu-operator", Type: recipe.ComponentTypeHelm}},
		[]ComponentRef{{Name: "gpu-operator", Kind: "Helm"}},
	)
	noOptIn.internal = noOptIn.internal.WithResolvedValues(map[string]map[string]any{
		"gpu-operator": {"devicePlugin": map[string]any{"enabled": true}},
	})

	tests := []struct {
		name    string
		client  *Client
		recipe  *RecipeResult
		opts    []ValidateOption
		wantMsg string
	}{
		{"nil client", nil, validRecipe, nil, ""},
		{"nil recipe", validClient, nil, nil, ""},
		// Both carry a message: every guard in ValidateScale reports
		// ErrCodeInvalidRequest, so a code-only assertion passes when the
		// guard it names is deleted and the next one fires instead.
		{"recipe missing internal", validClient, &RecipeResult{Name: "no-internal"}, nil,
			"no internal recipe state"},
		{"closed client", closed, closedRecipe, nil, "already closed"},
		{"another phase requested", validClient, noOptIn,
			[]ValidateOption{WithValidationPhases(PhaseDeployment)}, "runs the scale phase alone"},
		{"scale among other phases", validClient, noOptIn,
			[]ValidateOption{WithValidationPhases(PhaseScale, PhaseConformance)}, "runs the scale phase alone"},
		{"recipe without a scale opt-in", validClient, noOptIn,
			[]ValidateOption{WithValidationNoCluster(true)}, "explicit opt-in"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result, err := tt.client.ValidateScale(context.Background(), tt.recipe, tt.opts...)
			if result != nil {
				t.Errorf("ValidateScale() returned a result for a rejected run: %+v", result)
			}
			if tt.wantMsg == "" {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				return
			}
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}

	t.Run("nil context", func(t *testing.T) {
		t.Parallel()
		//nolint:staticcheck // SA1012: a nil context is the case under test.
		_, err := validClient.ValidateScale(nil, validRecipe)
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
	})

	t.Run("recipe owned by another client", func(t *testing.T) {
		t.Parallel()
		other := newClientForBundleTest(t)
		_, err := other.ValidateScale(context.Background(), validRecipe)
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "different Client")
	})

	// WithValidationPhases(PhaseScale) says exactly what the method does, so
	// it must pass the guard and fail on the recipe instead.
	t.Run("scale requested explicitly", func(t *testing.T) {
		t.Parallel()
		_, err := validClient.ValidateScale(context.Background(), noOptIn,
			WithValidationPhases(PhaseScale), WithValidationNoCluster(true))
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "explicit opt-in")
	})
}
