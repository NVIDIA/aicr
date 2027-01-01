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
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/cli"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
)

// serverCatalog is a small standalone catalog with one selectable recipe and
// values that differ from the embedded catalog.
func serverCatalog() map[string][]byte {
	return map[string][]byte{
		"registry.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents:\n" +
			"  - name: custom\n    displayName: Custom\n    class: ops\n    helm:\n      defaultRepository: https://example.invalid/charts\n" +
			"      defaultChart: custom\n      defaultVersion: 1.2.3\n"),
		"overlays/base.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: base\nspec:\n" +
			"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: components/custom/values.yaml\n"),
		"overlays/eks.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: site-eks\n" +
			"spec:\n  base: base\n  criteria:\n    service: eks\n"),
		"components/custom/values.yaml": []byte("siteMarker: external\n"),
	}
}

// captureOnEveryHost makes an external-only --data directory capturable on
// a case-insensitive host filesystem, as it is on Linux.
func captureOnEveryHost(t *testing.T) {
	t.Helper()
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return false }))
}

// clearAllowListEnv unsets the allowlist variables newCatalogClient reads, so
// an allowlist exported on the host does not change what a test resolves.
func clearAllowListEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{recipe.EnvAllowedAccelerators, recipe.EnvAllowedServices,
		recipe.EnvAllowedIntents, recipe.EnvAllowedOSTypes} {
		t.Setenv(name, "")
	}
}

