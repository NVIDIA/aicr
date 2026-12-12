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
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeAz answers the az calls the standing-cluster steps make from files in
// $STUB: state (provisioningState and powerState, one per line), ranges (the
// authorized IP ranges, one per line), and the flags update-noop (an update
// that changes nothing), update-fails and cluster-failed (provisioningState
// Failed). `aks wait --updated` returns only on Succeeded; `aks wait --custom`
// returns when its condition names the current provisioningState. Every call
// is appended to calls.
const fakeAz = `#!/bin/bash
echo "az $*" >>"${STUB}/calls"
provisioning=Succeeded
[[ -e "${STUB}/cluster-failed" ]] && provisioning=Failed
case "$*" in
  "aks show "*"--query [provisioningState, powerState.code] "*) cat "${STUB}/state" ;;
  "aks show "*"--query apiServerAccessProfile.authorizedIpRanges "*) cat "${STUB}/ranges" ;;
  "aks wait "*"--updated"*) [[ "${provisioning}" == Succeeded ]] || exit 1 ;;
  "aks wait "*"--custom "*"provisioningState=='${provisioning}'"*) ;;
  "aks wait "*) exit 1 ;;
  "aks update "*)
    [[ -e "${STUB}/update-fails" ]] && exit 1
    [[ -e "${STUB}/update-noop" ]] && exit 0
    while [[ $# -gt 0 && "$1" != --api-server-authorized-ip-ranges ]]; do shift; done
    tr ',' '\n' <<<"$2" >"${STUB}/ranges" ;;
  *) echo "unexpected az $*" >&2; exit 1 ;;
esac
`

// stepRun is one execution of a workflow run block against the fake az.
type stepRun struct {
	rc        int
	out       string
	calls     []string
	githubEnv string
	ranges    string
}

// runStandingStep runs a step's run block under bash with az, curl and sleep
// stubbed. ranges seeds the allowlist; runnerIP is what curl reports.
func runStandingStep(t *testing.T, script, state, ranges, runnerIP string, env map[string]string, flags ...string) stepRun {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available on PATH")
	}
	stub := t.TempDir()
	bin := filepath.Join(stub, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(bin, "az"):      fakeAz,
		filepath.Join(bin, "curl"):    "#!/bin/bash\nprintf '%s\\n' \"${RUNNER_IP_STUB}\"\n",
		filepath.Join(bin, "sleep"):   "#!/bin/bash\n",
		filepath.Join(stub, "state"):  state,
		filepath.Join(stub, "ranges"): ranges,
		filepath.Join(stub, "env"):    "",
		filepath.Join(stub, "calls"):  "",
	}
	for _, f := range flags {
		files[filepath.Join(stub, f)] = ""
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB="+stub,
		"RUNNER_IP_STUB="+runnerIP,
		"GITHUB_ENV="+filepath.Join(stub, "env"),
		"STANDING_CLUSTER="+standingCluster,
	)
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	run := stepRun{out: string(out)}
	if err != nil {
		exitErr, ok := stderrors.AsType[*exec.ExitError](err)
		if !ok {
			t.Fatalf("run step: %v", err)
		}
		run.rc = exitErr.ExitCode()
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(stub, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	run.calls = strings.Split(strings.TrimSpace(read("calls")), "\n")
	run.githubEnv = read("env")
	run.ranges = strings.TrimSpace(read("ranges"))
	return run
}

func (r stepRun) updates() []string {
	var updates []string
	for _, c := range r.calls {
		if strings.HasPrefix(c, "az aks update ") {
			updates = append(updates, c)
		}
	}
	return updates
}

func TestStandingAttachAuthorizesRunner(t *testing.T) {
	_, steps := azureJobSteps(t)
	script := uniqueStepNamed(t, steps, "Attach standing cluster").Run
	const ready = "Succeeded\nRunning\n"
	const operators = "10.0.0.0/8\n198.51.100.7/32\n"

	tests := []struct {
		name, state, ranges, ip string
		flags                   []string
		wantRC                  int
		wantRanges              string
		wantOut                 string
		wantAdded               bool
		wantUpdates             int
		// wantCIDR is the RUNNER_CIDR the always() removal step reads; empty
		// means attach must not export one.
		wantCIDR string
	}{
		{
			name: "appends the runner to the operator ranges", state: ready, ranges: operators, ip: "203.0.113.9",
			wantRanges: "10.0.0.0/8\n198.51.100.7/32\n203.0.113.9/32", wantAdded: true, wantUpdates: 1,
			wantCIDR: "203.0.113.9/32",
		},
		{
			// The always() removal keys on RUNNER_CIDR_ADDED, so it must be
			// recorded even when the update fails part-way.
			name: "records the runner before an update that fails", state: ready, ranges: operators, ip: "203.0.113.9",
			flags:  []string{"update-fails"},
			wantRC: 1, wantRanges: strings.TrimSpace(operators), wantAdded: true, wantUpdates: 1,
			wantCIDR: "203.0.113.9/32",
		},
		{
			name: "names an in-progress AKS operation as transient", state: "Upgrading\nRunning\n", ranges: operators, ip: "203.0.113.9",
			wantRC: 1, wantRanges: strings.TrimSpace(operators), wantOut: "rerun once it finishes",
		},
		{
			name: "refuses an unrestricted API server", state: ready, ranges: "", ip: "203.0.113.9",
			wantRC: 1, wantOut: "no authorized IP ranges",
		},
		{
			name: "refuses a cluster that is not ready", state: "Updating\nRunning\n", ranges: operators, ip: "203.0.113.9",
			wantRC: 1, wantRanges: strings.TrimSpace(operators), wantOut: "is not ready",
		},
		{
			name: "refuses a stopped cluster", state: "Succeeded\nStopped\n", ranges: operators, ip: "203.0.113.9",
			wantRC: 1, wantRanges: strings.TrimSpace(operators), wantOut: "is not ready",
		},
		{
			name: "refuses an address that is not IPv4", state: ready, ranges: operators, ip: "<html>",
			wantRC: 1, wantRanges: strings.TrimSpace(operators), wantOut: "public IPv4",
		},
		{
			name: "leaves an already authorized runner alone", state: ready, ranges: operators, ip: "198.51.100.7",
			wantRanges: strings.TrimSpace(operators), wantOut: "already authorized",
			wantCIDR: "198.51.100.7/32",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := runStandingStep(t, script, tt.state, tt.ranges, tt.ip, nil, tt.flags...)
			if run.rc != tt.wantRC {
				t.Fatalf("rc = %d, want %d; output:\n%s", run.rc, tt.wantRC, run.out)
			}
			if tt.wantOut != "" && !strings.Contains(run.out, tt.wantOut) {
				t.Errorf("output lacks %q:\n%s", tt.wantOut, run.out)
			}
			if run.ranges != tt.wantRanges {
				t.Errorf("ranges after attach = %q, want %q", run.ranges, tt.wantRanges)
			}
			if got := len(run.updates()); got != tt.wantUpdates {
				t.Errorf("updates = %d, want %d: %q", got, tt.wantUpdates, run.updates())
			}
			added := strings.Contains(run.githubEnv, "RUNNER_CIDR_ADDED=true")
			if added != tt.wantAdded {
				t.Errorf("RUNNER_CIDR_ADDED recorded = %v, want %v; GITHUB_ENV:\n%s", added, tt.wantAdded, run.githubEnv)
			}
			var cidrs []string
			for _, line := range strings.Split(run.githubEnv, "\n") {
				if v, ok := strings.CutPrefix(line, "RUNNER_CIDR="); ok {
					cidrs = append(cidrs, v)
				}
			}
			switch {
			case tt.wantCIDR == "" && len(cidrs) != 0:
				t.Errorf("RUNNER_CIDR exported as %q, want none", cidrs)
			case tt.wantCIDR != "" && (len(cidrs) != 1 || cidrs[0] != tt.wantCIDR):
				t.Errorf("RUNNER_CIDR exported as %q, want exactly %q", cidrs, tt.wantCIDR)
			}
		})
	}
}

