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

package bundler

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/bundler/config"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
)

// Stock leaves that deploy both nktp and nodewright. The kind one pins no OS,
// so the os-talos mixin can be added to it.
const (
	nodewrightMonitorLeaf      = "h100-eks-ubuntu-training-kubeflow"
	nodewrightMonitorTalosLeaf = "h100-kind-inference-dynamo"
)

type nodewrightMonitorManifest struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name      string `yaml:"name"`
		Namespace string `yaml:"namespace"`
	} `yaml:"metadata"`
	Spec struct {
		NamespaceSelector map[string]any `yaml:"namespaceSelector"`
		Selector          map[string]any `yaml:"selector"`
		Endpoints         []struct {
			Port              string         `yaml:"port"`
			Path              string         `yaml:"path"`
			Scheme            string         `yaml:"scheme"`
			BearerTokenFile   string         `yaml:"bearerTokenFile"`
			TLSConfig         map[string]any `yaml:"tlsConfig"`
			MetricRelabelings []struct {
				Action       string   `yaml:"action"`
				SourceLabels []string `yaml:"sourceLabels"`
				Regex        string   `yaml:"regex"`
			} `yaml:"metricRelabelings"`
		} `yaml:"endpoints"`
	} `yaml:"spec"`
}

// bundledNodewrightMonitors bundles rr and returns every ServiceMonitor named
// nodewright-operator in the written tree.
func bundledNodewrightMonitors(t *testing.T, rr *recipe.RecipeResult, opts ...config.Option) []nodewrightMonitorManifest {
	t.Helper()
	b, err := New(WithConfig(config.NewConfig(opts...)))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	dir := t.TempDir()
	if _, err = b.Make(t.Context(), rr, dir); err != nil {
		t.Fatalf("Make: %v", err)
	}
	return nodewrightMonitorsIn(t, dir)
}

// nodewrightMonitorsIn returns every ServiceMonitor named nodewright-operator
// in the bundle at dir.
func nodewrightMonitorsIn(t *testing.T, dir string) []nodewrightMonitorManifest {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(dir, "*", "templates", "*.yaml"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(paths) == 0 {
		t.Fatal("the bundle has no rendered manifests; the search proves nothing")
	}
	var found []nodewrightMonitorManifest
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		var doc nodewrightMonitorManifest
		if yaml.Unmarshal(raw, &doc) != nil {
			continue
		}
		if doc.Kind == "ServiceMonitor" && doc.Metadata.Name == nodewrightOperatorComponentName {
			found = append(found, doc)
		}
	}
	return found
}

