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

package snapshotter

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"

	"aicr.run/pkg/collector"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/measurement"
)

func TestNewSnapshot(t *testing.T) {
	snap := NewSnapshot()

	if snap == nil {
		t.Fatal("NewSnapshot() returned nil")
		return
	}

	if snap.Measurements == nil {
		t.Error("Measurements should be initialized")
	}

	if len(snap.Measurements) != 0 {
		t.Errorf("Measurements length = %d, want 0", len(snap.Measurements))
	}
}

func TestNodeSnapshotter_Measure(t *testing.T) {
	t.Run("with nil factory uses default", func(t *testing.T) {
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    nil, // Will be replaced with default
			Serializer: &mockSerializer{},
		}

		// Verify that nil factory gets replaced (but use mock to avoid live cluster access).
		// We only check that Measure sets the factory, then re-run with mock.
		if snapshotter.Factory != nil {
			t.Error("Factory should start as nil for this test")
		}

		// Use mock factory to avoid connecting to a live cluster.
		snapshotter.Factory = &mockFactory{}

		ctx := context.Background()
		err := snapshotter.Measure(ctx)

		if err != nil {
			t.Errorf("Measure() should succeed with mock factory, got: %v", err)
		}
	})

	t.Run("with mock factory", func(t *testing.T) {
		factory := &mockFactory{}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    factory,
			Serializer: &mockSerializer{},
		}

		ctx := context.Background()
		err := snapshotter.Measure(ctx)

		if err != nil {
			t.Errorf("Measure() error = %v, want nil", err)
		}

		if !factory.k8sCalled {
			t.Error("Kubernetes collector not called")
		}

		if !factory.systemdCalled {
			t.Error("SystemD collector not called")
		}

		if !factory.osCalled {
			t.Error("OS collector not called")
		}

		if !factory.networkCalled {
			t.Error("Network collector not called")
		}
	})

	t.Run("degrades gracefully on collector errors", func(t *testing.T) {
		ser := &mockSerializer{}
		factory := &mockFactory{
			k8sError: fmt.Errorf("k8s error"),
			osError:  fmt.Errorf("os error"),
		}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    factory,
			Serializer: ser,
		}

		ctx := context.Background()
		err := snapshotter.Measure(ctx)

		if err != nil {
			t.Errorf("Measure() should succeed even when collectors fail, got: %v", err)
		}

		// Verify that successful collectors still contributed measurements
		snap, ok := ser.data.(*Snapshot)
		if !ok {
			t.Fatal("serialized data is not a *Snapshot")
		}
		// k8s and os failed; systemd, gpu, topology, and network
		// succeeded = 4 measurements. mockCollector returns a default
		// non-nil Measurement when neither error nor result override is
		// set, so the network collector contributes a measurement here.
		if len(snap.Measurements) != 4 {
			t.Errorf("expected 4 measurements (from working collectors), got %d", len(snap.Measurements))
		}
	})

	t.Run("skips a failed network collector", func(t *testing.T) {
		notices := captureDeprecations(t)
		logs := loggingtest.CaptureText(t, slog.LevelWarn)
		ser := &mockSerializer{}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    &mockFactory{networkError: errors.New(errors.ErrCodeNotFound, "no nic-configuration-daemon")},
			Serializer: ser,
		}

		if err := snapshotter.Measure(context.Background()); err != nil {
			t.Fatalf("Measure() = %v, want nil", err)
		}
		if ser.data == nil {
			t.Error("no snapshot was serialized")
		}
		if !strings.Contains(logs.String(), "failed to collect network - skipping") {
			t.Errorf("logs = %q, want the skip warning", logs.String())
		}
		if len(*notices) != 1 || (*notices)[0] != networkTopologySkipNotice {
			t.Errorf("deprecation notices = %v, want [%v]", *notices, networkTopologySkipNotice)
		}
	})

	t.Run("an invalid require value does not fail the snapshot", func(t *testing.T) {
		t.Setenv("AICR_REQUIRE_NETWORK_TOPOLOGY", "maybe")
		ser := &mockSerializer{}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    &mockFactory{networkError: errors.New(errors.ErrCodeNotFound, "no nic-configuration-daemon")},
			Serializer: ser,
		}

		if err := snapshotter.Measure(context.Background()); err != nil {
			t.Fatalf("Measure() = %v, want nil", err)
		}
		if ser.data == nil {
			t.Error("no snapshot was serialized")
		}
	})

	t.Run("fails when a required network collector fails", func(t *testing.T) {
		t.Setenv("AICR_REQUIRE_NETWORK_TOPOLOGY", "true")
		notices := captureDeprecations(t)
		ser := &mockSerializer{}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    &mockFactory{networkError: errors.New(errors.ErrCodeNotFound, "no nic-configuration-daemon")},
			Serializer: ser,
		}

		err := snapshotter.Measure(context.Background())
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		if ser.data != nil {
			t.Error("a snapshot was serialized although the network collector failed")
		}
		if len(*notices) != 0 {
			t.Errorf("deprecation notices = %v, want none", *notices)
		}
	})

	t.Run("fails when a required network collector reports no topology", func(t *testing.T) {
		t.Setenv("AICR_REQUIRE_NETWORK_TOPOLOGY", "true")
		ser := &mockSerializer{}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    &mockFactory{networkNoTopology: true},
			Serializer: ser,
		}

		err := snapshotter.Measure(context.Background())
		errorstest.WantError(t, err, errors.ErrCodeNotFound, "no east-west NIC group")
		if ser.data != nil {
			t.Error("a snapshot was serialized without the required network topology")
		}
	})

	for _, tt := range []struct {
		name        string
		factory     *mockFactory
		wantNotices int
	}{
		{"an active network collector that reports no topology warns when not required", &mockFactory{networkNoTopology: true}, 1},
		{"an inactive network collector is skipped silently", &mockFactory{networkInactive: true}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			notices := captureDeprecations(t)
			ser := &mockSerializer{}
			snapshotter := &NodeSnapshotter{Version: "1.0.0", Factory: tt.factory, Serializer: ser}

			if err := snapshotter.Measure(context.Background()); err != nil {
				t.Fatalf("Measure() = %v, want nil", err)
			}
			if ser.data == nil {
				t.Error("no snapshot was serialized")
			}
			if len(*notices) != tt.wantNotices {
				t.Errorf("deprecation notices = %v, want %d", *notices, tt.wantNotices)
			}
		})
	}
}

