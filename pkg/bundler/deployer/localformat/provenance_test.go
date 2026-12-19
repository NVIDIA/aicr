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
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/bundler/deployer"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestWriteAndRecordProvenance(t *testing.T) {
	records := []VendorRecord{
		{Name: "a", Chart: "a", Version: "1", Repository: "https://r", SHA256: "x"},
	}
	tests := []struct {
		name       string
		records    []VendorRecord
		expired    bool
		canceled   bool
		missingDir bool
		wantCode   errors.ErrorCode
	}{
		{name: "records", records: records},
		{name: "no records"},
		{name: "no records with an expired deadline", expired: true},
		{name: "expired deadline", records: records, expired: true, wantCode: errors.ErrCodeTimeout},
		{name: "canceled context", records: records, canceled: true, wantCode: errors.ErrCodeCanceled},
		{name: "missing output directory", records: records, missingDir: true, wantCode: errors.ErrCodeInternal},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.missingDir {
				dir = filepath.Join(dir, "missing")
			}
			deadline := time.Now().Add(time.Hour)
			if tt.expired {
				deadline = time.Now().Add(-time.Hour)
			}
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			if tt.canceled {
				cancel()
			}
			const priorSize = 7
			output := &deployer.Output{Files: []string{"prior"}, TotalSize: priorSize}

			err := WriteAndRecordProvenance(ctx, dir, tt.records, output)
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
			} else if err != nil {
				t.Fatalf("WriteAndRecordProvenance() error = %v", err)
			}

			path := filepath.Join(dir, ProvenanceFileName)
			info, statErr := os.Stat(path)
			if tt.wantCode != "" || len(tt.records) == 0 {
				if !os.IsNotExist(statErr) {
					t.Errorf("stat %s = %v, want not exist", ProvenanceFileName, statErr)
				}
				if !slices.Equal(output.Files, []string{"prior"}) || output.TotalSize != priorSize || output.Provenance != "" {
					t.Errorf("output changed = %+v", output)
				}
				return
			}
			if statErr != nil {
				t.Fatal(statErr)
			}
			if !slices.Equal(output.Files, []string{"prior", path}) {
				t.Errorf("Files = %v, want [prior %s]", output.Files, path)
			}
			if output.TotalSize != priorSize+info.Size() {
				t.Errorf("TotalSize = %d, want %d", output.TotalSize, priorSize+info.Size())
			}
			if output.Provenance != ProvenanceFileName {
				t.Errorf("Provenance = %q, want %q", output.Provenance, ProvenanceFileName)
			}
		})
	}
}

