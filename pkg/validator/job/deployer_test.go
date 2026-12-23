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

package job

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"aicr.run/pkg/defaults"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/catalog"
	v1 "aicr.run/pkg/validator/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	runtime "k8s.io/apimachinery/pkg/runtime"
	schema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func testEntry() catalog.ValidatorEntry {
	return catalog.ValidatorEntry{
		Name:    "gpu-operator-health",
		Phase:   "deployment",
		Image:   "ghcr.io/nvidia/aicr-validators/gpu-operator:v1.0.0",
		Timeout: 2 * time.Minute,
		Args:    []string{"--verbose"},
		Env: []catalog.EnvVar{
			{Name: "CUSTOM_VAR", Value: "custom_value"},
		},
	}
}

// deployAndGet deploys a Job via SSA and returns the server-created Job object.
func deployAndGet(t *testing.T, d *Deployer) *batchv1.Job {
	t.Helper()
	ctx := context.Background()
	if err := d.DeployJob(ctx); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}
	job, err := testClientset.BatchV1().Jobs(d.config.Namespace).Get(ctx, d.JobName(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Job not found after deploy: %v", err)
	}
	return job
}

func TestJobNameEmptyBeforeDeploy(t *testing.T) {
	d := NewDeployer(Config{Namespace: "default", RunID: "run123", Entry: testEntry()})
	if d.JobName() != "" {
		t.Errorf("JobName() before deploy = %q, want empty", d.JobName())
	}
}

func TestGenerateJobName(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	job := deployAndGet(t, d)

	if !strings.HasPrefix(job.Name, "aicr-gpu-operator-health-") {
		t.Errorf("Job name = %q, should have prefix %q", job.Name, "aicr-gpu-operator-health-")
	}
	if job.Name != d.JobName() {
		t.Errorf("Deployer.JobName() = %q, Job.Name = %q — mismatch", d.JobName(), job.Name)
	}
}

func TestDeployJobUniqueNames(t *testing.T) {
	ns := createUniqueNamespace(t)
	ctx := context.Background()

	d1 := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	d2 := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})

	if err := d1.DeployJob(ctx); err != nil {
		t.Fatalf("first DeployJob() failed: %v", err)
	}
	if err := d2.DeployJob(ctx); err != nil {
		t.Fatalf("second DeployJob() failed: %v", err)
	}

	if d1.JobName() == d2.JobName() {
		t.Errorf("generateName should produce unique names, both got %q", d1.JobName())
	}
}

func TestDeployJobSSAFieldManager(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	found := false
	for _, ref := range job.ManagedFields {
		if ref.Manager == "aicr" {
			found = true
			break
		}
	}
	if !found {
		t.Error("Job should have field manager 'aicr'")
	}
}

func TestDeployJobLabels(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	expectedLabels := map[string]string{
		"app.kubernetes.io/name":       "aicr",
		"app.kubernetes.io/component":  "validation",
		"app.kubernetes.io/managed-by": "aicr",
		"aicr.run/job-type":            "validation",
		"aicr.run/run-id":              "run1",
		"aicr.run/validator":           "gpu-operator-health",
		"aicr.run/phase":               "deployment",
	}
	for k, want := range expectedLabels {
		got := job.Labels[k]
		if got != want {
			t.Errorf("Job label %q = %q, want %q", k, got, want)
		}
	}

	// Pod template labels
	podLabels := job.Spec.Template.Labels
	if podLabels["aicr.run/validator"] != "gpu-operator-health" {
		t.Errorf("Pod label validator = %q, want %q", podLabels["aicr.run/validator"], "gpu-operator-health")
	}
}

func TestDeployJobTimeouts(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	wantDeadline := int64(v1.JobDeadlineFor(2 * time.Minute).Seconds()) // 120 + 210 = 330
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != wantDeadline {
		t.Errorf("ActiveDeadlineSeconds = %v, want %d", job.Spec.ActiveDeadlineSeconds, wantDeadline)
	}
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 {
		t.Errorf("BackoffLimit = %v, want 0", job.Spec.BackoffLimit)
	}

	expectedTTL := int32(defaults.JobTTLAfterFinished.Seconds())
	if job.Spec.TTLSecondsAfterFinished == nil || *job.Spec.TTLSecondsAfterFinished != expectedTTL {
		t.Errorf("TTLSecondsAfterFinished = %v, want %d", job.Spec.TTLSecondsAfterFinished, expectedTTL)
	}

	expectedGrace := int64(defaults.ValidatorTerminationGracePeriod.Seconds())
	podSpec := job.Spec.Template.Spec
	if podSpec.TerminationGracePeriodSeconds == nil || *podSpec.TerminationGracePeriodSeconds != expectedGrace {
		t.Errorf("TerminationGracePeriodSeconds = %v, want %d", podSpec.TerminationGracePeriodSeconds, expectedGrace)
	}
}

func TestDeployJobDefaultTimeout(t *testing.T) {
	ns := createUniqueNamespace(t)
	entry := testEntry()
	entry.Timeout = 0
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: entry}))

	expected := int64(v1.JobDeadlineFor(defaults.ValidatorDefaultTimeout).Seconds())
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != expected {
		t.Errorf("ActiveDeadlineSeconds = %v, want %d (default)", job.Spec.ActiveDeadlineSeconds, expected)
	}
}

func TestDeployJobContainer(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	containers := job.Spec.Template.Spec.Containers
	if len(containers) != 1 {
		t.Fatalf("containers count = %d, want 1", len(containers))
	}

	c := containers[0]
	if c.Name != "validator" {
		t.Errorf("container name = %q, want %q", c.Name, "validator")
	}
	if c.Image != "ghcr.io/nvidia/aicr-validators/gpu-operator:v1.0.0" {
		t.Errorf("container image = %q", c.Image)
	}
	if c.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("ImagePullPolicy = %q, want %q", c.ImagePullPolicy, corev1.PullIfNotPresent)
	}
	if len(c.Args) != 1 || c.Args[0] != "--verbose" {
		t.Errorf("container args = %v, want [--verbose]", c.Args)
	}
	if c.TerminationMessagePath != "/dev/termination-log" {
		t.Errorf("TerminationMessagePath = %q", c.TerminationMessagePath)
	}
	if c.TerminationMessagePolicy != corev1.TerminationMessageReadFile {
		t.Errorf("TerminationMessagePolicy = %q", c.TerminationMessagePolicy)
	}
}

func TestDeployJobResources(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	c := job.Spec.Template.Spec.Containers[0]
	if c.Resources.Requests.Cpu().String() != "1" {
		t.Errorf("CPU request = %q, want %q", c.Resources.Requests.Cpu().String(), "1")
	}
	if c.Resources.Requests.Memory().String() != "1Gi" {
		t.Errorf("Memory request = %q, want %q", c.Resources.Requests.Memory().String(), "1Gi")
	}
	if c.Resources.Limits.Cpu().String() != "1" {
		t.Errorf("CPU limit = %q, want %q", c.Resources.Limits.Cpu().String(), "1")
	}
	if c.Resources.Limits.Memory().String() != "1Gi" {
		t.Errorf("Memory limit = %q, want %q", c.Resources.Limits.Memory().String(), "1Gi")
	}
}

