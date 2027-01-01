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
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	"aicr.run/pkg/bundler/config"
	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/deprecation"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/mirror"
	"aicr.run/pkg/recipe"
)

const flagAllowIncomplete = "allow-incomplete"

// incompleteListNotice announces that aicr mirror list stops writing a list with
// a gap unless the caller accepts it.
var incompleteListNotice = deprecation.Notice{
	Subject:     "an incomplete image list from aicr mirror list without --allow-incomplete",
	Replacement: "a recipe that lists with no such warning, or --allow-incomplete,",
	RemovedIn:   "v2.0.0",
	Anchor:      "incomplete-lists-from-aicr-mirror-list",
}

// warnDeprecated is deprecation.Warn, a variable so tests can observe each
// notice.
var warnDeprecated = deprecation.Warn

func mirrorCmd() *cli.Command {
	return &cli.Command{
		Name:     "mirror",
		Category: functionalCategoryName,
		Usage:    "Discover container images and Helm charts for air-gapped mirroring.",
		Commands: []*cli.Command{
			mirrorListCmd(),
			mirrorCheckCmd(),
		},
	}
}

func mirrorListCmd() *cli.Command {
	return &cli.Command{
		Name:  "list",
		Usage: "List all container images and Helm charts referenced by a recipe.",
		Description: `Discovers container images by rendering Helm charts and manifests
with recipe-resolved values, and adds the images each component declares in
its images.yaml for the chart version it deploys, or for the operator image its
rendered manifests run, such as images its operator launches at run time. The
output feeds air-gap mirroring tools.

Accepts recipe input the same two ways as other commands:
  1. --recipe <path> to load a previously generated recipe
  2. Query parameters (--service, --accelerator, etc.) to resolve a recipe

Use --set to override values that affect which images appear (e.g.,
enabling/disabling sub-components), and --set-json or --set-file for a list, an
object or a value that holds a comma. Pass the overrides you bundle with. An
override of a component that is not listed is an error, as it is for bundle. A
declared image with a template is listed at the reference the template resolves
to in the chart render, so it follows them. One with no template, or whose
template does not resolve, is listed at the reference its images.yaml names,
the latter with a warning. A declared image with an enabledBy is left out when
the chart value it names is false.

A gap is a warning that the list may miss an image, or name one at a reference
other than the one deployed. A manifest that cannot be read fails the command.
Any other gap does from v2.0.0. Pass --allow-incomplete to write the list with
its gaps, or --allow-incomplete=false to fail on every gap now. A failed command
writes no list. An image in a manifest that is not valid is left out with a
warning that is not a gap.

Output formats:
  yaml    Machine-readable YAML (default)
  json    Machine-readable JSON
  hauler  Hauler manifest (content.hauler.cattle.io/v1)
  zarf    Zarf package config (ZarfPackageConfig)

Examples:

List images from a recipe file:
  aicr mirror list --recipe recipe.yaml

List images with query parameters:
  aicr mirror list --service eks --accelerator h100 --intent training --os ubuntu

Output Hauler manifest for air-gap mirroring:
  aicr mirror list --recipe recipe.yaml --format hauler > hauler-manifest.yaml

Output Zarf package config:
  aicr mirror list --recipe recipe.yaml --format zarf > zarf.yaml

Override a value that affects image discovery:
  aicr mirror list --recipe recipe.yaml --set gpuoperator:driver.enabled=false

Override an object value, read from a file:
  aicr mirror list --recipe recipe.yaml --set-file gpuoperator:driver=driver.yaml

Save to a file:
  aicr mirror list --recipe recipe.yaml --format hauler --output manifest.yaml

Fail on any gap in the list:
  aicr mirror list --recipe recipe.yaml --allow-incomplete=false`,
		Flags:  mirrorListFlags(),
		Action: runMirrorListCmd,
	}
}

