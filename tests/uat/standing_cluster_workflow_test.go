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
	"os"
	"os/exec"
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

// topLevelConjuncts splits a workflow expression on the && operators outside
// parentheses and quoted strings. It returns nil when the expression has a
// top-level ||, since then no single conjunct is required.
func topLevelConjuncts(expr string) []string {
	var parts []string
	depth, start, quoted := 0, 0, false
	for i := 0; i < len(expr); i++ {
		switch c := expr[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && strings.HasPrefix(expr[i:], "||"):
			return nil
		case depth == 0 && strings.HasPrefix(expr[i:], "&&"):
			parts = append(parts, strings.TrimSpace(expr[start:i]))
			start = i + 2
			i++
		}
	}
	return append(parts, strings.TrimSpace(expr[start:]))
}

func hasConjunct(expr, want string) bool {
	for _, c := range topLevelConjuncts(expr) {
		if c == want {
			return true
		}
	}
	return false
}

func TestTopLevelConjuncts(t *testing.T) {
	tests := []struct {
		expr string
		want []string
	}{
		{"a && b", []string{"a", "b"}},
		{"a && (b || c)", []string{"a", "(b || c)"}},
		{"a || env.X == ''", nil},
		{"env.X == '&&' && b", []string{"env.X == '&&'", "b"}},
	}
	for _, tt := range tests {
		got := topLevelConjuncts(tt.expr)
		if strings.Join(got, "|") != strings.Join(tt.want, "|") || (got == nil) != (tt.want == nil) {
			t.Errorf("topLevelConjuncts(%q) = %q, want %q", tt.expr, got, tt.want)
		}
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
		if !hasConjunct(step.If, "env.STANDING_CLUSTER == ''") {
			t.Errorf("step %q must require env.STANDING_CLUSTER == '' as a top-level && term; got if: %q", name, step.If)
		}
	}
	// A failed or canceled run must still withdraw the runner's /32.
	for _, name := range []string{
		"Re-authenticate to Azure for standing cluster cleanup",
		"Remove runner from standing cluster allowlist",
	} {
		step := uniqueStepNamed(t, steps, name)
		terms := topLevelConjuncts(step.If)
		if len(terms) == 0 || terms[0] != "always()" || !hasConjunct(step.If, "env.RUNNER_CIDR_ADDED == 'true'") {
			t.Errorf("step %q: if must start with always() and require env.RUNNER_CIDR_ADDED == 'true'; got %q", name, step.If)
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
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available on PATH")
	}
	_, steps := azureJobSteps(t)
	run := uniqueStepNamed(t, steps, "Destroy Cluster").Run
	guard := regexp.MustCompile(`(?ms)^if \[\[ ! "\$\{DEPLOYMENT_ID\}" =~ .*?^fi$`).FindStringIndex(run)
	if guard == nil {
		t.Fatalf("Destroy Cluster run has no DEPLOYMENT_ID shape guard")
	}
	if actuator := strings.Index(run, "docker run"); actuator < 0 || guard[1] > actuator {
		t.Errorf("the DEPLOYMENT_ID guard must end before the first docker run (guard ends %d, docker run at %d)", guard[1], actuator)
	}
	block := run[guard[0]:guard[1]]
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
		cmd := exec.Command("bash", "-c", "set -euo pipefail\n"+block+"\necho guard-passed")
		cmd.Env = append(os.Environ(), "DEPLOYMENT_ID="+tt.id)
		out, err := cmd.CombinedOutput()
		passed := err == nil && strings.Contains(string(out), "guard-passed")
		if passed != tt.want {
			t.Errorf("Destroy guard lets %q through = %v, want %v (err %v):\n%s", tt.id, passed, tt.want, err, out)
		}
	}
}

// The predicate that sends a run to the standing cluster, and the disjunct
// that lets the connect steps run on it. Dropping the lifecycle or ref term
// sends other runs to the standing cluster; dropping the disjunct skips every
// phase and the nightly finishes green.
func TestStandingClusterPredicateAndConnectSteps(t *testing.T) {
	env, steps := azureJobSteps(t)
	const want = "${{ github.ref == 'refs/heads/main' && inputs.reservation == 'azure-h100' && inputs.lifecycle == 'nightly' && '" +
		standingCluster + "' || '' }}"
	if got := strings.Join(strings.Fields(env["STANDING_CLUSTER"]), " "); got != want {
		t.Errorf("STANDING_CLUSTER = %q, want %q", got, want)
	}
	const connect = "steps.infra.outcome == 'success' || steps.standing.outcome == 'success'"
	for _, name := range []string{
		"Refresh Azure credentials before cluster connect",
		"Grant run-scoped cluster admin",
		"Install kubelogin",
		"Connect to Cluster",
	} {
		if got := strings.TrimSpace(uniqueStepNamed(t, steps, name).If); got != connect {
			t.Errorf("step %q: if = %q, want %q", name, got, connect)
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
	// Prep must not run on the previous night's stack: the reset runs whenever
	// prep would on a standing cluster, and prep waits for it to succeed.
	const resetIf = "steps.standing.outcome == 'success' && steps.client.outcome == 'success' && inputs.skip_tests != true"
	if got := strings.TrimSpace(steps[reset].If); got != resetIf {
		t.Errorf("reset step: if = %q, want %q", got, resetIf)
	}
	const prepIf = "steps.client.outcome == 'success' && inputs.skip_tests != true && (env.STANDING_CLUSTER == '' || steps.reset.outcome == 'success')"
	if got := strings.TrimSpace(steps[prep].If); got != prepIf {
		t.Errorf("prep step: if = %q, want %q", got, prepIf)
	}
	if got := strings.TrimSpace(steps[refresh].Run); got != "./tests/uat/azure/relogin.sh" {
		t.Errorf("post-reset refresh runs %q; want ./tests/uat/azure/relogin.sh (ARM and AKS audiences)", got)
	}
}
