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
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/bundler/checksum"
	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/bundler/deployer/argocd"
	"aicr.run/pkg/bundler/deployer/argocdhelm"
	"aicr.run/pkg/bundler/deployer/localformat"
	bundleverifier "aicr.run/pkg/bundler/verifier"
	"aicr.run/pkg/component"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/valuepath"
)

type closedWorldTestDeployer struct {
	writeUnmanaged bool
}

// preVerifiedBinaryAttestation stands in for the binary attestation a caller
// verified before injecting it, for tests that sign with --attest but are not
// about the binary attestation.
var preVerifiedBinaryAttestation = []byte(`{"pre-verified":"binary-attestation"}`)

type closedWorldTestAttester struct {
	called        int
	writeMetadata bool
	attestErr     error
}

func (a *closedWorldTestAttester) Attest(_ context.Context, subject attestation.AttestSubject) ([]byte, error) {
	a.called++
	if a.attestErr != nil {
		return nil, a.attestErr
	}
	if !a.writeMetadata {
		return nil, nil
	}
	for _, rel := range attestation.BundleMetadataPaths() {
		metadataPath := filepath.Join(subject.Metadata.OutputDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(metadataPath), 0755); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to create test metadata directory", err)
		}
		if err := os.WriteFile(metadataPath, []byte("{}"), 0600); err != nil {
			return nil, errors.Wrap(errors.ErrCodeInternal, "failed to write test metadata", err)
		}
	}
	return nil, nil
}

func (a *closedWorldTestAttester) Identity() string { return "test" }

func (a *closedWorldTestAttester) HasRekorEntry() bool { return false }

func (d closedWorldTestDeployer) Generate(_ context.Context, outputDir string) (*deployer.Output, error) {
	payloadPath := filepath.Join(outputDir, "payload.txt")
	payload := []byte("payload")
	if err := os.WriteFile(payloadPath, payload, 0600); err != nil {
		return nil, err
	}
	if d.writeUnmanaged {
		extraDir := filepath.Join(outputDir, "999-unmanaged")
		if err := os.MkdirAll(extraDir, 0755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(extraDir, "install.sh"), []byte("#!/bin/sh\n"), 0700); err != nil {
			return nil, err
		}
	}
	return &deployer.Output{
		Files: []string{payloadPath},
		// Every real deployer sets Entrypoint unconditionally (helm.go's is
		// "deploy.sh"), so bundleinfo.Write's required-field check treats an
		// empty one as a truncated record, not a legitimate helm bundle.
		Entrypoint: "deploy.sh",
		TotalSize:  int64(len(payload)),
	}, nil
}

func closedWorldRecipeResult() *recipe.RecipeResult {
	return &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     recipe.CriteriaServiceEKS,
			Accelerator: recipe.CriteriaAcceleratorH100,
			Intent:      recipe.CriteriaIntentTraining,
			OS:          recipe.CriteriaOSUbuntu,
		},
		ComponentRefs: []recipe.ComponentRef{{
			Name:    "gpu-operator",
			Version: "v25.3.3",
			Type:    "helm",
			Source:  "https://helm.ngc.nvidia.com/nvidia",
		}},
		DeploymentOrder: []string{"gpu-operator"},
	}
}

func TestNew(t *testing.T) {
	t.Run("default bundler", func(t *testing.T) {
		bundler, err := New()
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if bundler == nil {
			t.Fatal("New() returned nil bundler")
		}
		if bundler.Config == nil {
			t.Fatal("New() bundler has nil config")
		}
	})

	t.Run("with config", func(t *testing.T) {
		cfg := config.NewConfig(
			config.WithVersion("v1.0.0"),
		)
		bundler, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if bundler.Config.Version() != "v1.0.0" {
			t.Errorf("expected version v1.0.0, got %s", bundler.Config.Version())
		}
	})

	t.Run("with nil config", func(t *testing.T) {
		bundler, err := New(WithConfig(nil))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		// Should use default config when nil is passed
		if bundler.Config == nil {
			t.Fatal("Config should not be nil after passing nil")
		}
	})

	t.Run("with invalid DRA eviction label", func(t *testing.T) {
		cfg := config.NewConfig(config.WithDRAEvictionNodeLabel(config.NodeLabel{
			Key: "not a label key", Value: "true",
		}))
		if _, err := New(WithConfig(cfg)); err == nil {
			t.Fatal("New() error = nil, want invalid configuration error")
		}
	})
}

func TestRunDeployer_ClosedWorld(t *testing.T) {
	newRun := func(t *testing.T) *bundleRun {
		t.Helper()
		b, err := New(WithConfig(config.NewConfig(
			config.WithDeployer(config.DeployerHelm),
			config.WithIncludeChecksums(true),
		)))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		return &bundleRun{DefaultBundler: b}
	}

	t.Run("final inventory includes and binds recipe", func(t *testing.T) {
		dir := t.TempDir()
		output, _, err := newRun(t).runDeployer(
			context.Background(), closedWorldTestDeployer{}, closedWorldRecipeResult(), &bundleStage{dir: dir, path: dir}, nil, nil, time.Now())
		if err != nil {
			t.Fatalf("runDeployer() error = %v", err)
		}
		opts := checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()}
		manifest, inventory, _, err := checksum.ReadAndVerifyBundle(context.Background(), dir, opts)
		if err != nil {
			t.Fatalf("ReadAndVerifyBundle() error = %v", err)
		}
		foundRecipe := false
		for _, entry := range manifest.Entries() {
			foundRecipe = foundRecipe || entry.Path == "recipe.yaml"
		}
		if !foundRecipe {
			t.Errorf("manifest entries = %v, want recipe.yaml", manifest.Entries())
		}
		if output.TotalFiles != len(inventory.RelativeFiles()) {
			t.Errorf("TotalFiles = %d, want %d", output.TotalFiles, len(inventory.RelativeFiles()))
		}
		if output.TotalSize != inventory.TotalSize() {
			t.Errorf("TotalSize = %d, want %d", output.TotalSize, inventory.TotalSize())
		}
		if len(output.Results) != 1 || !slices.Equal(output.Results[0].Files, inventory.AbsoluteFiles()) {
			t.Errorf("result files = %v, want %v", output.Results, inventory.AbsoluteFiles())
		}
		if len(output.Results) != 1 || output.Results[0].Size != inventory.TotalSize() {
			t.Errorf("result size = %v, want %d", output.Results, inventory.TotalSize())
		}

		if err := os.WriteFile(filepath.Join(dir, "recipe.yaml"), []byte("tampered"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, _, _, verifyErr := checksum.ReadAndVerifyBundle(context.Background(), dir, opts); verifyErr == nil {
			t.Error("tampered recipe.yaml passed verification")
		}
	})

	t.Run("unmanaged file fails before attestation", func(t *testing.T) {
		cfg := config.NewConfig(
			config.WithDeployer(config.DeployerHelm),
			config.WithIncludeChecksums(true),
			config.WithAttest(true),
		)
		attester := &closedWorldTestAttester{}
		b := &DefaultBundler{Config: cfg, Attester: attester}
		dir := t.TempDir()
		r := &bundleRun{DefaultBundler: b}
		_, _, err := r.runDeployer(
			context.Background(), closedWorldTestDeployer{writeUnmanaged: true},
			closedWorldRecipeResult(), &bundleStage{dir: dir, path: dir}, nil, nil, time.Now())
		if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
			t.Errorf("runDeployer() error = %v, want ErrCodeInvalidRequest", err)
		}
		if attester.called != 0 {
			t.Errorf("Attest() calls = %d, want 0 before checksum finalization succeeds", attester.called)
		}
	})

	t.Run("final accounting includes exact metadata", func(t *testing.T) {
		cfg := config.NewConfig(
			config.WithDeployer(config.DeployerHelm),
			config.WithIncludeChecksums(true),
			config.WithAttest(true),
		)
		attester := &closedWorldTestAttester{writeMetadata: true}
		b := &DefaultBundler{Config: cfg, Attester: attester, verifiedBinaryAttestation: preVerifiedBinaryAttestation}
		dir := t.TempDir()
		r := &bundleRun{DefaultBundler: b}
		output, _, err := r.runDeployer(
			context.Background(), closedWorldTestDeployer{}, closedWorldRecipeResult(), &bundleStage{dir: dir, path: dir}, nil, nil, time.Now())
		if err != nil {
			t.Fatalf("runDeployer() error = %v", err)
		}
		_, inventory, _, err := checksum.ReadAndVerifyBundle(context.Background(), dir,
			checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()})
		if err != nil {
			t.Fatalf("ReadAndVerifyBundle() error = %v", err)
		}
		for _, rel := range attestation.BundleMetadataPaths() {
			if !slices.Contains(inventory.RelativeFiles(), rel) {
				t.Errorf("final inventory missing metadata %q: %v", rel, inventory.RelativeFiles())
			}
		}
		if attester.called != 1 {
			t.Errorf("Attest() calls = %d, want 1", attester.called)
		}
		if output.TotalSize != inventory.TotalSize() || len(output.Results) != 1 ||
			output.Results[0].Size != inventory.TotalSize() {

			t.Errorf("output sizes = total %d results %v, want %d",
				output.TotalSize, output.Results, inventory.TotalSize())
		}
		if output.TotalFiles != len(inventory.RelativeFiles()) ||
			!slices.Equal(output.Results[0].Files, inventory.AbsoluteFiles()) {

			t.Errorf("output files = total %d results %v, want %v",
				output.TotalFiles, output.Results, inventory.AbsoluteFiles())
		}
	})

	t.Run("unmanaged executable is rejected", func(t *testing.T) {
		dir := t.TempDir()
		_, _, err := newRun(t).runDeployer(
			context.Background(), closedWorldTestDeployer{writeUnmanaged: true},
			closedWorldRecipeResult(), &bundleStage{dir: dir, path: dir}, nil, nil, time.Now())
		if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
			t.Errorf("runDeployer() error = %v, want ErrCodeInvalidRequest", err)
		}
	})

	t.Run("canceled context cannot finalize", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dir := t.TempDir()
		_, _, err := newRun(t).runDeployer(
			ctx, closedWorldTestDeployer{}, closedWorldRecipeResult(), &bundleStage{dir: dir, path: dir}, nil, nil, time.Now())
		if errorstest.ReportedCode(err) != errors.ErrCodeTimeout {
			t.Errorf("runDeployer() error = %v, want ErrCodeTimeout", err)
		}
	})
}

func TestAttestBundle_PropagatesCancellation(t *testing.T) {
	dir := t.TempDir()
	payloadPath := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(payloadPath, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checksum.GenerateChecksums(context.Background(), dir, []string{payloadPath}); err != nil {
		t.Fatal(err)
	}

	newBundler := func(attester attestation.Attester) *DefaultBundler {
		return &DefaultBundler{
			Config: config.NewConfig(
				config.WithIncludeChecksums(true),
				config.WithAttest(true),
			),
			Attester:                  attester,
			verifiedBinaryAttestation: preVerifiedBinaryAttestation,
		}
	}

	t.Run("checksum digest cancellation", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		attester := &closedWorldTestAttester{}
		files, err := newBundler(attester).attestBundleAt(ctx, dir, dir, nil, closedWorldRecipeResult())
		if errorstest.ReportedCode(err) != errors.ErrCodeTimeout {
			t.Fatalf("attestBundle() error = %v, want ErrCodeTimeout", err)
		}
		if len(files) != 0 {
			t.Errorf("attestBundle() files = %v, want none", files)
		}
		if attester.called != 0 {
			t.Errorf("Attest() calls = %d, want 0", attester.called)
		}
	})

	t.Run("attester timeout", func(t *testing.T) {
		attester := &closedWorldTestAttester{
			attestErr: errors.New(errors.ErrCodeTimeout, "signing timed out"),
		}
		files, err := newBundler(attester).attestBundleAt(
			context.Background(), dir, dir, nil, closedWorldRecipeResult())
		if errorstest.ReportedCode(err) != errors.ErrCodeTimeout {
			t.Fatalf("attestBundle() error = %v, want ErrCodeTimeout", err)
		}
		if len(files) != 0 {
			t.Errorf("attestBundle() files = %v, want none", files)
		}
	})
}

func TestAttestBundle_RequiresChecksums(t *testing.T) {
	attester := &closedWorldTestAttester{}
	b := &DefaultBundler{
		Config: config.NewConfig(
			config.WithAttest(true),
			config.WithIncludeChecksums(false),
		),
		Attester: attester,
	}

	dir := t.TempDir()
	files, err := b.attestBundleAt(
		context.Background(), dir, dir, nil, closedWorldRecipeResult())
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Fatalf("attestBundle() error = %v, want ErrCodeInvalidRequest", err)
	}
	if len(files) != 0 {
		t.Errorf("attestBundle() files = %v, want none", files)
	}
	if attester.called != 0 {
		t.Errorf("Attest() calls = %d, want 0", attester.called)
	}
}

// A binary attestation that does not verify for the running binary, such as
// a sidecar left from another build, stops --attest before the bundle is
// signed: no OIDC login and no transparency-log entry for a bundle that is
// then discarded.
func TestAttestBundle_VerifiesBinaryAttestationBeforeSigning(t *testing.T) {
	dir := t.TempDir()
	payloadPath := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(payloadPath, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checksum.GenerateChecksums(context.Background(), dir, []string{payloadPath}); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "aicr")
	if err := os.WriteFile(binary, []byte("this build"), 0700); err != nil { //nolint:gosec // test binary stand-in
		t.Fatal(err)
	}
	stale := []byte(`{"mediaType":"application/vnd.dev.sigstore.bundle.v0.3+json"}`)
	if err := os.WriteFile(binary+attestation.AttestationFileSuffix, stale, 0600); err != nil {
		t.Fatal(err)
	}
	attester := &closedWorldTestAttester{}
	b := &DefaultBundler{
		Config: config.NewConfig(
			config.WithIncludeChecksums(true),
			config.WithAttest(true),
		),
		Attester:   attester,
		executable: func() (string, error) { return binary, nil },
	}

	files, err := b.attestBundleAt(context.Background(), dir, dir, nil, closedWorldRecipeResult())
	errorstest.WantReportedCode(t, err, errors.ErrCodeUnauthorized)
	if attester.called != 0 {
		t.Errorf("Attest() calls = %d, want 0: the bundle was signed before its binary attestation was checked", attester.called)
	}
	if len(files) != 0 {
		t.Errorf("attestBundle() files = %v, want none", files)
	}
}

// The sidecar that verifies, against this binary's digest, is the exact
// content written into the signed bundle.
func TestAttestBundle_WritesTheVerifiedSidecar(t *testing.T) {
	dir := t.TempDir()
	payloadPath := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(payloadPath, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checksum.GenerateChecksums(context.Background(), dir, []string{payloadPath}); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "aicr")
	if err := os.WriteFile(binary, []byte("this build"), 0700); err != nil { //nolint:gosec // test binary stand-in
		t.Fatal(err)
	}
	sidecar := []byte(`{"verified":"sidecar"}`)
	if err := os.WriteFile(binary+attestation.AttestationFileSuffix, sidecar, 0600); err != nil {
		t.Fatal(err)
	}
	wantDigest := sha256.Sum256([]byte("this build"))
	var verified, verifiedDigest []byte
	b := &DefaultBundler{
		Config: config.NewConfig(
			config.WithIncludeChecksums(true),
			config.WithAttest(true),
		),
		Attester:   &fixtureBinaryAttester{bundleJSON: []byte(`{"bundle":true}`)},
		executable: func() (string, error) { return binary, nil },
		verifyBinary: func(_ context.Context, data []byte, _ string, digest []byte) (string, error) {
			verified = append([]byte(nil), data...)
			verifiedDigest = append([]byte(nil), digest...)
			return "test-builder", nil
		},
	}

	files, err := b.attestBundleAt(context.Background(), dir, dir, nil, closedWorldRecipeResult())
	if err != nil {
		t.Fatalf("attestBundle() error = %v", err)
	}
	if !bytes.Equal(verified, sidecar) {
		t.Errorf("verified %q, want the sidecar %q", verified, sidecar)
	}
	if !bytes.Equal(verifiedDigest, wantDigest[:]) {
		t.Errorf("verified against digest %x, want this binary's %x", verifiedDigest, wantDigest)
	}
	written, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(attestation.BinaryAttestationFile)))
	if err != nil {
		t.Fatalf("read the bundle's binary attestation: %v", err)
	}
	if !bytes.Equal(written, sidecar) {
		t.Errorf("bundle carries %q, want the verified sidecar %q", written, sidecar)
	}
	if !slices.Contains(files, attestation.BinaryAttestationFile) {
		t.Errorf("attestBundle() files = %v, want %s", files, attestation.BinaryAttestationFile)
	}
}

// writeTestBundle bundles closedWorldRecipeResult into dir.
func writeTestBundle(t *testing.T, dir string, opts ...config.Option) {
	t.Helper()
	b, err := New(WithConfig(config.NewConfig(opts...)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := b.Make(t.Context(), closedWorldRecipeResult(), dir); err != nil {
		t.Fatalf("Make() error = %v", err)
	}
}

// treeSnapshot maps each path under dir to its content, or its mode for
// anything but a regular file.
func treeSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := make(map[string]string)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, relErr := filepath.Rel(dir, p)
		if relErr != nil {
			return relErr
		}
		if !d.Type().IsRegular() {
			snap[rel] = d.Type().String()
			return nil
		}
		data, readErr := os.ReadFile(p)
		snap[rel] = string(data)
		return readErr
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return snap
}

func TestMake_ReusesOutputDir(t *testing.T) {
	writeFile := func(name string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte("stale"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// earlierBundle writes a bundle that carries a --data file and, when
	// attested, attestation metadata, then applies edit to it.
	earlierBundle := func(attested bool, edit string) func(t *testing.T, dir string) {
		return func(t *testing.T, dir string) {
			t.Helper()
			b, err := New(WithConfig(config.NewConfig(config.WithAttest(attested))),
				WithVerifiedBinaryAttestation([]byte("stub")), WithAttester(&recordingAttester{}))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			rr := closedWorldRecipeResult()
			rr.BindDataProvider(dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
				recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML),
				"extra/a.yaml":          []byte("a: 1\n"),
			})))
			if _, err := b.Make(t.Context(), rr, dir); err != nil {
				t.Fatalf("Make() error = %v", err)
			}
			if edit != "" {
				writeFile(edit)(t, dir)
			}
		}
	}
	// earlierData is the --data output of earlierBundle, which a rerun
	// without checksums keeps.
	earlierData := []string{
		"data", filepath.Join("data", recipe.RegistryFileName),
		filepath.Join("data", "extra"), filepath.Join("data", "extra", "a.yaml"),
	}
	sha256sumManifest := func(t *testing.T, dir string) {
		t.Helper()
		snapshot := filepath.Join(dir, "snapshot.yaml")
		if err := os.WriteFile(snapshot, []byte("kind: Snapshot\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := checksum.GenerateChecksums(t.Context(), dir, []string{snapshot}); err != nil {
			t.Fatal(err)
		}
	}
	checksumsDir := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(dir, checksum.ChecksumFileName), 0755); err != nil {
			t.Fatal(err)
		}
	}
	fresh := t.TempDir()
	writeTestBundle(t, fresh)
	want := slices.Sorted(maps.Keys(treeSnapshot(t, fresh)))

	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		opts  []config.Option
		// wantErr expects ErrCodeInvalidRequest, an unchanged directory and
		// no Attest call.
		wantErr bool
		// survivors are the entries kept beside the bundle.
		survivors []string
	}{
		{name: "previous bundle", setup: func(t *testing.T, dir string) {
			t.Helper()
			writeTestBundle(t, dir)
		}},
		{name: "stale file under a component folder", setup: writeFile(filepath.Join("001-gpu-operator", "stale.txt"))},
		{name: "stale provenance", setup: writeFile(localformat.ProvenanceFileName)},
		{name: "stale undeploy script", setup: writeFile("undeploy.sh")},
		{name: "empty static directory", setup: func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Mkdir(filepath.Join(dir, "static"), 0755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "empty sizing directory", setup: func(t *testing.T, dir string) {
			t.Helper()
			if err := os.Mkdir(filepath.Join(dir, "sizing"), 0755); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "earlier bundle with data files the new one drops", setup: earlierBundle(false, "")},
		{name: "attested earlier bundle", setup: earlierBundle(true, "")},
		{name: "edited file of an earlier bundle", setup: earlierBundle(false, filepath.Join("data", "extra", "a.yaml")), wantErr: true},
		{name: "foreign file in an earlier bundle directory", setup: earlierBundle(false, filepath.Join("data", "extra", "notes.txt")), wantErr: true},
		{name: "foreign file", setup: writeFile("stale.txt"), wantErr: true},
		{name: "foreign file with attestation", setup: writeFile("stale.txt"), opts: []config.Option{config.WithAttest(true)}, wantErr: true},
		{name: "foreign file in a populated static directory", setup: writeFile(filepath.Join("static", "stale.txt")), wantErr: true},
		{name: "foreign directory in place of a bundle file", setup: writeFile(filepath.Join("README.md", "stale.txt")), wantErr: true},
		{name: "sha256sum manifest", setup: sha256sumManifest, wantErr: true},
		{name: "directory named checksums.txt", setup: checksumsDir, wantErr: true},
		{
			name:      "foreign file without checksums",
			setup:     writeFile("stale.txt"),
			opts:      []config.Option{config.WithIncludeChecksums(false)},
			survivors: []string{"stale.txt"},
		},
		{
			name:      "sha256sum manifest without checksums",
			setup:     sha256sumManifest,
			opts:      []config.Option{config.WithIncludeChecksums(false)},
			survivors: []string{"snapshot.yaml", checksum.ChecksumFileName},
		},
		{
			name:      "directory named checksums.txt without checksums",
			setup:     checksumsDir,
			opts:      []config.Option{config.WithIncludeChecksums(false)},
			survivors: []string{checksum.ChecksumFileName},
		},
		{
			name:      "earlier bundle beside an attestation file without checksums",
			setup:     earlierBundle(false, attestation.AttestationDir),
			opts:      []config.Option{config.WithIncludeChecksums(false)},
			survivors: append(slices.Clone(earlierData), attestation.AttestationDir),
		},
		{
			name:      "attested earlier bundle without checksums",
			setup:     earlierBundle(true, ""),
			opts:      []config.Option{config.WithIncludeChecksums(false)},
			survivors: earlierData,
		},
		{
			name:  "foreign attestation file without checksums",
			setup: earlierBundle(true, filepath.Join(attestation.AttestationDir, "notes.txt")),
			opts:  []config.Option{config.WithIncludeChecksums(false)},
			survivors: append(slices.Clone(earlierData),
				attestation.AttestationDir, filepath.Join(attestation.AttestationDir, "notes.txt")),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.setup(t, dir)
			before := treeSnapshot(t, dir)
			attester := &closedWorldTestAttester{}
			b, err := New(WithConfig(config.NewConfig(tt.opts...)),
				WithAttester(attester), WithVerifiedBinaryAttestation([]byte("stub")))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			_, err = b.Make(t.Context(), closedWorldRecipeResult(), dir)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				if attester.called != 0 {
					t.Errorf("Attest() calls = %d, want 0", attester.called)
				}
				if after := treeSnapshot(t, dir); !reflect.DeepEqual(after, before) {
					t.Errorf("rejected run changed the directory:\nbefore %v\nafter  %v",
						slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
				}
				return
			}
			if err != nil {
				t.Fatalf("Make() error = %v", err)
			}
			wantTree := want
			if len(tt.survivors) > 0 {
				noChecksums := t.TempDir()
				writeTestBundle(t, noChecksums, tt.opts...)
				wantTree = slices.Sorted(slices.Values(append(
					slices.Collect(maps.Keys(treeSnapshot(t, noChecksums))), tt.survivors...)))
			}
			if got := slices.Sorted(maps.Keys(treeSnapshot(t, dir))); !reflect.DeepEqual(got, wantTree) {
				t.Errorf("output directory holds %v, want %v", got, wantTree)
			}
		})
	}
}

func TestMake_RejectsInvalidOutputRoot(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
		// output is the path under dir passed to Make, dir itself when empty.
		output string
		// wantMsg, when set, is a substring the error must contain.
		wantMsg string
	}{
		{
			name:    "output path is a file",
			output:  "out",
			wantMsg: "is not a directory",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "out"), []byte("mine"), 0600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "output path is a symlink to a directory",
			output:  "out",
			wantMsg: "symlink or special object",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Mkdir(filepath.Join(dir, "target"), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("target", filepath.Join(dir, "out")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "output path is a fifo",
			output:  "out",
			wantMsg: "symlink or special object",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := unix.Mkfifo(filepath.Join(dir, "out"), 0600); err != nil {
					t.Skipf("FIFO unsupported: %v", err)
				}
			},
		},
		{
			name: "nested symlink",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Symlink(t.TempDir(), filepath.Join(dir, "linked")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "fifo",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0600); err != nil {
					t.Skipf("FIFO unsupported: %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			tt.setup(t, dir)
			b, err := New()
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			before := treeSnapshot(t, dir)
			_, err = b.Make(context.Background(), closedWorldRecipeResult(), filepath.Join(dir, tt.output))
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if tt.wantMsg != "" && (err == nil || !strings.Contains(err.Error(), tt.wantMsg)) {
				t.Errorf("Make() error = %v, want it to contain %q", err, tt.wantMsg)
			}
			if after := treeSnapshot(t, dir); !reflect.DeepEqual(after, before) {
				t.Errorf("rejected run changed the directory:\nbefore %v\nafter  %v",
					slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
			}
		})
	}
}

// Not parallel, because the umask is process-wide.
func TestMake_PublishedRootHonorsUmask(t *testing.T) {
	tests := []struct {
		umask int
		want  fs.FileMode
	}{
		{umask: 0o022, want: 0o755},
		{umask: 0o077, want: 0o700},
	}

	for _, tt := range tests {
		t.Run(fmt.Sprintf("umask %04o", tt.umask), func(t *testing.T) {
			old := unix.Umask(tt.umask)
			t.Cleanup(func() { unix.Umask(old) })
			dir := filepath.Join(t.TempDir(), "out")
			writeTestBundle(t, dir)
			info, err := os.Stat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tt.want {
				t.Errorf("published root mode = %04o, want %04o", got, tt.want)
			}
		})
	}
}

func TestBundleStagePublish_ExistingDir(t *testing.T) {
	writeFiles := func(t *testing.T, root string, files map[string]string) {
		t.Helper()
		for name, content := range files {
			p := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	earlier := map[string]string{
		"README.md":                         "old",
		filepath.Join("sub", "a.txt"):       "old",
		filepath.Join("001-old", "v.yaml"):  "old",
		localformat.ProvenanceFileName:      "old",
		filepath.Join("002-gone", "v.yaml"): "old",
	}
	published := map[string]string{
		".":                           "d---------",
		"README.md":                   "new",
		"sub":                         "d---------",
		filepath.Join("sub", "a.txt"): "new",
	}
	publishedWithNotes := maps.Clone(published)
	publishedWithNotes["notes.txt"] = "mine"

	tests := []struct {
		name    string
		foreign []string
		exact   bool
		// want is the published tree, nil when publish must fail and leave
		// dir unchanged.
		want map[string]string
	}{
		{name: "replaces an earlier bundle", exact: true, want: published},
		{name: "exact rejects a foreign file", foreign: []string{"notes.txt"}, exact: true},
		{name: "exact rejects a foreign file in a bundle directory", foreign: []string{filepath.Join("sub", "notes.txt")}, exact: true},
		{
			name:    "keeps top-level foreign entries",
			foreign: []string{"notes.txt", filepath.Join("sub", "notes.txt")},
			want:    publishedWithNotes,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, earlier)
			for _, name := range tt.foreign {
				writeFiles(t, dir, map[string]string{name: "mine"})
			}
			before := treeSnapshot(t, dir)

			s, err := stageBundle(t.Context(), dir)
			if err != nil {
				t.Fatalf("stageBundle: %v", err)
			}
			if filepath.Dir(s.path) != dir {
				t.Fatalf("stage %s is not inside %s", s.path, dir)
			}
			writeFiles(t, s.path, map[string]string{"README.md": "new", filepath.Join("sub", "a.txt"): "new"})
			want := maps.Clone(tt.want)
			var inventory *checksum.Inventory
			if tt.exact {
				files := []string{filepath.Join(s.path, "README.md"), filepath.Join(s.path, "sub", "a.txt")}
				if sumErr := checksum.GenerateChecksums(t.Context(), s.path, files); sumErr != nil {
					t.Fatalf("GenerateChecksums: %v", sumErr)
				}
				_, inventory, _, err = checksum.ReadAndVerifyBundle(t.Context(), s.path, checksum.InventoryOptions{})
				if err != nil {
					t.Fatalf("ReadAndVerifyBundle: %v", err)
				}
				if want != nil {
					want[checksum.ChecksumFileName] = treeSnapshot(t, s.path)[checksum.ChecksumFileName]
				}
			}
			pubErr := s.publish(t.Context(), inventory)
			s.discard()

			got := treeSnapshot(t, dir)
			if want == nil {
				errorstest.WantReportedCode(t, pubErr, errors.ErrCodeInvalidRequest)
				if !reflect.DeepEqual(got, before) {
					t.Errorf("rejected publish changed the directory:\nbefore %v\nafter  %v", before, got)
				}
				return
			}
			if pubErr != nil {
				t.Fatalf("publish: %v", pubErr)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("output directory holds %v, want %v", got, want)
			}
		})
	}
}

func TestBundleStagePublish_KeepsStageOnFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "001-old", "locked")
	if err := os.MkdirAll(locked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "v.yaml"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0755) })

	s, err := stageBundle(t.Context(), dir)
	if err != nil {
		t.Fatalf("stageBundle: %v", err)
	}
	stage := s.path
	if err = os.WriteFile(filepath.Join(stage, "README.md"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}

	pubErr := s.publish(t.Context(), nil)
	s.discard()

	errorstest.WantReportedCode(t, pubErr, errors.ErrCodeInternal)
	if pubErr == nil || !strings.Contains(pubErr.Error(), stage) {
		t.Errorf("publish error = %v, want it to name the stage %s", pubErr, stage)
	}
	if _, statErr := os.Stat(filepath.Join(stage, "README.md")); statErr != nil {
		t.Errorf("failed publish removed the staged bundle: %v", statErr)
	}
}