func mirrorListFlags() []cli.Flag {
	// Start with the recipe criteria flags (service, accelerator, etc.).
	flags := recipeCmdFlags()

	// Filter out the default --format and --output flags — mirror list uses
	// its own format flag with mirror-specific valid values, and its own
	// output flag.
	filtered := make([]cli.Flag, 0, len(flags))
	for _, f := range flags {
		if flagMatchesName(f, flagFormat) || flagMatchesName(f, flagOutput) || flagMatchesName(f, flagRequireEvidence) {
			continue
		}
		filtered = append(filtered, f)
	}

	return append(filtered,
		&cli.StringFlag{
			Name:    cmdNameRecipe,
			Aliases: []string{"r"},
			Usage: `Path/URI to previously generated recipe.
	Supports: file paths, HTTP/HTTPS URLs, or ConfigMap URIs (cm://namespace/name).`,
			Category: catInput,
		},
		&cli.StringSliceFlag{
			Name: "set",
			Usage: `Override values that affect image discovery
	(format: component:path.to.field=value, e.g., --set gpuoperator:driver.enabled=false).
	A comma separates two overrides. Use --set-json for a value that holds one.`,
			Category: catInput,
		},
		&cli.GenericFlag{
			Name:  "set-json",
			Value: &wholeValues{},
			Usage: `Override values with a JSON-encoded scalar, list, or object
	(format: component:path.to.field=<json>, can be repeated).
	Object values deep-merge into existing maps. Lists and scalars replace.
	Takes precedence over --set on the same path.`,
			Category: catInput,
		},
		&cli.GenericFlag{
			Name:  "set-file",
			Value: &wholeValues{},
			Usage: `Override values by reading a JSON/YAML value from a file
	(format: component:path.to.field=<filepath>, can be repeated). Merge
	semantics match --set-json, which wins on the same path.`,
			Category: catInput,
		},
		withCompletions(&cli.StringFlag{
			Name:     flagFormat,
			Aliases:  []string{"f"},
			Value:    string(mirror.FormatYAML),
			Usage:    fmt.Sprintf("output format (%s)", strings.Join(mirror.SupportedFormats(), ", ")),
			Category: catOutput,
		}, mirror.SupportedFormats),
		&cli.StringFlag{
			Name:     flagOutput,
			Aliases:  []string{"o"},
			Usage:    "output file path (default: stdout)",
			Category: catOutput,
		},
		&cli.BoolFlag{
			Name: flagAllowIncomplete,
			Usage: `Write the list even when an image may be missing from it. Set to false to
	fail on every gap. When not set, only some gaps fail the command until v2.0.0.`,
			Category: catOutput,
		},
	)
}

// flagMatchesName returns true if a CLI flag has the given name among its names.
func flagMatchesName(f cli.Flag, name string) bool {
	return slices.Contains(f.Names(), name)
}

