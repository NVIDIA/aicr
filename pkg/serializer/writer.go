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
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"sort"
	"strings"
	"text/tabwriter"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/internal/termtext"
	"aicr.run/pkg/k8s/pod"
)

// Format represents the output format type
type Format string

const (
	// FormatJSON outputs data in JSON format
	FormatJSON Format = "json"
	// FormatYAML outputs data in YAML format
	FormatYAML Format = "yaml"
	// FormatTable outputs data in table format
	FormatTable Format = "table"
)

const defaultValueKey = "value"

// outputFileMode is the mode os.Create gives a new file, before umask.
const outputFileMode = 0o666

func (f Format) IsUnknown() bool {
	switch f {
	case FormatJSON, FormatYAML, FormatTable:
		return false
	default:
		return true
	}
}

// SupportedFormats returns a list of all supported output formats
// for serialization.
func SupportedFormats() []string {
	return []string{
		string(FormatJSON),
		string(FormatYAML),
		string(FormatTable),
	}
}

// Writer handles serialization of configuration data to various formats.
// Close must be called to release file handles when using NewFileWriterOrStdout.
type Writer struct {
	format Format
	output io.Writer
	closer io.Closer

	// truncate empties a file destination before its first write. The file
	// is opened without truncating, so a caller that fails before Serialize
	// keeps what the file held.
	truncate func() error
}

// NewWriter creates a new Writer with the specified format and output destination.
// If output is nil, os.Stdout will be used.
// If format is unknown, defaults to JSON format.
func NewWriter(format Format, output io.Writer) *Writer {
	if output == nil {
		output = os.Stdout
	}
	if format.IsUnknown() {
		slog.Warn("unknown format, defaulting to JSON", "format", format)
		format = FormatJSON
	}
	return &Writer{
		format: format,
		output: output,
	}
}

// NewFileWriterOrStdout creates a new Writer that outputs to the specified file path in the given format.
// If path is empty or "-", writes to stdout.
// Returns an error if the path is invalid or the file cannot be created.
// Remember to call Close() on the returned Writer to ensure the file is properly closed.
//
// Supports ConfigMap URIs in the format cm://namespace/name for Kubernetes ConfigMap output;
// ConfigMap destinations use the default kubeconfig discovery. Use
// NewFileWriterOrStdoutWithKubeconfig to write ConfigMaps with an explicit kubeconfig path
// (e.g., for multi-cluster workflows where reads and writes target different clusters).
func NewFileWriterOrStdout(format Format, path string) (Serializer, error) {
	return NewFileWriterOrStdoutWithKubeconfig(format, path, "")
}

// NewFileWriterOrStdoutWithKubeconfig is identical to NewFileWriterOrStdout but
// threads an explicit kubeconfig path through to the ConfigMap writer when the
// destination is a ConfigMap URI (cm://namespace/name). For file and stdout
// destinations the kubeconfig argument is ignored.
//
// Pair with serializer.FromFileWithKubeconfig so reads and writes of ConfigMap
// destinations use the same kubeconfig in multi-cluster workflows.
func NewFileWriterOrStdoutWithKubeconfig(format Format, path, kubeconfig string) (Serializer, error) {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" || trimmed == "-" || trimmed == StdoutURI {
		return NewStdoutWriter(format), nil
	}

	// Check for ConfigMap URI (cm://namespace/name)
	if strings.HasPrefix(trimmed, ConfigMapURIScheme) {
		namespace, name, err := pod.ParseConfigMapURI(trimmed)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, fmt.Sprintf("invalid ConfigMap URI %q", trimmed), err)
		}
		return NewConfigMapWriterWithKubeconfig(namespace, name, kubeconfig, format), nil
	}

	file, truncate, err := openOutputFile(trimmed)
	if err != nil {
		return nil, err
	}

	if format.IsUnknown() {
		slog.Warn("unknown format, defaulting to JSON", "format", format)
		format = FormatJSON
	}

	return &Writer{
		format:   format,
		output:   file,
		closer:   file,
		truncate: truncate,
	}, nil
}

