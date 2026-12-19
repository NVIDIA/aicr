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
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/inventory"
)

// fakeInventory answers each deployer's read from its own entry, and records
// the deployers it was asked for.
type fakeInventory struct {
	results    map[inventory.Deployer]inventory.Releases
	errs       map[inventory.Deployer]error
	asked      []inventory.Deployer
	components [][]inventory.Component // per read, in order
}

func (f *fakeInventory) read(_ context.Context, opts inventory.Options) (inventory.Releases, error) {
	f.asked = append(f.asked, opts.Deployer)
	f.components = append(f.components, opts.Components)
	return f.results[opts.Deployer], f.errs[opts.Deployer]
}

func helmRecord(name, namespace string) inventory.Record {
	return inventory.Record{Source: "helm", Name: name, Namespace: namespace, InstallNamespace: namespace, Status: "deployed"}
}

func fluxRecord(name, installNamespace string) inventory.Record {
	return inventory.Record{Source: "helm", Name: name, Namespace: "flux-system", InstallNamespace: installNamespace, Status: "deployed"}
}

// clusterInventory is what each naming attributes on a cluster holding a helm
// install of gpu-operator, a Flux install of nodewright, a stamped release of a
// retired component, and an Argo CD Application.
func clusterInventory() *fakeInventory {
	return &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
		inventory.DeployerHelm: {
			Components: map[string][]inventory.Record{
				"gpu-operator": {helmRecord("gpu-operator", "gpu-operator"), helmRecord("gpu-operator-pre", "gpu-operator")},
			},
			Stamped: []inventory.Record{
				helmRecord("rdma-netns-exclusive", "nodewright"),
				fluxRecord("nodewright-nodewright", "nodewright"),
			},
		},
		inventory.DeployerFlux: {
			Components: map[string][]inventory.Record{
				"nodewright": {fluxRecord("nodewright-nodewright", "nodewright")},
			},
			Stamped: []inventory.Record{
				helmRecord("rdma-netns-exclusive", "nodewright"),
				helmRecord("gpu-operator-pre", "gpu-operator"),
			},
		},
		inventory.DeployerArgoCD: {
			Components: map[string][]inventory.Record{
				"cert-manager": {{Source: "argocd", Name: "teamfoo-cert-manager", Namespace: "cert-manager", InstallNamespace: "cert-manager"}},
			},
		},
	}}
}

func TestOwnershipOwns(t *testing.T) {
	o := ownership{names: map[string]bool{"gpu-operator": true}}
	o.set(releaseKey{"gpu-operator", "flux-target"}, fluxManaged)
	o.set(releaseKey{"rdma-netns-exclusive", "nodewright"}, "")

	tests := []struct {
		rel           helmRelease
		wantOwned     bool
		wantManagedBy string
	}{
		{helmRelease{Name: "gpu-operator", Namespace: "gpu-operator"}, true, ""},
		{helmRelease{Name: "gpu-operator", Namespace: "flux-target"}, true, fluxManaged},
		{helmRelease{Name: "rdma-netns-exclusive", Namespace: "nodewright"}, true, ""},
		{helmRelease{Name: "rdma-netns-exclusive", Namespace: "other"}, false, ""},
		{helmRelease{Name: "team-app", Namespace: "gpu-operator"}, false, ""},
	}
	for _, tt := range tests {
		t.Run(tt.rel.Namespace+"/"+tt.rel.Name, func(t *testing.T) {
			owned, managedBy := o.owns(tt.rel)
			if owned != tt.wantOwned || managedBy != tt.wantManagedBy {
				t.Errorf("owns() = %v, %q, want %v, %q", owned, managedBy, tt.wantOwned, tt.wantManagedBy)
			}
		})
	}
}

