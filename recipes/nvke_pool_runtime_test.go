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
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	v1 "aicr.run/pkg/validator/v1"
	"gopkg.in/yaml.v3"
)

func TestNVKEPoolRuntimeMatchesGeneratedNetworks(t *testing.T) {
	const root = "../examples/nvke-multi-pool/"
	raw, err := os.ReadFile(root + "validation/validators/performance/testdata/gb200/nvke/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if validateErr := v1.ValidateBenchmarkRuntime(string(raw)); validateErr != nil {
		t.Fatal(validateErr)
	}
	var runtime map[string]any
	if decodeErr := yaml.Unmarshal(raw, &runtime); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	jobs := poolRuntimeMap(t, runtime, "spec", "template", "spec")["replicatedJobs"].([]any)
	var worker map[string]any
	for _, job := range jobs {
		j := job.(map[string]any)
		pod := poolRuntimeMap(t, j, "template", "spec", "template")
		selector := poolRuntimeMap(t, pod, "spec", "nodeSelector")
		if selector["example.com/gpu-pool"] != "gb200" {
			t.Fatal("runtime job can escape the GB200 pool")
		}
		if j["name"] == "node" {
			worker = pod
		}
	}
	if worker == nil {
		t.Fatal("missing node worker")
	}
	annotations := poolRuntimeMap(t, worker, "metadata", "annotations")
	attachments := strings.Split(annotations["k8s.v1.cni.cncf.io/networks"].(string), ",")
	var resources map[string]any
	for _, container := range poolRuntimeMap(t, worker, "spec")["containers"].([]any) {
		c := container.(map[string]any)
		if c["name"] == "node" {
			resources = poolRuntimeMap(t, c, "resources")
		}
	}
	data, err := os.ReadFile(root + "generated/sriov-ib-networks.yaml")
	if err != nil {
		t.Fatal(err)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	count := 0
	for {
		var object map[string]any
		err := decoder.Decode(&object)
		if stderrors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if object["kind"] != "SriovIBNetwork" {
			continue
		}
		count++
		spec := poolRuntimeMap(t, object, "spec")
		name := poolRuntimeMap(t, object, "metadata")["name"].(string)
		attachment := fmt.Sprint(spec["networkNamespace"]) + "/" + name
		found := false
		for _, actual := range attachments {
			if actual == attachment {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing attachment %s", attachment)
		}
		resource := "nvidia.com/" + fmt.Sprint(spec["resourceName"])
		for _, side := range []string{"requests", "limits"} {
			if fmt.Sprint(poolRuntimeMap(t, resources, side)[resource]) != "1" {
				t.Fatalf("missing %s %s", side, resource)
			}
		}
	}
	if count != 4 || len(attachments) != 4 {
		t.Fatal("expected all four generated IB rails")
	}
	for _, guard := range []string{"NCCL_NVLS_ENABLE=0", "NCCL_MNNVL_ENABLE=0", "AICR_PRECHECK_FAILED", "NCCL_IB_HCA"} {
		if !strings.Contains(string(raw), guard) {
			t.Fatal("lost GB200 network guard " + guard)
		}
	}
}
func poolRuntimeMap(t *testing.T, m map[string]any, keys ...string) map[string]any {
	t.Helper()
	for _, key := range keys {
		next, ok := m[key].(map[string]any)
		if !ok {
			t.Fatalf("missing object %s", key)
		}
		m = next
	}
	return m
}
