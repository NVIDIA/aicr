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

package serializer

import (
	"bytes"
	"context"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// hasErrorCode checks if an error contains a StructuredError with the given code.
func hasErrorCode(err error, code errors.ErrorCode) bool {
	if structuredErr, ok := stderrors.AsType[*errors.StructuredError](err); ok {
		return structuredErr.Code == code
	}
	return false
}

func TestTemplateWriter_BasicExecution(t *testing.T) {
	// Create temp template file
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "test.tmpl")
	templateContent := `Name: {{ .Name }}
Count: {{ .Count }}`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	// Create writer with buffer output
	var buf bytes.Buffer
	writer := NewTemplateWriter(templatePath, &buf)

	// Test data
	data := struct {
		Name  string
		Count int
	}{
		Name:  "test-snapshot",
		Count: 42,
	}

	// Execute
	ctx := context.Background()
	if err := writer.Serialize(ctx, data); err != nil {
		t.Fatalf("Serialize failed: %v", err)
	}

	// Verify output
	expected := `Name: test-snapshot
Count: 42`
	if buf.String() != expected {
		t.Errorf("unexpected output:\ngot:  %q\nwant: %q", buf.String(), expected)
	}
}

func TestTemplateWriter_SprigFunctions(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "sprig.tmpl")
	// Test various sprig functions
	templateContent := `Upper: {{ .Name | upper }}
Default: {{ .Missing | default "fallback" }}
Join: {{ .Items | join "," }}`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	var buf bytes.Buffer
	writer := NewTemplateWriter(templatePath, &buf)

	data := struct {
		Name    string
		Missing string
		Items   []string
	}{
		Name:    "hello",
		Missing: "",
		Items:   []string{"a", "b", "c"},
	}

	ctx := context.Background()
	if err := writer.Serialize(ctx, data); err != nil {
		t.Fatalf("Serialize failed: %v", err)
	}

	expected := `Upper: HELLO
Default: fallback
Join: a,b,c`
	if buf.String() != expected {
		t.Errorf("unexpected output:\ngot:  %q\nwant: %q", buf.String(), expected)
	}
}

func TestTemplateWriter_FileNotFound(t *testing.T) {
	var buf bytes.Buffer
	writer := NewTemplateWriter("/nonexistent/path/template.tmpl", &buf)

	ctx := context.Background()
	err := writer.Serialize(ctx, struct{}{})
	if err == nil {
		t.Fatal("expected error for nonexistent template file")
	}

	if !hasErrorCode(err, errors.ErrCodeNotFound) {
		t.Errorf("expected ErrCodeNotFound, got: %v", err)
	}
}

func TestTemplateWriter_InvalidSyntax(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "invalid.tmpl")
	// Invalid template syntax (unclosed action)
	templateContent := `{{ .Name`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	var buf bytes.Buffer
	writer := NewTemplateWriter(templatePath, &buf)

	ctx := context.Background()
	err := writer.Serialize(ctx, struct{ Name string }{Name: "test"})
	if err == nil {
		t.Fatal("expected error for invalid template syntax")
	}

	if !hasErrorCode(err, errors.ErrCodeInvalidRequest) {
		t.Errorf("expected ErrCodeInvalidRequest, got: %v", err)
	}
}

func TestTemplateWriter_ExecutionError(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "exec_error.tmpl")
	// Template that will fail during execution (calling method on nil)
	templateContent := `{{ .NonExistent.Method }}`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	var buf bytes.Buffer
	writer := NewTemplateWriter(templatePath, &buf)

	ctx := context.Background()
	err := writer.Serialize(ctx, struct{}{})
	if err == nil {
		t.Fatal("expected error for template execution failure")
	}

	if !hasErrorCode(err, errors.ErrCodeInternal) {
		t.Errorf("expected ErrCodeInternal, got: %v", err)
	}
}

