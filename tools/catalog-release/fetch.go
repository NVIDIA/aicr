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

package main

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Masterminds/semver/v3"

	bundleattest "aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/bundler/verifier"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/lexpath"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe/catalog"
)

type fetchOptions struct {
	reference   string
	identity    string
	aicrVersion string
	out         string
	report      string
}

// fetchReport records what was selected (the manifest digest the signature
// covers) separately from what was resolved (the extracted catalog's content
// digest, the identity a recipe resolved from it records). Signer is the
// certificate identity of the signature and Rule the catalog rule it satisfied.
type fetchReport struct {
	Reference      string `json:"reference"`
	ManifestDigest string `json:"manifestDigest"`
	ContentDigest  string `json:"contentDigest"`
	CatalogVersion string `json:"catalogVersion"`
	AICRVersions   string `json:"aicrVersions"`
	AICRVersion    string `json:"aicrVersion"`
	Signer         string `json:"signer"`
	Rule           string `json:"rule"`
}

// stagedCatalog is the part of *oci.StagedRecipeArtifact fetch uses.
type stagedCatalog interface {
	catalog.StagedArtifact
	Annotations() map[string]string
	Close() error
}

type fetchDeps struct {
	stage func(context.Context, oci.RecipePullOptions) (stagedCatalog, error)
	// trustedRoot is the Sigstore trust root. Nil means the public-good root.
	trustedRoot bundleattest.TrustedRootSource
}

func defaultFetchDeps() fetchDeps {
	return fetchDeps{
		stage: func(ctx context.Context, o oci.RecipePullOptions) (stagedCatalog, error) {
			return oci.StageRecipeArtifact(ctx, o)
		},
	}
}

func fetch(ctx context.Context, o fetchOptions, deps fetchDeps) error {
	repository, selector, err := catalog.ParsePinnedReference(o.reference)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "invalid -reference", err)
	}
	if err = verifier.ValidateIdentityPattern(o.identity); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "invalid -identity")
	}
	aicrVersion, err := semver.NewVersion(o.aicrVersion)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "-aicr-version must be SemVer", err)
	}
	for _, p := range []struct{ flag, path string }{{"-out", o.out}, {"-report", o.report}} {
		if p.path == "" {
			return errors.New(errors.ErrCodeInvalidRequest, p.flag+" must not be empty")
		}
		// A trailing slash makes Lstat follow a symlink.
		switch _, statErr := os.Lstat(cmp.Or(strings.TrimRight(p.path, "/"), "/")); {
		case statErr == nil:
			return errors.New(errors.ErrCodeInvalidRequest, p.flag+" "+p.path+" already exists")
		case !stderrors.Is(statErr, os.ErrNotExist):
			return errors.Wrap(errors.ErrCodeInvalidRequest, p.flag+" "+p.path+" cannot be checked", statErr)
		}
	}
	absOut, outErr := filepath.Abs(o.out)
	absReport, reportErr := filepath.Abs(o.report)
	if err = cmp.Or(outErr, reportErr); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "compare -report "+o.report+" with -out "+o.out, err)
	}
	if lexpath.Contains(absOut, absReport) {
		return errors.New(errors.ErrCodeInvalidRequest, "-report "+o.report+" is inside -out "+o.out)
	}
	if lexpath.Contains(absReport, absOut) {
		return errors.New(errors.ErrCodeInvalidRequest, "-out "+o.out+" is inside -report "+o.report)
	}

	work, err := os.MkdirTemp("", "catalog-fetch-")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create a staging directory", err)
	}
	defer func() { _ = os.RemoveAll(work) }()

	staged, err := deps.stage(ctx, oci.RecipePullOptions{
		Repository: oci.URIScheme + repository, Selector: selector, TempDir: work,
	})
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "stage "+o.reference)
	}
	defer func() { _ = staged.Close() }()

	// The signature covers the annotations, so nothing in them is read until
	// the trust decision is made.
	var version, supportedRange string
	extracted, verification, err := catalog.VerifyArtifact(ctx, staged, catalog.ArtifactOptions{
		Reference:      o.reference,
		Repository:     repository,
		Enforce:        true,
		NVIDIAIdentity: o.identity,
		TrustedRoot:    deps.trustedRoot,
		BeforeMaterialize: func(context.Context) error {
			annotations := staged.Annotations()
			catalogVersion, supported, metadataErr := releaseMetadata(annotations)
			if metadataErr != nil {
				return metadataErr
			}
			version, supportedRange = catalogVersion, annotations[annotationAICRVersions]
			if !supported.Check(aicrVersion) {
				return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
					"catalog %s supports AICR %s, not %s", version, supportedRange, o.aicrVersion))
			}
			return nil
		},
	})
	if err != nil {
		return err
	}
	for _, warning := range verification.Warnings {
		slog.Warn(warning, "reference", o.reference)
	}
	// The release workflow compares contentDigest, and VerifyArtifact leaves
	// it empty when the host filesystem cannot reproduce it.
	if verification.ContentDigest == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "cannot record the content digest of "+o.reference+
			": the catalog is extracted under TMPDIR, which is on a case-insensitive filesystem; "+
			"set TMPDIR to a directory on a case-sensitive filesystem")
	}
	// -out and -report did not exist before this run, so a failure from here on
	// removes both. A half-written one must not be used, nor block the next fetch.
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(o.out) //nolint:gosec // G703: -out is the operator's own path, refused above if it existed
			_ = os.Remove(o.report) //nolint:gosec // G703: -report is the operator's own path, refused above if it existed
		}
	}()
	if err = os.CopyFS(o.out, os.DirFS(extracted)); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "copy the catalog to "+o.out, err)
	}
	if err = writeJSON(o.report, fetchReport{
		Reference: o.reference, ManifestDigest: verification.ManifestDigest, ContentDigest: verification.ContentDigest,
		CatalogVersion: version, AICRVersions: supportedRange, AICRVersion: o.aicrVersion,
		Signer: verification.SignerIdentity, Rule: verification.Rule,
	}); err != nil {
		return err
	}
	keep = true
	slog.Info("catalog verified and extracted", "reference", o.reference,
		"signer", verification.SignerIdentity, "rule", verification.Rule, "out", o.out)
	return nil
}

// releaseMetadata reads and checks the release metadata publish writes.
func releaseMetadata(annotations map[string]string) (string, *semver.Constraints, error) {
	if schema := annotations[annotationSchema]; schema != metadataSchema {
		return "", nil, errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog release metadata schema %q is not %q, the one this tool reads", schema, metadataSchema))
	}
	version := annotations[annotationVersion]
	if _, err := semver.NewVersion(version); err != nil {
		return "", nil, errors.Wrap(errors.ErrCodeInvalidRequest, "catalog version annotation is not SemVer", err)
	}
	supported, err := semver.NewConstraint(annotations[annotationAICRVersions])
	if err != nil {
		return "", nil, errors.Wrap(errors.ErrCodeInvalidRequest, "catalog AICR version range does not parse", err)
	}
	return version, supported, nil
}
