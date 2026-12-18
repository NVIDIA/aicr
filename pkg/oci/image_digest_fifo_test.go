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

package oci

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	apperrors "aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// credentialFIFO makes a named pipe at path and, at cleanup, opens it for
// writing so a read still waiting on it returns and its goroutine ends.
func credentialFIFO(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	t.Cleanup(func() {
		if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})
}

// TestLoadCredentialConfigRejectsFilesThatAreNotRegular checks that a
// credential location holding a named pipe or a device is an error. The file
// is not opened and no later location is read in its place.
func TestLoadCredentialConfigRejectsFilesThatAreNotRegular(t *testing.T) {
	const authFile = `{"auths":{"registry.example.com":{"auth":"YXV0aC1maWxlOnNlY3JldA=="}}}`
	tests := []struct {
		name  string
		setup func(t *testing.T, dir string)
	}{
		{name: "config.json that is a named pipe", setup: func(t *testing.T, dir string) {
			credentialFIFO(t, filepath.Join(dir, "config.json"))
			t.Setenv("DOCKER_CONFIG", dir)
			auth := filepath.Join(t.TempDir(), "auth.json")
			writeTestFile(t, auth, []byte(authFile))
			t.Setenv("REGISTRY_AUTH_FILE", auth)
		}},
		{name: "REGISTRY_AUTH_FILE that is a named pipe", setup: func(t *testing.T, dir string) {
			credentialFIFO(t, filepath.Join(dir, "auth.json"))
			t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(dir, "auth.json"))
			runtime := t.TempDir()
			writeTestFile(t, filepath.Join(runtime, "containers", "auth.json"), []byte(authFile))
			t.Setenv("XDG_RUNTIME_DIR", runtime)
		}},
		{name: "REGISTRY_AUTH_FILE that links to a named pipe", setup: func(t *testing.T, dir string) {
			credentialFIFO(t, filepath.Join(dir, "auth.fifo"))
			if err := os.Symlink(filepath.Join(dir, "auth.fifo"), filepath.Join(dir, "auth.json")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
			t.Setenv("REGISTRY_AUTH_FILE", filepath.Join(dir, "auth.json"))
		}},
		{name: "REGISTRY_AUTH_FILE that is a device", setup: func(t *testing.T, _ string) {
			t.Setenv("REGISTRY_AUTH_FILE", os.DevNull)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateRegistryCredentials(t)
			t.Setenv("DOCKER_CONFIG", t.TempDir())
			tt.setup(t, t.TempDir())
			type loaded struct {
				cf    *credentialConfig
				found bool
				err   error
			}
			done := make(chan loaded, 1)
			go func() {
				cf, found, err := loadCredentialConfig()
				done <- loaded{cf: cf, found: found, err: err}
			}()
			var got loaded
			select {
			case got = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("loadCredentialConfig() blocked opening the file")
			}
			if got.found || got.cf != nil {
				t.Errorf("loadCredentialConfig() = %v, %v, want no configuration", got.cf, got.found)
			}
			errorstest.WantError(t, got.err, apperrors.ErrCodeInvalidRequest, "not a regular file")
		})
	}
}
