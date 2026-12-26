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
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"aicr.run/pkg/bundler/bundleinfo"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/inventory"
)

// writeBundle writes a bundle-info.yaml recording releases as deployer
// installed them, and returns the bundle directory.
func writeBundle(t *testing.T, deployer string, releases ...bundleinfo.Release) string {
	t.Helper()
	dir := t.TempDir()
	info := &bundleinfo.BundleInfo{
		Build: bundleinfo.Build{
			Deployer: deployer,
			Recipe:   bundleinfo.Recipe{Path: "recipe.yaml", Digest: "sha256:0000"},
		},
		Layout: bundleinfo.Layout{Entrypoint: "deploy.sh", Releases: releases},
	}
	if _, err := bundleinfo.Write(context.Background(), dir, info); err != nil {
		t.Fatalf("write bundle info: %v", err)
	}
	return dir
}

func bundleRelease(name, component, namespace string) bundleinfo.Release {
	return bundleinfo.Release{Name: name, Component: component, Namespace: namespace, Path: "001-" + name}
}

func bundleReleases() []bundleinfo.Release {
	return []bundleinfo.Release{
		bundleRelease("gpu-operator-pre", "gpu-operator", "gpu-operator"),
		bundleRelease("gpu-operator", "gpu-operator", "gpu-operator"),
		bundleRelease("dra-node-labeler", "dra-node-labeler", "kube-system"),
	}
}

func TestLoadBundle(t *testing.T) {
	tests := []struct {
		deployer     string
		wantReleases map[releaseKey]string
	}{
		{"helm", map[releaseKey]string{
			{"gpu-operator-pre", "gpu-operator"}: "",
			{"gpu-operator", "gpu-operator"}:     "",
			{"dra-node-labeler", "kube-system"}:  "",
		}},
		{"flux", map[releaseKey]string{
			{"gpu-operator-gpu-operator-pre", "gpu-operator"}: fluxManaged,
			{"gpu-operator-gpu-operator", "gpu-operator"}:     fluxManaged,
			{"kube-system-dra-node-labeler", "kube-system"}:   fluxManaged,
		}},
		{"argocd", nil},
	}
	for _, tt := range tests {
		t.Run(tt.deployer, func(t *testing.T) {
			dir := writeBundle(t, tt.deployer, bundleReleases()...)

			got, err := loadBundle(context.Background(), dir)
			if err != nil {
				t.Fatalf("loadBundle() error = %v", err)
			}
			if got.deployer != inventory.Deployer(tt.deployer) {
				t.Errorf("deployer = %q, want %q", got.deployer, tt.deployer)
			}
			if !maps.Equal(got.owners.releases, tt.wantReleases) {
				t.Errorf("owned releases = %v, want %v", got.owners.releases, tt.wantReleases)
			}
			if len(got.owners.names) > 0 {
				t.Errorf("owned names = %v, want none, since the bundle names every release", got.owners.names)
			}
			if want := []string{"gpu-operator"}; !slices.Equal(got.namespaces, want) {
				t.Errorf("namespaces = %q, want %q, without the not-owned kube-system", got.namespaces, want)
			}
		})
	}
}

func TestLoadBundleRejectsUnreadableBundles(t *testing.T) {
	file := filepath.Join(t.TempDir(), "bundle-info.yaml")
	if err := os.WriteFile(file, []byte("kind: BundleInfo\n"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	malformed := t.TempDir()
	if err := os.WriteFile(filepath.Join(malformed, bundleinfo.FileName), []byte("kind: Recipe\n"), 0o600); err != nil {
		t.Fatalf("write bundle info: %v", err)
	}
	// Only a split set's root holds bundle-info.yaml, not its class directories.
	splitClass := filepath.Join(writeBundle(t, "helm", bundleReleases()...), "ops")
	if err := os.Mkdir(splitClass, 0o700); err != nil {
		t.Fatalf("create class directory: %v", err)
	}
	tests := []struct {
		name string
		dir  string
	}{
		{"missing directory", filepath.Join(t.TempDir(), "typo")},
		{"a file", file},
		{"malformed bundle-info.yaml", malformed},
		{"no bundle-info.yaml", t.TempDir()},
		{"split class directory", splitClass},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := loadBundle(context.Background(), tt.dir)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		})
	}
}