//nolint:gocyclo // linear option resolution
func runMirrorListCmd(ctx context.Context, cmd *cli.Command) (err error) {
	if validErr := validateSingleValueFlags(cmd, "recipe", "service", "accelerator",
		"intent", "os", "platform", flagProfile, flagGKETCPXOInterfaces, flagInheritFrom, flagInherit, "snapshot", "config", "format", "output", flagAllowIncomplete); validErr != nil {
		return validErr
	}
	// A bool value that follows a space is an argument, which leaves the flag true.
	if cmd.IsSet(flagAllowIncomplete) && cmd.Args().Present() {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unexpected argument %q. Join a bool to its flag as in --%s=false", cmd.Args().First(), flagAllowIncomplete))
	}

	// Validate format early (fail-fast on pure input errors).
	format := mirror.Format(cmd.String("format"))
	if !isValidMirrorFormat(format) {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("unknown output format: %q, valid formats are: %s",
				format, strings.Join(mirror.SupportedFormats(), ", ")))
	}

	cfg, err := loadFacadeConfig(ctx, cmd)
	if err != nil {
		return err
	}

	// Build ONE per-command Client bound to the resolved data source. Both
	// recipe-resolution paths (--recipe load and criteria resolve) run through
	// it, replacing the old process-global data provider.
	client, err := recipeClientFromCmd(ctx, cmd, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	if err = checkOutputPaths(client, cmd.String("output")); err != nil {
		return err
	}

	// Resolve recipe: --recipe takes precedence over query parameters.
	rec, err := resolveRecipeForMirror(ctx, cmd, cfg, client)
	if err != nil {
		return err
	}

	// Parse --set overrides.
	var valueOverrides []config.ComponentPath
	if cmd.IsSet("set") {
		raw := cmd.StringSlice("set")
		valueOverrides, err = config.ParseValueOverrides(raw)
		if err != nil {
			return errors.Wrap(errors.ErrCodeInvalidRequest, "invalid --set", err)
		}
	}
	parsed, err := resolveTypedOverrides(cmd)
	if err != nil {
		return err
	}
	typedOverrides := make([]aicr.MirrorTypedValueOverride, 0, len(parsed))
	for _, override := range parsed {
		typedOverrides = append(typedOverrides, aicr.MirrorTypedValueOverride(override))
	}

	// Discovery runs through the facade (#2025); this command stays a thin
	// adapter that renders what it returns.
	slog.Info("discovering images and charts", "components", len(rec.ComponentRefs))

	inventory, err := client.MirrorInventory(ctx, aicr.WrapResolved(rec),
		aicr.WithMirrorValueOverrides(facadeValueOverrides(valueOverrides)),
		aicr.WithMirrorTypedValueOverrides(typedOverrides))
	if err != nil {
		return err
	}

	slog.Info("discovery complete",
		"images", len(inventory.Images),
		"charts", len(inventory.Charts),
		"components", len(inventory.Components))

	if err = checkMirrorGaps(cmd, inventory); err != nil {
		return err
	}

	// Rendering stays here on purpose: Hauler and Zarf are third-party schemas,
	// and the SDK does not freeze them as contract.
	result := mirrorListFromInventory(inventory)

	// Resolve output writer.
	w, cleanup, resolveErr := resolveOutputWriter(cmd)
	if resolveErr != nil {
		return resolveErr
	}
	defer func() {
		// Writable Close flushes buffered data; surface the error so a
		// truncated --output file isn't reported as success.
		if closeErr := cleanup(); closeErr != nil && err == nil {
			err = errors.Wrap(errors.ErrCodeInternal, "failed to close --output file", closeErr)
		}
	}()

	return mirror.Render(w, result, format)
}

// checkMirrorGaps returns an ErrCodeInvalidRequest error when inventory has a gap
// that --allow-incomplete does not accept. With the flag not set, a gap that is
// not enforced is announced by incompleteListNotice and is no error.
func checkMirrorGaps(cmd *cli.Command, inventory *aicr.MirrorInventory) error {
	if cmd.Bool(flagAllowIncomplete) {
		return nil
	}
	if err := inventory.IncompleteError(cmd.IsSet(flagAllowIncomplete)); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "no list written. Fix each cause, or pass --"+
			flagAllowIncomplete+" to write the list with its gaps", err)
	}
	if inventory.IncompleteError(true) != nil {
		warnDeprecated(incompleteListNotice)
	}
	return nil
}

// resolveRecipeForMirror loads a recipe from --recipe flag or builds one
// from query parameters (--service, --accelerator, etc.), through the
// supplied per-command aicr.Client. Both branches are now Client-based:
//
//   - --recipe path: client.LoadRecipe hydrates overlays against the Client's
//     own DataProvider rather than the process-global. rec.Resolved() returns
//     the raw *recipe.RecipeResult the mirror Lister.Discover needs.
//   - criteria path: buildRecipeFromCmdWithConfig resolves through the same
//     Client and parses criteria against its per-provider registry. The
//     caller seeds that registry via client.LoadCatalog before this call so
//     a `--data` overlay's non-OSS criteria values validate.
func resolveRecipeForMirror(ctx context.Context, cmd *cli.Command, cfg *aicr.Config, client *aicr.Client) (*recipe.RecipeResult, error) {
	recipePath := cmd.String("recipe")
	if recipePath != "" {
		if cmd.IsSet(flagProfile) || cfg.RecipeProfile() != "" {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"--profile/spec.recipe.profile selects during criteria resolution and cannot be combined with --recipe")
		}
		if cmd.IsSet(flagGKETCPXOInterfaces) {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"--gke-tcpxo-interfaces applies during criteria resolution and cannot be combined with --recipe; the recipe file already records the mapping")
		}
		if cmd.IsSet(flagInheritFrom) || cmd.IsSet(flagInherit) {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"--inherit-from/--inherit pin component identity during criteria resolution and cannot be combined with --recipe. The recipe file already records the identity it resolved to")
		}
		// The config-file mapping is equally a criteria-resolution input; the
		// recipe file on disk already records its mapping. Mirror the profile
		// guard's flag-or-config check.
		if _, set, cfgErr := cfg.RecipeGKETCPXOInterfaces(); cfgErr != nil {
			return nil, cfgErr
		} else if set {
			return nil, errors.New(errors.ErrCodeInvalidRequest,
				"spec.recipe.configuration.gke.tcpxoInterfaces applies during criteria resolution and cannot be combined with --recipe; the recipe file already records the mapping")
		}
		slog.Info("loading recipe from file", "path", recipePath)

		loaded, err := client.LoadRecipe(ctx, recipePath, cmd.String("kubeconfig"))
		if err != nil {
			return nil, err
		}
		// Lister.Discover needs the raw *recipe.RecipeResult (constraints,
		// component refs); Resolved() returns the Client-owned internal recipe.
		return loaded.Resolved(), nil
	}

	// Criteria-based resolution: seed the Client's per-provider criteria
	// registry before parsing criteria, then resolve through the same Client.
	if err := client.LoadCatalog(ctx); err != nil {
		return nil, err
	}
	resolved, err := buildRecipeFromCmdWithConfig(ctx, cmd, cfg, client)
	if err != nil {
		return nil, err
	}
	return resolved.Resolved(), nil
}

