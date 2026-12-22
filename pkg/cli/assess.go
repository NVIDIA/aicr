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

package cli

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
)

const (
	flagScanResults   = "scan-results"
	flagImagePlatform = "image-platform"
	flagOffline       = "offline"
	flagMinSeverity   = "min-severity"
	flagDigestsFrom   = "digests-from"
)

// assessSeverities are the values --min-severity accepts, lowest first.
var assessSeverities = []string{"negligible", "low", "medium", "high", "critical"}

func assessCmd() *cli.Command {
	return &cli.Command{
		Name:     "assess",
		Category: functionalCategoryName,
		Usage:    "Assess the container images a recipe deploys against your scan results (preview).",
		Description: `Lists every container image a resolved recipe deploys, the components that
use it and how (a controller, an operator-launched image, or a Helm hook Job),
the platforms the recipe's nodes need, each image's digest and published
platforms, and the scan results you supply matched to each image. It runs no
scanner: scan each image with your own tool, database and credentials, and
pass the results with --scan-results.

Required platforms come from the recipe: components on accelerated nodes
need the accelerator's architecture, and the rest need linux/amd64.
--image-platform replaces that set. Unless --offline, each image's registry is
asked for its digest and platforms with your Docker or Podman credentials.
--offline stops those requests only: charts still render as they do for
aicr mirror list, which can reach their repositories. An image that every use
runs with imagePullPolicy Never is reported as node-provided: the node already
holds it, so no registry is asked about it.

--digests-from reuses the digests an earlier aicr assess report of the same
recipe looked up in a registry, and their platform lists, such as the report
scans were planned from, so a tag that has moved or fails to resolve again keeps
the digest that was scanned. Only what is left without a digest is looked up.

Scan results are Grype JSON (grype -o json), one image platform per file.
--scan-results takes files or directories, whose *.json files are read.
Findings below --min-severity (high by default) are left out of the report;
each scan's counts still cover every severity.

The report is an ImageAssessment document (aicr.run/v1beta1). It is written
in full, then the command exits 6 when coverage is incomplete: an image
without a digest that is not node-provided, a required platform an image does
not publish or that was not checked, a component whose images could not all be
discovered, or, when scan results are given, a required platform no scan
covers. A scan that matches no recipe image is reported and does not change the
exit code.

This command is a preview; its report may change.

Examples:

List the images a recipe deploys and what a scan must cover:
  aicr assess --recipe recipe.yaml

Match scan results to the recipe:
  mkdir -p scans
  grype docker.io/alpine/kubectl:1.36.2 --platform linux/arm64 -o json > scans/kubectl-arm64.json
  aicr assess --recipe recipe.yaml --scan-results scans/ --format json --output assessment.json

Assess without registry access:
  aicr assess --recipe recipe.yaml --offline --scan-results scans/

Plan scans from one report, then match them against the same digests:
  aicr assess --recipe recipe.yaml --format json --output inventory.json
  aicr assess --recipe recipe.yaml --digests-from inventory.json --scan-results scans/`,
		Flags:  assessFlags(),
		Action: runAssessCmd,
	}
}

func assessFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{
			Name:    cmdNameRecipe,
			Aliases: []string{"r"},
			Usage: `Path/URI to a previously generated recipe.
	Supports: file paths, HTTP/HTTPS URLs, or ConfigMap URIs (cm://namespace/name).`,
			Required: true,
			Category: catInput,
		},
		&cli.StringSliceFlag{
			Name:     flagScanResults,
			Usage:    "Grype JSON scan result file, or a directory of them (repeatable)",
			Category: catInput,
		},
		&cli.StringSliceFlag{
			Name:     flagImagePlatform,
			Usage:    "platform every image must publish, such as linux/arm64; replaces the platforms derived from the recipe (repeatable)",
			Category: catInput,
		},
		withCompletions(&cli.StringFlag{
			Name:     flagMinSeverity,
			Value:    "high",
			Usage:    "list only findings at or above this severity (negligible, low, medium, high, critical); counts still cover every severity",
			Category: catInput,
		}, func() []string { return assessSeverities }),
		&cli.StringFlag{
			Name:     flagDigestsFrom,
			Usage:    "earlier aicr assess report of this recipe, such as one written without --scan-results, whose registry-looked-up image digests to reuse; only what is left without a digest is looked up",
			Category: catInput,
		},
		&cli.BoolFlag{
			Name:     flagOffline,
			Usage:    "make no image registry request: digests come only from image references, scan results and --digests-from (charts still render, which can reach their repositories)",
			Category: catInput,
		},
		dataFlag(),
		withFlag(),
		externalOnlyFlag(),
		configFlag(),
		kubeconfigFlag(),
		withCompletions(&cli.StringFlag{
			Name:     flagFormat,
			Aliases:  []string{"t"},
			Value:    string(serializer.FormatYAML),
			Usage:    "output format (yaml, json)",
			Category: catOutput,
		}, func() []string { return []string{string(serializer.FormatYAML), string(serializer.FormatJSON)} }),
		&cli.StringFlag{
			Name:     flagOutput,
			Aliases:  []string{"o"},
			Usage:    "output file path (default: stdout)",
			Category: catOutput,
		},
	}
}

