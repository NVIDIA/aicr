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
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
	"aicr.run/pkg/k8s/client"
	"aicr.run/pkg/k8s/labels"
	"aicr.run/pkg/measurement"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	accorev1 "k8s.io/client-go/applyconfigurations/core/v1"
)

// ConfigMapWriter writes serialized data to a Kubernetes ConfigMap.
// The ConfigMap is created if it doesn't exist, or updated if it does.
//
// When kubeconfig is non-empty, the writer uses that kubeconfig path to
// build its Kubernetes client; otherwise it uses the singleton client
// resolved from in-cluster config / KUBECONFIG env / ~/.kube/config.
type ConfigMapWriter struct {
	namespace  string
	name       string
	kubeconfig string
	format     Format
	runID      string
}

// NewConfigMapWriter creates a new ConfigMapWriter that writes to the specified
// namespace and ConfigMap name in the given format. The writer uses the default
// kubeconfig discovery (KUBECONFIG env, then ~/.kube/config).
//
// Use NewConfigMapWriterWithKubeconfig to write with an explicit kubeconfig path
// (e.g., for multi-cluster workflows where reads and writes target different clusters).
func NewConfigMapWriter(namespace, name string, format Format) *ConfigMapWriter {
	return NewConfigMapWriterWithKubeconfig(namespace, name, "", format)
}

// NewConfigMapWriterWithKubeconfig creates a ConfigMapWriter that authenticates
// against the cluster identified by the given kubeconfig path. An empty
// kubeconfig falls back to the singleton client (default discovery).
func NewConfigMapWriterWithKubeconfig(namespace, name, kubeconfig string, format Format) *ConfigMapWriter {
	if format.IsUnknown() {
		slog.Warn("unknown format, defaulting to JSON", "format", format)
		format = FormatJSON
	}
	return &ConfigMapWriter{
		namespace:  namespace,
		name:       name,
		kubeconfig: kubeconfig,
		format:     format,
	}
}

// WithRunID sets the run ID Serialize records in the labels.RunID annotation,
// and returns w. An empty runID records none, and clears one an earlier write
// recorded.
func (w *ConfigMapWriter) WithRunID(runID string) *ConfigMapWriter {
	w.runID = runID
	return w
}

// measurementProvider exposes snapshot measurements for per-measurement size
// diagnostics without coupling pkg/serializer to pkg/snapshotter.
type measurementProvider interface {
	GetMeasurements() []*measurement.Measurement
}

// Serialize writes the snapshot data to a ConfigMap.
// The ConfigMap will have:
// - data.snapshot.{yaml|json}: The serialized snapshot content
// - data.format: The format used (yaml or json)
// - data.timestamp: ISO 8601 timestamp of when the snapshot was created
// - the labels.RunID annotation, when WithRunID set one
func (w *ConfigMapWriter) Serialize(ctx context.Context, snapshot any) error {
	// Serialize snapshot to bytes using appropriate format before contacting
	// the API server so oversized payloads fail early with a clear cause.
	content, extension, err := serializeForConfigMap(w.format, snapshot)
	if err != nil {
		return err
	}

	// Extract metadata from snapshot if it has a header
	var snapshotVersion string
	var snapshotKind string
	var snapshotTimestamp string

	// Try to extract header information if snapshot implements it
	if headerData, ok := snapshot.(interface {
		GetKind() header.Kind
		GetMetadata() map[string]string
	}); ok {
		snapshotKind = headerData.GetKind().String()
		metadata := headerData.GetMetadata()
		if v, exists := metadata["version"]; exists {
			snapshotVersion = v
		}
		if ts, exists := metadata["timestamp"]; exists {
			snapshotTimestamp = ts
		}
	}

	// Use defaults if not available from header
	if snapshotVersion == "" {
		snapshotVersion = "unknown"
	}
	if snapshotKind == "" {
		snapshotKind = header.KindSnapshot.String()
	}
	if snapshotTimestamp == "" {
		snapshotTimestamp = time.Now().UTC().Format(time.RFC3339)
	}

	// Create ConfigMap data
	dataKey := fmt.Sprintf("snapshot.%s", extension)
	configMapData := map[string]string{
		dataKey:     string(content),
		"format":    string(w.format),
		"timestamp": snapshotTimestamp,
	}

	if sizeErr := checkConfigMapSize(configMapData, snapshot, w.format); sizeErr != nil {
		return sizeErr
	}

	// Create context with timeout for Kubernetes API operations
	// Use longer timeout to accommodate rate limiter after heavy API usage
	writeCtx, cancel := context.WithTimeout(ctx, defaults.ConfigMapWriteTimeout)
	defer cancel()

	// GetKubeClientWithConfig delegates to the singleton on empty/whitespace
	// kubeconfig, so the dispatch lives in exactly one place — same pattern
	// as reader.go's ConfigMap read path.
	k8sClient, config, err := client.GetKubeClientWithConfig(w.kubeconfig)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to get kubernetes client")
	}

	// Log authentication context for audit
	authInfo := "default"
	switch {
	case config.AuthProvider != nil:
		authInfo = config.AuthProvider.Name
	case config.ExecProvider != nil:
		authInfo = "exec"
	case config.BearerToken != "":
		authInfo = "bearer-token"
	case config.CertData != nil:
		authInfo = "cert"
	}

	slog.Info("configmap operation",
		"namespace", w.namespace,
		"name", w.name,
		"auth_method", authInfo,
		"format", w.format)

	configMap := w.applyConfiguration(snapshotKind, snapshotVersion, configMapData)

	// Use Server-Side Apply for atomic create-or-update operation
	// This eliminates race conditions from the previous Get-then-Update pattern
	// Force allows taking ownership from previous field managers (aicr CLI vs agent)
	slog.Info("applying ConfigMap",
		"namespace", w.namespace,
		"name", w.name,
		"format", w.format)

	_, err = k8sClient.CoreV1().ConfigMaps(w.namespace).Apply(
		writeCtx,
		configMap,
		metav1.ApplyOptions{
			FieldManager: "aicr",
			Force:        true,
		},
	)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to apply ConfigMap", err)
	}

	return nil
}

