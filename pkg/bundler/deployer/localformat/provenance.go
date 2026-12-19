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

// provenance.yaml is the bundle-time audit log at the bundle root.
// WriteProvenance writes it when given a vendored chart or an image record.
// Each vendored chart has its upstream identity (name, version, source URL)
// and the SHA256 of the .tgz bytes copied into the bundle. Each image record
// has the image reference, its digest, its component and where it came from.
// Operators use the file to:
//
//   - cross-reference vendored charts against CVE-yank lists, since a bundle
//     that freezes chart versions loses the upstream yank signal.
//   - reproduce an air-gapped bundle from the same recipe and provenance
//     entries.
//   - audit which puller implementation produced the bundle, from the
//     PullerVersion field.
//   - see the digest each image record pins, and the image's origin.
//
// The document has a K8s-style apiVersion and kind, like every other AICR
// persisted format.

package localformat

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"

	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/header"
)

// ProvenanceFileName is the on-disk filename at the bundle root. Exported
// so consumers (deployers, downstream tooling) reference the same name.
const ProvenanceFileName = "provenance.yaml"

// ProvenanceAPIVersion / ProvenanceKind identify the document shape using
// AICR's K8s-style convention. Bump the apiVersion when a downstream
// consumer would need to branch on shape. Additive fields do not require a
// bump.
//
// BundleProvenance is on the ADR-022 stable artifact track, so this aliases
// header.StableGroupVersion. Alias the track constant, never the string. The
// three tracks have different values.
const (
	ProvenanceAPIVersion = header.StableGroupVersion
	ProvenanceKind       = "BundleProvenance"
)

// ImageOrigin says where the image of an ImageRecord came from.
type ImageOrigin string

// The ImageOrigin values name the three places an image can come from. For an
// image a chart or manifest shows, the origin depends on its repository and
// tag, whoever added its digest. ImageOriginChartDefault marks an image whose
// repository and tag are the ones the chart's default values give, even when
// the bundle's values restate them. ImageOriginAICROverride marks an image
// whose repository or tag differs from the chart's defaults, set in values
// AICR or the user gives, and an image a manifest AICR ships names.
// ImageOriginOperator marks an image launched at run time by an operator the
// component deploys, which no chart template or manifest shows.
const (
	ImageOriginChartDefault ImageOrigin = "chart-default"
	ImageOriginAICROverride ImageOrigin = "aicr-override"
	ImageOriginOperator     ImageOrigin = "operator"
)

// ImageRecord is one entry of the images list in provenance.yaml. Every field
// is required and has no leading or trailing whitespace.
type ImageRecord struct {
	// Image is the pinned image reference as the bundle renders it, or for
	// ImageOriginOperator, as the operator launches it. It is a name, then
	// one @, then Digest.
	Image string `json:"image"`
	// Digest is the digest the image is pinned to, in a form
	// digestform.IsAccepted accepts.
	Digest string `json:"digest"`
	// Component is the recipe component that deploys the image.
	Component string `json:"component"`
	// Origin is one of the ImageOrigin values.
	Origin ImageOrigin `json:"origin"`
}

// Provenance is the content of provenance.yaml.
type Provenance struct {
	// VendoredCharts lists the charts vendored into the bundle.
	VendoredCharts []VendorRecord `json:"vendoredCharts"`
	// Images lists the images the bundle pins by digest.
	Images []ImageRecord `json:"images,omitempty"`
}

// provenanceFile is the document written to provenance.yaml. sigs.k8s.io/yaml
// marshals it through encoding/json, so the JSON tags name the keys and the
// fields of Provenance are inlined. The YAML encoder writes the keys in sorted
// order.
type provenanceFile struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Provenance
}