// TestNodewrightServiceMonitor bundles resolved recipes and checks the
// ServiceMonitor NKTP ships for the nodewright manager (#3268). It must select
// only the namespace this recipe installs nodewright in: the scraper sends its
// token to every Service the monitor matches.
func TestNodewrightServiceMonitor(t *testing.T) {
	leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{Version: "v0.0.0-test"})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	find := func(name string) recipe.ResolvedLeaf {
		i := slices.IndexFunc(leaves, func(l recipe.ResolvedLeaf) bool { return l.Entry.Name == name })
		if i < 0 || leaves[i].Err != nil {
			t.Fatalf("leaf %s did not resolve", name)
		}
		return leaves[i]
	}
	leaf := find(nodewrightMonitorLeaf)
	talos, err := resolveOptInLeaf(t.Context(), t, find(nodewrightMonitorTalosLeaf).Entry, stockRenderOptIn{
		name: "talos", leaf: nodewrightMonitorTalosLeaf, overlay: &overlayAddition{mixins: []string{"os-talos"}},
	})
	if err != nil {
		t.Fatalf("resolve with os-talos: %v", err)
	}
	inherited := *leaf.Result
	inherited.ComponentRefs = slices.Clone(leaf.Result.ComponentRefs)
	for i := range inherited.ComponentRefs {
		if inherited.ComponentRefs[i].Name == nodewrightOperatorComponentName {
			inherited.ComponentRefs[i].Namespace = "skyhook"
		}
	}
	set := func(component, path, value string) config.Option {
		return config.WithValueOverrides(map[string]map[string]string{component: {path: value}})
	}

	tests := []struct {
		name          string
		recipe        *recipe.RecipeResult
		opts          []config.Option
		wantNamespace string
		wantSelects   string // empty when the bundle must have no monitor
	}{
		{"default recipe", leaf.Result, nil, "nktp", "nodewright"},
		{"os-talos mixin", talos, nil, "privileged-nktp", "privileged-nodewright-operator"},
		{"namespace kept by --inherit-from", &inherited, nil, "nktp", "skyhook"},
		{"nktp alone in a bundlers subset", leaf.Result,
			[]config.Option{config.WithBundlers([]string{nktpComponentName})}, "nktp", "nodewright"},
		{"nodewright disabled", leaf.Result,
			[]config.Option{set(nodewrightOperatorComponentName, config.ComponentEnabledKey, "false")}, "", ""},
		{"monitor turned off", leaf.Result,
			[]config.Option{set(nktpComponentName, nodewrightMonitorKey+".enabled", "false")}, "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			monitors := bundledNodewrightMonitors(t, tt.recipe, tt.opts...)
			if tt.wantSelects == "" {
				if len(monitors) != 0 {
					t.Fatalf("bundle has %d nodewright monitors, want none", len(monitors))
				}
				return
			}
			if len(monitors) != 1 {
				t.Fatalf("bundle has %d nodewright monitors, want one", len(monitors))
			}
			m := monitors[0]
			if m.APIVersion != "monitoring.coreos.com/v1" || m.Metadata.Namespace != tt.wantNamespace {
				t.Errorf("monitor is %s in %q, want monitoring.coreos.com/v1 in %q",
					m.APIVersion, m.Metadata.Namespace, tt.wantNamespace)
			}
			if want := map[string]any{"matchNames": []any{tt.wantSelects}}; !reflect.DeepEqual(m.Spec.NamespaceSelector, want) {
				t.Errorf("namespaceSelector = %v, want %v", m.Spec.NamespaceSelector, want)
			}
			if want := (map[string]any{"matchLabels": map[string]any{
				"app.kubernetes.io/component": "metrics",
				"app.kubernetes.io/part-of":   "nodewright",
			}}); !reflect.DeepEqual(m.Spec.Selector, want) {
				t.Errorf("selector = %v, want %v", m.Spec.Selector, want)
			}
			if len(m.Spec.Endpoints) != 1 {
				t.Fatalf("monitor has %d endpoints, want one", len(m.Spec.Endpoints))
			}
			ep := m.Spec.Endpoints[0]
			if ep.Port != "metrics" || ep.Path != "/metrics" || ep.Scheme != "https" {
				t.Errorf("endpoint = %s %s on port %q, want https /metrics on port metrics", ep.Scheme, ep.Path, ep.Port)
			}
			if want := "/var/run/secrets/kubernetes.io/serviceaccount/token"; ep.BearerTokenFile != want {
				t.Errorf("bearerTokenFile = %q, want %q", ep.BearerTokenFile, want)
			}
			if want := map[string]any{"insecureSkipVerify": true}; !reflect.DeepEqual(ep.TLSConfig, want) {
				t.Errorf("tlsConfig = %v, want %v", ep.TLSConfig, want)
			}
			if len(ep.MetricRelabelings) != 1 {
				t.Fatalf("monitor has %d metric relabelings, want one", len(ep.MetricRelabelings))
			}
			keep := ep.MetricRelabelings[0]
			if keep.Action != "keep" || !slices.Equal(keep.SourceLabels, []string{"__name__"}) {
				t.Errorf("relabeling = %s on %v, want keep on __name__", keep.Action, keep.SourceLabels)
			}
			// Prometheus anchors relabeling patterns at both ends.
			re, err := regexp.Compile("^(?:" + keep.Regex + ")$")
			if err != nil {
				t.Fatalf("keep regex: %v", err)
			}
			for series, want := range map[string]bool{
				"process_resident_memory_bytes":     true,
				"go_memstats_heap_inuse_bytes":      true,
				"leader_election_master_status":     true,
				"skyhook_node_status_count":         false,
				"nodewright_node_status_count":      false,
				"controller_runtime_active_workers": false,
			} {
				if got := re.MatchString(series); got != want {
					t.Errorf("keep regex admits %s = %v, want %v", series, got, want)
				}
			}
		})
	}
}

