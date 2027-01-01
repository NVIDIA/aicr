// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/serializer"
)

func TestDiffCmd_CommandStructure(t *testing.T) {
	cmd := diffCmd()

	if cmd.Name != "diff" {
		t.Errorf("command name = %q, want %q", cmd.Name, "diff")
	}

	if cmd.Category != functionalCategoryName {
		t.Errorf("category = %q, want %q", cmd.Category, functionalCategoryName)
	}
}

func TestDiffCmd_Flags(t *testing.T) {
	cmd := diffCmd()

	expectedFlags := []string{"baseline", "target", "fail-on-drift", "drift-path", "output", "format", "kubeconfig"}
	for _, flagName := range expectedFlags {
		found := false
		for _, flag := range cmd.Flags {
			if hasFlag(flag, flagName) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing flag: %s", flagName)
		}
	}

	// Check baseline alias
	for _, flag := range cmd.Flags {
		if hasFlag(flag, "baseline") && !hasFlag(flag, "b") {
			t.Error("--baseline flag missing -b alias")
		}
	}
}

func TestDiffCmd_Validation(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantErr    bool
		errContain string
	}{
		{
			name:       "no flags",
			args:       []string{"aicr", "diff"},
			wantErr:    true,
			errContain: "--baseline is required",
		},
		{
			name:       "baseline without target",
			args:       []string{"aicr", "diff", "--baseline", "b.yaml"},
			wantErr:    true,
			errContain: "--target is required",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := diffCmd()
			app := &cli.Command{
				Name:     "aicr",
				Commands: []*cli.Command{cmd},
			}
			err := app.Run(t.Context(), tt.args)

			if (err != nil) != tt.wantErr {
				t.Errorf("error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr && tt.errContain != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errContain) {
					t.Errorf("error = %v, want error containing %q", err, tt.errContain)
				}
			}
		})
	}
}

func TestWriteTable_ToFile(t *testing.T) {
	tmpDir := t.TempDir()
	outFile := filepath.Join(tmpDir, "out.txt")

	result := &aicr.SnapshotDiff{Changes: make([]aicr.SnapshotChange, 0)}
	f, err := os.Create(outFile)
	if err != nil {
		t.Fatalf("failed to create output file: %v", err)
	}

	err = aicr.WriteSnapshotDiffTable(f, result)
	if closeErr := f.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatalf("WriteTable to file failed: %v", err)
	}

	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("failed to read output file: %v", err)
	}
	if !strings.Contains(string(data), "NO CHANGES") {
		t.Errorf("expected NO CHANGES in table output, got: %s", string(data))
	}
}

func TestWriteTable_ToStdout(t *testing.T) {
	result := &aicr.SnapshotDiff{Changes: make([]aicr.SnapshotChange, 0)}

	// WriteTable to stdout should not error.
	err := aicr.WriteSnapshotDiffTable(os.Stdout, result)
	if err != nil {
		t.Errorf("WriteTable to stdout failed: %v", err)
	}
}