// WriteProvenance writes p to provenance.yaml at the root of outputDir and
// returns the file's absolute path and its size in bytes. The vendored charts
// are written in order of name, and the image records in order of component,
// then image, then origin. The slices of p are not modified. With no vendored
// charts the file has an empty vendoredCharts list, and with no image records
// it has no images key. One image of a component can be recorded under more
// than one origin. Its reference carries its digest, so those records share
// one digest.
//
// The error codes are:
//   - ErrCodeInternal when p has no vendored charts and no image records, when
//     an image record breaks a rule of ImageRecord, when two image records are
//     equal, and when the document cannot be marshaled or written.
//   - ErrCodeInvalidRequest when outputDir cannot be resolved.
//   - ErrCodeCanceled when ctx is canceled before the write, and
//     ErrCodeTimeout when ctx has passed its deadline before the write.
func WriteProvenance(ctx context.Context, outputDir string, p Provenance) (path string, size int64, err error) {
	if len(p.VendoredCharts) == 0 && len(p.Images) == 0 {
		return "", 0, errors.New(errors.ErrCodeInternal,
			"WriteProvenance: no vendored charts and no image records")
	}
	for i, record := range p.Images {
		if err = validateImageRecord(i, record); err != nil {
			return "", 0, err
		}
	}

	// A non-nil slice, so an empty vendoredCharts list is written as [] and
	// not null.
	sorted := make([]VendorRecord, len(p.VendoredCharts))
	copy(sorted, p.VendoredCharts)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].Name < sorted[j].Name
	})

	// Image carries Digest, so Component, Image and Origin identify a record,
	// and the order never depends on the order of p.Images.
	images := slices.Clone(p.Images)
	slices.SortFunc(images, func(a, b ImageRecord) int {
		return cmp.Or(
			cmp.Compare(a.Component, b.Component),
			cmp.Compare(a.Image, b.Image),
			cmp.Compare(a.Origin, b.Origin),
		)
	})
	for i := 1; i < len(images); i++ {
		if r := images[i]; r == images[i-1] {
			return "", 0, errors.New(errors.ErrCodeInternal,
				fmt.Sprintf("duplicate image record (component %q, image %q, origin %q)",
					r.Component, r.Image, r.Origin))
		}
	}

	body, err := yaml.Marshal(provenanceFile{
		APIVersion: ProvenanceAPIVersion,
		Kind:       ProvenanceKind,
		Provenance: Provenance{VendoredCharts: sorted, Images: images},
	})
	if err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			"marshal provenance.yaml", err)
	}

	abs, err := deployer.SafeJoin(outputDir, ProvenanceFileName)
	if err != nil {
		return "", 0, errors.Wrap(errors.ErrCodeInvalidRequest,
			"provenance.yaml path unsafe", err)
	}

	if err = ctx.Err(); err != nil {
		return "", 0, errors.WrapCtxErr(err, errors.ErrCodeTimeout,
			"context done before provenance write")
	}
	if err = os.WriteFile(abs, body, 0o644); err != nil { //nolint:gosec // audit content meant to be read, not a secret
		return "", 0, errors.Wrap(errors.ErrCodeInternal,
			fmt.Sprintf("write %s", filepath.Base(abs)), err)
	}
	return abs, int64(len(body)), nil
}

// validateImageRecord returns an ErrCodeInternal error naming index i when r
// breaks a rule of ImageRecord.
func validateImageRecord(i int, r ImageRecord) error {
	fail := func(format string, args ...any) error {
		return errors.New(errors.ErrCodeInternal,
			fmt.Sprintf("image record %d (component %q, image %q) ", i, r.Component, r.Image)+fmt.Sprintf(format, args...))
	}
	for _, field := range []struct{ name, value string }{
		{"image", r.Image},
		{"digest", r.Digest},
		{"component", r.Component},
		{"origin", string(r.Origin)},
	} {
		switch {
		case strings.TrimSpace(field.value) == "":
			return fail("has no %s", field.name)
		case strings.TrimSpace(field.value) != field.value:
			return fail("has whitespace around its %s", field.name)
		}
	}
	switch r.Origin {
	case ImageOriginChartDefault, ImageOriginAICROverride, ImageOriginOperator:
	default:
		return fail("has unknown origin %q", r.Origin)
	}
	if !digestform.IsAccepted(r.Digest) {
		return fail("has digest %q, which is not in a form AICR accepts", r.Digest)
	}
	name, pinned, ok := strings.Cut(r.Image, "@")
	switch {
	case !ok:
		return fail("is not pinned by digest in its reference")
	case name == "":
		return fail("has no name in its reference")
	case pinned != r.Digest:
		return fail("is pinned to %q in its reference, not to its digest %q", pinned, r.Digest)
	}
	return nil
}

// WriteAndRecordProvenance writes provenance.yaml for records at the root of
// outputDir, adds its path to output.Files and its size to output.TotalSize,
// and sets output.Provenance. It does nothing when records is empty. output
// must be non-nil.
//
// It returns an ErrCodeCanceled error when ctx is canceled and an
// ErrCodeTimeout error when ctx has passed its deadline. It returns an
// ErrCodeInvalidRequest error when outputDir cannot be resolved and an
// ErrCodeInternal error when the file cannot be written. On error, output is
// unchanged.
func WriteAndRecordProvenance(ctx context.Context, outputDir string, records []VendorRecord, output *deployer.Output) error {
	if len(records) == 0 {
		return nil
	}
	path, size, err := WriteProvenance(ctx, outputDir, Provenance{VendoredCharts: records})
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal,
			"failed to generate provenance.yaml")
	}
	output.Files = append(output.Files, path)
	output.TotalSize += size
	output.Provenance = ProvenanceFileName
	return nil
}