func TestDeployJobEnvVars(t *testing.T) {
	ns := createUniqueNamespace(t)
	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	job := deployAndGet(t, d)

	env := job.Spec.Template.Spec.Containers[0].Env
	envMap := make(map[string]corev1.EnvVar)
	for _, e := range env {
		envMap[e.Name] = e
	}

	if nonce := envMap[v1.ResultNonceEnv].Value; nonce == "" || nonce != d.resultNonce {
		t.Errorf("%s = %q, want the deployer's result nonce %q", v1.ResultNonceEnv, nonce, d.resultNonce)
	}
	other := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	deployAndGet(t, other)
	if other.resultNonce == d.resultNonce {
		t.Errorf("two Jobs share the result nonce %q", d.resultNonce)
	}

	if envMap["AICR_SNAPSHOT_PATH"].Value != "/data/snapshot/snapshot.yaml" {
		t.Errorf("AICR_SNAPSHOT_PATH = %q", envMap["AICR_SNAPSHOT_PATH"].Value)
	}
	if envMap["AICR_VALIDATION_PATH"].Value != "/data/validation/validation.yaml" {
		t.Errorf("AICR_VALIDATION_PATH = %q", envMap["AICR_VALIDATION_PATH"].Value)
	}
	if envMap["AICR_VALIDATOR_NAME"].Value != "gpu-operator-health" {
		t.Errorf("AICR_VALIDATOR_NAME = %q", envMap["AICR_VALIDATOR_NAME"].Value)
	}
	if envMap["AICR_VALIDATOR_PHASE"].Value != "deployment" {
		t.Errorf("AICR_VALIDATOR_PHASE = %q", envMap["AICR_VALIDATOR_PHASE"].Value)
	}
	if envMap["AICR_RUN_ID"].Value != "run1" {
		t.Errorf("AICR_RUN_ID = %q", envMap["AICR_RUN_ID"].Value)
	}

	nsEnv := envMap["AICR_NAMESPACE"]
	if nsEnv.ValueFrom == nil || nsEnv.ValueFrom.FieldRef == nil || nsEnv.ValueFrom.FieldRef.FieldPath != "metadata.namespace" {
		t.Error("AICR_NAMESPACE should use downward API metadata.namespace")
	}

	// AICR_CHECK_TIMEOUT propagates the entry's catalog-level timeout to
	// validators.checkTimeoutFromEnv so the inner parent context matches
	// CheckTimeout, not the Job's larger ActiveDeadlineSeconds (which adds
	// defaults.ValidatorJobDeadlineHeadroom). Value is time.Duration.String().
	timeoutEnv, ok := envMap["AICR_CHECK_TIMEOUT"]
	if !ok {
		t.Error("AICR_CHECK_TIMEOUT must be injected")
	} else if got, want := timeoutEnv.Value, testEntry().Timeout.String(); got != want {
		t.Errorf("AICR_CHECK_TIMEOUT = %q, want %q", got, want)
	}

	if envMap["CUSTOM_VAR"].Value != "custom_value" {
		t.Errorf("CUSTOM_VAR = %q, want %q", envMap["CUSTOM_VAR"].Value, "custom_value")
	}

	// Empty cliVersion — AICR_CLI_VERSION env var should not be injected.
	if _, ok := envMap["AICR_CLI_VERSION"]; ok {
		t.Errorf("AICR_CLI_VERSION should not be set when cliVersion is empty; got %q",
			envMap["AICR_CLI_VERSION"].Value)
	}

	// Empty cliCommit — AICR_CLI_COMMIT env var should not be injected.
	if _, ok := envMap["AICR_CLI_COMMIT"]; ok {
		t.Errorf("AICR_CLI_COMMIT should not be set when cliCommit is empty; got %q",
			envMap["AICR_CLI_COMMIT"].Value)
	}
}

// TestDeployJobCLIVersionInjected exercises the production code path where
// validator.go passes v.Version (non-empty) so the inner validator container
// can forward the CLI version to child workloads (e.g., resolveAiperfImage).
// A regression in this injection would otherwise leave the other tests green
// because they all pass "" for cliVersion.
func TestDeployJobCLIVersionInjected(t *testing.T) {
	ns := createUniqueNamespace(t)
	const wantVersion = "v0.11.1-test"
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", CLIVersion: wantVersion, Entry: testEntry()}))

	env := job.Spec.Template.Spec.Containers[0].Env
	var got *corev1.EnvVar
	for i := range env {
		if env[i].Name == "AICR_CLI_VERSION" {
			got = &env[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("AICR_CLI_VERSION not found in env; have %d vars", len(env))
	}
	if got.Value != wantVersion {
		t.Errorf("AICR_CLI_VERSION = %q, want %q", got.Value, wantVersion)
	}
}

// TestDeployJobImageTagOverrideForwarding asserts that AICR_VALIDATOR_IMAGE_TAG
// is forwarded from the constructor parameter into the validator container's env
// ONLY when non-empty, and that it is strictly omitted when empty. Forwarding is
// load-bearing for feature-branch dogfooding: validators that resolve inner
// workload images at runtime (e.g. inference-perf's aiperf-bench Job) call
// catalog.ResolveImage with the pod's env. Without this forwarding the outer
// validator would get :latest while the inner benchmark pod would still
// resolve to the unpublished :sha-<commit> and ImagePullBackOff. Omission
// on the default paths is equally load-bearing — the release / main-branch
// flows must not inadvertently pin inner pods to the wrong tag.
func TestDeployJobImageTagOverrideForwarding(t *testing.T) {
	tests := []struct {
		name        string
		tagOverride string
		wantSet     bool
		wantValue   string
	}{
		{name: "set — forwarded into validator container", tagOverride: "latest", wantSet: true, wantValue: "latest"},
		{name: "empty — omitted (default release / main-branch paths untouched)", tagOverride: "", wantSet: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(), ImageTagOverride: tt.tagOverride}))

			env := job.Spec.Template.Spec.Containers[0].Env
			var got *corev1.EnvVar
			for i := range env {
				if env[i].Name == "AICR_VALIDATOR_IMAGE_TAG" {
					got = &env[i]
					break
				}
			}

			if tt.wantSet {
				if got == nil {
					t.Fatalf("AICR_VALIDATOR_IMAGE_TAG not found in env; have %d vars", len(env))
				}
				if got.Value != tt.wantValue {
					t.Errorf("AICR_VALIDATOR_IMAGE_TAG = %q, want %q", got.Value, tt.wantValue)
				}
				return
			}

			if got != nil {
				t.Errorf("AICR_VALIDATOR_IMAGE_TAG should be omitted when override is empty; got %q", got.Value)
			}
		})
	}
}

// TestDeployJobImageRegistryOverrideForwarding asserts that
// AICR_VALIDATOR_IMAGE_REGISTRY is forwarded from the constructor parameter
// into the validator container's env ONLY when non-empty, and omitted when empty.
func TestDeployJobImageRegistryOverrideForwarding(t *testing.T) {
	tests := []struct {
		name             string
		registryOverride string
		wantSet          bool
		wantValue        string
	}{
		{name: "set — forwarded into validator container", registryOverride: "localhost:5001", wantSet: true, wantValue: "localhost:5001"},
		{name: "empty — omitted", registryOverride: "", wantSet: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(), ImageRegistryOverride: tt.registryOverride}))

			env := job.Spec.Template.Spec.Containers[0].Env
			var got *corev1.EnvVar
			for i := range env {
				if env[i].Name == "AICR_VALIDATOR_IMAGE_REGISTRY" {
					got = &env[i]
					break
				}
			}

			if tt.wantSet {
				if got == nil {
					t.Fatalf("AICR_VALIDATOR_IMAGE_REGISTRY not found in env; have %d vars", len(env))
				}
				if got.Value != tt.wantValue {
					t.Errorf("AICR_VALIDATOR_IMAGE_REGISTRY = %q, want %q", got.Value, tt.wantValue)
				}
				return
			}

			if got != nil {
				t.Errorf("AICR_VALIDATOR_IMAGE_REGISTRY should be omitted when override is empty; got %q", got.Value)
			}
		})
	}
}

// TestDeployJobCLICommitInjected exercises the production code path where
// validator.go passes v.Commit (non-empty) so the inner validator container
// can resolve SHA-based image tags in dev builds via AICR_CLI_COMMIT.
func TestDeployJobCLICommitInjected(t *testing.T) {
	ns := createUniqueNamespace(t)
	const wantCommit = "abc1234"
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", CLICommit: wantCommit, Entry: testEntry()}))

	env := job.Spec.Template.Spec.Containers[0].Env
	var got *corev1.EnvVar
	for i := range env {
		if env[i].Name == "AICR_CLI_COMMIT" {
			got = &env[i]
			break
		}
	}
	if got == nil {
		t.Fatalf("AICR_CLI_COMMIT not found in env; have %d vars", len(env))
	}
	if got.Value != wantCommit {
		t.Errorf("AICR_CLI_COMMIT = %q, want %q", got.Value, wantCommit)
	}
}

func TestDeployJobVolumes(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	volumes := job.Spec.Template.Spec.Volumes
	if len(volumes) != 2 {
		t.Fatalf("volumes count = %d, want 2", len(volumes))
	}

	if volumes[0].Name != "snapshot" || volumes[0].ConfigMap.Name != "aicr-snapshot-run1" {
		t.Errorf("snapshot volume = %v", volumes[0])
	}
	if volumes[1].Name != "validation" || volumes[1].ConfigMap.Name != "aicr-validation-run1" {
		t.Errorf("validation volume = %v", volumes[1])
	}

	mounts := job.Spec.Template.Spec.Containers[0].VolumeMounts
	if len(mounts) != 2 {
		t.Fatalf("volumeMounts count = %d, want 2", len(mounts))
	}
	if !mounts[0].ReadOnly || !mounts[1].ReadOnly {
		t.Error("volume mounts should be read-only")
	}
}

