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

package recipes_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"aicr.run/pkg/manifest"
	"aicr.run/pkg/recipe"
	catalog "aicr.run/recipes"
)

var poolManifests = map[string]string{
	"gpu-operator":      "components/gpu-operator/manifests/nvke-pool-drivers.yaml",
	"network-operator":  "components/network-operator/manifests/nic-cluster-policy-nvke-pools.yaml",
	"rdma-modules":      "components/rdma-modules/manifests/nvke-pools.yaml",
	"sriov-ib-networks": "components/sriov-ib-networks/manifests/nvke-pools.yaml",
}

func poolExample(t *testing.T) map[string]any {
	t.Helper()
	data, err := os.ReadFile("../examples/nvke-multi-pool/pools.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var configuration map[string]any
	if err := yaml.Unmarshal(data, &configuration); err != nil {
		t.Fatal(err)
	}
	return configuration
}

func poolRender(component string, configuration map[string]any, overrides ...map[string]any) ([]map[string]any, error) {
	values := map[string]any{}
	if component == "gpu-operator" {
		data, err := catalog.FS.ReadFile("components/gpu-operator/values-nvke-pools.yaml")
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(data, &values); err != nil {
			return nil, err
		}
	}
	values["poolConfiguration"] = configuration
	for _, override := range overrides {
		maps.Copy(values, override)
	}
	content, err := catalog.FS.ReadFile(poolManifests[component])
	if err != nil {
		return nil, err
	}
	namespace := "nvidia-network-operator"
	switch component {
	case "gpu-operator":
		namespace = "gpu-operator"
	case "rdma-modules":
		namespace = "nodewright"
	}
	rendered, err := manifest.Render(content, manifest.RenderInput{
		ComponentName: component, Namespace: namespace, ChartName: component, ChartVersion: "1.4.0", Values: values,
	})
	if err != nil {
		return nil, err
	}
	decoder := yaml.NewDecoder(bytes.NewReader(rendered))
	var documents []map[string]any
	for {
		var document map[string]any
		if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
			return documents, nil
		} else if err != nil {
			return nil, err
		}
		if len(document) != 0 {
			documents = append(documents, document)
		}
	}
}

