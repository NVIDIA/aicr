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

package gatemanifest

import (
	"reflect"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"sigs.k8s.io/yaml"
)

const validReadinessTestYAML = `apiVersion: chainsaw.kyverno.io/v1alpha1
kind: Test
metadata:
  name: gpu-operator-readiness
`

func TestRender(t *testing.T) {
	manifest, err := Render("gpu-operator", "ghcr.io/nvidia/aicr-gate:v1.2.3", []byte(validReadinessTestYAML), config.DeployerArgoCD, Placement{}, nil)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	got := string(manifest)

	for _, want := range []string{
		"kind: ServiceAccount",
		"kind: ClusterRole",
		"kind: Job",
		"backoffLimit: 6",
		"customresourcedefinitions",
		`resources: ["*"]`,
		`  - apiGroups: ["operators.coreos.com"]
    resources: ["clusterserviceversions"]
    verbs: ["get", "list", "watch"]`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("manifest missing %q", want)
		}
	}
	if strings.Contains(got, "secrets") {
		t.Error("manifest must not grant secrets read")
	}
	// The mellanox.com rule is component-specific — it must NOT leak
	// into gpu-operator's gate SA (PR #2337 review). It appears only
	// for the network-operator component; see TestRender_NetworkOperator.
	if strings.Contains(got, "mellanox.com") {
		t.Errorf("gpu-operator manifest must not grant mellanox.com read; got:\n%s", got)
	}
	for _, want := range []string{
		"--timeout=" + defaults.ReadinessGateExecTimeout.String(),
		"--max-wait=" + defaults.ReadinessGateMaxWait.String(),
	} {
		if !strings.Contains(got, want) {
			t.Errorf("manifest missing gate arg %q", want)
		}
	}
}

func TestRender_ClusterScopedNamesAreNamespaceQualified(t *testing.T) {
	got, err := Render("gpu-operator", "img:tag", []byte(validReadinessTestYAML), config.DeployerArgoCD, Placement{}, nil)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)

	// Cluster-scoped ClusterRole/ClusterRoleBinding/roleRef must carry the
	// namespace token suffix so same-component bundles in different namespaces
	// do not collide (#1011). The namespace token is left for bundle-time
	// resolution by manifest.Render.
	const qualified = "gpu-operator-readiness-gate-{{ .Release.Namespace }}"
	if want := strings.Count(s, "name: "+qualified); want != 3 {
		t.Errorf("expected 3 namespace-qualified cluster-scoped names (ClusterRole, ClusterRoleBinding, roleRef), got %d", want)
	}

	// The ServiceAccount and its binding subject keep the stable name.
	const bare = "  name: gpu-operator-readiness-gate\n"
	if got := strings.Count(s, bare); got != 2 {
		t.Errorf("expected 2 stable names (ServiceAccount and subject), got %d", got)
	}
}

// TestRender_HelmHooks covers both deployers that install the gate through
// Helm itself. The hook is what makes the gate re-assert: a Job's
// spec.template is immutable, so without before-hook-creation an upgrade is a
// no-op patch and the gate asserts only once, when it is created.
func TestRender_HelmHooks(t *testing.T) {
	for _, deployer := range []config.DeployerType{
		config.DeployerHelm, config.DeployerTerraform,
		config.DeployerFlux, config.DeployerHelmfile, config.DeployerFleet,
	} {
		t.Run(string(deployer), func(t *testing.T) {
			got, err := Render("gpu-operator", "img:tag", []byte(validReadinessTestYAML), deployer, Placement{}, nil)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			s := string(got)
			for _, want := range []string{
				"helm.sh/hook: post-install,post-upgrade",
				"helm.sh/hook-delete-policy: before-hook-creation",
			} {
				if !strings.Contains(s, want) {
					t.Errorf("%s manifest missing %q", deployer, want)
				}
			}
		})
	}
}