func runAssessCmd(ctx context.Context, cmd *cli.Command) (err error) {
	if validErr := validateSingleValueFlags(cmd, cmdNameRecipe, "config", "data", "kubeconfig", flagMinSeverity, flagDigestsFrom, flagFormat, flagOutput); validErr != nil {
		return validErr
	}
	format := serializer.Format(cmd.String(flagFormat))
	if format != serializer.FormatYAML && format != serializer.FormatJSON {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unknown output format: %q, valid formats are: yaml, json", format))
	}
	platforms, err := parseImagePlatforms(cmd.StringSlice(flagImagePlatform))
	if err != nil {
		return err
	}
	opts := []aicr.AssessOption{
		aicr.WithAssessPlatforms(platforms...),
		aicr.WithAssessMinSeverity(cmd.String(flagMinSeverity)),
	}
	if cmd.Bool(flagOffline) {
		opts = append(opts, aicr.WithAssessOffline())
	}
	if cmd.IsSet(flagScanResults) {
		scans, readErr := readScanResults(ctx, cmd.StringSlice(flagScanResults))
		if readErr != nil {
			return readErr
		}
		opts = append(opts, aicr.WithAssessScans(scans...))
	}
	if path := cmd.String(flagDigestsFrom); path != "" {
		prior, readErr := readAssessmentFile(path)
		if readErr != nil {
			return readErr
		}
		opts = append(opts, aicr.WithAssessDigestsFrom(prior))
	}

	cfg, err := loadFacadeConfig(ctx, cmd)
	if err != nil {
		return err
	}
	client, err := recipeClientFromCmd(ctx, cmd, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	if err = checkOutputPaths(client, cmd.String(flagOutput)); err != nil {
		return err
	}
	rec, err := client.LoadRecipe(ctx, cmd.String(cmdNameRecipe), cmd.String("kubeconfig"))
	if err != nil {
		return err
	}

	slog.Info("assessing recipe images", "components", len(rec.Resolved().ComponentRefs), "offline", cmd.Bool(flagOffline))
	assessment, err := client.Assess(ctx, rec, opts...)
	if err != nil {
		return err
	}
	c := assessment.Coverage
	slog.Info("assessment complete", "images", c.Images, "nodeProvided", c.NodeProvided, "digests", c.Digests, "unresolved", c.Unresolved,
		"uncheckedPlatforms", c.UncheckedPlatforms, "missingPlatforms", c.MissingPlatforms, "scans", c.Scans,
		"unmatchedScans", c.UnmatchedScans, "unscannedPlatforms", c.UnscannedPlatforms,
		"incompleteComponents", len(c.IncompleteComponents))

	w, cleanup, err := resolveOutputWriter(cmd)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := cleanup(); closeErr != nil && err == nil {
			err = errors.Wrap(errors.ErrCodeInternal, "failed to close --output file", closeErr)
		}
	}()
	if err = writeComplexValue(w, assessment, format); err != nil {
		return err
	}
	if !c.Complete() {
		return errors.New(errors.ErrCodeUnavailable, incompleteMessage(assessment))
	}
	return nil
}

// parseImagePlatforms checks each value is os/architecture, with an optional
// /variant.
func parseImagePlatforms(values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, v := range values {
		for _, p := range strings.Split(v, ",") {
			p = strings.TrimSpace(p)
			parts := strings.Split(p, "/")
			if len(parts) < 2 || len(parts) > 3 || slices.Contains(parts, "") {
				return nil, errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("invalid --%s %q: want os/architecture, such as linux/arm64", flagImagePlatform, p))
			}
			out = append(out, p)
		}
	}
	return out, nil
}

// readScanResults reads every scan result the paths name: a file as given, and
// a directory's *.json files, sorted, without descending. It reads at most
// defaults.ScanResultFiles results.
func readScanResults(ctx context.Context, paths []string) ([]*aicr.ImageScan, error) {
	var files []string
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeNotFound, "read --"+flagScanResults+" "+p, err)
		}
		if !info.IsDir() {
			files = append(files, p)
			continue
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "list --"+flagScanResults+" "+p, err)
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				files = append(files, filepath.Join(p, e.Name()))
			}
		}
	}
	if len(files) > defaults.ScanResultFiles {
		return nil, errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("--%s names %d files, more than the %d one assessment reads",
				flagScanResults, len(files), defaults.ScanResultFiles))
	}
	scans := make([]*aicr.ImageScan, 0, len(files))
	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "read scan results")
		}
		scan, err := readScanFile(path)
		if err != nil {
			return nil, err
		}
		scans = append(scans, scan)
	}
	return scans, nil
}

func readScanFile(path string) (*aicr.ImageScan, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied scan result
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeNotFound, "open scan result "+path, err)
	}
	defer func() { _ = f.Close() }()
	return aicr.ReadGrypeScan(path, f)
}

func readAssessmentFile(path string) (*aicr.ImageAssessment, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied earlier report
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeNotFound, "open --"+flagDigestsFrom+" "+path, err)
	}
	defer func() { _ = f.Close() }()
	return aicr.ReadImageAssessment(path, f)
}

// incompleteMessage names what kept an assessment's coverage incomplete.
func incompleteMessage(a *aicr.ImageAssessment) string {
	c := a.Coverage
	var gaps []string
	for _, gap := range []struct {
		n    int
		what string
	}{
		{c.Unresolved, "images without a digest"},
		{c.MissingPlatforms, "images missing a required platform"},
		{c.UncheckedPlatforms, "images whose platforms were not checked"},
		{c.UnscannedPlatforms, "required image platforms without a scan"},
		{len(c.IncompleteComponents), "components not fully discovered (" + strings.Join(c.IncompleteComponents, ", ") + ")"},
	} {
		if gap.n > 0 {
			gaps = append(gaps, fmt.Sprintf("%d %s", gap.n, gap.what))
		}
	}
	return "image assessment incomplete: " + strings.Join(gaps, "; ")
}
