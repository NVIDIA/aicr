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
	"bytes"
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/inventory"
	k8slabels "aicr.run/pkg/k8s/labels"
	vlabels "aicr.run/pkg/validator/labels"
)

var (
	testNamespaces   = []string{"gang-scheduling-test", "gpu-operator", "nodewright", "skyhook"}
	testReleaseNames = map[string]bool{"gpu-operator": true, "nodewright": true, "unrelated": true}
)

type fakeHelm struct {
	releases []helmRelease
	listErr  error
	// listFailures limits listErr to the first listFailures calls; 0 fails
	// every call.
	listFailures  int
	listCalls     int
	onList        func() // called on each list, before it answers
	vals          map[string]any
	valsErr       error
	manifests     map[string]string // by namespace/name
	manifestErr   error
	manifestCalls int
	onManifest    func()           // called on each manifest read
	uninstallErrs map[string]error // by namespace/name
	// purgeOnFailure drops a release from later lists when its uninstall
	// fails, as helm does when it fails after deleting the record.
	purgeOnFailure bool
	uninstalled    []string
	onUninstall    func(helmRelease) // called on each successful uninstall
}

func (f *fakeHelm) list(context.Context) ([]helmRelease, error) {
	f.listCalls++
	if f.onList != nil {
		f.onList()
	}
	if f.listErr != nil && (f.listFailures == 0 || f.listCalls <= f.listFailures) {
		return nil, f.listErr
	}
	return f.releases, nil
}

func (f *fakeHelm) uninstall(_ context.Context, rel helmRelease) error {
	key := rel.Namespace + "/" + rel.Name
	if err := f.uninstallErrs[key]; err != nil {
		if f.purgeOnFailure {
			f.releases = slices.DeleteFunc(slices.Clone(f.releases), func(r helmRelease) bool { return r == rel })
		}
		return err
	}
	f.uninstalled = append(f.uninstalled, key)
	if f.onUninstall != nil {
		f.onUninstall(rel)
	}
	return nil
}

func (f *fakeHelm) values(context.Context, helmRelease) (map[string]any, error) {
	return f.vals, f.valsErr
}

func (f *fakeHelm) manifest(_ context.Context, rel helmRelease) ([]byte, error) {
	f.manifestCalls++
	if f.onManifest != nil {
		f.onManifest()
	}
	return []byte(f.manifests[rel.Namespace+"/"+rel.Name]), f.manifestErr
}

type fixture struct {
	kube *kubefake.Clientset
	dyn  *dynamicfake.FakeDynamicClient
	helm *fakeHelm
	out  bytes.Buffer
}

func newFixture(kubeObjs []runtime.Object, dynObjs ...runtime.Object) *fixture {
	f := &fixture{kube: kubefake.NewClientset(kubeObjs...), helm: &fakeHelm{}}
	f.dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			crdGVR:                "CustomResourceDefinitionList",
			configMapGVR:          "ConfigMapList",
			clusterRoleBindingGVR: "ClusterRoleBindingList",
			clusterRoleGVR:        "ClusterRoleList",
			roleBindingGVR:        "RoleBindingList",
			roleGVR:               "RoleList",
			jobGVR:                "JobList",
			serviceAccountGVR:     "ServiceAccountList",
		}, dynObjs...)
	f.kube.Discovery().(*fakediscovery.FakeDiscovery).Resources = []*metav1.APIResourceList{{
		GroupVersion: "v1",
		APIResources: []metav1.APIResource{
			{Name: "configmaps", Namespaced: true, Verbs: []string{"list", "patch", "delete"}},
		},
	}}
	return f
}

func (f *fixture) cleaner(opts options) *cleaner {
	dropTime := func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}
	log := slog.New(slog.NewTextHandler(&f.out, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: dropTime}))
	if opts.dryRun {
		log = log.With("dryRun", true)
	}
	return &cleaner{
		opts:              opts,
		log:               log,
		kubeContext:       "test-context",
		server:            "https://test",
		kube:              f.kube,
		disc:              f.kube.Discovery(),
		dyn:               f.dyn,
		helm:              f.helm,
		namespaces:        testNamespaces,
		owners:            ownership{names: testReleaseNames},
		recordNamespaces:  testNamespaces,
		namespaceWait:     time.Millisecond,
		helmListRetryWait: time.Millisecond,
	}
}

func (f *fixture) namespaceExists(t *testing.T, name string) bool {
	t.Helper()
	_, err := f.kube.CoreV1().Namespaces().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("get namespace %s: %v", name, err)
	}
	return err == nil
}

func (f *fixture) crdNames(t *testing.T) []string {
	t.Helper()
	list, err := f.dyn.Resource(crdGVR).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list CRDs: %v", err)
	}
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	slices.Sort(names)
	return names
}

func (f *fixture) wantOutput(t *testing.T, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if !strings.Contains(f.out.String(), line) {
			t.Errorf("output is missing %q\noutput:\n%s", line, f.out.String())
		}
	}
}

func namespace(name string) *corev1.Namespace {
	return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func terminatingNamespace(name string) *corev1.Namespace {
	ns := namespace(name)
	ns.Status.Phase = corev1.NamespaceTerminating
	return ns
}

func crd(name, group string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   map[string]any{"name": name},
		"spec":       map[string]any{"group": group},
	}}
}

func configMap(ns, name string, finalizers ...string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": name, "namespace": ns},
	}}
	u.SetFinalizers(finalizers)
	return u
}

func clusterObjects() []runtime.Object {
	return []runtime.Object{
		namespace("skyhook"),
		namespace("gpu-operator"),
		namespace("nodewright"),
		namespace("gang-scheduling-test"),
		namespace("gang-scheduling-test-abc12"),
		namespace("default"),
		namespace(defaults.ValidationNamespace),
	}
}

func clusterCRDs() []runtime.Object {
	return []runtime.Object{
		crd("clusterpolicies.nvidia.com", "nvidia.com"),
		crd("skyhooks.skyhook.nvidia.com", "skyhook.nvidia.com"),
		crd("excaliburs.excalibur.nvidia.com", "excalibur.nvidia.com"),
		crd("trainjobs.kubeflow.org", "kubeflow.org"),
		crd("jobsets.jobset.x-k8s.io", "jobset.x-k8s.io"),
		crd("ippools.nv-ipam.nvidia.com", "nv-ipam.nvidia.com"),
	}
}

func clusterReleases() []helmRelease {
	return []helmRelease{
		{Name: "nodewright", Namespace: "skyhook"},
		{Name: "gpu-operator", Namespace: "gpu-operator"},
		{Name: "team-app", Namespace: "nodewright"},
		{Name: "unrelated", Namespace: "default"},
	}
}

// manifestDoc is an object as a release's stored manifest holds it, with a
// helm.sh/resource-policy annotation if policy is set.
func manifestDoc(apiVersion, kind, name string, policy *string) string {
	doc := fmt.Sprintf("---\n# Source: chart/templates/%s.yaml\napiVersion: %s\nkind: %s\nmetadata:\n  name: %s\n", name, apiVersion, kind, name)
	if policy != nil {
		doc += fmt.Sprintf("  annotations:\n    %s: %q\n", helmResourcePolicyAnnotation, *policy)
	}
	return doc
}

func confirmed(context.Context, string) bool { return true }

func mutations(actions []k8stesting.Action) []string {
	var out []string
	for _, a := range actions {
		switch a.GetVerb() {
		case "create", "update", "patch", "delete", "delete-collection":
			out = append(out, a.GetVerb()+" "+a.GetResource().Resource)
		}
	}
	return out
}

func TestRunFencesExcludedInstalls(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = clusterReleases()
	opts := options{assumeYes: true, excludeNS: []string{"skyhook"}, excludeCRD: []string{"skyhook.nvidia.com"}}

	if err := f.cleaner(opts).run(context.Background(), confirmed); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
		t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
	}
	for _, ns := range []string{"skyhook", "nodewright", "default"} {
		if !f.namespaceExists(t, ns) {
			t.Errorf("namespace %s was deleted", ns)
		}
	}
	for _, ns := range []string{"gpu-operator", "gang-scheduling-test", "gang-scheduling-test-abc12", defaults.ValidationNamespace} {
		if f.namespaceExists(t, ns) {
			t.Errorf("namespace %s was not deleted", ns)
		}
	}
	wantCRDs := []string{"excaliburs.excalibur.nvidia.com", "skyhooks.skyhook.nvidia.com", "trainjobs.kubeflow.org"}
	if got := f.crdNames(t); !slices.Equal(got, wantCRDs) {
		t.Errorf("remaining CRDs = %q, want %q", got, wantCRDs)
	}
	f.wantOutput(t,
		`msg="skipping helm release in excluded namespace" release=nodewright namespace=skyhook`,
		`msg="skipping helm release AICR does not own" release=team-app namespace=nodewright`,
		`msg="skipping excluded CRD" name=skyhooks.skyhook.nvidia.com`,
		`msg="skipping excluded namespace" namespace=skyhook`,
		`msg="keeping namespace that holds helm releases AICR does not own" namespace=nodewright releases=[team-app]`,
		`msg="skipping namespace AICR does not own" namespace=kube-system`,
		`msg="AICR cleanup complete"`,
	)
}

func TestRunDryRunMutatesNothing(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = clusterReleases()

	if err := f.cleaner(options{dryRun: true}).run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if got := mutations(f.kube.Actions()); len(got) > 0 {
		t.Errorf("dry run issued Kubernetes mutations: %q", got)
	}
	if got := mutations(f.dyn.Actions()); len(got) > 0 {
		t.Errorf("dry run issued dynamic mutations: %q", got)
	}
	if len(f.helm.uninstalled) > 0 {
		t.Errorf("dry run uninstalled %q", f.helm.uninstalled)
	}
	f.wantOutput(t,
		`msg="uninstalling helm release" dryRun=true release=gpu-operator namespace=gpu-operator`,
		`msg=deleting dryRun=true resource=customresourcedefinitions name=jobsets.jobset.x-k8s.io`,
		`msg=deleting dryRun=true resource=namespaces name=gang-scheduling-test-abc12`,
		`msg="AICR cleanup complete" dryRun=true`,
	)
}

func TestRunDeclinedMutatesNothing(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = clusterReleases()

	declined := func(context.Context, string) bool { return false }
	if err := f.cleaner(options{}).run(context.Background(), declined); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions()), f.helm.uninstalled); len(got) > 0 {
		t.Errorf("declined run mutated the cluster: %q", got)
	}
	f.wantOutput(t, `msg="cleanup aborted"`)
}

func TestRunCanceledAtPromptMutatesNothing(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = clusterReleases()
	ctx, cancel := context.WithCancel(context.Background())
	interrupted := func(context.Context, string) bool {
		cancel()
		return false
	}

	err := f.cleaner(options{}).run(ctx, interrupted)

	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions()), f.helm.uninstalled); len(got) > 0 {
		t.Errorf("interrupted run mutated the cluster: %q", got)
	}
}

