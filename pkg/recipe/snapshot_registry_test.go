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

package recipe

import (
	"testing"

	"aicr.run/recipes"
	"gopkg.in/yaml.v3"
)

const (
	snapshotComponent  = "snapshot"
	snapshotValuesFile = "components/snapshot/values.yaml"
	snapshotNamespace  = "snapshot"
)

// dynamoDeclaredSnapshot maps each pinned dynamo-platform chart version to the
// Snapshot version its Chart.yaml declares under dependencies. When you bump
// dynamo-platform, add a row from the new chart and re-pin snapshot in the same
// change.
var dynamoDeclaredSnapshot = map[string]string{
	"1.6.2": "0.2.0",
}

// TestSnapshotPinFollowsDynamoPlatform fails when either pin moves without the
// other. Dynamo 1.6.2 restore breaks on Snapshot 0.3.0, and nothing else ties
// the two pins together.
func TestSnapshotPinFollowsDynamoPlatform(t *testing.T) {
	t.Parallel()

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	dynamo := registry.Get("dynamo-platform")
	snapshot := registry.Get(snapshotComponent)
	if dynamo == nil || snapshot == nil {
		t.Fatal("dynamo-platform and snapshot must both be in recipes/registry.yaml")
	}

	want, ok := dynamoDeclaredSnapshot[dynamo.Helm.DefaultVersion]
	if !ok {
		t.Fatalf("dynamo-platform is pinned at %s, which dynamoDeclaredSnapshot has no row for", dynamo.Helm.DefaultVersion)
	}
	if snapshot.Helm.DefaultVersion != want {
		t.Errorf("snapshot is pinned at %s, but dynamo-platform %s declares %s",
			snapshot.Helm.DefaultVersion, dynamo.Helm.DefaultVersion, want)
	}
}

// TestSnapshotHealthCheckMatchesValues ties the values file to the health
// check: the chart names the operator Deployment <fullname>-operator and the
// agent DaemonSet <fullname>-agent, and the check asserts both names as
// literals. Without fullnameOverride the chart names them after the release,
// which a deployer may prefix (an Argo CD child, a Flux HelmRelease), and a
// healthy install would read as unhealthy.
func TestSnapshotHealthCheckMatchesValues(t *testing.T) {
	t.Parallel()

	raw, err := recipes.FS.ReadFile(snapshotValuesFile)
	if err != nil {
		t.Fatalf("read %s: %v", snapshotValuesFile, err)
	}
	var values map[string]any
	if err = yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("parse %s: %v", snapshotValuesFile, err)
	}
	fullnameOverride, ok := values["fullnameOverride"].(string)
	if !ok || fullnameOverride == "" {
		t.Fatalf("%s must set fullnameOverride; without it the operator and agent carry the release name", snapshotValuesFile)
	}

	registry, err := GetComponentRegistry()
	if err != nil {
		t.Fatalf("GetComponentRegistry: %v", err)
	}
	comp := registry.Get(snapshotComponent)
	if comp == nil {
		t.Fatal("snapshot is missing from recipes/registry.yaml")
	}
	if comp.Helm.DefaultNamespace != snapshotNamespace {
		t.Errorf("snapshot defaultNamespace = %q, want %q", comp.Helm.DefaultNamespace, snapshotNamespace)
	}

	asserted := healthCheckWorkloads(t, comp.HealthCheck.AssertFile)
	for _, want := range []struct{ kind, name string }{
		{"Deployment", fullnameOverride + "-operator"},
		{"DaemonSet", fullnameOverride + "-agent"},
	} {
		got := asserted[want.kind]
		if len(got) != 1 {
			t.Errorf("health check asserts %d %s objects (%v), want one named %s", len(got), want.kind, got, want.name)
			continue
		}
		if got[0] != snapshotNamespace+"/"+want.name {
			t.Errorf("health check asserts %s %s, but %s renders %s/%s",
				want.kind, got[0], snapshotValuesFile, snapshotNamespace, want.name)
		}
	}
}

// healthCheckWorkloads returns the namespace/name of every Deployment and
// DaemonSet the health check asserts, by kind.
func healthCheckWorkloads(t *testing.T, assertFile string) map[string][]string {
	t.Helper()

	raw, err := recipes.FS.ReadFile(assertFile)
	if err != nil {
		t.Fatalf("read %s: %v", assertFile, err)
	}
	var test struct {
		Spec struct {
			Steps []struct {
				Try []struct {
					Assert struct {
						Resource struct {
							Kind     string `yaml:"kind"`
							Metadata struct {
								Name      string `yaml:"name"`
								Namespace string `yaml:"namespace"`
							} `yaml:"metadata"`
						} `yaml:"resource"`
					} `yaml:"assert"`
				} `yaml:"try"`
			} `yaml:"steps"`
		} `yaml:"spec"`
	}
	if err = yaml.Unmarshal(raw, &test); err != nil {
		t.Fatalf("parse %s: %v", assertFile, err)
	}

	out := map[string][]string{}
	for _, step := range test.Spec.Steps {
		for _, try := range step.Try {
			res := try.Assert.Resource
			if res.Kind == "Deployment" || res.Kind == "DaemonSet" {
				out[res.Kind] = append(out[res.Kind], res.Metadata.Namespace+"/"+res.Metadata.Name)
			}
		}
	}
	return out
}
