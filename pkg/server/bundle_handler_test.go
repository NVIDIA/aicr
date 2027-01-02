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

package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/result"
	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
	"aicr.run/pkg/recipe"
)

// fixtureBundleAttester returns fixed, non-nil bundle JSON from Attest so the
// bundler does not short-circuit attestBundle (a nil return skips embedding the
// binary attestation). It stands in for the real keyless/KMS attester the
// server builds under ?attest=true.
type fixtureBundleAttester struct {
	bundleJSON []byte
}

func (a *fixtureBundleAttester) Attest(_ context.Context, _ attestation.AttestSubject) ([]byte, error) {
	return a.bundleJSON, nil
}

func (a *fixtureBundleAttester) Identity() string { return "fixture" }

func (a *fixtureBundleAttester) HasRekorEntry() bool { return false }

var testBundleZipHeaders = []string{
	"Content-Disposition",
	"X-Bundle-Files",
	"X-Bundle-Size",
	"X-Bundle-Duration",
}

func newTestBundleHandler(t *testing.T) *bundleHandler {
	t.Helper()
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	// Tests default to allowVendorCharts=true so pre-existing coverage of the
	// vendor-charts path keeps running; the new "disabled" case gets its own
	// dedicated test with the flag off.
	return newBundleHandler(client, nil, nil, true)
}

// resolveEmbeddedBundleBody resolves a known-good embedded recipe and returns
// its wire-format JSON (the pkg/recipe.RecipeResult shape the bundle handler
// decodes), so attest tests can drive a real, successful bundle end-to-end.
func resolveEmbeddedBundleBody(t *testing.T) []byte {
	t.Helper()
	client, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
		aicr.WithVersion("v-test"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	rec, err := client.ResolveRecipe(t.Context(), aicr.RecipeRequest{
		Service:     "eks",
		Accelerator: "h100",
		OS:          "ubuntu",
		Intent:      "training",
	})
	if err != nil {
		t.Fatalf("ResolveRecipe: %v", err)
	}
	body, err := json.Marshal(rec.Resolved())
	if err != nil {
		t.Fatalf("marshal recipe: %v", err)
	}
	return body
}

func profileBundleBody(t *testing.T) []byte {
	t.Helper()
	result := &recipe.RecipeResult{
		APIVersion: recipe.RecipeProfileAPIVersion,
		Kind:       recipe.RecipeResultKind,
		Criteria: &recipe.Criteria{
			Service:     recipe.CriteriaServiceAKS,
			Accelerator: recipe.CriteriaAcceleratorH100,
			Intent:      recipe.CriteriaIntentTraining,
		},
		ComponentRefs: []recipe.ComponentRef{{
			Name:    "gpu-operator",
			Version: "v25.3.3",
			Type:    recipe.ComponentTypeHelm,
			Source:  "https://helm.ngc.nvidia.com/nvidia",
			Chart:   "gpu-operator",
			Overrides: map[string]any{
				"driver": map[string]any{"enabled": false},
			},
		}},
		DeploymentOrder: []string{"gpu-operator"},
	}
	result.Metadata.SelectedProfile = &recipe.SelectedProfile{
		Name:  "gpuStack",
		Value: "driver-installed",
		OwnedPaths: map[string][]string{
			"gpu-operator": {"driver.enabled", "enabled"},
		},
	}
	body, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("marshal profile recipe: %v", err)
	}
	return body
}

func TestDecodeBundleRecipeV2ContentType(t *testing.T) {
	body := profileBundleBody(t)
	tests := []struct {
		name        string
		contentType string
		wantErr     string
	}{
		{
			name:        "JSON parameter containing yaml remains JSON",
			contentType: "application/json; note=yaml",
		},
		{
			name:    "missing content type",
			wantErr: "Content-Type is required",
		},
		{
			name:        "unsupported content type",
			contentType: "text/plain",
			wantErr:     `unsupported Content-Type "text/plain"`,
		},
		{
			name:        "undeclared application YAML alias",
			contentType: "application/yaml",
			wantErr:     `unsupported Content-Type "application/yaml"`,
		},
		{
			name:        "undeclared text YAML alias",
			contentType: "text/yaml",
			wantErr:     `unsupported Content-Type "text/yaml"`,
		},
		{
			name:        "vendor JSON is not declared",
			contentType: "application/vnd.example+json",
			wantErr:     `unsupported Content-Type "application/vnd.example+json"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := decodeBundleRecipe(httptest.NewRecorder(), bytes.NewReader(body), tt.contentType)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("decodeBundleRecipe() error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("decodeBundleRecipe() error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestDecodeBundleRecipe_ScaleClosedFieldSet verifies a posted recipe carries
// only checks under validation.scale, on the default track that decodes
// leniently as well as the strict one.
func TestDecodeBundleRecipe_ScaleClosedFieldSet(t *testing.T) {
	for _, tt := range []struct {
		name    string
		scale   string
		wantErr string
	}{
		{"checks only", `{"checks":["alpha"]}`, ""},
		{"checks with a JSON-only escape", `{"checks":["al\/pha"]}`, ""},
		{"timeout", `{"checks":["alpha"],"timeout":"5m"}`, "timeout"},
		{"constraints", `{"checks":["alpha"],"constraints":[]}`, "constraints"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","criteria":{"service":"eks"},"componentRefs":[],"validation":{"scale":` + tt.scale + `}}`
			_, err := decodeBundleRecipe(httptest.NewRecorder(), strings.NewReader(body), "application/json")
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("decodeBundleRecipe() error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("decodeBundleRecipe() error = %v, want containing %q", err, tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeInvalidRequest)
		})
	}
}

