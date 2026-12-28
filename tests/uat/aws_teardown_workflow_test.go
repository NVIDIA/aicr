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
	"strings"
	"testing"
)

const (
	awsWorkflow = "uat-aws.yaml"
	awsJob      = "uat-aws"
)

// The in-run half of the #4609 fix: between destroy attempts, the AWS
// teardown deletes node groups left outside Terraform state, or attempts 2
// and 3 fail at DeleteCluster exactly as attempt 1 did. The sweep must run
// only when another attempt follows (after the final one nothing retries),
// before the backoff, and against this run's own cluster.
func TestAWSDestroyRetrySweepsOrphanNodeGroups(t *testing.T) {
	workflow := decodeWorkflow(t, awsWorkflow)
	job, ok := workflow.Jobs[awsJob]
	if !ok {
		t.Fatalf("%s: missing job %q", awsWorkflow, awsJob)
	}
	// Comments are stripped first, so a commented-out call does not count.
	lines, err := executableShellLines(uniqueStepNamed(t, job.Steps, "Destroy Cluster").Run)
	if err != nil {
		t.Fatalf("Destroy Cluster: %v", err)
	}
	run := strings.Join(lines, "\n")

	const (
		call      = `./.github/scripts/uat-aws-cleanup-nodegroups.sh "${DEPLOYMENT_ID}" || true`
		retryOpen = `if [ "${attempt}" -lt "${attempts}" ]; then`
		backoff   = "sleep 30"
	)
	if n := strings.Count(run, "uat-aws-cleanup-nodegroups.sh"); n != 1 {
		t.Fatalf("Destroy Cluster invokes uat-aws-cleanup-nodegroups.sh %d times; want exactly once", n)
	}
	if !strings.Contains(run, call) {
		t.Fatalf("Destroy Cluster must run %q (this run's own DEPLOYMENT_ID, best-effort)", call)
	}

	branch, ok := retryBranch(run, retryOpen)
	if !ok {
		t.Fatalf("Destroy Cluster has no %q branch with an else (the final-attempt arm)", retryOpen)
	}
	at := strings.Index(branch, call)
	if at < 0 {
		t.Fatalf("the node-group sweep must sit inside the %q branch, so it runs only before a retry", retryOpen)
	}
	if sleep := strings.Index(branch, backoff); sleep < 0 || at > sleep {
		t.Errorf("the node-group sweep must run before %q in the retry branch (sweep at %d, backoff at %d)", backoff, at, sleep)
	}
}

// retryBranch returns the lines of the if-branch opened by the line open,
// up to its else at the same indentation.
func retryBranch(run, open string) (string, bool) {
	lines := strings.Split(run, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != open {
			continue
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " "))]
		for j := i + 1; j < len(lines); j++ {
			if lines[j] == indent+"else" || lines[j] == indent+"fi" {
				return strings.Join(lines[i+1:j], "\n"), lines[j] == indent+"else"
			}
		}
		return "", false
	}
	return "", false
}
