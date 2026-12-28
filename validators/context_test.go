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

package validators

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/recipe"
	corev1 "k8s.io/api/core/v1"
)

func TestResolveNamespace(t *testing.T) {
	tests := []struct {
		name     string
		envKey   string
		envVal   string
		expected string
	}{
		{
			name:     "no env var returns default",
			expected: "default",
		},
		{
			name:     "AICR_NAMESPACE set returns its value",
			envKey:   "AICR_NAMESPACE",
			envVal:   "gpu-validation",
			expected: "gpu-validation",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Clear AICR_NAMESPACE for every subtest to ensure isolation.
			t.Setenv("AICR_NAMESPACE", "")

			if tt.envKey != "" {
				t.Setenv(tt.envKey, tt.envVal)
			}

			got := resolveNamespace()
			if got != tt.expected {
				t.Errorf("resolveNamespace() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestParseNodeSelectorEnv(t *testing.T) {
	tests := []struct {
		name     string
		envVal   string
		expected map[string]string
		wantErr  bool
	}{
		{
			name:     "env var unset returns nil",
			envVal:   "",
			expected: nil,
		},
		{
			name:     "single key=value pair",
			envVal:   "my-org/gpu-pool=true",
			expected: map[string]string{"my-org/gpu-pool": "true"},
		},
		{
			name:     "multiple key=value pairs",
			envVal:   "accelerator=h100,pool=gpu",
			expected: map[string]string{"accelerator": "h100", "pool": "gpu"},
		},
		{
			name:    "invalid format missing equals",
			envVal:  "invalidkey",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICR_NODE_SELECTOR", tt.envVal)
			got, err := parseNodeSelectorEnv()
			if (err != nil) != tt.wantErr {
				t.Errorf("parseNodeSelectorEnv() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if len(got) != len(tt.expected) {
					t.Errorf("parseNodeSelectorEnv() = %v, want %v", got, tt.expected)
					return
				}
				for k, want := range tt.expected {
					if got[k] != want {
						t.Errorf("parseNodeSelectorEnv()[%q] = %q, want %q", k, got[k], want)
					}
				}
			}
		})
	}
}

func TestParseTolerationEnv(t *testing.T) {
	tests := []struct {
		name     string
		envVal   string
		expected []corev1.Toleration
		wantErr  bool
	}{
		{
			name:     "env var unset returns nil",
			envVal:   "",
			expected: nil,
		},
		{
			name:   "key=value:effect toleration",
			envVal: "gpu-type=h100:NoSchedule",
			expected: []corev1.Toleration{
				{Key: "gpu-type", Value: "h100", Effect: corev1.TaintEffectNoSchedule, Operator: corev1.TolerationOpEqual},
			},
		},
		{
			name:   "key:effect toleration (exists operator)",
			envVal: "dedicated:NoExecute",
			expected: []corev1.Toleration{
				{Key: "dedicated", Effect: corev1.TaintEffectNoExecute, Operator: corev1.TolerationOpExists},
			},
		},
		{
			name:    "invalid format",
			envVal:  "badformat",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AICR_TOLERATIONS", tt.envVal)
			got, err := parseTolerationEnv()
			if (err != nil) != tt.wantErr {
				t.Errorf("parseTolerationEnv() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if !tt.wantErr {
				if len(got) != len(tt.expected) {
					t.Errorf("parseTolerationEnv() = %v, want %v", got, tt.expected)
					return
				}
				for i, want := range tt.expected {
					if got[i].Key != want.Key || got[i].Value != want.Value ||
						got[i].Effect != want.Effect || got[i].Operator != want.Operator {

						t.Errorf("parseTolerationEnv()[%d] = %+v, want %+v", i, got[i], want)
					}
				}
			}
		})
	}
}

func TestEnvOrDefault(t *testing.T) {
	tests := []struct {
		name     string
		key      string
		setVal   string
		setEnv   bool
		fallback string
		expected string
	}{
		{
			name:     "env var set returns its value",
			key:      "AICR_TEST_ENV_OR_DEFAULT",
			setVal:   "custom-value",
			setEnv:   true,
			fallback: "fallback-value",
			expected: "custom-value",
		},
		{
			name:     "env var not set returns fallback",
			key:      "AICR_TEST_ENV_OR_DEFAULT_UNSET",
			setEnv:   false,
			fallback: "fallback-value",
			expected: "fallback-value",
		},
		{
			name:     "env var set to empty returns fallback",
			key:      "AICR_TEST_ENV_OR_DEFAULT_EMPTY",
			setVal:   "",
			setEnv:   true,
			fallback: "fallback-value",
			expected: "fallback-value",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv(tt.key, tt.setVal)
			}

			got := envOrDefault(tt.key, tt.fallback)
			if got != tt.expected {
				t.Errorf("envOrDefault(%q, %q) = %q, want %q", tt.key, tt.fallback, got, tt.expected)
			}
		})
	}
}

func TestCheckTimeoutFromEnv(t *testing.T) {
	tests := []struct {
		name     string
		envVal   string
		setEnv   bool
		expected time.Duration
		wantWarn bool
	}{
		{
			name:     "unset returns default",
			setEnv:   false,
			expected: defaults.CheckExecutionTimeout,
		},
		{
			name:     "empty returns default",
			envVal:   "",
			setEnv:   true,
			expected: defaults.CheckExecutionTimeout,
		},
		{
			name:     "valid duration returns parsed value",
			envVal:   "30m",
			setEnv:   true,
			expected: 30 * time.Minute,
		},
		{
			name:     "malformed returns default with warn",
			envVal:   "zzz",
			setEnv:   true,
			expected: defaults.CheckExecutionTimeout,
			wantWarn: true,
		},
		{
			name:     "negative returns default with warn",
			envVal:   "-5m",
			setEnv:   true,
			expected: defaults.CheckExecutionTimeout,
			wantWarn: true,
		},
		{
			name:     "zero returns default with warn",
			envVal:   "0s",
			setEnv:   true,
			expected: defaults.CheckExecutionTimeout,
			wantWarn: true,
		},
	}

	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.setEnv {
				t.Setenv("AICR_CHECK_TIMEOUT", tt.envVal)
			} else {
				// t.Setenv automatically unsets on cleanup; explicitly clear
				// for the "unset" case so a parent-process value doesn't leak in.
				t.Setenv("AICR_CHECK_TIMEOUT", "")
			}

			var buf bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))

			got := checkTimeoutFromEnv()
			if got != tt.expected {
				t.Errorf("checkTimeoutFromEnv() = %v, want %v", got, tt.expected)
			}

			gotWarn := strings.Contains(buf.String(), "ignoring malformed AICR_CHECK_TIMEOUT")
			if gotWarn != tt.wantWarn {
				t.Errorf("warn emitted = %v, want %v (log output: %q)", gotWarn, tt.wantWarn, buf.String())
			}
		})
	}
}