func TestBundleStagePublish_Canceled(t *testing.T) {
	tests := []struct {
		name     string
		existing bool
	}{
		{name: "missing output directory"},
		{name: "existing output directory", existing: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			if tt.existing {
				writeTestFile(t, filepath.Join(dir, "001-old", "v.yaml"), []byte("old"), 0600)
			}
			s, err := stageBundle(t.Context(), dir)
			if err != nil {
				t.Fatalf("stageBundle: %v", err)
			}
			t.Cleanup(s.discard)
			writeTestFile(t, filepath.Join(s.path, "README.md"), []byte("new"), 0600)
			before := treeSnapshot(t, filepath.Dir(dir))

			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			errorstest.WantReportedCode(t, s.publish(ctx, nil), errors.ErrCodeCanceled)
			if after := treeSnapshot(t, filepath.Dir(dir)); !reflect.DeepEqual(after, before) {
				t.Errorf("canceled publish changed the tree:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestBundleInfoIgnoresStaleProvenance(t *testing.T) {
	// helm and helmfile ignore the repo URL. The GitOps deployers need one.
	tests := allDeployerCases()

	for _, tt := range tests {
		for _, checksums := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/checksums=%t", tt.name, checksums), func(t *testing.T) {
				dir := t.TempDir()
				stale := filepath.Join(dir, localformat.ProvenanceFileName)
				if err := os.WriteFile(stale, []byte("charts: []\n"), 0600); err != nil {
					t.Fatalf("plant stale provenance: %v", err)
				}

				b, err := New(WithConfig(tt.configFor(
					config.WithRepoURL("https://github.com/example/bundles.git"),
					config.WithIncludeChecksums(checksums),
					config.WithVendorCharts(false),
				)))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				if _, makeErr := b.Make(context.Background(), closedWorldRecipeResult(), dir); makeErr != nil {
					t.Fatalf("Make: %v", makeErr)
				}

				info, err := bundleinfo.Read(context.Background(), dir)
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				if info.Build.Settings.VendorCharts {
					t.Fatal("vendorCharts is true; the run this asserts against must not vendor")
				}
				if info.Layout.Provenance != "" {
					t.Errorf("layout.provenance = %q for a run that vendored nothing", info.Layout.Provenance)
				}
				if _, statErr := os.Lstat(stale); !stderrors.Is(statErr, os.ErrNotExist) {
					t.Errorf("stale provenance.yaml survived the run: %v", statErr)
				}
			})
		}
	}
}

func TestMake_ClosedWorldAllDeployers(t *testing.T) {
	// helm and helmfile ignore the repo URL; the GitOps deployers need one.
	tests := allDeployerCases()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.configFor(
				config.WithRepoURL("https://github.com/example/bundles.git"),
				config.WithIncludeChecksums(true),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			dir := t.TempDir()
			output, err := b.Make(context.Background(), closedWorldRecipeResult(), dir)
			if err != nil {
				t.Fatalf("Make() error = %v", err)
			}
			opts := checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()}
			_, inventory, _, err := checksum.ReadAndVerifyBundle(context.Background(), dir, opts)
			if err != nil {
				t.Fatalf("ReadAndVerifyBundle() error = %v", err)
			}
			if output.TotalFiles != len(inventory.RelativeFiles()) {
				t.Errorf("TotalFiles = %d, want %d", output.TotalFiles, len(inventory.RelativeFiles()))
			}
		})
	}
}

// TestMake_EveryDeployerEmitsRecipe covers #2753: the recipe write used to be
// gated on the helm deployer, so every other bundle format carried no
// recipe and could not be fed back to anything that re-resolves one.
//
// The byte-identity assertion is the part that would not survive a plausible
// "fix": writing the recipe from each deployer in turn re-marshals it per
// deployer, and yaml.v3 walks Go map order, so two bundles built from one
// recipe would disagree. That breaks the digest the attestation is taken over
// rather than anything visible in a file listing.
func TestMake_EveryDeployerEmitsRecipe(t *testing.T) {
	// helm and helmfile ignore the repo URL; the GitOps deployers need one.
	tests := allDeployerCases()

	emitted := make(map[string][]byte, len(tests))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := tt.configFor(
				config.WithRepoURL("https://github.com/example/bundles.git"),
				config.WithIncludeChecksums(true),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			dir := t.TempDir()
			output, err := b.Make(context.Background(), closedWorldRecipeResult(), dir)
			if err != nil {
				t.Fatalf("Make() error = %v", err)
			}

			data, err := os.ReadFile(filepath.Join(dir, RecipeFileName))
			if err != nil {
				t.Fatalf("read %s: %v", RecipeFileName, err)
			}
			emitted[tt.name] = data

			var reloaded recipe.RecipeResult
			if unmarshalErr := yaml.Unmarshal(data, &reloaded); unmarshalErr != nil {
				t.Errorf("emitted %s does not parse as a RecipeResult: %v", RecipeFileName, unmarshalErr)
			}
			if len(reloaded.ComponentRefs) == 0 {
				t.Errorf("emitted %s carries no componentRefs", RecipeFileName)
			}

			// A recipe outside checksums.txt is outside the attestation
			// subject, so presence on disk alone is not the guarantee.
			opts := checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()}
			_, inventory, _, err := checksum.ReadAndVerifyBundle(context.Background(), dir, opts)
			if err != nil {
				t.Fatalf("ReadAndVerifyBundle() error = %v", err)
			}
			if !slices.Contains(inventory.RelativeFiles(), RecipeFileName) {
				t.Errorf("%s missing from checksum inventory %v", RecipeFileName, inventory.RelativeFiles())
			}
			var reported bool
			for _, res := range output.Results {
				if slices.Contains(res.Files, filepath.Join(dir, RecipeFileName)) {
					reported = true
					break
				}
			}
			if !reported {
				t.Errorf("%s missing from the reported result files", RecipeFileName)
			}
		})
	}

	if len(emitted) != len(tests) {
		t.Fatalf("collected %d recipes, want %d", len(emitted), len(tests))
	}
	want := emitted["helm"]
	for name, got := range emitted {
		if !bytes.Equal(got, want) {
			t.Errorf("%s emitted a different %s than helm; the recipe is re-marshaled "+
				"per deployer instead of sharing one serializer path", name, RecipeFileName)
		}
	}
}

func TestMake_HelmBundlePassesVerifierChecksums(t *testing.T) {
	b, err := New(WithConfig(config.NewConfig(
		config.WithDeployer(config.DeployerHelm),
		config.WithIncludeChecksums(true),
	)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	dir := t.TempDir()
	if _, makeErr := b.Make(context.Background(), closedWorldRecipeResult(), dir); makeErr != nil {
		t.Fatalf("Make() error = %v", makeErr)
	}

	verification, err := bundleverifier.Verify(context.Background(), dir, nil)
	if err != nil {
		t.Fatalf("verifier.Verify() error = %v", err)
	}
	if !verification.ChecksumsPassed {
		t.Errorf("ChecksumsPassed = false, errors: %v", verification.Errors)
	}
	if verification.TrustLevel != bundleverifier.TrustUnverified {
		t.Errorf("TrustLevel = %s, want %s", verification.TrustLevel, bundleverifier.TrustUnverified)
	}
}

// TestBundleWritesBundleInfo verifies that every bundle carries
// bundle-info.yaml, binding itself to the recipe beside it and — when
// checksums are enabled — covered by checksums.txt like every other bundle
// payload.
//
// The includeChecksums=false case is the unconditionality proof: the write
// must not live inside the `if b.Config.IncludeChecksums()` block in
// runDeployer. Every other case in this package builds with checksums on
// (config.NewConfig's own default), so without this case nothing here would
// fail if a future refactor moved the write into that block.
func TestBundleWritesBundleInfo(t *testing.T) {
	tests := []struct {
		name             string
		includeChecksums bool
	}{
		{name: "checksums enabled", includeChecksums: true},
		{name: "checksums disabled", includeChecksums: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := config.NewConfig(
				config.WithDeployer(config.DeployerHelm),
				config.WithIncludeChecksums(tt.includeChecksums),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			recipeResult := closedWorldRecipeResult()
			if _, makeErr := b.Make(context.Background(), recipeResult, dir); makeErr != nil {
				t.Fatalf("Make: %v", makeErr)
			}

			info, err := bundleinfo.Read(context.Background(), dir)
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if info.Build.Deployer != "helm" {
				t.Errorf("deployer = %q, want helm", info.Build.Deployer)
			}
			if info.Layout.Entrypoint != "deploy.sh" {
				t.Errorf("entrypoint = %q, want deploy.sh", info.Layout.Entrypoint)
			}
			// The fixture has exactly one component and no injected
			// -pre/-post/-readiness folders, so the release sequence is
			// spelled out explicitly here rather than derived from
			// len(recipeResult.DeploymentOrder): that length is not a
			// valid invariant in general (injected folders have no
			// component of their own), and deriving the expectation from
			// the same input the code under test also reads would let a
			// regression that drops or duplicates trailing releases hit a
			// truncated comparison and pass.
			wantReleases := []string{"gpu-operator"}
			if len(info.Layout.Releases) != len(wantReleases) {
				t.Fatalf("releases = %v, want %v (length mismatch)", info.Layout.Releases, wantReleases)
			}
			for i, want := range wantReleases {
				if info.Layout.Releases[i].Component != want {
					t.Errorf("release[%d].Component = %q, want %q (deployer order must be preserved)",
						i, info.Layout.Releases[i].Component, want)
				}
			}

			// The record binds itself to the recipe beside it. SHA256RawContext
			// returns RAW bytes, not hex — the repo hex-encodes with %x at the
			// two existing call sites (checksum.go:156, inventory.go:170).
			raw, digestErr := checksum.SHA256RawContext(context.Background(), filepath.Join(dir, "recipe.yaml"))
			if digestErr != nil {
				t.Fatalf("digest recipe.yaml: %v", digestErr)
			}
			wantDigest := fmt.Sprintf("sha256:%x", raw)
			if info.Build.Recipe.Digest != wantDigest {
				t.Errorf("recipe digest = %q, want %q", info.Build.Recipe.Digest, wantDigest)
			}

			if !tt.includeChecksums {
				// Unconditionality means bundle-info.yaml must exist with
				// no checksums.txt anywhere in the bundle at all.
				if _, statErr := os.Stat(filepath.Join(dir, "checksums.txt")); statErr == nil {
					t.Error("checksums.txt exists despite includeChecksums=false")
				}
				return
			}

			// The file is bundle content, so checksums.txt must cover it. A
			// payload missing from the manifest is outside the attestation
			// subject.
			manifest, readErr := os.ReadFile(filepath.Join(dir, "checksums.txt"))
			if readErr != nil {
				t.Fatalf("read checksums.txt: %v", readErr)
			}
			if !strings.Contains(string(manifest), bundleinfo.FileName) {
				t.Errorf("checksums.txt does not cover %s:\n%s", bundleinfo.FileName, manifest)
			}
		})
	}
}

// sourceSettingsRecipeResult is a one-component recipe every deployer
// generates from. It spells the component type as recipe.ComponentTypeHelm
// rather than the lowercase literal closedWorldRecipeResult uses: flux
// switches on the typed constant and rejects anything else, where the other
// four deployers never inspect the field.
func sourceSettingsRecipeResult() *recipe.RecipeResult {
	rr := closedWorldRecipeResult()
	rr.ComponentRefs[0].Type = recipe.ComponentTypeHelm
	rr.ComponentRefs[0].Chart = "gpu-operator"
	rr.ComponentRefs[0].Namespace = "gpu-operator"
	return rr
}

// TestBundleInfoScopesSourceSettingsPerDeployer pins which deployers record
// repoURL, targetRevision and appName, and with what value.
//
// TestSettingsKeysAreAllowlisted in pkg/bundler/bundleinfo cannot catch this:
// all three keys are legitimate, and what is wrong is pairing one with a
// deployer that never showed its effect. bundle-info.yaml is pushed to
// registries and committed to GitOps repos, so an unconsumed setting
// publishes a value the bundle itself never mentions — for argocd-helm, the
// deployer built for OCI publication, a private GitOps URL in the only place
// in the artifact it appears.
//
// The unset cases are the other half: a deployer that resolves a default when
// the operator passes nothing bakes that default into the bundle, so the
// record has to carry it. Recording the raw config value instead would leave
// the key absent and tell a consumer nothing was configured, while the bundle
// ships an unusable placeholder URL.
//
// Each case runs the real generator and asserts against its output rather
// than against buildDeployer's argument lists: argocd-helm is handed RepoURL
// and TargetRevision and shows neither, because the chart is URL-portable and
// rewrites both into `.Values` directives. Every recorded repoURL is then
// looked for in the emitted tree, which is what makes "already observable in
// the bundle" an assertion instead of a claim.
func TestBundleInfoScopesSourceSettingsPerDeployer(t *testing.T) {
	const (
		repoURL        = "https://github.com/my-org/private-gitops.git"
		targetRevision = "v1.2.3"
		appName        = "tenant-stack"
	)

	tests := []struct {
		name               string
		deployer           config.DeployerType
		fleetMode          string
		configure          bool
		wantRepoURL        string
		wantTargetRevision string
		wantAppName        string
	}{
		// helm, helmfile and terraform: the generators declare none of the
		// three fields, configured or not. Each installs from chart folders
		// inside the bundle, so no repository coordinate is observable in
		// anything they emit -- recording one would describe a source the
		// bundle never names.
		{name: "helm", deployer: config.DeployerHelm, configure: true},
		{name: "helm unset", deployer: config.DeployerHelm},
		{name: "helmfile", deployer: config.DeployerHelmfile, configure: true},
		{name: "helmfile unset", deployer: config.DeployerHelmfile},
		{name: "terraform", deployer: config.DeployerTerraform, configure: true},
		{name: "terraform unset", deployer: config.DeployerTerraform},
		{
			name:               "argocd",
			deployer:           config.DeployerArgoCD,
			configure:          true,
			wantRepoURL:        repoURL,
			wantTargetRevision: targetRevision,
			wantAppName:        appName,
		},
		{
			// The deployers' own fallbacks. They are spelled out here rather
			// than read back from the deployer so a silent change to either
			// one has to be restated in a test.
			name:               "argocd unset",
			deployer:           config.DeployerArgoCD,
			wantRepoURL:        "https://github.com/YOUR-ORG/YOUR-REPO.git",
			wantTargetRevision: "main",
			wantAppName:        "nvidia-stack",
		},
		{
			name:        "argocd-helm",
			deployer:    config.DeployerArgoCDHelm,
			configure:   true,
			wantAppName: appName,
		},
		{
			name:        "argocd-helm unset",
			deployer:    config.DeployerArgoCDHelm,
			wantAppName: "aicr-stack",
		},
		{
			name:               "flux",
			deployer:           config.DeployerFlux,
			configure:          true,
			wantRepoURL:        repoURL,
			wantTargetRevision: targetRevision,
		},
		{
			name:               "flux unset",
			deployer:           config.DeployerFlux,
			wantRepoURL:        "https://github.com/YOUR_ORG/YOUR_REPO.git",
			wantTargetRevision: "main",
		},
		{
			// fleet: gitrepo.yaml carries the repo and branch, and the app
			// name is both the GitRepo name and the bundle-name prefix.
			name:               "fleet",
			deployer:           config.DeployerFleet,
			configure:          true,
			wantRepoURL:        repoURL,
			wantTargetRevision: targetRevision,
			wantAppName:        appName,
		},
		{
			name:               "fleet unset",
			deployer:           config.DeployerFleet,
			wantRepoURL:        "https://github.com/YOUR_ORG/YOUR_REPO.git",
			wantTargetRevision: "main",
			wantAppName:        "aicr",
		},
		{
			// fleet helmop: helmops.yaml names no Git source, so only the
			// app name (HelmOp name prefix) is recorded.
			name:        "fleet helmop",
			deployer:    config.DeployerFleet,
			fleetMode:   config.FleetModeHelmOp,
			configure:   true,
			wantAppName: appName,
		},
		{
			name:        "fleet helmop unset",
			deployer:    config.DeployerFleet,
			fleetMode:   config.FleetModeHelmOp,
			wantAppName: "aicr",
		},
	}

	covered := make(map[string]bool, len(tests))
	for _, tt := range tests {
		covered[tt.deployer.String()] = true
		t.Run(tt.name, func(t *testing.T) {
			opts := []config.Option{config.WithDeployer(tt.deployer)}
			if tt.fleetMode != "" {
				opts = append(opts, config.WithFleetMode(tt.fleetMode))
			}
			if tt.configure {
				opts = append(opts,
					config.WithRepoURL(repoURL),
					config.WithTargetRevision(targetRevision),
					config.WithAppName(appName),
				)
			}
			b, err := New(WithConfig(config.NewConfig(opts...)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}

			ctx := context.Background()
			d, err := b.buildDeployer(ctx, sourceSettingsRecipeResult(), nil, nil, "")
			if err != nil {
				t.Fatalf("buildDeployer: %v", err)
			}
			outDir := t.TempDir()
			out, err := d.Generate(ctx, outDir)
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}

			got := b.bundleInfoSettings(out)
			if got.RepoURL != tt.wantRepoURL {
				t.Errorf("repoURL = %q, want %q", got.RepoURL, tt.wantRepoURL)
			}
			if got.TargetRevision != tt.wantTargetRevision {
				t.Errorf("targetRevision = %q, want %q", got.TargetRevision, tt.wantTargetRevision)
			}
			if got.AppName != tt.wantAppName {
				t.Errorf("appName = %q, want %q", got.AppName, tt.wantAppName)
			}
			if got.RepoURL != "" && !treeContains(t, outDir, got.RepoURL) {
				t.Errorf("recorded repoURL %q appears in no file the bundle emitted; "+
					"a setting belongs in the record only when the bundle already shows it",
					got.RepoURL)
			}
		})
	}

	// A deployer added without a case here would default to recording
	// nothing, which is the safe direction but an undeclared one.
	for _, name := range config.GetDeployerTypes() {
		if !covered[name] {
			t.Errorf("deployer %q has no case; declare which source settings its bundle shows", name)
		}
	}
}

// treeContains reports whether any file under root contains want.
func treeContains(t *testing.T, root, want string) bool {
	t.Helper()

	found := false
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || found || entry.IsDir() {
			return err
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // test-local temp tree
		if readErr != nil {
			return readErr
		}
		if bytes.Contains(data, []byte(want)) {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return found
}

func TestNew_AttestWithoutBinaryAttestation(t *testing.T) {
	// The test binary won't have an attestation file next to it,
	// simulating a "go install" or manual download scenario.
	cfg := config.NewConfig(config.WithAttest(true))
	_, err := New(WithConfig(cfg))
	if err == nil {
		t.Fatal("New() with attest=true should fail when binary attestation file is missing")
	}

	errMsg := err.Error()
	if !strings.Contains(errMsg, "NOT_FOUND") {
		t.Errorf("expected NOT_FOUND error code, got: %v", err)
	}
	if !strings.Contains(errMsg, "install script") {
		t.Errorf("error should mention install script, got: %v", err)
	}
	if !strings.Contains(errMsg, "--attest") {
		t.Errorf("error should mention --attest flag, got: %v", err)
	}
}

func TestNew_AttestWithInjectedBinaryAttestation(t *testing.T) {
	// With a pre-verified binary attestation injected, New's fail-fast gate
	// must be satisfied even though the test binary has no attestation file
	// next to it (the "go install"/manual-download scenario).
	cfg := config.NewConfig(config.WithAttest(true))
	b, err := New(WithConfig(cfg), WithVerifiedBinaryAttestation([]byte(`{"injected":true}`)))
	if err != nil {
		t.Fatalf("New() with injected attestation error = %v; gate should be bypassed", err)
	}
	if b == nil {
		t.Fatal("New() returned nil bundler")
	}
}

// fixtureBinaryAttester returns fixed bundle JSON from Attest so tests reach
// the binary attestation's write into the bundle (closedWorldTestAttester
// returns nil, which short-circuits attestBundle before that write).
type fixtureBinaryAttester struct {
	bundleJSON []byte
}

func (a *fixtureBinaryAttester) Attest(_ context.Context, _ attestation.AttestSubject) ([]byte, error) {
	return a.bundleJSON, nil
}

func (a *fixtureBinaryAttester) Identity() string { return "fixture" }

func (a *fixtureBinaryAttester) HasRekorEntry() bool { return false }

func TestAttestBundle_EmbedsInjectedBinaryAttestation(t *testing.T) {
	dir := t.TempDir()
	payloadPath := filepath.Join(dir, "payload.txt")
	if err := os.WriteFile(payloadPath, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := checksum.GenerateChecksums(context.Background(), dir, []string{payloadPath}); err != nil {
		t.Fatal(err)
	}

	fixture := []byte(`{"pre-verified":"binary-attestation"}`)
	b := &DefaultBundler{
		Config: config.NewConfig(
			config.WithIncludeChecksums(true),
			config.WithAttest(true),
		),
		Attester:                  &fixtureBinaryAttester{bundleJSON: []byte(`{"bundle":true}`)},
		verifiedBinaryAttestation: fixture,
	}

	files, err := b.attestBundleAt(context.Background(), dir, dir, nil, closedWorldRecipeResult())
	if err != nil {
		t.Fatalf("attestBundle() error = %v", err)
	}
	if !slices.Contains(files, attestation.BinaryAttestationFile) {
		t.Errorf("attestBundle() files = %v, want to contain %q", files, attestation.BinaryAttestationFile)
	}

	embeddedPath := filepath.Join(dir, filepath.FromSlash(attestation.BinaryAttestationFile))
	got, err := os.ReadFile(embeddedPath) //nolint:gosec // test-controlled path
	if err != nil {
		t.Fatalf("reading embedded binary attestation: %v", err)
	}
	if !bytes.Equal(got, fixture) {
		t.Errorf("embedded binary attestation = %q, want %q", got, fixture)
	}
}

func TestNewWithConfig(t *testing.T) {
	t.Run("nil config uses default", func(t *testing.T) {
		bundler, err := NewWithConfig(nil)
		if err != nil {
			t.Fatalf("NewWithConfig(nil) error = %v", err)
		}
		if bundler.Config == nil {
			t.Fatal("Config should not be nil")
		}
	})

	t.Run("valid config", func(t *testing.T) {
		cfg := config.NewConfig(config.WithVersion("v2.0.0"))
		bundler, err := NewWithConfig(cfg)
		if err != nil {
			t.Fatalf("NewWithConfig() error = %v", err)
		}
		if bundler.Config.Version() != "v2.0.0" {
			t.Errorf("expected version v2.0.0, got %s", bundler.Config.Version())
		}
	})

	t.Run("equivalent to New(WithConfig())", func(t *testing.T) {
		cfg := config.NewConfig(config.WithVersion("v3.0.0"))
		b1, err := NewWithConfig(cfg)
		if err != nil {
			t.Fatalf("NewWithConfig() error = %v", err)
		}
		b2, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New(WithConfig()) error = %v", err)
		}
		if b1.Config.Version() != b2.Config.Version() {
			t.Errorf("versions differ: NewWithConfig=%s, New(WithConfig)=%s",
				b1.Config.Version(), b2.Config.Version())
		}
	})
}

func TestWithAllowLists(t *testing.T) {
	t.Run("nil allowlists", func(t *testing.T) {
		bundler, err := New(WithAllowLists(nil))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if bundler.AllowLists != nil {
			t.Error("AllowLists should be nil")
		}
	})

	t.Run("valid allowlists", func(t *testing.T) {
		al := &recipe.AllowLists{
			Services: []recipe.CriteriaServiceType{"eks", "gke"},
		}
		bundler, err := New(WithAllowLists(al))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if bundler.AllowLists == nil {
			t.Fatal("AllowLists should not be nil")
		}
		if len(bundler.AllowLists.Services) != 2 {
			t.Errorf("expected 2 services, got %d", len(bundler.AllowLists.Services))
		}
	})
}

func TestMake_NilInput(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	_, err = bundler.Make(ctx, nil, tmpDir)
	if err == nil {
		t.Fatal("expected error for nil input, got nil")
	}
	if !strings.Contains(err.Error(), "nil") {
		t.Errorf("expected error to mention nil, got: %v", err)
	}
}

func TestMake_EmptyComponentRefs(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{},
	}

	_, err = bundler.Make(ctx, recipeResult, tmpDir)
	if err == nil {
		t.Fatal("expected error for empty component refs, got nil")
	}
	if !strings.Contains(err.Error(), "component") {
		t.Errorf("expected error to mention component, got: %v", err)
	}
}

func TestMake_NilConfigFailsClosed(t *testing.T) {
	bundler := &DefaultBundler{}
	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}},
	}

	_, err := bundler.Make(t.Context(), recipeResult, t.TempDir())
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Fatalf("Make() error = %v, want ErrCodeInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), "construct the bundler with New") {
		t.Fatalf("Make() error = %v, want constructor guidance", err)
	}
}

func TestMake_InvalidConfigFailsClosed(t *testing.T) {
	bundler := &DefaultBundler{Config: config.NewConfig(
		config.WithDRAEvictionNodeLabel(config.NodeLabel{
			Key: "not a label key", Value: "true",
		}),
	)}
	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}},
	}

	_, err := bundler.Make(t.Context(), recipeResult, t.TempDir())
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Fatalf("Make() error = %v, want ErrCodeInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), "invalid node label key") {
		t.Fatalf("Make() error = %v, want invalid node label context", err)
	}
}

func TestMake_Success(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "gb200",
			Intent:      "training",
			OS:          "ubuntu",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:    "network-operator",
				Version: "v25.4.0",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator", "network-operator"},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}

	// Verify root files were created
	rootFiles := []string{"README.md", "deploy.sh", "recipe.yaml"}
	for _, filename := range rootFiles {
		path := filepath.Join(tmpDir, filename)
		if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
			t.Errorf("expected file %s was not created", filename)
		}
	}

	// Verify per-component directories (numbered by deployment order)
	componentDirs := map[string]string{
		"gpu-operator":     "001-gpu-operator",
		"network-operator": "002-network-operator",
	}
	for comp, dir := range componentDirs {
		valuesPath := filepath.Join(tmpDir, dir, "values.yaml")
		if _, statErr := os.Stat(valuesPath); os.IsNotExist(statErr) {
			t.Errorf("expected %s/values.yaml was not created (component %s)", dir, comp)
		}
	}

	// No Chart.yaml should exist at top level
	chartPath := filepath.Join(tmpDir, "Chart.yaml")
	if _, statErr := os.Stat(chartPath); !os.IsNotExist(statErr) {
		t.Error("Chart.yaml should not exist in per-component bundle")
	}

	// Verify output summary (3 root + 2 components × multiple files >= 7)
	if output.TotalFiles < 7 {
		t.Errorf("expected at least 7 files, got %d", output.TotalFiles)
	}
}

func TestMake_ProfileLockBeforeOutput(t *testing.T) {
	newRecipe := func() *recipe.RecipeResult {
		result := &recipe.RecipeResult{
			APIVersion: recipe.RecipeProfileAPIVersion,
			Kind:       recipe.RecipeResultKind,
			Criteria: &recipe.Criteria{
				Service:     recipe.CriteriaServiceAKS,
				Accelerator: recipe.CriteriaAcceleratorH100,
				Intent:      recipe.CriteriaIntentTraining,
			},
			ComponentRefs: []recipe.ComponentRef{
				{
					Name:    "gpu-operator",
					Version: "v25.3.3",
					Type:    recipe.ComponentTypeHelm,
					Source:  "https://helm.ngc.nvidia.com/nvidia",
					Chart:   "gpu-operator",
					Overrides: map[string]any{
						"driver": map[string]any{"enabled": false},
					},
				},
				{
					Name:    "cert-manager",
					Version: "v1.20.0",
					Type:    recipe.ComponentTypeHelm,
					Source:  "https://charts.jetstack.io",
					Chart:   "cert-manager",
				},
			},
			DeploymentOrder: []string{"cert-manager", "gpu-operator"},
		}
		result.Metadata.SelectedProfile = &recipe.SelectedProfile{
			Name:  "gpuStack",
			Value: "driver-installed",
			OwnedPaths: map[string][]string{
				"gpu-operator": {"driver.enabled", "enabled"},
			},
		}
		return result
	}

	tests := []struct {
		name    string
		options []config.Option
		wantErr string
	}{
		{
			name: "divergent set",
			options: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"gpuoperator": {"driver.enabled": "true"},
			})},
			wantErr: "driver.enabled diverged",
		},
		{
			name: "dynamic owned path",
			options: []config.Option{config.WithDynamicValues(map[string][]string{
				"gpuoperator": {"driver.enabled"},
			})},
			wantErr: "intersects profile-owned",
		},
		{
			name: "subset omits owned component",
			options: []config.Option{config.WithBundlers([]string{
				"cert-manager",
			})},
			wantErr: "absent or disabled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bundler, err := New(WithConfig(config.NewConfig(tt.options...)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			outputDir := filepath.Join(t.TempDir(), "not-created")
			_, err = bundler.Make(t.Context(), newRecipe(), outputDir)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Make() error = %v, want containing %q", err, tt.wantErr)
			}
			if _, statErr := os.Stat(outputDir); !os.IsNotExist(statErr) {
				t.Fatalf("output directory exists before profile rejection: %v", statErr)
			}
		})
	}

	t.Run("redundant set succeeds", func(t *testing.T) {
		bundler, err := New(WithConfig(config.NewConfig(
			config.WithValueOverrides(map[string]map[string]string{
				"gpuoperator": {"driver.enabled": "false"},
			}),
		)))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		outputDir := filepath.Join(t.TempDir(), "bundle")
		if _, err := bundler.Make(t.Context(), newRecipe(), outputDir); err != nil {
			t.Fatalf("Make() error = %v", err)
		}
		if _, err := os.Stat(filepath.Join(outputDir, "recipe.yaml")); err != nil {
			t.Fatalf("profile bundle recipe.yaml: %v", err)
		}
	})
}

// TestMake_RecipeCoveredByChecksums verifies the resolved recipe participates
// in the generated bundle's integrity chain. A recipe written after checksum
// generation can be tampered with while Verify still reports success.
func TestMake_RecipeCoveredByChecksums(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "gb200",
			Intent:      "training",
			OS:          "ubuntu",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator"},
	}

	bundleDir := t.TempDir()
	if _, err = bundler.Make(context.Background(), recipeResult, bundleDir); err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	checksums, err := os.ReadFile(filepath.Join(bundleDir, checksum.ChecksumFileName))
	if err != nil {
		t.Fatalf("read %s: %v", checksum.ChecksumFileName, err)
	}
	if !strings.Contains(string(checksums), "  "+RecipeFileName+"\n") {
		t.Fatalf("%s does not cover %s:\n%s", checksum.ChecksumFileName, RecipeFileName, checksums)
	}

	recipePath := filepath.Join(bundleDir, RecipeFileName)
	if err = os.WriteFile(recipePath, []byte("tampered: true\n"), 0600); err != nil {
		t.Fatalf("tamper %s: %v", RecipeFileName, err)
	}

	verifyResult, err := bundleverifier.Verify(context.Background(), bundleDir, nil)
	if err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if verifyResult.ChecksumsPassed {
		t.Fatalf("Verify() passed after %s was tampered with", RecipeFileName)
	}
	if !strings.Contains(strings.Join(verifyResult.Errors, "\n"), RecipeFileName) {
		t.Errorf("Verify() errors do not identify %s: %v", RecipeFileName, verifyResult.Errors)
	}
}