func TestReadInstalled(t *testing.T) {
	f := newFixture(nil)
	inv := clusterInventory()
	c := f.cleaner(options{})
	c.readReleases = inv.read

	c.readInstalled(context.Background())

	if !slices.Equal(inv.asked, inventoryDeployers) {
		t.Errorf("read namings %q, want %q", inv.asked, inventoryDeployers)
	}
	want := map[releaseKey]string{
		{"gpu-operator", "gpu-operator"}:        "",
		{"gpu-operator-pre", "gpu-operator"}:    "",
		{"nodewright-nodewright", "nodewright"}: fluxManaged,
		{"rdma-netns-exclusive", "nodewright"}:  "",
	}
	if !maps.Equal(c.owners.releases, want) {
		t.Errorf("owned releases = %v, want %v", c.owners.releases, want)
	}
	f.wantOutput(t,
		`msg="recognized helm release by its AICR stamp" release=rdma-netns-exclusive namespace=nodewright`,
		`level=WARN msg="Argo CD Applications deploy AICR components and re-sync what cleanup removes, so delete them or their parent Application first" applications=[teamfoo-cert-manager]`,
	)
	if got := strings.Count(f.out.String(), "recognized helm release by its AICR stamp"); got != 1 {
		t.Errorf("stamp recognition logged %d times, want once, for the release no naming matched\noutput:\n%s", got, f.out.String())
	}
}

func TestReadInstalledSurvivesAFailedRead(t *testing.T) {
	f := newFixture(nil)
	inv := clusterInventory()
	inv.errs = map[inventory.Deployer]error{inventory.DeployerFlux: errors.New(errors.ErrCodeUnauthorized, "cannot list secrets")}
	c := f.cleaner(options{})
	c.readReleases = inv.read

	c.readInstalled(context.Background())

	if !slices.Equal(inv.asked, inventoryDeployers) {
		t.Errorf("read namings %q, want every one despite the failure", inv.asked)
	}
	// The failed naming leaves stamped releases unrecognized, so the run must
	// not end complete.
	if want := []string{"ownership read under flux naming ([UNAUTHORIZED] cannot list secrets)"}; !slices.Equal(c.skipped, want) {
		t.Errorf("skipped = %q, want %q", c.skipped, want)
	}
	if _, ok := c.owners.releases[releaseKey{"gpu-operator", "gpu-operator"}]; !ok {
		t.Error("the helm naming's releases were dropped after the flux read failed")
	}
	// Only the helm read's stamp marks it, and a record stored outside its
	// install namespace is still a controller's.
	if got := c.owners.releases[releaseKey{"nodewright-nodewright", "nodewright"}]; got != fluxManaged {
		t.Errorf("stamped record stored by helm-controller is managed by %q, want %q", got, fluxManaged)
	}
	f.wantOutput(t, `level=WARN msg="could not read installed releases, so only release names from the catalog are recognized" naming=flux`)
}

func dualDriverRecord(name, namespace string) inventory.UnprovenRecord {
	return inventory.UnprovenRecord{Source: "helm", Name: name, Namespace: namespace, Reason: inventory.UnprovenDualDriver}
}

// TestReadInstalledHoldsDualDriverReleases pins which unattributed dual-driver
// releases cleanup holds: each once, in scope, and only when nothing else
// makes it AICR's.
func TestReadInstalledHoldsDualDriverReleases(t *testing.T) {
	inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
		inventory.DeployerHelm: {
			Components: map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator-pre", "gpu-operator")}},
			UnmatchedDualDriver: []inventory.UnprovenRecord{
				dualDriverRecord("extras", "skyhook"),
				dualDriverRecord("extras", "nodewright"),
				dualDriverRecord("team-app", "other"),                // outside the namespaces cleanup reads
				dualDriverRecord("team-app", "gang-scheduling-test"), // excluded
			},
		},
		inventory.DeployerFlux: {
			UnmatchedDualDriver: []inventory.UnprovenRecord{
				dualDriverRecord("extras", "nodewright"),
				dualDriverRecord("gpu-operator-pre", "gpu-operator"), // the helm naming attributes it
				dualDriverRecord("unrelated", "skyhook"),             // a catalog release name
			},
		},
	}}
	f := newFixture(nil)
	c := f.cleaner(options{excludeNS: []string{"gang-scheduling-test"}})
	c.readReleases = inv.read

	c.readInstalled(context.Background())

	if want := []string{"nodewright/extras", "skyhook/extras"}; !slices.Equal(c.held, want) {
		t.Errorf("held = %q, want %q", c.held, want)
	}
	const holding = `level=WARN msg="holding helm release, which has records under both helm storage drivers and matches no component, ` +
		`so cleanup cannot tell whether AICR installed it"`
	f.wantOutput(t, holding+" release=extras namespace=nodewright", holding+" release=extras namespace=skyhook")
	if got := strings.Count(f.out.String(), "holding helm release"); got != 2 {
		t.Errorf("logged %d held releases, want each of 2 once\noutput:\n%s", got, f.out.String())
	}
}