func TestDeployJobAffinity(t *testing.T) {
	tests := []struct {
		name    string
		exclude bool
	}{
		{"control-plane nodes not excluded", false},
		{"control-plane nodes excluded", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			job := deployAndGet(t, NewDeployer(Config{
				Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(),
				ExcludeControlPlaneNodes: tt.exclude,
			}))

			affinity := job.Spec.Template.Spec.Affinity
			if affinity == nil || affinity.NodeAffinity == nil {
				t.Fatal("affinity should be set")
			}

			prefs := affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution
			if len(prefs) != 1 || prefs[0].Weight != 100 {
				t.Fatalf("preferred scheduling = %v, want weight=100", prefs)
			}

			exprs := prefs[0].Preference.MatchExpressions
			if len(exprs) != 1 || exprs[0].Key != "nvidia.com/gpu.present" {
				t.Errorf("affinity key = %v, want nvidia.com/gpu.present", exprs)
			}
			if exprs[0].Operator != corev1.NodeSelectorOpDoesNotExist {
				t.Errorf("affinity operator = %q, want %q", exprs[0].Operator, corev1.NodeSelectorOpDoesNotExist)
			}

			req := affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			if !tt.exclude {
				if req != nil {
					t.Errorf("required node term = %+v, want nil", req)
				}
			} else if !equality.Semantic.DeepEqual(req, controlPlaneExclusion()) {
				t.Errorf("required node term = %+v, want exactly the control-plane exclusion", req)
			}

			tols := job.Spec.Template.Spec.Tolerations
			if len(tols) != 1 || tols[0].Operator != corev1.TolerationOpExists || tols[0].Key != "" {
				t.Errorf("orchestrator tolerations = %v, want single tolerate-all", tols)
			}
		})
	}
}

func TestDeployJobImagePullSecrets(t *testing.T) {
	ns := createUniqueNamespace(t)
	secrets := []string{"registry-creds", "other-secret"}
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(), ImagePullSecrets: secrets}))

	ips := job.Spec.Template.Spec.ImagePullSecrets
	if len(ips) != 2 {
		t.Fatalf("imagePullSecrets count = %d, want 2", len(ips))
	}
	if ips[0].Name != "registry-creds" {
		t.Errorf("imagePullSecrets[0] = %q, want %q", ips[0].Name, "registry-creds")
	}
}

func TestDeployJobOrchestratorToleratesTolerateAll(t *testing.T) {
	// The orchestrator Job must always have tolerate-all so it can schedule on
	// any CPU node, regardless of what tolerations are passed for inner workloads.
	tests := []struct {
		name        string
		tolerations []corev1.Toleration
	}{
		{"nil tolerations", nil},
		{"narrow GPU toleration", []corev1.Toleration{{Key: "gpu-type", Value: "h100", Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual}}},
		{"explicit tolerate-all", []corev1.Toleration{{Operator: corev1.TolerationOpExists}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ns := createUniqueNamespace(t)
			job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(), Tolerations: tt.tolerations}))
			tols := job.Spec.Template.Spec.Tolerations
			if len(tols) != 1 || tols[0].Operator != corev1.TolerationOpExists || tols[0].Key != "" {
				t.Errorf("orchestrator tolerations = %v, want single tolerate-all {Operator: Exists}", tols)
			}
		})
	}
}

func TestDeployJobNodeSelectorEnvVar(t *testing.T) {
	ns := createUniqueNamespace(t)
	// Use a single-key selector to avoid map ordering issues in serialization.
	nodeSelector := map[string]string{"my-org/gpu-pool": "true"}
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(), NodeSelector: nodeSelector}))

	env := job.Spec.Template.Spec.Containers[0].Env
	envMap := make(map[string]corev1.EnvVar)
	for _, e := range env {
		envMap[e.Name] = e
	}

	// AICR_NODE_SELECTOR must be set so the validator container can apply it to inner workloads.
	if envMap["AICR_NODE_SELECTOR"].Value != "my-org/gpu-pool=true" {
		t.Errorf("AICR_NODE_SELECTOR = %q, want %q", envMap["AICR_NODE_SELECTOR"].Value, "my-org/gpu-pool=true")
	}

	// The orchestrator Job pod spec must NOT have a nodeSelector — scheduling of the
	// orchestrator is handled by preferCPUNodeAffinityApply(), not the user flag.
	if len(job.Spec.Template.Spec.NodeSelector) != 0 {
		t.Errorf("orchestrator pod spec nodeSelector should be empty, got %v", job.Spec.Template.Spec.NodeSelector)
	}
}

func TestDeployJobNodeSelectorEnvVarAbsent(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	for _, e := range job.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "AICR_NODE_SELECTOR" {
			t.Errorf("AICR_NODE_SELECTOR should be absent when nodeSelector is nil, got %q", e.Value)
		}
	}
}

func TestDeployJobTolerationsEnvVar(t *testing.T) {
	ns := createUniqueNamespace(t)
	tolerations := []corev1.Toleration{
		{Key: "gpu-type", Value: "h100", Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual},
	}
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry(), Tolerations: tolerations}))

	env := job.Spec.Template.Spec.Containers[0].Env
	envMap := make(map[string]corev1.EnvVar)
	for _, e := range env {
		envMap[e.Name] = e
	}

	// AICR_TOLERATIONS must be set so validators can apply it to inner workloads.
	if envMap["AICR_TOLERATIONS"].Value != "gpu-type=h100:NoSchedule" {
		t.Errorf("AICR_TOLERATIONS = %q, want %q", envMap["AICR_TOLERATIONS"].Value, "gpu-type=h100:NoSchedule")
	}
}

func TestDeployJobPodSpec(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()}))

	podSpec := job.Spec.Template.Spec
	wantSA := ServiceAccountName("run1")
	if podSpec.ServiceAccountName != wantSA {
		t.Errorf("ServiceAccountName = %q, want %q", podSpec.ServiceAccountName, wantSA)
	}
	if podSpec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("RestartPolicy = %q, want %q", podSpec.RestartPolicy, corev1.RestartPolicyNever)
	}
}

// TestDeployJobPodSpecUsesConfiguredServiceAccount pins that an
// administrator-provisioned ServiceAccount replaces the per-run one verbatim:
// the Job must not run as a name EnsureRBAC never created.
func TestDeployJobPodSpecUsesConfiguredServiceAccount(t *testing.T) {
	ns := createUniqueNamespace(t)
	job := deployAndGet(t, NewDeployer(Config{
		Clientset:          testClientset,
		Factory:            testFactory(t, ns),
		Namespace:          ns,
		RunID:              "run1",
		ServiceAccountName: "aicr-validator",
		Entry:              testEntry(),
	}))

	if got := job.Spec.Template.Spec.ServiceAccountName; got != "aicr-validator" {
		t.Errorf("ServiceAccountName = %q, want %q", got, "aicr-validator")
	}
}

func TestCleanupJob(t *testing.T) {
	ns := createUniqueNamespace(t)
	ctx := context.Background()

	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	if err := d.DeployJob(ctx); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}

	if err := d.CleanupJob(ctx); err != nil {
		t.Fatalf("CleanupJob() failed: %v", err)
	}

	// Foreground propagation sets deletionTimestamp; envtest has no GC controller
	// to finalize deletion, so verify the deletion was requested.
	job, err := testClientset.BatchV1().Jobs(ns).Get(ctx, d.JobName(), metav1.GetOptions{})
	if err != nil {
		return // already fully deleted
	}
	if job.DeletionTimestamp == nil {
		t.Error("Job should have a deletionTimestamp after CleanupJob")
	}
}

