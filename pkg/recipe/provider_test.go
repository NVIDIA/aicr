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
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/deprecation"
	aicrerrors "aicr.run/pkg/errors"
	"golang.org/x/sys/unix"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
	"gopkg.in/yaml.v3"
)

// TestEmbeddedDataProvider tests the embedded data provider.
func TestEmbeddedDataProvider(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")

	t.Run("read existing file", func(t *testing.T) {
		data, err := provider.ReadFile(context.Background(), "registry.yaml")
		if err != nil {
			t.Fatalf("failed to read registry.yaml: %v", err)
		}
		if len(data) == 0 {
			t.Error("registry.yaml is empty")
		}
	})

	t.Run("read non-existent file", func(t *testing.T) {
		_, err := provider.ReadFile(context.Background(), "non-existent.yaml")
		if err == nil {
			t.Error("expected error for non-existent file")
		}
	})

	t.Run("read host-native nested path", func(t *testing.T) {
		data, err := provider.ReadFile(context.Background(), filepath.Join("overlays", "base.yaml"))
		if err != nil {
			t.Fatalf("failed to read nested overlays/base.yaml: %v", err)
		}
		if len(data) == 0 {
			t.Error("overlays/base.yaml is empty")
		}
	})

	t.Run("walk embedded directory with host-native root", func(t *testing.T) {
		foundBase := false
		err := provider.WalkDir(context.Background(), "overlays", func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasSuffix(path, "base.yaml") {
				foundBase = true
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkDir failed: %v", err)
		}
		if !foundBase {
			t.Error("expected to find base.yaml in overlays")
		}
	})

	t.Run("source returns embedded", func(t *testing.T) {
		source := provider.Source("registry.yaml")
		if source != sourceEmbedded {
			t.Errorf("expected source %q, got %q", sourceEmbedded, source)
		}
	})
}

// TestLayeredDataProvider_RequiresRegistry tests that external dir must have registry.yaml.
func TestLayeredDataProvider_RequiresRegistry(t *testing.T) {
	// Create temp directory without registry.yaml
	tmpDir := t.TempDir()

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	_, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})

	if err == nil {
		t.Error("expected error when registry.yaml is missing")
	}
}

// TestLayeredDataProvider_MergesRegistry tests registry merging.
func TestLayeredDataProvider_MergesRegistry(t *testing.T) {
	registryContent := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: custom-component
    displayName: Custom Component
    helm:
      defaultRepository: https://example.com/charts
      defaultChart: custom/custom-component
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(registryContent),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read merged registry
	data, err := provider.ReadFile(context.Background(), "registry.yaml")
	if err != nil {
		t.Fatalf("failed to read registry.yaml: %v", err)
	}

	// Should contain both embedded and custom components
	content := string(data)
	if !strings.Contains(content, "custom-component") {
		t.Error("merged registry should contain custom-component from external")
	}
	if !strings.Contains(content, "gpu-operator") {
		t.Error("merged registry should contain gpu-operator from embedded")
	}
}

func TestLayeredDataProvider_ValidatesRawExternalRegistryBeforeMerge(t *testing.T) {
	tests := []struct {
		name       string
		apiVersion string
		trailing   string
		wantErr    string
	}{
		{name: "target accepted", apiVersion: "aicr.run/v1beta1"},
		{name: "unknown rejected", apiVersion: "aicr.run/v9", wantErr: `apiVersion "aicr.run/v9"`},
		{name: "empty rejected", apiVersion: "", wantErr: `apiVersion ""`},
		{name: "second document rejected", apiVersion: "aicr.run/v1beta1", trailing: "---\ncomponents: []\n",
			wantErr: "external registry.yaml contains more than one YAML document"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registry := "apiVersion: " + tt.apiVersion + "\nkind: ComponentRegistry\ncomponents:\n" +
				"  - name: external-only\n    displayName: External Only\n" + tt.trailing
			tmpDir := providertest.WriteDir(t, map[string][]byte{
				registryFileName: []byte(registry),
			})
			provider, err := NewLayeredDataProvider(
				t.Context(),
				NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
				LayeredProviderConfig{ExternalDir: tmpDir},
			)
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}

			data, err := provider.ReadFile(t.Context(), registryFileName)
			if tt.wantErr != "" {
				errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, tt.wantErr)
				return
			}
			if err != nil {
				t.Fatalf("ReadFile() error = %v", err)
			}
			if !strings.Contains(string(data), "external-only") {
				t.Fatal("merged registry omitted accepted target-version component")
			}
			var merged ComponentRegistry
			if err := yaml.Unmarshal(data, &merged); err != nil {
				t.Fatalf("unmarshal merged registry: %v", err)
			}
			if merged.APIVersion != ComponentRegistryAPIVersion {
				t.Errorf("merged registry apiVersion = %q, want current emitter %q",
					merged.APIVersion, ComponentRegistryAPIVersion)
			}
		})
	}
}

// TestLayeredDataProvider_OverridesFile tests file replacement.
func TestLayeredDataProvider_OverridesFile(t *testing.T) {
	baseContent := `apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: custom-base
spec:
  components: []
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":      []byte(providertest.EmptyRegistryYAML),
		"overlays/base.yaml": []byte(baseContent),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read overlays/base.yaml - should get external version
	data, err := provider.ReadFile(context.Background(), "overlays/base.yaml")
	if err != nil {
		t.Fatalf("failed to read overlays/base.yaml: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "custom-base") {
		t.Error("overlays/base.yaml should be from external directory")
	}

	// Check source
	source := provider.Source("overlays/base.yaml")
	if source != "external" {
		t.Errorf("expected source 'external', got %q", source)
	}
}

// TestLayeredDataProvider_AddsNewFile tests adding new files.
func TestLayeredDataProvider_AddsNewFile(t *testing.T) {
	overlayContent := `apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: custom-overlay
spec:
  criteria:
    service: custom
  components: []
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":                []byte(providertest.EmptyRegistryYAML),
		"overlays/custom-overlay.yaml": []byte(overlayContent),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read new overlay
	data, err := provider.ReadFile(context.Background(), "overlays/custom-overlay.yaml")
	if err != nil {
		t.Fatalf("failed to read custom-overlay.yaml: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "custom-overlay") {
		t.Error("should be able to read custom overlay from external")
	}
}

func TestLayeredDataProvider_ReadExternalFile(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithTimeout(context.Background(), 0)
	defer cancelExpired()

	tests := []struct {
		name        string
		ctx         context.Context
		viaReadFile bool
		path        string
		want        string
		wantCode    aicrerrors.ErrorCode
	}{
		{name: "registry is not merged", ctx: context.Background(), path: "registry.yaml", want: providertest.EmptyRegistryYAML},
		{name: "nested file", ctx: context.Background(), path: "components/x/vals.yaml", want: "a: 1\n"},
		{name: "embedded-only file", ctx: context.Background(), path: "overlays/base.yaml", wantCode: aicrerrors.ErrCodeNotFound},
		{name: "file grown past the limit", ctx: context.Background(), path: "grows.yaml", wantCode: aicrerrors.ErrCodeInvalidRequest},
		{name: "fifo", ctx: context.Background(), path: "pipe.yaml", wantCode: aicrerrors.ErrCodeInvalidRequest},
		{name: "canceled context", ctx: canceled, path: "registry.yaml", wantCode: aicrerrors.ErrCodeCanceled},
		{name: "expired deadline", ctx: expired, path: "registry.yaml", wantCode: aicrerrors.ErrCodeTimeout},
		{name: "ReadFile, canceled context", ctx: canceled, viaReadFile: true, path: "components/x/vals.yaml", wantCode: aicrerrors.ErrCodeCanceled},
		{name: "ReadFile, expired deadline", ctx: expired, viaReadFile: true, path: "components/x/vals.yaml", wantCode: aicrerrors.ErrCodeTimeout},
	}
	for _, allowSymlinks := range []bool{false, true} {
		tmpDir := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml":          []byte(providertest.EmptyRegistryYAML),
			"components/x/vals.yaml": []byte("a: 1\n"),
			"grows.yaml":             []byte("b: 2\n"),
		})
		if err := unix.Mkfifo(filepath.Join(tmpDir, "pipe.yaml"), 0o600); err != nil {
			t.Skipf("FIFO unsupported: %v", err)
		}
		embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
		provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
			ExternalDir: tmpDir, MaxFileSize: 128, AllowSymlinks: allowSymlinks,
		})
		if err != nil {
			t.Fatalf("failed to create layered provider: %v", err)
		}
		if err := os.WriteFile(filepath.Join(tmpDir, "grows.yaml"), []byte(strings.Repeat("b", 129)), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, tt := range tests {
			t.Run(fmt.Sprintf("%s/allowSymlinks=%t", tt.name, allowSymlinks), func(t *testing.T) {
				read := provider.ReadExternalFile
				if tt.viaReadFile {
					read = provider.ReadFile
				}
				data, err := read(tt.ctx, tt.path)
				if tt.wantCode != "" {
					errorstest.WantReportedCode(t, err, tt.wantCode)
					return
				}
				if err != nil {
					t.Fatalf("ReadExternalFile: %v", err)
				}
				if string(data) != tt.want {
					t.Errorf("ReadExternalFile(%q) = %q, want %q", tt.path, data, tt.want)
				}
			})
		}
	}
}

