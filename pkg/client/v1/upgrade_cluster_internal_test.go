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

package aicr

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"aicr.run/pkg/errors"

	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/inventory"
	"aicr.run/pkg/recipe/providertest"
	"aicr.run/pkg/upgrade"
)

// Component names here are synthetic and match no registry entry, so no
// transition record applies to any of them. ADR-021's testing strategy forbids
// asserting a verdict for a real component; the same reasoning keeps the
// at-risk assertions off the real records' affectedResources, which every pin
// bump may legitimately change.

// clusterRecipe writes a hydrated RecipeResult carrying the given
// component-to-version table, which is all UpgradeCheck reads from the `to`
// side.
func clusterRecipe(t *testing.T, path string, components map[string]string) string {
	t.Helper()
	doc := "kind: RecipeResult\napiVersion: aicr.run/v1\nmetadata:\n  version: test\ncomponentRefs:\n"
	names := make([]string, 0, len(components))
	for name := range components {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		doc += fmt.Sprintf("  - name: %s\n    type: Helm\n    source: https://charts.invalid/synthetic\n    version: %s\n",
			name, components[name])
	}
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("setup: write %s: %v", path, err)
	}

	return path
}

// fakeCluster substitutes both cluster entry points and records what reached
// them, including the order, which is what the scan's dependence on the match
// results is observable through.
type fakeCluster struct {
	calls    []string
	readOpts []inventory.Options
	scanOpts []inventory.AtRiskOptions

	result     inventory.Result
	readErr    error
	scanResult inventory.AtRiskResult
	scanErr    error

	crdOpts   []inventory.CRDOwnersOptions
	crdResult inventory.CRDOwnersResult
	crdErr    error
	// onCRDs runs inside the CRD owner read, as onScan does inside the scan.
	onCRDs func()
	// crdRead answers the CRD owner read in place of crdResult and crdErr.
	crdRead func(context.Context, inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error)

	// source is where the client reads recipe data; the zero value is the
	// embedded catalog.
	source *RecipeSourceOption

	// onScan runs inside the scan, which is the only place a test can make
	// the caller's context die while the scan is the operation in flight.
	onScan func()
}

func (f *fakeCluster) client(t *testing.T) *Client {
	t.Helper()
	deps := defaultClientDependencies()
	deps.readInventory = func(_ context.Context, opts inventory.Options) (inventory.Result, error) {
		f.calls = append(f.calls, "read")
		f.readOpts = append(f.readOpts, opts)

		return f.result, f.readErr
	}
	deps.scanAtRisk = func(_ context.Context, opts inventory.AtRiskOptions) (inventory.AtRiskResult, error) {
		f.calls = append(f.calls, "scan")
		f.scanOpts = append(f.scanOpts, opts)
		if f.onScan != nil {
			f.onScan()
		}

		return f.scanResult, f.scanErr
	}
	deps.scanCRDOwners = func(ctx context.Context, opts inventory.CRDOwnersOptions) (inventory.CRDOwnersResult, error) {
		f.calls = append(f.calls, "crds")
		f.crdOpts = append(f.crdOpts, opts)
		if f.onCRDs != nil {
			f.onCRDs()
		}
		if f.crdRead != nil {
			return f.crdRead(ctx, opts)
		}

		return f.crdResult, f.crdErr
	}
	source := EmbeddedSource()
	if f.source != nil {
		source = *f.source
	}
	client, err := newClientWithContextAndDependencies(context.Background(), deps, WithRecipeSource(source))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	return client
}

// Every count is distinct, so a Source adapter that crosses the two readers'
// numbers cannot land on the value the assertion expects.
func distinctSourceInfo() inventory.SourceInfo {
	return inventory.SourceInfo{
		Helm: inventory.HelmInfo{
			Read: true, Records: 11, Unattributed: 2, Unreadable: 3, Uninstalled: 4, StampedUnmatched: 5,
		},
		Argo: inventory.ArgoInfo{Applications: 7, Unattributed: 8, Unreadable: 9, Remote: 10, Unplaced: 12},
	}
}

// rowsFailing is what Summary.Failing is allowed to count. Asserting a literal
// zero instead would pass on a fixture whose rows happen not to fail, and the
// at-risk sections are exactly the ones that must never reach it.
func rowsFailing(report *upgrade.Report) int {
	failing := 0
	for _, c := range report.Components {
		if c.FailsRun {
			failing++
		}
	}

	return failing
}

func TestUpgradeCheckFromClusterReadsTheInstalledInventory(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
		"synthetic-alpha": "1.2.0", // installed at the target, so no row
		"synthetic-beta":  "0.19.0",
		"synthetic-new":   "0.1.0",
	})
	kubeconfig := filepath.Join(dir, "kubeconfig")

	f := &fakeCluster{
		result: inventory.Result{
			Versions: map[string]string{
				"synthetic-alpha": "1.2.0",
				"synthetic-beta":  "0.18.0",
				"synthetic-gone":  "2.0.0",
			},
			// synthetic-gone is absent from the target and stamped, so its
			// removed row carries no ownership warning. synthetic-beta is
			// unstamped and in the target, and still compares; unstamped
			// removed rows likewise still report, with the warning naming
			// the components whose ownership cannot be established.
			Stamped: map[string]bool{"synthetic-gone": true},
			Source:  distinctSourceInfo(),
		},
	}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From:       FromCluster,
		To:         to,
		Deployer:   "HELM", // folded by ParseDeployerType; the read must get the canonical name
		Kubeconfig: kubeconfig,
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}

	if len(f.readOpts) != 1 {
		t.Fatalf("inventory read called %d times, want once", len(f.readOpts))
	}
	opts := f.readOpts[0]
	if opts.Deployer != inventory.DeployerHelm {
		t.Errorf("read Deployer = %q, want %q; an unrecognized name matches no release and would "+
			"report a fully deployed cluster as bare", opts.Deployer, inventory.DeployerHelm)
	}
	if opts.Kubeconfig != kubeconfig {
		t.Errorf("read Kubeconfig = %q, want %q", opts.Kubeconfig, kubeconfig)
	}
	if len(opts.Components) == 0 {
		t.Fatal("read got no components, so it could only report that nothing is installed")
	}
	seen := map[string]struct{}{}
	for _, c := range opts.Components {
		if c.Name == "" {
			t.Errorf("read got a component with no name: %#v", c)
		}
		if _, dup := seen[c.Name]; dup {
			t.Errorf("read got component %q twice", c.Name)
		}
		seen[c.Name] = struct{}{}
	}

	got := map[string]upgrade.ChangeKind{}
	for _, c := range report.Components {
		got[c.Component] = c.Change
	}
	want := map[string]upgrade.ChangeKind{
		"synthetic-beta": upgrade.ChangeVersion,
		"synthetic-gone": upgrade.ChangeRemoved,
		"synthetic-new":  upgrade.ChangeAdded,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %v, want %v; the cluster read must supply the `from` table", got, want)
	}
	for _, c := range report.Components {
		if c.Component == "synthetic-beta" && (c.From != "0.18.0" || c.To != "0.19.0") {
			t.Errorf("synthetic-beta row = %s -> %s, want 0.18.0 -> 0.19.0", c.From, c.To)
		}
	}

	if report.From != FromCluster {
		t.Errorf("report.From = %q, want %q", report.From, FromCluster)
	}
	if report.Source == nil {
		t.Fatal("report.Source is nil; a cluster read with nothing recognized is indistinguishable " +
			"from an empty cluster without it")
	}
	wantSource := upgrade.ReportSource{
		Kubeconfig: kubeconfig,
		Matched:    3,
		Helm: upgrade.ReportSourceHelm{
			Read: true, Records: 11, Unattributed: 2, Unreadable: 3, Uninstalled: 4, StampedUnmatched: 5,
		},
		Argo: upgrade.ReportSourceArgo{Applications: 7, Unattributed: 8, Unreadable: 9, Remote: 10, Unplaced: 12},
	}
	if !reflect.DeepEqual(*report.Source, wantSource) {
		t.Errorf("report.Source = %#v, want %#v", *report.Source, wantSource)
	}

	// The read recovers no values, and the `from` identities are copied from
	// the target, so compared names could only ever read as held.
	if report.ObjectNamesCompared || !strings.Contains(report.ObjectNamesSkipped, "cluster read") {
		t.Errorf("ObjectNamesCompared = %v, ObjectNamesSkipped = %q; a cluster source must withdraw the "+
			"object-name axis and say why", report.ObjectNamesCompared, report.ObjectNamesSkipped)
	}
}

