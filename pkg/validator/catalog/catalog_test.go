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

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/recipe/providertest"
	v1 "aicr.run/pkg/validator/v1"
	"gopkg.in/yaml.v3"
)

// TestCatalogTimeoutsFitFacadeBudget asserts every catalog entry's full
// per-check envelope stays below the facade-level ValidationOperationTimeout:
// the orchestrator wait (v1.WaitEnvelopeFor, which already covers the Job
// deadline and the SIGTERM window), the post-wait result capture
// (K8sCleanupTimeout), the pod termination wait
// (K8sPodTerminationWaitTimeout) and, when the wait failed or the check's pod
// was killed, the cleanup of the run's workload namespaces
// (ValidatorWorkloadNamespaceCleanupTimeout).
// Otherwise a controller/library caller (which gets that facade deadline when
// no explicit timeout is set) could hit the top-level "context deadline
// exceeded" before the per-check Job reaches its own verdict or, on the
// abandon or killed path, after the verdict is recorded but while the namespace
// cleanup is still running, ending the run with a deadline error.
func TestCatalogTimeoutsFitFacadeBudget(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	for _, v := range catalog.Validators {
		timeout := v.Timeout
		if timeout == 0 {
			timeout = defaults.ValidatorDefaultTimeout
		}
		envelope := v1.WaitEnvelopeFor(timeout) + defaults.K8sCleanupTimeout + defaults.K8sPodTerminationWaitTimeout +
			defaults.ValidatorWorkloadNamespaceCleanupTimeout
		if envelope >= defaults.ValidationOperationTimeout {
			t.Errorf("%s: per-check envelope %v (wait + capture + termination wait + namespace cleanup) must stay under ValidationOperationTimeout (%v)",
				v.Name, envelope, defaults.ValidationOperationTimeout)
		}
	}
}

// TestCatalogTimeoutsFitSweepMinAge asserts every catalog entry's full
// per-check envelope stays below ValidationSweepMinAge, the `aicr sweep`
// --older-than default: a namespace or run-scoped object younger than the
// floor may still belong to a run whose cleanup has not reached it, so the
// sweeper's age guard must outlast anything a check can legitimately keep.
func TestCatalogTimeoutsFitSweepMinAge(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	for _, v := range catalog.Validators {
		timeout := v.Timeout
		if timeout == 0 {
			timeout = defaults.ValidatorDefaultTimeout
		}
		envelope := v1.WaitEnvelopeFor(timeout) + defaults.K8sCleanupTimeout + defaults.K8sPodTerminationWaitTimeout
		if envelope >= defaults.ValidationSweepMinAge {
			t.Errorf("%s: per-check envelope %v (wait + capture + termination wait) must stay under ValidationSweepMinAge (%v)",
				v.Name, envelope, defaults.ValidationSweepMinAge)
		}
	}
}

// TestDeploymentPhaseEnvelopeFitsJobDeadline asserts that a Job running
// `aicr validate --phase deployment` with the published
// ValidateJobDeploymentDeadline as its activeDeadlineSeconds can run every
// deployment check to the end of its wait envelope (v1.WaitEnvelopeFor) plus
// the result capture (K8sCleanupTimeout). Otherwise a run in which every check
// hangs is SIGTERMed by the Job's deadline instead of reporting each check's
// result (issue #1632). The pod termination wait is not counted: by the time
// the envelope elapses the pod has already had its full SIGTERM window, so
// that wait returns without blocking.
func TestDeploymentPhaseEnvelopeFitsJobDeadline(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	var total time.Duration
	var checks int
	for _, v := range catalog.Validators {
		if v.Phase != string(v1.PhaseDeployment) {
			continue
		}
		timeout := v.Timeout
		if timeout == 0 {
			timeout = defaults.ValidatorDefaultTimeout
		}
		total += v1.WaitEnvelopeFor(timeout) + defaults.K8sCleanupTimeout
		checks++
	}
	if checks == 0 {
		t.Fatal("catalog has no deployment-phase validators — invariant cannot be verified")
	}
	if total >= defaults.ValidateJobDeploymentDeadline {
		t.Errorf("sum of %d deployment-phase check envelopes %v must stay under ValidateJobDeploymentDeadline (%v)",
			checks, total, defaults.ValidateJobDeploymentDeadline)
	}
}

// TestValidateJobTerminationGraceCoversCLICancellation pins that the published
// ValidateJobTerminationGrace covers the cleanup an interrupted
// `aicr validate` is budgeted for plus its result flush, so a Job deadline
// firing does not SIGKILL that cleanup (issue #1632).
func TestValidateJobTerminationGraceCoversCLICancellation(t *testing.T) {
	need := defaults.ValidationCancellationBudget + defaults.ValidatorResultFlushMargin
	if defaults.ValidateJobTerminationGrace < need {
		t.Errorf("ValidateJobTerminationGrace (%v) must cover the CLI cancellation budget plus the output flush margin (%v)",
			defaults.ValidateJobTerminationGrace, need)
	}
}

// TestValidateJobLimitsMatchTheDoc fails when the Job sizing that
// docs/user/validation.md publishes differs from the constants the tests above
// hold the catalog and cleanup budgets to. Job authors size from the page, and
// no code reads it.
func TestValidateJobLimitsMatchTheDoc(t *testing.T) {
	docPath := filepath.Join("..", "..", "..", "docs", "user", "validation.md")
	data, err := os.ReadFile(docPath) //nolint:gosec // fixed in-repo doc path
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	text := strings.Join(strings.Fields(string(data)), " ")
	deadline, grace := defaults.ValidateJobDeploymentDeadline, defaults.ValidateJobTerminationGrace
	for _, want := range []string{
		fmt.Sprintf("| `spec.activeDeadlineSeconds`, for `--phase deployment` | `%d` (%d minutes) |",
			int(deadline.Seconds()), int(deadline.Minutes())),
		fmt.Sprintf("| `spec.template.spec.terminationGracePeriodSeconds` | `%d` |", int(grace.Seconds())),
		fmt.Sprintf("`--timeout` plus %d minute (%d minutes by default)",
			int(defaults.SnapshotOperationGrace.Minutes()),
			int((defaults.CLISnapshotTimeout + defaults.SnapshotOperationGrace).Minutes())),
		fmt.Sprintf("(%d minutes for an entry without `timeout`)", int(defaults.ValidatorDefaultTimeout.Minutes())),
		fmt.Sprintf("add %s per check", v1.WaitEnvelopeFor(0)+defaults.K8sCleanupTimeout),
	} {
		if !strings.Contains(text, want) {
			t.Errorf("%s does not say %q", docPath, want)
		}
	}
}

// TestExpectedResourcesCatalogEnvelope asserts the expected-resources
// validator's catalog timeout (the check's own AICR_CHECK_TIMEOUT budget —
// the Job's activeDeadlineSeconds is this value plus
// ValidatorJobDeadlineHeadroom, see TestOrchestratorWaitCoversJobDeadlineAndGrace
// below) exceeds the inner chainsaw assert timeout by enough headroom for
// graceful chainsaw termination. Without this, chainsaw is SIGKILLed
// mid-cleanup and operators see truncated output. See issue #1220.
func TestExpectedResourcesCatalogEnvelope(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	var found bool
	required := defaults.ChainsawAssertTimeout + defaults.JobEnvelopeMargin
	for _, v := range catalog.Validators {
		if v.Name != "expected-resources" {
			continue
		}
		found = true
		// Strict-greater: pre-chainsaw work (helper.VerifyResource
		// iteration) executes serially before chainsaw starts, so an
		// exact-equal value would let cluster-scale grow eat into
		// chainsaw's budget. Per PR #1235 review.
		if v.Timeout <= required {
			t.Errorf("expected-resources timeout %v must be > ChainsawAssertTimeout (%v) + JobEnvelopeMargin (%v) = %v",
				v.Timeout, defaults.ChainsawAssertTimeout, defaults.JobEnvelopeMargin, required)
		}
	}
	if !found {
		t.Fatal("expected-resources validator missing from catalog — invariant cannot be verified")
	}
}

