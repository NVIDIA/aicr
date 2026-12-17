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

package v1

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/validator/labels"
)

// ScaleScenarioEnv names the scale scenario a Job runs. One scenario is one
// Job, and the Job's argument names the runner, not the scenario, so without
// this the container would know how to apply load but not which load. The
// scale validator image reads the same constant.
const ScaleScenarioEnv = "AICR_SCALE_SCENARIO"

// scaleJobNameSuffixLen is what generateJobName appends to "aicr-<name>": a
// hyphen and eight hex characters. ScaleJobNameProblem subtracts it from the
// DNS label limit rather than guessing, so the two cannot drift.
const scaleJobNameSuffixLen = len("-") + 8

// ScaleJobOptions is everything a scale Job needs that the scenario itself
// does not say. It is a struct rather than a parameter list because
// BuildScaleJobPlan is the external controller's entry point, and a
// positional list of eight strings is where a caller silently swaps two.
type ScaleJobOptions struct {
	// Image is the runner image, already through catalog.ResolveImage and
	// any registry override. BuildScaleJobPlan does not resolve it: which
	// image carries a runner is a property of the build (ScaleRunnerFor),
	// and resolution needs the version and commit the caller holds.
	Image string

	// RunID, Namespace and ServiceAccount place the Job.
	RunID          string
	Namespace      string
	ServiceAccount string

	// Version and Commit are the caller's own build identity, forwarded so
	// the container resolves images it references the way the caller does.
	Version string
	Commit  string

	// ImagePullSecrets are added to the pod spec and forwarded to the load
	// the runner creates.
	ImagePullSecrets []string

	// RunnerNodeSelector constrains where the runner pod itself may run, as
	// a REQUIRED node affinity. It never reaches the generated load: a
	// scenario that confined its own load to one node would be measuring the
	// node, not the cluster.
	RunnerNodeSelector map[string]string

	// ImageRegistryOverride and ImageTagOverride are forwarded to the
	// container, as they are for every other phase.
	ImageRegistryOverride string
	ImageTagOverride      string
}

// ScaleJobEntry returns the synthetic catalog entry that carries one scale
// scenario through the Job machinery: the deployer, the result capture and
// the timeout arithmetic all key off a ValidatorEntry, and a scale scenario
// is not one.
//
// Args holds the runner type, so ValidatorEntry.Check() reports the runner
// rather than the scenario. That is deliberate: Check() names the code that
// produced a verdict, and for scale that is the runner, while the scenario
// name is the entry's Name and travels in ScaleScenarioEnv.
func ScaleJobEntry(e ScaleEntry, image string) ValidatorEntry {
	return ValidatorEntry{
		Name:        e.Name,
		Phase:       string(PhaseScale),
		Description: e.Description,
		Image:       image,
		Timeout:     e.Timeout,
		Args:        []string{e.Runner.Type},
	}
}

// ScaleJobNameProblem reports why check cannot name a validator Job, and "" when
// it can.
//
// A scale check name is an RFC 1123 subdomain of up to
// defaults.ScaleMaxNameLength characters, while a Job name is a single DNS
// label of at most 63. Most names satisfy both; a long one, or one with a dot,
// does not. generateJobName panics on such a name, so the preflight asks this
// first and rejects the scenario offline — a panic in the middle of a phase
// would take the whole run, including the scenarios that had already reported.
func ScaleJobNameProblem(check string) string {
	room := validation.DNS1123LabelMaxLength - len("aicr-") - scaleJobNameSuffixLen
	switch {
	case len(check) > room:
		return fmt.Sprintf(
			"name is %d characters, and a scale check's name must fit in %d so its Job name stays within the %d-character "+
				"limit Kubernetes puts on a name", len(check), room, validation.DNS1123LabelMaxLength)
	case !dns1123LabelRegex.MatchString(check):
		return "name must be a single lowercase DNS-1123 label (no dots) to name the Job that runs it"
	}
	return ""
}

