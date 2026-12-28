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
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// kubeBurnerBinary is the pinned load generator the image ships. The
// Dockerfile verifies its checksum before it is unpacked, and the version and
// digest are pinned in .settings.yaml, so the binary at this path is the one
// the result's runner identity names. A variable only so a test can point at
// a fake; production never reassigns it.
var kubeBurnerBinary = "/usr/local/bin/kube-burner"

// runLoadGenerator runs the load generator. It is the seam a test substitutes
// a fake binary through, because the restrictions this file enforces are
// decided before any process starts and are worth testing without one.
var runLoadGenerator = execLoadGenerator

// AICR renders the load generator's whole configuration. The scenario
// declares the subset below and nothing else reaches the generator, which is
// what makes the create-only, namespaced-only restriction enforceable rather
// than advisory (ADR-033 "do not ship a scenario whose load cannot be
// recovered").
//
// ASSUMED, NOT SETTLED: whether this restriction is a documented contract
// rule stricter than the ADR is open (Q10 of the phase-two plan). It is
// implemented here as one, because a runner that can delete, patch or create
// cluster-scoped objects can leave residue no inventory reconstructs.
type runnerConfig struct {
	// Jobs are the load jobs, run in order.
	Jobs []runnerJob `yaml:"jobs"`
}

// runnerJob is one load job. There is no job type: every job creates. There
// is no namespace either, and no per-iteration namespacing: the run owns one
// namespace, derived from the run and the scenario, and a name the sweeper
// cannot reconstruct is load nothing reclaims.
type runnerJob struct {
	// Name identifies the job in the generator's own output, which is where
	// a runnerMeasurement observation reads its quantiles from.
	Name string `yaml:"name"`

	// Iterations is how many times the job creates its objects. Zero takes
	// the scenario's load.iterations.
	Iterations int `yaml:"iterations,omitempty"`

	// QPS and Burst bound the generator's own request rate. Zero takes the
	// scenario's load.qps and load.burst, then the pkg/defaults values.
	QPS   int `yaml:"qps,omitempty"`
	Burst int `yaml:"burst,omitempty"`

	// Objects are the object templates each iteration creates.
	Objects []runnerObject `yaml:"objects"`
}

// runnerObject is one object template of a load job.
type runnerObject struct {
	// Replicas is how many copies of the template each iteration creates.
	// Zero means one.
	Replicas int `yaml:"replicas,omitempty"`

	// Template is the object itself, inline. A path or URL is deliberately
	// not accepted: the definition digest binds the content a run applied,
	// and a reference would leave the bytes outside what was signed.
	Template string `yaml:"template"`

	// InputVars are the template's own variables.
	InputVars map[string]any `yaml:"inputVars,omitempty"`
}

// loadSettings are the scenario-level load knobs a job inherits when it sets
// none of its own.
type loadSettings struct {
	QPS        int `yaml:"qps,omitempty"`
	Burst      int `yaml:"burst,omitempty"`
	Iterations int `yaml:"iterations,omitempty"`
}

// loadPlan is a rendered, restriction-checked load: the generator's
// configuration, the object templates it reads, and where it writes the
// measurements a runnerMeasurement observation reads back.
type loadPlan struct {
	config     string
	templates  map[string]string
	metricsDir string
	jobNames   []string
}

// newOwnershipToken draws the 128-bit token that makes a load namespace
// visible to `aicr sweep`'s server-side selector.
//
// Errors:
//   - ErrCodeInternal when the system source of randomness fails.
func newOwnershipToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal, "failed to draw the scale load ownership token", err)
	}
	return hex.EncodeToString(b), nil
}