func TestTemplateWriter_OutputToFile(t *testing.T) {
	tmpDir := t.TempDir()

	// Create template
	templatePath := filepath.Join(tmpDir, "template.tmpl")
	templateContent := `Hello {{ .Name }}`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	// Create output file path
	outputPath := filepath.Join(tmpDir, "output.txt")

	writer, err := NewTemplateFileWriter(templatePath, outputPath)
	if err != nil {
		t.Fatalf("NewTemplateFileWriter failed: %v", err)
	}
	defer writer.Close()

	data := struct{ Name string }{Name: "World"}
	ctx := context.Background()
	if serializeErr := writer.Serialize(ctx, data); serializeErr != nil {
		t.Fatalf("Serialize failed: %v", serializeErr)
	}

	// Close to flush
	if closeErr := writer.Close(); closeErr != nil {
		t.Fatalf("Close failed: %v", closeErr)
	}

	// Read and verify
	content, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("failed to read output file: %v", err)
	}

	expected := "Hello World"
	if string(content) != expected {
		t.Errorf("unexpected file content:\ngot:  %q\nwant: %q", string(content), expected)
	}
}

func TestTemplateWriter_OutputToStdout(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "template.tmpl")
	templateContent := `Test`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	tests := []struct {
		name       string
		outputPath string
	}{
		{"empty path", ""},
		{"dash", "-"},
		{"stdout uri", StdoutURI},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			writer, err := NewTemplateFileWriter(templatePath, tt.outputPath)
			if err != nil {
				t.Fatalf("NewTemplateFileWriter failed: %v", err)
			}
			defer writer.Close()

			// Verify it's stdout (closer should be nil)
			if writer.closer != nil {
				t.Error("expected stdout writer to have nil closer")
			}
		})
	}
}

func TestValidateTemplateFile(t *testing.T) {
	tmpDir := t.TempDir()

	// Create a valid template file
	validPath := filepath.Join(tmpDir, "valid.tmpl")
	if err := os.WriteFile(validPath, []byte("{{ .Name }}"), 0o644); err != nil {
		t.Fatalf("failed to write valid template: %v", err)
	}

	tests := []struct {
		name    string
		path    string
		wantErr bool
		errCode errors.ErrorCode
	}{
		{
			name:    "valid file",
			path:    validPath,
			wantErr: false,
		},
		{
			name:    "nonexistent file",
			path:    filepath.Join(tmpDir, "nonexistent.tmpl"),
			wantErr: true,
			errCode: errors.ErrCodeNotFound,
		},
		{
			name:    "directory instead of file",
			path:    tmpDir,
			wantErr: true,
			errCode: errors.ErrCodeInvalidRequest,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTemplateFile(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateTemplateFile() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && !hasErrorCode(err, tt.errCode) {
				t.Errorf("ValidateTemplateFile() error code = %v, want %v", err, tt.errCode)
			}
		})
	}
}

func TestExecuteTemplateToBytes(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "template.tmpl")
	templateContent := `Name: {{ .Name }}, Count: {{ .Count }}`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	data := struct {
		Name  string
		Count int
	}{
		Name:  "test",
		Count: 5,
	}

	ctx := context.Background()
	result, err := ExecuteTemplateToBytes(ctx, templatePath, data)
	if err != nil {
		t.Fatalf("ExecuteTemplateToBytes failed: %v", err)
	}

	expected := "Name: test, Count: 5"
	if string(result) != expected {
		t.Errorf("unexpected result:\ngot:  %q\nwant: %q", string(result), expected)
	}
}

func TestTemplateWriter_ContextCanceled(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "template.tmpl")
	if err := os.WriteFile(templatePath, []byte("{{ .Name }}"), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	var buf bytes.Buffer
	writer := NewTemplateWriter(templatePath, &buf)

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Cancel immediately

	err := writer.Serialize(ctx, struct{ Name string }{Name: "test"})
	if err == nil {
		t.Fatal("expected error for canceled context")
	}

	// CANCELED, not TIMEOUT: this test previously pinned the latter, which
	// made a deliberate abort report transient and re-enterable by a caller's
	// retry loop. errors.IsTransient is the property that actually matters.
	if !hasErrorCode(err, errors.ErrCodeCanceled) {
		t.Errorf("expected ErrCodeCanceled, got: %v", err)
	}
	if errors.IsTransient(err) {
		t.Error("a canceled template execution reports transient; a retry loop would re-enter on an operator abort")
	}
}