// TestRunWithBundle drives a helm bundle through phases 1 and 4. Only the
// bundle's release is uninstalled and only its namespace deleted, though the
// catalog owns the others, and no per-run check namespace is swept.
func TestRunWithBundle(t *testing.T) {
	f := newFixture(clusterObjects(), clusterCRDs()...)
	f.helm.releases = clusterReleases()
	b, err := loadBundle(context.Background(), writeBundle(t, "helm", bundleReleases()...))
	if err != nil {
		t.Fatalf("loadBundle() error = %v", err)
	}
	c := f.cleaner(options{assumeYes: true})
	c.bundle, c.namespaces, c.owners = &b, b.namespaces, b.owners

	if err := c.run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
		t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
	}
	if f.namespaceExists(t, "gpu-operator") {
		t.Error("the bundle's namespace gpu-operator was not deleted")
	}
	for _, ns := range []string{"skyhook", "nodewright", "gang-scheduling-test", "gang-scheduling-test-abc12", "default"} {
		if !f.namespaceExists(t, ns) {
			t.Errorf("namespace %s, which the bundle did not install, was deleted", ns)
		}
	}
	f.wantOutput(t, `msg="limiting helm uninstall and namespace deletion to what the bundle installed" bundle=`+b.dir+
		` deployer=helm releases=3 namespaces=[gpu-operator]`)
}

func TestRunWithArgoCDBundleWarns(t *testing.T) {
	f := newFixture(nil)
	b, err := loadBundle(context.Background(), writeBundle(t, "argocd", bundleReleases()...))
	if err != nil {
		t.Fatalf("loadBundle() error = %v", err)
	}
	c := f.cleaner(options{dryRun: true})
	c.bundle, c.namespaces, c.owners = &b, b.namespaces, b.owners

	if err := c.run(context.Background(), nil); err != nil {
		t.Fatalf("run() error = %v", err)
	}
	f.wantOutput(t, `level=WARN msg="the bundle's deployer installs Argo CD Applications rather than helm releases`)
}

// Without helm, --bundle checks every AICR release record in the registry's
// namespaces and the bundle's, since phase 3 deletes CRDs cluster-wide, while
// ownership stays limited to the bundle.
func TestRunWithBundleWithoutHelm(t *testing.T) {
	recordsIn := func(namespace string) *fakeInventory {
		return &fakeInventory{results: map[inventory.Deployer]inventory.Releases{
			inventory.DeployerHelm: {Components: map[string][]inventory.Record{"gpu-operator": {helmRecord("gpu-operator", namespace)}}},
		}}
	}
	tests := []struct {
		name     string
		inv      *fakeInventory
		wantCode errors.ErrorCode // empty for success
		wantErr  string
	}{
		{name: "Argo CD bundle with no release records proceeds", inv: &fakeInventory{}},
		{
			name:     "a record in the bundle's namespace stops cleanup",
			inv:      recordsIn("gpu-operator"),
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "(gpu-operator/gpu-operator)",
		},
		{
			name:     "a record in a namespace only the bundle installs into stops cleanup",
			inv:      recordsIn("team-net"),
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "(team-net/gpu-operator)",
		},
		{
			name:     "a record in aicr-validation stops cleanup",
			inv:      recordsIn(defaults.ValidationNamespace),
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "(" + defaults.ValidationNamespace + "/gpu-operator)",
		},
		{
			name:     "a record in a registry namespace outside the bundle stops cleanup",
			inv:      recordsIn("skyhook"),
			wantCode: errors.ErrCodeUnavailable,
			wantErr:  "(skyhook/gpu-operator)",
		},
		{
			name:     "a failed read stops cleanup",
			inv:      &fakeInventory{errs: map[inventory.Deployer]error{inventory.DeployerHelm: errors.New(errors.ErrCodeTimeout, "list secrets timed out")}},
			wantCode: errors.ErrCodeTimeout,
			wantErr:  "could not be checked for AICR helm releases",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			b, err := loadBundle(context.Background(), writeBundle(t, "argocd", bundleOnlyReleases()...))
			if err != nil {
				t.Fatalf("loadBundle() error = %v", err)
			}
			c := f.cleaner(options{assumeYes: true})
			c.helm = nil
			c.setScope(testNamespaces, &b)
			c.readRecords = tt.inv.read

			err = c.run(context.Background(), nil)

			if want := []inventory.Deployer{inventory.DeployerHelm}; !slices.Equal(tt.inv.asked, want) {
				t.Errorf("read the inventory under %q, want %q", tt.inv.asked, want)
			}
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("run() error = %v", err)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, tt.wantErr)
			if got := slices.Concat(mutations(f.kube.Actions()), mutations(f.dyn.Actions())); len(got) > 0 {
				t.Errorf("run mutated the cluster: %q", got)
			}
		})
	}
}