func TestCleanupJobPreservesReplacement(t *testing.T) {
	ns := createUniqueNamespace(t)
	ctx := t.Context()
	d := NewDeployer(Config{Clientset: testClientset, Namespace: ns, RunID: "run1", Entry: testEntry()})
	original := deployAndGet(t, d)
	jobs := testClientset.BatchV1().Jobs(ns)
	background := metav1.DeletePropagationBackground
	if err := jobs.Delete(ctx, original.Name, metav1.DeleteOptions{PropagationPolicy: &background}); err != nil {
		t.Fatal(err)
	}
	// Retain even the run labels and template. Kubernetes assigns a new UID.
	replacement, err := jobs.Create(ctx, &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: original.Name, Labels: original.Labels},
		Spec:       batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: original.Spec.Template.Spec}},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if replacement.UID == original.UID {
		t.Fatal("expected a new Job UID")
	}
	if err = d.CleanupJob(ctx); !apierrors.IsConflict(err) {
		t.Errorf("cleanup of a replaced Job should return a UID conflict, got %v", err)
	}
	got, err := jobs.Get(ctx, original.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got.UID != replacement.UID || got.DeletionTimestamp != nil {
		t.Error("cleanup touched the replacement Job")
	}
}

func TestCleanupJobAfterInterruptedApply(t *testing.T) {
	for _, tc := range []string{"persisted", "different attempt", "missing nonce", "absent", "read failed"} {
		t.Run(tc, func(t *testing.T) {
			cs := fake.NewSimpleClientset()
			d := NewDeployer(Config{Clientset: cs, Namespace: "checks", RunID: "run1", Entry: testEntry()})
			cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if tc == "read failed" || tc == "absent" {
					return true, nil, context.Canceled
				}
				var j batchv1.Job
				if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &j); err != nil {
					t.Fatal(err)
				}
				j.UID = "persisted-uid"
				switch tc {
				case "different attempt":
					env := resultNonceEnv(t, &j)
					env.Value = "another-attempt"
				case "missing nonce":
					env := resultNonceEnv(t, &j)
					env.Name = "UNRELATED"
				}
				if err := cs.Tracker().Add(&j); err != nil {
					t.Fatal(err)
				}
				return true, nil, context.Canceled
			})
			if tc == "read failed" {
				cs.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("temporarily unavailable")
				})
			}
			if err := d.DeployJob(t.Context()); err == nil {
				t.Fatal("expected interrupted apply")
			}
			err := d.CleanupJob(t.Context())
			wantErr := tc == "read failed" || tc == "different attempt" || tc == "missing nonce"
			if (err != nil) != wantErr {
				t.Errorf("cleanup error = %v, want error %t", err, wantErr)
			}
			deletes := 0
			for _, action := range cs.Actions() {
				if !action.Matches("delete", "jobs") {
					continue
				}
				deletes++
				opts := action.(clienttesting.DeleteAction).GetDeleteOptions()
				if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != "persisted-uid" {
					t.Error("cleanup did not bind the delete to the recovered UID")
				}
			}
			wantDeletes := 0
			if tc == "persisted" {
				wantDeletes = 1
			}
			if deletes != wantDeletes {
				t.Errorf("got %d deletes, want %d", deletes, wantDeletes)
			}
		})
	}
}

func resultNonceEnv(t *testing.T, job *batchv1.Job) *corev1.EnvVar {
	t.Helper()
	for i := range job.Spec.Template.Spec.Containers {
		container := &job.Spec.Template.Spec.Containers[i]
		if container.Name != ValidatorContainerName {
			continue
		}
		for j := range container.Env {
			if container.Env[j].Name == v1.ResultNonceEnv {
				return &container.Env[j]
			}
		}
	}
	t.Fatalf("Job %s has no %s env on the %s container", job.Name, v1.ResultNonceEnv, ValidatorContainerName)
	return nil
}

func TestCleanupJobNotFound(t *testing.T) {
	d := NewDeployer(Config{Clientset: testClientset, Namespace: "default", RunID: "run1", Entry: testEntry()})
	// jobName is empty — CleanupJob should return nil
	if err := d.CleanupJob(context.Background()); err != nil {
		t.Fatalf("CleanupJob() on empty jobName should not error, got: %v", err)
	}
}

// The following four tests previously exercised the in-package
// `checkJobTerminal` helper directly. The terminal-state logic now lives in
// `pod.WaitForJobTerminal` (pkg/k8s/pod). The tests are kept and adapted to
// validate the integration: they drive a fake clientset preloaded with a Job
// in the desired terminal-state fixture and assert that
// `pod.WaitForJobTerminal` returns the expected result.

func TestJobTerminal_Complete(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:   batchv1.JobComplete,
				Status: corev1.ConditionTrue,
				Reason: "Completed",
			}},
		},
	}
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	client := fake.NewSimpleClientset(job)
	got, err := pod.WaitForJobTerminal(context.Background(), client, "default", "j", time.Second)
	if err != nil {
		t.Fatalf("expected nil error for Complete Job, got: %v", err)
	}
	if got == nil {
		t.Fatal("expected job to be returned")
	}
}

func TestJobTerminal_Failed(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:   batchv1.JobFailed,
				Status: corev1.ConditionTrue,
				Reason: "DeadlineExceeded",
			}},
		},
	}
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	client := fake.NewSimpleClientset(job)
	got, err := pod.WaitForJobTerminal(context.Background(), client, "default", "j", time.Second)
	if err != nil {
		t.Fatalf("expected nil error for Failed Job (terminal helper treats Failed as terminal), got: %v", err)
	}
	if got == nil {
		t.Fatal("expected job to be returned")
	}
}

func TestJobTerminal_Running(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Status:     batchv1.JobStatus{Conditions: []batchv1.JobCondition{}},
	}
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	client := fake.NewSimpleClientset(job)
	_, err := pod.WaitForJobTerminal(context.Background(), client, "default", "j", 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error for running Job")
	}
}

func TestJobTerminal_ConditionFalse(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Status: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{
				Type:   batchv1.JobComplete,
				Status: corev1.ConditionFalse,
			}},
		},
	}
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	client := fake.NewSimpleClientset(job)
	_, err := pod.WaitForJobTerminal(context.Background(), client, "default", "j", 100*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout error when condition status is False (not terminal)")
	}
}

func TestWaitForCompletionFastPath(t *testing.T) {
	ns := createUniqueNamespace(t)
	ctx := context.Background()

	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	if err := d.DeployJob(ctx); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}

	// Mark Job as Complete — real API server requires full status.
	now := metav1.Now()
	job, _ := testClientset.BatchV1().Jobs(ns).Get(ctx, d.JobName(), metav1.GetOptions{})
	job.Status.StartTime = &now
	job.Status.CompletionTime = &now
	// K8s 1.33+ requires SuccessCriteriaMet before Complete on Jobs with SuccessPolicy.
	// Set both conditions; if the API server rejects SuccessCriteriaMet (older K8s),
	// fall back to Complete only.
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobSuccessCriteriaMet, Status: corev1.ConditionTrue, LastTransitionTime: now},
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}
	_, err := testClientset.BatchV1().Jobs(ns).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	if err != nil {
		// Older K8s may reject SuccessCriteriaMet — retry with Complete only.
		job.Status.Conditions = []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now},
		}
		_, err = testClientset.BatchV1().Jobs(ns).UpdateStatus(ctx, job, metav1.UpdateOptions{})
		if err != nil {
			t.Fatalf("failed to update Job status: %v", err)
		}
	}

	if err := d.WaitForCompletion(ctx, 1*time.Minute); err != nil {
		t.Fatalf("WaitForCompletion() failed: %v", err)
	}
}

func TestWaitForCompletionRefusesDifferentJobUID(t *testing.T) {
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "validator", Namespace: "default", UID: "observed"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		}},
	}
	for _, tc := range []struct {
		name         string
		uid          types.UID
		wantConflict bool
	}{
		{"applied Job", job.UID, false},
		{"different Job", "applied", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDeployer(Config{Clientset: fake.NewClientset(job.DeepCopy()), Namespace: job.Namespace})
			d.jobName, d.jobUID = job.Name, tc.uid
			err := d.WaitForCompletion(t.Context(), time.Minute)
			if !tc.wantConflict && err != nil {
				t.Fatalf("WaitForCompletion() returned %v, want success", err)
			}
			if tc.wantConflict && !stderrors.Is(err, aicrerrors.New(aicrerrors.ErrCodeConflict, "")) {
				t.Fatalf("WaitForCompletion() returned %v, want conflict", err)
			}
		})
	}
}

