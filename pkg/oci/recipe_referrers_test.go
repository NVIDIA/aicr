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

package oci

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"
	storeoci "oras.land/oras-go/v2/content/oci"

	"aicr.run/pkg/defaults"
	apperrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const testBundleType = "application/vnd.dev.sigstore.bundle.v0.3+json"

// stageAnnotatedCatalog packages a catalog with manifest annotations and stages
// it through a repository whose referrers the caller fills in.
func stageAnnotatedCatalog(t *testing.T, annotations map[string]string) (*StagedRecipeArtifact, *testRecipeRepository) {
	t.Helper()
	safeOCITempRoot(t)
	source := t.TempDir()
	writeTestFile(t, filepath.Join(source, "registry.yaml"), []byte("components: []\n"))
	packaged, err := Package(context.Background(), PackageOptions{
		SourceDir: source, OutputDir: t.TempDir(), Registry: "ghcr.io", Repository: "nvidia/aicr/catalog",
		Tag: "v1", Annotations: annotations,
	})
	if err != nil {
		t.Fatalf("Package() error = %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(packaged.StorePath) })
	local, err := storeoci.NewFromFS(context.Background(), os.DirFS(packaged.StorePath))
	if err != nil {
		t.Fatalf("open packaged OCI layout: %v", err)
	}
	repository := &testRecipeRepository{
		target:       local,
		blobs:        map[digest.Digest][]byte{},
		fetchErrors:  make(map[digest.Digest][]error),
		fetchReaders: make(map[digest.Digest][]io.ReadCloser),
		fetchCalls:   make(map[digest.Digest]int),
	}
	staged, err := stageRecipeArtifactWithDependencies(context.Background(), RecipePullOptions{
		Repository: "oci://ghcr.io/nvidia/aicr/catalog", Selector: packaged.Digest, TempDir: t.TempDir(),
	}, testRecipePullDependencies(repository))
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	t.Cleanup(func() { _ = staged.Close() })
	return staged, repository
}

// addReferrer serves a referrer manifest with one layer holding content, as
// PushReferrer writes it, on a page of its own. It returns the bytes of the
// manifest and layer together.
func addReferrer(t *testing.T, repo *testRecipeRepository, subject ociv1.Descriptor, content []byte,
	edit func(*ociv1.Manifest)) int64 {

	t.Helper()
	layer := ociv1.Descriptor{MediaType: testBundleType, Digest: digest.FromBytes(content), Size: int64(len(content))}
	manifest := ociv1.Manifest{
		Versioned:    specs.Versioned{SchemaVersion: 2},
		MediaType:    ociv1.MediaTypeImageManifest,
		ArtifactType: testBundleType,
		Config:       ociv1.DescriptorEmptyJSON,
		Layers:       []ociv1.Descriptor{layer},
		Subject:      &subject,
	}
	if edit != nil {
		edit(&manifest)
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal referrer: %v", err)
	}
	desc := ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest, ArtifactType: testBundleType,
		Digest: digest.FromBytes(data), Size: int64(len(data))}
	repo.blobs[desc.Digest] = data
	repo.blobs[layer.Digest] = content
	repo.referrerPages = append(repo.referrerPages, []ociv1.Descriptor{desc})
	return desc.Size + layer.Size
}

func TestStagedRecipeArtifactAnnotations(t *testing.T) {
	want := map[string]string{"org.opencontainers.image.version": "v1.6.0", "aicr.run/catalog-aicr-versions": ">=1.6.0 <1.7.0"}
	staged, _ := stageAnnotatedCatalog(t, want)
	got := staged.Annotations()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("annotation %s = %q, want %q", k, got[k], v)
		}
	}
	got["org.opencontainers.image.version"] = "changed"
	if staged.Annotations()["org.opencontainers.image.version"] != "v1.6.0" {
		t.Error("Annotations returned the staged manifest's map, not a copy")
	}
}