// renderLoad decodes the scenario's runner configuration, checks it against
// every runner restriction, and renders the generator's configuration.
//
// Errors:
//   - ErrCodeInvalidRequest for a configuration that breaks a restriction.
//   - ErrCodeInternal when the cluster's API resources cannot be read, which
//     is what decides whether a kind is namespaced.
func (r *scaleRun) renderLoad() (*loadPlan, error) {
	cfg, err := decodeRunnerConfig(r.def)
	if err != nil {
		return nil, err
	}
	load, err := decodeLoadSettings(r.def.Entry.Load)
	if err != nil {
		return nil, err
	}
	if err := r.checkObjects(cfg); err != nil {
		return nil, err
	}
	return renderPlan(cfg, load, r.namespace, v1.ScaleLoadNamespaceLabels(r.runID, r.token, r.def.Entry.Name))
}

// decodeRunnerConfig reads the scenario's runner configuration, from the
// inline map or from the content of its configRef, whichever it carries.
// Unknown keys are rejected: a key the renderer drops would describe load the
// run does not apply, and the digest would still vouch for it.
//
// Errors:
//   - ErrCodeInvalidRequest when the configuration does not decode, carries
//     an unknown key, or declares no job.
func decodeRunnerConfig(def v1.ScaleDefinition) (*runnerConfig, error) {
	raw := []byte(def.RunnerConfig)
	if len(def.Entry.Runner.Config) > 0 {
		marshaled, err := serializer.MarshalYAMLDeterministic(def.Entry.Runner.Config)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to read runner.config", err)
		}
		raw = marshaled
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"the scenario carries no runner configuration: set runner.config or runner.configRef")
	}
	var cfg runnerConfig
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			"the runner configuration declares something this runner does not render", err)
	}
	if len(cfg.Jobs) == 0 {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "the runner configuration declares no job")
	}
	if len(cfg.Jobs) > defaults.ScaleRunnerMaxJobs {
		return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"the runner configuration declares %d jobs, above the limit of %d",
			len(cfg.Jobs), defaults.ScaleRunnerMaxJobs))
	}
	return &cfg, nil
}

// decodeLoadSettings reads the scenario's load block, which supplies the
// rate and iteration defaults every job inherits.
//
// Errors:
//   - ErrCodeInvalidRequest when the block carries a key or a value shape
//     this runner does not read.
func decodeLoadSettings(load map[string]any) (loadSettings, error) {
	var settings loadSettings
	if len(load) == 0 {
		return settings, nil
	}
	raw, err := serializer.MarshalYAMLDeterministic(load)
	if err != nil {
		return settings, errors.Wrap(errors.ErrCodeInvalidRequest, "failed to read load", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&settings); err != nil {
		return settings, errors.Wrap(errors.ErrCodeInvalidRequest,
			"load declares something this runner does not read", err)
	}
	return settings, nil
}

// templateObject is the part of an object template the restrictions read. The
// rest is the template's own business, but these three must be literal YAML:
// a kind decided at render time is a kind nothing could have checked.
type templateObject struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
}