func TestProfileAwareBundleEndpoints(t *testing.T) {
	h := newTestBundleHandler(t)
	post := func(t *testing.T, query string, body []byte) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/bundle"+query, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleBundles(w, req)
		return w
	}

	t.Run("accepts profile artifact", func(t *testing.T) {
		w := post(t, "", profileBundleBody(t))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
		if w.Header().Get("Content-Type") != "application/zip" {
			t.Fatalf("Content-Type = %q, want application/zip", w.Header().Get("Content-Type"))
		}
	})

	t.Run("accepts Release N target profile artifact", func(t *testing.T) {
		body := bytes.Replace(
			profileBundleBody(t),
			[]byte(recipe.RecipeProfileAPIVersion),
			[]byte(header.GroupVersionV1Beta2),
			1,
		)
		w := post(t, "", body)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("accepts legacy artifact", func(t *testing.T) {
		w := post(t, "", resolveEmbeddedBundleBody(t))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("strictly rejects unknown artifact field", func(t *testing.T) {
		body := profileBundleBody(t)
		body = bytes.Replace(body, []byte(`"componentRefs"`), []byte(`"profie":true,"componentRefs"`), 1)
		w := post(t, "", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("strictly rejects unknown excluded overlay field", func(t *testing.T) {
		body := profileBundleBody(t)
		body = bytes.Replace(
			body,
			[]byte(`"metadata":{`),
			[]byte(`"metadata":{"excludedOverlays":[{"name":"overlay-a","reasn":"constraint-failed"}],`),
			1,
		)
		w := post(t, "", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
		}
	})

	invalidMetadataItems := []struct {
		name        string
		fixtureBody func(*testing.T) []byte
		replacement string
	}{
		{
			name:        "v2 rejects incomplete profile metadata item",
			fixtureBody: profileBundleBody,
			replacement: `"metadata":{"excludedOverlays":[{"reason":"constraint-failed"}],`,
		},
		{
			name:        "v2 rejects null legacy excluded overlay",
			fixtureBody: resolveEmbeddedBundleBody,
			replacement: `"metadata":{"excludedOverlays":[null],`,
		},
	}
	for _, tt := range invalidMetadataItems {
		t.Run(tt.name, func(t *testing.T) {
			body := bytes.Replace(
				tt.fixtureBody(t),
				[]byte(`"metadata":{`),
				[]byte(tt.replacement),
				1,
			)
			w := post(t, "", body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
			}
		})
	}

	t.Run("rejects profile version without selection", func(t *testing.T) {
		var result recipe.RecipeResult
		if err := json.Unmarshal(profileBundleBody(t), &result); err != nil {
			t.Fatalf("decode fixture: %v", err)
		}
		result.Metadata.SelectedProfile = nil
		body, err := json.Marshal(result)
		if err != nil {
			t.Fatalf("marshal fixture: %v", err)
		}
		w := post(t, "", body)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
		}
	})

	t.Run("rejects unknown query parameter", func(t *testing.T) {
		w := post(t, "?profie=gpuStack%3Ddriver-installed", profileBundleBody(t))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
		}
	})

	for _, tt := range []struct {
		name  string
		query string
	}{
		{
			name:  "v2 rejects set override of profile-owned path",
			query: "?set=gpu-operator:driver.enabled=true",
		},
		{
			name:  "v2 rejects dynamic override of profile-owned path",
			query: "?dynamic=gpu-operator:driver.enabled",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := post(t, tt.query, profileBundleBody(t))
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body: %s", w.Code, w.Body.String())
			}
		})
	}
}

// TestBundleHandler_Attest pins the ?attest=true signing seam: a configured
// server signs via the injected attesterBuilder, an unconfigured server rejects
// the request with 400, and the default (no attest) path never touches signing.
func TestBundleHandler_Attest(t *testing.T) {
	const kmsKey = "awskms:///alias/aicr-signing"

	body := resolveEmbeddedBundleBody(t)

	newHandler := func(t *testing.T, signing *signingConfig, builder attesterBuilder) *bundleHandler {
		t.Helper()
		h := newTestBundleHandler(t)
		h.signing = signing
		if builder != nil {
			h.newAttester = builder
		}
		return h
	}

	post := func(h *bundleHandler, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleBundles(w, req)
		return w
	}

	t.Run("attest=true wires configured KMS signing", func(t *testing.T) {
		var called bool
		var gotOpts attestation.ResolveOptions
		h := newHandler(t,
			// binaryAttestation is required now that attest=true enables
			// Config.Attest(): bundler.New's fail-fast gate is satisfied by the
			// injected bytes (the startup-verified tool provenance).
			&signingConfig{
				enabled:           true,
				signingKey:        kmsKey,
				tlogUpload:        true,
				binaryAttestation: []byte("fixture-attestation"),
			},
			func(_ context.Context, opts attestation.ResolveOptions) (attestation.Attester, error) {
				called = true
				gotOpts = opts
				return attestation.NewNoOpAttester(), nil
			})

		w := post(h, "/v1/bundle?attest=true")

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusOK, w.Body.String())
		}
		if !called {
			t.Fatal("newAttester was not called for attest=true")
		}
		if !gotOpts.Attest {
			t.Error("ResolveOptions.Attest = false, want true")
		}
		if gotOpts.SigningKey != kmsKey {
			t.Errorf("ResolveOptions.SigningKey = %q, want %q", gotOpts.SigningKey, kmsKey)
		}
	})

	t.Run("attest=true fails 500 without leaking builder error", func(t *testing.T) {
		const secretErr = "super-secret-kms-internal-failure-detail"
		h := newHandler(t,
			&signingConfig{enabled: true, signingKey: kmsKey, tlogUpload: true},
			func(context.Context, attestation.ResolveOptions) (attestation.Attester, error) {
				return nil, aicrerrors.New(aicrerrors.ErrCodeInternal, secretErr)
			})

		w := post(h, "/v1/bundle?attest=true")

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
		if strings.Contains(w.Body.String(), secretErr) {
			t.Errorf("response leaked internal builder error: %s", w.Body.String())
		}
	})

	t.Run("attest=true fails 500 when identity token file is missing", func(t *testing.T) {
		// Use the DEFAULT newAttester (no injected builder) so the real
		// resolveOptions runs and fails reading the non-existent token file.
		h := newHandler(t, &signingConfig{
			enabled:           true,
			keyless:           true,
			fulcioURL:         "https://fulcio.example",
			identityTokenFile: filepath.Join(t.TempDir(), "does-not-exist.token"),
		}, nil)

		w := post(h, "/v1/bundle?attest=true")

		if w.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusInternalServerError, w.Body.String())
		}
	})

	t.Run("attest=notabool rejected with 400", func(t *testing.T) {
		h := newHandler(t,
			&signingConfig{enabled: true, signingKey: kmsKey, tlogUpload: true},
			nil)

		w := post(h, "/v1/bundle?attest=notabool")

		if w.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
		}
	})

	t.Run("attest=true rejected when not configured", func(t *testing.T) {
		cases := []struct {
			name    string
			signing *signingConfig
		}{
			{"nil signing", nil},
			{"disabled signing", &signingConfig{enabled: false, signingKey: kmsKey}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var called bool
				h := newHandler(t, tc.signing,
					func(context.Context, attestation.ResolveOptions) (attestation.Attester, error) {
						called = true
						return attestation.NewNoOpAttester(), nil
					})

				w := post(h, "/v1/bundle?attest=true")

				if w.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
				}
				if called {
					t.Error("newAttester was called despite signing being unconfigured")
				}
			})
		}
	})

	t.Run("attest absent leaves signing untouched", func(t *testing.T) {
		var called bool
		h := newHandler(t,
			&signingConfig{enabled: true, signingKey: kmsKey, tlogUpload: true},
			func(context.Context, attestation.ResolveOptions) (attestation.Attester, error) {
				called = true
				return attestation.NewNoOpAttester(), nil
			})

		w := post(h, "/v1/bundle")

		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusOK, w.Body.String())
		}
		if called {
			t.Error("newAttester was called for a request without attest=true")
		}
	})
}

