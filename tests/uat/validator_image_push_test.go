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
	"strconv"
	"strings"
	"testing"
)

const validatorPushStep = "Build and push validator images"

// fakeDocker answers the validator image step's docker calls from $STUB:
// failures holds how many more pushes fail with GHCR's "unknown blob", and the
// flag build-fails makes `docker build` fail. A push is `docker push` or a
// `docker buildx build --push`. Every call is appended to calls.
const fakeDocker = `#!/bin/bash
echo "docker $*" >>"${STUB}/calls"
if [[ "$1" == build && -e "${STUB}/build-fails" ]]; then exit 1; fi
if [[ "$1" == push || " $* " == *" --push "* ]]; then
  left=$(cat "${STUB}/failures")
  if [[ "${left}" -gt 0 ]]; then
    echo "$((left - 1))" >"${STUB}/failures"
    echo "unknown blob" >&2
    exit 1
  fi
fi
`

// pushRun is one execution of the validator image step against fakeDocker.
type pushRun struct {
	rc    int
	out   string
	calls []string
}

func (r pushRun) count(match func(string) bool) int {
	n := 0
	for _, c := range r.calls {
		if match(c) {
			n++
		}
	}
	return n
}

func isPush(call string) bool {
	return strings.HasPrefix(call, "docker push ") || strings.Contains(call, " --push")
}

// runValidatorPushStep runs the step's run block under bash with docker, go
// and sleep stubbed, from a directory holding a stub
// ./tools/build-validator-binaries.
func runValidatorPushStep(t *testing.T, script string, failures int, flags ...string) pushRun {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available on PATH")
	}
	stub := t.TempDir()
	bin := filepath.Join(stub, "bin")
	work := filepath.Join(stub, "work")
	for _, dir := range []string{bin, filepath.Join(work, "tools")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(bin, "docker"):                             fakeDocker,
		filepath.Join(bin, "go"):                                 "#!/bin/bash\necho amd64\n",
		filepath.Join(bin, "sleep"):                              "#!/bin/bash\necho \"sleep $*\" >>\"${STUB}/calls\"\n",
		filepath.Join(work, "tools", "build-validator-binaries"): "#!/bin/bash\n",
		filepath.Join(stub, "failures"):                          strconv.Itoa(failures),
		filepath.Join(stub, "calls"):                             "",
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
	cmd.Dir = work
	cmd.Env = append(os.Environ(),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"STUB="+stub,
		"VALIDATOR_IMAGE_PREFIX=ghcr.io/example/validators",
		"VALIDATOR_TAG=uat-1",
		"BUILD_PLATFORMS=linux/amd64",
	)
	out, err := cmd.CombinedOutput()
	run := pushRun{out: string(out)}
	if err != nil {
		exitErr, ok := stderrors.AsType[*exec.ExitError](err)
		if !ok {
			t.Fatalf("run step: %v", err)
		}
		run.rc = exitErr.ExitCode()
	}
	calls, err := os.ReadFile(filepath.Join(stub, "calls"))
	if err != nil {
		t.Fatal(err)
	}
	run.calls = strings.Split(strings.TrimSpace(string(calls)), "\n")
	return run
}

// GHCR intermittently rejects a validator image manifest with "unknown blob"
// (#4654). The step must ride out a transient rejection, fail once it
// persists, and push nothing after the phase that failed.
func TestValidatorImagePushRetriesTransientFailures(t *testing.T) {
	workflows := []struct {
		file, job string
		// pushInBuild is set where the push is part of `buildx build --push`,
		// so a build failure cannot be told apart from a push failure.
		pushInBuild bool
	}{
		{file: awsWorkflow, job: awsJob, pushInBuild: true},
		{file: "uat-gcp.yaml", job: "uat-gcp"},
		{file: azureWorkflow, job: azureJob},
	}
	tests := []struct {
		name         string
		failures     int
		flags        []string
		wantRC       int
		wantPushes   int
		wantSleeps   int
		wantWarnings int
		wantOut      string
		skipInBuild  bool
	}{
		{name: "pushes every phase once", wantPushes: 4},
		{name: "recovers from two failed pushes", failures: 2, wantPushes: 6, wantSleeps: 2, wantWarnings: 2},
		{
			name: "fails after three failed pushes", failures: 3,
			wantRC: 1, wantPushes: 3, wantSleeps: 2, wantWarnings: 2, wantOut: "after 3 attempts",
		},
		{name: "does not retry a failed build", flags: []string{"build-fails"}, wantRC: 1, skipInBuild: true},
	}
	for _, wf := range workflows {
		job, ok := decodeWorkflow(t, wf.file).Jobs[wf.job]
		if !ok {
			t.Fatalf("%s: missing job %q", wf.file, wf.job)
		}
		script := uniqueStepNamed(t, job.Steps, validatorPushStep).Run
		for _, tt := range tests {
			t.Run(wf.file+"/"+tt.name, func(t *testing.T) {
				if tt.skipInBuild && wf.pushInBuild {
					t.Skip("the push is part of the build")
				}
				run := runValidatorPushStep(t, script, tt.failures, tt.flags...)
				if run.rc != tt.wantRC {
					t.Fatalf("rc = %d, want %d; output:\n%s", run.rc, tt.wantRC, run.out)
				}
				if got := run.count(isPush); got != tt.wantPushes {
					t.Errorf("pushes = %d, want %d; calls:\n%s", got, tt.wantPushes, strings.Join(run.calls, "\n"))
				}
				sleeps := run.count(func(c string) bool { return strings.HasPrefix(c, "sleep ") })
				if sleeps != tt.wantSleeps {
					t.Errorf("sleeps = %d, want %d", sleeps, tt.wantSleeps)
				}
				if got := strings.Count(run.out, "::warning::"); got != tt.wantWarnings {
					t.Errorf("warnings = %d, want %d; output:\n%s", got, tt.wantWarnings, run.out)
				}
				if tt.wantOut != "" && !strings.Contains(run.out, tt.wantOut) {
					t.Errorf("output lacks %q:\n%s", tt.wantOut, run.out)
				}
				if tt.wantRC != 0 {
					if later := run.count(func(c string) bool { return strings.Contains(c, "/performance:") }); later != 0 {
						t.Errorf("a later phase ran after the failure; calls:\n%s", strings.Join(run.calls, "\n"))
					}
				}
			})
		}
	}
}