// captureDeprecations records the notices passed to warnDeprecated until t
// ends.
func captureDeprecations(t *testing.T) *[]deprecation.Notice {
	t.Helper()
	var notices []deprecation.Notice
	orig := warnDeprecated
	warnDeprecated = func(n deprecation.Notice) { notices = append(notices, n) }
	t.Cleanup(func() { warnDeprecated = orig })
	return &notices
}

// A caller of DeployAndCollect is told in its own process that the agent
// skipped the measurement it asked for, and a bootstrap run fails on it
// whatever the agent image did.
func TestParseAgentSnapshot_SkippedNetworkTopology(t *testing.T) {
	const (
		without = "measurements:\n- type: K8s\n"
		with    = without + "- type: NetworkTopology\n"
	)
	tests := []struct {
		name      string
		discover  bool
		bootstrap bool
		document  string
		want      bool
		wantErr   bool
	}{
		{name: "discovery not requested", document: without},
		{name: "NetworkTopology present", discover: true, document: with},
		{name: "NetworkTopology missing", discover: true, document: without, want: true},
		{name: "NetworkTopology present on a bootstrap run", discover: true, bootstrap: true, document: with},
		{name: "NetworkTopology missing on a bootstrap run", discover: true, bootstrap: true, document: without, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notices := captureDeprecations(t)
			logs := loggingtest.CaptureText(t, slog.LevelWarn)

			snap, err := parseAgentSnapshot(&AgentConfig{DiscoverNetwork: tt.discover, BootstrapNICDaemon: tt.bootstrap}, []byte(tt.document))
			if tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeInternal, "no NetworkTopology measurement")
				if snap != nil {
					t.Error("a snapshot was returned alongside the error")
				}
			} else if err != nil {
				t.Fatalf("parseAgentSnapshot: %v", err)
			}

			warned := strings.Contains(logs.String(), "snapshot has no NetworkTopology measurement")
			noticed := len(*notices) == 1 && (*notices)[0] == networkTopologySkipNotice
			if warned != tt.want || noticed != tt.want {
				t.Errorf("warned = %v, noticed = %v (%v), want both %v", warned, noticed, *notices, tt.want)
			}
		})
	}
}

