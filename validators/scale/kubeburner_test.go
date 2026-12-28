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

package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/discovery"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

const clusterScopedTemplate = "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: extra\n"

// The runner renders the whole generator configuration from a closed set of
// keys. Everything else — a job type, a namespace, a template reference, an
// indexer — is either decided here or rejected, which is what makes the
// create-only, namespaced-only restriction enforceable rather than advisory.
//
// ASSUMED, NOT SETTLED: whether this restriction is a documented contract
// rule stricter than ADR-033 is open (Q10).
func TestRunnerRestrictions(t *testing.T) {
	tests := []struct {
		name    string
		config  map[string]any
		wantErr string
	}{
		{
			name:    "a delete job",
			config:  jobConfig(map[string]any{"jobType": "delete"}),
			wantErr: "does not render",
		},
		{
			name:    "a patch job",
			config:  jobConfig(map[string]any{"jobType": "patch"}),
			wantErr: "does not render",
		},
		{
			name:    "a job that names its own namespace",
			config:  jobConfig(map[string]any{"namespace": "kube-system"}),
			wantErr: "does not render",
		},
		{
			name:    "a job that iterates per namespace",
			config:  jobConfig(map[string]any{"namespacedIterations": true}),
			wantErr: "does not render",
		},
		{
			name:    "an external indexer",
			config:  map[string]any{"jobs": jobConfig(nil)["jobs"], "indexers": []any{map[string]any{"type": "opensearch"}}},
			wantErr: "does not render",
		},
		{
			name:    "a template given by reference instead of inline",
			config:  objectConfig(map[string]any{"objectTemplate": "pod.yml"}),
			wantErr: "does not render",
		},
		{
			name:    "an object template that creates a cluster-scoped kind",
			config:  runnerConfigMap(clusterScopedTemplate),
			wantErr: "cluster-scoped",
		},
		{
			name: "an object template that names a foreign namespace",
			config: runnerConfigMap(
				"apiVersion: v1\nkind: Pod\nmetadata:\n  name: p\n  namespace: kube-system\n"),
			wantErr: "owns only",
		},
		{
			name:    "an object template that is not literal YAML",
			config:  runnerConfigMap("{{- if .Enabled }}\napiVersion: v1\n"),
			wantErr: "literal",
		},
		{
			name:    "an object template with no kind",
			config:  runnerConfigMap("metadata:\n  name: p\n"),
			wantErr: "no apiVersion or kind",
		},
		{
			name:    "a kind the cluster does not serve",
			config:  runnerConfigMap("apiVersion: v1\nkind: Widget\nmetadata:\n  name: w\n"),
			wantErr: "no kind Widget",
		},
		{
			name:    "no job at all",
			config:  map[string]any{"jobs": []any{}},
			wantErr: "declares no job",
		},
		{
			name:    "a job with no object",
			config:  map[string]any{"jobs": []any{map[string]any{"name": "empty", "objects": []any{}}}},
			wantErr: "declares no object",
		},
		{
			name:    "a job name that is not a DNS label",
			config:  jobConfig(map[string]any{"name": "Create Pods"}),
			wantErr: "not a DNS label",
		},
		{
			name:    "more replicas than one iteration may create",
			config:  objectConfig(map[string]any{"replicas": defaults.ScaleRunnerMaxReplicas + 1}),
			wantErr: "above the limit",
		},
		{
			name:    "more objects in all than the run may create",
			config:  maxedConfig(),
			wantErr: "objects in all",
		},
		{
			name: "a template variable carrying a line break",
			config: objectConfig(map[string]any{
				"inputVars": map[string]any{"name": "p\nhostNetwork: true"},
			}),
			wantErr: "line break",
		},
		{
			name: "a template variable carrying a carriage return",
			config: objectConfig(map[string]any{
				"inputVars": map[string]any{"name": "p\rkind: ClusterRole"},
			}),
			wantErr: "line break",
		},
		{
			name: "a template variable under a non-string key",
			config: objectConfig(map[string]any{
				// yaml.v3 decodes a mapping with any non-string key into
				// map[any]any, which a denylist-shaped check would walk
				// straight past.
				"inputVars": map[string]any{"evil": map[any]any{1: "p\nhostNetwork: true"}},
			}),
			wantErr: "not something this runner can check",
		},
		{
			name: "a line break nested inside a template variable",
			config: objectConfig(map[string]any{
				"inputVars": map[string]any{
					"labels": map[string]any{"team": []any{"ok", "bad\nkind: Node"}},
				},
			}),
			wantErr: "line break",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := baseEntry()
			entry.Runner.Config = tt.config
			run := newTestRun(t, entry, nil)
			_, err := run.renderLoad()
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}

// maxedConfig is one job at the iteration cap creating one object at the
// replica cap: every per-field limit is respected, and their product is not.
func maxedConfig() map[string]any {
	cfg := runnerConfigMap(podTemplate)
	job, _ := cfg["jobs"].([]any)[0].(map[string]any)
	job["iterations"] = defaults.ScaleRunnerMaxIterations
	obj, _ := job["objects"].([]any)[0].(map[string]any)
	obj["replicas"] = defaults.ScaleRunnerMaxReplicas
	return cfg
}

// An ordinary template variable is passed through untouched: the gate above
// refuses line breaks, not variables.
func TestOrdinaryInputVarsAreAccepted(t *testing.T) {
	entry := baseEntry()
	entry.Runner.Config = objectConfig(map[string]any{
		"inputVars": map[string]any{
			"name":   "worker",
			"size":   4,
			"labels": map[string]any{"team": []any{"a", "b"}},
		},
	})
	run := newTestRun(t, entry, nil)
	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}
	if !strings.Contains(plan.config, "inputVars") {
		t.Error("the rendered configuration dropped the template variables")
	}
}

// jobConfig returns the base configuration with overrides merged into its one
// job, so a test names only the key under test.
func jobConfig(overrides map[string]any) map[string]any {
	cfg := runnerConfigMap(podTemplate)
	job, _ := cfg["jobs"].([]any)[0].(map[string]any)
	for k, v := range overrides {
		job[k] = v
	}
	return cfg
}

// objectConfig is jobConfig for the job's one object.
func objectConfig(overrides map[string]any) map[string]any {
	cfg := runnerConfigMap(podTemplate)
	job, _ := cfg["jobs"].([]any)[0].(map[string]any)
	obj, _ := job["objects"].([]any)[0].(map[string]any)
	for k, v := range overrides {
		obj[k] = v
	}
	return cfg
}

// The rendered configuration is what actually reaches the generator, so the
// restrictions are asserted on it and not only on what was rejected.
func TestRenderedConfigurationPinsWhatTheRunnerDecides(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}

	var rendered struct {
		Global struct {
			GC bool `yaml:"gc"`
		} `yaml:"global"`
		MetricsEndpoints []struct {
			Indexer struct {
				Type             string `yaml:"type"`
				MetricsDirectory string `yaml:"metricsDirectory"`
			} `yaml:"indexer"`
			Endpoint string   `yaml:"endpoint"`
			Metrics  []string `yaml:"metrics"`
			Alerts   []string `yaml:"alerts"`
		} `yaml:"metricsEndpoints"`
		Jobs []struct {
			JobType              string            `yaml:"jobType"`
			Namespace            string            `yaml:"namespace"`
			NamespacedIterations bool              `yaml:"namespacedIterations"`
			NamespaceLabels      map[string]string `yaml:"namespaceLabels"`
			Cleanup              bool              `yaml:"cleanup"`
			JobIterations        int               `yaml:"jobIterations"`
			QPS                  int               `yaml:"qps"`
			Burst                int               `yaml:"burst"`
			Objects              []struct {
				ObjectTemplate string `yaml:"objectTemplate"`
				Replicas       int    `yaml:"replicas"`
			} `yaml:"objects"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(plan.config), &rendered); err != nil {
		t.Fatalf("the rendered configuration is not YAML: %v\n%s", err, plan.config)
	}
	if rendered.Global.GC {
		t.Error("global.gc is true: the generator must not delete the load AICR reports an inventory of")
	}
	if len(rendered.MetricsEndpoints) != 1 {
		t.Fatalf("rendered %d metricsEndpoints, want the one local indexer", len(rendered.MetricsEndpoints))
	}
	endpoint := rendered.MetricsEndpoints[0]
	if endpoint.Indexer.Type != "local" {
		t.Errorf("indexer type = %q, want local: the run makes no network call of its own", endpoint.Indexer.Type)
	}
	if endpoint.Indexer.MetricsDirectory != plan.metricsDir {
		t.Errorf("metricsDirectory = %q, want %q, the directory the measurements are read back from",
			endpoint.Indexer.MetricsDirectory, plan.metricsDir)
	}
	// kube-burner scrapes Prometheus for an entry with an endpoint and a
	// metrics or alerts profile; this entry must have none of them.
	if endpoint.Endpoint != "" || len(endpoint.Metrics) > 0 || len(endpoint.Alerts) > 0 {
		t.Errorf("metricsEndpoints[0] = endpoint %q, metrics %v, alerts %v; want none: the run makes no network call of its own",
			endpoint.Endpoint, endpoint.Metrics, endpoint.Alerts)
	}
	if len(rendered.Jobs) != 1 {
		t.Fatalf("rendered %d jobs, want 1", len(rendered.Jobs))
	}
	job := rendered.Jobs[0]
	if job.JobType != "create" {
		t.Errorf("jobType = %q, want create", job.JobType)
	}
	if job.Namespace != run.namespace {
		t.Errorf("namespace = %q, want the owned %q", job.Namespace, run.namespace)
	}
	if job.NamespacedIterations {
		t.Error("namespacedIterations is true: every iteration must land in the one owned namespace")
	}
	if job.Cleanup {
		t.Error("cleanup is true: AICR owns the deletion and the inventory")
	}
	if job.JobIterations != 2 {
		t.Errorf("jobIterations = %d, want the scenario's 2", job.JobIterations)
	}
	if job.QPS != defaults.ScaleRunnerQPS || job.Burst != defaults.ScaleRunnerBurst {
		t.Errorf("qps/burst = %d/%d, want the defaults %d/%d",
			job.QPS, job.Burst, defaults.ScaleRunnerQPS, defaults.ScaleRunnerBurst)
	}
	want := v1.ScaleLoadNamespaceLabels(run.runID, run.token, testScenario)
	for k, v := range want {
		if job.NamespaceLabels[k] != v {
			t.Errorf("namespaceLabels[%s] = %q, want %q", k, job.NamespaceLabels[k], v)
		}
	}
	if len(job.Objects) != 1 || job.Objects[0].ObjectTemplate != "create-pods-0.yaml" {
		t.Errorf("objects = %+v, want one generated template name", job.Objects)
	}
	if plan.templates["create-pods-0.yaml"] != podTemplate {
		t.Errorf("the template written beside the configuration is not the scenario's")
	}
}

// The scenario's load block supplies the rate and iteration defaults, and a
// job's own values win over them.
func TestLoadSettingsSupplyTheDefaults(t *testing.T) {
	entry := baseEntry()
	entry.Load = map[string]any{"qps": 7, "burst": 9, "iterations": 11}
	cfg := runnerConfigMap(podTemplate)
	job, _ := cfg["jobs"].([]any)[0].(map[string]any)
	delete(job, "iterations")
	entry.Runner.Config = cfg
	run := newTestRun(t, entry, nil)

	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}
	for _, want := range []string{"qps: 7", "burst: 9", "jobIterations: 11"} {
		if !strings.Contains(plan.config, want) {
			t.Errorf("the rendered configuration lacks %q:\n%s", want, plan.config)
		}
	}
}

// A load block carrying a key this runner does not read would describe load
// the run does not apply, while the digest still vouched for it.
func TestLoadRejectsAKeyTheRunnerDoesNotRead(t *testing.T) {
	entry := baseEntry()
	entry.Load = map[string]any{"churnPercent": 50}
	run := newTestRun(t, entry, nil)

	_, err := run.renderLoad()
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "does not read")
}

// A scenario carrying its runner configuration by configRef is rendered from
// the content the orchestrator read, which is what the digest binds.
func TestRunnerConfigurationFromConfigRefContent(t *testing.T) {
	entry := baseEntry()
	entry.Runner.Config = nil
	entry.Runner.ConfigRef = "scale/kube-burner.yaml"
	content := "jobs:\n  - name: from-ref\n    iterations: 1\n    objects:\n      - template: |\n" +
		indentBlock(podTemplate, "          ")
	c := newTestContext(t, nil)
	serveKinds(t, c, "v1", map[string]bool{"Pod": true})
	t.Setenv(runIDEnv, testRunID)
	run, err := newScaleRun(c, v1.NewScaleDefinition(entry, content, nil))
	if err != nil {
		t.Fatalf("newScaleRun: %v", err)
	}

	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}
	if !strings.Contains(plan.config, "from-ref") {
		t.Errorf("the rendered configuration does not come from the configRef content:\n%s", plan.config)
	}
}

// A scenario with no runner configuration at all describes no load.
func TestNoRunnerConfigurationIsRejected(t *testing.T) {
	entry := baseEntry()
	entry.Runner.Config = nil
	run := newTestRun(t, entry, nil)

	_, err := run.renderLoad()
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "no runner configuration")
}

// The run creates its load namespace itself, with the ownership labels, so a
// namespace `aicr sweep` can select exists before the first object does.
func TestApplyLoadCreatesTheOwnedNamespaceAndRunsTheGenerator(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}

	var sawConfig, sawTemplate string
	var sawArgs []string
	withFakeGenerator(t, func(_ context.Context, _, dir string, args []string) error {
		sawArgs = args
		config, readErr := os.ReadFile(filepath.Join(dir, "config.yaml"))
		if readErr != nil {
			return readErr
		}
		sawConfig = string(config)
		template, readErr := os.ReadFile(filepath.Join(dir, "create-pods-0.yaml"))
		if readErr != nil {
			return readErr
		}
		sawTemplate = string(template)
		return nil
	})

	if applyErr := run.applyLoad(plan); applyErr != nil {
		t.Fatalf("applyLoad: %v", applyErr)
	}
	ns, err := run.ctx.Clientset.CoreV1().Namespaces().Get(run.ctx.Ctx, run.namespace, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the load namespace was not created: %v", err)
	}
	if ns.Labels[labels.Component] != labels.ValueScaleLoad || ns.Labels[labels.RunID] != testRunID {
		t.Errorf("namespace labels = %v, want the scale load ownership set", ns.Labels)
	}
	if sawConfig != plan.config {
		t.Error("the generator read a different configuration than the one rendered")
	}
	if sawTemplate != podTemplate {
		t.Error("the generator read a different object template than the scenario's")
	}
	if len(sawArgs) == 0 || sawArgs[0] != "init" {
		t.Errorf("args = %v, want an init run", sawArgs)
	}
}

// A name held by a namespace this run does not own is never written into.
func TestApplyLoadRefusesAForeignNamespace(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	foreign := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: v1.ScaleLoadNamespace(testRunID, testScenario, 0)}}
	if _, err := run.ctx.Clientset.CoreV1().Namespaces().Create(
		run.ctx.Ctx, foreign, metav1.CreateOptions{}); err != nil {
		t.Fatalf("setup: %v", err)
	}
	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}
	withFakeGenerator(t, func(context.Context, string, string, []string) error {
		t.Error("the generator ran against a namespace this run does not own")
		return nil
	})

	err = run.applyLoad(plan)
	errorstest.WantError(t, err, errors.ErrCodeConflict, run.namespace)
}

// A generator that fails fails the scenario, and the failure is reported as
// the runner's, not as a verdict about the cluster.
func TestApplyLoadPropagatesAGeneratorFailure(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	plan, err := run.renderLoad()
	if err != nil {
		t.Fatalf("renderLoad: %v", err)
	}
	withFakeGenerator(t, func(context.Context, string, string, []string) error {
		return errors.New(errors.ErrCodeInternal, "the load generator failed: exit status 1")
	})

	err = run.applyLoad(plan)
	errorstest.WantError(t, err, errors.ErrCodeInternal, "load generator failed")
}

// The exec seam runs a real process, so the one thing a fake cannot cover —
// that a non-zero exit is a failure and a zero exit is not — is covered here.
func TestExecLoadGenerator(t *testing.T) {
	tests := []struct {
		name    string
		script  string
		wantErr bool
	}{
		{name: "a generator that succeeds", script: "#!/bin/sh\necho rendering\nexit 0\n"},
		{name: "a generator that fails", script: "#!/bin/sh\necho broken >&2\nexit 1\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, "fake-kube-burner")
			if err := os.WriteFile(binary, []byte(tt.script), 0o700); err != nil { //nolint:gosec // a test fixture that must be executable
				t.Fatalf("setup: %v", err)
			}
			err := execLoadGenerator(t.Context(), binary, dir, []string{"init"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("execLoadGenerator error = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
			}
		})
	}
}

// The generator's measurements are read back from its local indexer output,
// and a quantity it never reported stays missing rather than becoming zero.
func TestReadMeasurements(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	dir := t.TempDir()
	quantiles := `[{"quantileName":"Ready","metricName":"podLatencyQuantilesMeasurement",` +
		`"P50":100,"P95":900,"P99":1200,"max":1500,"avg":400}]`
	if err := os.WriteFile(filepath.Join(dir, "podLatency.json"), []byte(quantiles), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "not-ours.json"), []byte(`{"unrelated":true}`), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	run.readMeasurements(dir, &loadPlan{jobNames: []string{"create-pods"}})

	if got := run.measurements.lookup("Ready.P99"); !got.complete || got.fields["value"] != 1200 {
		t.Errorf("Ready.P99 = %+v, want a complete reading of 1200", got)
	}
	if got := run.measurements.lookup("Ready.P42"); got.complete {
		t.Error("a quantity the generator never reported was read as complete")
	}
}

// A measurement directory that does not exist leaves every runner
// measurement missing, which makes every condition reading one unmet rather
// than vacuously satisfied.
func TestReadMeasurementsSurvivesAMissingDirectory(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	run.readMeasurements(filepath.Join(t.TempDir(), "absent"), &loadPlan{})
	if got := run.measurements.lookup("Ready.P99"); got.complete {
		t.Error("a missing measurement directory produced a complete reading")
	}
}

// The scenario's declared runner measurements become the observed load, and
// one nothing reported is left out rather than recorded as zero.
func TestCollectMeasurementsRecordsOnlyWhatWasReported(t *testing.T) {
	entry := baseEntry()
	entry.Observations = []v1.ScaleObservation{
		{Name: "ready", Kind: v1.ScaleObservationRunnerMeasurement, Measurement: "Ready.P99"},
		{Name: "absent", Kind: v1.ScaleObservationRunnerMeasurement, Measurement: "Absent.P99"},
	}
	entry.Measurements = []v1.ScaleMeasurement{
		{Name: "Ready.P99", Unit: "ms", Source: v1.ScaleMeasurementFromRunner},
		{Name: "Absent.P99", Unit: "ms", Source: v1.ScaleMeasurementFromRunner},
	}
	run := newTestRun(t, entry, nil)
	run.measurements.values = map[string]float64{"Ready.P99": 1200}
	run.measurements.read = true
	set, err := run.startObservers()
	if err != nil {
		t.Fatalf("startObservers: %v", err)
	}
	defer set.stop()

	run.collectMeasurements(&loadPlan{}, set)

	if len(run.result.ObservedLoad) != 1 {
		t.Fatalf("observed load = %+v, want only the reported quantity", run.result.ObservedLoad)
	}
	got := run.result.ObservedLoad[0]
	if got.Name != "Ready.P99" || got.Value != 1200 || got.Unit != "ms" {
		t.Errorf("observed load[0] = %+v, want Ready.P99 1200 ms", got)
	}
}

// Cleanup is best-effort and says honestly what the pod could still see. The
// orchestrator's inventory, not this, is authoritative.
func TestCleanupReportsWhatThePodCouldSee(t *testing.T) {
	tests := []struct {
		name        string
		terminating bool
		want        string
	}{
		{name: "a namespace that is gone", want: ctrf.ScaleCleanupClean},
		{name: "a namespace still terminating", terminating: true, want: ctrf.ScaleCleanupPending},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := newTestRun(t, baseEntry(), nil)
			// The run created its namespace; cleanup deletes nothing it
			// does not own (see TestForeignNamespaceIsNeverDeleted).
			run.owns = true
			if tt.terminating {
				ns := &corev1.Namespace{
					ObjectMeta: metav1.ObjectMeta{Name: run.namespace},
					Status:     corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
				}
				if _, err := run.ctx.Clientset.CoreV1().Namespaces().Create(
					run.ctx.Ctx, ns, metav1.CreateOptions{}); err != nil {
					t.Fatalf("setup: %v", err)
				}
				// A real namespace outlives its delete while it finalizes;
				// the fake removes it at once, so the delete is swallowed.
				fake, ok := run.ctx.Clientset.(*k8sfake.Clientset)
				if !ok {
					t.Fatalf("clientset is %T, want the fake", run.ctx.Clientset)
				}
				fake.PrependReactor("delete", "namespaces",
					func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
			}

			run.cleanup()

			if run.result.Cleanup != tt.want {
				t.Errorf("cleanup = %q, want %q", run.result.Cleanup, tt.want)
			}
		})
	}
}

// indentBlock prefixes every non-empty line of s with indent, so a template
// can be embedded in a YAML literal block.
func indentBlock(s, indent string) string {
	var b strings.Builder
	for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
		b.WriteString(indent + line + "\n")
	}
	return b.String()
}

// withFakeGenerator substitutes the exec seam for the duration of the test.
func withFakeGenerator(t *testing.T, fn func(ctx context.Context, binary, dir string, args []string) error) {
	t.Helper()
	restore := runLoadGenerator
	t.Cleanup(func() { runLoadGenerator = restore })
	runLoadGenerator = fn
}

// TestForeignNamespaceIsNeverDeleted is the acceptance for the one
// irreversible thing this package can do. A namespace whose name this run
// derives but whose labels say it belongs to somebody else must be refused
// AND left standing: refusing the write and then deleting what was refused
// would be worse than either.
func TestForeignNamespaceIsNeverDeleted(t *testing.T) {
	tests := []struct {
		name       string
		nsLabels   map[string]string
		phase      corev1.NamespacePhase
		wantRefuse bool
	}{
		{
			name:       "a namespace with no AICR labels at all",
			nsLabels:   map[string]string{"team": "platform"},
			wantRefuse: true,
		},
		{
			name: "another run's scale load",
			nsLabels: v1.ScaleLoadNamespaceLabels(
				"someone-elses-run", strings.Repeat("b", 32), testScenario),
			wantRefuse: true,
		},
		{
			name: "the component label alone does not confer ownership",
			nsLabels: map[string]string{
				labels.Component: labels.ValueScaleLoad,
			},
			wantRefuse: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := newTestRun(t, baseEntry(), nil)
			existing := &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: run.namespace, Labels: tt.nsLabels},
				Status:     corev1.NamespaceStatus{Phase: tt.phase},
			}
			if _, err := run.ctx.Clientset.CoreV1().Namespaces().Create(
				context.Background(), existing, metav1.CreateOptions{}); err != nil {
				t.Fatalf("seed namespace: %v", err)
			}

			err := run.ensureNamespace()
			if tt.wantRefuse {
				if err == nil {
					t.Fatal("ensureNamespace() = nil, want the foreign namespace refused")
				}
				if run.owns {
					t.Error("the run claims ownership of a namespace it was refused")
				}
			}

			// The deferred cleanup runs even on the refusal path.
			run.cleanup()

			got, getErr := run.ctx.Clientset.CoreV1().Namespaces().Get(
				context.Background(), run.namespace, metav1.GetOptions{})
			if getErr != nil {
				t.Fatalf("the refused namespace was deleted: %v", getErr)
			}
			if got.Labels[labels.GPUTestRun] == run.token {
				t.Error("the run stamped its token onto a namespace it was refused")
			}
		})
	}
}

// TestTerminatingNamespaceIsRefused pins that a namespace on its way out is
// not adopted: nothing can be created in it, so a run that accepted it would
// report an empty load as a real one.
func TestTerminatingNamespaceIsRefused(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	existing := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   run.namespace,
			Labels: v1.ScaleLoadNamespaceLabels(run.runID, strings.Repeat("c", 32), testScenario),
		},
		Status: corev1.NamespaceStatus{Phase: corev1.NamespaceTerminating},
	}
	if _, err := run.ctx.Clientset.CoreV1().Namespaces().Create(
		context.Background(), existing, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed namespace: %v", err)
	}

	if err := run.ensureNamespace(); err == nil {
		t.Fatal("ensureNamespace() = nil, want a terminating namespace refused")
	}
	if run.owns {
		t.Error("the run claims ownership of a terminating namespace")
	}
}

// TestPriorAttemptOfTheSameRunIsAdopted pins the other side: a namespace this
// same run already created is adopted and re-stamped with the current token,
// so the sweeper's selector can still find it.
func TestPriorAttemptOfTheSameRunIsAdopted(t *testing.T) {
	run := newTestRun(t, baseEntry(), nil)
	existing := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   run.namespace,
			Labels: v1.ScaleLoadNamespaceLabels(run.runID, strings.Repeat("d", 32), testScenario),
		},
	}
	if _, err := run.ctx.Clientset.CoreV1().Namespaces().Create(
		context.Background(), existing, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed namespace: %v", err)
	}

	if err := run.ensureNamespace(); err != nil {
		t.Fatalf("ensureNamespace() = %v, want the run's own namespace adopted", err)
	}
	if !run.owns {
		t.Fatal("the run did not take ownership of its own namespace")
	}
	got, err := run.ctx.Clientset.CoreV1().Namespaces().Get(
		context.Background(), run.namespace, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if got.Labels[labels.GPUTestRun] != run.token {
		t.Errorf("token = %q, want this run's %q so the sweeper can select it",
			got.Labels[labels.GPUTestRun], run.token)
	}
}

// TestMultiDocumentTemplateIsRejected is the acceptance for the gate's
// completeness: every object a scenario creates must be checked, so a
// template may declare exactly one.
//
// yaml.Unmarshal decodes the first document of a stream and discards the
// rest WITHOUT an error, so an unchecked second document would otherwise ride
// past every restriction below on the back of an innocuous first one. What
// the generator would then do with those bytes is its business, and that is
// the point: a gate whose answer depends on the pinned generator's parser
// changes silently when the pin moves.
func TestMultiDocumentTemplateIsRejected(t *testing.T) {
	const namespacedFirst = `apiVersion: v1
kind: Pod
metadata:
  name: load
spec:
  containers:
    - name: c
      image: busybox
`
	const clusterScoped = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: escalate
rules:
  - apiGroups: ["*"]
    resources: ["*"]
    verbs: ["*"]
`

	tests := []struct {
		name     string
		template string
	}{
		{"a cluster-scoped second document", namespacedFirst + "---\n" + clusterScoped},
		{"a leading separator and a second document", "---\n" + namespacedFirst + "---\n" + clusterScoped},
		{"a second copy of a permitted kind", namespacedFirst + "---\n" + namespacedFirst},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := newTestRun(t, baseEntry(), nil)
			err := run.checkObject(0, 0, runnerObject{Template: tt.template, Replicas: 1})
			if err == nil {
				t.Fatal("checkObject() = nil, want a multi-document template rejected")
			}
			// The multi-document cause specifically: the first case would
			// also be rejected for being cluster-scoped if only the second
			// document were read, and that is exactly the confusion this
			// test exists to rule out.
			if !strings.Contains(err.Error(), "one YAML document") {
				t.Errorf("error = %v, want it to name the multi-document cause", err)
			}
		})
	}
}