func TestRunKeepFlags(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)

	if err := f.cleaner(options{assumeYes: true, keepCRDs: true, keepNamespaces: true}).run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if got := f.crdNames(t); len(got) != len(clusterCRDs()) {
		t.Errorf("--keep-crds left %d CRDs, want %d", len(got), len(clusterCRDs()))
	}
	if !f.namespaceExists(t, "gpu-operator") {
		t.Error("--keep-namespaces deleted gpu-operator")
	}
	f.wantOutput(t, `msg="skipping CRD deletion" flag=--keep-crds`, `msg="skipping namespace deletion" flag=--keep-namespaces`)
}

func TestRunWithoutHelm(t *testing.T) {
	const helmMissing = `level=WARN msg="helm is not installed, skipping helm uninstall"`
	records := func(recs ...inventory.Record) *fakeInventory {
		return &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
			inventory.DeployerHelm: {Components: map[string][]inventory.Record{"gpu-operator": recs}},
		}}
	}
	held := func(recs ...inventory.UnprovenRecord) *fakeInventory {
		return &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
			inventory.DeployerHelm: {UnmatchedDualDriver: recs},
		}}
	}
	many, manyHeld := records(), held()
	for _, name := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		rec := helmRecord(name, "gpu-operator")
		many.results[inventory.DeployerHelm].Components["gpu-operator"] = append(
			many.results[inventory.DeployerHelm].Components["gpu-operator"], rec)
		// Prepended, so the reader's order is not the sorted one.
		manyHeld.results[inventory.DeployerHelm] = inventory.Releases{UnmatchedDualDriver: append(
			[]inventory.UnprovenRecord{dualDriverRecord(name, "gpu-operator")},
			manyHeld.results[inventory.DeployerHelm].UnmatchedDualDriver...)}
	}
	const dryRunHeld = `msg="helm is not installed, so these helm releases, which AICR may have installed, would stay installed" dryRun=true`
	tests := []struct {
		name       string
		opts       options
		inv        *fakeInventory // nil leaves readRecords unset
		wantCode   errors.ErrorCode
		wantErr    string
		wantOutput []string
		wantAbsent []string
	}{
		{
			name:       "no release records proceeds",
			opts:       options{assumeYes: true},
			inv:        records(),
			wantOutput: []string{helmMissing, skipNamespacesNoReleases, `msg="AICR cleanup complete"`},
		},
		{
			name: "records phase 1 would skip proceed",
			opts: options{assumeYes: true, excludeNS: []string{"skyhook"}},
			inv: records(
				helmRecord("nodewright", "skyhook"),        // excluded namespace
				helmRecord("gpu-operator", "default"),      // namespace AICR does not own
				fluxRecord("gpu-operator", "gpu-operator"), // left to Flux
			),
			wantOutput: []string{helmMissing, `msg="AICR cleanup complete"`},
		},
		{
			name:     "a component's release record stops cleanup",
			opts:     options{assumeYes: true},
			inv:      records(helmRecord("gpu-operator", "gpu-operator")),
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "holds 1 AICR helm releases (gpu-operator/gpu-operator)",
		},
		{
			name: "a stamped release record stops cleanup",
			opts: options{assumeYes: true},
			inv: &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {Stamped: []inventory.Record{helmRecord("extras", "nodewright")}},
			}},
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "(nodewright/extras)",
		},
		{
			// Its status is never read, so a history helm uninstall
			// --keep-history left cannot be told from a live release.
			name: "a held dual-driver release stops cleanup",
			opts: options{assumeYes: true},
			inv: &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {
					Components:          map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator", "gpu-operator")}},
					UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", "gpu-operator")},
				},
			}},
			wantCode: errors.ErrCodeUnavailable,
			wantErr: "holds 1 AICR helm releases (gpu-operator/gpu-operator) and 1 helm releases with records under both " +
				"storage drivers, which AICR may have installed (gpu-operator/extras), so cleanup stopped before changing the cluster. " +
				`Install helm and retry, after "Releases Cleanup Holds" in DEVELOPMENT.md for the ones with records under both`,
		},
		{
			name:     "only held dual-driver releases are not called AICR's",
			opts:     options{assumeYes: true},
			inv:      held(dualDriverRecord("extras", "gpu-operator")),
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "the cluster holds 1 helm releases with records under both storage drivers, which AICR may have installed (gpu-operator/extras)",
		},
		{
			name:     "many held dual-driver releases are summarized",
			opts:     options{assumeYes: true},
			inv:      manyHeld,
			wantCode: errors.ErrCodeUnavailable,
			wantErr: "the cluster holds 7 helm releases with records under both storage drivers, which AICR may have installed " +
				"(gpu-operator/a, gpu-operator/b, gpu-operator/c, gpu-operator/d, gpu-operator/e, and 2 more)",
		},
		{
			name:       "dry run reports held dual-driver releases apart",
			opts:       options{dryRun: true},
			inv:        held(dualDriverRecord("extras", "gpu-operator")),
			wantOutput: []string{dryRunHeld + " releases=[gpu-operator/extras]"},
			wantAbsent: []string{"so these AICR helm releases would stay installed"},
		},
		{
			name: "held dual-driver releases cleanup would skip proceed",
			opts: options{assumeYes: true, excludeNS: []string{"skyhook"}},
			inv: &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {UnmatchedDualDriver: []inventory.UnprovenRecord{
					dualDriverRecord("extras", "skyhook"), // excluded namespace
					dualDriverRecord("extras", "default"), // namespace AICR does not own
				}},
			}},
			wantOutput: []string{helmMissing, `msg="AICR cleanup complete"`},
		},
		{
			name:     "many release records are summarized",
			opts:     options{assumeYes: true},
			inv:      many,
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "holds 7 AICR helm releases (gpu-operator/a, gpu-operator/b, gpu-operator/c, gpu-operator/d, gpu-operator/e, and 2 more)",
		},
		{
			name: "a record left by helm uninstall --keep-history proceeds",
			opts: options{assumeYes: true},
			inv: records(inventory.Record{Source: "helm", Name: "gpu-operator", Namespace: "gpu-operator",
				InstallNamespace: "gpu-operator", Status: helmStatusUninstalled}),
			wantOutput: []string{helmMissing, `msg="AICR cleanup complete"`},
		},
		{
			name:     "a read refused by RBAC stops cleanup with its code",
			opts:     options{assumeYes: true},
			inv:      &fakeInventory{errs: map[inventory.Deployer]error{inventory.DeployerHelm: errors.New(errors.ErrCodeUnauthorized, "cannot list secrets")}},
			wantCode: errors.ErrCodeUnauthorized,
			wantErr:  "could not be checked for AICR helm releases",
		},
		{
			name:     "a failed read stops cleanup with its code",
			opts:     options{assumeYes: true},
			inv:      &fakeInventory{errs: map[inventory.Deployer]error{inventory.DeployerHelm: errors.New(errors.ErrCodeTimeout, "list secrets timed out")}},
			wantCode: errors.ErrCodeTimeout,
			wantErr:  "could not be checked for AICR helm releases",
		},
		{
			name:     "no reader stops cleanup",
			opts:     options{assumeYes: true},
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "could not be checked for AICR helm releases",
		},
		{
			name:       "dry run reports release records",
			opts:       options{dryRun: true},
			inv:        records(helmRecord("gpu-operator", "gpu-operator")),
			wantOutput: []string{`msg="helm is not installed, so these AICR helm releases would stay installed" dryRun=true releases=[gpu-operator/gpu-operator]`},
			wantAbsent: []string{dryRunHeld},
		},
		{
			name:       "dry run reports a failed read",
			opts:       options{dryRun: true},
			inv:        &fakeInventory{errs: map[inventory.Deployer]error{inventory.DeployerHelm: errors.New(errors.ErrCodeTimeout, "list secrets timed out")}},
			wantOutput: []string{`msg="could not check the cluster for AICR helm releases" dryRun=true`},
		},
		{
			name:       "dry run without a reader",
			opts:       options{dryRun: true},
			wantOutput: []string{`msg="could not check the cluster for AICR helm releases" dryRun=true`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			c := f.cleaner(tt.opts)
			c.helm = nil
			if tt.inv != nil {
				c.readRecords = tt.inv.read
			}

			err := c.run(context.Background(), confirmed)

			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("run() error = %v", err)
				}
				if !f.namespaceExists(t, "gpu-operator") {
					t.Error("namespace deletion ran without helm")
				}
			} else {
				errorstest.WantError(t, err, tt.wantCode, tt.wantErr)
				if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
					t.Errorf("run mutated the cluster: %q", got)
				}
			}
			f.wantOutput(t, tt.wantOutput...)
			for _, line := range tt.wantAbsent {
				if strings.Contains(f.out.String(), line) {
					t.Errorf("output has %q\noutput:\n%s", line, f.out.String())
				}
			}
		})
	}
}

const skipNamespacesNoReleases = `level=WARN msg="skipping namespace deletion, since deleting a namespace with no helm release list could orphan releases in it"`