// A recipe saved by an earlier release is validated as written, so the
// validation input can carry the earlier accelerator value. The checks key
// on the current one, so the input is read with it.
func TestLoadValidationInputReadsEarlierAcceleratorAsCurrent(t *testing.T) {
	tests := []struct {
		name  string
		given string
		want  recipe.CriteriaAcceleratorType
	}{
		{"the earlier value", "vr200", recipe.CriteriaAcceleratorVeraRubinNVL72},
		{"the current value", "vera-rubin-nvl72", recipe.CriteriaAcceleratorVeraRubinNVL72},
		{"another accelerator", "h100", recipe.CriteriaAcceleratorH100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "validation.yaml")
			doc := "config: {}\ncriteria:\n  service: rke2\n  accelerator: " + tt.given + "\n"
			if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
				t.Fatalf("setup: %v", err)
			}
			validation, err := loadValidationInput(path)
			if err != nil {
				t.Fatalf("loadValidationInput: %v", err)
			}
			if got := validation.Criteria.Accelerator; got != tt.want {
				t.Errorf("criteria.accelerator = %q, want %q", got, tt.want)
			}
		})
	}
}

// The scale phase runs without a snapshot, which the caller declares by
// setting AICR_SNAPSHOT_PATH to the empty string. Only that spelling means
// it: an unset variable is a check running outside a Job, which still wants
// the mounted default and must not silently lose the snapshot.
func TestLoadSnapshot(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "snapshot.yaml")
	if err := os.WriteFile(good, []byte("apiVersion: aicr.run/v1\nkind: Snapshot\n"), 0o600); err != nil {
		t.Fatalf("setup: %v", err)
	}

	tests := []struct {
		name    string
		set     bool
		path    string
		wantNil bool
		wantErr bool
	}{
		{name: "declared absent", set: true, path: "", wantNil: true},
		{name: "a readable snapshot", set: true, path: good},
		{name: "a path that does not exist", set: true, path: filepath.Join(dir, "missing.yaml"), wantErr: true},
		{name: "unset falls back to the mount, which is absent here", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.set {
				t.Setenv(snapshotPathEnv, tt.path)
			} else {
				// t.Setenv cannot unset; restore whatever the environment held.
				prev, had := os.LookupEnv(snapshotPathEnv)
				t.Cleanup(func() {
					if had {
						_ = os.Setenv(snapshotPathEnv, prev)
						return
					}
					_ = os.Unsetenv(snapshotPathEnv)
				})
				if err := os.Unsetenv(snapshotPathEnv); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
			snap, err := loadSnapshot()
			if (err != nil) != tt.wantErr {
				t.Fatalf("loadSnapshot error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if (snap == nil) != tt.wantNil {
				t.Errorf("snapshot nil = %v, want %v", snap == nil, tt.wantNil)
			}
		})
	}
}
