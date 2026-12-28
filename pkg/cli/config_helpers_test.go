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
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	aicrerrors "aicr.run/pkg/errors"
	"aicr.run/pkg/logging/loggingtest"

	"aicr.run/pkg/errors/errorstest"
)

// runWith builds a Command with the given Flags and runs it with args, calling
// the supplied capture function inside Action so tests can inspect the parsed
// command (cmd.IsSet, cmd.String, etc.) the same way real handlers do.
func runWith(t *testing.T, flags []cli.Flag, args []string, capture func(*cli.Command)) {
	t.Helper()
	cmd := &cli.Command{
		Name:  "t",
		Flags: flags,
		Action: func(_ context.Context, c *cli.Command) error {
			capture(c)
			return nil
		},
	}
	if err := cmd.Run(context.Background(), append([]string{"t"}, args...)); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestStringFlagOrConfig(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		flagDef  cli.Flag
		fallback string
		want     string
	}{
		{
			name:     "flag not set returns fallback",
			args:     []string{},
			flagDef:  &cli.StringFlag{Name: "x"},
			fallback: "from-config",
			want:     "from-config",
		},
		{
			name:     "flag set wins over fallback",
			args:     []string{"--x", "from-flag"},
			flagDef:  &cli.StringFlag{Name: "x"},
			fallback: "from-config",
			want:     "from-flag",
		},
		{
			name:     "default value does NOT count as set",
			args:     []string{},
			flagDef:  &cli.StringFlag{Name: "x", Value: "default"},
			fallback: "from-config",
			want:     "from-config", // critical: default-only must not mask config
		},
		{
			name:     "explicit value matching default still counts as set",
			args:     []string{"--x", "default"},
			flagDef:  &cli.StringFlag{Name: "x", Value: "default"},
			fallback: "from-config",
			want:     "default",
		},
		{
			name:     "no fallback no flag returns empty",
			args:     []string{},
			flagDef:  &cli.StringFlag{Name: "x"},
			fallback: "",
			want:     "",
		},
		{
			// Regression: when both the CLI flag and the config fallback
			// are empty, the flag's compile-time Value: default must
			// surface — not the empty string. Caught on `aicr validate`:
			// --namespace declares Value: "aicr-validation" but collapsed
			// to "" when --config did not set spec.validate.agent.namespace,
			// which crashed downstream namespace creation with
			// "name: Required value".
			name:     "no fallback no flag returns flag default value",
			args:     []string{},
			flagDef:  &cli.StringFlag{Name: "x", Value: "default"},
			fallback: "",
			want:     "default",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runWith(t, []cli.Flag{tt.flagDef}, tt.args, func(c *cli.Command) {
				if got := stringFlagOrConfig(c, "x", tt.fallback); got != tt.want {
					t.Errorf("got %q, want %q", got, tt.want)
				}
			})
		})
	}
}

// TestFlagOverrideLogWithholdsCredentials checks that the override log leaves
// out a value that can carry a credential and keeps the other one.
func TestFlagOverrideLogWithholdsCredentials(t *testing.T) {
	const (
		plain      = "https://git.example.com/org/repo"
		credential = "https://zuser:ZFAKESECRET@git.example.com/org/repo"
		withheld   = "(not shown because it can carry a credential)"
	)
	tests := []struct {
		name, flag, fallback     string
		wantOverride, wantConfig string
	}{
		{"config value with a credential", plain, credential, plain, withheld},
		{"flag value with a credential", credential, plain, withheld, plain},
		{"no credential", "from-flag", "from-config", "from-flag", "from-config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for name, get := range map[string]func(*cli.Command, string, string) string{
				"stringFlagOrConfig": stringFlagOrConfig, "explicitStringFlagOrConfig": explicitStringFlagOrConfig,
			} {
				logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
				runWith(t, []cli.Flag{&cli.StringFlag{Name: "x"}}, []string{"--x", tt.flag}, func(c *cli.Command) {
					if got := get(c, "x", tt.fallback); got != tt.flag {
						t.Errorf("%s = %q, want %q", name, got, tt.flag)
					}
				})
				rec := loggingtest.FindRecord(t, logs.Bytes(), "CLI flag overriding config value")
				if rec["override"] != tt.wantOverride || rec["config"] != tt.wantConfig {
					t.Errorf("%s logged override %v and config %v, want %q and %q",
						name, rec["override"], rec["config"], tt.wantOverride, tt.wantConfig)
				}
			}
		})
	}
}

