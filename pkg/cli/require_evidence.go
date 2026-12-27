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
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
)

// requireCatalogEvidenceCall is a variable so tests can observe the options
// the flags produce.
var requireCatalogEvidenceCall = (*aicr.Client).RequireCatalogEvidence

// catalogEvidenceFlags are the flags of the gate on recipes from a
// non-embedded catalog.
func catalogEvidenceFlags() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{
			Name:  flagRequireCatalogEvidence,
			Local: true,
			Usage: "Refuse a recipe from a non-embedded catalog unless --evidence-index holds evidence " +
				"for it that verifies under --policy.",
			Category: catQueryParameters,
		},
		&cli.StringFlag{
			Name:     flagEvidenceIndex,
			Local:    true,
			Usage:    "EvidenceIndex file listing evidence bundles by recipe digest and catalog name.",
			Category: catQueryParameters,
		},
		&cli.StringFlag{
			Name:     flagEvidencePolicy,
			Local:    true,
			Usage:    "EvidenceTrustPolicy file that admits the catalog and names who may sign its evidence.",
			Category: catQueryParameters,
		},
		&cli.StringFlag{
			Name:     flagTrustRoot,
			Local:    true,
			Usage:    usageTrustRoot,
			Category: catQueryParameters,
		},
	}
}

// rejectCatalogEvidenceFlagsBeforeSubcommand refuses a gate flag given to
// `aicr recipe` ahead of one of its subcommands. Local keeps a subcommand from
// accepting the flag, but the parent still parses it there and no subcommand
// applies it.
func rejectCatalogEvidenceFlagsBeforeSubcommand(ctx context.Context, cmd *cli.Command) (context.Context, error) {
	sub := cmd.Command(cmd.Args().First())
	if sub == nil {
		return ctx, nil
	}
	for _, f := range catalogEvidenceFlags() {
		if name := f.Names()[0]; cmd.IsSet(name) {
			return ctx, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
				"--%s was given before %q, which does not take it: it applies to %s alone",
				name, sub.Name, cmd.FullName()))
		}
	}
	return ctx, nil
}

// checkCatalogEvidenceFlags refuses a gate flag that is blank, lacks a flag it
// needs, or is combined with the committed-pointer check.
func checkCatalogEvidenceFlags(cmd *cli.Command, cfg *aicr.Config) error {
	const gate = "--" + flagRequireCatalogEvidence
	values := []string{flagEvidenceIndex, flagEvidencePolicy, flagTrustRoot}
	for _, name := range values {
		if cmd.IsSet(name) && strings.TrimSpace(cmd.String(name)) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "--"+name+" requires a file path")
		}
	}
	if !cmd.Bool(flagRequireCatalogEvidence) {
		for _, name := range values {
			if cmd.IsSet(name) {
				return errors.New(errors.ErrCodeInvalidRequest, "--"+name+" requires "+gate)
			}
		}
		return nil
	}
	for _, name := range []string{flagEvidenceIndex, flagEvidencePolicy} {
		if !cmd.IsSet(name) {
			return errors.New(errors.ErrCodeInvalidRequest, gate+" requires --"+name)
		}
	}
	if cmd.Bool(flagRequireEvidence) {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"%s cannot be combined with --%s", gate, flagRequireEvidence))
	}
	if cfg != nil && cfg.IsRequireEvidence() {
		return errors.New(errors.ErrCodeInvalidRequest,
			gate+" cannot be combined with spec.recipe.requireEvidence: true in --config; unset spec.recipe.requireEvidence")
	}
	// With nothing requested, only AICR_REQUIRE_EVIDENCE can turn this on.
	fromEnv, err := aicr.PublishedEvidenceRequired("", false)
	if err != nil {
		return err
	}
	if fromEnv {
		return errors.New(errors.ErrCodeInvalidRequest,
			gate+" cannot be combined with AICR_REQUIRE_EVIDENCE; unset AICR_REQUIRE_EVIDENCE")
	}
	return nil
}

// requireCatalogEvidence rejects a resolved recipe with no indexed evidence
// that verifies, and otherwise reports on stderr what admitted it. It is a
// no-op without --require-catalog-evidence.
func requireCatalogEvidence(ctx context.Context, cmd *cli.Command, client *aicr.Client, result *aicr.RecipeResult) error {
	if !cmd.Bool(flagRequireCatalogEvidence) {
		return nil
	}
	v, err := requireCatalogEvidenceCall(client, ctx, result, aicr.CatalogEvidenceOptions{
		Index:     cmd.String(flagEvidenceIndex),
		Policy:    cmd.String(flagEvidencePolicy),
		TrustRoot: cmd.String(flagTrustRoot),
	})
	if err != nil {
		return err
	}
	// An index entry's recipe name is optional free text that nothing
	// verifies.
	name := cmp.Or(v.Entry.Recipe, v.Entry.RecipeDigest)
	if strings.ContainsFunc(name, func(r rune) bool { return !strconv.IsPrint(r) }) {
		name = strconv.Quote(name)
	}
	if _, err = fmt.Fprintf(cmd.Root().ErrWriter, "catalog evidence: %s admitted by %s@%s (signer %s, %s)\n",
		name, v.Entry.Bundle.OCI, v.Entry.Bundle.Digest, v.SignerIdentity, v.Class); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to write the catalog evidence line", err)
	}
	return nil
}

// evidenceRequested reports whether the flag or the config field asks for the
// committed-pointer check. The environment is applied by the facade, and a
// false flag does not turn an enabled environment variable off.
func evidenceRequested(cmd *cli.Command, cfg *aicr.Config) bool {
	if cmd != nil && cmd.Bool(flagRequireEvidence) {
		return true
	}
	return cfg != nil && cfg.IsRequireEvidence()
}

// requirePublishedEvidence rejects a resolved recipe that has no committed
// evidence pointer. It is a no-op unless the flag, config, or environment
// opts in, so the default resolve path does not list the catalog again.
func requirePublishedEvidence(ctx context.Context, cmd *cli.Command, cfg *aicr.Config, client *aicr.Client, result *aicr.RecipeResult) error {
	required, err := aicr.PublishedEvidenceRequired("", evidenceRequested(cmd, cfg))
	if err != nil || !required {
		return err
	}
	return client.RequirePublishedEvidence(ctx, result)
}
