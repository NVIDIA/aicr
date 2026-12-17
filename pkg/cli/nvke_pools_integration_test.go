// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	aicrhelm "aicr.run/pkg/helm"
	"aicr.run/pkg/helm/helmtest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/serializer"
	"gopkg.in/yaml.v3"
)

// TestNVKEPoolBundleGeneration follows the documented CLI flow through the real
// bundler and Helm, without downloading charts or contacting a cluster. Compare
// spec/data with the committed golden output so bundling cannot silently lose
// pool configuration. Metadata added by Helm is intentionally not compared.
func TestNVKEPoolBundleGeneration(t *testing.T) {
	helmtest.RequireBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	bundle, saved := generateNVKEPoolBundle(t, ctx)
	var resources []map[string]any
	for _, tc := range []struct{ component, wrapper string }{
		{"gpu-operator", "gpu-operator-post"},
		{"network-operator", "network-operator-post"},
		{"rdma-modules", "rdma-modules"},
		{"sriov-ib-networks", "sriov-ib-networks"},
	} {
		chart := nvkePoolBundleFile(t, bundle, tc.wrapper, "Chart.yaml")
		args := []string{"template", "pool-example", filepath.Dir(chart), "--namespace", saved.GetComponentRef(tc.component).Namespace}
		out, renderErr := exec.CommandContext(ctx, "helm", args...).CombinedOutput() //nolint:gosec // controlled test arguments
		if renderErr != nil {
			t.Fatalf("helm template %s: %v\n%s", tc.component, renderErr, out)
		}
		saveNVKEPoolEvidence(t, tc.component+"-rendered.yaml", out)
		actual := decodeNVKEPoolObjects(t, out)
		golden, readErr := os.ReadFile("../../examples/nvke-multi-pool/generated/" + tc.component + ".yaml")
		if readErr != nil {
			t.Fatal(readErr)
		}
		compareNVKEPoolResources(t, actual, decodeNVKEPoolObjects(t, golden))
		resources = append(resources, actual...)
	}
	checkNVKEPoolReferences(t, resources)
	t.Log("PASS: config -> saved recipe -> bundle without input -> four Helm wrappers; 17 resources match golden spec/data; pool selectors and network references checked. No cluster or hardware tested.")
}

