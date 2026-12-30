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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
)

// mirrorToolAPIVersions are the apiVersions of the hauler and zarf manifests
// `aicr mirror list` writes, which CompareFiles does not read.
var mirrorToolAPIVersions = []string{haulerAPIVersion, zarfAPIVersion}

// CoverageReport is the outcome of CompareFiles.
type CoverageReport struct {
	Images       []ImageCoverage   // how the list covers each requested image
	EmptyInputs  []string          // pods files that hold no container, in argument order
	ListWarnings []ComponentImages // components whose mirror list discovery warned
}

// CompareFiles compares the images the pods files request with mirrorList, a
// file `aicr mirror list` wrote in its yaml or json format. Each of pods is a
// file holding a `kubectl get pods -o json` list. It returns an error when a
// required path is missing, an input cannot be read, parsed or compared, or no
// pods file holds a container.
func CompareFiles(ctx context.Context, mirrorList string, pods []string) (CoverageReport, error) {
	if mirrorList == "" || len(pods) == 0 {
		return CoverageReport{}, errors.New(errors.ErrCodeInvalidRequest, "-mirror-list and at least one -pods are required")
	}
	paths := append([]string{mirrorList}, pods...)
	data := make([][]byte, len(paths))
	for i, p := range paths {
		var err error
		if data[i], err = readFile(ctx, p, defaults.MaxClusterExportBytes); err != nil {
			return CoverageReport{}, err
		}
	}
	listed, warned, err := mirrorImages(data[0])
	if err != nil {
		return CoverageReport{}, err
	}
	var requested, empty []string
	for i, p := range pods {
		images, perr := podImages(data[i+1])
		if perr != nil {
			return CoverageReport{}, errors.Wrap(errors.ErrCodeInvalidRequest, "read "+p, perr)
		}
		if len(images) == 0 {
			empty = append(empty, p)
		}
		requested = append(requested, images...)
	}
	if len(requested) == 0 {
		return CoverageReport{}, errors.New(errors.ErrCodeInvalidRequest,
			"no -pods input holds a container, so there is nothing to compare")
	}
	images, err := CompareImages(listed, requested)
	if err != nil {
		return CoverageReport{}, err
	}
	return CoverageReport{Images: images, EmptyInputs: empty, ListWarnings: warned}, nil
}

// readFile returns the contents of path. It returns an ErrCodeInvalidRequest
// error when path holds more than limit bytes, an ErrCodeTimeout error when
// the read takes longer than defaults.FileReadTimeout, such as on a stalled
// network mount, and an ErrCodeCanceled error when ctx is canceled first.
func readFile(ctx context.Context, path string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, defaults.FileReadTimeout)
	defer cancel()
	type read struct {
		data []byte
		err  error
	}
	done := make(chan read, 1) // buffered so an abandoned read never blocks
	go func() {
		f, err := os.Open(path) //nolint:gosec // operator-supplied path, read as given
		if err != nil {
			done <- read{nil, err}
			return
		}
		defer f.Close() // read-only handle
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		done <- read{data, err}
	}()
	select {
	case r := <-done:
		// select picks at random when both are ready, so an ended context
		// must win here too.
		if ctx.Err() == nil {
			if r.err != nil {
				return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "read "+path, r.err)
			}
			if int64(len(r.data)) > limit {
				return nil, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("%s exceeds %d bytes", path, limit))
			}
			return r.data, nil
		}
	case <-ctx.Done():
	}
	return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout,
		fmt.Sprintf("read %s within %s", path, defaults.FileReadTimeout))
}

// mirrorImages returns the images of data, an `aicr mirror list` document,
// and its components whose discovery warned. It returns an
// ErrCodeInvalidRequest error when data does not parse, holds more than one
// document, or lists no images.
func mirrorImages(data []byte) ([]string, []ComponentImages, error) {
	// A hauler or zarf export carries one of mirrorToolAPIVersions, and a
	// yaml or json one carries no apiVersion.
	var list struct {
		MirrorList `yaml:",inline"`
		APIVersion string `yaml:"apiVersion"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	switch found, err := fileformat.DecodeOne(dec, &list, new(yaml.Node)); found {
	case fileformat.NoDocument, fileformat.BadDocument:
		return nil, nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse mirror list", err)
	case fileformat.ExtraDocument, fileformat.BadExtraDocument:
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest,
			"mirror list holds more than one document. Export it with --format yaml or json")
	case fileformat.OneDocument:
	}
	var warned []ComponentImages
	var warnings []string
	for _, c := range list.Components {
		if len(c.Warnings) > 0 {
			warned = append(warned, c)
		}
		for _, w := range c.Warnings {
			warnings = append(warnings, c.Component+": "+w)
		}
	}
	if len(list.Images) == 0 {
		switch {
		case slices.Contains(mirrorToolAPIVersions, list.APIVersion):
			return nil, nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("mirror list is a %s document. Export it with --format yaml or json", list.APIVersion))
		case len(warnings) > 0:
			return nil, nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("mirror list has no images, and its discovery warned %q", warnings))
		}
		return nil, nil, errors.New(errors.ErrCodeInvalidRequest, "mirror list has no images")
	}
	return list.Images, warned, nil
}

// podImages returns the image of every regular, init and ephemeral container
// in data, a `kubectl get pods -o json` list. It returns an
// ErrCodeInvalidRequest error when data is not a list of pods.
func podImages(data []byte) ([]string, error) {
	var list struct {
		Items []corev1.Pod `json:"items"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse JSON", err)
	}
	if list.Items == nil {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			"not a list of pods. Export one with kubectl get pods -o json")
	}
	var images []string
	for i := range list.Items {
		p := &list.Items[i]
		if p.Kind != "Pod" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("item %d is a %q, not a Pod", i, p.Kind))
		}
		for _, c := range slices.Concat(p.Spec.InitContainers, p.Spec.Containers) {
			images = append(images, c.Image)
		}
		for _, c := range p.Spec.EphemeralContainers {
			images = append(images, c.Image)
		}
	}
	return images, nil
}