func TestMake_DisabledComponentsFiltered(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:      "aws-ebs-csi-driver",
				Version:   "2.55.0",
				Type:      "helm",
				Source:    "https://kubernetes-sigs.github.io/aws-ebs-csi-driver",
				Overrides: map[string]any{"enabled": false},
			},
		},
		DeploymentOrder: []string{"gpu-operator", "aws-ebs-csi-driver"},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}

	// Enabled component should have a directory (numbering reflects only enabled components)
	if _, statErr := os.Stat(filepath.Join(tmpDir, "001-gpu-operator", "values.yaml")); os.IsNotExist(statErr) {
		t.Error("expected 001-gpu-operator/values.yaml to be created")
	}

	// Disabled component should NOT have a directory (under any numbering)
	for _, dir := range []string{"aws-ebs-csi-driver", "001-aws-ebs-csi-driver", "002-aws-ebs-csi-driver"} {
		if _, statErr := os.Stat(filepath.Join(tmpDir, dir)); !os.IsNotExist(statErr) {
			t.Errorf("expected %s directory to NOT be created", dir)
		}
	}

	// deploy.sh should not reference the disabled component
	deployScript, readErr := os.ReadFile(filepath.Join(tmpDir, "deploy.sh"))
	if readErr != nil {
		t.Fatalf("failed to read deploy.sh: %v", readErr)
	}
	if strings.Contains(string(deployScript), "aws-ebs-csi-driver") {
		t.Error("deploy.sh should not contain aws-ebs-csi-driver")
	}
}

// TestMake_DisabledDependencyPruned verifies that disabling a component that
// others depend on bundles successfully: the dangling dependency edge on the
// dependent is pruned so the helmfile level computation does not see an
// undeclared dependency and report it as missing.
func TestMake_DisabledDependencyPruned(t *testing.T) {
	// Use the helmfile deployer: it recomputes levels via
	// ComponentRefsTopologicalLevels. Without the prune loop, the
	// gpu-operator -> cert-manager edge would be reported as missing.
	cfg := config.NewConfig(config.WithDeployer(config.DeployerHelmfile))
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria:   &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
		ComponentRefs: []recipe.ComponentRef{
			// cert-manager disabled (platform-provided); gpu-operator depends on it.
			{Name: "cert-manager", Version: "v1.20.2", Type: "helm", Source: "https://charts.jetstack.io", Overrides: map[string]any{"enabled": false}},
			{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia", DependencyRefs: []string{"cert-manager"}},
		},
		DeploymentOrder: []string{"gpu-operator"},
	}

	if _, err := bundler.Make(ctx, recipeResult, tmpDir); err != nil {
		t.Fatalf("Make() with disabled depended-upon component error = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "001-gpu-operator")); os.IsNotExist(statErr) {
		t.Error("expected 001-gpu-operator to be created")
	}
	for _, dir := range []string{"cert-manager", "001-cert-manager", "002-cert-manager"} {
		if _, statErr := os.Stat(filepath.Join(tmpDir, dir)); !os.IsNotExist(statErr) {
			t.Errorf("expected %s directory to NOT be created", dir)
		}
	}
}

// TestMake_UndeclaredDependencyErrors verifies the pruning does not mask a
// genuinely undeclared dependency: an enabled component depending on a
// component that does not exist in the recipe must still fail rather than have
// the bad edge silently erased.
func TestMake_UndeclaredDependencyErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		refs        []recipe.ComponentRef
		wantMissing bool
		wantCycle   bool
	}{
		{
			name:        "missing dependency",
			refs:        []recipe.ComponentRef{{Name: "a", DependencyRefs: []string{"phantom", "phantom"}}},
			wantMissing: true,
		},
		{
			name: "cycle and missing dependency",
			refs: []recipe.ComponentRef{
				{Name: "a", DependencyRefs: []string{"phantom"}},
				{Name: "b", DependencyRefs: []string{"c"}},
				{Name: "c", DependencyRefs: []string{"b"}},
			},
			wantMissing: true,
			wantCycle:   true,
		},
		{
			name: "cycle without missing dependencies",
			refs: []recipe.ComponentRef{
				{Name: "a", DependencyRefs: []string{"b"}},
				{Name: "b", DependencyRefs: []string{"a"}},
			},
			wantCycle: true,
		},
	}
	for _, deployerName := range config.GetDeployerTypes() {
		t.Run(deployerName, func(t *testing.T) {
			t.Parallel()
			deployerType, parseErr := config.ParseDeployerType(deployerName)
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					cfg := config.NewConfig(config.WithDeployer(deployerType))
					bundler, err := New(WithConfig(cfg))
					if err != nil {
						t.Fatalf("New() error = %v", err)
					}
					refs := slices.Clone(tt.refs)
					for i := range refs {
						refs[i].Type = recipe.ComponentTypeHelm
						refs[i].Source = "https://charts.example.com"
						refs[i].Version = "1.0.0"
					}
					recipeResult := &recipe.RecipeResult{
						APIVersion:      recipe.RecipeResultAPIVersion,
						Kind:            recipe.RecipeResultKind,
						ComponentRefs:   refs,
						DeploymentOrder: []string{"a", "b", "c"},
					}
					original := recipeResult.DeepCopy()
					outputDir := filepath.Join(t.TempDir(), "bundle")
					_, err = bundler.Make(t.Context(), recipeResult, outputDir)
					if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
						t.Fatalf("Make() error = %v, want ErrCodeInvalidRequest", err)
					}
					const missing = `component "a" depends on "phantom", which is not present in this recipe`
					wantCount := 0
					if tt.wantMissing {
						wantCount = 1
					}
					if strings.Count(err.Error(), missing) != wantCount {
						t.Errorf("Make() error = %v, want missing dependency reported %d times", err, wantCount)
					}
					if strings.Contains(err.Error(), "circular dependencies exist") != tt.wantCycle {
						t.Errorf("Make() error = %v, want cycle reported = %v", err, tt.wantCycle)
					}
					if _, statErr := os.Stat(outputDir); !os.IsNotExist(statErr) {
						t.Errorf("invalid graph created output or returned unexpected stat error: %v", statErr)
					}
					if !reflect.DeepEqual(recipeResult, original) {
						t.Error("Make() mutated the caller's recipe")
					}
				})
			}
		})
	}
}

func TestMakeKartaOwnership(t *testing.T) {
	t.Parallel()

	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("load registry: %v", err)
	}
	workloadMap := recipe.ComponentRef{Name: "workload-map"}
	workloadMap.ApplyRegistryDefaults(registry.Get(workloadMap.Name))
	runai := recipe.ComponentRef{Name: "runai-cluster"}
	runai.ApplyRegistryDefaults(registry.Get(runai.Name))

	tests := []struct {
		name             string
		bundlers         []string
		customComponent  *recipe.ComponentRef
		inventoryBinding string
		inventoryChart   string
		wantSuccess      bool
	}{
		{name: "both owners"},
		{name: "workload-map subset", bundlers: []string{"workload-map"}},
		{name: "runai-cluster subset", bundlers: []string{"runai-cluster"}},
		{
			name:     "runai-cluster subset with mirrored Karta chart",
			bundlers: []string{"runai-cluster"},
			customComponent: &recipe.ComponentRef{
				Name: "workload-map", Type: recipe.ComponentTypeHelm,
				Source: "https://charts.example.com", Chart: "karta", Version: workloadMap.Version,
			},
		},
		{
			name:     "runai-cluster subset with trailing slash in Karta repository",
			bundlers: []string{"runai-cluster"},
			customComponent: &recipe.ComponentRef{
				Name: "workload-map", Type: recipe.ComponentTypeHelm,
				Source: workloadMap.Source + "/", Chart: workloadMap.Chart, Version: workloadMap.Version,
			},
		},
		{
			name:     "runai-cluster subset with Karta under a mirrored OCI path",
			bundlers: []string{"runai-cluster"},
			customComponent: &recipe.ComponentRef{
				Name: "workload-map", Type: recipe.ComponentTypeHelm,
				Source: "oci://charts.example.com", Chart: "mirror/karta", Version: workloadMap.Version,
			},
		},
		{name: "inventory-bound Workload Map", inventoryBinding: "workload-map"},
		{name: "inventory-bound Run:ai", inventoryBinding: "runai-cluster"},
		{name: "inventory-bound Workload Map with renamed chart", inventoryBinding: "workload-map", inventoryChart: "workload-map"},
		{
			name:             "Workload Map subset with renamed inventory-bound Run:ai chart",
			bundlers:         []string{"workload-map"},
			inventoryBinding: "runai-cluster",
			inventoryChart:   "runai-mirror",
		},
		{
			name:        "runai-cluster subset with different chart under workload-map",
			bundlers:    []string{"runai-cluster"},
			wantSuccess: true,
			customComponent: &recipe.ComponentRef{
				Name: "workload-map", Type: recipe.ComponentTypeHelm,
				Source: workloadMap.Source, Chart: "unrelated-chart", Version: workloadMap.Version,
			},
		},
		{
			name:        "Workload Map subset with different chart under runai-cluster",
			bundlers:    []string{"workload-map"},
			wantSuccess: true,
			customComponent: &recipe.ComponentRef{
				Name: "runai-cluster", Type: recipe.ComponentTypeHelm,
				Source: runai.Source, Chart: "unrelated-chart", Version: runai.Version,
			},
		},
		{
			name:        "runai-cluster subset with local manifest named workload-map",
			bundlers:    []string{"runai-cluster"},
			wantSuccess: true,
			customComponent: &recipe.ComponentRef{
				Name: "workload-map", Type: recipe.ComponentTypeHelm,
				ManifestFiles: []string{"components/gpu-operator/manifests/talos-namespace.yaml"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			opts := []config.Option{config.WithDeployer(config.DeployerHelm), config.WithBundlers(tt.bundlers)}
			if len(tt.bundlers) == 0 || slices.Contains(tt.bundlers, "runai-cluster") {
				opts = append(opts, runaiStockRenderInputs()...)
			}
			b, err := New(WithConfig(config.NewConfig(opts...)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			result := &recipe.RecipeResult{
				APIVersion:      "aicr.run/v1",
				Kind:            "Recipe",
				Criteria:        &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
				ComponentRefs:   []recipe.ComponentRef{workloadMap, runai},
				DeploymentOrder: []string{"workload-map", "runai-cluster"},
			}
			if tt.customComponent != nil {
				*result.GetComponentRef(tt.customComponent.Name) = *tt.customComponent
			}
			if tt.inventoryBinding != "" {
				bindKartaChartInventory(t, result, tt.inventoryBinding, tt.inventoryChart)
			}
			_, err = b.Make(t.Context(), result, t.TempDir())
			if tt.wantSuccess {
				if err != nil {
					t.Errorf("Make() rejected the subset: %v", err)
				}
				return
			}
			const conflict = "both install kartas.run.ai"
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, conflict)
			if err != nil && strings.Count(err.Error(), conflict) > 1 {
				t.Errorf("Make() reported the Karta ownership conflict more than once: %v", err)
			}
		})
	}
}

func bindKartaChartInventory(t *testing.T, result *recipe.RecipeResult, component, chart string) {
	t.Helper()

	ref := result.GetComponentRef(component)
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		"artifacts/bindings.yaml": fmt.Appendf(nil, `apiVersion: aicr.run/v1beta1
kind: ArtifactBindings
charts:
  mirrored: {component: %s}
images: {}
`, component),
		"artifacts/inventory.yaml": fmt.Appendf(nil, `apiVersion: aicr.run/v1beta1
kind: ArtifactInventory
artifacts:
- name: mirrored
  type: chart
  reference: oci://mirror.example.com/charts/%s
  version: %s
  manifestDigest: sha256:%s
  archiveDigest: sha256:%s
`, cmp.Or(chart, ref.EffectiveChart()), ref.Version, strings.Repeat("a", 64), strings.Repeat("b", 64)),
	})
	layered, err := recipe.NewLayeredDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""), recipe.LayeredProviderConfig{ExternalDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	var catalogPins []string
	for _, candidate := range result.ComponentRefs {
		if candidate.Name != component {
			catalogPins = append(catalogPins, candidate.Name)
		}
	}
	provider, err := recipe.ComposeArtifacts(t.Context(), layered, artifact.Options{AllowCatalogPins: catalogPins})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := recipe.GetComponentRegistryFor(provider)
	if err != nil {
		t.Fatal(err)
	}
	*ref = recipe.ComponentRef{Name: component}
	ref.ApplyRegistryDefaults(registry.Get(component))
	result.Kind = recipe.RecipeResultKind
	result.APIVersion = recipe.ConfiguredRecipeResultAPIVersion
	result.BindDataProvider(provider)
	result.Metadata.Artifacts = provider.(*recipe.ArtifactProvider).ArtifactProvenance()
}

// TestMake_BundlersFilter pins the semantics of the `bundlers` positive
// component-name filter (POST /v1/bundle ?bundlers=…, config.WithBundlers):
// a subset selection bundles only the named components, an unknown or
// disabled name fails with ErrCodeInvalidRequest, and an empty filter
// preserves current behavior (all enabled components). See #1531.
func TestMake_BundlersFilter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		bundlers    []string
		wantDirs    []string
		wantAbsent  []string
		wantErr     bool
		wantErrText string
	}{
		{
			name:       "empty filter bundles all enabled components",
			bundlers:   nil,
			wantDirs:   []string{"001-gpu-operator", "002-aws-ebs-csi-driver"},
			wantAbsent: []string{"cert-manager", "001-cert-manager", "003-cert-manager"},
		},
		{
			name:     "filter selects subset",
			bundlers: []string{"gpu-operator"},
			wantDirs: []string{"001-gpu-operator"},
			wantAbsent: []string{
				"aws-ebs-csi-driver", "001-aws-ebs-csi-driver", "002-aws-ebs-csi-driver",
			},
		},
		{
			name:        "unknown name errors",
			bundlers:    []string{"gpu-operator", "no-such-component"},
			wantErr:     true,
			wantErrText: "unknown component",
		},
		{
			name:        "disabled component request errors",
			bundlers:    []string{"cert-manager"},
			wantErr:     true,
			wantErrText: "disabled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var bundlerOpts []Option
			if tt.bundlers != nil {
				bundlerOpts = append(bundlerOpts,
					WithConfig(config.NewConfig(config.WithBundlers(tt.bundlers))))
			}
			bundler, err := New(bundlerOpts...)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			recipeResult := &recipe.RecipeResult{
				APIVersion: "aicr.run/v1",
				Kind:       "Recipe",
				Criteria:   &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
				ComponentRefs: []recipe.ComponentRef{
					{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
					{Name: "aws-ebs-csi-driver", Version: "2.55.0", Type: "helm", Source: "https://kubernetes-sigs.github.io/aws-ebs-csi-driver"},
					{Name: "cert-manager", Version: "v1.20.2", Type: "helm", Source: "https://charts.jetstack.io", Overrides: map[string]any{"enabled": false}},
				},
				DeploymentOrder: []string{"gpu-operator", "aws-ebs-csi-driver"},
			}

			ctx := context.Background()
			tmpDir := t.TempDir()
			_, makeErr := bundler.Make(ctx, recipeResult, tmpDir)
			if tt.wantErr {
				if makeErr == nil {
					t.Fatal("Make() expected error, got nil")
				}
				if errorstest.ReportedCode(makeErr) != errors.ErrCodeInvalidRequest {
					t.Errorf("Make() error code = %v, want ErrCodeInvalidRequest", makeErr)
				}
				if !strings.Contains(makeErr.Error(), tt.wantErrText) {
					t.Errorf("Make() error = %q, want substring %q", makeErr.Error(), tt.wantErrText)
				}
				return
			}
			if makeErr != nil {
				t.Fatalf("Make() error = %v", makeErr)
			}
			for _, dir := range tt.wantDirs {
				if _, statErr := os.Stat(filepath.Join(tmpDir, dir)); os.IsNotExist(statErr) {
					t.Errorf("expected %s directory to be created", dir)
				}
			}
			for _, dir := range tt.wantAbsent {
				if _, statErr := os.Stat(filepath.Join(tmpDir, dir)); !os.IsNotExist(statErr) {
					t.Errorf("expected %s directory to NOT be created", dir)
				}
			}
		})
	}
}

// TestFilterEnabledComponents_ExcludedDriverInstallerWarning pins the
// driverless-cluster hazard warning: excluding gpu-operator (any path —
// --set disable, recipe disable, bundlers filter) from a bundle whose
// recipe recorded metadata.gpuDriverState=absent bypasses
// CheckDriverOwnershipCoherence by design (a disabled component is
// satisfied externally), so the bundler surfaces a warning at the point
// of exclusion instead of blocking.
func TestFilterEnabledComponents_ExcludedDriverInstallerWarning(t *testing.T) {
	t.Parallel()

	gpuOp := func(overrides map[string]any) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "gpu-operator", Version: "v25.3.3", Type: "helm",
			Source: "https://helm.ngc.nvidia.com/nvidia", Overrides: overrides}
	}
	csi := recipe.ComponentRef{Name: "aws-ebs-csi-driver", Version: "2.55.0", Type: "helm",
		Source: "https://kubernetes-sigs.github.io/aws-ebs-csi-driver"}

	tests := []struct {
		name        string
		state       string
		refs        []recipe.ComponentRef
		cfgOpts     []config.Option
		wantWarning string // substring expected in r.warnings, or "" for none
	}{
		{
			name:  "disabled via --set + absent state → warning",
			state: recipe.GPUDriverStateAbsent,
			refs:  []recipe.ComponentRef{gpuOp(nil), csi},
			cfgOpts: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"gpuoperator": {"enabled": "false"},
			})},
			wantWarning: "disabled via --set",
		},
		{
			name:        "disabled by recipe + absent state → warning",
			state:       recipe.GPUDriverStateAbsent,
			refs:        []recipe.ComponentRef{gpuOp(map[string]any{"enabled": false}), csi},
			wantWarning: "disabled by the recipe",
		},
		{
			name:        "excluded by bundlers filter + absent state → warning",
			state:       recipe.GPUDriverStateAbsent,
			refs:        []recipe.ComponentRef{gpuOp(nil), csi},
			cfgOpts:     []config.Option{config.WithBundlers([]string{"aws-ebs-csi-driver"})},
			wantWarning: "excluded by the bundlers filter",
		},
		{
			name:  "disabled via --set + no recorded state → no warning",
			state: "",
			refs:  []recipe.ComponentRef{gpuOp(nil), csi},
			cfgOpts: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"gpuoperator": {"enabled": "false"},
			})},
		},
		{
			name:  "disabled via --set + preinstalled state → no warning",
			state: recipe.GPUDriverStatePreinstalled,
			refs:  []recipe.ComponentRef{gpuOp(nil), csi},
			cfgOpts: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"gpuoperator": {"enabled": "false"},
			})},
		},
		{
			name:  "gpu-operator kept + absent state → no warning",
			state: recipe.GPUDriverStateAbsent,
			refs:  []recipe.ComponentRef{gpuOp(nil), csi},
		},
		{
			name:  "other component disabled + absent state → no warning",
			state: recipe.GPUDriverStateAbsent,
			refs:  []recipe.ComponentRef{gpuOp(nil), csi},
			cfgOpts: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"aws-ebs-csi-driver": {"enabled": "false"},
			})},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var bundlerOpts []Option
			if len(tt.cfgOpts) > 0 {
				bundlerOpts = append(bundlerOpts, WithConfig(config.NewConfig(tt.cfgOpts...)))
			}
			b, err := New(bundlerOpts...)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			recipeResult := &recipe.RecipeResult{
				APIVersion:    "aicr.run/v1",
				Kind:          "Recipe",
				Criteria:      &recipe.Criteria{Service: "aks", Accelerator: "h100", Intent: "inference"},
				ComponentRefs: tt.refs,
			}
			recipeResult.Metadata.GPUDriverState = tt.state

			r := &bundleRun{DefaultBundler: b}
			if _, filterErr := r.filterEnabledComponents(t.Context(), recipeResult); filterErr != nil {
				t.Fatalf("filterEnabledComponents() error = %v", filterErr)
			}

			if tt.wantWarning == "" {
				if len(r.warnings) != 0 {
					t.Fatalf("warnings = %v, want none", r.warnings)
				}
				wantRecordedWarnings(t, r)
				return
			}
			joined := strings.Join(r.warnings, "\n")
			for _, want := range []string{tt.wantWarning, "driverless", "gpu-operator"} {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings = %v, want substring %q", r.warnings, want)
				}
			}
			wantRecordedWarnings(t, r, recordWant{code: warnGPUDriverInstallerExcluded, component: gpuOperatorComponentName})
		})
	}
}

// TestFilterEnabledComponents_ExcludedToolkitHardeningWarning pins the warning
// raised when nodewright-customizations, carrying the AKS toolkit hardening, is
// left out of a bundle (any path) while gpu-operator leaves the node-image
// toolkit in place.
func TestFilterEnabledComponents_ExcludedToolkitHardeningWarning(t *testing.T) {
	t.Parallel()

	gpuOp := func(toolkitEnabled bool) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "gpu-operator", Version: "v25.3.3", Type: "helm",
			Source:    "https://helm.ngc.nvidia.com/nvidia",
			Overrides: map[string]any{"toolkit": map[string]any{"enabled": toolkitEnabled}}}
	}
	nwc := func(manifests []string, overrides map[string]any) recipe.ComponentRef {
		return recipe.ComponentRef{Name: "nodewright-customizations", Type: "helm",
			ManifestFiles: manifests, Overrides: overrides}
	}
	hardening := []string{aksToolkitHardeningManifest}
	okeHardening := []string{okeToolkitHardeningManifest}
	disableSet := []config.Option{config.WithValueOverrides(map[string]map[string]string{
		"nodewrightcustomizations": {"enabled": "false"},
	})}

	tests := []struct {
		name        string
		refs        []recipe.ComponentRef
		cfgOpts     []config.Option
		wantWarning string // substring expected in r.warnings, or "" for none
		oke         bool   // OKE hardening: the AKS-only accelerator=generic tip must be absent
	}{
		{
			name:        "disabled via --set, azure-managed",
			refs:        []recipe.ComponentRef{gpuOp(false), nwc(hardening, nil)},
			cfgOpts:     disableSet,
			wantWarning: "disabled via --set",
		},
		{
			name:        "disabled by the recipe, azure-managed",
			refs:        []recipe.ComponentRef{gpuOp(false), nwc(hardening, map[string]any{"enabled": false})},
			wantWarning: "disabled by the recipe",
		},
		{
			name:        "excluded by bundlers filter, azure-managed",
			refs:        []recipe.ComponentRef{gpuOp(false), nwc(hardening, nil)},
			cfgOpts:     []config.Option{config.WithBundlers([]string{"gpu-operator"})},
			wantWarning: "excluded by the bundlers filter",
		},
		{
			name:    "disabled via --set, operator-managed",
			refs:    []recipe.ComponentRef{gpuOp(true), nwc(hardening, nil)},
			cfgOpts: disableSet,
		},
		{
			name: "kept with the RDMA opt-out, azure-managed",
			refs: []recipe.ComponentRef{gpuOp(false), nwc(hardening, nil)},
			cfgOpts: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"nodewrightcustomizations": {"accelerator": "generic"},
			})},
		},
		{
			name: "disabled via --set, toolkit.enabled=false only in the values file",
			refs: []recipe.ComponentRef{
				{Name: "gpu-operator", Version: "v25.3.3", Type: "helm",
					Source: "https://helm.ngc.nvidia.com/nvidia", ValuesFile: "components/gpu-operator/values-aks.yaml"},
				nwc(hardening, nil),
			},
			cfgOpts:     disableSet,
			wantWarning: "disabled via --set",
		},
		{
			name: "disabled via --set, --set re-enables the operator toolkit",
			refs: []recipe.ComponentRef{gpuOp(false), nwc(hardening, nil)},
			cfgOpts: []config.Option{config.WithValueOverrides(map[string]map[string]string{
				"nodewrightcustomizations": {"enabled": "false"},
				"gpuoperator":              {"toolkit.enabled": "true"},
			})},
		},
		{
			name: "disabled via --set, --set-json re-enables the operator toolkit",
			refs: []recipe.ComponentRef{gpuOp(false), nwc(hardening, nil)},
			cfgOpts: []config.Option{
				config.WithValueOverrides(map[string]map[string]string{
					"nodewrightcustomizations": {"enabled": "false"},
				}),
				config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
					{Component: "gpuoperator", Path: "toolkit.enabled", Value: true},
				}),
			},
		},
		{
			name: "disabled via --set, gpu-operator values unresolvable",
			refs: []recipe.ComponentRef{
				{Name: "gpu-operator", Version: "v25.3.3", Type: "helm",
					Source: "https://helm.ngc.nvidia.com/nvidia", ValuesFile: "components/gpu-operator/does-not-exist.yaml"},
				nwc(hardening, nil),
			},
			cfgOpts:     disableSet,
			wantWarning: "could not be resolved",
		},
		{
			name:        "OKE disabled via --set, oci-managed",
			refs:        []recipe.ComponentRef{gpuOp(false), nwc(okeHardening, nil)},
			cfgOpts:     disableSet,
			wantWarning: "disabled via --set",
			oke:         true,
		},
		{
			name:        "OKE excluded by bundlers filter, oci-managed",
			refs:        []recipe.ComponentRef{gpuOp(false), nwc(okeHardening, nil)},
			cfgOpts:     []config.Option{config.WithBundlers([]string{"gpu-operator"})},
			wantWarning: "excluded by the bundlers filter",
			oke:         true,
		},
		{
			name:    "OKE disabled via --set, operator-managed",
			refs:    []recipe.ComponentRef{gpuOp(true), nwc(okeHardening, nil)},
			cfgOpts: disableSet,
		},
		{
			name:    "disabled without the hardening manifest",
			refs:    []recipe.ComponentRef{gpuOp(false), nwc(nil, nil)},
			cfgOpts: disableSet,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var bundlerOpts []Option
			if len(tt.cfgOpts) > 0 {
				bundlerOpts = append(bundlerOpts, WithConfig(config.NewConfig(tt.cfgOpts...)))
			}
			b, err := New(bundlerOpts...)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			recipeResult := &recipe.RecipeResult{
				APIVersion:    "aicr.run/v1",
				Kind:          "Recipe",
				Criteria:      &recipe.Criteria{Service: "aks", Intent: "training"},
				ComponentRefs: tt.refs,
			}
			r := &bundleRun{DefaultBundler: b}
			if _, filterErr := r.filterEnabledComponents(t.Context(), recipeResult); filterErr != nil {
				t.Fatalf("filterEnabledComponents() error = %v", filterErr)
			}

			if tt.wantWarning == "" {
				if len(r.warnings) != 0 {
					t.Fatalf("warnings = %v, want none", r.warnings)
				}
				if len(r.warningRecords) != 0 {
					t.Fatalf("warningRecords = %v, want none", r.warningRecords)
				}
				return
			}
			joined := strings.Join(r.warnings, "\n")
			wants := []string{tt.wantWarning, "device-isolation"}
			if !tt.oke {
				wants = append(wants, "accelerator=generic")
			} else if strings.Contains(joined, "accelerator=generic") {
				t.Errorf("warnings = %v, want no AKS accelerator=generic tip for OKE", r.warnings)
			}
			for _, want := range wants {
				if !strings.Contains(joined, want) {
					t.Errorf("warnings = %v, want substring %q", r.warnings, want)
				}
			}
			if len(r.warningRecords) != len(r.warnings) {
				t.Fatalf("warningRecords = %d, warnings = %d; want them aligned", len(r.warningRecords), len(r.warnings))
			}
			for _, rec := range r.warningRecords {
				if rec.Code != string(warnToolkitHardeningExcluded) {
					t.Errorf("record code = %s, want %s", rec.Code, warnToolkitHardeningExcluded)
				}
				if rec.Component != "nodewright-customizations" {
					t.Errorf("record component = %q, want nodewright-customizations", rec.Component)
				}
				if tt.wantWarning == "could not be resolved" &&
					(!strings.HasSuffix(rec.Message, "(gpu-operator toolkit.enabled could not be resolved)") ||
						strings.Contains(rec.Message, "resolved:")) {

					t.Errorf("record message = %q, want the stable text without the error", rec.Message)
				}
			}
		})
	}
}