func TestTemplateWriter_ComplexNestedData(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "nested.tmpl")
	templateContent := `{{- range .Measurements }}
Type: {{ .Type }}
{{- range .Subtypes }}
  Subtype: {{ .Name }}
{{- end }}
{{- end }}`
	if err := os.WriteFile(templatePath, []byte(templateContent), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	var buf bytes.Buffer
	writer := NewTemplateWriter(templatePath, &buf)

	// Simulate snapshot-like structure
	type Subtype struct {
		Name string
	}
	type Measurement struct {
		Type     string
		Subtypes []Subtype
	}
	data := struct {
		Measurements []Measurement
	}{
		Measurements: []Measurement{
			{
				Type: "GPU",
				Subtypes: []Subtype{
					{Name: "driver"},
					{Name: "devices"},
				},
			},
			{
				Type: "K8s",
				Subtypes: []Subtype{
					{Name: "version"},
				},
			},
		},
	}

	ctx := context.Background()
	if err := writer.Serialize(ctx, data); err != nil {
		t.Fatalf("Serialize failed: %v", err)
	}

	// Verify structure is preserved
	output := buf.String()
	if !strings.Contains(output, "Type: GPU") {
		t.Errorf("output missing GPU type: %s", output)
	}
	if !strings.Contains(output, "Subtype: driver") {
		t.Errorf("output missing driver subtype: %s", output)
	}
	if !strings.Contains(output, "Type: K8s") {
		t.Errorf("output missing K8s type: %s", output)
	}
}