// TestBundleHandler_AttestEmbedsBinaryAttestation is the end-to-end proof that
// server signing embeds the cached tool provenance: with signing enabled, a
// non-empty binaryAttestation, and a real (non-nil JSON) attester, the streamed
// bundle zip contains attestation/aicr-attestation.sigstore.json equal to the
// cached binary attestation bytes. The zip staging step re-verifies checksums
// (not Sigstore signatures), so a fixture attestation survives the stream path.
func TestBundleHandler_AttestEmbedsBinaryAttestation(t *testing.T) {
	const kmsKey = "awskms:///alias/aicr-signing"
	fixtureBinary := []byte(`{"pre-verified":"server-binary-attestation"}`)
	body := resolveEmbeddedBundleBody(t)

	h := newTestBundleHandler(t)
	h.signing = &signingConfig{
		enabled:           true,
		signingKey:        kmsKey,
		tlogUpload:        true,
		binaryAttestation: fixtureBinary,
	}
	// A non-nil bundle JSON is required so attestBundle does not short-circuit
	// before embedding the binary attestation.
	h.newAttester = func(context.Context, attestation.ResolveOptions) (attestation.Attester, error) {
		return &fixtureBundleAttester{bundleJSON: []byte(`{"bundle":true}`)}, nil
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/bundle?attest=true", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("open bundle zip: %v", err)
	}

	var got []byte
	for _, f := range zr.File {
		if f.Name != attestation.BinaryAttestationFile {
			continue
		}
		rc, openErr := f.Open()
		if openErr != nil {
			t.Fatalf("open %s in zip: %v", f.Name, openErr)
		}
		got, err = io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read %s in zip: %v", f.Name, err)
		}
		break
	}
	if got == nil {
		t.Fatalf("bundle zip missing %s", attestation.BinaryAttestationFile)
	}
	if !bytes.Equal(got, fixtureBinary) {
		t.Errorf("embedded binary attestation = %q, want %q", got, fixtureBinary)
	}
}

// TestBundleHandler_MethodGate verifies only POST is accepted.
func TestBundleHandler_MethodGate(t *testing.T) {
	t.Parallel()
	h := newTestBundleHandler(t)

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(method, "/v1/bundle", nil)
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)
			if w.Code != http.StatusMethodNotAllowed {
				t.Errorf("status = %d, want %d", w.Code, http.StatusMethodNotAllowed)
			}
			if allow := w.Header().Get("Allow"); allow != http.MethodPost {
				t.Errorf("Allow = %q, want %q", allow, http.MethodPost)
			}
		})
	}
}

// TestBundleHandler_PeermemGateUsesServingVersion pins the REST path that
// previously left the bundle config at "dev" and emitted the unpublished
// aicr-gate:dev image for the required peermem NicClusterPolicy gate.
func TestBundleHandler_PeermemGateUsesServingVersion(t *testing.T) {
	client, err := aicr.NewClient(
		aicr.WithRecipeSource(aicr.EmbeddedSource()),
		aicr.WithVersion("v1.5.0"),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	rec, err := client.ResolveRecipe(t.Context(), aicr.RecipeRequest{
		Service: "ocp",
		Intent:  "training",
	})
	if err != nil {
		t.Fatalf("ResolveRecipe: %v", err)
	}
	body, err := json.Marshal(rec.Resolved())
	if err != nil {
		t.Fatalf("marshal recipe: %v", err)
	}

	h := newBundleHandler(client, nil, nil, true)
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusOK, w.Body.String())
	}

	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("open bundle zip: %v", err)
	}
	var gate string
	for _, f := range zr.File {
		if !strings.Contains(f.Name, "network-operator-ocp-readiness") || !strings.HasSuffix(f.Name, "readiness.yaml") {
			continue
		}
		rc, openErr := f.Open()
		if openErr != nil {
			t.Fatalf("open %s: %v", f.Name, openErr)
		}
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			t.Fatalf("read %s: %v", f.Name, readErr)
		}
		gate = string(data)
		break
	}
	if gate == "" {
		t.Fatal("REST bundle omitted the required peermem readiness gate")
	}
	if !strings.Contains(gate, "ghcr.io/nvidia/aicr-gate:v1.5.0") {
		t.Errorf("REST gate image missing release tag:\n%s", gate)
	}
	if strings.Contains(gate, "ghcr.io/nvidia/aicr-gate:dev") {
		t.Errorf("REST gate image still uses unpublished :dev:\n%s", gate)
	}
}

// TestBundleHandler_EmptyComponentRefs verifies a recipe with no components is
// rejected with 400.
func TestBundleHandler_EmptyComponentRefs(t *testing.T) {
	t.Parallel()
	h := newTestBundleHandler(t)

	body := `{"apiVersion": "aicr.run/v1", "kind": "RecipeResult", "componentRefs": []}`
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
}