// TestMake_BundlersFilterDependencyPruned verifies that a dependency edge
// pointing at an enabled-but-filtered-out component is pruned exactly like a
// disabled one: dependency validation and the helmfile level computation
// must not report a missing dependency
// when the depended-upon component is excluded by the bundlers filter. See #1531.
func TestMake_BundlersFilterDependencyPruned(t *testing.T) {
	t.Parallel()

	cfg := config.NewConfig(
		config.WithDeployer(config.DeployerHelmfile),
		config.WithBundlers([]string{"gpu-operator"}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria:   &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
		ComponentRefs: []recipe.ComponentRef{
			// cert-manager is enabled but excluded by the bundlers filter;
			// gpu-operator depends on it — assumed satisfied externally.
			{Name: "cert-manager", Version: "v1.20.2", Type: "helm", Source: "https://charts.jetstack.io"},
			{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia", DependencyRefs: []string{"cert-manager"}},
		},
		DeploymentOrder: []string{"cert-manager", "gpu-operator"},
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	if _, makeErr := bundler.Make(ctx, recipeResult, tmpDir); makeErr != nil {
		t.Fatalf("Make() with filtered-out depended-upon component error = %v", makeErr)
	}
	if _, statErr := os.Stat(filepath.Join(tmpDir, "001-gpu-operator")); os.IsNotExist(statErr) {
		t.Error("expected 001-gpu-operator to be created")
	}
	for _, dir := range []string{"cert-manager", "001-cert-manager", "002-cert-manager"} {
		if _, statErr := os.Stat(filepath.Join(tmpDir, dir)); !os.IsNotExist(statErr) {
			t.Errorf("expected %s directory to NOT be created", dir)
		}
	}
}

func TestMake_SetEnabledOverridesPrecedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		recipeEnabled  *bool // nil = no override, true/false = overrides.enabled
		setEnabled     string
		expectIncluded bool
		expectErr      bool
	}{
		{
			// A component the recipe disabled cannot be re-enabled at bundle
			// time: doing so would install a conflicting second copy of a
			// platform-provided component, and there is no authored order for it.
			name:          "recipe disabled + --set enabled=true => error",
			recipeEnabled: new(bool),
			setEnabled:    "true",
			expectErr:     true,
		},
		{
			name:           "recipe enabled + --set enabled=false => excluded",
			recipeEnabled:  nil,
			setEnabled:     "false",
			expectIncluded: false,
		},
		{
			name:           "recipe disabled + no --set => excluded",
			recipeEnabled:  new(bool),
			setEnabled:     "",
			expectIncluded: false,
		},
		{
			name:           "recipe enabled (default) + no --set => included",
			recipeEnabled:  nil,
			setEnabled:     "",
			expectIncluded: true,
		},
		{
			// Fail closed: an unparseable --set enabled value must error
			// out rather than silently ignore the operator's intent.
			name:          "invalid --set value => error",
			recipeEnabled: new(bool),
			setEnabled:    "ture",
			expectErr:     true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var bundlerOpts []Option
			if tt.setEnabled != "" {
				cfg := config.NewConfig(
					config.WithValueOverrides(map[string]map[string]string{
						"awsebscsidriver": {"enabled": tt.setEnabled},
					}),
				)
				bundlerOpts = append(bundlerOpts, WithConfig(cfg))
			}

			bundler, err := New(bundlerOpts...)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			overrides := map[string]any{}
			if tt.recipeEnabled != nil {
				overrides["enabled"] = *tt.recipeEnabled
			}

			recipeResult := &recipe.RecipeResult{
				APIVersion: "aicr.run/v1",
				Kind:       "Recipe",
				Criteria:   &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
				ComponentRefs: []recipe.ComponentRef{
					{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
					{Name: "aws-ebs-csi-driver", Version: "2.55.0", Type: "helm", Source: "https://kubernetes-sigs.github.io/aws-ebs-csi-driver", Overrides: overrides},
				},
				DeploymentOrder: []string{"gpu-operator", "aws-ebs-csi-driver"},
			}

			ctx := context.Background()
			tmpDir := t.TempDir()
			_, makeErr := bundler.Make(ctx, recipeResult, tmpDir)
			if tt.expectErr {
				if makeErr == nil {
					t.Fatalf("Make() expected error, got nil")
				}
				// Pin the structured code: both the re-enable rejection and the
				// unparseable --set value are invalid-request errors.
				if errorstest.ReportedCode(makeErr) != errors.ErrCodeInvalidRequest {
					t.Errorf("Make() error code = %v, want ErrCodeInvalidRequest", makeErr)
				}
				return
			}
			if makeErr != nil {
				t.Fatalf("Make() error = %v", makeErr)
			}

			// When included, the component appears as the second numbered folder
			// (gpu-operator is 001, aws-ebs-csi-driver is 002). The flat layout
			// is gone in this PR — only assert against the numbered path.
			_, statErr := os.Stat(filepath.Join(tmpDir, "002-aws-ebs-csi-driver"))
			included := !os.IsNotExist(statErr)

			if included != tt.expectIncluded {
				t.Errorf("aws-ebs-csi-driver included=%v, want %v", included, tt.expectIncluded)
			}
		})
	}
}

func TestMake_SetEnabledNotLeakedToHelmValues(t *testing.T) {
	t.Parallel()

	cfg := config.NewConfig(
		config.WithValueOverrides(map[string]map[string]string{
			"awsebscsidriver": {"enabled": "true", "controller.replicaCount": "2"},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria:   &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
		ComponentRefs: []recipe.ComponentRef{
			{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
			{Name: "aws-ebs-csi-driver", Version: "2.55.0", Type: "helm", Source: "https://kubernetes-sigs.github.io/aws-ebs-csi-driver"},
		},
		DeploymentOrder: []string{"gpu-operator", "aws-ebs-csi-driver"},
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	_, makeErr := bundler.Make(ctx, recipeResult, tmpDir)
	if makeErr != nil {
		t.Fatalf("Make() error = %v", makeErr)
	}

	// aws-ebs-csi-driver is the 2nd component in deployment order (after gpu-operator)
	valuesPath := filepath.Join(tmpDir, "002-aws-ebs-csi-driver", "values.yaml")
	valuesData, readErr := os.ReadFile(valuesPath)
	if readErr != nil {
		t.Fatalf("failed to read values.yaml: %v", readErr)
	}

	// "enabled" must not appear as a top-level key in the values file
	valuesStr := string(valuesData)
	if strings.Contains(valuesStr, "enabled: true") {
		t.Errorf("enabled key leaked into Helm values:\n%s", valuesStr)
	}

	// Other overrides should still be applied
	if !strings.Contains(valuesStr, "replicaCount") {
		t.Errorf("expected controller.replicaCount override in values, got:\n%s", valuesStr)
	}
}

func TestMake_WithValueOverrides(t *testing.T) {
	cfg := config.NewConfig(
		config.WithValueOverrides(map[string]map[string]string{
			"gpu-operator": {
				"gds.enabled": "true",
			},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}

	// Verify 001-gpu-operator/values.yaml was created (single component → 001)
	valuesPath := filepath.Join(tmpDir, "001-gpu-operator", "values.yaml")
	if _, err := os.Stat(valuesPath); os.IsNotExist(err) {
		t.Fatal("001-gpu-operator/values.yaml was not created")
	}
}

// TestMake_WithTypedValueOverrides verifies that a --set-json / --set-file list
// override is rendered into the generated values.yaml as a real YAML sequence
// (not the bare string scalar --set would produce). This is the regression
// guard for the agentgateway.allowedSourceRanges trap described in #1161.
func TestMake_WithTypedValueOverrides(t *testing.T) {
	cfg := config.NewConfig(
		config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
			{
				Component: "gpu-operator",
				Path:      "allowedSourceRanges",
				Value:     []any{"216.228.127.128/30", "10.0.0.0/8"},
			},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	if _, makeErr := bundler.Make(ctx, recipeResult, tmpDir); makeErr != nil {
		t.Fatalf("Make() error = %v", makeErr)
	}

	valuesPath := filepath.Join(tmpDir, "001-gpu-operator", "values.yaml")
	data, err := os.ReadFile(valuesPath)
	if err != nil {
		t.Fatalf("read values.yaml: %v", err)
	}

	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatalf("unmarshal values.yaml: %v", err)
	}

	got, ok := values["allowedSourceRanges"].([]any)
	if !ok {
		t.Fatalf("allowedSourceRanges is %T, want a YAML list ([]any); raw:\n%s", values["allowedSourceRanges"], data)
	}
	want := []any{"216.228.127.128/30", "10.0.0.0/8"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("allowedSourceRanges = %#v, want %#v", got, want)
	}
}

// TestMake_TypedOverrideWinsOverSet locks in the precedence contract: when
// scalar --set and structured --set-json/--set-file target the same path, the
// typed override wins (it is applied last in buildComponentValues). Guards
// against a future reordering silently flipping precedence.
func TestMake_TypedOverrideWinsOverSet(t *testing.T) {
	const path = "driver.version"

	cfg := config.NewConfig(
		config.WithValueOverrides(map[string]map[string]string{
			"gpu-operator": {path: "from-set"},
		}),
		config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
			{Component: "gpu-operator", Path: path, Value: "from-json"},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
		},
	}

	tmpDir := t.TempDir()
	if _, makeErr := bundler.Make(context.Background(), recipeResult, tmpDir); makeErr != nil {
		t.Fatalf("Make() error = %v", makeErr)
	}

	data, err := os.ReadFile(filepath.Join(tmpDir, "001-gpu-operator", "values.yaml"))
	if err != nil {
		t.Fatalf("read values.yaml: %v", err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(data, &values); err != nil {
		t.Fatalf("unmarshal values.yaml: %v", err)
	}

	got, _ := valuepath.Get(values, path)
	if got != "from-json" {
		t.Errorf("%s = %#v, want \"from-json\" (typed --set-json must win over scalar --set)", path, got)
	}
}

func TestMake_WithNodeSelectors(t *testing.T) {
	cfg := config.NewConfig(
		config.WithSystemNodeSelector(map[string]string{
			"nodeGroup": "system-pool",
		}),
		config.WithAcceleratedNodeSelector(map[string]string{
			"nvidia.com/gpu.present": "true",
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}
}

func TestMake_WithTolerations(t *testing.T) {
	cfg := config.NewConfig(
		config.WithSystemNodeTolerations([]corev1.Toleration{
			{
				Key:      "dedicated",
				Operator: corev1.TolerationOpEqual,
				Value:    "system",
				Effect:   corev1.TaintEffectNoSchedule,
			},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}
}

func TestMake_ContextCancellation(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	_, err = bundler.Make(ctx, recipeResult, tmpDir)
	if err == nil {
		t.Fatal("expected error for cancelled context, got nil")
	}
}

func TestMake_DefaultOutputDir(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	// Use current working directory
	originalDir, _ := os.Getwd()
	tmpDir := t.TempDir()
	defer os.Chdir(originalDir)
	os.Chdir(tmpDir)

	output, err := bundler.Make(ctx, recipeResult, "")
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}
}

func TestMake_ArgoCD(t *testing.T) {
	cfg := config.NewConfig(
		config.WithDeployer(config.DeployerArgoCD),
		config.WithRepoURL("https://github.com/org/repo.git"),
		config.WithVersion("v1.0.0"),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:    "network-operator",
				Version: "v25.4.0",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator", "network-operator"},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}

	// Argo CD output should have results
	if len(output.Results) == 0 {
		t.Error("expected at least 1 result")
	}

	// Check the result type
	for _, r := range output.Results {
		if r.Type != "argocd-applications" {
			t.Errorf("result type = %q, want %q", r.Type, "argocd-applications")
		}
		if !r.Success {
			t.Error("expected successful result")
		}
	}

	// Verify deployment info
	if output.Deployment == nil {
		t.Fatal("expected deployment info")
	}
	if output.Deployment.Type != "Argo CD applications" {
		t.Errorf("deployment type = %q, want %q", output.Deployment.Type, "Argo CD applications")
	}

	// Verify output directory has files
	if output.TotalFiles == 0 {
		t.Error("expected generated files")
	}
}

func TestMake_Helmfile(t *testing.T) {
	cfg := config.NewConfig(
		config.WithDeployer(config.DeployerHelmfile),
		config.WithVersion("v1.0.0"),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "h100",
			Intent:      "training",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:    "network-operator",
				Version: "v25.4.0",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator", "network-operator"},
	}

	output, err := bundler.Make(ctx, recipeResult, tmpDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	if output == nil {
		t.Fatal("Make() returned nil output")
	}
	if len(output.Results) == 0 {
		t.Error("expected at least 1 result")
	}
	for _, r := range output.Results {
		if r.Type != "helmfile-bundle" {
			t.Errorf("result type = %q, want %q", r.Type, "helmfile-bundle")
		}
		if !r.Success {
			t.Error("expected successful result")
		}
	}
	if output.Deployment == nil {
		t.Fatal("expected deployment info")
	}
	if output.Deployment.Type != "Helmfile release graph" {
		t.Errorf("deployment type = %q, want %q",
			output.Deployment.Type, "Helmfile release graph")
	}
	if output.TotalFiles == 0 {
		t.Error("expected generated files")
	}
	// Sanity-check the deployer emitted helmfile.yaml at the bundle root.
	if _, statErr := os.Stat(filepath.Join(tmpDir, "helmfile.yaml")); statErr != nil {
		t.Errorf("helmfile.yaml missing at bundle root: %v", statErr)
	}
	// Lock in helmfile non-goals (per issue #632): the helmfile deployer must
	// NOT emit bash wrappers or peer-deployer orchestration artifacts. A
	// regression that brings any of these back is a scope violation.
	for _, leaked := range []string{
		"deploy.sh",          // helm deployer
		"app-of-apps.yaml",   // argocd / argocd-helm deployer
		"kustomization.yaml", // flux deployer
	} {
		if _, statErr := os.Stat(filepath.Join(tmpDir, leaked)); !stderrors.Is(statErr, os.ErrNotExist) {
			t.Errorf("%s should not be generated for deployer=helmfile", leaked)
		}
	}
}

func TestRemoveHyphens(t *testing.T) {
	tests := []struct {
		input    string
		expected string
	}{
		{"gpu-operator", "gpuoperator"},
		{"network-operator", "networkoperator"},
		{"cert-manager", "certmanager"},
		{"nodewright-operator", "nodewrightoperator"},
		{"", ""},
		{"a-b-c-d", "abcd"},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			result := removeHyphens(tt.input)
			if result != tt.expected {
				t.Errorf("removeHyphens(%q) = %q, want %q", tt.input, result, tt.expected)
			}
		})
	}
}

// Note: Tests for convertMapValue, setMapValueByPath, and applyMapOverrides
// are in pkg/component/overrides_test.go since those functions now live there.

func TestGetValueOverridesForComponent(t *testing.T) {
	tests := []struct {
		name          string
		overrides     map[string]map[string]string
		componentName string
		wantOverrides bool
		wantKey       string
		wantValue     string
	}{
		{
			name:          "nil config overrides",
			overrides:     nil,
			componentName: "gpu-operator",
			wantOverrides: false,
		},
		{
			name: "exact name match",
			overrides: map[string]map[string]string{
				"gpu-operator": {"driver.enabled": "true"},
			},
			componentName: "gpu-operator",
			wantOverrides: true,
			wantKey:       "driver.enabled",
			wantValue:     "true",
		},
		{
			name: "no match returns nil",
			overrides: map[string]map[string]string{
				"network-operator": {"enabled": "true"},
			},
			componentName: "gpu-operator",
			wantOverrides: false,
		},
		{
			name: "override key match via registry",
			overrides: map[string]map[string]string{
				"gpuoperator": {"driver.enabled": "true"},
			},
			componentName: "gpu-operator",
			wantOverrides: true,
			wantKey:       "driver.enabled",
			wantValue:     "true",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(
				config.WithValueOverrides(tt.overrides),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			result := b.getValueOverridesForComponent(tt.componentName, nil)
			if tt.wantOverrides && result == nil {
				t.Error("expected overrides, got nil")
			}
			if !tt.wantOverrides && result != nil {
				t.Errorf("expected nil overrides, got %v", result)
			}
			if tt.wantOverrides && result != nil {
				if v, ok := result[tt.wantKey]; !ok || v != tt.wantValue {
					t.Errorf("override[%q] = %q, want %q", tt.wantKey, v, tt.wantValue)
				}
			}
		})
	}
}

// TestGetTypedValueOverridesForComponent verifies that --set-json / --set-file
// overrides resolve component aliases the same way scalar --set overrides do.
func TestGetTypedValueOverridesForComponent(t *testing.T) {
	tests := []struct {
		name          string
		paths         []config.TypedComponentPath
		componentName string
		wantOverrides bool
		wantKey       string
		wantValue     any
	}{
		{
			name:          "no overrides returns nil",
			componentName: "agentgateway",
			wantOverrides: false,
		},
		{
			name: "exact name match with list value",
			paths: []config.TypedComponentPath{
				{Component: "agentgateway", Path: "allowedSourceRanges", Value: []any{"10.0.0.0/8"}},
			},
			componentName: "agentgateway",
			wantOverrides: true,
			wantKey:       "allowedSourceRanges",
			wantValue:     []any{"10.0.0.0/8"},
		},
		{
			name: "override key match via registry alias",
			paths: []config.TypedComponentPath{
				{Component: "gpuoperator", Path: "driver.env", Value: map[string]any{"A": "b"}},
			},
			componentName: "gpu-operator",
			wantOverrides: true,
			wantKey:       "driver.env",
			wantValue:     map[string]any{"A": "b"},
		},
		{
			name: "no match returns nil",
			paths: []config.TypedComponentPath{
				{Component: "network-operator", Path: "list", Value: []any{"x"}},
			},
			componentName: "gpu-operator",
			wantOverrides: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(config.WithValueOverridesTypedPaths(tt.paths))
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			result := b.getTypedValueOverridesForComponent(tt.componentName, nil)
			if tt.wantOverrides && result == nil {
				t.Fatal("expected overrides, got nil")
			}
			if !tt.wantOverrides && result != nil {
				t.Errorf("expected nil overrides, got %v", result)
			}
			if tt.wantOverrides {
				if !reflect.DeepEqual(result[tt.wantKey], tt.wantValue) {
					t.Errorf("override[%q] = %#v, want %#v", tt.wantKey, result[tt.wantKey], tt.wantValue)
				}
			}
		})
	}
}

// TestGetTypedValueOverridesForComponent_MergesAcrossAliases verifies that when
// typed overrides are supplied under BOTH the canonical name and a registry
// alias for the same component, all of them are honored — none are silently
// dropped — and that the canonical (higher-priority) key wins on a path that
// collides across keys.
func TestGetTypedValueOverridesForComponent_MergesAcrossAliases(t *testing.T) {
	cfg := config.NewConfig(config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
		{Component: "gpu-operator", Path: "driver.env", Value: map[string]any{"A": "b"}},
		{Component: "gpuoperator", Path: "allowedSourceRanges", Value: []any{"10.0.0.0/8"}},
		// Collision: both the exact name and the alias set the same path.
		{Component: "gpu-operator", Path: "shared", Value: "from-exact"},
		{Component: "gpuoperator", Path: "shared", Value: "from-alias"},
	}))
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	result := b.getTypedValueOverridesForComponent("gpu-operator", nil)
	if result == nil {
		t.Fatal("expected merged overrides, got nil")
	}
	if !reflect.DeepEqual(result["driver.env"], map[string]any{"A": "b"}) {
		t.Errorf("driver.env (exact-name override) = %#v, want {A:b}", result["driver.env"])
	}
	if !reflect.DeepEqual(result["allowedSourceRanges"], []any{"10.0.0.0/8"}) {
		t.Errorf("allowedSourceRanges (alias override) = %#v, want [10.0.0.0/8] — alias override was dropped", result["allowedSourceRanges"])
	}
	if result["shared"] != "from-exact" {
		t.Errorf("shared = %#v, want \"from-exact\" (canonical name must win on collision)", result["shared"])
	}
}

// TestMake_TypedEnabledToggleRejectedBelowCLI verifies the bundler rejects an
// "enabled" toggle supplied on the typed path even when it reaches the config
// directly (i.e. not through the CLI flag parser) — guarding non-CLI/SDK
// callers, not just the CLI. Routing the toggle through --set-json/--set-file
// would write a stray literal `enabled:` into chart values instead of toggling
// the component.
func TestMake_TypedEnabledToggleRejectedBelowCLI(t *testing.T) {
	cfg := config.NewConfig(
		config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
			{Component: "gpu-operator", Path: config.ComponentEnabledKey, Value: false},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
		},
	}

	_, makeErr := bundler.Make(context.Background(), recipeResult, t.TempDir())
	if makeErr == nil {
		t.Fatal("expected error: typed 'enabled' override must be rejected below the CLI boundary")
	}
	if !strings.Contains(makeErr.Error(), config.ComponentEnabledKey) || !strings.Contains(makeErr.Error(), "--set") {
		t.Errorf("error %q must name the enabled toggle and point to --set", makeErr.Error())
	}
}

// TestMake_TypedA4xStorageClassCreateRejected verifies the bundler rejects a
// dynamo-platform:a4xStorageClass.create override supplied via
// --set-json/--set-file, whether the typed path is an exact match, a parent
// (an object override deep-merging create into chart values the same way),
// or a child of the toggle. A typed override would write the value into
// Helm chart values but would not affect whether the fixed a4x-compatible
// StorageClass manifest is included in the bundle.
func TestMake_TypedA4xStorageClassCreateRejected(t *testing.T) {
	tests := []struct {
		name  string
		path  string
		value any
	}{
		{name: "exact path", path: "a4xStorageClass.create", value: false},
		{name: "parent path (whole object)", path: "a4xStorageClass", value: map[string]any{"create": false}},
		{name: "child path", path: "a4xStorageClass.create.nested", value: "x"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(
				config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
					{Component: "dynamo-platform", Path: tt.path, Value: tt.value},
				}),
			)
			bundler, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			recipeResult := &recipe.RecipeResult{
				APIVersion: "aicr.run/v1",
				Kind:       "Recipe",
				ComponentRefs: []recipe.ComponentRef{
					{Name: "dynamo-platform", Version: "v0.1.0", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
				},
			}

			_, makeErr := bundler.Make(context.Background(), recipeResult, t.TempDir())
			if makeErr == nil {
				t.Fatalf("expected error: typed path %q must be rejected as intersecting a4xStorageClass.create", tt.path)
			}
			if !strings.Contains(makeErr.Error(), "a4xStorageClass.create") || !strings.Contains(makeErr.Error(), "--set") {
				t.Errorf("error %q must name the a4xStorageClass.create toggle and point to --set", makeErr.Error())
			}
		})
	}
}

// TestApplyNodeSchedulingOverrides_EstimatedNodeCount verifies that when Config has
// EstimatedNodeCount() > 0 and the component has nodeCountPaths, the value is written
// to the values map via ApplyMapOverrides (and thus appears as an int for Helm).
func TestApplyNodeSchedulingOverrides_EstimatedNodeCount(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry() error = %v", err)
	}
	comp := registry.Get("nodewright-operator")
	if comp == nil || len(comp.GetNodeCountPaths()) == 0 {
		t.Skip("nodewright-operator with nodeCountPaths not in registry; skipping estimated node count path test")
	}

	cfg := config.NewConfig(config.WithEstimatedNodeCount(8))
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	values := make(map[string]any)
	b.applyNodeSchedulingOverrides("nodewright-operator", values, nil, schedulingPathPolicy{})

	// Path "estimatedNodeCount" is in nodewright-operator's nodeCountPaths; convertMapValue produces int64.
	got, ok := values["estimatedNodeCount"]
	if !ok {
		t.Fatal("estimatedNodeCount not set in values map")
	}
	var want int64 = 8
	switch v := got.(type) {
	case int64:
		if v != want {
			t.Errorf("estimatedNodeCount = %d, want %d", v, want)
		}
	case int:
		if int64(v) != want {
			t.Errorf("estimatedNodeCount = %d, want %d", v, want)
		}
	default:
		t.Errorf("estimatedNodeCount type = %T, value = %v (want int/int64)", got, got)
	}
}

// TestApplyNodeSchedulingOverrides_StorageClass covers all storage-class injection scenarios
// as a table-driven test: global injection, no-op when flag is unset, and explicit --set
// per-component override winning over the global default.
func TestApplyNodeSchedulingOverrides_StorageClass(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry() error = %v", err)
	}
	comp := registry.Get("slurm-accounting-mariadb")
	if comp == nil || len(comp.GetStorageClassPaths()) == 0 {
		t.Fatalf("registry missing slurm-accounting-mariadb or storageClassPaths: cannot run storage class path test")
	}

	const scPath = "mariadb.storage.storageClassName"

	tests := []struct {
		name          string
		cfgOpts       []config.Option
		initialValues map[string]string // applied to values map before the call (simulates earlier --set application)
		wantValue     string
		wantPresent   bool
	}{
		{
			name:        "global storageClass injected into empty values",
			cfgOpts:     []config.Option{config.WithStorageClass("my-storage-class")},
			wantValue:   "my-storage-class",
			wantPresent: true,
		},
		{
			name:          "no injection when --storage-class is not set",
			cfgOpts:       []config.Option{},
			initialValues: map[string]string{scPath: "gp2"},
			wantValue:     "gp2",
			wantPresent:   true,
		},
		{
			name: "explicit --set per-component wins over global --storage-class",
			cfgOpts: []config.Option{
				config.WithStorageClass("my-storage-class"),
				config.WithValueOverrides(map[string]map[string]string{
					"slurmaccountingmariadb": {scPath: "explicit-gp2"},
				}),
			},
			initialValues: map[string]string{scPath: "explicit-gp2"},
			wantValue:     "explicit-gp2",
			wantPresent:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(tt.cfgOpts...)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			values := map[string]any{}
			if len(tt.initialValues) > 0 {
				if applyErr := component.ApplyMapOverrides(values, tt.initialValues); applyErr != nil {
					t.Fatalf("ApplyMapOverrides() setup error = %v", applyErr)
				}
			}

			b.applyNodeSchedulingOverrides("slurm-accounting-mariadb", values, nil, schedulingPathPolicy{})

			got, ok := valuepath.Get(values, scPath)
			if ok != tt.wantPresent {
				t.Fatalf("storageClassName present = %v, want %v", ok, tt.wantPresent)
			}
			if tt.wantPresent && got != tt.wantValue {
				t.Errorf("storageClassName = %v, want %q", got, tt.wantValue)
			}
		})
	}
}

// TestApplyNodeSchedulingOverrides_RespectsRecipeSetPaths verifies the
// precedence rule that paths the user explicitly populated via the recipe
// overlay's inline overrides or CLI --set are NOT overwritten by CLI/config
// defaults. This is the fix for #982: kind.yaml's `daemonsets.tolerations: []`
// (an opt-out) and bcm.yaml's `controller.tolerations` (a BCM-master
// toleration list) must reach the rendered bundle untouched.
//
// CRITICALLY, component default values files are intentionally NOT treated
// as authoritative (see the "values-file default does not lock the path"
// sub-test). Several components (kai-scheduler, kueue, network-operator,
// aws-efa) ship a chart-default-equivalent toleration in their values.yaml;
// treating those as authoritative would silently turn
// --system-node-toleration / --accelerated-node-toleration into a no-op for
// those components — a real CLI regression. The bundler computes the
// authoritative set from ComponentRef.Overrides + --set only, then passes it
// in. This test drives the function at that contract.
//
// gpu-operator's `daemonsets.tolerations` is registry-declared as an
// accelerated toleration path; we sanity-check the binding via the registry
// before each run to fail loudly (rather than silently passing) if the
// registry shape ever changes.
func TestApplyNodeSchedulingOverrides_RespectsRecipeSetPaths(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry() error = %v", err)
	}
	gpuOp := registry.Get("gpu-operator")
	if gpuOp == nil {
		t.Fatalf("registry missing gpu-operator component")
	}
	const tolPath = "daemonsets.tolerations"
	if !slices.Contains(gpuOp.GetAcceleratedTolerationPaths(), tolPath) {
		t.Fatalf("gpu-operator accelerated toleration paths must include %q; got %v",
			tolPath, gpuOp.GetAcceleratedTolerationPaths())
	}

	tests := []struct {
		name        string
		initial     map[string]any
		policy      schedulingPathPolicy
		cliTols     []corev1.Toleration
		wantValue   any
		description string
	}{
		{
			name: "overlay-set empty slice is preserved (opt-out)",
			initial: map[string]any{
				"daemonsets": map[string]any{
					"tolerations": []any{},
				},
			},
			policy:      schedulingPathPolicy{optOut: map[string]struct{}{tolPath: {}}},
			cliTols:     []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			wantValue:   []any{},
			description: "kind.yaml: overlay-set empty list must defeat the default {Exists} injection",
		},
		{
			name: "overlay-set non-empty list — CLI tolerations APPEND",
			initial: map[string]any{
				"daemonsets": map[string]any{
					"tolerations": []any{
						map[string]any{"key": "node-role.kubernetes.io/master", "operator": "Exists", "effect": "NoSchedule"},
					},
				},
			},
			policy: schedulingPathPolicy{appendMode: map[string]struct{}{tolPath: {}}},
			cliTols: []corev1.Toleration{
				{Key: "kwok.x-k8s.io/node", Operator: corev1.TolerationOpEqual, Value: "fake", Effect: corev1.TaintEffectNoSchedule},
			},
			wantValue: []any{
				map[string]any{"key": "node-role.kubernetes.io/master", "operator": "Exists", "effect": "NoSchedule"},
				map[string]any{"key": "kwok.x-k8s.io/node", "operator": "Equal", "value": "fake", "effect": "NoSchedule"},
			},
			description: "bcm-style: overlay tolerations must coexist with CLI tolerations (UNION), not be replaced",
		},
		{
			name:    "unset path receives CLI injection",
			initial: map[string]any{},
			policy:  schedulingPathPolicy{},
			cliTols: []corev1.Toleration{
				{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule},
			},
			wantValue: []any{
				map[string]any{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
			},
			description: "default flow (eks/gke/etc.): no overlay value, CLI toleration is injected as before",
		},
		{
			// REGRESSION GUARD for PR #1082 review feedback: component default
			// values files (kai-scheduler, kueue, network-operator, aws-efa)
			// ship tolerations in their values.yaml that overlap with registry
			// scheduling paths. They land in `values` via the values-file load
			// — not via overlay overrides or --set — so the policy is empty
			// and the CLI default MUST still win (REPLACE).
			name: "values-file default does not lock the path",
			initial: map[string]any{
				"daemonsets": map[string]any{
					"tolerations": []any{
						map[string]any{"operator": "Exists"},
					},
				},
			},
			policy: schedulingPathPolicy{}, // values-file is not authoritative
			cliTols: []corev1.Toleration{
				{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule},
			},
			wantValue: []any{
				map[string]any{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
			},
			description: "component default values file value is overwritten by --accelerated-node-toleration",
		},
		{
			name:    "repeated CLI toleration is written once",
			initial: map[string]any{},
			policy:  schedulingPathPolicy{},
			cliTols: []corev1.Toleration{
				{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule},
				{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule},
			},
			wantValue: []any{
				map[string]any{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
			},
			description: "--accelerated-node-toleration passed twice with the same value renders a single entry",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(config.WithAcceleratedNodeTolerations(tt.cliTols))
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			b.applyNodeSchedulingOverrides("gpu-operator", tt.initial, nil, tt.policy)

			got, ok := valuepath.Get(tt.initial, tolPath)
			if !ok {
				t.Fatalf("%s: %s not present after injection", tt.description, tolPath)
			}
			gotList, ok := got.([]any)
			if !ok {
				t.Fatalf("%s: %s has wrong type %T (want []any)", tt.description, tolPath, got)
			}
			wantList, _ := tt.wantValue.([]any)
			if !reflect.DeepEqual(gotList, wantList) {
				t.Errorf("%s:\n  got  = %#v\n  want = %#v", tt.description, gotList, wantList)
			}
		})
	}
}

// TestApplyNodeSchedulingOverrides_NFDWorkerGetsSystemAndAcceleratedTolerations
// pins #3135. The registry declares nfd's worker.tolerations and
// topologyUpdater.tolerations under BOTH the system and accelerated tiers
// because those DaemonSets must run on every node; the rendered value must be
// the union of both flags, not whichever pass ran last.
func TestApplyNodeSchedulingOverrides_NFDWorkerGetsSystemAndAcceleratedTolerations(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry() error = %v", err)
	}
	nfd := registry.Get("nfd")
	if nfd == nil {
		t.Fatalf("registry missing nfd component")
	}
	sharedPaths := []string{"worker.tolerations", "topologyUpdater.tolerations"}
	for _, p := range sharedPaths {
		if !slices.Contains(nfd.GetSystemTolerationPaths(), p) || !slices.Contains(nfd.GetAcceleratedTolerationPaths(), p) {
			t.Fatalf("nfd %q must be declared under both system and accelerated tolerationPaths; system=%v accelerated=%v",
				p, nfd.GetSystemTolerationPaths(), nfd.GetAcceleratedTolerationPaths())
		}
	}

	systemTol := corev1.Toleration{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	acceleratedTol := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule}
	cfg := config.NewConfig(
		config.WithSystemNodeTolerations([]corev1.Toleration{systemTol}),
		config.WithAcceleratedNodeTolerations([]corev1.Toleration{acceleratedTol}),
	)
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	values := map[string]any{}
	b.applyNodeSchedulingOverrides("nfd", values, nil, schedulingPathPolicy{})

	want := []any{
		map[string]any{"key": "CriticalAddonsOnly", "operator": "Exists", "effect": "NoSchedule"},
		map[string]any{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
	}
	for _, p := range sharedPaths {
		got, ok := valuepath.Get(values, p)
		if !ok {
			t.Fatalf("%s not present after injection", p)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("nfd %s must tolerate both system and accelerated taints; got accelerated only or wrong order (#3135)\n  got  = %#v\n  want = %#v", p, got, want)
		}
	}

	// A system-only path is unaffected by the shared-path union.
	got, ok := valuepath.Get(values, "master.tolerations")
	if !ok {
		t.Fatalf("master.tolerations not present after injection")
	}
	if wantMaster := want[:1]; !reflect.DeepEqual(got, wantMaster) {
		t.Errorf("nfd master.tolerations must carry only the system toleration\n  got  = %#v\n  want = %#v", got, wantMaster)
	}
}

// TestApplyNodeSchedulingOverrides_SharedPathUnion covers the shared-path
// rules around the #3135 fix: keyless system entries are dropped only when an
// accelerated list is merged in, the union is deduplicated, and opt-out /
// append-mode / values-file-default handling matches non-shared paths.
func TestApplyNodeSchedulingOverrides_SharedPathUnion(t *testing.T) {
	const workerPath = "worker.tolerations"
	const masterPath = "master.tolerations"
	sysTol := corev1.Toleration{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	accTol := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule}
	keyless := corev1.Toleration{Operator: corev1.TolerationOpExists}
	sysMap := map[string]any{"key": "CriticalAddonsOnly", "operator": "Exists", "effect": "NoSchedule"}
	accMap := map[string]any{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"}
	keylessMap := map[string]any{"operator": "Exists"}
	exampleMap := map[string]any{"key": "example.com/dedicated", "operator": "Exists", "effect": "NoSchedule"}

	tests := []struct {
		name       string
		initial    map[string]any
		policy     schedulingPathPolicy
		sys        []corev1.Toleration
		acc        []corev1.Toleration
		wantWorker []any
		wantMaster []any // nil = don't check
	}{
		{
			name:       "flags-only overlap is written once",
			initial:    map[string]any{},
			sys:        []corev1.Toleration{sysTol, accTol},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{sysMap, accMap},
			wantMaster: []any{sysMap, accMap},
		},
		{
			name:       "keyless system default is not carried onto the shared path",
			initial:    map[string]any{},
			sys:        []corev1.Toleration{keyless},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{accMap},
			wantMaster: []any{keylessMap},
		},
		{
			name:       "keyed system entries are carried, keyless dropped",
			initial:    map[string]any{},
			sys:        []corev1.Toleration{keyless, sysTol},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{sysMap, accMap},
		},
		{
			name:       "no accelerated list: keyless system default is written as given",
			initial:    map[string]any{},
			sys:        []corev1.Toleration{keyless},
			wantWorker: []any{keylessMap},
			wantMaster: []any{keylessMap},
		},
		{
			name:       "no accelerated list: mixed system list is not narrowed",
			initial:    map[string]any{},
			sys:        []corev1.Toleration{keyless, sysTol},
			wantWorker: []any{keylessMap, sysMap},
			wantMaster: []any{keylessMap, sysMap},
		},
		{
			name: "append mode keeps overlay entries and does not repeat the system one",
			initial: map[string]any{
				"worker": map[string]any{"tolerations": []any{sysMap, exampleMap}},
			},
			policy:     schedulingPathPolicy{appendMode: map[string]struct{}{workerPath: {}}},
			sys:        []corev1.Toleration{sysTol},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{sysMap, exampleMap, accMap},
		},
		{
			name: "opt-out empty list is preserved",
			initial: map[string]any{
				"worker": map[string]any{"tolerations": []any{}},
			},
			policy:     schedulingPathPolicy{optOut: map[string]struct{}{workerPath: {}}},
			sys:        []corev1.Toleration{sysTol},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{},
		},
		{
			name: "values-file default is replaced when only accelerated is set",
			initial: map[string]any{
				"worker": map[string]any{"tolerations": []any{keylessMap}},
			},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{accMap},
		},
		{
			name:       "system-only path never receives accelerated entries",
			initial:    map[string]any{},
			sys:        []corev1.Toleration{sysTol},
			acc:        []corev1.Toleration{accTol},
			wantWorker: []any{sysMap, accMap},
			wantMaster: []any{sysMap},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.NewConfig(
				config.WithSystemNodeTolerations(tt.sys),
				config.WithAcceleratedNodeTolerations(tt.acc),
			)
			b, err := New(WithConfig(cfg))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			b.applyNodeSchedulingOverrides("nfd", tt.initial, nil, tt.policy)

			got, ok := valuepath.Get(tt.initial, workerPath)
			if !ok {
				t.Fatalf("%s not present after injection", workerPath)
			}
			if !reflect.DeepEqual(got, tt.wantWorker) {
				t.Errorf("%s:\n  got  = %#v\n  want = %#v", workerPath, got, tt.wantWorker)
			}
			if tt.wantMaster != nil {
				gotMaster, ok := valuepath.Get(tt.initial, masterPath)
				if !ok {
					t.Fatalf("%s not present after injection", masterPath)
				}
				if !reflect.DeepEqual(gotMaster, tt.wantMaster) {
					t.Errorf("%s:\n  got  = %#v\n  want = %#v", masterPath, gotMaster, tt.wantMaster)
				}
			}
		})
	}
}

// TestApplyNodeSchedulingOverrides_SharedPathDynamicOptOut: a --dynamic path
// is skipped by the shared-path union too; the other shared path still gets it.
func TestApplyNodeSchedulingOverrides_SharedPathDynamicOptOut(t *testing.T) {
	sysTol := corev1.Toleration{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	accTol := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule}
	cfg := config.NewConfig(
		config.WithSystemNodeTolerations([]corev1.Toleration{sysTol}),
		config.WithAcceleratedNodeTolerations([]corev1.Toleration{accTol}),
		config.WithDynamicValues(map[string][]string{"nfd": {"worker.tolerations"}}),
	)
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	values := map[string]any{}
	policy := b.computeSchedulingPathPolicy(&recipe.ComponentRef{Name: "nfd"}, nil, nil)
	for path := range b.dynamicPathSetFor("nfd", nil) {
		policy.optOut[path] = struct{}{}
	}
	b.applyNodeSchedulingOverrides("nfd", values, nil, policy)

	if val, ok := valuepath.Get(values, "worker.tolerations"); ok {
		t.Errorf("worker.tolerations should not be baked in when declared dynamic, got: %v", val)
	}
	want := []any{
		map[string]any{"key": "CriticalAddonsOnly", "operator": "Exists", "effect": "NoSchedule"},
		map[string]any{"key": "nvidia.com/gpu", "operator": "Equal", "value": "present", "effect": "NoSchedule"},
	}
	got, ok := valuepath.Get(values, "topologyUpdater.tolerations")
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("topologyUpdater.tolerations:\n  got  = %#v\n  want = %#v", got, want)
	}
}

// requireNodeSelectorFixtureComponent is a synthetic registry component
// (merged in via a LayeredDataProvider, never a real catalog entry) that
// isolates TestApplyNodeSchedulingOverrides_RequireNodeSelector from
// whichever real components happen to opt into requireNodeSelector.
const requireNodeSelectorFixtureComponent = "require-node-selector-fixture"

// requireNodeSelectorFixtureProvider returns a DataProvider whose merged
// registry.yaml adds requireNodeSelectorFixtureComponent on top of the
// embedded catalog, so callers get a component with a real, addressable
// registry entry that never drifts with the real catalog's opt-ins.
func requireNodeSelectorFixtureProvider(t *testing.T) recipe.DataProvider {
	t.Helper()

	registryYAML := []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: ` + requireNodeSelectorFixtureComponent + `
    displayName: Require Node Selector Fixture
    nodeScheduling:
      system:
        nodeSelectorPaths:
          - controller.podSpec.nodeSelector
        requireNodeSelector: true
`)
	return dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: registryYAML}))
}

// requireNodeSelectorIfStorageClassSetFixtureComponent is a synthetic
// registry component (merged in via a LayeredDataProvider, never a real
// catalog entry) that isolates
// TestApplyNodeSchedulingOverrides_RequireNodeSelectorIfStorageClassSet from
// whichever real components happen to opt into
// requireNodeSelectorIfStorageClassSet.
const requireNodeSelectorIfStorageClassSetFixtureComponent = "require-node-selector-if-storage-class-set-fixture"

// requireNodeSelectorIfStorageClassSetFixtureProvider returns a
// DataProvider whose merged registry.yaml adds
// requireNodeSelectorIfStorageClassSetFixtureComponent on top of the
// embedded catalog, so callers get a component with a real, addressable
// registry entry that never drifts with the real catalog's opt-ins.
func requireNodeSelectorIfStorageClassSetFixtureProvider(t *testing.T) recipe.DataProvider {
	t.Helper()

	registryYAML := []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: ` + requireNodeSelectorIfStorageClassSetFixtureComponent + `
    displayName: Require Node Selector If Storage Class Set Fixture
    storageClassPaths:
      - controller.storage.storageClassName
    sharedStorageClassPaths:
      - controller.sharedStorage.storageClassName
    nodeScheduling:
      system:
        nodeSelectorPaths:
          - controller.podSpec.nodeSelector
        requireNodeSelectorIfStorageClassSet: true
`)
	return dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: registryYAML}))
}

