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

package main

import (
	"context"
	stderrors "errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

func TestRunRejectsFIFO(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"mirror.yaml": []byte(mirrorYAML)})
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	_, err := run(t.Context(), options{mirrorList: filepath.Join(dir, "mirror.yaml"), pods: []string{fifo}})
	errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "is not a regular file")
}

// TestMainExitsErrorOnClosedStdout runs main in a child test process whose
// stdout is a pipe with no reader.
func TestMainExitsErrorOnClosedStdout(t *testing.T) {
	if dir := os.Getenv("DECLARED_IMAGES_DIFF_CHILD_DIR"); dir != "" {
		os.Args = []string{"declared-images-diff", "-mirror-list", filepath.Join(dir, "mirror.yaml"),
			"-pods", filepath.Join(dir, "workload.json")}
		main()
		return
	}
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml":   []byte(mirrorYAML),
		"workload.json": []byte(workloadPods),
	})
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	if err = r.Close(); err != nil {
		t.Fatalf("close read end: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestMainExitsErrorOnClosedStdout$") //nolint:gosec // re-runs this test binary
	cmd.Env = append(os.Environ(), "DECLARED_IMAGES_DIFF_CHILD_DIR="+dir)
	cmd.Stdout = w
	var stderr strings.Builder
	cmd.Stderr = &stderr
	err = cmd.Run()
	if cerr := w.Close(); cerr != nil {
		t.Fatalf("close write end: %v", cerr)
	}
	var exitErr *exec.ExitError
	if !stderrors.As(err, &exitErr) || exitErr.ExitCode() != exitError {
		t.Errorf("main() with a closed stdout = %v, want exit code %d", err, exitError)
	}
	// Exit 2 also covers input errors, so the log must show the failed write.
	for _, want := range []string{"write uncovered images", "broken pipe"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("main() stderr = %q, want it to contain %q", stderr.String(), want)
		}
	}
}
