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

package cli

import (
	"bytes"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/logging/loggingtest"
	"aicr.run/pkg/recipe/providertest"
)

// podsExport returns a `kubectl get pods -o json` list of one pod whose
// containers run images, or of no pod when there are none.
func podsExport(images ...string) []byte {
	if len(images) == 0 {
		return []byte(`{"kind": "List", "items": []}`)
	}
	return []byte(`{"kind": "List", "items": [{"kind": "Pod", "spec": {"containers": [{"image": "` +
		strings.Join(images, `"}, {"image": "`) + `"}]}}]}`)
}

func runMirrorCheck(t *testing.T, w io.Writer, args ...string) error {
	t.Helper()
	app := &cli.Command{Name: "aicr", Writer: w, Commands: []*cli.Command{mirrorCmd()}}
	return app.Run(t.Context(), append([]string{"aicr", "mirror", "check"}, args...))
}

func TestMirrorCheckCmd(t *testing.T) {
	const (
		covered = "example.com/op/tagged:1.0"
		locked  = "example.com/op/locked:2.0"
		missing = "example.com/op/aaa:1.0"
		list    = "images:\n  - " + covered + "\n  - " + locked +
			"@sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45\n"

		missingLine  = "missing\t" + missing + "\n"
		mismatchLine = "mismatch\t" + locked + "\tlisted with a digest, so whether the mirror serves the tag " +
			"depends on the mirror tool\n"
	)
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml": []byte(list),
		"warned.yaml": []byte(list + "components:\n  - component: gpu-operator\n    type: helm\n" +
			"    images: []\n    warnings: [helm template failed]\n"),
		"covered.json":  podsExport(covered),
		"mismatch.json": podsExport(locked),
		"missing.json":  podsExport(missing),
		"all.json":      podsExport(covered, missing, locked),
		"empty.json":    podsExport(),
		"a,b.json":      podsExport(missing),

		"empty.json?token=ZFAKESECRET": podsExport(),
	})
	file := func(name string) string { return filepath.Join(dir, name) }
	check := func(pods string, more ...string) []string {
		return append([]string{"--mirror-list", file("mirror.yaml"), "--pods", file(pods)}, more...)
	}

	tests := []struct {
		name       string
		args       []string
		wantStdout string
		wantCode   errors.ErrorCode // empty when no error is expected
		wantMsg    string
	}{
		{name: "every image covered", args: check("covered.json")},
		{
			name: "a mismatch fails by default", args: check("mismatch.json"), wantStdout: mismatchLine,
			wantCode: errors.ErrCodeConflict, wantMsg: "0 image(s) missing from the mirror list, 1 listed only in another form",
		},
		{
			name: "a mismatch is printed when it may not fail", args: check("mismatch.json", "--fail-on-mismatch=false"),
			wantStdout: mismatchLine,
		},
		{
			name: "a missing image fails whatever the mismatch rule", args: check("missing.json", "--fail-on-mismatch=false"),
			wantStdout: missingLine, wantCode: errors.ErrCodeConflict, wantMsg: "1 image(s) missing",
		},
		{
			name: "mismatch lines precede missing ones whatever the images", args: check("all.json"),
			wantStdout: mismatchLine + missingLine, wantCode: errors.ErrCodeConflict, wantMsg: "mirror check failed",
		},
		{
			name: "a comma in a path is kept", args: check("a,b.json"),
			wantStdout: missingLine, wantCode: errors.ErrCodeConflict, wantMsg: "mirror check failed",
		},
		{name: "no flags", wantCode: errors.ErrCodeInvalidRequest, wantMsg: "are required"},
		{
			name: "unreadable input", args: check("missing.json", "--pods", file("absent.json")),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "absent.json",
		},
		{
			name: "empty --pods from an unset shell variable", args: check("covered.json", "--pods", ""),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no path may be empty",
		},
		{
			name: "glob expanded after one --pods", args: check("missing.json", file("covered.json")),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "with its own --pods, and join a bool to its flag as in --fail-on-mismatch=false",
		},
		{
			name: "mismatch rule set after a space", args: check("mismatch.json", "--fail-on-mismatch", "false"),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `unexpected argument "false"`,
		},
		{
			name: "argument with a credential", args: check("missing.json", "https://zuser:ZFAKESECRET@host.example/pods.json"),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `unexpected argument "(not shown because it can carry a credential)"`,
		},
		{
			name: "repeated mirror list", args: check("missing.json", "--mirror-list", file("mirror.yaml")),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--mirror-list can only be specified once",
		},
		{
			name: "repeated mismatch rule", args: check("mismatch.json", "--fail-on-mismatch", "--fail-on-mismatch=false"),
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "--fail-on-mismatch can only be specified once",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout bytes.Buffer
			err := runMirrorCheck(t, &stdout, tt.args...)
			if stdout.String() != tt.wantStdout {
				t.Errorf("stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			if tt.wantCode == "" {
				if err != nil {
					t.Errorf("error = %v, want nil", err)
				}
				return
			}
			errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
			// A finding and invalid input share exit 2, and stdout tells them apart.
			if got := errors.ExitCodeFromError(err); got != errors.ExitInvalidInput {
				t.Errorf("exit code = %d, want %d", got, errors.ExitInvalidInput)
			}
		})
	}

	t.Run("notices are logged", func(t *testing.T) {
		logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
		if err := runMirrorCheck(t, io.Discard, "--mirror-list", file("warned.yaml"),
			"--pods", file("covered.json"), "--pods", file("empty.json")); err != nil {
			t.Fatalf("error = %v", err)
		}
		warned := loggingtest.FindRecord(t, logs.Bytes(),
			"mirror list discovery warned, so the component's images may print as missing")
		if warned["component"] != "gpu-operator" || warned["warning"] != "helm template failed" {
			t.Errorf("discovery record = %v, want the component and its warning", warned)
		}
		empty := loggingtest.FindRecord(t, logs.Bytes(), "input holds no container, so it adds nothing to the comparison")
		if empty["pods"] != file("empty.json") {
			t.Errorf("empty input record = %v, want pods %q", empty, file("empty.json"))
		}
	})
	t.Run("notice leaves out a credential", func(t *testing.T) {
		logs := loggingtest.CaptureJSON(t, slog.LevelWarn)
		if err := runMirrorCheck(t, io.Discard, check("covered.json", "--pods", file("empty.json?token=ZFAKESECRET"))...); err != nil {
			t.Fatalf("error = %v", err)
		}
		empty := loggingtest.FindRecord(t, logs.Bytes(), "input holds no container, so it adds nothing to the comparison")
		if want := "(not shown because it can carry a credential)"; empty["pods"] != want {
			t.Errorf("logged pods = %v, want %q", empty["pods"], want)
		}
	})
	t.Run("failed write", func(t *testing.T) {
		errorstest.WantError(t, runMirrorCheck(t, failingWriter{}, check("missing.json")...),
			errors.ErrCodeInternal, "write images")
	})
}
