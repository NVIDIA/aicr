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
	"encoding/json"
	"fmt"
	"io"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
)

// recipeValidateNoCompositionFmt is the rejection for a catalog composition
// (--with or spec.recipe.catalogs): recipe validate checks one file or one
// --data directory, so accepting a composition would validate the wrong catalog
// and still report success. The argument names the setting that asked for it.
const recipeValidateNoCompositionFmt = "%s does not apply to recipe validate, which checks one file or one --data directory; " +
	"validate each catalog directory separately with --data, and do not pass a --config that sets spec.recipe.catalogs"

func recipeValidateCmd() *cli.Command {
	return &cli.Command{
		Name:  "validate",
		Usage: "Statically validate recipe catalog files without a cluster.",
		Description: `Validate an overlay, mixin, or registry file, or a catalog directory.
Use --data with a file to resolve references against that catalog.
Use --external-only with --data to validate a complete working-tree catalog.

Examples:
  aicr recipe validate --data recipes recipes/overlays/example.yaml
  aicr recipe validate --data recipes --external-only --format json
  aicr recipe validate --data recipes --format json --output report.json`,
		Flags: []cli.Flag{
			dataFlag(),
			externalOnlyFlag(),
			configFlag(),
			&cli.StringFlag{Name: flagFormat, Value: verifyFormatText, Usage: "Output format (text or json)", Category: catOutput},
		},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			// The recipe command's --with is inherited by this subcommand, but
			// a static check validates one file or directory, not a
			// composition. Accepting it would validate the wrong catalog and
			// still report success.
			if cmd.IsSet("with") {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(recipeValidateNoCompositionFmt, "--with"))
			}
			if err := validateSingleValueFlags(cmd, flagFormat, "data", "config", flagOutput); err != nil {
				return err
			}
			cfg, err := loadFacadeConfig(ctx, cmd)
			if err != nil {
				return err
			}
			// The same rule for a configured composition: this command never
			// reads spec.recipe.catalogs, so it would validate the embedded
			// catalog (or --data) and report success for the wrong thing.
			if len(cfg.CatalogList()) > 0 {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(recipeValidateNoCompositionFmt, "spec.recipe.catalogs"))
			}
			dataDir, externalOnly, err := catalogInputsFromCmd(cmd, cfg)
			if err != nil {
				return err
			}
			if cmd.Args().Len() > 1 || (cmd.Args().Len() == 0 && dataDir == "" && cfg.RecipeArtifacts().Inventory == "") {
				return errors.New(errors.ErrCodeInvalidRequest, "provide one file or --data <directory>")
			}
			format := cmd.String(flagFormat)
			if format != verifyFormatText && format != verifyFormatJSON {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unknown output format %q, valid formats are: text, json", format))
			}
			if err = rejectOutputOverInput(cmd, cmd.Args().First()); err != nil {
				return err
			}
			if output := serializerOutputPath(cmd.String(flagOutput)); output != "" {
				if err = aicr.CheckCatalogOutputPath(dataDir, output); err != nil {
					return err
				}
			}
			var diagnostics []aicr.RecipeDiagnostic
			if externalOnly {
				diagnostics, err = aicr.ValidateExternalRecipeCatalogWithArtifacts(ctx, cmd.Args().First(), dataDir, cfg.RecipeArtifacts())
			} else {
				diagnostics, err = aicr.ValidateRecipeCatalogWithArtifacts(ctx, cmd.Args().First(), dataDir, cfg.RecipeArtifacts())
			}
			if err != nil {
				return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "failed to validate recipe data")
			}
			if diagnostics == nil {
				diagnostics = []aicr.RecipeDiagnostic{}
			}
			// Written before the severity check so a failed validation still
			// leaves its report at --output.
			if err := writeReport(ctx, cmd, serializer.Format(format), diagnostics, func(w io.Writer) error {
				return writeRecipeDiagnostics(w, format, diagnostics)
			}); err != nil {
				return err
			}
			for _, d := range diagnostics {
				if d.Severity == "error" {
					return errors.New(errors.ErrCodeInvalidRequest, "recipe validation failed")
				}
			}
			return nil
		},
	}
}

// writeRecipeDiagnostics renders diagnostics to w as text or JSON.
func writeRecipeDiagnostics(w io.Writer, format string, diagnostics []aicr.RecipeDiagnostic) error {
	if format == verifyFormatJSON {
		encoder := json.NewEncoder(w)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(diagnostics); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to write validation report", err)
		}
		return nil
	}
	if len(diagnostics) == 0 {
		if _, err := fmt.Fprintln(w, "Recipe validation passed."); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to write validation report", err)
		}
		return nil
	}
	for _, d := range diagnostics {
		if _, err := fmt.Fprintf(w, "%s: %s: %s: %s\n", d.Severity, d.File, d.Field, d.Message); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "failed to write validation report", err)
		}
	}
	return nil
}