// TestBundleHandler_VendorChartsDisabled pins issue #2118: an aicrd instance
// that has NOT opted into vendor-charts (allowVendorCharts=false, the safe
// default) must reject vendor-charts=true with 400 BEFORE it decodes the
// body or reaches the vendoring code. The rejection is what prevents an
// untrusted caller from steering server-side helm pull at an internal URL.
func TestBundleHandler_VendorChartsDisabled(t *testing.T) {
	t.Parallel()
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	// allowVendorCharts=false — the default in Serve() unless the operator
	// sets AICR_ALLOW_VENDOR_CHARTS.
	h := newBundleHandler(client, nil, nil, false)

	// Body is deliberately garbage: the vendor-charts gate must fire on the
	// query string before the body decoder even runs, so a malformed body
	// must not change the response code.
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle?vendor-charts=true", strings.NewReader("not-json"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "vendor-charts is not enabled") {
		t.Errorf("body does not mention the gate: %s", w.Body.String())
	}
}

// TestBundleHandler_LegacyDeployerDeprecationHeaders pins the REST arm of the
// deployer:<key> deprecation: a request using the deprecated spelling carries
// a Link to the scoped register entry, a request without it carries nothing,
// and no Sunset is sent while no removal date is set. The body is garbage on
// purpose: the headers must not depend on the request succeeding.
func TestBundleHandler_LegacyDeployerDeprecationHeaders(t *testing.T) {
	t.Parallel()
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	h := newBundleHandler(client, nil, nil, false)

	for _, tt := range []struct {
		name     string
		target   string
		wantLink bool
	}{
		{"deprecated spelling", "/v1/bundle?deployer=argocd&set=deployer:project=gpu-infra", true},
		{"dedicated parameter", "/v1/bundle?deployer=argocd&argocd-project=gpu-infra", false},
		{"component override", "/v1/bundle?deployer=argocd&set=gpuoperator:driver.version=580", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader("not-json"))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			link := w.Header().Get("Link")
			if tt.wantLink {
				want := "<" + deprecation.DocsURL + "#argo-cd-options-as-deployer-value-overrides>; rel=\"deprecation\""
				if link != want {
					t.Errorf("Link = %q, want %q", link, want)
				}
			} else if link != "" {
				t.Errorf("Link = %q, want none", link)
			}
			if s := w.Header().Get("Sunset"); s != "" {
				t.Errorf("Sunset = %q, want none until a removal date is set", s)
			}
		})
	}
}

// TestBundleHandler_VendorChartsFalseAllowed verifies vendor-charts=false is
// always allowed regardless of the server opt-in — the gate only guards the
// egress-triggering true value.
func TestBundleHandler_VendorChartsFalseAllowed(t *testing.T) {
	t.Parallel()
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	h := newBundleHandler(client, nil, nil, false)

	// Empty componentRefs is rejected downstream — proves we got PAST the
	// vendor-charts gate rather than being short-circuited by it.
	body := `{"apiVersion": "aicr.run/v1", "kind": "RecipeResult", "componentRefs": []}`
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle?vendor-charts=false", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "vendor-charts is not enabled") {
		t.Errorf("vendor-charts gate fired on false; body: %s", w.Body.String())
	}
}

// TestBundleHandler_IncoherentComponentRef verifies the HTTP decode-to-bundle
// path rejects an incoherent ref with 400 rather than producing a mismatched
// bundle. A Helm component carrying a Kustomize tag (issue #1584) is answered
// by the Kustomize component check. A chart with no version pin gets past that
// check and is answered by the coherence check in recipe adoption.
func TestBundleHandler_IncoherentComponentRef(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		ref            string
		wantComponents bool // details.components is set only by the Kustomize component check
	}{
		{
			name:           "Helm ref with a Kustomize tag",
			ref:            `{"name": "gpu-operator", "type": "Helm", "version": "v1", "tag": "v2"}`,
			wantComponents: true,
		},
		{
			name: "external chart without a version",
			ref:  `{"name": "gpu-operator", "type": "Helm", "source": "https://helm.ngc.nvidia.com/nvidia"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newTestBundleHandler(t)
			body := `{"apiVersion": "aicr.run/v1", "kind": "RecipeResult", "componentRefs": [` + tt.ref + `]}`
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
			}
			var resp struct {
				Details map[string]any `json:"details"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal error response: %v (body: %s)", err, w.Body.String())
			}
			if _, got := resp.Details[keyComponents]; got != tt.wantComponents {
				t.Errorf("details.components present = %v, want %v. Body: %s", got, tt.wantComponents, w.Body.String())
			}
		})
	}
}