// TestSecondaryNetworkAttachmentCatalogEnvelope asserts the
// secondary-network-attachment timeout (its AICR_CHECK_TIMEOUT) exceeds the
// probe wait plus the reserve the wait leaves for the report, so the probe
// wait is not cut short by the check's own deadline before discovery and
// setup have even run.
func TestSecondaryNetworkAttachmentCatalogEnvelope(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	required := defaults.SecondaryNetworkProbeTimeout + defaults.SecondaryNetworkProbeReportReserve
	for _, v := range catalog.Validators {
		if v.Name != "secondary-network-attachment" {
			continue
		}
		if v.Phase != string(v1.PhaseDeployment) {
			t.Errorf("secondary-network-attachment phase = %q, want %q", v.Phase, v1.PhaseDeployment)
		}
		if v.Timeout <= required {
			t.Errorf("secondary-network-attachment timeout %v must be > SecondaryNetworkProbeTimeout (%v) + "+
				"SecondaryNetworkProbeReportReserve (%v) = %v", v.Timeout, defaults.SecondaryNetworkProbeTimeout,
				defaults.SecondaryNetworkProbeReportReserve, required)
		}
		return
	}
	t.Fatal("secondary-network-attachment validator missing from catalog; invariant cannot be verified")
}

// TestOrchestratorWaitCoversJobDeadlineAndGrace pins the clock ordering for
// every catalog entry: the check's own context expires first, the Job's
// activeDeadlineSeconds is the backstop that SIGTERMs a stuck pod, and the
// orchestrator's wait outlives both the deadline and the pod's SIGTERM window,
// so a late-starting check still runs its deferred cleanup and reports its
// result before the run is classified (issue #1632).
func TestOrchestratorWaitCoversJobDeadlineAndGrace(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if len(catalog.Validators) == 0 {
		t.Fatal("catalog has no validators — invariant cannot be verified")
	}
	for _, entry := range catalog.Validators {
		t.Run(entry.Name, func(t *testing.T) {
			plan, buildErr := v1.BuildJobPlan(entry, "run", "ns", "v", "c", "sa", nil, nil, nil, "", "", nil)
			if buildErr != nil {
				t.Fatalf("BuildJobPlan(%s) failed: %v", entry.Name, buildErr)
			}

			checkTimeout := entry.Timeout
			if checkTimeout == 0 {
				checkTimeout = defaults.ValidatorDefaultTimeout
			}
			grace := int64(defaults.ValidatorTerminationGracePeriod.Seconds())
			orchestratorWait := int64(v1.WaitEnvelopeFor(checkTimeout).Seconds())

			if plan.CheckTimeout != int64(checkTimeout.Seconds()) {
				t.Errorf("CheckTimeout = %d, want %d", plan.CheckTimeout, int64(checkTimeout.Seconds()))
			}
			if want := plan.CheckTimeout + int64(defaults.ValidatorJobDeadlineHeadroom.Seconds()); plan.JobDeadline != want {
				t.Errorf("JobDeadline = %ds, want CheckTimeout + headroom = %ds", plan.JobDeadline, want)
			}
			if orchestratorWait < plan.JobDeadline+grace {
				t.Errorf("orchestrator wait (%ds) must cover the Job deadline (%ds) plus the SIGTERM window (%ds)",
					orchestratorWait, plan.JobDeadline, grace)
			}

			// Both renderers must carry the same deadline and grace, or
			// server-side apply and the typed path diverge. Production uses
			// the apply path (pkg/validator/job/deployer.go
			// RenderPlanToApplyConfig).
			typed := v1.RenderPlan(plan)
			if typed.Spec.ActiveDeadlineSeconds == nil || *typed.Spec.ActiveDeadlineSeconds != plan.JobDeadline {
				t.Errorf("RenderPlan ActiveDeadlineSeconds = %v, want %d",
					typed.Spec.ActiveDeadlineSeconds, plan.JobDeadline)
			}
			if got := typed.Spec.Template.Spec.TerminationGracePeriodSeconds; got == nil || *got != grace {
				t.Errorf("RenderPlan TerminationGracePeriodSeconds = %v, want %d", got, grace)
			}
			applied := v1.RenderPlanToApplyConfig(plan, "job-name")
			if applied.Spec.ActiveDeadlineSeconds == nil || *applied.Spec.ActiveDeadlineSeconds != plan.JobDeadline {
				t.Errorf("RenderPlanToApplyConfig ActiveDeadlineSeconds = %v, want %d",
					applied.Spec.ActiveDeadlineSeconds, plan.JobDeadline)
			}
			if got := applied.Spec.Template.Spec.TerminationGracePeriodSeconds; got == nil || *got != grace {
				t.Errorf("RenderPlanToApplyConfig TerminationGracePeriodSeconds = %v, want %d", got, grace)
			}
		})
	}
}

func TestLoadEmbeddedCatalog(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if catalog.APIVersion != v1.CatalogAPIVersion {
		t.Errorf("APIVersion = %q, want %q", catalog.APIVersion, v1.CatalogAPIVersion)
	}
	if catalog.Kind != v1.CatalogKind {
		t.Errorf("Kind = %q, want %q", catalog.Kind, v1.CatalogKind)
	}
	if catalog.Metadata == nil {
		t.Fatal("Metadata is nil")
	}
	if catalog.Metadata.Version != "1.0.0" {
		t.Errorf("Metadata.Version = %q, want %q", catalog.Metadata.Version, "1.0.0")
	}
	if len(catalog.Validators) == 0 {
		t.Fatal("expected at least one validator in embedded catalog")
	}
	if catalog.Validators[0].Name != "operator-health" {
		t.Errorf("first validator name = %q, want %q", catalog.Validators[0].Name, "operator-health")
	}
}

func TestParseValidCatalog(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test-catalog
  version: "1.0.0"
validators:
  - name: gpu-operator-health
    phase: deployment
    description: "Check GPU operator"
    image: ghcr.io/nvidia/aicr-validators/gpu-operator:v1.0.0
    timeout: 2m
    args: []
    env: []
  - name: nccl-bandwidth
    phase: performance
    description: "NCCL bandwidth test"
    image: ghcr.io/nvidia/aicr-validators/nccl:v1.0.0
    timeout: 10m
    args:
      - "--min-bw=100"
    env:
      - name: NCCL_DEBUG
        value: WARN
  - name: dra-support
    phase: conformance
    description: "DRA support check"
    image: ghcr.io/nvidia/aicr-validators/dra:v1.0.0
    timeout: 5m
    args: []
    env: []
`)

	catalog, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}

	if len(catalog.Validators) != 3 {
		t.Fatalf("Validators length = %d, want 3", len(catalog.Validators))
	}

	v := catalog.Validators[0]
	if v.Name != "gpu-operator-health" {
		t.Errorf("Validators[0].Name = %q, want %q", v.Name, "gpu-operator-health")
	}
	if v.Phase != "deployment" {
		t.Errorf("Validators[0].Phase = %q, want %q", v.Phase, "deployment")
	}
	if v.Timeout != 2*time.Minute {
		t.Errorf("Validators[0].Timeout = %v, want %v", v.Timeout, 2*time.Minute)
	}

	v1 := catalog.Validators[1]
	if len(v1.Args) != 1 || v1.Args[0] != "--min-bw=100" {
		t.Errorf("Validators[1].Args = %v, want [--min-bw=100]", v1.Args)
	}
	if len(v1.Env) != 1 || v1.Env[0].Name != "NCCL_DEBUG" || v1.Env[0].Value != "WARN" {
		t.Errorf("Validators[1].Env = %v, want [{NCCL_DEBUG WARN}]", v1.Env)
	}
}

func TestForPhase(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: v1
    phase: deployment
    image: img1:latest
  - name: v2
    phase: deployment
    image: img2:latest
  - name: v3
    phase: performance
    image: img3:latest
  - name: v4
    phase: conformance
    image: img4:latest
`)

	catalog, err := Parse(data)
	if err != nil {
		t.Fatalf("Parse() failed: %v", err)
	}

	tests := []struct {
		name     string
		phase    v1.Phase
		expected int
	}{
		{"deployment", v1.PhaseDeployment, 2},
		{"performance", v1.PhasePerformance, 1},
		{"conformance", v1.PhaseConformance, 1},
		{"nonexistent", v1.Phase("nonexistent"), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := catalog.ForPhase(tt.phase)
			if len(got) != tt.expected {
				t.Errorf("ForPhase(%q) returned %d entries, want %d", tt.phase, len(got), tt.expected)
			}
		})
	}
}

func TestForPhaseNoMatch(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	got := catalog.ForPhase("nonexistent")
	if len(got) != 0 {
		t.Errorf("ForPhase(nonexistent) returned %d entries, want 0", len(got))
	}
}

func TestParseInvalidAPIVersion(t *testing.T) {
	data := []byte(`
apiVersion: wrong/v1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators: []
`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for invalid apiVersion")
	}
}

func TestParseInvalidKind(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: WrongKind
metadata:
  name: test
  version: "1.0.0"
validators: []
`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for invalid kind")
	}
}

func TestParseDuplicateNames(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: same-name
    phase: deployment
    image: img1:latest
  - name: same-name
    phase: conformance
    image: img2:latest
`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for duplicate names")
	}
}

