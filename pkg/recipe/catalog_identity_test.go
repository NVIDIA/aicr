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
	"bytes"
	"context"
	"embed"
	stderrors "errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/digestform"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/serializer"
)

//go:embed testdata/embedded-references
var embeddedReferencesFS embed.FS

// hostCaseInsensitiveDirectory is the real filesystem probe. Package tests run
// with a case-sensitive probe so capture behaves the same on macOS and Linux.
var hostCaseInsensitiveDirectory = caseInsensitiveDirectory

func init() {
	SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false })
}

const identityTestRegistry = "apiVersion: " + ComponentRegistryAPIVersion + "\nkind: ComponentRegistry\ncomponents:\n" +
	"  - name: identity-test\n    displayName: Identity Test\n"

func newIdentitySnapshot(t *testing.T, files map[string][]byte, externalOnly bool) (*CatalogSnapshot, string) {
	t.Helper()
	dir := providertest.WriteDir(t, files)
	layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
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
	if identity == nil || !digestform.IsSHA256(identity.Digest) {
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
	t.Cleanup(func() { embeddedIdentities.Clear() })
	// Clear the process-wide cache before each call so both are computed.
	embeddedIdentities.Clear()
	first := mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), "."))
	embeddedIdentities.Clear()
	second := mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), "."))
	if *first != *second {
		t.Errorf("two computations report %+v and %+v", first, second)
	}
}

func TestCatalogIdentityEmbeddedReturnsACopy(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	first := mustIdentity(t, provider)
	want := *first
	first.Mode, first.Digest = "mutated", "mutated"
	if second := mustIdentity(t, provider); *second != want {
		t.Errorf("CatalogIdentity() after mutating a returned value = %+v, want %+v", second, want)
	}
}

func TestCatalogSnapshotReturnsCopies(t *testing.T) {
	snapshot, _ := newIdentitySnapshot(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)}, false)
	first := mustIdentity(t, snapshot)
	want := *first
	first.Mode, first.Digest = "mutated", "mutated"
	if second := mustIdentity(t, snapshot); *second != want {
		t.Errorf("CatalogIdentity() after mutating a returned value = %+v, want %+v", second, want)
	}

	reads := map[string]func(context.Context, string) ([]byte, error){
		"ReadFile":         snapshot.ReadFile,
		"ReadExternalFile": snapshot.ReadExternalFile,
	}
	for name, read := range reads {
		data, err := read(t.Context(), registryFileName)
		if err != nil {
			t.Fatalf("%s() error = %v", name, err)
		}
		original := bytes.Clone(data)
		for i := range data {
			data[i] = 'x'
		}
		if again, _ := read(t.Context(), registryFileName); !bytes.Equal(again, original) {
			t.Errorf("%s() changed after mutating a returned slice", name)
		}
	}

	source := &RecipeResult{}
	source.Metadata.Catalog = &CatalogIdentity{Mode: want.Mode, Digest: want.Digest}
	copied := source.DeepCopy()
	copied.Metadata.Catalog.Digest = "mutated"
	if source.Metadata.Catalog.Digest != want.Digest {
		t.Errorf("source metadata.catalog.digest = %q after mutating a DeepCopy, want %q", source.Metadata.Catalog.Digest, want.Digest)
	}
}