// TestLayeredDataProvider_SecurityChecks tests security validations.
func TestLayeredDataProvider_SecurityChecks(t *testing.T) {
	t.Run("rejects symlinks", func(t *testing.T) {
		tmpDir := providertest.WriteDir(t, map[string][]byte{
			"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		})

		// Create a symlink
		symlinkPath := filepath.Join(tmpDir, "symlink.yaml")
		targetPath := filepath.Join(tmpDir, "registry.yaml")
		if err := os.Symlink(targetPath, symlinkPath); err != nil {
			t.Skipf("cannot create symlinks: %v", err)
		}

		embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
		_, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
			ExternalDir:   tmpDir,
			AllowSymlinks: false,
		})

		if err == nil {
			t.Error("expected error for symlink")
		}
	})

	t.Run("rejects large files", func(t *testing.T) {
		tmpDir := t.TempDir()

		// Create registry.yaml that exceeds size limit
		largeContent := make([]byte, 100) // Small for test, but we'll set a tiny limit
		if err := os.WriteFile(filepath.Join(tmpDir, "registry.yaml"), largeContent, 0600); err != nil {
			t.Fatalf("failed to write registry.yaml: %v", err)
		}

		embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
		_, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
			ExternalDir: tmpDir,
			MaxFileSize: 10, // Very small limit
		})

		if err == nil {
			t.Error("expected error for file exceeding size limit")
		}
	})

	t.Run("rejects missing directory", func(t *testing.T) {
		embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
		_, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
			ExternalDir: "/non/existent/path",
		})

		if err == nil {
			t.Error("expected error for non-existent directory")
		}
	})
}

// TestReadExternalFile pins the path-injection and size-bound guards on the
// read-time helper. The walk-time check in NewLayeredDataProvider is
// best-effort; this helper is the authoritative bound and must reject
// non-local paths and oversized files so a TOCTOU swap can't bypass either.
func TestReadExternalFile(t *testing.T) {
	t.Run("rejects non-local relative path", func(t *testing.T) {
		_, err := readExternalFile(t.Context(), t.TempDir(), "../escape", 1024, false)
		if err == nil {
			t.Fatal("expected error for non-local relative path")
		}
		var se *aicrerrors.StructuredError
		if !stderrors.As(err, &se) {
			t.Fatalf("expected StructuredError, got %T", err)
		}
		if se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("code = %v, want %v", se.Code, aicrerrors.ErrCodeInvalidRequest)
		}
	})

	t.Run("enforces caller-supplied max size", func(t *testing.T) {
		dir := t.TempDir()
		// Write a 64-byte file then require maxBytes=32 — the helper must
		// reject it even though the walk-time check used a larger limit.
		if err := os.WriteFile(filepath.Join(dir, "big.yaml"), make([]byte, 64), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, err := readExternalFile(t.Context(), dir, "big.yaml", 32, false)
		if err == nil {
			t.Fatal("expected error for oversized file")
		}
		var se *aicrerrors.StructuredError
		if !stderrors.As(err, &se) {
			t.Fatalf("expected StructuredError, got %T", err)
		}
		if se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("code = %v, want %v", se.Code, aicrerrors.ErrCodeInvalidRequest)
		}
	})

	t.Run("reads a small file successfully", func(t *testing.T) {
		dir := t.TempDir()
		want := []byte("hello\n")
		if err := os.WriteFile(filepath.Join(dir, "small.yaml"), want, 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		got, err := readExternalFile(t.Context(), dir, "small.yaml", 1024, false)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != string(want) {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("rejects post-validation symlink escape", func(t *testing.T) {
		// Simulate a TOCTOU swap: a legitimate file is replaced with a
		// symlink that points outside the base directory between
		// walk-time validation and the read. os.OpenRoot must refuse
		// to follow it. This is the failure mode plain os.Open
		// silently honored.
		dir := t.TempDir()
		secrets := t.TempDir()
		secretPath := filepath.Join(secrets, "leak")
		if err := os.WriteFile(secretPath, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write secret: %v", err)
		}
		swap := filepath.Join(dir, "swap.yaml")
		if err := os.Symlink(secretPath, swap); err != nil {
			t.Skipf("cannot create symlinks on this platform: %v", err)
		}
		if _, err := readExternalFile(t.Context(), dir, "swap.yaml", 1024, false); err == nil {
			t.Fatal("expected error from symlink escape, got nil")
		}
	})

	t.Run("allowSymlinks=true rejects symlink escaping baseDir", func(t *testing.T) {
		// Even when symlinks are allowed at the provider level, the resolved
		// target must stay inside baseDir. A symlink whose target leaks to
		// an unrelated directory is rejected.
		dir := t.TempDir()
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "leak")
		if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
			t.Fatalf("write outside file: %v", err)
		}
		link := filepath.Join(dir, "leak.yaml")
		if err := os.Symlink(outsideFile, link); err != nil {
			t.Skipf("cannot create symlinks on this platform: %v", err)
		}
		_, err := readExternalFile(t.Context(), dir, "leak.yaml", 1024, true)
		if err == nil {
			t.Fatal("expected error from symlink target outside baseDir, got nil")
		}
		var se *aicrerrors.StructuredError
		if !stderrors.As(err, &se) {
			t.Fatalf("expected StructuredError, got %T", err)
		}
		if se.Code != aicrerrors.ErrCodeInvalidRequest {
			t.Errorf("code = %v, want %v", se.Code, aicrerrors.ErrCodeInvalidRequest)
		}
	})
}

// TestOpenExternalReaderRejectsNonLocalPath pins the IsLocal guard on the
// opener itself, which artifact snapshot reads reach without going through
// readExternalFile. The target exists beside baseDir, so only the guard can
// produce the "not local" error.
func TestOpenExternalReaderRejectsNonLocalPath(t *testing.T) {
	for _, allowSymlinks := range []bool{false, true} {
		t.Run(fmt.Sprintf("allowSymlinks=%t", allowSymlinks), func(t *testing.T) {
			parent := t.TempDir()
			base := filepath.Join(parent, "base")
			if err := os.Mkdir(base, 0o700); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			if err := os.WriteFile(filepath.Join(parent, "outside.yaml"), []byte("secret"), 0o600); err != nil {
				t.Fatalf("write outside file: %v", err)
			}
			r, err := openExternalReader(base, "../outside.yaml", allowSymlinks)
			if err == nil {
				_ = r.Close()
			}
			errorstest.WantError(t, err, aicrerrors.ErrCodeInvalidRequest, "not local to base directory")
		})
	}
}

// stalledExternalFile is an external file whose open or first read can
// wait on release, as a read on a hung mount does.
type stalledExternalFile struct {
	content   []byte
	stallOpen bool
	stallRead bool
	onRead    func()
	release   chan struct{}
}

func (f *stalledExternalFile) open() (io.ReadCloser, error) {
	if f.stallOpen {
		<-f.release
	}
	return f, nil
}

func (f *stalledExternalFile) Read(p []byte) (int, error) {
	if f.stallRead {
		f.stallRead = false
		<-f.release
	}
	if f.onRead != nil {
		f.onRead()
		f.onRead = nil
	}
	if len(f.content) == 0 {
		return 0, io.EOF
	}
	n := copy(p, f.content)
	f.content = f.content[n:]
	return n, nil
}

func (f *stalledExternalFile) Close() error { return nil }

func TestReadExternalFileContextEnds(t *testing.T) {
	const content = "a: 1\n"
	tests := []struct {
		name          string
		deadline      time.Duration
		cancelBefore  bool
		stallOpen     bool
		stallRead     bool
		cancelStalled bool
		cancelOnRead  bool
		wantCode      aicrerrors.ErrorCode
	}{
		{name: "read that completes before the deadline returns its content", deadline: defaults.FileReadTimeout},
		{name: "read stalled past the deadline times out", deadline: 50 * time.Millisecond, stallRead: true, wantCode: aicrerrors.ErrCodeTimeout},
		{name: "open stalled past the deadline times out", deadline: 50 * time.Millisecond, stallOpen: true, wantCode: aicrerrors.ErrCodeTimeout},
		{name: "cancel during a stalled read returns canceled", stallRead: true, cancelStalled: true, wantCode: aicrerrors.ErrCodeCanceled},
		{name: "context canceled before the read returns canceled", cancelBefore: true, wantCode: aicrerrors.ErrCodeCanceled},
		{name: "read that finishes after cancel returns canceled", cancelOnRead: true, wantCode: aicrerrors.ErrCodeCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The bubble's clock advances only once the worker blocks, and the
			// bubble fails the test if the worker is still blocked when it returns.
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.deadline > 0 {
					var cancelDeadline context.CancelFunc
					ctx, cancelDeadline = context.WithTimeout(ctx, tt.deadline)
					defer cancelDeadline()
				}
				file := &stalledExternalFile{content: []byte(content), stallOpen: tt.stallOpen, stallRead: tt.stallRead, release: make(chan struct{})}
				switch {
				case tt.cancelBefore:
					cancel()
				case tt.cancelStalled:
					time.AfterFunc(time.Second, cancel)
				case tt.cancelOnRead:
					file.onRead = cancel
				}

				data, err := readExternalFileWith(ctx, "file.yaml", 1024, file.open)
				close(file.release)
				if tt.wantCode != "" {
					errorstest.WantReportedCode(t, err, tt.wantCode)
					if data != nil {
						t.Errorf("data = %q, want nil alongside the context error", data)
					}
					return
				}
				if err != nil {
					t.Fatalf("readExternalFileWith: %v", err)
				}
				if string(data) != content {
					t.Errorf("data = %q, want %q", data, content)
				}
			})
		})
	}
}