// checkObjects applies the per-object restrictions: every template must parse,
// name a namespaced kind the cluster serves, and either omit its namespace or
// name the one the run owns.
//
// Errors:
//   - ErrCodeInvalidRequest for a template that breaks one of those.
//   - ErrCodeInternal when the cluster's API resources cannot be read.
func (r *scaleRun) checkObjects(cfg *runnerConfig) error {
	seen := make(map[string]bool, len(cfg.Jobs))
	for i := range cfg.Jobs {
		job := &cfg.Jobs[i]
		if errs := validation.IsDNS1123Label(job.Name); len(errs) > 0 {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"jobs[%d]: name %q is not a DNS label: %s", i, job.Name, strings.Join(errs, "; ")))
		}
		if seen[job.Name] {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("jobs[%d]: duplicate name %q", i, job.Name))
		}
		seen[job.Name] = true
		if len(job.Objects) == 0 {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("jobs[%d]: declares no object", i))
		}
		if len(job.Objects) > defaults.ScaleRunnerMaxObjects {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"jobs[%d]: declares %d objects, above the limit of %d",
				i, len(job.Objects), defaults.ScaleRunnerMaxObjects))
		}
		for j := range job.Objects {
			if err := r.checkObject(i, j, job.Objects[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkInputVars refuses a template variable whose value carries a line
// break.
//
// The gates below this one read the template as it was WRITTEN, before the
// generator substitutes anything into it. A value holding a newline can close
// the scalar it lands in and open sibling keys at that indentation, so the
// object the apiserver finally sees is not the object that was checked: a
// template whose kind is a namespaced Pod could gain a second kind, a
// hostPath, or a cluster-scoped field, none of which this file would ever
// see. Line breaks are the whole mechanism, and no legitimate variable needs
// one, so refusing them keeps what is checked and what is created the same
// document.
//
// Errors:
//   - ErrCodeInvalidRequest when any value, at any depth, contains a line
//     break.
func checkInputVars(where string, vars map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(vars)) {
		if err := checkInputValue(where+".inputVars."+key, vars[key]); err != nil {
			return err
		}
	}
	return nil
}

// checkInputValue is an ALLOWLIST: a type it does not know is refused, not
// skipped. A denylist would be evaded by the shapes it forgot — yaml.v3
// decodes a mapping into map[string]any only when every key is a string, and
// into map[any]any otherwise, so a single non-string key would have carried a
// whole subtree past a switch that recursed into map[string]any alone.
func checkInputValue(where string, value any) error {
	switch v := value.(type) {
	case nil, bool, int, int32, int64, uint, uint32, uint64, float32, float64:
	case string:
		if strings.ContainsAny(v, "\n\r") {
			return errors.New(errors.ErrCodeInvalidRequest,
				where+": a template variable may not contain a line break")
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if err := checkInputValue(where+"."+key, key); err != nil {
				return err
			}
			if err := checkInputValue(where+"."+key, v[key]); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range v {
			if err := checkInputValue(fmt.Sprintf("%s[%d]", where, i), item); err != nil {
				return err
			}
		}
	default:
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: a template variable of type %T is not something this runner can check", where, value))
	}
	return nil
}

func (r *scaleRun) checkObject(jobIndex, objectIndex int, obj runnerObject) error {
	where := fmt.Sprintf("jobs[%d].objects[%d]", jobIndex, objectIndex)
	if obj.Replicas > defaults.ScaleRunnerMaxReplicas {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: replicas %d is above the limit of %d", where, obj.Replicas, defaults.ScaleRunnerMaxReplicas))
	}
	if strings.TrimSpace(obj.Template) == "" {
		return errors.New(errors.ErrCodeInvalidRequest, where+": template is required")
	}
	if err := checkInputVars(where, obj.InputVars); err != nil {
		return err
	}
	// Decoded as a STREAM, not with Unmarshal: yaml.v3's Unmarshal decodes
	// the first document of a multi-document stream and discards the rest
	// without an error, so a template whose first document is an innocuous
	// namespaced Pod would carry an unchecked second document past every
	// gate below. Whether those bytes then reached the apiserver would
	// depend on the pinned generator's own parser — a coupling a security
	// gate must not have, since a generator bump would silently change the
	// answer and nothing here would notice.
	dec := yaml.NewDecoder(strings.NewReader(obj.Template))
	var parsed templateObject
	if err := dec.Decode(&parsed); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			where+": template must be YAML whose apiVersion, kind and metadata are literal", err)
	}
	var extra templateObject
	switch err := dec.Decode(&extra); {
	case err == nil:
		return errors.New(errors.ErrCodeInvalidRequest,
			where+": template carries more than one YAML document; declare one object per template, "+
				"so every object this run creates is checked")
	case !stderrors.Is(err, io.EOF):
		return errors.Wrap(errors.ErrCodeInvalidRequest,
			where+": template must be YAML whose apiVersion, kind and metadata are literal", err)
	}
	apiVersion, kind := strings.TrimSpace(parsed.APIVersion), strings.TrimSpace(parsed.Kind)
	if apiVersion == "" || kind == "" {
		return errors.New(errors.ErrCodeInvalidRequest, where+": template declares no apiVersion or kind")
	}
	if ns := strings.TrimSpace(parsed.Metadata.Namespace); ns != "" && ns != r.namespace {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: template names namespace %q, but this run owns only %q", where, ns, r.namespace))
	}
	// The TRIMMED values go to discovery: a quoted `apiVersion: " v1"` asks
	// the apiserver for a group it has no name for, which comes back as a
	// client error rather than a 404 and would be reported as an AICR fault
	// for what is a defect in the scenario.
	namespaced, err := r.kindIsNamespaced(apiVersion, kind)
	if err != nil {
		return err
	}
	if !namespaced {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s: %s/%s is cluster-scoped; a scale scenario creates namespaced objects only, so deleting the "+
				"run's namespace reclaims everything it made", where, apiVersion, kind))
	}
	return nil
}

