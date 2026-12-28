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

package trustpolicy

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

// A FIFO with no writer blocks the open in the kernel, as a hung mount does.
func TestLoadReturnsWhenContextEndsOnAFIFOWithoutAWriter(t *testing.T) {
	fifo := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "fifo")
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		// Releases the abandoned open so its goroutine ends.
		t.Cleanup(func() {
			if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = w.Close()
			}
		})
		return path
	}
	policyFile := fifo
	keyFile := func(t *testing.T) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "policy.yaml")
		writeFile(t, path, []byte(signerPolicy("{class: partner, key: {publicKey: '"+fifo(t)+"'}}")))
		return path
	}
	deadline := func(parent context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(parent, 200*time.Millisecond)
	}
	canceled := func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		timer := time.AfterFunc(200*time.Millisecond, cancel)
		return ctx, func() { timer.Stop(); cancel() }
	}

	tests := []struct {
		name    string
		path    func(*testing.T) string
		context func(context.Context) (context.Context, context.CancelFunc)
		want    errors.ErrorCode
	}{
		{"policy deadline", policyFile, deadline, errors.ErrCodeTimeout},
		{"policy canceled", policyFile, canceled, errors.ErrCodeCanceled},
		{"public key deadline", keyFile, deadline, errors.ErrCodeTimeout},
		{"public key canceled", keyFile, canceled, errors.ErrCodeCanceled},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := tt.path(t)
			ctx, cancel := tt.context(t.Context())
			defer cancel()

			done := make(chan error, 1)
			go func() {
				_, err := Load(ctx, path)
				done <- err
			}()
			select {
			case err := <-done:
				errorstest.WantReportedCode(t, err, tt.want)
			case <-time.After(5 * time.Second):
				t.Fatal("Load() still blocked 5s after it was called")
			}
		})
	}
}
