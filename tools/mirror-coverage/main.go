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
	"context"
	stderrors "errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
)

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
	res, err := mirror.CompareFiles(context.Background(), opts.mirrorList, opts.pods)
	if err != nil {
		slog.Error("compare images", "error", err)
		return exitError
	}
	for _, c := range res.ListWarnings {
		for _, w := range c.Warnings {
			slog.Warn("mirror list discovery warned, so the component's images may print as missing",
				"component", c.Component, "warning", w)
		}
	}
	for _, p := range res.EmptyInputs {
		slog.Warn("input holds no container, so it adds nothing to the comparison", "pods", p)
	}
	var lines []string
	missing, mismatch := 0, 0
	for _, c := range res.Images {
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