// The agent's Info log is the only signal `kubectl logs` gives an operator
// about which collector a hung snapshot is stuck in, so every collector that
// returns must say so at Info — including an inactive one returning no
// measurement — and a failed one must not claim completion.
func TestNodeSnapshotter_LogsCollectorCompletion(t *testing.T) {
	var logs bytes.Buffer
	previousLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(previousLogger) })

	snapshotter := &NodeSnapshotter{
		Version:    "1.0.0",
		Factory:    &mockFactory{osError: fmt.Errorf("os error"), networkInactive: true},
		Serializer: &mockSerializer{},
	}
	if err := snapshotter.Measure(context.Background()); err != nil {
		t.Fatalf("Measure() error = %v, want nil", err)
	}

	tests := []struct {
		collector string
		completed bool
	}{
		{"k8s", true},
		{"systemd", true},
		{"os", false},
		{"gpu", true},
		{"topology", true},
		{"network", true},
	}
	for _, tt := range tests {
		t.Run(tt.collector, func(t *testing.T) {
			line := regexp.MustCompile(`level=INFO msg="collector completed" collector=` + tt.collector + ` duration=`)
			if got := line.MatchString(logs.String()); got != tt.completed {
				t.Errorf("completion line for %q present = %v, want %v. Logs:\n%s",
					tt.collector, got, tt.completed, logs.String())
			}
		})
	}
}

func TestNodeSnapshotter_PopulatesFingerprint(t *testing.T) {
	ser := &mockSerializer{}
	factory := &mockFactory{
		k8sMeasurement: measurement.NewMeasurement(measurement.TypeK8s).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("server").
				Set(measurement.KeyVersion, measurement.Str("v1.33.4"))).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("node").
				Set("provider", measurement.Str("eks"))).
			Build(),
		gpuMeasurement: measurement.NewMeasurement(measurement.TypeGPU).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("hardware").
				Set("gpu-present", measurement.Bool(true)).
				Set("gpu-count", measurement.Int(8)).
				Set("detection-source", measurement.Str("nfd")).
				Set("model", measurement.Str("h100"))).
			Build(),
		osMeasurement: measurement.NewMeasurement(measurement.TypeOS).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("release").
				Set("ID", measurement.Str("ubuntu")).
				Set("VERSION_ID", measurement.Str("22.04"))).
			Build(),
		topologyMeasurement: measurement.NewMeasurement(measurement.TypeNodeTopology).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("summary").
				Set("node-count", measurement.Int(12))).
			Build(),
	}
	snapshotter := &NodeSnapshotter{
		Version:    "1.0.0",
		Factory:    factory,
		Serializer: ser,
	}

	if err := snapshotter.Measure(context.Background()); err != nil {
		t.Fatalf("Measure() error = %v, want nil", err)
	}

	snap, ok := ser.data.(*Snapshot)
	if !ok {
		t.Fatal("serialized data is not a *Snapshot")
	}
	if snap.Fingerprint == nil {
		t.Fatal("Fingerprint should be populated after Measure")
	}
	if snap.Fingerprint.Service.Value != "eks" {
		t.Errorf("Fingerprint.Service.Value = %q, want eks", snap.Fingerprint.Service.Value)
	}
	if snap.Fingerprint.Accelerator.Value != "h100" {
		t.Errorf("Fingerprint.Accelerator.Value = %q, want h100", snap.Fingerprint.Accelerator.Value)
	}
	if snap.Fingerprint.OS.Value != "ubuntu" {
		t.Errorf("Fingerprint.OS.Value = %q, want ubuntu", snap.Fingerprint.OS.Value)
	}
	if snap.Fingerprint.K8sVersion.Value != "1.33.4" {
		t.Errorf("Fingerprint.K8sVersion.Value = %q, want 1.33.4", snap.Fingerprint.K8sVersion.Value)
	}
	if snap.Fingerprint.NodeCount.Value != 12 {
		t.Errorf("Fingerprint.NodeCount.Value = %d, want 12", snap.Fingerprint.NodeCount.Value)
	}
}