// TestBundleHandler_KustomizeComponents verifies POST /v1/bundle answers 400
// for a recipe that carries a Kustomize component, naming it, and does so
// before any bundle work. The local-directory cases use a directory that
// exists, so their 400 comes from the gate and not from a failed build. The
// gate reads the recipe as posted, so a component that is disabled or left out
// of the bundle is answered the same way. The embedded recipe is the control:
// it proves the gate leaves Helm and manifest-only recipes alone.
func TestBundleHandler_KustomizeComponents(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	for name, content := range map[string]string{
		"kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources:\n  - cm.yaml\n",
		"cm.yaml":            "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: example\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}
	localDir, err := json.Marshal(dir)
	if err != nil {
		t.Fatalf("marshal fixture path: %v", err)
	}

	const (
		head     = `{"apiVersion": "aicr.run/v1", "kind": "RecipeResult", "componentRefs": [`
		helmRef  = `{"name": "cert-manager", "namespace": "cert-manager", "type": "Helm", "source": "https://charts.jetstack.io", "chart": "cert-manager", "version": "v1.17.2"}`
		yamlBody = "apiVersion: aicr.run/v1\nkind: RecipeResult\ncomponentRefs:\n" +
			"  - name: my-app\n    type: Kustomize\n    source: https://github.com/example/my-app\n" +
			"    tag: v1.0.0\n    path: deploy/production\n"
	)
	tests := []struct {
		name        string
		contentType string
		body        string
		query       string
		want        []string // component names the response must list
	}{
		{
			name: "git source",
			body: head + `{"name": "my-app", "type": "Kustomize", "source": "https://github.com/example/my-app", "tag": "v1.0.0", "path": "deploy/production"}]}`,
			want: []string{"my-app"},
		},
		{
			name:        "yaml body",
			contentType: "application/x-yaml",
			body:        yamlBody,
			want:        []string{"my-app"},
		},
		{
			name: "local directory",
			body: head + `{"name": "my-app", "type": "Kustomize", "path": ` + string(localDir) + `}]}`,
			want: []string{"my-app"},
		},
		{
			name: "lowercase type",
			body: head + `{"name": "my-app", "type": "kustomize"}]}`,
			want: []string{"my-app"},
		},
		{
			name: "type without tag or path",
			body: head + `{"name": "my-app", "type": "Kustomize"}]}`,
			want: []string{"my-app"},
		},
		{
			name: "path without a type",
			body: head + `{"name": "my-app", "path": ` + string(localDir) + `}]}`,
			want: []string{"my-app"},
		},
		{
			name: "tag without a type",
			body: head + `{"name": "my-app", "source": "https://github.com/example/my-app", "tag": "v1.0.0"}]}`,
			want: []string{"my-app"},
		},
		{
			name: "Helm type with a path",
			body: head + `{"name": "my-app", "type": "Helm", "path": ` + string(localDir) + `}]}`,
			want: []string{"my-app"},
		},
		{
			name: "disabled component",
			body: head + helmRef + `, {"name": "my-app", "type": "Kustomize", "path": ` + string(localDir) +
				`, "overrides": {"enabled": false}}]}`,
			want: []string{"my-app"},
		},
		{
			name:  "component left out by bundlers",
			query: "?bundlers=cert-manager",
			body:  head + helmRef + `, {"name": "my-app", "type": "Kustomize", "path": ` + string(localDir) + `}]}`,
			want:  []string{"my-app"},
		},
		{
			name:  "component disabled with set",
			query: "?set=my-app:enabled=false",
			body:  head + helmRef + `, {"name": "my-app", "type": "Kustomize", "path": ` + string(localDir) + `}]}`,
			want:  []string{"my-app"},
		},
		{
			name:  "non-default deployer",
			query: "?deployer=argocd",
			body:  head + helmRef + `, {"name": "my-app", "type": "Kustomize", "path": ` + string(localDir) + `}]}`,
			want:  []string{"my-app"},
		},
		{
			name: "every Kustomize component is named",
			body: head + helmRef + `, {"name": "one", "type": "Kustomize", "path": "deploy"}` +
				`, {"name": "two", "source": "https://github.com/example/two", "tag": "v2", "path": "deploy"}]}`,
			want: []string{"one", "two"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h := newTestBundleHandler(t)
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle"+tt.query, strings.NewReader(tt.body))
			contentType := tt.contentType
			if contentType == "" {
				contentType = "application/json"
			}
			req.Header.Set("Content-Type", contentType)
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
			}
			var resp struct {
				Code      string `json:"code"`
				Message   string `json:"message"`
				Retryable *bool  `json:"retryable"`
				Details   struct {
					Components []string `json:"components"`
				} `json:"details"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal error response: %v (body: %s)", err, w.Body.String())
			}
			if resp.Code != string(aicrerrors.ErrCodeInvalidRequest) {
				t.Errorf("error code = %q, want %q", resp.Code, aicrerrors.ErrCodeInvalidRequest)
			}
			if resp.Retryable == nil || *resp.Retryable {
				t.Errorf("retryable = %v, want false: the same request fails the same way again", resp.Retryable)
			}
			if !strings.Contains(resp.Message, "aicr CLI") {
				t.Errorf("message %q does not point at the aicr CLI", resp.Message)
			}
			if strings.Join(resp.Details.Components, ",") != strings.Join(tt.want, ",") {
				t.Errorf("details.components = %v, want %v", resp.Details.Components, tt.want)
			}
		})
	}

	t.Run("recipe without a Kustomize component", func(t *testing.T) {
		t.Parallel()
		h := newTestBundleHandler(t)
		req := httptest.NewRequest(http.MethodPost, "/v1/bundle", bytes.NewReader(resolveEmbeddedBundleBody(t)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.HandleBundles(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
			t.Errorf("Content-Type = %q, want application/zip", ct)
		}
	})
}

// TestBundleHandler_LegacyRecipeHeaders pins what the BundleRecipeRequest
// schema still advertises after ADR-022 N+2 (#2417), and what it no longer
// does. The kind tolerance survives: kind may be absent or empty. The
// apiVersion tolerance did not -- absent and empty are now rejected alongside
// the alpha values, so those cases assert a 400 rather than being deleted.
// Keeping both halves in one table is the point: they were a single "legacy
// headers" tolerance and only one of them retired, which is exactly the kind
// of split a reader would otherwise get wrong. The legacy
// `kind: Recipe` this contract published through v0.18.0 is no longer
// accepted; see TestBundleHandler_RejectsLegacyRecipeKind. The canonical case is included deliberately as a
// control: it proves a 200 here means the body was accepted, not that the
// assertion is vacuous.
func TestBundleHandler_LegacyRecipeHeaders(t *testing.T) {
	t.Parallel()

	canonical := resolveEmbeddedBundleBody(t)

	// Fail closed if the fixture ever stops being the canonical shape: a
	// "legacy" case below must differ from the baseline to be meaningful.
	var fixture map[string]any
	if err := json.Unmarshal(canonical, &fixture); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	if got := fixture["kind"]; got != recipe.RecipeResultKind {
		t.Fatalf("fixture kind = %v, want %q", got, recipe.RecipeResultKind)
	}
	if got := fixture["apiVersion"]; got != recipe.RecipeResultAPIVersion {
		t.Fatalf("fixture apiVersion = %v, want %q", got, recipe.RecipeResultAPIVersion)
	}

	tests := []struct {
		name       string
		mutate     func(map[string]any)
		wantStatus int // zero means http.StatusOK
	}{
		{
			name:   "canonical headers (control)",
			mutate: func(map[string]any) {},
		},
		{
			name: "Release N target apiVersion",
			mutate: func(body map[string]any) {
				body["apiVersion"] = header.GroupVersionV1
			},
		},
		{
			name: "both headers absent",
			mutate: func(body map[string]any) {
				delete(body, "kind")
				delete(body, "apiVersion")
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "both headers empty-string",
			mutate: func(body map[string]any) {
				body["kind"] = ""
				body["apiVersion"] = ""
			},
			wantStatus: http.StatusBadRequest,
		},
		// The schema constrains apiVersion and kind independently — neither is
		// in a required[] and each admits its own empty value — and
		// pkg/recipe/loader.go tolerates each one missing on its own ("empty
		// kind allowed", "empty apiVersion allowed for backward compat" in
		// loader_test.go). Mutating both together would leave a paired check
		// ("either both canonical or both absent") passing every case above
		// while it broke the single-field forms below.
		{
			name: "kind absent, apiVersion canonical",
			mutate: func(body map[string]any) {
				delete(body, "kind")
			},
		},
		{
			name: "apiVersion absent, kind canonical",
			mutate: func(body map[string]any) {
				delete(body, "apiVersion")
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "kind empty, apiVersion canonical",
			mutate: func(body map[string]any) {
				body["kind"] = ""
			},
		},
		{
			name: "apiVersion empty, kind canonical",
			mutate: func(body map[string]any) {
				body["apiVersion"] = ""
			},
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var body map[string]any
			if err := json.Unmarshal(canonical, &body); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			tt.mutate(body)
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}

			h := newTestBundleHandler(t)
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", bytes.NewReader(encoded))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			want := tt.wantStatus
			if want == 0 {
				want = http.StatusOK
			}
			if w.Code != want {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, want, w.Body.String())
			}
			if want != http.StatusOK {
				// A retired header shape stops here; there is no emitted
				// artifact to round-trip.
				return
			}

			// Round-trip: the emitted artifact must carry the canonical kind
			// and load back through the CLI file loader, whatever legacy
			// header shape the body used. Before #1953 a legacy "Recipe" kind
			// was echoed into recipe.yaml, which the loader rejects.
			emitted := bundleRecipeYAML(t, w.Body.Bytes())
			var emittedHeader struct {
				Kind string `yaml:"kind"`
			}
			if err := yaml.Unmarshal(emitted, &emittedHeader); err != nil {
				t.Fatalf("unmarshal emitted recipe.yaml header: %v", err)
			}
			if emittedHeader.Kind != recipe.RecipeResultKind {
				t.Errorf("emitted recipe.yaml kind = %q, want %q", emittedHeader.Kind, recipe.RecipeResultKind)
			}

			// Named recipePath, not path: the file-level `path` import is used
			// by bundleRecipeYAML below.
			recipePath := filepath.Join(t.TempDir(), "recipe.yaml")
			if err := os.WriteFile(recipePath, emitted, 0o600); err != nil {
				t.Fatalf("write emitted recipe: %v", err)
			}
			if _, err := recipe.LoadFromFileWithProvider(
				t.Context(), recipePath, "", "v-test", nil,
			); err != nil {
				t.Errorf("emitted recipe.yaml is not reloadable: %v", err)
			}
		})
	}
}

// TestBundleHandler_UnsupportedRecipeKind pins the other half of the ingest
// kind contract: only the shapes BundleRecipeRequest advertises ("",
// RecipeResult, and the legacy Recipe) are accepted. An off-contract kind is
// rejected rather than echoed into an artifact the CLI file loader would then
// refuse to read back — matching the file loader and the strict /v1/bundle
// decode path. See issue #1953.
func TestBundleHandler_UnsupportedRecipeKind(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"RecipeMetadata", "Snapshot", "reciperesult"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()

			var body map[string]any
			if err := json.Unmarshal(resolveEmbeddedBundleBody(t), &body); err != nil {
				t.Fatalf("unmarshal fixture: %v", err)
			}
			body["kind"] = kind
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshal body: %v", err)
			}

			h := newTestBundleHandler(t)
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", bytes.NewReader(encoded))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d. Body: %s", w.Code, http.StatusBadRequest, w.Body.String())
			}
			// Assert the reason, not just the status: a 400 from an unrelated
			// decode change would otherwise keep this green for the wrong reason.
			var resp struct {
				Code    string `json:"code"`
				Message string `json:"message"`
				Details struct {
					Error string `json:"error"`
				} `json:"details"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal error response: %v (body: %s)", err, w.Body.String())
			}
			if resp.Code != string(aicrerrors.ErrCodeInvalidRequest) {
				t.Errorf("error code = %q, want %q", resp.Code, aicrerrors.ErrCodeInvalidRequest)
			}
			// The cause lands in details.error, which is where WriteErrorFromErr
			// puts it for 4xx (see the HTTP server rules in AGENTS.md). What
			// matters is that the client is told which kind was rejected rather
			// than being handed a field-name decode error.
			if !strings.Contains(resp.Details.Error, kind) {
				t.Errorf("error detail %q does not name the rejected kind %q",
					resp.Details.Error, kind)
			}
			if !strings.Contains(resp.Details.Error, string(recipe.RecipeResultKind)) {
				t.Errorf("error detail %q does not name the expected kind %q",
					resp.Details.Error, recipe.RecipeResultKind)
			}
		})
	}
}