// TestNodewrightMonitorArgoCDAllowEmpty bundles for both Argo CD deployers with
// the monitor on and off. Turning it off leaves the nktp-post chart empty, and
// Argo CD prunes the live monitor only when that Application allows it. No
// other Application may.
func TestNodewrightMonitorArgoCDAllowEmpty(t *testing.T) {
	leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{Version: "v0.0.0-test"})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	i := slices.IndexFunc(leaves, func(l recipe.ResolvedLeaf) bool { return l.Entry.Name == nodewrightMonitorLeaf })
	if i < 0 || leaves[i].Err != nil {
		t.Fatalf("leaf %s did not resolve", nodewrightMonitorLeaf)
	}
	set := func(component, path string) config.Option {
		return config.WithValueOverrides(map[string]map[string]string{component: {path: "false"}})
	}
	// Where each deployer writes its child Applications.
	applications := map[config.DeployerType]string{
		config.DeployerArgoCD:     filepath.Join("*", "application.yaml"),
		config.DeployerArgoCDHelm: filepath.Join("templates", "*.yaml"),
	}
	tests := []struct {
		name         string
		opts         []config.Option
		wantMonitors int
	}{
		{"monitor on", nil, 1},
		{"monitor turned off", []config.Option{set(nktpComponentName, nodewrightMonitorKey+".enabled")}, 0},
		{"nodewright disabled", []config.Option{set(nodewrightOperatorComponentName, config.ComponentEnabledKey)}, 0},
	}
	for deployer, pattern := range applications {
		for _, tt := range tests {
			t.Run(string(deployer)+"/"+tt.name, func(t *testing.T) {
				b, err := New(WithConfig(config.NewConfig(append(tt.opts, config.WithDeployer(deployer))...)))
				if err != nil {
					t.Fatalf("New: %v", err)
				}
				dir := t.TempDir()
				if _, err = b.Make(t.Context(), leaves[i].Result, dir); err != nil {
					t.Fatalf("Make: %v", err)
				}
				if got := len(nodewrightMonitorsIn(t, dir)); got != tt.wantMonitors {
					t.Errorf("bundle has %d nodewright monitors, want %d", got, tt.wantMonitors)
				}
				paths, err := filepath.Glob(filepath.Join(dir, pattern))
				if err != nil {
					t.Fatalf("glob: %v", err)
				}
				var allowed []string
				for _, path := range paths {
					raw, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read %s: %v", path, err)
					}
					if strings.Contains(string(raw), "allowEmpty: true") {
						allowed = append(allowed, path)
					}
				}
				if len(allowed) != 1 || !strings.Contains(allowed[0], "nktp-post") {
					t.Errorf("Applications with allowEmpty = %v of %d, want only nktp-post", allowed, len(paths))
				}
			})
		}
	}
}

// TestNodewrightMonitorFleetHelmOp bundles a stock leaf whose components all
// come from chart repositories. HelmOps cannot deploy raw manifests, so the
// monitor must be left out, with a warning, rather than fail the bundle. A
// bundle that had no monitor to leave out gets no warning.
func TestNodewrightMonitorFleetHelmOp(t *testing.T) {
	leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{Version: "v0.0.0-test"})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	const name = "eks-ubuntu"
	i := slices.IndexFunc(leaves, func(l recipe.ResolvedLeaf) bool { return l.Entry.Name == name })
	if i < 0 || leaves[i].Err != nil {
		t.Fatalf("leaf %s did not resolve", name)
	}
	rr := leaves[i].Result
	set := func(component, path string) config.Option {
		return config.WithValueOverrides(map[string]map[string]string{component: {path: "false"}})
	}
	tests := []struct {
		name     string
		mode     string
		opts     []config.Option
		wantWarn bool
	}{
		{"helmop", config.FleetModeHelmOp, nil, true},
		{"helmop with the monitor turned off", config.FleetModeHelmOp,
			[]config.Option{set(nktpComponentName, nodewrightMonitorKey+".enabled")}, false},
		{"helmop with nodewright disabled", config.FleetModeHelmOp,
			[]config.Option{set(nodewrightOperatorComponentName, config.ComponentEnabledKey)}, false},
		{"gitrepo", config.FleetModeGitRepo, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(append(tt.opts,
				config.WithDeployer(config.DeployerFleet), config.WithFleetMode(tt.mode))...)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			dir := t.TempDir()
			if _, err = b.Make(t.Context(), rr, dir); err != nil {
				t.Fatalf("Make: %v", err)
			}
			posts, err := filepath.Glob(filepath.Join(dir, "*-nktp-post"))
			if err != nil {
				t.Fatalf("glob: %v", err)
			}
			info, err := os.ReadFile(filepath.Join(dir, "bundle-info.yaml"))
			if err != nil {
				t.Fatalf("read bundle-info.yaml: %v", err)
			}
			omitted := tt.mode == config.FleetModeHelmOp
			if (len(posts) == 0) != omitted {
				t.Errorf("nktp-post folders = %v, want none: %v", posts, omitted)
			}
			if warned := strings.Contains(string(info), string(warnNodewrightMonitorOmitted)); warned != tt.wantWarn {
				t.Errorf("bundle-info.yaml has %s = %v, want %v", warnNodewrightMonitorOmitted, warned, tt.wantWarn)
			}
			if !slices.Contains(rr.GetComponentRef(nktpComponentName).ManifestFiles, nodewrightMonitorManifestPath) {
				t.Error("bundling changed the caller's recipe")
			}
		})
	}
}

