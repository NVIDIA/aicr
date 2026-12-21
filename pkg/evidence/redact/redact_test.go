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

package redact_test

import (
	"bytes"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/evidence/redact"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/header"
	"aicr.run/pkg/measurement"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/snapshotter"
	"aicr.run/pkg/validator/ctrf"
	validatorv1 "aicr.run/pkg/validator/v1"
)

// fullSnapshot builds a snapshot exercising every collector measurement type
// and the sensitive fields the minimal policy must remove.
func fullSnapshot() *snapshotter.Snapshot {
	s := snapshotter.NewSnapshot()
	s.Kind = header.KindSnapshot
	s.APIVersion = header.GroupVersionV1
	s.Metadata = map[string]string{
		"timestamp":   "2026-06-22T00:00:00Z",
		"version":     "0.11.1",
		"source-node": "ip-10-0-248-107.ec2.internal",
	}
	s.Measurements = []*measurement.Measurement{
		measurement.NewMeasurement(measurement.TypeK8s).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("server").
				SetString("version", "v1.33.1")).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("node").
				SetString("source-node", "ip-10-0-248-107.ec2.internal").
				SetString("provider-id", "aws:///us-west-2a/i-0123456789abcdef0").
				SetString("provider", "eks").
				SetString("container-runtime-id", "containerd://abc123").
				SetString("container-runtime-name", "containerd").
				SetString("container-runtime-version", "1.7.0").
				SetString("kubelet-version", "v1.33.1").
				SetString("kernel-version", "5.10.0-26").
				SetString("operating-system", "linux").
				SetString("os-image", "Amazon Linux 2")).
			WithSubtype(measurement.Subtype{
				Name: "slinky-slurm",
				Data: map[string]measurement.Reading{
					"collection-state": measurement.Str("detected"),
				},
				Items: []measurement.ItemEntry{{
					Context: map[string]string{
						"id":   "controller/slurm/cluster",
						"name": "internal-cluster-name",
					},
				}},
			}).
			WithSubtype(measurement.Subtype{
				Name: "workload-images",
				Data: map[string]measurement.Reading{"coverage": measurement.Str("complete")},
				Items: []measurement.ItemEntry{{
					Context: map[string]string{
						"namespace": "private-workloads", "pod": "internal-pod", "pod-uid": "synthetic-pod-uid",
						"node": "private-node",
					},
					Data: map[string]measurement.Reading{
						"requested-image": measurement.Str("registry.invalid/private/workload:stable"),
					},
				}},
			}).
			WithSubtype(measurement.Subtype{
				Name: "mariadb-operator",
				Data: map[string]measurement.Reading{
					"collection-state": measurement.Str("crs-detected"),
				},
			}).
			Build(),
		measurement.NewMeasurement(measurement.TypeGPU).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("hardware").
				SetBool("gpu-present", true).
				SetInt("gpu-count", 8).
				SetBool("driver-loaded", true).
				SetString("driver-version", "620.70.10").
				SetString("model", "h100")).
			Build(),
		measurement.NewMeasurement(measurement.TypeOS).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("release").
				SetString("ID", "ubuntu").
				SetString("VERSION_ID", "22.04")).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("grub").
				SetString("hugepagesz", "1G")).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("sysctl").
				SetString("/proc/sys/kernel/hostname", "secret-host")).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("kmod").
				SetBool("nvidia", true)).
			Build(),
		measurement.NewMeasurement(measurement.TypeSystemD).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("containerd.service").
				SetString("ActiveState", "active").
				SetString("ControlGroup", "/system.slice/containerd.service")).
			Build(),
		measurement.NewMeasurement(measurement.TypeNodeTopology).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("summary").
				SetInt("node-count", 4)).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("label").
				SetString("nvidia.com/gpu.product", "NVIDIA-H100|node1,node2")).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("taint").
				SetString("nvidia.com/gpu.NoSchedule", "present|node1")).
			Build(),
	}
	return s
}

// findSubtype returns the named subtype of the named measurement type, or nil.
func findSubtype(s *snapshotter.Snapshot, t measurement.Type, sub string) *measurement.Subtype {
	for _, m := range s.Measurements {
		if m.Type == t {
			return m.GetSubtype(sub)
		}
	}
	return nil
}

func findMeasurement(s *snapshotter.Snapshot, t measurement.Type) *measurement.Measurement {
	for _, m := range s.Measurements {
		if m.Type == t {
			return m
		}
	}
	return nil
}

func TestSnapshotKeepsAllowlistedSubtypesAndKeys(t *testing.T) {
	out, _ := redact.Snapshot(fullSnapshot())

	// K8s server kept entirely.
	if st := findSubtype(out, measurement.TypeK8s, "server"); st == nil || !st.Has("version") {
		t.Fatalf("K8s.server.version must be kept")
	}

	// K8s node: only allowlisted keys survive.
	node := findSubtype(out, measurement.TypeK8s, "node")
	if node == nil {
		t.Fatalf("K8s.node subtype must be kept")
	}
	for _, dropped := range []string{"source-node", "provider-id", "container-runtime-id"} {
		if node.Has(dropped) {
			t.Errorf("K8s.node.%s must be dropped", dropped)
		}
	}
	for _, kept := range []string{"provider", "kubelet-version", "kernel-version", "operating-system", "os-image", "container-runtime-name", "container-runtime-version"} {
		if !node.Has(kept) {
			t.Errorf("K8s.node.%s must be kept", kept)
		}
	}

	// GPU hardware kept entirely. driver-version is asserted by value, not
	// just presence: evidence exists to name the driver that ran, and on a
	// host-managed-driver cluster this reading is the only record of it.
	gpu := findSubtype(out, measurement.TypeGPU, "hardware")
	if gpu == nil || !gpu.Has("model") {
		t.Fatalf("GPU.hardware must be kept")
	}
	got, err := gpu.GetString("driver-version")
	if err != nil || got != "620.70.10" {
		t.Errorf("GPU.hardware.driver-version = %q (err %v), want %q", got, err, "620.70.10")
	}
	if !gpu.Has("driver-loaded") {
		t.Errorf("GPU.hardware.driver-loaded must be kept")
	}

	// OS release kept; grub/sysctl/kmod dropped.
	if st := findSubtype(out, measurement.TypeOS, "release"); st == nil || !st.Has("ID") {
		t.Errorf("OS.release must be kept")
	}
	for _, sub := range []string{"grub", "sysctl", "kmod"} {
		if findSubtype(out, measurement.TypeOS, sub) != nil {
			t.Errorf("OS.%s subtype must be dropped", sub)
		}
	}

	// NodeTopology: summary kept; label/taint dropped.
	if st := findSubtype(out, measurement.TypeNodeTopology, "summary"); st == nil || !st.Has("node-count") {
		t.Errorf("NodeTopology.summary must be kept")
	}
	for _, sub := range []string{"label", "taint"} {
		if findSubtype(out, measurement.TypeNodeTopology, sub) != nil {
			t.Errorf("NodeTopology.%s subtype must be dropped", sub)
		}
	}

	// SystemD measurement dropped entirely.
	if findMeasurement(out, measurement.TypeSystemD) != nil {
		t.Errorf("SystemD measurement must be dropped entirely")
	}
	for _, sub := range []string{"slinky-slurm", "mariadb-operator", "workload-images"} {
		if findSubtype(out, measurement.TypeK8s, sub) != nil {
			t.Errorf("K8s.%s must be dropped from minimal evidence", sub)
		}
	}
}