func TestCatalogSnapshotReads(t *testing.T) {
	snapshot, _ := newIdentitySnapshot(t, map[string][]byte{
		registryFileName:         []byte(identityTestRegistry),
		"components/x/vals.yaml": []byte("a: 1\n"),
	}, false)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, cancelExpired := context.WithTimeout(t.Context(), 0)
	t.Cleanup(cancelExpired)

	tests := []struct {
		name     string
		read     func(context.Context, string) ([]byte, error)
		ctx      context.Context
		path     string
		want     string
		wantCode aicrerrors.ErrorCode
	}{
		{name: "external registry is not merged", read: snapshot.ReadExternalFile, ctx: t.Context(), path: registryFileName, want: identityTestRegistry},
		{name: "nested external file", read: snapshot.ReadExternalFile, ctx: t.Context(), path: "components/x/vals.yaml", want: "a: 1\n"},
		{name: "embedded-only file is not external", read: snapshot.ReadExternalFile, ctx: t.Context(), path: "overlays/base.yaml", wantCode: aicrerrors.ErrCodeNotFound},
		{name: "external read, canceled context", read: snapshot.ReadExternalFile, ctx: canceled, path: registryFileName, wantCode: aicrerrors.ErrCodeCanceled},
		{name: "external read, expired deadline", read: snapshot.ReadExternalFile, ctx: expired, path: registryFileName, wantCode: aicrerrors.ErrCodeTimeout},
		{name: "merged read, canceled context", read: snapshot.ReadFile, ctx: canceled, path: "components/x/vals.yaml", wantCode: aicrerrors.ErrCodeCanceled},
		{name: "merged read, expired deadline", read: snapshot.ReadFile, ctx: expired, path: "components/x/vals.yaml", wantCode: aicrerrors.ErrCodeTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := tt.read(tt.ctx, tt.path)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != tt.want {
				t.Errorf("read(%q) = %q, want %q", tt.path, data, tt.want)
			}
		})
	}
}

func TestCatalogIdentityValidate(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		name      string
		identity  *CatalogIdentity
		artifacts *artifact.Provenance
		wantErr   bool
	}{
		{name: "absent", identity: nil},
		{name: "valid", identity: &CatalogIdentity{Mode: CatalogModeLayered, Digest: digest}},
		{name: "unknown mode", identity: &CatalogIdentity{Mode: "foo", Digest: digest}, wantErr: true},
		{name: "sha512 digest", identity: &CatalogIdentity{Mode: CatalogModeEmbedded, Digest: "sha512:" + strings.Repeat("a", 128)}, wantErr: true},
		{name: "matches baseCatalogDigest", identity: &CatalogIdentity{Mode: CatalogModeLayered, Digest: digest},
			artifacts: &artifact.Provenance{BaseCatalogDigest: digest}},
		{name: "differs from baseCatalogDigest", identity: &CatalogIdentity{Mode: CatalogModeLayered, Digest: digest},
			artifacts: &artifact.Provenance{BaseCatalogDigest: "sha256:" + strings.Repeat("b", 64)}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.identity.validate(tt.artifacts)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("validate() error = %v", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		})
	}
}

func TestDecodeRecipeRejectsInvalidCatalog(t *testing.T) {
	recipeYAML := []byte("apiVersion: aicr.run/v1\nkind: RecipeResult\nmetadata:\n  catalog:\n    mode: foo\n    digest: x\n")
	_, err := DecodeRecipeResult(recipeYAML, serializer.FormatYAML)
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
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
	layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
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
	walked := func(walk func(context.Context, string, fs.WalkDirFunc) error) []string {
		var names []string
		if err := walk(t.Context(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() {
				names = append(names, name)
			}
			return nil
		}); err != nil {
			t.Fatalf("WalkDir() error = %v", err)
		}
		slices.Sort(names)
		return names
	}
	got, want := walked(snapshot.WalkDir), walked(layered.WalkDir)
	if len(got) == 0 || !slices.Equal(got, want) {
		t.Errorf("WalkDir() visited %d files, layered visits %d; first difference in %v vs %v",
			len(got), len(want), firstDifference(got, want), firstDifference(want, got))
	}
}

// firstDifference returns the first name in a that b does not hold.
func firstDifference(a, b []string) []string {
	for _, name := range a {
		if !slices.Contains(b, name) {
			return []string{name}
		}
	}
	return nil
}

func TestCatalogSnapshotRecordsExecBits(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		registryFileName:  []byte(identityTestRegistry),
		"scripts/hook.sh": []byte("#!/bin/sh\n"),
	})
	if err := os.Chmod(filepath.Join(dir, "scripts", "hook.sh"), 0o750); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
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
			layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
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
			layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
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
			layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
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