func TestParseEmptyName(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: ""
    phase: deployment
    image: img:latest
`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for empty name")
	}
}

func TestParseInvalidPhase(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: v1
    phase: readiness
    image: img:latest
`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for invalid phase 'readiness'")
	}
}

func TestParseEmptyImage(t *testing.T) {
	data := []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: v1
    phase: deployment
    image: ""
`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for empty image")
	}
}

func TestParseInvalidYAML(t *testing.T) {
	data := []byte(`not: valid: yaml: [`)
	_, err := Parse(data)
	if err == nil {
		t.Fatal("expected error for invalid YAML")
	}
}

func TestReplaceRegistry(t *testing.T) {
	tests := []struct {
		name        string
		image       string
		newRegistry string
		expected    string
	}{
		{
			name:        "3-part image replaces registry and org",
			image:       "ghcr.io/nvidia/aicr-validators/deployment:latest",
			newRegistry: "localhost:5001",
			expected:    "localhost:5001/aicr-validators/deployment:latest",
		},
		{
			name:        "2-part image replaces registry",
			image:       "registry.io/image:tag",
			newRegistry: "newregistry",
			expected:    "newregistry/image:tag",
		},
		{
			name:        "1-part image returns unchanged",
			image:       "image",
			newRegistry: "localhost:5001",
			expected:    "image",
		},
		{
			name:        "empty override still applied on 3-part",
			image:       "ghcr.io/nvidia/aicr-validators/deployment:latest",
			newRegistry: "",
			expected:    "/aicr-validators/deployment:latest",
		},
		{
			name:        "3-part image with nested path",
			image:       "ghcr.io/nvidia/aicr-validators/sub/path:v1.0.0",
			newRegistry: "myregistry.io",
			expected:    "myregistry.io/aicr-validators/sub/path:v1.0.0",
		},
		{
			name:        "2-part image with tag and digest",
			image:       "registry.io/myimage@sha256:abc123",
			newRegistry: "other.io",
			expected:    "other.io/myimage@sha256:abc123",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replaceRegistry(tt.image, tt.newRegistry)
			if got != tt.expected {
				t.Errorf("replaceRegistry(%q, %q) = %q, want %q", tt.image, tt.newRegistry, got, tt.expected)
			}
		})
	}
}

func TestApplyRegistryOverride(t *testing.T) {
	const (
		repoPath = "team/image"
		img      = "registry.example.com/org/" + repoPath + ":v1.2.3"
		mirrored = "localhost:5001/" + repoPath + ":v1.2.3"
	)

	tests := []struct {
		name     string
		registry string
		tag      string
		want     string
	}{
		{
			name: "no override leaves the image unchanged",
			want: img,
		},
		{
			name:     "registry override replaces host and first path segment",
			registry: "localhost:5001",
			want:     mirrored,
		},
		{
			name:     "registry override that keeps the source path",
			registry: "mirror.example.com/org",
			want:     "mirror.example.com/org/" + repoPath + ":v1.2.3",
		},
		{
			name: "tag override is ignored",
			tag:  "latest",
			want: img,
		},
		{
			name:     "tag override is ignored alongside a registry override",
			registry: "localhost:5001",
			tag:      "latest",
			want:     mirrored,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", tt.registry)
			t.Setenv("AICR_VALIDATOR_IMAGE_TAG", tt.tag)
			if got := ApplyRegistryOverride(img); got != tt.want {
				t.Errorf("ApplyRegistryOverride(%q) = %q, want %q", img, got, tt.want)
			}
		})
	}
}

func TestLoadWithRegistryOverride(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "localhost:5001")

	cat, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	for i, v := range cat.Validators {
		if !strings.HasPrefix(v.Image, "localhost:5001/") {
			t.Errorf("Validators[%d].Image = %q, want prefix %q", i, v.Image, "localhost:5001/")
		}
	}
}

func TestLoadWithoutRegistryOverride(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")

	cat, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	for i, v := range cat.Validators {
		if strings.HasPrefix(v.Image, "localhost:5001/") {
			t.Errorf("Validators[%d].Image should not have localhost prefix: %q", i, v.Image)
		}
	}
}

func TestLoadWithExternalCatalog(t *testing.T) {
	// Isolate from caller's shell so the image-equality assertions below
	// compare against the default-resolution path, not an override.
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "")

	externalCatalog := `apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: external-validators
  version: "1.0.0"
validators:
  - name: dynamo-cluster-check
    phase: conformance
    description: "Custom Dynamo cluster validation"
    image: example.com/dynamo/validators:v1.0.0
    timeout: 5m
    args: ["dynamo-cluster"]
    env: []
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":           []byte(providertest.EmptyRegistryYAML),
		"validators/catalog.yaml": []byte(externalCatalog),
	})

	// Set up layered provider
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	layered, err := recipe.NewLayeredDataProvider(t.Context(), embedded, recipe.LayeredProviderConfig{
		ExternalDir: tmpDir,
	})
	if err != nil {
		t.Fatalf("failed to create layered provider: %v", err)
	}

	// Load catalog — should merge embedded + external
	cat, err := LoadWithDataProvider(context.Background(), layered, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}

	// Should contain the new external validator
	found := false
	for _, v := range cat.Validators {
		if v.Name == "dynamo-cluster-check" {
			found = true
			if v.Image != "example.com/dynamo/validators:v1.0.0" {
				t.Errorf("dynamo-cluster-check image = %q, want %q", v.Image, "example.com/dynamo/validators:v1.0.0")
			}
			if v.Phase != "conformance" {
				t.Errorf("dynamo-cluster-check phase = %q, want %q", v.Phase, "conformance")
			}
			break
		}
	}
	if !found {
		t.Error("expected dynamo-cluster-check from external catalog")
	}

	// Should still contain embedded validators
	foundEmbedded := false
	for _, v := range cat.Validators {
		if v.Name == "operator-health" {
			foundEmbedded = true
			break
		}
	}
	if !foundEmbedded {
		t.Error("expected operator-health from embedded catalog")
	}
}

// TestResolveImageCIContract verifies that:
//  1. .goreleaser.yaml injects FullCommit (not ShortCommit) so the CLI has a
//     40-char SHA matching on-push.yaml's image tags.
//  2. ResolveImage produces the correct :sha-<commit> tag with a full SHA.
func TestResolveImageCIContract(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")
	// Isolate from caller's shell — AICR_VALIDATOR_IMAGE_TAG rewrites the
	// resolved tag and would otherwise turn this contract test's default
	// resolution into an override-driven path during dogfooding.
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "")

	// Guard: .goreleaser.yaml must use FullCommit for both aicr and aicrd.
	data, err := os.ReadFile("../../../.goreleaser.yaml")
	if err != nil {
		t.Fatalf("failed to read .goreleaser.yaml: %v", err)
	}
	for _, want := range []string{
		"pkg/cli.commit={{.FullCommit}}",
		"pkg/server.commit={{.FullCommit}}",
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("goreleaser must inject FullCommit so :sha-<commit> matches on-push.yaml; missing %q", want)
		}
	}

	// Verify ResolveImage produces the expected tag with a full 40-char SHA.
	const img = "ghcr.io/nvidia/aicr-validators/deployment:latest"
	fullCommit := "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"

	got := ResolveImage(img, "dev", fullCommit)
	want := "ghcr.io/nvidia/aicr-validators/deployment:sha-" + fullCommit
	if got != want {
		t.Fatalf("ResolveImage with full SHA:\n  got  %q\n  want %q", got, want)
	}
}