// serializeForConfigMap encodes data in format and returns its bytes and file
// extension.
func serializeForConfigMap(format Format, data any) ([]byte, string, error) {
	var content []byte
	var extension string
	var err error
	switch format {
	case FormatJSON:
		content, err = serializeJSON(data)
		extension = "json"
	case FormatYAML:
		content, err = serializeYAML(data)
		extension = "yaml"
	case FormatTable:
		content, err = serializeTable(data)
		extension = "txt"
	default:
		return nil, "", errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unsupported format for ConfigMap: %s", format))
	}
	if err != nil {
		return nil, "", errors.Wrap(errors.ErrCodeInternal, "failed to serialize snapshot", err)
	}
	return content, extension, nil
}

// checkConfigMapSize verifies that the sum of ConfigMap data value sizes does
// not exceed Kubernetes' 1 MiB limit (defaults.ConfigMapMaxBytes). When it
// does, the returned ErrCodeInvalidRequest includes per-measurement sizes (when
// available) and names local agent mode as the way to write a file.
func checkConfigMapSize(data map[string]string, snapshot any, format Format) error {
	total := 0
	for _, v := range data {
		total += len(v)
	}
	if total <= defaults.ConfigMapMaxBytes {
		return nil
	}

	breakdown := measurementSizeBreakdown(snapshot, format)
	ctx := map[string]any{
		"bytes": total,
		"limit": defaults.ConfigMapMaxBytes,
	}
	var msg strings.Builder
	fmt.Fprintf(&msg, "snapshot ConfigMap payload is %d bytes, exceeding the Kubernetes ConfigMap limit of %d bytes (1 MiB)",
		total, defaults.ConfigMapMaxBytes)
	if breakdown != "" {
		fmt.Fprintf(&msg, "; measurement sizes: %s", breakdown)
		ctx["measurements"] = breakdown
	}
	msg.WriteString("; in Job mode the result is always staged in a ConfigMap, so rerun in local agent mode (AICR_AGENT_MODE=true aicr snapshot -o <path>) to write a file, or reduce per-node label/group diversity if NodeTopology is largest (note: file-based validation also enforces a 1 MiB read limit)")
	return errors.NewWithContext(errors.ErrCodeInvalidRequest, msg.String(), ctx)
}

type measurementSize struct {
	name  string
	bytes int
}

// measurementSizeBreakdown returns a largest-first comma-separated summary of
// serialized byte sizes per measurement (e.g. "NodeTopology=3103205B, K8s=13241B").
func measurementSizeBreakdown(snapshot any, format Format) string {
	provider, ok := snapshot.(measurementProvider)
	if !ok {
		return ""
	}
	measurements := provider.GetMeasurements()
	if len(measurements) == 0 {
		return ""
	}
	sizes := make([]measurementSize, 0, len(measurements))
	for _, m := range measurements {
		if m == nil {
			continue
		}
		b, _, err := serializeForConfigMap(format, m)
		if err != nil {
			continue
		}
		sizes = append(sizes, measurementSize{name: string(m.Type), bytes: len(b)})
	}
	if len(sizes) == 0 {
		return ""
	}
	sort.Slice(sizes, func(i, j int) bool {
		if sizes[i].bytes != sizes[j].bytes {
			return sizes[i].bytes > sizes[j].bytes
		}
		return sizes[i].name < sizes[j].name
	})
	parts := make([]string, len(sizes))
	for i, s := range sizes {
		parts[i] = fmt.Sprintf("%s=%dB", s.name, s.bytes)
	}
	return strings.Join(parts, ", ")
}

// applyConfiguration builds the server-side apply configuration Serialize
// sends.
func (w *ConfigMapWriter) applyConfiguration(kind, version string, data map[string]string) *accorev1.ConfigMapApplyConfiguration {
	configMap := accorev1.ConfigMap(w.name, w.namespace).
		WithLabels(map[string]string{
			"app.kubernetes.io/name":      "aicr",
			"app.kubernetes.io/component": kind,
			"app.kubernetes.io/version":   version,
		}).
		WithData(data)
	// An annotation, not a label, so no run-scoped cleanup selector can match a
	// caller-named ConfigMap. Server-side apply drops a field this manager no
	// longer sends, so an unstamped write also clears an earlier run's stamp.
	if w.runID != "" {
		configMap = configMap.WithAnnotations(map[string]string{labels.RunID: w.runID})
	}
	return configMap
}

// Close is a no-op for ConfigMapWriter as there are no resources to release.
// This method exists to satisfy the Closer interface.
func (w *ConfigMapWriter) Close() error {
	return nil
}
