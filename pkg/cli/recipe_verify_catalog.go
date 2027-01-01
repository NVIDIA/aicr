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
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	aicr "aicr.run/pkg/client/v1"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/internal/termtext"
)

const (
	flagIdentityPattern = "identity-pattern"
	flagCatalogRef      = "ref"
	flagCatalogDir      = "dir"
	flagCatalogReport   = "report"

	envCatalogIdentityPattern = "AICR_CATALOG_IDENTITY_PATTERN"

	bundlePathArg = "<bundle-path>"
)

// verifyCatalogCall is a variable so tests can choose the verified identity.
var verifyCatalogCall = (*aicr.Client).VerifyCatalog

func recipeVerifyCatalogCmd() *cli.Command {
	return &cli.Command{
		Name:      "verify-catalog",
		Usage:     "Verify the embedded recipe catalog against its Sigstore bundle, or an OCI or directory catalog against a trust policy.",
		ArgsUsage: "[" + bundlePathArg + "]",
		Description: `Recomputes the deterministic SHA-256 over the embedded registry.yaml and
validators/catalog.yaml, then verifies the digest against the provided
Sigstore bundle (.sigstore.json), pinned to the identity of the AICR release
workflow in NVIDIA/aicr.

The bundle is distributed as a release asset (recipe-catalog.sigstore.json)
alongside each tagged aicr binary. Download it from the GitHub Releases page
for the version you are running:

  curl -Lo recipe-catalog.sigstore.json \
    https://github.com/NVIDIA/aicr/releases/download/vX.Y.Z/recipe-catalog.sigstore.json

  aicr recipe verify-catalog recipe-catalog.sigstore.json

With --ref or --dir, a third-party catalog is verified instead of the
embedded one, and nothing is loaded. --ref pulls a digest-pinned OCI catalog
artifact and admits it only when its signature satisfies the built-in nvidia
rule or a --policy oci catalog rule for its repository. --dir admits a local
catalog directory only when a --policy dir catalog rule pins its content
digest. Either way the catalog's metadata.name must be the one the admitting
rule allows, and --report writes the verification record as JSON.

Exit code is 0 on success, non-zero on any verification failure.`,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    flagIdentityPattern,
				Usage:   "Override the AICR release workflow certificate identity regexp. Must begin with https://github.com/NVIDIA/aicr/ (a leading ^ is allowed; github\\.com also accepted) and must not use top-level alternation.",
				Sources: cli.EnvVars(envCatalogIdentityPattern),
			},
			&cli.StringFlag{
				Name:  flagCatalogRef,
				Usage: "Verify a digest-pinned OCI catalog artifact (registry/repo@sha256:<hex>, oci:// allowed) instead of the embedded catalog's bundle.",
			},
			&cli.StringFlag{
				Name:  flagCatalogDir,
				Usage: "Verify a local catalog directory against a --policy dir rule that pins its content digest.",
			},
			&cli.StringFlag{
				Name:  flagEvidencePolicy,
				Usage: "EvidenceTrustPolicy file with catalog rules; the built-in nvidia rule always applies.",
			},
			&cli.StringFlag{
				Name:  flagCatalogReport,
				Usage: "Write the verification record as JSON to this file.",
			},
		},
		Action: runRecipeVerifyCatalogCmd,
	}
}