// TestRunHoldsDualDriverRelease drives a held release through every phase:
// phase 1 never uninstalls it, and its CRDs and namespace are kept as for a
// release whose uninstall failed.
func TestRunHoldsDualDriverRelease(t *testing.T) {
	const (
		because     = " of nodewright/extras kept, since cleanup cannot tell whether AICR installed those releases"
		keepingNS   = `level=WARN msg="keeping namespace that holds helm releases cleanup holds" namespace=nodewright releases=[extras]`
		foreignNS   = `level=INFO msg="keeping namespace that holds helm releases AICR does not own" namespace=nodewright releases=[extras]`
		holdingLine = `msg="holding helm release, which has records under both helm storage drivers and matches no component, ` +
			`so cleanup cannot tell whether AICR installed it"`
		keepingCRDs = `level=WARN msg="keeping every AICR CRD, since a held release may still use them, while phase 1 uninstalls the releases AICR owns; ` +
			`the run ends incomplete if there is one to keep"`
	)
	tests := []struct {
		name           string
		opts           options
		wantErr        string // empty for success
		wantCRDs       int
		installedLate  bool // nodewright/extras installed after helm list ran
		wantNSDeleted  bool // gpu-operator, which holds only an owned release
		wantOutput     []string
		wantNoMutation bool
	}{
		{
			name:          "default",
			wantErr:       "incomplete: CRDs" + because,
			wantCRDs:      len(clusterCRDs()),
			wantNSDeleted: true,
			wantOutput:    []string{holdingLine, foreignNS, `heldReleases=[nodewright/extras]`},
		},
		{
			// Only the hold then keeps its namespace.
			name:          "--keep-crds keeps the namespace of a release installed after helm list",
			opts:          options{keepCRDs: true},
			installedLate: true,
			wantErr:       "incomplete: the namespaces" + because,
			wantCRDs:      len(clusterCRDs()),
			wantNSDeleted: true,
			wantOutput:    []string{keepingNS},
		},
		{
			// helm list returns the held release as one AICR does not own,
			// whose namespace phase 4 keeps anyway.
			name:          "--keep-crds with the release in helm list",
			opts:          options{keepCRDs: true},
			wantCRDs:      len(clusterCRDs()),
			wantNSDeleted: true,
			wantOutput:    []string{foreignNS, `msg="AICR cleanup complete"`},
		},
		{
			name:       "--keep-namespaces",
			opts:       options{keepNamespaces: true},
			wantErr:    "incomplete: CRDs" + because,
			wantCRDs:   len(clusterCRDs()),
			wantOutput: []string{`msg="skipping namespace deletion" flag=--keep-namespaces`},
		},
		{
			// Both flags keep everything the hold would, so it fails nothing.
			name:       "--keep-crds --keep-namespaces",
			opts:       options{keepCRDs: true, keepNamespaces: true},
			wantCRDs:   len(clusterCRDs()),
			wantOutput: []string{holdingLine, `msg="AICR cleanup complete"`},
		},
		{
			name:     "dry run reports and changes nothing",
			opts:     options{dryRun: true},
			wantCRDs: len(clusterCRDs()),
			wantOutput: []string{holdingLine,
				`level=INFO msg="keeping namespace that holds helm releases AICR does not own" dryRun=true namespace=nodewright releases=[extras]`},
			wantNoMutation: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}}
			if !tt.installedLate {
				f.helm.releases = append(f.helm.releases, helmRelease{Name: "extras", Namespace: "nodewright"})
			}
			inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {
					Components:          map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator", "gpu-operator")}},
					UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", "nodewright")},
				},
			}}
			opts := tt.opts
			opts.assumeYes = true
			c := f.cleaner(opts)
			c.readReleases = inv.read

			err := c.run(context.Background(), confirmed)

			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			} else if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if slices.Contains(f.helm.uninstalled, "nodewright/extras") {
				t.Error("phase 1 uninstalled the held release")
			}
			if got := f.crdNames(t); len(got) != tt.wantCRDs {
				t.Errorf("remaining CRDs = %q, want %d", got, tt.wantCRDs)
			}
			if !f.namespaceExists(t, "nodewright") {
				t.Error("namespace nodewright, which holds the held release, was deleted")
			}
			if got := !f.namespaceExists(t, "gpu-operator"); got != tt.wantNSDeleted {
				t.Errorf("namespace gpu-operator deleted = %v, want %v", got, tt.wantNSDeleted)
			}
			if tt.wantNoMutation {
				if len(f.helm.uninstalled) > 0 {
					t.Errorf("dry run uninstalled %q", f.helm.uninstalled)
				}
				if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
					t.Errorf("dry run mutated the cluster: %q", got)
				}
			}
			if got := strings.Contains(f.out.String(), keepingCRDs); got != !tt.opts.keepCRDs {
				t.Errorf("warned that the hold keeps every CRD = %v, want %v\noutput:\n%s", got, !tt.opts.keepCRDs, f.out.String())
			}
			f.wantOutput(t, tt.wantOutput...)
		})
	}
}