// TestNVKEPoolUpstreamCharts downloads and renders the six pinned upstream
// charts with the generated values. Like existing live chart-render tests it is
// skipped by -short; ordinary CI still runs TestNVKEPoolBundleGeneration.
// Helm checks chart/value renderability, not API admission or runtime behavior.
func TestNVKEPoolUpstreamCharts(t *testing.T) {
	if testing.Short() {
		t.Skip("upstream chart downloads; run without -short for the upstream chart render experiment")
	}
	helmtest.RequireBinary(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	bundle, saved := generateNVKEPoolBundle(t, ctx)
	for _, name := range []string{"nodewright-operator", "nfd", "gpu-operator", "network-operator", "nvidia-dra-driver-gpu", "nvsentinel"} {
		t.Run(name, func(t *testing.T) {
			comp := saved.GetComponentRef(name)
			values := nvkePoolBundleFile(t, bundle, name, "values.yaml")
			var clusterValues map[string]any
			if data, readErr := os.ReadFile(filepath.Join(filepath.Dir(values), "cluster-values.yaml")); readErr == nil {
				if err := yaml.Unmarshal(data, &clusterValues); err != nil {
					t.Fatal(err)
				}
			} else if !os.IsNotExist(readErr) {
				t.Fatal(readErr)
			}
			rendered, renderErr := aicrhelm.RenderChart(ctx, aicrhelm.ChartInput{
				Name: name, Chart: comp.Chart, Repository: comp.Source,
				Version: comp.Version, Namespace: comp.Namespace,
				ValuesPath: values, Values: clusterValues, IncludeCRDs: true,
			})
			if renderErr != nil {
				t.Fatalf("helm template %s: %v\n%s", name, renderErr, rendered)
			}
			objects := decodeNVKEPoolObjects(t, rendered)
			if len(objects) == 0 {
				t.Fatal("upstream chart rendered no resources")
			}
			saveNVKEPoolEvidence(t, name+"-upstream.yaml", rendered)
			if name == "gpu-operator" {
				policies := 0
				for _, obj := range objects {
					switch obj["kind"] {
					case "NVIDIADriver":
						t.Error("shared chart must not emit an additional default driver")
					case "ClusterPolicy":
						policies++
						if nvkePoolField(t, obj, "spec", "driver", "useNvidiaDriverCRD") != true {
							t.Error("shared ClusterPolicy must use pool driver CRs")
						}
					}
				}
				if policies != 1 {
					t.Fatalf("got %d shared ClusterPolicies, want one", policies)
				}
			}
			t.Logf("PASS: %s %s rendered %d resources; runtime untested", name, comp.Version, len(objects))
		})
	}
}

func generateNVKEPoolBundle(t *testing.T, ctx context.Context) (string, *recipe.RecipeResult) {
	t.Helper()
	dir := t.TempDir()
	input := filepath.Join(dir, "input.yaml")
	data, err := os.ReadFile("../../examples/nvke-multi-pool/aicr-config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := os.WriteFile(input, data, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	recipePath := filepath.Join(dir, "recipe.yaml")
	if generateErr := recipeCmd().Run(ctx, []string{"recipe", "--config", input, "--output", recipePath}); generateErr != nil {
		t.Fatal(generateErr)
	}
	if removeErr := os.Remove(input); removeErr != nil {
		t.Fatal(removeErr)
	}
	bundle := filepath.Join(dir, "bundle")
	if bundleErr := bundleCmd().Run(ctx, []string{"bundle", "--recipe", recipePath, "--deployer", "helm", "--output", bundle}); bundleErr != nil {
		t.Fatal(bundleErr)
	}
	data, err = os.ReadFile(recipePath)
	if err != nil {
		t.Fatal(err)
	}
	saveNVKEPoolEvidence(t, "recipe.yaml", data)
	saved, err := recipe.DecodeRecipeResult(data, serializer.FormatYAML)
	if err != nil {
		t.Fatal(err)
	}
	return bundle, saved
}

func nvkePoolBundleFile(t *testing.T, bundle, component, file string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(bundle, "*-"+component, file))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one %s/%s: %v (%v)", component, file, matches, err)
	}
	return matches[0]
}

func decodeNVKEPoolObjects(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var objects []map[string]any
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for {
		var obj map[string]any
		if err := decoder.Decode(&obj); stderrors.Is(err, io.EOF) {
			return objects
		} else if err != nil {
			t.Fatal(err)
		}
		if len(obj) != 0 {
			objects = append(objects, obj)
		}
	}
}

func nvkePoolField(t *testing.T, obj map[string]any, path ...string) any {
	t.Helper()
	var value any = obj
	for _, key := range path {
		m, ok := value.(map[string]any)
		if !ok {
			t.Fatalf("%s: expected an object before %s", strings.Join(path, "."), key)
		}
		value, ok = m[key]
		if !ok {
			t.Fatalf("missing %s", strings.Join(path, "."))
		}
	}
	return value
}

func nvkePoolIdentity(t *testing.T, obj map[string]any) string {
	t.Helper()
	meta := nvkePoolField(t, obj, "metadata").(map[string]any)
	namespace, _ := meta["namespace"].(string)
	return obj["apiVersion"].(string) + "/" + obj["kind"].(string) + "/" + namespace + "/" + meta["name"].(string)
}