// openOutputFile opens path for writing without truncating it and returns
// the truncation to run before the first write, so a caller that fails
// before writing leaves an existing file as it was. The truncation is nil
// for anything but a regular file: only that holds earlier content, and
// ftruncate on a device or pipe (/dev/null, /dev/stdout, a FIFO) fails with
// EINVAL on Linux.
func openOutputFile(path string) (*os.File, func() error, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE, outputFileMode)
	if err != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to create output file %q", path), err)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, fmt.Sprintf("failed to stat output file %q", path), err)
	}
	if !info.Mode().IsRegular() {
		return file, nil, nil
	}
	return file, func() error {
		if truncErr := file.Truncate(0); truncErr != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to truncate output file", truncErr)
		}
		return nil
	}, nil
}

// NewStdoutWriter creates a new Writer that outputs to stdout in the specified format.
func NewStdoutWriter(format Format) *Writer {
	if format.IsUnknown() {
		slog.Warn("unknown format, defaulting to JSON", "format", format)
		format = FormatJSON
	}
	return &Writer{
		format: format,
		output: os.Stdout,
	}
}

// Close releases any resources associated with the Writer.
// It should be called when done writing, especially for file-based writers.
// Idempotent: subsequent calls are no-ops.
func (w *Writer) Close() error {
	if w.closer == nil {
		return nil
	}
	closer := w.closer
	w.closer = nil // mark closed first so retries no-op even if Close panics
	if err := closer.Close(); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to close writer", err)
	}
	return nil
}

// Serialize outputs the given configuration data in the configured format.
// Serialize writes the configuration data in the specified format.
// Context is provided for consistency with the Serializer interface,
// but is not actively used for file/stdout writes (which are fast and blocking).
func (w *Writer) Serialize(ctx context.Context, config any) error {
	if w.truncate != nil {
		truncate := w.truncate
		w.truncate = nil
		if err := truncate(); err != nil {
			return err
		}
	}
	switch w.format {
	case FormatJSON:
		return w.serializeJSON(config)
	case FormatYAML:
		return w.serializeYAML(config)
	case FormatTable:
		return w.serializeTable(config)
	default:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unsupported format: %s", w.format))
	}
}

func (w *Writer) serializeJSON(config any) error {
	encoder := json.NewEncoder(w.output)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(config); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to serialize to JSON", err)
	}
	return nil
}

func (w *Writer) serializeYAML(config any) error {
	out, err := MarshalYAMLDeterministic(config)
	if err != nil {
		return err
	}
	if _, err := w.output.Write(out); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to write YAML", err)
	}
	return nil
}