// TestRunWithBundleHoldsDualDriverRelease pins that --bundle, which still
// deletes CRDs cluster-wide, holds a dual-driver release no bundle release
// names, without widening ownership past the bundle.
func TestRunWithBundleHoldsDualDriverRelease(t *testing.T) {
	const holdSummary = "CRDs of gpu-operator/extras kept, since cleanup cannot tell whether AICR installed those releases"
	tests := []struct {
		name        string
		errs        map[inventory.Deployer]error
		wantHeld    []string
		wantSkipped []string
		wantErr     []string
		wantOutput  []string
	}{
		{
			name:     "holds the release the bundle does not own",
			wantHeld: []string{"gpu-operator/extras"},
			wantErr:  []string{holdSummary},
			wantOutput: []string{
				`level=INFO msg="keeping namespace that holds helm releases AICR does not own" namespace=gpu-operator releases=[extras]`,
			},
		},
		{
			// An Argo CD read could hold nothing, so it is not made.
			name:     "a failing argocd read is not made",
			errs:     map[inventory.Deployer]error{inventory.DeployerArgoCD: errors.New(errors.ErrCodeUnauthorized, "cannot list applications")},
			wantHeld: []string{"gpu-operator/extras"},
			wantErr:  []string{holdSummary},
		},
		{
			name:     "a failed read leaves the run incomplete",
			errs:     map[inventory.Deployer]error{inventory.DeployerFlux: errors.New(errors.ErrCodeUnauthorized, "cannot list secrets")},
			wantHeld: []string{"gpu-operator/extras"},
			// The failed read, not the hold, keeps the namespaces.
			wantSkipped: []string{
				"dual-driver release read under flux naming ([UNAUTHORIZED] cannot list secrets)",
				"CRD deletion: " + holdReadFailedReason,
				"namespace deletion: " + holdReadFailedReason,
			},
			wantErr: []string{"incomplete: CRDs of gpu-operator/extras kept",
				"skipped: dual-driver release read under flux naming ([UNAUTHORIZED] cannot list secrets)"},
			wantOutput: []string{
				`level=WARN msg="could not read installed releases, so a release cleanup must hold may go unheld and lose its CRDs" naming=flux`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{
				{Name: "gpu-operator", Namespace: "gpu-operator"},
				{Name: "extras", Namespace: "gpu-operator"},
				{Name: "nodewright", Namespace: "nodewright"},
			}
			dir := writeBundle(t, "helm", bundleReleases()...)
			b, err := loadBundle(context.Background(), dir)
			if err != nil {
				t.Fatalf("loadBundle() error = %v", err)
			}
			want, err := loadBundle(context.Background(), dir)
			if err != nil {
				t.Fatalf("loadBundle() error = %v", err)
			}
			inv := &fakeInventory{errs: tt.errs, results: map[inventory.Deployer]inventory.Releases{
				inventory.DeployerHelm: {
					Components: map[string][]inventory.Record{"nodewright": {helmRecord("nodewright", "nodewright")}},
					Stamped:    []inventory.Record{helmRecord("team-extras", "nodewright")},
					UnmatchedDualDriver: []inventory.UnprovenRecord{
						dualDriverRecord("extras", "gpu-operator"),
						dualDriverRecord("gpu-operator-pre", "gpu-operator"), // the bundle installed it
					},
				},
				inventory.DeployerFlux: {
					UnmatchedDualDriver: []inventory.UnprovenRecord{
						dualDriverRecord("extras", "gpu-operator"),
						// Outside the bundle, but the helm naming attributes it.
						dualDriverRecord("nodewright", "nodewright"),
					},
				},
			}}
			c := f.cleaner(options{assumeYes: true})
			c.setScope(testNamespaces, &b)
			c.readReleases = inv.read

			err = c.run(context.Background(), confirmed)

			for _, msg := range tt.wantErr {
				errorstest.WantError(t, err, errors.ErrCodeInternal, msg)
			}
			if want := []inventory.Deployer{inventory.DeployerHelm, inventory.DeployerFlux}; !slices.Equal(inv.asked, want) {
				t.Errorf("read namings %q, want %q", inv.asked, want)
			}
			if !slices.Equal(c.skipped, tt.wantSkipped) {
				t.Errorf("skipped = %q, want %q", c.skipped, tt.wantSkipped)
			}
			if !slices.Equal(c.held, tt.wantHeld) {
				t.Errorf("held = %q, want %q", c.held, tt.wantHeld)
			}
			if !maps.Equal(c.owners.releases, want.owners.releases) || len(c.owners.names) > 0 {
				t.Errorf("owners = %+v, want only the bundle's %+v", c.owners, want.owners)
			}
			if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
				t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
			}
			if got := f.crdNames(t); len(got) != len(clusterCRDs()) {
				t.Errorf("remaining CRDs = %q, want all %d", got, len(clusterCRDs()))
			}
			if !f.namespaceExists(t, "gpu-operator") {
				t.Error("namespace gpu-operator, which holds the held release, was deleted")
			}
			if strings.Contains(f.out.String(), "recognized helm release by its AICR stamp") {
				t.Errorf("--bundle widened ownership by the stamp\noutput:\n%s", f.out.String())
			}
			f.wantOutput(t, tt.wantOutput...)
		})
	}
}

