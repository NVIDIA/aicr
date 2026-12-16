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

package mirror

import (
	"slices"
	"testing"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestCompareImages(t *testing.T) {
	const (
		d1       = "sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
		d2       = "sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b"
		app      = "example.com/op/app"
		tagged   = app + ":1.0"
		tagOnly  = "listed by tag only, so the mirror holds the digest the tag had at mirror time"
		withDig  = "listed with a digest, so whether the mirror serves the tag depends on the mirror tool"
		otherRep = "digest listed only under example.com/a/copy, example.com/b/copy"
		// The parse error of github.com/distribution/reference for "Bad:Ref:1".
		badRefCause = "invalid reference format: repository name (library/Bad) must be lowercase"
	)
	tests := []struct {
		name      string
		listed    []string
		requested []string
		want      []ImageCoverage
		wantMsg   string // the whole error text, empty when no error is expected
	}{
		{
			name:   "digest pull, repository and digest listed",
			listed: []string{tagged + "@" + d1}, requested: []string{app + "@" + d1, tagged + "@" + d1},
			want: []ImageCoverage{
				{Image: tagged + "@" + d1, Coverage: CoverageCovered},
				{Image: app + "@" + d1, Coverage: CoverageCovered},
			},
		},
		{
			name:   "digest pull, its tag listed without a digest",
			listed: []string{tagged, "example.com/other/x@" + d1}, requested: []string{tagged + "@" + d1},
			want: []ImageCoverage{{Image: tagged + "@" + d1, Coverage: CoverageMismatch, Reason: tagOnly}},
		},
		{
			name:      "digest pull, digest listed only under other repositories",
			listed:    []string{"example.com/b/copy@" + d1, "example.com/a/copy:2@" + d1, "example.com/a/copy@" + d1},
			requested: []string{app + "@" + d1},
			want:      []ImageCoverage{{Image: app + "@" + d1, Coverage: CoverageMismatch, Reason: otherRep}},
		},
		{
			name:   "digest pull without a tag, only a tag of its repository listed",
			listed: []string{tagged}, requested: []string{app + "@" + d1},
			want: []ImageCoverage{{Image: app + "@" + d1, Coverage: CoverageMissing}},
		},
		{
			name:   "digest pull, its tag listed only at another digest",
			listed: []string{tagged + "@" + d2}, requested: []string{tagged + "@" + d1},
			want: []ImageCoverage{{Image: tagged + "@" + d1, Coverage: CoverageMissing}},
		},
		{
			name:   "tag pull, tag listed without a digest",
			listed: []string{tagged}, requested: []string{tagged},
			want: []ImageCoverage{{Image: tagged, Coverage: CoverageCovered}},
		},
		{
			name:   "an image listed in both forms covers a pull in either",
			listed: []string{tagged, tagged + "@" + d1}, requested: []string{tagged, tagged + "@" + d1},
			want: []ImageCoverage{
				{Image: tagged, Coverage: CoverageCovered},
				{Image: tagged + "@" + d1, Coverage: CoverageCovered},
			},
		},
		{
			name:   "tag pull, tag listed with a digest",
			listed: []string{tagged + "@" + d1}, requested: []string{tagged},
			want: []ImageCoverage{{Image: tagged, Coverage: CoverageMismatch, Reason: withDig}},
		},
		{
			name:   "tag pull, only another tag of its repository listed",
			listed: []string{app + ":2.0", app + "@" + d1}, requested: []string{tagged},
			want: []ImageCoverage{{Image: tagged, Coverage: CoverageMissing}},
		},
		{
			name:      "references normalize, an untagged one to latest, and each prints once",
			listed:    []string{"alpine", "nats:2.10"},
			requested: []string{"docker.io/library/alpine:latest", "nats:2.10", "docker.io/library/nats:2.10"},
			want: []ImageCoverage{
				{Image: "docker.io/library/alpine:latest", Coverage: CoverageCovered},
				{Image: "docker.io/library/nats:2.10", Coverage: CoverageCovered},
			},
		},
		{
			name:   "invalid listed reference",
			listed: []string{"Bad:Ref:1"}, requested: []string{tagged},
			wantMsg: `[INVALID_REQUEST] mirror list image "Bad:Ref:1": ` + badRefCause,
		},
		{
			name:   "invalid requested reference",
			listed: []string{tagged}, requested: []string{"Bad:Ref:1"},
			wantMsg: `[INVALID_REQUEST] requested image "Bad:Ref:1": ` + badRefCause,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CompareImages(tt.listed, tt.requested)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				if err != nil && err.Error() != tt.wantMsg {
					t.Errorf("CompareImages() error = %q, want %q", err.Error(), tt.wantMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("CompareImages() error = %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("CompareImages() = %+v, want %+v", got, tt.want)
			}
		})
	}
}