func TestRender_ArgoCDJobRevision(t *testing.T) {
	placement, err := NewPlacement(Scheduling{NodeSelector: map[string]string{"pool": "system"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, deployer := range []config.DeployerType{config.DeployerArgoCD, config.DeployerArgoCDHelm} {
		t.Run(string(deployer), func(t *testing.T) {
			job := func(component, image, test string, placement Placement) batchv1.Job {
				t.Helper()
				got, err := Render(component, image, []byte(test), deployer, placement, nil)
				if err != nil {
					t.Fatalf("Render: %v", err)
				}
				return decodeGateJob(t, got)
			}
			base := job("gpu-operator", "img:v1", validReadinessTestYAML, Placement{})
			if !strings.HasPrefix(base.Name, "gpu-operator-readiness-gate-") || len(base.Annotations) != 0 {
				t.Fatalf("expected a revisioned regular Job, got %s with annotations %v", base.Name, base.Annotations)
			}
			for _, tt := range []struct {
				name      string
				image     string
				test      string
				placement Placement
				same      bool
			}{
				{name: "unchanged", image: "img:v1", test: validReadinessTestYAML, same: true},
				{name: "image", image: "img:v2", test: validReadinessTestYAML},
				{name: "test data", image: "img:v1", test: strings.ReplaceAll(validReadinessTestYAML, "gpu-operator-readiness", "different-test")},
				{name: "placement", image: "img:v1", test: validReadinessTestYAML, placement: placement},
			} {
				t.Run(tt.name, func(t *testing.T) {
					got := job("gpu-operator", tt.image, tt.test, tt.placement).Name
					if (got == base.Name) != tt.same {
						t.Errorf("Job %q vs base %q, want same name = %v", got, base.Name, tt.same)
					}
				})
			}
			if got := job(strings.Repeat("x", 60), "img:v1", validReadinessTestYAML, Placement{}).Name; len(got) != defaults.MaxK8sNameLength {
				t.Errorf("long Job name %q is not bounded to %d chars", got, defaults.MaxK8sNameLength)
			}
		})
	}
}

func TestRender_ArgoCDTestPayloadIdentity(t *testing.T) {
	const component = "gpu-operator"
	payload := validReadinessTestYAML + "# {{ literal template syntax }}\n"
	render := func(t *testing.T, image, test string) corev1.ConfigMap {
		t.Helper()
		rendered, err := Render(component, image, []byte(test), config.DeployerArgoCD, Placement{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		cm := decodeGateObject[corev1.ConfigMap](t, rendered, "ConfigMap")
		job := decodeGateJob(t, rendered)
		if cm.Immutable == nil || !*cm.Immutable || string(cm.BinaryData[component+".yaml"]) != test {
			t.Fatalf("ConfigMap %q does not contain the exact immutable test payload", cm.Name)
		}
		volumes := job.Spec.Template.Spec.Volumes
		if len(volumes) != 1 || volumes[0].ConfigMap == nil || volumes[0].ConfigMap.Name != cm.Name {
			t.Fatalf("Job %q does not mount ConfigMap %q: %+v", job.Name, cm.Name, volumes)
		}
		return cm
	}
	base := render(t, "img:v1", payload)
	for _, tt := range []struct {
		name, image, test string
		wantSameMap       bool
	}{
		{name: "unchanged", image: "img:v1", test: payload, wantSameMap: true},
		{name: "image change", image: "img:v2", test: payload, wantSameMap: true},
		{name: "test change", image: "img:v1", test: payload + "# new revision\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := render(t, tt.image, tt.test)
			if (got.Name == base.Name) != tt.wantSameMap {
				t.Errorf("ConfigMap %q vs %q, want same name = %v", got.Name, base.Name, tt.wantSameMap)
			}
		})
	}
}

func TestRender_EmptyComponentName(t *testing.T) {
	if _, err := Render("", "img:tag", []byte("x"), config.DeployerHelm, Placement{}, nil); err == nil {
		t.Fatal("expected error for empty component name")
	}
}

// renderedGateJob builds the placement for sched, renders the gate manifest
// with it, and decodes the Job, substituting the namespace template token so
// the document parses as YAML.
func renderedGateJob(t *testing.T, sched Scheduling) (batchv1.Job, string) {
	t.Helper()

	placement, err := NewPlacement(sched)
	if err != nil {
		t.Fatalf("NewPlacement: %v", err)
	}
	manifest, err := Render("gpu-operator", "img:tag", []byte(validReadinessTestYAML), config.DeployerHelm, placement, nil)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	return decodeGateJob(t, manifest), string(manifest)
}

func decodeGateJob(t *testing.T, manifest []byte) batchv1.Job {
	t.Helper()
	return decodeGateObject[batchv1.Job](t, manifest, "Job")
}

func decodeGateObject[T any](t *testing.T, manifest []byte, kind string) T {
	t.Helper()
	var obj T
	resolved := strings.ReplaceAll(string(manifest), "{{ .Release.Namespace }}", "gpu-operator")
	for _, doc := range strings.Split(resolved, "\n---\n") {
		if !strings.Contains(doc, "\nkind: "+kind+"\n") {
			continue
		}
		if err := yaml.UnmarshalStrict([]byte(doc), &obj); err != nil {
			t.Fatalf("decode %s: %v\n%s", kind, err, doc)
		}
		return obj
	}
	t.Fatalf("no %s document in manifest:\n%s", kind, manifest)
	return obj
}

// TestNewPlacement_SystemScheduling pins #2590: the gate Job carries the
// bundle's system node selector and keyed tolerations. A keyless toleration
// matches every taint, including not-ready, unreachable and unschedulable,
// so it is dropped rather than letting the gate bind to an unhealthy node.
func TestNewPlacement_SystemScheduling(t *testing.T) {
	seconds := int64(300)
	keyed := []corev1.Toleration{
		{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "system-workload", Effect: corev1.TaintEffectNoSchedule},
		{Key: "CriticalAddonsOnly", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds},
	}
	keyless := []corev1.Toleration{
		{Operator: corev1.TolerationOpExists},
		{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule},
	}
	withKeyless := []corev1.Toleration{keyless[0], keyed[0], keyed[1], keyless[1]}
	selector := map[string]string{"node.dgxc.nvidia.com/dedicated": "system-workload", "kubernetes.io/os": "linux"}

	tests := []struct {
		name            string
		sched           Scheduling
		wantTolerations []corev1.Toleration
	}{
		{"none", Scheduling{}, nil},
		{"selector only", Scheduling{NodeSelector: selector}, nil},
		{"keyed tolerations", Scheduling{Tolerations: keyed}, keyed},
		{"keyless tolerations dropped", Scheduling{Tolerations: withKeyless}, keyed},
		{"only keyless tolerations", Scheduling{Tolerations: keyless}, nil},
		{"selector and tolerations", Scheduling{NodeSelector: selector, Tolerations: withKeyless}, keyed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			job, raw := renderedGateJob(t, tt.sched)
			podSpec := job.Spec.Template.Spec
			if !reflect.DeepEqual(podSpec.NodeSelector, tt.sched.NodeSelector) {
				t.Errorf("nodeSelector = %v, want %v", podSpec.NodeSelector, tt.sched.NodeSelector)
			}
			if !reflect.DeepEqual(podSpec.Tolerations, tt.wantTolerations) {
				t.Errorf("tolerations = %+v, want %+v", podSpec.Tolerations, tt.wantTolerations)
			}
			if podSpec.ServiceAccountName != "gpu-operator-readiness-gate" || len(podSpec.Containers) != 1 {
				t.Errorf("scheduling fields displaced the pod spec: %+v", podSpec)
			}
			if len(tt.sched.NodeSelector) == 0 && strings.Contains(raw, "nodeSelector") {
				t.Errorf("unset selector must not render a nodeSelector key:\n%s", raw)
			}
			if len(tt.wantTolerations) == 0 && strings.Contains(raw, "tolerations") {
				t.Errorf("no keyed tolerations must not render a tolerations key:\n%s", raw)
			}
		})
	}
}

// TestRender_ActiveDeadline pins that the gate Job bounds itself: a pod that
// never schedules or never finishes fails the Job instead of holding a Helm
// hook or Argo CD sync open. The deadline must fall inside Helm's timeout so
// the Job, not Helm, reports the failure.
func TestRender_ActiveDeadline(t *testing.T) {
	job, _ := renderedGateJob(t, Scheduling{})
	want := int64((defaults.ReadinessGateMaxWait + defaults.ReadinessGateActiveDeadlineBuffer).Seconds())
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != want {
		t.Errorf("activeDeadlineSeconds = %v, want %d", job.Spec.ActiveDeadlineSeconds, want)
	}
	if defaults.ReadinessGateActiveDeadlineBuffer >= defaults.ReadinessGateHelmTimeoutBuffer {
		t.Errorf("ReadinessGateActiveDeadlineBuffer (%s) must be below ReadinessGateHelmTimeoutBuffer (%s)",
			defaults.ReadinessGateActiveDeadlineBuffer, defaults.ReadinessGateHelmTimeoutBuffer)
	}
}

// TestNewPlacement_RejectsInvalidScheduling pins that scheduling values are
// validated before being spliced into the manifest, which is later rendered
// as a Go template: a value carrying template syntax must fail, not execute.
// It also pins the API server's toleration rules, so a gate the server would
// reject fails at bundle time instead. Lt and Gt are rejected because they
// need a feature gate the bundle cannot see, and nothing in the CLI, config
// file or API produces them.
func TestNewPlacement_RejectsInvalidScheduling(t *testing.T) {
	seconds := int64(30)
	tests := []struct {
		name  string
		sched Scheduling
	}{
		{"selector key", Scheduling{NodeSelector: map[string]string{"bad key": "v"}}},
		{"selector value template", Scheduling{NodeSelector: map[string]string{"k": "{{ .Values.x }}"}}},
		{"toleration key", Scheduling{Tolerations: []corev1.Toleration{{Key: "{{ .Values.x }}", Operator: corev1.TolerationOpExists}}}},
		{"toleration value", Scheduling{Tolerations: []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpEqual, Value: "{{ x }}"}}}},
		{"toleration operator", Scheduling{Tolerations: []corev1.Toleration{{Key: "k", Operator: "{{ .Values.op }}"}}}},
		{"toleration effect", Scheduling{Tolerations: []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpExists, Effect: "Sometimes"}}}},
		{"empty key without Exists", Scheduling{Tolerations: []corev1.Toleration{{Operator: corev1.TolerationOpEqual, Value: "v", Effect: corev1.TaintEffectNoSchedule}}}},
		{"empty key and operator", Scheduling{Tolerations: []corev1.Toleration{{Effect: corev1.TaintEffectNoSchedule}}}},
		{"Exists with a value", Scheduling{Tolerations: []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists, Value: "system"}}}},
		{"tolerationSeconds without NoExecute", Scheduling{Tolerations: []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule, TolerationSeconds: &seconds}}}},
		{"numeric operator Gt", Scheduling{Tolerations: []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpGt, Value: "3"}}}},
		{"numeric operator Lt", Scheduling{Tolerations: []corev1.Toleration{{Key: "k", Operator: corev1.TolerationOpLt, Value: "-5"}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NewPlacement(tt.sched)
			if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Fatalf("NewPlacement error = %v, want ErrCodeInvalidRequest", err)
			}
		})
	}
}

