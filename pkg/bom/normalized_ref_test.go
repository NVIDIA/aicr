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

package bom

import (
	stderrors "errors"
	"testing"

	"github.com/distribution/reference"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestParseNormalizedImageRef(t *testing.T) {
	const d = "sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
	tests := []struct {
		name string
		ref  string
		want NormalizedImageRef
	}{
		{
			name: "Docker Hub short name",
			ref:  "nginx:1.25",
			want: NormalizedImageRef{Normalized: "docker.io/library/nginx:1.25",
				Name: "docker.io/library/nginx", Tag: "1.25"},
		},
		{
			name: "Docker Hub short name, fully qualified",
			ref:  "docker.io/library/nginx:1.25",
			want: NormalizedImageRef{Normalized: "docker.io/library/nginx:1.25",
				Name: "docker.io/library/nginx", Tag: "1.25"},
		},
		{
			name: "Docker Hub name with a namespace",
			ref:  "bitnami/redis:7.2",
			want: NormalizedImageRef{Normalized: "docker.io/bitnami/redis:7.2",
				Name: "docker.io/bitnami/redis", Tag: "7.2"},
		},
		{
			name: "Docker Hub name with a namespace, fully qualified",
			ref:  "docker.io/bitnami/redis:7.2",
			want: NormalizedImageRef{Normalized: "docker.io/bitnami/redis:7.2",
				Name: "docker.io/bitnami/redis", Tag: "7.2"},
		},
		{
			name: "legacy Docker Hub host",
			ref:  "index.docker.io/library/nginx:1.25",
			want: NormalizedImageRef{Normalized: "docker.io/library/nginx:1.25",
				Name: "docker.io/library/nginx", Tag: "1.25"},
		},
		{
			name: "registry with a port",
			ref:  "registry.example.com:5000/team/app:1.0",
			want: NormalizedImageRef{Normalized: "registry.example.com:5000/team/app:1.0",
				Name: "registry.example.com:5000/team/app", Tag: "1.0"},
		},
		{
			name: "digest only",
			ref:  "nvcr.io/nvidia/gpu-operator@" + d,
			want: NormalizedImageRef{Normalized: "nvcr.io/nvidia/gpu-operator@" + d,
				Name: "nvcr.io/nvidia/gpu-operator", Digest: d},
		},
		{
			name: "tag with a digest",
			ref:  "nvcr.io/nvidia/gpu-operator:v25.3.0@" + d,
			want: NormalizedImageRef{Normalized: "nvcr.io/nvidia/gpu-operator:v25.3.0@" + d,
				Name: "nvcr.io/nvidia/gpu-operator", Tag: "v25.3.0", Digest: d},
		},
		{
			name: "neither tag nor digest gets latest",
			ref:  "busybox",
			want: NormalizedImageRef{Normalized: "docker.io/library/busybox:latest",
				Name: "docker.io/library/busybox", Tag: "latest", LatestAdded: true},
		},
		{
			name: "registry with a port and neither tag nor digest gets latest",
			ref:  "localhost:5000/app",
			want: NormalizedImageRef{Normalized: "localhost:5000/app:latest",
				Name: "localhost:5000/app", Tag: "latest", LatestAdded: true},
		},
		{
			name: "latest as written is not added",
			ref:  "busybox:latest",
			want: NormalizedImageRef{Normalized: "docker.io/library/busybox:latest",
				Name: "docker.io/library/busybox", Tag: "latest"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseNormalizedImageRef(tt.ref)
			if err != nil {
				t.Fatalf("ParseNormalizedImageRef(%q) error = %v", tt.ref, err)
			}
			if got != tt.want {
				t.Errorf("ParseNormalizedImageRef(%q) = %+v, want %+v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestParseNormalizedImageRefInvalid(t *testing.T) {
	tests := []struct {
		name    string
		ref     string
		wantMsg string
	}{
		{name: "empty", ref: "", wantMsg: `""`},
		{name: "whitespace", ref: "nginx :1.25", wantMsg: `"nginx :1.25"`},
		{name: "control character", ref: "nginx\n:1.25", wantMsg: `"nginx\n:1.25"`},
		{name: "uppercase repository", ref: "Nginx:1.25", wantMsg: `"Nginx:1.25"`},
		{name: "malformed digest", ref: "nginx@sha256:abc", wantMsg: `"nginx@sha256:abc"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseNormalizedImageRef(tt.ref)
			errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
			if got != (NormalizedImageRef{}) {
				t.Errorf("ParseNormalizedImageRef(%q) = %+v, want the zero value", tt.ref, got)
			}
			se, ok := stderrors.AsType[*errors.StructuredError](err)
			if !ok {
				t.Fatalf("ParseNormalizedImageRef(%q) error = %T, want *errors.StructuredError", tt.ref, err)
			}
			if se.Message != tt.wantMsg {
				t.Errorf("error message = %s, want %s", se.Message, tt.wantMsg)
			}
			_, parseErr := reference.ParseNormalizedNamed(tt.ref)
			if parseErr == nil {
				t.Fatalf("reference.ParseNormalizedNamed(%q) accepted it", tt.ref)
			}
			if se.Cause == nil || se.Cause.Error() != parseErr.Error() {
				t.Errorf("error cause = %v, want %v", se.Cause, parseErr)
			}
		})
	}
}

func TestNormalizedImageRefSameBuild(t *testing.T) {
	const (
		d1 = "@sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
		d2 = "@sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b"
	)
	tests := []struct {
		name string
		a, b string
		want bool
	}{
		{"another registry, with a port", "nvcr.io/nvidia/gpu-operator:v1", "localhost:5000/nvidia/gpu-operator:v1", true},
		{"unrelated images with one name and tag at different paths",
			"ghcr.io/kai-scheduler/kai-resource-management/helm-hooks:v0.18.8",
			"ghcr.io/kai-scheduler/kai-scheduler/helm-hooks:v0.18.8", true},
		{"another tag", "nvcr.io/nvidia/gpu-operator:v1", "nvcr.io/nvidia/gpu-operator:v2", false},
		{"another image name", "nvcr.io/nvidia/gpu-operator:v1", "nvcr.io/nvidia/operator:v1", false},
		{"Docker Hub short name with no tag against its full name with latest", "nginx", "docker.io/library/nginx:latest", true},
		{"equal digests with another tag and name", "example.com/app:v1" + d1, "example.com/fork:v2" + d1, true},
		{"different digests with the same tag", "example.com/app:v1" + d1, "example.com/app:v1" + d2, false},
		{"digest beside the tag on one side", "example.com/app:v1" + d1, "example.com/app:v1", true},
		{"digest only against tag only", "example.com/app" + d1, "example.com/app:v1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := ParseNormalizedImageRef(tt.a)
			if err != nil {
				t.Fatalf("ParseNormalizedImageRef(%q) error = %v", tt.a, err)
			}
			b, err := ParseNormalizedImageRef(tt.b)
			if err != nil {
				t.Fatalf("ParseNormalizedImageRef(%q) error = %v", tt.b, err)
			}
			if got := a.SameBuild(b); got != tt.want {
				t.Errorf("%q SameBuild %q = %t, want %t", tt.a, tt.b, got, tt.want)
			}
			if got := b.SameBuild(a); got != tt.want {
				t.Errorf("%q SameBuild %q = %t, want %t", tt.b, tt.a, got, tt.want)
			}
		})
	}
}
