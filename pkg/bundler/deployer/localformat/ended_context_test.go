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

package localformat

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestBuildKustomizeEndedContext(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), 0)
	defer stop()
	_, err := buildKustomize(canceled, t.TempDir())
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	_, err = buildKustomize(expired, t.TempDir())
	errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
}

// TestCLIChartPullerEndedContext covers a pull whose helm is killed, which
// exits with "signal: killed" for a cancellation and for a passed deadline.
func TestCLIChartPullerEndedContext(t *testing.T) {
	for _, tt := range []struct {
		name string
		end  func(context.Context) (context.Context, context.CancelFunc)
		want errors.ErrorCode
	}{
		{"canceled", func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(200*time.Millisecond, cancel)
			return ctx, cancel
		}, errors.ErrCodeCanceled},
		{"expired", func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 200*time.Millisecond)
		}, errors.ErrCodeTimeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stub := filepath.Join(t.TempDir(), "helm")
			if err := os.WriteFile(stub, []byte("#!/bin/sh\nexec sleep 30\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := tt.end(t.Context())
			defer cancel()
			_, _, _, err := (&CLIChartPuller{HelmBin: stub}).Pull(ctx, //nolint:dogsled // Pull's 4-value return is fixed by the ChartPuller interface.
				Component{Name: "demo", ChartName: "demo", Version: "1.0.0", Repository: "oci://93.184.216.34/charts", IsOCI: true})
			errorstest.WantReportedCode(t, err, tt.want)
		})
	}
}

// TestCheckEgressPolicyEndedLookup covers a context that ends during the
// lookup of the repository host.
func TestCheckEgressPolicyEndedLookup(t *testing.T) {
	for end, want := range map[error]errors.ErrorCode{
		context.Canceled:         errors.ErrCodeCanceled,
		context.DeadlineExceeded: errors.ErrCodeUnavailable,
	} {
		t.Run(end.Error(), func(t *testing.T) {
			withMockResolver(t, func(context.Context, string) ([]net.IP, error) {
				return nil, &net.DNSError{UnwrapErr: end, Err: end.Error()}
			})
			errorstest.WantReportedCode(t, checkEgressPolicy(t.Context(), "https://charts.example.com"), want)
		})
	}
}

// TestFetchIndexCanceledLookup checks that the index fetch does not retry a
// canceled lookup.
func TestFetchIndexCanceledLookup(t *testing.T) {
	lookups := 0
	withMockResolver(t, func(context.Context, string) ([]net.IP, error) {
		lookups++
		return nil, &net.DNSError{UnwrapErr: context.Canceled, Err: context.Canceled.Error()}
	})
	_, err := defaultFetchIndexYAML(t.Context(), "https://charts.example.com/index.yaml")
	errorstest.WantReportedCode(t, err, errors.ErrCodeCanceled)
	if lookups != 1 {
		t.Errorf("lookups = %d, want 1", lookups)
	}
}
