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

// Command mirror-coverage prints each image a cluster's pods request that
// `aicr mirror list` does not name in the requested form. It reads the image
// of every regular, init and ephemeral container in one or more
// `kubectl get pods -o json` exports, injected containers included, and
// classifies each with mirror.CompareImages. It prints one sorted,
// tab-separated line per image. An image the list does not name prints as
// "missing<TAB>ref", and one it names only in a form a mirror may not serve as
// requested prints as "mismatch<TAB>ref<TAB>reason". Each mismatch is also
// logged.
//
// It runs offline on exported files. It exits 1 when an image is missing, or
// is a mismatch and -strict is set. It exits 2 on invalid arguments, an input
// larger than defaults.MaxClusterExportBytes or that it cannot read within
// defaults.FileReadTimeout, parse or compare, a mirror list with no images, or
// no container in any input. `go run` exits 1 for both, so build the binary to
// tell them apart.
//
// Usage:
//
//	OUT="$(mktemp -d)"
//	aicr mirror list --recipe recipe.yaml --format json > "$OUT/mirror.json"
//	kubectl get pods -A -o json > "$OUT/pods.json"
//	go build -o "$OUT/mirror-coverage" ./tools/mirror-coverage
//	"$OUT/mirror-coverage" -mirror-list "$OUT/mirror.json" -pods "$OUT/pods.json"
package main

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/fileformat"
	"aicr.run/pkg/mirror"
)

// mirrorToolAPIVersions are the apiVersions of the hauler and zarf manifests
// `aicr mirror list` writes, which this command does not read.
var mirrorToolAPIVersions = []string{"content.hauler.cattle.io/v1", "zarf.dev/v1alpha1"}

// Exit codes of the command.
const (
	exitCovered   = 0
	exitUncovered = 1
	exitError     = 2
)

func main() {
	os.Exit(realMain(os.Args[1:], os.Stdout))
}

// realMain runs the command with args, writes each missing or mismatched
// image to stdout, and returns the exit code. It returns exitUncovered when an
// image is missing, or is a mismatch under -strict, exitError on invalid
// arguments, an input error or a failed write, and exitCovered otherwise,
// including for -h.
func realMain(args []string, stdout io.Writer) int {
	opts, err := parseFlags(args)
	if stderrors.Is(err, flag.ErrHelp) {
		return exitCovered
	}
	if err != nil {
		slog.Error("parse arguments", "error", err)
		return exitError
	}
	res, err := run(context.Background(), opts)
	if err != nil {
		slog.Error("compare images", "error", err)
		return exitError
	}
	for _, c := range res.listWarnings {
		for _, w := range c.Warnings {
			slog.Warn("mirror list discovery warned, so the component's images may print as missing",
				"component", c.Component, "warning", w)
		}
	}
	for _, p := range res.emptyInputs {
		slog.Warn("input holds no container, so it adds nothing to the comparison", "pods", p)
	}
	var lines []string
	missing, mismatch := 0, 0
	for _, c := range res.images {
		switch c.Coverage {
		case mirror.CoverageMissing:
			missing++
			lines = append(lines, "missing\t"+c.Image)
		case mirror.CoverageMismatch:
			mismatch++
			slog.Warn("mirror list names the image only in another form", "image", c.Image, "reason", c.Reason)
			lines = append(lines, "mismatch\t"+c.Image+"\t"+c.Reason)
		case mirror.CoverageCovered:
		}
	}
	slices.Sort(lines)
	for _, l := range lines {
		if _, err := fmt.Fprintln(stdout, l); err != nil {
			slog.Error("write images", "error", err)
			return exitError
		}
	}
	if missing > 0 || opts.strict && mismatch > 0 {
		slog.Error("images not covered by the mirror list", "missing", missing, "mismatch", mismatch,
			"strict", opts.strict)
		return exitUncovered
	}
	slog.Info("no image is missing from the mirror list", "mismatch", mismatch)
	return exitCovered
}

type options struct {
	mirrorList string
	pods       []string
	strict     bool
}

// parseFlags returns the options args sets. It returns an
// ErrCodeInvalidRequest error for an invalid flag or a positional argument,
// and one that wraps flag.ErrHelp for -h.
func parseFlags(args []string) (options, error) {
	fs := flag.NewFlagSet("mirror-coverage", flag.ContinueOnError)
	var opts options
	fs.Func("mirror-list", "`file` written by aicr mirror list in its yaml or json format", func(v string) error {
		if v == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-mirror-list is empty")
		}
		if opts.mirrorList != "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-mirror-list is set more than once")
		}
		opts.mirrorList = v
		return nil
	})
	fs.Func("pods", "`file` holding a kubectl get pods -o json list, repeatable", func(v string) error {
		if v == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-pods is empty")
		}
		opts.pods = append(opts.pods, v)
		return nil
	})
	fs.BoolVar(&opts.strict, "strict", false, "exit 1 on a mismatch too")
	if err := fs.Parse(args); err != nil {
		return options{}, errors.Wrap(errors.ErrCodeInvalidRequest, "parse flags", err)
	}
	// Flag parsing stops at the first positional argument, such as the second
	// file of a shell glob passed to one -pods, and ignores every flag after it.
	if fs.NArg() > 0 {
		return options{}, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unexpected argument %q. Pass each file with its own -pods", fs.Arg(0)))
	}
	return opts, nil
}

// result is the outcome of a comparison.
type result struct {
	images       []mirror.ImageCoverage   // how the list covers each requested image
	emptyInputs  []string                 // pods files that hold no container, in argument order
	listWarnings []mirror.ComponentImages // components whose mirror list discovery warned
}

// run compares the images the pods files of opts request with its mirror
// list. It returns an error when a required path is missing, an input cannot
// be read, parsed or compared, or no pods file holds a container.
func run(ctx context.Context, opts options) (result, error) {
	if opts.mirrorList == "" || len(opts.pods) == 0 {
		return result{}, errors.New(errors.ErrCodeInvalidRequest, "-mirror-list and at least one -pods are required")
	}
	paths := append([]string{opts.mirrorList}, opts.pods...)
	data := make([][]byte, len(paths))
	for i, p := range paths {
		var err error
		if data[i], err = readFile(ctx, p, defaults.MaxClusterExportBytes); err != nil {
			return result{}, err
		}
	}
	listed, warned, err := mirrorImages(data[0])
	if err != nil {
		return result{}, err
	}
	var requested, empty []string
	for i, p := range opts.pods {
		images, perr := podImages(data[i+1])
		if perr != nil {
			return result{}, errors.Wrap(errors.ErrCodeInvalidRequest, "read "+p, perr)
		}
		if len(images) == 0 {
			empty = append(empty, p)
		}
		requested = append(requested, images...)
	}
	if len(requested) == 0 {
		return result{}, errors.New(errors.ErrCodeInvalidRequest,
			"no -pods input holds a container, so there is nothing to compare")
	}
	images, err := mirror.CompareImages(listed, requested)
	if err != nil {
		return result{}, err
	}
	return result{images: images, emptyInputs: empty, listWarnings: warned}, nil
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
func mirrorImages(data []byte) ([]string, []mirror.ComponentImages, error) {
	// A hauler or zarf export carries one of mirrorToolAPIVersions, and a
	// yaml or json one carries no apiVersion.
	var list struct {
		mirror.MirrorList `yaml:",inline"`
		APIVersion        string `yaml:"apiVersion"`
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
	var warned []mirror.ComponentImages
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