func TestWaitForCompletionReportsUIDConflictAfterTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		applied := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "validator", Namespace: "default", UID: "applied"}}
		cs := fake.NewClientset(applied)
		reads := 0
		cs.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
			reads++
			if reads == 1 {
				return true, applied.DeepCopy(), nil
			}
			observed := applied.DeepCopy()
			observed.UID = "replacement"
			observed.Status.StartTime = &metav1.Time{Time: time.Now()}
			return true, observed, nil
		})
		d := NewDeployer(Config{Clientset: cs, Namespace: applied.Namespace})
		d.jobName, d.jobUID, d.jobStart = applied.Name, applied.UID, time.Now()

		errorstest.WantReportedCode(t, d.WaitForCompletion(t.Context(), time.Minute), aicrerrors.ErrCodeConflict)
		if reads != 2 {
			t.Errorf("Job reads = %d, want initial and timeout reads only", reads)
		}
	})
}

func TestWaitForCompletionFastPathFailed(t *testing.T) {
	ns := createUniqueNamespace(t)
	ctx := context.Background()

	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	if err := d.DeployJob(ctx); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}

	// Mark Job as Failed — real API server requires FailureTarget + startTime.
	now := metav1.Now()
	job, _ := testClientset.BatchV1().Jobs(ns).Get(ctx, d.JobName(), metav1.GetOptions{})
	job.Status.StartTime = &now
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", LastTransitionTime: now},
		{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded", LastTransitionTime: now},
	}
	_, err := testClientset.BatchV1().Jobs(ns).UpdateStatus(ctx, job, metav1.UpdateOptions{})
	if err != nil {
		t.Fatalf("failed to update Job status: %v", err)
	}

	if err := d.WaitForCompletion(ctx, 1*time.Minute); err != nil {
		t.Fatalf("WaitForCompletion() should return nil for Failed Job, got: %v", err)
	}
}

func TestWaitForCompletionJobNotFound(t *testing.T) {
	ns := createUniqueNamespace(t)

	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	d.jobName = "nonexistent-job"

	err := d.WaitForCompletion(context.Background(), 1*time.Minute)
	if err == nil {
		t.Fatal("expected error for nonexistent Job")
	}
}

func TestWaitForCompletionTimeout(t *testing.T) {
	ns := createUniqueNamespace(t)

	d := NewDeployer(Config{Clientset: testClientset, Factory: testFactory(t, ns), Namespace: ns, RunID: "run1", Entry: testEntry()})
	if err := d.DeployJob(context.Background()); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	err := d.WaitForCompletion(canceledCtx, 1*time.Minute)
	if err == nil {
		t.Fatal("expected timeout error")
	}
}

// TestWaitForPodTerminationPropagatesNonNotFound verifies that an API failure
// cannot be mistaken for an empty list of pods during the termination wait, and
// that the deployer scopes the shared wait to its own namespace and Job.
func TestWaitForPodTerminationPropagatesNonNotFound(t *testing.T) {
	t.Parallel()

	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if ns := action.GetNamespace(); ns != "default" {
			t.Errorf("namespace = %q, want default", ns)
		}
		if got := action.(clienttesting.ListAction).GetListRestrictions().Labels.String(); got != batchv1.JobNameLabel+"=test-job" {
			t.Errorf("selector = %q, want the Job's job-name label", got)
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "*", stderrors.New("forbidden"))
	})

	d := &Deployer{
		config: Config{
			Clientset: cs,
			Namespace: "default",
		},
		jobName: "test-job",
	}

	err := d.WaitForPodTermination(context.Background())
	if err == nil {
		t.Fatal("expected error to propagate (Forbidden), got nil")
	}
	var sErr *aicrerrors.StructuredError
	if !stderrors.As(err, &sErr) {
		t.Fatalf("expected *StructuredError, got %T", err)
	}
	if sErr.Code == aicrerrors.ErrCodeNotFound {
		t.Errorf("expected non-NotFound error code, got %v (Forbidden was swallowed!)", sErr.Code)
	}
}

func TestDeployer_BuildJobPlanRequiredMissing(t *testing.T) {
	entry := catalog.ValidatorEntry{
		Name:        "ai-service-metrics",
		Phase:       "conformance",
		Description: "x",
		Image:       "ghcr.io/x:latest",
		Timeout:     5 * time.Minute,
		DependencyAffinity: []v1.DependencyAffinity{{
			ComponentRef:     "kube-prometheus-stack",
			PodLabelSelector: map[string]string{"app.kubernetes.io/name": "prometheus"},
			Requirement:      v1.DependencyRequirementRequired,
		}},
	}
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	cs := fake.NewSimpleClientset()
	factory := informers.NewSharedInformerFactory(cs, 0)
	d := NewDeployer(Config{Clientset: cs, Factory: factory, Namespace: "aicr-validation", RunID: "run-1", Entry: entry})

	err := d.DeployJob(context.Background())
	if err == nil {
		t.Fatal("expected error when required dependency component is missing")
	}
	var sErr *aicrerrors.StructuredError
	if !stderrors.As(err, &sErr) || sErr.Code != aicrerrors.ErrCodeInvalidRequest {
		t.Errorf("expected ErrCodeInvalidRequest, got %v", err)
	}
	if !strings.Contains(sErr.Error(), "kube-prometheus-stack") {
		t.Errorf("error message should name the missing componentRef, got %v", sErr)
	}
}

func TestScanMissingPodAffinityDeps(t *testing.T) {
	prometheusPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "prometheus-0",
			Namespace: "monitoring",
			Labels:    map[string]string{"app.kubernetes.io/name": "prometheus"},
		},
	}

	tests := []struct {
		name           string
		pa             *corev1.PodAffinity
		existingPods   []*corev1.Pod
		wantCount      int
		wantReason     string
		wantNamespace  string
		wantSelectorIn string // substring expected within Selector
	}{
		{
			name:      "nil PodAffinity returns nil",
			pa:        nil,
			wantCount: 0,
		},
		{
			name:      "empty terms returns nil",
			pa:        &corev1.PodAffinity{},
			wantCount: 0,
		},
		{
			name: "required term matched by existing pod returns no warning",
			pa: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus"}},
					Namespaces:    []string{"monitoring"},
					TopologyKey:   "kubernetes.io/hostname",
				}},
			},
			existingPods: []*corev1.Pod{prometheusPod},
			wantCount:    0,
		},
		{
			name: "required term with no matching pods emits zero-match warning",
			pa: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus"}},
					Namespaces:    []string{"monitoring"},
					TopologyKey:   "kubernetes.io/hostname",
				}},
			},
			wantCount:      1,
			wantReason:     affinityScanReasonZeroMatch,
			wantNamespace:  "monitoring",
			wantSelectorIn: "app.kubernetes.io/name=prometheus",
		},
		{
			name: "preferred term with no matching pods emits zero-match warning",
			pa: &corev1.PodAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 100,
					PodAffinityTerm: corev1.PodAffinityTerm{
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus"}},
						Namespaces:    []string{"monitoring"},
						TopologyKey:   "kubernetes.io/hostname",
					},
				}},
			},
			wantCount:      1,
			wantReason:     affinityScanReasonZeroMatch,
			wantNamespace:  "monitoring",
			wantSelectorIn: "app.kubernetes.io/name=prometheus",
		},
		{
			name: "mixed required+preferred where preferred has no match",
			pa: &corev1.PodAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
					LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus"}},
					Namespaces:    []string{"monitoring"},
					TopologyKey:   "kubernetes.io/hostname",
				}},
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 100,
					PodAffinityTerm: corev1.PodAffinityTerm{
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "dcgm-exporter"}},
						Namespaces:    []string{"gpu-operator"},
						TopologyKey:   "kubernetes.io/hostname",
					},
				}},
			},
			existingPods:   []*corev1.Pod{prometheusPod}, // matches required, not preferred
			wantCount:      1,
			wantReason:     affinityScanReasonZeroMatch,
			wantNamespace:  "gpu-operator",
			wantSelectorIn: "app=dcgm-exporter",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			objs := make([]runtime.Object, 0, len(tt.existingPods))
			for _, p := range tt.existingPods {
				objs = append(objs, p)
			}
			//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
			cs := fake.NewSimpleClientset(objs...)
			got := scanMissingPodAffinityDeps(context.Background(), cs, tt.pa)
			if len(got) != tt.wantCount {
				t.Fatalf("expected %d warnings, got %d: %+v", tt.wantCount, len(got), got)
			}
			if tt.wantReason != "" {
				if got[0].Reason != tt.wantReason {
					t.Errorf("Reason = %q, want %q", got[0].Reason, tt.wantReason)
				}
				if tt.wantNamespace != "" && got[0].Namespace != tt.wantNamespace {
					t.Errorf("Namespace = %q, want %q", got[0].Namespace, tt.wantNamespace)
				}
				if tt.wantSelectorIn != "" && !strings.Contains(got[0].Selector, tt.wantSelectorIn) {
					t.Errorf("Selector = %q, want substring %q", got[0].Selector, tt.wantSelectorIn)
				}
				if got[0].Message == "" {
					t.Errorf("Message must be non-empty for emitted warning")
				}
			}
		})
	}
}

