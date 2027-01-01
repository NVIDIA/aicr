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
	"compress/gzip"
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/header"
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

	if err := c.readInstalled(context.Background()); err != nil {
		t.Fatalf("readInstalled() error = %v", err)
	}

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

// A dry run changes nothing, so a naming it cannot read only falls back to the
// catalog names.
func TestReadInstalledSurvivesAFailedReadUnderDryRun(t *testing.T) {
	f := newFixture(nil)
	inv := clusterInventory()
	inv.errs = map[inventory.Deployer]error{inventory.DeployerFlux: errors.New(errors.ErrCodeUnauthorized, "cannot list secrets")}
	c := f.cleaner(options{dryRun: true})
	c.readReleases = inv.read

	if err := c.readInstalled(context.Background()); err != nil {
		t.Fatalf("readInstalled() error = %v", err)
	}

	if !slices.Equal(inv.asked, inventoryDeployers) {
		t.Errorf("read namings %q, want every one despite the failure", inv.asked)
	}
	if _, ok := c.owners.releases[releaseKey{"gpu-operator", "gpu-operator"}]; !ok {
		t.Error("the helm naming's releases were dropped after the flux read failed")
	}
	// Only the helm read's stamp marks it, and a record stored outside its
	// install namespace is still a controller's.
	if got := c.owners.releases[releaseKey{"nodewright-nodewright", "nodewright"}]; got != fluxManaged {
		t.Errorf("stamped record stored by helm-controller is managed by %q, want %q", got, fluxManaged)
	}
	f.wantOutput(t, `level=WARN msg="could not read the installed helm releases, so without --dry-run cleanup would stop here" dryRun=true naming=flux`)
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

	if err := c.readInstalled(context.Background()); err != nil {
		t.Fatalf("readInstalled() error = %v", err)
	}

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

// heldInventory is an inventory whose helm naming attributes gpu-operator and
// lists the dual-driver release extras in namespace ns.
func heldInventory(ns string) *fakeInventory {
	return &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
		inventory.DeployerHelm: {
			Components:          map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator", "gpu-operator")}},
			UnmatchedDualDriver: []inventory.UnprovenRecord{dualDriverRecord("extras", ns)},
		},
	}}
}

// uninstallDeletesCRD makes a helm uninstall delete a CRD, as it does for one
// the chart templates without a helm.sh/resource-policy annotation.
func (f *fixture) uninstallDeletesCRD(t *testing.T, name string) {
	t.Helper()
	f.helm.onUninstall = func(helmRelease) {
		if err := f.dyn.Resource(crdGVR).Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
			t.Errorf("delete CRD %s: %v", name, err)
		}
	}
}

// wantUntouched fails t if the run uninstalled a release or changed the cluster.
func (f *fixture) wantUntouched(t *testing.T) {
	t.Helper()
	if len(f.helm.uninstalled) > 0 {
		t.Errorf("uninstalled = %q, want none", f.helm.uninstalled)
	}
	if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
		t.Errorf("run mutated the cluster: %q", got)
	}
}

// TestRunStopsForHeldRelease pins that a held release stops cleanup before
// the prompt, under every keep flag: phase 1's helm uninstall deletes a CRD
// its chart templates, which the held release may use, and no flag prevents it.
func TestRunStopsForHeldRelease(t *testing.T) {
	const removed = "clusterpolicies.nvidia.com"
	tests := []struct {
		name string
		opts options
		ns   string
	}{
		{name: "default", ns: "nodewright"},
		{name: "--keep-crds", opts: options{keepCRDs: true}, ns: "nodewright"},
		{name: "--keep-namespaces", opts: options{keepNamespaces: true}, ns: "nodewright"},
		{name: "--keep-crds --keep-namespaces", opts: options{keepCRDs: true, keepNamespaces: true}, ns: "nodewright"},
		{name: "in the validation namespace", ns: defaults.ValidationNamespace},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}, {Name: "extras", Namespace: tt.ns}}
			f.uninstallDeletesCRD(t, removed)
			c := f.cleaner(tt.opts)
			c.setScope(testNamespaces, nil)
			c.readReleases = heldInventory(tt.ns).read

			err := c.run(context.Background(), func(context.Context, string) bool {
				t.Error("cleanup prompted, want it to stop first")
				return true
			})

			errorstest.WantError(t, err, errors.ErrCodeConflict,
				"cannot tell whether AICR installed 1 helm releases with records under both storage drivers ("+tt.ns+"/extras), "+
					"so cleanup stopped before changing the cluster. Reconcile the records of each to one storage driver, "+
					"or keep it, as \"Releases Cleanup Holds\" in DEVELOPMENT.md describes")
			f.wantUntouched(t)
			f.wantOutput(t, `level=WARN msg="holding helm release, which has records under both helm storage drivers and matches no component, `+
				`so cleanup cannot tell whether AICR installed it" release=extras namespace=`+tt.ns)
		})
	}
}