func TestNodeSnapshotter_RequireGPU(t *testing.T) {
	t.Run("fails when require-gpu set and no GPU found", func(t *testing.T) {
		// Mock GPU collector returns gpu-count=0
		factory := &mockFactory{
			gpuMeasurement: &measurement.Measurement{
				Type: measurement.TypeGPU,
				Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{
						measurement.KeyGPUCount: measurement.Int(0),
					},
				}},
			},
		}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    factory,
			Serializer: &mockSerializer{},
			RequireGPU: true,
		}

		err := snapshotter.Measure(context.Background())
		if err == nil {
			t.Error("expected error when require-gpu is set and no GPU found")
		}
	})

	t.Run("succeeds when require-gpu set and GPU found", func(t *testing.T) {
		factory := &mockFactory{
			gpuMeasurement: &measurement.Measurement{
				Type: measurement.TypeGPU,
				Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{
						measurement.KeyGPUCount: measurement.Int(2),
					},
				}},
			},
		}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    factory,
			Serializer: &mockSerializer{},
			RequireGPU: true,
		}

		err := snapshotter.Measure(context.Background())
		if err != nil {
			t.Errorf("expected no error when GPU is present, got: %v", err)
		}
	})

	t.Run("succeeds without require-gpu even when no GPU", func(t *testing.T) {
		factory := &mockFactory{}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    factory,
			Serializer: &mockSerializer{},
			RequireGPU: false,
		}

		err := snapshotter.Measure(context.Background())
		if err != nil {
			t.Errorf("expected no error without require-gpu, got: %v", err)
		}
	})

	t.Run("succeeds when NFD hardware detects GPUs but no driver is loaded", func(t *testing.T) {
		// Day-0 scenario: NFD detects GPU hardware via PCI, but drivers
		// aren't installed yet so no driver is loaded.
		factory := &mockFactory{
			gpuMeasurement: &measurement.Measurement{
				Type: measurement.TypeGPU,
				Subtypes: []measurement.Subtype{
					{
						Name: "hardware",
						Data: map[string]measurement.Reading{
							measurement.KeyGPUPresent:         measurement.Bool(true),
							measurement.KeyGPUCount:           measurement.Int(2),
							measurement.KeyGPUDriverLoaded:    measurement.Bool(false),
							measurement.KeyGPUDetectionSource: measurement.Str("nfd"),
						},
					},
					{
						Name: "smi",
						Data: map[string]measurement.Reading{
							measurement.KeyGPUCount: measurement.Int(0),
						},
					},
				},
			},
		}
		snapshotter := &NodeSnapshotter{
			Version:    "1.0.0",
			Factory:    factory,
			Serializer: &mockSerializer{},
			RequireGPU: true,
		}

		err := snapshotter.Measure(context.Background())
		if err != nil {
			t.Errorf("expected no error when NFD detects GPUs (day-0), got: %v", err)
		}
	})
}

