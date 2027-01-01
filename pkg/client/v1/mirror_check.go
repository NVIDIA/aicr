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

package aicr

import (
	"context"
	"slices"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
)

// MirrorCheckRequest names the files MirrorCheck compares.
type MirrorCheckRequest struct {
	// MirrorList is a file `aicr mirror list` wrote in its yaml or json
	// format. Generate it with the overrides and catalogs the deployed bundle
	// used, or images the list names differently are reported.
	MirrorList string

	// Pods are files that each hold a `kubectl get pods -o json` list. At
	// least one is required.
	Pods []string
}

// MirrorCoverage is how a mirror list covers an image a pod requests.
type MirrorCoverage string

// The list covers an image it names in the requested form, mismatches one it
// names only in a form a mirror may not serve as requested, and misses any
// other.
const (
	MirrorCovered  MirrorCoverage = "covered"
	MirrorMismatch MirrorCoverage = "mismatch"
	MirrorMissing  MirrorCoverage = "missing"
)

// MirrorImageCoverage is how a mirror list covers one requested image.
type MirrorImageCoverage struct {
	// Image is the requested reference, normalized.
	Image    string
	Coverage MirrorCoverage

	// Reason says why a mismatch may not be served. It is empty otherwise.
	Reason string
}

// MirrorCheckReport is the outcome of MirrorCheck.
type MirrorCheckReport struct {
	// Images holds one entry per requested image, sorted by Image.
	Images []MirrorImageCoverage

	// EmptyPods lists the pods files that hold no container, in request order.
	EmptyPods []string

	// ListWarnings lists the mirror list's components whose discovery warned.
	// Images they deploy may be reported missing.
	ListWarnings []MirrorComponent
}

// FailsRun reports whether an image is not covered. A mismatch counts only when
// failOnMismatch is set. A nil report fails.
func (r *MirrorCheckReport) FailsRun(failOnMismatch bool) bool {
	return r == nil || slices.ContainsFunc(r.Images, func(c MirrorImageCoverage) bool {
		return c.Coverage != MirrorCovered && (failOnMismatch || c.Coverage != MirrorMismatch)
	})
}

// MirrorCheck compares the image of every regular, init and ephemeral
// container and of every image volume in the pods files with the images the
// mirror list names. It reads only the named files and contacts no cluster or
// registry. Each file read is bounded by defaults.MaxClusterExportBytes and
// defaults.FileReadTimeout.
//
// It returns an ErrCodeInvalidRequest error when the Client is nil or closed,
// ctx is nil, a path is missing or empty, a file cannot be read or parsed, the
// mirror list names no image, a reference is not valid, or no pods file holds a
// container. It returns an ErrCodeTimeout or ErrCodeCanceled error when a read
// is cut short.
func (c *Client) MirrorCheck(ctx context.Context, req MirrorCheckRequest) (*MirrorCheckReport, error) {
	if c == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "aicr client not initialized")
	}
	if ctx == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest, "context is required (got nil)")
	}
	if err := c.assertOpen(); err != nil {
		return nil, err
	}
	compared, err := mirror.CompareFiles(ctx, req.MirrorList, req.Pods)
	if err != nil {
		return nil, err
	}
	report := &MirrorCheckReport{
		EmptyPods:    compared.EmptyInputs,
		ListWarnings: wrapMirrorList(&mirror.MirrorList{Components: compared.ListWarnings}).Components,
	}
	for _, image := range compared.Images {
		report.Images = append(report.Images, MirrorImageCoverage{
			Image:    image.Image,
			Coverage: MirrorCoverage(image.Coverage),
			Reason:   image.Reason,
		})
	}
	return report, nil
}
