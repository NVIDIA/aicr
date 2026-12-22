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
	"context"
	"strings"
	"testing"

	"aicr.run/pkg/collector"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/serializer"
)

func TestSnapshot_GetMeasurements(t *testing.T) {
	t.Parallel()

	var nilSnap *Snapshot
	if got := nilSnap.GetMeasurements(); got != nil {
		t.Errorf("nil Snapshot.GetMeasurements() = %v, want nil", got)
	}

	m := measurement.NewMeasurement(measurement.TypeNodeTopology).Build()
	snap := &Snapshot{Measurements: []*measurement.Measurement{m}}
	got := snap.GetMeasurements()
	if len(got) != 1 || got[0] != m {
		t.Errorf("Snapshot.GetMeasurements() = %v, want [%v]", got, m)
	}
}

func TestConfigMapWriter_RealOversizeSnapshotIncludesBreakdown(t *testing.T) {
	t.Parallel()

	big := strings.Repeat("x", defaults.ConfigMapMaxBytes+1024)
	snap := &Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeNodeTopology).
				WithSubtype(measurement.Subtype{
					Name: "label",
					Data: map[string]measurement.Reading{"big": measurement.Str(big)},
				}).Build(),
			measurement.NewMeasurement(measurement.TypeK8s).
				WithSubtype(measurement.Subtype{
					Name: "server",
					Data: map[string]measurement.Reading{"version": measurement.Str("1.32.0")},
				}).Build(),
		},
	}

	writer := serializer.NewConfigMapWriter("default", "oversize-snap", serializer.FormatYAML)
	err := writer.Serialize(context.Background(), snap)
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "NodeTopology=")
	if !strings.Contains(err.Error(), "K8s=") {
		t.Errorf("oversize error = %q, want K8s= in measurement breakdown", err.Error())
	}
}

type stubCollector struct {
	m *measurement.Measurement
}

func (s stubCollector) Collect(_ context.Context) (*measurement.Measurement, error) {
	return s.m, nil
}

type stubFactory struct {
	c collector.Collector
}

func (f stubFactory) CreateSystemDCollector() collector.Collector      { return f.c }
func (f stubFactory) CreateOSCollector() collector.Collector           { return f.c }
func (f stubFactory) CreateKubernetesCollector() collector.Collector   { return f.c }
func (f stubFactory) CreateGPUCollector() collector.Collector          { return f.c }
func (f stubFactory) CreateNodeTopologyCollector() collector.Collector { return f.c }
func (f stubFactory) CreateNetworkCollector() collector.Collector      { return f.c }

type failingSerializer struct {
	err error
}

func (s failingSerializer) Serialize(_ context.Context, _ any) error { return s.err }
func (s failingSerializer) Close() error                             { return nil }

func TestNodeSnapshotter_MeasurePropagatesSerializerInvalidRequest(t *testing.T) {
	t.Parallel()

	m := measurement.NewMeasurement(measurement.TypeK8s).
		WithSubtype(measurement.Subtype{
			Name: "server",
			Data: map[string]measurement.Reading{"version": measurement.Str("1.32.0")},
		}).Build()

	snap := &NodeSnapshotter{
		Version: "test",
		Factory: stubFactory{c: stubCollector{m: m}},
		Serializer: failingSerializer{
			err: errors.New(errors.ErrCodeInvalidRequest, "snapshot exceeds 1 MiB ConfigMap limit"),
		},
	}

	err := snap.Measure(context.Background())
	errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
}