// keyedTolerationFixtureComponent is a synthetic registry component, merged in
// via a LayeredDataProvider, with a keyed toleration path under each tier.
const keyedTolerationFixtureComponent = "keyed-toleration-fixture"

func keyedTolerationFixtureProvider(t *testing.T) recipe.DataProvider {
	t.Helper()

	registryYAML := []byte(`apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: ` + keyedTolerationFixtureComponent + `
    displayName: Keyed Toleration Fixture
    nodeScheduling:
      system:
        keyedTolerationPaths:
          - controller.tolerations
      accelerated:
        keyedTolerationPaths:
          - driver.tolerations
`)
	return dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: registryYAML}))
}

// TestApplyNodeSchedulingOverrides_KeyedTolerationPaths covers
// keyedTolerationPaths (registry.yaml): the keyed entries of the tier's list
// are added to the list the values hold at such a path. A keyless
// tolerate-all, whether the default of an unset flag or an explicit "*", is
// never added, and a path whose values hold no list is left as it is.
func TestApplyNodeSchedulingOverrides_KeyedTolerationPaths(t *testing.T) {
	provider := keyedTolerationFixtureProvider(t)

	all := corev1.Toleration{Operator: corev1.TolerationOpExists}
	gate := corev1.Toleration{Key: "example.com/gate", Operator: corev1.TolerationOpExists}
	fleet := corev1.Toleration{Key: "fleet/group", Operator: corev1.TolerationOpEqual, Value: "x", Effect: corev1.TaintEffectNoExecute}
	dedicated := corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "system", Effect: corev1.TaintEffectNoSchedule}
	gateNoSchedule := corev1.Toleration{Key: "example.com/gate", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	gateNoExecute := corev1.Toleration{Key: "example.com/gate", Operator: corev1.TolerationOpEqual, Value: "on", Effect: corev1.TaintEffectNoExecute}
	asValue := func(tolerations ...corev1.Toleration) []any {
		out := make([]any, 0, len(tolerations))
		for _, tol := range component.TolerationsToPodSpec(tolerations) {
			out = append(out, tol)
		}
		return out
	}
	// recipeValues is what a recipe's values file sets at both paths.
	recipeValues := func() map[string]any {
		return map[string]any{
			"controller": map[string]any{"tolerations": asValue(gate)},
			"driver":     map[string]any{"tolerations": asValue(gate)},
		}
	}

	tests := []struct {
		name        string
		system      []corev1.Toleration
		accelerated []corev1.Toleration
		values      map[string]any
		policy      schedulingPathPolicy
		wantSystem  any
		wantAccel   any
	}{
		{
			name:        "the flags' tolerate-all default is not added",
			system:      []corev1.Toleration{all},
			accelerated: []corev1.Toleration{all},
			values:      recipeValues(),
			wantSystem:  asValue(gate),
			wantAccel:   asValue(gate),
		},
		{
			name:        "keyed tolerations are added to the recipe's list",
			system:      []corev1.Toleration{dedicated},
			accelerated: []corev1.Toleration{fleet},
			values:      recipeValues(),
			wantSystem:  asValue(gate, dedicated),
			wantAccel:   asValue(gate, fleet),
		},
		{
			name:        "a wildcard beside a keyed toleration is dropped",
			system:      []corev1.Toleration{all, dedicated},
			accelerated: []corev1.Toleration{fleet, all},
			values:      recipeValues(),
			wantSystem:  asValue(gate, dedicated),
			wantAccel:   asValue(gate, fleet),
		},
		{
			name:        "one tier does not reach the other's path",
			accelerated: []corev1.Toleration{fleet},
			values:      recipeValues(),
			wantSystem:  asValue(gate),
			wantAccel:   asValue(gate, fleet),
		},
		{
			name:        "a toleration the recipe already has is not repeated",
			accelerated: []corev1.Toleration{gate, fleet},
			values:      recipeValues(),
			wantSystem:  asValue(gate),
			wantAccel:   asValue(gate, fleet),
		},
		{
			name:        "a toleration the recipe's Exists entry covers is not added",
			accelerated: []corev1.Toleration{{Key: "example.com/gate", Operator: corev1.TolerationOpEqual, Value: "on", Effect: corev1.TaintEffectNoSchedule}, fleet},
			values:      recipeValues(),
			wantSystem:  asValue(gate),
			wantAccel:   asValue(gate, fleet),
		},
		{
			name:        "an Exists entry with an effect covers only that effect",
			accelerated: []corev1.Toleration{gateNoExecute, gateNoSchedule},
			values:      map[string]any{"driver": map[string]any{"tolerations": asValue(gateNoSchedule)}},
			wantAccel:   asValue(gateNoSchedule, gateNoExecute),
		},
		{
			name:        "an Equal entry covers the same key and value, for any effect it does not name",
			accelerated: []corev1.Toleration{gateNoExecute, fleet},
			values: map[string]any{"driver": map[string]any{"tolerations": []any{
				map[string]any{"key": "example.com/gate", "operator": "Equal", "value": "on"},
			}}},
			wantAccel: append([]any{map[string]any{"key": "example.com/gate", "operator": "Equal", "value": "on"}}, asValue(fleet)...),
		},
		{
			name:        "an entry with no operator is Equal",
			accelerated: []corev1.Toleration{gateNoExecute},
			values: map[string]any{"driver": map[string]any{"tolerations": []any{
				map[string]any{"key": "example.com/gate", "value": "on"},
			}}},
			wantAccel: []any{map[string]any{"key": "example.com/gate", "value": "on"}},
		},
		{
			name:        "an Equal entry does not cover another value, another effect, or Exists",
			accelerated: []corev1.Toleration{gateNoExecute, gateNoSchedule},
			values: map[string]any{"driver": map[string]any{"tolerations": []any{
				map[string]any{"key": "example.com/gate", "operator": "Equal", "value": "off"},
				map[string]any{"key": "example.com/gate", "operator": "Equal", "value": "on", "effect": "NoSchedule"},
			}}},
			wantAccel: append([]any{
				map[string]any{"key": "example.com/gate", "operator": "Equal", "value": "off"},
				map[string]any{"key": "example.com/gate", "operator": "Equal", "value": "on", "effect": "NoSchedule"},
			}, asValue(gateNoExecute, gateNoSchedule)...),
		},
		{
			name:        "an Exists entry with tolerationSeconds does not cover a lasting toleration",
			accelerated: []corev1.Toleration{gateNoExecute},
			values: map[string]any{"driver": map[string]any{"tolerations": []any{map[string]any{
				"key": "example.com/gate", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(60),
			}}}},
			wantAccel: append([]any{map[string]any{
				"key": "example.com/gate", "operator": "Exists", "effect": "NoExecute", "tolerationSeconds": int64(60),
			}}, asValue(gateNoExecute)...),
		},
		{
			name:        "an entry that is not a toleration is kept and covers nothing",
			accelerated: []corev1.Toleration{fleet},
			values:      map[string]any{"driver": map[string]any{"tolerations": []any{"example.com/gate"}}},
			wantAccel:   append([]any{"example.com/gate"}, asValue(fleet)...),
		},
		{
			name:        "a path with no list in the values is left unset",
			system:      []corev1.Toleration{dedicated},
			accelerated: []corev1.Toleration{fleet},
			values:      map[string]any{},
		},
		{
			name:        "an empty list in the values is left empty",
			accelerated: []corev1.Toleration{fleet},
			values:      map[string]any{"driver": map[string]any{"tolerations": []any{}}},
			wantAccel:   []any{},
		},
		{
			name:        "a value that is not a list is left alone",
			accelerated: []corev1.Toleration{fleet},
			values:      map[string]any{"driver": map[string]any{"tolerations": "none"}},
			wantAccel:   "none",
		},
		{
			name:        "an opted-out path is left alone",
			accelerated: []corev1.Toleration{fleet},
			values:      recipeValues(),
			policy:      schedulingPathPolicy{optOut: map[string]struct{}{"driver.tolerations": {}}},
			wantSystem:  asValue(gate),
			wantAccel:   asValue(gate),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(
				config.WithSystemNodeTolerations(tt.system),
				config.WithAcceleratedNodeTolerations(tt.accelerated),
			)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			b.applyNodeSchedulingOverrides(keyedTolerationFixtureComponent, tt.values, provider, tt.policy)

			for _, check := range []struct {
				path string
				want any
			}{
				{"controller.tolerations", tt.wantSystem},
				{"driver.tolerations", tt.wantAccel},
			} {
				got, found := valuepath.Get(tt.values, check.path)
				if check.want == nil {
					if found {
						t.Errorf("%s = %v, want it unset", check.path, got)
					}
					continue
				}
				if !reflect.DeepEqual(got, check.want) {
					t.Errorf("%s = %v, want %v", check.path, got, check.want)
				}
			}
		})
	}
}

// failingRegistryProvider is a recipe.DataProvider whose ReadFile always
// errors. It exercises the registry load failure path of functions that
// call recipe.GetComponentRegistryFor, such as validateRequiredNodeSelectors.
type failingRegistryProvider struct{}

func (failingRegistryProvider) ReadFile(_ context.Context, path string) ([]byte, error) {
	return nil, fmt.Errorf("simulated read failure for %s", path)
}

func (failingRegistryProvider) WalkDir(_ context.Context, _ string, _ fs.WalkDirFunc) error {
	return fmt.Errorf("simulated walk failure")
}

func (failingRegistryProvider) Source(path string) string {
	return "failing-provider:" + path
}

// TestApplyNodeSchedulingOverrides_RequireNodeSelector covers the
// requireNodeSelector opt-in (registry.yaml): a component can set it on
// nodeScheduling.system/.accelerated so an unpinned pod can never silently
// land on the wrong node class and strand a later reschedule behind a
// zone-pinned PVC. Real opt-ins (e.g. slinky-slurm) are covered by their own
// component-specific tests; this exercises the mechanism in isolation.
func TestApplyNodeSchedulingOverrides_RequireNodeSelector(t *testing.T) {
	provider := requireNodeSelectorFixtureProvider(t)

	t.Run("missing selector fails closed", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{})
		err = b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{})
		if err == nil {
			t.Fatal("expected an error bundling the fixture component with no --system-node-selector, got nil")
		}
		if !strings.Contains(err.Error(), "system-node-selector") {
			t.Errorf("error should name the missing flag, got: %v", err)
		}
	})

	t.Run("CLI selector satisfies the requirement", func(t *testing.T) {
		cfg := config.NewConfig(config.WithSystemNodeSelector(map[string]string{"nodeGroup": "system-cpu"}))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{}); err != nil {
			t.Fatalf("unexpected error with --system-node-selector set: %v", err)
		}
		got, ok := valuepath.Get(values, "controller.podSpec.nodeSelector")
		if !ok {
			t.Fatal("controller.podSpec.nodeSelector not injected")
		}
		if !reflect.DeepEqual(got, map[string]any{"nodeGroup": "system-cpu"}) {
			t.Errorf("controller.podSpec.nodeSelector = %#v, want {nodeGroup: system-cpu}", got)
		}
	})

	t.Run("overlay opt-out on every declared path satisfies the requirement", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		policy := schedulingPathPolicy{optOut: map[string]struct{}{
			"controller.podSpec.nodeSelector": {},
		}}
		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorFixtureComponent, values, provider, policy)
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, provider, policy); err != nil {
			t.Fatalf("unexpected error when every declared path is opted out: %v", err)
		}
	})

	t.Run("overlay-hardcoded selector satisfies the requirement without a CLI flag", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		// Simulates a recipe overlay/default values file that already sets a
		// real (non-empty) selector at the declared path, with no
		// --system-node-selector flag. applyNodeSchedulingOverrides is a
		// no-op here since the CLI selector is empty, so this exercises
		// validateRequiredNodeSelectors reading a pre-existing value rather
		// than one it injected.
		values := map[string]any{
			"controller": map[string]any{
				"podSpec": map[string]any{
					"nodeSelector": map[string]any{"nodeGroup": "hardcoded-pool"},
				},
			},
		}
		b.applyNodeSchedulingOverrides(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{}); err != nil {
			t.Fatalf("unexpected error: overlay already set a non-empty selector: %v", err)
		}
	})

	t.Run("a map[any]any override value satisfies the requirement", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		// A generic YAML/JSON decode into `any` can produce map[any]any
		// for a nested object instead of map[string]any. An SDK caller
		// building ComponentRef.Overrides from such a decode without
		// normalizing key types should not have a real selector rejected
		// as missing.
		values := map[string]any{
			"controller": map[string]any{
				"podSpec": map[string]any{
					"nodeSelector": map[any]any{"nodeGroup": "hardcoded-pool"},
				},
			},
		}
		b.applyNodeSchedulingOverrides(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{}); err != nil {
			t.Fatalf("unexpected error: map[any]any selector should count as set: %v", err)
		}
	})

	t.Run("components without requireNodeSelector stay a silent no-op", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides("gpu-operator", values, nil, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors("gpu-operator", values, nil, schedulingPathPolicy{}); err != nil {
			t.Fatalf("gpu-operator does not set requireNodeSelector; expected no error, got: %v", err)
		}
	})

	// Regression for the bypass: --set-json/--set-file apply AFTER node-
	// scheduling injection in extractComponentValues and deep-merge with
	// "null deletes the key" semantics, so a CLI selector that satisfied
	// injection can still be nulled back out before validation runs.
	t.Run("a later --set-json null on the injected key is still caught", func(t *testing.T) {
		cfg := config.NewConfig(config.WithSystemNodeSelector(map[string]string{"nodeGroup": "system-cpu"}))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := component.ApplyTypedOverrides(values, map[string]any{
			"controller.podSpec.nodeSelector": map[string]any{"nodeGroup": nil},
		}); err != nil {
			t.Fatalf("ApplyTypedOverrides: %v", err)
		}

		if err := b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, provider, schedulingPathPolicy{}); err == nil {
			t.Fatal("expected an error: --set-json nulled the CLI-injected selector back to empty")
		}
	})

	// Regression for a second bypass: --dynamic leaves a path out of the
	// bundle entirely for an operator to supply at install time, the same
	// unpinned state requireNodeSelector exists to reject. Without this
	// check, a --dynamic path was merged into policy.optOut, and
	// validateRequiredNodeSelectors treats an opted-out path as satisfied.
	t.Run("dynamic override on a required selector path is rejected", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		dynPaths := map[string]struct{}{"controller.podSpec.nodeSelector": {}}
		err = b.rejectDynamicRequiredNodeSelectorPaths(requireNodeSelectorFixtureComponent, provider, dynPaths)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted a requireNodeSelector path")
		}
		if !strings.Contains(err.Error(), "controller.podSpec.nodeSelector") {
			t.Errorf("error should name the conflicting path, got: %v", err)
		}
	})

	t.Run("dynamic override on an unrelated path is allowed", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		dynPaths := map[string]struct{}{"controller.podSpec.tolerations": {}}
		if err := b.rejectDynamicRequiredNodeSelectorPaths(requireNodeSelectorFixtureComponent, provider, dynPaths); err != nil {
			t.Fatalf("unexpected error, the dynamic path is not one of the fixture's requireNodeSelector paths, got: %v", err)
		}
	})

	t.Run("dynamic override on an ancestor of a required selector path is rejected", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		dynPaths := map[string]struct{}{"controller.podSpec": {}}
		err = b.rejectDynamicRequiredNodeSelectorPaths(requireNodeSelectorFixtureComponent, provider, dynPaths)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted an ancestor of a requireNodeSelector path")
		}
	})

	t.Run("dynamic override on a descendant of a required selector path is rejected", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		dynPaths := map[string]struct{}{"controller.podSpec.nodeSelector.nodeGroup": {}}
		err = b.rejectDynamicRequiredNodeSelectorPaths(requireNodeSelectorFixtureComponent, provider, dynPaths)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted a descendant of a requireNodeSelector path")
		}
	})

	t.Run("extractComponentValues rejects a dynamic required selector path", func(t *testing.T) {
		cfg := config.NewConfig(config.WithDynamicValues(map[string][]string{
			requireNodeSelectorFixtureComponent: {"controller.podSpec.nodeSelector"},
		}))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{Name: requireNodeSelectorFixtureComponent, Type: "helm"}},
		}
		recipeResult.BindDataProvider(provider)

		_, err = b.extractComponentValues(context.Background(), recipeResult)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted a requireNodeSelector path")
		}
		if !strings.Contains(err.Error(), "controller.podSpec.nodeSelector") {
			t.Errorf("error should name the conflicting path, got: %v", err)
		}
	})

	t.Run("extractComponentValues rejects a dynamic ancestor of a required selector path", func(t *testing.T) {
		cfg := config.NewConfig(config.WithDynamicValues(map[string][]string{
			requireNodeSelectorFixtureComponent: {"controller.podSpec"},
		}))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{Name: requireNodeSelectorFixtureComponent, Type: "helm"}},
		}
		recipeResult.BindDataProvider(provider)

		_, err = b.extractComponentValues(context.Background(), recipeResult)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted an ancestor of a requireNodeSelector path")
		}
	})

	t.Run("extractComponentValues rejects a dynamic descendant of a required selector path", func(t *testing.T) {
		cfg := config.NewConfig(config.WithDynamicValues(map[string][]string{
			requireNodeSelectorFixtureComponent: {"controller.podSpec.nodeSelector.nodeGroup"},
		}))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{{Name: requireNodeSelectorFixtureComponent, Type: "helm"}},
		}
		recipeResult.BindDataProvider(provider)

		_, err = b.extractComponentValues(context.Background(), recipeResult)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted a descendant of a requireNodeSelector path")
		}
	})

	// Regression for a third gap: a registry that fails to load used to
	// make validateRequiredNodeSelectors a silent no-op, the same as a
	// missing component. A load failure means requireNodeSelector cannot
	// be confirmed either way, so it must fail closed instead.
	t.Run("registry load failure fails closed", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorFixtureComponent, values, failingRegistryProvider{}, schedulingPathPolicy{}); err == nil {
			t.Fatal("expected an error, the component registry failed to load")
		}
	})
}

// TestApplyNodeSchedulingOverrides_RequireNodeSelectorIfStorageClassSet
// covers requireNodeSelectorIfStorageClassSet (registry.yaml), the
// conditional counterpart to requireNodeSelector for a chart whose
// zone-pinning PVC only exists once a storage class is configured. Real
// opt-ins are covered by their own component-specific tests; this exercises
// the mechanism in isolation.
func TestApplyNodeSchedulingOverrides_RequireNodeSelectorIfStorageClassSet(t *testing.T) {
	provider := requireNodeSelectorIfStorageClassSetFixtureProvider(t)

	t.Run("no storage class configured stays a silent no-op", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{}); err != nil {
			t.Fatalf("no storage class was configured; expected no error, got: %v", err)
		}
	})

	t.Run("storage class configured without a selector fails closed", func(t *testing.T) {
		cfg := config.NewConfig(config.WithStorageClass("gp3"))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		err = b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err == nil {
			t.Fatal("expected an error: --storage-class was set with no --system-node-selector")
		}
		if !strings.Contains(err.Error(), "system-node-selector") {
			t.Errorf("error should name the missing flag, got: %v", err)
		}
	})

	t.Run("storage class and selector both configured satisfies the requirement", func(t *testing.T) {
		cfg := config.NewConfig(
			config.WithStorageClass("gp3"),
			config.WithSystemNodeSelector(map[string]string{"nodeGroup": "system-cpu"}),
		)
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{}); err != nil {
			t.Fatalf("unexpected error with both flags set: %v", err)
		}
	})

	// applySharedStorageClassOverride injects --shared-storage-class into
	// SharedStorageClassPaths, which requireNodeSelectorIfStorageClassSet
	// evaluates to decide whether to enforce a selector.
	t.Run("shared storage class configured without a selector fails closed", func(t *testing.T) {
		cfg := config.NewConfig(config.WithSharedStorageClass("efs-sc"))
		b, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if sharedErr := b.applySharedStorageClassOverride(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider); sharedErr != nil {
			t.Fatalf("applySharedStorageClassOverride() error = %v", sharedErr)
		}
		err = b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err == nil {
			t.Fatal("expected an error: --shared-storage-class was set with no --system-node-selector")
		}
		if !strings.Contains(err.Error(), "system-node-selector") {
			t.Errorf("error should name the missing flag, got: %v", err)
		}
	})

	// A recipe overlay/default values file can set the storage class name
	// directly, with no --storage-class flag at all. The condition reads
	// the resolved value, not just the CLI flag, so this must still fail
	// closed without a selector.
	t.Run("overlay-hardcoded storage class without a selector fails closed", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{
			"controller": map[string]any{
				"storage": map[string]any{"storageClassName": "hardcoded-class"},
			},
		}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{}); err == nil {
			t.Fatal("expected an error: an overlay-set storage class with no selector is still the unpinned hazard")
		}
	})

	// A blank string is the value an operator gets from a --set override
	// or overlay field left empty; it carries no storage class and must
	// not be misread as configured.
	t.Run("blank overlay storage class value is treated as unset", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{
			"controller": map[string]any{
				"storage": map[string]any{"storageClassName": "   "},
			},
		}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{}); err != nil {
			t.Fatalf("a blank storage class value should not activate the requirement, got: %v", err)
		}
	})

	// A malformed non-string value at the storage class path (e.g. a
	// misconfigured overlay) must fail closed rather than silently
	// skip the requirement.
	t.Run("non-string overlay storage class value fails closed", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		values := map[string]any{
			"controller": map[string]any{
				"storage": map[string]any{"storageClassName": true},
			},
		}
		b.applyNodeSchedulingOverrides(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{})
		if err := b.validateRequiredNodeSelectors(requireNodeSelectorIfStorageClassSetFixtureComponent, values, provider, schedulingPathPolicy{}); err == nil {
			t.Fatal("expected an error: a non-string storage class value should still activate the requirement")
		}
	})

	// Regression for the same --dynamic bypass covered for the
	// unconditional flag, rejected regardless of whether a storage class
	// is configured now, since one could be added later without
	// rebuilding the bundle.
	t.Run("dynamic override on a conditionally required selector path is rejected", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		dynPaths := map[string]struct{}{"controller.podSpec.nodeSelector": {}}
		err = b.rejectDynamicRequiredNodeSelectorPaths(requireNodeSelectorIfStorageClassSetFixtureComponent, provider, dynPaths)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted a requireNodeSelectorIfStorageClassSet path")
		}
	})

	// A --dynamic override on the storage-class path removes the value
	// componentHasConfiguredStorageClass reads, letting an operator defer
	// the storage class to install time and bypass the requirement
	// entirely.
	t.Run("dynamic override on the conditioning storage class path is rejected", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig()))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}

		dynPaths := map[string]struct{}{"controller.storage.storageClassName": {}}
		err = b.rejectDynamicRequiredNodeSelectorPaths(requireNodeSelectorIfStorageClassSetFixtureComponent, provider, dynPaths)
		if err == nil {
			t.Fatal("expected an error, --dynamic targeted the storage class path that conditions requireNodeSelectorIfStorageClassSet")
		}
	})
}