func TestSnapshotExcludedFilesMatchesArtifactExcludedFiles(t *testing.T) {
	bindings := []byte("apiVersion: aicr.run/v1beta1\nkind: ArtifactBindings\ncharts: {}\nimages: {}\n")
	tests := []struct {
		name     string
		external map[string][]byte
	}{
		{name: "unreferenced bindings", external: map[string][]byte{
			registryFileName:      []byte(identityTestRegistry),
			artifactBindingsPath:  bindings,
			"components/x/a.yaml": []byte("a: 1\n"),
		}},
		{name: "bindings used as data", external: map[string][]byte{
			registryFileName:      []byte(identityTestRegistry),
			artifactBindingsPath:  bindings,
			"components/x/a.yaml": []byte("valuesFile: " + artifactBindingsPath + "\n"),
		}},
	}
	embedded, references, err := NewEmbeddedDataProvider(GetEmbeddedFS(), ".").capturedLayer(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origins := map[string]string{}
			files, err := mergeCapturedCatalog(embedded, tt.external, origins)
			if err != nil {
				t.Fatal(err)
			}
			if got, want := snapshotExcludedFiles(files, origins, references), artifactExcludedFiles(files); !maps.Equal(got, want) {
				t.Errorf("snapshotExcludedFiles() = %v, want artifactExcludedFiles() = %v", got, want)
			}
		})
	}
}

func TestSnapshotExcludedFilesUsesEmbeddedReferences(t *testing.T) {
	// An embedded-origin file (no origin recorded) that uses the bindings
	// document as data must keep it in the digest, as a parsed file would.
	files := map[string][]byte{
		"components/x/a.yaml": []byte("valuesFile: " + artifactBindingsPath + "\n"),
		artifactBindingsPath:  []byte("kind: ArtifactBindings\n"),
	}
	references := map[string][]string{"components/x/a.yaml": {artifactBindingsPath}}
	got := snapshotExcludedFiles(files, map[string]string{}, references)
	if want := artifactExcludedFiles(files); !maps.Equal(got, want) {
		t.Errorf("snapshotExcludedFiles() = %v, want artifactExcludedFiles() = %v", got, want)
	}
	if got[artifactBindingsPath] {
		t.Errorf("bindings excluded although an embedded file uses it as data")
	}
}

func TestCapturedLayerRecordsEmbeddedReferences(t *testing.T) {
	provider := NewEmbeddedDataProvider(embeddedReferencesFS, "testdata/embedded-references")
	files, references, err := provider.capturedLayer(t.Context())
	if err != nil {
		t.Fatalf("capturedLayer() error = %v", err)
	}
	if got := references["components/x/values.yaml"]; !slices.Equal(got, []string{artifactBindingsPath}) {
		t.Errorf("references[components/x/values.yaml] = %v, want [%s]", got, artifactBindingsPath)
	}
	if got, ok := references["components/y.yaml"]; ok {
		t.Errorf("references[components/y.yaml] = %v, want none", got)
	}
	got := snapshotExcludedFiles(files, map[string]string{}, references)
	if want := artifactExcludedFiles(files); !maps.Equal(got, want) {
		t.Errorf("snapshotExcludedFiles() = %v, want artifactExcludedFiles() = %v", got, want)
	}
}