func TestStandingCleanupWithdrawsRunner(t *testing.T) {
	_, steps := azureJobSteps(t)
	script := uniqueStepNamed(t, steps, "Remove runner from standing cluster allowlist").Run
	const runner = "203.0.113.9/32"
	env := map[string]string{"RUNNER_CIDR": runner}

	tests := []struct {
		name, ranges string
		flags        []string
		wantRC       int
		wantRanges   string
		wantOut      string
		wantUpdates  int
	}{
		{
			name: "removes only the runner", ranges: "10.0.0.0/8\n" + runner + "\n198.51.100.7/32\n",
			wantRanges: "10.0.0.0/8\n198.51.100.7/32", wantOut: "removed runner", wantUpdates: 1,
		},
		{
			name: "refuses to leave the list empty", ranges: runner + "\n",
			wantRC: 1, wantRanges: runner, wantOut: "no authorized IP ranges",
		},
		{
			name: "does nothing when the runner is absent", ranges: "10.0.0.0/8\n",
			wantRanges: "10.0.0.0/8", wantOut: "nothing to remove",
		},
		{
			name: "fails when the removal does not take", ranges: "10.0.0.0/8\n" + runner + "\n",
			flags:  []string{"update-noop"},
			wantRC: 1, wantRanges: "10.0.0.0/8\n" + runner, wantOut: "after 3 attempts", wantUpdates: 3,
		},
		{
			name: "fails when every update fails", ranges: "10.0.0.0/8\n" + runner + "\n",
			flags:  []string{"update-fails"},
			wantRC: 1, wantRanges: "10.0.0.0/8\n" + runner, wantOut: "after 3 attempts", wantUpdates: 3,
		},
		{
			name: "removes the runner from a cluster a failed update left Failed", ranges: "10.0.0.0/8\n" + runner + "\n",
			flags:      []string{"cluster-failed"},
			wantRanges: "10.0.0.0/8", wantOut: "removed runner", wantUpdates: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			run := runStandingStep(t, script, "", tt.ranges, "", env, tt.flags...)
			if run.rc != tt.wantRC {
				t.Fatalf("rc = %d, want %d; output:\n%s", run.rc, tt.wantRC, run.out)
			}
			if !strings.Contains(run.out, tt.wantOut) {
				t.Errorf("output lacks %q:\n%s", tt.wantOut, run.out)
			}
			if run.ranges != tt.wantRanges {
				t.Errorf("ranges after cleanup = %q, want %q", run.ranges, tt.wantRanges)
			}
			if got := len(run.updates()); got != tt.wantUpdates {
				t.Errorf("updates = %d, want %d: %q", got, tt.wantUpdates, run.updates())
			}
			// Every read of the list waits out an update a canceled Attach left running.
			for i, c := range run.calls {
				if !strings.Contains(c, "--query apiServerAccessProfile.authorizedIpRanges") {
					continue
				}
				if i == 0 || !strings.HasPrefix(run.calls[i-1], "az aks wait ") && !strings.HasPrefix(run.calls[i-1], "az aks update ") {
					t.Errorf("call %d reads the allowlist without waiting first: %q", i, run.calls)
				}
			}
		})
	}
}