// resolveOutputWriter returns a writer for the mirror list output. When
// --output is set, it opens a file; otherwise it uses cmd.Root().Writer
// (which defaults to stdout). The returned closer flushes/closes a writable
// file; the caller MUST invoke it and propagate any error so a partial write
// to --output is not reported as success.
func resolveOutputWriter(cmd *cli.Command) (io.Writer, func() error, error) {
	output := cmd.String("output")
	if output == "" {
		return cmd.Root().Writer, func() error { return nil }, nil
	}

	f, err := os.Create(output) //nolint:gosec // operator-supplied destination
	if err != nil {
		return nil, nil, errors.Wrap(errors.ErrCodeInternal, "failed to create output file", err)
	}

	return f, f.Close, nil
}

// isValidMirrorFormat checks if the given format is in the supported list.
func isValidMirrorFormat(f mirror.Format) bool {
	return slices.Contains(mirror.SupportedFormats(), string(f))
}

// mirrorListFromInventory projects the facade inventory back onto the
// renderer's input shape.
//
// The projection lives here rather than in the facade because the JSON and YAML
// tags on pkg/mirror.MirrorList define this command's published output. Moving
// them into pkg/client/v1 would make the CLI's serialization an SDK contract,
// which is the opposite of the split #2025 chose.
func mirrorListFromInventory(inventory *aicr.MirrorInventory) *mirror.MirrorList {
	if inventory == nil {
		return nil
	}

	list := &mirror.MirrorList{
		Images: inventory.Images,
		Metadata: mirror.MirrorListMetadata{
			RecipeVersion: inventory.RecipeVersion,
			Criteria:      inventory.Criteria,
		},
	}
	for _, chart := range inventory.Charts {
		list.Charts = append(list.Charts, mirror.ChartRef{
			Name:       chart.Name,
			Repository: chart.Repository,
			Chart:      chart.Chart,
			Version:    chart.Version,
			Namespace:  chart.Namespace,
		})
	}
	for _, component := range inventory.Components {
		list.Components = append(list.Components, mirror.ComponentImages{
			Component: component.Component,
			Type:      component.Type,
			Images:    component.Images,
			Warnings:  component.Warnings,
		})
	}
	return list
}

// facadeValueOverrides projects parsed --set entries onto the facade shape.
//
// The facade deliberately does not accept pkg/bundler/config.ComponentPath, so
// the conversion happens here rather than putting an internal type in the
// frozen SDK surface.
func facadeValueOverrides(overrides []config.ComponentPath) []aicr.MirrorValueOverride {
	if overrides == nil {
		return nil
	}
	out := make([]aicr.MirrorValueOverride, 0, len(overrides))
	for _, override := range overrides {
		out = append(out, aicr.MirrorValueOverride{
			Component: override.Component,
			Path:      override.Path,
			Value:     override.Value,
		})
	}
	return out
}
