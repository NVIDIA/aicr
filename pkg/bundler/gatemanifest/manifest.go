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

// Package gatemanifest synthesizes the Kubernetes manifests for a component
// readiness gate Job (ServiceAccount, RBAC, ConfigMap, Job). Kept separate
// from pkg/bundler so deployer golden tests can import it without an import
// cycle through the bundler's deployer wiring.
package gatemanifest

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/chainsaw"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// Scheduling is the bundle's system-node placement, used for a gate whose
// component declares no scheduling paths.
type Scheduling struct {
	NodeSelector map[string]string
	Tolerations  []corev1.Toleration
}

// Placement is a validated gate pod placement built by NewPlacement or
// FromValues. The zero value renders no placement fields.
type Placement struct {
	nodeSelector placementField
	tolerations  placementField
}

type placementField struct {
	literal  string
	path     string
	setup    string
	variable string
}

// APIRead names resources of one API group that a readiness gate reads. Each
// renders as one get, list and watch rule on the gate's ClusterRole.
type APIRead struct {
	Group     string
	Resources []string
}

// baseReads are the rules every gate's ClusterRole carries, before the reads
// its component declares.
var baseReads = []APIRead{
	{Group: "", Resources: []string{"pods", "nodes", "namespaces", "services", "configmaps", "events"}},
	{Group: "apps", Resources: []string{"deployments", "daemonsets", "statefulsets", "replicasets"}},
	{Group: "batch", Resources: []string{"jobs", "cronjobs"}},
	{Group: "nvidia.com", Resources: []string{"*"}},
	{Group: "operators.coreos.com", Resources: []string{"clusterserviceversions"}},
	{Group: "apiextensions.k8s.io", Resources: []string{"customresourcedefinitions"}},
}

// podSpecIndent is the column of the gate Job's pod spec fields.
const podSpecIndent = 6

const revisionWidth = 12

// NewPlacement validates sched and renders it for the gate Job's pod spec.
// Keyless tolerations are dropped after validation: an empty key matches every
// taint, including the node lifecycle controller's not-ready, unreachable and
// unschedulable taints, so a gate carrying one could bind to an unhealthy or
// cordoned node and would lose the default eviction from unreachable nodes.
func NewPlacement(sched Scheduling) (Placement, error) {
	if err := sched.validate(); err != nil {
		return Placement{}, err
	}
	var keyed []corev1.Toleration
	for _, t := range sched.Tolerations {
		if t.Key != "" {
			keyed = append(keyed, t)
		}
	}
	var p Placement
	var err error
	if len(sched.NodeSelector) > 0 {
		if p.nodeSelector.literal, err = literalField("nodeSelector", sched.NodeSelector); err != nil {
			return Placement{}, err
		}
	}
	if len(keyed) > 0 {
		if p.tolerations.literal, err = literalField("tolerations", keyed); err != nil {
			return Placement{}, err
		}
	}
	return p, nil
}

func literalField(name string, v any) (string, error) {
	out, err := yaml.Marshal(map[string]any{name: v})
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal, "readiness gate: failed to marshal scheduling", err)
	}
	return indentBlock(string(out), strings.Repeat(" ", podSpecIndent)) + "\n", nil
}

// ValuesPaths names the dot-notation paths in the gated component's values
// that hold its own node selector and tolerations.
type ValuesPaths struct {
	NodeSelector string
	Tolerations  string
}

// valuesPathRE matches the values paths that are safe to embed in the
// generated template.
var valuesPathRE = regexp.MustCompile(`^[A-Za-z0-9_-]+(\.[A-Za-z0-9_-]+)*$`)

// FromValues returns p with each field that has a non-empty path in paths
// read from the component's values when Helm installs the gate chart.
// Tolerations with an empty key are skipped, as in NewPlacement. A field
// with an empty path keeps p's placement. FromValues returns an
// ErrCodeInvalidRequest error if a path does not match valuesPathRE.
func (p Placement) FromValues(paths ValuesPaths) (Placement, error) {
	if paths.NodeSelector != "" {
		top, nested, err := valuesLookup(paths.NodeSelector)
		if err != nil {
			return Placement{}, err
		}
		// Helm does not merge the chart-name nesting into the top-level
		// path, so the template merges the two maps itself.
		p.nodeSelector = placementField{
			path: paths.NodeSelector, variable: "$gateSelector",
			setup: `{{- $gateSelector := ` + top + ` }}{{- $gateNestedSelector := ` + nested + ` }}` +
				`{{- if and (kindIs "map" $gateSelector) (kindIs "map" $gateNestedSelector) }}{{- $gateSelector = mergeOverwrite (deepCopy $gateSelector) $gateNestedSelector }}` +
				`{{- else if $gateNestedSelector }}{{- $gateSelector = $gateNestedSelector }}{{- end }}`,
		}
	}
	if paths.Tolerations != "" {
		top, nested, err := valuesLookup(paths.Tolerations)
		if err != nil {
			return Placement{}, err
		}
		// Install-time values never pass through NewPlacement, so the
		// template drops keyless tolerations itself.
		p.tolerations = placementField{
			path: paths.Tolerations, variable: "$gateTolerations",
			setup: `{{- $gateTolerations := list }}` +
				`{{- range ` + nested + ` | default ` + top + ` | default list }}{{- if .key }}{{- $gateTolerations = append $gateTolerations . }}{{- end }}{{- end }}`,
		}
	}
	return p, nil
}

