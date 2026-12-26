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
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/opencontainers/go-digest"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"aicr.run/pkg/bundler/verifier"
	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	evattest "aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/lexpath"
	"aicr.run/pkg/oci"
	"aicr.run/pkg/recipe"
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
// digest, the identity a recipe resolved from it records).
type fetchReport struct {
	Reference      string `json:"reference"`
	ManifestDigest string `json:"manifestDigest"`
	ContentDigest  string `json:"contentDigest"`
	CatalogVersion string `json:"catalogVersion"`
	AICRVersions   string `json:"aicrVersions"`
	AICRVersion    string `json:"aicrVersion"`
	Signer         string `json:"signer"`
}

// stagedCatalog is the part of *oci.StagedRecipeArtifact fetch uses.
type stagedCatalog interface {
	Descriptor() ociv1.Descriptor
	Annotations() map[string]string
	ReferrerLayers(context.Context, string, int64) ([][]byte, error)
	AuthorizeDigestMaterialization(context.Context) error
	Materialize(context.Context) (string, error)
	Close() error
}

type fetchDeps struct {
	stage    func(context.Context, oci.RecipePullOptions) (stagedCatalog, error)
	verify   func(ctx context.Context, bundle []byte, identity string, sum []byte) (string, error)
	identify func(ctx context.Context, dir string) (string, error)
}

func defaultFetchDeps() fetchDeps {
	return fetchDeps{
		stage: func(ctx context.Context, o oci.RecipePullOptions) (stagedCatalog, error) {
			return oci.StageRecipeArtifact(ctx, o)
		},
		verify:   verifier.VerifyBinaryAttestationData,
		identify: contentDigest,
	}
}

func fetch(ctx context.Context, o fetchOptions, deps fetchDeps) error {
	repository, selector, ok := strings.Cut(o.reference, "@")
	if !ok {
		return errors.New(errors.ErrCodeInvalidRequest, "-reference must pin a digest: registry/repository@sha256:<hex>")
	}
	manifestDigest, err := digest.Parse(selector)
	if err != nil || manifestDigest.Algorithm() != digest.SHA256 {
		return errors.New(errors.ErrCodeInvalidRequest, "-reference must pin a sha256 digest")
	}
	if err = verifier.ValidateIdentityPattern(o.identity); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "invalid -identity")
	}
	aicrVersion, err := semver.NewVersion(o.aicrVersion)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "-aicr-version must be SemVer", err)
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
	if _, statErr := os.Lstat(o.out); statErr == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "-out "+o.out+" already exists")
	}
	switch _, statErr := os.Lstat(o.report); {
	case statErr == nil:
		return errors.New(errors.ErrCodeInvalidRequest, "-report "+o.report+" already exists")
	case !stderrors.Is(statErr, fs.ErrNotExist):
		return errors.Wrap(errors.ErrCodeInvalidRequest, "-report "+o.report+" cannot be checked", statErr)
	}

	work, err := os.MkdirTemp("", "catalog-fetch-")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create a staging directory", err)
	}
	defer func() { _ = os.RemoveAll(work) }()

	staged, err := deps.stage(ctx, oci.RecipePullOptions{
		Repository: "oci://" + repository, Selector: manifestDigest.String(), TempDir: work,
	})
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "stage "+o.reference)
	}
	defer func() { _ = staged.Close() }()
	if err = staged.AuthorizeDigestMaterialization(ctx); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnauthorized, "authorize "+o.reference)
	}

	// The signature covers the annotations, so nothing in them is trusted
	// until it verifies.
	signer, err := verifySignature(ctx, staged, o.identity, manifestDigest, deps.verify)
	if err != nil {
		return err
	}
	annotations := staged.Annotations()
	version, supported, err := releaseMetadata(annotations)
	if err != nil {
		return err
	}
	if !supported.Check(aicrVersion) {
		return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
			"catalog %s supports AICR %s, not %s", version, annotations[annotationAICRVersions], o.aicrVersion))
	}

	extracted, err := staged.Materialize(ctx)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "extract "+o.reference)
	}
	// -out did not exist before this run, so a failure from here on removes
	// it: a half-written catalog must not be used, nor block the next fetch.
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(o.out)
		}
	}()
	if err = os.CopyFS(o.out, os.DirFS(extracted)); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "copy the catalog to "+o.out, err)
	}
	content, err := deps.identify(ctx, o.out)
	if recipe.IsCatalogCaseInsensitive(err) {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "-out "+o.out+" must be on a case-sensitive filesystem", err)
	}
	if err != nil {
		return err
	}
	if err = writeJSON(o.report, fetchReport{
		Reference: o.reference, ManifestDigest: manifestDigest.String(), ContentDigest: content,
		CatalogVersion: version, AICRVersions: annotations[annotationAICRVersions],
		AICRVersion: o.aicrVersion, Signer: signer,
	}); err != nil {
		return err
	}
	keep = true
	slog.Info("catalog verified and extracted", "reference", o.reference, "signer", signer, "out", o.out)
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

// verifySignature returns the signer of the first attached Sigstore bundle
// that verifies against identity over the manifest digest. An unsigned
// catalog, or one no bundle verifies for, is refused before extraction.
func verifySignature(ctx context.Context, staged stagedCatalog, identity string, manifestDigest digest.Digest,
	verify func(context.Context, []byte, string, []byte) (string, error)) (string, error) {

	bundles, err := staged.ReferrerLayers(ctx, evattest.SigstoreBundleMediaType, defaults.MaxSigstoreBundleSize)
	if err != nil {
		return "", err
	}
	if len(bundles) == 0 {
		return "", errors.New(errors.ErrCodeUnauthorized, "catalog carries no Sigstore signature")
	}
	sum, err := hex.DecodeString(manifestDigest.Encoded())
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeInternal, "decode the manifest digest", err)
	}
	var last error
	for _, bundle := range bundles {
		signer, verifyErr := verify(ctx, bundle, identity, sum)
		if verifyErr == nil {
			return signer, nil
		}
		last = verifyErr
	}
	return "", errors.PropagateOrWrap(last, errors.ErrCodeUnauthorized,
		fmt.Sprintf("none of %d signatures verifies against %s", len(bundles), identity))
}

// contentDigest returns the standalone catalog identity of dir, the digest a
// recipe resolved from it with --data dir --external-only records.
func contentDigest(ctx context.Context, dir string) (string, error) {
	layered, err := recipe.NewLayeredDataProvider(nil, recipe.LayeredProviderConfig{ExternalDir: dir, ExternalOnly: true})
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "load the extracted catalog")
	}
	snapshot, err := recipe.NewCatalogSnapshot(ctx, layered)
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "capture the extracted catalog")
	}
	identity, err := snapshot.CatalogIdentity()
	if err != nil {
		return "", errors.PropagateOrWrap(err, errors.ErrCodeInternal, "identify the extracted catalog")
	}
	return identity.Digest, nil
}