func TestRunHelmListFailure(t *testing.T) {
	tests := []struct {
		name         string
		opts         options
		listErr      error
		listFailures int
		wantCalls    int
		wantCode     errors.ErrorCode // empty for success
		wantCRDs     int
		wantOutput   []string
	}{
		{
			name:      "a timeout fails closed with its code",
			opts:      options{assumeYes: true},
			listErr:   errors.New(errors.ErrCodeTimeout, "helm list did not finish"),
			wantCalls: defaults.ClusterCleanupHelmListAttempts,
			wantCode:  errors.ErrCodeTimeout,
			wantCRDs:  len(clusterCRDs()),
		},
		{
			name:      "another failure is retried and fails closed as internal",
			opts:      options{assumeYes: true},
			listErr:   errors.New(errors.ErrCodeInternal, "helm list failed: kubernetes cluster unreachable"),
			wantCalls: defaults.ClusterCleanupHelmListAttempts,
			wantCode:  errors.ErrCodeInternal,
			wantCRDs:  len(clusterCRDs()),
		},
		{
			name:      "--keep-crds fails closed too",
			opts:      options{assumeYes: true, keepCRDs: true},
			listErr:   errors.New(errors.ErrCodeTimeout, "helm list did not finish"),
			wantCalls: defaults.ClusterCleanupHelmListAttempts,
			wantCode:  errors.ErrCodeTimeout,
			wantCRDs:  len(clusterCRDs()),
		},
		{
			name:       "--dry-run reports what it would delete",
			opts:       options{dryRun: true},
			listErr:    errors.New(errors.ErrCodeTimeout, "helm list did not finish"),
			wantCRDs:   len(clusterCRDs()),
			wantOutput: []string{`level=WARN msg="could not list helm releases, skipping helm uninstall"`, skipNamespacesNoReleases},
		},
		{
			name:         "a transient failure is retried",
			opts:         options{assumeYes: true},
			listErr:      errors.New(errors.ErrCodeTimeout, "helm list did not finish"),
			listFailures: 1,
			wantCRDs:     2, // the two outside aicrCRDGroups
			wantOutput:   []string{`level=WARN msg="could not list helm releases, retrying" attempt=1`, `msg="AICR cleanup complete"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = clusterReleases()
			f.helm.listErr = tt.listErr
			f.helm.listFailures = tt.listFailures

			err := f.cleaner(tt.opts).run(context.Background(), confirmed)

			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
					t.Errorf("run mutated the cluster without a release list: %q", got)
				}
				if f.helm.listCalls != tt.wantCalls {
					t.Errorf("helm list calls = %d, want %d", f.helm.listCalls, tt.wantCalls)
				}
			} else if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if got := f.crdNames(t); len(got) != tt.wantCRDs {
				t.Errorf("remaining CRDs = %q, want %d", got, tt.wantCRDs)
			}
			if tt.listFailures == 0 && !f.namespaceExists(t, "gpu-operator") {
				t.Error("namespace deletion ran without a release list")
			}
			f.wantOutput(t, tt.wantOutput...)
		})
	}
}

func TestRunCanceledDuringHelmListRetries(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.helm.listErr = errors.New(errors.ErrCodeTimeout, "helm list did not finish")
	f.helm.onList = cancel

	err := f.cleaner(options{assumeYes: true}).run(ctx, confirmed)

	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if f.helm.listCalls != 1 {
		t.Errorf("helm list calls = %d, want 1", f.helm.listCalls)
	}
	if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
		t.Errorf("canceled run mutated the cluster: %q", got)
	}
}

// A cancel during the wait between helm list attempts ends the wait at once.
func TestRunCanceledDuringHelmListRetryWait(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.helm.listErr = errors.New(errors.ErrCodeTimeout, "helm list did not finish")
	f.helm.onList = func() { time.AfterFunc(20*time.Millisecond, cancel) }
	c := f.cleaner(options{assumeYes: true})
	c.helmListRetryWait = time.Minute

	start := time.Now()
	err := c.run(ctx, confirmed)

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("run() returned after %v, want it to stop waiting when canceled", elapsed)
	}
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if f.helm.listCalls != 1 {
		t.Errorf("helm list calls = %d, want 1", f.helm.listCalls)
	}
}

func TestRunReportsIncompleteCleanup(t *testing.T) {
	uninstallErr := errors.WrapWithContext(errors.ErrCodeInternal,
		"helm uninstall failed: failed to delete release: gpu-operator", errors.New(errors.ErrCodeInternal, "exit status 1"),
		map[string]any{"stderr": "uninstall: Failed to purge the release\n" +
			`no matches for kind "ClusterPolicy" in version "nvidia.com/v1"` +
			"\nError: failed to delete release: gpu-operator"})
	// The namespace controller cannot finish, so the namespace stays marked
	// for deletion.
	stickNamespaces := func(f *fixture) {
		f.kube.PrependReactor("delete", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
			name := action.(k8stesting.DeleteAction).GetName()
			obj, err := f.kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("namespaces"), "", name)
			if err != nil {
				return true, nil, err
			}
			ns := obj.(*corev1.Namespace)
			ns.DeletionTimestamp = &metav1.Time{Time: time.Now()}
			return true, nil, f.kube.Tracker().Update(corev1.SchemeGroupVersion.WithResource("namespaces"), ns, "")
		})
	}
	tests := []struct {
		name       string
		opts       options
		setup      func(*fixture)
		wantErr    []string
		wantOutput []string
	}{
		{
			name:       "clean run",
			opts:       options{assumeYes: true},
			wantOutput: []string{`msg="AICR cleanup complete"`},
		},
		{
			name: "failed uninstall",
			opts: options{assumeYes: true},
			setup: func(f *fixture) {
				f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": uninstallErr}
			},
			wantErr: []string{"helm uninstall failed for gpu-operator/gpu-operator"},
			wantOutput: []string{
				`msg="helm uninstall failed" release=gpu-operator namespace=gpu-operator`,
				`stderr="\n  helm| uninstall: Failed to purge the release\n  helm| no matches for kind \"ClusterPolicy\" in version \"nvidia.com/v1\""`,
				`msg="AICR cleanup incomplete, see the warnings above" failedUninstalls=[gpu-operator/gpu-operator] stillTerminating=[]`,
			},
		},
		{
			name:    "namespace still terminating",
			opts:    options{assumeYes: true, keepCRDs: true},
			setup:   stickNamespaces,
			wantErr: []string{"still terminating: ", "namespace/gpu-operator"},
			wantOutput: []string{
				`msg="namespace still terminating" namespace=gpu-operator`,
				`msg="AICR cleanup incomplete, see the warnings above" failedUninstalls=[]`,
			},
		},
		{
			name: "namespace delete refused",
			opts: options{assumeYes: true, keepCRDs: true},
			setup: func(f *fixture) {
				f.kube.PrependReactor("delete", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if name := action.(k8stesting.DeleteAction).GetName(); name == "gpu-operator" {
						return true, nil, apierrors.NewForbidden(corev1.Resource("namespaces"), name, stderrors.New("denied"))
					}
					return false, nil, nil
				})
			},
			wantErr: []string{"not marked for deletion: namespace/gpu-operator"},
			wantOutput: []string{
				`msg="namespace still exists and is not marked for deletion" namespace=gpu-operator`,
				`notMarkedForDeletion=[namespace/gpu-operator]`,
			},
		},
		{
			name: "namespace read-back fails",
			opts: options{assumeYes: true, keepCRDs: true},
			setup: func(f *fixture) {
				// Pass the Get before the delete, so the delete is sent and
				// only the final read-back fails.
				gets := 0
				f.kube.PrependReactor("get", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.(k8stesting.GetAction).GetName() != "gpu-operator" {
						return false, nil, nil
					}
					gets++
					if gets == 1 {
						return false, nil, nil
					}
					return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
				})
			},
			wantErr: []string{"not confirmed gone: namespace/gpu-operator"},
			wantOutput: []string{
				`stillTerminating=[] notMarkedForDeletion=[] notConfirmedGone=[namespace/gpu-operator]`,
			},
		},
		{
			name: "CRD list fails",
			opts: options{assumeYes: true},
			setup: func(f *fixture) {
				f.dyn.PrependReactor("list", crdGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
				})
			},
			wantErr: []string{"skipped: CRD deletion: listing CRDs failed ([INTERNAL] list CRDs: apiserver restarting)"},
			wantOutput: []string{
				`skipped="[CRD deletion: listing CRDs failed ([INTERNAL] list CRDs: apiserver restarting)]"`,
			},
		},
		{
			name: "artifact sweep list fails",
			opts: options{assumeYes: true},
			setup: func(f *fixture) {
				f.dyn.PrependReactor("list", clusterRoleBindingGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
				})
			},
			wantErr: []string{"skipped: validator artifact sweep of clusterrolebindings: listing failed (apiserver restarting)"},
			wantOutput: []string{
				`skipped="[validator artifact sweep of clusterrolebindings: listing failed (apiserver restarting)]"`,
			},
		},
		{
			name: "namespaced artifact sweep list fails",
			opts: options{assumeYes: true, keepNamespaces: true},
			setup: func(f *fixture) {
				f.dyn.PrependReactor("list", jobGVR.Resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
					if action.GetNamespace() == defaults.ValidationNamespace {
						return true, nil, apierrors.NewForbidden(jobGVR.GroupResource(), "", stderrors.New("denied"))
					}
					return false, nil, nil
				})
			},
			wantErr: []string{"skipped: validator artifact sweep of jobs in " + defaults.ValidationNamespace + ": listing failed (",
				"is forbidden"},
			wantOutput: []string{
				`skipped="[validator artifact sweep of jobs in ` + defaults.ValidationNamespace + `: listing failed (`,
			},
		},
		{
			name: "check namespace list fails",
			opts: options{assumeYes: true},
			setup: func(f *fixture) {
				f.kube.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
				})
			},
			wantErr: []string{"skipped: check namespace sweep: listing namespaces failed (apiserver restarting)"},
			wantOutput: []string{
				`skipped="[check namespace sweep: listing namespaces failed (apiserver restarting)]"`,
			},
		},
		{
			name: "dry run never fails on a skipped list",
			opts: options{dryRun: true},
			setup: func(f *fixture) {
				f.dyn.PrependReactor("list", crdGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
				})
			},
			wantOutput: []string{`msg="AICR cleanup complete" dryRun=true`},
		},
		{
			name:       "dry run never fails on what it would leave",
			opts:       options{dryRun: true},
			setup:      stickNamespaces,
			wantOutput: []string{`msg="AICR cleanup complete" dryRun=true`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = clusterReleases()
			if tt.setup != nil {
				tt.setup(f)
			}

			err := f.cleaner(tt.opts).run(context.Background(), confirmed)

			if len(tt.wantErr) == 0 {
				if err != nil {
					t.Fatalf("run() error = %v", err)
				}
			} else {
				for _, want := range tt.wantErr {
					errorstest.WantError(t, err, errors.ErrCodeInternal, want)
				}
				if strings.Contains(f.out.String(), `msg="AICR cleanup complete"`) {
					t.Errorf("run reported complete\noutput:\n%s", f.out.String())
				}
			}
			f.wantOutput(t, tt.wantOutput...)
		})
	}
}

