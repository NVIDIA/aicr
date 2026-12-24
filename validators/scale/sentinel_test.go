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
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
)

// A whole run emits exactly one scale sentinel line, and what it carries is
// the pod's own observation: the conditions it evaluated, the actions it
// issued, the load it sampled and the cleanup state it could see. The fields
// the orchestrator owns — the digest, the runner identity, the
// interpretation version and the execution state — are not the pod's to set,
// and must be absent from the line it writes.
func TestRunEmitsOneScaleSentinelLine(t *testing.T) {
	entry := baseEntry()
	entry.Observations = []v1.ScaleObservation{
		{Name: "pods", Kind: v1.ScaleObservationPodLifecycle, ComponentRef: "gpu-operator"},
	}
	entry.PassConditions = []v1.ScaleCondition{
		{Observation: "pods", Field: "restarts", Value: "== 0"},
	}
	refs := []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}
	run := newTestRun(t, entry, refs, readyNode("node-a"))
	withFakeGenerator(t, func(context.Context, string, string, []string) error { return nil })

	line := captureStdout(t, func() {
		t.Setenv(scenarioEnv, testScenario)
		restore := loadScenario
		t.Cleanup(func() { loadScenario = restore })
		loadScenario = func(*validators.Context, string) (v1.ScaleDefinition, error) {
			return run.def, nil
		}
		if err := runKubeBurner(run.ctx); err != nil {
			t.Logf("the scenario did not pass: %v", err)
		}
	})

	payloads := scaleLines(line)
	if len(payloads) != 1 {
		t.Fatalf("got %d scale sentinel lines, want 1:\n%s", len(payloads), line)
	}
	var got ctrf.ScaleResult
	if err := json.Unmarshal([]byte(payloads[0]), &got); err != nil {
		t.Fatalf("the sentinel payload is not a ScaleResult: %v\n%s", err, payloads[0])
	}
	if got.DefinitionDigest != "" || got.Execution != "" || got.InterpretationVersion != 0 ||
		got.Runner.Type != "" {

		t.Errorf("the pod stamped an orchestrator-owned field: %+v", got)
	}
	if len(got.Conditions) != 1 || got.Conditions[0].Observation != "pods" {
		t.Errorf("conditions = %+v, want one per declared condition", got.Conditions)
	}
	if got.Cleanup == "" {
		t.Error("the record carries no cleanup state")
	}
	if len(got.ObservedLoad) == 0 {
		t.Error("the record carries no observed load")
	}
}

// A scenario whose prerequisite does not hold emits its record and skips. The
// record says nothing was created, which is what makes the skip readable.
func TestRunEmitsARecordWhenItSkips(t *testing.T) {
	entry := baseEntry()
	entry.Prerequisites = []v1.ScalePrerequisite{
		{Kind: v1.ScalePrerequisiteComponentReady, ComponentRef: "gpu-operator"},
	}
	entry.Observations = []v1.ScaleObservation{
		{Name: "pods", Kind: v1.ScaleObservationPodLifecycle, ComponentRef: "gpu-operator"},
	}
	entry.PassConditions = []v1.ScaleCondition{
		{Observation: "pods", Field: "restarts", Value: "== 0"},
	}
	refs := []recipe.ComponentRef{{Name: "gpu-operator", Namespace: "gpu-operator"}}
	run := newTestRun(t, entry, refs)

	var err error
	out := captureStdout(t, func() {
		t.Setenv(scenarioEnv, testScenario)
		restore := loadScenario
		t.Cleanup(func() { loadScenario = restore })
		loadScenario = func(*validators.Context, string) (v1.ScaleDefinition, error) {
			return run.def, nil
		}
		err = runKubeBurner(run.ctx)
	})

	if !validators.IsSkip(err) {
		t.Fatalf("error = %v, want a skip", err)
	}
	if !strings.Contains(err.Error(), "scale-prerequisite-unmet") {
		t.Errorf("the skip reason is %q, want the closed-set reason", err.Error())
	}
	payloads := scaleLines(out)
	if len(payloads) != 1 {
		t.Fatalf("got %d scale sentinel lines, want 1:\n%s", len(payloads), out)
	}
	var got ctrf.ScaleResult
	if err := json.Unmarshal([]byte(payloads[0]), &got); err != nil {
		t.Fatalf("the sentinel payload is not a ScaleResult: %v", err)
	}
	if got.Cleanup != ctrf.ScaleCleanupClean {
		t.Errorf("cleanup = %q, want %q: a skipped scenario created nothing", got.Cleanup, ctrf.ScaleCleanupClean)
	}
	if _, nsErr := run.ctx.Clientset.CoreV1().Namespaces().Get(
		run.ctx.Ctx, run.namespace, metav1.GetOptions{}); nsErr == nil {
		t.Error("a skipped scenario created its load namespace")
	}
}

// scaleLines returns the JSON payload of every scale sentinel line in out.
func scaleLines(out string) []string {
	var payloads []string
	for _, line := range strings.Split(out, "\n") {
		rest, found := strings.CutPrefix(line, ctrf.ScaleLinePrefix)
		if !found {
			continue
		}
		// The nonce precedes the payload; an unstamped process writes none.
		if idx := strings.Index(rest, "{"); idx > 0 {
			rest = rest[idx:]
		}
		payloads = append(payloads, rest)
	}
	return payloads
}

// captureStdout runs fn with os.Stdout redirected and returns what it wrote.
// The sentinel writers resolve os.Stdout at write time, so this sees them.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatalf("setup: %v", err)
	}
	original := os.Stdout
	os.Stdout = write
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(read)
		done <- string(data)
	}()
	fn()
	os.Stdout = original
	if err := write.Close(); err != nil {
		t.Fatalf("closing the capture pipe: %v", err)
	}
	out := <-done
	if err := read.Close(); err != nil {
		t.Fatalf("closing the capture pipe: %v", err)
	}
	return out
}