// TestFromValues checks that each field with a path renders as a Helm action
// on a YAML comment line, that the manifest still decodes as YAML, and that a
// field without a path keeps the bundle placement.
func TestFromValues(t *testing.T) {
	bundle, err := NewPlacement(Scheduling{
		NodeSelector: map[string]string{"role": "system"},
		Tolerations:  []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
	})
	if err != nil {
		t.Fatalf("NewPlacement: %v", err)
	}
	const (
		selectorComment   = "      # nodeSelector from operator.nodeSelector {{`{{- $gateSelector :="
		tolerationComment = "      # tolerations from operator.tolerations {{`{{- $gateTolerations := list }}"
		bundleSelector    = "      nodeSelector:\n        role: system\n"
		bundleToleration  = "      tolerations:\n      - effect: NoSchedule\n        key: dedicated\n"
	)
	tests := []struct {
		name     string
		paths    ValuesPaths
		want     []string
		dontWant []string
	}{
		{"no paths keeps bundle placement", ValuesPaths{}, []string{bundleSelector, bundleToleration}, []string{".Values"}},
		{"both from values", ValuesPaths{NodeSelector: "operator.nodeSelector", Tolerations: "operator.tolerations"},
			[]string{selectorComment, tolerationComment, `{{- if .key }}`}, []string{bundleSelector, bundleToleration}},
		{"selector only from values", ValuesPaths{NodeSelector: "operator.nodeSelector"},
			[]string{selectorComment, bundleToleration}, []string{bundleSelector, tolerationComment}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := bundle.FromValues(tt.paths)
			if err != nil {
				t.Fatalf("FromValues: %v", err)
			}
			manifest, err := Render("gpu-operator", "img:tag", []byte(validReadinessTestYAML), config.DeployerHelm, p, nil)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			got := string(manifest)
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("manifest missing %q:\n%s", w, got)
				}
			}
			for _, w := range tt.dontWant {
				if strings.Contains(got, w) {
					t.Errorf("manifest must not contain %q:\n%s", w, got)
				}
			}
			resolved := strings.ReplaceAll(got, "{{ .Release.Namespace }}", "gpu-operator")
			for _, doc := range strings.Split(resolved, "\n---\n") {
				var obj map[string]any
				if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
					t.Fatalf("manifest document is not YAML before Helm renders it: %v\n%s", err, doc)
				}
			}
		})
	}
}