// TestRemainingFailedReleasesKeepsReleasesWhenCanceled covers the fail-safe
// direction: a canceled run must not report a failed release as gone, which
// would let phase 3 delete its CRDs and phase 4 its namespace.
func TestRemainingFailedReleasesKeepsReleasesWhenCanceled(t *testing.T) {
	f := newFixture(nil)
	f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}}
	// A real canceled run fails helm list, which fakeHelm only does when told.
	f.helm.listErr = context.Canceled
	c := f.cleaner(options{assumeYes: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got := c.remainingFailedReleases(ctx, []string{"gpu-operator/gpu-operator"})

	if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(got, want) {
		t.Errorf("remainingFailedReleases after cancel = %q, want %q", got, want)
	}
}

func TestRunFailedUninstallBlocksCRDDeletion(t *testing.T) {
	uninstallErr := errors.New(errors.ErrCodeInternal, "helm uninstall failed: pre-delete hook failed")
	tests := []struct {
		name       string
		opts       options
		purged     bool
		listErr    error // makes every list after the first fail
		wantCRDs   int
		wantErr    string
		wantOutput string
	}{
		{
			name:       "release record remains",
			wantCRDs:   len(clusterCRDs()),
			wantErr:    "CRDs and the namespaces of gpu-operator/gpu-operator kept",
			wantOutput: `msg="keeping CRDs and the namespaces of releases whose uninstall failed, since they are still installed. Fix the uninstall failure and re-run cleanup" releases=[gpu-operator/gpu-operator]`,
		},
		{
			name:       "--keep-crds still keeps the namespace",
			opts:       options{keepCRDs: true},
			wantCRDs:   len(clusterCRDs()),
			wantErr:    "CRDs and the namespaces of gpu-operator/gpu-operator kept",
			wantOutput: `msg="keeping namespace that holds helm releases whose uninstall failed" namespace=gpu-operator`,
		},
		{
			name:       "helm purged the record",
			purged:     true,
			wantCRDs:   2, // the two outside aicrCRDGroups
			wantOutput: `msg=deleting resource=customresourcedefinitions name=clusterpolicies.nvidia.com`,
		},
		{
			name:       "the check fails",
			listErr:    errors.New(errors.ErrCodeInternal, "helm list failed"),
			wantCRDs:   len(clusterCRDs()),
			wantErr:    "CRDs and the namespaces of gpu-operator/gpu-operator kept",
			wantOutput: `msg="keeping CRDs and the namespaces of releases whose uninstall failed, since cleanup could not check whether they are gone" releases=[gpu-operator/gpu-operator]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = clusterReleases()
			f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": uninstallErr}
			f.helm.purgeOnFailure = tt.purged
			f.helm.onList = func() {
				if f.helm.listCalls > 1 {
					f.helm.listErr = tt.listErr
				}
			}

			opts := tt.opts
			opts.assumeYes = true
			err := f.cleaner(opts).run(context.Background(), confirmed)

			errorstest.WantError(t, err, errors.ErrCodeInternal, "helm uninstall failed for gpu-operator/gpu-operator")
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			}
			if got := f.crdNames(t); len(got) != tt.wantCRDs {
				t.Errorf("remaining CRDs = %q, want %d", got, tt.wantCRDs)
			}
			// gpu-operator holds the failed release; skyhook held one uninstalled.
			kept := tt.wantErr != ""
			if got := f.namespaceExists(t, "gpu-operator"); got != kept {
				t.Errorf("namespace gpu-operator exists = %v, want %v", got, kept)
			}
			if f.namespaceExists(t, "skyhook") {
				t.Error("namespace skyhook, with no failed release, was kept")
			}
			if kept {
				f.wantOutput(t, `msg="keeping namespace that holds helm releases whose uninstall failed" namespace=gpu-operator releases=[gpu-operator]`)
			}
			f.wantOutput(t, tt.wantOutput)
		})
	}
}

func TestRunReportsStuckValidationNamespace(t *testing.T) {
	f := newFixture([]runtime.Object{namespace(defaults.ValidationNamespace)})
	f.kube.PrependReactor("delete", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj, err := f.kube.Tracker().Get(corev1.SchemeGroupVersion.WithResource("namespaces"), "", action.(k8stesting.DeleteAction).GetName())
		if err != nil {
			return true, nil, err
		}
		ns := obj.(*corev1.Namespace)
		ns.DeletionTimestamp = &metav1.Time{Time: time.Now()}
		return true, nil, f.kube.Tracker().Update(corev1.SchemeGroupVersion.WithResource("namespaces"), ns, "")
	})

	// --keep-crds and no releases leave phase 2's namespace as the only one deleted.
	err := f.cleaner(options{assumeYes: true, keepCRDs: true}).run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal, "still terminating: namespace/"+defaults.ValidationNamespace)
}

// Without helm, a release record in defaults.ValidationNamespace, which a
// --data overlay can place there, stops cleanup before phase 2 deletes it.
func TestRunWithoutHelmChecksValidationNamespace(t *testing.T) {
	for _, keepCRDs := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepCRDs=%v", keepCRDs), func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			c := f.cleaner(options{assumeYes: true, keepCRDs: keepCRDs})
			c.helm = nil
			c.setScope(testNamespaces, nil)
			inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {Components: map[string][]inventory.Record{
					"gpu-operator": {helmRecord("gpu-operator", defaults.ValidationNamespace)},
				}},
			}}
			c.readRecords = inv.read

			err := c.run(context.Background(), confirmed)

			errorstest.WantError(t, err, errors.ErrCodeUnavailable, "("+defaults.ValidationNamespace+"/gpu-operator)")
			if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
				t.Errorf("run mutated the cluster: %q", got)
			}
		})
	}
}

// CRDs kept for a failed release still get the dead-conversion-webhook
// warning, and namespace deletion is skipped rather than left to hang.
func TestRunWarnsDeadWebhooksOfCRDsKeptForFailedRelease(t *testing.T) {
	f := newFixture(nil, webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.helm.releases = clusterReleases()
	f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}

	err := f.cleaner(options{assumeYes: true, keepNamespaces: true}).run(context.Background(), confirmed)

	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	f.wantOutput(t, "name=dynamographdeployments.nvidia.com service=dynamo-system/op")
}

// A namespace serving a kept CRD's conversion webhook is kept, by phase 2 or
// phase 4, since deleting it would leave the CRD's webhook dead and later
// namespace deletions hanging.
func TestRunKeepsNamespaceServingKeptCRDWebhook(t *testing.T) {
	tests := []struct {
		name      string
		serviceNS string
		wantKept  string
		wantGone  string
		wantLine  string
	}{
		{
			name:      "aicr-validation, which phase 2 deletes",
			serviceNS: defaults.ValidationNamespace,
			wantKept:  defaults.ValidationNamespace,
			wantGone:  "skyhook",
			wantLine: `msg="keeping namespace that serves a kept CRD's conversion webhook, removing its aicr validate objects" ` +
				`namespace=` + defaults.ValidationNamespace + ` crds=[dynamographdeployments.nvidia.com]`,
		},
		{
			name:      "a namespace phase 4 deletes",
			serviceNS: "skyhook",
			wantKept:  "skyhook",
			wantGone:  defaults.ValidationNamespace,
			wantLine:  `msg="keeping namespace that serves a kept CRD's conversion webhook" namespace=skyhook crds=[dynamographdeployments.nvidia.com]`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhook := webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments")
			if err := unstructured.SetNestedField(webhook.Object, tt.serviceNS,
				"spec", "conversion", "webhook", "clientConfig", "service", "namespace"); err != nil {
				t.Fatal(err)
			}
			f := newFixture([]runtime.Object{
				namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook"),
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: tt.serviceNS}},
			}, webhook)
			f.helm.releases = clusterReleases()
			f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}

			err := f.cleaner(options{assumeYes: true}).run(context.Background(), confirmed)

			errorstest.WantError(t, err, errors.ErrCodeInternal, "helm uninstall failed for gpu-operator/gpu-operator")
			if strings.Contains(err.Error(), "skipped: namespace deletion") {
				t.Errorf("run() error = %v, want namespace deletion not skipped", err)
			}
			if !f.namespaceExists(t, tt.wantKept) {
				t.Errorf("namespace %s, which serves the kept CRD's conversion webhook, was deleted", tt.wantKept)
			}
			if f.namespaceExists(t, tt.wantGone) {
				t.Errorf("namespace %s was kept", tt.wantGone)
			}
			f.wantOutput(t, tt.wantLine)
		})
	}
}

// A dry run, which skips nothing, still says that namespace deletion would be.
func TestRunDryRunReportsUncheckedWebhooks(t *testing.T) {
	f := newFixture([]runtime.Object{namespace("gpu-operator")},
		webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "op", nil)
	})

	if err := f.cleaner(options{dryRun: true, keepCRDs: true}).run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	f.wantOutput(t, `level=WARN msg="skipping namespace deletion, since the conversion webhooks of kept CRDs could not be checked" dryRun=true`)
}

// A kept CRD's conversion webhook that cleanup cannot check, because the CRDs
// cannot be listed or its Service cannot be read, may be dead, so no
// namespace is deleted.
func TestRunSkipsNamespaceDeletionWhenWebhookCheckFails(t *testing.T) {
	tests := []struct {
		name     string
		react    func(*fixture)
		wantErr  string
		wantLine string
	}{
		{
			name: "CRD list fails",
			react: func(f *fixture) {
				f.dyn.PrependReactor("list", crdGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewServiceUnavailable("apiserver unavailable")
				})
			},
			wantErr: "skipped: namespace deletion: could not check the conversion webhooks of kept CRDs (",
			wantLine: `level=WARN msg="keeping namespace, since the conversion webhooks of kept CRDs could not be checked, ` +
				`removing its aicr validate objects" namespace=` + defaults.ValidationNamespace,
		},
		{
			name: "Service namespace read forbidden",
			react: func(f *fixture) {
				svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "dynamo-system"}}
				if _, err := f.kube.CoreV1().Services("dynamo-system").Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
					t.Fatalf("create service: %v", err)
				}
				f.kube.PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "dynamo-system", nil)
				})
			},
			wantErr: "skipped: namespace deletion: could not check the conversion webhooks of kept CRDs (",
		},
		{
			name: "Service read forbidden",
			react: func(f *fixture) {
				f.kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "op", nil)
				})
			},
			wantErr: "skipped: namespace deletion: could not check the conversion webhooks of kept CRDs (",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture([]runtime.Object{namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook")},
				webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
			f.helm.releases = clusterReleases()
			f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}
			tt.react(f)

			err := f.cleaner(options{assumeYes: true}).run(context.Background(), confirmed)

			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			for _, a := range f.kube.Actions() {
				if a.GetVerb() == "delete" && a.GetResource().Resource == "namespaces" {
					t.Errorf("deleted namespace %q with the kept CRDs' conversion webhooks unchecked", a.(k8stesting.DeleteAction).GetName())
				}
			}
			if tt.wantLine != "" {
				f.wantOutput(t, tt.wantLine)
			}
		})
	}
}

// A webhook Service still readable in a namespace being deleted goes once
// the namespace finishes terminating, so its webhook counts as dead.
func TestRunSkipsNamespaceDeletionBehindWebhookInTerminatingNamespace(t *testing.T) {
	deleting := namespace("dynamo-system")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	f := newFixture([]runtime.Object{
		namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook"), deleting,
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "dynamo-system"}},
	}, webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.helm.releases = clusterReleases()
	f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}

	err := f.cleaner(options{assumeYes: true}).run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal,
		"skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone")
	for _, a := range f.kube.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "namespaces" {
			t.Errorf("deleted namespace %q behind a webhook whose Service is going", a.(k8stesting.DeleteAction).GetName())
		}
	}
	f.wantOutput(t, `msg="kept CRD converts through a webhook whose Service is in a namespace being deleted`)
}

// A conversion Service whose namespace object is gone is going too.
func TestRunSkipsNamespaceDeletionBehindWebhookInMissingNamespace(t *testing.T) {
	f := newFixture([]runtime.Object{
		namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook"),
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "dynamo-system"}},
	}, webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.helm.releases = clusterReleases()
	f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}

	err := f.cleaner(options{assumeYes: true}).run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal,
		"skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone")
	for _, a := range f.kube.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "namespaces" {
			t.Errorf("deleted namespace %q behind a webhook whose namespace is gone", a.(k8stesting.DeleteAction).GetName())
		}
	}
}