// BuildScaleJobPlan returns the Job plan for one scale scenario. External
// controllers that plan the scale phase themselves call it in place of
// BuildJobPlan, which plans no scale Job.
//
// It differs from BuildJobPlan in four ways, each of which is a property of
// the phase rather than a convenience:
//
//   - No snapshot volume, mount or path. The phase runs snapshot-free
//     (https://github.com/NVIDIA/aicr/issues/3253), and AICR_SNAPSHOT_PATH is
//     set to the empty string, which validators.LoadContext reads as the
//     declared no-snapshot mode rather than as a missing file.
//   - No AICR_NODE_SELECTOR or AICR_TOLERATIONS. A scale run rejects the
//     validator node selector outright; tolerations it cannot reject, because
//     Validator.New defaults them to tolerate-all and a non-empty value
//     therefore does not say the caller set one, so they are dropped here.
//     Neither must reach the generated load.
//   - opts.RunnerNodeSelector becomes a REQUIRED node affinity on the runner
//     pod, replacing the prefer-CPU default. It is a placement constraint on
//     the orchestrator pod alone.
//   - The pod carries no tolerations. A disruptive runner must not land on a
//     tainted node by accident; a Pending Job on a fully tainted cluster is
//     the honest failure.
//
// Errors:
//   - ErrCodeInvalidRequest when the entry is not well formed, its name
//     cannot name a Job (ScaleJobNameProblem), a required option is unset
//     (Image, Namespace, ServiceAccount, RunID), or RunnerNodeSelector
//     carries a key or value Kubernetes would reject.
func BuildScaleJobPlan(e ScaleEntry, opts ScaleJobOptions) (JobPlan, error) {
	if err := e.Validate(); err != nil {
		return JobPlan{}, err
	}
	if problem := ScaleJobNameProblem(e.Name); problem != "" {
		return JobPlan{}, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("scale check %q: %s", e.Name, problem))
	}
	// Each of these decides something about a pod that patches real
	// workloads, and each has a harmful default rather than an obvious one:
	// an unset service account runs the runner as the namespace's `default`
	// identity, and an unset run ID names no load namespace the orchestrator
	// or `aicr sweep` can reclaim afterwards. An external controller is the
	// documented caller, so none of them may be left to a zero value.
	for _, required := range []struct{ what, value string }{
		{"runner image: the caller resolves the runner's image before planning its Job", opts.Image},
		{"namespace to run in", opts.Namespace},
		{"service account: an unset one runs the runner under the namespace's default identity", opts.ServiceAccount},
		{"run ID: it names the load namespaces the run creates, and is how they are reclaimed", opts.RunID},
	} {
		if strings.TrimSpace(required.value) == "" {
			return JobPlan{}, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("scale check %q: no %s", e.Name, required.what))
		}
	}
	affinity, err := scaleRunnerAffinity(e.Name, opts.RunnerNodeSelector)
	if err != nil {
		return JobPlan{}, err
	}

	entry := ScaleJobEntry(e, opts.Image)
	timeout := entry.Timeout
	if timeout == 0 {
		timeout = defaults.ValidatorDefaultTimeout
	}
	resources, err := buildResources(entry)
	if err != nil {
		return JobPlan{}, err
	}

	return JobPlan{
		ValidatorName:    entry.Name,
		Phase:            entry.Phase,
		JobName:          generateJobName(entry.Name),
		Namespace:        opts.Namespace,
		Image:            entry.Image,
		ImageTagOverride: opts.ImageTagOverride,
		Args:             entry.Args,
		Env:              buildScaleEnv(e, opts, timeout),
		Volumes:          buildScaleVolumes(opts.RunID),
		VolumeMounts:     buildScaleVolumeMounts(),
		Resources:        resources,
		CheckTimeout:     int64(timeout.Seconds()),
		JobDeadline:      int64(JobDeadlineFor(timeout).Seconds()),
		ServiceAccount:   opts.ServiceAccount,
		ImagePullSecrets: opts.ImagePullSecrets,
		Labels: map[string]string{
			labels.Name:      labels.ValueAICR,
			labels.Component: labels.ValueValidation,
			labels.ManagedBy: labels.ValueAICR,
			labels.JobType:   labels.ValueValidation,
			labels.RunID:     opts.RunID,
			labels.Validator: entry.Name,
			labels.Phase:     entry.Phase,
		},
		Affinity: affinity,
	}, nil
}

// ScaleRunnerNodeSelectorProblem reports why selector cannot constrain the
// scale runner pod, and "" when it can.
//
// The preflight asks this before anything cluster-side, because
// BuildScaleJobPlan rejects an unusable selector at the moment it plans a
// Job -- which is after the namespace, the RBAC and the ConfigMap exist, and
// after an operator has been shown a plan block saying the run will proceed.
func ScaleRunnerNodeSelectorProblem(selector map[string]string) string {
	var problems []string
	for _, key := range slices.Sorted(maps.Keys(selector)) {
		if errs := validation.IsQualifiedName(key); len(errs) > 0 {
			problems = append(problems, fmt.Sprintf("key %q is not a valid label key: %s", key, strings.Join(errs, "; ")))
		}
		if errs := validation.IsValidLabelValue(selector[key]); len(errs) > 0 {
			problems = append(problems,
				fmt.Sprintf("value for %q is not a valid label value: %s", key, strings.Join(errs, "; ")))
		}
	}
	if len(problems) == 0 {
		return ""
	}
	return "the scale runner node selector is not usable: " + strings.Join(problems, "; ")
}

