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

package main

import (
	"bytes"
	"context"
	stderrors "errors"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestParseOptions(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    options
		wantErr bool
	}{
		{"no flags", nil, options{}, false},
		{"single-dash flags", []string{"-dry-run", "-yes"}, options{dryRun: true, assumeYes: true}, false},
		{"short flags", []string{"-n", "-y"}, options{dryRun: true, assumeYes: true}, false},
		{"long flags", []string{"--dry-run", "--yes", "--keep-crds", "--keep-namespaces"},
			options{dryRun: true, assumeYes: true, keepCRDs: true, keepNamespaces: true}, false},
		{"repeated and comma-separated exclusions",
			[]string{"--exclude-ns", "skyhook,gpu-operator", "--exclude-ns", "nvsentinel", "--exclude-crd", "skyhook.nvidia.com"},
			options{excludeNS: []string{"skyhook", "gpu-operator", "nvsentinel"}, excludeCRD: []string{"skyhook.nvidia.com"}}, false},
		{"padded tokens are trimmed and empties dropped",
			[]string{"--exclude-ns", " skyhook , gpu-operator ,,", "--exclude-crd=skyhook.nvidia.com, nodewright.nvidia.com"},
			options{excludeNS: []string{"skyhook", "gpu-operator"}, excludeCRD: []string{"skyhook.nvidia.com", "nodewright.nvidia.com"}}, false},
		{"bundle directory", []string{"--bundle", "./bundles"}, options{bundleDir: "./bundles"}, false},
		{"flag-shaped bundle argument", []string{"--bundle", "--yes"}, options{}, true},
		{"empty bundle argument", []string{"--bundle="}, options{}, true},
		{"missing exclusion argument", []string{"--exclude-ns"}, options{}, true},
		{"flag-shaped exclusion argument", []string{"--exclude-ns", "--yes"}, options{}, true},
		{"flag-shaped crd argument", []string{"--exclude-crd", "-yes"}, options{}, true},
		{"unknown flag", []string{"--force"}, options{}, true},
		{"positional argument", []string{"--yes", "extra"}, options{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseOptions(tt.args, io.Discard)
			if tt.wantErr {
				errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
				return
			}
			if err != nil {
				t.Fatalf("parseOptions(%q) error = %v", tt.args, err)
			}
			if got.dryRun != tt.want.dryRun || got.assumeYes != tt.want.assumeYes ||
				got.keepCRDs != tt.want.keepCRDs || got.keepNamespaces != tt.want.keepNamespaces ||
				got.bundleDir != tt.want.bundleDir {

				t.Errorf("parseOptions(%q) flags = %+v, want %+v", tt.args, got, tt.want)
			}
			if !slices.Equal(got.excludeNS, tt.want.excludeNS) {
				t.Errorf("excludeNS = %q, want %q", got.excludeNS, tt.want.excludeNS)
			}
			if !slices.Equal(got.excludeCRD, tt.want.excludeCRD) {
				t.Errorf("excludeCRD = %q, want %q", got.excludeCRD, tt.want.excludeCRD)
			}
		})
	}
}

func TestParseOptionsHelp(t *testing.T) {
	var stderr bytes.Buffer
	_, err := parseOptions([]string{"--help"}, &stderr)
	if !stderrors.Is(err, flag.ErrHelp) {
		t.Fatalf("error = %v, want flag.ErrHelp", err)
	}
	if !strings.Contains(stderr.String(), "Usage: go run ./tools/cleanup") {
		t.Errorf("help output missing usage:\n%s", stderr.String())
	}
}

func TestRunRejectsBadFlagsBeforeContactingACluster(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want int
	}{
		{"help", []string{"-h"}, errors.ExitSuccess},
		{"flag-shaped argument", []string{"--exclude-ns", "--yes"}, errors.ExitInvalidInput},
		{"positional argument", []string{"now"}, errors.ExitInvalidInput},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			log := slog.New(slog.NewTextHandler(&stderr, nil))
			if got := run(context.Background(), tt.args, strings.NewReader(""), &stdout, &stderr, log); got != tt.want {
				t.Errorf("run(%q) = %d, want %d\nstderr:\n%s", tt.args, got, tt.want, stderr.String())
			}
		})
	}
}

type kubeConfig = clientcmd.ClientConfig

// unreadableConfig is a kubeconfig that fails to load.
type unreadableConfig struct{ kubeConfig }

func (unreadableConfig) RawConfig() (clientcmdapi.Config, error) {
	return clientcmdapi.Config{}, errors.New(errors.ErrCodeNotFound, "no kubeconfig")
}

func TestContextName(t *testing.T) {
	tests := []struct {
		name string
		cfg  clientcmd.ClientConfig
		want string
	}{
		{"current context set", clientcmd.NewDefaultClientConfig(clientcmdapi.Config{CurrentContext: "staging"}, nil), "staging"},
		{"no current context", clientcmd.NewDefaultClientConfig(clientcmdapi.Config{}, nil), ""},
		{"kubeconfig fails to load", unreadableConfig{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := contextName(tt.cfg); got != tt.want {
				t.Errorf("contextName() = %q, want %q", got, tt.want)
			}
		})
	}
}

// writeKubeconfig writes a kubeconfig to path whose context, cluster and user
// are all named name.
func writeKubeconfig(t *testing.T, path, name string) {
	t.Helper()
	cfg := clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{name: {Server: "https://" + name + ".example:6443"}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{name: {Token: name + "-token"}},
		Contexts:       map[string]*clientcmdapi.Context{name: {Cluster: name, AuthInfo: name}},
		CurrentContext: name,
	}
	if err := clientcmd.WriteToFile(cfg, path); err != nil {
		t.Fatalf("write kubeconfig %s: %v", path, err)
	}
}