func TestScanMissingPodAffinityDeps_ListErrorReturnsWarning(t *testing.T) {
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "pods", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("apiserver flaky")
	})
	pa := &corev1.PodAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "prometheus"}},
			Namespaces:    []string{"monitoring"},
			TopologyKey:   "kubernetes.io/hostname",
		}},
	}
	got := scanMissingPodAffinityDeps(context.Background(), cs, pa)
	if len(got) != 1 {
		t.Fatalf("expected 1 warning on List error, got %d: %+v", len(got), got)
	}
	if got[0].Reason != affinityScanReasonLookupFailed {
		t.Errorf("Reason = %q, want %q", got[0].Reason, affinityScanReasonLookupFailed)
	}
	if got[0].Err == nil {
		t.Errorf("Err must be set for lookup-failed reason")
	}
}

// TestScanMissingPodAffinityDeps_MalformedSelectorEmitsWarning verifies the
// LabelSelectorAsSelector path: a selector that doesn't parse (e.g., a
// MatchExpressions entry with an invalid operator) is reported as a
// malformed-selector warning instead of bypassing the diagnostic with
// FormatLabelSelector's "<error>" sentinel.
func TestScanMissingPodAffinityDeps_MalformedSelectorEmitsWarning(t *testing.T) {
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	cs := fake.NewSimpleClientset()
	pa := &corev1.PodAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			LabelSelector: &metav1.LabelSelector{
				MatchExpressions: []metav1.LabelSelectorRequirement{{
					Key:      "app",
					Operator: metav1.LabelSelectorOperator("Bogus"), // invalid operator
					Values:   []string{"x"},
				}},
			},
			Namespaces:  []string{"monitoring"},
			TopologyKey: "kubernetes.io/hostname",
		}},
	}
	got := scanMissingPodAffinityDeps(context.Background(), cs, pa)
	if len(got) != 1 {
		t.Fatalf("expected 1 warning on malformed selector, got %d: %+v", len(got), got)
	}
	if got[0].Reason != affinityScanReasonMalformedSelector {
		t.Errorf("Reason = %q, want %q", got[0].Reason, affinityScanReasonMalformedSelector)
	}
	if got[0].Err == nil {
		t.Errorf("Err must be set for malformed-selector reason")
	}
}

// TestScanMissingPodAffinityDeps_StopsOnCancellation verifies the scan
// returns early once the parent ctx is canceled instead of emitting one
// "selector lookup failed; context canceled" warning per remaining
// (term, namespace) pair.
func TestScanMissingPodAffinityDeps_StopsOnCancellation(t *testing.T) {
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	cs := fake.NewSimpleClientset()
	pa := &corev1.PodAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{
			{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "a"}},
				Namespaces:    []string{"ns-a-1", "ns-a-2"},
				TopologyKey:   "kubernetes.io/hostname",
			},
			{
				LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "b"}},
				Namespaces:    []string{"ns-b-1", "ns-b-2"},
				TopologyKey:   "kubernetes.io/hostname",
			},
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // pre-cancel so the outer-loop guard trips before any List runs
	got := scanMissingPodAffinityDeps(ctx, cs, pa)
	if len(got) != 0 {
		t.Errorf("expected no warnings after pre-canceled ctx, got %d: %v", len(got), got)
	}
}

// TestDeployJobAnchorsWaitToObservedJobStart is the deployer half of the
// clock-origin regression for issue #2473. The Job's activeDeadlineSeconds is
// measured by Kubernetes from the Job's start time, so the orchestrator's own
// wait has to be measured from there too — not from the moment the apply
// response happened to land. The reactor returns a Job whose creationTimestamp
// is already 90s old, standing in for an apply response delayed past
// defaults.JobEnvelopeMargin, which is exactly the case where an unrebased wait
// outlived the Job deadline and let the Job controller delete the pod holding
// the verdict.
//
// No wall-clock sleeping: the delay is expressed entirely in the timestamp the
// fake apiserver reports.
func TestDeployJobAnchorsWaitToObservedJobStart(t *testing.T) {
	t.Parallel()

	const applyDelay = 90 * time.Second
	entry := testEntry()
	created := metav1.NewTime(time.Now().Add(-applyDelay).Truncate(time.Second))

	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("patch", "jobs", func(action clienttesting.Action) (bool, runtime.Object, error) {
		return true, &batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:              "aicr-gpu-operator-health-abcdef",
				Namespace:         "aicr-validation",
				CreationTimestamp: created,
			},
		}, nil
	})

	d := NewDeployer(Config{
		Clientset: cs,
		Factory:   informers.NewSharedInformerFactory(cs, 0),
		Namespace: "aicr-validation",
		RunID:     "run-1",
		Entry:     entry,
	})
	if err := d.DeployJob(context.Background()); err != nil {
		t.Fatalf("DeployJob() failed: %v", err)
	}

	if !d.jobStart.Equal(created.Time) {
		t.Fatalf("jobStart = %v, want the apply response's creationTimestamp %v", d.jobStart, created.Time)
	}

	// The wait WaitForCompletion would derive from that origin. Rebased onto a
	// 90s-old start the wait ends exactly at WaitEnvelopeFor after the Job's
	// start: past the Job deadline plus the SIGTERM window, and 90s shorter
	// than an unrebased wait.
	now := time.Now()
	wait := v1.OrchestratorWaitFor(d.jobStart, now, entry.Timeout)
	envelope := v1.WaitEnvelopeFor(entry.Timeout)
	if wait >= envelope {
		t.Errorf("derived wait = %v, want less than the unrebased envelope %v", wait, envelope)
	}
	if end, want := now.Add(wait), d.jobStart.Add(envelope); !end.Equal(want) {
		t.Errorf("orchestrator wait ends at %v, want Job start + envelope = %v", end, want)
	}
	if end, floor := now.Add(wait), d.jobStart.Add(v1.JobDeadlineFor(entry.Timeout)+defaults.ValidatorTerminationGracePeriod); end.Before(floor) {
		t.Errorf("orchestrator wait ends at %v, before the Job deadline plus the SIGTERM window at %v", end, floor)
	}
}

// TestObservedJobStartPrefersStatusStartTime pins the fallback order:
// status.startTime is what the Job controller measures activeDeadlineSeconds
// against, and creationTimestamp stands in only until the controller stamps it.
func TestObservedJobStartPrefersStatusStartTime(t *testing.T) {
	t.Parallel()

	created := metav1.NewTime(time.Now().Add(-2 * time.Minute).Truncate(time.Second))
	started := metav1.NewTime(created.Add(15 * time.Second))

	tests := []struct {
		name string
		job  *batchv1.Job
		want time.Time
	}{
		{
			name: "nil Job yields the zero time",
			job:  nil,
			want: time.Time{},
		},
		{
			name: "creationTimestamp is the fallback before the controller reconciles",
			job:  &batchv1.Job{ObjectMeta: metav1.ObjectMeta{CreationTimestamp: created}},
			want: created.Time,
		},
		{
			name: "status.startTime wins once set",
			job: &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{CreationTimestamp: created},
				Status:     batchv1.JobStatus{StartTime: &started},
			},
			want: started.Time,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := observedJobStart(tt.job); !got.Equal(tt.want) {
				t.Errorf("observedJobStart() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestWaitForCompletionRemembersTerminatedPod covers the observer wired into
// WaitForCompletion: a pod seen with a terminated validator container while
// waiting survives into the deployer even though it is gone by the time the
// Job reaches its terminal state (the Job controller deleting it on deadline
// expiry, issue #1632).
func TestWaitForCompletionRemembersTerminatedPod(t *testing.T) {
	const jobName = "aicr-gpu-operator-health-abcdef"
	terminated := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: jobName + "-pod", Namespace: "aicr-validation",
			Labels: map[string]string{"batch.kubernetes.io/job-name": jobName},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  ValidatorContainerName,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 3, Message: "terminated by SIGTERM"}},
			}},
		},
	}
	failedJob := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: "aicr-validation"},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonDeadlineExceeded,
		}}},
	}

	cs := fake.NewSimpleClientset(failedJob, terminated)
	// Hold the Job's terminal Get until the observer has listed pods, so the
	// pod is seen before the wait returns without relying on timing.
	listed := make(chan struct{})
	var once sync.Once
	cs.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		once.Do(func() { close(listed) })
		return false, nil, nil
	})
	cs.PrependReactor("get", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		select {
		case <-listed:
		case <-time.After(5 * time.Second):
		}
		return false, nil, nil
	})

	d := NewDeployer(Config{Clientset: cs, Namespace: "aicr-validation", Entry: testEntry()})
	d.jobName = jobName
	if err := d.WaitForCompletion(t.Context(), time.Minute); err != nil {
		t.Fatalf("WaitForCompletion() = %v", err)
	}
	if d.lastTerminated == nil || d.lastTerminated.Name != terminated.Name {
		t.Fatalf("lastTerminated = %v, want pod %s", d.lastTerminated, terminated.Name)
	}
}

