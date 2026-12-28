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

package config_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/config"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

const validYAML = `kind: AICRConfig
apiVersion: aicr.run/v1beta1
metadata:
  name: gb200-eks-training
spec:
  recipe:
    criteria:
      service: eks
      accelerator: gb200
      intent: training
      os: ubuntu
      platform: kubeflow
      nodes: 8
  bundle:
    deployment:
      deployer: argocd
      repo: https://example.git/charts
      set:
        - gpuoperator:driver.version=570.86.16
    scheduling:
      systemNodeSelector:
        role: system
      acceleratedNodeTolerations:
        - "nvidia.com/gpu=present:NoSchedule"
      nodes: 8
`

const validJSON = `{
  "kind": "AICRConfig",
  "apiVersion": "aicr.run/v1beta1",
  "metadata": {"name": "test"},
  "spec": {
    "recipe": {
      "criteria": {"service": "eks", "accelerator": "h100", "intent": "training"}
    }
  }
}`

func writeTempFile(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp file: %v", err)
	}
	return path
}

func TestLoad_File_YAML(t *testing.T) {
	path := writeTempFile(t, "config.yaml", validYAML)
	cfg, err := config.Load(context.Background(), path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Spec.Recipe == nil || cfg.Spec.Recipe.Criteria.Accelerator != "gb200" {
		t.Errorf("unexpected criteria: %+v", cfg.Spec.Recipe)
	}
	if cfg.Spec.Bundle == nil || cfg.Spec.Bundle.Deployment.Deployer != "argocd" {
		t.Errorf("unexpected bundle: %+v", cfg.Spec.Bundle)
	}
	if got := cfg.Spec.Bundle.Scheduling.SystemNodeSelector["role"]; got != "system" {
		t.Errorf("systemNodeSelector role = %q, want system", got)
	}
}

func TestLoad_File_JSON(t *testing.T) {
	path := writeTempFile(t, "config.json", validJSON)
	cfg, err := config.Load(context.Background(), path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Spec.Recipe.Criteria.Service != "eks" {
		t.Errorf("expected service eks, got %q", cfg.Spec.Recipe.Criteria.Service)
	}
}

func TestLoad_HTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write([]byte(validYAML))
	}))
	t.Cleanup(srv.Close)

	cfg, err := config.Load(context.Background(), srv.URL+"/config.yaml")
	if err != nil {
		t.Fatalf("Load HTTP: %v", err)
	}
	if cfg.Spec.Recipe.Criteria.Accelerator != "gb200" {
		t.Errorf("unexpected accelerator: %q", cfg.Spec.Recipe.Criteria.Accelerator)
	}
}

func TestLoad_RejectsConfigMapURI(t *testing.T) {
	_, err := config.Load(context.Background(), "cm://gpu-operator/aicr-config")
	if err == nil {
		t.Fatal("expected error for cm:// URI, got nil")
	}
	if !strings.Contains(err.Error(), "ConfigMap") {
		t.Errorf("error %q does not mention ConfigMap", err.Error())
	}
}

func TestLoad_RejectsFileURI(t *testing.T) {
	_, err := config.Load(context.Background(), "file:///etc/aicr/config.yaml")
	if err == nil {
		t.Fatal("expected error for file:// URI, got nil")
	}
	if !strings.Contains(err.Error(), "file://") {
		t.Errorf("error %q should mention file://", err.Error())
	}
}

func TestLoad_EmptySource(t *testing.T) {
	_, err := config.Load(context.Background(), "")
	if err == nil {
		t.Fatal("expected error for empty source, got nil")
	}
}

func TestLoad_FileNotFound(t *testing.T) {
	_, err := config.Load(context.Background(), "/nonexistent/path/config.yaml")
	errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
}

func TestLoad_InvalidYAML(t *testing.T) {
	path := writeTempFile(t, "config.yaml", "kind: AICRConfig\n  bad: indent")
	_, err := config.Load(context.Background(), path)
	if err == nil {
		t.Fatal("expected error for malformed YAML, got nil")
	}
}

func TestLoad_FailsValidation(t *testing.T) {
	// Wrong kind should fail validation
	bad := strings.ReplaceAll(validYAML, "kind: AICRConfig", "kind: SomethingElse")
	path := writeTempFile(t, "config.yaml", bad)
	_, err := config.Load(context.Background(), path)
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "invalid kind") {
		t.Errorf("expected 'invalid kind' in error, got %q", err.Error())
	}
}