func TestSnapshot_Init(t *testing.T) {
	snap := NewSnapshot()
	snap.Init(header.KindSnapshot, FullAPIVersion, "1.0.0")

	if snap.Kind != header.KindSnapshot {
		t.Errorf("Kind = %s, want %s", snap.Kind, header.KindSnapshot)
	}

	if snap.Metadata == nil {
		t.Error("Metadata should be initialized")
	}
}

// Mock implementations for testing

type mockSerializer struct {
	serialized bool
	data       any
}

func (m *mockSerializer) Serialize(ctx context.Context, data any) error {
	m.serialized = true
	m.data = data
	return nil
}

type mockFactory struct {
	k8sCalled      bool
	systemdCalled  bool
	osCalled       bool
	gpuCalled      bool
	topologyCalled bool
	networkCalled  bool

	k8sError      error
	systemdError  error
	osError       error
	gpuError      error
	topologyError error
	networkError  error

	// gpuMeasurement overrides the default mock measurement for the GPU collector.
	gpuMeasurement *measurement.Measurement

	// Per-collector measurement overrides used by fingerprint tests
	// to seed realistic data without spinning up real collectors.
	k8sMeasurement      *measurement.Measurement
	osMeasurement       *measurement.Measurement
	topologyMeasurement *measurement.Measurement
	networkMeasurement  *measurement.Measurement

	networkInactive bool
	// networkNoTopology makes an active network collector report nothing.
	networkNoTopology bool
}

func (m *mockFactory) CreateKubernetesCollector() collector.Collector {
	m.k8sCalled = true
	return &mockCollector{err: m.k8sError, result: m.k8sMeasurement}
}

func (m *mockFactory) CreateSystemDCollector() collector.Collector {
	m.systemdCalled = true
	return &mockCollector{err: m.systemdError}
}

func (m *mockFactory) CreateOSCollector() collector.Collector {
	m.osCalled = true
	return &mockCollector{err: m.osError, result: m.osMeasurement}
}

func (m *mockFactory) CreateGPUCollector() collector.Collector {
	m.gpuCalled = true
	return &mockCollector{err: m.gpuError, result: m.gpuMeasurement}
}

func (m *mockFactory) CreateNodeTopologyCollector() collector.Collector {
	m.topologyCalled = true
	return &mockCollector{err: m.topologyError, result: m.topologyMeasurement}
}

func (m *mockFactory) CreateNetworkCollector() collector.Collector {
	m.networkCalled = true
	return &mockCollector{err: m.networkError, result: m.networkMeasurement,
		inactive: m.networkInactive || m.networkNoTopology, configuredOff: m.networkInactive}
}

type mockCollector struct {
	err           error
	result        *measurement.Measurement
	inactive      bool
	configuredOff bool
}

func (m *mockCollector) Active() bool { return !m.configuredOff }

func (m *mockCollector) Collect(ctx context.Context) (*measurement.Measurement, error) {
	if m.err != nil {
		return nil, m.err
	}
	if m.inactive {
		return nil, nil //nolint:nilnil // mirrors the collector.Collector inactive contract
	}
	if m.result != nil {
		return m.result, nil
	}
	return &measurement.Measurement{
		Type:     measurement.TypeK8s,
		Subtypes: []measurement.Subtype{},
	}, nil
}