func TestResolveImage(t *testing.T) {
	const imgLatest = "ghcr.io/nvidia/aicr-validators/aiperf-bench:latest"
	const imgPinned = "ghcr.io/nvidia/aicr-validators/aiperf-bench:v1.2.3"

	tests := []struct {
		name     string
		image    string
		version  string
		commit   string
		registry string // if non-empty, sets AICR_VALIDATOR_IMAGE_REGISTRY for the test
		tag      string // if non-empty, sets AICR_VALIDATOR_IMAGE_TAG for the test
		want     string
	}{
		{
			name:    "dev version — no tag rewrite, no registry override",
			image:   imgLatest,
			version: "dev",
			want:    imgLatest,
		},
		{
			// Goreleaser snapshot template `{{ .Tag }}-next` is not a
			// published image tag — must fall through to :sha-<commit>
			// (the path on-push.yaml does publish). Regression guard for
			// issue #916: silently dropping the -next exclusion would
			// route every main-development build to an unpublished
			// :v0.X.Y-next tag.
			name:    "-next snapshot version — no tag rewrite",
			image:   imgLatest,
			version: "v0.11.1-next",
			want:    imgLatest,
		},
		{
			name:    "git-describe snapshot is not a release",
			image:   imgLatest,
			version: "v0.0.0-12-gabc1234",
			want:    imgLatest,
		},
		{
			// on-tag.yaml publishes `:v1.0.0-rc1` for pre-release tags;
			// the binary's version is the same `.Tag` string goreleaser
			// stamps in, so they must resolve to the same image tag.
			// Regression guard for issue #916.
			name:    "pre-release rc tag rewrites :latest to :vX.Y.Z-rc1",
			image:   imgLatest,
			version: "v1.0.0-rc1",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v1.0.0-rc1",
		},
		{
			name:    "pre-release beta tag rewrites :latest to :vX.Y.Z-beta",
			image:   imgLatest,
			version: "v1.0.0-beta",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v1.0.0-beta",
		},
		{
			name:    "pre-release alpha.1 (dotted) tag rewrites :latest",
			image:   imgLatest,
			version: "v1.0.0-alpha.1",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v1.0.0-alpha.1",
		},
		{
			// Snapshot of a pre-release checkout: goreleaser snapshot
			// produces `v1.0.0-rc1-next`. The internal dash takes the
			// suffix out of the single-segment shape AND the trailing
			// -next is excluded — either guard alone is sufficient,
			// both are present for defense-in-depth.
			name:    "snapshot of a pre-release tag falls through",
			image:   imgLatest,
			version: "v1.0.0-rc1-next",
			want:    imgLatest,
		},
		{
			// Snapshot of stable release falls through to :sha-<commit>.
			name:    "snapshot of stable release with commit → sha tag",
			image:   imgLatest,
			version: "v1.0.0-next",
			commit:  "abc1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:sha-abc1234",
		},
		{
			// Pre-release version takes precedence over commit (same
			// as stable releases — the release workflow published the
			// tagged image, no need to chase :sha-<commit>).
			name:    "pre-release tag ignores commit (release wins)",
			image:   imgLatest,
			version: "v1.0.0-rc1",
			commit:  "abc1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v1.0.0-rc1",
		},
		{
			name:    "snapshot with valid commit resolves to sha tag",
			image:   imgLatest,
			version: "v0.0.0-12-gabc1234",
			commit:  "abc1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:sha-abc1234",
		},
		{
			name:    "release version rewrites :latest to :vX.Y.Z",
			image:   imgLatest,
			version: "v0.11.1",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v0.11.1",
		},
		{
			name:    "release version with no leading v still produces :vX.Y.Z",
			image:   imgLatest,
			version: "0.11.1",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v0.11.1",
		},
		{
			name:    "explicit version tag is never overwritten",
			image:   imgPinned,
			version: "v0.11.1",
			want:    imgPinned,
		},
		{
			name:     "registry override replaces ghcr.io/nvidia prefix",
			image:    imgLatest,
			version:  "dev",
			registry: "localhost:5001",
			want:     "localhost:5001/aicr-validators/aiperf-bench:latest",
		},
		{
			name:     "version rewrite and registry override compose",
			image:    imgLatest,
			version:  "v0.11.1",
			registry: "localhost:5001",
			want:     "localhost:5001/aicr-validators/aiperf-bench:v0.11.1",
		},
		{
			name:    "dev version with valid commit resolves to sha tag",
			image:   imgLatest,
			version: "dev",
			commit:  "abc1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:sha-abc1234",
		},
		{
			name:    "dev version with unknown commit keeps latest",
			image:   imgLatest,
			version: "dev",
			commit:  "unknown",
			want:    imgLatest,
		},
		{
			name:    "dev version with empty commit keeps latest",
			image:   imgLatest,
			version: "dev",
			commit:  "",
			want:    imgLatest,
		},
		{
			name:    "dev version with too-short commit keeps latest",
			image:   imgLatest,
			version: "dev",
			commit:  "abc12",
			want:    imgLatest,
		},
		{
			name:    "dev version with 40-char full SHA resolves",
			image:   imgLatest,
			version: "dev",
			commit:  "abcdef1234abcdef1234abcdef1234abcdef1234", // exactly 40 hex chars
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:sha-abcdef1234abcdef1234abcdef1234abcdef1234",
		},
		{
			name:    "dev version with 41-char commit keeps latest",
			image:   imgLatest,
			version: "dev",
			commit:  "abcdef1234abcdef1234abcdef1234abcdef12345", // 41 hex chars
			want:    imgLatest,
		},
		{
			name:    "dev version with non-hex commit keeps latest",
			image:   imgLatest,
			version: "dev",
			commit:  "xyz1234",
			want:    imgLatest,
		},
		{
			name:    "-next version with valid commit resolves to sha tag",
			image:   imgLatest,
			version: "v0.11.1-next",
			commit:  "abc1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:sha-abc1234",
		},
		{
			name:    "release version ignores commit (release takes precedence)",
			image:   imgLatest,
			version: "v0.11.1",
			commit:  "abc1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:v0.11.1",
		},
		{
			name:    "explicit tag not modified by commit",
			image:   imgPinned,
			version: "dev",
			commit:  "abc1234",
			want:    imgPinned,
		},
		{
			name:     "dev + commit + registry override compose",
			image:    imgLatest,
			version:  "dev",
			commit:   "abc1234",
			registry: "localhost:5001",
			want:     "localhost:5001/aicr-validators/aiperf-bench:sha-abc1234",
		},
		{
			name:    "uppercase commit is normalized to lowercase",
			image:   imgLatest,
			version: "dev",
			commit:  "ABC1234",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:sha-abc1234",
		},
		// --- AICR_VALIDATOR_IMAGE_TAG escape hatch -----------------------
		// Motivating scenario: a contributor building aicr from an
		// un-merged feature-branch checkout. The commit isn't on main,
		// so on-push.yaml never pushed :sha-<commit> to ghcr, and
		// `aicr validate` pod ImagePullBackOffs. Setting
		// AICR_VALIDATOR_IMAGE_TAG=latest (or any published tag) forces
		// every validator image to a reachable tag without losing the
		// registry / version-based resolution as the default.
		{
			name:    "tag override rewrites :latest on dev build (feature-branch dogfooding)",
			image:   imgLatest,
			version: "dev",
			commit:  "abc1234",
			tag:     "latest",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:latest",
		},
		{
			name:    "tag override replaces :sha-<commit> when both resolve",
			image:   imgLatest,
			version: "v0.11.1-next",
			commit:  "abc1234",
			tag:     "latest",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:latest",
		},
		{
			name:    "tag override replaces the release :vX.Y.Z tag",
			image:   imgLatest,
			version: "v0.11.1",
			tag:     "latest",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:latest",
		},
		{
			name:    "tag override replaces an explicit catalog tag",
			image:   imgPinned, // :v1.2.3 is normally untouched
			version: "v0.11.1",
			tag:     "latest",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:latest",
		},
		{
			name:    "tag override with no tag on image appends the tag",
			image:   "ghcr.io/nvidia/aicr-validators/aiperf-bench",
			version: "dev",
			tag:     "latest",
			want:    "ghcr.io/nvidia/aicr-validators/aiperf-bench:latest",
		},
		{
			name:    "empty tag env var leaves image untouched (no-op)",
			image:   imgPinned,
			version: "v0.11.1",
			tag:     "", // explicitly empty — should behave like unset
			want:    imgPinned,
		},
		{
			name:    "tag override preserves registry port (localhost:5001 edge case)",
			image:   "localhost:5001/aicr-validators/aiperf-bench:sha-abc1234",
			version: "dev",
			commit:  "abc1234",
			tag:     "latest",
			want:    "localhost:5001/aicr-validators/aiperf-bench:latest",
		},
		{
			name:     "tag override and registry override compose",
			image:    imgLatest,
			version:  "dev",
			commit:   "abc1234",
			tag:      "v0.11.0",
			registry: "localhost:5001",
			want:     "localhost:5001/aicr-validators/aiperf-bench:v0.11.0",
		},
		// --- digest-pinned refs must never be tag-rewritten --------------
		// A tag override is incompatible with a content-addressable digest
		// pin. Naive last-colon splitting would corrupt `@sha256:<hash>`
		// into `@sha256:<newTag>`, emitting an invalid reference.
		{
			name:    "digest-pinned image is not rewritten by tag override",
			image:   "ghcr.io/foo/bar@sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			version: "dev",
			commit:  "abc1234",
			tag:     "latest",
			want:    "ghcr.io/foo/bar@sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		},
		{
			name:    "mixed ref (name:tag@digest) is not rewritten by tag override",
			image:   "ghcr.io/foo/bar:v1.0.0@sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			version: "dev",
			commit:  "abc1234",
			tag:     "latest",
			want:    "ghcr.io/foo/bar:v1.0.0@sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		},
		{
			// Registry override still applies to digest refs (existing
			// replaceRegistry behavior), so compose test verifies the two
			// env vars don't step on each other on a digest-pinned image.
			name:     "digest ref + registry override: digest preserved, prefix replaced",
			image:    "ghcr.io/nvidia/aicr-validators/aiperf-bench@sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			version:  "dev",
			commit:   "abc1234",
			tag:      "latest",
			registry: "localhost:5001",
			want:     "localhost:5001/aicr-validators/aiperf-bench@sha256:deadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.registry != "" {
				t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", tt.registry)
			} else {
				t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")
			}
			t.Setenv("AICR_VALIDATOR_IMAGE_TAG", tt.tag)
			got := ResolveImage(tt.image, tt.version, tt.commit)
			if got != tt.want {
				t.Errorf("ResolveImage(%q, %q, %q) = %q, want %q", tt.image, tt.version, tt.commit, got, tt.want)
			}
		})
	}
}

