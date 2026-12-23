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

//go:build unix

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	urfave "github.com/urfave/cli/v3"

	"aicr.run/pkg/errors"
)

const executeArgsEnv = "AICR_TEST_EXECUTE_ARGS"

// kustomizeRecipe names a git source, so bundling it runs git.
const kustomizeRecipe = `apiVersion: aicr.run/v1
kind: RecipeResult
componentRefs:
  - name: kz
    type: Kustomize
    namespace: kz
    source: file:///nonexistent/aicr-test/repo
    path: base
`

// TestExecuteExitCodes runs Execute in a child process and checks the exit
// code and output a user sees.
func TestExecuteExitCodes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stubDir := filepath.Join(dir, "bin")
	if err := os.Mkdir(stubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Every git call exits 42, a status no aicr error maps to.
	if err := os.WriteFile(filepath.Join(stubDir, "git"), []byte("#!/bin/sh\nexit 42\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	recipePath := writeYAML(t, "recipe.yaml", kustomizeRecipe)

	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantStderr []string
		noStderr   []string
	}{
		{
			name:       "child process fails",
			args:       []string{"bundle", "--recipe", recipePath, "--output", filepath.Join(dir, "out")},
			wantCode:   errors.ExitInternal,
			wantStderr: []string{"exit status 42", "command failed"},
		},
		{
			name:       "plain aicr error",
			args:       []string{"bundle", "--recipe", filepath.Join(dir, "missing.yaml"), "--output", filepath.Join(dir, "out2")},
			wantCode:   errors.ExitNotFound,
			wantStderr: []string{"recipe file not found", "command failed"},
		},
		{
			name:       "unknown flag",
			args:       []string{"bundle", "--bogus"},
			wantCode:   errors.ExitError,
			wantStdout: "USAGE:",
			wantStderr: []string{"Incorrect Usage: flag provided but not defined: -bogus", "command failed"},
		},
		{
			// The library exits 3 itself for an unknown help topic.
			name:       "unknown command",
			args:       []string{"nosuchcmd"},
			wantCode:   3,
			wantStderr: []string{"No help topic for 'nosuchcmd'"},
			noStderr:   []string{"command failed"},
		},
		{
			name:       "help",
			args:       []string{"--help"},
			wantCode:   errors.ExitSuccess,
			wantStdout: "USAGE:",
			noStderr:   []string{"command failed"},
		},
		{
			name:       "version",
			args:       []string{"--version"},
			wantCode:   errors.ExitSuccess,
			wantStdout: "commit: " + commit,
			noStderr:   []string{"command failed"},
		},
		{
			name:       "completion script",
			args:       []string{"completion", "bash"},
			wantCode:   errors.ExitSuccess,
			wantStdout: "complete",
			noStderr:   []string{"command failed"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			code, stdout, stderr := runExecute(t, stubDir, tt.args)
			if code != tt.wantCode {
				t.Errorf("exit code = %d, want %d\nstderr:\n%s", code, tt.wantCode, stderr)
			}
			if !strings.Contains(stdout, tt.wantStdout) {
				t.Errorf("stdout does not contain %q:\n%s", tt.wantStdout, stdout)
			}
			for _, want := range tt.wantStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr does not contain %q:\n%s", want, stderr)
				}
			}
			for _, unwanted := range tt.noStderr {
				if strings.Contains(stderr, unwanted) {
					t.Errorf("stderr contains %q:\n%s", unwanted, stderr)
				}
			}
		})
	}
}

// runExecute runs Execute with args in a child test process whose PATH
// starts with pathDir, and returns its exit code, stdout and stderr.
func runExecute(t *testing.T, pathDir string, args []string) (code int, stdout, stderr string) {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestExecuteHelperProcess$")
	cmd.Env = append(os.Environ(),
		executeArgsEnv+"="+string(encoded),
		"PATH="+pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("child did not finish: %v", ctx.Err())
	}
	if cmd.ProcessState == nil {
		t.Fatalf("run child: %v", err)
	}
	return cmd.ProcessState.ExitCode(), outBuf.String(), errBuf.String()
}

// TestHandleExitError swaps the library's exit globals, so it must not run in
// parallel with a test that reaches them.
func TestHandleExitError(t *testing.T) {
	childErr := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 42").Run()
	var exitErr *exec.ExitError
	if !stderrors.As(childErr, &exitErr) || exitErr.ExitCode() != 42 {
		t.Fatalf("child error = %v, want exit status 42", childErr)
	}

	tests := []struct {
		name     string
		err      error
		wantExit []int
		wantOut  string
	}{
		{"library exit", urfave.Exit("No help topic for 'x'", 3), []int{3}, "No help topic for 'x'\n"},
		{"aicr error wrapping a child", errors.Wrap(errors.ErrCodeInternal, "kustomize build failed", childErr), nil, ""},
		{"bare child error", childErr, nil, ""},
		{"wrapped library exit", errors.Wrap(errors.ErrCodeInternal, "help failed", urfave.Exit("No help topic for 'x'", 3)), nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var exits []int
			var out bytes.Buffer
			prevExiter, prevWriter := urfave.OsExiter, urfave.ErrWriter
			t.Cleanup(func() { urfave.OsExiter, urfave.ErrWriter = prevExiter, prevWriter })
			urfave.OsExiter = func(code int) { exits = append(exits, code) }
			urfave.ErrWriter = &out

			handleExitError(t.Context(), newRootCmd(), tt.err)
			if !slices.Equal(exits, tt.wantExit) {
				t.Errorf("exits = %v, want %v", exits, tt.wantExit)
			}
			if out.String() != tt.wantOut {
				t.Errorf("output = %q, want %q", out.String(), tt.wantOut)
			}
		})
	}
}

func TestExecuteHelperProcess(t *testing.T) {
	raw := os.Getenv(executeArgsEnv)
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	os.Args = append([]string{name}, args...)
	Execute()
}