// TestSingleDocumentTemplateStillPasses guards the repair above from being
// over-broad: the ordinary one-object template must still be accepted.
func TestSingleDocumentTemplateStillPasses(t *testing.T) {
	const pod = `apiVersion: v1
kind: Pod
metadata:
  name: load
spec:
  containers:
    - name: c
      image: busybox
`
	run := newTestRun(t, baseEntry(), nil)
	if err := run.checkObject(0, 0, runnerObject{Template: pod, Replicas: 1}); err != nil {
		t.Errorf("checkObject() = %v, want a single-document template accepted", err)
	}
}

// TestBoundedDiscoveryCarriesItsOwnTimeout pins the bound that the discovery
// calls rely on. The methods take no context, so a client without a Timeout
// is an unbounded read against the API server.
func TestBoundedDiscoveryCarriesItsOwnTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		given time.Duration
		want  time.Duration
	}{
		{"an unset timeout is defaulted", 0, defaults.K8sClientRequestTimeout},
		{"a caller's timeout is respected", 3 * time.Second, 3 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			shared := &rest.Config{Host: "https://example.invalid", Timeout: tt.given}
			c := &validators.Context{RESTConfig: shared}

			disco, err := boundedDiscovery(c)
			if err != nil {
				t.Fatalf("boundedDiscovery: %v", err)
			}
			client, ok := disco.(*discovery.DiscoveryClient)
			if !ok {
				t.Fatalf("boundedDiscovery returned %T, want a *discovery.DiscoveryClient", disco)
			}
			if got := client.RESTClient().(*rest.RESTClient).Client.Timeout; got != tt.want {
				t.Errorf("client timeout = %v, want %v", got, tt.want)
			}
			if shared.Timeout != tt.given {
				t.Errorf("the shared REST config was mutated: timeout = %v, want %v", shared.Timeout, tt.given)
			}
		})
	}
}

