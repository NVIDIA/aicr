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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"aicr.run/pkg/recipe"
	"aicr.run/validators/helper"
)

// veraRubinRailResource is the RDMA shared device plugin resource the
// vera-rubin-nvl72 NVKE NicClusterPolicy exposes over the eight rail PFs.
const veraRubinRailResource = "rdma/rdma_shared_rails"

// veraRubinNVKENetJob renders the Vera Rubin NVL72 NVKE NET runtime and
// returns the named replicatedJob.
func veraRubinNVKENetJob(t *testing.T, name string) map[string]any {
	t.Helper()
	data := map[string]string{
		"NAMESPACE":          "aicr-validation",
		"GPU_COUNT_PER_NODE": "4",
		"GPU_COUNT":          "8",
		"TEST_TYPE":          testType,
		"MIN_MESSAGE_SIZE":   minMessageSize,
		"MAX_MESSAGE_SIZE":   maxMessageSize,
	}
	path := templatePath(recipe.CriteriaAcceleratorVeraRubinNVL72, recipe.CriteriaServiceNVKE, variantNET, "runtime.yaml")
	obj, err := parseYAMLTemplate(path, data)
	if err != nil {
		t.Fatalf("parse Vera Rubin NVL72 NVKE NET runtime: %v", err)
	}
	jobs, _, err := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "replicatedJobs")
	if err != nil {
		t.Fatalf("replicatedJobs: %v", err)
	}
	for _, j := range jobs {
		if m, ok := j.(map[string]any); ok && m["name"] == name {
			return m
		}
	}
	t.Fatalf("no %q replicatedJob", name)
	return nil
}

// TestVeraRubinNVKENetRuntimeRequestsSharedRails pins the Vera Rubin NVL72
// NVKE NET runtime to the rail PFs: each worker requests one unit of the RDMA
// shared device plugin's resource and IPC_LOCK, with no multus networks and no
// SR-IOV rails, and the launcher keeps NVLS and MNNVL off so traffic crosses
// the rails.
func TestVeraRubinNVKENetRuntimeRequestsSharedRails(t *testing.T) {
	node := veraRubinNVKENetJob(t, nodeJobName)
	if networks, found, _ := unstructured.NestedString(node, "template", "spec", "template", "metadata", "annotations", "k8s.v1.cni.cncf.io/networks"); found {
		t.Errorf("worker carries a multus networks annotation %q; the rails are used through the host RoCE GIDs, not secondary networks", networks)
	}
	containers, _, _ := unstructured.NestedSlice(node, "template", "spec", "template", "spec", "containers")
	if len(containers) != 1 {
		t.Fatalf("worker containers = %d, want 1", len(containers))
	}
	container, _ := containers[0].(map[string]any)
	for _, kind := range []string{"requests", "limits"} {
		res, _, _ := unstructured.NestedMap(container, "resources", kind)
		if got := fmt.Sprint(res[veraRubinRailResource]); got != "1" {
			t.Errorf("worker %s[%s] = %q, want \"1\"", kind, veraRubinRailResource, got)
		}
		if got := fmt.Sprint(res[helper.GpuResourceName]); got != "4" {
			t.Errorf("worker %s[%s] = %q, want \"4\"", kind, helper.GpuResourceName, got)
		}
		for key := range res {
			if strings.HasPrefix(key, "nvidia.com/sriov_resource_rail_") || key == "nvidia.com/mlnxnics" {
				t.Errorf("worker %s requests %s; the NET check uses the rail PFs, not VFs", kind, key)
			}
		}
	}
	caps, _, _ := unstructured.NestedStringSlice(container, "securityContext", "capabilities", "add")
	if !slices.Contains(caps, "IPC_LOCK") {
		t.Errorf("worker capabilities.add = %v, want IPC_LOCK for verbs memory registration", caps)
	}

	launcher := veraRubinNVKENetJob(t, "launcher")
	if policy, _, _ := unstructured.NestedString(launcher, "template", "spec", "template", "spec", "restartPolicy"); policy != "Never" {
		t.Errorf("launcher restartPolicy = %q, want \"Never\"", policy)
	}
	lcs, _, _ := unstructured.NestedSlice(launcher, "template", "spec", "template", "spec", "containers")
	lc, _ := lcs[0].(map[string]any)
	if got, _, _ := unstructured.NestedString(lc, "terminationMessagePolicy"); got != "FallbackToLogsOnError" {
		t.Errorf("launcher terminationMessagePolicy = %q, want \"FallbackToLogsOnError\"", got)
	}
	args, _, _ := unstructured.NestedStringSlice(lc, "args")
	for _, want := range []string{"NCCL_NVLS_ENABLE=0", "NCCL_MNNVL_ENABLE=0"} {
		if !slices.Contains(args, want) {
			t.Errorf("launcher args do not export %s; without it traffic can take the NVLink fabric instead of the rails", want)
		}
	}
}