func TestLayeredProviderContextEnds(t *testing.T) {
	// An ended context takes precedence over failures to stat the directory.
	config := LayeredProviderConfig{ExternalDir: filepath.Join(t.TempDir(), "missing"), ExternalOnly: true}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	for _, tt := range []struct {
		name string
		ctx  context.Context
		code aicrerrors.ErrorCode
	}{
		{"canceled", canceled, aicrerrors.ErrCodeCanceled},
		{"expired", expired, aicrerrors.ErrCodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, err := NewLayeredDataProvider(tt.ctx, nil, config)
			errorstest.WantReportedCode(t, err, tt.code)
			if p != nil || !stderrors.Is(err, tt.ctx.Err()) {
				t.Fatalf("constructor returned %v, %v, want nil, %v", p, err, tt.ctx.Err())
			}

			layered := &LayeredDataProvider{externalDir: config.ExternalDir, externalOnly: true}
			err = layered.WalkDir(tt.ctx, ".", func(string, fs.DirEntry, error) error {
				t.Error("visited an entry after the context ended")
				return nil
			})
			errorstest.WantReportedCode(t, err, tt.code)
			if !stderrors.Is(err, tt.ctx.Err()) {
				t.Errorf("WalkDir error = %v, want %v", err, tt.ctx.Err())
			}
		})
	}
}

// testExternalStall holds a filesystem operation until the caller returns.
// Fake time advances only once the worker stalls. A caller still waiting
// for the worker at that point deadlocks the bubble and fails the test.
func testExternalStall(t *testing.T, run func(*testing.T, context.Context, <-chan struct{}) error) {
	t.Helper()
	for _, tt := range []struct {
		name string
		code aicrerrors.ErrorCode
	}{
		{"canceled", aicrerrors.ErrCodeCanceled},
		{"expired", aicrerrors.ErrCodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				if tt.code == aicrerrors.ErrCodeCanceled {
					time.AfterFunc(time.Millisecond, cancel)
				}
				release := make(chan struct{})
				defer close(release)
				err := run(t, ctx, release)
				errorstest.WantReportedCode(t, err, tt.code)
				if !stderrors.Is(err, ctx.Err()) {
					t.Fatalf("error = %v, want %v", err, ctx.Err())
				}
			})
		})
	}
}

func TestLayeredProviderStalledScan(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{registryFileName: nil})
	testExternalStall(t, func(t *testing.T, ctx context.Context, release <-chan struct{}) error {
		walk := func(root string, visit fs.WalkDirFunc) error {
			if err := filepath.WalkDir(root, visit); err != nil {
				return err
			}
			<-release // the index already contains the registry
			return nil
		}
		p, err := newLayeredDataProviderOver(ctx, nil, LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true}, walk)
		if p != nil {
			t.Error("published a provider before the scan completed")
		}
		return err
	})
}

func TestWalkExternalStalledRead(t *testing.T) {
	testExternalStall(t, func(t *testing.T, ctx context.Context, release <-chan struct{}) error {
		walk := func(root string, visit fs.WalkDirFunc) error {
			if err := visit(root, nil, nil); err != nil {
				return err
			}
			<-release
			return visit("late", nil, nil)
		}
		calls := 0
		err := walkExternal(ctx, ".", walk, func(path string, _ fs.DirEntry, _ error) error {
			calls++
			if path != "." {
				t.Errorf("unexpected callback for %q after WalkDir returned", path)
			}
			return nil
		})
		if calls != 1 {
			t.Errorf("visits = %d, want only the root", calls)
		}
		return err
	})
}

func TestLayeredWalkWaitsForCallback(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{registryFileName: nil})
	p, err := NewLayeredDataProvider(t.Context(), nil, LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		finished := false
		calls := 0
		err := p.WalkDir(ctx, ".", func(string, fs.DirEntry, error) error {
			calls++
			cancel()
			time.Sleep(time.Second) // fake time; the caller must wait for this callback
			finished = true
			return nil
		})
		errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
		if !finished || calls != 1 || !stderrors.Is(err, context.Canceled) {
			t.Fatalf("WalkDir returned %v, finished = %t, visits = %d", err, finished, calls)
		}
	})
}