// scaleRunnerAffinity returns the runner pod's affinity: a required node
// affinity over selector, or the prefer-CPU default when none is given.
//
// The term is required, not preferred, because the selector exists to keep a
// disruptive runner off the nodes under test. A preference that the scheduler
// declined would place it there silently, which is the one outcome the
// selector was set to prevent.
func scaleRunnerAffinity(check string, selector map[string]string) (*corev1.Affinity, error) {
	if len(selector) == 0 {
		return preferCPUNodeAffinity(), nil
	}
	if problem := ScaleRunnerNodeSelectorProblem(selector); problem != "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("scale check %q: %s", check, problem))
	}
	requirements := make([]corev1.NodeSelectorRequirement, 0, len(selector))
	for _, key := range slices.Sorted(maps.Keys(selector)) {
		requirements = append(requirements, corev1.NodeSelectorRequirement{
			Key:      key,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{selector[key]},
		})
	}
	return &corev1.Affinity{
		NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: requirements}},
			},
		},
	}, nil
}

// buildScaleEnv is buildEnv for a scale Job. It is written out rather than
// derived from buildEnv so that the two absences below are visible here
// instead of being a filter applied somewhere else.
func buildScaleEnv(e ScaleEntry, opts ScaleJobOptions, timeout time.Duration) []corev1.EnvVar {
	env := []corev1.EnvVar{
		// Explicitly empty: the declared no-snapshot mode. Leaving the
		// variable out instead would make LoadContext fall back to the
		// mounted path and fail on a file no scale Job mounts.
		{Name: SnapshotPathEnv, Value: ""},
		{Name: "AICR_VALIDATION_PATH", Value: "/data/validation/validation.yaml"},
		{Name: "AICR_VALIDATOR_NAME", Value: e.Name},
		{Name: "AICR_VALIDATOR_PHASE", Value: string(PhaseScale)},
		{Name: ScaleScenarioEnv, Value: e.Name},
		{Name: "AICR_RUN_ID", Value: opts.RunID},
		{
			Name: "AICR_NAMESPACE",
			ValueFrom: &corev1.EnvVarSource{
				FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"},
			},
		},
		{Name: "AICR_CHECK_TIMEOUT", Value: timeout.String()},
	}
	if names := nonEmptyNames(opts.ImagePullSecrets); len(names) > 0 {
		env = append(env, corev1.EnvVar{Name: ImagePullSecretsEnv, Value: strings.Join(names, ",")})
	}
	if opts.Version != "" {
		env = append(env, corev1.EnvVar{Name: "AICR_CLI_VERSION", Value: opts.Version})
	}
	if opts.Commit != "" {
		env = append(env, corev1.EnvVar{Name: "AICR_CLI_COMMIT", Value: opts.Commit})
	}
	if opts.ImageRegistryOverride != "" {
		env = append(env, corev1.EnvVar{Name: "AICR_VALIDATOR_IMAGE_REGISTRY", Value: opts.ImageRegistryOverride})
	}
	if opts.ImageTagOverride != "" {
		env = append(env, corev1.EnvVar{Name: "AICR_VALIDATOR_IMAGE_TAG", Value: opts.ImageTagOverride})
	}
	return env
}

// buildScaleVolumes is buildVolumes without the snapshot ConfigMap, which a
// scale run never writes.
func buildScaleVolumes(runID string) []corev1.Volume {
	return []corev1.Volume{{
		Name: validationVolumeName,
		VolumeSource: corev1.VolumeSource{
			ConfigMap: &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{
					Name: defaults.ValidationConfigMapPrefix + runID,
				},
			},
		},
	}}
}

// buildScaleVolumeMounts is buildVolumeMounts without the snapshot mount.
func buildScaleVolumeMounts() []corev1.VolumeMount {
	return []corev1.VolumeMount{{Name: validationVolumeName, MountPath: "/data/validation", ReadOnly: true}}
}