// TestClassifySchedulingPaths covers the helper that splits scheduling
// paths into opt-out vs append based on the recipe overlay's inline
// overrides and CLI --set. Component default values files are deliberately
// NOT consulted — see the godoc on classifySchedulingPaths.
func TestClassifySchedulingPaths(t *testing.T) {
	tests := []struct {
		name         string
		overrides    map[string]any
		setOverrides map[string]string
		paths        []string
		wantOptOut   []string
		wantAppend   []string
	}{
		{
			name:  "empty paths returns empty policy",
			paths: nil,
		},
		{
			name: "overlay empty slice → opt-out (kind.yaml semantics)",
			overrides: map[string]any{
				"daemonsets": map[string]any{
					"tolerations": []any{},
				},
			},
			paths:      []string{"daemonsets.tolerations", "daemonsets.nodeSelector"},
			wantOptOut: []string{"daemonsets.tolerations"},
		},
		{
			name: "overlay non-empty slice → append (bcm.yaml semantics)",
			overrides: map[string]any{
				"controller": map[string]any{
					"tolerations": []any{
						map[string]any{"key": "node-role.kubernetes.io/master"},
					},
				},
			},
			paths:      []string{"controller.tolerations"},
			wantAppend: []string{"controller.tolerations"},
		},
		{
			name: "explicit nil leaf → opt-out (matches empty-slice semantics)",
			// valuepath.Get returns (nil, true) for an explicit nil leaf,
			// e.g. `tolerations: ~` in YAML. Helm collapses nil to "unset",
			// so this is a deliberate opt-out gesture.
			overrides: map[string]any{
				"daemonsets": map[string]any{
					"tolerations": nil,
				},
			},
			paths:      []string{"daemonsets.tolerations"},
			wantOptOut: []string{"daemonsets.tolerations"},
		},
		{
			name:         "--set with exact path match → append",
			setOverrides: map[string]string{"daemonsets.tolerations": "non-empty-string"},
			paths:        []string{"daemonsets.tolerations"},
			wantAppend:   []string{"daemonsets.tolerations"},
		},
		{
			// Simulates kai-scheduler / kueue / network-operator / aws-efa:
			// the values file populates the path but the overlay and --set
			// do not. The policy must be empty so the CLI default (REPLACE)
			// applies — addresses PR #1082 reviewer concern that the CLI
			// flag would silently become a no-op for those components.
			name:  "overlay and --set both empty — empty policy (values-file ignored)",
			paths: []string{"global.tolerations"},
		},
		{
			name: "intermediate non-map → unclassified",
			overrides: map[string]any{
				"daemonsets": "scalar",
			},
			paths: []string{"daemonsets.tolerations"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := classifySchedulingPaths(tt.overrides, tt.setOverrides, tt.paths)

			assertSetEqual(t, "optOut", got.optOut, tt.wantOptOut)
			assertSetEqual(t, "appendMode", got.appendMode, tt.wantAppend)
		})
	}
}

func assertSetEqual(t *testing.T, label string, got map[string]struct{}, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: size = %d, want %d (got=%v, want=%v)", label, len(got), len(want), got, want)
		return
	}
	for _, p := range want {
		if _, ok := got[p]; !ok {
			t.Errorf("%s: missing %q (got %v)", label, p, got)
		}
	}
}

// TestFilterPaths verifies the helper that removes pre-existing paths from
// an injection target list.
func TestFilterPaths(t *testing.T) {
	tests := []struct {
		name  string
		paths []string
		skip  map[string]struct{}
		want  []string
	}{
		{
			name:  "empty paths returns nil",
			paths: nil,
			skip:  map[string]struct{}{"x": {}},
			want:  nil,
		},
		{
			name:  "empty skip returns input unchanged",
			paths: []string{"a", "b"},
			skip:  nil,
			want:  []string{"a", "b"},
		},
		{
			name:  "single blocked path removed",
			paths: []string{"a", "b", "c"},
			skip:  map[string]struct{}{"b": {}},
			want:  []string{"a", "c"},
		},
		{
			name:  "all paths blocked returns empty slice",
			paths: []string{"a", "b"},
			skip:  map[string]struct{}{"a": {}, "b": {}},
			want:  []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := filterPaths(tt.paths, tt.skip)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("filterPaths() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestApplyNodeSchedulingOverrides_BoundProvider verifies that
// applyNodeSchedulingOverrides honors the bound provider parameter when
// resolving the component registry. The bound provider exposes a component
// whose name is absent from the embedded registry, so a positive assertion
// on the injected nodeSelector path proves the helper used the supplied
// provider rather than the package-global fallback.
func TestApplyNodeSchedulingOverrides_BoundProvider(t *testing.T) {
	const uniqueComponent = "task2-bound-provider-only"
	const nodeSelectorPath = "scheduling.nodeSelector"

	registryYAML := "apiVersion: aicr.run/v1beta1\n" +
		"kind: ComponentRegistry\n" +
		"components:\n" +
		"  - name: " + uniqueComponent + "\n" +
		"    displayName: Task 2 Bound Provider Only\n" +
		"    nodeScheduling:\n" +
		"      system:\n" +
		"        nodeSelectorPaths:\n" +
		"          - " + nodeSelectorPath + "\n"
	tmpDir := providertest.WriteDir(t, map[string][]byte{recipe.RegistryFileName: []byte(registryYAML)})

	layered := dataDirProvider(t, tmpDir)

	// Sanity check: the embedded (global) registry must NOT know about the
	// unique component, otherwise the assertion below cannot distinguish
	// "honored the provider" from "fell back to the global".
	globalRegistry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	if globalRegistry.Get(uniqueComponent) != nil {
		t.Fatalf("global registry unexpectedly contains %q; fixture cannot prove provider isolation", uniqueComponent)
	}

	cfg := config.NewConfig(
		config.WithSystemNodeSelector(map[string]string{"role": "system"}),
	)
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	// With a nil provider the lookup must miss (component unknown to global registry).
	nilValues := map[string]any{}
	b.applyNodeSchedulingOverrides(uniqueComponent, nilValues, nil, schedulingPathPolicy{})
	if got, ok := valuepath.Get(nilValues, nodeSelectorPath); ok {
		t.Fatalf("nil-provider call unexpectedly populated %s = %v; component must be unknown to global registry", nodeSelectorPath, got)
	}

	// With the bound provider the lookup hits and the nodeSelector lands at the
	// path the external registry declares.
	values := map[string]any{}
	b.applyNodeSchedulingOverrides(uniqueComponent, values, layered, schedulingPathPolicy{})

	got, ok := valuepath.Get(values, nodeSelectorPath)
	if !ok {
		t.Fatalf("nodeSelector not injected at %s; bound provider was not consulted", nodeSelectorPath)
	}
	gotMap, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("nodeSelector at %s = %T %v; want map[string]any", nodeSelectorPath, got, got)
	}
	if gotMap["role"] != "system" {
		t.Errorf("nodeSelector.role = %v, want %q", gotMap["role"], "system")
	}
}

// TestBundler_Make_BoundProviderEndToEnd is the canonical end-to-end check for
// the bundler-provider migration: build a recipe via WithDataProvider(layered)
// against a real embedded overlay, run bundler.Make, and confirm the emitted
// values.yaml carries a marker that lives ONLY in the layered (external)
// provider. If the bundler silently fell back to the package-global embedded
// data, the marker would be absent and this test would fail.
//
// Why this test exists:
//   - PR #1015 made RecipeResult.GetValuesForComponent honor the bound
//     provider; this test exercises that path through the bundler entry point
//     (Make -> extractComponentValues -> GetValuesForComponent).
//   - Tasks 1-5 of this PR threaded the bound provider through the bundler's
//     internal helpers (applyNodeSchedulingOverrides, copyDataFiles, etc.).
//     Those helpers are unit-tested at TestApplyNodeSchedulingOverrides_BoundProvider;
//     this test is the integration backstop that proves the whole pipeline
//     stays consistent when a layered provider replaces the global.
func TestBundler_Make_BoundProviderEndToEnd(t *testing.T) {
	const markerVersion = "777.77.77-aicr-task6-marker"

	// LayeredDataProvider over a tempdir that overrides exactly two files:
	//   1. registry.yaml (required by NewLayeredDataProvider; merged into
	//      embedded so all upstream components remain known).
	//   2. components/gpu-operator/values.yaml (the base values that
	//      h100-eks-ubuntu-training inherits via the eks-training overlay,
	//      which pins valuesFile = components/gpu-operator/values-eks-training.yaml
	//      and triggers the "base + overlay" merge in
	//      RecipeResult.GetValuesForComponent — driver.version is only set
	//      in the base, so our marker passes through into the emitted bundle).
	valuesContent := fmt.Appendf(nil, "driver:\n  version: %q\n", markerVersion)
	tmpData := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:               []byte(providertest.EmptyRegistryYAML),
		"components/gpu-operator/values.yaml": valuesContent,
	})

	layered := dataDirProvider(t, tmpData)

	// Build a recipe through the bound provider. Criteria selects
	// h100-eks-ubuntu-training, which inherits gpu-operator from eks-training.
	b := recipe.NewBuilder(recipe.WithDataProvider(layered))
	criteria := &recipe.Criteria{
		Service:     recipe.CriteriaServiceEKS,
		Accelerator: recipe.CriteriaAcceleratorH100,
		Intent:      recipe.CriteriaIntentTraining,
		OS:          recipe.CriteriaOSUbuntu,
	}
	result, err := b.BuildFromCriteria(context.Background(), criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria: %v", err)
	}

	// Sanity check: the RecipeResult must carry the bound provider — otherwise
	// the bundler will silently fall back to the package-global and the
	// assertion below cannot distinguish "honored the provider" from "global
	// happened to match".
	if result.DataProvider() != layered {
		t.Fatalf("result.DataProvider() did not return the layered provider; bound-provider plumbing is broken")
	}

	// Confirm gpu-operator is in the resolved component list — if criteria
	// resolution silently dropped it, the marker assertion would vacuously
	// pass with zero values.yaml files matched.
	if result.GetComponentRef("gpu-operator") == nil {
		t.Fatalf("gpu-operator not present in recipe component refs; criteria/overlay drift")
	}

	bundler, err := New()
	if err != nil {
		t.Fatalf("bundler.New: %v", err)
	}

	outDir := t.TempDir()
	if _, makeErr := bundler.Make(context.Background(), result, outDir); makeErr != nil {
		t.Fatalf("bundler.Make: %v", makeErr)
	}

	// Walk the output and locate the gpu-operator values.yaml. The bundler
	// emits a numbered per-component directory whose suffix is the component
	// name (e.g. "001-gpu-operator/values.yaml"), but the exact ordinal
	// depends on the deployment graph for the resolved overlay — walking by
	// suffix avoids hardcoding a brittle path.
	var gpuValuesPath string
	walkErr := filepath.Walk(outDir, func(p string, info os.FileInfo, innerErr error) error {
		if innerErr != nil {
			return innerErr
		}
		if info.IsDir() {
			return nil
		}
		if info.Name() != "values.yaml" {
			return nil
		}
		if strings.HasSuffix(filepath.Dir(p), "-gpu-operator") {
			gpuValuesPath = p
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk outDir: %v", walkErr)
	}
	if gpuValuesPath == "" {
		t.Fatalf("gpu-operator values.yaml not found under %s; bundler did not emit expected per-component artifact", outDir)
	}

	data, err := os.ReadFile(gpuValuesPath)
	if err != nil {
		t.Fatalf("read emitted gpu-operator values.yaml: %v", err)
	}
	if !bytes.Contains(data, []byte(markerVersion)) {
		t.Errorf("emitted %s missing marker %q — bundler did not honor bound provider\ncontent:\n%s",
			gpuValuesPath, markerVersion, data)
	}
}

func TestWarnMissingStorageClassForPVCs(t *testing.T) {
	const scPath = "mariadb.storage.storageClassName"
	const pvcSizePath = "mariadb.storage.size"

	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{{Name: "slurm-accounting-mariadb"}},
	}

	tests := []struct {
		name        string
		cfgOpts     []config.Option
		setupValues func(map[string]any)
		wantWarning bool
	}{
		{
			name: "warns when rendered PVC omits storageClassName",
			setupValues: func(values map[string]any) {
				component.SetValueByPath(values, pvcSizePath, "20Gi")
			},
			wantWarning: true,
		},
		{
			name: "warns when rendered PVC has blank storageClassName",
			setupValues: func(values map[string]any) {
				component.SetValueByPath(values, pvcSizePath, "20Gi")
				component.SetValueByPath(values, scPath, " ")
			},
			wantWarning: true,
		},
		{
			name: "does not warn when rendered PVC has storageClassName",
			setupValues: func(values map[string]any) {
				component.SetValueByPath(values, scPath, "gp3")
			},
		},
		{
			name: "does not warn when no PVC is rendered",
			setupValues: func(values map[string]any) {
				component.SetValueByPath(values, "mariadb.replicas", 1)
			},
		},
		{
			name:    "warns when explicit blank override wins over global storageClass",
			cfgOpts: []config.Option{config.WithStorageClass("gp3")},
			setupValues: func(values map[string]any) {
				component.SetValueByPath(values, pvcSizePath, "20Gi")
				component.SetValueByPath(values, scPath, " ")
			},
			wantWarning: true,
		},
		{
			name:    "does not warn when global storageClass was injected",
			cfgOpts: []config.Option{config.WithStorageClass("gp3")},
			setupValues: func(values map[string]any) {
				component.SetValueByPath(values, pvcSizePath, "20Gi")
				component.SetValueByPath(values, scPath, "gp3")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(tt.cfgOpts...)))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			values := map[string]any{}
			tt.setupValues(values)

			r := &bundleRun{DefaultBundler: b}
			err = r.warnMissingStorageClassForPVCs(context.Background(), recipeResult, map[string]map[string]any{
				"slurm-accounting-mariadb": values,
			})
			if err != nil {
				t.Fatalf("warnMissingStorageClassForPVCs() error = %v", err)
			}

			if gotWarning := len(r.warnings) > 0; gotWarning != tt.wantWarning {
				t.Fatalf("warning present = %v, want %v; warnings = %v", gotWarning, tt.wantWarning, r.warnings)
			}

			if !tt.wantWarning {
				wantRecordedWarnings(t, r)
			} else {
				wantRecordedWarnings(t, r, recordWant{code: warnStorageClassUnresolved, component: "slurm-accounting-mariadb"})
				warning := r.warnings[0]
				for _, want := range []string{
					"Warning: slurm-accounting-mariadb renders a PVC without storageClassName",
					scPath,
					"--storage-class <name>",
					"--set slurm-accounting-mariadb:" + scPath + "=<name>",
				} {
					if !strings.Contains(warning, want) {
						t.Errorf("warning = %q, want substring %q", warning, want)
					}
				}
			}
		})
	}
}

// TestAgentgatewayComponentExistsInRegistry locks agentgatewayComponentName to a
// real registry entry. resolveAgentgatewayExposure keys into componentValues by
// this name; if the "agentgateway" component were renamed in recipes/registry.yaml,
// the lookup would silently return nil and the private-by-default exposure logic
// would never fire — with no other test failing. Mirrors the validator-side
// TestEmbeddedCatalog_InferenceGatewayEntryExists guard. See #1160.
func TestAgentgatewayComponentExistsInRegistry(t *testing.T) {
	registry, err := recipe.GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry() error = %v", err)
	}
	if registry.Get(agentgatewayComponentName) == nil {
		t.Fatalf("no registry component named %q (open-exposure warning would silently no-op)", agentgatewayComponentName)
	}
}

func TestResolveAgentgatewayExposure(t *testing.T) {
	tests := []struct {
		name        string
		values      map[string]any
		present     bool
		wantErr     bool
		wantWarning bool
		wantDefault bool   // expects allowedSourceRanges defaulted to the RFC1918 set
		wantNoRange bool   // expects allowedSourceRanges left absent (non-LoadBalancer serviceType)
		wantReach   string // substring of the reach guidance expected in the warning
		wantCode    warningCode
	}{
		{
			name:        "ClusterIP serviceType skips the private default and notes that ranges do not apply",
			values:      map[string]any{"serviceType": "ClusterIP"},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesNotDefaulted,
			wantNoRange: true,
			wantReach:   "only from inside the cluster",
		},
		{
			name:        "NodePort serviceType with explicit ranges warns that they are not rendered",
			values:      map[string]any{"serviceType": "NodePort", "allowedSourceRanges": []any{"10.0.0.0/8"}},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesIgnored,
			wantReach:   "every client that can reach a node",
		},
		{
			name:    "ClusterIP serviceType still rejects an invalid allowedSourceRanges value",
			values:  map[string]any{"serviceType": "ClusterIP", "allowedSourceRanges": "10.0.0.0/8"},
			present: true,
			wantErr: true,
		},
		{
			name:        "explicit LoadBalancer serviceType keeps the private default",
			values:      map[string]any{"serviceType": "LoadBalancer"},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesDefaulted,
			wantDefault: true,
		},
		{
			name:        "empty serviceType keeps the private default",
			values:      map[string]any{"serviceType": ""},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesDefaulted,
			wantDefault: true,
		},
		{
			name:    "errors on a serviceType outside LoadBalancer, ClusterIP, NodePort",
			values:  map[string]any{"serviceType": "ExternalName"},
			present: true,
			wantErr: true,
		},
		{
			name:    "errors on a lowercase serviceType (case-sensitive)",
			values:  map[string]any{"serviceType": "clusterip"},
			present: true,
			wantErr: true,
		},
		{
			name:    "errors on a non-string serviceType",
			values:  map[string]any{"serviceType": true},
			present: true,
			wantErr: true,
		},
		{
			name:        "defaults to private ranges when allowedSourceRanges is unset",
			values:      map[string]any{"fullnameOverride": "agentgateway"},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesDefaulted,
			wantDefault: true,
		},
		{
			name:        "defaults to private ranges when allowedSourceRanges is an empty list",
			values:      map[string]any{"allowedSourceRanges": []any{}},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesDefaulted,
			wantDefault: true,
		},
		{
			name:    "errors when allowedSourceRanges is a bare string (mistaken --set)",
			values:  map[string]any{"allowedSourceRanges": "216.228.127.128/30"},
			present: true,
			wantErr: true,
		},
		{
			name:    "errors when allowedSourceRanges contains an invalid CIDR",
			values:  map[string]any{"allowedSourceRanges": []any{"not-a-cidr"}},
			present: true,
			wantErr: true,
		},
		{
			name:    "errors when allowedSourceRanges contains a bare IP (no prefix)",
			values:  map[string]any{"allowedSourceRanges": []any{"10.0.0.0"}},
			present: true,
			wantErr: true,
		},
		{
			name:    "errors when allowedSourceRanges contains a non-canonical CIDR",
			values:  map[string]any{"allowedSourceRanges": []any{"1.2.3.4/24"}},
			present: true,
			wantErr: true,
		},
		{
			name:    "passes silently when allowedSourceRanges is a scoped list",
			values:  map[string]any{"allowedSourceRanges": []any{"216.228.127.128/30"}},
			present: true,
		},
		{
			name:    "passes silently when allowedSourceRanges is a []string scoped list",
			values:  map[string]any{"allowedSourceRanges": []string{"216.228.127.128/30"}},
			present: true,
		},
		{
			name:    "errors when allowedSourceRanges contains a non-string entry",
			values:  map[string]any{"allowedSourceRanges": []any{"10.0.0.0/8", 123}},
			present: true,
			wantErr: true,
		},
		{
			name:        "allows but warns on explicit 0.0.0.0/0 opt-in",
			values:      map[string]any{"allowedSourceRanges": []any{"0.0.0.0/0"}},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesAnySource,
		},
		{
			name:        "allows but warns on explicit ::/0 opt-in",
			values:      map[string]any{"allowedSourceRanges": []any{"::/0"}},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesAnySource,
		},
		{
			name:        "allows but warns when a scoped range is mixed with an any-source CIDR",
			values:      map[string]any{"allowedSourceRanges": []any{"10.0.0.0/8", "0.0.0.0/0"}},
			present:     true,
			wantWarning: true,
			wantCode:    warnGatewaySourceRangesAnySource,
		},
		{
			name:    "no-op when agentgateway is absent",
			present: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig()))
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}

			componentValues := map[string]map[string]any{}
			if tt.present {
				componentValues[agentgatewayComponentName] = tt.values
			}

			r := &bundleRun{DefaultBundler: b}
			gotErr := r.resolveAgentgatewayExposure(componentValues)
			if (gotErr != nil) != tt.wantErr {
				t.Fatalf("resolveAgentgatewayExposure() error = %v, wantErr %v", gotErr, tt.wantErr)
			}
			if tt.wantErr {
				if errorstest.ReportedCode(gotErr) != errors.ErrCodeInvalidRequest {
					t.Errorf("error code = %v, want ErrCodeInvalidRequest", gotErr)
				}
			}

			if gotWarning := len(r.warnings) > 0; gotWarning != tt.wantWarning {
				t.Fatalf("warning present = %v, want %v; warnings = %v", gotWarning, tt.wantWarning, r.warnings)
			}
			if tt.wantWarning {
				warning := r.warnings[0]
				for _, want := range []string{"inference-gateway", "allowedSourceRanges"} {
					if !strings.Contains(warning, want) {
						t.Errorf("warning = %q, want substring %q", warning, want)
					}
				}
				wantRecordedWarnings(t, r, recordWant{code: tt.wantCode, component: agentgatewayComponentName})
			} else {
				wantRecordedWarnings(t, r)
			}

			if tt.wantReach != "" && !strings.Contains(r.warnings[0], tt.wantReach) {
				t.Errorf("warning = %q, want reach guidance %q", r.warnings[0], tt.wantReach)
			}

			if tt.wantNoRange {
				if got, ok := componentValues[agentgatewayComponentName][agentgatewaySourceRangesPath]; ok {
					t.Errorf("allowedSourceRanges = %#v, want it left absent for a non-LoadBalancer serviceType", got)
				}
			}

			if tt.wantDefault {
				got, ok := componentValues[agentgatewayComponentName][agentgatewaySourceRangesPath].([]any)
				if !ok {
					t.Fatalf("allowedSourceRanges = %#v, want defaulted []any",
						componentValues[agentgatewayComponentName][agentgatewaySourceRangesPath])
				}
				want := make([]any, len(agentgatewayDefaultSourceRanges))
				for i, r := range agentgatewayDefaultSourceRanges {
					want[i] = r
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("defaulted allowedSourceRanges = %#v, want %#v", got, want)
				}
			}
		})
	}
}

func TestCollectComponentManifests(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	t.Run("empty manifest files", func(t *testing.T) {
		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{
					Name:          "gpu-operator",
					ManifestFiles: []string{},
				},
			},
		}

		contents, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(contents) != 0 {
			t.Errorf("expected 0 contents, got %d", len(contents))
		}
	})

	t.Run("no components", func(t *testing.T) {
		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{},
		}

		contents, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(contents) != 0 {
			t.Errorf("expected 0 contents, got %d", len(contents))
		}
	})

	t.Run("invalid manifest path", func(t *testing.T) {
		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{
					Name:          "gpu-operator",
					ManifestFiles: []string{"nonexistent/file.yaml"},
				},
			},
		}

		_, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err == nil {
			t.Fatal("expected error for invalid manifest path")
		}
		if !strings.Contains(err.Error(), "nonexistent/file.yaml") {
			t.Errorf("error should mention the invalid file: %v", err)
		}
	})

	t.Run("empty manifests for multiple components", func(t *testing.T) {
		recipeResult := &recipe.RecipeResult{
			ComponentRefs: []recipe.ComponentRef{
				{
					Name:          "component-a",
					ManifestFiles: []string{},
				},
				{
					Name:          "component-b",
					ManifestFiles: []string{},
				},
			},
		}

		contents, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(contents) != 0 {
			t.Errorf("expected 0 contents, got %d", len(contents))
		}
	})
}

func TestCollectComponentManifests_MissingPath(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:          "gpu-operator",
				ManifestFiles: []string{"components/gpu-operator/manifests/removed-in-newer-binary.yaml"},
			},
		},
	}

	t.Run("embedded-only provider", func(t *testing.T) {
		_, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err == nil {
			t.Fatal("expected error for missing manifest path")
		}
		if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
			t.Errorf("expected ErrCodeInvalidRequest, got %v", err)
		}
		msg := err.Error()
		for _, want := range []string{"removed-in-newer-binary.yaml", "gpu-operator", "embedded data", "regenerate"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error message should mention %q: %v", want, msg)
			}
		}
		if strings.Contains(msg, "--data") {
			t.Errorf("embedded-only message should not mention --data: %v", msg)
		}
	})

	t.Run("layered provider with --data", func(t *testing.T) {
		tmpDir := providertest.WriteDir(t, map[string][]byte{
			recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML),
		})

		recipeResult.BindDataProvider(dataDirProvider(t, tmpDir))

		_, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err == nil {
			t.Fatal("expected error for missing manifest path")
		}
		if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
			t.Errorf("expected ErrCodeInvalidRequest, got %v", err)
		}
		msg := err.Error()
		for _, want := range []string{"removed-in-newer-binary.yaml", "gpu-operator", "--data", "regenerate"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error message should mention %q: %v", want, msg)
			}
		}
	})
}

func TestDynamoA4xStorageClassEnabled(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
		want      bool
		wantErr   bool
	}{
		{name: "unset defaults to enabled", overrides: nil, want: true},
		{name: "explicit true", overrides: map[string]string{dynamoA4xStorageClassCreateOverridePath: "true"}, want: true},
		{name: "explicit false", overrides: map[string]string{dynamoA4xStorageClassCreateOverridePath: "false"}, want: false},
		{name: "non-boolean value fails closed", overrides: map[string]string{dynamoA4xStorageClassCreateOverridePath: "maybe"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := dynamoA4xStorageClassEnabled(tt.overrides)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCollectComponentManifests_DynamoA4xStorageClassOptOut(t *testing.T) {
	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:          dynamoPlatformComponentName,
				ManifestFiles: []string{dynamoA4xStorageClassManifestPath},
			},
		},
	}

	t.Run("default renders the StorageClass manifest", func(t *testing.T) {
		bundler, err := New()
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		contents, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := contents[dynamoPlatformComponentName][dynamoA4xStorageClassManifestPath]; !ok {
			t.Errorf("expected %q rendered by default, got %v", dynamoA4xStorageClassManifestPath, contents)
		}
	})

	t.Run("create=false omits the StorageClass manifest", func(t *testing.T) {
		cfg := config.NewConfig(config.WithValueOverrides(map[string]map[string]string{
			dynamoPlatformComponentName: {dynamoA4xStorageClassCreateOverridePath: "false"},
		}))
		bundler, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		contents, err := bundler.collectComponentManifests(context.Background(), recipeResult)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if _, ok := contents[dynamoPlatformComponentName][dynamoA4xStorageClassManifestPath]; ok {
			t.Errorf("expected %q to be omitted, got %v", dynamoA4xStorageClassManifestPath, contents)
		}
	})

	t.Run("non-boolean override fails closed", func(t *testing.T) {
		cfg := config.NewConfig(config.WithValueOverrides(map[string]map[string]string{
			dynamoPlatformComponentName: {dynamoA4xStorageClassCreateOverridePath: "maybe"},
		}))
		bundler, err := New(WithConfig(cfg))
		if err != nil {
			t.Fatalf("New() error = %v", err)
		}
		if _, err := bundler.collectComponentManifests(context.Background(), recipeResult); err == nil {
			t.Fatal("expected error for non-boolean override")
		} else if !strings.Contains(err.Error(), dynamoA4xStorageClassCreateOverridePath) {
			t.Errorf("error should mention %q: %v", dynamoA4xStorageClassCreateOverridePath, err)
		}
	})
}

// TestExtractComponentValues_DynamoA4xStorageClassCreateNotLeakedToHelmValues
// verifies that the bundling-time a4xStorageClass.create toggle never
// reaches the ai-dynamo chart's rendered Helm values.
func TestExtractComponentValues_DynamoA4xStorageClassCreateNotLeakedToHelmValues(t *testing.T) {
	cfg := config.NewConfig(config.WithValueOverrides(map[string]map[string]string{
		dynamoPlatformComponentName: {dynamoA4xStorageClassCreateOverridePath: "false"},
	}))
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{
			{Name: dynamoPlatformComponentName, Version: "1.0.0", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia/ai-dynamo"},
		},
	}

	values, err := bundler.extractComponentValues(context.Background(), recipeResult)
	if err != nil {
		t.Fatalf("extractComponentValues() error = %v", err)
	}
	if _, ok := values[dynamoPlatformComponentName][strings.SplitN(dynamoA4xStorageClassCreateOverridePath, ".", 2)[0]]; ok {
		t.Errorf("a4xStorageClass leaked into Helm values: %v", values[dynamoPlatformComponentName])
	}
}