// A kept CRD whose conversion Service is live, outside any namespace phase 2
// deletes, does not stop phase 4.
func TestRunDeletesNamespacesBehindLiveWebhook(t *testing.T) {
	f := newFixture([]runtime.Object{
		namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook"), namespace("dynamo-system"),
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "dynamo-system"}},
	}, webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.helm.releases = clusterReleases()
	f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}

	err := f.cleaner(options{assumeYes: true}).run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal, "helm uninstall failed for gpu-operator/gpu-operator")
	if strings.Contains(err.Error(), "skipped: namespace deletion") {
		t.Errorf("run() error = %v, want namespace deletion not skipped", err)
	}
	if f.namespaceExists(t, "skyhook") {
		t.Error("namespace skyhook was kept behind a live conversion webhook")
	}
}

// Without --keep-namespaces, a dead webhook on a CRD kept for a failed release
// skips namespace deletion, which would otherwise hang Terminating, in phase
// 2 as in phase 4.
func TestRunSkipsNamespaceDeletionBehindDeadWebhook(t *testing.T) {
	f := newFixture([]runtime.Object{namespace(defaults.ValidationNamespace), namespace("gpu-operator")},
		webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.helm.releases = clusterReleases()
	f.helm.uninstallErrs = map[string]error{"gpu-operator/gpu-operator": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}

	err := f.cleaner(options{assumeYes: true}).run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal,
		"skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone")
	for _, a := range f.kube.Actions() {
		if a.GetVerb() == "delete" && a.GetResource().Resource == "namespaces" {
			t.Errorf("deleted namespace %q behind a dead conversion webhook", a.(k8stesting.DeleteAction).GetName())
		}
	}
	f.wantOutput(t, `level=WARN msg="keeping namespace, since a kept CRD converts through a webhook whose Service is gone, `+
		`removing its aicr validate objects" namespace=`+defaults.ValidationNamespace)
}

// A kept CRD whose deletion stalled behind its dead webhook is not recovered
// by reinstalling its operator, so the warning names what does recover it.
func TestRunAdvisesFinishingStalledDeletionOfKeptCRD(t *testing.T) {
	stalled := webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments")
	now := metav1.Now()
	stalled.SetDeletionTimestamp(&now)
	stalled.SetFinalizers([]string{"customresourcecleanup.apiextensions.k8s.io"})
	f := newFixture([]runtime.Object{namespace(defaults.ValidationNamespace)}, stalled)

	err := f.cleaner(options{assumeYes: true, keepCRDs: true}).run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal,
		"skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone")
	f.wantOutput(t, `level=WARN msg="kept CRD is terminating and converts through a webhook whose Service is gone, `+
		`so deleting any namespace hangs until the CRD is gone. Reinstalling its operator does not recover it. `+
		`Once nothing depends on its instances, set its conversion strategy to None and remove its webhook in one update, `+
		`which lets the API server delete them, then remove their finalizers, or re-run cleanup without what keeps it" `+
		`name=dynamographdeployments.nvidia.com service=dynamo-system/op`)
	if strings.Contains(f.out.String(), "Reinstall the operator") {
		t.Errorf("advised reinstalling the operator of a terminating CRD:\n%s", f.out.String())
	}
}

// Every CRD phase 3 keeps, whether under --keep-crds or by --exclude-crd,
// gets the webhook protection a CRD kept for a failed release gets, and a
// CRD phase 3 deletes gets none.
func TestRunProtectsNamespacesBehindWebhooksOfKeptCRDs(t *testing.T) {
	const deadReason = "skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone"
	tests := []struct {
		name      string
		opts      options
		serviceNS string // empty for a webhook Service that is gone
		wantErr   string // empty for success
		wantKept  []string
		wantGone  []string
	}{
		{
			name:    "--keep-crds, webhook Service gone",
			opts:    options{keepCRDs: true},
			wantErr: deadReason,
		},
		{
			name:      "--keep-crds, webhook served from skyhook",
			opts:      options{keepCRDs: true},
			serviceNS: "skyhook",
			wantKept:  []string{"skyhook"},
			wantGone:  []string{defaults.ValidationNamespace, "gpu-operator"},
		},
		{
			name:    "--exclude-crd, webhook Service gone",
			opts:    options{excludeCRD: []string{"dynamographdeployments"}},
			wantErr: deadReason,
		},
		{
			name:      "--exclude-crd, webhook served from skyhook",
			opts:      options{excludeCRD: []string{"dynamographdeployments"}},
			serviceNS: "skyhook",
			wantKept:  []string{"skyhook"},
			wantGone:  []string{defaults.ValidationNamespace, "gpu-operator"},
		},
		{
			name:      "--exclude-crd of another CRD, webhook CRD deleted",
			opts:      options{excludeCRD: []string{"clusterpolicies"}},
			serviceNS: "skyhook",
			wantGone:  []string{defaults.ValidationNamespace, "gpu-operator", "skyhook"},
		},
		{
			name:     "--exclude-crd of another CRD, dead webhook CRD deleted",
			opts:     options{excludeCRD: []string{"clusterpolicies"}},
			wantGone: []string{defaults.ValidationNamespace, "gpu-operator", "skyhook"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhook := webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments")
			objs := []runtime.Object{namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook")}
			if tt.serviceNS != "" {
				if err := unstructured.SetNestedField(webhook.Object, tt.serviceNS,
					"spec", "conversion", "webhook", "clientConfig", "service", "namespace"); err != nil {
					t.Fatal(err)
				}
				objs = append(objs, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: tt.serviceNS}})
			}
			f := newFixture(objs, webhook, crd("clusterpolicies.nvidia.com", "nvidia.com"))
			f.helm.releases = clusterReleases()
			opts := tt.opts
			opts.assumeYes = true

			err := f.cleaner(opts).run(context.Background(), confirmed)

			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
				for _, a := range f.kube.Actions() {
					if a.GetVerb() == "delete" && a.GetResource().Resource == "namespaces" {
						t.Errorf("deleted namespace %q behind a kept CRD's dead conversion webhook", a.(k8stesting.DeleteAction).GetName())
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("run() error = %v, want nil", err)
			}
			for _, ns := range tt.wantKept {
				if !f.namespaceExists(t, ns) {
					t.Errorf("namespace %s, which serves a kept CRD's conversion webhook, was deleted", ns)
				}
			}
			for _, ns := range tt.wantGone {
				if f.namespaceExists(t, ns) {
					t.Errorf("namespace %s was kept", ns)
				}
			}
		})
	}
}