func TestCatalogOmitEmpty(t *testing.T) {
	// Catalog without optional fields - should serialize cleanly
	catalog := &ValidatorCatalog{
		Validators: []ValidatorEntry{
			{
				Name:        "test-validator",
				Phase:       "deployment",
				Description: "Test validator",
				Image:       "test:latest",
				Timeout:     2 * time.Minute,
			},
		},
	}

	// Test YAML marshaling
	yamlData, err := yaml.Marshal(catalog)
	if err != nil {
		t.Fatalf("yaml.Marshal() failed: %v", err)
	}

	yamlStr := string(yamlData)
	// Verify optional fields are omitted
	if strings.Contains(yamlStr, "apiVersion:") {
		t.Error("YAML should not contain apiVersion when empty")
	}
	if strings.Contains(yamlStr, "kind:") {
		t.Error("YAML should not contain kind when empty")
	}
	if strings.Contains(yamlStr, "metadata:") {
		t.Error("YAML should not contain metadata when nil")
	}

	// But required field should be present
	if !strings.Contains(yamlStr, "validators:") {
		t.Error("YAML should contain validators")
	}

	// Test JSON marshaling
	jsonData, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("json.Marshal() failed: %v", err)
	}

	jsonStr := string(jsonData)
	// Verify optional fields are omitted in JSON
	if strings.Contains(jsonStr, "apiVersion") {
		t.Error("JSON should not contain apiVersion when empty")
	}
	if strings.Contains(jsonStr, "kind") {
		t.Error("JSON should not contain kind when empty")
	}
	if strings.Contains(jsonStr, "metadata") {
		t.Error("JSON should not contain metadata when nil")
	}

	// But required field should be present
	if !strings.Contains(jsonStr, "validators") {
		t.Error("JSON should contain validators")
	}
}

