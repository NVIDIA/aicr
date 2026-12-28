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

package v1

import (
	"strings"
	"testing"
	"time"
)

func digestOf(t *testing.T, def ScaleDefinition) string {
	t.Helper()
	got, err := ScaleDefinitionDigest(def)
	if err != nil {
		t.Fatalf("ScaleDefinitionDigest() = %v", err)
	}
	if !strings.HasPrefix(got, "sha256:") || len(got) != len("sha256:")+64 {
		t.Fatalf("digest %q is not sha256:<64 hex>", got)
	}
	return got
}

// digestEntry populates every field of ScaleEntry the digest is meant to
// cover, including the three carrying `omitempty` yaml tags (Workload,
// Prerequisites, Measurements): left at their zero values they vanish from the
// hashed bytes, so a tag change that dropped them from the serialization would
// go unnoticed by the coverage table below.
func digestEntry() ScaleEntry {
	e := validScaleEntry()
	e.Load = map[string]any{"iterations": 10, "qps": 20, "burst": 20, "objects": map[string]any{"pods": 5, "cms": 7}}
	e.Runner.Config = map[string]any{"a": 1, "b": 2, "c": map[string]any{"d": 3, "e": 4}}
	e.Workload = ScaleWorkload{
		Components: []string{"nfd"},
		Config:     map[string]any{"replicas": 3},
	}
	e.Prerequisites = []ScalePrerequisite{
		{Kind: ScalePrerequisiteComponentReady, ComponentRef: "nfd"},
		{Kind: ScalePrerequisiteAPIGroupServed, APIGroup: "nfd.k8s-sigs.io"},
	}
	e.Measurements = []ScaleMeasurement{
		{Name: "nodes", Unit: "count", Source: ScaleMeasurementFromObservation},
		{Name: "podLatencyP99", Unit: "ms", Source: ScaleMeasurementFromRunner},
	}
	e.Observations = []ScaleObservation{
		{
			Name:         "o",
			Kind:         ScaleObservationPodLifecycle,
			ComponentRef: "nfd",
			PodSelector:  map[string]string{"app": "nfd-master"},
		},
		{Name: "m", Kind: ScaleObservationRunnerMeasurement, Measurement: "podLatencyP99"},
	}
	e.PassConditions = []ScaleCondition{{Observation: "o", Field: "oomKills", Value: "== 0"}}
	e.DisruptiveActions = []DisruptiveAction{{Operation: ScaleOperationRestart, Target: "component:nfd/Deployment/nfd-master"}}
	e.ObservationWindow = 2 * time.Minute
	return e
}

// TestDigestEntryIsItselfAValidEntry keeps the digest fixture a scenario the
// catalog would actually accept, so the coverage table below hashes fields in
// the shape a real run carries rather than a combination Validate rejects.
func TestDigestEntryIsItselfAValidEntry(t *testing.T) {
	if err := digestEntry().Validate(); err != nil {
		t.Fatalf("digestEntry().Validate() = %v", err)
	}
}

func digestTargets() []ResolvedScaleTarget {
	return []ResolvedScaleTarget{{
		Operation: ScaleOperationRestart, ComponentRef: "nfd",
		Namespace: "node-feature-discovery", Kind: ScaleTargetDeployment, Name: "nfd-master",
	}}
}

// TestScaleDefinitionDigestIsStable is the load-bearing property: the digest
// identifies a definition across processes and is signed as such, so it must
// not move when Go randomizes map iteration. Repeating the digest in one
// process exercises a fresh map walk each time.
func TestScaleDefinitionDigestIsStable(t *testing.T) {
	def := NewScaleDefinition(digestEntry(), "qps: 20\n", digestTargets())
	want := digestOf(t, def)
	for i := range 32 {
		// Rebuild the maps so the digest is computed over freshly allocated
		// maps, whose iteration order differs from the originals'.
		fresh := NewScaleDefinition(digestEntry(), "qps: 20\n", digestTargets())
		if got := digestOf(t, fresh); got != want {
			t.Fatalf("digest changed on run %d: %s != %s", i, got, want)
		}
	}
}