// releaseRecord is revision 1 of the AICR-stamped release extras in namespace
// nodewright, as Helm stores it: its metadata and its encoded payload.
func releaseRecord(t *testing.T) (metav1.ObjectMeta, string) {
	t.Helper()
	release := fmt.Sprintf(`{"name":"extras","namespace":"nodewright","version":1,"info":{"status":"deployed"},`+
		`"chart":{"metadata":{"name":"extras","version":"0.1.0","annotations":{%q:"v1.0.0",%q:"v0.23.0"}}}}`,
		header.AnnotationComponentVersion, header.AnnotationGeneratedBy)
	var buf bytes.Buffer
	zip := gzip.NewWriter(&buf)
	if _, err := zip.Write([]byte(release)); err != nil {
		t.Fatal(err)
	}
	if err := zip.Close(); err != nil {
		t.Fatal(err)
	}
	return metav1.ObjectMeta{
		Name: "sh.helm.release.v1.extras.v1", Namespace: "nodewright",
		Labels: map[string]string{"owner": "helm", "name": "extras", "status": "deployed", "version": "1"},
	}, base64.StdEncoding.EncodeToString(buf.Bytes())
}

// TestRunStopsForDualDriverRecords reads real Helm storage records through
// inventory.ReadReleases, with and without helm: a stamped release no catalog
// component names, with a record under each storage driver, stops cleanup
// before the prompt (#4462). With one record the same release's stamp is read,
// so the second record is what makes cleanup hold it.
func TestRunStopsForDualDriverRecords(t *testing.T) {
	tests := []struct {
		name            string
		dualDriver      bool
		withoutHelm     bool
		wantCode        errors.ErrorCode // empty for a run that completes
		wantErr         string
		wantUninstalled []string
	}{
		{
			name: "both drivers, helm installed", dualDriver: true, wantCode: errors.ErrCodeConflict,
			wantErr: "cannot tell whether AICR installed 1 helm releases with records under both storage drivers (nodewright/extras)",
		},
		{
			name: "both drivers, no helm", dualDriver: true, withoutHelm: true, wantCode: errors.ErrCodeUnavailable,
			wantErr: "1 helm releases with records under both storage drivers, which AICR may have installed (nodewright/extras)",
		},
		{name: "one driver, helm installed", wantUninstalled: []string{"nodewright/extras"}},
		{
			name: "one driver, no helm", withoutHelm: true, wantCode: errors.ErrCodeUnavailable,
			wantErr: "the cluster holds 1 AICR helm releases (nodewright/extras)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta, payload := releaseRecord(t)
			objs := append(clusterObjects(), &corev1.Secret{
				ObjectMeta: meta, Type: "helm.sh/release.v1", Data: map[string][]byte{"release": []byte(payload)},
			})
			if tt.dualDriver {
				objs = append(objs, &corev1.ConfigMap{ObjectMeta: meta, Data: map[string]string{"release": payload}})
			}
			f := newFixture(objs, clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "extras", Namespace: "nodewright"}}
			c := f.cleaner(options{})
			c.setScope(testNamespaces, nil)
			c.components = []inventory.Component{{Name: "gpu-operator", Namespace: "gpu-operator"}}
			read := func(ctx context.Context, opts inventory.Options) (inventory.Releases, error) {
				if opts.Deployer == inventory.DeployerArgoCD {
					return inventory.Releases{}, nil
				}
				opts.Client = f.kube
				return inventory.ReadReleases(ctx, opts)
			}
			c.readReleases, c.readRecords = read, read
			if tt.withoutHelm {
				c.helm = nil
			}
			prompted := false

			err := c.run(context.Background(), func(context.Context, string) bool {
				prompted = true
				return true
			})

			if prompted != (tt.wantCode == "") {
				t.Errorf("prompted = %v, want %v", prompted, tt.wantCode == "")
			}
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantErr)
				f.wantUntouched(t)
				return
			}
			if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !slices.Equal(f.helm.uninstalled, tt.wantUninstalled) {
				t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, tt.wantUninstalled)
			}
		})
	}
}