func TestWaitForCompletionKeepsOnlyAppliedJobPod(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		applied := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
			Name: "validator", Namespace: "default", UID: "applied",
		}}
		replacement := applied.DeepCopy()
		replacement.UID = "replacement"
		terminated := func(owner *batchv1.Job) *corev1.Pod {
			return &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: string(owner.UID) + "-pod", Namespace: owner.Namespace,
					Labels:          map[string]string{"batch.kubernetes.io/job-name": owner.Name},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(owner, batchv1.SchemeGroupVersion.WithKind("Job"))},
				},
				Status: corev1.PodStatus{
					Phase: corev1.PodSucceeded,
					ContainerStatuses: []corev1.ContainerStatus{{
						Name:  ValidatorContainerName,
						State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
					}},
				},
			}
		}
		jobs, pods := watch.NewRaceFreeFake(), watch.NewRaceFreeFake()
		client := fake.NewClientset(applied)
		client.PrependWatchReactor("jobs", func(clienttesting.Action) (bool, watch.Interface, error) {
			return true, jobs, nil
		})
		client.PrependWatchReactor("pods", func(clienttesting.Action) (bool, watch.Interface, error) {
			return true, pods, nil
		})
		d := NewDeployer(Config{Clientset: client, Namespace: applied.Namespace})
		d.jobName, d.jobUID, d.jobStart = applied.Name, applied.UID, time.Now()
		done := make(chan error, 1)
		go func() { done <- d.WaitForCompletion(t.Context(), time.Minute) }()
		synctest.Wait()

		wanted := terminated(applied)
		pods.Add(wanted)
		pods.Add(terminated(replacement))
		synctest.Wait()

		completed := applied.DeepCopy()
		completed.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		jobs.Modify(completed)
		if err := <-done; err != nil {
			t.Fatalf("WaitForCompletion() = %v", err)
		}
		if d.lastTerminated == nil || d.lastTerminated.Name != wanted.Name {
			t.Fatalf("lastTerminated = %v, want pod %s", d.lastTerminated, wanted.Name)
		}
	})
}

// TestWaitForCompletionRebasesAfterOutage covers an apiserver outage that lasts
// past the provisional deadline, so the first wait ends unavailable rather
// than timed out. Once the apiserver is back, the re-read still finds the
// later start time and the wait resumes to the Job's real envelope.
func TestWaitForCompletionRebasesAfterOutage(t *testing.T) {
	const (
		jobName   = "aicr-gpu-operator-health-abcdef"
		namespace = "aicr-validation"
		timeout   = time.Minute
	)
	envelope := v1.WaitEnvelopeFor(timeout)

	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		outageEnd := begin.Add(envelope + 30*time.Second)
		cs := fake.NewSimpleClientset(&batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: namespace},
			Status:     batchv1.JobStatus{StartTime: &metav1.Time{Time: begin.Add(2 * time.Minute)}},
		})
		refused := stderrors.New("dial tcp 10.0.0.1:443: connect: connection refused")
		cs.PrependReactor("list", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
			return time.Now().Before(outageEnd), nil, refused
		})
		cs.PrependWatchReactor("jobs", func(clienttesting.Action) (bool, watch.Interface, error) {
			if !time.Now().Before(outageEnd) {
				return false, nil, nil
			}
			// The open watch drops with the connection.
			w := watch.NewFake()
			w.Stop()
			return true, w, nil
		})
		d := NewDeployer(Config{Clientset: cs, Namespace: namespace, Entry: testEntry()})
		d.jobName = jobName
		d.jobStart = begin

		done := make(chan struct{})
		go func() {
			defer close(done)
			time.Sleep(envelope + time.Minute)
			job, err := cs.BatchV1().Jobs(namespace).Get(t.Context(), jobName, metav1.GetOptions{})
			if err != nil {
				t.Error(err)
				return
			}
			job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
			if _, err := cs.BatchV1().Jobs(namespace).Update(t.Context(), job, metav1.UpdateOptions{}); err != nil {
				t.Error(err)
			}
		}()

		err := d.WaitForCompletion(t.Context(), timeout)
		<-done
		if err != nil {
			t.Fatalf("WaitForCompletion() = %v, want nil after the outage and rebase", err)
		}
	})
}

// TestWaitForCompletionRebasesOntoJobStartTime covers a Job whose controller
// stamps status.startTime after the apply response was read, so the wait first
// runs from the creationTimestamp fallback. When that wait expires the Job is
// re-read: a later start time whose envelope has not passed resumes the wait
// (issue #1632), anything else leaves the timeout as is.
func TestWaitForCompletionRebasesOntoJobStartTime(t *testing.T) {
	const (
		jobName   = "aicr-gpu-operator-health-abcdef"
		namespace = "aicr-validation"
		timeout   = time.Minute
	)
	envelope := v1.WaitEnvelopeFor(timeout)

	tests := []struct {
		name string
		// jobStartAge is how long before the wait begins the deployer's origin
		// (the creationTimestamp fallback) lies.
		jobStartAge time.Duration
		// startTime returns the status.startTime the Job carries when the wait
		// first expires, given the deployer's origin; nil leaves it unset.
		startTime func(origin time.Time) *time.Time
		// completeAfter, when set, completes the Job that long after the wait
		// begins.
		completeAfter time.Duration
		wantTimeout   bool
	}{
		{
			name: "later start time with envelope remaining resumes the wait",
			startTime: func(origin time.Time) *time.Time {
				started := origin.Add(2 * time.Minute)
				return &started
			},
			completeAfter: envelope + time.Minute,
		},
		{
			name:        "start time still absent times out",
			startTime:   func(time.Time) *time.Time { return nil },
			wantTimeout: true,
		},
		{
			name:        "start time not later than the origin times out",
			startTime:   func(origin time.Time) *time.Time { return &origin },
			wantTimeout: true,
		},
		{
			name:        "start time whose envelope has passed times out",
			jobStartAge: 10 * time.Minute,
			startTime: func(origin time.Time) *time.Time {
				started := origin.Add(time.Minute)
				return &started
			},
			wantTimeout: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				begin := time.Now()
				origin := begin.Add(-tt.jobStartAge)
				cs := fake.NewSimpleClientset(&batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: jobName, Namespace: namespace},
				})
				d := NewDeployer(Config{Clientset: cs, Namespace: namespace, Entry: testEntry()})
				d.jobName = jobName
				d.jobStart = origin

				// Stamp the start time after the wait has begun, as the Job
				// controller would, but before the first wait expires.
				stamped := make(chan struct{})
				go func() {
					defer close(stamped)
					time.Sleep(time.Second)
					job, err := cs.BatchV1().Jobs(namespace).Get(t.Context(), jobName, metav1.GetOptions{})
					if err != nil {
						t.Error(err)
						return
					}
					if started := tt.startTime(origin); started != nil {
						job.Status.StartTime = &metav1.Time{Time: *started}
					}
					if _, err := cs.BatchV1().Jobs(namespace).Update(t.Context(), job, metav1.UpdateOptions{}); err != nil {
						t.Error(err)
						return
					}
					if tt.completeAfter == 0 {
						return
					}
					time.Sleep(tt.completeAfter - time.Second)
					job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
					if _, err := cs.BatchV1().Jobs(namespace).Update(t.Context(), job, metav1.UpdateOptions{}); err != nil {
						t.Error(err)
					}
				}()

				err := d.WaitForCompletion(t.Context(), timeout)
				<-stamped
				elapsed := time.Since(begin)

				if tt.wantTimeout {
					if !stderrors.Is(err, aicrerrors.New(aicrerrors.ErrCodeTimeout, "")) {
						t.Fatalf("WaitForCompletion() = %v, want a timeout error", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("WaitForCompletion() = %v, want nil after resuming", err)
				}
				if elapsed <= envelope {
					t.Errorf("wait ended after %v, want it to outlast the creationTimestamp envelope %v", elapsed, envelope)
				}
			})
		})
	}
}

