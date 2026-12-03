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

package chainsaw

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/recipe"
)

// TestSnapshotHealthCheckClusterStates drives the shipped snapshot health check
// through the in-process executor against synthetic cluster states, modeled on
// TestLWSHealthCheckClusterStates.
//
// Each failing case differs from a passing state in one field and pins
// wantOutput to the expression or object that must report it, and
// wantResource to the workload that failed, so a case cannot keep passing
// because a different assertion caught the state. The executor joins a
// resource's failed expressions in no fixed order and names the resource only
// before the first, so the two are matched separately.
func TestSnapshotHealthCheckClusterStates(t *testing.T) {
	t.Parallel()

	const (
		namespace  = "snapshot"
		deployment = "snapshot-operator"
		daemonSet  = "snapshot-agent"
		// The executor names the resource before its failed expressions.
		operatorRes = "Deployment " + namespace + "/" + deployment + ": "
		agentRes    = "DaemonSet " + namespace + "/" + daemonSet + ": "
	)
	crds := []string{
		"podsnapshots.nvidia.com",
		"podsnapshotcontents.nvidia.com",
		"snapshotjobs.nvidia.com",
	}

	provider := recipe.NewEmbeddedDataProvider(recipe.GetEmbeddedFS(), "")
	data, err := provider.ReadFile(context.Background(), "checks/snapshot/health-check.yaml")
	if err != nil {
		t.Fatalf("read health check: %v", err)
	}

	// The status fields the check reads are all omitempty, so a missing map
	// key models a field the API server left out.
	type workload struct {
		omit       bool
		generation int64
		replicas   int64 // Deployment spec.replicas; unused for the DaemonSet
		status     map[string]any
	}
	operator := func(status map[string]any) workload {
		return workload{generation: 2, replicas: 1, status: status}
	}
	agent := func(status map[string]any) workload {
		return workload{generation: 2, status: status}
	}
	convergedOperator := map[string]any{
		"replicas": int64(1), "availableReplicas": int64(1),
		"updatedReplicas": int64(1), "observedGeneration": int64(2),
	}
	// Two GPU nodes, both running the current agent.
	convergedAgent := map[string]any{
		"observedGeneration": int64(2), "desiredNumberScheduled": int64(2),
		"numberReady": int64(2), "updatedNumberScheduled": int64(2),
	}
	with := func(base map[string]any, field string, value any) map[string]any {
		out := make(map[string]any, len(base)+1)
		for k, v := range base {
			out[k] = v
		}
		if value == nil {
			delete(out, field)
		} else {
			out[field] = value
		}
		return out
	}

	pod := func(name, phase string, containers, initContainers []any) map[string]any {
		st := map[string]any{"phase": phase}
		if containers != nil {
			st["containerStatuses"] = containers
		}
		if initContainers != nil {
			st["initContainerStatuses"] = initContainers
		}
		return map[string]any{
			"apiVersion": "v1", "kind": "Pod",
			"metadata": map[string]any{"name": name, "namespace": namespace},
			"status":   st,
		}
	}
	running := map[string]any{"name": "agent", "state": map[string]any{"running": map[string]any{}}}
	waiting := func(reason string) map[string]any {
		return map[string]any{"name": "agent", "state": map[string]any{"waiting": map[string]any{"reason": reason}}}
	}
	healthyPods := []map[string]any{
		pod("snapshot-operator-a", "Running", []any{running}, nil),
		pod("snapshot-agent-a", "Running", []any{running}, nil),
	}

	type state struct {
		name              string
		omitCRD           string
		notEstablishedCRD string
		operator          workload
		agent             workload
		pods              []map[string]any
		wantPass          bool
		wantOutput        string
		wantResource      string
	}
	healthy := func(name string) state {
		return state{
			name:     name,
			operator: operator(convergedOperator),
			agent:    agent(convergedAgent),
			pods:     healthyPods,
		}
	}
	tests := []state{
		func() state { s := healthy("converged install passes"); s.wantPass = true; return s }(),
		{
			// A node selector that matches no node, or a cluster with no GPU
			// node: the DaemonSet controller reports zero everywhere and
			// omits those fields.
			name:         "agent scheduled on no node fails",
			operator:     operator(convergedOperator),
			agent:        agent(map[string]any{"observedGeneration": int64(2)}),
			pods:         healthyPods[:1],
			wantOutput:   "(status.desiredNumberScheduled || `0`) > `0`",
			wantResource: agentRes,
		},
		{
			// The empty-namespace case: with no pods, the pod steps pass
			// vacuously, so only the named Deployment assert can fail it.
			name:       "missing operator Deployment fails",
			operator:   workload{omit: true},
			agent:      agent(convergedAgent),
			wantOutput: "apps/v1/Deployment/" + namespace + "/" + deployment,
		},
		{
			name:         "operator scaled to zero fails",
			operator:     workload{generation: 2, replicas: 0, status: map[string]any{"observedGeneration": int64(2)}},
			agent:        agent(convergedAgent),
			pods:         healthyPods[1:],
			wantOutput:   "(spec.replicas || `0`) > `0`",
			wantResource: operatorRes,
		},
		{
			// A rollout held by maxUnavailable=0: the old pod is still the
			// available one and its unready replacement already counts as
			// updated. Only status.replicas shows the second pod.
			name:         "old operator pod still counted mid-rollout fails",
			operator:     operator(with(convergedOperator, "replicas", int64(2))),
			agent:        agent(convergedAgent),
			pods:         append(slices.Clone(healthyPods), pod("snapshot-operator-b", "Running", []any{running}, nil)),
			wantOutput:   "(status.replicas || `0`) == spec.replicas",
			wantResource: operatorRes,
		},
		{
			name:         "no available operator replica fails",
			operator:     operator(with(convergedOperator, "availableReplicas", int64(0))),
			agent:        agent(convergedAgent),
			pods:         healthyPods,
			wantOutput:   "(status.availableReplicas || `0`) == spec.replicas",
			wantResource: operatorRes,
		},
		{
			name:         "no updated operator replica fails",
			operator:     operator(with(convergedOperator, "updatedReplicas", int64(0))),
			agent:        agent(convergedAgent),
			pods:         healthyPods,
			wantOutput:   "(status.updatedReplicas || `0`) == spec.replicas",
			wantResource: operatorRes,
		},
		{
			name:         "stale operator observedGeneration fails",
			operator:     workload{generation: 3, replicas: 1, status: convergedOperator},
			agent:        agent(convergedAgent),
			pods:         healthyPods,
			wantOutput:   "(status.observedGeneration || `0`) == metadata.generation",
			wantResource: operatorRes,
		},
		{
			name:       "missing agent DaemonSet fails",
			operator:   operator(convergedOperator),
			agent:      workload{omit: true},
			pods:       healthyPods[:1],
			wantOutput: "apps/v1/DaemonSet/" + namespace + "/" + daemonSet,
		},
		{
			// Before the controller writes status, every count is absent and
			// the readiness comparisons hold for 0 == 0.
			name:         "agent status not yet written fails",
			operator:     operator(convergedOperator),
			agent:        agent(map[string]any{}),
			pods:         healthyPods,
			wantOutput:   "(status.observedGeneration || `0`) == metadata.generation",
			wantResource: agentRes,
		},
		{
			name:         "stale agent observedGeneration fails",
			operator:     operator(convergedOperator),
			agent:        workload{generation: 3, status: convergedAgent},
			pods:         healthyPods,
			wantOutput:   "(status.observedGeneration || `0`) == metadata.generation",
			wantResource: agentRes,
		},
		{
			name:         "agent not ready on every GPU node fails",
			operator:     operator(convergedOperator),
			agent:        agent(with(convergedAgent, "numberReady", int64(1))),
			pods:         healthyPods,
			wantOutput:   "(status.desiredNumberScheduled || `0`) == (status.numberReady || `0`)",
			wantResource: agentRes,
		},
		{
			name:         "agent not updated on every GPU node fails",
			operator:     operator(convergedOperator),
			agent:        agent(with(convergedAgent, "updatedNumberScheduled", int64(1))),
			pods:         healthyPods,
			wantOutput:   "(status.updatedNumberScheduled || `0`) >= (status.desiredNumberScheduled || `0`)",
			wantResource: agentRes,
		},
		{
			name:         "agent unavailable on a node fails",
			operator:     operator(convergedOperator),
			agent:        agent(with(convergedAgent, "numberUnavailable", int64(1))),
			pods:         healthyPods,
			wantOutput:   "(status.numberUnavailable || `0`) == `0`",
			wantResource: agentRes,
		},
	}
	// Two cases per CRD (missing, not Established), and one per pod phase and
	// per waiting reason the check names, for containers and for init
	// containers, so deleting any one of them from the check fails a test.
	phases := []string{"Pending", "Failed", "Unknown"}
	reasons := []string{"CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError"}
	more := make([]state, 0, 2*len(crds)+len(phases)+2*len(reasons))
	for _, crd := range crds {
		missing := healthy("missing CRD " + crd + " fails")
		missing.omitCRD = crd
		missing.wantOutput = crd
		notEstablished := healthy("CRD " + crd + " not Established fails")
		notEstablished.notEstablishedCRD = crd
		notEstablished.wantOutput = crd
		more = append(more, missing, notEstablished)
	}
	for _, phase := range phases {
		name := "phase-" + strings.ToLower(phase)
		s := healthy(phase + " pod fails")
		s.pods = append(slices.Clone(healthyPods), pod(name, phase, nil, nil))
		s.wantOutput = name
		more = append(more, s)
	}
	for _, reason := range reasons {
		container := "container-" + strings.ToLower(reason)
		initContainer := "init-" + strings.ToLower(reason)
		c := healthy("container waiting with " + reason + " fails")
		c.pods = append(slices.Clone(healthyPods), pod(container, "Running", []any{running, waiting(reason)}, nil))
		c.wantOutput = container
		i := healthy("init container waiting with " + reason + " fails")
		i.pods = append(slices.Clone(healthyPods), pod(initContainer, "Running", []any{running}, []any{waiting(reason)}))
		i.wantOutput = initContainer
		more = append(more, c, i)
	}

	for _, tt := range slices.Concat(tests, more) {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			fetcher := newFakeFetcher()
			for _, crd := range crds {
				if crd == tt.omitCRD {
					continue
				}
				established := "True"
				if crd == tt.notEstablishedCRD {
					established = "False"
				}
				fetcher.addGet("apiextensions.k8s.io/v1", "CustomResourceDefinition", "", crd, map[string]any{
					"apiVersion": "apiextensions.k8s.io/v1", "kind": "CustomResourceDefinition",
					"metadata": map[string]any{"name": crd},
					"status": map[string]any{"conditions": []any{
						map[string]any{"type": "Established", "status": established},
					}},
				})
			}
			if !tt.operator.omit {
				fetcher.addGet("apps/v1", "Deployment", namespace, deployment, map[string]any{
					"apiVersion": "apps/v1", "kind": "Deployment",
					"metadata": map[string]any{"name": deployment, "namespace": namespace, "generation": tt.operator.generation},
					"spec":     map[string]any{"replicas": tt.operator.replicas},
					"status":   tt.operator.status,
				})
			}
			if !tt.agent.omit {
				fetcher.addGet("apps/v1", "DaemonSet", namespace, daemonSet, map[string]any{
					"apiVersion": "apps/v1", "kind": "DaemonSet",
					"metadata": map[string]any{"name": daemonSet, "namespace": namespace, "generation": tt.agent.generation},
					"status":   tt.agent.status,
				})
			}
			fetcher.addList("v1", "Pod", namespace, tt.pods)

			result := runChainsawTestInProcess(context.Background(), "snapshot", string(data), 2*time.Second, fetcher)
			if result.Passed != tt.wantPass {
				t.Fatalf("passed = %v, want %v (output: %s)", result.Passed, tt.wantPass, result.Output)
			}
			for _, want := range []string{tt.wantOutput, tt.wantResource} {
				if want != "" && !strings.Contains(result.Output, want) {
					t.Fatalf("output = %q, want it to name %q: the wrong assertion caught this state",
						result.Output, want)
				}
			}
		})
	}
}