func compareNVKEPoolResources(t *testing.T, actual, expected []map[string]any) {
	t.Helper()
	want := make(map[string]map[string]any, len(expected))
	for _, obj := range expected {
		want[nvkePoolIdentity(t, obj)] = obj
	}
	for _, obj := range actual {
		key := nvkePoolIdentity(t, obj)
		golden, ok := want[key]
		if !ok {
			t.Fatalf("unexpected or duplicate rendered resource %s", key)
		}
		for _, field := range []string{"spec", "data"} {
			if !reflect.DeepEqual(obj[field], golden[field]) {
				t.Errorf("%s %s differs from committed generation output", key, field)
			}
		}
		delete(want, key)
	}
	if len(want) != 0 {
		t.Fatalf("bundle omitted %d generated resources", len(want))
	}
}

func checkNVKEPoolReferences(t *testing.T, objects []map[string]any) {
	t.Helper()
	counts := make(map[string]int)
	gb200 := map[string]any{"example.com/gpu-pool": "gb200"}
	terms := []any{map[string]any{"matchExpressions": []any{map[string]any{
		"key": "example.com/gpu-pool", "operator": "In", "values": []any{"gb200"},
	}}}}
	policies := make(map[any]bool)
	pools := make(map[any]bool)
	var networks []map[string]any
	for _, obj := range objects {
		kind := obj["kind"].(string)
		counts[kind]++
		switch kind {
		case "NVIDIADriver", "SriovNetworkNodePolicy":
			pool := "gb200"
			if nvkePoolField(t, obj, "metadata", "name") == "aicr-gb300" {
				pool = "gb300"
			}
			want := map[string]any{"example.com/gpu-pool": pool}
			if !reflect.DeepEqual(nvkePoolField(t, obj, "spec", "nodeSelector"), want) {
				t.Errorf("%s must select only %s", nvkePoolIdentity(t, obj), pool)
			}
			if kind == "SriovNetworkNodePolicy" {
				policies[nvkePoolField(t, obj, "spec", "resourceName")] = true
			}
		case "NicClusterPolicy":
			if !reflect.DeepEqual(nvkePoolField(t, obj, "spec", "nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms"), terms) {
				t.Error("NIC policy must select only GB200")
			}
		case "NodeWright":
			if !reflect.DeepEqual(nvkePoolField(t, obj, "spec", "nodeSelectors", "matchLabels"), gb200) {
				t.Error("RDMA NodeWright must select only GB200")
			}
		case "IPPool":
			if !reflect.DeepEqual(nvkePoolField(t, obj, "spec", "nodeSelector", "nodeSelectorTerms"), terms) {
				t.Error("IPPool must select only GB200")
			}
			pools[nvkePoolField(t, obj, "metadata", "name")] = true
		case "SriovIBNetwork":
			networks = append(networks, obj)
		}
	}
	wantCounts := map[string]int{"ConfigMap": 1, "NVIDIADriver": 2, "NicClusterPolicy": 1, "NodeWright": 1, "IPPool": 4, "SriovNetworkNodePolicy": 4, "SriovIBNetwork": 4}
	if !reflect.DeepEqual(counts, wantCounts) {
		t.Fatalf("resource counts %v, want %v", counts, wantCounts)
	}
	for _, network := range networks {
		var ipam struct {
			PoolName string `json:"poolName"`
		}
		if err := json.Unmarshal([]byte(nvkePoolField(t, network, "spec", "ipam").(string)), &ipam); err != nil {
			t.Fatal(err)
		}
		if !pools[ipam.PoolName] || !policies[nvkePoolField(t, network, "spec", "resourceName")] {
			t.Errorf("%s has unresolved IPAM or VF resource references", nvkePoolIdentity(t, network))
		}
	}
}

// CI already uploads TEST_RESULTS/SHARD. Reuse it rather than introducing a
// separate artifact workflow. Local reviewers can set TEST_RESULTS alone.
func saveNVKEPoolEvidence(t *testing.T, name string, data []byte) {
	t.Helper()
	root := os.Getenv("TEST_RESULTS")
	if root == "" {
		return
	}
	dir := filepath.Join(root, os.Getenv("SHARD"), "nvke-multi-pool")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}