func TestTemplateWriter_URLTemplate(t *testing.T) {
	// Create a test HTTP server that serves a template
	templateContent := `Name: {{ .Name }}, Count: {{ .Count }}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(templateContent))
	}))
	defer server.Close()

	var buf bytes.Buffer
	writer := NewTemplateWriter(server.URL, &buf)

	data := struct {
		Name  string
		Count int
	}{
		Name:  "url-test",
		Count: 99,
	}

	ctx := context.Background()
	if err := writer.Serialize(ctx, data); err != nil {
		t.Fatalf("Serialize with URL template failed: %v", err)
	}

	expected := "Name: url-test, Count: 99"
	if buf.String() != expected {
		t.Errorf("unexpected output:\ngot:  %q\nwant: %q", buf.String(), expected)
	}
}

func TestTemplateWriter_URLTemplateNotFound(t *testing.T) {
	// Create a test HTTP server that returns 404
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	var buf bytes.Buffer
	writer := NewTemplateWriter(server.URL+"/notfound", &buf)

	ctx := context.Background()
	err := writer.Serialize(ctx, struct{}{})
	if err == nil {
		t.Fatal("expected error for non-existent URL template")
	}

	if !hasErrorCode(err, errors.ErrCodeUnavailable) {
		t.Errorf("expected ErrCodeUnavailable, got: %v", err)
	}
}

func TestValidateTemplateFile_SkipsURLValidation(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{
			name:    "http URL skips validation",
			path:    "http://example.com/template.tmpl",
			wantErr: false,
		},
		{
			name:    "https URL skips validation",
			path:    "https://example.com/template.tmpl",
			wantErr: false,
		},
		{
			name:    "local file that doesn't exist returns error",
			path:    "/nonexistent/path/template.tmpl",
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTemplateFile(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateTemplateFile() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestExecuteTemplateToBytes_Errors(t *testing.T) {
	// Create a temp template file
	dir := t.TempDir()
	tmplPath := filepath.Join(dir, "test.tmpl")
	if err := os.WriteFile(tmplPath, []byte("Hello {{ .Name }}!"), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	tests := []struct {
		name         string
		templatePath string
		data         any
		wantContains string
		wantErr      bool
	}{
		{
			name:         "valid template",
			templatePath: tmplPath,
			data:         struct{ Name string }{Name: "World"},
			wantContains: "Hello World!",
		},
		{
			name:         "template file not found",
			templatePath: filepath.Join(dir, "nonexistent.tmpl"),
			data:         nil,
			wantErr:      true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ExecuteTemplateToBytes(context.Background(), tt.templatePath, tt.data)
			if (err != nil) != tt.wantErr {
				t.Errorf("ExecuteTemplateToBytes() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantContains != "" && !strings.Contains(string(got), tt.wantContains) {
				t.Errorf("ExecuteTemplateToBytes() = %q, want to contain %q", string(got), tt.wantContains)
			}
		})
	}
}

func TestValidateTemplateFile_Errors(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{
			name:    "nonexistent file",
			path:    "/tmp/claude/nonexistent-template-file.tmpl",
			wantErr: true,
		},
		{
			name:    "directory instead of file",
			path:    os.TempDir(),
			wantErr: true,
		},
		{
			name:    "URL skips validation",
			path:    "https://example.com/template.tmpl",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateTemplateFile(tt.path)
			if (err != nil) != tt.wantErr {
				t.Errorf("ValidateTemplateFile(%q) error = %v, wantErr %v", tt.path, err, tt.wantErr)
			}
		})
	}
}

func TestNewTemplateWriter_NilOutput(t *testing.T) {
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "test.tmpl")
	if err := os.WriteFile(templatePath, []byte("{{ .Name }}"), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	writer := NewTemplateWriter(templatePath, nil)
	if writer == nil {
		t.Fatal("expected non-nil writer")
	}
	// output should default to os.Stdout
	if writer.output != os.Stdout {
		t.Error("expected output to default to os.Stdout when nil is passed")
	}
}

func TestNewTemplateFileWriter_InvalidPath(t *testing.T) {
	_, err := NewTemplateFileWriter("template.tmpl", "/nonexistent-dir/subdir/output.txt")
	if err == nil {
		t.Fatal("expected error for invalid output path")
	}
	if !hasErrorCode(err, errors.ErrCodeInternal) {
		t.Errorf("expected ErrCodeInternal, got: %v", err)
	}
}

func TestExecuteTemplateToBytes_InvalidSyntax(t *testing.T) {
	dir := t.TempDir()
	tmplPath := filepath.Join(dir, "bad.tmpl")
	if err := os.WriteFile(tmplPath, []byte("{{ .Name"), 0o644); err != nil {
		t.Fatalf("failed to write template file: %v", err)
	}

	_, err := ExecuteTemplateToBytes(context.Background(), tmplPath, struct{ Name string }{Name: "test"})
	if err == nil {
		t.Fatal("expected error for invalid template syntax")
	}
	if !hasErrorCode(err, errors.ErrCodeInvalidRequest) {
		t.Errorf("expected ErrCodeInvalidRequest, got: %v", err)
	}
}

func TestExecuteTemplateToBytes_URL(t *testing.T) {
	// Create a test HTTP server that serves a template
	templateContent := `Result: {{ .Value }}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(templateContent))
	}))
	defer server.Close()

	data := struct {
		Value string
	}{
		Value: "from-url",
	}

	ctx := context.Background()
	result, err := ExecuteTemplateToBytes(ctx, server.URL, data)
	if err != nil {
		t.Fatalf("ExecuteTemplateToBytes with URL failed: %v", err)
	}

	expected := "Result: from-url"
	if string(result) != expected {
		t.Errorf("unexpected result:\ngot:  %q\nwant: %q", string(result), expected)
	}
}