func TestSnapshotKeyConstrainsAllKeptSubtypes(t *testing.T) {
	// Each formerly keep-all subtype now carries an extra unknown/sensitive
	// key alongside its known keys; the unknown key must be dropped.
	s := snapshotter.NewSnapshot()
	s.Measurements = []*measurement.Measurement{
		measurement.NewMeasurement(measurement.TypeK8s).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("server").
				SetString("version", "v1.33.1").
				SetString("future-leak", "secret")).
			Build(),
		measurement.NewMeasurement(measurement.TypeGPU).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("hardware").
				SetString("model", "h100").
				SetString("serial-number", "GPU-SENSITIVE-123")).
			Build(),
		measurement.NewMeasurement(measurement.TypeOS).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("release").
				SetString("ID", "ubuntu").
				SetString("VERSION_ID", "22.04").
				// non-standard / operator-influenced os-release keys
				SetString("HOME_URL", "https://internal.example.com").
				SetString("CUSTOM_TENANT", "acct-123")).
			Build(),
		measurement.NewMeasurement(measurement.TypeNodeTopology).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("summary").
				SetInt("node-count", 4).
				SetString("internal-detail", "leak")).
			Build(),
	}
	out, _ := redact.Snapshot(s)

	cases := []struct {
		typ        measurement.Type
		sub        string
		keptKey    string
		droppedKey string
	}{
		{measurement.TypeK8s, "server", "version", "future-leak"},
		{measurement.TypeGPU, "hardware", "model", "serial-number"},
		{measurement.TypeOS, "release", "ID", "HOME_URL"},
		{measurement.TypeOS, "release", "VERSION_ID", "CUSTOM_TENANT"},
		{measurement.TypeNodeTopology, "summary", "node-count", "internal-detail"},
	}
	for _, c := range cases {
		st := findSubtype(out, c.typ, c.sub)
		if st == nil {
			t.Errorf("%s.%s must be kept", c.typ, c.sub)
			continue
		}
		if !st.Has(c.keptKey) {
			t.Errorf("%s.%s.%s must be kept", c.typ, c.sub, c.keptKey)
		}
		if st.Has(c.droppedKey) {
			t.Errorf("%s.%s.%s must be dropped (key-level fail-closed)", c.typ, c.sub, c.droppedKey)
		}
	}
}

func TestSnapshotHeaderMetadataIsAllowlisted(t *testing.T) {
	in := fullSnapshot()
	// A future/unknown metadata key must be dropped (fail-closed), not just
	// the known-sensitive source-node.
	in.Metadata["future-sensitive-key"] = "tenant-acct-123"
	out, _ := redact.Snapshot(in)
	for _, dropped := range []string{"source-node", "future-sensitive-key"} {
		if _, ok := out.Metadata[dropped]; ok {
			t.Errorf("Header metadata %q must be dropped (fail-closed allowlist)", dropped)
		}
	}
	for _, kept := range []string{"timestamp", "version"} {
		if _, ok := out.Metadata[kept]; !ok {
			t.Errorf("Header metadata %s must be kept", kept)
		}
	}
}

func TestSnapshotKeepsAdvisoryFingerprint(t *testing.T) {
	in := fullSnapshot()
	in.Fingerprint = &fingerprint.Fingerprint{}
	in.Fingerprint.Accelerator = fingerprint.Dimension{Value: "h100"}
	out, _ := redact.Snapshot(in)
	if out.Fingerprint == nil || out.Fingerprint.Accelerator.Value != "h100" {
		t.Errorf("advisory fingerprint must be preserved")
	}
}

