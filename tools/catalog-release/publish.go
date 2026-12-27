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
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Masterminds/semver/v3"
	ociv1 "github.com/opencontainers/image-spec/specs-go/v1"

	"aicr.run/pkg/bundler/attestation"
	"aicr.run/pkg/errors"
	evattest "aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/oci"
	"aicr.run/recipes"
)

// Release metadata, carried as manifest annotations so the signature over the
// manifest digest covers it. metadataSchema versions the set of annotations
// fetch reads.
const (
	annotationVersion      = ociv1.AnnotationVersion
	annotationAICRVersions = "aicr.run/catalog-aicr-versions"
	annotationSchema       = "aicr.run/catalog-schema"
	metadataSchema         = "1"
)

type publishOptions struct {
	dir          string
	repository   string
	tag          string
	version      string
	aicrVersions string
	sign         bool
	signingKey   string
	noTLog       bool
	out          string
}

// publishResult is what publish writes to -out.
type publishResult struct {
	Reference    string `json:"reference"`
	Digest       string `json:"digest"`
	MediaType    string `json:"mediaType"`
	Size         int64  `json:"size"`
	Tag          string `json:"tag"`
	Version      string `json:"version"`
	AICRVersions string `json:"aicrVersions"`
	Signed       bool   `json:"signed"`
}

type publishDeps struct {
	pkg      func(context.Context, oci.PackageOptions) (*oci.PackageResult, error)
	push     func(context.Context, string, ociv1.Descriptor, oci.PushOptions) (*oci.PushResult, error)
	attester func(context.Context, attestation.ResolveOptions) (attestation.Attester, error)
	attach   func(context.Context, evattest.AttachReferrerOptions) (*evattest.PushResult, error)
}

func defaultPublishDeps() publishDeps {
	return publishDeps{
		pkg:  oci.Package,
		push: oci.PushFromStore,
		// Lazy: Fulcio binds the certificate to a token issued at the first
		// Attest call, not ahead of it.
		attester: attestation.ResolveAttesterLazy,
		attach:   evattest.AttachSigstoreBundleAsReferrer,
	}
}

func publish(ctx context.Context, o publishOptions, deps publishDeps) error {
	if _, err := semver.NewVersion(o.version); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "-version must be SemVer", err)
	}
	if _, err := semver.NewConstraint(o.aicrVersions); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "-aicr-versions must be a SemVer constraint", err)
	}
	registry, repository, ok := strings.Cut(o.repository, "/")
	if !ok || !strings.Contains(registry, ".") || repository == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "-repository must be registry/repository, such as ghcr.io/nvidia/aicr/catalog")
	}
	if o.tag == "" {
		return errors.New(errors.ErrCodeInvalidRequest, "-tag is required")
	}
	if o.signingKey != "" {
		if !o.sign {
			return errors.New(errors.ErrCodeInvalidRequest, "-signing-key requires -sign")
		}
		if err := attestation.ValidateSigningKeyRef(o.signingKey); err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeInvalidRequest, "invalid -signing-key")
		}
	}
	if o.noTLog && o.signingKey == "" {
		return errors.New(errors.ErrCodeInvalidRequest,
			"-tlog=false requires -signing-key: a keyless signature cannot be verified without a transparency-log entry")
	}

	work, err := os.MkdirTemp("", "catalog-release-")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create a packaging directory", err)
	}
	defer func() { _ = os.RemoveAll(work) }()

	source := o.dir
	if source == "" {
		// The catalog this build embeds, as the binary ships it: recipes.FS
		// holds the catalog files and not the Go sources and docs beside them.
		source = filepath.Join(work, "catalog")
		if err = os.CopyFS(source, recipes.FS); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "copy the embedded catalog", err)
		}
	}
	// oci.Package creates its layout inside an existing output directory.
	layoutDir := filepath.Join(work, "layout")
	if err = os.Mkdir(layoutDir, 0o700); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create the layout directory", err)
	}
	packaged, err := deps.pkg(ctx, oci.PackageOptions{
		SourceDir:  source,
		OutputDir:  layoutDir,
		Registry:   registry,
		Repository: repository,
		Tag:        o.tag,
		Annotations: map[string]string{
			annotationVersion:      o.version,
			annotationAICRVersions: o.aicrVersions,
			annotationSchema:       metadataSchema,
		},
	})
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeInternal, "package the catalog")
	}
	pushed, err := deps.push(ctx, packaged.StorePath, packaged.Descriptor, oci.PushOptions{
		Registry: registry, Repository: repository, Tag: o.tag,
	})
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "push the catalog")
	}
	reference := o.repository + "@" + pushed.Digest
	slog.Info("catalog pushed", "reference", reference, "tag", o.tag)

	if o.sign {
		hexDigest := strings.TrimPrefix(pushed.Digest, "sha256:")
		attester, resolveErr := deps.attester(ctx, attestation.ResolveOptions{
			Attest:       true,
			SigningKey:   o.signingKey,
			AmbientURL:   os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL"),
			AmbientToken: os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN"),
			// A KMS signature records to the same transparency log the aicr
			// CLI's --signing-key does, unless -tlog=false skips the upload.
			UseTUFSigningConfig: o.signingKey != "",
			DisableTLogUpload:   o.noTLog,
		})
		if resolveErr != nil {
			return errors.PropagateOrWrap(resolveErr, errors.ErrCodeUnauthorized, "resolve the attester")
		}
		bundle, attestErr := attester.Attest(ctx, attestation.AttestSubject{
			Name:   o.repository,
			Digest: map[string]string{"sha256": hexDigest},
			Metadata: attestation.StatementMetadata{
				Recipe:        "recipe-catalog",
				RecipeSource:  reference,
				BuildType:     attestation.CatalogBuildType,
				ToolVersion:   o.version,
				Deterministic: true,
			},
		})
		if attestErr != nil {
			return errors.PropagateOrWrap(attestErr, errors.ErrCodeUnauthorized, "sign the catalog digest")
		}
		if len(bundle) == 0 {
			return errors.New(errors.ErrCodeUnauthorized, "signing produced no Sigstore bundle (is an OIDC token or -signing-key available?)")
		}
		if _, err = deps.attach(ctx, evattest.AttachReferrerOptions{
			Reference:  o.repository + ":" + o.tag,
			BundleJSON: bundle,
			MainArtifact: evattest.MainArtifactDescriptor{
				Digest: pushed.Digest, MediaType: pushed.MediaType, Size: pushed.Size,
			},
			ExcludedRoots: []string{source},
		}); err != nil {
			return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "attach the signature")
		}
		slog.Info("catalog signed", "reference", reference)
	}

	return writeJSON(o.out, publishResult{
		Reference: reference, Digest: pushed.Digest, MediaType: pushed.MediaType, Size: pushed.Size,
		Tag: o.tag, Version: o.version, AICRVersions: o.aicrVersions, Signed: o.sign,
	})
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "encode "+path, err)
	}
	if err = os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write "+path, err)
	}
	return nil
}