// TestUpgradeCheckFromClusterStillReportsUnstampedRemovals pins the
// ownership limitation behind #3031: a Helm release installed under a
// component's name still reports as removed when the target does not
// carry the component, because an absent stamp cannot distinguish
// another team's install from AICR's own direct upstream installs
// (the warning itself is pinned by
// TestWarnUnattributedRemovalsNamesComponents). A stamped release absent
// from the target reports removed as before, an unstamped release the
// target does carry compares, and an Argo CD read is unchanged because an
// Application carries no stamp to check.
func TestUpgradeCheckFromClusterStillReportsUnstampedRemovals(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		deployer string
		want     map[string]upgrade.ChangeKind
	}{
		{
			name:     "helm still reports the foreign release with its stamped removal",
			deployer: "helm",
			want: map[string]upgrade.ChangeKind{
				"synthetic-beta":    upgrade.ChangeVersion,
				"synthetic-foreign": upgrade.ChangeRemoved,
				"synthetic-retired": upgrade.ChangeRemoved,
			},
		},
		{
			// Helmfile shares the helm gate and the bare-name transform,
			// and is named in #3031 itself, so it gets its own row rather
			// than riding on helm's. The helmSourced gate itself is
			// pinned by TestUpgradeCheckWarnsOnUnattributedRemovals.
			name:     "helmfile still reports the foreign release with its stamped removal",
			deployer: "helmfile",
			want: map[string]upgrade.ChangeKind{
				"synthetic-beta":    upgrade.ChangeVersion,
				"synthetic-foreign": upgrade.ChangeRemoved,
				"synthetic-retired": upgrade.ChangeRemoved,
			},
		},
		{
			name:     "argocd keeps both removals, having no stamp to check",
			deployer: "argocd",
			want: map[string]upgrade.ChangeKind{
				"synthetic-beta":    upgrade.ChangeVersion,
				"synthetic-foreign": upgrade.ChangeRemoved,
				"synthetic-retired": upgrade.ChangeRemoved,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
				"synthetic-beta": "0.19.0",
			})
			f := &fakeCluster{result: inventory.Result{
				Versions: map[string]string{
					// In the target and unstamped: still compared, since a
					// pre-stamp cluster or a direct upstream-chart install
					// has no stamp to offer.
					"synthetic-beta": "0.18.0",
					// Absent from the target with no stamp: a foreign
					// same-named install under helm, an ordinary Argo CD
					// Application under argocd.
					"synthetic-foreign": "2.0.0",
					// Absent from the target and stamped: attributed removal with
					// recorded stamp provenance.
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  distinctSourceInfo(),
			}}
			client := f.client(t)

			report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: tt.deployer,
			})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}

			got := map[string]upgrade.ChangeKind{}
			for _, c := range report.Components {
				got[c.Component] = c.Change
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("rows = %v, want %v", got, tt.want)
			}
			// Matched accounts for the read, not the comparison: the read
			// resolved all three records either way, so reporting policy
			// must not rewrite what the read found.
			if report.Source == nil || report.Source.Matched != 3 {
				t.Errorf("report.Source = %+v, want Matched 3", report.Source)
			}
		})
	}
}

// replacementSource is a two-component registry whose arriving component
// declares a manual replacement of the departing one. The shipped registry
// declares no replacement today, so the joined-row behavior a cluster read
// must preserve can only be exercised against a synthetic record like this.
func replacementSource(t *testing.T) RecipeSourceOption {
	t.Helper()

	const registry = "apiVersion: aicr.run/v1beta1\n" +
		"kind: ComponentRegistry\n" +
		"components:\n" +
		"  - name: synthetic-oldgate\n" +
		"    helm:\n" +
		"      defaultVersion: \"0.17.0\"\n" +
		"  - name: synthetic-newgate\n" +
		"    helm:\n" +
		"      defaultVersion: \"0.18.0\"\n" +
		"    upgrades:\n" +
		"      file: components/synthetic-newgate/upgrades.yaml\n"
	const record = "apiVersion: aicr.run/v1beta1\n" +
		"kind: ComponentUpgrades\n" +
		"component: synthetic-newgate\n" +
		"transitions:\n" +
		"  - from: \"<0.18.0\"\n" +
		"    to: \">=0.18.0 <=0.18.0\"\n" +
		"    verdict: manual\n" +
		"    summary: synthetic-newgate replaces synthetic-oldgate\n" +
		"    stepsByDeployer:\n" +
		"      - steps:\n" +
		"          - id: rename\n" +
		"            description: do the thing\n" +
		"replaces:\n" +
		"  component: synthetic-oldgate\n" +
		"  verdict: manual\n" +
		"  summary: synthetic-newgate supersedes synthetic-oldgate\n" +
		"  stepsByDeployer:\n" +
		"    - steps:\n" +
		"        - id: uninstall-oldgate\n" +
		"          description: uninstall synthetic-oldgate before installing synthetic-newgate\n"

	dir := providertest.WriteDir(t, map[string][]byte{
		"registry.yaml": []byte(registry),
		"components/synthetic-newgate/upgrades.yaml": []byte(record),
	})

	return FilesystemSource(dir)
}

// TestUpgradeCheckFromClusterPreservesDeclaredReplacement pins replacement
// joining from a cluster read: a validated replaces declaration joins its
// attributed predecessor (stamped or not) into the arriving component's
// manual replaced row with steps, or the arrival reads as plain added and
// exits zero. The join checks predecessor presence only, so a selected
// foreign version (the mixed-tenant case, where inventory selection picked
// an unstamped record over a stamped one elsewhere) still joins, while no
// declaration at all leaves the ordinary foreign removal reporting as
// before. Diagnostics keyed by the departing component are carried onto
// the replaced row in their own additive fields (PredecessorUnproven and
// PassedOverStamped) rather than orphaned under a name no row carries or
// widening Unproven beyond its component-only contract.
func TestUpgradeCheckFromClusterPreservesDeclaredReplacement(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		deployer       string
		versions       map[string]string
		passedOver     map[string][]inventory.Record
		unproven       map[string][]inventory.UnprovenRecord
		wantRows       map[string]upgrade.ChangeKind
		wantTicker     string // component expected to carry the manual verdict, or ""
		wantReason     string // unproven reason expected carried onto that row, or ""
		wantPassedOver bool   // a passed-over stamp expected carried onto that row
	}{
		{
			name:     "unstamped predecessor joins the declared replacement",
			deployer: "helm",
			versions: map[string]string{"synthetic-oldgate": "0.17.0"},
			wantRows: map[string]upgrade.ChangeKind{
				"synthetic-newgate": upgrade.ChangeReplaced,
			},
			wantTicker: "synthetic-newgate",
		},
		{
			name:     "selected foreign version does not block the declared replacement",
			deployer: "helmfile",
			versions: map[string]string{"synthetic-oldgate": "9.9.9"},
			passedOver: map[string][]inventory.Record{
				"synthetic-oldgate": {
					{Source: "helm", Name: "synthetic-oldgate", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
				},
			},
			wantRows: map[string]upgrade.ChangeKind{
				"synthetic-newgate": upgrade.ChangeReplaced,
			},
			wantTicker:     "synthetic-newgate",
			wantPassedOver: true,
		},
		{
			name:     "undecodable predecessor joins and carries its diagnostic",
			deployer: "helm",
			versions: map[string]string{"synthetic-oldgate": ""},
			unproven: map[string][]inventory.UnprovenRecord{
				"synthetic-oldgate": {
					{Source: "helm", Name: "synthetic-oldgate", Namespace: "oldgate-ns", Reason: inventory.UnprovenUnreadable},
				},
			},
			wantRows: map[string]upgrade.ChangeKind{
				"synthetic-newgate": upgrade.ChangeReplaced,
			},
			wantTicker: "synthetic-newgate",
			wantReason: "unreadable",
		},
		{
			name:     "no declaration joins an unrelated foreign release",
			deployer: "helm",
			versions: map[string]string{"synthetic-foreign": "2.0.0"},
			wantRows: map[string]upgrade.ChangeKind{
				"synthetic-newgate": upgrade.ChangeAdded,
				"synthetic-foreign": upgrade.ChangeRemoved,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
				"synthetic-newgate": "0.18.0",
			})
			src := replacementSource(t)
			f := &fakeCluster{
				source: &src,
				result: inventory.Result{
					Versions:          tt.versions,
					PassedOverStamped: tt.passedOver,
					Unproven:          tt.unproven,
					Source:            distinctSourceInfo(),
				},
			}
			client := f.client(t)

			report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: tt.deployer,
			})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}

			rows := map[string]upgrade.ReportComponent{}
			got := map[string]upgrade.ChangeKind{}
			for _, c := range report.Components {
				rows[c.Component] = c
				got[c.Component] = c.Change
			}
			if !reflect.DeepEqual(got, tt.wantRows) {
				t.Errorf("rows = %v, want %v", got, tt.wantRows)
			}
			if tt.wantTicker != "" {
				row := rows[tt.wantTicker]
				if row.Verdict != upgrade.VerdictManual || !row.FailsRun || len(row.Steps) == 0 {
					t.Errorf("%s row = verdict %q, failsRun %v, %d steps; want manual, failing, with steps",
						tt.wantTicker, row.Verdict, row.FailsRun, len(row.Steps))
				}
				if !strings.Contains(row.Notes, "synthetic-oldgate") && !strings.Contains(row.Explanation, "synthetic-oldgate") {
					t.Errorf("%s row names no predecessor: notes %q, explanation %q",
						tt.wantTicker, row.Notes, row.Explanation)
				}
				// Diagnostics keyed by the departing component ride onto
				// the replaced row in their own additive fields: matching
				// consumed that component, and the report looks diagnostics
				// up by the arriving name without widening Unproven.
				if tt.wantReason == "" && !tt.wantPassedOver &&
					(len(row.Unproven) != 0 || len(row.PredecessorUnproven) != 0 || len(row.PassedOverStamped) != 0) {

					t.Errorf("%s row carries unproven %+v, predecessor %+v, and passed-over %+v; want no diagnostics",
						tt.wantTicker, row.Unproven, row.PredecessorUnproven, row.PassedOverStamped)
				}
				if tt.wantReason != "" {
					carried := len(row.PredecessorUnproven) == 1 &&
						row.PredecessorUnproven[0].Reason == tt.wantReason &&
						row.PredecessorUnproven[0].Name == "synthetic-oldgate" &&
						len(row.Unproven) == 0
					if !carried {
						t.Errorf("%s PredecessorUnproven = %+v with Unproven %+v, want one %q diagnostic naming synthetic-oldgate and no Unproven records",
							tt.wantTicker, row.PredecessorUnproven, row.Unproven, tt.wantReason)
					}
				}
				if tt.wantPassedOver {
					carried := len(row.PassedOverStamped) == 1 &&
						row.PassedOverStamped[0].Name == "synthetic-oldgate" &&
						len(row.Unproven) == 0 &&
						len(row.PredecessorUnproven) == 0
					if !carried {
						t.Errorf("%s PassedOverStamped = %+v with Unproven %+v and PredecessorUnproven %+v, want one passed-over stamp naming synthetic-oldgate and no unproven records",
							tt.wantTicker, row.PassedOverStamped, row.Unproven, row.PredecessorUnproven)
					}
				}
			}
		})
	}
}