func TestWalkCapturedFiles(t *testing.T) {
	files := map[string][]byte{
		"c.yaml":     []byte("c"),
		"b/x.yaml":   []byte("x"),
		"a/z/w.yaml": []byte("w"),
		"a/y.yaml":   []byte("y"),
	}
	tests := []struct {
		name    string
		root    string
		stopAt  string
		stopErr error
		want    []string
		wantErr error
	}{
		{name: "lexical order", root: ".", want: []string{".", "a", "a/y.yaml", "a/z", "a/z/w.yaml", "b", "b/x.yaml", "c.yaml"}},
		{name: "subtree root", root: "a", want: []string{"a", "a/y.yaml", "a/z", "a/z/w.yaml"}},
		{name: "SkipDir on a directory", root: ".", stopAt: "a", stopErr: fs.SkipDir,
			want: []string{".", "a", "b", "b/x.yaml", "c.yaml"}},
		{name: "SkipDir on a file skips its remaining siblings", root: ".", stopAt: "a/y.yaml", stopErr: fs.SkipDir,
			want: []string{".", "a", "a/y.yaml", "b", "b/x.yaml", "c.yaml"}},
		{name: "SkipAll", root: ".", stopAt: "a/z", stopErr: fs.SkipAll, want: []string{".", "a", "a/y.yaml", "a/z"}},
		{name: "missing root", root: "nope", want: []string{"nope"}, wantErr: fs.ErrNotExist},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var visited []string
			err := walkCapturedFiles(t.Context(), files, tt.root, func(name string, _ fs.DirEntry, walkErr error) error {
				visited = append(visited, name)
				if walkErr != nil {
					return walkErr
				}
				if name == tt.stopAt {
					return tt.stopErr
				}
				return nil
			})
			if !stderrors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Errorf("walkCapturedFiles() error = %v, want %v", err, tt.wantErr)
			}
			if !slices.Equal(visited, tt.want) {
				t.Errorf("visited %v, want %v", visited, tt.want)
			}
		})
	}
}

func TestEmbeddedLayerRetriesFailedCapture(t *testing.T) {
	embeddedLayers.Clear()
	t.Cleanup(func() { embeddedLayers.Clear() })
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := provider.capturedLayer(canceled); err == nil {
		t.Fatal("capturedLayer() with a canceled context succeeded, want an error")
	}
	files, _, err := provider.capturedLayer(t.Context())
	if err != nil || len(files) == 0 {
		t.Fatalf("capturedLayer() after a failed capture = %d files, %v; want the embedded catalog", len(files), err)
	}
	// A layered snapshot built afterwards still carries the embedded layer.
	snapshot, _ := newIdentitySnapshot(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)}, false)
	if got := mustIdentity(t, snapshot); got.Mode != CatalogModeLayered {
		t.Errorf("snapshot mode = %q, want %q", got.Mode, CatalogModeLayered)
	}
	if _, err := snapshot.ReadFile(t.Context(), "overlays/base.yaml"); err != nil {
		t.Errorf("snapshot ReadFile(embedded overlays/base.yaml) error = %v, want the embedded file", err)
	}
}

