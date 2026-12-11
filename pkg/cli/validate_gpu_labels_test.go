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

package cli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/snapshotter"
)

func TestWarnGPUNodeLabelsMissing(t *testing.T) {
	gpu := measurement.NewMeasurement(measurement.TypeGPU).
		WithSubtypeBuilder(measurement.NewSubtypeBuilder("hardware").
			Set(measurement.KeyGPUPresent, measurement.Bool(true))).
		Build()
	topology := func(labels map[string]string) *measurement.Measurement {
		st := measurement.NewSubtypeBuilder("label")
		for k, v := range labels {
			st = st.Set(k, measurement.Str(v))
		}
		return measurement.NewMeasurement(measurement.TypeNodeTopology).WithSubtypeBuilder(st).Build()
	}

	tests := []struct {
		name     string
		topo     *measurement.Measurement
		wantWarn bool
	}{
		{"GPU nodes not labeled yet", topology(map[string]string{"kubernetes.io/os": "linux|n1,n2"}), true},
		{"GPU nodes labeled", topology(map[string]string{"nvidia.com/gpu.product": "NVIDIA-GB200|n1,n2"}), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			original := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
			defer slog.SetDefault(original)

			warnGPUNodeLabelsMissing(aicr.WrapSnapshot(&snapshotter.Snapshot{Measurements: []*measurement.Measurement{gpu, tt.topo}}))

			out := buf.String()
			if got := strings.Contains(out, "level=WARN"); got != tt.wantWarn {
				t.Fatalf("warn emitted = %v, want %v (output: %q)", got, tt.wantWarn, out)
			}
			if tt.wantWarn && !strings.Contains(out, "nvidia.com/gpu.product") {
				t.Errorf("warning does not name the missing label: %q", out)
			}
		})
	}
}
