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

package catalog_test

import (
	"strings"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/catalog"
)

func TestCanonicalRepository(t *testing.T) {
	tests := []struct {
		name       string
		repository string
		want       string
	}{
		{name: "canonical", repository: "ghcr.io/partner/catalogs/x", want: "ghcr.io/partner/catalogs/x"},
		{name: "oci:// prefix", repository: "oci://ghcr.io/partner/catalogs/x", want: "ghcr.io/partner/catalogs/x"},
		{name: "short form", repository: "partner/catalogs/x", want: "docker.io/partner/catalogs/x"},
		{name: "registry with a port", repository: "oci://localhost:5000/catalogs/x", want: "localhost:5000/catalogs/x"},
		{name: "upper case", repository: "ghcr.io/Partner/catalogs/x"},
		{name: "another scheme", repository: "https://ghcr.io/partner/catalogs/x"},
		{name: "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := catalog.CanonicalRepository(tt.repository)
			if tt.want == "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.repository)
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("CanonicalRepository(%q) = %q, %v; want %q", tt.repository, got, err, tt.want)
			}
		})
	}
}

func TestParsePinnedReference(t *testing.T) {
	hex := strings.Repeat("0123456789abcdef", 4)
	pin := "@sha256:" + hex

	tests := []struct {
		name           string
		ref            string
		wantRepository string
	}{
		{name: "pinned", ref: "ghcr.io/partner/catalogs/x" + pin, wantRepository: "ghcr.io/partner/catalogs/x"},
		{name: "oci:// prefix", ref: "oci://ghcr.io/partner/catalogs/x" + pin, wantRepository: "ghcr.io/partner/catalogs/x"},
		{name: "short form", ref: "partner/catalogs/x" + pin, wantRepository: "docker.io/partner/catalogs/x"},
		{name: "tag only", ref: "ghcr.io/partner/catalogs/x:v1.0.0"},
		{name: "tag and digest", ref: "ghcr.io/partner/catalogs/x:v1.0.0" + pin},
		{name: "no digest after the separator", ref: "ghcr.io/partner/catalogs/x@"},
		{name: "another algorithm", ref: "ghcr.io/partner/catalogs/x@sha512:" + hex + hex},
		{name: "short hex", ref: "ghcr.io/partner/catalogs/x@sha256:" + hex[:63]},
		{name: "upper-case hex", ref: "ghcr.io/partner/catalogs/x@sha256:" + strings.ToUpper(hex)},
		{name: "repository that does not parse", ref: "ghcr.io/Partner/catalogs/x" + pin},
		{name: "another scheme", ref: "https://ghcr.io/partner/catalogs/x" + pin},
		{name: "surrounding whitespace", ref: " ghcr.io/partner/catalogs/x" + pin},
		{name: "empty"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repository, selector, err := catalog.ParsePinnedReference(tt.ref)
			if tt.wantRepository == "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, "catalog reference")
				if repository != "" || selector != "" {
					t.Errorf("ParsePinnedReference(%q) = %q, %q alongside an error", tt.ref, repository, selector)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParsePinnedReference(%q) error = %v", tt.ref, err)
			}
			if repository != tt.wantRepository || selector != "sha256:"+hex {
				t.Errorf("ParsePinnedReference(%q) = %q, %q; want %q, sha256:%s", tt.ref, repository, selector, tt.wantRepository, hex)
			}
		})
	}
}