func TestDiffCmd_TableDefaultStdout(t *testing.T) {
	cmd := diffCmd()
	app := &cli.Command{
		Name:     "aicr",
		Commands: []*cli.Command{cmd},
	}

	tmpDir := t.TempDir()
	snap := writeMinimalSnapshot(t, tmpDir, "snap.yaml")

	err := app.Run(t.Context(), []string{
		"aicr", "diff",
		"--baseline", snap,
		"--target", snap,
		"--format", "table",
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestDiffCmd_TableConfigMapRejected exercises the ConfigMap URI guard
// through the real CLI code path (writeDiffResult), so a regression in the
// guard inside pkg/cli/diff.go would fail this test.
func TestDiffCmd_TableConfigMapRejected(t *testing.T) {
	cmd := diffCmd()
	app := &cli.Command{
		Name:     "aicr",
		Commands: []*cli.Command{cmd},
	}

	tmpDir := t.TempDir()
	snap := writeMinimalSnapshot(t, tmpDir, "snap.yaml")

	err := app.Run(t.Context(), []string{
		"aicr", "diff",
		"--baseline", snap,
		"--target", snap,
		"--format", "table",
		"--output", "cm://default/my-cm",
	})
	if err == nil {
		t.Fatal("expected ConfigMap rejection error, got nil")
	}
	if !strings.Contains(err.Error(), "ConfigMap") {
		t.Errorf("expected error mentioning ConfigMap, got: %v", err)
	}
}

// TestDiffCmd_FailOnDriftReturnsConflict exercises the core CI-gating
// contract end-to-end: when baseline and target differ and --fail-on-drift
// is set, the CLI must return a non-nil error whose code maps to the
// "drift detected" surface (ErrCodeConflict, exit code 2). Without this
// test, a regression that silently swallows the drift signal would not be
// caught.
func TestDiffCmd_FailOnDriftReturnsConflict(t *testing.T) {
	tmpDir := t.TempDir()
	baselinePath := filepath.Join(tmpDir, "baseline.yaml")
	targetPath := filepath.Join(tmpDir, "target.yaml")

	writeSnapshotWithVersion(t, baselinePath, "1.31.0")
	writeSnapshotWithVersion(t, targetPath, "1.32.4")

	cmd := diffCmd()
	app := &cli.Command{Name: "aicr", Commands: []*cli.Command{cmd}}

	err := app.Run(t.Context(), []string{
		"aicr", "diff",
		"--baseline", baselinePath,
		"--target", targetPath,
		"--format", "json",
		"--fail-on-drift",
	})
	if err == nil {
		t.Fatal("expected non-nil error from --fail-on-drift on differing snapshots, got nil")
	}
	if !strings.Contains(err.Error(), "drift detected") {
		t.Errorf("expected error mentioning 'drift detected', got: %v", err)
	}

	// Verify that the same inputs without --fail-on-drift do NOT error.
	cmd2 := diffCmd()
	app2 := &cli.Command{Name: "aicr", Commands: []*cli.Command{cmd2}}
	if err := app2.Run(t.Context(), []string{
		"aicr", "diff",
		"--baseline", baselinePath,
		"--target", targetPath,
		"--format", "json",
	}); err != nil {
		t.Errorf("--fail-on-drift unset should not error on drift, got: %v", err)
	}
}

func TestDiffCmd_FailOnDriftStructuredFields(t *testing.T) {
	tests := []struct {
		name           string
		baselineNode   string
		targetNode     string
		baselinePFName string
		targetPFName   string
	}{
		{"context only", "n1", "n2", "pf0", "pf0"},
		{"items only", "n1", "n1", "pf0", "pf1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			baselinePath := filepath.Join(tmpDir, "baseline.yaml")
			targetPath := filepath.Join(tmpDir, "target.yaml")

			writeStructuredSnapshot(t, baselinePath, tt.baselineNode, tt.baselinePFName)
			writeStructuredSnapshot(t, targetPath, tt.targetNode, tt.targetPFName)

			cmd := diffCmd()
			app := &cli.Command{Name: "aicr", Commands: []*cli.Command{cmd}}
			err := app.Run(t.Context(), []string{
				"aicr", "diff",
				"--baseline", baselinePath,
				"--target", targetPath,
				"--format", "json",
				"--fail-on-drift",
			})
			if err == nil {
				t.Fatal("expected non-nil error from --fail-on-drift on structured field changes")
			}
			if !strings.Contains(err.Error(), "drift detected") {
				t.Errorf("expected error mentioning 'drift detected', got: %v", err)
			}

			cmdWithoutGate := diffCmd()
			appWithoutGate := &cli.Command{Name: "aicr", Commands: []*cli.Command{cmdWithoutGate}}
			if err := appWithoutGate.Run(t.Context(), []string{
				"aicr", "diff",
				"--baseline", baselinePath,
				"--target", targetPath,
				"--format", "json",
			}); err != nil {
				t.Errorf("--fail-on-drift unset should not error on structured drift, got: %v", err)
			}
		})
	}
}

func writeStructuredSnapshot(t *testing.T, path, nodeName, pfName string) {
	t.Helper()
	content := `kind: Snapshot
apiVersion: aicr.run/v1
metadata: {}
measurements:
  - type: Network
    subtypes:
      - subtype: PF
        context:
          node: ` + nodeName + `
        items:
          - context:
              name: ` + pfName + `
            data:
              mtu: 1500
`
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write structured snapshot: %v", err)
	}
}

// writeSnapshotWithVersion writes a minimal snapshot with a single K8s.server.version
// reading. Used by drift-gating tests that need two distinguishable snapshots.
func writeSnapshotWithVersion(t *testing.T, path, version string) {
	t.Helper()
	content := `kind: Snapshot
apiVersion: aicr.run/v1
metadata: {}
measurements:
  - type: K8s
    subtypes:
      - subtype: server
        data:
          version: ` + version + `
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write snapshot: %v", err)
	}
}

// TestWriteDiffResult_TableToFile exercises writeDiffResult directly so the
// named-return Close-error promotion and os.Create paths are covered.
func TestWriteDiffResult_TableToFile(t *testing.T) {
	tmpDir := t.TempDir()
	outFile := filepath.Join(tmpDir, "out.txt")

	cmd := buildDiffCommandWithOutput(t, outFile)
	result := &aicr.SnapshotDiff{Changes: make([]aicr.SnapshotChange, 0)}

	if err := writeDiffResult(t.Context(), cmd, serializer.FormatTable, "", result); err != nil {
		t.Fatalf("writeDiffResult failed: %v", err)
	}

	data, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("failed to read output file: %v", err)
	}
	if !strings.Contains(string(data), "NO CHANGES") {
		t.Errorf("expected NO CHANGES in table output, got: %s", string(data))
	}
}

// TestWriteDiffResult_CreateFails verifies that os.Create errors propagate
// as wrapped structured errors rather than panicking.
func TestWriteDiffResult_CreateFails(t *testing.T) {
	// A path under a non-existent directory makes os.Create fail.
	bogusPath := filepath.Join(t.TempDir(), "does-not-exist", "out.txt")

	cmd := buildDiffCommandWithOutput(t, bogusPath)
	result := &aicr.SnapshotDiff{Changes: make([]aicr.SnapshotChange, 0)}

	err := writeDiffResult(t.Context(), cmd, serializer.FormatTable, "", result)
	if err == nil {
		t.Fatal("expected error from os.Create on missing parent dir, got nil")
	}
	if !strings.Contains(err.Error(), "failed to create output file") {
		t.Errorf("expected wrapped create error, got: %v", err)
	}
}

// TestWriteDiffResult_KubeconfigPropagatesToConfigMap exercises the JSON path of
// writeDiffResult with a ConfigMap output URI and a deliberately bogus kubeconfig.
// If kubeconfig is correctly threaded through to NewFileWriterOrStdoutWithKubeconfig,
// the Serialize call must fail trying to load that exact kubeconfig path — a
// silent fallback to default discovery would surface as a different error
// (or, in a CI environment with no kubeconfig, no error at all on client build).
func TestWriteDiffResult_KubeconfigPropagatesToConfigMap(t *testing.T) {
	tmpDir := t.TempDir()
	bogusKubeconfig := filepath.Join(tmpDir, "missing-kubeconfig.yaml")

	cmd := buildDiffCommandWithOutput(t, "cm://aicr/test")
	result := &aicr.SnapshotDiff{Changes: make([]aicr.SnapshotChange, 0)}

	err := writeDiffResult(t.Context(), cmd, serializer.FormatJSON, bogusKubeconfig, result)
	if err == nil {
		t.Fatal("expected error from ConfigMap write with bogus kubeconfig, got nil")
	}
	if !strings.Contains(err.Error(), bogusKubeconfig) {
		t.Errorf("error did not reference threaded kubeconfig path %q; got: %v", bogusKubeconfig, err)
	}
}

// buildDiffCommandWithOutput constructs a parsed *cli.Command with --output
// set to the supplied path so writeDiffResult can be exercised in isolation.
func buildDiffCommandWithOutput(t *testing.T, output string) *cli.Command {
	t.Helper()
	cmd := diffCmd()
	app := &cli.Command{Name: "aicr", Commands: []*cli.Command{cmd}}

	tmpDir := t.TempDir()
	snap := writeMinimalSnapshot(t, tmpDir, "snap.yaml")

	// Run captures the parsed flags onto cmd; intercept before any IO via the
	// Action so the function returns early but flags are populated.
	var captured *cli.Command
	cmd.Action = func(_ context.Context, c *cli.Command) error {
		captured = c
		return nil
	}
	if err := app.Run(t.Context(), []string{
		"aicr", "diff",
		"--baseline", snap,
		"--target", snap,
		"--format", "table",
		"--output", output,
	}); err != nil {
		t.Fatalf("flag parse setup failed: %v", err)
	}
	if captured == nil {
		t.Fatal("flag parse setup did not capture cmd")
	}
	return captured
}

// writeMinimalSnapshot creates a minimal valid snapshot YAML for testing.
func writeMinimalSnapshot(t *testing.T, dir, name string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	content := `kind: Snapshot
apiVersion: aicr.run/v1
metadata: {}
measurements:
  - type: K8s
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("failed to write snapshot: %v", err)
	}
	return path
}