// TestVeraRubinNVKENetRuntimePrecheckMarkerMatchesRegex ties the markers the
// Vera Rubin NVL72 rank wrapper prints to the regex the validator extracts the
// failure reason with.
func TestVeraRubinNVKENetRuntimePrecheckMarkerMatchesRegex(t *testing.T) {
	path := templatePath(recipe.CriteriaAcceleratorVeraRubinNVL72, recipe.CriteriaServiceNVKE, variantNET, "runtime.yaml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	const echoMarker = `echo "AICR_PRECHECK_FAILED: `
	var checks int
	for _, line := range strings.Split(string(content), "\n") {
		_, after, found := strings.Cut(line, echoMarker)
		if !found {
			continue
		}
		checks++
		printed, _, _ := strings.Cut(after, `"`)
		out := "AICR_PRECHECK_FAILED: " + printed + "\n"
		if got := runtimePrecheckFailure(out); got != printed {
			t.Errorf("runtimePrecheckFailure(%q) = %q, want %q", out, got, printed)
		}
	}
	if checks != 3 {
		t.Errorf("found %d %q lines in %s, want 3 (rail without an IPv4 GID, no active rail, no shared GID index)", checks, echoMarker, path)
	}
}

// veraRubinNVKENetRankScript returns the per-rank shell script from the
// launcher command: the argument after "/bin/sh", "-c".
func veraRubinNVKENetRankScript(t *testing.T) string {
	t.Helper()
	launcher := veraRubinNVKENetJob(t, "launcher")
	containers, _, _ := unstructured.NestedSlice(launcher, "template", "spec", "template", "spec", "containers")
	container, _ := containers[0].(map[string]any)
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	for i := 0; i+2 < len(args); i++ {
		if args[i] == "/bin/sh" && args[i+1] == "-c" {
			return args[i+2]
		}
	}
	t.Fatal("no /bin/sh -c rank script in the launcher args")
	return ""
}

