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

package bundler

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/checksum"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/argocd"
	"aicr.run/pkg/bundler/deployer/argocdhelm"
	"aicr.run/pkg/bundler/deployer/fleet"
	"aicr.run/pkg/bundler/deployer/flux"
	"aicr.run/pkg/bundler/deployer/helm"
	"aicr.run/pkg/bundler/deployer/helmfile"
	"aicr.run/pkg/bundler/deployer/localformat"
	tfdeployer "aicr.run/pkg/bundler/deployer/terraform"
	"aicr.run/pkg/bundler/validations"
	bundleverifier "aicr.run/pkg/bundler/verifier"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

func TestEndedContextCode(t *testing.T) {
	b, err := New()
	if err != nil {
		t.Fatal(err)
	}
	run := &bundleRun{DefaultBundler: b}
	rr := closedWorldRecipeResult()
	binary := filepath.Join(t.TempDir(), "aicr")
	for _, name := range []string{binary, binary + attestation.AttestationFileSuffix} {
		if err := os.WriteFile(name, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		name string
		call func(context.Context) error
	}{
		{"upgrade notes", func(ctx context.Context) error {
			_, _, err := run.selectUpgradeNotes(ctx, rr)
			return err
		}},
		{"component values", func(ctx context.Context) error {
			_, err := b.extractComponentValues(ctx, rr)
			return err
		}},
		{"storage class warnings", func(ctx context.Context) error {
			return run.warnMissingStorageClassForPVCs(ctx, rr, nil)
		}},
		{"component manifests", func(ctx context.Context) error {
			_, err := b.collectComponentManifestsByPhase(ctx, rr, phasePostManifests)
			return err
		}},
		{"zip response", func(ctx context.Context) error {
			return zipContextError(ctx, "streaming")
		}},
		{"checksum generation", func(ctx context.Context) error {
			return checksum.GenerateChecksums(ctx, t.TempDir(), []string{"unused"})
		}},
		{"checksum manifest", func(ctx context.Context) error {
			_, err := checksum.ParseManifest(ctx, []byte("entry\n"), checksum.InventoryOptions{})
			return err
		}},
		{"CRD policy", func(ctx context.Context) error {
			_, _, err := deployer.ResolveCRDPolicy(ctx, nil, rr.ComponentRefs)
			return err
		}},
		{"required dynamic paths", func(ctx context.Context) error {
			_, err := deployer.ResolveRequiredDynamicPaths(ctx, nil, rr.ComponentRefs, map[string][]string{"gpu-operator": {"x"}})
			return err
		}},
		{"flux", func(ctx context.Context) error {
			_, err := (&flux.Generator{RecipeResult: rr}).Generate(ctx, t.TempDir())
			return err
		}},
		{"helmfile", func(ctx context.Context) error {
			_, err := (&helmfile.Generator{RecipeResult: rr}).Generate(ctx, t.TempDir())
			return err
		}},
		{"terraform", func(ctx context.Context) error {
			_, err := (&tfdeployer.Generator{RecipeResult: rr}).Generate(ctx, t.TempDir())
			return err
		}},
		{"component folders", func(ctx context.Context) error {
			_, err := localformat.Write(ctx, localformat.Options{OutputDir: t.TempDir()})
			return err
		}},
		{"one component's validations", func(ctx context.Context) error {
			_, errs := validations.RunValidations(ctx, "gpu-operator", []recipe.ComponentValidationConfig{{}}, rr, nil)
			return stderrors.Join(errs...)
		}},
		{"all validations", func(ctx context.Context) error {
			_, err := validations.RunComponentValidationFindings(ctx, rr, config.NewConfig())
			return err
		}},
		{"bundle verification", func(ctx context.Context) error {
			_, err := bundleverifier.Verify(ctx, t.TempDir(), nil)
			return err
		}},
		{"binary attestation read", func(ctx context.Context) error {
			_, err := bundleverifier.ReadBinaryAttestation(ctx, binary)
			return err
		}},
		{"binary attestation file", func(ctx context.Context) error {
			_, err := bundleverifier.VerifyBinaryAttestation(ctx, binary, "", nil)
			return err
		}},
		{"binary attestation bytes", func(ctx context.Context) error {
			_, err := bundleverifier.VerifyBinaryAttestationData(ctx, nil, "", nil)
			return err
		}},
		// The context ends after the attestation is read, so only the
		// verification of its bytes reports it.
		{"running binary's attestation", func(ctx context.Context) error {
			verifying := &DefaultBundler{
				Config:     config.NewConfig(),
				executable: func() (string, error) { return binary, nil },
				verifyBinary: func(_ context.Context, data []byte, pattern string, digest []byte) (string, error) {
					return bundleverifier.VerifyBinaryAttestationData(ctx, data, pattern, digest)
				},
			}
			_, err := verifying.binaryAttestation(context.WithoutCancel(ctx))
			return err
		}},
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errorstest.WantReportedCode(t, tt.call(canceled), errors.ErrCodeCanceled)
			errorstest.WantReportedCode(t, tt.call(expired), errors.ErrCodeTimeout)
		})
	}
}

// canceledAtContext is canceled by the call to Done or Err that brings left to
// zero.
type canceledAtContext struct {
	context.Context
	cancel context.CancelFunc
	left   atomic.Int64
}

func newCanceledAtContext(parent context.Context, check int64) *canceledAtContext {
	ctx, cancel := context.WithCancel(parent)
	c := &canceledAtContext{Context: ctx, cancel: cancel}
	c.left.Store(check)
	return c
}

func (c *canceledAtContext) check() {
	if c.left.Add(-1) == 0 {
		c.cancel()
	}
}

func (c *canceledAtContext) Done() <-chan struct{} {
	c.check()
	return c.Context.Done()
}

func (c *canceledAtContext) Err() error {
	c.check()
	return c.Context.Err()
}

// TestDeployersCanceledCode cancels at each call a deployer makes to Done or
// Err on its context in turn, until the deployer finishes first.
func TestDeployersCanceledCode(t *testing.T) {
	rr := closedWorldRecipeResult()
	rr.ComponentRefs[0].Type = recipe.ComponentTypeHelm
	manifests := map[string]map[string][]byte{"gpu-operator": {
		"config.yaml": []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: config\n"),
	}}
	for name, d := range map[string]deployer.Deployer{
		"argocd":      &argocd.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
		"argocd-helm": &argocdhelm.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
		"fleet":       &fleet.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
		"flux":        &flux.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
		"helm":        &helm.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
		"helmfile":    &helmfile.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
		"terraform":   &tfdeployer.Generator{RecipeResult: rr, ComponentPreManifests: manifests},
	} {
		t.Run(name, func(t *testing.T) {
			for check := int64(1); ; check++ {
				ctx := newCanceledAtContext(t.Context(), check)
				_, err := d.Generate(ctx, t.TempDir())
				if ctx.Context.Err() == nil {
					if err != nil || check == 1 {
						t.Fatalf("Generate() error = %v after %d context checks, none canceled", err, check-1)
					}
					return
				}
				errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
			}
		})
	}
}