// bundleRecipeYAML returns the bundle's recipe.yaml from an in-memory bundle
// zip response, failing the test when the archive does not contain one.
func bundleRecipeYAML(t *testing.T, archive []byte) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatalf("open bundle zip: %v", err)
	}
	for _, f := range zr.File {
		if path.Base(f.Name) != "recipe.yaml" {
			continue
		}
		rc, openErr := f.Open()
		if openErr != nil {
			t.Fatalf("open %s in zip: %v", f.Name, openErr)
		}
		data, readErr := io.ReadAll(rc)
		_ = rc.Close()
		if readErr != nil {
			t.Fatalf("read %s in zip: %v", f.Name, readErr)
		}
		return data
	}
	t.Fatal("bundle zip contains no recipe.yaml")
	return nil
}

func TestBundleHandler_StreamZipFailureBeforeCommit(t *testing.T) {
	tests := []struct {
		name       string
		streamErr  error
		wantStatus int
		wantCode   aicrerrors.ErrorCode
	}{
		{
			name:       "integrity failure becomes internal",
			streamErr:  aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "private bundle path is unmanaged"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   aicrerrors.ErrCodeInternal,
		},
		{
			name:       "internal failure remains internal",
			streamErr:  aicrerrors.New(aicrerrors.ErrCodeInternal, "private archive implementation failure"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   aicrerrors.ErrCodeInternal,
		},
		{
			name:       "timeout remains timeout",
			streamErr:  aicrerrors.New(aicrerrors.ErrCodeTimeout, "private archive deadline detail"),
			wantStatus: http.StatusGatewayTimeout,
			wantCode:   aicrerrors.ErrCodeTimeout,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &bundleHandler{
				streamZip: func(_ context.Context, w http.ResponseWriter, _ string, _ *result.Output) error {
					w.Header().Set("Content-Type", "application/zip")
					w.Header().Set("Content-Disposition", "attachment; filename=private.zip")
					w.Header().Set("X-Bundle-Files", "99")
					w.Header().Set("X-Bundle-Size", "999")
					w.Header().Set("X-Bundle-Duration", "private-duration")
					return tt.streamErr
				},
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", nil)
			recorder := httptest.NewRecorder()
			h.writeZipResponse(req.Context(), recorder, req, "unused", &result.Output{})

			if recorder.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", recorder.Code, tt.wantStatus)
			}
			if contentType := recorder.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "application/json") {
				t.Errorf("Content-Type = %q, want application/json", contentType)
			}
			for _, header := range testBundleZipHeaders {
				if value := recorder.Header().Get(header); value != "" {
					t.Errorf("header %s = %q, want empty", header, value)
				}
			}
			if strings.Contains(recorder.Body.String(), "private") {
				t.Fatalf("response leaked private archive error: %s", recorder.Body.String())
			}
			var response errorResponse
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatalf("json.Unmarshal() error = %v", err)
			}
			if response.Code != string(tt.wantCode) {
				t.Errorf("error code = %q, want %q", response.Code, tt.wantCode)
			}
		})
	}
}