func TestIntFlagOrConfig(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		flagDef  cli.Flag
		fallback int
		want     int
	}{
		{"flag not set returns fallback", []string{}, &cli.IntFlag{Name: "n"}, 5, 5},
		{"flag set overrides fallback", []string{"--n", "9"}, &cli.IntFlag{Name: "n"}, 5, 9},
		{"default zero does not count as set", []string{}, &cli.IntFlag{Name: "n", Value: 0}, 5, 5},
		{"explicit zero counts as set", []string{"--n", "0"}, &cli.IntFlag{Name: "n"}, 5, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runWith(t, []cli.Flag{tt.flagDef}, tt.args, func(c *cli.Command) {
				if got := intFlagOrConfig(c, "n", tt.fallback); got != tt.want {
					t.Errorf("got %d, want %d", got, tt.want)
				}
			})
		})
	}
}

func TestBoolFlagOrConfig(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		flagDefault bool
		fallback    bool
		want        bool
		wantLog     bool
	}{
		{name: "unset returns false fallback", fallback: false, want: false},
		{name: "unset returns true fallback", fallback: true, want: true},
		// A default fallback is what an absent --config yields, so it is not
		// reported as a config value being overridden.
		{name: "explicit true over default fallback", args: []string{"--b"}, fallback: false, want: true},
		{name: "explicit true matches true fallback", args: []string{"--b"}, fallback: true, want: true},
		{name: "explicit false over config true", args: []string{"--b=false"}, fallback: true, want: false, wantLog: true},
		{name: "explicit false over default-true fallback", args: []string{"--b=false"},
			flagDefault: true, fallback: true, want: false},
		{name: "explicit true over config false on default-true flag", args: []string{"--b"},
			flagDefault: true, fallback: false, want: true, wantLog: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs := loggingtest.CaptureJSON(t, slog.LevelInfo)
			runWith(t, []cli.Flag{&cli.BoolFlag{Name: "b", Value: tt.flagDefault}}, tt.args, func(c *cli.Command) {
				if got := boolFlagOrConfig(c, "b", tt.fallback); got != tt.want {
					t.Errorf("got %v, want %v", got, tt.want)
				}
			})
			if gotLog := strings.Contains(logs.String(), "CLI flag overriding config value"); gotLog != tt.wantLog {
				t.Errorf("override logged = %v, want %v; logs: %s", gotLog, tt.wantLog, logs)
			}
		})
	}
}

func TestStringSliceFlagOrConfig(t *testing.T) {
	flag := &cli.StringSliceFlag{Name: "s"}

	t.Run("unset returns fallback", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, nil, func(c *cli.Command) {
			got := stringSliceFlagOrConfig(c, "s", []string{"a", "b"})
			if len(got) != 2 || got[0] != "a" || got[1] != "b" {
				t.Errorf("got %v, want [a b]", got)
			}
		})
	})

	t.Run("CLI replaces fallback", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, []string{"--s", "x", "--s", "y"}, func(c *cli.Command) {
			got := stringSliceFlagOrConfig(c, "s", []string{"a", "b"})
			if len(got) != 2 || got[0] != "x" || got[1] != "y" {
				t.Errorf("got %v, want [x y] (CLI replaces, not appends)", got)
			}
		})
	})
}

