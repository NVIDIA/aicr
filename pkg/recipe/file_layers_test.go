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
	stderrors "errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"aicr.run/pkg/artifact"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

// mustLayer returns a provider of files over base, or of files alone when
// base is nil.
func mustLayer(t *testing.T, base DataProvider, files map[string][]byte) *LayeredDataProvider {
	t.Helper()
	p, err := NewLayeredDataProviderOver(t.Context(), base,
		LayeredProviderConfig{ExternalDir: providertest.WriteDir(t, files), ExternalOnly: base == nil})
	if err != nil {
		t.Fatalf("NewLayeredDataProviderOver() error = %v", err)
	}
	return p
}

func TestReadFileLayers(t *testing.T) {
	const (
		baseFile     = "components/mariadb-operator-crds/values.yaml" // embedded, not in the user's files
		bothFile     = "components/grove/values.yaml"                 // embedded, and in the user's files
		userFile     = "components/runner/values.yaml"                // only in the user's files
		emptyFile    = "components/runner/empty.yaml"                 // only in the user's files
		absentFile   = "components/runner/absent.yaml"
		builtInFile  = "components/gpu/vals.yml"
		partnerFile  = "components/p/vals.yml"
		userOverride = "user: true\n"
	)
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	embeddedFile := func(name string) []byte {
		data, err := embedded.ReadFile(t.Context(), name)
		if err != nil {
			t.Fatalf("read embedded %s: %v", name, err)
		}
		return data
	}
	// The fixture's artifact bindings rewrite userFile.
	files, inventory := artifactCatalogFixture()
	files[bothFile] = []byte(userOverride)
	files[emptyFile] = []byte{}

	layered := mustLayer(t, embedded, files)
	externalOnly := mustLayer(t, nil, files)
	snapshot, _ := newIdentitySnapshot(t, files, false)

	withInventory := maps.Clone(files)
	withInventory[artifactInventoryPath] = inventory
	bound, err := ComposeArtifacts(t.Context(), mustLayer(t, embedded, withInventory), artifact.Options{})
	if err != nil {
		t.Fatalf("ComposeArtifacts() error = %v", err)
	}
	if _, ok := bound.(*ArtifactProvider); !ok {
		t.Fatalf("ComposeArtifacts() = %T, want *ArtifactProvider", bound)
	}
	if data, readErr := bound.ReadFile(t.Context(), userFile); readErr != nil || bytes.Equal(data, files[userFile]) {
		t.Fatalf("ReadFile(%s) = %q, %v, want content rewritten by the bindings", userFile, data, readErr)
	}

	composed, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), partnerCatalog()})
	if err != nil {
		t.Fatalf("NewComposedDataProvider() error = %v", err)
	}
	overComposed := mustLayer(t, composed, map[string][]byte{
		registryFileName: []byte(providertest.EmptyRegistryYAML),
		partnerFile:      []byte(userOverride),
	})
	registryOnly := map[string][]byte{registryFileName: []byte(providertest.EmptyRegistryYAML)}
	overComposedWithout := mustLayer(t, composed, registryOnly)
	overLayered := mustLayer(t, layered, map[string][]byte{
		registryFileName: []byte(providertest.EmptyRegistryYAML),
		userFile:         []byte("outer: true\n"),
	})

	other := &fileOverrideProvider{base: embedded, overrides: map[string][]byte{userFile: []byte("a: 1\n"), emptyFile: nil}}

	type row struct {
		name string
		dp   DataProvider
		path string
		want FileLayers
	}
	layeredRows := func(name string, dp DataProvider) []row {
		return []row{
			{name + ", base only", dp, baseFile, FileLayers{Base: embeddedFile(baseFile)}},
			{name + ", user only", dp, userFile, FileLayers{External: files[userFile]}},
			{name + ", empty user file", dp, emptyFile, FileLayers{External: []byte{}}},
			{name + ", both", dp, bothFile, FileLayers{Base: embeddedFile(bothFile), External: files[bothFile]}},
			{name + ", neither", dp, absentFile, FileLayers{}},
		}
	}
	tests := slices.Concat([]row{
		{"nil provider", nil, baseFile, FileLayers{Base: embeddedFile(baseFile)}},
		{"embedded, absent", embedded, absentFile, FileLayers{}},
		{"external-only", externalOnly, bothFile, FileLayers{External: files[bothFile]}},
		{"external-only, embedded file", externalOnly, baseFile, FileLayers{}},
		{"composed, built-in owner", composed, builtInFile, FileLayers{Base: []byte("nv: true\n")}},
		{"composed, partner owner", composed, partnerFile, FileLayers{External: []byte("partner: true\n")}},
		{"layered over composed, user and partner", overComposed, partnerFile,
			FileLayers{Base: []byte("partner: true\n"), External: []byte(userOverride)}},
		{"composed, neither", composed, absentFile, FileLayers{}},
		{"layered over composed, partner only", overComposedWithout, partnerFile,
			FileLayers{External: []byte("partner: true\n")}},
		{"layered over layered, both directories", overLayered, userFile,
			FileLayers{Base: files[userFile], External: []byte("outer: true\n")}},
		{"layered over layered, inner layers", overLayered, bothFile,
			FileLayers{Base: embeddedFile(bothFile), External: files[bothFile]}},
		{"other provider", other, userFile,
			FileLayers{Base: []byte("a: 1\n")}},
		{"other provider, nil for an empty file", other, emptyFile,
			FileLayers{Base: []byte{}}},
	}, layeredRows("layered", layered), layeredRows("snapshot", snapshot), layeredRows("artifact", bound))
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The second read shows that editing the bytes of the first
			// does not reach the provider.
			for range 2 {
				got, err := ReadFileLayers(t.Context(), tt.dp, tt.path)
				if err != nil {
					t.Fatalf("ReadFileLayers() error = %v", err)
				}
				if !reflect.DeepEqual(got, tt.want) {
					t.Fatalf("ReadFileLayers() = %q (nil: %t, %t), want %q (nil: %t, %t)",
						got, got.Base == nil, got.External == nil,
						tt.want, tt.want.Base == nil, tt.want.External == nil)
				}
				copy(got.Base, bytes.Repeat([]byte("x"), len(got.Base)))
				copy(got.External, bytes.Repeat([]byte("x"), len(got.External)))
			}
		})
	}
}

