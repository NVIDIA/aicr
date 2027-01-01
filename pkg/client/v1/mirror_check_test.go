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

package aicr_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

func TestMirrorCheck(t *testing.T) {
	const digest = "sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml": []byte("images: [example.com/op/a:1, example.com/op/b:1@" + digest + "]\n" +
			"components:\n  - {component: op, type: helm, images: [example.com/op/a:1], warnings: [boom]}\n" +
			"  - {component: quiet, type: helm, images: []}\n"),
		"pods.json": []byte(`{"items": [{"kind": "Pod", "spec": {"containers": [` +
			`{"image": "example.com/op/a:1"}, {"image": "example.com/op/b:1"}, {"image": "example.com/op/c:1"}]}}]}`),
		"empty.json": []byte(`{"items": []}`),
	})
	empty := filepath.Join(dir, "empty.json")
	req := aicr.MirrorCheckRequest{
		MirrorList: filepath.Join(dir, "mirror.yaml"),
		Pods:       []string{filepath.Join(dir, "pods.json"), empty},
	}
	client := newVerifyClient(t)

	got, err := client.MirrorCheck(t.Context(), req)
	if err != nil {
		t.Fatalf("MirrorCheck() error = %v", err)
	}
	want := &aicr.MirrorCheckReport{
		Images: []aicr.MirrorImageCoverage{
			{Image: "example.com/op/a:1", Coverage: aicr.MirrorCovered},
			{Image: "example.com/op/b:1", Coverage: aicr.MirrorMismatch,
				Reason: "listed with a digest, so whether the mirror serves the tag depends on the mirror tool"},
			{Image: "example.com/op/c:1", Coverage: aicr.MirrorMissing},
		},
		EmptyPods: []string{empty},
		ListWarnings: []aicr.MirrorComponent{
			{Component: "op", Type: "helm", Images: []string{"example.com/op/a:1"}, Warnings: []string{"boom"}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MirrorCheck() = %+v, want %+v", got, want)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = client.MirrorCheck(canceled, req); errorstest.ReportedCode(err) != errors.ErrCodeCanceled {
		t.Errorf("MirrorCheck(canceled) error = %v, want ErrCodeCanceled", err)
	}

	var nilClient *aicr.Client
	for _, tt := range []struct {
		name   string
		client *aicr.Client
		ctx    context.Context
		req    aicr.MirrorCheckRequest
	}{
		{name: "nil client", client: nilClient, ctx: t.Context(), req: req},
		{name: "nil context", client: client, req: req},
		{name: "closed client", client: newClosedClient(t), ctx: t.Context(), req: req},
		{name: "no files", client: client, ctx: t.Context()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			report, err := tt.client.MirrorCheck(tt.ctx, tt.req)
			if report != nil || errorstest.ReportedCode(err) != errors.ErrCodeInvalidRequest {
				t.Errorf("MirrorCheck() = %v, %v, want ErrCodeInvalidRequest", report, err)
			}
		})
	}
}

func TestMirrorCheckReportFailsRun(t *testing.T) {
	report := func(coverage ...aicr.MirrorCoverage) *aicr.MirrorCheckReport {
		r := &aicr.MirrorCheckReport{}
		for _, c := range coverage {
			r.Images = append(r.Images, aicr.MirrorImageCoverage{Coverage: c})
		}
		return r
	}
	tests := []struct {
		name       string
		report     *aicr.MirrorCheckReport
		wantStrict bool // failOnMismatch set
		wantLoose  bool // failOnMismatch not set
	}{
		{name: "nil report", report: nil, wantStrict: true, wantLoose: true},
		{name: "unset coverage", report: report(""), wantStrict: true, wantLoose: true},
		{name: "covered", report: report(aicr.MirrorCovered)},
		{name: "mismatch", report: report(aicr.MirrorCovered, aicr.MirrorMismatch), wantStrict: true},
		{name: "missing", report: report(aicr.MirrorCovered, aicr.MirrorMissing), wantStrict: true, wantLoose: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.report.FailsRun(true); got != tt.wantStrict {
				t.Errorf("FailsRun(true) = %t, want %t", got, tt.wantStrict)
			}
			if got := tt.report.FailsRun(false); got != tt.wantLoose {
				t.Errorf("FailsRun(false) = %t, want %t", got, tt.wantLoose)
			}
		})
	}
}
