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

package job

import (
	"encoding/json"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/validator/catalog"
	v1 "aicr.run/pkg/validator/v1"
)

// planDeployer applies a Job through a fake cluster and returns what was
// applied.
func planDeployer(t *testing.T, cfg Config) *batchv1.Job {
	t.Helper()
	cs := fake.NewSimpleClientset()
	var applied *batchv1.Job
	cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		var j batchv1.Job
		if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &j); err != nil {
			t.Fatal(err)
		}
		applied = &j
		return true, &j, nil
	})
	cfg.Clientset = cs
	d := NewDeployer(cfg)
	if err := d.DeployJob(t.Context()); err != nil {
		t.Fatalf("DeployJob() = %v", err)
	}
	return applied
}

// Config.Plan replaces the catalog plan outright. It exists for the scale
// phase, whose Job mounts no snapshot and is not built from a catalog entry;
// a deployer that quietly kept building the catalog plan would deploy a Job
// waiting on a ConfigMap the run never wrote.
func TestDeployJobUsesTheConfiguredPlan(t *testing.T) {
	entry := catalog.ValidatorEntry{Name: "scenario", Phase: "scale", Image: "example.com/scale:v1"}
	called := 0
	applied := planDeployer(t, Config{
		Namespace: "aicr-validation",
		RunID:     "plan-run",
		Entry:     entry,
		Plan: func() (v1.JobPlan, error) {
			called++
			return v1.JobPlan{
				ValidatorName: entry.Name,
				Phase:         entry.Phase,
				JobName:       "aicr-scenario-plan",
				Namespace:     "aicr-validation",
				Image:         entry.Image,
				JobDeadline:   60,
			}, nil
		},
	})
	if called != 1 {
		t.Errorf("Config.Plan called %d times, want once", called)
	}
	if applied.Name != "aicr-scenario-plan" {
		t.Errorf("applied Job name = %q, want the configured plan's", applied.Name)
	}
	if len(applied.Spec.Template.Spec.Volumes) != 0 {
		t.Errorf("volumes = %+v, want the configured plan's (none)", applied.Spec.Template.Spec.Volumes)
	}
}

// The result nonce is stamped on whatever plan was used, not only on the
// catalog one: without it the orchestrator cannot tell a line the container
// wrote from one it relayed, which is what the scale record's execution state
// rests on.
func TestDeployJobStampsTheNonceOnAConfiguredPlan(t *testing.T) {
	applied := planDeployer(t, Config{
		Namespace: "aicr-validation",
		RunID:     "nonce-run",
		Entry:     catalog.ValidatorEntry{Name: "scenario", Phase: "scale", Image: "example.com/scale:v1"},
		Plan: func() (v1.JobPlan, error) {
			return v1.JobPlan{ValidatorName: "scenario", JobName: "aicr-scenario-nonce", JobDeadline: 60}, nil
		},
	})
	for _, e := range applied.Spec.Template.Spec.Containers[0].Env {
		if e.Name == v1.ResultNonceEnv && e.Value != "" {
			return
		}
	}
	t.Errorf("the applied Job carries no %s; env = %+v",
		v1.ResultNonceEnv, applied.Spec.Template.Spec.Containers[0].Env)
}

// A plan that cannot be built stops the deploy rather than falling back to
// the catalog plan, which would deploy a Job the caller did not describe.
func TestDeployJobPropagatesAPlanError(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("patch", "jobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		t.Error("a Job was applied although the plan failed")
		return true, nil, nil
	})
	d := NewDeployer(Config{
		Clientset: cs,
		Namespace: "aicr-validation",
		RunID:     "plan-error",
		Entry:     catalog.ValidatorEntry{Name: "scenario", Phase: "scale", Image: "example.com/scale:v1"},
		Plan: func() (v1.JobPlan, error) {
			return v1.JobPlan{}, errors.New(errors.ErrCodeInvalidRequest, "the scenario cannot be planned")
		},
	})
	errorstest.WantError(t, d.DeployJob(t.Context()), errors.ErrCodeInvalidRequest, "cannot be planned")
}