func TestStatExternalContextEnds(t *testing.T) {
	tests := []struct {
		name          string
		deadline      time.Duration
		cancelBefore  bool
		stall         bool
		cancelStalled bool
		cancelOnStat  bool
		wantCode      aicrerrors.ErrorCode
	}{
		{name: "stat that completes before the deadline returns its info", deadline: defaults.FileReadTimeout},
		{name: "stat stalled past the deadline times out", deadline: 50 * time.Millisecond, stall: true, wantCode: aicrerrors.ErrCodeTimeout},
		{name: "cancel during a stalled stat returns canceled", stall: true, cancelStalled: true, wantCode: aicrerrors.ErrCodeCanceled},
		{name: "context canceled before the stat returns canceled", cancelBefore: true, wantCode: aicrerrors.ErrCodeCanceled},
		{name: "stat that finishes after cancel returns canceled", cancelOnStat: true, wantCode: aicrerrors.ErrCodeCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.deadline > 0 {
					var cancelDeadline context.CancelFunc
					ctx, cancelDeadline = context.WithTimeout(ctx, tt.deadline)
					defer cancelDeadline()
				}
				release := make(chan struct{})
				stat := func(name string) (fs.FileInfo, error) {
					if tt.stall {
						<-release
					}
					if tt.cancelOnStat {
						cancel()
					}
					return os.Stat(name)
				}
				switch {
				case tt.cancelBefore:
					cancel()
				case tt.cancelStalled:
					time.AfterFunc(time.Second, cancel)
				}

				info, err := StatExternal(ctx, dir, stat)
				close(release)
				if tt.wantCode != "" {
					errorstest.WantError(t, err, tt.wantCode, dir)
					if info != nil {
						t.Errorf("info = %v, want nil alongside the context error", info)
					}
					return
				}
				if err != nil {
					t.Fatalf("StatExternal: %v", err)
				}
				if !info.IsDir() {
					t.Errorf("info.IsDir() = false for %s", dir)
				}
			})
		})
	}
}

// errOnlyContext reports its end through Err alone: Done never closes, so
// awaitExternal can notice it only by checking Err.
type errOnlyContext struct {
	context.Context
	ended atomic.Bool
}

func (c *errOnlyContext) Done() <-chan struct{} { return nil }

func (c *errOnlyContext) Err() error {
	if c.ended.Load() {
		return context.Canceled
	}
	return nil
}

func TestAwaitExternalChecksErrAroundTheCall(t *testing.T) {
	tests := []struct {
		name      string
		endBefore bool
		wantCalls int32
	}{
		{name: "context that ended before the call never starts it", endBefore: true, wantCalls: 0},
		{name: "context that ended during the call discards its result", wantCalls: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := &errOnlyContext{Context: t.Context()}
			ctx.ended.Store(tt.endBefore)
			var calls atomic.Int32
			value, err := awaitExternal(ctx, func() (string, error) {
				calls.Add(1)
				ctx.ended.Store(true)
				return "result", nil
			}, func(err error) error {
				return externalCheckEnded(err, "path")
			})
			errorstest.WantReportedCode(t, err, aicrerrors.ErrCodeCanceled)
			if value != "" {
				t.Errorf("value = %q, want empty alongside the context error", value)
			}
			if got := calls.Load(); got != tt.wantCalls {
				t.Errorf("call ran %d times, want %d", got, tt.wantCalls)
			}
		})
	}
}

// TestLayeredDataProvider_FallsBackToEmbedded tests fallback behavior.
func TestLayeredDataProvider_FallsBackToEmbedded(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read overlays/base.yaml - should fall back to embedded since we didn't override it
	data, err := provider.ReadFile(context.Background(), "overlays/base.yaml")
	if err != nil {
		t.Fatalf("failed to read overlays/base.yaml: %v", err)
	}

	if len(data) == 0 {
		t.Error("overlays/base.yaml should not be empty")
	}

	// Source should be embedded
	source := provider.Source("overlays/base.yaml")
	if source != "embedded" {
		t.Errorf("expected source 'embedded', got %q", source)
	}
}

// TestLayeredDataProvider_IntegrationWithRegistry tests that the layered provider
// correctly merges registry files by testing the merged content directly.
func TestLayeredDataProvider_IntegrationWithRegistry(t *testing.T) {
	registryContent := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: custom-operator
    displayName: Custom Operator
    helm:
      defaultRepository: https://custom.example.com/charts
      defaultChart: custom/custom-operator
      defaultVersion: v1.0.0
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(registryContent),
	})

	// Create layered provider
	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read the merged registry directly from the provider
	mergedData, err := layered.ReadFile(context.Background(), "registry.yaml")
	if err != nil {
		t.Fatalf("failed to read merged registry: %v", err)
	}

	// Parse the merged registry
	var registry ComponentRegistry
	if err := yaml.Unmarshal(mergedData, &registry); err != nil {
		t.Fatalf("failed to parse merged registry: %v", err)
	}

	// Build index for lookup
	registry.byName = make(map[string]*ComponentConfig, len(registry.Components))
	for i := range registry.Components {
		comp := &registry.Components[i]
		registry.byName[comp.Name] = comp
	}

	// Verify custom component exists
	customComp := registry.Get("custom-operator")
	if customComp == nil {
		t.Error("custom-operator should exist in merged registry")
	} else if customComp.DisplayName != "Custom Operator" {
		t.Errorf("custom-operator displayName = %q, want 'Custom Operator'", customComp.DisplayName)
	}

	// Verify embedded components still exist
	gpuOp := registry.Get("gpu-operator")
	if gpuOp == nil {
		t.Error("gpu-operator should still exist from embedded registry")
	}

	certManager := registry.Get("cert-manager")
	if certManager == nil {
		t.Error("cert-manager should still exist from embedded registry")
	}
}

// TestLayeredDataProvider_OverrideComponentValues tests overriding component values files.
func TestLayeredDataProvider_OverrideComponentValues(t *testing.T) {
	customValues := `# Custom values for testing
installCRDs: false
customField: customValue
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":                       []byte(providertest.EmptyRegistryYAML),
		"components/cert-manager/values.yaml": []byte(customValues),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read the custom values
	data, err := provider.ReadFile(context.Background(), "components/cert-manager/values.yaml")
	if err != nil {
		t.Fatalf("failed to read custom values: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "customField") {
		t.Error("custom values should contain customField")
	}
	if !strings.Contains(content, "customValue") {
		t.Error("custom values should contain customValue")
	}

	// Verify source is external
	source := provider.Source("components/cert-manager/values.yaml")
	if source != "external" {
		t.Errorf("expected source 'external', got %q", source)
	}
}

// TestLayeredDataProvider_WalkDir tests walking directories with layered provider.
func TestLayeredDataProvider_WalkDir(t *testing.T) {
	customOverlay := `apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: walk-test-overlay
spec:
  criteria:
    service: walktest
  componentRefs: []
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":           []byte(providertest.EmptyRegistryYAML),
		"overlays/walk-test.yaml": []byte(customOverlay),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	t.Run("walks overlays directory", func(t *testing.T) {
		var files []string
		err := provider.WalkDir(context.Background(), "overlays", func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkDir failed: %v", err)
		}

		// Should find both external and embedded overlay files
		if len(files) == 0 {
			t.Error("expected to find overlay files")
		}

		// Check that external file is included
		foundExternal := false
		for _, f := range files {
			if strings.Contains(f, "walk-test.yaml") {
				foundExternal = true
				break
			}
		}
		if !foundExternal {
			t.Error("expected to find external walk-test.yaml in walk results")
		}
	})

	t.Run("walks root directory", func(t *testing.T) {
		var files []string
		err := provider.WalkDir(context.Background(), "", func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				files = append(files, path)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WalkDir failed: %v", err)
		}

		if len(files) == 0 {
			t.Error("expected to find files in root walk")
		}
	})
}

