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

// Command catalog-release publishes the recipe catalog as a signed OCI
// artifact and fetches one back, verified, for the Catalog Release workflow
// (#3925).
//
//	catalog-release publish -repository ghcr.io/nvidia/aicr/catalog \
//	    -tag candidate-<run> -version v1.6.0 -aicr-versions '>=1.6.0 <1.7.0' -sign -out publish.json
//	catalog-release fetch -reference ghcr.io/nvidia/aicr/catalog@sha256:<hex> \
//	    -identity <regexp> -aicr-version v1.6.0 -out catalog -report report.json
//
// publish packages the catalog this build embeds, or the tree -dir names, as
// the artifact the SDK's OCI catalog source reads, with the release metadata
// as manifest annotations, and pushes it. With -sign it signs the manifest
// digest, keylessly with the GitHub Actions OIDC token or with the KMS key
// -signing-key names, and attaches the Sigstore bundle as an OCI 1.1 referrer.
// Signing the manifest digest covers the whole tree and the annotations. A KMS
// signature is recorded in the transparency log unless -tlog=false, which
// mirrors `aicr evidence sign --tlog-upload=false`.
//
// fetch stages the artifact by digest and checks it with
// catalog.VerifyArtifact on the built-in nvidia rule alone, its identity
// replaced by -identity, so a KMS-signed catalog is refused. It extracts only
// a catalog so signed whose supported range holds -aicr-version, to -out, and
// writes a report of what was selected and what was resolved. The tool adds no
// CLI or SDK surface; named OCI catalogs belong to #3913.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"aicr.run/pkg/errors"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		slog.Error("catalog-release failed", "error", err)
		os.Exit(errors.ExitCodeFromError(err))
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "usage: catalog-release publish|fetch [flags]")
	}
	switch args[0] {
	case "publish":
		o, err := parsePublishFlags(args[1:])
		if err != nil {
			return err
		}
		return publish(ctx, o, defaultPublishDeps())
	case "fetch":
		o, err := parseFetchFlags(args[1:])
		if err != nil {
			return err
		}
		return fetch(ctx, o, defaultFetchDeps())
	}
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("unknown command %q: want publish or fetch", args[0]))
}

func parsePublishFlags(args []string) (publishOptions, error) {
	var o publishOptions
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	fs.StringVar(&o.dir, "dir", "", "catalog tree to publish, registry.yaml at its root; default: the catalog this build embeds")
	fs.StringVar(&o.repository, "repository", "", "registry/repository to push to, such as ghcr.io/nvidia/aicr/catalog")
	fs.StringVar(&o.tag, "tag", "", "tag to push the candidate under; promotion tags the digest later")
	fs.StringVar(&o.version, "version", "", "catalog version (SemVer)")
	fs.StringVar(&o.aicrVersions, "aicr-versions", "", "AICR versions the catalog supports (SemVer constraint)")
	fs.BoolVar(&o.sign, "sign", false, "sign the manifest digest with the GitHub Actions OIDC token and attach the bundle")
	fs.Func("signing-key", "KMS key URI to sign with instead of the OIDC token; requires -sign", func(v string) error {
		if o.signingKey = strings.TrimSpace(v); o.signingKey == "" {
			return errors.New(errors.ErrCodeInvalidRequest, "-signing-key must not be empty")
		}
		return nil
	})
	tlog := fs.Bool("tlog", true,
		"upload the -signing-key signature to the transparency log; false for offline signing, which requires -signing-key")
	fs.StringVar(&o.out, "out", "publish.json", "where to write what was published")
	if err := parseFlags(fs, args); err != nil {
		return publishOptions{}, err
	}
	o.noTLog = !*tlog
	return o, nil
}

func parseFetchFlags(args []string) (fetchOptions, error) {
	var o fetchOptions
	fs := flag.NewFlagSet("fetch", flag.ContinueOnError)
	fs.StringVar(&o.reference, "reference", "", "registry/repository@sha256:<hex> to fetch")
	fs.StringVar(&o.identity, "identity", "", "certificate identity regexp the signature must match; begins https://github.com/NVIDIA/aicr/")
	fs.StringVar(&o.aicrVersion, "aicr-version", "", "AICR version that will use the catalog")
	fs.StringVar(&o.out, "out", "catalog", "directory to extract the verified catalog to; must not exist")
	fs.StringVar(&o.report, "report", "report.json", "where to write the verification report; must not exist, lie inside -out or contain it (symlinks are not resolved)")
	if err := parseFlags(fs, args); err != nil {
		return fetchOptions{}, err
	}
	return o, nil
}

// parseFlags parses args into fs and refuses a positional argument. The flag
// package stops at the first one, so "-tlog false" would set -tlog to true and
// silently drop every flag after it.
func parseFlags(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "parse "+fs.Name()+" flags", err)
	}
	if fs.NArg() > 0 {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"unexpected %s arguments %q: write a boolean flag's value as -flag=value", fs.Name(), fs.Args()))
	}
	return nil
}