func TestSnapshotDoesNotMutateInput(t *testing.T) {
	in := fullSnapshot()
	before, err := serializer.MarshalYAMLDeterministic(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	_, _ = redact.Snapshot(in)
	after, err := serializer.MarshalYAMLDeterministic(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(before) != string(after) {
		t.Errorf("Snapshot must not mutate its input")
	}
}

func TestSnapshotDeterministic(t *testing.T) {
	a, _ := redact.Snapshot(fullSnapshot())
	b, _ := redact.Snapshot(fullSnapshot())
	ab, err := serializer.MarshalYAMLDeterministic(a)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	bb, err := serializer.MarshalYAMLDeterministic(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(ab) != string(bb) {
		t.Errorf("redaction must be deterministic")
	}
}

func TestSnapshotAppliedRulesSortedNonEmpty(t *testing.T) {
	_, rules := redact.Snapshot(fullSnapshot())
	if len(rules) == 0 {
		t.Fatalf("expected applied rules")
	}
	if !sortedUnique(rules) {
		t.Errorf("applied rules must be sorted and unique: %v", rules)
	}
}

func TestSnapshotDropsSubtypeWithNoAllowlistedKeys(t *testing.T) {
	s := snapshotter.NewSnapshot()
	s.Measurements = []*measurement.Measurement{
		// node subtype carries ONLY non-allowlisted keys.
		measurement.NewMeasurement(measurement.TypeK8s).
			WithSubtypeBuilder(measurement.NewSubtypeBuilder("node").
				SetString("source-node", "n1").
				SetString("provider-id", "p1")).
			Build(),
	}
	out, _ := redact.Snapshot(s)
	// Subtype retains nothing → dropped → measurement (no surviving subtype) dropped.
	if findMeasurement(out, measurement.TypeK8s) != nil {
		t.Errorf("K8s measurement with only non-allowlisted node keys must be dropped, not shipped with empty data")
	}
}

func TestSnapshotDropsSubtypeContext(t *testing.T) {
	s := snapshotter.NewSnapshot()
	st := measurement.NewSubtypeBuilder("server").SetString("version", "v1.33").Build()
	st.Context = map[string]string{"secret-ctx": "leak-me"}
	s.Measurements = []*measurement.Measurement{
		{Type: measurement.TypeK8s, Subtypes: []measurement.Subtype{st}},
	}
	out, _ := redact.Snapshot(s)
	got := findSubtype(out, measurement.TypeK8s, "server")
	if got == nil {
		t.Fatalf("server subtype must be kept")
	}
	if got.Context != nil {
		t.Errorf("subtype Context must be dropped (fail-closed), got %v", got.Context)
	}
}

func TestSnapshotNilReturnsNil(t *testing.T) {
	out, rules := redact.Snapshot(nil)
	if out != nil || rules != nil {
		t.Errorf("nil snapshot should yield nil, nil; got %v %v", out, rules)
	}
}

func sampleReport() *ctrf.Report {
	return &ctrf.Report{
		ReportFormat: ctrf.ReportFormatCTRF,
		SpecVersion:  ctrf.SpecVersion,
		GeneratedBy:  "aicr",
		Results: ctrf.Results{
			Tool:    ctrf.Tool{Name: "chainsaw", Version: "0.2.0"},
			Summary: ctrf.Summary{Tests: 2, Passed: 1, Failed: 1},
			Tests: []ctrf.TestResult{
				{Name: "t1", Status: ctrf.StatusPassed, Duration: 10, Suite: []string{"deploy"},
					Stdout: []string{"connected to 10.0.0.5", "https://internal.example.com"},
					// Mix of allowlisted counts and an unknown, node-identifying key.
					Extra: map[string]string{"nodesValidated": "1", "nodesTotal": "2", "podName": "nvidia-smi-verify-ip-10-0-0-5"}},
				{Name: "t2", Status: ctrf.StatusFailed, Duration: 20,
					Message: "cert secret my-tls-secret not found", Stdout: []string{"line"},
					// Only non-allowlisted keys → must drop to nil (no empty extra:{}).
					Extra: map[string]string{"internalIP": "10.0.0.5"}},
			},
		},
	}
}

func TestCTRFOmitsStdoutAndMessage(t *testing.T) {
	out, _ := redact.CTRF(sampleReport())
	for i, tr := range out.Results.Tests {
		if tr.Stdout != nil {
			t.Errorf("test[%d] stdout must be omitted, got %v", i, tr.Stdout)
		}
		if tr.Message != "" {
			t.Errorf("test[%d] message must be omitted, got %q", i, tr.Message)
		}
	}
}

func TestCTRFPreservesSignal(t *testing.T) {
	in := sampleReport()
	out, _ := redact.CTRF(in)
	if !reflect.DeepEqual(out.Results.Summary, in.Results.Summary) {
		t.Errorf("summary counts must be preserved")
	}
	if len(out.Results.Tests) != 2 {
		t.Fatalf("test count must be preserved")
	}
	if out.Results.Tests[0].Name != "t1" || out.Results.Tests[0].Status != ctrf.StatusPassed {
		t.Errorf("test name/status must be preserved")
	}
	if out.Results.Tests[1].Status != ctrf.StatusFailed {
		t.Errorf("failed status must be preserved")
	}
	if !reflect.DeepEqual(out.Results.Tests[0].Suite, []string{"deploy"}) {
		t.Errorf("suite must be preserved")
	}
}

// The report's environment names the recipe catalog by mode and content
// digest, which identify no cluster, so minimal evidence keeps a well-formed
// identity and drops anything else published under it.
func TestCTRFBoundsCatalogIdentity(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	tests := []struct {
		name    string
		catalog *ctrf.CatalogIdentity
		keep    bool
	}{
		{"embedded", &ctrf.CatalogIdentity{Mode: "embedded", Digest: digest}, true},
		{"layered", &ctrf.CatalogIdentity{Mode: "layered", Digest: digest}, true},
		{"standalone", &ctrf.CatalogIdentity{Mode: "standalone", Digest: digest}, true},
		{"unknown mode", &ctrf.CatalogIdentity{Mode: "node-7.internal", Digest: digest}, false},
		{"digest with trailing text", &ctrf.CatalogIdentity{Mode: "layered", Digest: digest + " 10.0.0.7"}, false},
		{"sha512 digest", &ctrf.CatalogIdentity{Mode: "layered", Digest: "sha512:" + strings.Repeat("ab", 64)}, false},
		{"no catalog", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := &ctrf.Report{Results: ctrf.Results{Environment: &ctrf.Environment{
				AppName: "aicr", Extra: &ctrf.EnvironmentExtra{Catalog: tt.catalog},
			}}}

			out, applied := redact.CTRF(in)

			if !slices.Contains(applied, "ctrf.environment.extra.bound") {
				t.Errorf("applied rules = %v, want the environment bound named", applied)
			}
			env := out.Results.Environment
			if env == nil || env.AppName != "aicr" {
				t.Fatalf("environment = %+v, want it kept", env)
			}
			if !tt.keep {
				if env.Extra != nil {
					t.Errorf("environment extra = %+v, want it dropped", env.Extra)
				}
			} else if env.Extra == nil || env.Extra.Catalog == nil || *env.Extra.Catalog != *tt.catalog {
				t.Errorf("environment extra = %+v, want catalog %+v", env.Extra, tt.catalog)
			}
			if env == in.Results.Environment || in.Results.Environment.Extra == nil {
				t.Error("the input's environment was shared or mutated")
			}
		})
	}
	if out, _ := redact.CTRF(&ctrf.Report{}); out.Results.Environment != nil {
		t.Errorf("environment = %+v, want none for a report without one", out.Results.Environment)
	}
}

// With an artifact inventory the environment also names the inventory and
// bindings by digest. Minimal evidence keeps them only as sha256 digests
// beside a kept catalog identity.
func TestCTRFBoundsArtifactComposition(t *testing.T) {
	digest := "sha256:" + strings.Repeat("ab", 32)
	other := "sha256:" + strings.Repeat("cd", 32)
	catalog := &ctrf.CatalogIdentity{Mode: "embedded", Digest: digest}
	tests := []struct {
		name      string
		catalog   *ctrf.CatalogIdentity
		artifacts *ctrf.ArtifactComposition
		keep      bool
	}{
		{"well formed", catalog, &ctrf.ArtifactComposition{InventoryDigest: digest, BindingsDigest: other}, true},
		{"inventory digest with trailing text", catalog, &ctrf.ArtifactComposition{InventoryDigest: digest + " 10.0.0.7", BindingsDigest: other}, false},
		{"bindings digest without the algorithm", catalog, &ctrf.ArtifactComposition{InventoryDigest: digest, BindingsDigest: strings.Repeat("cd", 32)}, false},
		{"sha512 inventory digest", catalog, &ctrf.ArtifactComposition{InventoryDigest: "sha512:" + strings.Repeat("ab", 64), BindingsDigest: other}, false},
		{"catalog identity dropped", &ctrf.CatalogIdentity{Mode: "node-7", Digest: digest}, &ctrf.ArtifactComposition{InventoryDigest: digest, BindingsDigest: other}, false},
		{"no catalog identity", nil, &ctrf.ArtifactComposition{InventoryDigest: digest, BindingsDigest: other}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := &ctrf.Report{Results: ctrf.Results{Environment: &ctrf.Environment{
				Extra: &ctrf.EnvironmentExtra{Catalog: tt.catalog, Artifacts: tt.artifacts},
			}}}
			before := *tt.artifacts

			out, applied := redact.CTRF(in)

			if !slices.Contains(applied, "ctrf.environment.extra.artifacts.bound") {
				t.Errorf("applied rules = %v, want the artifacts bound named", applied)
			}
			if !slices.IsSorted(applied) {
				t.Errorf("applied rules = %v, want them sorted", applied)
			}
			var got *ctrf.ArtifactComposition
			if extra := out.Results.Environment.Extra; extra != nil {
				got = extra.Artifacts
			}
			switch {
			case !tt.keep && got != nil:
				t.Errorf("artifacts = %+v, want them dropped", got)
			case tt.keep && (got == nil || *got != *tt.artifacts):
				t.Errorf("artifacts = %+v, want %+v", got, tt.artifacts)
			case got != nil && got == in.Results.Environment.Extra.Artifacts:
				t.Error("the input's artifacts were shared")
			}
			if *in.Results.Environment.Extra.Artifacts != before {
				t.Error("the input's artifacts were mutated")
			}
		})
	}
}

func TestCTRFAllowlistsExtra(t *testing.T) {
	tests := []struct {
		name string
		in   map[string]string
		want map[string]string // nil means Extra must drop to nil (no empty map)
	}{
		{
			name: "allowlisted counts survive, unknown key dropped",
			in:   map[string]string{"nodesValidated": "1", "nodesTotal": "2", "podName": "nvidia-smi-verify-ip-10-0-0-5"},
			want: map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
		},
		{
			// The RDMA fabric gate (#1952) reuses these same count keys to
			// disclose a cordoned RDMA node narrowing its cohort (validated < total).
			// No new key or skipReason is minted, so the allowlist is unchanged and
			// the coverage survives redaction into the signed bundle verbatim.
			name: "rdma cordoned-narrowed coverage survives",
			in:   map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
			want: map[string]string{"nodesValidated": "1", "nodesTotal": "2"},
		},
		{
			name: "valid skip reason enum survives",
			in:   map[string]string{"skipReason": "no-gpu-nodes"},
			want: map[string]string{"skipReason": "no-gpu-nodes"},
		},
		{
			// #3681: the marker that keeps an observation from rendering
			// PASSED must reach the signed bundle, and only as a boolean.
			name: "observation-only marker survives",
			in:   map[string]string{"observationOnly": "true"},
			want: map[string]string{"observationOnly": "true"},
		},
		{
			name: "observation-only marker with free text is dropped",
			in:   map[string]string{"observationOnly": "yes, on aks-prod-cluster"},
			want: nil,
		},
		{
			// #3703: the stamp that lets the aggregation tell an image that
			// never marked observations from one that chose not to must
			// reach the signed bundle, and only as a known version.
			name: "result schema stamp survives",
			in:   map[string]string{"resultSchema": "1"},
			want: map[string]string{"resultSchema": "1"},
		},
		{
			name: "current result schema stamp survives",
			in:   map[string]string{"resultSchema": "2"},
			want: map[string]string{"resultSchema": "2"},
		},
		{
			name: "result schema stamp of an unknown version is dropped",
			in:   map[string]string{"resultSchema": "2-dev on aks-prod-cluster"},
			want: nil,
		},
		{
			name: "another listed skip code survives",
			in:   map[string]string{"skipReason": "no-schedulable-gpu-nodes"},
			want: map[string]string{"skipReason": "no-schedulable-gpu-nodes"},
		},
		{
			// pkg/validator mints this for a check the CALLER withheld
			// (--skip-check). It has to clear the allowlist or the signed
			// bundle records WHICH check was withheld but not WHY: the
			// message that used to carry the reason is blanked above.
			name: "caller-declared skip code survives",
			in:   map[string]string{"skipReason": "named-in-skip-checks"},
			want: map[string]string{"skipReason": "named-in-skip-checks"},
		},
		{
			name: "well-formed but unlisted skip code is dropped",
			in:   map[string]string{"skipReason": "customer-prod-cluster"},
			want: nil,
		},
		{
			name: "only non-allowlisted keys drop to nil",
			in:   map[string]string{"internalIP": "10.0.0.5"},
			want: nil,
		},
		{
			name: "IP smuggled under a count key is dropped",
			in:   map[string]string{"nodesValidated": "1", "nodesTotal": "10.0.0.5"},
			want: map[string]string{"nodesValidated": "1"},
		},
		{
			name: "hostname smuggled under skipReason is dropped",
			in:   map[string]string{"skipReason": "node-a.example"},
			want: nil,
		},
		{
			name: "negative and non-decimal counts are dropped",
			in:   map[string]string{"nodesValidated": "-1", "nodesTotal": "1.5"},
			want: nil,
		},
		{
			name: "over-long count exceeding the digit bound is dropped",
			in:   map[string]string{"nodesValidated": "2", "nodesTotal": "123456"},
			want: map[string]string{"nodesValidated": "2"},
		},
		{
			name: "uppercase / free-text enum code is dropped",
			in:   map[string]string{"skipReason": "No GPU Nodes"},
			want: nil,
		},
		{
			name: "all allowed keys with invalid values drop to nil (no empty map)",
			in:   map[string]string{"nodesTotal": "1.5", "skipReason": "10.0.0.5"},
			want: nil,
		},
		{
			name: "empty extra drops to nil",
			in:   map[string]string{},
			want: nil,
		},
		{
			// #2297 provenance: the closed-set runtime-source code survives
			// minimal redaction so a reader can tell a delivered-artifact number
			// from a cluster-capability one without --full.
			name: "listed runtime source survives",
			in:   map[string]string{"runtimeSource": "delivered-artifact"},
			want: map[string]string{"runtimeSource": "delivered-artifact"},
		},
		{
			name: "unlisted runtime source is dropped",
			in:   map[string]string{"runtimeSource": "my-cluster-runtime"},
			want: nil,
		},
		{
			// Digests and paths that back a delivered-artifact claim are stdout
			// (--full) evidence; under Extra they are unlisted keys and drop.
			name: "runtime digests are not an Extra carrier",
			in: map[string]string{
				"runtimeSource":        "delivered-artifact",
				"shippedRuntimeDigest": "cab912550bf2999744b2c685f40cd96ec010bf7e615da59847ce55090cae4bae",
			},
			want: map[string]string{"runtimeSource": "delivered-artifact"},
		},
		{
			name: "nccl bandwidth outcome and scope survive",
			in: map[string]string{
				"achievedGbps": "305.4", "thresholdGbps": "300", "tolerancePct": "10",
				"passMargin": "+1.8", "workerNodes": "2", "gpusInvolved": "16",
				"transport": "net", "fabric": "efa",
			},
			want: map[string]string{
				"achievedGbps": "305.4", "thresholdGbps": "300", "tolerancePct": "10",
				"passMargin": "+1.8", "workerNodes": "2", "gpusInvolved": "16",
				"transport": "net", "fabric": "efa",
			},
		},
		{
			name: "negative pass margin survives",
			in:   map[string]string{"passMargin": "-12.3"},
			want: map[string]string{"passMargin": "-12.3"},
		},
		{
			name: "decimal finer than one place is dropped",
			in:   map[string]string{"achievedGbps": "305.42", "ttftP99Ms": "182.3"},
			want: map[string]string{"ttftP99Ms": "182.3"},
		},
		{
			name: "unsigned or malformed margin is dropped",
			in:   map[string]string{"passMargin": "1.8", "achievedGbps": "-1"},
			want: nil,
		},
		{
			name: "decimal exceeding the digit bound is dropped",
			in:   map[string]string{"throughputTokPerSec": "1234567"},
			want: nil,
		},
		{
			name: "NaN and Inf measurements are dropped",
			in:   map[string]string{"achievedGbps": "NaN", "passMargin": "+Inf"},
			want: nil,
		},
		{
			name: "unlisted transport or fabric is dropped",
			in:   map[string]string{"transport": "socket", "fabric": "10.0.0.5"},
			want: nil,
		},
		{
			name: "readiness gate counts survive",
			in: map[string]string{
				"draReady": "8", "draDesired": "8", "nodewrightComplete": "3",
				"nodewrightExpected": "3", "namespacesActive": "6", "namespacesExpected": "6",
			},
			want: map[string]string{
				"draReady": "8", "draDesired": "8", "nodewrightComplete": "3",
				"nodewrightExpected": "3", "namespacesActive": "6", "namespacesExpected": "6",
			},
		},
		{
			name: "inference metrics and scope survive",
			in: map[string]string{
				"throughputTokPerSec": "4120.5", "ttftP99Ms": "182.3", "throughputThreshold": "5000",
				"ttftThresholdMs": "200", "scaledThreshold": "2500", "gpusBenchmarked": "4", "gpusPerNode": "8",
			},
			want: map[string]string{
				"throughputTokPerSec": "4120.5", "ttftP99Ms": "182.3", "throughputThreshold": "5000",
				"ttftThresholdMs": "200", "scaledThreshold": "2500", "gpusBenchmarked": "4", "gpusPerNode": "8",
			},
		},
		{
			name: "allocation policy codes survive",
			in:   map[string]string{"configuredPolicy": "dra-resource-claim", "resolvedMode": "device-plugin-extended-resource", "nodeLocal": "true"},
			want: map[string]string{"configuredPolicy": "dra-resource-claim", "resolvedMode": "device-plugin-extended-resource", "nodeLocal": "true"},
		},
		{
			name: "unknown policy, unresolvable mode, non-boolean flag are dropped",
			in:   map[string]string{"configuredPolicy": "my-policy", "resolvedMode": "unspecified", "nodeLocal": "yes"},
			want: nil,
		},
		{
			name: "operator version and verdict survive",
			in:   map[string]string{"detectedVersion": "v25.3.0", "versionSatisfied": "false"},
			want: map[string]string{"detectedVersion": "v25.3.0", "versionSatisfied": "false"},
		},
		{
			name: "two-component version survives",
			in:   map[string]string{"detectedVersion": "v25.10"},
			want: map[string]string{"detectedVersion": "v25.10"},
		},
		{
			name: "one-component version survives",
			in:   map[string]string{"detectedVersion": "v25"},
			want: map[string]string{"detectedVersion": "v25"},
		},
		{
			name: "pre-release versions survive",
			in:   map[string]string{"detectedVersion": "v25.3.0-rc.1", "versionSatisfied": "true"},
			want: map[string]string{"detectedVersion": "v25.3.0-rc.1", "versionSatisfied": "true"},
		},
		{
			name: "undotted pre-release survives",
			in:   map[string]string{"detectedVersion": "v26.7-beta2"},
			want: map[string]string{"detectedVersion": "v26.7-beta2"},
		},
		{
			name: "pre-release with build metadata is dropped",
			in:   map[string]string{"detectedVersion": "v25.3.0-rc.1+acme"},
			want: nil,
		},
		{
			name: "over-long pre-release number is dropped",
			in:   map[string]string{"detectedVersion": "v25.3.0-rc.12345"},
			want: nil,
		},
		{
			name: "non-numeric version is dropped",
			in:   map[string]string{"detectedVersion": "vlatest"},
			want: nil,
		},
		{
			name: "version with free-text suffix is dropped",
			in:   map[string]string{"detectedVersion": "v25.3.0-acme-prod"},
			want: nil,
		},
		{
			name: "version with build metadata is dropped",
			in:   map[string]string{"detectedVersion": "v25.3.0+acme"},
			want: nil,
		},
		{
			name: "unprefixed version is dropped",
			in:   map[string]string{"detectedVersion": "25.3.0"},
			want: nil,
		},
		{
			name: "non-canonical version is dropped",
			in:   map[string]string{"detectedVersion": "v025.03.0"},
			want: nil,
		},
		{
			name: "over-long version component is dropped",
			in:   map[string]string{"detectedVersion": "v12345.0.0"},
			want: nil,
		},
		{
			name: "new skip codes survive",
			in:   map[string]string{"skipReason": "component-not-in-recipe"},
			want: map[string]string{"skipReason": "component-not-in-recipe"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := redact.CTRF(reportWithExtra(tt.in))
			got := out.Results.Tests[0].Extra
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("redacted Extra = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestRedactKeepsOrchestratorReasonCodes checks that the reason codes the
// orchestrator records itself survive minimal redaction, under policy v18.
func TestRedactKeepsOrchestratorReasonCodes(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
		keep  bool
	}{
		{"fail fast", ctrf.ExtraKeySkipReason, ctrf.SkipReasonFailFast, true},
		{"canceled", ctrf.ExtraKeySkipReason, ctrf.SkipReasonCanceled, true},
		{"timed out", ctrf.ExtraKeySkipReason, ctrf.SkipReasonTimedOut, true},
		{"no cluster", ctrf.ExtraKeySkipReason, ctrf.SkipReasonNoCluster, true},
		{"crashed", ctrf.ExtraKeySkipReason, ctrf.SkipReasonCrashed, true},
		{"unattributed", ctrf.ExtraKeySkipReason, ctrf.SkipReasonUnattributed, true},
		{"not applicable", ctrf.ExtraKeySkipReason, ctrf.SkipReasonNotApplicable, true},
		{"unsupported", ctrf.ExtraKeySkipReason, ctrf.SkipReasonUnsupported, true},
		{"deadline exceeded", ctrf.ExtraKeyFailReason, ctrf.FailReasonDeadlineExceeded, true},
		{"unlisted fail reason", ctrf.ExtraKeyFailReason, "anything-else", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _ := redact.CTRF(reportWithExtra(map[string]string{tt.key: tt.value}))
			got, ok := out.Results.Tests[0].Extra[tt.key]
			if ok != tt.keep || (tt.keep && got != tt.value) {
				t.Errorf("redacted %s = %q (present %v), want %q (present %v)", tt.key, got, ok, tt.value, tt.keep)
			}
		})
	}
	if redact.PolicyVersion != "v19" {
		t.Errorf("PolicyVersion = %q, want v19", redact.PolicyVersion)
	}
}

// TestCTRFKeepsEveryGPUAllocationPolicy checks that every pkg/validator/v1 GPU
// allocation policy survives redaction as configuredPolicy.
func TestCTRFKeepsEveryGPUAllocationPolicy(t *testing.T) {
	for _, policy := range []string{
		validatorv1.GPUAllocationPolicyUnspecified,
		validatorv1.GPUAllocationPolicyDevicePluginExtendedResource,
		validatorv1.GPUAllocationPolicyDRAResourceClaim,
		validatorv1.GPUAllocationPolicyDRAExtendedResource,
	} {
		t.Run(policy, func(t *testing.T) {
			out, _ := redact.CTRF(reportWithExtra(map[string]string{"configuredPolicy": policy}))
			if got := out.Results.Tests[0].Extra["configuredPolicy"]; got != policy {
				t.Errorf("configuredPolicy %q dropped by redaction (got %q)", policy, got)
			}
		})
	}
}

// reportWithExtra builds a minimal one-test CTRF report carrying extra, for
// exercising the Extra allowlist in isolation.
func reportWithExtra(extra map[string]string) *ctrf.Report {
	return &ctrf.Report{
		ReportFormat: ctrf.ReportFormatCTRF,
		SpecVersion:  ctrf.SpecVersion,
		GeneratedBy:  "aicr",
		Results: ctrf.Results{
			Tool:    ctrf.Tool{Name: "chainsaw", Version: "0.2.0"},
			Summary: ctrf.Summary{Tests: 1, Passed: 1},
			Tests: []ctrf.TestResult{
				{Name: "t", Status: ctrf.StatusPassed, Suite: []string{"deploy"}, Extra: extra},
			},
		},
	}
}

func TestCTRFAppliedRulesIncludeExtraAllowlist(t *testing.T) {
	_, rules := redact.CTRF(sampleReport())
	found := slices.Contains(rules, "ctrf.tests.extra.allowlist")
	if !found {
		t.Errorf("applied rules must include ctrf.tests.extra.allowlist, got %v", rules)
	}
}

func TestCTRFDoesNotMutateInput(t *testing.T) {
	in := sampleReport()
	_, _ = redact.CTRF(in)
	if in.Results.Tests[0].Stdout == nil || in.Results.Tests[1].Message == "" {
		t.Errorf("CTRF must not mutate its input")
	}
	// The input Extra maps must be untouched (rebuilt fresh, not filtered in place).
	if _, ok := in.Results.Tests[0].Extra["podName"]; !ok {
		t.Errorf("CTRF must not mutate input Extra: podName was removed from t1")
	}
	if in.Results.Tests[1].Extra["internalIP"] != "10.0.0.5" {
		t.Errorf("CTRF must not mutate input Extra: t2 internalIP altered")
	}
}

func TestCTRFAppliedRulesSortedNonEmpty(t *testing.T) {
	_, rules := redact.CTRF(sampleReport())
	if len(rules) == 0 {
		t.Fatalf("expected applied rules")
	}
	if !sortedUnique(rules) {
		t.Errorf("applied rules must be sorted and unique: %v", rules)
	}
}

func TestCTRFNilReturnsNil(t *testing.T) {
	out, rules := redact.CTRF(nil)
	if out != nil || rules != nil {
		t.Errorf("nil report should yield nil, nil")
	}
}

func sortedUnique(s []string) bool {
	for i := 1; i < len(s); i++ {
		if s[i-1] >= s[i] {
			return false
		}
	}
	return true
}

// TestSnapshotDropsItemsFromAllowlistedSubtype pins the second redaction layer.
//
// The allowlist drops label/taint by name, so Items on those never reach
// copySubtype. This covers the other case: an *allowlisted* subtype that
// carries Items. copySubtype rebuilds the subtype from the allowlisted Data
// keys alone and never assigns Items, so node names or other identifiers
// attached as items cannot cross the publication boundary.
//
// Without this, a future "carry Items through" change would be a one-line
// fail-open with a fully green suite.
func TestSnapshotDropsItemsFromAllowlistedSubtype(t *testing.T) {
	snap := &snapshotter.Snapshot{
		Measurements: []*measurement.Measurement{
			measurement.NewMeasurement(measurement.TypeNodeTopology).
				WithSubtype(measurement.Subtype{
					Name: "summary",
					Data: map[string]measurement.Reading{
						"node-count":  measurement.Int(3),
						"label-count": measurement.Int(9),
					},
					// Identifiers deliberately attached to an allowlisted subtype.
					Items: []measurement.ItemEntry{{
						Context: map[string]string{"key": "kubernetes.io/hostname", "value": "gpu-node-01"},
						Data: map[string]measurement.Reading{
							"node-count": measurement.Int(2),
							"node-list":  measurement.Str("gpu-node-01,gpu-node-02"),
							"truncated":  measurement.Bool(false),
						},
					}},
				}).
				Build(),
		},
	}

	got, _ := redact.Snapshot(snap)

	for _, m := range got.Measurements {
		for i := range m.Subtypes {
			st := &m.Subtypes[i]
			if len(st.Items) != 0 {
				t.Errorf("subtype %q retained %d items after redaction; Items must never cross "+
					"the publication boundary", st.Name, len(st.Items))
			}
		}
	}

	// The allowlisted Data keys must still survive — this is a drop of Items,
	// not of the subtype.
	st := got.Measurements[0].GetSubtype("summary")
	if st == nil {
		t.Fatal("allowlisted summary subtype was dropped entirely")
	}
	if _, err := st.GetInt64("node-count"); err != nil {
		t.Errorf("allowlisted key node-count did not survive redaction: %v", err)
	}
}

func reportWithProvenance(p *ctrf.RuntimeProvenance) *ctrf.Report {
	r := reportWithExtra(nil)
	r.Results.Tests[0].RuntimeProvenance = p
	return r
}

func TestCTRFBoundsImages(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	valid := ctrf.PodImage{Image: "ghcr.io/x/deployment:v1", Digest: digest, Platform: "linux/arm64"}
	validSHA512 := ctrf.PodImage{Image: "ghcr.io/x/sidecar:v1", Digest: "sha512:" + strings.Repeat("b", 128), Platform: "linux/arm64"}
	in := reportWithExtra(nil)
	in.Results.Tests[0].Images = []ctrf.PodImage{
		{Image: "ghcr.io/x/deployment:v1", Digest: "sha256:short"},
		{Image: "ghcr.io/x/deployment:v1", Digest: digest, Platform: "node gpu-0"},
		{Image: "arn:aws:iam::123456789012:role/x"},
		valid,
		validSHA512,
	}
	out, rules := redact.CTRF(in)
	if got, want := out.Results.Tests[0].Images, []ctrf.PodImage{valid, validSHA512}; !reflect.DeepEqual(got, want) {
		t.Errorf("bounded images = %+v, want %+v", got, want)
	}
	if in.Results.Tests[0].Images[0].Digest != "sha256:short" {
		t.Errorf("CTRF mutated its input images: %+v", in.Results.Tests[0].Images)
	}
	if !slices.Contains(rules, "ctrf.tests.images.bound") {
		t.Errorf("applied rules must name the images bound, got %v", rules)
	}
}

func TestCTRFCapsImageRecords(t *testing.T) {
	in := reportWithExtra(nil)
	invalid := ctrf.PodImage{Image: "arn:aws:iam::123456789012:role/x"}
	in.Results.Tests[0].Images = []ctrf.PodImage{invalid}
	for i := range defaults.ValidatorMaxImageRecords + 1 {
		in.Results.Tests[0].Images = append(in.Results.Tests[0].Images,
			ctrf.PodImage{Image: "ghcr.io/x/y:v" + strconv.Itoa(i)})
	}
	out, _ := redact.CTRF(in)
	got := out.Results.Tests[0].Images
	if len(got) != defaults.ValidatorMaxImageRecords {
		t.Fatalf("kept %d images, want %d", len(got), defaults.ValidatorMaxImageRecords)
	}
	if got[0].Image != "ghcr.io/x/y:v0" {
		t.Errorf("first kept image = %q, want the first valid record", got[0].Image)
	}
}

// TestCTRFBoundsRuntimeProvenance covers #2297's evidence carrier policy: the
// record survives minimal redaction only as digests plus template KEYS, with
// operator-authored keys collapsed and ill-formed records dropped whole.
func TestCTRFBoundsRuntimeProvenance(t *testing.T) {
	sha := func(c byte) string { return string(bytes.Repeat([]byte{c}, 64)) }
	tests := []struct {
		name string
		in   *ctrf.RuntimeProvenance
		want *ctrf.RuntimeProvenance
	}{
		{"absent stays absent", nil, nil},
		{
			name: "well-formed record survives with selectors collapsed, keys sorted and deduplicated",
			in: &ctrf.RuntimeProvenance{ShippedDigest: sha('a'), DerivedDigest: sha('b'),
				OverriddenPaths: []string{"spec.containers[node].image", "spec.containers[node].args", "spec.containers[node].args"},
				InheritedPaths:  []string{"spec.containers[node].env[NCCL_SOCKET_IFNAME].value"}},
			want: &ctrf.RuntimeProvenance{ShippedDigest: sha('a'), DerivedDigest: sha('b'),
				OverriddenPaths: []string{"spec.containers[*].args", "spec.containers[*].image"},
				InheritedPaths:  []string{"spec.containers[*].env[NCCL_SOCKET_IFNAME].value"}},
		},
		{
			name: "malformed digest drops the whole record",
			in:   &ctrf.RuntimeProvenance{ShippedDigest: "ABC", DerivedDigest: sha('b'), InheritedPaths: []string{"spec.hostNetwork"}},
			want: nil,
		},
		{
			name: "exact vendor keys kept, operator keys and list names collapsed, free text dropped",
			in: &ctrf.RuntimeProvenance{ShippedDigest: sha('a'), DerivedDigest: sha('b'),
				InheritedPaths: []string{
					"metadata.annotations.networking.gke.io/interfaces",
					"metadata.annotations.devices.gke.io/container.tcpxo-daemon",
					"metadata.annotations.evil.gke.io/customer-x",              // subdomain is not ownership
					"metadata.annotations.networking.gke.io/customer-prod",     // exact domain, operator local part
					"spec.containers[node].env[NCCL_CUSTOMER_ACME_PROD].value", // allowed prefix, operator name
					"spec.initContainers[setup].resources.limits.acme.internal/project-prod",
					"spec.containers[node].resources.limits.nvidia.com/gpu",
					"spec.containers[node].resources.requests.memory",
					"spec.overhead.acme.internal/tax",
					"spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution.labelSelector.matchLabels.team-x",
					"spec.volumes[cache].csi.volumeAttributes.bucket-customer-prod",
					"metadata.labels.team-payments-prod",
					"spec.nodeSelector.cloud.google.com/gke-accelerator",
					"spec.nodeSelector.my-org/private-pool-10.0.0.5",
					"spec.nodeSelector.pool",
					"spec.volumes[nvtcpxo-libraries].hostPath.path",
					"spec.volumes[customer-secret-cache].secret.secretName",
					"spec.containers[node].env[PROJECT_X_TOKEN].value",
					"spec.containers[node].env[NCCL_FASTRAK_IFNAME].value",
					"spec.containers[node].env[LD_LIBRARY_PATH].value",
					"spec.containers[node].volumeMounts[customer-secret-cache].mountPath",
					"spec.initContainers[tcpxo-daemon].image",
					"free text with spaces",
					"spec.containers[node].env[X].value=10.0.0.5",
					"spec.customer-prod-cluster",             // non-schema structural segment
					"spec.containers[node].acmeTenant.value", // camelCase but not a field
					"acme.internal/x",                        // no schema root at all
				}},
			want: &ctrf.RuntimeProvenance{ShippedDigest: sha('a'), DerivedDigest: sha('b'),
				InheritedPaths: []string{
					"metadata.annotations",
					"metadata.annotations.devices.gke.io/container.tcpxo-daemon",
					"metadata.annotations.networking.gke.io/interfaces",
					"metadata.labels",
					"spec.affinity.podAntiAffinity.requiredDuringSchedulingIgnoredDuringExecution.labelSelector.matchLabels",
					"spec.containers[*].env[*].value",
					"spec.containers[*].env[LD_LIBRARY_PATH].value",
					"spec.containers[*].env[NCCL_FASTRAK_IFNAME].value",
					"spec.containers[*].resources.limits.nvidia.com/gpu",
					"spec.containers[*].resources.requests",
					"spec.containers[*].volumeMounts[*].mountPath",
					"spec.initContainers[*].image",
					"spec.initContainers[*].resources.limits",
					"spec.nodeSelector",
					"spec.nodeSelector.cloud.google.com/gke-accelerator",
					"spec.overhead",
					"spec.volumes[*].csi.volumeAttributes",
					"spec.volumes[*].hostPath.path",
					"spec.volumes[*].secret.secretName",
				}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, rules := redact.CTRF(reportWithProvenance(tt.in))
			got := out.Results.Tests[0].RuntimeProvenance
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("bounded provenance = %+v, want %+v", got, tt.want)
			}
			if !slices.Contains(rules, "ctrf.tests.runtimeProvenance.bound") {
				t.Errorf("applied rules must name the provenance bound, got %v", rules)
			}
		})
	}
}

func TestCTRFRuntimeProvenancePathBounds(t *testing.T) {
	sha := func(c byte) string { return string(bytes.Repeat([]byte{c}, 64)) }
	// Distinct, schema-valid structural paths: pairs of real field names.
	fields := []string{"affinity", "containers", "dnsConfig", "hostAliases", "initContainers", "os", "overhead",
		"resourceClaims", "schedulingGates", "securityContext", "tolerations", "topologySpreadConstraints", "volumes",
		"ephemeralContainers", "readinessGates", "imagePullSecrets", "hostname", "subdomain", "nodeName", "priority",
		"runtimeClassName", "serviceAccountName", "schedulerName", "restartPolicy", "hostNetwork", "hostPID", "hostIPC",
		"shareProcessNamespace", "enableServiceLinks", "preemptionPolicy", "setHostnameAsFQDN", "hostUsers", "resources", "name"}
	many := make([]string, 0, len(fields)*len(fields))
	for _, a := range fields {
		for _, b := range fields {
			many = append(many, "spec."+a+"."+b)
		}
	}
	if len(many) <= 1024 {
		t.Fatalf("control: need more than 1024 distinct paths, have %d", len(many))
	}
	out, _ := redact.CTRF(reportWithProvenance(&ctrf.RuntimeProvenance{
		ShippedDigest: sha('a'), DerivedDigest: sha('b'),
		OverriddenPaths: many,
		InheritedPaths:  []string{"has space", "bad;char"},
	}))
	got := out.Results.Tests[0].RuntimeProvenance
	if got == nil {
		t.Fatal("well-formed digests must keep the record")
	}
	if len(got.OverriddenPaths) != 1024 {
		t.Errorf("override list = %d entries, want capped at 1024", len(got.OverriddenPaths))
	}
	if got.InheritedPaths != nil {
		t.Errorf("paths failing the key grammar must drop to nil, got %v", got.InheritedPaths)
	}
}

// TestCTRFOmitsScaleRecord pins the fail-closed treatment of the per-test
// scale record: it is a pod's own account of a disruptive run, naming the
// namespaces and workloads it touched, and no minimal-evidence policy decides
// yet what of it may be published. The rule must also be announced, because
// the applied-rule list is signed into the predicate and a verifier reads it
// to learn which scrubs ran.
func TestCTRFOmitsScaleRecord(t *testing.T) {
	in := sampleReport()
	in.Results.Tests[0].Scale = &ctrf.ScaleResult{
		Execution:    ctrf.ScaleExecutionStarted,
		Cleanup:      ctrf.ScaleCleanupResidue,
		Residue:      []string{"ns/aicr-scale-0001"},
		ObservedLoad: []ctrf.ScaleQuantity{{Name: "ready-nodes", Unit: "nodes", Value: 300}},
	}

	out, rules := redact.CTRF(in)

	for i, tr := range out.Results.Tests {
		if tr.Scale != nil {
			t.Errorf("test[%d] scale must be omitted, got %+v", i, tr.Scale)
		}
	}
	if !slices.Contains(rules, "ctrf.tests.omit:scale") {
		t.Errorf("applied rules must announce the scale scrub, got %v", rules)
	}
	// The scrub must not reach back into the caller's report: the redacted
	// copy shares the pointer until it is cleared.
	if in.Results.Tests[0].Scale == nil {
		t.Error("redaction cleared the caller's scale record")
	}
}

// TestPolicyVersionTracksTheRuleSet pins that the signed policy version and
// the CTRF rule list move together. The applied-rule list is signed into
// the predicate, so a scrub added or removed without a version bump leaves
// verifiers unable to tell which rules produced a bundle.
//
// Only the CTRF list is pinned here. snapshotAppliedRules and
// textAppliedRules are signed too and are not, so a snapshot or text rule
// added without a bump passes this test.
//
// The pinned pair below must be updated deliberately, in the same change as
// the rule and the PolicyVersion doc's version history. That is the point:
// an accidental change fails, and a considered one costs one line.
func TestPolicyVersionTracksTheRuleSet(t *testing.T) {
	const (
		wantVersion = "v19"
		wantRules   = "ctrf.environment.extra.artifacts.bound,ctrf.environment.extra.bound,ctrf.tests.extra.allowlist," +
			"ctrf.tests.images.bound,ctrf.tests.omit:message,ctrf.tests.omit:scale," +
			"ctrf.tests.omit:stdout,ctrf.tests.runtimeProvenance.bound"
	)

	_, rules := redact.CTRF(sampleReport())
	got := strings.Join(rules, ",")
	if got == wantRules && redact.PolicyVersion == wantVersion {
		return
	}
	if got != wantRules {
		t.Errorf("CTRF rule set changed:\n got  %s\n want %s\nBump PolicyVersion (now %q) and update this test together.",
			got, wantRules, redact.PolicyVersion)
	}
	if redact.PolicyVersion != wantVersion {
		t.Errorf("PolicyVersion = %q, want %q — update this test with the version history in the PolicyVersion doc comment.",
			redact.PolicyVersion, wantVersion)
	}
}