func killedTestPod(status corev1.PodStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "check-pod", Namespace: "aicr-validation",
			Labels: map[string]string{"batch.kubernetes.io/job-name": "check-job"},
		},
		Status: status,
	}
}

func terminatedValidator(exitCode int32, reason string) []corev1.ContainerStatus {
	return []corev1.ContainerStatus{{Name: ValidatorContainerName, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: exitCode, Reason: reason},
	}}}
}

// TestValidatorKilled covers the classification behind issue #4395: only a
// validator container that exited on its own is assumed to have run its own
// teardown.
func TestValidatorKilled(t *testing.T) {
	tests := []struct {
		name string
		pod  *corev1.Pod
		want bool
	}{
		{name: "no pod", pod: nil, want: true},
		{name: "exited non-zero on its own", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(1, "Error")})},
		{name: "handled SIGTERM", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(3, "Error")})},
		{name: "unhandled SIGTERM (143)", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(143, "Error")})},
		{name: "exited zero", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(0, "Completed")})},
		{name: "OOMKilled", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(137, containerReasonOOMKilled)}), want: true},
		{name: "OOMKilled with another exit code", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(1, containerReasonOOMKilled)}), want: true},
		{name: "SIGKILL exit code", pod: killedTestPod(corev1.PodStatus{ContainerStatuses: terminatedValidator(137, "Error")}), want: true},
		{name: "evicted", pod: killedTestPod(corev1.PodStatus{Reason: podReasonEvicted, ContainerStatuses: terminatedValidator(3, "Error")}), want: true},
		{
			name: "disruption target, check exited on its own",
			pod: killedTestPod(corev1.PodStatus{
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
				ContainerStatuses: terminatedValidator(1, "Error"),
			}),
		},
		{
			name: "disruption target, caught SIGTERM",
			pod: killedTestPod(corev1.PodStatus{
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
				ContainerStatuses: terminatedValidator(3, "Error"),
			}),
		},
		{
			name: "disruption target, SIGKILL",
			pod: killedTestPod(corev1.PodStatus{
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
				ContainerStatuses: terminatedValidator(137, "Error"),
			}),
			want: true,
		},
		{
			name: "disruption target, no terminated record",
			pod: killedTestPod(corev1.PodStatus{
				Conditions: []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{
					Name: ValidatorContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				}},
			}),
			want: true,
		},
		{
			name: "disruption target not true",
			pod: killedTestPod(corev1.PodStatus{
				Conditions:        []corev1.PodCondition{{Type: corev1.DisruptionTarget, Status: corev1.ConditionFalse}},
				ContainerStatuses: terminatedValidator(1, "Error"),
			}),
		},
		{
			name: "validator still running (node lost)",
			pod: killedTestPod(corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: ValidatorContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			}}}),
			want: true,
		},
		{
			name: "only a sidecar status",
			pod: killedTestPod(corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "sidecar", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}},
			}}}),
			want: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := validatorKilled(tt.pod); got != tt.want {
				t.Errorf("validatorKilled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestKilledBeforeTeardown checks that only a Failed Job's killed pod counts,
// that the pod is the one ExtractResult read, with no further API call, and
// that a failed lookup is reported rather than read as a killed pod.
func TestKilledBeforeTeardown(t *testing.T) {
	oom := corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminatedValidator(137, containerReasonOOMKilled)}
	exited := corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminatedValidator(1, "Error")}
	tests := []struct {
		name      string
		jobFailed bool
		pod       *corev1.Pod
		observed  *corev1.Pod // lastTerminated
		failFrom  int         // pod Lists from this one on fail; 0 never
		want      bool
		wantErr   bool
	}{
		{name: "completed Job with a killed pod", pod: killedTestPod(oom)},
		{name: "failed Job with an OOMKilled pod", jobFailed: true, pod: killedTestPod(oom), want: true},
		{name: "failed Job whose check exited on its own", jobFailed: true, pod: killedTestPod(exited)},
		{name: "exited pod captured before later Lists fail", jobFailed: true, pod: killedTestPod(exited), failFrom: 2},
		{name: "failed Job with no pod confirmed", jobFailed: true, want: true},
		{name: "pod List fails with nothing observed", jobFailed: true, pod: killedTestPod(exited), failFrom: 1, wantErr: true},
		{name: "pod List fails, observed pod OOMKilled", jobFailed: true, failFrom: 1, observed: killedTestPod(oom), want: true},
		{name: "terminated-pod List fails with nothing observed", jobFailed: true, failFrom: 2, wantErr: true},
		{name: "terminated-pod List fails, observed pod OOMKilled", jobFailed: true, failFrom: 2, observed: killedTestPod(oom), want: true},
		{name: "completed Job whose pod List fails", failFrom: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var objs []runtime.Object
			if tt.pod != nil {
				objs = append(objs, tt.pod)
			}
			//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
			client := fake.NewSimpleClientset(objs...)
			lists := 0
			client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				lists++
				if tt.failFrom > 0 && lists >= tt.failFrom {
					return true, nil, apierrors.NewServiceUnavailable("injected pod List failure")
				}
				return false, nil, nil
			})
			d := &Deployer{
				config: Config{
					Clientset: client, Namespace: "aicr-validation",
					LogReader: func(context.Context, kubernetes.Interface, string, string, string) (string, error) { return "", nil },
				},
				jobName:        "check-job",
				jobFailed:      tt.jobFailed,
				lastTerminated: tt.observed,
			}
			d.ExtractResult(t.Context())
			client.ClearActions()

			got, err := d.KilledBeforeTeardown()
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("KilledBeforeTeardown() = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
			if n := len(client.Actions()); n != 0 {
				t.Errorf("KilledBeforeTeardown made %d API calls, want 0", n)
			}
		})
	}
}

// TestKilledBeforeTeardownUsesLatestExtraction checks that a repeated
// ExtractResult replaces an earlier failed lookup.
func TestKilledBeforeTeardownUsesLatestExtraction(t *testing.T) {
	oom := killedTestPod(corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: terminatedValidator(137, containerReasonOOMKilled)})
	//nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
	client := fake.NewSimpleClientset(oom)
	failing := true
	client.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		if failing {
			return true, nil, apierrors.NewServiceUnavailable("injected pod List failure")
		}
		return false, nil, nil
	})
	d := &Deployer{
		config: Config{
			Clientset: client, Namespace: "aicr-validation",
			LogReader: func(context.Context, kubernetes.Interface, string, string, string) (string, error) { return "", nil },
		},
		jobName:   "check-job",
		jobFailed: true,
	}
	d.ExtractResult(t.Context())
	if _, err := d.KilledBeforeTeardown(); err == nil {
		t.Fatal("KilledBeforeTeardown after a failed lookup returned no error")
	}
	failing = false
	d.ExtractResult(t.Context())
	if got, err := d.KilledBeforeTeardown(); !got || err != nil {
		t.Errorf("KilledBeforeTeardown() = %v, %v; want true, nil", got, err)
	}
}

func TestJobConditionTrue(t *testing.T) {
	tests := []struct {
		name string
		job  *batchv1.Job
		want bool
	}{
		{name: "nil Job"},
		{name: "no conditions", job: &batchv1.Job{}},
		{
			name: "Failed true",
			job:  &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}},
			want: true,
		},
		{
			name: "Failed false",
			job:  &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionFalse}}}},
		},
		{
			name: "Complete true",
			job:  &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := jobConditionTrue(tt.job, batchv1.JobFailed); got != tt.want {
				t.Errorf("jobConditionTrue() = %v, want %v", got, tt.want)
			}
		})
	}
}