func TestNVKEPoolModulePlacementControls(t *testing.T) {
	configuration := poolExample(t)
	_, err := poolRender("rdma-modules", configuration, map[string]any{
		"acceleratedNodeSelector": map[string]any{"other-pool": "true"},
	})
	if err == nil || !strings.Contains(err.Error(), "poolConfiguration") {
		t.Fatalf("conflicting placement override was not rejected: %v", err)
	}
	documents, err := poolRender("rdma-modules", configuration, map[string]any{
		"autoTaintNewNodes": false, "acceleratedTolerations": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	spec := documents[0]["spec"].(map[string]any)
	if spec["autoTaintNewNodes"] != false || len(spec["additionalTolerations"].([]any)) != 0 {
		t.Fatal("explicit false/empty module overrides were replaced by defaults")
	}
}

func TestNVKEPoolConfigurationTargetsHardware(t *testing.T) {
	configuration := poolExample(t)
	counts := map[string]int{}
	for component := range poolManifests {
		documents, err := poolRender(component, configuration)
		if err != nil {
			t.Fatalf("%s: %v", component, err)
		}
		for _, document := range documents {
			kind := document["kind"].(string)
			counts[kind]++
			if kind == "ConfigMap" {
				continue
			}
			spec := document["spec"].(map[string]any)
			switch kind {
			case "NVIDIADriver":
				if spec["default"] != false {
					t.Fatal("pool driver must not be the cluster-wide default")
				}
				selector := spec["nodeSelector"].(map[string]any)
				if selector["example.com/gpu-pool"] == "gb300" && spec["kernelModuleConfig"] != nil {
					t.Fatal("GB300 inherited the GB200 kernel configuration")
				}
			case "NodeWright":
				if document["metadata"].(map[string]any)["namespace"] != "nodewright" {
					t.Fatal("pool module resource lost the release namespace")
				}
				selector := spec["nodeSelectors"].(map[string]any)["matchLabels"].(map[string]any)
				if selector["example.com/gpu-pool"] != "gb200" {
					t.Fatalf("RDMA modules target the wrong pool: %v", selector)
				}
			case "SriovNetworkNodePolicy":
				selector := spec["nodeSelector"].(map[string]any)
				if selector["example.com/gpu-pool"] != "gb200" {
					t.Fatalf("VF configuration targets the wrong pool: %v", selector)
				}
			case "SriovIBNetwork":
				var ipam map[string]string
				if err := json.Unmarshal([]byte(spec["ipam"].(string)), &ipam); err != nil {
					t.Fatal(err)
				}
				if ipam["poolName"] != document["metadata"].(map[string]any)["name"] {
					t.Fatal("attachment references a different IP pool")
				}
			}
		}
	}
	want := map[string]int{"NVIDIADriver": 2, "ConfigMap": 1, "NodeWright": 1, "NicClusterPolicy": 1,
		"IPPool": 4, "SriovNetworkNodePolicy": 4, "SriovIBNetwork": 4}
	if !reflect.DeepEqual(counts, want) {
		t.Fatalf("resource counts = %v, want %v", counts, want)
	}
}

func TestNVKEPoolDriversRemainIndependent(t *testing.T) {
	configuration := poolExample(t)
	first := configuration["pools"].([]any)[0].(map[string]any)
	second := poolExample(t)["pools"].([]any)[0].(map[string]any)
	second["name"] = "second-gb200"
	second["nodeSelector"] = map[string]any{"example.com/gpu-pool": "second"}
	second["driver"].(map[string]any)["version"] = "595.91.07"
	second["driver"].(map[string]any)["kernelModuleConfig"] = map[string]any{"name": "second-kernel"}
	second["objects"].([]any)[0].(map[string]any)["metadata"].(map[string]any)["name"] = "second-kernel"
	configuration["pools"] = []any{first, second}
	render := func() map[string]map[string]any {
		t.Helper()
		documents, err := poolRender("gpu-operator", configuration)
		if err != nil {
			t.Fatal(err)
		}
		resources := map[string]map[string]any{}
		for _, document := range documents {
			key := document["kind"].(string) + "/" + document["metadata"].(map[string]any)["name"].(string)
			if _, duplicate := resources[key]; duplicate {
				t.Fatalf("duplicate resource identity %s", key)
			}
			resources[key] = document
		}
		return resources
	}
	original := render()
	configuration["pools"] = []any{second, first}
	if !reflect.DeepEqual(original, render()) {
		t.Fatal("reordering pools changed their effective resources")
	}
	configuration["pools"] = []any{first}
	remaining := render()
	for key, document := range remaining {
		if !reflect.DeepEqual(document, original[key]) {
			t.Fatalf("removing another pool changed %s", key)
		}
	}
	if len(remaining) != 2 {
		t.Fatalf("remaining pool has %d resources, want driver and ConfigMap", len(remaining))
	}
}

func TestNVKEPoolDriversRequireExclusiveOwnership(t *testing.T) {
	for _, field := range []string{"disabled driver", "disabled CRD", "automatic default", "global version"} {
		t.Run(field, func(t *testing.T) {
			content, err := catalog.FS.ReadFile(poolManifests["gpu-operator"])
			if err != nil {
				t.Fatal(err)
			}
			data, err := catalog.FS.ReadFile("components/gpu-operator/values-nvke-pools.yaml")
			if err != nil {
				t.Fatal(err)
			}
			values := map[string]any{}
			if err = yaml.Unmarshal(data, &values); err != nil {
				t.Fatal(err)
			}
			values["poolConfiguration"] = poolExample(t)
			driver := values["driver"].(map[string]any)
			mode := driver["nvidiaDriverCRD"].(map[string]any)
			switch field {
			case "disabled driver":
				driver["enabled"] = false
			case "disabled CRD":
				mode["enabled"] = false
			case "automatic default":
				mode["deployDefaultCR"] = true
			case "global version":
				driver["version"] = "580.173.02"
			}
			_, err = manifest.Render(content, manifest.RenderInput{ComponentName: "gpu-operator", Values: values})
			if err == nil {
				t.Fatalf("incompatible ownership %q rendered successfully", field)
			}
		})
	}
}

func TestNVKEPoolConfigurationInvalidInputs(t *testing.T) {
	tests := []struct {
		name      string
		component string
		change    func(map[string]any)
		want      string
	}{
		{"missing pools", "gpu-operator", func(c map[string]any) { delete(c, "pools") }, "at least one"},
		{"missing membership key", "gpu-operator", func(c map[string]any) { delete(c, "poolLabelKey") }, "poolLabelKey"},
		{"duplicate name", "gpu-operator", func(c map[string]any) {
			p := c["pools"].([]any)
			p[1].(map[string]any)["name"] = p[0].(map[string]any)["name"]
		}, "duplicate pool name"},
		{"overlapping selector", "gpu-operator", func(c map[string]any) {
			p := c["pools"].([]any)
			p[1].(map[string]any)["nodeSelector"] = p[0].(map[string]any)["nodeSelector"]
		}, "selectors overlap"},
		{"missing driver version", "gpu-operator", func(c map[string]any) {
			delete(c["pools"].([]any)[0].(map[string]any)["driver"].(map[string]any), "version")
		}, "driver.version"},
		{"partial manager", "gpu-operator", func(c map[string]any) {
			c["pools"].([]any)[0].(map[string]any)["driver"].(map[string]any)["manager"] = map[string]any{"env": []any{}}
		}, "complete manager"},
		{"empty manager", "gpu-operator", func(c map[string]any) {
			c["pools"].([]any)[0].(map[string]any)["driver"].(map[string]any)["manager"] = map[string]any{}
		}, "complete manager"},
		{"empty upgrade policy", "gpu-operator", func(c map[string]any) {
			c["pools"].([]any)[0].(map[string]any)["driver"].(map[string]any)["upgradePolicy"] = map[string]any{}
		}, "complete policy"},
		{"missing rail devices", "sriov-ib-networks", func(c map[string]any) {
			p := c["pools"].([]any)[0].(map[string]any)
			delete(p["rdma"].(map[string]any)["rails"].([]any)[0].(map[string]any), "rootDevices")
		}, "rootDevices"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			configuration := poolExample(t)
			test.change(configuration)
			_, err := poolRender(test.component, configuration)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want %q", err, test.want)
			}
		})
	}
}