func TestCatalogSelectionFromEnv(t *testing.T) {
	tests := []struct {
		name         string
		dataDir      string
		externalOnly string
		want         catalogSelection
		wantErr      bool
	}{
		{name: "embedded"},
		{name: "layered", dataDir: "/catalog", want: catalogSelection{dataDir: "/catalog"}},
		{name: "standalone", dataDir: "/catalog", externalOnly: "true", want: catalogSelection{dataDir: "/catalog", externalOnly: true}},
		{name: "external-only off", dataDir: "/catalog", externalOnly: "false", want: catalogSelection{dataDir: "/catalog"}},
		{name: "external-only without a directory", externalOnly: "1", wantErr: true},
		{name: "external-only that does not parse", dataDir: "/catalog", externalOnly: "yes", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(defaults.EnvServerDataDir, tt.dataDir)
			t.Setenv(defaults.EnvServerExternalOnly, tt.externalOnly)
			got, err := catalogSelectionFromEnv()
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("catalogSelectionFromEnv() = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

// The server refuses to start on a catalog that lacks a file its recipes
// read, and names the file.
func TestNewCatalogClientRefusesMissingFile(t *testing.T) {
	clearAllowListEnv(t)
	captureOnEveryHost(t)
	standalone := serverCatalog()
	delete(standalone, "components/custom/values.yaml")
	// Layered on the embedded catalog, a site overlay reads the missing file.
	layered := map[string][]byte{
		"registry.yaml": standalone["registry.yaml"],
		"overlays/site.yaml": []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: site\n" +
			"spec:\n  base: base\n  criteria:\n    service: eks\n    intent: inference\n" +
			"  componentRefs:\n    - name: custom\n      type: helm\n      valuesFile: components/custom/values.yaml\n"),
	}
	for externalOnly, files := range map[bool]map[string][]byte{false: layered, true: standalone} {
		sel := catalogSelection{dataDir: providertest.WriteDir(t, files), externalOnly: externalOnly}
		client, _, err := newCatalogClient(t.Context(), sel, version)
		if client != nil {
			t.Errorf("externalOnly=%v: newCatalogClient() returned a client with the error", externalOnly)
			_ = client.Close()
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if err == nil || !strings.Contains(err.Error(), `"components/custom/values.yaml"`) {
			t.Errorf("externalOnly=%v: newCatalogClient() = %v, want it to name the missing values file", externalOnly, err)
		}
	}
}

// standaloneFixtureDir is the standalone catalog the #3921 acceptance tests
// share, maintained outside recipes/.
func standaloneFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", "..", "tests", "fixtures", "standalone-catalog"))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// The server refuses to start on the standalone fixture without the manifest
// its recipe reads, and names the file.
func TestNewCatalogClientRefusesFixtureWithoutItsManifest(t *testing.T) {
	clearAllowListEnv(t)
	captureOnEveryHost(t)
	const manifest = "components/site-operator/manifests/fixture-rdma-net.yaml"
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(standaloneFixtureDir(t))); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(manifest))); err != nil {
		t.Fatal(err)
	}
	client, _, err := newCatalogClient(t.Context(), catalogSelection{dataDir: dir, externalOnly: true}, version)
	if client != nil {
		t.Error("newCatalogClient() returned a client with the error")
		_ = client.Close()
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if err == nil || !strings.Contains(err.Error(), manifest) {
		t.Errorf("newCatalogClient() = %v, want it to name %s", err, manifest)
	}
}

// cliRecipeJSON runs `aicr recipe` with the catalog flags sel stands for and
// returns the recipe it writes as JSON.
func cliRecipeJSON(t *testing.T, sel catalogSelection, intent string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "recipe.json")
	args := []string{"aicr", "recipe", "--service", "eks", "--format", "json", "--output", out}
	if sel.dataDir != "" {
		args = append(args, "--data", sel.dataDir)
	}
	if sel.externalOnly {
		args = append(args, "--external-only")
	}
	if intent != "" {
		args = append(args, "--intent", intent)
	}
	if err := cli.RootCommand().Run(t.Context(), args); err != nil {
		t.Fatalf("aicr %s: %v", strings.Join(args[1:], " "), err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A server over an external catalog returns the recipe the CLI resolves from
// the same --data and --external-only, and every response names the catalog.
func TestServerServesSelectedCatalog(t *testing.T) {
	clearAllowListEnv(t)
	captureOnEveryHost(t)
	dir := providertest.WriteDir(t, serverCatalog())
	layer := providertest.WriteDir(t, map[string][]byte{"registry.yaml": serverCatalog()["registry.yaml"]})
	fixture := standaloneFixtureDir(t)
	tests := []struct {
		name   string
		sel    catalogSelection
		mode   string
		intent string
	}{
		{"embedded", catalogSelection{}, recipe.CatalogModeEmbedded, ""},
		{"layered", catalogSelection{dataDir: layer}, recipe.CatalogModeLayered, ""},
		{"standalone", catalogSelection{dataDir: dir, externalOnly: true}, recipe.CatalogModeStandalone, ""},
		{"standalone fixture", catalogSelection{dataDir: fixture, externalOnly: true},
			recipe.CatalogModeStandalone, "training"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, identity, err := newCatalogClient(t.Context(), tt.sel, version)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = client.Close() })
			if identity == nil || identity.Mode != tt.mode {
				t.Fatalf("identity = %+v, want mode %s", identity, tt.mode)
			}

			routes := withCatalogHeaders(newRoutes(newRecipeHandler(client, nil), nil), identity)
			w := httptest.NewRecorder()
			target := "/v1/recipe?service=eks"
			if tt.intent != "" {
				target += "&intent=" + tt.intent
			}
			routes["/v1/recipe"](w, httptest.NewRequest(http.MethodGet, target, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("GET /v1/recipe = %d: %s", w.Code, w.Body.String())
			}
			if got := w.Header().Get(headerCatalogMode); got != identity.Mode {
				t.Errorf("%s = %q, want %q", headerCatalogMode, got, identity.Mode)
			}
			if got := w.Header().Get(headerCatalogDigest); got != identity.Digest {
				t.Errorf("%s = %q, want %q", headerCatalogDigest, got, identity.Digest)
			}

			var served, resolved map[string]any
			if err = json.Unmarshal(w.Body.Bytes(), &served); err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(cliRecipeJSON(t, tt.sel, tt.intent), &resolved); err != nil {
				t.Fatal(err)
			}
			servedMeta, _ := served["metadata"].(map[string]any)
			resolvedMeta, _ := resolved["metadata"].(map[string]any)
			for _, meta := range []map[string]any{servedMeta, resolvedMeta} {
				delete(meta, "generatedAt")
			}
			servedJSON, _ := json.Marshal(served)
			resolvedJSON, _ := json.Marshal(resolved)
			if string(servedJSON) != string(resolvedJSON) {
				t.Errorf("served recipe differs from the CLI's:\nserved:   %s\nresolved: %s", servedJSON, resolvedJSON)
			}
			catalog, _ := servedMeta["catalog"].(map[string]any)
			if catalog["mode"] != identity.Mode || catalog["digest"] != identity.Digest {
				t.Errorf("metadata.catalog = %v, want the headers' identity %+v", catalog, identity)
			}
		})
	}
}

// TestServerRefusesToBundleCatalogCredential checks that POST /v1/bundle
// refuses a catalog with a credential in a URL of a component the recipe does
// not use, that the log names the field before any request, that neither the
// response nor the log shows the credential, and that the same server still
// resolves recipes.
func TestServerRefusesToBundleCatalogCredential(t *testing.T) {
	const field = `helm.defaultRepository of component "custom" in "registry.yaml"`
	clearAllowListEnv(t)
	logs := loggingtest.CaptureJSON(t, slog.LevelDebug)
	registry := strings.Replace(string(serverCatalog()["registry.yaml"]),
		"https://", "https://zuser:ZFAKESECRET@", 1)
	dir := providertest.WriteDir(t, map[string][]byte{"registry.yaml": []byte(registry)})
	client, _, err := newCatalogClient(t.Context(), catalogSelection{dataDir: dir}, version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	record := loggingtest.FindRecord(t, logs.Bytes(), "no bundle can be made from this catalog")
	if named, _ := record["error"].(string); !strings.Contains(named, field) {
		t.Errorf("the startup warning is %q, want it to name %s", named, field)
	}
	routes := newRoutes(newRecipeHandler(client, nil), newBundleHandler(client, nil, nil, false))

	resolved := httptest.NewRecorder()
	routes["/v1/recipe"](resolved, httptest.NewRequest(http.MethodGet, "/v1/recipe?service=eks", nil))
	if resolved.Code != http.StatusOK {
		t.Fatalf("GET /v1/recipe = %d: %s", resolved.Code, resolved.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/bundle", resolved.Body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	routes["/v1/bundle"](w, req)
	var got struct{ Code, Message string }
	if err = json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("POST /v1/bundle = %d, body is not an error response: %v", w.Code, err)
	}
	if w.Code != http.StatusBadRequest || got.Code != string(errors.ErrCodeInvalidRequest) ||
		!strings.Contains(got.Message, field) {

		t.Errorf("POST /v1/bundle = %d %+v, want a 400 that names the file and the component", w.Code, got)
	}
	if shown := w.Body.String() + logs.String(); strings.Contains(shown, "ZFAKE") || strings.Contains(shown, "zuser") {
		t.Errorf("the response or the log holds the credential: %s", shown)
	}
}

func TestWithCatalogHeadersWithoutIdentity(t *testing.T) {
	called := false
	routes := map[string]http.HandlerFunc{"/v1/recipe": func(http.ResponseWriter, *http.Request) { called = true }}
	got := withCatalogHeaders(routes, nil)
	w := httptest.NewRecorder()
	got["/v1/recipe"](w, httptest.NewRequest(http.MethodGet, "/v1/recipe", nil))
	if !called {
		t.Error("handler was not called")
	}
	if w.Header().Get(headerCatalogMode) != "" || w.Header().Get(headerCatalogDigest) != "" {
		t.Errorf("headers = %v, want no catalog headers", w.Header())
	}
}

// The identity headers ride on every response a route handler writes,
// errors included, not only on a served recipe.
func TestWithCatalogHeadersOnEveryRouteAndStatus(t *testing.T) {
	clearAllowListEnv(t)
	client, identity, err := newCatalogClient(t.Context(), catalogSelection{}, version)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	routes := withCatalogHeaders(newRoutes(newRecipeHandler(client, nil), nil), identity)
	for _, tt := range []struct {
		route, target string
		wantCode      int
	}{
		{"/v1/query", "/v1/query?service=eks&selector=components", http.StatusOK},
		{"/v1/recipe", "/v1/recipe?service=not-a-service", http.StatusBadRequest},
		{"/v1/query", "/v1/query?service=not-a-service&selector=components", http.StatusBadRequest},
	} {
		w := httptest.NewRecorder()
		routes[tt.route](w, httptest.NewRequest(http.MethodGet, tt.target, nil))
		if w.Code != tt.wantCode {
			t.Fatalf("GET %s = %d, want %d: %s", tt.target, w.Code, tt.wantCode, w.Body.String())
		}
		sent := w.Result().Header
		if sent.Get(headerCatalogMode) != identity.Mode || sent.Get(headerCatalogDigest) != identity.Digest {
			t.Errorf("GET %s sent headers = %v, want the catalog identity %+v", tt.target, sent, identity)
		}
	}
}

// A directory the capture refuses would be read live, so the server could
// serve bytes the startup check never saw. It refuses to start instead.
func TestNewCatalogClientRequiresCapture(t *testing.T) {
	clearAllowListEnv(t)
	t.Cleanup(recipe.SetCaseInsensitiveDirectoryForTesting(func(string) bool { return true }))
	sel := catalogSelection{dataDir: providertest.WriteDir(t, serverCatalog()), externalOnly: true}
	client, identity, err := newCatalogClient(t.Context(), sel, version)
	if client != nil {
		t.Errorf("newCatalogClient() returned a client with identity %+v, want an error", identity)
		_ = client.Close()
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	for _, want := range []string{"case-insensitive", "directory of regular files"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("newCatalogClient() = %v, want it to say %q", err, want)
		}
	}
}

// A catalog the server may not read names the permission fix, not the
// catalog's contents.
func TestNewCatalogClientNamesUnreadableCatalog(t *testing.T) {
	clearAllowListEnv(t)
	captureOnEveryHost(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads files regardless of mode")
	}
	dir := providertest.WriteDir(t, serverCatalog())
	unreadable := filepath.Join(dir, "unreferenced.txt")
	if err := os.WriteFile(unreadable, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
	client, _, err := newCatalogClient(t.Context(), catalogSelection{dataDir: dir, externalOnly: true}, version)
	if client != nil {
		t.Error("newCatalogClient() returned a client, want an error")
		_ = client.Close()
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	if err == nil || !strings.Contains(err.Error(), "or remove a file that must stay private") {
		t.Errorf("newCatalogClient() = %v, want it to name the permission fix", err)
	}
}

// An allowlist names values of the served catalog, not only the built-in
// criteria, so a server can be restricted to the service its catalog adds.
func TestNewCatalogClientParsesAllowListsAgainstTheCatalog(t *testing.T) {
	clearAllowListEnv(t)
	captureOnEveryHost(t)
	files := serverCatalog()
	files["overlays/sample.yaml"] = []byte("apiVersion: aicr.run/v1beta1\nkind: RecipeMetadata\nmetadata:\n  name: site-sample\n" +
		"spec:\n  base: base\n  criteria:\n    service: sample-service\n")
	sel := catalogSelection{dataDir: providertest.WriteDir(t, files), externalOnly: true}
	// make test sets AICR_CRITERIA_STRICT=1, which admits only the built-in
	// criteria values; this catalog defines its own service.
	t.Setenv("AICR_CRITERIA_STRICT", "")

	t.Setenv(recipe.EnvAllowedServices, "sample-service")
	client, _, err := newCatalogClient(t.Context(), sel, version)
	if err != nil {
		t.Fatalf("newCatalogClient() = %v, want the catalog's service accepted", err)
	}
	accepted := client
	t.Cleanup(func() { _ = accepted.Close() })
	if got := client.AllowLists(); got == nil || !slices.Equal(got.Services, []string{"sample-service"}) {
		t.Errorf("AllowLists() = %+v, want services [sample-service]", got)
	}
	routes := newRoutes(newRecipeHandler(client, client.AllowLists()), nil)
	for target, want := range map[string]int{
		"/v1/recipe?service=sample-service": http.StatusOK,
		"/v1/recipe?service=eks":            http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		routes["/v1/recipe"](w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != want {
			t.Errorf("GET %s = %d, want %d: %s", target, w.Code, want, w.Body.String())
		}
	}

	t.Setenv(recipe.EnvAllowedServices, "not-in-the-catalog")
	client, _, err = newCatalogClient(t.Context(), sel, version)
	if client != nil {
		_ = client.Close()
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}