// A non-regular destination cannot be truncated on Linux.
func TestNewTemplateFileWriter_NonRegularFile(t *testing.T) {
	templatePath := filepath.Join(t.TempDir(), "out.tmpl")
	if err := os.WriteFile(templatePath, []byte("text"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	writer, err := NewTemplateFileWriter(templatePath, os.DevNull)
	if err != nil {
		t.Fatalf("NewTemplateFileWriter() error = %v", err)
	}
	if err = writer.Serialize(context.Background(), map[string]string{}); err != nil {
		t.Errorf("Serialize() error = %v", err)
	}
	if err = writer.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestNewTemplateFileWriter_KeepsExistingFileUntilSerialize(t *testing.T) {
	dir := t.TempDir()
	templatePath := filepath.Join(dir, "out.tmpl")
	if err := os.WriteFile(templatePath, []byte("new"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	outputPath := filepath.Join(dir, "out.txt")
	const previous = "a longer document than the one written next"
	if err := os.WriteFile(outputPath, []byte(previous), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	writer, err := NewTemplateFileWriter(templatePath, outputPath)
	if err != nil {
		t.Fatalf("NewTemplateFileWriter() error = %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	got, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(got) != previous {
		t.Fatalf("file before Serialize = %q, want the previous content", got)
	}

	if err = writer.Serialize(context.Background(), map[string]string{}); err != nil {
		t.Fatalf("Serialize() error = %v", err)
	}
	if err = writer.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	got, err = os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if string(got) != "new" {
		t.Errorf("file after Serialize = %q, want %q", got, "new")
	}
}

// A template that cannot be loaded or parsed leaves an existing output file
// as it was.
func TestNewTemplateFileWriter_KeepsExistingFileWhenTheTemplateFails(t *testing.T) {
	tests := []struct {
		name     string
		template *string
		code     errors.ErrorCode
	}{
		{name: "unparsable template", template: ptr("{{ .Name"), code: errors.ErrCodeInvalidRequest},
		{name: "missing template", code: errors.ErrCodeNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			templatePath := filepath.Join(dir, "out.tmpl")
			if tt.template != nil {
				if err := os.WriteFile(templatePath, []byte(*tt.template), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
			}
			outputPath := filepath.Join(dir, "out.txt")
			const previous = "the previous document"
			if err := os.WriteFile(outputPath, []byte(previous), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}

			writer, err := NewTemplateFileWriter(templatePath, outputPath)
			if err != nil {
				t.Fatalf("NewTemplateFileWriter() error = %v", err)
			}
			err = writer.Serialize(context.Background(), map[string]string{})
			errorstest.WantReportedCode(t, err, tt.code)
			if err = writer.Close(); err != nil {
				t.Fatalf("Close() error = %v", err)
			}

			got, err := os.ReadFile(outputPath)
			if err != nil {
				t.Fatalf("ReadFile() error = %v", err)
			}
			if string(got) != previous {
				t.Errorf("file after a failed Serialize = %q, want the previous content", got)
			}
		})
	}
}

// Only the first Serialize truncates: a second truncation would drop the
// first document and leave the file offset past the new end.
func TestNewTemplateFileWriter_SecondSerializeAppends(t *testing.T) {
	dir := t.TempDir()
	templatePath := filepath.Join(dir, "out.tmpl")
	if err := os.WriteFile(templatePath, []byte("{{ .v }}\n"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	outputPath := filepath.Join(dir, "out.txt")
	if err := os.WriteFile(outputPath, []byte("a longer document than the two written next"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	writer, err := NewTemplateFileWriter(templatePath, outputPath)
	if err != nil {
		t.Fatalf("NewTemplateFileWriter() error = %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for _, v := range []string{"one", "two"} {
		if err = writer.Serialize(context.Background(), map[string]string{"v": v}); err != nil {
			t.Fatalf("Serialize(%q) error = %v", v, err)
		}
	}
	if err = writer.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	got, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	if want := "one\ntwo\n"; string(got) != want {
		t.Errorf("file after two Serialize calls = %q, want %q", got, want)
	}
}
