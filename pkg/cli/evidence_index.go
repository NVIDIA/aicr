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
	"slices"
	"strings"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/netutil"
)

const (
	flagIndexFile    = "index"
	flagIndexBundle  = "bundle"
	flagIndexCatalog = "catalog"
	flagIndexName    = "name"

	flagIndexCatalogDigest = "catalog-digest"
)

// addCatalogEvidenceCall is a variable so tests can observe the options the
// flags produce.
var addCatalogEvidenceCall = (*aicr.Client).AddCatalogEvidence

func evidenceIndexCmd() *cli.Command {
	return &cli.Command{
		Name:     "index",
		Category: functionalCategoryName,
		Usage:    "Maintain an EvidenceIndex of evidence bundles for an external catalog.",
		Commands: []*cli.Command{evidenceIndexAddCmd()},
	}
}

func evidenceIndexAddCmd() *cli.Command {
	return &cli.Command{
		Name:     "add",
		Category: functionalCategoryName,
		Usage:    "Verify an evidence bundle under a trust policy and add it to an EvidenceIndex.",
		Description: `The bundle is pulled by digest and verified under the evidence block of the
policy's rule for --catalog. Its entry is keyed by the bundled recipe's digest
and the catalog name. "aicr recipe --require-catalog-evidence" reads the index.

  aicr evidence index add --index evidence-index.yaml \
    --bundle ghcr.io/partner/evidence@sha256:<hex> \
    --catalog partner --policy policy.yaml`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:     flagIndexFile,
				Usage:    "EvidenceIndex file to add to, created when missing (required).",
				Category: catEvidence,
			},
			&cli.StringFlag{
				Name:     flagIndexBundle,
				Usage:    "Evidence bundle pinned by digest, registry/repository[:tag]@sha256:<hex> (required).",
				Category: catEvidence,
			},
			&cli.StringFlag{
				Name:     flagIndexCatalog,
				Usage:    "Name of the catalog the evidence is for (required).",
				Category: catEvidence,
			},
			&cli.StringFlag{
				Name: flagIndexCatalogDigest,
				Usage: "Content digest (sha256:...) of the catalog directory; " +
					"selects the dir rule whose match.digest equals it, as the gate does for --data.",
				Category: catEvidence,
			},
			&cli.StringFlag{
				Name:     flagEvidencePolicy,
				Usage:    "EvidenceTrustPolicy file that names who may sign evidence for the catalog (required).",
				Category: catEvidence,
			},
			&cli.StringFlag{
				Name:     flagIndexName,
				Usage:    "Name of an index this command creates (default: the --catalog value).",
				Category: catEvidence,
			},
			&cli.StringFlag{
				Name:     flagTrustRoot,
				Usage:    usageTrustRoot,
				Category: catEvidence,
			},
		},
		Action: runEvidenceIndexAddCmd,
	}
}

func runEvidenceIndexAddCmd(ctx context.Context, cmd *cli.Command) error {
	required := []string{flagIndexFile, flagIndexBundle, flagIndexCatalog, flagEvidencePolicy}
	optional := []string{flagIndexCatalogDigest, flagIndexName, flagTrustRoot}
	if err := validateSingleValueFlags(cmd, slices.Concat(required, optional)...); err != nil {
		return err
	}
	if cmd.Args().Present() {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unexpected argument %q: aicr evidence index add takes flags only", netutil.UnlessCredential(cmd.Args().First())))
	}
	for _, name := range required {
		if strings.TrimSpace(cmd.String(name)) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "--"+name+" is required")
		}
	}
	for _, name := range optional {
		if cmd.IsSet(name) && strings.TrimSpace(cmd.String(name)) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "--"+name+" requires a value")
		}
	}

	client, err := embeddedClient(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	opts := aicr.CatalogEvidenceAddOptions{
		Index:         cmd.String(flagIndexFile),
		Bundle:        cmd.String(flagIndexBundle),
		Catalog:       cmd.String(flagIndexCatalog),
		CatalogDigest: cmd.String(flagIndexCatalogDigest),
		Policy:        cmd.String(flagEvidencePolicy),
		TrustRoot:     cmd.String(flagTrustRoot),
	}
	// Left empty when not given, so an existing index of any name is accepted.
	if cmd.IsSet(flagIndexName) {
		opts.Name = cmd.String(flagIndexName)
	}
	entry, added, err := addCatalogEvidenceCall(client, ctx, opts)
	if err != nil {
		return err
	}
	verb := "added to"
	if !added {
		verb = "already listed in"
	}
	if _, err := fmt.Fprintf(cmd.Root().Writer, "%s %s: recipe %s, catalog %s, bundle %s@%s\n",
		verb, opts.Index, entry.RecipeDigest, entry.Catalog, entry.Bundle.OCI, entry.Bundle.Digest); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to write the confirmation", err)
	}
	return nil
}