// TestUpgradeCheckFromClusterKeepsUnprovenDiagnostics pins unproven
// diagnostics on removed rows: an attributed release the reader could not
// decode (unreadable, or held by both storage drivers) carries no
// annotations, so its row survives at an empty version with the records
// named and no verdict, preserving the diagnostic without presenting a
// confirmed version or changing strict-mode behavior.
func TestUpgradeCheckFromClusterKeepsUnprovenDiagnostics(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		versions  map[string]string
		unproven  map[string][]inventory.UnprovenRecord
		component string
		wantFrom  string
		wantFail  bool
	}{
		{
			name: "undecodable release absent from the target keeps its diagnostic",
			versions: map[string]string{
				"synthetic-beta":   "1.0.0",
				"synthetic-broken": "",
			},
			unproven: map[string][]inventory.UnprovenRecord{
				"synthetic-broken": {
					{Source: "helm", Name: "synthetic-broken", Namespace: "broken-ns", Reason: inventory.UnprovenUnreadable},
				},
			},
			component: "synthetic-broken",
		},
		{
			name: "dual-driver release absent from the target keeps its diagnostic",
			versions: map[string]string{
				"synthetic-beta":     "1.0.0",
				"synthetic-poisoned": "",
			},
			unproven: map[string][]inventory.UnprovenRecord{
				"synthetic-poisoned": {
					{Source: "helm", Name: "synthetic-poisoned", Namespace: "poisoned-ns", Reason: inventory.UnprovenDualDriver},
				},
			},
			component: "synthetic-poisoned",
		},
		{
			name: "unproven release in the target still fails as unversioned",
			versions: map[string]string{
				"synthetic-beta": "",
			},
			unproven: map[string][]inventory.UnprovenRecord{
				"synthetic-beta": {
					{Source: "helm", Name: "synthetic-beta", Namespace: "beta-ns", Reason: inventory.UnprovenUnreadable},
				},
			},
			component: "synthetic-beta",
			wantFail:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
				"synthetic-beta": "1.0.0",
			})
			f := &fakeCluster{result: inventory.Result{
				Versions: tt.versions,
				Unproven: tt.unproven,
				Source:   distinctSourceInfo(),
			}}
			client := f.client(t)

			report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: "helm",
			})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}

			rows := map[string]upgrade.ReportComponent{}
			for _, c := range report.Components {
				rows[c.Component] = c
			}
			row, ok := rows[tt.component]
			if !ok {
				t.Fatalf("rows = %v, want a row for %q carrying its unproven diagnostic", rows, tt.component)
			}
			if row.From != tt.wantFrom {
				t.Errorf("%s From = %q, want %q", tt.component, row.From, tt.wantFrom)
			}
			if row.FailsRun != tt.wantFail {
				t.Errorf("%s FailsRun = %v, want %v (verdict %q)", tt.component, row.FailsRun, tt.wantFail, row.Verdict)
			}
			if len(row.Unproven) == 0 {
				t.Fatalf("%s row names no unproven records: %+v", tt.component, row)
			}
			wantRecords := tt.unproven[tt.component]
			if len(row.Unproven) != len(wantRecords) {
				t.Errorf("%s Unproven = %+v, want %+v", tt.component, row.Unproven, wantRecords)
			} else if row.Unproven[0].Name != wantRecords[0].Name || row.Unproven[0].Reason != string(wantRecords[0].Reason) {
				t.Errorf("%s Unproven = %+v, want %+v", tt.component, row.Unproven, wantRecords)
			}
			if _, present := rows["synthetic-beta"]; tt.component != "synthetic-beta" && present {
				t.Errorf("synthetic-beta is installed at the target version and must not report a row: %+v", rows["synthetic-beta"])
			}
		})
	}
}

// TestUpgradeCheckFromClusterNamesPassedOverStampedCandidate pins
// passed-over naming on removed rows: when selection picks an unstamped record
// in the expected namespace over a stamped install elsewhere (recorded
// provenance, unverified), and no replacement declaration joins the
// component, the stamped candidate must not vanish without a trace. Its
// row reports at the selected version with the passed-over release named
// alongside it as a diagnostic, without presenting the selected version
// as the stamped install's.
func TestUpgradeCheckFromClusterNamesPassedOverStampedCandidate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
		"synthetic-beta": "1.0.0",
	})
	f := &fakeCluster{result: inventory.Result{
		Versions: map[string]string{
			"synthetic-beta":    "1.0.0",
			"synthetic-retired": "9.9.9",
		},
		PassedOverStamped: map[string][]inventory.Record{
			"synthetic-retired": {
				{Source: "helm", Name: "synthetic-retired", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
			},
		},
		Source: distinctSourceInfo(),
	}}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}

	if len(report.Components) != 1 {
		t.Fatalf("rows = %+v, want only the synthetic-retired diagnostic row", report.Components)
	}
	row := report.Components[0]
	if row.Component != "synthetic-retired" || row.Change != upgrade.ChangeRemoved {
		t.Errorf("row = %s/%s, want synthetic-retired removed", row.Component, row.Change)
	}
	if row.From != "9.9.9" {
		t.Errorf("From = %q, want the selected version 9.9.9: the row reports as before, with the diagnostic beside it", row.From)
	}
	if row.Verdict != "" || row.FailsRun {
		t.Errorf("verdict %q, failsRun %v; want no verdict and no strict failure", row.Verdict, row.FailsRun)
	}
	wantPassedOver := []upgrade.ReportPassedOver{
		{Source: "helm", Name: "synthetic-retired", Namespace: "tenant-a"},
	}
	if !reflect.DeepEqual(row.PassedOverStamped, wantPassedOver) {
		t.Errorf("PassedOverStamped = %+v, want %+v", row.PassedOverStamped, wantPassedOver)
	}
	if len(row.Unproven) != 0 {
		t.Errorf("Unproven = %+v, want none: a passed-over stamp left the component versioned", row.Unproven)
	}
	wantNotes := "stays installed; AICR does not uninstall it, stamped-passed-over release synthetic-retired in tenant-a"
	if row.Notes != wantNotes {
		t.Errorf("Notes = %q, want %q", row.Notes, wantNotes)
	}
}