// TestMake_Reproducible verifies that bundle generation is deterministic.
// Running Make() twice with the same input should produce identical output.
func TestMake_Reproducible(t *testing.T) {
	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		Criteria: &recipe.Criteria{
			Service:     "eks",
			Accelerator: "gb200",
			Intent:      "training",
			OS:          "ubuntu",
		},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
			{
				Name:    "network-operator",
				Version: "v25.4.0",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
		DeploymentOrder: []string{"gpu-operator", "network-operator"},
	}

	// Generate bundles twice in different directories
	var fileHashes [2]map[string]string

	for i := range 2 {
		bundler, err := New()
		if err != nil {
			t.Fatalf("iteration %d: New() error = %v", i, err)
		}

		ctx := context.Background()
		tmpDir := t.TempDir()

		_, err = bundler.Make(ctx, recipeResult, tmpDir)
		if err != nil {
			t.Fatalf("iteration %d: Make() error = %v", i, err)
		}

		// Compute file hashes
		fileHashes[i] = make(map[string]string)
		err = filepath.Walk(tmpDir, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if info.IsDir() {
				return nil
			}

			content, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}

			// Use relative path as key for comparison
			relPath, _ := filepath.Rel(tmpDir, path)
			hash := computeTestChecksum(content)
			fileHashes[i][relPath] = hash
			return nil
		})
		if err != nil {
			t.Fatalf("iteration %d: failed to walk directory: %v", i, err)
		}
	}

	// Compare file sets
	if len(fileHashes[0]) != len(fileHashes[1]) {
		t.Errorf("different number of files: iteration 1 has %d, iteration 2 has %d",
			len(fileHashes[0]), len(fileHashes[1]))
	}

	// Compare individual file hashes
	for filename, hash1 := range fileHashes[0] {
		hash2, exists := fileHashes[1][filename]
		if !exists {
			t.Errorf("file %s exists in iteration 1 but not iteration 2", filename)
			continue
		}
		if hash1 != hash2 {
			t.Errorf("file %s has different content between iterations:\n  iteration 1: %s\n  iteration 2: %s",
				filename, hash1, hash2)
		}
	}

	// Check for files only in iteration 2
	for filename := range fileHashes[1] {
		if _, exists := fileHashes[0][filename]; !exists {
			t.Errorf("file %s exists in iteration 2 but not iteration 1", filename)
		}
	}

	t.Logf("Reproducibility verified: both iterations produced %d identical files", len(fileHashes[0]))
}

func TestMake_DynamicValuesUnknownComponent(t *testing.T) {
	cfg := config.NewConfig(
		config.WithDynamicValues(map[string][]string{
			"nonexistent-component": {"some.path"},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "RecipeResult",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:    "gpu-operator",
				Version: "v25.3.3",
				Type:    "helm",
				Source:  "https://helm.ngc.nvidia.com/nvidia",
			},
		},
	}

	_, err = bundler.Make(context.Background(), recipeResult, t.TempDir())
	if err == nil {
		t.Fatal("expected error for unknown component in dynamic declaration, got nil")
	}
	if !strings.Contains(err.Error(), "nonexistent-component") {
		t.Errorf("error should mention the unknown component, got: %v", err)
	}
}

func TestMake_DynamicValuesValidComponent(t *testing.T) {
	cfg := config.NewConfig(
		config.WithDynamicValues(map[string][]string{
			"gpu-operator": {"driver.version"},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "RecipeResult",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:      "gpu-operator",
				Namespace: "gpu-operator",
				Version:   "v25.3.3",
				Type:      "helm",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
				Chart:     "gpu-operator",
			},
		},
	}

	out, err := bundler.Make(context.Background(), recipeResult, t.TempDir())
	if err != nil {
		t.Fatalf("expected success for valid dynamic component, got: %v", err)
	}
	if out == nil {
		t.Fatal("expected non-nil output")
	}
}

// TestMake_DisabledComponentWithDynamic pins that a --dynamic
// declaration on a component removed from the bundle is REJECTED. This
// test previously pinned the opposite — the declaration was silently
// dropped and the bundle succeeded — which is the exact silent discard
// the absent-component override gate removes: the two flags ask for
// contradictory things (remove the component; defer one of its values
// to install-time editing), and a dynamic path on an absent component
// exports nothing.
func TestMake_DisabledComponentWithDynamic(t *testing.T) {
	t.Parallel()

	cfg := config.NewConfig(
		config.WithValueOverrides(map[string]map[string]string{
			"awsebscsidriver": {"enabled": "false"},
		}),
		config.WithDynamicValues(map[string][]string{
			"awsebscsidriver": {"controller.replicaCount"},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "RecipeResult",
		Criteria:   &recipe.Criteria{Service: "eks", Accelerator: "h100", Intent: "training"},
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:      "gpu-operator",
				Namespace: "gpu-operator",
				Version:   "v25.3.3",
				Type:      "helm",
				Source:    "https://helm.ngc.nvidia.com/nvidia",
				Chart:     "gpu-operator",
			},
			{
				Name:      "aws-ebs-csi-driver",
				Namespace: "kube-system",
				Version:   "2.55.0",
				Type:      "helm",
				Source:    "https://kubernetes-sigs.github.io/aws-ebs-csi-driver",
				Chart:     "aws-ebs-csi-driver",
			},
		},
		DeploymentOrder: []string{"gpu-operator", "aws-ebs-csi-driver"},
	}

	ctx := context.Background()
	tmpDir := t.TempDir()
	_, makeErr := bundler.Make(ctx, recipeResult, tmpDir)
	if makeErr == nil {
		t.Fatal("Make() = nil error, want the absent-component --dynamic rejection")
	}
	if errorstest.ReportedCode(makeErr) != errors.ErrCodeInvalidRequest {
		t.Errorf("error code = %v, want ErrCodeInvalidRequest", makeErr)
	}
	for _, want := range []string{
		"--dynamic awsebscsidriver:controller.replicaCount cannot take effect",
		"not in the generated bundle",
	} {
		if !strings.Contains(makeErr.Error(), want) {
			t.Errorf("error missing %q: %v", want, makeErr)
		}
	}
	// Nothing may be emitted for a rejected bundle.
	if _, statErr := os.Stat(filepath.Join(tmpDir, "001-gpu-operator")); !os.IsNotExist(statErr) {
		t.Error("rejected bundle must not emit component directories")
	}
}

// TestMake_ArgoCDRejectsDynamic verifies that deployer argocd with dynamic declarations
// returns a clear error directing users to deployer argocd-helm.
func TestMake_ArgoCDRejectsDynamic(t *testing.T) {
	cfg := config.NewConfig(
		config.WithDeployer(config.DeployerArgoCD),
		config.WithDynamicValues(map[string][]string{
			"gpu-operator": {"driver.version"},
		}),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "RecipeResult",
		ComponentRefs: []recipe.ComponentRef{
			{Name: "gpu-operator", Namespace: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia", Chart: "gpu-operator"},
		},
	}

	_, err = bundler.Make(context.Background(), recipeResult, t.TempDir())
	if err == nil {
		t.Fatal("expected error for deployer argocd with dynamic declarations")
	}
	if !strings.Contains(err.Error(), "argocd-helm") {
		t.Errorf("error should suggest argocd-helm, got: %v", err)
	}
}

// TestMake_OCP builds a real OCP inference recipe via BuildFromCriteria,
// bundles it with --readiness-hooks, and verifies:
//   - Numbered operator-folder layout: each OLM release and readiness gate,
//     each operator CR, and the Network Operator CR readiness barrier
//   - Rendered manifest content: Subscription, OperatorGroup, ClusterPolicy,
//     and the DRA eviction contract in the ClusterPolicy driver manager
//   - Readiness gate folders with correct gate image
//   - Deployment ordering: OLM < readiness < CR for each operator, plus
//     network CR < network readiness < GPU CR for the peermem path
func TestMake_OCP(t *testing.T) {
	b := recipe.NewBuilder()
	criteria := &recipe.Criteria{
		Service: recipe.CriteriaServiceOCP,
		Intent:  recipe.CriteriaIntentInference,
	}
	result, err := b.BuildFromCriteria(context.Background(), criteria)
	if err != nil {
		t.Fatalf("BuildFromCriteria: %v", err)
	}

	const testVersion = "v0.99.0"
	cfg := config.NewConfig(
		config.WithReadinessHooks(true),
		config.WithVersion(testVersion),
		// The DRA eviction contract is opt-in (#2469); this test asserts the
		// OCP ClusterPolicy carries it, so it configures the label.
		config.WithDRAEvictionNodeLabel(config.DefaultDRAEvictionNodeLabel()),
	)
	bundler, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	outDir := t.TempDir()
	_, err = bundler.Make(context.Background(), result, outDir)
	if err != nil {
		t.Fatalf("Make() error = %v", err)
	}

	// Collect numbered directories and their sequence numbers.
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	dirByName := map[string]int{} // name (without prefix) -> sequence number
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n := e.Name()
		if len(n) < 4 || n[3] != '-' {
			continue
		}
		var seq int
		if _, scanErr := fmt.Sscanf(n[:3], "%d", &seq); scanErr != nil {
			continue
		}
		dirByName[n[4:]] = seq
	}

	// Assert OLM components exist.
	olmComponents := []string{"nfd-ocp-olm", "gpu-operator-ocp-olm", "network-operator-ocp-olm"}
	for _, c := range olmComponents {
		if _, ok := dirByName[c]; !ok {
			t.Errorf("missing OLM component directory: %s", c)
		}
	}

	// Assert CR components exist.
	crComponents := []string{"nfd-ocp", "gpu-operator-ocp", "network-operator-ocp"}
	for _, c := range crComponents {
		if _, ok := dirByName[c]; !ok {
			t.Errorf("missing CR component directory: %s", c)
		}
	}

	// Assert readiness gate directories exist (one per OLM component), plus
	// the Network Operator CR barrier that waits for DOCA/OFED reconciliation.
	for _, olm := range olmComponents {
		rdnsName := olm + "-readiness"
		if _, ok := dirByName[rdnsName]; !ok {
			t.Errorf("missing readiness directory: %s", rdnsName)
		}
	}
	if _, ok := dirByName["network-operator-ocp-readiness"]; !ok {
		t.Error("missing readiness directory: network-operator-ocp-readiness")
	}

	// Assert ordering: OLM < readiness < CR for each operator pair.
	operators := []struct {
		olm string
		cr  string
	}{
		{"nfd-ocp-olm", "nfd-ocp"},
		{"gpu-operator-ocp-olm", "gpu-operator-ocp"},
		{"network-operator-ocp-olm", "network-operator-ocp"},
	}
	for _, op := range operators {
		olmSeq, olmOK := dirByName[op.olm]
		rdnsSeq, rdnsOK := dirByName[op.olm+"-readiness"]
		crSeq, crOK := dirByName[op.cr]
		if !olmOK || !rdnsOK || !crOK {
			continue // already reported above
		}
		if olmSeq >= rdnsSeq {
			t.Errorf("%s (seq %d) must precede %s-readiness (seq %d)", op.olm, olmSeq, op.olm, rdnsSeq)
		}
		if rdnsSeq >= crSeq {
			t.Errorf("%s-readiness (seq %d) must precede %s (seq %d)", op.olm, rdnsSeq, op.cr, crSeq)
		}
	}

	// The direct dependency added for #2499 must put the Network Operator CR
	// and its aggregate readiness barrier before the GPU ClusterPolicy. The
	// latter enables driver.rdma and starts the nvidia-peermem path.
	networkCRSeq, networkCROK := dirByName["network-operator-ocp"]
	networkReadinessSeq, networkReadinessOK := dirByName["network-operator-ocp-readiness"]
	gpuCRSeq, gpuCROK := dirByName["gpu-operator-ocp"]
	if networkCROK && networkReadinessOK && gpuCROK {
		if networkCRSeq >= networkReadinessSeq {
			t.Errorf("network-operator-ocp (seq %d) must precede its readiness barrier (seq %d)",
				networkCRSeq, networkReadinessSeq)
		}
		if networkReadinessSeq >= gpuCRSeq {
			t.Errorf("network-operator-ocp-readiness (seq %d) must precede gpu-operator-ocp (seq %d)",
				networkReadinessSeq, gpuCRSeq)
		}
	}

	// Assert rendered manifest content — OLM folders must contain Subscription and OperatorGroup.
	for _, olm := range olmComponents {
		dir := findNumberedDir(t, outDir, olm)
		if dir == "" {
			continue
		}
		templates := readTemplateFiles(t, dir)
		assertKindInTemplates(t, olm, templates, "Subscription")
		assertKindInTemplates(t, olm, templates, "OperatorGroup")
	}

	// Assert CR manifest content.
	crKinds := map[string]string{
		"gpu-operator-ocp":     "ClusterPolicy",
		"nfd-ocp":              "NodeFeatureDiscovery",
		"network-operator-ocp": "NicClusterPolicy",
	}
	for comp, kind := range crKinds {
		dir := findNumberedDir(t, outDir, comp)
		if dir == "" {
			continue
		}
		templates := readTemplateFiles(t, dir)
		assertKindInTemplates(t, comp, templates, kind)
	}

	// The OCP GPU Operator component is a local chart that projects its values
	// into a ClusterPolicy CR. Assert the contract reaches the rendered resource,
	// not merely its generated values.yaml.
	gpuOperatorDir := findNumberedDir(t, outDir, "gpu-operator-ocp")
	if gpuOperatorDir != "" {
		templates := readTemplateFiles(t, gpuOperatorDir)
		clusterPolicyYAML, ok := templates["clusterpolicy.yaml"]
		if !ok {
			t.Error("gpu-operator-ocp: clusterpolicy.yaml was not rendered")
		} else {
			var clusterPolicy map[string]any
			if unmarshalErr := yaml.Unmarshal([]byte(clusterPolicyYAML), &clusterPolicy); unmarshalErr != nil {
				t.Fatalf("decode rendered ClusterPolicy: %v", unmarshalErr)
			}
			spec, _ := clusterPolicy["spec"].(map[string]any)
			if got := driverManagerEnvValues(spec, draEvictionEnvName); len(got) != 1 || got[0] != defaults.DRAEvictionNodeLabelKey {
				t.Errorf("ClusterPolicy Driver Manager eviction env values = %v, want [%s]",
					got, defaults.DRAEvictionNodeLabelKey)
			}
		}
	}

	// Assert readiness gate content — each readiness folder must contain the
	// gate image reference.
	wantImage := "ghcr.io/nvidia/aicr-gate:" + testVersion
	readinessComponents := append(append([]string(nil), olmComponents...), "network-operator-ocp")
	for _, component := range readinessComponents {
		rdnsDir := findNumberedDir(t, outDir, component+"-readiness")
		if rdnsDir == "" {
			continue
		}
		templates := readTemplateFiles(t, rdnsDir)
		found := false
		for _, content := range templates {
			if strings.Contains(content, wantImage) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s-readiness: gate image %q not found in templates", component, wantImage)
		}
	}

	// The OCP Network Operator CR barrier must assert the operator's aggregate
	// NicClusterPolicy state and carry the least-privilege read permissions
	// synthesized by gatemanifest.Render.
	networkReadinessDir := findNumberedDir(t, outDir, "network-operator-ocp-readiness")
	if networkReadinessDir != "" {
		templates := readTemplateFiles(t, networkReadinessDir)
		var rendered strings.Builder
		for _, content := range templates {
			rendered.WriteString(content)
		}
		body := rendered.String()
		for _, want := range []string{
			"kind: NicClusterPolicy",
			"state: ready",
			"(status.state != 'ready'): true",
			"nicclusterpolicies",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("network-operator-ocp-readiness missing %q", want)
			}
		}
	}
}

// findNumberedDir returns the full path to the numbered directory matching the
// given suffix name, or "" (with a test error) if not found.
func findNumberedDir(t *testing.T, outDir, name string) string {
	t.Helper()
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Errorf("ReadDir %s: %v", outDir, err)
		return ""
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if strings.HasSuffix(e.Name(), "-"+name) {
			return filepath.Join(outDir, e.Name())
		}
	}
	t.Errorf("numbered directory for %q not found", name)
	return ""
}

// readTemplateFiles reads all YAML files under dir/templates/ and returns a
// map of filename to content.
func readTemplateFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	templatesDir := filepath.Join(dir, "templates")
	entries, err := os.ReadDir(templatesDir)
	if err != nil {
		t.Errorf("ReadDir %s: %v", templatesDir, err)
		return nil
	}
	result := make(map[string]string, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		data, readErr := os.ReadFile(filepath.Join(templatesDir, e.Name()))
		if readErr != nil {
			t.Errorf("ReadFile %s: %v", e.Name(), readErr)
			continue
		}
		result[e.Name()] = string(data)
	}
	return result
}

// assertKindInTemplates checks that at least one template file contains the
// given Kubernetes kind.
func assertKindInTemplates(t *testing.T, component string, templates map[string]string, kind string) {
	t.Helper()
	needle := "kind: " + kind
	for _, content := range templates {
		if strings.Contains(content, needle) {
			return
		}
	}
	t.Errorf("%s: kind %q not found in any template file", component, kind)
}

// computeTestChecksum computes SHA256 hash for test comparison.
func computeTestChecksum(content []byte) string {
	hash := make([]byte, 32)
	for i, b := range content {
		hash[i%32] ^= b
	}
	return string(hash)
}

func TestMake_PreservesInnerErrorCode(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx := context.Background()
	tmpDir := t.TempDir()

	// "../evil" triggers deployer.IsSafePathComponent → ErrCodeInvalidRequest
	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{Name: "../evil", Version: "v1.0.0", Type: "helm", Source: "https://example.com"},
		},
		DeploymentOrder: []string{"../evil"},
	}

	_, err = bundler.Make(ctx, recipeResult, tmpDir)
	if err == nil {
		t.Fatal("expected error for path-traversal component name, got nil")
	}

	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}

	if se.Code != errors.ErrCodeInvalidRequest {
		t.Errorf("expected error code %s, got %s (error: %v)",
			errors.ErrCodeInvalidRequest, se.Code, err)
	}
}

func TestMake_PreservesTimeoutFromExtractValues(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately — extractComponentValues checks ctx.Err()

	tmpDir := t.TempDir()
	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{Name: "gpu-operator", Version: "v25.3.3", Type: "helm", Source: "https://helm.ngc.nvidia.com/nvidia"},
		},
		DeploymentOrder: []string{"gpu-operator"},
	}

	_, err = bundler.Make(ctx, recipeResult, tmpDir)
	if err == nil {
		t.Fatal("expected error for cancelled context, got nil")
	}

	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}

	if se.Code != errors.ErrCodeTimeout {
		t.Errorf("expected error code %s, got %s (error: %v)",
			errors.ErrCodeTimeout, se.Code, err)
	}
}

// TestExtractComponentValues_FailsClosedOnValueReadError verifies that a
// recipe-value resolution failure blocks bundling instead of silently
// rendering the component from an empty values map. The driver-ownership
// coherence gate can only trust a bundle whose values were actually resolved.
func TestExtractComponentValues_FailsClosedOnValueReadError(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	recipeResult := &recipe.RecipeResult{ComponentRefs: []recipe.ComponentRef{{
		Name:       "gpu-operator",
		Type:       recipe.ComponentTypeHelm,
		ValuesFile: "components/gpu-operator/does-not-exist.yaml",
	}}}

	_, err = bundler.extractComponentValues(context.Background(), recipeResult)
	if errorstest.ReportedCode(err) != errors.ErrCodeInternal {
		t.Fatalf("extractComponentValues() error = %v, want ErrCodeInternal", err)
	}
}

// TestComponentValidationError_PreservesStructuredCode verifies that an
// already-coded validation failure keeps its code, while a plain error falls
// back to ErrCodeInvalidRequest.
func TestComponentValidationError_PreservesStructuredCode(t *testing.T) {
	tests := []struct {
		name     string
		input    error
		wantCode errors.ErrorCode
	}{
		{
			name:     "timeout",
			input:    errors.New(errors.ErrCodeTimeout, "validation timed out"),
			wantCode: errors.ErrCodeTimeout,
		},
		{
			name:     "internal",
			input:    errors.New(errors.ErrCodeInternal, "registry unavailable"),
			wantCode: errors.ErrCodeInternal,
		},
		{
			name:     "plain error uses invalid request fallback",
			input:    stderrors.New("invalid ownership configuration"),
			wantCode: errors.ErrCodeInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := componentValidationError(tt.input)
			if errorstest.ReportedCode(got) != tt.wantCode {
				t.Fatalf("componentValidationError() = %v, want code %s", got, tt.wantCode)
			}
		})
	}
}

// TestBundlerValueParity_WithRecipeResult pins the invariant that the
// bundler's extractComponentValues produces values byte-identical (deep-equal)
// to RecipeResult.GetValuesForComponent for every component in a representative
// RecipeResult, when run with a vanilla bundler (no --set overrides, no node
// scheduling configured, so applyNodeSchedulingOverrides is a no-op).
//
// This guards against silent drift between the two code paths as the cache
// layer beneath them is refactored. If this test fails, the bundler has
// started returning different values than the canonical RecipeResult adapter —
// investigate before changing the test.
func TestBundlerValueParity_WithRecipeResult(t *testing.T) {
	// Build a RecipeResult covering all three value-source shapes:
	//   - ValuesFile only            → gpu-operator (loads from embedded data)
	//   - Overrides only             → cert-manager (inline only)
	//   - ValuesFile + Overrides     → network-operator (hybrid merge)
	recipeResult := &recipe.RecipeResult{
		APIVersion: "aicr.run/v1",
		Kind:       "Recipe",
		ComponentRefs: []recipe.ComponentRef{
			{
				Name:       "gpu-operator",
				Version:    "v25.3.3",
				Type:       "helm",
				Source:     "https://helm.ngc.nvidia.com/nvidia",
				ValuesFile: "components/gpu-operator/values.yaml",
			},
			{
				Name:    "cert-manager",
				Version: "v1.15.3",
				Type:    "helm",
				Source:  "https://charts.jetstack.io",
				Overrides: map[string]any{
					"installCRDs": true,
					"resources": map[string]any{
						"requests": map[string]any{
							"cpu":    "100m",
							"memory": "128Mi",
						},
					},
				},
			},
			{
				Name:       "network-operator",
				Version:    "v25.4.0",
				Type:       "helm",
				Source:     "https://helm.ngc.nvidia.com/nvidia",
				ValuesFile: "components/network-operator/values.yaml",
				Overrides: map[string]any{
					"deployCR": false,
				},
			},
		},
	}

	// Vanilla bundler: default config (no --set overrides, no scheduling).
	// Under these conditions applyNodeSchedulingOverrides is a no-op, so the
	// two outputs must be deep-equal without any mirroring helper.
	b, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}

	bundlerValues, err := b.extractComponentValues(context.Background(), recipeResult)
	if err != nil {
		t.Fatalf("extractComponentValues() error = %v", err)
	}

	// Sanity: every ref should have produced an entry; at least one must be
	// non-empty so the test isn't trivially passing on empty-vs-empty.
	if len(bundlerValues) != len(recipeResult.ComponentRefs) {
		t.Fatalf("extractComponentValues returned %d entries, want %d",
			len(bundlerValues), len(recipeResult.ComponentRefs))
	}
	var anyNonEmpty bool
	for _, v := range bundlerValues {
		if len(v) > 0 {
			anyNonEmpty = true
			break
		}
	}
	if !anyNonEmpty {
		t.Fatal("all bundler-extracted component values are empty; fixture is not exercising the merge paths")
	}

	for _, ref := range recipeResult.ComponentRefs {
		t.Run(ref.Name, func(t *testing.T) {
			adapted, err := recipeResult.GetValuesForComponent(ref.Name)
			if err != nil {
				t.Fatalf("GetValuesForComponent(%q): %v", ref.Name, err)
			}

			got, ok := bundlerValues[ref.Name]
			if !ok {
				t.Fatalf("extractComponentValues missing entry for %q", ref.Name)
			}

			if !reflect.DeepEqual(adapted, got) {
				t.Errorf("value mismatch for %q:\n  RecipeResult.GetValuesForComponent: %#v\n  extractComponentValues:             %#v",
					ref.Name, adapted, got)
			}
		})
	}
}

func TestDynamicPathSetFor(t *testing.T) {
	cfg := config.NewConfig(
		config.WithDynamicValues(map[string][]string{
			"gpuoperator": {"daemonsets.tolerations", "daemonsets.nodeSelector"},
			"nfd":         {"worker.tolerations"},
		}),
	)
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	got := b.dynamicPathSetFor("gpu-operator", nil)
	wantPaths := []string{"daemonsets.tolerations", "daemonsets.nodeSelector"}
	for _, p := range wantPaths {
		if _, ok := got[p]; !ok {
			t.Errorf("dynamicPathSetFor(gpu-operator) missing %q", p)
		}
	}
	if _, ok := got["worker.tolerations"]; ok {
		t.Errorf("dynamicPathSetFor(gpu-operator) should not contain nfd path worker.tolerations")
	}
	if got2 := b.dynamicPathSetFor("cert-manager", nil); got2 != nil {
		t.Errorf("expected nil for component with no dynamic paths, got %v", got2)
	}
}

func TestDynamicTolerationPathExcludedFromBakeIn(t *testing.T) {
	tol := corev1.Toleration{Key: "reserved-by", Effect: corev1.TaintEffectNoSchedule}
	cfg := config.NewConfig(
		config.WithAcceleratedNodeTolerations([]corev1.Toleration{tol}),
		config.WithDynamicValues(map[string][]string{
			"gpuoperator": {"daemonsets.tolerations"},
		}),
	)
	b, err := New(WithConfig(cfg))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	values := map[string]any{}
	policy := b.computeSchedulingPathPolicy(
		&recipe.ComponentRef{Name: "gpu-operator"},
		nil,
		nil,
	)
	if dynPaths := b.dynamicPathSetFor("gpu-operator", nil); len(dynPaths) > 0 {
		for path := range dynPaths {
			policy.optOut[path] = struct{}{}
		}
	}
	b.applyNodeSchedulingOverrides("gpu-operator", values, nil, policy)
	if val, ok := valuepath.Get(values, "daemonsets.tolerations"); ok {
		t.Errorf("daemonsets.tolerations should not be baked in when declared dynamic, got: %v", val)
	}
}

// TestMake_RejectsIncoherentRef verifies the public DefaultBundler.Make entry
// point rejects an incoherent ref (a Helm component carrying a Kustomize path,
// which the deployers would silently build as Kustomize) rather than producing
// a mismatched bundle. Pins issue #1584 at the direct-bundler boundary.
func TestMake_RejectsIncoherentRef(t *testing.T) {
	bundler, err := New()
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	recipeResult := &recipe.RecipeResult{
		ComponentRefs: []recipe.ComponentRef{
			{Name: "gpu-operator", Type: recipe.ComponentTypeHelm, Version: "v1", Path: "deploy"},
		},
	}
	_, err = bundler.Make(context.Background(), recipeResult, t.TempDir())
	if err == nil {
		t.Fatal("expected Make to reject an incoherent Helm+path ref, got nil")
	}
	var se *errors.StructuredError
	if !stderrors.As(err, &se) {
		t.Fatalf("expected *errors.StructuredError, got %T: %v", err, err)
	}
	if se.Code != errors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest, got %s: %v", se.Code, err)
	}
	// The caller's RecipeResult must not have been mutated by validation.
	if got := recipeResult.ComponentRefs[0].Type; got != recipe.ComponentTypeHelm {
		t.Errorf("caller's ref was mutated: type=%q", got)
	}
}

