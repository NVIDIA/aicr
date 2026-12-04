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

package uat

import (
	"regexp"
	"strings"
	"testing"
)

const (
	azureWorkflow   = "uat-azure.yaml"
	azureJob        = "uat-azure"
	standingCluster = "aicr-h100-standing"
)

// azureJobSteps returns the uat-azure job's env and steps.
func azureJobSteps(t *testing.T) (map[string]string, []workflowStep) {
	t.Helper()
	workflow := decodeWorkflow(t, azureWorkflow)
	job, ok := workflow.Jobs[azureJob]
	if !ok {
		t.Fatalf("%s: missing job %q", azureWorkflow, azureJob)
	}
	return job.Env, job.Steps
}

// The standing-cluster predicate is written twice, once to name the cluster
// and once to pick DEPLOYMENT_ID. If the two drift, a run could attach to the
// standing cluster while every guard keyed on STANDING_CLUSTER reads it as a
// throwaway one, or the reverse.
func TestStandingClusterPredicateMatchesDeploymentID(t *testing.T) {
	env, _ := azureJobSteps(t)
	standing := strings.TrimSpace(env["STANDING_CLUSTER"])
	deployment := strings.TrimSpace(env["DEPLOYMENT_ID"])

	selector := " && '" + standingCluster + "'"
	predicate, rest, ok := strings.Cut(strings.TrimPrefix(standing, "${{ "), selector)
	if !ok || strings.TrimSpace(rest) != "|| '' }}" {
		t.Fatalf("STANDING_CLUSTER = %q; want ${{ <predicate>%s || '' }}", standing, selector)
	}
	if want := "${{ " + predicate + selector + " ||"; !strings.HasPrefix(deployment, want) {
		t.Errorf("DEPLOYMENT_ID = %q; want it to start with %q", deployment, want)
	}
}

func TestStandingClusterGuardsProvisionAndTeardown(t *testing.T) {
	_, steps := azureJobSteps(t)
	for _, name := range []string{
		"Bringup Infra",
		"Re-authenticate to Azure for teardown",
		"Destroy Cluster",
	} {
		step := uniqueStepNamed(t, steps, name)
		if !strings.Contains(step.If, "env.STANDING_CLUSTER == ''") {
			t.Errorf("step %q must be skipped on the standing cluster; got if: %q", name, step.If)
		}
	}
	attach := uniqueStepNamed(t, steps, "Attach standing cluster")
	if attach.ID != "standing" || strings.TrimSpace(attach.If) != "env.STANDING_CLUSTER != ''" {
		t.Errorf("attach step: id %q, if %q; want id standing, if env.STANDING_CLUSTER != ''", attach.ID, attach.If)
	}
}

// Destroy refuses any DEPLOYMENT_ID that is not workflow-provisioned. That
// refusal is the last guard between a mis-set lifecycle and deleting the
// standing cluster, so its patterns must reject the standing name.
func TestDestroyIDGuardRejectsStandingCluster(t *testing.T) {
	_, steps := azureJobSteps(t)
	destroy := uniqueStepNamed(t, steps, "Destroy Cluster")
	matches := regexp.MustCompile(`=~ (\^\S+\$)`).FindAllStringSubmatch(destroy.Run, -1)
	if len(matches) == 0 {
		t.Fatalf("Destroy Cluster run has no DEPLOYMENT_ID shape guard")
	}
	accepts := func(id string) bool {
		for _, m := range matches {
			if regexp.MustCompile(m[1]).MatchString(id) {
				return true
			}
		}
		return false
	}
	tests := []struct {
		id   string
		want bool
	}{
		{standingCluster, false},
		{"aicr-uat", false},
		{"aicr-uat-12345", true},
		{"aicr-uat-day-azure-h100-1-12345", true},
	}
	for _, tt := range tests {
		if got := accepts(tt.id); got != tt.want {
			t.Errorf("Destroy guard accepts %q = %v, want %v", tt.id, got, tt.want)
		}
	}
}

func TestStandingResetRunsBeforePrepWithFreshCredentials(t *testing.T) {
	_, steps := azureJobSteps(t)
	index := func(match func(workflowStep) bool) int {
		for i, s := range steps {
			if match(s) {
				return i
			}
		}
		return -1
	}
	reset := index(func(s workflowStep) bool { return s.ID == "reset" })
	refresh := index(func(s workflowStep) bool { return strings.Contains(s.If, "steps.reset.outcome == 'success'") })
	prep := index(func(s workflowStep) bool { return s.ID == "prep" })
	if reset < 0 || refresh <= reset || prep <= refresh {
		t.Fatalf("step order reset=%d refresh=%d prep=%d; want reset, then a credential refresh gated on it, then prep", reset, refresh, prep)
	}
	if got := strings.TrimSpace(steps[reset].Run); got != "./tests/uat/azure/reset-standing" {
		t.Errorf("reset step runs %q", got)
	}
	if !strings.Contains(steps[reset].If, "steps.standing.outcome == 'success'") {
		t.Errorf("reset step must run only on an attached standing cluster; got if: %q", steps[reset].If)
	}
	if got := strings.TrimSpace(steps[refresh].Run); got != "./tests/uat/azure/relogin.sh" {
		t.Errorf("post-reset refresh runs %q; want ./tests/uat/azure/relogin.sh (ARM and AKS audiences)", got)
	}
}
