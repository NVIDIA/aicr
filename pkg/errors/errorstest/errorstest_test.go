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

package errorstest

import (
	stderrors "errors"
	"fmt"
	"testing"

	"aicr.run/pkg/errors"
)

func TestReportedCode(t *testing.T) {
	unavailable := errors.New(errors.ErrCodeUnavailable, "apiserver is down")

	tests := []struct {
		name string
		err  error
		want errors.ErrorCode
	}{
		{"nil", nil, ""},
		{"unstructured", stderrors.New("plain"), ""},
		{"structured", unavailable, errors.ErrCodeUnavailable},
		{"outermost wins over a buried code", errors.Wrap(errors.ErrCodeInternal, "flattened", unavailable), errors.ErrCodeInternal},
		{"sees through fmt.Errorf", fmt.Errorf("context: %w", unavailable), errors.ErrCodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ReportedCode(tt.err); got != tt.want {
				t.Errorf("ReportedCode() = %q, want %q", got, tt.want)
			}
		})
	}
}

type recordingTB struct {
	testing.TB
	errorfs int
}

func (r *recordingTB) Helper()               {}
func (r *recordingTB) Errorf(string, ...any) { r.errorfs++ }

func TestWantReportedCode(t *testing.T) {
	buried := errors.Wrap(errors.ErrCodeInternal, "flattened", errors.New(errors.ErrCodeUnavailable, "down"))

	// errors.Is matches the buried code, so it cannot assert the reported one.
	if !stderrors.Is(buried, errors.New(errors.ErrCodeUnavailable, "")) {
		t.Fatal("precondition: errors.Is should match a buried code")
	}

	rec := &recordingTB{TB: t}
	WantReportedCode(rec, buried, errors.ErrCodeUnavailable)
	if rec.errorfs == 0 {
		t.Error("WantReportedCode passed on a code buried under a different outer code")
	}

	rec = &recordingTB{TB: t}
	WantReportedCode(rec, buried, errors.ErrCodeInternal)
	if rec.errorfs != 0 {
		t.Error("WantReportedCode failed on the outermost code")
	}
}

func TestWantError(t *testing.T) {
	err := errors.New(errors.ErrCodeNotFound, "gpu missing")
	tests := []struct {
		name        string
		err         error
		code        errors.ErrorCode
		substr      string
		wantErrorfs int
	}{
		{"matches", err, errors.ErrCodeNotFound, "gpu", 0},
		{"nil error", nil, errors.ErrCodeNotFound, "gpu", 1},
		{"other code", err, errors.ErrCodeInternal, "gpu", 1},
		{"code buried under another", errors.Wrap(errors.ErrCodeInternal, "lookup", err), errors.ErrCodeNotFound, "gpu", 1},
		{"empty code passes on an unstructured error", stderrors.New("gpu missing"), "", "gpu", 0},
		{"empty code fails on a coded error", err, "", "gpu", 1},
		{"substring not in message", err, errors.ErrCodeNotFound, "cpu", 1},
		{"other code and missing substring both reported", err, errors.ErrCodeInternal, "cpu", 2},
		{"substring in the code prefix", err, errors.ErrCodeNotFound, "[NOT_FOUND]", 0},
		{"substring in a wrapped cause", errors.Wrap(errors.ErrCodeNotFound, "lookup", stderrors.New("gpu missing")), errors.ErrCodeNotFound, "gpu missing", 0},
		{"empty substring passes on a matching code", err, errors.ErrCodeNotFound, "", 0},
		{"empty substring still checks the code", err, errors.ErrCodeInternal, "", 1},
		{"empty substring still needs an error", nil, "", "", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := &recordingTB{TB: t}
			WantError(rec, tt.err, tt.code, tt.substr)
			if rec.errorfs != tt.wantErrorfs {
				t.Errorf("WantError() reported %d failures, want %d", rec.errorfs, tt.wantErrorfs)
			}
		})
	}
}