// forceCaseInsensitive makes NewCatalogSnapshot treat the external directory
// as case-insensitive, as macOS defaults to, on any test filesystem.
func forceCaseInsensitive(t *testing.T) {
	t.Helper()
	t.Cleanup(SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
}

func TestCatalogSnapshotOnCaseInsensitiveDirectory(t *testing.T) {
	t.Run("layered accepts a differently cased registry", func(t *testing.T) {
		forceCaseInsensitive(t)
		dir := providertest.WriteDir(t, map[string][]byte{
			registryFileName:                []byte(identityTestRegistry),
			"components/custom/Values.yaml": []byte("marker: captured\n"),
		})
		layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		// The directory spells the registry Registry.yaml, which a
		// case-insensitive filesystem resolves for registry.yaml.
		if renameErr := os.Rename(filepath.Join(dir, registryFileName), filepath.Join(dir, "Registry.yaml")); renameErr != nil {
			t.Fatal(renameErr)
		}
		snapshot, err := NewCatalogSnapshot(t.Context(), layered)
		if err != nil {
			t.Fatalf("NewCatalogSnapshot() error = %v, want the Registry.yaml spelling accepted", err)
		}
		if _, readErr := snapshot.ReadFile(t.Context(), registryFileName); readErr != nil {
			t.Errorf("ReadFile(registry.yaml) error = %v", readErr)
		}
		if !slices.Contains(snapshot.ExternalFiles(), "Registry.yaml") {
			t.Errorf("ExternalFiles() = %v, want the captured spelling Registry.yaml", snapshot.ExternalFiles())
		}
		// A layered catalog matched other external files by exact name.
		if data, readErr := snapshot.ReadFile(t.Context(), "components/custom/values.yaml"); readErr == nil {
			t.Errorf("ReadFile(values.yaml) = %q; want no match for Values.yaml", data)
		}
	})
	t.Run("external-only is not captured", func(t *testing.T) {
		forceCaseInsensitive(t)
		dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
		layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
			LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		_, err = NewCatalogSnapshot(t.Context(), layered)
		if !IsCatalogNotCaptured(err) || !IsCatalogCaseInsensitive(err) {
			t.Errorf("NewCatalogSnapshot() error = %v, want a case-insensitive refusal", err)
		}
	})
	t.Run("layered with a differently cased inventory is not captured", func(t *testing.T) {
		forceCaseInsensitive(t)
		dir := providertest.WriteDir(t, map[string][]byte{
			registryFileName:           []byte(identityTestRegistry),
			"artifacts/Inventory.yaml": []byte("kind: ArtifactInventory\n"),
		})
		layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		_, err = NewCatalogSnapshot(t.Context(), layered)
		if !IsCatalogNotCaptured(err) || !IsCatalogCaseInsensitive(err) {
			t.Errorf("NewCatalogSnapshot() error = %v, want a case-insensitive refusal", err)
		}
	})
	t.Run("canceled caller reports CANCELED, not a refusal", func(t *testing.T) {
		forceCaseInsensitive(t)
		dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
		layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
			LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		canceled, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = NewCatalogSnapshot(canceled, layered)
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if IsCatalogNotCaptured(err) {
			t.Error("a canceled caller was reported as a refusal")
		}
	})
	t.Run("case-sensitive external-only is captured", func(t *testing.T) {
		t.Cleanup(SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
		snapshot, _ := newIdentitySnapshot(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)}, true)
		if got := mustIdentity(t, snapshot); got.Mode != CatalogModeStandalone {
			t.Errorf("mode = %q, want %q", got.Mode, CatalogModeStandalone)
		}
	})
}