// kindIsNamespaced asks the cluster whether the kind is namespaced. The
// answer comes from discovery rather than a built-in list on purpose: a CRD
// the recipe installs is exactly the kind a scenario reaches for, and a list
// compiled into this image could not know about it.
//
// Errors:
//   - ErrCodeInvalidRequest when the cluster serves no such kind.
//   - ErrCodeInternal when discovery fails.
func (r *scaleRun) kindIsNamespaced(apiVersion, kind string) (bool, error) {
	disco, err := boundedDiscovery(r.ctx)
	if err != nil {
		return false, err
	}
	list, err := disco.ServerResourcesForGroupVersion(apiVersion)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return false, errors.Wrap(errors.ErrCodeInvalidRequest,
				"the cluster serves no apiVersion "+apiVersion, err)
		}
		return false, errors.Wrap(errors.ErrCodeInternal,
			"failed to read the API resources of "+apiVersion, err)
	}
	for _, res := range list.APIResources {
		// A subresource ("pods/log") is never what a template names.
		if res.Kind == kind && !strings.Contains(res.Name, "/") {
			return res.Namespaced, nil
		}
	}
	return false, errors.New(errors.ErrCodeInvalidRequest,
		"the cluster serves no kind "+kind+" in "+apiVersion)
}

// renderPlan renders the generator's configuration from the checked scenario.
// Everything the restrictions decide is written here, not taken from the
// scenario: the namespace, the ownership labels, the create-only job type,
// and a local indexer with no external endpoint, so the run makes no network
// call of its own.
//
// The layout is kube-burner v2's, which reads its indexer from a top-level
// metricsEndpoints entry and rejects any field it does not know, including
// v1's global.indexerConfig. An entry with no endpoint, metrics or alerts
// only creates the indexer: kube-burner contacts Prometheus for an entry
// carrying an endpoint and a metrics or alerts profile, and never otherwise.
func renderPlan(cfg *runnerConfig, load loadSettings, namespace string, nsLabels map[string]string) (*loadPlan, error) {
	const metricsDir = "collected-metrics"
	plan := &loadPlan{templates: map[string]string{}, metricsDir: metricsDir}
	rendered := map[string]any{
		"global": map[string]any{
			// AICR deletes the load itself and reports an inventory of what
			// remains, so the generator must not delete anything: a sweep it
			// performed would make "confirmed clean" mean "nothing looked".
			"gc":        false,
			"gcMetrics": false,
			"measurements": []any{
				map[string]any{"name": "podLatency"},
			},
		},
		"metricsEndpoints": []any{
			map[string]any{
				"indexer": map[string]any{
					"type":             "local",
					"metricsDirectory": metricsDir,
				},
			},
		},
	}
	jobs := make([]any, 0, len(cfg.Jobs))
	total := 0
	for i := range cfg.Jobs {
		job := &cfg.Jobs[i]
		iterations := firstPositive(job.Iterations, load.Iterations, 1)
		if iterations > defaults.ScaleRunnerMaxIterations {
			return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"jobs[%d]: %d iterations is above the limit of %d",
				i, iterations, defaults.ScaleRunnerMaxIterations))
		}
		objects := make([]any, 0, len(job.Objects))
		for j, obj := range job.Objects {
			replicas := firstPositive(obj.Replicas, 1)
			// The per-field caps multiply, so each on its own leaves the
			// product unbounded for any practical purpose. Accumulated
			// across jobs because the generator runs them all.
			total += iterations * replicas
			if total > defaults.ScaleRunnerMaxTotalObjects {
				return nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"this scenario creates more than %d objects in all, which is above the limit of %d",
					total, defaults.ScaleRunnerMaxTotalObjects))
			}
			name := fmt.Sprintf("%s-%d.yaml", job.Name, j)
			plan.templates[name] = obj.Template
			entry := map[string]any{
				"objectTemplate": name,
				"replicas":       replicas,
			}
			if len(obj.InputVars) > 0 {
				entry["inputVars"] = obj.InputVars
			}
			objects = append(objects, entry)
		}
		jobs = append(jobs, map[string]any{
			"name":                 job.Name,
			"jobType":              "create",
			"jobIterations":        iterations,
			"qps":                  firstPositive(job.QPS, load.QPS, defaults.ScaleRunnerQPS),
			"burst":                firstPositive(job.Burst, load.Burst, defaults.ScaleRunnerBurst),
			"namespace":            namespace,
			"namespacedIterations": false,
			"namespaceLabels":      nsLabels,
			"cleanup":              false,
			"waitWhenFinished":     true,
			"objects":              objects,
		})
		plan.jobNames = append(plan.jobNames, job.Name)
	}
	rendered["jobs"] = jobs
	raw, err := serializer.MarshalYAMLDeterministic(rendered)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to render the load generator configuration", err)
	}
	plan.config = string(raw)
	return plan, nil
}