// A line too long for the relay's buffer must not stop the relay from
// draining its reader. Leaving the pipe unread blocks the generator on its
// next write, so cmd.Wait never returns and the run burns its whole deadline
// before reporting a timeout about a load that was in fact applied.
func TestRelayDrainsAfterALineItCannotRead(t *testing.T) {
	t.Parallel()

	huge := strings.Repeat("x", defaults.ScaleRelayMaxLineBytes+1)
	r, w := io.Pipe()
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(w, "first\n"+huge+"\ntail\n")
		written <- err
		_ = w.Close()
	}()

	done := make(chan struct{})
	go func() {
		defer close(done)
		relayLines(r)
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("relayLines did not return: the reader was left undrained")
	}
	select {
	case err := <-written:
		if err != nil {
			t.Errorf("the writer failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer is still blocked: the reader was left undrained")
	}
}

// kubeBurnerSchemaVersion is the kube-burner release the kubeBurnerSpec mirror
// below was transcribed from. TestRenderedConfigurationDecodesAsKubeBurner
// fails when .settings.yaml pins another, because a release may rename or
// drop a field, and the generator rejects the whole configuration over one
// field it does not know.
const kubeBurnerSchemaVersion = "2.9.0"

// kubeBurnerSpec mirrors the configuration kube-burner v2.9.0 decodes: Spec,
// GlobalConfig, MetricsEndpoint (with go-commons v2.4.0's IndexerConfig),
// Job and Object in its pkg/config/types.go, every field listed under its
// yaml name. Values the renderer never writes are typed any, since only the
// key set is in question for them.
type kubeBurnerSpec struct {
	MetricsEndpoints []struct {
		Indexer struct {
			Type               string `yaml:"type"`
			Servers            any    `yaml:"esServers"`
			Index              any    `yaml:"defaultIndex"`
			InsecureSkipVerify any    `yaml:"insecureSkipVerify"`
			MetricsDirectory   string `yaml:"metricsDirectory"`
			CreateTarball      any    `yaml:"createTarball"`
			TarballName        any    `yaml:"tarballName"`
		} `yaml:"indexer"`
		Metrics       any `yaml:"metrics"`
		Alerts        any `yaml:"alerts"`
		Endpoint      any `yaml:"endpoint"`
		Step          any `yaml:"step"`
		SkipTLSVerify any `yaml:"skipTLSVerify"`
		Token         any `yaml:"token"`
		TokenFile     any `yaml:"tokenFile"`
		Username      any `yaml:"username"`
		Password      any `yaml:"password"`
		Alias         any `yaml:"alias"`
	} `yaml:"metricsEndpoints"`
	Global struct {
		UUID              any              `yaml:"uuid"`
		RUNID             any              `yaml:"runid"`
		Measurements      []map[string]any `yaml:"measurements"`
		RequestTimeout    any              `yaml:"requestTimeout"`
		GC                bool             `yaml:"gc"`
		WaitWhenFinished  any              `yaml:"waitWhenFinished"`
		GCMetrics         bool             `yaml:"gcMetrics"`
		ClusterHealth     any              `yaml:"clusterHealth"`
		Timeout           any              `yaml:"timeout"`
		FunctionTemplates any              `yaml:"functionTemplates"`
		DeletionStrategy  any              `yaml:"deletionStrategy"`
		Hooks             any              `yaml:"hooks"`
	} `yaml:"global"`
	Jobs []struct {
		JobIterations              int               `yaml:"jobIterations"`
		JobIterationDelay          any               `yaml:"jobIterationDelay"`
		JobPause                   any               `yaml:"jobPause"`
		Name                       string            `yaml:"name"`
		Watchers                   any               `yaml:"watchers"`
		JobType                    string            `yaml:"jobType"`
		QPS                        float32           `yaml:"qps"`
		Burst                      int               `yaml:"burst"`
		Namespace                  string            `yaml:"namespace"`
		MaxWaitTimeout             any               `yaml:"maxWaitTimeout"`
		WaitForDeletion            any               `yaml:"waitForDeletion"`
		PodWait                    any               `yaml:"podWait"`
		WaitWhenFinished           bool              `yaml:"waitWhenFinished"`
		Cleanup                    bool              `yaml:"cleanup"`
		NamespacedIterations       bool              `yaml:"namespacedIterations"`
		PreCreateNamespaces        any               `yaml:"preCreateNamespaces"`
		IterationsPerNamespace     any               `yaml:"iterationsPerNamespace"`
		VerifyObjects              any               `yaml:"verifyObjects"`
		ErrorOnVerify              any               `yaml:"errorOnVerify"`
		PreLoadImages              any               `yaml:"preLoadImages"`
		PreLoadPeriod              any               `yaml:"preLoadPeriod"`
		PreLoadNodeLabels          any               `yaml:"preLoadNodeLabels"`
		NamespaceLabels            map[string]string `yaml:"namespaceLabels"`
		NamespaceAnnotations       any               `yaml:"namespaceAnnotations"`
		ChurnConfig                any               `yaml:"churnConfig"`
		SkipIndexing               any               `yaml:"skipIndexing"`
		DefaultMissingKeysWithZero any               `yaml:"defaultMissingKeysWithZero"`
		ExecutionMode              any               `yaml:"executionMode"`
		ObjectDelay                any               `yaml:"objectDelay"`
		ObjectWait                 any               `yaml:"objectWait"`
		MetricsAggregate           any               `yaml:"metricsAggregate"`
		MetricsClosing             any               `yaml:"metricsClosing"`
		GC                         any               `yaml:"gc"`
		Measurements               any               `yaml:"measurements"`
		IncrementalLoad            any               `yaml:"incrementalLoad"`
		Hooks                      any               `yaml:"hooks"`
		Objects                    []struct {
			ObjectTemplate         string         `yaml:"objectTemplate"`
			Replicas               int            `yaml:"replicas"`
			InputVars              map[string]any `yaml:"inputVars"`
			Kind                   any            `yaml:"kind"`
			PatchType              any            `yaml:"patchType"`
			APIVersion             any            `yaml:"apiVersion"`
			LabelSelector          any            `yaml:"labelSelector"`
			Wait                   any            `yaml:"wait"`
			WaitOptions            any            `yaml:"waitOptions"`
			RunOnce                any            `yaml:"runOnce"`
			KubeVirtOp             any            `yaml:"kubeVirtOp"`
			Churn                  any            `yaml:"churn"`
			Group                  any            `yaml:"group"`
			RepeatEveryNIterations any            `yaml:"repeatEveryNIterations"`
		} `yaml:"objects"`
	} `yaml:"jobs"`
}