func TestCaseInsensitiveDirectoryProbe(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
	upper := filepath.Join(dir, "REGISTRY.YAML")
	_, statErr := os.Stat(upper)
	hostInsensitive := statErr == nil
	if got := hostCaseInsensitiveDirectory(dir); got != hostInsensitive {
		t.Errorf("caseInsensitiveDirectory() = %t, want %t for this filesystem", got, hostInsensitive)
	}
	if hostInsensitive {
		return // the cases below need distinct names for each spelling
	}

	// A case-sensitive filesystem stands in for both answers: a hard link
	// resolves both spellings to one file, a separate file does not.
	if err := os.Link(filepath.Join(dir, registryFileName), upper); err != nil {
		t.Fatalf("link: %v", err)
	}
	if !hostCaseInsensitiveDirectory(dir) {
		t.Error("caseInsensitiveDirectory() = false with both spellings naming one file, want true")
	}
	if err := os.Remove(upper); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.WriteFile(upper, []byte(identityTestRegistry), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if hostCaseInsensitiveDirectory(dir) {
		t.Error("caseInsensitiveDirectory() = true with each spelling a separate file, want false")
	}
}

func TestNewCatalogSnapshotChecksDeadlineAfterReads(t *testing.T) {
	t.Run("caller canceled", func(t *testing.T) {
		parent, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		saved := afterCatalogCapture
		t.Cleanup(func() { afterCatalogCapture = saved })
		afterCatalogCapture = cancel
		dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
		layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		_, err = NewCatalogSnapshot(parent, layered)
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if IsCatalogNotCaptured(err) {
			t.Error("a caller cancellation was reported as a content refusal")
		}
	})
	t.Run("capture budget expires", func(t *testing.T) {
		savedHook, savedBudget := afterCatalogCapture, catalogCaptureTimeout
		t.Cleanup(func() { afterCatalogCapture, catalogCaptureTimeout = savedHook, savedBudget })
		dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
		layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		mustIdentity(t, NewEmbeddedDataProvider(GetEmbeddedFS(), ".")) // warm caches so the reads fit the budget
		catalogCaptureTimeout = 2 * time.Second
		afterCatalogCapture = func() { time.Sleep(catalogCaptureTimeout + 100*time.Millisecond) }
		_, err = NewCatalogSnapshot(t.Context(), layered)
		if !IsCatalogNotCaptured(err) {
			t.Errorf("NewCatalogSnapshot() error = %v, want a capture refusal for an expired budget", err)
		}
	})
}

type stalledInfoEntry struct {
	snapshotEntry
	release <-chan struct{}
}

func (e stalledInfoEntry) Info() (fs.FileInfo, error) {
	<-e.release
	return e.snapshotEntry, nil
}

type stalledInfoProvider struct {
	DataProvider
	entry stalledInfoEntry
}

func (p stalledInfoProvider) WalkDir(_ context.Context, _ string, fn fs.WalkDirFunc) error {
	return fn(p.entry.Name(), p.entry, nil)
}

func TestCaptureArtifactFilesStalledInfo(t *testing.T) {
	testExternalStall(t, func(t *testing.T, ctx context.Context, release <-chan struct{}) error {
		provider := stalledInfoProvider{
			DataProvider: providertest.NewMap(map[string][]byte{registryFileName: nil}),
			entry:        stalledInfoEntry{snapshotEntry{name: registryFileName}, release},
		}
		modes := map[string]fs.FileMode{}
		files, err := captureArtifactFiles(ctx, provider, modes)
		if files != nil || len(modes) != 0 {
			t.Error("returned a file or recorded a mode before Info completed")
		}
		return err
	})
}

func TestNewCatalogSnapshotBoundsTheCaseProbe(t *testing.T) {
	tests := []struct {
		name         string
		cancelCaller bool
		wantCode     aicrerrors.ErrorCode
		wantRefusal  bool
	}{
		{name: "capture budget expires during a stalled probe", wantCode: aicrerrors.ErrCodeInvalidRequest, wantRefusal: true},
		{name: "caller cancels during a stalled probe", cancelCaller: true, wantCode: aicrerrors.ErrCodeCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := providertest.WriteDir(t, map[string][]byte{registryFileName: []byte(identityTestRegistry)})
			layered, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."), LayeredProviderConfig{ExternalDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			// The bubble's clock reaches the capture budget only once the probe
			// blocks, and the bubble fails the test if NewCatalogSnapshot waits
			// for the probe.
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				t.Cleanup(SetCaseInsensitiveDirectoryForTesting(func(string) bool {
					<-release
					return false
				}))
				parent, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancelCaller {
					time.AfterFunc(time.Second, cancel)
				}
				_, err := NewCatalogSnapshot(parent, layered)
				close(release)
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if got := IsCatalogNotCaptured(err); got != tt.wantRefusal {
					t.Errorf("IsCatalogNotCaptured(%v) = %v, want %v", err, got, tt.wantRefusal)
				}
			})
		})
	}
}

// identifiedProvider is a DataProvider that reports a fixed catalog identity.
type identifiedProvider struct {
	DataProvider
	identity *CatalogIdentity
	err      error
}

func (p identifiedProvider) CatalogIdentity() (*CatalogIdentity, error) { return p.identity, p.err }