// TestRunKeepsCRDsAndNamespacesWhenHoldReadFails pins that a failed read
// under a naming that reads Helm storage records, which may have hidden a
// release cleanup must hold, keeps every CRD and namespace, with and without
// --bundle. A failed Argo CD read cannot hide one.
func TestRunKeepsCRDsAndNamespacesWhenHoldReadFails(t *testing.T) {
	const (
		keptCRDs = "skipped: ownership read under %s naming ([UNAUTHORIZED] cannot list), " +
			"CRD deletion: a failed helm release read may have hidden a release cleanup must hold, " +
			"namespace deletion: a failed helm release read may have hidden a release cleanup must hold"
	)
	refused := errors.New(errors.ErrCodeUnauthorized, "cannot list")
	tests := []struct {
		name     string
		bundle   bool
		failing  inventory.Deployer
		wantKept bool
		wantErr  string
	}{
		{name: "helm naming", failing: inventory.DeployerHelm, wantKept: true, wantErr: fmt.Sprintf(keptCRDs, "helm")},
		{name: "flux naming", failing: inventory.DeployerFlux, wantKept: true, wantErr: fmt.Sprintf(keptCRDs, "flux")},
		{name: "argocd naming", failing: inventory.DeployerArgoCD, wantErr: "skipped: ownership read under argocd naming ([UNAUTHORIZED] cannot list)"},
		{
			name: "flux naming under --bundle", bundle: true, failing: inventory.DeployerFlux, wantKept: true,
			wantErr: "skipped: dual-driver release read under flux naming ([UNAUTHORIZED] cannot list), " +
				"CRD deletion: a failed helm release read may have hidden a release cleanup must hold, " +
				"namespace deletion: a failed helm release read may have hidden a release cleanup must hold",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}}
			inv := &fakeInventory{
				errs: map[inventory.Deployer]error{tt.failing: refused},
				results: map[inventory.Deployer]inventory.Releases{
					inventory.DeployerHelm: {Components: map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator", "gpu-operator")}}},
				},
			}
			c := f.cleaner(options{assumeYes: true})
			var b *bundleScope
			if tt.bundle {
				loaded, err := loadBundle(context.Background(), writeBundle(t, "helm", bundleReleases()...))
				if err != nil {
					t.Fatalf("loadBundle() error = %v", err)
				}
				b = &loaded
			}
			c.setScope(testNamespaces, b)
			c.readReleases = inv.read

			err := c.run(context.Background(), confirmed)

			errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
				t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
			}
			wantCRDs := 2 // the two outside aicrCRDGroups
			if tt.wantKept {
				wantCRDs = len(clusterCRDs())
			}
			if got := f.crdNames(t); len(got) != wantCRDs {
				t.Errorf("remaining CRDs = %q, want %d", got, wantCRDs)
			}
			for _, ns := range []string{"gpu-operator", defaults.ValidationNamespace} {
				if got := f.namespaceExists(t, ns); got != tt.wantKept {
					t.Errorf("namespace %s exists = %v, want %v", ns, got, tt.wantKept)
				}
			}
			if tt.wantKept {
				f.wantOutput(t, `level=WARN msg="keeping namespace, since a failed helm release read may have hidden a release cleanup must hold in it, `+
					`removing its aicr validate objects" namespace=`+defaults.ValidationNamespace)
			}
			if strings.Contains(f.out.String(), "keeping every AICR CRD, since a held release") {
				t.Errorf("warned about held releases, with none held\noutput:\n%s", f.out.String())
			}
		})
	}
}

