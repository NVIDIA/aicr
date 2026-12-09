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

package uatbroker

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
)

const validRegistryYAML = `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-0cbe491320188dfa6
    accelerator: h100
    gpu-count: 8
    cluster-config-path: tests/uat/aws/cluster-config.yaml
    test-config-dir: tests/uat/aws/tests
  - name: gcp-h100
    slug: gh1
    cloud: gcp
    reservation-id: projects/p/reservations/r
    accelerator: h100
    gpu-count: 8
    cluster-config-path: tests/uat/gcp/cluster-config.yaml
    test-config-dir: tests/uat/gcp/tests
`

func TestParseRegistry(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		wantErr bool
		// code is the expected pkg/errors code when wantErr is true.
		code errors.ErrorCode
	}{
		{name: "valid", yaml: validRegistryYAML},
		{
			name:    "empty document",
			yaml:    "reservations: []",
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// Zero-byte input takes the decoder's io.EOF path and must
			// surface the canonical "no reservations" validation error.
			name:    "zero-byte input",
			yaml:    "",
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name:    "malformed yaml",
			yaml:    "reservations: [oops",
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// KnownFields: a mistyped row key must fail the parse, not
			// silently leave the real field on its default (fail open).
			name: "mistyped row key fails closed",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    nightly-intnts: []
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "unknown top-level key fails closed",
			yaml: `
reservatons:
  - name: aws-h100
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "empty name",
			yaml: `
reservations:
  - name: ""
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "unknown cloud",
			yaml: `
reservations:
  - name: foo-h100
    slug: fh1
    cloud: foo
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// Azure is a recognized cloud (PR: Azure UAT support).
			name: "azure cloud ok",
			yaml: `
reservations:
  - name: azure-h100
    slug: zh1
    cloud: azure
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: false,
		},
		{
			// reservation-id is optional: quota-backed capacity (e.g. Azure
			// subscription quota) has no capacity-reservation identifier.
			name: "missing reservation-id ok",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: false,
		},
		{
			name: "missing cluster-config-path",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "non-positive gpu-count",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 0
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			name: "duplicate name",
			yaml: `
reservations:
  - name: dup
    slug: d1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
  - name: dup
    slug: d2
    cloud: gcp
    reservation-id: cr-y
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c2.yaml
    test-config-dir: t2
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A name carrying an ERE metacharacter would corrupt the daytime
			// guard/teardown `grep -E` legacy-prefix scan (ADR-017), so it must be
			// rejected at the data source rather than silently read as "no match".
			name: "name with ERE metacharacter",
			yaml: `
reservations:
  - name: aws-h100(x)
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A '.' is an ERE metacharacter too (matches any char) — reject it.
			name: "name with dot",
			yaml: `
reservations:
  - name: aws.h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// Uppercase is not a valid cluster-name segment — reject it.
			name: "name with uppercase",
			yaml: `
reservations:
  - name: AWS-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A trailing hyphen would double the separator in the derived prefix
			// and is not a valid name ending — reject it.
			name: "name with trailing hyphen",
			yaml: `
reservations:
  - name: aws-h100-
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// slug is required (ADR-017): it is the daytime cluster's discovery
			// key, so a missing one must fail closed rather than derive an empty
			// prefix.
			name: "empty slug",
			yaml: `
reservations:
  - name: aws-h100
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A duplicate slug would collide two reservations' guard/teardown
			// prefix scans — reject it.
			name: "duplicate slug",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
  - name: gcp-h100
    slug: ah1
    cloud: gcp
    reservation-id: projects/p/reservations/r
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c2.yaml
    test-config-dir: t2
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A slug outside ^[a-z][a-z0-9]{1,3}$ (here: starts with a digit and
			// is too long) is not a safe cluster-name segment — reject it.
			name: "bad-charset slug",
			yaml: `
reservations:
  - name: aws-h100
    slug: 1abcd
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A single-character slug is below the 2-char floor (the pattern
			// requires at least one trailing alnum after the leading letter).
			name: "too-short slug",
			yaml: `
reservations:
  - name: aws-h100
    slug: a
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A five-character slug exceeds the 4-char ceiling — locked
			// independently of the charset so a length regression can't slip past
			// on a value that would also fail for a bad leading character.
			name: "too-long slug",
			yaml: `
reservations:
  - name: aws-h100
    slug: abcde
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// The minimum accepted length (2 chars): letter + one alnum.
			name: "min-length slug ok",
			yaml: `
reservations:
  - name: aws-h100
    slug: a1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
		},
		{
			// The maximum accepted length (4 chars).
			name: "max-length slug ok",
			yaml: `
reservations:
  - name: aws-h100
    slug: abcd
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
		},
		{
			// Empty/absent daytime-intent is valid — the reservation is simply
			// not in the daytime rotation.
			name: "empty daytime-intent ok",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
		},
		{
			name: "valid daytime-intent",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    daytime-intent: inference
`,
		},
		{
			name: "unknown daytime-intent",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    daytime-intent: serving
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// Empty/absent nightly-intents is valid — it defaults to [training].
			name: "empty nightly-intents ok",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
`,
		},
		{
			name: "valid nightly-intents both",
			yaml: `
reservations:
  - name: gcp-h100
    slug: gh1
    cloud: gcp
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    nightly-intents: [training, inference]
`,
		},
		{
			name: "unknown nightly-intent in list",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    nightly-intents: [training, serving]
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// A duplicate would double-run the same cell — reject it.
			name: "duplicate nightly-intent in list",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    nightly-intents: [training, training]
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// The floors moved to tests/uat/compat.yaml (#2860); strict decoding
			// must reject a leftover key loudly rather than ignore the gate.
			name: "retired nightly-intent-min-versions key",
			yaml: `
reservations:
  - name: azure-h100
    slug: zh1
    cloud: azure
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    nightly-intents: [training, inference]
    nightly-intent-min-versions:
      inference: v0.18.0
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// Two daytime reservations on one cloud would contend for the same
			// reservation (a cloud cannot hold both a held daytime cluster and the
			// nightly batch at once), so Validate must reject it.
			name: "two daytime reservations same cloud",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    daytime-intent: training
  - name: aws-b200
    slug: ab2
    cloud: aws
    reservation-id: cr-y
    accelerator: b200
    gpu-count: 8
    cluster-config-path: c2.yaml
    test-config-dir: t2
    daytime-intent: inference
`,
			wantErr: true,
			code:    errors.ErrCodeInvalidRequest,
		},
		{
			// Two daytime reservations across DIFFERENT clouds is fine — that is
			// exactly the launch topology (AWS training + GCP inference).
			name: "daytime reservations across clouds ok",
			yaml: `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    daytime-intent: training
  - name: gcp-h100
    slug: gh1
    cloud: gcp
    reservation-id: projects/p/reservations/r
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c2.yaml
    test-config-dir: t2
    daytime-intent: inference
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg, err := ParseRegistry([]byte(tt.yaml))
			if (err != nil) != tt.wantErr {
				t.Fatalf("ParseRegistry err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if errorstest.ReportedCode(err) != tt.code {
					t.Errorf("error code = %v, want %v", err, tt.code)
				}
				return
			}
			if reg == nil {
				t.Fatal("ParseRegistry returned nil registry without error")
			}
		})
	}
}