// firstPositive returns the first positive value, or zero when none is.
func firstPositive(values ...int) int {
	for _, v := range values {
		if v > 0 {
			return v
		}
	}
	return 0
}

// applyLoad creates the owned namespace and runs the generator against the
// rendered plan.
//
// Errors:
//   - ErrCodeInternal when the namespace cannot be created or the generator
//     fails.
//   - ErrCodeTimeout when the scenario's deadline expires first.
func (r *scaleRun) applyLoad(plan *loadPlan) error {
	if err := r.ensureNamespace(); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "aicr-scale-")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to create the load generator working directory", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			slog.Warn("failed to remove the load generator working directory", "dir", dir, "error", removeErr)
		}
	}()
	if err := writePlan(dir, plan); err != nil {
		return err
	}
	args := []string{"init", "--config", "config.yaml", "--uuid", r.token, "--log-level", "info"}
	if err := runLoadGenerator(r.ctx.Ctx, kubeBurnerBinary, dir, args); err != nil {
		return err
	}
	r.readMeasurements(filepath.Join(dir, plan.metricsDir), plan)
	return nil
}

// writePlan writes the rendered configuration and every object template into
// dir. Template names are generated, never taken from the scenario, so none
// can escape the directory.
//
// Errors:
//   - ErrCodeInternal when a file cannot be written.
func writePlan(dir string, plan *loadPlan) error {
	files := map[string]string{"config.yaml": plan.config}
	for name, content := range plan.templates {
		files[name] = content
	}
	for _, name := range sortedKeys(files) {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(files[name]), 0o600); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to write "+name, err)
		}
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ensureNamespace creates the run's load namespace with its ownership labels.
// It is created here rather than left to the generator so the labels exist
// before the first object does: a namespace the sweeper cannot select is a
// namespace an interrupted run leaks.
//
// Errors:
//   - ErrCodeConflict when the name is held by a namespace this run does not
//     own, which nothing here may write into.
//   - ErrCodeInternal when the create or the read fails.
func (r *scaleRun) ensureNamespace() error {
	ctx, cancel := r.ctx.Timeout(defaults.K8sClientRequestTimeout)
	defer cancel()
	nsLabels := v1.ScaleLoadNamespaceLabels(r.runID, r.token, r.def.Entry.Name)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: r.namespace, Labels: nsLabels}}
	_, err := r.ctx.Clientset.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
	if err == nil {
		r.owns = true
		r.result.Cleanup = ctrf.ScaleCleanupPending
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return clusterErr(ctx, "failed to create the scale load namespace "+r.namespace, err)
	}
	existing, getErr := r.ctx.Clientset.CoreV1().Namespaces().Get(ctx, r.namespace, metav1.GetOptions{})
	if getErr != nil {
		return clusterErr(ctx, "the scale load namespace "+r.namespace+" exists and could not be read", getErr)
	}
	// Every label this run would have set must match, not the component
	// alone: a namespace left by a different run, or by a different check of
	// this one, is not this run's to write into or to delete. The token is
	// excluded because it is drawn fresh each time; it is adopted below so
	// the sweeper's selector finds what this run leaves behind.
	if !adoptable(existing, nsLabels) {
		return errors.New(errors.ErrCodeConflict,
			"namespace "+r.namespace+" exists and is not this run's scale load")
	}
	if existing.Status.Phase == corev1.NamespaceTerminating {
		return errors.New(errors.ErrCodeConflict,
			"the scale load namespace "+r.namespace+" is terminating; nothing can be created in it")
	}
	if err := r.adoptNamespace(ctx, existing, nsLabels); err != nil {
		return err
	}
	r.owns = true
	r.result.Cleanup = ctrf.ScaleCleanupPending
	return nil
}