func TestCompareCatalogIdentity(t *testing.T) {
	const (
		digestA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		digestB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	)
	identity := func(mode, digest string) *CatalogIdentity { return &CatalogIdentity{Mode: mode, Digest: digest} }
	tests := []struct {
		name     string
		recorded *CatalogIdentity
		provider DataProvider
		want     CatalogIdentityStatus
	}{
		{"provider without an identity", identity(CatalogModeEmbedded, digestA), struct{ DataProvider }{}, CatalogIdentityUnverified},
		{"provider reporting none", identity(CatalogModeEmbedded, digestA), identifiedProvider{}, CatalogIdentityUnverified},
		{"nothing recorded", nil, identifiedProvider{identity: identity(CatalogModeLayered, digestA)}, CatalogIdentityUnrecorded},
		{"equal", identity(CatalogModeLayered, digestA), identifiedProvider{identity: identity(CatalogModeLayered, digestA)}, CatalogIdentityMatched},
		{"embedded digests differ", identity(CatalogModeEmbedded, digestA), identifiedProvider{identity: identity(CatalogModeEmbedded, digestB)}, CatalogIdentityRevised},
		{"layered digests differ", identity(CatalogModeLayered, digestA), identifiedProvider{identity: identity(CatalogModeLayered, digestB)}, CatalogIdentityMismatched},
		{"standalone digests differ", identity(CatalogModeStandalone, digestA), identifiedProvider{identity: identity(CatalogModeStandalone, digestB)}, CatalogIdentityMismatched},
		{"embedded recipe, layered catalog", identity(CatalogModeEmbedded, digestA), identifiedProvider{identity: identity(CatalogModeLayered, digestB)}, CatalogIdentityMismatched},
		{"layered recipe, embedded catalog", identity(CatalogModeLayered, digestA), identifiedProvider{identity: identity(CatalogModeEmbedded, digestB)}, CatalogIdentityMismatched},
		{"modes differ, digests equal", identity(CatalogModeLayered, digestA), identifiedProvider{identity: identity(CatalogModeStandalone, digestA)}, CatalogIdentityMismatched},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &RecipeResult{}
			rec.Metadata.Catalog = tt.recorded
			got, err := rec.CompareCatalogIdentity(tt.provider)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tt.want {
				t.Fatalf("status = %d, want %d", got.Status, tt.want)
			}
			if (got.Recorded == nil) != (tt.recorded == nil) || (got.Recorded != nil && *got.Recorded != *tt.recorded) {
				t.Errorf("recorded = %+v, want %+v", got.Recorded, tt.recorded)
			}
			if got.Recorded != nil && got.Recorded == tt.recorded {
				t.Error("recorded identity is shared with the recipe")
			}
		})
	}

	t.Run("nil recipe", func(t *testing.T) {
		var rec *RecipeResult
		got, err := rec.CompareCatalogIdentity(identifiedProvider{identity: identity(CatalogModeEmbedded, digestA)})
		if err != nil || got.Status != CatalogIdentityUnverified || got.Selected != nil {
			t.Fatalf("comparison = %+v, %v; want unverified", got, err)
		}
	})
	t.Run("identity failure", func(t *testing.T) {
		rec := &RecipeResult{}
		_, err := rec.CompareCatalogIdentity(identifiedProvider{err: aicrerrors.New(aicrerrors.ErrCodeUnavailable, "catalog unreadable")})
		if errorstest.ReportedCode(err) != aicrerrors.ErrCodeUnavailable {
			t.Fatalf("error = %v, want the provider's code", err)
		}
	})
}

func TestIdentifyCatalog(t *testing.T) {
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), "")
	want, err := embedded.CatalogIdentity()
	if err != nil {
		t.Fatal(err)
	}
	got, err := IdentifyCatalog(embedded)
	if err != nil || got == nil || *got != *want || got.Mode != CatalogModeEmbedded {
		t.Errorf("IdentifyCatalog(embedded) = %+v, %v; want %+v", got, err, want)
	}

	// A provider that cannot identify its catalog has no identity.
	layered := catalogProvider(t, smallCatalogDir(t, nil), true)
	if unidentified, idErr := IdentifyCatalog(layered); unidentified != nil || idErr != nil {
		t.Errorf("IdentifyCatalog(uncaptured) = %+v, %v; want nil, nil", unidentified, idErr)
	}

	failing := &cancelingIdentity{DataProvider: layered, cancel: func() {}}
	got, err = IdentifyCatalog(failing)
	if got != nil {
		t.Errorf("IdentifyCatalog(failing) = %+v, want nil with the error", got)
	}
	errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInternal)
}
