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

package cli

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
)

const (
	flagMirrorList     = "mirror-list"
	flagPods           = "pods"
	flagFailOnMismatch = "fail-on-mismatch"
)

func mirrorCheckCmd() *cli.Command {
	return &cli.Command{
		Name: "check",
		// A path may hold a comma.
		DisableSliceFlagSeparator: true,
		Usage:                     "Report images a cluster's pods request that a mirror list does not cover.",
		Description: `Compares a file aicr mirror list wrote with one or more exported pod lists.
It checks the image of every regular, init and ephemeral container and of every
image volume in the exports, injected ones included. It reads only these files
and contacts no cluster or registry.

It prints one tab-separated line per image the list does not cover:
  missing   <image>           the list does not name the image
  mismatch  <image> <reason>  the list names it only in a form a mirror may not
                              serve as requested, such as with a digest when the
                              pod pulls by tag

It exits 2 when it prints an image, and also on invalid input, which prints
nothing to stdout. A flag that cannot be parsed exits 1 and prints this help.
With --fail-on-mismatch=false only a missing image fails.

Generate the mirror list with the aicr release, --data directory and overrides
the deployed bundle used. A mirror list does not include image volumes, so their
images can print as missing. Mirror those by hand. A pod that is absent at
export time is not checked.

An export holds inline environment values. The umask in the example makes a new
file readable only by you, and an existing file keeps its permissions.

Examples:

Check a cluster against the list its images were mirrored from:
  aicr mirror list --recipe recipe.yaml --format json --output mirror.json
  (umask 077 && kubectl get pods -A -o json > pods.json)
  aicr mirror check --mirror-list mirror.json --pods pods.json

Check several exports, such as one per namespace:
  aicr mirror check --mirror-list mirror.json --pods gpu.json --pods net.json

Fail only on an image the list does not name:
  aicr mirror check --mirror-list mirror.json --pods pods.json --fail-on-mismatch=false`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     flagMirrorList,
				Usage:    "file aicr mirror list wrote in its yaml or json format (required)",
				Category: catInput,
			},
			&cli.StringSliceFlag{
				Name:     flagPods,
				Usage:    "file holding a kubectl get pods -o json list (required, repeatable)",
				Category: catInput,
			},
			&cli.BoolFlag{
				Name:  flagFailOnMismatch,
				Value: true,
				Usage: "Exit with non-zero status if the list names an image only in a form a mirror " +
					"may not serve as requested. A missing image always fails",
			},
		},
		Action: runMirrorCheckCmd,
	}
}

func runMirrorCheckCmd(ctx context.Context, cmd *cli.Command) error {
	if err := validateSingleValueFlags(cmd, flagMirrorList, flagFailOnMismatch); err != nil {
		return err
	}
	// The second file of a shell glob passed to one --pods is an argument, and
	// so is a bool value that follows a space.
	if cmd.Args().Present() {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unexpected argument %q. Pass each file with its own --%s, and join a bool to its flag as in --%s=false",
			cmd.Args().First(), flagPods, flagFailOnMismatch))
	}
	mirrorList, pods := cmd.String(flagMirrorList), cmd.StringSlice(flagPods)
	if mirrorList == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "--"+flagMirrorList+" is required")
	}
	if len(pods) == 0 || slices.Contains(pods, "") {
		return errors.New(errors.ErrCodeInvalidRequest, "--"+flagPods+" is required, and no value may be empty")
	}

	client, err := embeddedClient(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	report, err := client.MirrorCheck(ctx, aicr.MirrorCheckRequest{
		MirrorList: mirrorList,
		Pods:       pods,
	})
	if err != nil {
		return err
	}
	for _, c := range report.ListWarnings {
		for _, w := range c.Warnings {
			slog.Warn("mirror list discovery warned, so the component's images may print as missing",
				"component", c.Component, "warning", w)
		}
	}
	for _, p := range report.EmptyPods {
		slog.Warn("input holds no container, so it adds nothing to the comparison", "pods", p)
	}

	var missing, mismatch []string
	for _, c := range report.Images {
		switch c.Coverage {
		case aicr.MirrorMissing:
			missing = append(missing, fmt.Sprintf("%s\t%s", c.Coverage, c.Image))
		case aicr.MirrorMismatch:
			mismatch = append(mismatch, fmt.Sprintf("%s\t%s\t%s", c.Coverage, c.Image, c.Reason))
		case aicr.MirrorCovered:
		}
	}
	for _, line := range slices.Concat(mismatch, missing) {
		if _, err := fmt.Fprintln(cmd.Root().Writer, line); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "write images", err)
		}
	}
	if report.FailsRun(cmd.Bool(flagFailOnMismatch)) {
		return errors.New(errors.ErrCodeConflict, fmt.Sprintf(
			"mirror check failed: %d image(s) missing from the mirror list, %d listed only in another form",
			len(missing), len(mismatch)))
	}
	slog.Info("no image is missing from the mirror list", "images", len(report.Images), "mismatch", len(mismatch))
	return nil
}