// TestWarnUnattributedRemovalsNamesComponents pins the ownership warning:
// unattributed ordinary removals are named once per run, rows themselves
// are untouched, and the silent cases are a stamped-only run, a run whose
// removals carry AICR's component label, an Argo CD read (helmSourced
// false), and a row carrying an unproven diagnostic. A label recorded for
// a different component does not silence the warned one. Not
// parallel: it swaps the package-level warning hook, which parallel tests
// would race, so subtests stay sequential and each resets the captured
// announcements.
func TestWarnUnattributedRemovalsNamesComponents(t *testing.T) {
	var announced [][]string
	restore := announceUnattributedRemovals
	announceUnattributedRemovals = func(components []string, _ bool) {
		announced = append(announced, components)
	}
	t.Cleanup(func() { announceUnattributedRemovals = restore })

	removed := []upgrade.ComponentResult{
		{Component: "synthetic-foreign", Change: upgrade.ChangeRemoved, From: "2.0.0"},
		{Component: "synthetic-retired", Change: upgrade.ChangeRemoved, From: "1.0.0"},
		{Component: "synthetic-versioned", Change: upgrade.ChangeVersion, From: "1.0.0", To: "2.0.0"},
		{Component: "synthetic-arriving", Change: upgrade.ChangeReplaced, ReplacedComponent: "synthetic-oldgate", To: "2.0.0"},
	}
	stamped := map[string]bool{"synthetic-retired": true}

	tests := []struct {
		name        string
		results     []upgrade.ComponentResult
		owned       map[string]bool
		unproven    map[string][]upgrade.ReportUnproven
		helmSourced bool
		want        []string
	}{
		{
			name:        "names only the unattributed removal",
			results:     removed,
			helmSourced: true,
			want:        []string{"synthetic-foreign"},
		},
		{
			name: "names both unattributed removals in one announcement",
			results: []upgrade.ComponentResult{
				{Component: "synthetic-foreign", Change: upgrade.ChangeRemoved, From: "2.0.0"},
				{Component: "synthetic-other", Change: upgrade.ChangeRemoved, From: "3.0.0"},
				{Component: "synthetic-retired", Change: upgrade.ChangeRemoved, From: "1.0.0"},
			},
			helmSourced: true,
			want:        []string{"synthetic-foreign", "synthetic-other"},
		},
		{
			name:        "silent for an Argo CD read",
			results:     removed,
			helmSourced: false,
		},
		{
			name:        "silent when an unreadable diagnostic explains the row",
			results:     removed,
			helmSourced: true,
			unproven: map[string][]upgrade.ReportUnproven{
				"synthetic-foreign": {{Source: "helm", Name: "synthetic-foreign", Namespace: "team-ns", Reason: "unreadable"}},
			},
		},
		{
			// Passed-over stamps ride PassedOverStamped, not unproven, so
			// this row carries no unproven diagnostic and still warns. The
			// end-to-end passed-over case is pinned through UpgradeCheck.
			name:        "passed-over-only row carries no unproven diagnostic and still warns",
			results:     removed,
			helmSourced: true,
			want:        []string{"synthetic-foreign"},
		},
		{
			name:        "silent when a dual-driver diagnostic explains the row",
			results:     removed,
			helmSourced: true,
			unproven: map[string][]upgrade.ReportUnproven{
				"synthetic-foreign": {
					{Source: "helm", Name: "synthetic-foreign", Namespace: "team-ns", Reason: "dual-driver"},
				},
			},
		},
		{
			name:        "silent when every removal is stamped",
			results:     removed[1:],
			helmSourced: true,
		},
		{
			name:        "silent when the removal carries AICR's component label",
			results:     removed,
			owned:       map[string]bool{"synthetic-foreign": true},
			helmSourced: true,
		},
		{
			name:        "a label recorded for another component does not silence the warned one",
			results:     removed,
			owned:       map[string]bool{"synthetic-retired": true},
			helmSourced: true,
			want:        []string{"synthetic-foreign"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			announced = nil
			before := slices.Clone(tt.results)
			warnUnattributedRemovals(tt.results, stamped, tt.owned, tt.owned != nil, tt.unproven, tt.helmSourced)
			if !reflect.DeepEqual(tt.results, before) {
				t.Fatalf("results = %+v, want rows reported unchanged (%+v)", tt.results, before)
			}
			if tt.want == nil {
				if len(announced) != 0 {
					t.Fatalf("announced = %v, want silent", announced)
				}
				return
			}
			if len(announced) != 1 || !reflect.DeepEqual(announced[0], tt.want) {
				t.Fatalf("announced = %v, want %v named once", announced, tt.want)
			}
		})
	}
}

// TestWarnUnattributedRemovalsEmitsStructuredWarning calls the real
// warning path with a buffer-backed slog default at LevelWarn and asserts
// the emitted record itself: exactly one WARN record carrying components,
// reason, and remedy as structured attributes. The hook-swapping tests
// above cannot see a regression that drops the level or an attribute.
// Not parallel: it swaps the process-wide slog default.
func TestWarnUnattributedRemovalsEmitsStructuredWarning(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(previous) })

	results := []upgrade.ComponentResult{
		{Component: "synthetic-foreign", Change: upgrade.ChangeRemoved, From: "2.0.0"},
		{Component: "synthetic-retired", Change: upgrade.ChangeRemoved, From: "1.0.0"},
	}
	announce := func(labelSourced bool) map[string]any {
		t.Helper()
		logs.Reset()
		warnUnattributedRemovals(results, map[string]bool{"synthetic-retired": true}, nil, labelSourced, nil, true)

		var records []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if line == "" {
				continue
			}
			var record map[string]any
			if err := json.Unmarshal([]byte(line), &record); err != nil {
				t.Fatalf("log line %q is not JSON: %v", line, err)
			}
			records = append(records, record)
		}
		if len(records) != 1 {
			t.Fatalf("records = %v, want exactly one WARN record", records)
		}
		return records[0]
	}
	record := announce(true)
	if record["level"] != "WARN" {
		t.Errorf("level = %v, want WARN", record["level"])
	}
	if msg, _ := record["msg"].(string); !strings.Contains(msg, "ownership cannot be established") {
		t.Errorf("msg = %q, want it to state ownership cannot be established", msg)
	} else if !strings.Contains(msg, "component label") {
		t.Errorf("msg = %q, want the component label named under helm", msg)
	}
	// A deployer that does not read the label must not have it named, in
	// the message or the reason.
	outside := announce(false)
	if msg, _ := outside["msg"].(string); strings.Contains(msg, "component label") {
		t.Errorf("msg = %q, want no component label outside helm", msg)
	}
	outsideReason, _ := outside["reason"].(string)
	if strings.Contains(outsideReason, "component label") {
		t.Errorf("reason = %q, want no component label outside helm", outsideReason)
	}
	assertReasonNames(t, outsideReason, "direct upstream installs are also unstamped", "not verified ownership")
	// Under helm the reason names the release label, says it can be absent,
	// and keeps the not-verified-ownership caveat.
	helmReason, _ := record["reason"].(string)
	assertReasonNames(t, helmReason,
		"release label", "may be absent on releases from older bundles or Helm versions", "not verified ownership")
	components, _ := record["components"].([]any)
	if len(components) != 1 || components[0] != "synthetic-foreign" {
		t.Errorf("components = %v, want [synthetic-foreign]", record["components"])
	}
	reason, _ := record["reason"].(string)
	if !strings.Contains(reason, "direct upstream installs are also unstamped") {
		t.Errorf("reason = %q, want direct-install wording", reason)
	} else if !strings.Contains(reason, "not verified ownership") {
		t.Errorf("reason = %q, want not-verified-ownership wording", reason)
	}
	if remedy, _ := record["remedy"].(string); !strings.Contains(remedy, "bundle or recipe you deployed") {
		t.Errorf("remedy = %q, want the deployed bundle or recipe remedy", remedy)
	}
}

// assertReasonNames fails for each wanted fragment the reason lacks, so
// dropping any one of them fails the test.
func assertReasonNames(t *testing.T, reason string, want ...string) {
	t.Helper()
	for _, fragment := range want {
		if !strings.Contains(reason, fragment) {
			t.Errorf("reason = %q, want it to contain %q", reason, fragment)
		}
	}
}