func TestDiffCmd_DriftPaths(t *testing.T) {
	dir := t.TempDir()
	// Synthetic reconstruction of the reporter's two controls, not a live
	// Kind capture: volatile OS readings change; policy stays fixed or changes.
	write := func(name, module string, files, inodes int) string {
		t.Helper()
		path := filepath.Join(dir, name)
		content := fmt.Sprintf(`kind: Snapshot
apiVersion: aicr.run/v1
metadata: {}
measurements:
  - type: K8s
    subtypes:
      - subtype: policy
        data:
          driver.kernelModuleType: %s
          driver.enabled: "true"
          "comma,key": stable
  - type: OS
    subtypes:
      - subtype: sysctl
        data:
          /proc/sys/fs/file-nr: %d
          /proc/sys/fs/inode-nr: %d
`, module, files, inodes)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	base := write("base.yaml", "open", 100, 200)
	volatile := write("volatile.yaml", "open", 101, 202)
	policy := write("policy.yaml", "proprietary", 101, 202)
	run := func(target, output string, args ...string) error {
		app := &cli.Command{Name: "aicr", Commands: []*cli.Command{diffCmd()}}
		return app.Run(t.Context(), append([]string{"aicr", "diff", "--baseline", base, "--target", target,
			"--format", "json", "--output", output}, args...))
	}
	tests := []struct {
		name, target string
		args         []string
		code         errors.ErrorCode
		message      string
	}{
		{"legacy gate", volatile, []string{"--fail-on-drift"}, errors.ErrCodeConflict, "2 change(s)"},
		{"volatile only", volatile, []string{"--fail-on-drift", "--drift-path", "K8s.policy.driver.kernelModuleType"}, "", ""},
		{"policy change", policy, []string{"--fail-on-drift", "--drift-path", "K8s.policy.driver.kernelModuleType"}, errors.ErrCodeConflict, "1 change(s)"},
		{"repeat paths", policy, []string{"--fail-on-drift", "--drift-path", "K8s.policy.driver.kernelModuleType", "--drift-path", "OS.sysctl./proc/sys/fs/file-nr", "--drift-path", "K8s.policy.driver.kernelModuleType"}, errors.ErrCodeConflict, "2 change(s)"},
		{"literal comma", volatile, []string{"--fail-on-drift", "--drift-path", "K8s.policy.comma,key"}, "", ""},
		{"typo with valid field", policy, []string{"--fail-on-drift", "--drift-path", "K8s.policy.driver.enabled", "--drift-path", "K8s.policy.typo"}, errors.ErrCodeInvalidRequest, "K8s.policy.typo"},
		{"without gate", volatile, []string{"--drift-path", "K8s.policy.driver.enabled"}, errors.ErrCodeInvalidRequest, "requires --fail-on-drift"},
		{"empty", volatile, []string{"--fail-on-drift", "--drift-path", ""}, errors.ErrCodeInvalidRequest, "non-empty report path"},
		{"mixed empty", volatile, []string{"--fail-on-drift", "--drift-path", "K8s.policy.driver.enabled", "--drift-path", ""}, errors.ErrCodeInvalidRequest, "non-empty report path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "result.json")
			err := run(tt.target, output, tt.args...)
			if tt.code == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				errorstest.WantReportedCode(t, err, tt.code)
				if !strings.Contains(err.Error(), tt.message) {
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if tt.code == errors.ErrCodeInvalidRequest {
				if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
					t.Fatalf("invalid filter wrote a report: %v", statErr)
				}
				return
			}
			unfiltered := filepath.Join(t.TempDir(), "full.json")
			if runErr := run(tt.target, unfiltered); runErr != nil {
				t.Fatal(runErr)
			}
			got, err := os.ReadFile(output)
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(unfiltered)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Fatal("filter changed report bytes")
			}
		})
	}
}

// Empty selectors are invalid input even when the snapshots cannot be loaded.
func TestDiffCmd_DriftPathsEmptyBeforeLoad(t *testing.T) {
	dir := t.TempDir()
	for _, tt := range []struct {
		name string
		args []string
	}{
		{"empty", []string{"--drift-path", ""}},
		{"mixed empty", []string{"--drift-path", "K8s.policy.driver.enabled", "--drift-path", ""}},
		{"empty first", []string{"--drift-path", "", "--drift-path", "K8s.policy.driver.enabled"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output := filepath.Join(t.TempDir(), "result.json")
			app := &cli.Command{Name: "aicr", Commands: []*cli.Command{diffCmd()}}
			err := app.Run(t.Context(), append([]string{"aicr", "diff",
				"--baseline", filepath.Join(dir, "missing-base.yaml"),
				"--target", filepath.Join(dir, "missing-target.yaml"),
				"--output", output, "--fail-on-drift"}, tt.args...))
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "non-empty report path")
			if _, statErr := os.Stat(output); !os.IsNotExist(statErr) {
				t.Fatalf("invalid filter wrote a report: %v", statErr)
			}
		})
	}
}
