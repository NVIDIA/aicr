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
	stderrors "errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"aicr.run/pkg/artifact"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

var catalogDigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

const identityTestRegistry = "apiVersion: " + ComponentRegistryAPIVersion + "\nkind: ComponentRegistry\ncomponents:\n" +
	"  - name: identity-test\n    displayName: Identity Test\n"

func newIdentitySnapshot(t *testing.T, files map[string][]byte, externalOnly bool) (*CatalogSnapshot, string) {
	t.Helper()
	dir := providertest.WriteDir(t, files)
	layered, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
		LayeredProviderConfig{ExternalDir: dir, ExternalOnly: externalOnly})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider() error = %v", err)
	}
	snapshot, err := NewCatalogSnapshot(t.Context(), layered)
	if err != nil {
		t.Fatalf("NewCatalogSnapshot() error = %v", err)
	}
	return snapshot, dir
}

// zeroEmbeddedIdentityBudget sets the embedded identity budget to zero and
// clears the process-wide identity cache, restoring both after the test.
func zeroEmbeddedIdentityBudget(t *testing.T) {
	t.Helper()
	saved := embeddedIdentityTimeout
	embeddedIdentities.Clear()
	t.Cleanup(func() {
		embeddedIdentityTimeout = saved
		embeddedIdentities.Clear()
	})
	embeddedIdentityTimeout = 0
}

func mustIdentity(t *testing.T, p catalogIdentifier) *CatalogIdentity {
	t.Helper()
	identity, err := p.CatalogIdentity()
	if err != nil {
		t.Fatalf("CatalogIdentity() error = %v", err)
	}
	if identity == nil || !catalogDigestPattern.MatchString(identity.Digest) {
		t.Fatalf("CatalogIdentity() = %+v, want a sha256 digest", identity)
	}
	return identity
}

func TestCatalogIdentityModes(t *testing.T) {
	base := map[string][]byte{registryFileName: []byte(identityTestRegistry)}
	layered, _ := newIdentitySnapshot(t, base, false)
	standalone, _ := newIdentitySnapshot(t, base, true)

	tests := []struct {
		name     string
		provider catalogIdentifier
		wantMode string
	}{
		{name: "embedded", provider: NewEmbeddedDataProvider(GetEmbeddedFS(), "."), wantMode: CatalogModeEmbedded},
		{name: "layered", provider: layered, wantMode: CatalogModeLayered},
		{name: "standalone", provider: standalone, wantMode: CatalogModeStandalone},
	}
	digests := map[string]string{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			identity := mustIdentity(t, tt.provider)
			if identity.Mode != tt.wantMode {
				t.Errorf("Mode = %q, want %q", identity.Mode, tt.wantMode)
			}
			for other, digest := range digests {
				if digest == identity.Digest {
					t.Errorf("digest equals the %s catalog's digest", other)
				}
			}
			digests[tt.name] = identity.Digest
		})
	}
}

func TestCatalogIdentityEmbeddedIsStable(t *testing.T) {
	first := mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), "."))
	second := mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), "."))
	if *first != *second {
		t.Errorf("two embedded providers report %+v and %+v", first, second)
	}
}

func TestCatalogIdentityTracksExternalContent(t *testing.T) {
	base := map[string][]byte{
		registryFileName:     []byte(identityTestRegistry),
		"notes/unreferenced": []byte("first"),
	}
	original, _ := newIdentitySnapshot(t, base, false)
	sameContentElsewhere, _ := newIdentitySnapshot(t, base, false)
	changed, _ := newIdentitySnapshot(t, map[string][]byte{
		registryFileName:     []byte(identityTestRegistry),
		"notes/unreferenced": []byte("second"),
	}, false)

	want := mustIdentity(t, original).Digest
	if got := mustIdentity(t, sameContentElsewhere).Digest; got != want {
		t.Errorf("identical catalog in another directory: digest %s, want %s", got, want)
	}
	if got := mustIdentity(t, changed).Digest; got == want {
		t.Error("changing a file no recipe references left the digest unchanged")
	}
}