// The generator decodes its configuration strictly and exits on a field it
// does not know, so a rendered key outside its schema fails the whole run
// before any load is applied. The decode here is the generator's, KnownFields
// included, against kubeBurnerSpec.
func TestRenderedConfigurationDecodesAsKubeBurner(t *testing.T) {
	settingsRaw, err := os.ReadFile(filepath.Join("..", "..", ".settings.yaml"))
	if err != nil {
		t.Fatalf("read .settings.yaml: %v", err)
	}
	var settings struct {
		BuildTools struct {
			KubeBurner string `yaml:"kube_burner"`
		} `yaml:"build_tools"`
	}
	if err := yaml.Unmarshal(settingsRaw, &settings); err != nil {
		t.Fatalf("parse .settings.yaml: %v", err)
	}
	if settings.BuildTools.KubeBurner != kubeBurnerSchemaVersion {
		t.Fatalf("build_tools.kube_burner = %q, but kubeBurnerSpec mirrors kube-burner %s: re-read pkg/config/types.go at the new "+
			"release, update kubeBurnerSpec and kubeBurnerSchemaVersion, and check renderPlan against them",
			settings.BuildTools.KubeBurner, kubeBurnerSchemaVersion)
	}

	tests := []struct {
		name   string
		config map[string]any
	}{
		{"base scenario", nil},
		{"object input vars", objectConfig(map[string]any{"inputVars": map[string]any{"size": 3}})},
		{"job rate overrides", jobConfig(map[string]any{"qps": 7, "burst": 9})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			entry := baseEntry()
			if tt.config != nil {
				entry.Runner.Config = tt.config
			}
			run := newTestRun(t, entry, nil)
			plan, err := run.renderLoad()
			if err != nil {
				t.Fatalf("renderLoad: %v", err)
			}
			dec := yaml.NewDecoder(strings.NewReader(plan.config))
			dec.KnownFields(true)
			var spec kubeBurnerSpec
			if err := dec.Decode(&spec); err != nil {
				t.Fatalf("kube-burner %s would reject the rendered configuration: %v\n%s",
					kubeBurnerSchemaVersion, err, plan.config)
			}
			if len(spec.Jobs) == 0 || len(spec.Jobs[0].Objects) == 0 {
				t.Fatalf("decoded no job objects from\n%s", plan.config)
			}
		})
	}
}