func TestFromValues_RejectsUnsafePath(t *testing.T) {
	for _, path := range []string{".", "a..b", "a.b.", "a b", "a`b", `a"b`, "a{{b}}", "a\nb"} {
		t.Run(path, func(t *testing.T) {
			for _, paths := range []ValuesPaths{{NodeSelector: path}, {Tolerations: path}} {
				_, err := Placement{}.FromValues(paths)
				if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
					t.Fatalf("FromValues(%+v) error = %v, want ErrCodeInvalidRequest", paths, err)
				}
			}
		})
	}
}

// TestRender_Reads pins that each declared read renders as one read-only rule
// of the gate's ClusterRole, after the uniform base rules, and that a gate
// declaring none gets the base rules alone.
func TestRender_Reads(t *testing.T) {
	reads := []APIRead{
		{Group: "mellanox.com", Resources: []string{"nicclusterpolicies"}},
		{Group: "operator.example.com", Resources: []string{"widgets", "gadgets"}},
	}
	rules := func(reads []APIRead) []rbacv1.PolicyRule {
		out := make([]rbacv1.PolicyRule, 0, len(reads))
		for _, read := range reads {
			out = append(out, rbacv1.PolicyRule{APIGroups: []string{read.Group}, Resources: read.Resources,
				Verbs: []string{"get", "list", "watch"}})
		}
		return out
	}
	for _, tt := range []struct {
		name  string
		reads []APIRead
	}{
		{name: "declared reads", reads: reads},
		{name: "no declared reads"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			manifest, err := Render("network-operator", "img:tag", []byte(validReadinessTestYAML), config.DeployerArgoCD, Placement{}, tt.reads)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			role := decodeGateObject[rbacv1.ClusterRole](t, manifest, "ClusterRole")
			want := append(rules(baseReads), rules(tt.reads)...)
			if !reflect.DeepEqual(role.Rules, want) {
				t.Errorf("ClusterRole rules = %+v, want %+v", role.Rules, want)
			}
		})
	}
}