// TestUpgradeCheckWarnsOnUnattributedRemovals runs the warning through
// UpgradeCheck itself for every deployer in the table: helm, helmfile,
// terraform, flux and fleet announce the unattributed component by name,
// the Argo CD read path (argocd and argocd-helm) stays silent, and a run
// whose only unattributed-looking row is unproven stays silent because
// the row already carries its diagnostic. Not parallel: it swaps the
// package-level warning hook.
func TestUpgradeCheckWarnsOnUnattributedRemovals(t *testing.T) {
	var announced [][]string
	var labelSourced []bool
	restore := announceUnattributedRemovals
	announceUnattributedRemovals = func(components []string, labels bool) {
		announced = append(announced, components)
		labelSourced = append(labelSourced, labels)
	}
	t.Cleanup(func() { announceUnattributedRemovals = restore })

	tests := []struct {
		name     string
		deployer string
		result   inventory.Result
		want     []string
		// wantRows pins rows that must still report, keyed by component,
		// so a silent warning can never be achieved by dropping the row.
		wantRows map[string]upgrade.ChangeKind
	}{
		{
			name:     "helm names the unattributed component",
			deployer: "helm",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
		{
			name:     "helmfile names the unattributed component",
			deployer: "helmfile",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
		{
			name:     "argocd stays silent",
			deployer: "argocd",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  inventory.SourceInfo{Argo: inventory.ArgoInfo{Read: true, Applications: 3}},
			},
		},
		{
			name:     "terraform names the unattributed component",
			deployer: "terraform",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
		{
			name:     "flux names the unattributed component",
			deployer: "flux",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
		{
			name:     "fleet names the unattributed component",
			deployer: "fleet",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
		{
			// Only helm spends the label: under helmfile the stamp remains
			// the only signal, so a label on the record does not silence
			// the warning.
			name:     "helmfile ignores the component label",
			deployer: "helmfile",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
				},
				Owned:  map[string]bool{"synthetic-foreign": true},
				Source: distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
		{
			name:     "helm honors the component label",
			deployer: "helm",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
				},
				Owned:  map[string]bool{"synthetic-foreign": true},
				Source: distinctSourceInfo(),
			},
			wantRows: map[string]upgrade.ChangeKind{"synthetic-foreign": upgrade.ChangeRemoved},
		},
		{
			name:     "argocd-helm stays silent",
			deployer: "argocd-helm",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "2.0.0",
					"synthetic-retired": "1.0.0",
				},
				Stamped: map[string]bool{"synthetic-retired": true},
				Source:  inventory.SourceInfo{Argo: inventory.ArgoInfo{Read: true, Applications: 3}},
			},
		},
		{
			// The passed-over stamp is a diagnostic on the row, but it does
			// not settle ownership of the selected unstamped record, so
			// the component is still named.
			name:     "passed-over-only row still warns",
			deployer: "helm",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-retired": "9.9.9",
				},
				PassedOverStamped: map[string][]inventory.Record{
					"synthetic-retired": {
						{Source: "helm", Name: "synthetic-retired", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
					},
				},
				Source: distinctSourceInfo(),
			},
			want: []string{"synthetic-retired"},
		},
		{
			name:     "unproven row stays silent",
			deployer: "helm",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":   "1.0.0",
					"synthetic-broken": "",
				},
				Unproven: map[string][]inventory.UnprovenRecord{
					"synthetic-broken": {
						{Source: "helm", Name: "synthetic-broken", Namespace: "broken-ns", Reason: inventory.UnprovenUnreadable},
					},
				},
				Source: distinctSourceInfo(),
			},
		},
		{
			// An unversioned removal with no diagnostics and no ownership
			// is still named. Failed-revision ownership itself is pinned
			// in TestInstalledVersions, not here.
			name:     "an unversioned unattributed removal is named",
			deployer: "helm",
			result: inventory.Result{
				Versions: map[string]string{
					"synthetic-beta":    "1.0.0",
					"synthetic-foreign": "",
				},
				Source: distinctSourceInfo(),
			},
			want: []string{"synthetic-foreign"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
				"synthetic-beta": "1.0.0",
			})
			f := &fakeCluster{result: tt.result}
			client := f.client(t)

			before := len(announced)
			report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: tt.deployer,
			})
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if tt.want != nil {
				if len(announced) != before+1 || !reflect.DeepEqual(announced[before], tt.want) {
					t.Fatalf("announced = %v, want %v for this run", announced[before:], tt.want)
				}
				// Only helm reads the component label, so only its
				// announcement may explain the label.
				if want := tt.deployer == "helm"; labelSourced[before] != want {
					t.Errorf("labelSourced = %v for %s, want %v: only helm reads the component label",
						labelSourced[before], tt.deployer, want)
				}
			} else if len(announced) != before {
				t.Fatalf("announced = %v, want silent for this run", announced[before:])
			}
			rows := map[string]upgrade.ChangeKind{}
			for _, c := range report.Components {
				rows[c.Component] = c.Change
			}
			for component, want := range tt.wantRows {
				if got := rows[component]; got != want {
					t.Errorf("%s change = %q, want %q: a row the warning leaves alone must still report",
						component, got, want)
				}
			}
		})
	}
}

// TestUpgradeCheckArtifactComparisonDoesNotWarn pins that the ownership
// warning is a cluster-read diagnostic only: an artifact-to-artifact
// comparison under helm reports its removed row without naming it, because
// an artifact AICR produced needs no stamp to establish ownership. Not
// parallel: it swaps the package-level warning hook.
func TestUpgradeCheckArtifactComparisonDoesNotWarn(t *testing.T) {
	var announced [][]string
	restore := announceUnattributedRemovals
	announceUnattributedRemovals = func(components []string, _ bool) {
		announced = append(announced, components)
	}
	t.Cleanup(func() { announceUnattributedRemovals = restore })

	dir := t.TempDir()
	from := clusterRecipe(t, filepath.Join(dir, "from.yaml"), map[string]string{
		"synthetic-beta":    "1.0.0",
		"synthetic-oldgate": "0.9.0",
	})
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
		"synthetic-beta": "1.0.0",
	})
	f := &fakeCluster{}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: from, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want silent for an artifact comparison", announced)
	}
	found := false
	for _, c := range report.Components {
		if c.Component == "synthetic-oldgate" && c.Change == upgrade.ChangeRemoved {
			found = true
		}
	}
	if !found {
		t.Fatalf("rows = %+v, want the artifact removal row for synthetic-oldgate", report.Components)
	}
}

// TestUpgradeCheckFromClusterPassedOverOnUnchangedComponent pins the
// documented limit of the passed-over diagnostic: it rides
// PassedOverStamped onto a row the comparison emits, so a component already at its
// target version, which emits no row, shows no passed-over record either.
// Both guides state the record appears only on an emitted row.
func TestUpgradeCheckFromClusterPassedOverOnUnchangedComponent(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
		"synthetic-beta": "1.0.0",
	})
	f := &fakeCluster{result: inventory.Result{
		Versions: map[string]string{
			"synthetic-beta": "1.0.0",
		},
		PassedOverStamped: map[string][]inventory.Record{
			"synthetic-beta": {
				{Source: "helm", Name: "synthetic-beta", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
			},
		},
		Source: distinctSourceInfo(),
	}}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if len(report.Components) != 0 {
		t.Fatalf("rows = %+v, want none: an unchanged component emits no row for the diagnostic to ride", report.Components)
	}
}

// TestUpgradeCheckFromClusterKeepsDiagnosticsBesidePassedOver pins that
// passed-over stamps riding their own field never replace diagnostics the
// read already produced for other components: an unreadable record and a
// passed-over stamped candidate on different components both survive onto
// their rows, in their separate fields.
func TestUpgradeCheckFromClusterKeepsDiagnosticsBesidePassedOver(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
		"synthetic-beta": "1.0.0",
	})
	f := &fakeCluster{result: inventory.Result{
		Versions: map[string]string{
			"synthetic-beta":    "1.0.0",
			"synthetic-broken":  "",
			"synthetic-retired": "9.9.9",
		},
		Unproven: map[string][]inventory.UnprovenRecord{
			"synthetic-broken": {
				{Source: "helm", Name: "synthetic-broken", Namespace: "broken-ns", Reason: inventory.UnprovenUnreadable},
			},
		},
		PassedOverStamped: map[string][]inventory.Record{
			"synthetic-retired": {
				{Source: "helm", Name: "synthetic-retired", Namespace: "tenant-a", InstallNamespace: "tenant-a", Status: "deployed"},
			},
		},
		Source: distinctSourceInfo(),
	}}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}

	rows := map[string]upgrade.ReportComponent{}
	for _, c := range report.Components {
		rows[c.Component] = c
	}
	broken, ok := rows["synthetic-broken"]
	if !ok || len(broken.Unproven) != 1 || broken.Unproven[0].Reason != "unreadable" {
		t.Fatalf("synthetic-broken row = %+v (present %v), want its unreadable diagnostic kept beside the passed-over stamp", broken, ok)
	}
	retired, ok := rows["synthetic-retired"]
	if !ok || len(retired.PassedOverStamped) != 1 || retired.PassedOverStamped[0].Name != "synthetic-retired" || len(retired.Unproven) != 0 {
		t.Fatalf("synthetic-retired row = %+v (present %v), want its passed-over stamp kept in PassedOverStamped with no unproven records", retired, ok)
	}
}

// TestReportSourceFromKeepsTheReadersSeparate is the unit-level guard on the
// one adapter with two same-shaped halves. The Helm side counts storage
// records and the Argo side counts Applications; a crossed assignment reads
// fine and reports a cluster nobody has.
func TestReportSourceFromKeepsTheReadersSeparate(t *testing.T) {
	t.Parallel()

	got := reportSourceFrom(distinctSourceInfo(), "/etc/kubeconfig", 6)
	want := &upgrade.ReportSource{
		Kubeconfig: "/etc/kubeconfig",
		Matched:    6,
		Helm: upgrade.ReportSourceHelm{
			Read: true, Records: 11, Unattributed: 2, Unreadable: 3, Uninstalled: 4, StampedUnmatched: 5,
		},
		Argo: upgrade.ReportSourceArgo{Applications: 7, Unattributed: 8, Unreadable: 9, Remote: 10, Unplaced: 12},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reportSourceFrom = %#v, want %#v", got, want)
	}
}