func TestReadFileLayersErrors(t *testing.T) {
	const name = "components/x/images.yaml"
	files := map[string][]byte{registryFileName: []byte(providertest.EmptyRegistryYAML), name: []byte("a: 1\n")}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	failing := &pathErrorProvider{delegate: providertest.NewMap(files), failPath: name, failErr: stderrors.New("stalled mount")}
	overFailing := mustLayer(t, failing, files)
	// Each directory loses name after its catalog is opened.
	removed := mustLayer(t, providertest.NewMap(files), files)
	removedOnly := mustLayer(t, nil, files)
	partnerDir := mustLayer(t, nil, map[string][]byte{registryFileName: []byte(registryDoc("partner")), name: files[name]})
	// A captured partner still serves the original file after removal.
	// Exercise the live fallback here to keep testing failures on read.
	restore := SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true })
	removedPartner, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(), {Provider: partnerDir, Label: "./partner"}})
	restore()
	if err != nil {
		t.Fatalf("NewComposedDataProvider() error = %v", err)
	}
	for _, p := range []*LayeredDataProvider{removed, removedOnly, partnerDir} {
		if removeErr := os.Remove(filepath.Join(p.ExternalDir(), name)); removeErr != nil {
			t.Fatal(removeErr)
		}
	}

	tests := []struct {
		name string
		ctx  context.Context
		dp   DataProvider
		path string
		want errors.ErrorCode
	}{
		{"path outside components", t.Context(), nil, "registry.yaml", errors.ErrCodeInvalidRequest},
		{"path that is not clean", t.Context(), nil, "components/../registry.yaml", errors.ErrCodeInvalidRequest},
		{"renamed manifest", t.Context(), nil, "components/sriov-ib-networks/manifests/nvke-vera-rubin-nvl72.yaml", errors.ErrCodeInvalidRequest},
		{"canceled context", canceled, &CatalogSnapshot{}, name, errors.ErrCodeCanceled},
		{"failed read", t.Context(), failing, name, errors.ErrCodeInternal},
		{"failed base read under a user file", t.Context(), overFailing, name, errors.ErrCodeInternal},
		{"layered, user file removed", t.Context(), removed, name, errors.ErrCodeInternal},
		{"external-only, file removed", t.Context(), removedOnly, name, errors.ErrCodeInternal},
		{"composed, partner file removed", t.Context(), removedPartner, name, errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadFileLayers(tt.ctx, tt.dp, tt.path)
			errorstest.WantReportedCode(t, err, tt.want)
			if isNotFoundReadError(err) {
				t.Errorf("ReadFileLayers() error = %v, want one that no caller reads as an absent file", err)
			}
			if !reflect.DeepEqual(got, FileLayers{}) {
				t.Errorf("ReadFileLayers() = %#v with an error, want a zero value", got)
			}
		})
	}
}