func TestCatalogSnapshotIgnoresLaterEdits(t *testing.T) {
	snapshot, dir := newIdentitySnapshot(t, map[string][]byte{
		registryFileName:     []byte(identityTestRegistry),
		"notes/unreferenced": []byte("captured"),
	}, false)
	before := mustIdentity(t, snapshot)

	if err := os.WriteFile(filepath.Join(dir, "notes", "unreferenced"), []byte("edited"), 0o600); err != nil {
		t.Fatalf("edit external file: %v", err)
	}
	data, err := snapshot.ReadFile(t.Context(), "notes/unreferenced")
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(data) != "captured" {
		t.Errorf("ReadFile() = %q, want the captured bytes", data)
	}
	external, err := snapshot.ReadExternalFile(t.Context(), "notes/unreferenced")
	if err != nil || string(external) != "captured" {
		t.Errorf("ReadExternalFile() = %q, %v; want the captured bytes", external, err)
	}
	if after := mustIdentity(t, snapshot); *after != *before {
		t.Errorf("identity changed after capture: %+v, want %+v", after, before)
	}
}

func TestCatalogSnapshotMatchesLayeredReads(t *testing.T) {
	files := map[string][]byte{
		registryFileName:     []byte(identityTestRegistry),
		"notes/unreferenced": []byte("external"),
	}
	snapshot, dir := newIdentitySnapshot(t, files, false)
	layered, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
		LayeredProviderConfig{ExternalDir: dir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider() error = %v", err)
	}

	for _, name := range []string{registryFileName, "notes/unreferenced", catalogFileName} {
		want, wantErr := layered.ReadFile(t.Context(), name)
		got, gotErr := snapshot.ReadFile(t.Context(), name)
		if (wantErr == nil) != (gotErr == nil) || string(got) != string(want) {
			t.Errorf("ReadFile(%q): snapshot = (%d bytes, %v), layered = (%d bytes, %v)", name, len(got), gotErr, len(want), wantErr)
		}
		if snapshot.Source(name) != layered.Source(name) {
			t.Errorf("Source(%q) = %q, layered reports %q", name, snapshot.Source(name), layered.Source(name))
		}
	}
	if got, want := snapshot.ExternalFiles(), layered.ExternalFiles(); len(got) != len(want) {
		t.Errorf("ExternalFiles() = %v, layered reports %v", got, want)
	}
}

func TestCatalogSnapshotRecordsExecBits(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		registryFileName:  []byte(identityTestRegistry),
		"scripts/hook.sh": []byte("#!/bin/sh\n"),
	})
	if err := os.Chmod(filepath.Join(dir, "scripts", "hook.sh"), 0o750); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	layered, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
		LayeredProviderConfig{ExternalDir: dir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider() error = %v", err)
	}
	snapshot, err := NewCatalogSnapshot(t.Context(), layered)
	if err != nil {
		t.Fatalf("NewCatalogSnapshot() error = %v", err)
	}

	if got := snapshot.ExternalFileExecBits("scripts/hook.sh"); got != 0o110 {
		t.Errorf("ExternalFileExecBits(hook.sh) = %o, want 110", got)
	}
	if got := snapshot.ExternalFileExecBits(registryFileName); got != 0 {
		t.Errorf("ExternalFileExecBits(registry.yaml) = %o, want 0", got)
	}
}

func TestCatalogSnapshotMissingFileCode(t *testing.T) {
	files := map[string][]byte{registryFileName: []byte(identityTestRegistry)}
	tests := []struct {
		name         string
		externalOnly bool
		wantCode     aicrerrors.ErrorCode
	}{
		{name: "layered keeps the bare not-exist error", externalOnly: false, wantCode: ""},
		{name: "standalone reports an invalid request", externalOnly: true, wantCode: aicrerrors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			snapshot, _ := newIdentitySnapshot(t, files, tt.externalOnly)
			_, err := snapshot.ReadFile(t.Context(), "components/missing/values.yaml")
			if !stderrors.Is(err, fs.ErrNotExist) {
				t.Fatalf("ReadFile() error = %v, want fs.ErrNotExist", err)
			}
			if got := errorstest.ReportedCode(err); got != tt.wantCode {
				t.Errorf("reported code = %q, want %q", got, tt.wantCode)
			}
		})
	}
}

func TestCatalogIdentityEmbeddedRetriesTimeout(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	saved := embeddedIdentityTimeout
	zeroEmbeddedIdentityBudget(t)
	if _, err := provider.CatalogIdentity(); !stderrors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CatalogIdentity() with an expired budget error = %v, want context.DeadlineExceeded", err)
	}
	embeddedIdentityTimeout = saved
	mustIdentity(t, provider)
}