func TestRegistryLookup(t *testing.T) {
	reg, err := ParseRegistry([]byte(validRegistryYAML))
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}

	res, err := reg.Lookup("gcp-h100")
	if err != nil {
		t.Fatalf("Lookup(gcp-h100): %v", err)
	}
	if res.Cloud != CloudGCP || res.ReservationID != "projects/p/reservations/r" {
		t.Errorf("Lookup(gcp-h100) = %+v, want cloud=gcp id=projects/p/reservations/r", res)
	}

	if _, missErr := reg.Lookup("does-not-exist"); errorstest.ReportedCode(missErr) != errors.ErrCodeNotFound {
		t.Errorf("Lookup(missing) error = %v, want ErrCodeNotFound", missErr)
	}

	// Mutating the returned reservation must not leak into the registry.
	res.Name = "mutated"
	again, lookupErr := reg.Lookup("gcp-h100")
	if lookupErr != nil {
		t.Fatalf("re-Lookup(gcp-h100): %v", lookupErr)
	}
	if again.Name != "gcp-h100" {
		t.Errorf("Lookup returned an aliased internal pointer; mutation leaked: %q", again.Name)
	}
}

func TestRegistryNamesOrder(t *testing.T) {
	reg, err := ParseRegistry([]byte(validRegistryYAML))
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	got := reg.Names()
	want := []string{"aws-h100", "gcp-h100"}
	if len(got) != len(want) {
		t.Fatalf("Names() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("Names()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestLoadRegistryFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "reservations.yaml")
	if err := os.WriteFile(path, []byte(validRegistryYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	reg, err := LoadRegistryFile(path)
	if err != nil {
		t.Fatalf("LoadRegistryFile: %v", err)
	}
	if len(reg.Reservations) != 2 {
		t.Errorf("loaded %d reservations, want 2", len(reg.Reservations))
	}

	if _, err := LoadRegistryFile(filepath.Join(dir, "nope.yaml")); errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("LoadRegistryFile(missing) error = %v, want ErrCodeInvalidRequest", err)
	}
}

func TestDaytimeAssignments(t *testing.T) {
	// Only rows with a non-empty daytime-intent appear, in document order.
	const yaml = `
reservations:
  - name: aws-h100
    slug: ah1
    cloud: aws
    reservation-id: cr-x
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    daytime-intent: training
  - name: gcp-h100
    slug: gh1
    cloud: gcp
    reservation-id: projects/p/reservations/r
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c2.yaml
    test-config-dir: t2
    daytime-intent: inference
  - name: aws-b200
    slug: ab2
    cloud: aws
    reservation-id: cr-y
    accelerator: b200
    gpu-count: 8
    cluster-config-path: c3.yaml
    test-config-dir: t3
`
	reg, err := ParseRegistry([]byte(yaml))
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	got := reg.DaytimeAssignments()
	want := []DaytimeAssignment{
		{Reservation: "aws-h100", Intent: IntentTraining},
		{Reservation: "gcp-h100", Intent: IntentInference},
	}
	if len(got) != len(want) {
		t.Fatalf("DaytimeAssignments() = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("DaytimeAssignments()[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestDaytimeAssignmentsNone(t *testing.T) {
	// A registry with no daytime-intent rows yields an empty (non-nil) slice —
	// the scheduler's matrix is then empty and it dispatches nothing.
	reg, err := ParseRegistry([]byte(validRegistryYAML))
	if err != nil {
		t.Fatalf("ParseRegistry: %v", err)
	}
	if got := reg.DaytimeAssignments(); len(got) != 0 {
		t.Errorf("DaytimeAssignments() = %+v, want empty", got)
	}
}

func TestDaytimeTeardownAssignments(t *testing.T) {
	tests := []struct {
		name string
		rows []Reservation
		// want is never nil: the encoder turns a nil slice into null, which
		// the scheduler's `matrix != '[]'` guard does not catch.
		want []DaytimeAssignment
	}{
		{
			name: "every non-kind row in registry order, intent or training",
			rows: []Reservation{
				{Name: "aws-a", Cloud: CloudAWS, DaytimeIntent: IntentTraining},
				{Name: "kind-a", Cloud: CloudKind, DaytimeIntent: IntentTraining},
				{Name: "gcp-a", Cloud: CloudGCP, DaytimeIntent: IntentInference},
				{Name: "aws-b", Cloud: CloudAWS},
				{Name: "azure-a", Cloud: CloudAzure},
			},
			want: []DaytimeAssignment{
				{Reservation: "aws-a", Intent: IntentTraining},
				{Reservation: "gcp-a", Intent: IntentInference},
				{Reservation: "aws-b", Intent: IntentTraining},
				{Reservation: "azure-a", Intent: IntentTraining},
			},
		},
		{
			name: "kind-only registry",
			rows: []Reservation{{Name: "kind-a", Cloud: CloudKind}},
			want: []DaytimeAssignment{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := &Registry{Reservations: tt.rows}
			got := reg.DaytimeTeardownAssignments()
			if got == nil || !slices.Equal(got, tt.want) {
				t.Errorf("DaytimeTeardownAssignments() = %#v, want %#v", got, tt.want)
			}
		})
	}
}

// TestCommittedRegistryValid guards the actual checked-in registry: it must
// parse, validate, and carry the launch reservations. A bad data edit fails
// here before it can break the broker workflows.
func TestCommittedRegistryValid(t *testing.T) {
	reg, err := LoadRegistryFile(filepath.Join("..", "..", "infra", "uat", "reservations.yaml"))
	if err != nil {
		t.Fatalf("committed reservations.yaml invalid: %v", err)
	}
	want := map[string]string{
		"aws-h100":       CloudAWS,
		"aws-h100-dev-1": CloudAWS,
		"aws-h100-dev-2": CloudAWS,
		"aws-gb300-1":    CloudAWS,
		"aws-gb300-2":    CloudAWS,
		"aws-l4":         CloudAWS,
		"gcp-h100":       CloudGCP,
		"azure-h100":     CloudAzure,
		"kind-h100":      CloudKind,
	}
	for name, cloud := range want {
		res, err := reg.Lookup(name)
		if err != nil {
			t.Errorf("committed registry missing %q: %v", name, err)
			continue
		}
		if res.Cloud != cloud {
			t.Errorf("%q cloud = %q, want %q", name, res.Cloud, cloud)
		}
	}

	// The registry must carry EXACTLY these reservations. The positive lookup
	// loop above would still pass if the retired aws-gb200 row (or any other)
	// were re-added, so lock the full set here — a re-add or a stray row fails
	// closed rather than sliding in unnoticed.
	gotNames := append([]string(nil), reg.Names()...)
	slices.Sort(gotNames)
	wantNames := []string{
		"aws-gb300-1", "aws-gb300-2", "aws-h100", "aws-h100-dev-1", "aws-h100-dev-2",
		"aws-l4", "azure-h100", "gcp-h100", "kind-h100",
	}
	if !slices.Equal(gotNames, wantNames) {
		t.Errorf("committed registry reservations = %v, want exactly %v", gotNames, wantNames)
	}

	// The three AWS H100 slots are leases over ONE physical reservation — the
	// shape that lets a daytime cluster and a nightly cell run as independent
	// 2-node clusters instead of contending for one lease. All three must stay
	// on the same reservation-id and cluster-config: that is what bounds AICR to
	// 3 slots x desired 2 = 6 instances there, and a slot pointed at different
	// capacity would silently raise the ceiling.
	//
	// The slots also carry the day/night SPLIT that makes them concurrent:
	// dev-1 holds the daytime cluster and runs no nightly cells, aws-h100 runs
	// the nightly batch and holds no daytime intent, dev-2 is a manual spare.
	// Collapsing that split would silently restore the contention this shape
	// exists to remove, so lock it.
	awsSlots := []string{"aws-h100", "aws-h100-dev-1", "aws-h100-dev-2"}
	var awsReservationID, awsConfig string
	for _, name := range awsSlots {
		slot, slotErr := reg.Lookup(name)
		if slotErr != nil {
			t.Errorf("committed registry missing %q: %v", name, slotErr)
			continue
		}
		if awsReservationID == "" {
			awsReservationID, awsConfig = slot.ReservationID, slot.ClusterConfigPath
			continue
		}
		if slot.ReservationID != awsReservationID {
			t.Errorf("%s reservation-id = %q, want %q (slots share one reservation)",
				name, slot.ReservationID, awsReservationID)
		}
		if slot.ClusterConfigPath != awsConfig {
			t.Errorf("%s cluster-config-path = %q, want %q (slots share one config)",
				name, slot.ClusterConfigPath, awsConfig)
		}
	}

	// dev-1: daytime only. OrDefault, not the raw field — it returns
	// [training] when the key is absent, so an empty result proves the explicit
	// opt-out is present rather than the key having been dropped.
	if slot1, slotErr := reg.Lookup("aws-h100-dev-1"); slotErr == nil {
		if got := slot1.NightlyIntentsOrDefault(); len(got) != 0 {
			t.Errorf("aws-h100-dev-1 nightly-intents = %v, want empty (daytime slot)", got)
		}
		if slot1.DaytimeIntent != IntentTraining {
			t.Errorf("aws-h100-dev-1 daytime-intent = %q, want %q", slot1.DaytimeIntent, IntentTraining)
		}
	}

	// dev-2: a spare manual-dispatch slot; no nightly cells and never the
	// daytime intent.
	if slot2, slotErr := reg.Lookup("aws-h100-dev-2"); slotErr == nil {
		if got := slot2.NightlyIntentsOrDefault(); len(got) != 0 {
			t.Errorf("aws-h100-dev-2 nightly-intents = %v, want empty (nightly runs on aws-h100)", got)
		}
		if slot2.DaytimeIntent != "" {
			t.Errorf("aws-h100-dev-2 daytime-intent = %q, want empty (aws-h100-dev-1 holds it)", slot2.DaytimeIntent)
		}
	}

	// aws-h100 (dev reservation) is the AWS nightly lane, running both intents;
	// never the daytime one.
	if dev, devErr := reg.Lookup("aws-h100"); devErr == nil {
		if got := dev.NightlyIntentsOrDefault(); !slices.Equal(got, []string{IntentTraining, IntentInference}) {
			t.Errorf("aws-h100 nightly-intents = %v, want [training inference]", got)
		}
		if dev.DaytimeIntent != "" {
			t.Errorf("aws-h100 daytime-intent = %q, want empty (aws-h100-dev-1 holds it)", dev.DaytimeIntent)
		}
	}

	// The committed daytime-name discovery slugs (ADR-017). Locked here so a
	// future edit cannot silently rename or collide a slug — the daytime
	// cluster name (aicr-uat-day-<slug>-<slot>-<run_id>) and its guard/teardown
	// scans key off these exact values.
	wantSlug := map[string]string{
		"aws-h100":       "ah1",
		"aws-h100-dev-1": "dh1",
		"aws-h100-dev-2": "dh2",
		"aws-gb300-1":    "ag3",
		"aws-gb300-2":    "ag4",
		"aws-l4":         "al4",
		"gcp-h100":       "gh1",
		"azure-h100":     "zh1",
		"kind-h100":      "kh1",
	}

	// The GB300 slots are two leases over ONE physical reservation, the shape
	// that lets a daytime cluster and a nightly cell run concurrently. Both
	// must stay on the same reservation-id and cluster-config: that is what
	// bounds AICR to 2 slots x desired 2 = 4 instances there.
	//
	// Both are also in bring-up — manually dispatchable, excluded from the
	// nightly batch — which keeps an unproven Blackwell lane off the nightly
	// critical path. OrDefault, not the raw field: it returns [training] when
	// the key is absent, so an empty result proves the explicit opt-out is
	// present rather than the key having been dropped.
	//
	// Neither may hold the AWS daytime-intent while aws-h100-dev-1 does: only
	// one reservation per cloud may carry it.
	var gbReservation, gbConfig string
	for _, name := range []string{"aws-gb300-1", "aws-gb300-2"} {
		slot, slotErr := reg.Lookup(name)
		if slotErr != nil {
			t.Errorf("committed registry missing %q: %v", name, slotErr)
			continue
		}
		if got := slot.NightlyIntentsOrDefault(); len(got) != 0 {
			t.Errorf("%s nightly-intents = %v, want empty (bring-up opt-out)", name, got)
		}
		if slot.DaytimeIntent != "" {
			t.Errorf("%s daytime-intent = %q, want empty (aws-h100-dev-1 holds it)", name, slot.DaytimeIntent)
		}
		if gbReservation == "" {
			gbReservation, gbConfig = slot.ReservationID, slot.ClusterConfigPath
			continue
		}
		if slot.ReservationID != gbReservation {
			t.Errorf("%s reservation-id = %q, want %q (slots share one reservation)",
				name, slot.ReservationID, gbReservation)
		}
		if slot.ClusterConfigPath != gbConfig {
			t.Errorf("%s cluster-config-path = %q, want %q (slots share one config)",
				name, slot.ClusterConfigPath, gbConfig)
		}
	}
	for name, slug := range wantSlug {
		res, lookupErr := reg.Lookup(name)
		if lookupErr != nil {
			t.Errorf("committed registry missing %q: %v", name, lookupErr)
			continue
		}
		if res.Slug != slug {
			t.Errorf("committed registry slug[%q] = %q, want %q", name, res.Slug, slug)
		}
	}

	// The launch cloud→flavor split (#1281, DC8): AWS hosts training, GCP hosts
	// inference. A future re-split changes these values here deliberately.
	assignments := reg.DaytimeAssignments()
	gotIntent := make(map[string]string, len(assignments))
	for _, a := range assignments {
		gotIntent[a.Reservation] = a.Intent
	}
	wantIntent := map[string]string{"aws-h100-dev-1": IntentTraining, "gcp-h100": IntentInference}
	for name, intent := range wantIntent {
		if gotIntent[name] != intent {
			t.Errorf("committed registry daytime-intent[%q] = %q, want %q", name, gotIntent[name], intent)
		}
	}
	// At most one daytime reservation per cloud: one reservation cannot host
	// both a held daytime cluster and the nightly batch at once.
	perCloud := make(map[string]int)
	for _, a := range assignments {
		res, lookupErr := reg.Lookup(a.Reservation)
		if lookupErr != nil {
			t.Fatalf("Lookup(%q): %v", a.Reservation, lookupErr)
		}
		perCloud[res.Cloud]++
	}
	for cloud, n := range perCloud {
		if n > 1 {
			t.Errorf("cloud %q has %d daytime reservations, want at most 1 (both flavors per cloud is out of scope at launch)", cloud, n)
		}
	}

	// Nightly intents per reservation. AWS nightly runs on aws-h100 (dev
	// reservation); aws-h100-dev-2 is opted out (asserted above). A change to
	// any reservation's intent set changes this deliberately.
	wantNightly := map[string][]string{
		"aws-h100": {IntentTraining, IntentInference},
		// aws-l4 is in bring-up: manually dispatchable, out of the nightly
		// batch until a manual intent=inference run is green.
		"aws-l4":   {},
		"gcp-h100": {IntentTraining, IntentInference},
		// azure-h100 enrolled with [training] after the green manual
		// acceptance run (29125390442); inference joined after a green
		// manual intent=inference dispatch.
		"azure-h100": {IntentTraining, IntentInference},
		// kind-h100 (nvkind real-silicon lane, DC5 #1278) enrolled with both
		// intents after green manual H100 acceptance runs (training 29954092703,
		// inference 29965464868). Release cells are gated by the kind floor in
		// tests/uat/compat.yaml.
		"kind-h100": {IntentTraining, IntentInference},
	}
	for name, want := range wantNightly {
		res, lookupErr := reg.Lookup(name)
		if lookupErr != nil {
			t.Errorf("committed registry missing %q: %v", name, lookupErr)
			continue
		}
		got := res.NightlyIntentsOrDefault()
		if !slices.Equal(got, want) {
			t.Errorf("committed registry nightly-intents[%q] = %v, want %v", name, got, want)
		}
	}
}

// TestParseRegistryBareNullNightlyIntents locks the authoring edge documented
// on Reservation.NightlyIntents: a bare `nightly-intents:` (YAML null)
// decodes to nil — indistinguishable from an absent key — so the reservation
// resolves to the [training] default (opt-IN), and only an explicit `[]`
// opts out. KnownFields cannot catch this; if this test ever fails because
// the decode semantics changed, update the field's doc comment too.
func TestParseRegistryBareNullNightlyIntents(t *testing.T) {
	const doc = `
reservations:
  - name: azure-h100
    slug: zh1
    cloud: azure
    accelerator: h100
    gpu-count: 8
    cluster-config-path: c.yaml
    test-config-dir: t
    nightly-intents:
`
	reg, err := ParseRegistry([]byte(doc))
	if err != nil {
		t.Fatalf("ParseRegistry(bare-null nightly-intents) = %v, want nil error", err)
	}
	got := reg.Reservations[0].NightlyIntentsOrDefault()
	if len(got) != 1 || got[0] != IntentTraining {
		t.Errorf("NightlyIntentsOrDefault() = %v, want [%s] (bare null must behave as absent)", got, IntentTraining)
	}
}

func TestNightlyIntentsOrDefault(t *testing.T) {
	tests := []struct {
		name string
		set  []string
		want []string
	}{
		// Absent (nil) keeps the pre-DC3 training default.
		{"nil defaults to training", nil, []string{IntentTraining}},
		// Explicit empty list is a nightly OPT-OUT, not the default: a
		// quota-backed bring-up reservation must be manually dispatchable
		// without being swept into the nightly batch.
		{"explicit empty list opts out", []string{}, []string{}},
		{"explicit training only", []string{IntentTraining}, []string{IntentTraining}},
		{"both intents", []string{IntentTraining, IntentInference}, []string{IntentTraining, IntentInference}},
		{"inference only", []string{IntentInference}, []string{IntentInference}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Reservation{NightlyIntents: tt.set}
			if got := r.NightlyIntentsOrDefault(); !slices.Equal(got, tt.want) {
				t.Errorf("NightlyIntentsOrDefault() = %v, want %v", got, tt.want)
			}
		})
	}

	// Opt-out must be distinguishable from absent at the caller: the broker
	// prints strings.Join(...) — empty for opt-out — while nil (absent)
	// resolves to "training". slices.Equal treats nil and []string{} as equal,
	// so assert the length explicitly.
	r := Reservation{NightlyIntents: []string{}}
	if got := r.NightlyIntentsOrDefault(); len(got) != 0 {
		t.Errorf("explicit empty NightlyIntents = %v, want empty (opt-out)", got)
	}
}

// TestNightlyIntentsOrDefaultCopies verifies the returned slice is a copy —
// mutating it must not corrupt the registry's backing array.
func TestNightlyIntentsOrDefaultCopies(t *testing.T) {
	r := Reservation{NightlyIntents: []string{IntentTraining, IntentInference}}
	got := r.NightlyIntentsOrDefault()
	got[0] = "mutated"
	if r.NightlyIntents[0] != IntentTraining {
		t.Errorf("mutating the returned slice corrupted the reservation: %v", r.NightlyIntents)
	}
}

func TestCheckSkipDelete(t *testing.T) {
	tests := []struct {
		name       string
		cloud      string
		lifecycle  string
		skipDelete bool
		// wantErr lists substrings the error must contain. Empty means no error.
		wantErr []string
	}{
		{name: "false on a nightly cloud run", cloud: CloudAWS, lifecycle: LifecycleNightly},
		{name: "false with an unknown lifecycle", cloud: CloudGCP, lifecycle: "bogus"},
		{name: "true on the kind lane", cloud: CloudKind, lifecycle: LifecycleNightly, skipDelete: true},
		{name: "true with daytime-up", cloud: CloudGCP, lifecycle: LifecycleDaytimeUp, skipDelete: true},
		{name: "true with daytime-down", cloud: CloudAzure, lifecycle: LifecycleDaytimeDown, skipDelete: true},
		{
			name: "true on a nightly aws run", cloud: CloudAWS, lifecycle: LifecycleNightly, skipDelete: true,
			wantErr: []string{"lifecycle=nightly on reservation r1 (cloud aws)", "-f reservation=r1 -f intent=<intent> -f lifecycle=daytime-up, with this run's intent"},
		},
		{name: "true on a nightly gcp run", cloud: CloudGCP, lifecycle: LifecycleNightly, skipDelete: true, wantErr: []string{"(cloud gcp)"}},
		{name: "true on a nightly azure run", cloud: CloudAzure, lifecycle: LifecycleNightly, skipDelete: true, wantErr: []string{"(cloud azure)"}},
		{name: "true with an unknown lifecycle", cloud: CloudAWS, lifecycle: "bogus", skipDelete: true, wantErr: []string{"lifecycle=bogus"}},
		{name: "true with an empty lifecycle", cloud: CloudAWS, skipDelete: true, wantErr: []string{"lifecycle= on"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := &Reservation{Name: "r1", Cloud: tt.cloud}
			err := res.CheckSkipDelete(tt.lifecycle, tt.skipDelete)
			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error containing %q, got nil", tt.wantErr)
			}
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			for _, want := range tt.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}