// TestLayeredDataProvider_WalkDirWithOverride tests walking when external overrides embedded files.
func TestLayeredDataProvider_WalkDirWithOverride(t *testing.T) {
	externalOverlay := `apiVersion: aicr.run/v1beta1
kind: RecipeMetadata
metadata:
  name: external-only-overlay
spec:
  criteria:
    service: external-test
  componentRefs: []
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":               []byte(providertest.EmptyRegistryYAML),
		"overlays/external-test.yaml": []byte(externalOverlay),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Walk overlays - should include both external and embedded files
	var files []string
	err = provider.WalkDir(context.Background(), "overlays", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir failed: %v", err)
	}

	// Should have multiple files (external + embedded)
	if len(files) < 2 {
		t.Errorf("expected at least 2 files (external + embedded), got %d", len(files))
	}

	// Check external file is present
	foundExternal := false
	for _, f := range files {
		if strings.Contains(f, "external-test.yaml") {
			foundExternal = true
			break
		}
	}
	if !foundExternal {
		t.Error("expected to find external-test.yaml in walk results")
	}
}

// TestLayeredDataProvider_SourceForRegistry tests source reporting for registry file.
func TestLayeredDataProvider_SourceForRegistry(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	source := provider.Source("registry.yaml")
	if !strings.Contains(source, "merged") {
		t.Errorf("expected source to contain 'merged', got %q", source)
	}
	if !strings.Contains(source, "embedded") {
		t.Errorf("expected source to contain 'embedded', got %q", source)
	}
	if !strings.Contains(source, "external") {
		t.Errorf("expected source to contain 'external', got %q", source)
	}
}

// TestLayeredDataProvider_SourceHostNativeNestedPath tests that Source resolves nested catalog paths
// when formatted using the host-native path separator.
func TestLayeredDataProvider_SourceHostNativeNestedPath(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":           []byte(providertest.EmptyRegistryYAML),
		"validators/catalog.yaml": []byte("validators: []\n"),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Test host-native nested path
	source := provider.Source(filepath.Join("validators", "catalog.yaml"))
	if source != sourceMerged {
		t.Errorf("expected source %q, got %q", sourceMerged, source)
	}
}

// TestLayeredDataProvider_WalkDirDeduplication verifies that external overrides retain root prefix
// and properly suppress embedded counterparts without emitting duplicate entries.
func TestLayeredDataProvider_WalkDirDeduplication(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":      []byte(providertest.EmptyRegistryYAML),
		"overlays/base.yaml": []byte("metadata:\n  name: base-override\n"),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	var seen []string
	err = provider.WalkDir(context.Background(), "overlays", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && filepath.Base(path) == "base.yaml" {
			seen = append(seen, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir failed: %v", err)
	}

	if len(seen) != 1 || seen[0] != "overlays/base.yaml" {
		t.Errorf("expected exactly [overlays/base.yaml], got %v", seen)
	}
}

// TestLayeredDataProvider_CachedRegistry tests that merged registry is cached.
func TestLayeredDataProvider_CachedRegistry(t *testing.T) {
	registryContent := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: cache-test-component
    displayName: Cache Test
    helm:
      defaultRepository: https://example.com/charts
      defaultChart: cache-test
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(registryContent),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// First read
	data1, err := provider.ReadFile(context.Background(), "registry.yaml")
	if err != nil {
		t.Fatalf("first read failed: %v", err)
	}

	// Second read should return cached result
	data2, err := provider.ReadFile(context.Background(), "registry.yaml")
	if err != nil {
		t.Fatalf("second read failed: %v", err)
	}

	if string(data1) != string(data2) {
		t.Error("cached registry should return same content")
	}
}

// TestEmbeddedDataProvider_WalkDir tests walking embedded filesystem.
func TestEmbeddedDataProvider_WalkDir(t *testing.T) {
	provider := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")

	var files []string
	err := provider.WalkDir(context.Background(), "overlays", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir failed: %v", err)
	}

	if len(files) == 0 {
		t.Error("expected to find overlay files in embedded data")
	}
}

// TestLayeredDataProvider_NotDirectory tests error when path is not a directory.
func TestLayeredDataProvider_NotDirectory(t *testing.T) {
	// Create a file instead of directory
	tmpFile, err := os.CreateTemp("", "notadir-*.txt")
	if err != nil {
		t.Fatalf("failed to create temp file: %v", err)
	}
	tmpFile.Close()
	defer os.Remove(tmpFile.Name())

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	_, err = NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpFile.Name(),
	})

	if err == nil {
		t.Error("expected error when external path is not a directory")
	}
}

// TestLayeredDataProvider_InvalidExternalRegistry tests error handling for invalid registry.
func TestLayeredDataProvider_InvalidExternalRegistry(t *testing.T) {
	invalidRegistry := `apiVersion: aicr.run/v1beta1
kind: ComponentRegistry
components:
  - name: [invalid yaml structure
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(invalidRegistry),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Reading registry should fail due to invalid YAML
	_, err = provider.ReadFile(context.Background(), "registry.yaml")
	if err == nil {
		t.Error("expected error for invalid external registry YAML")
	}
}

// TestLayeredDataProvider_ReadExternalFileError tests error when external file can't be read.
func TestLayeredDataProvider_ReadExternalFileError(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":  []byte(providertest.EmptyRegistryYAML),
		"test-file.yaml": []byte("content"),
	})
	testFile := filepath.Join(tmpDir, "test-file.yaml")

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Delete the file after provider creation
	if removeErr := os.Remove(testFile); removeErr != nil {
		t.Fatalf("failed to remove test file: %v", removeErr)
	}

	// Reading should fail
	_, err = provider.ReadFile(context.Background(), "test-file.yaml")
	if err == nil {
		t.Error("expected error when external file can't be read")
	}
}

// TestLayeredDataProvider_AllowSymlinks tests that symlinks work when allowed.
func TestLayeredDataProvider_AllowSymlinks(t *testing.T) {
	const targetContent = "target content"
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
		"target.yaml":   []byte(targetContent),
	})
	targetPath := filepath.Join(tmpDir, "target.yaml")

	// Create a symlink
	symlinkPath := filepath.Join(tmpDir, "symlink.yaml")
	if err := os.Symlink(targetPath, symlinkPath); err != nil {
		t.Skipf("cannot create symlinks: %v", err)
	}

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir:   tmpDir,
		AllowSymlinks: true, // Allow symlinks
	})
	if err != nil {
		t.Fatalf("failed to create layered provider with AllowSymlinks=true: %v", err)
	}

	// Should be able to read via symlink
	data, err := provider.ReadFile(context.Background(), "symlink.yaml")
	if err != nil {
		t.Fatalf("failed to read symlink file: %v", err)
	}

	if string(data) != targetContent {
		t.Errorf("expected content %q, got %q", targetContent, string(data))
	}
}

func TestLayeredDataProvider_ExternalFiles(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":               []byte(providertest.EmptyRegistryYAML),
		"components/test/values.yaml": []byte("key: value"),
		"overrides.yaml":              []byte("override: true"),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	files := provider.ExternalFiles()
	if len(files) == 0 {
		t.Fatal("ExternalFiles() returned empty, expected at least 3 files")
	}

	// Should be sorted
	for i := 1; i < len(files); i++ {
		if files[i] < files[i-1] {
			t.Errorf("ExternalFiles() not sorted: %q before %q", files[i-1], files[i])
		}
	}
}