func TestStagedRecipeArtifactReferrerLayers(t *testing.T) {
	staged, repo := stageAnnotatedCatalog(t, nil)
	subject := staged.Descriptor()
	addReferrer(t, repo, subject, []byte(`{"bundle": 2}`), nil)
	addReferrer(t, repo, subject, []byte(`{"bundle": 1}`), nil)

	got, err := staged.ReferrerLayers(context.Background(), testBundleType, 1<<20)
	if err != nil {
		t.Fatalf("ReferrerLayers: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("layers = %d, want 2", len(got))
	}
	first, second := digest.FromBytes([]byte(`{"bundle": 1}`)), digest.FromBytes([]byte(`{"bundle": 2}`))
	gotSet := map[digest.Digest]bool{digest.FromBytes(got[0]): true, digest.FromBytes(got[1]): true}
	if !reflect.DeepEqual(gotSet, map[digest.Digest]bool{first: true, second: true}) {
		t.Errorf("layers = %q, want both bundles", got)
	}
}

func TestStagedRecipeArtifactReferrerLayersNone(t *testing.T) {
	staged, _ := stageAnnotatedCatalog(t, nil)
	got, err := staged.ReferrerLayers(context.Background(), testBundleType, 1<<20)
	if err != nil || len(got) != 0 {
		t.Errorf("ReferrerLayers = %d layers, err %v; want none and no error", len(got), err)
	}
}

func TestStagedRecipeArtifactReferrerLayersRejects(t *testing.T) {
	other := ociv1.Descriptor{MediaType: ociv1.MediaTypeImageManifest, Digest: digest.FromString("other"), Size: 2}
	tests := []struct {
		name     string
		content  []byte
		edit     func(*ociv1.Manifest)
		corrupt  bool
		maxBytes int64
		wantMsg  string
	}{
		{name: "layer over the cap", content: bytes.Repeat([]byte("a"), 4096), maxBytes: 2048,
			wantMsg: "referrer layer"},
		{name: "referrer of another manifest", content: []byte(`{}`),
			edit: func(m *ociv1.Manifest) { m.Subject = &other }},
		{name: "two layers", content: []byte(`{}`),
			edit: func(m *ociv1.Manifest) { m.Layers = append(m.Layers, m.Layers[0]) }},
		{name: "layer of another type", content: []byte(`{}`),
			edit: func(m *ociv1.Manifest) { m.Layers[0].MediaType = "application/octet-stream" }},
		{name: "layer that does not match its digest", content: []byte(`{}`), corrupt: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged, repo := stageAnnotatedCatalog(t, nil)
			addReferrer(t, repo, staged.Descriptor(), tt.content, tt.edit)
			if tt.corrupt {
				repo.blobs[digest.FromBytes(tt.content)] = []byte(`{"tampered": true}`)
			}
			maxBytes := tt.maxBytes
			if maxBytes == 0 {
				maxBytes = 1 << 20
			}
			_, err := staged.ReferrerLayers(context.Background(), testBundleType, maxBytes)
			if err == nil {
				t.Fatal("a malformed referrer was accepted")
			}
			if !stderrors.Is(err, apperrors.New(apperrors.ErrCodeInvalidRequest, "")) {
				t.Errorf("error = %v, want an invalid-request refusal", err)
			}
			if !strings.Contains(err.Error(), tt.wantMsg) {
				t.Errorf("error = %v, want it to name %q", err, tt.wantMsg)
			}
		})
	}
}

func TestStagedRecipeArtifactReferrerLayersReadFailureIsUnavailable(t *testing.T) {
	staged, repo := stageAnnotatedCatalog(t, nil)
	content := []byte(`{"bundle": true}`)
	addReferrer(t, repo, staged.Descriptor(), content, nil)
	repo.fetchReaders[digest.FromBytes(content)] = []io.ReadCloser{
		io.NopCloser(iotest.ErrReader(stderrors.New("connection reset by peer"))),
	}
	_, err := staged.ReferrerLayers(context.Background(), testBundleType, 1<<20)
	errorstest.WantReportedCode(t, err, apperrors.ErrCodeUnavailable)
}

// The referrers an artifact lists are capped in number, before any content is
// read, and in the bytes of their manifests and layers together, before the
// content that would pass the cap is read. A listing at both caps is read in
// full.
func TestStagedRecipeArtifactReferrerLayersCaps(t *testing.T) {
	want := recipeReferrerLimits{maxCount: defaults.MaxOCIRecipeReferrers, maxBytes: defaults.MaxOCIRecipeReferrerBytes}
	if got := defaultRecipePullDependencies().referrerLimits; got != want {
		t.Fatalf("default referrer limits = %+v, want %+v", got, want)
	}

	tests := []struct {
		name     string
		maxCount int
		// slack is the byte cap less the referrers' manifests and layers.
		slack    int64
		wantCode apperrors.ErrorCode
		wantMsg  string
	}{
		{name: "at both caps", maxCount: 3},
		{name: "over the count cap", maxCount: 2, wantCode: apperrors.ErrCodeInvalidRequest,
			wantMsg: "has more than 2 referrers of type " + testBundleType},
		{name: "over the byte cap", maxCount: 3, slack: -1, wantCode: apperrors.ErrCodeInvalidRequest,
			wantMsg: "-byte total cap"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			staged, repo := stageAnnotatedCatalog(t, nil)
			if staged.referrerLimits != want {
				t.Fatalf("staged referrer limits = %+v, want %+v", staged.referrerLimits, want)
			}
			var total int64
			for i := range 3 {
				total += addReferrer(t, repo, staged.Descriptor(), []byte(fmt.Sprintf(`{"bundle": %d}`, i)), nil)
			}
			staged.referrerLimits = recipeReferrerLimits{maxCount: tt.maxCount, maxBytes: total + tt.slack}

			got, err := staged.ReferrerLayers(context.Background(), testBundleType, 1<<20)
			var read int64
			for d, data := range repo.blobs {
				if repo.fetchCalls[d] > 0 {
					read += int64(len(data))
				}
			}
			if tt.wantCode == "" {
				if err != nil || len(got) != 3 || read != total {
					t.Fatalf("ReferrerLayers = %d layers, %d bytes read, err %v; want all 3 and %d bytes",
						len(got), read, err, total)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			if got != nil {
				t.Errorf("ReferrerLayers returned %d layers with its error", len(got))
			}
			if tt.slack == 0 && read != 0 {
				t.Errorf("read %d referrer bytes, want none past a refused listing", read)
			}
			if read >= total || read > total+tt.slack {
				t.Errorf("read %d of %d referrer bytes, want the content past the %d-byte cap unread",
					read, total, total+tt.slack)
			}
		})
	}
}