func (w *Writer) serializeTable(config any) error {
	flat := make(map[string]any)
	flattenValue(flat, reflect.ValueOf(config), "")
	if len(flat) == 0 {
		fmt.Fprintln(w.output, "<empty>")
		return nil
	}

	keys := make([]string, 0, len(flat))
	for k := range flat {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	tw := tabwriter.NewWriter(w.output, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintln(tw, "-----\t-----")
	for _, key := range keys {
		fmt.Fprintf(tw, "%s\t%s\n", key, termtext.Escape(fmt.Sprint(flat[key])))
	}
	return tw.Flush()
}

func flattenValue(out map[string]any, val reflect.Value, prefix string) {
	if !val.IsValid() {
		return
	}

	for val.Kind() == reflect.Pointer || val.Kind() == reflect.Interface {
		if val.IsNil() {
			if prefix != "" {
				out[prefix] = nil
			}
			return
		}
		val = val.Elem()
	}

	//nolint:exhaustive // We handle the common cases explicitly; all others go to default
	switch val.Kind() {
	case reflect.Struct:
		typ := val.Type()
		for i := 0; i < val.NumField(); i++ {
			field := typ.Field(i)
			if !field.IsExported() {
				continue
			}
			key := joinKey(prefix, field.Name)
			flattenValue(out, val.Field(i), key)
		}
	case reflect.Map:
		// Render maps as a single-line compact-JSON value rather than
		// exploding every key into its own row. Deeply nested values.yaml
		// fragments would otherwise flood the table, and a raw %v dump of a
		// nested map breaks the FIELD/VALUE columns (issue #1383). An empty
		// top-level map yields no rows so the caller prints "<empty>".
		if prefix == "" && val.Len() == 0 {
			return
		}
		storeTableLeaf(out, prefix, compactJSONLeaf(val))
	case reflect.Slice, reflect.Array:
		// Slices of structs (e.g. []ComponentRef) still recurse so each
		// element's scalar fields get their own row; slices of scalars
		// (e.g. deploymentOrder) collapse to one compact-JSON value.
		if val.Len() > 0 && derefedKind(val.Index(0)) == reflect.Struct {
			for i := 0; i < val.Len(); i++ {
				key := joinKey(prefix, fmt.Sprintf("[%d]", i))
				flattenValue(out, val.Index(i), key)
			}
		} else {
			// An empty top-level slice yields no rows so the caller prints
			// "<empty>"; a nested empty slice still renders as "[]".
			if prefix == "" && val.Len() == 0 {
				return
			}
			storeTableLeaf(out, prefix, compactJSONLeaf(val))
		}
	default:
		// Scalars render natively; a string with an embedded newline, tab, or
		// carriage return is JSON-escaped so it can't shatter the tabwriter
		// FIELD/VALUE columns.
		if s, ok := val.Interface().(string); ok && strings.ContainsAny(s, "\n\r\t") {
			storeTableLeaf(out, prefix, compactJSONLeaf(val))
		} else {
			storeTableLeaf(out, prefix, val.Interface())
		}
	}
}

// storeTableLeaf records a flattened leaf, substituting defaultValueKey when
// the value sits at the root (no prefix).
func storeTableLeaf(out map[string]any, prefix string, v any) {
	if prefix == "" {
		prefix = defaultValueKey
	}
	out[prefix] = v
}

// compactJSONLeaf renders a non-scalar (or multi-line) value as single-line
// JSON so the table's FIELD/VALUE columns stay intact. Falls back to %v when
// the value cannot be marshaled (e.g. a map with non-string keys).
func compactJSONLeaf(val reflect.Value) string {
	b, err := json.Marshal(val.Interface())
	if err != nil {
		return fmt.Sprintf("%v", val.Interface())
	}
	return string(b)
}

// derefedKind returns the underlying kind of v after unwrapping pointers and
// interfaces; reflect.Invalid for a nil along the way.
func derefedKind(v reflect.Value) reflect.Kind {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Invalid
		}
		v = v.Elem()
	}
	return v.Kind()
}

func joinKey(prefix, suffix string) string {
	if prefix == "" {
		return suffix
	}
	if suffix == "" {
		return prefix
	}
	return prefix + "." + suffix
}

// serializeJSON serializes data to JSON format and returns the bytes.
// This is used by ConfigMapWriter to serialize data without needing an io.Writer.
func serializeJSON(data any) ([]byte, error) {
	content, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to serialize to JSON", err)
	}
	return content, nil
}

// serializeYAML serializes data to YAML format and returns the bytes.
// This is used by ConfigMapWriter to serialize data without needing an io.Writer.
func serializeYAML(data any) ([]byte, error) {
	return MarshalYAMLDeterministic(data)
}

// serializeTable serializes data to table format and returns the bytes.
// This is used by ConfigMapWriter to serialize data without needing an io.Writer.
func serializeTable(data any) ([]byte, error) {
	flat := make(map[string]any)
	flattenValue(flat, reflect.ValueOf(data), "")
	if len(flat) == 0 {
		return []byte("<empty>\n"), nil
	}

	keys := make([]string, 0, len(flat))
	for k := range flat {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var builder strings.Builder
	tw := tabwriter.NewWriter(&builder, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "FIELD\tVALUE")
	fmt.Fprintln(tw, "-----\t-----")
	for _, key := range keys {
		fmt.Fprintf(tw, "%s\t%s\n", key, termtext.Escape(fmt.Sprint(flat[key])))
	}
	if err := tw.Flush(); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to flush table", err)
	}
	return []byte(builder.String()), nil
}

// WriteToFile writes data to a file at the specified path.
// This is a convenience function for writing raw byte data to a file.
// The file is created with 0644 permissions.
func WriteToFile(path string, data []byte) (err error) {
	file, err := os.Create(path)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to create file", err)
	}
	defer func() {
		closeErr := file.Close()
		if err == nil && closeErr != nil {
			err = errors.Wrap(errors.ErrCodeInternal, "failed to close file", closeErr)
		}
	}()

	if _, err := file.Write(data); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to write data", err)
	}

	return nil
}