func TestLayeredDataProvider_ExternalDir(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatal(err)
	}

	if provider.ExternalDir() != tmpDir {
		t.Errorf("ExternalDir() = %q, want %q", provider.ExternalDir(), tmpDir)
	}
}

// testExternalCatalogContent is a minimal catalog.yaml for testing.
const testExternalCatalogContent = `apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: custom-validators
  version: "1.0.0"
validators:
  - name: custom-check
    phase: deployment
    description: "Custom deployment check"
    image: example.com/custom/validator:v1.0.0
    timeout: 3m
    args: ["custom-check"]
    env: []
`

// setupCatalogTestDir creates a temp directory with registry.yaml and optionally
// validators/catalog.yaml for catalog merge tests.
func setupCatalogTestDir(t *testing.T, catalogContent string) string {
	t.Helper()
	files := map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
	}
	if catalogContent != "" {
		files["validators/catalog.yaml"] = []byte(catalogContent)
	}
	return providertest.WriteDir(t, files)
}

func TestLayeredDataProvider_ValidatorCatalogRemainsOutsideADR022Gate(t *testing.T) {
	tests := []struct {
		name   string
		header string
	}{
		{
			name:   "headerless catalog remains readable",
			header: "",
		},
		{
			name: "different version remains readable",
			header: "apiVersion: validator.nvidia.com/v9\n" +
				"kind: ValidatorCatalog\n",
		},
		{
			name: "different kind remains readable",
			header: "apiVersion: validator.nvidia.com/v1alpha1\n" +
				"kind: OtherCatalog\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			catalogContent := tt.header + "validators:\n  - name: adr-022-scope-boundary\n"
			tmpDir := setupCatalogTestDir(t, catalogContent)
			provider, err := NewLayeredDataProvider(
				t.Context(),
				NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
				LayeredProviderConfig{ExternalDir: tmpDir},
			)
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}

			data, err := provider.ReadFile(t.Context(), catalogFileName)
			if err != nil {
				t.Fatalf("ReadFile() error = %v", err)
			}
			if !strings.Contains(string(data), "adr-022-scope-boundary") {
				t.Fatal("merged catalog omitted external validator")
			}
		})
	}
}