func runRecipeVerifyCatalogCmd(ctx context.Context, cmd *cli.Command) error {
	if err := checkVerifyCatalogFlags(cmd); err != nil {
		return err
	}
	if !cmd.IsSet(flagCatalogRef) && !cmd.IsSet(flagCatalogDir) {
		return verifyEmbeddedCatalog(ctx, cmd)
	}

	client, err := embeddedClient(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	record, err := client.VerifyCatalogArtifact(ctx, aicr.CatalogArtifactVerifyOptions{
		Ref:    cmd.String(flagCatalogRef),
		Dir:    cmd.String(flagCatalogDir),
		Policy: cmd.String(flagEvidencePolicy),
	})
	if err != nil {
		return err
	}
	logCatalogWarnings(record)
	if cmd.IsSet(flagCatalogReport) {
		if err = writeCatalogReport(cmd.String(flagCatalogReport), record); err != nil {
			return err
		}
	}
	printCatalogArtifactVerification(cmd.Root().Writer, record)
	return nil
}

// checkVerifyCatalogFlags refuses a flag combination that names no single
// input or that pairs flags across the embedded and artifact modes.
func checkVerifyCatalogFlags(cmd *cli.Command) error {
	if err := validateSingleValueFlags(cmd, flagCatalogRef, flagCatalogDir, flagEvidencePolicy, flagCatalogReport); err != nil {
		return err
	}
	for _, flag := range []struct{ name, want string }{
		{flagEvidencePolicy, "a path to an EvidenceTrustPolicy file"},
		{flagCatalogRef, "a digest-pinned OCI reference"},
		{flagCatalogDir, "a catalog directory"},
		{flagCatalogReport, "a file path"},
	} {
		if cmd.IsSet(flag.name) && strings.TrimSpace(cmd.String(flag.name)) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "--"+flag.name+" requires "+flag.want)
		}
	}

	ref, dir := cmd.IsSet(flagCatalogRef), cmd.IsSet(flagCatalogDir)
	if !ref && !dir {
		for _, name := range []string{flagEvidencePolicy, flagCatalogReport} {
			if !cmd.IsSet(name) {
				continue
			}
			if cmd.NArg() > 0 {
				return errors.New(errors.ErrCodeInvalidRequest, "--"+name+" cannot be combined with "+bundlePathArg+
					": it applies only to --"+flagCatalogRef+" and --"+flagCatalogDir)
			}
			return errors.New(errors.ErrCodeInvalidRequest, "--"+name+" requires --"+flagCatalogRef+" or --"+flagCatalogDir)
		}
		return nil
	}
	artifact := "--" + flagCatalogRef
	if dir {
		artifact = "--" + flagCatalogDir
	}
	switch {
	case ref && dir:
		return errors.New(errors.ErrCodeInvalidRequest,
			"--"+flagCatalogRef+" cannot be combined with --"+flagCatalogDir+": verify one catalog at a time")
	case cmd.NArg() > 0:
		return errors.New(errors.ErrCodeInvalidRequest, bundlePathArg+" cannot be combined with "+artifact+
			": "+bundlePathArg+" verifies the embedded catalog")
	case cmd.String(flagIdentityPattern) != "":
		return errors.New(errors.ErrCodeInvalidRequest, "--"+flagIdentityPattern+" (or "+envCatalogIdentityPattern+
			") cannot be combined with "+artifact+": it applies only to "+bundlePathArg)
	case dir && !cmd.IsSet(flagEvidencePolicy):
		return errors.New(errors.ErrCodeInvalidRequest, "--"+flagCatalogDir+" requires --"+flagEvidencePolicy+
			": a directory catalog is admitted only by a dir rule that pins its content digest")
	case dir && cmd.IsSet(flagCatalogReport) && pathWithin(cmd.String(flagCatalogDir), cmd.String(flagCatalogReport)):
		return errors.New(errors.ErrCodeInvalidRequest, "--"+flagCatalogReport+" cannot be inside --"+flagCatalogDir+
			": writing it would change the content digest the directory was verified against")
	}
	return nil
}

// pathWithin reports whether a file written at path lands inside dir, with
// symlinks in both resolved.
func pathWithin(dir, path string) bool {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		root = dir
	}
	if root, err = filepath.Abs(root); err != nil {
		return false
	}
	target := resolvedTargetPath(path)
	if resolved, resolveErr := filepath.EvalSymlinks(path); resolveErr == nil {
		if abs, absErr := filepath.Abs(resolved); absErr == nil {
			target = abs
		}
	}
	rel, err := filepath.Rel(root, target)
	return err == nil && filepath.IsLocal(rel)
}

// verifyEmbeddedCatalog verifies the embedded catalog against the Sigstore
// bundle at the one positional argument.
func verifyEmbeddedCatalog(ctx context.Context, cmd *cli.Command) error {
	if cmd.NArg() != 1 {
		return errors.New(errors.ErrCodeInvalidRequest,
			"usage: aicr recipe verify-catalog "+bundlePathArg+" | --"+flagCatalogRef+" <oci-ref> | --"+
				flagCatalogDir+" <path> --"+flagEvidencePolicy+" <file>")
	}
	bundlePath := cmd.Args().First()

	client, err := embeddedClient(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	result, err := verifyCatalogCall(client, ctx, bundlePath, aicr.CatalogVerifyOptions{
		CertificateIdentityRegexp: cmd.String(flagIdentityPattern),
	})
	if err != nil {
		return err
	}

	fmt.Fprintf(cmd.Root().Writer, "catalog verified\n  digest:   sha256:%s\n  identity: %s\n",
		result.Digest, termtext.Escape(result.Identity))
	return nil
}

// logCatalogWarnings logs each warning in record once. VerifyCatalogArtifact
// returns them without logging.
func logCatalogWarnings(record *aicr.CatalogArtifactVerification) {
	for _, warning := range record.Warnings {
		slog.Warn(warning)
	}
}

// printCatalogArtifactVerification writes the summary of an admitted catalog.
// The content digest is not recorded for an OCI catalog extracted on a
// case-insensitive filesystem, and the record's warnings say so.
func printCatalogArtifactVerification(w io.Writer, record *aicr.CatalogArtifactVerification) {
	fmt.Fprintln(w, "catalog verified")
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(w, "  %-16s %s\n", label+":", value)
		}
	}
	line("rule", record.Rule)
	line("signer", termtext.Escape(record.SignerIdentity))
	line("class", record.Class)
	line("manifest digest", record.ManifestDigest)
	line("content digest", cmp.Or(record.ContentDigest, "not recorded"))
}

// writeCatalogReport writes record to path as indented JSON.
func writeCatalogReport(path string, record *aicr.CatalogArtifactVerification) (err error) {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "encode the catalog verification record", err)
	}
	f, err := os.Create(path) //nolint:gosec // operator-supplied destination
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to open --"+flagCatalogReport+" file for writing", err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil && err == nil {
			err = errors.Wrap(errors.ErrCodeInternal, "failed to close --"+flagCatalogReport+" file", closeErr)
		}
	}()
	if _, err = f.Write(append(data, '\n')); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "failed to write --"+flagCatalogReport+" file", err)
	}
	return nil
}