func TestNVKEPoolCatalogIsExplicit(t *testing.T) {
	for _, accelerator := range []recipe.CriteriaAcceleratorType{recipe.CriteriaAcceleratorGB200, recipe.CriteriaAcceleratorGB300} {
		t.Run(string(accelerator), func(t *testing.T) {
			criteria := recipe.NewCriteria()
			criteria.Service, criteria.Accelerator = recipe.CriteriaServiceNVKE, accelerator
			criteria.OS, criteria.Intent = recipe.CriteriaOSUbuntu, recipe.CriteriaIntentTraining
			result, err := recipe.NewBuilder().BuildFromCriteria(t.Context(), criteria)
			if err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(data, []byte("poolConfiguration")) || bytes.Contains(data, []byte("nvke-pool-drivers")) {
				t.Fatal("legacy recipe unexpectedly selected pool mode")
			}
		})
	}
	provider, err := recipe.NewLayeredDataProvider(recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), ""),
		recipe.LayeredProviderConfig{ExternalDir: "../examples/nvke-multi-pool/catalog"})
	if err != nil {
		t.Fatal(err)
	}
	criteria := recipe.NewCriteria()
	criteria.Service = recipe.CriteriaServiceNVKE
	result, err := recipe.NewBuilder(recipe.WithDataProvider(provider)).BuildFromCriteria(t.Context(), criteria)
	if err != nil {
		t.Fatal(err)
	}
	values, err := result.GetValuesForComponentWithContext(t.Context(), "gpu-operator")
	if err != nil {
		t.Fatal(err)
	}
	mode := values["driver"].(map[string]any)["nvidiaDriverCRD"].(map[string]any)
	if mode["enabled"] != true || mode["deployDefaultCR"] != false {
		t.Fatalf("pool catalog selected unexpected driver ownership: %v", mode)
	}
}