// Helm stamps the Service of a kept CRD's conversion webhook with the release
// that installed it. When phase 1 uninstalls that release, cleanup warns
// before the prompt, under --keep-namespaces too, and a dry run, which
// uninstalls nothing, treats the webhook as gone, so it shows the dead webhook
// and the namespace deletion the real run skips. helm uninstall keeps what the
// release's stored manifest marks with a helm.sh/resource-policy of any value,
// whatever the live annotations say, so a Service kept that way is checked
// live.
func TestRunPredictsWebhooksPhase1Uninstalls(t *testing.T) {
	const (
		predicted = `level=WARN msg="kept CRD converts through a webhook whose Service a release phase 1 uninstalls installed, ` +
			`so once phase 1 runs, deleting any namespace hangs until its operator is reinstalled. `
		adviceSkip = predicted + `Cleanup will skip namespace deletion"`
		adviceKeep = predicted + `Reinstall the operator before deleting any namespace"`
		deadKeep   = `level=WARN msg="kept CRD converts through a webhook whose Service is gone, so deleting any namespace hangs ` +
			`until its operator is reinstalled. Reinstall the operator before deleting any namespace"`
		predictedAttrs = `name=dynamographdeployments.nvidia.com service=skyhook/op release=skyhook/nodewright`
		skipped        = `level=WARN msg="skipping namespace deletion, since a kept CRD converts through a webhook whose Service is gone"`
		phase4         = `msg="phase 4: deleting AICR component and check namespaces"`
		excluded       = "dynamographdeployments"
		unreadable     = `level=WARN msg="could not read the manifest of a release phase 1 uninstalls, so cleanup cannot tell before phase 1 ` +
			`whether it removes the conversion webhook of a kept CRD" dryRun=true release=skyhook/nodewright`
	)
	byNodewright := map[string]string{helmReleaseNameAnnotation: "nodewright", helmReleaseNamespaceAnnotation: "skyhook"}
	withPolicy := func(policy string) map[string]string {
		return map[string]string{
			helmReleaseNameAnnotation: "nodewright", helmReleaseNamespaceAnnotation: "skyhook", helmResourcePolicyAnnotation: policy,
		}
	}
	svc := manifestDoc("v1", "Service", "op", nil)
	svcPolicy := func(policy string) string { return manifestDoc("v1", "Service", "op", &policy) }
	crdDoc := manifestDoc("apiextensions.k8s.io/v1", "CustomResourceDefinition", "dynamographdeployments.nvidia.com", nil)
	keep := "keep"
	keptCRDDoc := manifestDoc("apiextensions.k8s.io/v1", "CustomResourceDefinition", "dynamographdeployments.nvidia.com", &keep)
	tests := []struct {
		name        string
		opts        options
		annotations map[string]string
		crdAnnots   map[string]string // annotations on the kept CRD
		manifest    string            // nodewright's stored manifest, svc if empty
		manifestErr error
		managed     bool // a controller manages nodewright
		failUninst  bool // nodewright's uninstall fails
		removeSvc   bool // nodewright's uninstall removes the Service
		wantPredict bool
		wantUnread  bool   // warned that nodewright's manifest is unreadable
		wantErr     string // empty for success
	}{
		{name: "--keep-crds --dry-run", opts: options{keepCRDs: true, dryRun: true}, annotations: byNodewright, wantPredict: true},
		{name: "--exclude-crd --dry-run", opts: options{excludeCRD: []string{excluded}, dryRun: true}, annotations: byNodewright, wantPredict: true},
		{
			name: "--keep-crds, the uninstall removes the Service", opts: options{keepCRDs: true}, annotations: byNodewright,
			removeSvc: true, wantPredict: true,
			wantErr: "skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone",
		},
		{
			name: "--keep-crds, the uninstall fails and the Service stays", opts: options{keepCRDs: true}, annotations: byNodewright,
			failUninst: true, wantPredict: true, wantErr: "helm uninstall failed for skyhook/nodewright",
		},
		{
			name: "--keep-crds --keep-namespaces --dry-run", opts: options{keepCRDs: true, keepNamespaces: true, dryRun: true},
			annotations: byNodewright, wantPredict: true,
		},
		{
			name: "--keep-crds --keep-namespaces, the uninstall removes the Service", opts: options{keepCRDs: true, keepNamespaces: true},
			annotations: byNodewright, removeSvc: true, wantPredict: true,
		},
		{name: "CRD deleted, --dry-run", opts: options{dryRun: true}, annotations: byNodewright},
		{name: "--exclude-crd of another CRD --dry-run", opts: options{excludeCRD: []string{"clusterpolicies"}, dryRun: true}, annotations: byNodewright},
		{
			name: "release of that name in another namespace", opts: options{keepCRDs: true, dryRun: true},
			annotations: map[string]string{helmReleaseNameAnnotation: "nodewright", helmReleaseNamespaceAnnotation: "default"},
		},
		{
			name: "another release in that namespace", opts: options{keepCRDs: true, dryRun: true},
			annotations: map[string]string{helmReleaseNameAnnotation: "other", helmReleaseNamespaceAnnotation: "skyhook"},
		},
		{
			name: "release in an excluded namespace", opts: options{keepCRDs: true, excludeNS: []string{"skyhook"}, dryRun: true},
			annotations: byNodewright,
		},
		{
			name: "release in a namespace AICR does not own", opts: options{keepCRDs: true, dryRun: true},
			annotations: map[string]string{helmReleaseNameAnnotation: "unrelated", helmReleaseNamespaceAnnotation: "default"},
		},
		{
			name: "release AICR does not own", opts: options{keepCRDs: true, dryRun: true},
			annotations: map[string]string{helmReleaseNameAnnotation: "team-app", helmReleaseNamespaceAnnotation: "nodewright"},
		},
		{name: "release a controller manages", opts: options{keepCRDs: true, dryRun: true}, annotations: byNodewright, managed: true},
		{name: "no release annotations", opts: options{keepCRDs: true, dryRun: true}},
		{name: "stored resource-policy keep", opts: options{keepCRDs: true, dryRun: true}, annotations: withPolicy("keep"), manifest: svcPolicy("keep")},
		{name: "stored resource-policy Keep", opts: options{keepCRDs: true, dryRun: true}, annotations: withPolicy("Keep"), manifest: svcPolicy("Keep")},
		{name: "stored resource-policy delete", opts: options{keepCRDs: true, dryRun: true}, annotations: withPolicy("delete"), manifest: svcPolicy("delete")},
		{name: "stored resource-policy empty", opts: options{keepCRDs: true, dryRun: true}, annotations: withPolicy(""), manifest: svcPolicy("")},
		{
			name: "stored resource-policy removed from the live Service", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, manifest: svcPolicy("keep"),
		},
		{
			name: "resource-policy only on the live Service", opts: options{keepCRDs: true, dryRun: true},
			annotations: withPolicy("keep"), wantPredict: true,
		},
		{
			name: "Service the stored manifest no longer has", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, manifest: manifestDoc("v1", "Service", "other", nil),
		},
		{
			name: "manifest read fails", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, crdAnnots: byNodewright, manifestErr: errors.New(errors.ErrCodeTimeout, "helm get manifest did not finish"), wantUnread: true,
		},
		{
			name: "malformed manifest", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, manifest: "kind: [", wantUnread: true,
		},
		// A CRD the stored manifest has without helm.sh/resource-policy
		// normally goes with the release, so it is left to the live check.
		{
			name: "CRD the uninstalled release templates", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, crdAnnots: byNodewright, manifest: svc + crdDoc,
		},
		{
			name: "CRD the uninstalled release templates, --keep-namespaces", opts: options{keepCRDs: true, keepNamespaces: true, dryRun: true},
			annotations: byNodewright, crdAnnots: byNodewright, manifest: svc + crdDoc,
		},
		{
			name: "CRD with resource-policy only on the live object", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, crdAnnots: withPolicy("keep"), manifest: svc + crdDoc,
		},
		{
			name: "CRD the stored manifest keeps", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, crdAnnots: byNodewright, manifest: svc + keptCRDDoc, wantPredict: true,
		},
		{
			name: "CRD another release templates", opts: options{keepCRDs: true, dryRun: true},
			annotations: byNodewright, crdAnnots: map[string]string{helmReleaseNameAnnotation: "other", helmReleaseNamespaceAnnotation: "skyhook"},
			wantPredict: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhook := webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments")
			if err := unstructured.SetNestedField(webhook.Object, "skyhook",
				"spec", "conversion", "webhook", "clientConfig", "service", "namespace"); err != nil {
				t.Fatal(err)
			}
			webhook.SetAnnotations(tt.crdAnnots)
			f := newFixture([]runtime.Object{
				namespace(defaults.ValidationNamespace), namespace("gpu-operator"), namespace("skyhook"),
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: "skyhook", Annotations: tt.annotations}},
			}, webhook, crd("clusterpolicies.nvidia.com", "nvidia.com"))
			f.helm.releases = clusterReleases()
			f.helm.manifests = map[string]string{"skyhook/nodewright": cmp.Or(tt.manifest, svc)}
			f.helm.manifestErr = tt.manifestErr
			if tt.failUninst {
				f.helm.uninstallErrs = map[string]error{"skyhook/nodewright": errors.New(errors.ErrCodeInternal, "helm uninstall failed")}
			}
			if tt.removeSvc {
				f.helm.onUninstall = func(rel helmRelease) {
					if rel.Name == "nodewright" {
						if err := f.kube.CoreV1().Services("skyhook").Delete(context.Background(), "op", metav1.DeleteOptions{}); err != nil {
							t.Errorf("delete service: %v", err)
						}
					}
				}
			}
			var atPrompt string
			confirm := func(context.Context, string) bool {
				atPrompt = f.out.String()
				return true
			}

			c := f.cleaner(tt.opts)
			if tt.managed {
				c.owners.set(releaseKey{name: "nodewright", namespace: "skyhook"}, fluxManaged)
			}

			err := c.run(context.Background(), confirm)

			for _, a := range f.kube.Actions() {
				if a.GetVerb() == "get" && a.GetResource().Resource == "services" && a.(k8stesting.GetAction).GetName() != "op" {
					t.Errorf("read Service %q, which no kept CRD converts through", a.(k8stesting.GetAction).GetName())
				}
			}
			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			} else if err != nil {
				t.Fatalf("run() error = %v, want nil", err)
			}
			if tt.failUninst && strings.Contains(err.Error(), "skipped: namespace deletion") {
				t.Errorf("run() error = %v, want the live Service checked and namespace deletion not skipped", err)
			}
			beforePhase1, _, _ := strings.Cut(f.out.String(), "phase 1:")
			if !tt.opts.dryRun {
				beforePhase1 = atPrompt
			}
			advice := adviceSkip
			if tt.opts.keepNamespaces {
				advice = adviceKeep
			}
			if got := strings.Contains(beforePhase1, advice) && strings.Contains(beforePhase1, predictedAttrs); got != tt.wantPredict {
				t.Errorf("warned before the prompt = %v, want %v\noutput:\n%s", got, tt.wantPredict, f.out.String())
			}
			if f.helm.manifestCalls > 1 {
				t.Errorf("read the manifest of one release %d times, want at most once", f.helm.manifestCalls)
			}
			wantWarnings := 0
			if tt.wantUnread {
				wantWarnings = 1
			}
			if got := strings.Count(beforePhase1, unreadable); got != wantWarnings {
				t.Errorf("warned of an unreadable manifest %d times, want %d\noutput:\n%s", got, wantWarnings, f.out.String())
			}
			if !tt.opts.dryRun {
				return
			}
			if tt.wantPredict && tt.opts.keepNamespaces {
				f.wantOutput(t, deadKeep, `msg="AICR cleanup complete" dryRun=true`)
			}
			if tt.wantPredict && !tt.opts.keepNamespaces {
				f.wantOutput(t, skipped, `msg="keeping namespace, since a kept CRD converts through a webhook whose Service is gone, `+
					`removing its aicr validate objects" dryRun=true namespace=`+defaults.ValidationNamespace,
					`msg="AICR cleanup complete" dryRun=true`)
			}
			if ran := strings.Contains(f.out.String(), phase4); ran != (!tt.wantPredict && !tt.opts.keepNamespaces) {
				t.Errorf("phase 4 ran = %v under %s\noutput:\n%s", ran, tt.name, f.out.String())
			}
		})
	}
}

// A run interrupted while reading a release's manifest stops at the prompt and
// does not blame the manifest.
func TestRunInterruptedWhileReadingManifest(t *testing.T) {
	byNodewright := map[string]string{helmReleaseNameAnnotation: "nodewright", helmReleaseNamespaceAnnotation: "skyhook"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kept := webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments")
	kept.SetAnnotations(byNodewright)
	f := newFixture(clusterObjects(), kept)
	f.helm.releases = clusterReleases()
	f.helm.manifestErr = context.Canceled
	f.helm.onManifest = cancel

	err := f.cleaner(options{keepCRDs: true}).run(ctx, func(context.Context, string) bool { return false })

	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	f.wantUntouched(t)
	if strings.Contains(f.out.String(), "could not read the manifest") {
		t.Errorf("warned of an unreadable manifest after an interrupt\noutput:\n%s", f.out.String())
	}
}

// A failed release in defaults.ValidationNamespace, which a --data overlay
// can place there, keeps phase 2 from deleting the namespace and its record.
func TestRunKeepsValidationNamespaceHoldingFailedRelease(t *testing.T) {
	key := defaults.ValidationNamespace + "/gpu-operator"
	for _, keepCRDs := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepCRDs=%v", keepCRDs), func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: defaults.ValidationNamespace}}
			f.helm.uninstallErrs = map[string]error{key: errors.New(errors.ErrCodeInternal, "helm uninstall failed: pre-delete hook failed")}
			c := f.cleaner(options{assumeYes: true, keepCRDs: keepCRDs})
			c.namespaces = sortedUnion(testNamespaces, []string{defaults.ValidationNamespace})

			err := c.run(context.Background(), confirmed)

			errorstest.WantError(t, err, errors.ErrCodeInternal, "CRDs and the namespaces of "+key+" kept")
			if !f.namespaceExists(t, defaults.ValidationNamespace) {
				t.Errorf("namespace %s, which holds the failed release, was deleted", defaults.ValidationNamespace)
			}
			if got := f.crdNames(t); len(got) != len(clusterCRDs()) {
				t.Errorf("remaining CRDs = %q, want all %d", got, len(clusterCRDs()))
			}
		})
	}
}

func TestRunWithoutHelmCanceledDuringRecordRead(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := f.cleaner(options{assumeYes: true})
	c.helm = nil
	c.readRecords = func(context.Context, inventory.Options) (inventory.Releases, error) {
		cancel()
		return inventory.Releases{}, errors.New(errors.ErrCodeInternal, "list secrets failed")
	}

	err := c.run(ctx, confirmed)

	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
		t.Errorf("canceled run mutated the cluster: %q", got)
	}
}