// TestUpgradeCheckFromClusterNamesUnplacedApplications pins that an unversioned
// row names the Application that placed it.
func TestUpgradeCheckFromClusterNamesUnplacedApplications(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{
		"synthetic-beta":  "0.19.0",
		"synthetic-gamma": "1.1.0",
	})

	f := &fakeCluster{result: inventory.Result{
		Versions: map[string]string{"synthetic-beta": "", "synthetic-gamma": "1.0.0"},
		Unproven: map[string][]inventory.UnprovenRecord{"synthetic-beta": {
			{Source: "argocd", Name: "teamfoo-synthetic-beta", Namespace: "team-foo", Reason: inventory.UnprovenUnplaced},
		}},
		Source: inventory.SourceInfo{Argo: inventory.ArgoInfo{Read: true, Applications: 2, Unplaced: 1}},
	}}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "argocd",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}

	if report.Source == nil || report.Source.Argo.Unplaced != 1 {
		t.Fatalf("report.Source = %+v, want the Argo block to count 1 unplaced", report.Source)
	}
	rows := map[string]upgrade.ReportComponent{}
	for _, c := range report.Components {
		rows[c.Component] = c
	}
	beta := rows["synthetic-beta"]
	if beta.Verdict != upgrade.VerdictUnversioned {
		t.Errorf("synthetic-beta verdict = %q, want %q", beta.Verdict, upgrade.VerdictUnversioned)
	}
	wantUnproven := []upgrade.ReportUnproven{
		{Source: "argocd", Name: "teamfoo-synthetic-beta", Namespace: "team-foo", Reason: "unplaced"},
	}
	if !reflect.DeepEqual(beta.Unproven, wantUnproven) {
		t.Errorf("synthetic-beta unproven = %+v, want %+v", beta.Unproven, wantUnproven)
	}
	if gamma := rows["synthetic-gamma"]; len(gamma.Unproven) != 0 {
		t.Errorf("synthetic-gamma unproven = %+v, want none on a row the read versioned", gamma.Unproven)
	}

	var buf strings.Builder
	if err := WriteUpgradeReportTable(&buf, report); err != nil {
		t.Fatalf("WriteUpgradeReportTable: %v", err)
	}
	for _, want := range []string{
		"unplaced application teamfoo-synthetic-beta deploying to team-foo",
		"0 remote, 1 unplaced",
	} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("rendered table does not contain %q:\n%s", want, buf.String())
		}
	}
}

// TestReportUnprovenFromRestatesEveryField guards the field-for-field copy.
func TestReportUnprovenFromRestatesEveryField(t *testing.T) {
	t.Parallel()

	got := reportUnprovenFrom(map[string][]inventory.UnprovenRecord{"gpu-operator": {
		{Source: "helm", Name: "gpu-operator", Namespace: "gpu-operator", Reason: inventory.UnprovenUnreadable},
		{Source: "argocd", Name: "teamfoo-gpu-operator", Namespace: "team-foo", Reason: inventory.UnprovenUnplaced},
	}})
	want := map[string][]upgrade.ReportUnproven{"gpu-operator": {
		{Source: "helm", Name: "gpu-operator", Namespace: "gpu-operator", Reason: "unreadable"},
		{Source: "argocd", Name: "teamfoo-gpu-operator", Namespace: "team-foo", Reason: "unplaced"},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("reportUnprovenFrom = %#v, want %#v", got, want)
	}
	if got := reportUnprovenFrom(nil); got != nil {
		t.Errorf("reportUnprovenFrom(nil) = %#v, want nil", got)
	}
}

// TestUpgradeCheckFromClusterLabelsTheResolvedKubeconfig pins that an omitted
// path is reported as the one the read actually resolves to, rather than as
// the empty string the caller happened to pass.
//
// The Source block exists to tell an operator which cluster produced a table
// they did not expect, so "" where the read went to KUBECONFIG is the one
// answer that cannot help. Not parallel: it sets the variable the resolution
// reads, and no other test in this package consults it.
func TestUpgradeCheckFromClusterLabelsTheResolvedKubeconfig(t *testing.T) {
	dir := t.TempDir()
	// A single path, so ResolveKubeconfigPath returns it rather than deferring
	// to clientcmd's merge, which reports no single file.
	ambient := filepath.Join(dir, "ambient-kubeconfig")
	t.Setenv("KUBECONFIG", ambient)

	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{result: inventory.Result{Versions: map[string]string{"synthetic-beta": "0.18.0"}}}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if report.Source == nil {
		t.Fatal("report.Source is nil")
	}
	if report.Source.Kubeconfig != ambient {
		t.Errorf("report.Source.Kubeconfig = %q, want %q; an omitted path must be reported as the "+
			"cluster the read actually went to", report.Source.Kubeconfig, ambient)
	}
	// The read itself still gets what the caller passed: resolution is the
	// report's label, not a rewrite of the request.
	if f.readOpts[0].Kubeconfig != "" {
		t.Errorf("read Kubeconfig = %q, want the caller's empty value passed through",
			f.readOpts[0].Kubeconfig)
	}
}

// TestUpgradeCheckFromClusterRequiresATarget separates the cluster's reason
// from the artifact's. A cluster has nothing to re-resolve from, which is a
// different fact from an artifact that carries no criteria, and the message an
// operator reads must not describe the other one.
func TestUpgradeCheckFromClusterRequiresATarget(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{}
	client := f.client(t)

	_, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, Deployer: "helm"})
	if err == nil {
		t.Fatal("UpgradeCheck with no target error = nil, want rejection")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error code = %v, want ErrCodeInvalidRequest", err)
	}
	if strings.Contains(err.Error(), "carries no criteria") {
		t.Errorf("error = %q, want a cluster-specific message; a cluster has no criteria to "+
			"misdescribe as missing", err)
	}
	if !strings.Contains(err.Error(), "cluster") {
		t.Errorf("error = %q, want it to name the cluster as the reason", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("cluster was contacted (%v) before the request was rejected", f.calls)
	}
}

// TestUpgradeCheckFromClusterRequiresADeployer pins the stricter-than-usual
// requirement: without a deployer no release name maps to a component, so the
// read cannot run at all, whatever the verdicts turn out to be.
func TestUpgradeCheckFromClusterRequiresADeployer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{}
	client := f.client(t)

	_, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{From: FromCluster, To: to})
	if err == nil {
		t.Fatal("UpgradeCheck with no deployer error = nil, want rejection")
	}
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Errorf("error code = %v, want ErrCodeInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), "deployer") {
		t.Errorf("error = %q, want it to name the deployer", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("cluster was contacted (%v) before the request was rejected", f.calls)
	}
}

// TestUpgradeCheckClusterReadFailureFailsTheRun separates the primary read
// from the advisory scan: the `from` table is the comparison, so its failure
// has nowhere to be reported except an error.
func TestUpgradeCheckClusterReadFailureFailsTheRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{readErr: errors.New(errors.ErrCodeUnavailable, "apiserver is unreachable")}
	client := f.client(t)

	if _, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	}); err == nil {
		t.Fatal("UpgradeCheck error = nil, want the read failure")
	} else if errorstest.ReportedCode(err) != errors.ErrCodeUnavailable {
		t.Errorf("error = %v, want the read's own ErrCodeUnavailable preserved", err)
	}
}

// TestUpgradeCheckScanSeesOnlyTheCrossedKinds is the ordering guard. The scan
// consumes AffectedKinds of the match results, so a run whose jumps cross no
// record has nothing to look for, while the loaded record set, which a scan
// placed before the match would have to read instead, names plenty.
func TestUpgradeCheckScanSeesOnlyTheCrossedKinds(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{result: inventory.Result{Versions: map[string]string{"synthetic-beta": "0.18.0"}}}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if want := []string{"read", "scan"}; !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls = %v, want %v; the scan's kinds come from the match results", f.calls, want)
	}
	if len(f.scanOpts[0].Kinds) != 0 {
		t.Errorf("scan got %d kinds for a jump that crosses no record, want 0: %#v",
			len(f.scanOpts[0].Kinds), f.scanOpts[0].Kinds)
	}
	if !report.AtRisk.Scanned {
		t.Error("AtRisk.Scanned = false after a scan that ran; only a skipped or failed scan says that")
	}
}