// clusterErr wraps a failed cluster read. A read that failed because its
// context was already dead did not establish anything about the cluster, so
// it is classified as the timeout or cancellation it is rather than as a
// fault in AICR or in the cluster.
func clusterErr(ctx context.Context, msg string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, msg)
	}
	return errors.Wrap(errors.ErrCodeInternal, msg, err)
}

// boundedDiscovery returns a discovery client whose requests actually time
// out.
//
// The discovery methods take no context, so wrapping a call in one bounds
// nothing: the timer fires into a context nobody is watching, and a check of
// ctx.Err() afterwards can only reclassify a call that already returned. The
// bound has to be on the client, as pkg/k8s/client/dynamic.go does it. The
// validator's shared typed client is built without a Timeout, so this builds
// a separate client from a COPY of the REST config rather than mutating the
// one every other check shares.
//
// Errors:
//   - ErrCodeInternal when the client cannot be built.
func boundedDiscovery(c *validators.Context) (discovery.DiscoveryInterface, error) {
	if c.RESTConfig == nil {
		// Only a fake context reaches this: LoadContext always sets the
		// REST config beside the clientset. The clientset's own discovery
		// is what a fake test server answers with, and it issues no
		// request that could hang.
		return c.Clientset.Discovery(), nil
	}
	cfg := rest.CopyConfig(c.RESTConfig)
	if cfg.Timeout == 0 {
		cfg.Timeout = defaults.K8sClientRequestTimeout
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to build a bounded discovery client", err)
	}
	return disco, nil
}

// adoptable reports whether an existing namespace is one THIS run may write
// into: every label ScaleLoadNamespaceLabels would have set must already
// match, except the ownership token, which is drawn fresh per run.
//
// The component label alone is not enough. It says only "some scale load",
// which a different run, or a different check of this run, also satisfies —
// and the caller goes on to delete what it accepts here.
func adoptable(existing *corev1.Namespace, want map[string]string) bool {
	for key, value := range want {
		if key == labels.GPUTestRun {
			continue
		}
		if existing.Labels[key] != value {
			return false
		}
	}
	return true
}