func TestResolveNodeSelector(t *testing.T) {
	flag := &cli.StringSliceFlag{Name: "sel"}

	t.Run("unset returns copy of fallback", func(t *testing.T) {
		fallback := map[string]string{"role": "system"}
		runWith(t, []cli.Flag{flag}, nil, func(c *cli.Command) {
			got, err := resolveNodeSelector(c, "sel", fallback)
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if got["role"] != "system" {
				t.Errorf("got %v, want role=system", got)
			}
			// Mutating result must not mutate fallback (defensive copy).
			got["role"] = "modified"
			if fallback["role"] != "system" {
				t.Errorf("fallback was mutated")
			}
		})
	})

	t.Run("unset with nil fallback returns nil (preserves unset)", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, nil, func(c *cli.Command) {
			got, err := resolveNodeSelector(c, "sel", nil)
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if got != nil {
				t.Errorf("got %v, want nil (nil fallback must propagate)", got)
			}
		})
	})

	t.Run("unset with explicitly empty fallback returns non-nil empty map", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, nil, func(c *cli.Command) {
			got, err := resolveNodeSelector(c, "sel", map[string]string{})
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if got == nil {
				t.Errorf("got nil, want empty (non-nil) map (explicit-empty preserved)")
			}
			if len(got) != 0 {
				t.Errorf("got %v, want empty map", got)
			}
		})
	})

	t.Run("CLI parses and replaces fallback", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, []string{"--sel", "k=v"}, func(c *cli.Command) {
			got, err := resolveNodeSelector(c, "sel", map[string]string{"role": "system"})
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			if got["k"] != "v" {
				t.Errorf("missing k=v in %v", got)
			}
			if _, ok := got["role"]; ok {
				t.Errorf("CLI should replace, not merge: %v", got)
			}
		})
	})

	t.Run("malformed CLI selector returns error", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, []string{"--sel", "no-equals-sign"}, func(c *cli.Command) {
			_, err := resolveNodeSelector(c, "sel", nil)
			if err == nil {
				t.Errorf("expected error for malformed selector")
			}
		})
	})

	t.Run("invalid label names the flag", func(t *testing.T) {
		runWith(t, []cli.Flag{flag}, []string{"--sel", "bad key=v"}, func(c *cli.Command) {
			_, err := resolveNodeSelector(c, "sel", nil)
			if errorstest.ReportedCode(err) != aicrerrors.ErrCodeInvalidRequest {
				t.Fatalf("err = %v, want ErrCodeInvalidRequest", err)
			}
			if !strings.Contains(err.Error(), "invalid --sel") {
				t.Errorf("error %q must mention --sel", err.Error())
			}
		})
	})
}

func TestResolveDRAEvictionNodeLabelRejectsMalformedCLIValue(t *testing.T) {
	flag := &cli.StringFlag{Name: "dra-eviction-node-label"}
	var gotErr error
	runWith(t, []cli.Flag{flag}, []string{"--dra-eviction-node-label", "not-a-key-value-label"}, func(c *cli.Command) {
		_, gotErr = resolveDRAEvictionNodeLabel(c, nil)
	})

	if errorstest.ReportedCode(gotErr) != aicrerrors.ErrCodeInvalidRequest {
		t.Fatalf("resolveDRAEvictionNodeLabel() error = %v, want ErrCodeInvalidRequest", gotErr)
	}
}

// TestInputLogsWithholdCredentials checks that a command that reads a recipe
// or snapshot URL logs neither the URL nor its credential.
func TestInputLogsWithholdCredentials(t *testing.T) {
	const withheld = "(not shown because it can carry a credential)"
	const input = "http://zuser:ZFAKESECRET@127.0.0.1:1/input.json?token=ZFAKESECRET"
	run := func(cmd *cli.Command, args ...string) func() error {
		return func() error { return cmd.Run(t.Context(), append([]string{cmd.Name}, args...)) }
	}
	tests := []struct {
		msg   string
		attrs []string
		run   func() error
	}{
		{"loading recipe", []string{"uri"}, run(queryCmd(), "--recipe", input, "--selector", "components")},
		{"loading snapshot from", []string{"uri"}, run(recipeCmd(), "--snapshot", input)},
		{"loading recipe from file", []string{"path"}, run(mirrorCmd(), "list", "--recipe", input)},
		{"loading recipe", []string{"uri"}, run(validateCmd(), "--recipe", input, "--snapshot", input, "--no-cluster")},
		{"loading snapshot", []string{"uri"}, func() error {
			client, err := embeddedClient(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer client.Close()
			_, err = loadValidateSnapshot(t.Context(), nil, client, aicr.ValidateSettings{}, validateSharedResolved{}, input, "", "", true)
			return err
		}},
		{"snapshot diff", []string{"baseline", "target"}, run(diffCmd(), "--baseline", input, "--target", input)},
		{"upgrade check", []string{"from", "to"}, run(upgradeCheckCmd(), "--from", input, "--to", input)},
	}
	for _, tt := range tests {
		t.Run(tt.msg, func(t *testing.T) {
			logs := loggingtest.CaptureJSON(t, slog.LevelDebug)
			err := tt.run()
			if err == nil {
				t.Fatal("the read of an unreachable URL succeeded")
			}
			rec := loggingtest.FindRecord(t, logs.Bytes(), tt.msg)
			for _, attr := range tt.attrs {
				if rec[attr] != withheld {
					t.Errorf("logged %s = %v, want %q", attr, rec[attr], withheld)
				}
			}
			if text := err.Error() + logs.String(); strings.Contains(text, "ZFAKESECRET") {
				t.Errorf("the error or a log line holds the credential:\n%s", text)
			}
		})
	}
}