func TestIncompleteSummary(t *testing.T) {
	tests := []struct {
		name      string
		failed    []string
		left      leftovers
		remaining []string
		skipped   []string
		want      string
	}{
		{
			name:      "failed uninstall that blocks CRD deletion",
			failed:    []string{"gpu-operator/gpu-operator"},
			remaining: []string{"gpu-operator/gpu-operator"},
			want: "cleanup incomplete: helm uninstall failed for gpu-operator/gpu-operator; " +
				"CRDs and the namespaces of gpu-operator/gpu-operator kept, since those releases may still be installed",
		},
		{
			name: "each leftover state has its own label",
			left: leftovers{
				terminating: []string{"namespace/a"},
				notMarked:   []string{"namespace/b"},
				unconfirmed: []string{"customresourcedefinitions/c"},
			},
			want: "cleanup incomplete: still terminating: namespace/a; not marked for deletion: namespace/b; not confirmed gone: customresourcedefinitions/c",
		},
		{
			name:    "skipped work",
			skipped: []string{"CRD deletion: listing CRDs failed (timeout)", "check namespace sweep: listing namespaces failed (timeout)"},
			want:    "cleanup incomplete: skipped: CRD deletion: listing CRDs failed (timeout), check namespace sweep: listing namespaces failed (timeout)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := incompleteSummary(tt.failed, tt.left, tt.remaining, tt.skipped); got != tt.want {
				t.Errorf("incompleteSummary() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestHelmFailureCause(t *testing.T) {
	long := strings.Repeat("x", defaults.ClusterCleanupHelmStderrLogLimit)
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"unstructured error", context.Canceled, ""},
		{"no stderr", errors.New(errors.ErrCodeInternal, "boom"), ""},
		{"only the Error block", withStderr("Error: failed to delete release: x\nmore"), ""},
		{"indented Error line", withStderr("cause\n  Error: failed"), "\n  helm| cause"},
		{"Error: inside a cause line", withStderr("cause: Error: inner\nError: outer"), "\n  helm| cause: Error: inner"},
		{"lines before Error", withStderr("  cause one\ncause two\nError: failed"), "\n  helm| cause one\n  helm| cause two"},
		{"no Error line", withStderr("cause"), "\n  helm| cause"},
		{"bounded on a rune boundary", withStderr("é" + long[1:]), "\n  helm| " + long[1:]},
		{"cut at a line start keeps that line", withStderr("aaa\n" + long[5:] + "\nlast"), "\n  helm| " + long[5:] + "\n  helm| last"},
		{"bounded on a line boundary", withStderr("first\n" + long + "\nlast\nError: failed"), "\n  helm| last"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := helmFailureCause(tt.err); got != tt.want {
				t.Errorf("helmFailureCause() = %q, want %q", got, tt.want)
			}
		})
	}
}

func withStderr(stderr string) error {
	return errors.NewWithContext(errors.ErrCodeInternal, "helm uninstall failed", map[string]any{"stderr": stderr})
}

func TestRunCanceled(t *testing.T) {
	f := newFixture(clusterObjects())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := f.cleaner(options{assumeYes: true}).run(ctx, nil)
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
}

func TestReportExclusions(t *testing.T) {
	const nsOnly, crdOnly = "--exclude-ns given without --exclude-crd", "--exclude-crd given without --exclude-ns"
	tests := []struct {
		name       string
		opts       options
		want       []string
		wantNoneOf []string
	}{
		{"none", options{}, nil, []string{nsOnly, crdOnly, "excluding"}},
		{"namespace only", options{excludeNS: []string{"skyhook"}},
			[]string{`msg="excluding namespaces from helm uninstall and namespace deletion" namespaces=[skyhook]`, nsOnly}, []string{crdOnly}},
		{"namespace only with --keep-crds", options{excludeNS: []string{"skyhook"}, keepCRDs: true},
			[]string{`msg="excluding namespaces from helm uninstall and namespace deletion" namespaces=[skyhook]`}, []string{nsOnly, crdOnly}},
		{"crd only", options{excludeCRD: []string{"skyhook.nvidia.com"}},
			[]string{`msg="excluding CRDs" matching=[skyhook.nvidia.com]`, crdOnly}, []string{nsOnly}},
		{"both", options{excludeNS: []string{"skyhook"}, excludeCRD: []string{"skyhook.nvidia.com"}},
			nil, []string{nsOnly, crdOnly}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(nil)
			f.cleaner(tt.opts).reportExclusions()
			f.wantOutput(t, tt.want...)
			for _, line := range tt.wantNoneOf {
				if strings.Contains(f.out.String(), line) {
					t.Errorf("output unexpectedly contains %q\noutput:\n%s", line, f.out.String())
				}
			}
		})
	}
}

func TestDriverManaged(t *testing.T) {
	daemonSet := func(ns, name string) *appsv1.DaemonSet {
		return &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	}
	gpuOperator := []helmRelease{{Name: gpuOperatorRelease, Namespace: "gpu-operator"}}
	tests := []struct {
		name     string
		objs     []runtime.Object
		releases []helmRelease
		vals     map[string]any
		valsErr  error
		noHelm   bool
		want     bool
	}{
		{"driver daemonset in a moved namespace", []runtime.Object{daemonSet("privileged-gpu-operator", driverDaemonSetName)},
			nil, nil, nil, true, true},
		{"other daemonset only", []runtime.Object{daemonSet("gpu-operator", "nvidia-device-plugin-daemonset")},
			gpuOperator, map[string]any{"driver": map[string]any{"enabled": false}}, nil, false, false},
		{"values report driver enabled", nil, gpuOperator,
			map[string]any{"driver": map[string]any{"enabled": true}}, nil, false, true},
		{"nested enabled key is not the driver", nil, gpuOperator,
			map[string]any{"driver": map[string]any{"enabled": false, "rdma": map[string]any{"enabled": true}}}, nil, false, false},
		{"values read fails open", nil, gpuOperator, nil, errors.New(errors.ErrCodeInternal, "boom"), false, false},
		{"no gpu-operator release", nil, []helmRelease{{Name: "other", Namespace: "gpu-operator"}},
			map[string]any{"driver": map[string]any{"enabled": true}}, nil, false, false},
		{"no helm", nil, nil, nil, nil, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(tt.objs)
			f.helm.vals, f.helm.valsErr = tt.vals, tt.valsErr
			c := f.cleaner(options{})
			if tt.noHelm {
				c.helm = nil
			}
			if got := c.driverManaged(context.Background(), tt.releases); got != tt.want {
				t.Errorf("driverManaged() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRunPrintsDriverGuidance(t *testing.T) {
	f := newFixture([]runtime.Object{
		&appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "gpu-operator", Name: driverDaemonSetName}},
	})
	if err := f.cleaner(options{dryRun: true}).run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	const guidance = "gpu-operator manages the NVIDIA kernel driver here, so reboot the GPU nodes"
	if got := strings.Count(f.out.String(), guidance); got != 2 {
		t.Errorf("driver guidance logged %d times, want 2 (before the prompt and after cleanup)\noutput:\n%s", got, f.out.String())
	}
}

func TestCheckNamespacesListFailureIsReported(t *testing.T) {
	f := newFixture([]runtime.Object{namespace("gpu-operator")})
	f.kube.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("apiserver down")
	})

	f.cleaner(options{assumeYes: true}).deleteNamespaces(context.Background(), nil, nil, nil)

	f.wantOutput(t, "could not list namespaces, so per-run check namespaces were not swept", "prefix=gang-scheduling-test-")
	if f.namespaceExists(t, "gpu-operator") {
		t.Error("owned namespaces were not deleted after the check-namespace list failed")
	}
}

func TestDeleteNamespacesSharedNamespaces(t *testing.T) {
	const shared = "openshift-nfd"
	tests := []struct {
		name       string
		releases   []helmRelease
		wantKept   bool
		wantOutput string
	}{
		{"aicr release found", []helmRelease{{Name: "nfd-ocp-olm", Namespace: shared, Status: "deployed"}}, false,
			`msg=deleting resource=namespaces name=` + shared},
		{"aicr release uninstalled with kept history", []helmRelease{{Name: "nfd-ocp-olm", Namespace: shared, Status: helmStatusUninstalled}}, true,
			`msg="keeping shared namespace with no AICR helm release found" namespace=` + shared},
		{"no release found", nil, true,
			`msg="keeping shared namespace with no AICR helm release found" namespace=` + shared},
		{"aicr release elsewhere", []helmRelease{{Name: "nfd-ocp-olm", Namespace: "gpu-operator"}}, true,
			`msg="keeping shared namespace with no AICR helm release found" namespace=` + shared},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture([]runtime.Object{namespace(shared), namespace("gpu-operator")})
			c := f.cleaner(options{assumeYes: true})
			c.namespaces = []string{"gpu-operator", shared}
			c.owners = ownership{names: map[string]bool{"nfd-ocp-olm": true}}

			c.deleteNamespaces(context.Background(), tt.releases, nil, nil)

			if got := f.namespaceExists(t, shared); got != tt.wantKept {
				t.Errorf("namespace %s kept = %v, want %v", shared, got, tt.wantKept)
			}
			if f.namespaceExists(t, "gpu-operator") {
				t.Error("namespace gpu-operator was not deleted")
			}
			f.wantOutput(t, tt.wantOutput)
		})
	}
}

func TestFinalizerRescue(t *testing.T) {
	f := newFixture(
		[]runtime.Object{terminatingNamespace("nodewright"), terminatingNamespace("skyhook")},
		configMap("nodewright", "held", "example.com/hold"),
		configMap("nodewright", "free"),
		configMap("skyhook", "fenced", "example.com/hold"),
	)
	f.kube.PrependReactor("delete", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})

	f.cleaner(options{assumeYes: true, excludeNS: []string{"skyhook"}}).deleteNamespaces(context.Background(), nil, nil, nil)

	finalizers := func(ns, name string) []string {
		obj, err := f.dyn.Resource(configMapGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get configmap %s/%s: %v", ns, name, err)
		}
		return obj.GetFinalizers()
	}
	if got := finalizers("nodewright", "held"); len(got) != 0 {
		t.Errorf("finalizers on nodewright/held = %q, want none", got)
	}
	if got := finalizers("skyhook", "fenced"); len(got) != 1 {
		t.Errorf("finalizers on excluded skyhook/fenced = %q, want them untouched", got)
	}
	var patched []string
	for _, a := range f.dyn.Actions() {
		if p, ok := a.(k8stesting.PatchAction); ok {
			patched = append(patched, p.GetNamespace()+"/"+p.GetName())
		}
	}
	if want := []string{"nodewright/held"}; !slices.Equal(patched, want) {
		t.Errorf("patched = %q, want %q", patched, want)
	}
	f.wantOutput(t,
		`msg="namespace stuck terminating, clearing finalizers" namespace=nodewright`,
		`msg="cleared finalizers" resource=configmaps name=held namespace=nodewright`,
	)
}