func TestParseDependencyAffinity(t *testing.T) {
	tests := []struct {
		name          string
		yaml          string
		wantErr       bool
		wantErrSubstr string // when set, the error message must contain this
	}{
		{
			name: "valid dependencyAffinity required",
			yaml: `
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: ai-service-metrics
    phase: conformance
    description: Verify AI service metrics via Prometheus
    image: ghcr.io/nvidia/aicr-validators/conformance:latest
    timeout: 5m
    dependencyAffinity:
      - componentRef: kube-prometheus-stack
        podLabelSelector:
          app.kubernetes.io/name: prometheus
        requirement: required
`,
			wantErr: false,
		},
		{
			name: "valid dependencyAffinity preferred default requirement",
			yaml: `
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: ai-service-metrics
    phase: conformance
    description: x
    image: ghcr.io/x:latest
    timeout: 5m
    dependencyAffinity:
      - componentRef: kube-prometheus-stack
        podLabelSelector:
          app.kubernetes.io/name: prometheus
`,
			wantErr: false,
		},
		{
			name: "invalid empty componentRef",
			yaml: `
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: ai-service-metrics
    phase: conformance
    description: x
    image: ghcr.io/x:latest
    timeout: 5m
    dependencyAffinity:
      - podLabelSelector:
          app.kubernetes.io/name: prometheus
        requirement: required
`,
			wantErr:       true,
			wantErrSubstr: `componentRef is required`,
		},
		{
			name: "invalid empty selector",
			yaml: `
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: ai-service-metrics
    phase: conformance
    description: x
    image: ghcr.io/x:latest
    timeout: 5m
    dependencyAffinity:
      - componentRef: kube-prometheus-stack
        requirement: required
`,
			wantErr:       true,
			wantErrSubstr: `podLabelSelector is required`,
		},
		{
			name: "invalid requirement value",
			yaml: `
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: test
  version: "1.0.0"
validators:
  - name: ai-service-metrics
    phase: conformance
    description: x
    image: ghcr.io/x:latest
    timeout: 5m
    dependencyAffinity:
      - componentRef: kube-prometheus-stack
        podLabelSelector:
          app.kubernetes.io/name: prometheus
        requirement: soft
`,
			wantErr:       true,
			wantErrSubstr: `invalid requirement "soft"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.yaml))
			if (err != nil) != tt.wantErr {
				t.Fatalf("Parse() err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErrSubstr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErrSubstr) {
					t.Errorf("error message = %v, want substring %q", err, tt.wantErrSubstr)
				}
			}
		})
	}
}

func TestEmbeddedCatalog_AIServiceMetricsHasDependencyAffinity(t *testing.T) {
	// "-next" suffix bypasses the release-version image-tag rewrite path,
	// matching how goreleaser snapshots stamp dev binaries.
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	var entry *v1.ValidatorEntry
	for i, v := range cat.Validators {
		if v.Name == "ai-service-metrics" {
			entry = &cat.Validators[i]
			break
		}
	}
	if entry == nil {
		t.Fatal("ai-service-metrics not found in embedded catalog")
	}
	// The check queries NKTP's otel-lgtm.
	want := []struct{ component, labelKey, labelValue string }{
		{"nktp", "app", "lgtm"},
	}
	if len(entry.DependencyAffinity) != len(want) {
		t.Fatalf("expected %d dependencyAffinity, got %d", len(want), len(entry.DependencyAffinity))
	}
	for i, w := range want {
		dep := entry.DependencyAffinity[i]
		if dep.ComponentRef != w.component {
			t.Errorf("componentRef[%d] = %q, want %s", i, dep.ComponentRef, w.component)
		}
		if dep.PodLabelSelector[w.labelKey] != w.labelValue {
			t.Errorf("podLabelSelector[%d] = %v, expected %s=%s", i, dep.PodLabelSelector, w.labelKey, w.labelValue)
		}
		if dep.RequirementOrDefault() != v1.DependencyRequirementPreferred {
			t.Errorf("requirement[%d] = %q, want preferred", i, dep.RequirementOrDefault())
		}
	}
}

// TestEmbeddedCatalog_InferencePerfEntryExists locks the embedded catalog entry
// name to the v1.InferencePerfCheckName constant that scopes HF_TOKEN forwarding
// (see buildValidatorEnv in pkg/validator/v1). Without this, renaming the
// "inference-perf" catalog entry would silently disable HF_TOKEN forwarding —
// the forwarding predicate would just never match — with no other test failing.
func TestEmbeddedCatalog_InferencePerfEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.InferencePerfCheckName {
			if v.Phase != "performance" {
				t.Errorf("%q phase = %q, want performance", v1.InferencePerfCheckName, v.Phase)
			}
			return
		}
	}
	t.Fatalf("no embedded catalog entry named %q (HF_TOKEN forwarding would silently no-op)", v1.InferencePerfCheckName)
}

func TestEmbeddedCatalog_InferenceGatewayEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.InferenceGatewayCheckName {
			if v.Phase != "conformance" {
				t.Errorf("%q phase = %q, want conformance", v1.InferenceGatewayCheckName, v.Phase)
			}
			return
		}
	}
	t.Fatalf("no embedded catalog entry named %q (AICR_REQUIRE_SCOPED_INFERENCE_GATEWAY forwarding would silently no-op)", v1.InferenceGatewayCheckName)
}

// TestEmbeddedCatalog_GangSchedulingEntryExists locks the embedded catalog
// entry name to v1.GangSchedulingCheckName, which scopes the Run:ai Project
// namespace forwarding (defaults.EnvRunaiProjectNamespace). A renamed entry
// would otherwise stop the forwarding silently, and every Run:ai
// gang-scheduling run would then fail on the missing input.
func TestEmbeddedCatalog_GangSchedulingEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.GangSchedulingCheckName {
			if v.Phase != "conformance" {
				t.Errorf("%q phase = %q, want conformance", v1.GangSchedulingCheckName, v.Phase)
			}
			return
		}
	}
	t.Fatalf("no embedded catalog entry named %q (%s forwarding would silently no-op)", v1.GangSchedulingCheckName, defaults.EnvRunaiProjectNamespace)
}

// TestEmbeddedCatalog_ProbeImageEntriesExist locks the embedded catalog entry
// names to the v1.DriverRuntimeManagementCheckName and
// v1.WorkloadSandboxingCheckName constants that scope AICR_DRIVER_RUNTIME_IMAGE
// and AICR_SANDBOX_* forwarding (see buildEnv in pkg/validator/v1). Without
// this, renaming either catalog entry would silently disable the forwarding
// with no other test failing.
func TestEmbeddedCatalog_ProbeImageEntriesExist(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	want := map[string]bool{
		v1.DriverRuntimeManagementCheckName: false,
		v1.WorkloadSandboxingCheckName:      false,
	}
	for _, v := range cat.Validators {
		if _, ok := want[v.Name]; !ok {
			continue
		}
		if v.Phase != "conformance" {
			t.Errorf("%q phase = %q, want conformance", v.Name, v.Phase)
		}
		want[v.Name] = true
	}
	for name, found := range want {
		if !found {
			t.Errorf("no embedded catalog entry named %q (probe-image env forwarding would silently no-op)", name)
		}
	}
}

// TestEmbeddedCatalog_NCCLEntriesExist locks the embedded catalog entry names
// for all three NCCL all-reduce checks (default, NET, NVLS) to the
// v1.NCCLAllReduceBW*CheckName constants that scope AICR_NCCL_RUNTIME_IMAGE
// forwarding (see buildEnv in pkg/validator/v1). Without this, renaming any of
// the three catalog entries would silently disable image-override forwarding
// to that variant — the in-Job validator would never see the env and stay on
// the compiled-in default — with no other test failing. See NVIDIA/aicr#1751.
func TestEmbeddedCatalog_NCCLEntriesExist(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	want := map[string]bool{
		v1.NCCLAllReduceBWCheckName:     false,
		v1.NCCLAllReduceBWNetCheckName:  false,
		v1.NCCLAllReduceBWNvlsCheckName: false,
	}
	for _, v := range cat.Validators {
		if _, ok := want[v.Name]; !ok {
			continue
		}
		if v.Phase != "performance" {
			t.Errorf("%q phase = %q, want performance", v.Name, v.Phase)
		}
		want[v.Name] = true
	}
	for name, found := range want {
		if !found {
			t.Errorf("no embedded catalog entry named %q (AICR_NCCL_RUNTIME_IMAGE forwarding would silently no-op)", name)
		}
	}
}

func TestEmbeddedCatalog_CRENCCLAllReduceBWEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.CRENCCLAllReduceBWCheckName {
			if v.Phase != "performance" {
				t.Errorf("%q phase = %q, want performance", v1.CRENCCLAllReduceBWCheckName, v.Phase)
			}
			return
		}
	}
	t.Fatalf("no embedded catalog entry named %q", v1.CRENCCLAllReduceBWCheckName)
}

func TestEmbeddedCatalog_CRENCCLAllReduceBWNetEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.CRENCCLAllReduceBWNetCheckName {
			if v.Phase != "performance" {
				t.Errorf("%q phase = %q, want performance", v1.CRENCCLAllReduceBWNetCheckName, v.Phase)
			}
			return
		}
	}
	t.Fatalf("no embedded catalog entry named %q", v1.CRENCCLAllReduceBWNetCheckName)
}

func TestEmbeddedCatalog_CRETrainingGoodputEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.CRETrainingGoodputCheckName {
			if v.Phase != "performance" {
				t.Errorf("%q phase = %q, want performance", v1.CRETrainingGoodputCheckName, v.Phase)
			}
			return
		}
	}
	t.Fatalf("no embedded catalog entry named %q", v1.CRETrainingGoodputCheckName)
}

// TestCRECatalogTimeoutCoversTeardown asserts both CRE checks budget the whole
// serial path inside their catalog timeout: the Certification wait, the wait
// for CRE to finalize the measurement, the teardown that confirms the TrainJobs
// are gone, and the evidence read when it cannot. The Job's activeDeadlineSeconds is the catalog timeout
// plus only ValidatorJobDeadlineHeadroom, so a timeout that merely equals the
// Certification wait gets the pod killed partway through teardown — the
// creCleanupFailure guard never reports it and the TrainJobs keep holding GPUs
// until CRE's own cleanup catches up.
func TestCRECatalogTimeoutCoversTeardown(t *testing.T) {
	catalog, err := LoadWithDataProvider(context.Background(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	required := defaults.CRECertificationTimeout +
		defaults.CREMeasurementFinalizeTimeout +
		defaults.CRECertificationTeardownTimeout +
		defaults.WaitEvidenceTimeout

	seen := 0
	for _, v := range catalog.Validators {
		if v.Name != v1.CRENCCLAllReduceBWCheckName && v.Name != v1.CRENCCLAllReduceBWNetCheckName &&
			v.Name != v1.CRETrainingGoodputCheckName {

			continue
		}
		seen++
		if v.Timeout < required {
			t.Errorf("%s: catalog timeout %v must cover Certification wait + measurement finalize + teardown + evidence (%v)",
				v.Name, v.Timeout, required)
		}
	}
	if seen != 3 {
		t.Fatalf("found %d CRE catalog entries, want 3", seen)
	}
}

func TestCatalogEmbedding(t *testing.T) {
	// Simulate embedding in a CR spec
	type ValidatorCatalogSpec struct {
		Catalog ValidatorCatalog `json:"catalog" yaml:"catalog"`
		Enabled bool             `json:"enabled" yaml:"enabled"`
	}

	spec := ValidatorCatalogSpec{
		Catalog: ValidatorCatalog{
			// No APIVersion/Kind/Metadata - clean embedding
			Validators: []ValidatorEntry{
				{
					Name:        "gpu-operator-health",
					Phase:       "deployment",
					Description: "Check GPU operator",
					Image:       "test:latest",
					Timeout:     2 * time.Minute,
				},
			},
		},
		Enabled: true,
	}

	// Test YAML marshaling
	yamlData, err := yaml.Marshal(spec)
	if err != nil {
		t.Fatalf("yaml.Marshal() failed: %v", err)
	}

	yamlStr := string(yamlData)
	// Verify clean embedding without resource metadata
	if strings.Contains(yamlStr, "apiVersion:") {
		t.Error("Embedded catalog should not contain apiVersion")
	}
	if strings.Contains(yamlStr, "kind:") {
		t.Error("Embedded catalog should not contain kind")
	}
	if strings.Contains(yamlStr, "metadata:") {
		t.Error("Embedded catalog should not contain metadata")
	}

	// Test JSON marshaling
	jsonData, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("json.Marshal() failed: %v", err)
	}

	jsonStr := string(jsonData)
	// Verify clean embedding without resource metadata in JSON
	if strings.Contains(jsonStr, "apiVersion") {
		t.Error("Embedded catalog should not contain apiVersion in JSON")
	}
	if strings.Contains(jsonStr, "kind") {
		t.Error("Embedded catalog should not contain kind in JSON")
	}
	if strings.Contains(jsonStr, "metadata") {
		t.Error("Embedded catalog should not contain metadata in JSON")
	}
}

// fakeCatalogProvider is a recipe.DataProvider that serves a single,
// distinct validators/catalog.yaml. It lets a test prove catalog.Load read
// from the provider it was handed rather than the package global: the
// embedded catalog has no validator by this name, so seeing it back is
// proof the explicit provider's bytes were used.
type fakeCatalogProvider struct {
	catalogYAML []byte
	reads       int
}

func (p *fakeCatalogProvider) ReadFile(_ context.Context, path string) ([]byte, error) {
	if path == "validators/catalog.yaml" {
		p.reads++
		return p.catalogYAML, nil
	}
	return nil, os.ErrNotExist
}

func (p *fakeCatalogProvider) WalkDir(context.Context, string, fs.WalkDirFunc) error { return nil }

func (p *fakeCatalogProvider) Source(path string) string { return "fake://" + path }

// TestLoadHonorsExplicitProvider proves LoadWithDataProvider reads the catalog
// from the DataProvider it is handed (not the package global) by serving a
// distinct catalog whose marker validator does not exist in the embedded data.
func TestLoadHonorsExplicitProvider(t *testing.T) {
	const marker = "explicit-provider-marker"
	dp := &fakeCatalogProvider{catalogYAML: []byte(`
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: fake-catalog
  version: "9.9.9"
validators:
  - name: ` + marker + `
    phase: deployment
    description: "marker validator unique to the fake provider"
    image: ghcr.io/nvidia/aicr-validators/marker:v9.9.9
    timeout: 1m
`)}

	cat, err := LoadWithDataProvider(context.Background(), dp, "", "")
	if err != nil {
		t.Fatalf("LoadWithDataProvider() error = %v, want nil", err)
	}
	if dp.reads == 0 {
		t.Error("LoadWithDataProvider() did not call ReadFile on the explicit provider")
	}
	if len(cat.Validators) != 1 || cat.Validators[0].Name != marker {
		t.Errorf("LoadWithDataProvider() returned %d validators (first = %q); want exactly the %q marker — "+
			"catalog was not read from the explicit provider",
			len(cat.Validators), firstValidatorName(cat), marker)
	}
}

func firstValidatorName(cat *ValidatorCatalog) string {
	if cat == nil || len(cat.Validators) == 0 {
		return ""
	}
	return cat.Validators[0].Name
}

// TestLoadDataProvider verifies LoadWithDataProvider honors an explicit
// DataProvider and falls back to the package-global provider when nil is passed.
func TestLoadDataProvider(t *testing.T) {
	tests := []struct {
		name string
		dp   recipe.DataProvider
	}{
		{
			name: "explicit embedded provider",
			dp:   recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "."),
		},
		{
			name: "nil falls back to global",
			dp:   nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat, err := LoadWithDataProvider(context.Background(), tt.dp, "", "")
			if err != nil {
				t.Fatalf("LoadWithDataProvider() error = %v, want nil", err)
			}
			if cat == nil {
				t.Fatal("LoadWithDataProvider() returned nil catalog")
			}
			if len(cat.Validators) == 0 {
				t.Error("LoadWithDataProvider() returned catalog with no validators")
			}
		})
	}
}

func TestIsImmutableRef(t *testing.T) {
	const repo = "ghcr.io/nvidia/aicr-validators/performance"

	tests := []struct {
		name  string
		image string
		want  bool
	}{
		// Immutable: the shapes CI publishes as content-stable refs.
		{"release tag", repo + ":v1.0.0", true},
		{"pre-release tag", repo + ":v1.0.0-rc1", true},
		{"pre-release with dotted suffix", repo + ":v1.0.0-alpha.1", true},
		{"full sha tag", repo + ":sha-1f27c0dc6e4617db9b505eb10ee9d910a08968aa", true},
		{"uat run tag", repo + ":uat-19283746", true},
		{"digest pinned", repo + "@sha256:" + strings.Repeat("a", 64), true},
		{"digest pinned with tag", repo + ":v1.0.0@sha256:" + strings.Repeat("a", 64), true},

		// Mutable: the moving aliases and everything unrecognized.
		// A local registry publishes under no contract AICR enforces, so the
		// release-shaped tag buys it nothing.
		{"registry port then release tag", "localhost:5001/aicr-validators/performance:v1.0.0", false},
		{"edge", repo + ":edge", false},
		{"latest", repo + ":latest", false},
		{"main", repo + ":main", false},
		{"ad-hoc feature tag", repo + ":dynamo102", false},
		{"goreleaser snapshot is never published", repo + ":v0.13.0-next", false},
		// on-tag.yaml only triggers on v-prefixed tags and release-images.sh
		// re-checks `^v`, so a bare semver tag was never published.
		{"release tag without v prefix was never published", repo + ":1.0.0", false},
		// on-push.yaml tags with the full github.sha; a prefix is both
		// unpublished and ambiguous across history.
		{"short sha tag was never published", repo + ":sha-1f27c0d", false},
		{"sha tag too short", repo + ":sha-1f27c0", false},
		{"sha tag not hex", repo + ":sha-" + strings.Repeat("z", 40), false},
		{"sha tag too long", repo + ":sha-" + strings.Repeat("a", 41), false},
		{"uat tag not numeric", repo + ":uat-edge", false},
		{"leading-zero version is not a release tag", repo + ":v01.0.0", false},
		// Tag syntax is not proof of immutability — only the publisher's
		// workflows are. Nothing constrains a third party's :v1.0.0.
		{"third-party registry with release tag", "example.com/validators/performance:v1.0.0", false},
		{"third-party registry with sha tag", "example.com/validators/performance:sha-" + strings.Repeat("a", 40), false},
		{"mirrored nvidia path off-registry", "mirror.example.com/nvidia/aicr-validators/performance:v1.0.0", false},
		{"prefix must be a path boundary", "ghcr.io/nvidia/aicr-validators-evil/performance:v1.0.0", false},
		// A digest is self-verifying, so it needs no publisher promise.
		{"third-party digest pin", "example.com/validators/performance@sha256:" + strings.Repeat("a", 64), true},
		{"sha512 digest pin", repo + "@sha512:" + strings.Repeat("a", 128), true},
		{"sha384 digest is not a pin", repo + "@sha384:" + strings.Repeat("a", 96), false},
		{"digest with truncated hex is not a pin", repo + "@sha256:abc123", false},
		{"empty digest after @ is not a pin", repo + "@", false},
		{"mutable tag plus malformed digest stays mutable", repo + ":edge@sha256:nope", false},
		{"untagged ref defaults to latest", repo, false},
		{"registry port with no tag", "localhost:5001/aicr-validators/performance", false},
		{"empty", "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsImmutableRef(tt.image); got != tt.want {
				t.Errorf("IsImmutableRef(%q) = %v, want %v", tt.image, got, tt.want)
			}
		})
	}
}

// TestIsImmutableRefAcceptsResolveImageOutput is the coupling guard: every tag
// ResolveImage produces on its own (no AICR_VALIDATOR_IMAGE_TAG override) must
// be classified immutable, so the attestation gate never rejects a run that did
// nothing wrong. A new resolution path added to ResolveImage without a matching
// IsImmutableRef shape fails here rather than in a UAT lane.
func TestIsImmutableRefAcceptsResolveImageOutput(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "")
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")

	const img = "ghcr.io/nvidia/aicr-validators/performance:latest"

	tests := []struct {
		name    string
		version string
		commit  string
	}{
		{"stable release", "v1.0.0", ""},
		// goreleaser can strip the leading "v" from the version string;
		// replaceLatestTag adds it back, so the resolved TAG is still
		// v-prefixed. IsImmutableRef requires that prefix, so this case is
		// what proves the two halves of that asymmetry agree.
		{"release version without v prefix", "1.0.0", ""},
		{"pre-release", "v1.0.0-rc1", "1f27c0dc6e4617db9b505eb10ee9d910a08968aa"},
		{"main dev build", "dev", "1f27c0dc6e4617db9b505eb10ee9d910a08968aa"},
		{"snapshot build falls through to sha", "v0.13.0-next", "1f27c0dc6e4617db9b505eb10ee9d910a08968aa"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolved := ResolveImage(img, tt.version, tt.commit)
			if !IsImmutableRef(resolved) {
				t.Errorf("ResolveImage(%q, %q, %q) = %q, which IsImmutableRef rejects",
					img, tt.version, tt.commit, resolved)
			}
		})
	}
}

// TestIsImmutableRefRejectsUnpublishedShortSHAResolution documents a deliberate
// asymmetry with ResolveImage. IsValidCommit accepts a 7-40 char SHA, so a
// binary stamped with a short commit resolves to :sha-<short>. On-push never
// publishes that tag, since it tags with the full github.sha. Such a run cannot
// produce evidence anyway (the validator Job would fail to pull), so the gate
// rejecting it is correct rather than a coupling break.
func TestIsImmutableRefRejectsUnpublishedShortSHAResolution(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "")
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")

	resolved := ResolveImage("ghcr.io/nvidia/aicr-validators/performance:latest", "dev", "1f27c0d")
	if want := "ghcr.io/nvidia/aicr-validators/performance:sha-1f27c0d"; resolved != want {
		t.Fatalf("ResolveImage short-commit = %q, want %q", resolved, want)
	}
	if IsImmutableRef(resolved) {
		t.Errorf("IsImmutableRef(%q) = true; a short-SHA tag is never published and must not vouch for provenance", resolved)
	}
}

func TestEmbeddedCatalog_ClusterAutoscalingEntryExists(t *testing.T) {
	cat, err := LoadWithDataProvider(context.Background(), nil, "v0.0.0-next", "")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	for _, v := range cat.Validators {
		if v.Name == v1.ClusterAutoscalingCheckName {
			if v.Phase != "conformance" {
				t.Errorf("%q phase = %q, want conformance", v1.ClusterAutoscalingCheckName, v.Phase)
			}
			return
		}
	}
	t.Errorf("no embedded catalog entry named %q: the observation-only set in pkg/validator/v1 names a check that does not exist", v1.ClusterAutoscalingCheckName)
}

const scaleCatalogHeader = `apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: scale-test
  version: "1.0.0"
validators:
  - name: dep-check
    phase: deployment
    description: d
    image: example.com/v:latest
    timeout: 1m
`

func TestParseScale(t *testing.T) {
	const validEntry = `  - name: alpha
    timeout: 30m
    runner:
      type: kube-burner
      config:
        iterations: 5
    workload:
      components: [node-feature-discovery]
    disruptiveActions: []
    measurements:
      - name: latency
        unit: ms
        source: runner
`
	tests := []struct {
		name  string
		scale string
		want  string
	}{
		{"valid entry", "scale:\n" + validEntry, ""},
		{"valid entry with actions", "scale:\n" + strings.Replace(validEntry, "disruptiveActions: []", "disruptiveActions:\n      - operation: restart\n        target: component:node-feature-discovery/Deployment/nfd-master", 1), ""},
		{"missing disruption declaration", "scale:\n" + strings.Replace(validEntry, "    disruptiveActions: []\n", "", 1), "disruptiveActions is required"},
		// Each of the three rows below supplies the half of the action it is
		// not testing from the current vocabulary, so the reported problem is
		// the named rule alone and not a second one about a retired operation
		// or an unparseable target.
		{"action without target", "scale:\n" + strings.Replace(validEntry, "disruptiveActions: []", "disruptiveActions:\n      - operation: restart", 1), "target is required"},
		{"action without operation", "scale:\n" + strings.Replace(validEntry, "disruptiveActions: []", "disruptiveActions:\n      - target: component:node-feature-discovery/Deployment/nfd-master", 1), "operation is required"},
		{"blank operation", "scale:\n" + strings.Replace(validEntry, "disruptiveActions: []", "disruptiveActions:\n      - operation: ' '\n        target: component:node-feature-discovery/Deployment/nfd-master", 1), "operation is required"},
		{"unknown field", "scale:\n" + validEntry + "    bogus: true\n", "unknown fields are not allowed"},
		{"missing timeout", "scale:\n" + strings.Replace(validEntry, "    timeout: 30m\n", "", 1), "timeout is required"},
		{"missing runner type", "scale:\n" + strings.Replace(validEntry, "      type: kube-burner\n", "", 1), "runner.type is required"},
		{"duplicate scale names", "scale:\n" + validEntry + validEntry, "duplicate name"},
		{"collides with a validator", "scale:\n" + strings.Replace(validEntry, "name: alpha", "name: dep-check", 1), "duplicate name"},
		{"empty name", "scale:\n" + strings.Replace(validEntry, "name: alpha", "name: ''", 1), "name is required"},
		{"integer timeout", "scale:\n" + strings.Replace(validEntry, "timeout: 30m", "timeout: 30", 1), "failed to parse catalog scale entries"},
		{"unparsable timeout", "scale:\n" + strings.Replace(validEntry, "timeout: 30m", "timeout: soon", 1), "failed to parse catalog scale entries"},
		{"scale as a map", "scale:\n  alpha: {}\n", "failed to parse catalog scale entries"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cat, err := Parse([]byte(scaleCatalogHeader + tt.scale))
			if tt.want == "" {
				if err != nil {
					t.Fatalf("Parse() = %v, want nil", err)
				}
				if len(cat.Scale) != 1 || cat.Scale[0].Name != "alpha" {
					t.Errorf("Scale = %+v, want one entry named alpha", cat.Scale)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.want)
		})
	}
}

// TestParseSyntaxErrorStaysInternal pins that only a scale type error is
// reclassified as an authoring error: malformed YAML keeps its code.
func TestParseSyntaxErrorStaysInternal(t *testing.T) {
	_, err := Parse([]byte(scaleCatalogHeader + "scale: [\n"))
	errorstest.WantError(t, err, errors.ErrCodeInternal, "failed to parse catalog YAML")
}

func TestParseScaleDisruptiveDeclarationNilVsEmpty(t *testing.T) {
	entry := func(actions string) string {
		return scaleCatalogHeader + "scale:\n  - name: alpha\n    timeout: 5m\n    runner: {type: kube-burner}\n" + actions
	}
	cat, err := Parse([]byte(entry("    disruptiveActions: []\n")))
	if err != nil {
		t.Fatalf("Parse() = %v", err)
	}
	if got := cat.Scale[0].DisruptiveActions; got == nil || len(got) != 0 {
		t.Errorf("disruptiveActions: [] = %#v, want a non-nil empty list", got)
	}
	_, err = Parse([]byte(entry("")))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "disruptiveActions is required")
}

func TestParseRejectsScalePhaseValidator(t *testing.T) {
	_, err := Parse([]byte(`validators:
  - name: sneaky
    phase: scale
    description: d
    image: example.com/v:latest
`))
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, `invalid phase "scale"`)
}

func TestEmbeddedCatalogHasNoScaleEntriesYet(t *testing.T) {
	cat, err := LoadWithDataProvider(t.Context(), nil, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	if len(cat.Scale) != 0 {
		t.Errorf("embedded catalog ships %d scale entries; the first one lands with ADR-033 adoption step 5", len(cat.Scale))
	}
}

func TestLoadWithExternalCatalogScaleMerge(t *testing.T) {
	t.Setenv("AICR_VALIDATOR_IMAGE_REGISTRY", "")
	t.Setenv("AICR_VALIDATOR_IMAGE_TAG", "")

	// The external catalog carries scale entries and no validators.
	external := `scale:
  - name: alpha
    timeout: 10m
    runner: {type: kube-burner}
    disruptiveActions: []
  - name: beta
    timeout: 90m
    runner: {type: kube-burner}
    disruptiveActions: []
`
	tmpDir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":           []byte(providertest.EmptyRegistryYAML),
		"validators/catalog.yaml": []byte(external),
	})
	embedded := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	layered, err := recipe.NewLayeredDataProvider(t.Context(), embedded, recipe.LayeredProviderConfig{ExternalDir: tmpDir})
	if err != nil {
		t.Fatalf("NewLayeredDataProvider: %v", err)
	}
	cat, err := LoadWithDataProvider(t.Context(), layered, "", "")
	if err != nil {
		t.Fatalf("Load() failed: %v", err)
	}
	names := make([]string, 0, len(cat.Scale))
	for _, e := range cat.Scale {
		names = append(names, e.Name)
	}
	if want := []string{"alpha", "beta"}; !slices.Equal(names, want) {
		t.Errorf("scale entries = %v, want %v from the --data catalog", names, want)
	}
	if len(cat.Validators) == 0 {
		t.Error("embedded validators were lost in the merge")
	}
	// An oversized entry still loads; the preflight rejects it only when selected.
	if got := v1.ScaleCheckEnvelope(cat.Scale[1].Timeout); got < defaults.ValidationOperationTimeout {
		t.Errorf("fixture beta envelope %v should exceed the operation budget", got)
	}
}

func TestLoadExternalOnlyCatalogChecksDocuments(t *testing.T) {
	const twoDocuments = `validators:
  - {name: first-check, phase: deployment, image: example.com/first:v1.0.0}
---
validators:
  - {name: second-check, phase: deployment, image: example.com/second:v1.0.0}
`
	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml":        []byte(providertest.EmptyRegistryYAML),
		recipe.CatalogFileName: []byte(twoDocuments),
	})
	dp, err := recipe.NewLayeredDataProvider(t.Context(), nil, recipe.LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	var checked []string
	t.Cleanup(func() { warnMultiDocumentCatalog = recipe.WarnMultiDocumentCatalog })
	warnMultiDocumentCatalog = func(data []byte, source string) { checked = append(checked, source, string(data)) }

	cat, err := LoadWithDataProvider(t.Context(), dp, "", "")
	if err != nil {
		t.Fatalf("LoadWithDataProvider() error = %v", err)
	}
	if len(cat.Validators) != 1 || cat.Validators[0].Name != "first-check" {
		t.Errorf("validators = %v, want first-check only", cat.Validators)
	}
	if want := []string{recipe.CatalogFileName, twoDocuments}; !slices.Equal(checked, want) {
		t.Errorf("checked %q, want %q", checked, want)
	}
}