func TestBundleHandler_StreamZipFailureAfterCommit(t *testing.T) {
	h := &bundleHandler{
		streamZip: func(_ context.Context, w http.ResponseWriter, _ string, _ *result.Output) error {
			w.Header().Set("Content-Type", "application/zip")
			if _, err := w.Write([]byte("partial zip")); err != nil {
				return err
			}
			return aicrerrors.New(aicrerrors.ErrCodeInternal, "private archive failure")
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle", nil)
	recorder := httptest.NewRecorder()
	h.writeZipResponse(req.Context(), recorder, req, "unused", &result.Output{})

	if recorder.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", recorder.Code, http.StatusOK)
	}
	if got, want := recorder.Body.String(), "partial zip"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
	if contentType := recorder.Header().Get("Content-Type"); contentType != "application/zip" {
		t.Errorf("Content-Type = %q, want application/zip", contentType)
	}
}

// TestBundleHandler_RejectsLegacyRecipeKind pins a deliberate contract removal.
//
// Before #2112 collapsed the two REST families into one, /v1/bundle normalized
// `kind: Recipe` — the value this contract published through v0.18.0 — into
// RecipeResult on ingest, while /v2/bundle decoded strictly and rejected it.
// The collapse keeps the strict contract, so that tolerance is gone.
//
// This is a breaking change to an accepted input, made deliberately while the
// REST API had no consumers. It is asserted rather than merely dropped so the
// removal is a pinned decision and not an accident of the refactor: silently
// losing the old test would leave nothing describing what the endpoint does
// with a legacy body.
func TestBundleHandler_RejectsLegacyRecipeKind(t *testing.T) {
	t.Parallel()

	canonical := resolveEmbeddedBundleBody(t)
	var body map[string]any
	if err := json.Unmarshal(canonical, &body); err != nil {
		t.Fatalf("unmarshal fixture: %v", err)
	}
	body["kind"] = string(header.KindRecipe)

	mutated, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}

	h := newTestBundleHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle", bytes.NewReader(mutated))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.HandleBundles(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want %d for kind %q. Body: %s",
			rec.Code, http.StatusBadRequest, header.KindRecipe, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), string(recipe.RecipeResultKind)) {
		t.Errorf("rejection does not name the expected kind; body: %s", rec.Body.String())
	}
}

// TestBundleHandler_SplitReturnsSetZip exercises ?split=true through the
// strict query gate and the handler: the response is a zip rooted at the
// bundle set, with split.yaml and class directories and no root deploy.sh.
func TestBundleHandler_SplitReturnsSetZip(t *testing.T) {
	h := newTestBundleHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle?split=true", bytes.NewReader(resolveEmbeddedBundleBody(t)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/zip" {
		t.Fatalf("Content-Type = %q, want application/zip", ct)
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("open bundle zip: %v", err)
	}
	names := make(map[string]bool, len(zr.File))
	hasCore, hasOps := false, false
	for _, f := range zr.File {
		names[f.Name] = true
		hasCore = hasCore || strings.HasPrefix(f.Name, "core/")
		hasOps = hasOps || strings.HasPrefix(f.Name, "ops/")
	}
	for _, want := range []string{"split.yaml", "recipe.yaml", "checksums.txt"} {
		if !names[want] {
			t.Errorf("zip lacks %s at the set root", want)
		}
	}
	if !hasCore || !hasOps {
		t.Errorf("zip lacks class directories: core=%v ops=%v", hasCore, hasOps)
	}
	if names["deploy.sh"] {
		t.Errorf("zip has a root deploy.sh; a set has one per class")
	}
}