func TestNamespacedResources(t *testing.T) {
	f := newFixture(nil)
	f.kube.Discovery().(*fakediscovery.FakeDiscovery).Resources = []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{
			{Name: "configmaps", Namespaced: true, Verbs: []string{"list", "patch"}},
			{Name: "configmaps/status", Namespaced: true, Verbs: []string{"list", "patch"}},
			{Name: "pods", Namespaced: true, Verbs: []string{"list", "patch"}},
			{Name: "nodes", Namespaced: false, Verbs: []string{"list", "patch"}},
		}},
		{GroupVersion: "apps/v1", APIResources: []metav1.APIResource{
			{Name: "deployments", Namespaced: true, Verbs: []string{"list", "patch"}},
		}},
		{GroupVersion: "apps/v1beta1", APIResources: []metav1.APIResource{
			{Name: "deployments", Namespaced: true, Verbs: []string{"list", "patch"}},
		}},
		{GroupVersion: "batch/v1", APIResources: []metav1.APIResource{
			{Name: "jobs", Namespaced: true, Verbs: []string{"list"}},
		}},
	}

	got := f.cleaner(options{}).namespacedResources()
	want := []schema.GroupVersionResource{
		{Version: "v1", Resource: "configmaps"},
		{Group: "apps", Version: "v1", Resource: "deployments"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("namespacedResources() = %v, want %v", got, want)
	}
}

func TestDeleteObjectReportsFailures(t *testing.T) {
	f := newFixture(nil, crd("jobsets.jobset.x-k8s.io", "jobset.x-k8s.io"), crd("ippools.nv-ipam.nvidia.com", "nv-ipam.nvidia.com"))
	f.dyn.PrependReactor("delete", "customresourcedefinitions", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.DeleteAction).GetName() == "jobsets.jobset.x-k8s.io" {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "customresourcedefinitions"}, "jobsets", nil)
		}
		return true, nil, apierrors.NewNotFound(schema.GroupResource{Resource: "customresourcedefinitions"}, "ippools")
	})

	f.cleaner(options{assumeYes: true}).deleteCRDs(context.Background())

	f.wantOutput(t, `level=WARN msg="delete failed" resource=customresourcedefinitions name=jobsets.jobset.x-k8s.io`)
	if strings.Contains(f.out.String(), `msg="delete failed" resource=customresourcedefinitions name=ippools`) {
		t.Errorf("NotFound was reported as a failure\noutput:\n%s", f.out.String())
	}
}

func TestRemoveValidatorArtifactsRecordsFailedDelete(t *testing.T) {
	object := func(apiVersion, kind, ns, name string, labels map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(apiVersion)
		u.SetKind(kind)
		u.SetNamespace(ns)
		u.SetName(name)
		u.SetLabels(labels)
		return u
	}
	agent := map[string]string{k8slabels.Name: k8slabels.ValueAICR, k8slabels.Component: k8slabels.ValueSnapshotAgent}
	tests := []struct {
		name string
		obj  *unstructured.Unstructured
		gvr  schema.GroupVersionResource
		want string
	}{
		{"cluster-scoped", object("rbac.authorization.k8s.io/v1", "ClusterRole", "", "aicr-validator-run1", nil), clusterRoleGVR,
			"validator artifact sweep of clusterroles: deleting aicr-validator-run1 failed (apiserver restarting)"},
		{"namespaced", object("batch/v1", "Job", defaults.GPUOperatorNamespace, "aicr-run1", agent), jobGVR,
			"validator artifact sweep of jobs in " + defaults.GPUOperatorNamespace + ": deleting aicr-run1 failed (apiserver restarting)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(nil, tt.obj)
			f.dyn.PrependReactor("delete", tt.gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
			})
			c := f.cleaner(options{assumeYes: true})

			c.removeValidatorArtifacts(context.Background(), nil, webhookCheck{})

			if !slices.Equal(c.skipped, []string{tt.want}) {
				t.Errorf("skipped = %q, want [%q]", c.skipped, tt.want)
			}
		})
	}
}

func TestRemoveValidatorArtifacts(t *testing.T) {
	const agentNS = "gpu-operator"
	object := func(apiVersion, kind, ns, name string, labels map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(apiVersion)
		u.SetKind(kind)
		u.SetNamespace(ns)
		u.SetName(name)
		u.SetLabels(labels)
		return u
	}
	const rbac = "rbac.authorization.k8s.io/v1"
	managed := map[string]string{k8slabels.ManagedBy: k8slabels.ValueAICR}
	grantRBAC := map[string]string{k8slabels.ManagedBy: k8slabels.ValueAICR, k8slabels.Component: k8slabels.ValueAgentRBAC}
	validator := map[string]string{k8slabels.Name: vlabels.ValueValidator}
	agent := map[string]string{k8slabels.Name: k8slabels.ValueAICR, k8slabels.Component: k8slabels.ValueSnapshotAgent}

	f := newFixture([]runtime.Object{namespace(defaults.ValidationNamespace)},
		object(rbac, "ClusterRole", "", "aicr-validator-run1", nil),
		object(rbac, "ClusterRole", "", "labeled-validator", validator),
		object(rbac, "ClusterRole", "", "aicr-node-reader", nil),
		object(rbac, "ClusterRole", "", "aicr", nil),
		object(rbac, "ClusterRole", "", "cluster-admin", nil),
		object(rbac, "ClusterRole", "", "team-agent-sa", grantRBAC),
		object(rbac, "ClusterRoleBinding", "", "aicr-node-reader-run1", managed),
		object(rbac, "ClusterRoleBinding", "", "team-agent-sa", grantRBAC),
		object("batch/v1", "Job", agentNS, "aicr-run1", agent),
		object("batch/v1", "Job", agentNS, "aicr", nil),
		object("batch/v1", "Job", agentNS, "gpu-operator-upgrade", nil),
		object("batch/v1", "Job", "default", "aicr", nil),
		object("v1", "ServiceAccount", agentNS, "aicr-run1", agent),
		object(rbac, "Role", agentNS, "aicr", nil),
		object(rbac, "RoleBinding", agentNS, "aicr", map[string]string{k8slabels.Component: k8slabels.ValueAgentRBAC}),
	)

	f.cleaner(options{assumeYes: true}).removeValidatorArtifacts(context.Background(), nil, webhookCheck{})

	var deleted []string
	for _, a := range slices.Concat(f.dyn.Actions(), f.kube.Actions()) {
		if d, ok := a.(k8stesting.DeleteAction); ok {
			name := d.GetResource().Resource + "/" + d.GetName()
			if ns := d.GetNamespace(); ns != "" {
				name = ns + "/" + name
			}
			deleted = append(deleted, name)
		}
	}
	slices.Sort(deleted)
	want := []string{
		"clusterrolebindings/aicr-node-reader-run1",
		"clusterroles/aicr",
		"clusterroles/aicr-node-reader",
		"clusterroles/aicr-validator-run1",
		"clusterroles/labeled-validator",
		"gpu-operator/jobs/aicr",
		"gpu-operator/jobs/aicr-run1",
		"gpu-operator/roles/aicr",
		"gpu-operator/serviceaccounts/aicr-run1",
		"namespaces/" + defaults.ValidationNamespace,
	}
	if !slices.Equal(deleted, want) {
		t.Errorf("deleted =\n%q\nwant\n%q", deleted, want)
	}
}

func TestRemoveValidatorArtifactsKeepNamespacesSweepsValidationRuns(t *testing.T) {
	const ns = defaults.ValidationNamespace
	const rbac = "rbac.authorization.k8s.io/v1"
	run := map[string]string{k8slabels.Name: k8slabels.ValueAICR, k8slabels.Component: vlabels.ValueValidation}
	agent := map[string]string{k8slabels.Name: k8slabels.ValueAICR, k8slabels.Component: k8slabels.ValueSnapshotAgent}
	grantRBAC := map[string]string{k8slabels.Name: k8slabels.ValueAICR, k8slabels.Component: k8slabels.ValueAgentRBAC}
	object := func(apiVersion, kind, name string, labels map[string]string) *unstructured.Unstructured {
		u := &unstructured.Unstructured{}
		u.SetAPIVersion(apiVersion)
		u.SetKind(kind)
		u.SetNamespace(ns)
		u.SetName(name)
		u.SetLabels(labels)
		return u
	}
	runConfigMap := configMap(ns, "aicr-ctrf-run1")
	runConfigMap.SetLabels(run)
	f := newFixture([]runtime.Object{namespace(ns)},
		object("batch/v1", "Job", "aicr-run1", run),
		object("batch/v1", "Job", "team-job", nil),
		runConfigMap,
		configMap(ns, "team-config"),
		object("batch/v1", "Job", "aicr-validate-run1", agent),
		object("v1", "ServiceAccount", "aicr-validate-run1", agent),
		object(rbac, "Role", "aicr-validate-run1", agent),
		object(rbac, "RoleBinding", "aicr-validate-run1", agent),
		object("v1", "ServiceAccount", defaults.AgentName, nil),
		object(rbac, "RoleBinding", "team-agent-sa", grantRBAC),
	)

	f.cleaner(options{assumeYes: true, keepNamespaces: true}).removeValidatorArtifacts(context.Background(), nil, webhookCheck{})

	var deleted []string
	for _, a := range slices.Concat(f.dyn.Actions(), f.kube.Actions()) {
		if d, ok := a.(k8stesting.DeleteAction); ok && d.GetNamespace() == ns {
			deleted = append(deleted, d.GetResource().Resource+"/"+d.GetName())
		}
	}
	slices.Sort(deleted)
	want := []string{
		"configmaps/aicr-ctrf-run1",
		"jobs/aicr-run1",
		"jobs/aicr-validate-run1",
		"rolebindings/aicr-validate-run1",
		"roles/aicr-validate-run1",
		"serviceaccounts/aicr-validate-run1",
	}
	if !slices.Equal(deleted, want) {
		t.Errorf("deleted in %s = %q, want %q", ns, deleted, want)
	}
	if !f.namespaceExists(t, ns) {
		t.Errorf("namespace %s was deleted", ns)
	}
}

func TestRemoveValidatorArtifactsProtectsValidationNamespace(t *testing.T) {
	tests := []struct {
		name string
		opts options
		want string
	}{
		{"excluded", options{excludeNS: []string{defaults.ValidationNamespace}},
			`msg="skipping excluded namespace" namespace=` + defaults.ValidationNamespace},
		{"keep namespaces", options{keepNamespaces: true},
			`msg="skipping namespace deletion, removing its aicr validate objects" namespace=` + defaults.ValidationNamespace + ` flag=--keep-namespaces`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture([]runtime.Object{namespace(defaults.ValidationNamespace)})
			tt.opts.assumeYes = true

			f.cleaner(tt.opts).removeValidatorArtifacts(context.Background(), nil, webhookCheck{})

			if !f.namespaceExists(t, defaults.ValidationNamespace) {
				t.Errorf("namespace %s was deleted", defaults.ValidationNamespace)
			}
			f.wantOutput(t, tt.want)
		})
	}
}