// TestUpgradeCheckScanIsImpliedByClusterAndAvailableToArtifacts pins ADR-021
// Decision 5's two axes: the scan needs a cluster regardless of where the
// `from` table came from, and ScanAtRisk's three states say whether the caller
// left that implication alone, asked for the scan, or refused it.
func TestUpgradeCheckScanIsImpliedByClusterAndAvailableToArtifacts(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	from := clusterRecipe(t, filepath.Join(dir, "from.yaml"), map[string]string{"synthetic-beta": "0.18.0"})
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	tests := []struct {
		name        string
		req         UpgradeCheckRequest
		wantCalls   []string
		wantScanned bool
		wantReason  string
		wantSource  bool
	}{
		{
			name:       "two artifacts, unset",
			req:        UpgradeCheckRequest{From: from, To: to},
			wantCalls:  nil,
			wantReason: upgrade.NotScannedOffline,
		},
		{
			name:        "two artifacts scanning a live cluster",
			req:         UpgradeCheckRequest{From: from, To: to, ScanAtRisk: boolPtr(true)},
			wantCalls:   []string{"scan"},
			wantScanned: true,
		},
		{
			name:       "two artifacts, refused",
			req:        UpgradeCheckRequest{From: from, To: to, ScanAtRisk: boolPtr(false)},
			wantCalls:  nil,
			wantReason: upgrade.NotScannedDeclined,
		},
		{
			name:        "cluster implies the scan",
			req:         UpgradeCheckRequest{From: FromCluster, To: to, Deployer: "helm"},
			wantCalls:   []string{"read", "scan"},
			wantScanned: true,
			wantSource:  true,
		},
		{
			name: "cluster with the scan asked for as well",
			req: UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: "helm", ScanAtRisk: boolPtr(true),
			},
			wantCalls:   []string{"read", "scan"},
			wantScanned: true,
			wantSource:  true,
		},
		{
			// The case a plain bool cannot express. The implication is stated
			// by the source, so only an explicit refusal can override it, and
			// the section has to say which of the two silences this is.
			name: "cluster with the scan refused",
			req: UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: "helm", ScanAtRisk: boolPtr(false),
			},
			wantCalls:  []string{"read"},
			wantReason: upgrade.NotScannedDeclined,
			wantSource: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeCluster{result: inventory.Result{
				Versions: map[string]string{"synthetic-beta": "0.18.0"},
			}}
			client := f.client(t)

			report, err := client.UpgradeCheck(t.Context(), tt.req)
			if err != nil {
				t.Fatalf("UpgradeCheck: %v", err)
			}
			if !reflect.DeepEqual(f.calls, tt.wantCalls) {
				t.Errorf("calls = %v, want %v", f.calls, tt.wantCalls)
			}
			if report.AtRisk.Scanned != tt.wantScanned {
				t.Errorf("AtRisk.Scanned = %v, want %v", report.AtRisk.Scanned, tt.wantScanned)
			}
			if report.AtRisk.Reason != tt.wantReason {
				t.Errorf("AtRisk.Reason = %q, want %q", report.AtRisk.Reason, tt.wantReason)
			}
			if (report.Source != nil) != tt.wantSource {
				t.Errorf("report.Source set = %v, want %v", report.Source != nil, tt.wantSource)
			}
		})
	}
}

// boolPtr names ScanAtRisk's set states. A bare literal is not addressable,
// and nil being a third value is the whole reason the field is a pointer.
func boolPtr(v bool) *bool { return &v }

// TestUpgradeCheckScanFailureDoesNotFailTheRun keeps the advisory feature from
// taking down the primary one: an RBAC gap or an unreachable apiserver on the
// scan leaves a comparison that otherwise succeeded intact, and is reported in
// the section that could not be filled.
func TestUpgradeCheckScanFailureDoesNotFailTheRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{
		result:  inventory.Result{Versions: map[string]string{"synthetic-beta": "0.18.0"}},
		scanErr: errors.New(errors.ErrCodeUnauthorized, "customresourcedefinitions is forbidden"),
	}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck failed on an advisory scan error: %v", err)
	}
	if report.AtRisk.Scanned {
		t.Error("AtRisk.Scanned = true after a scan that failed; that publishes an all-clear nothing earned")
	}
	if report.AtRisk.Reason == "" || report.AtRisk.Reason == upgrade.NotScannedOffline {
		t.Errorf("AtRisk.Reason = %q, want the failure named rather than the offline default",
			report.AtRisk.Reason)
	}
	if !strings.Contains(report.AtRisk.Reason, "forbidden") {
		t.Errorf("AtRisk.Reason = %q, want the underlying cause in it", report.AtRisk.Reason)
	}
	if want := rowsFailing(report); report.Summary.Failing != want {
		t.Errorf("Summary.Failing = %d, want %d (the failing rows); a failed advisory scan must not "+
			"move the exit code", report.Summary.Failing, want)
	}
	// The comparison itself still has to be there.
	if len(report.Components) != 1 {
		t.Errorf("rows = %d, want the comparison to have completed", len(report.Components))
	}
}

// TestUpgradeCheckScanFailureRendersAsUnscanned closes the loop the struct
// assertions above leave open: an operator reads the table, not the fields.
//
// Scanned and the sentence it selects are what must not drift. The renderer
// prints Reason only on the unscanned branch and prints "nothing was examined"
// on the scanned-with-no-kinds one, so a failed scan flagged as scanned would
// reach the operator as an all-clear with the cause dropped entirely.
func TestUpgradeCheckScanFailureRendersAsUnscanned(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{
		result:  inventory.Result{Versions: map[string]string{"synthetic-beta": "0.18.0"}},
		scanErr: errors.New(errors.ErrCodeUnauthorized, "customresourcedefinitions is forbidden"),
	}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}

	var buf strings.Builder
	if err := WriteUpgradeReportTable(&buf, report); err != nil {
		t.Fatalf("WriteUpgradeReportTable: %v", err)
	}
	// The reason is wrapped to the section's width, so line breaks fall
	// wherever the text runs out; collapse them before matching.
	rendered := strings.Join(strings.Fields(buf.String()), " ")

	if !strings.Contains(rendered, "not scanned: the scan failed") {
		t.Errorf("rendered table does not say the scan failed:\n%s", buf.String())
	}
	if !strings.Contains(rendered, "customresourcedefinitions is forbidden") {
		t.Errorf("rendered table drops the cause, leaving nothing to act on:\n%s", buf.String())
	}
	// The scanned-with-no-kinds sentence. Reached only when Scanned is true,
	// and an all-clear over a scan that never answered.
	if strings.Contains(rendered, "so nothing was examined") {
		t.Errorf("a failed scan rendered as the nothing-to-examine all-clear:\n%s", buf.String())
	}
}

// TestUpgradeCheckAtRiskFindingsNeverFailTheRun pins ADR-021 Decision 3: AICR
// blocking an upgrade over resources it does not own is a claim it has not
// earned.
func TestUpgradeCheckAtRiskFindingsNeverFailTheRun(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	to := clusterRecipe(t, filepath.Join(dir, "to.yaml"), map[string]string{"synthetic-beta": "0.19.0"})

	f := &fakeCluster{
		result: inventory.Result{Versions: map[string]string{"synthetic-beta": "0.18.0"}},
		scanResult: inventory.AtRiskResult{
			Kinds: []inventory.ScannedKind{
				{Group: "grove.io", Kind: "ClusterTopology", Components: []string{"grove"},
					Present: true, Examined: 4},
				{Group: "", Kind: "ConfigMap", Components: []string{"grove", "nvsentinel"}},
			},
			Findings: []inventory.AtRiskObject{
				{Group: "grove.io", Kind: "ClusterTopology", Components: []string{"grove"},
					Namespace: "team-a", Name: "topo-1"},
			},
		},
	}
	client := f.client(t)

	report, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: to, Deployer: "helm",
	})
	if err != nil {
		t.Fatalf("UpgradeCheck: %v", err)
	}
	if want := rowsFailing(report); report.Summary.Failing != want {
		t.Errorf("Summary.Failing = %d, want %d (the failing rows); at-risk findings are advisory",
			report.Summary.Failing, want)
	}
	want := upgrade.AtRiskReport{
		Scanned: true,
		Kinds: []upgrade.AtRiskKind{
			{Group: "grove.io", Kind: "ClusterTopology", Components: []string{"grove"},
				Present: true, Examined: 4},
			{Kind: "ConfigMap", Components: []string{"grove", "nvsentinel"}},
		},
		Findings: []upgrade.AtRiskFinding{
			{Group: "grove.io", Kind: "ClusterTopology", Components: []string{"grove"},
				Namespace: "team-a", Name: "topo-1"},
		},
	}
	if !reflect.DeepEqual(report.AtRisk, want) {
		t.Errorf("AtRisk = %#v, want %#v", report.AtRisk, want)
	}
}

// TestAtRiskKindsCarryTheirComponents pins the half of the kind adapter that a
// field-for-field copy makes easy to drop. Naming whose upgrade endangers an
// object is what makes the warning actionable; without it the finding says
// only that something might delete something.
func TestAtRiskKindsCarryTheirComponents(t *testing.T) {
	t.Parallel()

	got := atRiskKinds([]upgrade.ResourceKind{
		{Group: "grove.io", Kind: "ClusterTopology", Components: []string{"grove", "nvsentinel"}},
		{Kind: "ConfigMap"},
	})
	want := []inventory.ResourceKind{
		{Group: "grove.io", Kind: "ClusterTopology", Components: []string{"grove", "nvsentinel"}},
		{Kind: "ConfigMap"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("atRiskKinds = %#v, want %#v", got, want)
	}
	if got := atRiskKinds(nil); got != nil {
		t.Errorf("atRiskKinds(nil) = %#v, want nil", got)
	}
}

// TestAtRiskReportFromScannedIsNotInferred pins that an empty result from a
// scan that ran says so, rather than falling back to the offline default a
// report is built with.
func TestAtRiskReportFromScannedIsNotInferred(t *testing.T) {
	t.Parallel()

	got := atRiskReportFrom(inventory.AtRiskResult{})
	if got == nil {
		t.Fatal("atRiskReportFrom returned nil for a scan that ran and found nothing")
	}
	if !got.Scanned || got.Reason != "" {
		t.Errorf("atRiskReportFrom(empty) = %#v, want Scanned with no reason", got)
	}
}

// abortingContext reports the caller's context as dead on cue, which no real
// context can be made to do at the moment the scan returns: cancellation would
// have to race the recipe loads that run first, and a deadline short enough to
// expire during the scan would expire during them instead.
type abortingContext struct {
	context.Context

	mu   sync.Mutex
	err  error
	done chan struct{}
}

func newAbortingContext(parent context.Context) *abortingContext {
	return &abortingContext{Context: parent, done: make(chan struct{})}
}

func (c *abortingContext) Done() <-chan struct{} { return c.done }

func (c *abortingContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}

	return c.Context.Err()
}