func (f placementField) render(name string, setupInJobHeader bool) string {
	if f.path == "" {
		return f.literal
	}
	setup := f.setup
	if setupInJobHeader {
		setup = ""
	}
	// The YAML comment survives the bundle-time YAML round-trip, and the
	// backtick escape keeps the bundle-time render from executing the action.
	return fmt.Sprintf("%s# %s from %s {{`%s{{- with %s }}{{ dict %q . | toYaml | nindent %d }}{{- end }}`}}\n",
		strings.Repeat(" ", podSpecIndent), name, f.path, setup, f.variable, name, podSpecIndent)
}

// valuesLookup returns Helm expressions for the value at path and for the
// same path under the chart name, where a vendored parent nests its values.
// valuesLookup returns an ErrCodeInvalidRequest error if path does not match
// valuesPathRE.
func valuesLookup(path string) (top, nested string, err error) {
	if !valuesPathRE.MatchString(path) {
		return "", "", errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("readiness gate: invalid values path %q", path))
	}
	segments := strings.Split(path, ".")
	keys := make([]string, len(segments))
	for i, s := range segments {
		keys[i] = strconv.Quote(s)
	}
	digKeys := strings.Join(keys, " ")
	// dig rejects Helm's Values type, so it walks .Values.AsMap. The
	// bundle-time render fills in the chart name.
	return "(dig " + digKeys + " nil .Values.AsMap)",
		"(dig `}}{{ .Chart.Name | quote }}{{` " + digKeys + " nil .Values.AsMap)", nil
}

// validate returns an error for scheduling the API server would reject.
func (s Scheduling) validate() error {
	// Render executes the manifest as a Go template, and no key or value these
	// rules admit can carry template syntax.
	if err := config.ValidateNodeSelector(s.NodeSelector); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "readiness gate: invalid node selector", err)
	}
	if err := config.ValidateTolerations(s.Tolerations); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "readiness gate: invalid toleration", err)
	}
	return nil
}

// Render builds the multi-document gate chart manifest for one component. The
// namespace is left as a {{ .Release.Namespace }} template token (resolved by
// the localformat writer's manifest.Render against the component's resolved
// namespace); the gate image and the embedded chainsaw Test are baked in
// literally.
//
// The cluster-scoped ClusterRole and ClusterRoleBinding are namespace-qualified
// (name suffixed with the resolved namespace) so two bundles deploying the same
// component to different namespaces (the multi-tenant --app-name case, #1011)
// do not overwrite each other's cluster-scoped objects. For Argo CD the Job
// name includes a revision of its spec and test data, so changing an immutable
// field creates a new Job instead of failing server-side diff. The Job mounts
// an immutable ConfigMap named for its test payload.
//
// placement sets the gate pod's node selector and tolerations. reads are the
// component's declared reads, appended to the base rules; CheckReads confirms
// they cover what the Test reads.
func Render(componentName, image string, testYAML []byte, deployer config.DeployerType, placement Placement, reads []APIRead) ([]byte, error) {
	if componentName == "" {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "readiness gate: empty component name")
	}
	revisioned := deployer == config.DeployerArgoCD || deployer == config.DeployerArgoCDHelm
	scheduling := placement.nodeSelector.render("nodeSelector", revisioned) + placement.tolerations.render("tolerations", revisioned)

	saName := componentName + "-readiness-gate"
	bundleName := componentName + "-readiness-bundle"
	var bundleData string
	if revisioned {
		// Keep the payload literal across bundle-time and install-time templating.
		digest := fmt.Sprintf("%x", sha256.Sum256([]byte(componentName+"\x00"+string(testYAML))))
		bundleName = revisionNamePrefix(bundleName) + "-" + digest[:revisionWidth]
		bundleData = fmt.Sprintf("immutable: true\nbinaryData:\n  %s.yaml: %q", componentName, base64.StdEncoding.EncodeToString(testYAML))
	} else {
		bundleData = fmt.Sprintf("data:\n  %s.yaml: |\n%s", componentName, indentBlock(string(testYAML), "    "))
	}
	spec := renderJobSpec(saName, bundleName, image, scheduling)
	jobName, jobHeader := saName, ""
	if revisioned {
		jobName, jobHeader = argoJobRevision(saName, spec, string(testYAML), placement)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, `apiVersion: v1
kind: ServiceAccount
metadata:
  name: %[1]s
  namespace: {{ .Release.Namespace }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: %[1]s-{{ .Release.Namespace }}
rules:
%[4]s---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: %[1]s-{{ .Release.Namespace }}
subjects:
  - kind: ServiceAccount
    name: %[1]s
    namespace: {{ .Release.Namespace }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: %[1]s-{{ .Release.Namespace }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: %[2]s
  namespace: {{ .Release.Namespace }}
%[3]s
---
apiVersion: batch/v1
kind: Job%[5]s
metadata:
  name: %[6]s
  namespace: {{ .Release.Namespace }}
%[7]s
%[8]s`, saName, bundleName, bundleData, readRules(baseReads)+readRules(reads),
		jobHeader, jobName, jobMetadataAnnotations(deployer), spec)

	return []byte(sb.String()), nil
}