func TestWriteProvenance(t *testing.T) {
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	pin := func(ref, digest string) string { return ref + "@" + digest }
	charts := []VendorRecord{
		{Name: "zoo", Chart: "zoo", Version: "1", Repository: "https://r/z", SHA256: "z", TarballName: "zoo-1.tgz", PullerVersion: "helm-cli v3"},
		{Name: "alpha", Chart: "alpha", Version: "2", Repository: "oci://r/a", SHA256: "a", TarballName: "alpha-2.tgz"},
	}
	images := []ImageRecord{
		{Image: pin("nvcr.io/mellanox/network-operator:v1", digestB), Digest: digestB, Component: "network-operator", Origin: ImageOriginOperator},
		{Image: pin("nvcr.io/nvidia/gpu-operator:v2", digestA), Digest: digestA, Component: "gpu-operator", Origin: ImageOriginChartDefault},
		{Image: pin("nvcr.io/nvidia/dcgm-exporter:v3", digestB), Digest: digestB, Component: "gpu-operator", Origin: ImageOriginAICROverride},
	}
	with := func(edit func(*ImageRecord)) []ImageRecord {
		r := images[1]
		edit(&r)
		return []ImageRecord{r}
	}
	const chartsYAML = `vendoredCharts:
- chart: alpha
  name: alpha
  repository: oci://r/a
  sha256: a
  tarballName: alpha-2.tgz
  version: "2"
- chart: zoo
  name: zoo
  pullerVersion: helm-cli v3
  repository: https://r/z
  sha256: z
  tarballName: zoo-1.tgz
  version: "1"
`
	imagesYAML := `images:
- component: gpu-operator
  digest: ` + digestB + `
  image: nvcr.io/nvidia/dcgm-exporter:v3@` + digestB + `
  origin: aicr-override
- component: gpu-operator
  digest: ` + digestA + `
  image: nvcr.io/nvidia/gpu-operator:v2@` + digestA + `
  origin: chart-default
- component: network-operator
  digest: ` + digestB + `
  image: nvcr.io/mellanox/network-operator:v1@` + digestB + `
  origin: operator
`
	apiVersion := "apiVersion: " + ProvenanceAPIVersion + "\n"
	const kind = "kind: BundleProvenance\n"

	tests := []struct {
		name       string
		provenance Provenance
		expired    bool
		canceled   bool
		missingDir bool
		want       string
		wantCode   errors.ErrorCode
		wantErr    string
	}{
		{
			name:       "vendored charts only",
			provenance: Provenance{VendoredCharts: charts},
			want:       apiVersion + kind + chartsYAML,
		},
		{
			name:       "image records only",
			provenance: Provenance{Images: images},
			want:       apiVersion + imagesYAML + kind + "vendoredCharts: []\n",
		},
		{
			name:       "vendored charts and image records",
			provenance: Provenance{VendoredCharts: charts, Images: images},
			want:       apiVersion + imagesYAML + kind + chartsYAML,
		},
		{
			name: "image records with the same component and image",
			provenance: Provenance{Images: []ImageRecord{
				{Image: pin("nvcr.io/x:1", digestA), Digest: digestA, Component: "c", Origin: ImageOriginOperator},
				{Image: pin("nvcr.io/x:1", digestA), Digest: digestA, Component: "c", Origin: ImageOriginChartDefault},
				{Image: pin("nvcr.io/x:1", digestA), Digest: digestA, Component: "c", Origin: ImageOriginAICROverride},
			}},
			want: apiVersion + `images:
- component: c
  digest: ` + digestA + `
  image: nvcr.io/x:1@` + digestA + `
  origin: aicr-override
- component: c
  digest: ` + digestA + `
  image: nvcr.io/x:1@` + digestA + `
  origin: chart-default
- component: c
  digest: ` + digestA + `
  image: nvcr.io/x:1@` + digestA + `
  origin: operator
` + kind + "vendoredCharts: []\n",
		},
		{
			name: "image records ordered by image before origin",
			provenance: Provenance{Images: []ImageRecord{
				{Image: pin("nvcr.io/b:1", digestB), Digest: digestB, Component: "c", Origin: ImageOriginAICROverride},
				{Image: pin("nvcr.io/a:1", digestA), Digest: digestA, Component: "c", Origin: ImageOriginOperator},
			}},
			want: apiVersion + `images:
- component: c
  digest: ` + digestA + `
  image: nvcr.io/a:1@` + digestA + `
  origin: operator
- component: c
  digest: ` + digestB + `
  image: nvcr.io/b:1@` + digestB + `
  origin: aicr-override
` + kind + "vendoredCharts: []\n",
		},
		{
			name:       "vendored charts and an empty image list",
			provenance: Provenance{VendoredCharts: charts, Images: []ImageRecord{}},
			want:       apiVersion + kind + chartsYAML,
		},
		{
			name: "image record with a sha512 digest",
			provenance: Provenance{Images: with(func(r *ImageRecord) {
				r.Digest = "sha512:" + strings.Repeat("c", 128)
				r.Image = pin("nvcr.io/nvidia/gpu-operator:v2", r.Digest)
			})},
			want: apiVersion + `images:
- component: gpu-operator
  digest: sha512:` + strings.Repeat("c", 128) + `
  image: nvcr.io/nvidia/gpu-operator:v2@sha512:` + strings.Repeat("c", 128) + `
  origin: chart-default
` + kind + "vendoredCharts: []\n",
		},
		{
			name: "image records with the same image and different components",
			provenance: Provenance{Images: []ImageRecord{
				{Image: pin("nvcr.io/x:1", digestA), Digest: digestA, Component: "b", Origin: ImageOriginOperator},
				{Image: pin("nvcr.io/x:1", digestA), Digest: digestA, Component: "a", Origin: ImageOriginOperator},
			}},
			want: apiVersion + `images:
- component: a
  digest: ` + digestA + `
  image: nvcr.io/x:1@` + digestA + `
  origin: operator
- component: b
  digest: ` + digestA + `
  image: nvcr.io/x:1@` + digestA + `
  origin: operator
` + kind + "vendoredCharts: []\n",
		},
		{
			name:     "no vendored charts and no image records",
			wantCode: errors.ErrCodeInternal,
			wantErr:  "no vendored charts and no image records",
		},
		{
			name:       "image record without an image",
			provenance: Provenance{VendoredCharts: charts, Images: with(func(r *ImageRecord) { r.Image = "" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has no image",
		},
		{
			name:       "image record without a digest",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Digest = "" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has no digest",
		},
		{
			name:       "image record without a component",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Component = "" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has no component",
		},
		{
			name:       "image record without an origin",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Origin = "" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has no origin",
		},
		{
			name:       "image record with an unknown origin",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Origin = "upstream" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    `unknown origin "upstream"`,
		},
		{
			name: "image record with a sha384 digest",
			provenance: Provenance{Images: with(func(r *ImageRecord) {
				r.Digest = "sha384:" + strings.Repeat("c", 96)
				r.Image = pin("nvcr.io/nvidia/gpu-operator:v2", r.Digest)
			})},
			wantCode: errors.ErrCodeInternal,
			wantErr:  `which is not in a form AICR accepts`,
		},
		{
			name:       "image record with a blank image",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image = " " })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has no image",
		},
		{
			name:       "image record with whitespace around its image",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image += "\n" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has whitespace around its image",
		},
		{
			name:       "image record with whitespace around its component",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Component = " gpu-operator" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has whitespace around its component",
		},
		{
			name:       "image record with whitespace around its origin",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Origin = ImageOriginOperator + " " })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has whitespace around its origin",
		},
		{
			name:       "image record whose reference has no digest",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image = "nvcr.io/nvidia/gpu-operator:v2" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "is not pinned by digest in its reference",
		},
		{
			name:       "image record whose reference has no name",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image = "@" + r.Digest })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "has no name in its reference",
		},
		{
			name:       "image record whose reference carries another digest",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image = "nvcr.io/nvidia/gpu-operator:v2@" + digestB })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "is pinned to",
		},
		{
			name:       "image record whose reference ends in @",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image = "nvcr.io/nvidia/gpu-operator:v2@" })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "is pinned to",
		},
		{
			name:       "image record whose reference has two digests",
			provenance: Provenance{Images: with(func(r *ImageRecord) { r.Image = "nvcr.io/nvidia/gpu-operator:v2@" + digestA + "@" + digestA })},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "is pinned to",
		},
		{
			name:       "duplicate image records",
			provenance: Provenance{Images: append(with(func(*ImageRecord) {}), images...)},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "duplicate image record",
		},
		{
			name:       "second image record is invalid",
			provenance: Provenance{Images: append(slices.Clone(images[:1]), with(func(r *ImageRecord) { r.Origin = "upstream" })...)},
			wantCode:   errors.ErrCodeInternal,
			wantErr:    "image record 1 ",
		},
		{
			name:       "canceled context",
			provenance: Provenance{Images: images},
			canceled:   true,
			wantCode:   errors.ErrCodeCanceled,
		},
		{
			name:       "expired deadline",
			provenance: Provenance{VendoredCharts: charts},
			expired:    true,
			wantCode:   errors.ErrCodeTimeout,
		},
		{
			name:       "missing output directory",
			provenance: Provenance{Images: images},
			missingDir: true,
			wantCode:   errors.ErrCodeInternal,
			wantErr:    ProvenanceFileName,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if tt.missingDir {
				dir = filepath.Join(dir, "missing")
			}
			deadline := time.Now().Add(time.Hour)
			if tt.expired {
				deadline = time.Now().Add(-time.Hour)
			}
			ctx, cancel := context.WithDeadline(context.Background(), deadline)
			defer cancel()
			if tt.canceled {
				cancel()
			}
			chartsBefore := slices.Clone(tt.provenance.VendoredCharts)
			imagesBefore := slices.Clone(tt.provenance.Images)

			path, size, err := WriteProvenance(ctx, dir, tt.provenance)
			sameName := func(a, b VendorRecord) bool { return a.Name == b.Name }
			if !slices.EqualFunc(tt.provenance.VendoredCharts, chartsBefore, sameName) {
				t.Errorf("WriteProvenance() changed the order of p.VendoredCharts")
			}
			if !slices.Equal(tt.provenance.Images, imagesBefore) {
				t.Errorf("WriteProvenance() changed the order of p.Images")
			}
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantErr)
				if _, statErr := os.Stat(filepath.Join(dir, ProvenanceFileName)); !os.IsNotExist(statErr) {
					t.Errorf("stat %s = %v, want not exist", ProvenanceFileName, statErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("WriteProvenance() error = %v", err)
			}
			if path != filepath.Join(dir, ProvenanceFileName) {
				t.Errorf("path = %s, want %s", path, filepath.Join(dir, ProvenanceFileName))
			}
			body, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != tt.want {
				t.Errorf("provenance.yaml =\n%s\nwant\n%s", body, tt.want)
			}
			if size != int64(len(body)) {
				t.Errorf("size = %d, want %d", size, len(body))
			}
		})
	}
}