func TestCheckReads(t *testing.T) {
	test := func(apiVersions ...string) []byte {
		s := "apiVersion: chainsaw.kyverno.io/v1alpha1\nkind: Test\nmetadata:\n  name: t\nspec:\n  steps:\n    - try:\n"
		for _, v := range apiVersions {
			s += "        - assert:\n            resource:\n              apiVersion: " + v + "\n              kind: Widget\n"
		}
		return []byte(s)
	}
	reads := []APIRead{{Group: "operator.example.com", Resources: []string{"widgets"}}}
	tests := []struct {
		name    string
		test    []byte
		reads   []APIRead
		wantErr string
	}{
		{name: "base groups need no declaration",
			test: test("v1", "apps/v1", "batch/v1", "nvidia.com/v1", "operators.coreos.com/v1alpha1", "apiextensions.k8s.io/v1")},
		{name: "declared group", test: test("operator.example.com/v1"), reads: reads},
		{name: "no steps", test: []byte(validReadinessTestYAML)},
		{name: "undeclared group", test: test("v1", "operator.example.com/v1", "mellanox.com/v1alpha1"), reads: reads,
			wantErr: `readiness gate for example-operator reads API group "mellanox.com", which its registry entry does not declare in deploy.readinessReads`},
		{name: "Test that does not decode", test: []byte("apiVersion: v1\nkind: Pod\n"),
			wantErr: "readiness gate for example-operator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckReads("example-operator", tt.test, tt.reads)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("CheckReads() = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantErr)
		})
	}
}