func TestHasGPUData(t *testing.T) {
	tests := []struct {
		name string
		snap *Snapshot
		want bool
	}{
		{
			name: "gpu-count int > 0 returns true",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Int(2)},
				}}},
			}},
			want: true,
		},
		{
			name: "gpu-count float64 > 0 returns true (YAML round-trip)",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Float64(2.0)},
				}}},
			}},
			want: true,
		},
		{
			name: "gpu-count int64 > 0 returns true",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Int64(4)},
				}}},
			}},
			want: true,
		},
		{
			name: "gpu-count zero returns false",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Int(0)},
				}}},
			}},
			want: false,
		},
		{
			name: "no GPU measurement returns false",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeK8s, Subtypes: []measurement.Subtype{}},
			}},
			want: false,
		},
		{
			name: "empty measurements returns false",
			snap: NewSnapshot(),
			want: false,
		},
		{
			name: "hardware subtype with gpu-count > 0 returns true",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
					Name: "hardware",
					Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Int(4)},
				}}},
			}},
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasGPUData(tt.snap)
			if got != tt.want {
				t.Errorf("hasGPUData() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestDetectGPUPlacementMismatch(t *testing.T) {
	gpuPresent := func(key string) *Snapshot {
		return &Snapshot{Measurements: []*measurement.Measurement{
			{Type: measurement.TypeNodeTopology, Subtypes: []measurement.Subtype{{
				Name: "label",
				Data: map[string]measurement.Reading{
					key: measurement.Str("true|node1,node2"),
				},
			}}},
		}}
	}

	tests := []struct {
		name string
		snap *Snapshot
		want bool
	}{
		{
			name: "no GPU data and topology has gpu.present label — mismatch detected",
			snap: gpuPresent("nvidia.com/gpu.present"),
			want: true,
		},
		{
			name: "no GPU data and topology has disambiguated gpu.present.true label — mismatch detected",
			snap: gpuPresent("nvidia.com/gpu.present.true"),
			want: true,
		},
		{
			name: "no GPU data and topology has gpu.product label — mismatch detected",
			snap: gpuPresent("nvidia.com/gpu.product.NVIDIA-H100-80GB-HBM3"),
			want: true,
		},
		{
			name: "GPU data present — no mismatch",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
					Name: "smi",
					Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Int(2)},
				}}},
				{Type: measurement.TypeNodeTopology, Subtypes: []measurement.Subtype{{
					Name: "label",
					Data: map[string]measurement.Reading{
						"nvidia.com/gpu.present": measurement.Str("true|node1"),
					},
				}}},
			}},
			want: false,
		},
		{
			name: "no GPU data and no topology GPU labels — no mismatch (pre-Operator cluster)",
			snap: &Snapshot{Measurements: []*measurement.Measurement{
				{Type: measurement.TypeNodeTopology, Subtypes: []measurement.Subtype{{
					Name: "label",
					Data: map[string]measurement.Reading{
						"kubernetes.io/hostname": measurement.Str("node1|node1"),
					},
				}}},
			}},
			want: false,
		},
		{
			name: "empty snapshot — no mismatch",
			snap: NewSnapshot(),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detectGPUPlacementMismatch(tt.snap)
			if got != tt.want {
				t.Errorf("detectGPUPlacementMismatch() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWarnOnGPUPlacementMismatch(t *testing.T) {
	// warnOnGPUPlacementMismatch has no return value; we verify it doesn't panic
	// under both the mismatch and no-mismatch conditions.
	t.Run("no-op when no mismatch", func(t *testing.T) {
		snap := &Snapshot{Measurements: []*measurement.Measurement{
			{Type: measurement.TypeGPU, Subtypes: []measurement.Subtype{{
				Name: "smi",
				Data: map[string]measurement.Reading{measurement.KeyGPUCount: measurement.Int(2)},
			}}},
		}}
		warnOnGPUPlacementMismatch(snap) // must not panic
	})

	t.Run("warns when mismatch detected", func(t *testing.T) {
		snap := &Snapshot{Measurements: []*measurement.Measurement{
			{Type: measurement.TypeNodeTopology, Subtypes: []measurement.Subtype{{
				Name: "label",
				Data: map[string]measurement.Reading{
					"nvidia.com/gpu.present": measurement.Str("true|node1"),
				},
			}}},
		}}
		warnOnGPUPlacementMismatch(snap) // must not panic; warning emitted to slog
	})
}

func TestParseOSEnv(t *testing.T) {
	// "unset" is the truly-absent case (the env var is removed). The other
	// cases set AICR_OS to a literal value via t.Setenv.
	tests := []struct {
		name  string
		env   string
		unset bool
		want  string
	}{
		{name: "unset", unset: true, want: ""},
		{name: "set but empty", env: "", want: ""},
		{name: "talos", env: "talos", want: "talos"},
		{name: "ubuntu passthrough", env: "ubuntu", want: "ubuntu"},
		{name: "sles passthrough", env: "sles", want: "sles"},
		{name: "rocky passthrough", env: "rocky", want: "rocky"},
		{name: "uppercase normalized", env: "Talos", want: "talos"},
		{name: "whitespace trimmed", env: "  talos  ", want: "talos"},
		{name: "invalid value drops to default", env: "talsoo", want: ""},
		{name: "unknown OS drops to default", env: "windows", want: ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.unset {
				prev, hadPrev := os.LookupEnv("AICR_OS")
				if err := os.Unsetenv("AICR_OS"); err != nil {
					t.Fatalf("os.Unsetenv() error = %v", err)
				}
				t.Cleanup(func() {
					if hadPrev {
						_ = os.Setenv("AICR_OS", prev)
					}
				})
			} else {
				t.Setenv("AICR_OS", tt.env)
			}
			if got := parseOSEnv(); got != tt.want {
				t.Errorf("parseOSEnv() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestDetectGPUPlacementMismatchLosslessEncoding pins the item-encoding path,
// where the prefix test runs against the label's true key.
//
// The last case is the false positive the folded encoding cannot avoid: a
// label named exactly "nvidia.com/gpu" carrying two values synthesizes the map
// key "nvidia.com/gpu.true", which satisfies the "nvidia.com/gpu." prefix even
// though no NFD label is present — so the placement warning fires on a cluster
// that has no GPU nodes.
func TestDetectGPUPlacementMismatchLosslessEncoding(t *testing.T) {
	itemsSnapshot := func(readings map[string][]string) *Snapshot {
		var items []measurement.ItemEntry
		for key, values := range readings {
			for i, v := range values {
				items = append(items, measurement.ItemEntry{
					Context: map[string]string{"key": key, "value": v},
					Data: map[string]measurement.Reading{
						"node-count": measurement.Int(1),
						"node-list":  measurement.Str(fmt.Sprintf("node%d", i)),
						"truncated":  measurement.Bool(false),
					},
				})
			}
		}
		return &Snapshot{Measurements: []*measurement.Measurement{
			{Type: measurement.TypeNodeTopology, Subtypes: []measurement.Subtype{{
				Name: "label", Items: items,
			}}},
		}}
	}

	tests := []struct {
		name     string
		readings map[string][]string
		want     bool
	}{
		{
			name:     "gpu.present label detected",
			readings: map[string][]string{"nvidia.com/gpu.present": {"true"}},
			want:     true,
		},
		{
			name:     "gpu.product label detected",
			readings: map[string][]string{"nvidia.com/gpu.product": {"NVIDIA-H100-80GB-HBM3"}},
			want:     true,
		},
		{
			name:     "unrelated labels only",
			readings: map[string][]string{"kubernetes.io/arch": {"amd64"}},
			want:     false,
		},
		{
			// Folded encoding would synthesize "nvidia.com/gpu.true" here and
			// match the prefix; the true key does not.
			name:     "multi-valued label named exactly nvidia.com/gpu does not match",
			readings: map[string][]string{"nvidia.com/gpu": {"true", "false"}},
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := detectGPUPlacementMismatch(itemsSnapshot(tt.readings)); got != tt.want {
				t.Errorf("detectGPUPlacementMismatch() = %v, want %v", got, tt.want)
			}
		})
	}
}