func TestCatalogSnapshotRechecksCapturedFiles(t *testing.T) {
	tests := []struct {
		name     string
		change   func(t *testing.T, dir string)
		wantCode aicrerrors.ErrorCode
	}{
		{
			name: "registry removed after the provider was built",
			change: func(t *testing.T, dir string) {
				t.Helper()
				if err := os.Remove(filepath.Join(dir, registryFileName)); err != nil {
					t.Fatalf("remove registry: %v", err)
				}
			},
			wantCode: aicrerrors.ErrCodeInvalidRequest,
		},
		{
			name: "inventory added after the provider was built",
			change: func(t *testing.T, dir string) {
				t.Helper()
				path := filepath.Join(dir, filepath.FromSlash(artifactInventoryPath))
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatalf("create artifacts dir: %v", err)
				}
				if err := os.WriteFile(path, []byte("artifacts: []\n"), 0o600); err != nil {
					t.Fatalf("write inventory: %v", err)
				}
			},
			wantCode: aicrerrors.ErrCodeConflict,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, map[string][]byte{
				registryFileName:     []byte(identityTestRegistry),
				"notes/unreferenced": []byte("kept"),
			})
			layered, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
				LayeredProviderConfig{ExternalDir: dir})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}
			tt.change(t, dir)
			_, err = NewCatalogSnapshot(t.Context(), layered)
			errorstest.WantReportedCode(t, err, tt.wantCode)
		})
	}
}

func TestCatalogIdentityExcludesUnusedArtifactDocuments(t *testing.T) {
	const bindings = "apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\n"
	const reference = "uses: " + artifactBindingsPath + "\n"
	digest := func(t *testing.T, files map[string]string) string {
		t.Helper()
		catalog := map[string][]byte{registryFileName: []byte(identityTestRegistry)}
		for name, data := range files {
			catalog[name] = []byte(data)
		}
		snapshot, _ := newIdentitySnapshot(t, catalog, false)
		return mustIdentity(t, snapshot).Digest
	}

	without := digest(t, nil)
	if got := digest(t, map[string]string{artifactBindingsPath: bindings}); got != without {
		t.Errorf("an unreferenced %s changed the digest: %s, want %s", artifactBindingsPath, got, without)
	}
	referencedWithout := digest(t, map[string]string{"notes/ref.yaml": reference})
	referencedWith := digest(t, map[string]string{"notes/ref.yaml": reference, artifactBindingsPath: bindings})
	if referencedWith == referencedWithout {
		t.Errorf("a %s that another catalog file references left the digest unchanged", artifactBindingsPath)
	}
}

func TestCatalogIdentityArtifactProviderMatchesProvenance(t *testing.T) {
	tests := []struct {
		name         string
		externalOnly bool
		wantMode     string
	}{
		{name: "layered", externalOnly: false, wantMode: CatalogModeLayered},
		{name: "standalone", externalOnly: true, wantMode: CatalogModeStandalone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files, inventory := artifactCatalogFixture()
			files[artifactInventoryPath] = inventory
			dir := writeArtifactCatalog(t, files)
			layered, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
				LayeredProviderConfig{ExternalDir: dir, ExternalOnly: tt.externalOnly})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}
			composed, err := ComposeArtifacts(t.Context(), layered, artifact.Options{})
			if err != nil {
				t.Fatalf("ComposeArtifacts() error = %v", err)
			}
			if _, ok := composed.(*ArtifactProvider); !ok {
				t.Fatalf("ComposeArtifacts() = %T, want *ArtifactProvider", composed)
			}

			result, err := finalizeRecipeResult(composed, &Criteria{}, &RecipeMetadataSpec{}, nil)
			if err != nil {
				t.Fatalf("finalizeRecipeResult() error = %v", err)
			}
			if result.Metadata.Catalog == nil || result.Metadata.Artifacts == nil {
				t.Fatalf("metadata catalog = %+v, artifacts = %+v; want both", result.Metadata.Catalog, result.Metadata.Artifacts)
			}
			if result.Metadata.Catalog.Mode != tt.wantMode {
				t.Errorf("catalog mode = %q, want %q", result.Metadata.Catalog.Mode, tt.wantMode)
			}
			if result.Metadata.Catalog.Digest != result.Metadata.Artifacts.BaseCatalogDigest {
				t.Errorf("catalog digest = %s, want baseCatalogDigest %s",
					result.Metadata.Catalog.Digest, result.Metadata.Artifacts.BaseCatalogDigest)
			}

			// The same files without the inventory, captured as a snapshot,
			// must identify as the same catalog: both providers compute
			// ADR-031's baseCatalogDigest.
			plain, _ := artifactCatalogFixture()
			snapshot, _ := newIdentitySnapshot(t, plain, tt.externalOnly)
			if got := mustIdentity(t, snapshot); *got != *result.Metadata.Catalog {
				t.Errorf("snapshot identity = %+v, want the artifact provider's %+v", got, result.Metadata.Catalog)
			}
		})
	}
}

