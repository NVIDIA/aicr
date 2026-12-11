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
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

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
			if tt.wantWarn {
				for _, want := range []string{"nvidia.com/gpu.product", "hint=", "then re-run"} {
					if !strings.Contains(out, want) {
						t.Errorf("warning missing %q: %q", want, out)
					}
				}
			}
		})
	}
}

// A --snapshot file is fixed at capture, so validate must not warn about it:
// re-running would replay the same measurements. Only live capture warns.
func TestValidateSnapshotFileSkipsGPULabelWarning(t *testing.T) {
	dir := t.TempDir()
	recipePath := filepath.Join(dir, "recipe.yaml")
	recipeYAML := "kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: test\nspec:\n  criteria:\n" +
		"    service: eks\n    accelerator: h100\n    intent: training\n    os: ubuntu\n"
	snapshotPath := filepath.Join(dir, "snapshot.yaml")
	// GPU hardware present, node labels collected, none of them nvidia.com/gpu.product.
	snapshotYAML := "apiVersion: aicr.run/v1\nkind: Snapshot\nmeasurements:\n" +
		"  - type: GPU\n    subtypes:\n      - subtype: hardware\n        data:\n          gpu-present: true\n" +
		"  - type: NodeTopology\n    subtypes:\n      - subtype: label\n        data:\n          kubernetes.io/os: linux|n1,n2\n"
	for path, content := range map[string]string{recipePath: recipeYAML, snapshotPath: snapshotYAML} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Confirm the fixture is one live capture would warn on.
	client, err := aicr.NewClientContext(t.Context(), aicr.WithRecipeSource(aicr.EmbeddedSource()))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	defer client.Close()
	snap, err := client.LoadSnapshot(t.Context(), snapshotPath, "")
	if err != nil {
		t.Fatalf("load fixture snapshot: %v", err)
	}
	if !snap.GPUNodeLabelsMissing() {
		t.Fatal("fixture does not trigger GPUNodeLabelsMissing; the test would pass vacuously")
	}

	var buf bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(original)

	app := &cli.Command{Name: "aicr", Commands: []*cli.Command{validateCmd()}}
	runErr := app.Run(t.Context(), []string{"aicr", "validate", "--recipe", recipePath,
		"--snapshot", snapshotPath, "--no-cluster", "--output", filepath.Join(dir, "result.json")})
	// The fixture carries no K8s.server.version, so the run stops at the
	// readiness check inside runValidation: past the snapshot load and the
	// point where a live capture would warn.
	if runErr == nil || !strings.Contains(runErr.Error(), "readiness check could not evaluate") {
		t.Fatalf("app.Run error = %v, want the readiness-check failure that follows the snapshot load", runErr)
	}
	if strings.Contains(buf.String(), "no node labeled nvidia.com/gpu.product") {
		t.Errorf("validate warned on a --snapshot file: %q", buf.String())
	}
}