// With both keep flags, --bundle reads nothing to hold: phase 1 uninstalls
// only the bundle's releases, and the flags keep everything a hold would, so
// a read the identity is denied must not leave the run incomplete. With one
// flag the hold can still keep something, so the read is made.
func TestRunWithBundleReadsToHoldOnlyWhenTheHoldCanKeepSomething(t *testing.T) {
	denied := errors.New(errors.ErrCodeUnauthorized, "cannot list secrets")
	tests := []struct {
		name      string
		opts      options
		wantReads []inventory.Deployer
		wantErr   string // empty for success
	}{
		{name: "both keep flags", opts: options{keepCRDs: true, keepNamespaces: true}},
		{
			name:      "--keep-crds",
			opts:      options{keepCRDs: true},
			wantReads: []inventory.Deployer{inventory.DeployerHelm, inventory.DeployerFlux},
			wantErr:   "skipped: dual-driver release read under helm naming",
		},
		{
			name:      "--keep-namespaces",
			opts:      options{keepNamespaces: true},
			wantReads: []inventory.Deployer{inventory.DeployerHelm, inventory.DeployerFlux},
			wantErr:   "skipped: dual-driver release read under helm naming",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(clusterObjects(), clusterCRDs()...)
			f.helm.releases = []helmRelease{{Name: "gpu-operator", Namespace: "gpu-operator"}}
			b, err := loadBundle(context.Background(), writeBundle(t, "helm", bundleReleases()...))
			if err != nil {
				t.Fatalf("loadBundle() error = %v", err)
			}
			inv := &fakeInventory{errs: map[inventory.Deployer]error{inventory.DeployerHelm: denied, inventory.DeployerFlux: denied}}
			opts := tt.opts
			opts.assumeYes = true
			c := f.cleaner(opts)
			c.setScope(testNamespaces, &b)
			c.readReleases = inv.read

			err = c.run(context.Background(), confirmed)

			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("run() error = %v, want nil", err)
				}
			} else {
				errorstest.WantError(t, err, errors.ErrCodeInternal, tt.wantErr)
			}
			if !slices.Equal(inv.asked, tt.wantReads) {
				t.Errorf("read namings %q, want %q", inv.asked, tt.wantReads)
			}
			if want := []string{"gpu-operator/gpu-operator"}; !slices.Equal(f.helm.uninstalled, want) {
				t.Errorf("uninstalled = %q, want %q", f.helm.uninstalled, want)
			}
		})
	}
}

// bundleOnlyReleases adds a release in a namespace the registry fixture does
// not own.
func bundleOnlyReleases() []bundleinfo.Release {
	return append(bundleReleases(), bundleRelease("network-operator", "network-operator", "team-net"))
}

func TestSetScope(t *testing.T) {
	b, err := loadBundle(context.Background(), writeBundle(t, "helm", bundleOnlyReleases()...))
	if err != nil {
		t.Fatalf("loadBundle() error = %v", err)
	}
	owned := []string{"gpu-operator", "skyhook"}
	withValidation := sortedUnion(owned, []string{defaults.ValidationNamespace})
	tests := []struct {
		name           string
		bundle         *bundleScope
		wantNamespaces []string
		wantRecordNS   []string
	}{
		{"registry", nil, owned, withValidation},
		{"bundle", &b, []string{"gpu-operator", "team-net"}, sortedUnion(withValidation, []string{"team-net"})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &cleaner{}
			c.setScope(owned, tt.bundle)
			if c.readRecords == nil {
				t.Error("readRecords is nil, so the check without helm cannot read release records")
			}
			if c.readReleases == nil {
				t.Error("readReleases is nil, so cleanup holds no dual-driver release")
			}
			if !slices.Equal(c.namespaces, tt.wantNamespaces) {
				t.Errorf("namespaces = %q, want %q", c.namespaces, tt.wantNamespaces)
			}
			if !slices.Equal(c.recordNamespaces, tt.wantRecordNS) {
				t.Errorf("recordNamespaces = %q, want %q", c.recordNamespaces, tt.wantRecordNS)
			}
			if c.bundle != tt.bundle {
				t.Errorf("bundle = %v, want %v", c.bundle, tt.bundle)
			}
			if tt.bundle != nil && !reflect.DeepEqual(c.owners, tt.bundle.owners) {
				t.Errorf("owners = %+v, want the bundle's %+v", c.owners, tt.bundle.owners)
			}
		})
	}
}

func TestSortedUnion(t *testing.T) {
	if got, want := sortedUnion([]string{"b", "a"}, []string{"c", "a"}), []string{"a", "b", "c"}; !slices.Equal(got, want) {
		t.Errorf("sortedUnion() = %q, want %q", got, want)
	}
}