// A dry run changes nothing, so it says the run would stop and goes on.
func TestRunDryRunReportsHeldRelease(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}, {Name: "extras", Namespace: "nodewright"}}
	c := f.cleaner(options{dryRun: true})
	c.readReleases = heldInventory("nodewright").read

	if err := c.run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	f.wantUntouched(t)
	f.wantOutput(t,
		`level=WARN msg="without --dry-run cleanup would stop here, since it holds helm releases" dryRun=true releases=[nodewright/extras]`,
		`msg="uninstalling helm release" dryRun=true release=gpu-operator`,
	)
}

// --exclude-ns is how an operator keeps a held release on purpose.
func TestRunExcludingHeldReleaseCompletes(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}, {Name: "extras", Namespace: "nodewright"}}
	c := f.cleaner(options{assumeYes: true, keepCRDs: true, excludeNS: []string{"nodewright"}})
	c.readReleases = heldInventory("nodewright").read

	if err := c.run(context.Background(), confirmed); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
		t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
	}
	if got := f.crdNames(t); len(got) != len(clusterCRDs()) {
		t.Errorf("remaining CRDs = %q, want all %d", got, len(clusterCRDs()))
	}
	if !f.namespaceExists(t, "nodewright") {
		t.Error("excluded namespace nodewright was deleted")
	}
}

// TestRunWhenInstalledReleaseReadFails pins that a failed read under a naming
// that reads Helm storage records, which may have hidden a release cleanup
// must hold, stops cleanup, with and without --bundle. A failed Argo CD read
// cannot hide one, so it only leaves the run incomplete.
func TestRunWhenInstalledReleaseReadFails(t *testing.T) {
	const stopped = "could not read the installed helm releases under %s naming, so cleanup stopped before changing the cluster. Fix the cause and retry"
	tests := []struct {
		name     string
		opts     options
		bundle   bool
		failing  inventory.Deployer
		wantCode errors.ErrorCode
		wantErr  string
		wantStop bool
	}{
		{name: "helm naming", failing: inventory.DeployerHelm, wantCode: errors.ErrCodeUnauthorized, wantErr: fmt.Sprintf(stopped, "helm"), wantStop: true},
		{name: "flux naming", failing: inventory.DeployerFlux, wantCode: errors.ErrCodeUnauthorized, wantErr: fmt.Sprintf(stopped, "flux"), wantStop: true},
		{
			name: "flux naming under --bundle", bundle: true, failing: inventory.DeployerFlux,
			wantCode: errors.ErrCodeUnauthorized, wantErr: fmt.Sprintf(stopped, "flux"), wantStop: true,
		},
		{
			// The keep flags do not stop phase 1 from deleting CRDs.
			name: "helm naming under --bundle with both keep flags", bundle: true, failing: inventory.DeployerHelm,
			opts:     options{keepCRDs: true, keepNamespaces: true},
			wantCode: errors.ErrCodeUnauthorized, wantErr: fmt.Sprintf(stopped, "helm"), wantStop: true,
		},
		{
			name: "argocd naming", failing: inventory.DeployerArgoCD,
			wantCode: errors.ErrCodeInternal, wantErr: "skipped: ownership read under argocd naming ([UNAUTHORIZED] cannot list)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}}
			inv := &fakeInventory{
				errs: map[inventory.Deployer]error{tt.failing: errors.New(errors.ErrCodeUnauthorized, "cannot list")},
				results: map[inventory.Deployer]inventory.Releases{
					inventory.DeployerHelm: {Components: map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator", "gpu-operator")}}},
				},
			}
			opts := tt.opts
			opts.assumeYes = true
			c := f.cleaner(opts)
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

			errorstest.WantError(t, err, tt.wantCode, tt.wantErr)
			if tt.wantStop {
				f.wantUntouched(t)
				return
			}
			if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
				t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
			}
			if got := f.crdNames(t); len(got) != 2 { // the two outside aicrCRDGroups
				t.Errorf("remaining CRDs = %q, want 2", got)
			}
		})
	}
}

// A run interrupted while reading the installed releases stops there, since it
// does not know what it must hold.
func TestRunInterruptedWhileReadingInstalledReleases(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newFixture(clusterObjects(), clusterCRDs()...)
	c := f.cleaner(options{assumeYes: true})
	c.readReleases = func(context.Context, inventory.Options) (inventory.Releases, error) {
		cancel()
		return inventory.Releases{}, errors.New(errors.ErrCodeInternal, "read aborted")
	}

	err := c.run(ctx, confirmed)

	errorstest.WantError(t, err, errors.ErrCodeCanceled, "cleanup interrupted while reading the installed releases")
	f.wantUntouched(t)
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