func renderJobSpec(saName, bundleName, image, scheduling string) string {
	return fmt.Sprintf(`spec:
  backoffLimit: %[9]d
  activeDeadlineSeconds: %[10]d
  template:
    spec:
      restartPolicy: Never
      serviceAccountName: %[1]s
%[8]s      containers:
        - name: gate
          image: %[3]s
          imagePullPolicy: IfNotPresent
          args:
            - --bundle-dir=/bundle
            - --namespace={{ .Release.Namespace }}
            - --timeout=%[4]s
            - --poll-interval=%[5]s
            - --stability-window=%[6]s
            - --max-wait=%[7]s
          volumeMounts:
            - name: bundle
              mountPath: /bundle
              readOnly: true
      volumes:
        - name: bundle
          configMap:
            name: %[2]s
`, saName, bundleName, image,
		defaults.ReadinessGateExecTimeout.String(),
		defaults.ReadinessGatePollInterval.String(),
		defaults.ReadinessGateStabilityWindow.String(),
		defaults.ReadinessGateMaxWait.String(),
		scheduling,
		defaults.ReadinessGateBackoffLimit,
		int64((defaults.ReadinessGateMaxWait + defaults.ReadinessGateActiveDeadlineBuffer).Seconds()))
}

func argoJobRevision(name, spec, test string, placement Placement) (jobName, header string) {
	// Static scheduling is already in spec. Evaluate dynamic placement once
	// before the Job name, so the hash and the pod use the same filtered values.
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(spec+"\x00"+test)))
	var setup, inputs strings.Builder
	for _, f := range []placementField{placement.nodeSelector, placement.tolerations} {
		if f.setup != "" {
			setup.WriteString(f.setup)
			fmt.Fprintf(&inputs, " (%s | default nil)", f.variable)
		}
	}
	prefix := revisionNamePrefix(name)
	if setup.Len() == 0 {
		return prefix + "-" + digest[:revisionWidth], ""
	}
	return fmt.Sprintf("%s-{{`{{ list %q%s | mustToJson | sha256sum | trunc %d }}`}}",
		prefix, digest, inputs.String(), revisionWidth), "\n# {{`" + setup.String() + "`}}"
}

func revisionNamePrefix(name string) string {
	return strings.TrimRight(name[:min(len(name), defaults.MaxK8sNameLength-revisionWidth-1)], "-.")
}

// readRules renders reads as read-only ClusterRole rules.
func readRules(reads []APIRead) string {
	var sb strings.Builder
	for _, read := range reads {
		quoted := make([]string, len(read.Resources))
		for i, resource := range read.Resources {
			quoted[i] = strconv.Quote(resource)
		}
		fmt.Fprintf(&sb, "  - apiGroups: [%q]\n    resources: [%s]\n    verbs: [\"get\", \"list\", \"watch\"]\n",
			read.Group, strings.Join(quoted, ", "))
	}
	return sb.String()
}

// CheckReads returns an error when the readiness Test in testYAML reads an API
// group that neither the base rules nor reads cover, so a gate that would be
// denied fails the bundle instead of polling to its deadline. It compares
// groups, not resources: within a covered group, a resource outside the rules
// is still denied at run time.
func CheckReads(componentName string, testYAML []byte, reads []APIRead) error {
	groups, err := chainsaw.ReadAPIGroups(string(testYAML))
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "readiness gate for "+componentName, err)
	}
	covered := make(map[string]bool, len(baseReads)+len(reads))
	for _, read := range append(slices.Clone(baseReads), reads...) {
		covered[read.Group] = true
	}
	for _, group := range groups {
		if !covered[group] {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"readiness gate for %s reads API group %q, which its registry entry does not declare in deploy.readinessReads",
				componentName, group))
		}
	}
	return nil
}

func jobMetadataAnnotations(deployer config.DeployerType) string {
	switch deployer {
	case config.DeployerHelm, config.DeployerTerraform, config.DeployerFlux, config.DeployerHelmfile, config.DeployerFleet:
		// These install the gate through Helm itself, so the hook is what
		// makes it re-assert: a Job's spec.template is immutable, and
		// before-hook-creation is the only thing that deletes and recreates
		// it on upgrade. Helm also blocks on hook completion as part of the
		// release. Helmfile and Fleet wait on that same Helm release, and
		// Flux waits on the HelmRelease. A plain Job is not enough:
		// helm --wait does not wait for Jobs unless the Job is a hook.
		return `  annotations:
    helm.sh/hook: post-install,post-upgrade
    helm.sh/hook-delete-policy: before-hook-creation`
	case config.DeployerArgoCD, config.DeployerArgoCDHelm:
		return ""
	default:
		return ""
	}
}

func indentBlock(s, prefix string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i, line := range lines {
		if line == "" {
			continue
		}
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}