// With no AICR CRD phase 3 would delete, the hold keeps no CRD, so the run
// completes.
func TestRunHoldingDualDriverReleaseWithNoCRDsCompletes(t *testing.T) {
	tests := []struct {
		name string
		crds []runtime.Object
		opts options
	}{
		{name: "no AICR CRD"},
		{
			name: "only an excluded AICR CRD",
			crds: []runtime.Object{crd("clusterpolicies.nvidia.com", "nvidia.com")},
			opts: options{excludeCRD: []string{"clusterpolicies"}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), tt.crds...)
			f.helm.releases = []helmRelease{{Name: "extras", Namespace: "nodewright"}}
			inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", "nodewright")}},
			}}
			opts := tt.opts
			opts.assumeYes = true
			c := f.cleaner(opts)
			c.readReleases = inv.read

			if err := c.run(context.Background(), confirmed); err != nil {
				t.Fatalf("run() error = %v, want nil", err)
			}
			if want := []string{"nodewright/extras"}; !slices.Equal(c.held, want) {
				t.Errorf("held = %q, want %q", c.held, want)
			}
		})
	}
}

// A CRD list that fails cannot show the hold kept nothing, so under
// --keep-namespaces, which skips the namespace step that would record it, the
// run still ends incomplete.
func TestRunHoldingDualDriverReleaseWithFailingCRDListEndsIncomplete(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.dyn.PrependReactor("list", crdGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewServiceUnavailable("apiserver restarting")
	})
	f.helm.releases = []helmRelease{{Name: "extras", Namespace: "nodewright"}}
	inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
		inventory.DeployerHelm: {UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", "nodewright")}},
	}}
	c := f.cleaner(options{assumeYes: true, keepNamespaces: true})
	c.readReleases = inv.read

	err := c.run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal, "incomplete: CRDs of nodewright/extras kept")
}

// A webhook Service that cannot be read leaves namespace deletion unchecked,
// but the CRD list still shows the hold kept no CRD phase 3 would delete.
func TestRunHoldingDualDriverReleaseWithUnreadableWebhookKeepsNoCRD(t *testing.T) {
	f := newFixture(clusterObjects(), webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments"))
	f.kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "op", nil)
	})
	f.helm.releases = []helmRelease{{Name: "extras", Namespace: "nodewright"}}
	inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
		inventory.DeployerHelm: {UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", "nodewright")}},
	}}
	c := f.cleaner(options{assumeYes: true, excludeCRD: []string{"dynamographdeployments"}})
	c.readReleases = inv.read

	err := c.run(context.Background(), confirmed)

	errorstest.WantError(t, err, errors.ErrCodeInternal, "skipped: namespace deletion: could not check the conversion webhooks of kept CRDs")
	if strings.Contains(err.Error(), "CRDs of nodewright/extras kept") {
		t.Errorf("error = %q, want no CRD kept by the hold", err)
	}
}

// A held release in defaults.ValidationNamespace, which a --data overlay can
// place there, keeps phase 2 from deleting the namespace and its records.
func TestRunKeepsValidationNamespaceHoldingDualDriverRelease(t *testing.T) {
	const heldLine = `level=WARN msg="keeping namespace that holds helm releases cleanup holds, removing its aicr validate objects" namespace=` +
		defaults.ValidationNamespace + " releases=[extras]"
	tests := []struct {
		name     string
		opts     options
		wantErr  string // empty for success
		wantLine string
	}{
		{name: "default", wantErr: "CRDs and the namespaces of " + defaults.ValidationNamespace + "/extras kept", wantLine: heldLine},
		{
			name: "--keep-crds", opts: options{keepCRDs: true},
			wantErr: "incomplete: the namespaces of " + defaults.ValidationNamespace + "/extras kept", wantLine: heldLine,
		},
		// --keep-namespaces already keeps it, so the hold kept nothing.
		{
			name: "--keep-crds --keep-namespaces", opts: options{keepCRDs: true, keepNamespaces: true},
			wantLine: `msg="skipping namespace deletion, removing its aicr validate objects" namespace=` +
				defaults.ValidationNamespace + " flag=--keep-namespaces",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "extras", Namespace: defaults.ValidationNamespace}}
			inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", defaults.ValidationNamespace)}},
			}}
			opts := tt.opts
			opts.assumeYes = true
			c := f.cleaner(opts)
			c.setScope(testNamespaces, nil)
			c.readReleases = inv.read

			err := c.run(context.Background(), confirmed)

			if tt.wantErr != "" {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			} else if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !f.namespaceExists(t, defaults.ValidationNamespace) {
				t.Errorf("namespace %s, which holds the held release, was deleted", defaults.ValidationNamespace)
			}
			f.wantOutput(t, tt.wantLine)
		})
	}
}