func TestCatalogIdentityEmbeddedIsCached(t *testing.T) {
	embeddedIdentities.Clear()
	t.Cleanup(func() { embeddedIdentities.Clear() })
	first := mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), "."))

	// With no budget left, only the cache can answer: for the same provider
	// and for a new provider over the same embedded filesystem, as each
	// Client builds.
	saved := embeddedIdentityTimeout
	t.Cleanup(func() { embeddedIdentityTimeout = saved })
	embeddedIdentityTimeout = 0
	if second := mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), ".")); *second != *first {
		t.Errorf("CatalogIdentity() on a new provider = %+v, want the cached %+v", second, first)
	}
}

func TestNewCatalogSnapshotNotCaptured(t *testing.T) {
	tests := []struct {
		name     string
		prepare  func(t *testing.T, dir string)
		ctx      func(t *testing.T) context.Context
		want     bool
		wantCode aicrerrors.ErrorCode
	}{
		{
			name: "unreadable file",
			prepare: func(t *testing.T, dir string) {
				if os.Geteuid() == 0 {
					t.Skip("root reads files regardless of mode")
				}
				name := filepath.Join(dir, "unreferenced.txt")
				if err := os.WriteFile(name, []byte("x"), 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(name, 0o600) })
			},
			want: true,
		},
		{
			name: "capture budget expires",
			prepare: func(t *testing.T, _ string) {
				saved := catalogCaptureTimeout
				t.Cleanup(func() { catalogCaptureTimeout = saved })
				catalogCaptureTimeout = 0
			},
			want: true,
		},
		{
			name: "registry removed after the provider opened",
			prepare: func(t *testing.T, dir string) {
				if err := os.Remove(filepath.Join(dir, registryFileName)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "directory removed after the provider opened",
			prepare: func(t *testing.T, dir string) {
				if err := os.Rename(dir, dir+".moved"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(dir + ".moved") })
			},
		},
		{
			name: "caller deadline expired",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
				t.Cleanup(cancel)
				return ctx
			},
			wantCode: aicrerrors.ErrCodeTimeout,
		},
		{
			name: "context canceled",
			ctx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			wantCode: aicrerrors.ErrCodeCanceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
			layered, err := NewLayeredDataProvider(NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
				LayeredProviderConfig{ExternalDir: dir})
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}
			if tt.prepare != nil {
				tt.prepare(t, dir)
			}
			ctx := t.Context()
			if tt.ctx != nil {
				ctx = tt.ctx(t)
			}
			_, err = NewCatalogSnapshot(ctx, layered)
			if err == nil {
				t.Fatal("NewCatalogSnapshot() succeeded, want an error")
			}
			if got := IsCatalogNotCaptured(err); got != tt.want {
				t.Errorf("IsCatalogNotCaptured(%v) = %v, want %v", err, got, tt.want)
			}
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			}
		})
	}
}

func TestCatalogIdentityErrorFailsResolution(t *testing.T) {
	t.Cleanup(ResetMetadataStoreForTesting)
	t.Cleanup(ResetComponentRegistryForTesting)
	zeroEmbeddedIdentityBudget(t)

	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	result, err := NewBuilder(WithDataProvider(provider)).BuildFromCriteria(t.Context(), &Criteria{Service: CriteriaServiceEKS})
	if err == nil {
		t.Fatalf("BuildFromCriteria() = %+v, want an error when the catalog cannot be identified", result.Metadata.Catalog)
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeTimeout)
}