func TestScaleDefinitionDigestCoversEveryInput(t *testing.T) {
	base := NewScaleDefinition(digestEntry(), "qps: 20\n", digestTargets())
	want := digestOf(t, base)

	tests := []struct {
		name   string
		mutate func(*ScaleDefinition)
	}{
		{"operation", func(d *ScaleDefinition) { d.Entry.DisruptiveActions[0].Operation = "drain" }},
		{"declared target", func(d *ScaleDefinition) {
			d.Entry.DisruptiveActions[0].Target = "component:nfd/Deployment/nfd-worker"
		}},
		{"resolved target namespace", func(d *ScaleDefinition) { d.Targets[0].Namespace = "elsewhere" }},
		{"resolved target name", func(d *ScaleDefinition) { d.Targets[0].Name = "nfd-worker" }},
		{"pass condition threshold", func(d *ScaleDefinition) { d.Entry.PassConditions[0].Value = "<= 1" }},
		{"pass condition field", func(d *ScaleDefinition) { d.Entry.PassConditions[0].Field = "restarts" }},
		{"observation kind", func(d *ScaleDefinition) { d.Entry.Observations[0].Kind = ScaleObservationReadyTransition }},
		{"observation pod selector", func(d *ScaleDefinition) { d.Entry.Observations[0].PodSelector["app"] = "nfd-worker" }},
		{"observation measurement", func(d *ScaleDefinition) { d.Entry.Observations[1].Measurement = "nodes" }},
		{"inlined runner config content", func(d *ScaleDefinition) { d.RunnerConfig = "qps: 21\n" }},
		{"inline runner config value", func(d *ScaleDefinition) { d.Entry.Runner.Config["a"] = 9 }},
		{"load", func(d *ScaleDefinition) { d.Entry.Load["qps"] = 21 }},
		{"workload component", func(d *ScaleDefinition) { d.Entry.Workload.Components[0] = "gpu-operator" }},
		{"workload config value", func(d *ScaleDefinition) { d.Entry.Workload.Config["replicas"] = 4 }},
		{"prerequisite", func(d *ScaleDefinition) { d.Entry.Prerequisites[1].APIGroup = "other.k8s-sigs.io" }},
		{"measurement unit", func(d *ScaleDefinition) { d.Entry.Measurements[1].Unit = "s" }},
		// The referenced path, not its content: the content travels in
		// RunnerConfig, and the path is a field of the entry.
		{"runner configRef path", func(d *ScaleDefinition) { d.Entry.Runner.ConfigRef = "scale/kube-burner.yaml" }},
		{"timeout", func(d *ScaleDefinition) { d.Entry.Timeout *= 2 }},
		{"name", func(d *ScaleDefinition) { d.Entry.Name = "other" }},
		{"description", func(d *ScaleDefinition) { d.Entry.Description = "changed" }},
		{"runner type", func(d *ScaleDefinition) { d.Entry.Runner.Type = "other-runner" }},
		{"definition version", func(d *ScaleDefinition) { d.Version = ScaleDefinitionVersion + 1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewScaleDefinition(digestEntry(), "qps: 20\n", digestTargets())
			tt.mutate(&d)
			if got := digestOf(t, d); got == want {
				t.Errorf("digest unchanged after editing the %s", tt.name)
			}
		})
	}
}

// TestScaleDefinitionDigestIgnoresMapSpelling pins the one difference that
// must NOT change the digest: the order keys were written in. Two scenarios
// that read the same bytes have the same identity.
func TestScaleDefinitionDigestIgnoresMapSpelling(t *testing.T) {
	a := digestEntry()
	b := digestEntry()
	b.Runner.Config = map[string]any{"c": map[string]any{"e": 4, "d": 3}, "b": 2, "a": 1}
	if got, want := digestOf(t, NewScaleDefinition(b, "qps: 20\n", digestTargets())),
		digestOf(t, NewScaleDefinition(a, "qps: 20\n", digestTargets())); got != want {
		t.Errorf("digest %s != %s: key order must not change identity", got, want)
	}
}

func TestNewScaleDefinitionStampsVersion(t *testing.T) {
	if got := NewScaleDefinition(validScaleEntry(), "", nil).Version; got != ScaleDefinitionVersion {
		t.Errorf("Version = %d, want %d", got, ScaleDefinitionVersion)
	}
}

func TestScaleDefinitionBytesIsWhatTheDigestHashes(t *testing.T) {
	def := NewScaleDefinition(digestEntry(), "qps: 20\n", digestTargets())
	raw, err := ScaleDefinitionBytes(def)
	if err != nil {
		t.Fatalf("ScaleDefinitionBytes() = %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("ScaleDefinitionBytes() returned nothing")
	}
	// A caller bounding transported bytes measures these; a second call must
	// give the same ones.
	again, err := ScaleDefinitionBytes(NewScaleDefinition(digestEntry(), "qps: 20\n", digestTargets()))
	if err != nil {
		t.Fatalf("ScaleDefinitionBytes() = %v", err)
	}
	if string(raw) != string(again) {
		t.Errorf("serialization is not byte-stable:\n%s\n---\n%s", raw, again)
	}
}

// TestNewScaleDefinitionClonesTheEntry pins that a definition cannot drift
// from the digest taken over it. The entry's free-form maps are shared with
// the loaded catalog, so a definition holding the caller's entry would
// describe whatever that entry became, while the digest beside it still
// described what it was.
func TestNewScaleDefinitionClonesTheEntry(t *testing.T) {
	entry := digestEntry()
	targets := digestTargets()
	def := NewScaleDefinition(entry, "qps: 20\n", targets)
	before := digestOf(t, def)

	entry.Load["qps"] = 21
	entry.Observations[0].PodSelector["app"] = "nfd-worker"
	targets[0].Namespace = "kube-system"

	if got := digestOf(t, def); got != before {
		t.Errorf("digest changed to %q after mutating the caller's entry, want %q", got, before)
	}
	if got := def.Entry.Load["qps"]; got != 20 {
		t.Errorf("definition load qps = %v, want 20: the definition aliases the caller's entry", got)
	}
	if got := def.Targets[0].Namespace; got == "kube-system" {
		t.Error("definition target namespace followed the caller's slice: the targets are hashed too")
	}
}