// A held release in defaults.ValidationNamespace counts as keeping it only
// when nothing else does, as in phase 4: then the hold kept nothing the run
// would remove.
func TestRunHoldInValidationNamespaceCountsLast(t *testing.T) {
	const heldNamespaces = "the namespaces of " + defaults.ValidationNamespace + "/extras kept"
	tests := []struct {
		name     string
		svc      bool // the webhook Service exists in defaults.ValidationNamespace
		noHook   bool // the kept CRD converts through no webhook
		react    func(*fixture)
		failFlux bool
		wantErr  string // empty for success
		wantLine string
	}{
		{
			name: "it serves a kept CRD's live webhook", svc: true,
			wantLine: `level=WARN msg="keeping namespace that serves a kept CRD's conversion webhook, removing its aicr validate objects" ` +
				"namespace=" + defaults.ValidationNamespace + " crds=[dynamographdeployments.nvidia.com]",
		},
		{
			name:    "a kept CRD's webhook is dead",
			wantErr: "skipped: namespace deletion: a kept CRD converts through a webhook whose Service is gone",
		},
		{
			name: "a kept CRD's webhook cannot be checked", svc: true,
			react: func(f *fixture) {
				f.kube.PrependReactor("get", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "services"}, "op", nil)
				})
			},
			wantErr: "skipped: namespace deletion: could not check the conversion webhooks of kept CRDs",
		},
		{
			name: "a hold read failed", noHook: true, failFlux: true,
			wantErr: "namespace deletion: " + holdReadFailedReason,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			webhook := webhookCRD("dynamographdeployments.nvidia.com", "nvidia.com", "dynamographdeployments")
			if err := unstructured.SetNestedField(webhook.Object, defaults.ValidationNamespace,
				"spec", "conversion", "webhook", "clientConfig", "service", "namespace"); err != nil {
				t.Fatal(err)
			}
			objs := clusterObjects()
			if tt.svc {
				objs = append(objs, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "op", Namespace: defaults.ValidationNamespace}})
			}
			kept := runtime.Object(webhook)
			if tt.noHook {
				kept = crd("clusterpolicies.nvidia.com", "nvidia.com")
			}
			f := newFixture(objs, kept)
			if tt.react != nil {
				tt.react(f)
			}
			f.helm.releases = []helmRelease{{Name: "extras", Namespace: defaults.ValidationNamespace}}
			inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", defaults.ValidationNamespace)}},
			}}
			if tt.failFlux {
				inv.errs = map[inventory.Deployer]error{inventory.DeployerFlux: errors.New(errors.ErrCodeUnauthorized, "cannot list")}
			}
			c := f.cleaner(options{assumeYes: true, keepCRDs: true})
			c.setScope(testNamespaces, nil)
			c.readReleases = inv.read

			err := c.run(context.Background(), confirmed)

			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("run() error = %v, want nil", err)
				}
			} else {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
				if strings.Contains(err.Error(), heldNamespaces) {
					t.Errorf("run() error = %v, want the hold to count for no namespace", err)
				}
			}
			if !f.namespaceExists(t, defaults.ValidationNamespace) {
				t.Errorf("namespace %s was deleted", defaults.ValidationNamespace)
			}
			f.wantOutput(t, tt.wantLine)
		})
	}
}

