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

package snapshotter

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"aicr.run/pkg/logging/loggingtest"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func gpuNode() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "gpu-node-1",
			Labels: map[string]string{
				"nvidia.com/gpu.present": "true",
			},
		},
	}
}

const restrictedRequireGPUWarning = "--require-gpu no longer disables GPU node auto-targeting"

func TestDeprecationAnchorsResolve(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "user", "deprecations.md"))
	if err != nil {
		t.Fatal(err)
	}
	drop := regexp.MustCompile(`[^a-z0-9 _-]`)
	slugs := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		if heading, ok := strings.CutPrefix(line, "### "); ok {
			slugs[strings.ReplaceAll(drop.ReplaceAllString(strings.ToLower(heading), ""), " ", "-")] = true
		}
	}
	for _, anchor := range []string{restrictedRequireGPUAnchor, networkTopologySkipNotice.Anchor} {
		if !slugs[anchor] {
			t.Errorf("no deprecations.md heading has anchor %q", anchor)
		}
	}
}

func TestMaybeInjectGPUNodeSelector(t *testing.T) {
	ctx := context.Background()

	t.Run("injects selector when GPU nodes exist and no constraints set", func(t *testing.T) {
		clientset := fake.NewClientset(gpuNode())
		cfg := &AgentConfig{}

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if !injected {
			t.Error("expected injection to occur")
		}
		if len(cfg.NodeSelector) == 0 {
			t.Fatal("NodeSelector should be set after injection")
		}
		if cfg.NodeSelector["nvidia.com/gpu.present"] != "true" {
			t.Errorf("NodeSelector[nvidia.com/gpu.present] = %q, want %q",
				cfg.NodeSelector["nvidia.com/gpu.present"], "true")
		}
	})

	t.Run("injects selector in privileged mode without RequireGPU", func(t *testing.T) {
		clientset := fake.NewClientset(gpuNode())
		cfg := &AgentConfig{Privileged: true}
		logs := loggingtest.CaptureText(t, slog.LevelInfo)

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if !injected {
			t.Error("expected injection in privileged mode without RequireGPU")
		}
		if cfg.NodeSelector["nvidia.com/gpu.present"] != "true" {
			t.Errorf("NodeSelector[nvidia.com/gpu.present] = %q, want %q",
				cfg.NodeSelector["nvidia.com/gpu.present"], "true")
		}
		if strings.Contains(logs.String(), restrictedRequireGPUWarning) {
			t.Errorf("logs = %q, want no restricted --require-gpu warning", logs.String())
		}
	})

	t.Run("no-op when GPU nodes exist but NodeSelector already set", func(t *testing.T) {
		clientset := fake.NewClientset(gpuNode())
		existing := map[string]string{"kubernetes.io/hostname": "my-gpu-node"}
		cfg := &AgentConfig{NodeSelector: existing}

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if injected {
			t.Error("expected no injection when NodeSelector already set")
		}
		if cfg.NodeSelector["kubernetes.io/hostname"] != "my-gpu-node" {
			t.Error("existing NodeSelector should be preserved")
		}
	})

	t.Run("no-op when RequireGPU is true in privileged mode", func(t *testing.T) {
		clientset := fake.NewClientset(gpuNode())
		cfg := &AgentConfig{RequireGPU: true, Privileged: true}

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if injected {
			t.Error("expected no injection when RequireGPU is set in privileged mode")
		}
		if len(cfg.NodeSelector) != 0 {
			t.Error("NodeSelector should remain empty")
		}
	})

	t.Run("injects selector when RequireGPU is true in restricted mode", func(t *testing.T) {
		clientset := fake.NewClientset(gpuNode())
		cfg := &AgentConfig{RequireGPU: true, Privileged: false}
		logs := loggingtest.CaptureText(t, slog.LevelInfo)

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if !injected {
			t.Error("expected injection when RequireGPU is set in restricted mode")
		}
		if cfg.NodeSelector["nvidia.com/gpu.present"] != "true" {
			t.Errorf("NodeSelector[nvidia.com/gpu.present] = %q, want %q",
				cfg.NodeSelector["nvidia.com/gpu.present"], "true")
		}
		for _, want := range []string{
			"level=WARN",
			restrictedRequireGPUWarning,
			"choose the agent's node with --node-selector, spec.snapshot.agent.nodeSelector, or AgentConfig.NodeSelector",
			"deprecations.md#" + restrictedRequireGPUAnchor,
		} {
			if !strings.Contains(logs.String(), want) {
				t.Errorf("logs = %q, want them to contain %q", logs.String(), want)
			}
		}
	})

	t.Run("no-op when RuntimeClassName is set", func(t *testing.T) {
		clientset := fake.NewClientset(gpuNode())
		cfg := &AgentConfig{RuntimeClassName: "nvidia"}

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if injected {
			t.Error("expected no injection when RuntimeClassName is set")
		}
		if len(cfg.NodeSelector) != 0 {
			t.Error("NodeSelector should remain empty")
		}
	})

	t.Run("no-op when no GPU nodes exist (pre-Operator cluster)", func(t *testing.T) {
		clientset := fake.NewClientset()
		cfg := &AgentConfig{}

		injected := maybeInjectGPUNodeSelector(ctx, clientset, cfg)

		if injected {
			t.Error("expected no injection when no GPU nodes found")
		}
		if len(cfg.NodeSelector) != 0 {
			t.Error("NodeSelector should remain empty when no GPU nodes")
		}
	})
}