func TestLoad_CanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := config.Load(ctx, writeTempFile(t, "config.yaml", validYAML))
	if err == nil {
		t.Fatal("expected error for canceled context, got nil")
	}
}

func TestLoad_RejectsUnknownYAMLField(t *testing.T) {
	bad := `kind: AICRConfig
apiVersion: aicr.run/v1beta1
spec:
  recipe:
    criteria:
      service: eks
      bogusFieldThatDoesNotExist: oops
`
	path := writeTempFile(t, "config.yaml", bad)
	_, err := config.Load(context.Background(), path)
	if err == nil {
		t.Fatal("expected error for unknown YAML field, got nil")
	}
	if !strings.Contains(err.Error(), "bogusFieldThatDoesNotExist") {
		t.Errorf("error should reference unknown field, got %q", err.Error())
	}
}

func TestLoad_RejectsUnknownJSONField(t *testing.T) {
	bad := `{"kind":"AICRConfig","apiVersion":"aicr.run/v1beta1","spec":{"recipe":{"criteria":{"service":"eks","bogusFieldThatDoesNotExist":"oops"}}}}`
	path := writeTempFile(t, "config.json", bad)
	_, err := config.Load(context.Background(), path)
	if err == nil {
		t.Fatal("expected error for unknown JSON field, got nil")
	}
	if !strings.Contains(err.Error(), "bogusFieldThatDoesNotExist") {
		t.Errorf("error should reference unknown field, got %q", err.Error())
	}
}

func TestLoad_RejectsSecondDocument(t *testing.T) {
	tests := []struct {
		name, file, body, want string
	}{
		{"yaml", "config.yaml", validYAML + "---\n" + validYAML, "AICRConfig accepts a single document"},
		{"json", "config.json", validJSON + validJSON, "unexpected trailing data after JSON document"},
		{"yaml malformed", "config.yaml", validYAML + "---\nkind: [\n", "trailing YAML data is not valid"},
		{"json malformed", "config.json", validJSON + "]", "trailing JSON data is not valid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := config.Load(t.Context(), writeTempFile(t, tt.file, tt.body))
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// TestLoad_RejectsUnknownSnapshotField guards spec.snapshot against typos.
// Schema parity with the other sections: unknown keys must surface a
// decode error rather than silently dropping the field.
func TestLoad_RejectsUnknownSnapshotField(t *testing.T) {
	bad := `kind: AICRConfig
apiVersion: aicr.run/v1beta1
spec:
  snapshot:
    output:
      path: snapshot.yaml
    agent:
      namespacE: aicr-validation   # typo on purpose
`
	path := writeTempFile(t, "config.yaml", bad)
	_, err := config.Load(context.Background(), path)
	if err == nil {
		t.Fatal("expected error for unknown snapshot agent field, got nil")
	}
	if !strings.Contains(err.Error(), "namespacE") {
		t.Errorf("error should reference unknown field, got %q", err.Error())
	}
}

// TestLoad_HTTPBodyLimit verifies the HTTP fetch path bounds response size
// against defaults.HTTPResponseBodyLimit.
func TestLoad_HTTPBodyLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Write more than the body limit (1 MiB by default; emit 2 MiB).
		w.Header().Set("Content-Type", "application/yaml")
		// Valid prefix then padding so YAML parsing isn't the failure mode.
		_, _ = w.Write([]byte(validYAML))
		pad := make([]byte, 2*1024*1024)
		_, _ = w.Write(pad)
	}))
	t.Cleanup(srv.Close)
	_, err := config.Load(context.Background(), srv.URL+"/big.yaml")
	if err == nil {
		t.Fatal("expected error for oversized response, got nil")
	}
	if !strings.Contains(err.Error(), "limit") {
		t.Errorf("error should mention size limit, got %q", err.Error())
	}
}

func TestLoad_HTTPNon200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	_, err := config.Load(context.Background(), srv.URL+"/missing.yaml")
	if err == nil {
		t.Fatal("expected error for HTTP 404, got nil")
	}
}

// TestLoad_HTTPCanceledMidFetch verifies context cancellation propagates
// through the HTTP fetch (regression for the earlier ctx-not-threaded bug).
func TestLoad_HTTPCanceledMidFetch(t *testing.T) {
	// Server that hangs forever (until client disconnects).
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel immediately so the request never completes.
	cancel()
	_, err := config.Load(ctx, srv.URL+"/hangs.yaml")
	if err == nil {
		t.Fatal("expected error for canceled HTTP fetch, got nil")
	}
}