// TestRunWithInventory drives the inventory's answer through phases 1 and 4:
// a stamped release the catalog misses is uninstalled, a Flux release is left
// to helm-controller with its namespace, and a release AICR does not own still
// keeps its namespace.
func TestRunWithInventory(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = []helmRelease{
		{Name: "gpu-operator", Namespace: "gpu-operator"},
		{Name: "rdma-netns-exclusive", Namespace: "skyhook"},
		{Name: "nodewright-nodewright", Namespace: "nodewright"},
		{Name: "team-app", Namespace: "gang-scheduling-test"},
	}
	inv := clusterInventory()
	inv.results[inventory.DeployerHelm].Stamped[0].Namespace = "skyhook"
	inv.results[inventory.DeployerHelm].Stamped[0].InstallNamespace = "skyhook"
	c := f.cleaner(options{assumeYes: true})
	c.readReleases = inv.read

	if err := c.run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if want := []string{"gpu-operator/gpu-operator", "skyhook/rdma-netns-exclusive"}; !slices.Equal(f.helm.uninstalled, want) {
		t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
	}
	for _, ns := range []string{"nodewright", "gang-scheduling-test"} {
		if !f.namespaceExists(t, ns) {
			t.Errorf("namespace %s was deleted", ns)
		}
	}
	for _, ns := range []string{"gpu-operator", "skyhook"} {
		if f.namespaceExists(t, ns) {
			t.Errorf("namespace %s was not deleted", ns)
		}
	}
	f.wantOutput(t,
		`level=WARN msg="skipping helm release a controller manages" release=nodewright-nodewright namespace=nodewright reason="`+fluxManaged+`"`,
		`msg="keeping namespace that holds helm releases a controller manages" namespace=nodewright releases=[nodewright-nodewright]`,
		`msg="keeping namespace that holds helm releases AICR does not own" namespace=gang-scheduling-test releases=[team-app]`,
	)
}

// TestRunUninstallsLegacyReleaseBothNamingsClaim drives a helm install of a
// legacy component, which has no namespace and so the same release name under
// the flux naming, through phases 1 and 4.
func TestRunUninstallsLegacyReleaseBothNamingsClaim(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = []helmRelease{{Name: "skyhook-operator", Namespace: "skyhook"}}
	rec := helmRecord("skyhook-operator", "skyhook")
	inv := &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
		inventory.DeployerHelm: {Components: map[string][]inventory.Record{"skyhook-operator": {rec}}},
		inventory.DeployerFlux: {Components: map[string][]inventory.Record{"skyhook-operator": {rec}}},
	}}
	c := f.cleaner(options{assumeYes: true})
	c.readReleases = inv.read

	if err := c.run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if want := []string{"skyhook/skyhook-operator"}; !slices.Equal(f.helm.uninstalled, want) {
		t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
	}
	if f.namespaceExists(t, "skyhook") {
		t.Error("namespace skyhook was not deleted")
	}
	if strings.Contains(f.out.String(), "skipping helm release a controller manages") {
		t.Errorf("a plain helm release was left to a controller\noutput:\n%s", f.out.String())
	}
}

// Without helm, run reads only the Helm naming's records, to check for
// releases phase 1 would uninstall, and never builds ownership from them.
func TestRunWithoutHelmReadsOnlyHelmRecords(t *testing.T) {
	f := newFixture([]runtime.Object{namespace("gpu-operator")})
	inv := clusterInventory()
	c := f.cleaner(options{assumeYes: true})
	c.helm = nil
	c.readReleases = inv.read
	c.readRecords = inv.read
	c.components = []inventory.Component{{Name: "gpu-operator", Namespace: "gpu-operator"}}

	err := c.run(context.Background(), nil)

	// The Flux release is not named.
	errorstest.WantError(t, err, errors.ErrCodeUnavailable,
		"(gpu-operator/gpu-operator, gpu-operator/gpu-operator-pre, nodewright/rdma-netns-exclusive)")
	if want := []inventory.Deployer{inventory.DeployerHelm}; !slices.Equal(inv.asked, want) {
		t.Errorf("read the inventory under %q, want %q", inv.asked, want)
	}
	if len(inv.components) != 1 || !reflect.DeepEqual(inv.components[0], c.components) {
		t.Errorf("read the inventory for components %v, want %v", inv.components, c.components)
	}
}

func TestInventoryComponents(t *testing.T) {
	registry := testRegistry(t)
	comps := inventoryComponents(registry)

	seen := map[string]bool{}
	for _, c := range comps {
		if seen[c.Name] {
			t.Errorf("component %q appears twice, which inventory rejects", c.Name)
		}
		seen[c.Name] = true
	}
	for name := range legacyComponents {
		if !seen[name] {
			t.Errorf("legacy component %q is not read by the inventory", name)
		}
	}
	for _, c := range registry.Components {
		if !seen[c.Name] {
			t.Errorf("registry component %q is not read by the inventory", c.Name)
		}
	}
}