func TestKubeTarget(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	writeKubeconfig(t, first, "first")
	writeKubeconfig(t, second, "second")
	sep := string(filepath.ListSeparator)

	tests := []struct {
		name        string
		env         string
		wantPath    string
		wantMerged  []string
		wantContext string
	}{
		{"single file", first, first, nil, "first"},
		{"multi-file KUBECONFIG with leading whitespace", " " + first + sep + second, "", []string{first, second}, "first"},
		{"in-cluster", "", "", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("KUBECONFIG", tt.env)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)

			path, merged, kubeContext := kubeTarget()
			if path != tt.wantPath || !slices.Equal(merged, tt.wantMerged) || kubeContext != tt.wantContext {
				t.Errorf("kubeTarget() = %q, %q, %q, want %q, %q, %q",
					path, merged, kubeContext, tt.wantPath, tt.wantMerged, tt.wantContext)
			}
		})
	}
}

func TestExportHelmTarget(t *testing.T) {
	t.Setenv("KUBECONFIG", " /a:/b")
	t.Setenv(helmAPIServerEnv, "https://other-cluster:6443")
	if err := exportHelmTarget(nil); err != nil {
		t.Fatalf("exportHelmTarget(nil) error = %v", err)
	}
	if got := os.Getenv("KUBECONFIG"); got != " /a:/b" {
		t.Errorf("exportHelmTarget(nil) changed KUBECONFIG to %q", got)
	}
	if got, set := os.LookupEnv(helmAPIServerEnv); set {
		t.Errorf("exportHelmTarget(nil) left %s = %q", helmAPIServerEnv, got)
	}
	if err := exportHelmTarget([]string{"/a", "/b"}); err != nil {
		t.Fatalf("exportHelmTarget() error = %v", err)
	}
	if got, want := os.Getenv("KUBECONFIG"), "/a"+string(filepath.ListSeparator)+"/b"; got != want {
		t.Errorf("KUBECONFIG = %q, want %q", got, want)
	}
}

func TestPrompt(t *testing.T) {
	tests := []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{"Y\n", true},
		{"  y  \n", true},
		{"yes\n", false},
		{"n\n", false},
		{"\n", false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(strings.TrimSpace(tt.input), func(t *testing.T) {
			var out bytes.Buffer
			if got := newPrompt(strings.NewReader(tt.input), &out)(context.Background(), "Proceed?"); got != tt.want {
				t.Errorf("prompt(%q) = %v, want %v", tt.input, got, tt.want)
			}
			if out.String() != "Proceed? (y/N): " {
				t.Errorf("prompt wrote %q", out.String())
			}
		})
	}
}

func TestPromptReturnsWhenCanceled(t *testing.T) {
	in, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	var out bytes.Buffer
	ask := newPrompt(in, &out)
	answered := make(chan bool, 1)
	go func() { answered <- ask(ctx, "Proceed?") }()

	cancel()
	select {
	case got := <-answered:
		if got {
			t.Error("canceled prompt answered yes")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("prompt did not return after its context was canceled")
	}
	if out.String() != "Proceed? (y/N): \n" {
		t.Errorf("prompt wrote %q", out.String())
	}
}

// newCleaner builds clients from a kubeconfig without contacting the
// cluster, so its wiring is checked here against a fake one.
func TestNewCleanerWiring(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "config")
	writeKubeconfig(t, kubeconfig, "test")
	t.Setenv("KUBECONFIG", kubeconfig)
	t.Setenv(helmAPIServerEnv, "") // newCleaner unsets it; this restores it after the test
	bundleDir := writeBundle(t, "helm", bundleOnlyReleases()...)

	tests := []struct {
		name   string
		opts   options
		bundle bool
	}{
		{"registry", options{}, false},
		{"bundle", options{bundleDir: bundleDir}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := newCleaner(context.Background(), tt.opts, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				t.Fatalf("newCleaner() error = %v", err)
			}
			if c.helmListRetryWait != defaults.ClusterCleanupHelmListRetryWait {
				t.Errorf("helmListRetryWait = %v, want %v", c.helmListRetryWait, defaults.ClusterCleanupHelmListRetryWait)
			}
			if c.namespaceWait != defaults.ClusterCleanupNamespaceDeleteWait {
				t.Errorf("namespaceWait = %v, want %v", c.namespaceWait, defaults.ClusterCleanupNamespaceDeleteWait)
			}
			if c.readRecords == nil {
				t.Error("readRecords is nil")
			}
			if len(c.components) == 0 {
				t.Error("components is empty, so the release record check attributes nothing")
			}
			if _, found := slices.BinarySearch(c.recordNamespaces, defaults.ValidationNamespace); !found {
				t.Errorf("recordNamespaces %q lack %s", c.recordNamespaces, defaults.ValidationNamespace)
			}
			if got := c.bundle != nil; got != tt.bundle {
				t.Errorf("bundle set = %v, want %v", got, tt.bundle)
			}
			if tt.bundle {
				if c.readReleases == nil {
					t.Error("readReleases is nil under --bundle, so cleanup holds no dual-driver release")
				}
				if _, found := slices.BinarySearch(c.recordNamespaces, "team-net"); !found {
					t.Errorf("recordNamespaces %q lack the bundle-only namespace team-net", c.recordNamespaces)
				}
			}
		})
	}
}