func TestLoadArtifactChoices(t *testing.T) {
	tests := []struct {
		name, body string
		valid      bool
	}{
		{"yaml", "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nspec:\n  recipe:\n    artifacts:\n      inventory: release.yaml\n      allowCatalogPins: [cert-manager]\n", true},
		{"json", `{"apiVersion":"aicr.run/v1beta1","kind":"AICRConfig","spec":{"recipe":{"artifacts":{"inventory":"release.yaml","allowCatalogPins":["cert-manager"]}}}}`, true},
		{"unknown", "apiVersion: aicr.run/v1beta1\nkind: AICRConfig\nspec:\n  recipe:\n    artifacts:\n      ignoreEverything: true\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ext := ".yaml"
			if tt.name == "json" {
				ext = ".json"
			}
			path := writeTempFile(t, "config"+ext, tt.body)
			cfg, err := config.Load(t.Context(), path)
			if !tt.valid {
				if err == nil {
					t.Fatal("accepted unknown artifact config")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Spec.Recipe.Artifacts.Inventory != "release.yaml" || len(cfg.Spec.Recipe.Artifacts.AllowCatalogPins) != 1 {
				t.Fatal(cfg.Spec.Recipe.Artifacts)
			}
		})
	}
}

// TestLoadWithholdsURLCredential checks that no error for a config source
// holds its credential, and that the error keeps its code, and its cause when
// that does not repeat the source.
func TestLoadWithholdsURLCredential(t *testing.T) {
	const (
		user     = "http://zuser:ZFAKESECRET@"
		query    = "?token=ZFAKESECRET"
		withheld = `"(not shown because it can carry a credential)"`
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/syntax.yaml":
			_, _ = w.Write([]byte("kind: ["))
		case "/invalid.yaml":
			_, _ = w.Write([]byte("kind: Other"))
		case "/redirect.yaml":
			http.Redirect(w, r, "http://127.0.0.1:1/config.yaml"+query, http.StatusFound)
		case "/cut.yaml":
			w.Header().Set("Content-Length", "9")
		case "/large.yaml":
			_, _ = w.Write(make([]byte, defaults.HTTPResponseBodyLimit+1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	dir := filepath.Join(t.TempDir(), query)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name, source string
		code         errors.ErrorCode
		want         string
	}{
		{"no connection", user + "127.0.0.1:1/config.yaml", errors.ErrCodeUnavailable, "fetch config from " + withheld + ": dial tcp"},
		{"redirect to a query", srv.URL + "/redirect.yaml", errors.ErrCodeUnavailable, `/redirect.yaml": dial tcp`},
		{"URL that does not parse", user + "host:bad", errors.ErrCodeInvalidRequest, "invalid config URL " + withheld},
		{"status 404", srv.URL + "/missing.yaml" + query, errors.ErrCodeUnavailable, withheld + " returned HTTP 404"},
		{"content that does not parse", srv.URL + "/syntax.yaml" + query, errors.ErrCodeInvalidRequest, "parse config from " + withheld},
		{"content that is not valid", srv.URL + "/invalid.yaml" + query, errors.ErrCodeInvalidRequest, "validate config " + withheld},
		{"scheme in upper case", "HTTPS://zuser:ZFAKESECRET@host/config.yaml", errors.ErrCodeNotFound,
			"config file not found: " + withheld + ": no such file"},
		{"body cut short", srv.URL + "/cut.yaml" + query, errors.ErrCodeInternal, "read config body from " + withheld},
		{"body over the limit", srv.URL + "/large.yaml" + query, errors.ErrCodeInvalidRequest, "config body from " + withheld + " exceeds"},
		{"path that is not valid", "config\x00" + query, errors.ErrCodeInvalidRequest, "open config file " + withheld + ": invalid argument"},
		{"directory", dir, errors.ErrCodeInvalidRequest, "read config file " + withheld + ": is a directory"},
		{"file over the limit", writeTempFile(t, query, strings.Repeat(" ", int(defaults.MaxConfigBytes)+1)), errors.ErrCodeInvalidRequest,
			"config file " + withheld + " exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := config.Load(t.Context(), tt.source)
			errorstest.WantError(t, err, tt.code, tt.want)
			if err != nil && strings.Contains(err.Error(), "ZFAKESECRET") {
				t.Errorf("error %q holds the credential", err)
			}
		})
	}
}