// TestNodewrightMonitorNamespaceIsOwned rejects every bundle-time override of
// the namespace the scraper's token is sent to.
func TestNodewrightMonitorNamespaceIsOwned(t *testing.T) {
	leaves, err := recipe.ResolveLeaves(t.Context(), recipe.ResolveLeavesOptions{Version: "v0.0.0-test"})
	if err != nil {
		t.Fatalf("ResolveLeaves: %v", err)
	}
	i := slices.IndexFunc(leaves, func(l recipe.ResolvedLeaf) bool { return l.Entry.Name == nodewrightMonitorLeaf })
	if i < 0 || leaves[i].Err != nil {
		t.Fatalf("leaf %s did not resolve", nodewrightMonitorLeaf)
	}
	path := nodewrightMonitorKey + "." + nodewrightMonitorNamespaceKey
	for name, opt := range map[string]config.Option{
		"--set": config.WithValueOverrides(map[string]map[string]string{nktpComponentName: {path: "other"}}),
		"--set-json": config.WithValueOverridesTypedPaths([]config.TypedComponentPath{{
			Component: nktpComponentName, Path: path, Value: "other"}}),
		"--dynamic": config.WithDynamicValues(map[string][]string{nktpComponentName: {path}}),
	} {
		t.Run(name, func(t *testing.T) {
			b, err := New(WithConfig(config.NewConfig(opt)))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = b.Make(t.Context(), leaves[i].Result, t.TempDir())
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, path+": the path is owned by the bundler")
		})
	}
}

func TestInjectNodewrightMonitorNamespace(t *testing.T) {
	nodewright := func(namespace string, overrides map[string]any) []recipe.ComponentRef {
		return []recipe.ComponentRef{{Name: nodewrightOperatorComponentName, Namespace: namespace, Overrides: overrides}}
	}
	nktp := func(monitor map[string]any) map[string]map[string]any {
		return map[string]map[string]any{nktpComponentName: {nodewrightMonitorKey: monitor}}
	}
	tests := []struct {
		name     string
		platform []recipe.ComponentRef
		values   map[string]map[string]any
		want     any
		wantErr  bool
	}{
		// values holds no nodewright-operator, as in a bundlers=nktp subset.
		{"nodewright outside this bundle", nodewright("custom", nil), nktp(map[string]any{"enabled": true}), "custom", false},
		{"registry default namespace", nodewright("", nil), nktp(map[string]any{"enabled": true}), "nodewright", false},
		{"disabled by the recipe", nodewright("custom", map[string]any{"enabled": false}),
			nktp(map[string]any{"enabled": true}), nil, false},
		{"not in the recipe", nil, nktp(map[string]any{"enabled": true}), nil, false},
		{"already set", nodewright("custom", nil), nktp(map[string]any{"enabled": true, "namespace": "other"}), nil, true},
		{"no nktp", nodewright("custom", nil), map[string]map[string]any{}, nil, false},
		{"nktp without the monitor", nodewright("custom", nil), map[string]map[string]any{nktpComponentName: {}}, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := InjectNodewrightMonitorNamespace(nil, tt.platform, tt.values)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("InjectNodewrightMonitorNamespace: %v", err)
			}
			monitor, _ := tt.values[nktpComponentName][nodewrightMonitorKey].(map[string]any)
			if got := monitor[nodewrightMonitorNamespaceKey]; got != tt.want {
				t.Errorf("namespace = %v, want %v", got, tt.want)
			}
		})
	}
}
