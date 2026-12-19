// Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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

package releasepolicy

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const releaseGoEnvAction = ".github/actions/release-go-env/action.yml"

var releaseGoEnv = map[string]string{
	"GOPROXY":     "https://proxy.golang.org",
	"GOSUMDB":     "sum.golang.org",
	"GONOPROXY":   "",
	"GONOSUMDB":   "",
	"GOPRIVATE":   "",
	"GOINSECURE":  "",
	"GOTOOLCHAIN": "local",
	"GOFLAGS":     "-mod=readonly",
}

// Every release job that installs Go resolves modules with no restored cache
// and under the pinned environment, configured as the very next step so no go
// command runs before it.
func TestReleaseGoJobsPinTheModuleEnvironment(t *testing.T) {
	t.Parallel()
	jobs := mapValue(t, loadYAML(t, ".github/workflows/on-tag.yaml"), "jobs")
	checked := 0
	for _, name := range slices.Sorted(maps.Keys(jobs)) {
		job, ok := jobs[name].(map[string]any)
		if !ok {
			continue
		}
		steps, _ := job["steps"].([]any)
		for index, raw := range steps {
			step, ok := raw.(map[string]any)
			if !ok || !strings.HasPrefix(fmt.Sprint(step["uses"]), "actions/setup-go@") {
				continue
			}
			checked++
			with, _ := step["with"].(map[string]any)
			if cache, ok := with["cache"].(bool); !ok || cache {
				t.Errorf("on-tag.yaml job %s must run actions/setup-go with cache: false", name)
			}
			if index+1 >= len(steps) {
				t.Errorf("on-tag.yaml job %s must configure %s after actions/setup-go", name, releaseGoEnvAction)
				continue
			}
			next, _ := steps[index+1].(map[string]any)
			if fmt.Sprint(next["uses"]) != "./.github/actions/release-go-env" {
				t.Errorf("on-tag.yaml job %s must run ./.github/actions/release-go-env right after actions/setup-go, got %v", name, next["uses"])
				continue
			}
			if fmt.Sprint(next["if"]) != fmt.Sprint(step["if"]) {
				t.Errorf("on-tag.yaml job %s runs release-go-env under %v but actions/setup-go under %v", name, next["if"], step["if"])
			}
		}
	}
	if checked == 0 {
		t.Fatal("no on-tag.yaml job runs actions/setup-go; the policy checks nothing")
	}
}

func TestReleaseGoEnvPinsModuleResolution(t *testing.T) {
	t.Parallel()
	systemBinary(t, "go")
	configured := configureReleaseGoEnv(t)
	if !maps.Equal(configured, releaseGoEnv) {
		t.Fatalf("Configure module resolution exported %v, want %v", configured, releaseGoEnv)
	}

	verify := compositeStep(t, releaseGoEnvAction, "Verify module resolution")
	tests := []struct {
		name     string
		override map[string]string
		goEnv    string
		wantErr  bool
	}{
		{name: "pinned environment", wantErr: false},
		{name: "direct fallback", override: map[string]string{"GOPROXY": "https://proxy.golang.org,direct"}, wantErr: true},
		{name: "another proxy", override: map[string]string{"GOPROXY": "https://proxy.example.com"}, wantErr: true},
		{name: "checksum database off", override: map[string]string{"GOSUMDB": "off"}, wantErr: true},
		{name: "checksum exemption", override: map[string]string{"GONOSUMDB": "example.com"}, wantErr: true},
		{name: "proxy exemption", override: map[string]string{"GONOPROXY": "example.com"}, wantErr: true},
		{name: "private module prefix", override: map[string]string{"GOPRIVATE": "example.com"}, wantErr: true},
		{name: "insecure fetch", override: map[string]string{"GOINSECURE": "example.com"}, wantErr: true},
		{name: "toolchain download", override: map[string]string{"GOTOOLCHAIN": "auto"}, wantErr: true},
		{name: "writable go.mod", override: map[string]string{"GOFLAGS": "-mod=mod"}, wantErr: true},
		{name: "exemption from a go env file", goEnv: "GOPRIVATE=example.com/*\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			goEnvFile := filepath.Join(t.TempDir(), "go.env")
			if err := os.WriteFile(goEnvFile, []byte(tt.goEnv), 0o600); err != nil {
				t.Fatal(err)
			}
			env := make([]string, 0, 1+len(configured))
			env = append(env, "GOENV="+goEnvFile)
			for key, value := range configured {
				if override, ok := tt.override[key]; ok {
					value = override
				}
				env = append(env, key+"="+value)
			}
			_, log, err := runStep(t, verify, t.TempDir(), env...)
			if (err != nil) != tt.wantErr {
				t.Fatalf("Verify module resolution error = %v, wantErr %v\n%s", err, tt.wantErr, log)
			}
		})
	}
}

// configureReleaseGoEnv runs the action's configure step and returns what it
// wrote to GITHUB_ENV.
func configureReleaseGoEnv(t *testing.T) map[string]string {
	t.Helper()
	githubEnv := filepath.Join(t.TempDir(), "github_env")
	script := compositeStep(t, releaseGoEnvAction, "Configure module resolution")
	if _, log, err := runStep(t, script, t.TempDir(), "GITHUB_ENV="+githubEnv); err != nil {
		t.Fatalf("Configure module resolution failed: %v\n%s", err, log)
	}
	exported := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(readFileAt(t, githubEnv))), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("GITHUB_ENV line %q is not KEY=VALUE", line)
		}
		if _, dup := exported[key]; dup {
			t.Fatalf("GITHUB_ENV sets %s twice", key)
		}
		exported[key] = value
	}
	return exported
}