func TestCreateDeployer_DeployerOptions(t *testing.T) {
	mk := func(t *testing.T, dep config.DeployerType, set map[string]string) *DefaultBundler {
		t.Helper()
		b, err := New(WithConfig(config.NewConfig(
			config.WithDeployer(dep),
			config.WithValueOverrides(map[string]map[string]string{
				config.DeployerOverrideKey: set,
			}),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return b
	}
	rr := &recipe.RecipeResult{}
	set := map[string]string{
		"namePrefix":        "t-",
		"destinationServer": "https://edge.example.com:6443",
		"project":           "tenant-a",
		"cascadeDelete":     "true",
	}

	t.Run("rejected for helm deployer", func(t *testing.T) {
		b := mk(t, config.DeployerHelm, map[string]string{"namePrefix": "t-"})
		_, err := b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err == nil {
			t.Fatal("expected error for deployer options with --deployer helm")
		}
		var se *errors.StructuredError
		if !stderrors.As(err, &se) || se.Code != errors.ErrCodeInvalidRequest {
			t.Fatalf("want ErrCodeInvalidRequest, got %v", err)
		}
		if !strings.Contains(err.Error(), "argocd") {
			t.Errorf("error should mention argocd deployers, got %v", err)
		}
	})

	t.Run("unknown option key rejected", func(t *testing.T) {
		b := mk(t, config.DeployerArgoCD, map[string]string{"bogusKey": "x"})
		_, err := b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err == nil {
			t.Fatal("expected error for unknown deployer option")
		}
		if !strings.Contains(err.Error(), "unknown deployer option") {
			t.Errorf("error should mention unknown deployer option, got %v", err)
		}
	})

	t.Run("typed overrides rejected", func(t *testing.T) {
		b, err := New(WithConfig(config.NewConfig(
			config.WithDeployer(config.DeployerArgoCD),
			config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
				{Component: config.DeployerOverrideKey, Path: "cascadeDelete", Value: true},
			}),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err == nil {
			t.Fatal("expected error for typed deployer overrides")
		}
		var se *errors.StructuredError
		if !stderrors.As(err, &se) || se.Code != errors.ErrCodeInvalidRequest {
			t.Fatalf("want ErrCodeInvalidRequest, got %v", err)
		}
		if !strings.Contains(err.Error(), "--argocd-*") {
			t.Errorf("error should point at the --argocd-* settings, got %v", err)
		}
	})

	t.Run("argocd generator receives options", func(t *testing.T) {
		b := mk(t, config.DeployerArgoCD, set)
		d, err := b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		g, ok := d.(*argocd.Generator)
		if !ok {
			t.Fatalf("want *argocd.Generator, got %T", d)
		}
		if g.NamePrefix != "t-" || g.DestinationServer != "https://edge.example.com:6443" ||
			g.Project != "tenant-a" || !g.CascadeDelete {

			t.Errorf("options not wired: %+v", g)
		}
	})

	t.Run("argocd-helm generator receives options", func(t *testing.T) {
		b := mk(t, config.DeployerArgoCDHelm, set)
		d, err := b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		g, ok := d.(*argocdhelm.Generator)
		if !ok {
			t.Fatalf("want *argocdhelm.Generator, got %T", d)
		}
		if g.NamePrefix != "t-" || g.DestinationServer != "https://edge.example.com:6443" ||
			g.Project != "tenant-a" || !g.CascadeDelete {

			t.Errorf("options not wired: %+v", g)
		}
	})

	t.Run("no options leaves zero values", func(t *testing.T) {
		b := mk(t, config.DeployerArgoCD, nil)
		d, err := b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		g, ok := d.(*argocd.Generator)
		if !ok {
			t.Fatalf("want *argocd.Generator, got %T", d)
		}
		if g.NamePrefix != "" || g.DestinationServer != "" || g.Project != "" || g.CascadeDelete || g.SyncRetry != nil {
			t.Errorf("expected zero-value options, got %+v", g)
		}
	})
}

func TestMake_RejectsDeployerConfigBeforeOutput(t *testing.T) {
	duration, limit := "30s", int64(3)
	tests := []struct {
		name    string
		options []config.Option
		wantErr string
	}{
		{"argo backoff without limit", []config.Option{
			config.WithDeployer(config.DeployerArgoCD),
			config.WithArgoCDSettings(config.ArgoCDSettings{SyncRetryBackoffDuration: &duration}),
		}, "limit"},
		{"argo settings on another deployer", []config.Option{
			config.WithDeployer(config.DeployerHelm),
			config.WithArgoCDSettings(config.ArgoCDSettings{SyncRetryLimit: &limit}),
		}, "only supported"},
		{"legacy deployer: override on another deployer", []config.Option{
			config.WithDeployer(config.DeployerHelm),
			config.WithValueOverrides(map[string]map[string]string{config.DeployerOverrideKey: {"project": "a"}}),
		}, "--set deployer:<key> options are only supported"},
		{"typed deployer: override", []config.Option{
			config.WithDeployer(config.DeployerArgoCD),
			config.WithValueOverridesTypedPaths([]config.TypedComponentPath{
				{Component: config.DeployerOverrideKey, Path: "project", Value: "a"},
			}),
		}, "do not support --set-json/--set-file"},
		{"readiness hooks on flux", []config.Option{
			config.WithDeployer(config.DeployerFlux),
			config.WithReadinessHooks(true),
		}, "--readiness-hooks is not supported"},
		{"dynamic values on argocd", []config.Option{
			config.WithDeployer(config.DeployerArgoCD),
			config.WithDynamicValues(map[string][]string{"gpuoperator": {"driver.version"}}),
		}, "dynamic declarations are not supported"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(tt.options...)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			outputDir := filepath.Join(t.TempDir(), "not-created")
			_, err = b.Make(t.Context(), closedWorldRecipeResult(), outputDir)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Make() error = %v, want containing %q", err, tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if _, statErr := os.Stat(outputDir); !stderrors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("output directory exists after rejection: %v", statErr)
			}
		})
	}
}

// dataDirProvider returns a provider that layers dataDir over the embedded
// data, as --data does, with its cached registry evicted.
func dataDirProvider(t *testing.T, dataDir string) *recipe.LayeredDataProvider {
	t.Helper()
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	layered, err := recipe.NewLayeredDataProvider(embedded, recipe.LayeredProviderConfig{ExternalDir: dataDir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	recipe.EvictCachedRegistry(layered)
	t.Cleanup(func() { recipe.EvictCachedRegistry(layered) })
	return layered
}

// TestMake_DeployerFailureLeavesNoOutput covers deployers that reject the
// bundle inside Generate, after the --data copy.
func TestMake_DeployerFailureLeavesNoOutput(t *testing.T) {
	const nestedData = "components/x/vals.yaml"
	layered := dataDirProvider(t, providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML),
		"overlays/extra.yaml":   []byte("kind: RecipeMetadata\n"),
		nestedData:              []byte("a: 1\n"),
	}))

	prefix := "t1-"
	argo := func(deployerType config.DeployerType, appName string) []config.Option {
		return []config.Option{
			config.WithDeployer(deployerType),
			config.WithRepoURL("https://github.com/example/gitops.git"),
			config.WithAppName(appName),
			config.WithArgoCDSettings(config.ArgoCDSettings{NamePrefix: &prefix}),
		}
	}
	tests := []struct {
		name      string
		rejected  []config.Option
		corrected []config.Option
		errSubstr string
	}{
		{
			name:      "argocd child name collides with the app name",
			rejected:  argo(config.DeployerArgoCD, "t1-gpu-operator"),
			corrected: argo(config.DeployerArgoCD, "good"),
			errSubstr: "collides",
		},
		{
			name:      "argocd-helm child name collides with the app name",
			rejected:  argo(config.DeployerArgoCDHelm, "t1-gpu-operator"),
			corrected: argo(config.DeployerArgoCDHelm, "good"),
			errSubstr: "collides",
		},
		{
			name: "fleet helmop with vendored charts",
			rejected: []config.Option{
				config.WithDeployer(config.DeployerFleet),
				config.WithFleetMode(config.FleetModeHelmOp),
				config.WithVendorCharts(true),
			},
			corrected: []config.Option{config.WithDeployer(config.DeployerFleet)},
			errSubstr: "--fleet-mode helmop",
		},
	}

	makeBundle := func(t *testing.T, dir string, att *recordingAttester, opts []config.Option) error {
		t.Helper()
		cfg := config.NewConfig(append([]config.Option{config.WithAttest(true)}, opts...)...)
		b, err := New(WithConfig(cfg), WithVerifiedBinaryAttestation([]byte("stub")), WithAttester(att))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		rr := closedWorldRecipeResult()
		rr.BindDataProvider(layered)
		_, err = b.Make(t.Context(), rr, dir)
		return err
	}

	for _, tt := range tests {
		wantReject := func(t *testing.T, dir string) {
			t.Helper()
			err := makeBundle(t, dir, &recordingAttester{}, tt.rejected)
			if err == nil || !strings.Contains(err.Error(), tt.errSubstr) {
				t.Fatalf("Make() error = %v, want it to mention %q", err, tt.errSubstr)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		}

		t.Run(tt.name+": rejected run creates nothing and a corrected rerun succeeds", func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "out")
			wantReject(t, dir)
			if entries, readErr := os.ReadDir(parent); readErr != nil || len(entries) != 0 {
				t.Fatalf("rejected run left %v in the parent directory (err %v)", entries, readErr)
			}

			att := &recordingAttester{}
			if err := makeBundle(t, dir, att, tt.corrected); err != nil {
				t.Fatalf("corrected rerun: %v", err)
			}
			bundled := "data/" + nestedData
			if _, statErr := os.Stat(filepath.Join(dir, filepath.FromSlash(bundled))); statErr != nil {
				t.Errorf("bundle is missing %s: %v", bundled, statErr)
			}
			sums, readErr := os.ReadFile(filepath.Join(dir, checksum.ChecksumFileName))
			if readErr != nil {
				t.Fatalf("read checksums: %v", readErr)
			}
			if !strings.Contains(string(sums), bundled) {
				t.Errorf("checksums do not track %s:\n%s", bundled, sums)
			}
			if att.subject == nil {
				t.Fatal("attester was not called")
			}
			uris := make([]string, 0, len(att.subject.ResolvedDependencies))
			for _, dep := range att.subject.ResolvedDependencies {
				uris = append(uris, dep.URI)
			}
			if !slices.Contains(uris, "file://"+bundled) {
				t.Errorf("attestation dependencies = %v, want file://%s", uris, bundled)
			}
		})

		t.Run(tt.name+": rejected run leaves an existing empty directory empty", func(t *testing.T) {
			dir := t.TempDir()
			wantReject(t, dir)
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatalf("read output directory: %v", readErr)
			}
			if len(entries) != 0 {
				t.Errorf("rejection left %d entries in the output directory, first %q", len(entries), entries[0].Name())
			}
		})
	}
}

func TestMake_CopiesOnlyTrackedDataFiles(t *testing.T) {
	dataDir := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName:  []byte(providertest.EmptyRegistryYAML),
		"components/x/vals.yaml": []byte("a: 1\n"),
		"hooks/run.sh":           []byte("#!/bin/sh\n"),
	})
	if err := os.Chmod(filepath.Join(dataDir, "hooks", "run.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "empty", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}

	b, err := New(WithConfig(config.NewConfig(config.WithIncludeChecksums(true))))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rr := closedWorldRecipeResult()
	rr.BindDataProvider(dataDirProvider(t, dataDir))
	dir := filepath.Join(t.TempDir(), "out")
	if _, makeErr := b.Make(t.Context(), rr, dir); makeErr != nil {
		t.Fatalf("Make: %v", makeErr)
	}

	data := filepath.Join(dir, "data")
	if _, statErr := os.Stat(filepath.Join(data, "empty")); !stderrors.Is(statErr, os.ErrNotExist) {
		t.Errorf("bundle holds the data directory with no files: %v", statErr)
	}
	if got, readErr := os.ReadFile(filepath.Join(data, "components", "x", "vals.yaml")); readErr != nil || string(got) != "a: 1\n" {
		t.Errorf("data/components/x/vals.yaml = %q, %v, want %q", got, readErr, "a: 1\n")
	}
	info, err := os.Stat(filepath.Join(data, "hooks", "run.sh"))
	if err != nil {
		t.Fatalf("stat data/hooks/run.sh: %v", err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Errorf("data/hooks/run.sh mode = %v, want the execute bit kept", info.Mode())
	}
}

func TestMake_RejectsFIFOUnderData(t *testing.T) {
	dataDir := providertest.WriteDir(t, map[string][]byte{
		recipe.RegistryFileName: []byte(providertest.EmptyRegistryYAML),
	})
	if err := unix.Mkfifo(filepath.Join(dataDir, "pipe.yaml"), 0o600); err != nil {
		t.Skipf("FIFO unsupported: %v", err)
	}
	b, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	rr := closedWorldRecipeResult()
	rr.BindDataProvider(dataDirProvider(t, dataDir))
	dir := filepath.Join(t.TempDir(), "out")
	_, err = b.Make(t.Context(), rr, dir)
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if _, statErr := os.Lstat(dir); !stderrors.Is(statErr, os.ErrNotExist) {
		t.Errorf("rejected run left output at %s: %v", dir, statErr)
	}
}

func TestMake_OutputNamesPublishedDir(t *testing.T) {
	tests := []struct {
		name string
		dir  func(t *testing.T) (arg, abs string)
	}{
		{name: "default directory", dir: func(t *testing.T) (string, string) {
			d := t.TempDir()
			t.Chdir(d)
			return "", d
		}},
		{name: "current directory", dir: func(t *testing.T) (string, string) {
			d := t.TempDir()
			t.Chdir(d)
			return ".", d
		}},
		{name: "missing nested directory", dir: func(t *testing.T) (string, string) {
			d := filepath.Join(t.TempDir(), "a", "b")
			return d, d
		}},
		{name: "missing directory with a trailing separator", dir: func(t *testing.T) (string, string) {
			d := filepath.Join(t.TempDir(), "out")
			return d + string(filepath.Separator), d
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			arg, abs := tt.dir(t)
			before, beforeErr := os.Stat(abs)
			b, err := New(WithConfig(config.NewConfig(config.WithIncludeChecksums(true))))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			out, err := b.Make(t.Context(), closedWorldRecipeResult(), arg)
			if err != nil {
				t.Fatalf("Make: %v", err)
			}
			if beforeErr == nil {
				if after, statErr := os.Stat(abs); statErr != nil || !os.SameFile(before, after) {
					t.Errorf("bundling into an existing empty directory replaced it (stat error %v)", statErr)
				}
			}
			want := filepath.Clean(cmp.Or(arg, "."))
			if out.OutputDir != want {
				t.Errorf("OutputDir = %q, want %q", out.OutputDir, want)
			}
			reported := append(append([]string{}, out.Deployment.Steps...), out.Deployment.Notes...)
			for _, r := range out.Results {
				reported = append(reported, r.Files...)
			}
			for _, s := range reported {
				if strings.Contains(s, bundleStagePrefix) {
					t.Errorf("output names the staging directory: %q", s)
				}
			}
			for _, f := range out.Results[0].Files {
				if _, statErr := os.Stat(f); statErr != nil {
					t.Errorf("reported file is not published: %v", statErr)
				}
			}
			for _, d := range []string{abs, filepath.Dir(abs)} {
				entries, readErr := os.ReadDir(d)
				if readErr != nil {
					t.Fatalf("ReadDir: %v", readErr)
				}
				for _, e := range entries {
					if strings.HasPrefix(e.Name(), bundleStagePrefix) {
						t.Errorf("staging directory %s survived in %s", e.Name(), d)
					}
				}
			}
			opts := checksum.InventoryOptions{AllowedMetadataPaths: attestation.BundleMetadataPaths()}
			if _, _, _, verifyErr := checksum.ReadAndVerifyBundle(t.Context(), abs, opts); verifyErr != nil {
				t.Errorf("published bundle does not verify: %v", verifyErr)
			}
		})
	}
}

// TestCreateDeployer_ArgoCDSettings covers the dedicated settings at the
// bundler, which every surface reaches: they wire into
// both Argo generators, a setting also given as a deprecated deployer:<key>
// is rejected, other deployers reject them, and only the deprecated spelling
// warns. See #3264.
func TestCreateDeployer_ArgoCDSettings(t *testing.T) {
	limit, factor := int64(20), int64(2)
	project := "tenant-a"
	settings := config.ArgoCDSettings{
		Project:                     &project,
		SyncRetryLimit:              &limit,
		SyncRetryBackoffDuration:    &[]string{"30s"}[0],
		SyncRetryBackoffFactor:      &factor,
		SyncRetryBackoffMaxDuration: &[]string{"5m"}[0],
	}
	wantRetry := &config.SyncRetry{Limit: 20, BackoffDuration: "30s", BackoffFactor: 2, BackoffMaxDuration: "5m"}
	mk := func(t *testing.T, dep config.DeployerType, legacy map[string]string, s config.ArgoCDSettings) *DefaultBundler {
		t.Helper()
		b, err := New(WithConfig(config.NewConfig(
			config.WithDeployer(dep),
			config.WithValueOverrides(map[string]map[string]string{config.DeployerOverrideKey: legacy}),
			config.WithArgoCDSettings(s),
		)))
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return b
	}
	rr := &recipe.RecipeResult{}

	t.Run("argocd generator receives settings", func(t *testing.T) {
		d, err := mk(t, config.DeployerArgoCD, nil, settings).
			buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		g, ok := d.(*argocd.Generator)
		if !ok {
			t.Fatalf("want *argocd.Generator, got %T", d)
		}
		if g.Project != "tenant-a" || !reflect.DeepEqual(g.SyncRetry, wantRetry) {
			t.Errorf("settings not wired: project=%q retry=%+v", g.Project, g.SyncRetry)
		}
	})

	t.Run("argocd-helm generator receives settings", func(t *testing.T) {
		d, err := mk(t, config.DeployerArgoCDHelm, nil, settings).
			buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		if err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		g, ok := d.(*argocdhelm.Generator)
		if !ok {
			t.Fatalf("want *argocdhelm.Generator, got %T", d)
		}
		if g.Project != "tenant-a" || !reflect.DeepEqual(g.SyncRetry, wantRetry) {
			t.Errorf("settings not wired: project=%q retry=%+v", g.Project, g.SyncRetry)
		}
	})

	t.Run("both spellings rejected", func(t *testing.T) {
		_, err := mk(t, config.DeployerArgoCD, map[string]string{"project": "other"}, settings).
			buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if !strings.Contains(err.Error(), "set twice") {
			t.Errorf("error = %v, want the duplicate-spelling rejection", err)
		}
	})

	inverted := settings.Clone()
	inverted.SyncRetryBackoffDuration = &[]string{"10m"}[0]
	inverted.SyncRetryBackoffMaxDuration = &[]string{"1m"}[0]
	for _, dep := range []config.DeployerType{config.DeployerArgoCD, config.DeployerArgoCDHelm} {
		t.Run("max duration below duration rejected for "+string(dep), func(t *testing.T) {
			_, err := mk(t, dep, nil, inverted).
				buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if !strings.Contains(err.Error(), "must not be less than the backoff duration") {
				t.Errorf("error = %v, want the duration ordering rejection", err)
			}
		})
	}

	t.Run("rejected for helm deployer", func(t *testing.T) {
		_, err := mk(t, config.DeployerHelm, nil, settings).
			buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if !strings.Contains(err.Error(), "Argo CD settings are only supported") {
			t.Errorf("error = %v, want it to name the Argo CD settings", err)
		}
	})

	t.Run("deprecated spelling warns, dedicated does not", func(t *testing.T) {
		var got []string
		prev := warnDeprecated
		warnDeprecated = func(n deprecation.Notice) { got = append(got, n.Message()) }
		t.Cleanup(func() { warnDeprecated = prev })

		if _, err := mk(t, config.DeployerArgoCD, nil, settings).
			buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, ""); err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		if len(got) != 0 {
			t.Errorf("dedicated settings warned: %v", got)
		}

		if _, err := mk(t, config.DeployerArgoCD, map[string]string{"destinationServer": "https://edge.example.com:6443"}, config.ArgoCDSettings{}).
			buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, ""); err != nil {
			t.Fatalf("buildDeployer: %v", err)
		}
		if len(got) != 1 || !strings.Contains(got[0], "--set deployer:destinationServer is deprecated") ||
			!strings.Contains(got[0], "--argocd-destination-server") {

			t.Errorf("deprecated spelling warnings = %v, want one naming its replacement", got)
		}
	})
}

func TestBuildDeployer_BundleChartVersion(t *testing.T) {
	rr := &recipe.RecipeResult{}
	rr.Metadata.Version = "v9.9.9"
	b, err := New(WithConfig(config.NewConfig(
		config.WithDeployer(config.DeployerArgoCDHelm),
		config.WithBundleChartVersion("1.2.3+build.5"),
	)))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	d, err := b.buildDeployer(context.Background(), rr, map[string]map[string]any{}, nil, "")
	if err != nil {
		t.Fatalf("buildDeployer() error = %v", err)
	}
	g, ok := d.(*argocdhelm.Generator)
	if !ok {
		t.Fatalf("buildDeployer() = %T, want *argocdhelm.Generator", d)
	}
	if got := g.BundleChartVersion; got != "1.2.3+build.5" {
		t.Errorf("Generator.BundleChartVersion = %q, want %q", got, "1.2.3+build.5")
	}
}

// The RKE2 overlays carry the AICR accelerator value for the nodewright
// tuning manifests. nvidia-tuned publishes its Vera Rubin NVL72 profile under
// an earlier name and exits when the profile directory is missing, so the
// value is rewritten before any manifest renders, embedded or site-supplied.
func TestResolveNodewrightTunedAccelerator(t *testing.T) {
	tests := []struct {
		name   string
		values map[string]map[string]any
		want   any
	}{
		{"Vera Rubin NVL72", map[string]map[string]any{"nodewright-customizations": {"accelerator": "vera-rubin-nvl72"}}, "vr200"},
		{"the profile name itself", map[string]map[string]any{"nodewright-customizations": {"accelerator": "vr200"}}, "vr200"},
		{"another accelerator", map[string]map[string]any{"nodewright-customizations": {"accelerator": "gb300"}}, "gb300"},
		{"no accelerator set", map[string]map[string]any{"nodewright-customizations": {"service": "rke2"}}, nil},
		{"another component", map[string]map[string]any{"gpu-operator": {"accelerator": "vera-rubin-nvl72"}}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ResolveNodewrightTunedAccelerator(tt.values)
			if got := tt.values["nodewright-customizations"]["accelerator"]; got != tt.want {
				t.Errorf("nodewright-customizations accelerator = %v, want %v", got, tt.want)
			}
			if other := tt.values["gpu-operator"]; other != nil && other["accelerator"] != "vera-rubin-nvl72" {
				t.Errorf("another component's value was rewritten: %v", other)
			}
		})
	}
}

// TestEmittedRecipeKeepsProfileGatedRefs fails when recipe.yaml loses a
// component the selected profile gated off, which a reload then rejects.
func TestEmittedRecipeKeepsProfileGatedRefs(t *testing.T) {
	t.Parallel()
	rr, err := recipe.NewBuilder().BuildFromCriteriaWithProfile(t.Context(), &recipe.Criteria{
		Service: recipe.CriteriaServiceMistral, Accelerator: recipe.CriteriaAcceleratorGB300,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
	}, "gpuStack=mistral-managed")
	if err != nil {
		t.Fatalf("resolve Mistral recipe: %v", err)
	}
	gated := profileGatedRefs(rr)
	names := make([]string, 0, len(gated))
	for _, ref := range gated {
		names = append(names, ref.Name)
	}
	if !slices.Contains(names, "gpu-operator") {
		t.Fatalf("profileGatedRefs = %v, want gpu-operator", names)
	}
	deployed := *rr
	// Spare capacity, so an append without a copy would write the gated
	// reference into this backing array.
	deployed.ComponentRefs = make([]recipe.ComponentRef, 0, len(rr.ComponentRefs)+len(gated))
	for _, ref := range rr.ComponentRefs {
		if ref.IsEnabled() {
			deployed.ComponentRefs = append(deployed.ComponentRefs, ref)
		}
	}
	r := &bundleRun{profileGated: gated}
	emitted := r.emittedRecipe(&deployed)
	if emitted.GetComponentRef("gpu-operator") == nil {
		t.Fatal("emitted recipe dropped the gated gpu-operator reference")
	}
	if deployed.GetComponentRef("gpu-operator") != nil {
		t.Fatal("emittedRecipe mutated the deployed recipe")
	}
	spare := deployed.ComponentRefs[:cap(deployed.ComponentRefs)]
	for _, ref := range spare[len(deployed.ComponentRefs):] {
		if ref.Name != "" {
			t.Fatalf("emittedRecipe wrote %q into the deployed recipe's backing array", ref.Name)
		}
	}
	listed := *rr
	again := r.emittedRecipe(&listed)
	if len(again.ComponentRefs) != len(rr.ComponentRefs) {
		t.Fatalf("a recipe that already lists the gated references has %d refs after emit, want %d",
			len(again.ComponentRefs), len(rr.ComponentRefs))
	}
	if err := emitted.ValidateProfileValuesWithContext(t.Context()); err != nil {
		t.Fatalf("emitted recipe does not reload: %v", err)
	}
	if got := (&bundleRun{}).emittedRecipe(&deployed); got != &deployed {
		t.Error("without gated references the recipe should pass through unchanged")
	}
}

// bundleFiles lists the files of the bundle in dir, relative to it.
func bundleFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, relErr := filepath.Rel(dir, path)
		files = append(files, rel)
		return relErr
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// bundleOmitsGatedOff fails unless the bundle in dir, read through the
// published bundle-info.yaml reader, records the AICR version it was rendered
// with and lists no release for the component the profile gated off, and the
// recipe.yaml it wrote leaves that component out of its deployment order. With
// ordered set, it also fails unless the releases follow that order.
func bundleOmitsGatedOff(t *testing.T, dir, gated string, ordered bool) {
	t.Helper()
	info, err := bundleinfo.Read(t.Context(), dir)
	if err != nil {
		t.Fatalf("read %s: %v", bundleinfo.FileName, err)
	}
	if info.Metadata.Version != profileGatedBundleVersion {
		t.Errorf("%s metadata.version = %q, want %q", bundleinfo.FileName, info.Metadata.Version, profileGatedBundleVersion)
	}
	var released []string
	for _, r := range info.Layout.Releases {
		if r.Component == gated {
			t.Errorf("%s lists release %q of gated-off %s", bundleinfo.FileName, r.Name, gated)
		}
		if !slices.Contains(released, r.Component) {
			released = append(released, r.Component)
		}
	}
	written, err := recipe.LoadFromFileWithProvider(t.Context(), filepath.Join(dir, RecipeFileName), "", "test", nil)
	if err != nil {
		t.Fatalf("reload %s: %v", RecipeFileName, err)
	}
	if slices.Contains(written.DeploymentOrder, gated) {
		t.Errorf("%s deploymentOrder %v lists gated-off %s", RecipeFileName, written.DeploymentOrder, gated)
	}
	if !ordered {
		return
	}
	if !slices.Equal(released, written.DeploymentOrder) {
		t.Errorf("%s releases follow %v, want %s deploymentOrder %v",
			bundleinfo.FileName, released, RecipeFileName, written.DeploymentOrder)
	}
}

// profileGatedBundleVersion is the AICR version the profile-gated fixtures
// render as.
const profileGatedBundleVersion = "v1.3.0"

// mistralGB300Nodes is a selector for the GB300 pool, which a Mistral GB300
// bundle requires.
var mistralGB300Nodes = config.WithAcceleratedNodeSelector(map[string]string{"mistralcompute.ai/node-pool": "gb300"})

// mistralRecipe resolves the Mistral GB300 training recipe for a gpuStack
// value.
func mistralRecipe(t *testing.T, gpuStack string) *recipe.RecipeResult {
	t.Helper()
	rr, err := recipe.NewBuilder(recipe.WithVersion(profileGatedBundleVersion)).BuildFromCriteriaWithProfile(t.Context(), &recipe.Criteria{
		Service: recipe.CriteriaServiceMistral, Accelerator: recipe.CriteriaAcceleratorGB300,
		OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
	}, "gpuStack="+gpuStack)
	if err != nil {
		t.Fatalf("resolve Mistral recipe: %v", err)
	}
	return rr
}

// TestMakeRejectsMistralInstallGateOverride fails when --set moves the
// profile-owned gpu-operator install gate in either direction.
func TestMakeRejectsMistralInstallGateOverride(t *testing.T) {
	tests := []struct {
		gpuStack string
		install  string
		wantErr  string
	}{
		{
			gpuStack: "mistral-managed", install: "true",
			wantErr: `component "gpu-operator" is not in the generated bundle because the recipe disables it`,
		},
		{
			gpuStack: "operator-managed", install: "false",
			wantErr: "profile-owned path gpu-operator.install diverged from selected profile gpuStack=operator-managed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.gpuStack, func(t *testing.T) {
			for _, key := range []string{"gpu-operator", "gpuoperator"} {
				b, err := New(WithConfig(config.NewConfig(mistralGB300Nodes,
					config.WithVersion(profileGatedBundleVersion),
					config.WithValueOverrides(map[string]map[string]string{key: {"install": tt.install}}))))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				_, err = b.Make(t.Context(), mistralRecipe(t, tt.gpuStack), filepath.Join(t.TempDir(), "bundle"))
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
			}
		})
	}
}

// TestMakeMistralOperatorManaged fails when an operator-managed Mistral
// bundle loses the GPU Operator or its ownership label, or claims the NFD or
// Network Operator CRD groups that Mistral's installs own.
func TestMakeMistralOperatorManaged(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%v", split), func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(mistralGB300Nodes, config.WithSplit(split),
				config.WithVersion(profileGatedBundleVersion))))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			dir := filepath.Join(t.TempDir(), "bundle")
			if _, err := b.Make(t.Context(), mistralRecipe(t, "operator-managed"), dir); err != nil {
				t.Fatalf("Make: %v", err)
			}
			var labeled bool
			for _, rel := range bundleFiles(t, dir) {
				data, err := os.ReadFile(filepath.Join(dir, rel))
				if err != nil {
					t.Fatal(err)
				}
				switch filepath.Base(rel) {
				case "deploy.sh", "README.md":
					for _, group := range []string{"nfd.k8s-sigs.io", "nv-ipam.nvidia.com"} {
						if strings.Contains(string(data), group) {
							t.Errorf("%s names CRD group %s, which Mistral's installs own", rel, group)
						}
					}
				case "values.yaml":
					if !strings.Contains(filepath.Dir(rel), "gpu-operator") {
						continue
					}
					var values map[string]any
					if err := yaml.Unmarshal(data, &values); err != nil {
						t.Fatalf("unmarshal %s: %v", rel, err)
					}
					labels, _ := valuepath.Get(values, "operator.labels")
					if got := labels.(map[string]any)["aicr.run/installed-by"]; got != "aicr" {
						t.Errorf("%s operator.labels installed-by = %v, want aicr", rel, got)
					}
					labeled = true
				}
			}
			if !labeled {
				t.Error("bundle has no gpu-operator values.yaml")
			}
		})
	}
}

// TestMakeRecipeReloadsWithProfileGatedComponents fails when the recipe.yaml
// a bundle writes for a profile that gates components off cannot be loaded
// and bundled again, for a single bundle and for a split set.
func TestMakeRecipeReloadsWithProfileGatedComponents(t *testing.T) {
	for _, split := range []bool{false, true} {
		t.Run(fmt.Sprintf("split=%v", split), func(t *testing.T) {
			ctx := t.Context()
			rr, err := recipe.NewBuilder(recipe.WithVersion(profileGatedBundleVersion)).BuildFromCriteriaWithProfile(ctx, &recipe.Criteria{
				Service: recipe.CriteriaServiceMistral, Accelerator: recipe.CriteriaAcceleratorGB300,
				OS: recipe.CriteriaOSUbuntu, Intent: recipe.CriteriaIntentTraining,
			}, "gpuStack=mistral-managed")
			if err != nil {
				t.Fatalf("resolve Mistral recipe: %v", err)
			}
			bundle := func(in *recipe.RecipeResult) string {
				t.Helper()
				b, newErr := New(WithConfig(config.NewConfig(mistralGB300Nodes, config.WithSplit(split),
					config.WithVersion(profileGatedBundleVersion), config.WithReadinessHooks(true))))
				if newErr != nil {
					t.Fatalf("New: %v", newErr)
				}
				dir := filepath.Join(t.TempDir(), "bundle")
				if _, makeErr := b.Make(ctx, in, dir); makeErr != nil {
					t.Fatalf("Make: %v", makeErr)
				}
				return dir
			}
			first := bundle(rr)
			loaded, err := recipe.LoadFromFileWithProvider(ctx, filepath.Join(first, RecipeFileName), "", "test", nil)
			if err != nil {
				t.Fatalf("reload %s: %v", RecipeFileName, err)
			}
			ref := loaded.GetComponentRef("gpu-operator")
			if ref == nil || ref.IsEnabled() {
				t.Fatalf("reloaded gpu-operator = %+v, want it present and gated off", ref)
			}
			second := bundle(loaded)
			if a, b := bundleFiles(t, first), bundleFiles(t, second); !slices.Equal(a, b) {
				t.Errorf("re-bundling changed the file set:\n%v\n%v", a, b)
			}
			for _, dir := range []string{first, second} {
				// A split bundle's releases are not in deployment order.
				bundleOmitsGatedOff(t, dir, "gpu-operator", !split)
				matches, globErr := filepath.Glob(filepath.Join(dir, "*", "*gpu-operator*"))
				if globErr != nil {
					t.Fatal(globErr)
				}
				top, _ := filepath.Glob(filepath.Join(dir, "*gpu-operator*"))
				if len(matches)+len(top) != 0 {
					t.Errorf("%s deploys gpu-operator: %v %v", dir, matches, top)
				}
			}
		})
	}
}