// TestBundleHandler_CatalogMismatchDeprecationHeaders pins the REST arm of the
// catalog identity check: a recipe that records another catalog still gets
// its bundle, with a Link to the register entry. A recipe from the embedded
// catalog of another release is not announced.
func TestBundleHandler_CatalogMismatchDeprecationHeaders(t *testing.T) {
	client, err := aicr.NewClient(aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	h := newBundleHandler(client, nil, nil, false)

	for _, tt := range []struct {
		name     string
		edit     func(metadata map[string]any)
		wantLink bool
	}{
		{"recorded catalog is the server's", func(map[string]any) {}, false},
		{"embedded catalog of another release", func(metadata map[string]any) {
			metadata["catalog"].(map[string]any)["digest"] = "sha256:" + strings.Repeat("0", 64)
		}, false},
		{"recipe resolved with a --data directory", func(metadata map[string]any) {
			metadata["catalog"].(map[string]any)["mode"] = recipe.CatalogModeLayered
		}, true},
		{"no recorded catalog", func(metadata map[string]any) { delete(metadata, "catalog") }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			if err := json.Unmarshal(resolveEmbeddedBundleBody(t), &body); err != nil {
				t.Fatal(err)
			}
			metadata, ok := body["metadata"].(map[string]any)
			if _, recorded := metadata["catalog"].(map[string]any); !ok || !recorded {
				t.Fatal("resolved recipe carries no metadata.catalog")
			}
			tt.edit(metadata)
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", bytes.NewReader(encoded))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 through v1.x; body: %s", w.Code, w.Body.String())
			}
			want := ""
			if tt.wantLink {
				want = "<" + deprecation.DocsURL + "#recipes-loaded-against-a-different-catalog>; rel=\"deprecation\""
			}
			if link := w.Header().Get("Link"); link != want {
				t.Errorf("Link = %q, want %q", link, want)
			}
		})
	}
}

// A recipe posted to /v1/bundle that an earlier release wrote is announced
// with the deprecation link, whichever earlier spelling it carries. The
// header is set before the recipe is checked further, so the client learns of
// the replacement even when the request is then rejected.
func TestBundleHandler_EarlierReleaseRecipe(t *testing.T) {
	h := newTestBundleHandler(t)
	wantLink := "<" + deprecation.DocsURL + "#earlier-vera-rubin-accelerator-value>; rel=\"deprecation\""

	for _, tt := range []struct {
		name     string
		body     string
		wantLink bool
	}{
		{
			name:     "earlier accelerator value",
			body:     `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","criteria":{"service":"rke2","accelerator":"vr200"},"componentRefs":[]}`,
			wantLink: true,
		},
		{
			name: "earlier benchmark profile only",
			body: `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","criteria":{"service":"rke2","accelerator":"vera-rubin-nvl72"},` +
				`"validation":{"performance":{"constraints":[{"name":"nccl-benchmark-profile","value":"vr200/rke2"}]}},"componentRefs":[]}`,
			wantLink: true,
		},
		{
			name: "current spellings",
			body: `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","criteria":{"service":"rke2","accelerator":"vera-rubin-nvl72"},` +
				`"validation":{"performance":{"constraints":[{"name":"nccl-benchmark-profile","value":"vera-rubin-nvl72/rke2"}]}},"componentRefs":[]}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			link := w.Header().Get("Link")
			if tt.wantLink && link != wantLink {
				t.Errorf("Link = %q, want %q (status %d, body %s)", link, wantLink, w.Code, w.Body.String())
			}
			if !tt.wantLink && link != "" {
				t.Errorf("Link = %q, want none for current spellings", link)
			}
		})
	}
}

// A set parameter that gives the tuning accelerator in its earlier spelling
// is announced with the deprecation link, like its CLI equivalent. Other
// overrides, and the current spelling, are not.
func TestBundleHandler_EarlierTunedOverride(t *testing.T) {
	h := newTestBundleHandler(t)
	wantLink := "<" + deprecation.DocsURL + "#earlier-vera-rubin-accelerator-value>; rel=\"deprecation\""

	for _, tt := range []struct {
		name     string
		target   string
		wantLink bool
	}{
		{"earlier spelling", "/v1/bundle?set=nodewrightcustomizations:accelerator=vr200", true},
		{"earlier spelling, component name", "/v1/bundle?set=nodewright-customizations:accelerator=vr200", true},
		{"earlier spelling, another registered alias", "/v1/bundle?set=skyhookcustomizations:accelerator=vr200", true},
		{"current spelling", "/v1/bundle?set=nodewrightcustomizations:accelerator=vera-rubin-nvl72", false},
		{"another override of the component", "/v1/bundle?set=nodewrightcustomizations:service=rke2", false},
		{"the same key on another component", "/v1/bundle?set=gpuoperator:accelerator=vr200", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader("not-json"))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			link := w.Header().Get("Link")
			if tt.wantLink && link != wantLink {
				t.Errorf("Link = %q, want %q (status %d)", link, wantLink, w.Code)
			}
			if !tt.wantLink && link != "" {
				t.Errorf("Link = %q, want none", link)
			}
		})
	}
}

// A request can owe the same notice twice, for the recipe it posts and for a
// set override. The response carries the link once.
func TestBundleHandler_EarlierRecipeAndOverrideLinkOnce(t *testing.T) {
	h := newTestBundleHandler(t)
	body := `{"kind":"RecipeResult","apiVersion":"aicr.run/v1","criteria":{"service":"rke2","accelerator":"vr200"},"componentRefs":[]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle?set=nodewrightcustomizations:accelerator=vr200", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.HandleBundles(w, req)

	links := w.Header().Values("Link")
	if len(links) != 1 {
		t.Errorf("Link headers = %q, want exactly one", links)
	}
}

// TestBundleHandler_ExtraDocument checks that an aicr.run/v1 recipe with a
// second document still gets its bundle, with the deprecation link on the
// response.
func TestBundleHandler_ExtraDocument(t *testing.T) {
	h := newTestBundleHandler(t)
	wantLink := "<" + deprecation.DocsURL + "#recipes-with-more-than-one-document>; rel=\"deprecation\""
	posted := string(resolveEmbeddedBundleBody(t))

	for _, tt := range []struct{ name, contentType, body string }{
		{"JSON", "application/json", posted + `{"componentRefs":[]}`},
		{"YAML", "application/x-yaml", "# recipe\n" + posted + "\n---\ncomponentRefs: []\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/bundle", strings.NewReader(tt.body))
			req.Header.Set("Content-Type", tt.contentType)
			w := httptest.NewRecorder()
			h.HandleBundles(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
			}
			if link := w.Header().Get("Link"); link != wantLink {
				t.Errorf("Link = %q, want %q", link, wantLink)
			}
		})
	}
}