// abort makes the context report err, as context.WithCancel and
// context.WithTimeout report context.Canceled and context.DeadlineExceeded.
func (c *abortingContext) abort(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		c.err = err
		close(c.done)
	}
}

// TestUpgradeCheckScanAbortIsNotAFinding separates an abort from a finding.
// ADR-021 Decision 3 keeps what the scan reports advisory; a caller who
// stopped the run reported nothing, and answering them with a report and a
// nil error says the comparison stands.
//
// The two rows that must not fail the run are the discriminating ones. A scan
// step past defaults.AtRiskStepTimeout carries the code and sentinel an
// expired caller deadline carries, so only the caller's context tells them
// apart.
func TestUpgradeCheckScanAbortIsNotAFinding(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		// abort is what the caller's context reports by the time the scan
		// returns; nil leaves it alive.
		abort   error
		scanErr error
		// wantCode empty means the run has to survive, with the failure in
		// the section it could not fill.
		wantCode      errors.ErrorCode
		wantTransient bool
	}{
		{
			name:     "operator cancels during the scan",
			abort:    context.Canceled,
			scanErr:  context.Canceled,
			wantCode: errors.ErrCodeCanceled,
		},
		{
			name:          "the run's own deadline expires during the scan",
			abort:         context.DeadlineExceeded,
			scanErr:       context.DeadlineExceeded,
			wantCode:      errors.ErrCodeTimeout,
			wantTransient: true,
		},
		{
			// The caller's context is still live.
			name: "a scan step's own budget expires",
			scanErr: errors.Wrap(errors.ErrCodeTimeout,
				"timed out reading the cluster for resources an upgrade could disturb",
				context.DeadlineExceeded),
		},
		{
			name:    "RBAC denies the scan",
			scanErr: errors.New(errors.ErrCodeUnauthorized, "customresourcedefinitions is forbidden"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			to := clusterRecipe(t, filepath.Join(dir, "to.yaml"),
				map[string]string{"synthetic-beta": "0.19.0"})

			ctx := newAbortingContext(t.Context())
			f := &fakeCluster{
				result:  inventory.Result{Versions: map[string]string{"synthetic-beta": "0.18.0"}},
				scanErr: tt.scanErr,
			}
			if tt.abort != nil {
				f.onScan = func() { ctx.abort(tt.abort) }
			}
			client := f.client(t)

			report, err := client.UpgradeCheck(ctx, UpgradeCheckRequest{
				From: FromCluster, To: to, Deployer: "helm",
			})

			// Whichever way the row goes, the scan has to be what produced
			// it: an error raised before the scan ran would satisfy a bare
			// non-nil assertion without the branch under test being reached.
			if want := []string{"read", "scan"}; !reflect.DeepEqual(f.calls, want) {
				t.Fatalf("calls = %v, want %v (err = %v)", f.calls, want, err)
			}

			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("UpgradeCheck failed on an advisory scan error: %v", err)
				}
				if report.AtRisk.Scanned {
					t.Error("AtRisk.Scanned = true after a scan that failed")
				}
				if !strings.Contains(report.AtRisk.Reason, tt.scanErr.Error()) {
					t.Errorf("AtRisk.Reason = %q, want the scan's own failure in it",
						report.AtRisk.Reason)
				}
				if want := rowsFailing(report); report.Summary.Failing != want {
					t.Errorf("Summary.Failing = %d, want %d (the failing rows); a scan that could "+
						"not answer must not move the exit code", report.Summary.Failing, want)
				}

				return
			}

			if err == nil {
				t.Fatal("UpgradeCheck error = nil; an aborted run must not report as a completed one")
			}
			if report != nil {
				t.Errorf("report = %#v, want none beside the error", report)
			}
			if errorstest.ReportedCode(err) != tt.wantCode {
				t.Errorf("error = %v, want code %s", err, tt.wantCode)
			}
			// The code is not the property on its own: ErrCodeCanceled exists
			// so IsTransient reports false, while the bare context.Canceled
			// the scan returned carries the right sentinel and IsTransient
			// reports true for it.
			if got := errors.IsTransient(err); got != tt.wantTransient {
				t.Errorf("IsTransient = %v, want %v; a canceled run must not re-enter a retry loop "+
					"and an expired deadline must stay in the transient bucket", got, tt.wantTransient)
			}
			if !stderrors.Is(err, tt.abort) {
				t.Errorf("error = %v, want %v kept in the cause chain", err, tt.abort)
			}
		})
	}
}

// TestWithRecipeNamespacesAddsWhereTheTargetPutsAComponent pins the namespace
// candidates a cluster read is given. os-talos moves gpu-operator into
// privileged-gpu-operator, and flux composes its release name from that
// namespace while Argo CD deploys into it; given only the registry default,
// the read matched nothing there and reported the component as new.
func TestWithRecipeNamespacesAddsWhereTheTargetPutsAComponent(t *testing.T) {
	t.Parallel()

	registry := func() []inventory.Component {
		return []inventory.Component{
			{Name: "cert-manager", Namespace: "cert-manager"},
			{Name: "gpu-operator", Namespace: "gpu-operator"},
			{Name: "nfd", Namespace: "nfd"},
		}
	}
	to := &RecipeResult{Components: []ComponentRef{
		{Name: "gpu-operator", Namespace: "privileged-gpu-operator"},
		{Name: "cert-manager", Namespace: "cert-manager"},
	}}

	got := withRecipeNamespaces(registry(), to)
	want := []inventory.Component{
		{Name: "cert-manager", Namespace: "cert-manager"},
		{Name: "gpu-operator", Namespace: "gpu-operator", Namespaces: []string{"privileged-gpu-operator"}},
		{Name: "nfd", Namespace: "nfd"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("withRecipeNamespaces() = %+v, want %+v", got, want)
	}
	if got := withRecipeNamespaces(registry(), nil); !reflect.DeepEqual(got, registry()) {
		t.Errorf("withRecipeNamespaces(nil target) = %+v, want the registry unchanged", got)
	}
}

// TestUpgradeCheckRejectsAClusterTarget pins that the sentinel names the
// source side only. Reaching the artifact path, "cluster" would be read as a
// missing file and reported as not found, which says nothing useful.
func TestUpgradeCheckRejectsAClusterTarget(t *testing.T) {
	t.Parallel()

	f := &fakeCluster{}
	client := f.client(t)

	_, err := client.UpgradeCheck(t.Context(), UpgradeCheckRequest{
		From: FromCluster, To: FromCluster, Deployer: "helm",
	})
	if errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
		t.Fatalf("error = %v, want ErrCodeInvalidRequest", err)
	}
	if !strings.Contains(err.Error(), "--to must be an artifact") {
		t.Errorf("error = %q, want it to say --to must be an artifact", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("cluster was contacted (%v) before the request was rejected", f.calls)
	}
}

// TestClusterIdentitiesClaimNoMoveTheReadCannotSee pins that a cluster read
// reports versions only. It recovers no namespace, chart, source, path, type
// or manifest file set, and an empty manifest set is a stated one to the
// matcher, so leaving the fields empty reported every manifest-based
// component's files as added.
func TestClusterIdentitiesClaimNoMoveTheReadCannotSee(t *testing.T) {
	t.Parallel()

	toTable := map[string]upgrade.Identity{
		"nodewright-customizations": {
			Version: "0.19.0", Namespace: "nodewright", Type: "Helm",
			ManifestFiles: []string{"tuning.yaml", "kernel.yaml"},
		},
		"gpu-operator": {Version: "v26.7.0", Namespace: "gpu-operator", Chart: "gpu-operator"},
	}
	fromTable := clusterIdentities(map[string]string{
		"nodewright-customizations": "0.19.0",
		"gpu-operator":              "v26.3.0",
		"retired-component":         "1.0.0",
	}, toTable)

	if got, want := fromTable["retired-component"], (upgrade.Identity{Version: "1.0.0"}); !reflect.DeepEqual(got, want) {
		t.Errorf("component absent from the target = %+v, want version only", got)
	}
	for _, r := range upgrade.MatchIdentities(upgrade.Set{}, fromTable, toTable) {
		if r.Change == upgrade.ChangeIdentity || len(r.IdentityChanges) > 0 {
			t.Errorf("%s reports an identity move %+v the cluster read cannot see", r.Component, r.IdentityChanges)
		}
	}
	if got := fromTable["gpu-operator"].Version; got != "v26.3.0" {
		t.Errorf("gpu-operator version = %q, want the cluster's v26.3.0", got)
	}
}
