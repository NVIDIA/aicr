// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

package oci

import (
	"context"
	stderrors "errors"
	"reflect"
	"testing"

	"github.com/opencontainers/go-digest"
	specs "github.com/opencontainers/image-spec/specs-go"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	apperrors "aicr.run/pkg/errors"
)

func TestImageResolverPlatforms(t *testing.T) {
	host, _, server := startTestRegistry(t, nil)
	single := pushTestImage(t, server, host, "team/single", "v1", "amd64")
	index, platforms := pushTestIndex(t, server, host, "team/multi", "v2")

	// An index as BuildKit writes it: an arm64/v8 image beside the attestation
	// manifest it attaches, which names an unknown platform.
	arm := pushTestImage(t, server, host, "team/attested", "", "arm64")
	arm.Platform = &ociv1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}
	pushTestContent(t, server, host, "team/attested", ociv1.MediaTypeImageConfig, []byte("{}"), "")
	attestation := pushTestContent(t, server, host, "team/attested", ociv1.MediaTypeImageManifest,
		mustJSON(t, ociv1.Manifest{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociv1.MediaTypeImageManifest,
			Config: ociv1.DescriptorEmptyJSON, Layers: []ociv1.Descriptor{}}), "")
	attestation.Platform = &ociv1.Platform{OS: "unknown", Architecture: "unknown"}
	attestation.Annotations = map[string]string{"vnd.docker.reference.type": "attestation-manifest"}
	attested := pushTestContent(t, server, host, "team/attested", ociv1.MediaTypeImageIndex,
		mustJSON(t, ociv1.Index{Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: ociv1.MediaTypeImageIndex,
			Manifests: []ociv1.Descriptor{attestation, arm}}), "v3")

	tests := []struct {
		name string
		ref  string
		want []ImagePlatform
	}{
		{"index lists each platform manifest", host + "/team/multi@" + index.Digest.String(), []ImagePlatform{
			{Platform: "linux/amd64", Digest: platforms[0].Digest.String()},
			{Platform: "linux/arm64", Digest: platforms[1].Digest.String()},
		}},
		{"single image names its config's platform", host + "/team/single@" + single.Digest.String(), []ImagePlatform{
			{Platform: "linux/amd64", Digest: single.Digest.String()},
		}},
		{"tag beside the digest is ignored", host + "/team/multi:moved@" + index.Digest.String(), []ImagePlatform{
			{Platform: "linux/amd64", Digest: platforms[0].Digest.String()},
			{Platform: "linux/arm64", Digest: platforms[1].Digest.String()},
		}},
		{"variant kept, attestation manifest skipped", host + "/team/attested@" + attested.Digest.String(), []ImagePlatform{
			{Platform: "linux/arm64/v8", Digest: arm.Digest.String()},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newTestImageResolver(t, host, true).Platforms(t.Context(), tt.ref)
			if err != nil {
				t.Fatalf("Platforms(%q) error = %v", tt.ref, err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Platforms(%q) = %+v, want %+v", tt.ref, got, tt.want)
			}
		})
	}
}

func TestImageResolverPlatformsErrors(t *testing.T) {
	host, requests, server := startTestRegistry(t, nil)
	pushTestImage(t, server, host, "team/single", "v1", "amd64")
	absent := digest.FromString("never pushed")

	tests := []struct {
		name        string
		ref         string
		wantCode    apperrors.ErrorCode
		wantRequest bool
	}{
		{"tag without a digest", host + "/team/single:v1", apperrors.ErrCodeInvalidRequest, false},
		{"unparseable reference", "UPPER/Case:tag", apperrors.ErrCodeInvalidRequest, false},
		{"digest the registry does not hold", host + "/team/single@" + absent.String(), apperrors.ErrCodeNotFound, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := requests.all.Load()
			_, err := newTestImageResolver(t, host, true).Platforms(t.Context(), tt.ref)
			if !stderrors.Is(err, apperrors.New(tt.wantCode, "")) {
				t.Fatalf("Platforms(%q) error = %v, want code %s", tt.ref, err, tt.wantCode)
			}
			if made := requests.all.Load() != before; made != tt.wantRequest {
				t.Errorf("Platforms(%q) made a request = %v, want %v", tt.ref, made, tt.wantRequest)
			}
		})
	}
}

func TestImageResolverPlatformsEndedContextMakesNoRequest(t *testing.T) {
	host, requests, server := startTestRegistry(t, nil)
	single := pushTestImage(t, server, host, "team/single", "v1", "amd64")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	before := requests.all.Load()
	_, err := newTestImageResolver(t, host, true).Platforms(ctx, host+"/team/single@"+single.Digest.String())
	if !stderrors.Is(err, apperrors.New(apperrors.ErrCodeCanceled, "")) {
		t.Errorf("error = %v, want code %s", err, apperrors.ErrCodeCanceled)
	}
	if requests.all.Load() != before {
		t.Error("Platforms made a request after ctx ended")
	}
}