// TestVeraRubinNVKENetRankPrecheck runs the Vera Rubin NVL72 rank script
// against a fake /dev/infiniband and sysfs laid out like a rail tray: three
// Ethernet rails reached through their uverbs nodes, each with RoCE v1 and v2
// GIDs for a link-local address at index 0 and 1 and an IPv4-mapped RoCE v1 GID
// at index 2, plus an ACTIVE InfiniBand device that must be ignored. Each case
// sets the IPv4-mapped RoCE v2 GID indexes per rail. A good layout must pin
// NCCL to the ACTIVE rails and to the lowest such index they all share; a
// broken one must exit non-zero with a marker stating the cause.
func TestVeraRubinNVKENetRankPrecheck(t *testing.T) {
	script := veraRubinNVKENetRankScript(t)
	rails := []string{"mlx5_0", "mlx5_1", "mlx5_2"}

	tests := []struct {
		name      string
		v2IPv4    map[string][]string
		down      []string
		wantErr   string
		wantHCAs  []string
		wantIndex string
		wantLeft  string
	}{
		{
			name:      "every rail at index 3",
			v2IPv4:    map[string][]string{"mlx5_0": {"3"}, "mlx5_1": {"3"}, "mlx5_2": {"3"}},
			wantHCAs:  []string{"mlx5_0:1", "mlx5_1:1", "mlx5_2:1"},
			wantIndex: "3",
		},
		{
			name:      "lowest index every rail shares",
			v2IPv4:    map[string][]string{"mlx5_0": {"3", "5"}, "mlx5_1": {"5"}, "mlx5_2": {"3", "5"}},
			wantHCAs:  []string{"mlx5_0:1", "mlx5_1:1", "mlx5_2:1"},
			wantIndex: "5",
		},
		{
			name:      "numeric, not lexical, minimum",
			v2IPv4:    map[string][]string{"mlx5_0": {"3", "12"}, "mlx5_1": {"3", "12"}, "mlx5_2": {"3", "12"}},
			wantHCAs:  []string{"mlx5_0:1", "mlx5_1:1", "mlx5_2:1"},
			wantIndex: "3",
		},
		{
			name:    "rails share no index",
			v2IPv4:  map[string][]string{"mlx5_0": {"3"}, "mlx5_1": {"5"}, "mlx5_2": {"3"}},
			wantErr: "AICR_PRECHECK_FAILED: the rails share no IPv4-mapped RoCE v2 GID index",
		},
		{
			name:      "a rail that is not ACTIVE is left out",
			v2IPv4:    map[string][]string{"mlx5_0": {"3"}, "mlx5_1": {"3"}, "mlx5_2": {"5"}},
			down:      []string{"mlx5_2"},
			wantHCAs:  []string{"mlx5_0:1", "mlx5_1:1"},
			wantIndex: "3",
			wantLeft:  "left out: mlx5_2",
		},
		{
			name:    "a rail without an IPv4-mapped RoCE v2 GID",
			v2IPv4:  map[string][]string{"mlx5_0": {"3"}, "mlx5_2": {"3"}},
			wantErr: "AICR_PRECHECK_FAILED: rail mlx5_1 has no IPv4-mapped RoCE v2 GID",
		},
		{
			name:    "no ACTIVE rail",
			v2IPv4:  map[string][]string{"mlx5_0": {"3"}, "mlx5_1": {"3"}, "mlx5_2": {"3"}},
			down:    rails,
			wantErr: "AICR_PRECHECK_FAILED: no ACTIVE rail in the pod",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			sysIB := filepath.Join(root, "sys-class-infiniband")
			sysVerbs := filepath.Join(root, "sys-class-infiniband_verbs")
			devIB := filepath.Join(root, "dev-infiniband")
			if err := os.MkdirAll(devIB, 0o755); err != nil {
				t.Fatal(err)
			}
			devices := append(slices.Clone(rails), "mlx5_ib0")
			for i, name := range devices {
				uverbs := fmt.Sprintf("uverbs%d", i)
				port := filepath.Join(sysIB, name, "ports", "1")
				for _, dir := range []string{
					filepath.Join(port, "gid_attrs", "types"),
					filepath.Join(port, "gids"),
					filepath.Join(sysVerbs, uverbs),
				} {
					if err := os.MkdirAll(dir, 0o755); err != nil {
						t.Fatal(err)
					}
				}
				state, linkLayer := "4: ACTIVE", "Ethernet"
				if slices.Contains(tt.down, name) {
					state = "1: DOWN"
				}
				gids := map[string][2]string{
					"0": {"IB/RoCE v1", "fe80:0000:0000:0000:cc30:89ff:feff:2c3e"},
					"1": {"RoCE v2", "fe80:0000:0000:0000:cc30:89ff:feff:2c3e"},
				}
				if name == "mlx5_ib0" {
					linkLayer = "InfiniBand"
				} else {
					mapped := fmt.Sprintf("0000:0000:0000:0000:0000:ffff:0a0a:%02x01", i)
					gids["2"] = [2]string{"IB/RoCE v1", mapped}
					for _, idx := range tt.v2IPv4[name] {
						gids[idx] = [2]string{"RoCE v2", mapped}
					}
				}
				files := map[string]string{
					filepath.Join(port, "state"):             state,
					filepath.Join(port, "link_layer"):        linkLayer,
					filepath.Join(sysVerbs, uverbs, "ibdev"): name,
					filepath.Join(devIB, uverbs):             "",
				}
				for idx, g := range gids {
					files[filepath.Join(port, "gid_attrs", "types", idx)] = g[0]
					files[filepath.Join(port, "gids", idx)] = g[1]
				}
				for p, v := range files {
					if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}

			body := strings.ReplaceAll(script, "/sys/class/infiniband_verbs/", sysVerbs+"/")
			body = strings.ReplaceAll(body, "/sys/class/infiniband/", sysIB+"/")
			body = strings.ReplaceAll(body, "/dev/infiniband/", devIB+"/")
			cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", body, "nccl-rank", "/bin/sh", "-c", `printf '%s %s' "$NCCL_IB_HCA" "$NCCL_IB_GID_INDEX"`)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()

			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("precheck exited 0 (stdout %q), want failure naming %q", stdout.String(), tt.wantErr)
				}
				if !strings.Contains(stderr.String(), tt.wantErr) {
					t.Errorf("stderr = %q, want it to contain %q", stderr.String(), tt.wantErr)
				}
				if got := runtimePrecheckFailure(stderr.String()); got == "" {
					t.Errorf("runtimePrecheckFailure(stderr) found no marker in %q", stderr.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("precheck failed: %v, stderr %q", err, stderr.String())
			}
			if tt.wantLeft != "" && !strings.Contains(stderr.String(), tt.wantLeft) {
				t.Errorf("stderr = %q, want it to report %q", stderr.String(), tt.wantLeft)
			}
			hcaList, index, ok := strings.Cut(stdout.String(), " ")
			if !ok || !strings.HasPrefix(hcaList, "=") {
				t.Fatalf("NCCL_IB_HCA NCCL_IB_GID_INDEX = %q, want \"=<hcas> <index>\"", stdout.String())
			}
			got := strings.Split(strings.TrimPrefix(hcaList, "="), ",")
			slices.Sort(got)
			if !slices.Equal(got, tt.wantHCAs) {
				t.Errorf("NCCL_IB_HCA devices = %v, want %v", got, tt.wantHCAs)
			}
			if index != tt.wantIndex {
				t.Errorf("NCCL_IB_GID_INDEX = %q, want %q", index, tt.wantIndex)
			}
		})
	}
}