// adoptNamespace stamps this run's ownership token onto a namespace a prior
// attempt of the same run left behind, so the sweeper's server-side selector
// finds it. Without this the namespace carries the earlier attempt's token,
// which no selector this run can build will match.
//
// Errors:
//   - ErrCodeInternal when the update fails.
func (r *scaleRun) adoptNamespace(ctx context.Context, existing *corev1.Namespace, want map[string]string) error {
	if existing.Labels[labels.GPUTestRun] == r.token {
		return nil
	}
	updated := existing.DeepCopy()
	if updated.Labels == nil {
		updated.Labels = make(map[string]string, len(want))
	}
	maps.Copy(updated.Labels, want)
	if _, err := r.ctx.Clientset.CoreV1().Namespaces().Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return errors.Wrap(errors.ErrCodeInternal,
			"failed to stamp this run's ownership token onto the scale load namespace "+r.namespace, err)
	}
	return nil
}

// execLoadGenerator runs the pinned binary in dir and relays its output to
// the check's own log stream, line by line.
//
// The relay goes through slog rather than straight to stdout. Both land in
// the same pod log the orchestrator reads, so the separation is not
// positional: what keeps a generator line from being read as a scale
// sentinel is that slog's handler quotes it, so it can never begin with the
// sentinel prefix at the start of a line, and that the record is selected by
// nonce. A change to a raw passthrough relay would remove the first of those
// without looking like it had.
//
// Errors:
//   - ErrCodeTimeout when ctx ends first.
//   - ErrCodeInternal when the binary cannot start or exits non-zero.
func execLoadGenerator(ctx context.Context, binary, dir string, args []string) error {
	cmd := exec.CommandContext(ctx, binary, args...) //nolint:gosec // binary is a fixed in-image path, args are rendered here
	cmd.Dir = dir
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to capture the load generator's output", err)
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to start the load generator", err)
	}
	relayLines(pipe)
	if err := cmd.Wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.WrapCtxErr(ctxErr, errors.ErrCodeTimeout, "the load generator did not finish in time")
		}
		// A non-zero exit is commonly a scenario defect the gates above
		// cannot catch: a template that parses as YAML but fails Go-template
		// rendering, or an inputVars key the template does not expect. The
		// exit code is logged so the record's reader can tell the two apart;
		// kube-burner does not partition its codes by cause, so this does
		// not try to.
		var exitErr *exec.ExitError
		if stderrors.As(err, &exitErr) {
			slog.Error("the load generator exited non-zero",
				"code", exitErr.ExitCode(),
				"hint", "a template that renders badly, or an inputVars key the template does not read")
		}
		return errors.Wrap(errors.ErrCodeInternal, "the load generator failed", err)
	}
	return nil
}

// relayLines logs each line of r, bounded per line so a generator that emits
// one enormous line cannot grow this process's memory without limit.
//
// It drains the rest of r when it stops relaying. Returning on a scanner
// error would leave the pipe unread, and a generator that then fills the
// pipe buffer blocks on write forever: cmd.Wait never returns, and the run
// burns its whole deadline before reporting a timeout about a load that was
// in fact applied.
func relayLines(r io.Reader) {
	scanner := bufio.NewScanner(r)
	// The cap must exceed the initial buffer, or bufio compares an
	// already-larger buffer against it and the effective limit is the
	// initial size instead.
	scanner.Buffer(make([]byte, 0, 4*1024), defaults.ScaleRelayMaxLineBytes)
	for scanner.Scan() {
		slog.Info("kube-burner", "line", scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		slog.Warn("stopped relaying the load generator's output", "error", err)
		if _, drainErr := io.Copy(io.Discard, r); drainErr != nil {
			slog.Warn("failed to drain the load generator's output", "error", drainErr)
		}
	}
}