func TestValidatorCatalogDocuments(t *testing.T) {
	captured := func(t *testing.T, catalog string) (string, error) {
		files, err := mergeCapturedCatalog(map[string][]byte{catalogFileName: []byte(validatorsDoc("nv-check"))},
			map[string][]byte{catalogFileName: []byte(catalog)}, map[string]string{})
		return string(files[catalogFileName]), err
	}
	layered := func(t *testing.T, catalog string) (string, error) {
		provider, err := NewLayeredDataProvider(t.Context(), NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
			LayeredProviderConfig{ExternalDir: setupCatalogTestDir(t, catalog)})
		if err != nil {
			t.Fatal(err)
		}
		data, err := provider.ReadFile(t.Context(), catalogFileName)
		return string(data), err
	}
	composed := func(t *testing.T, catalog string) (string, error) {
		provider, err := NewComposedDataProvider(t.Context(), []CatalogInput{nvidiaCatalog(),
			mapCatalog("./acme", false, map[string]string{registryFileName: registryDoc("acme"), catalogFileName: catalog})})
		if err != nil {
			t.Fatal(err)
		}
		data, err := provider.ReadFile(t.Context(), catalogFileName)
		return string(data), err
	}
	tests := []struct {
		name       string
		merge      func(t *testing.T, catalog string) (string, error)
		tail       string
		wantSource string // empty for no warning
	}{
		{name: "captured --data, one document", merge: captured},
		{name: "layered --data, one document", merge: layered},
		{name: "captured --data, second document", merge: captured, tail: "---\nvalidators:\n  - name: second-check\n",
			wantSource: "external validators/catalog.yaml"},
		{name: "layered --data, empty second document", merge: layered, tail: "---\n",
			wantSource: "external validators/catalog.yaml"},
		{name: "--with, second document that does not parse", merge: composed, tail: "---\n[",
			wantSource: `validators/catalog.yaml from catalog "acme"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen := observeDeprecations(t)
			got, err := tt.merge(t, "---\n"+validatorsDoc("first-check")+tt.tail)
			if err != nil {
				t.Fatalf("merge error = %v", err)
			}
			if !strings.Contains(got, "first-check") || strings.Contains(got, "second-check") {
				t.Errorf("merged catalog = %s, want the first document only", got)
			}
			var want []deprecation.Notice
			if tt.wantSource != "" {
				want = []deprecation.Notice{multiDocumentCatalogNotice(tt.wantSource)}
			}
			if !slices.Equal(*seen, want) {
				t.Errorf("warned %v, want %v", *seen, want)
			}
		})
	}
}

// TestLayeredDataProvider_MergesCatalog tests catalog merging with external data.
func TestLayeredDataProvider_MergesCatalog(t *testing.T) {
	tmpDir := setupCatalogTestDir(t, testExternalCatalogContent)

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Read merged catalog
	data, err := provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err != nil {
		t.Fatalf("failed to read catalog: %v", err)
	}

	content := string(data)

	// Should contain custom validator from external
	if !strings.Contains(content, "custom-check") {
		t.Error("merged catalog should contain custom-check from external")
	}

	// Should contain embedded validators
	if !strings.Contains(content, "operator-health") {
		t.Error("merged catalog should contain operator-health from embedded")
	}
	if !strings.Contains(content, "nccl-all-reduce-bw") {
		t.Error("merged catalog should contain nccl-all-reduce-bw from embedded")
	}
}

// TestLayeredDataProvider_CatalogOverrideByName tests that external validators
// override embedded validators with the same name.
func TestLayeredDataProvider_CatalogOverrideByName(t *testing.T) {
	// Override operator-health with a custom image and timeout
	overrideCatalog := `apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: custom-validators
  version: "1.0.0"
validators:
  - name: operator-health
    phase: deployment
    description: "Custom operator health check"
    image: example.com/custom/deployment:v2.0.0
    timeout: 5m
    args: ["operator-health", "--custom"]
    env: []
`
	tmpDir := setupCatalogTestDir(t, overrideCatalog)

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	data, err := provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err != nil {
		t.Fatalf("failed to read catalog: %v", err)
	}

	// Parse the merged result
	var cat struct {
		Validators []map[string]any `yaml:"validators"`
	}
	if err := yaml.Unmarshal(data, &cat); err != nil {
		t.Fatalf("failed to parse merged catalog: %v", err)
	}

	// Find operator-health — should have the external image
	for _, v := range cat.Validators {
		name, _ := v["name"].(string)
		if name == "operator-health" {
			image, _ := v["image"].(string)
			if image != "example.com/custom/deployment:v2.0.0" {
				t.Errorf("operator-health image = %q, want %q", image, "example.com/custom/deployment:v2.0.0")
			}
			desc, _ := v["description"].(string)
			if desc != "Custom operator health check" {
				t.Errorf("operator-health description = %q, want %q", desc, "Custom operator health check")
			}
			return
		}
	}
	t.Error("operator-health not found in merged catalog")
}

// TestLayeredDataProvider_CatalogNoCatalogInExternal tests fallback when external
// directory does not contain validators/catalog.yaml.
func TestLayeredDataProvider_CatalogNoCatalogInExternal(t *testing.T) {
	tmpDir := setupCatalogTestDir(t, "") // No catalog in external

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Should fall back to embedded catalog
	data, err := provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err != nil {
		t.Fatalf("failed to read catalog: %v", err)
	}

	content := string(data)
	if !strings.Contains(content, "operator-health") {
		t.Error("catalog should fall back to embedded when external has no catalog")
	}

	// Source should be embedded
	source := provider.Source("validators/catalog.yaml")
	if source != sourceEmbedded {
		t.Errorf("expected source %q, got %q", sourceEmbedded, source)
	}
}

// TestLayeredDataProvider_CatalogSourceMerged tests Source() for catalog when external exists.
func TestLayeredDataProvider_CatalogSourceMerged(t *testing.T) {
	tmpDir := setupCatalogTestDir(t, testExternalCatalogContent)

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	source := provider.Source("validators/catalog.yaml")
	if !strings.Contains(source, "merged") {
		t.Errorf("expected source to contain 'merged', got %q", source)
	}
	if !strings.Contains(source, "embedded") {
		t.Errorf("expected source to contain 'embedded', got %q", source)
	}
	if !strings.Contains(source, "external") {
		t.Errorf("expected source to contain 'external', got %q", source)
	}
}

// TestLayeredDataProvider_CachedCatalog tests that merged catalog is cached.
func TestLayeredDataProvider_CachedCatalog(t *testing.T) {
	tmpDir := setupCatalogTestDir(t, testExternalCatalogContent)

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// First read
	data1, err := provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err != nil {
		t.Fatalf("first read failed: %v", err)
	}

	// Second read should return cached result
	data2, err := provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err != nil {
		t.Fatalf("second read failed: %v", err)
	}

	if string(data1) != string(data2) {
		t.Error("cached catalog should return same content")
	}
}

// TestLayeredDataProvider_InvalidExternalCatalog tests error handling for invalid catalog YAML.
func TestLayeredDataProvider_InvalidExternalCatalog(t *testing.T) {
	invalidCatalog := `apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
validators:
  - name: [invalid yaml structure
`
	tmpDir := setupCatalogTestDir(t, invalidCatalog)

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	_, err = provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err == nil {
		t.Error("expected error for invalid external catalog YAML")
	}
}

// TestLayeredDataProvider_CatalogMergePreservesOrder tests that embedded validator
// order is preserved and new external validators are appended.
func TestLayeredDataProvider_CatalogMergePreservesOrder(t *testing.T) {
	// Add a new validator and override an existing one
	externalCatalog := `apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: custom-validators
  version: "1.0.0"
validators:
  - name: operator-health
    phase: deployment
    description: "Overridden operator health"
    image: example.com/custom/deployment:v2.0.0
    timeout: 5m
    args: ["operator-health"]
    env: []
  - name: new-custom-validator
    phase: conformance
    description: "Brand new validator"
    image: example.com/custom/conformance:v1.0.0
    timeout: 3m
    args: ["custom"]
    env: []
`
	tmpDir := setupCatalogTestDir(t, externalCatalog)

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	provider, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	data, err := provider.ReadFile(context.Background(), "validators/catalog.yaml")
	if err != nil {
		t.Fatalf("failed to read catalog: %v", err)
	}

	var cat struct {
		Validators []map[string]any `yaml:"validators"`
	}
	if err := yaml.Unmarshal(data, &cat); err != nil {
		t.Fatalf("failed to parse merged catalog: %v", err)
	}

	// First validator should still be operator-health (embedded order preserved)
	if len(cat.Validators) == 0 {
		t.Fatal("expected validators in merged catalog")
	}
	firstName, _ := cat.Validators[0]["name"].(string)
	if firstName != "operator-health" {
		t.Errorf("first validator = %q, want %q", firstName, "operator-health")
	}

	// Last validator should be the new external one (appended)
	lastName, _ := cat.Validators[len(cat.Validators)-1]["name"].(string)
	if lastName != "new-custom-validator" {
		t.Errorf("last validator = %q, want %q", lastName, "new-custom-validator")
	}

	// Overridden operator-health should have external image
	firstImage, _ := cat.Validators[0]["image"].(string)
	if firstImage != "example.com/custom/deployment:v2.0.0" {
		t.Errorf("operator-health image = %q, want %q", firstImage, "example.com/custom/deployment:v2.0.0")
	}
}

// TestDataProvider_HonorsContextCancellation pins acceptance criterion #6 of
// issue #1109: a caller that cancels its context mid-read sees
// context.Canceled propagate back rather than blocking until the read
// completes. Run separately for each in-tree implementation so a future
// refactor that drops the guard on one but not the other gets caught.
func TestDataProvider_HonorsContextCancellation(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(providertest.EmptyRegistryYAML),
	})

	embedded := NewEmbeddedDataProvider(GetEmbeddedFS(), ".")
	layered, err := NewLayeredDataProvider(t.Context(), embedded, LayeredProviderConfig{ExternalDir: tmpDir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}

	cases := []struct {
		name string
		dp   DataProvider
	}{
		{"embedded", embedded},
		{"layered", layered},
	}

	for _, tc := range cases {
		t.Run(tc.name+"/ReadFile", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			_, err := tc.dp.ReadFile(ctx, "registry.yaml")
			if !stderrors.Is(err, context.Canceled) {
				t.Errorf("ReadFile with canceled ctx returned %v, want context.Canceled", err)
			}
		})

		t.Run(tc.name+"/WalkDir", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			err := tc.dp.WalkDir(ctx, ".", func(string, fs.DirEntry, error) error { return nil })
			if !stderrors.Is(err, context.Canceled) {
				t.Errorf("WalkDir with canceled ctx returned %v, want context.Canceled", err)
			}
		})
	}
}

// cancelAfterFirstErrCheck reports no error on its first Err call and
// context.Canceled after that.
type cancelAfterFirstErrCheck struct {
	context.Context
	checks atomic.Int32
}

func (c *cancelAfterFirstErrCheck) Err() error {
	if c.checks.Add(1) == 1 {
		return nil
	}
	return context.Canceled
}

// TestLayeredDataProvider_MergeCacheRetriesCanceledLoad checks that a merge
// aborted by its caller's context is not cached, so a long-lived provider
// serves the next caller instead of replaying the cancellation.
func TestLayeredDataProvider_MergeCacheRetriesCanceledLoad(t *testing.T) {
	registry := "apiVersion: " + ComponentRegistryAPIVersion + "\nkind: ComponentRegistry\ncomponents:\n" +
		"  - name: external-only\n    displayName: External Only\n"
	catalog := "apiVersion: validator.nvidia.com/v1alpha1\nkind: ValidatorCatalog\nvalidators:\n" +
		"  - name: external-validator\n"

	tests := []struct {
		name string
		file string
		want string
	}{
		{name: "registry", file: registryFileName, want: "external-only"},
		{name: "validator catalog", file: catalogFileName, want: "external-validator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := providertest.WriteDir(t, map[string][]byte{
				registryFileName: []byte(registry),
				catalogFileName:  []byte(catalog),
			})
			provider, err := NewLayeredDataProvider(
				t.Context(),
				NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
				LayeredProviderConfig{ExternalDir: tmpDir},
			)
			if err != nil {
				t.Fatalf("NewLayeredDataProvider() error = %v", err)
			}

			// The context ends after ReadFile's own entry check, while the
			// merge is reading the embedded file.
			canceled := &cancelAfterFirstErrCheck{Context: t.Context()}
			if _, cancelErr := provider.ReadFile(canceled, tt.file); !stderrors.Is(cancelErr, context.Canceled) {
				t.Fatalf("ReadFile(canceled ctx) error = %v, want context.Canceled", cancelErr)
			}

			data, err := provider.ReadFile(t.Context(), tt.file)
			if err != nil {
				t.Fatalf("ReadFile() after canceled load error = %v, want the merge to rerun", err)
			}
			if !strings.Contains(string(data), tt.want) {
				t.Errorf("merged %s does not contain %q", tt.file, tt.want)
			}
		})
	}
}

// TestLayeredDataProvider_MergeCacheKeepsDeterministicError checks that a
// failure caused by the catalog itself stays cached rather than being
// recomputed on every read.
func TestLayeredDataProvider_MergeCacheKeepsDeterministicError(t *testing.T) {
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		registryFileName: []byte("apiVersion: aicr.run/v9\nkind: ComponentRegistry\ncomponents: []\n"),
	})
	provider, err := NewLayeredDataProvider(
		t.Context(),
		NewEmbeddedDataProvider(GetEmbeddedFS(), "."),
		LayeredProviderConfig{ExternalDir: tmpDir},
	)
	if err != nil {
		t.Fatalf("NewLayeredDataProvider() error = %v", err)
	}

	if _, err := provider.ReadFile(t.Context(), registryFileName); err == nil {
		t.Fatal("ReadFile() error = nil, want unsupported apiVersion rejection")
	}

	fixed := "apiVersion: " + ComponentRegistryAPIVersion + "\nkind: ComponentRegistry\ncomponents: []\n"
	if err := os.WriteFile(filepath.Join(tmpDir, registryFileName), []byte(fixed), 0o600); err != nil {
		t.Fatalf("rewrite registry: %v", err)
	}
	if _, err := provider.ReadFile(t.Context(), registryFileName); err == nil {
		t.Fatal("ReadFile() error = nil after rewrite, want the first deterministic error to stay cached")
	}
}

func TestMergeCacheGet(t *testing.T) {
	transient := aicrerrors.Wrap(aicrerrors.ErrCodeTimeout, "read interrupted", context.Canceled)
	deadline := aicrerrors.Wrap(aicrerrors.ErrCodeTimeout, "read interrupted", context.DeadlineExceeded)
	invalid := aicrerrors.New(aicrerrors.ErrCodeInvalidRequest, "malformed registry")

	tests := []struct {
		name      string
		firstErr  error
		wantCalls int
	}{
		{name: "success is cached", wantCalls: 1},
		{name: "deterministic error is cached", firstErr: invalid, wantCalls: 1},
		{name: "cancellation is retried", firstErr: transient, wantCalls: 2},
		{name: "deadline is retried", firstErr: deadline, wantCalls: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var cache mergeCache
			calls := 0
			merge := func() ([]byte, error) {
				calls++
				if calls == 1 && tt.firstErr != nil {
					return nil, tt.firstErr
				}
				return []byte("merged"), nil
			}

			_, firstErr := cache.get(merge)
			if !stderrors.Is(firstErr, tt.firstErr) {
				t.Fatalf("first get() error = %v, want %v", firstErr, tt.firstErr)
			}
			data, secondErr := cache.get(merge)
			if calls != tt.wantCalls {
				t.Errorf("merge ran %d times, want %d", calls, tt.wantCalls)
			}
			if tt.wantCalls == 1 {
				if !stderrors.Is(secondErr, tt.firstErr) {
					t.Errorf("second get() error = %v, want cached %v", secondErr, tt.firstErr)
				}
				return
			}
			if secondErr != nil || string(data) != "merged" {
				t.Errorf("second get() = %q, %v; want merged result", data, secondErr)
			}
		})
	}
}

func TestMergeCacheGetConcurrentCallersShareOneMerge(t *testing.T) {
	const callers = 16
	// contentionWindow is how long the first merge stays blocked so the other
	// callers reach get while it is in flight. Without the lock they all enter
	// the merge and release it early.
	const contentionWindow = 200 * time.Millisecond
	var cache mergeCache
	var calls atomic.Int32
	entered := make(chan struct{})
	everyoneEntered := make(chan struct{})
	release := make(chan struct{})

	var done sync.WaitGroup
	results := make([][]byte, callers)
	errs := make([]error, callers)
	for i := range callers {
		done.Add(1)
		go func() {
			defer done.Done()
			results[i], errs[i] = cache.get(func() ([]byte, error) {
				switch calls.Add(1) {
				case 1:
					close(entered)
				case callers:
					close(everyoneEntered)
				}
				<-release
				return []byte("merged"), nil
			})
		}()
	}
	<-entered
	select {
	case <-everyoneEntered:
	case <-time.After(contentionWindow):
	}
	close(release)
	done.Wait()

	if got := calls.Load(); got != 1 {
		t.Errorf("merge ran %d times for %d concurrent callers, want 1", got, callers)
	}
	for i := range callers {
		if errs[i] != nil || string(results[i]) != "merged" {
			t.Errorf("caller %d got %q, %v; want the shared merged result", i, results[i], errs[i])
		}
	}
}

// An external entry replaces the embedded one whole. An entry copied before
// registry entries carried inferenceGateway would otherwise make the gateway it
// replaces stop being one, and the inference-gateway check skip; through v1.x
// it keeps the embedded declaration and warns.
func TestMergeRegistriesKeepsAReplacedGatewayDeclaration(t *testing.T) {
	var seen []deprecation.Notice
	previous := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) { seen = append(seen, n) }
	t.Cleanup(func() { warnDeprecated = previous })

	declared := &InferenceGatewayConfig{GatewayClass: "embedded-class"}
	embedded := &ComponentRegistry{Components: []ComponentConfig{
		{Name: "gw", InferenceGateway: declared},
		{Name: "plain"},
	}}
	own := &InferenceGatewayConfig{GatewayClass: "external-class"}
	tests := []struct {
		name        string
		external    []ComponentConfig
		want        map[string]*InferenceGatewayConfig
		wantNotices int
	}{
		{"a copy without the declaration keeps the embedded one",
			[]ComponentConfig{{Name: "gw"}}, map[string]*InferenceGatewayConfig{"gw": declared}, 1},
		{"a copy with its own declaration keeps its own",
			[]ComponentConfig{{Name: "gw", InferenceGateway: own}}, map[string]*InferenceGatewayConfig{"gw": own}, 0},
		{"replacing a component that is not a gateway says nothing",
			[]ComponentConfig{{Name: "plain"}}, map[string]*InferenceGatewayConfig{"gw": declared, "plain": nil}, 0},
		{"a new component is not given one",
			[]ComponentConfig{{Name: "new"}}, map[string]*InferenceGatewayConfig{"new": nil}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			seen = nil
			merged := mergeRegistries(embedded, &ComponentRegistry{Components: tt.external})
			for name, want := range tt.want {
				var got *InferenceGatewayConfig
				for i := range merged.Components {
					if merged.Components[i].Name == name {
						got = merged.Components[i].InferenceGateway
					}
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s inferenceGateway = %+v, want %+v", name, got, want)
				}
			}
			wrongNotice := tt.wantNotices == 1 && len(seen) == 1 &&
				(seen[0].RemovedIn != "v2.0.0" || seen[0].Anchor != inferenceGatewayOverrideAnchor)
			if len(seen) != tt.wantNotices || wrongNotice {
				t.Errorf("notices = %+v, want %d", seen, tt.wantNotices)
			}
		})
	}

	t.Run("the kept declaration is a copy", func(t *testing.T) {
		merged := mergeRegistries(embedded, &ComponentRegistry{Components: []ComponentConfig{{Name: "gw"}}})
		merged.Components[0].InferenceGateway.GatewayClass = "changed"
		if declared.GatewayClass != "embedded-class" {
			t.Error("the merged registry shares the embedded declaration")
		}
	})
}
