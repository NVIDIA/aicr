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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"
	"oras.land/oras-go/v2/content/oci"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/operator/registry"
)

// pushTimeout bounds publishing a candidate.
const pushTimeout = 10 * time.Minute

// deniedAttempts bounds copying to a repository that denies the push. GHCR
// creates a package with the first manifest pushed to it and denies the
// others that arrive before it grants the pushing repository access, as the
// platform manifests of an image index, pushed in parallel, do.
const deniedAttempts = 4

// deniedBackoff is the wait before the first retry of a denied push; each
// later retry waits one more of it.
var deniedBackoff = 2 * time.Second

// unreadableAttempts bounds resolving a tag the registry has accepted but
// does not serve yet.
const unreadableAttempts = 4

// unreadableBackoff is the wait before the first retry of an unreadable tag;
// each later retry waits one more of it.
var unreadableBackoff = 5 * time.Second

// registryHTTPClient owns its connection pool so closing idle connections on
// the process-wide default transport cannot interrupt a registry operation.
var registryHTTPClient = &http.Client{
	Transport: retry.NewTransport(http.DefaultTransport.(*http.Transport).Clone()),
	Timeout:   pushTimeout,
}

// push publishes a candidate as built, never rebuilt: the operator and
// in-cluster registry image indexes from their OCI layouts to the
// repositories candidate.json names, tagged with the candidate version, then
// the chart archive that defaults to them as a Helm OCI chart under
// chart-registry/<chart name>, tagged with the chart version. A tag that
// already names other content is refused, since a version names one
// candidate. Credentials come from CANDIDATE_REGISTRY_USERNAME and
// CANDIDATE_REGISTRY_PASSWORD. It prints what it published as key=value
// lines.
func push(args []string, out io.Writer) error {
	fs := flag.NewFlagSet("push", flag.ContinueOnError)
	dir := fs.String("dir", "dist/candidate", "Candidate directory.")
	chartRegistry := fs.String("chart-registry", "ghcr.io/nvidia/charts", "Registry path the chart is published under.")
	plainHTTP := fs.Bool("plain-http", false, "Push over plain HTTP; test registries only.")
	if err := fs.Parse(args); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "parse the push flags", err)
	}
	data, err := os.ReadFile(filepath.Join(*dir, "candidate.json"))
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "read candidate.json", err)
	}
	m := &Manifest{}
	if err = json.Unmarshal(data, m); err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "parse candidate.json", err)
	}
	if m.Version == "" || m.Operator.Repository == "" || m.Operator.Digest == "" ||
		m.Registry.Repository == "" || m.Registry.Digest == "" || m.Chart.Name == "" {

		return errors.New(errors.ErrCodeInvalidRequest, "candidate.json names no version, operator image, registry image or chart")
	}
	archive, err := os.ReadFile(filepath.Join(*dir, "chart", m.Chart.Name))
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "read the candidate's chart "+m.Chart.Name, err)
	}
	if sha256Of(archive) != m.Chart.Digest {
		return errors.New(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("chart %s is not the candidate's %s", m.Chart.Name, m.Chart.Digest))
	}

	ctx, cancel := context.WithTimeout(context.Background(), pushTimeout)
	defer cancel()
	if err = pushImage(ctx, filepath.Join(*dir, "image"), m.Operator, m.Version, *plainHTTP); err != nil {
		return err
	}
	if err = pushImage(ctx, filepath.Join(*dir, "registry-image"), m.Registry, m.Version, *plainHTTP); err != nil {
		return err
	}

	charts := memory.New()
	meta, chart, err := packChart(ctx, charts, archive, m.Source.CommitDate)
	if err != nil {
		return err
	}
	chartRepo, err := repository(*chartRegistry+"/"+meta.Name, *plainHTTP)
	if err != nil {
		return err
	}
	if err = publish(ctx, charts, chart, chartRepo, meta.Tag()); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "image-repository=%s\nimage-digest=%s\nregistry-repository=%s\nregistry-digest=%s\n"+
		"chart-repository=%s\nchart-version=%s\nchart-digest=%s\n",
		m.Operator.Repository, m.Operator.Digest, m.Registry.Repository, m.Registry.Digest,
		chartRepo.Reference.Registry+"/"+chartRepo.Reference.Repository, meta.Version, chart.Digest)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write what the push published", err)
	}
	return nil
}

// pushImage publishes the image index img names from the OCI layout at
// layout to img's repository, tagged tag.
func pushImage(ctx context.Context, layout string, img Image, tag string, plainHTTP bool) error {
	images, err := oci.NewFromFS(ctx, os.DirFS(layout))
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "open the image layout "+layout, err)
	}
	desc, err := images.Resolve(ctx, img.Digest)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInvalidRequest, "the image layout "+layout, err)
	}
	repo, err := repository(img.Repository, plainHTTP)
	if err != nil {
		return err
	}
	return publish(ctx, images, desc, repo, tag)
}

// repository is a remote repository using the candidate registry credentials.
func repository(ref string, plainHTTP bool) (*remote.Repository, error) {
	repo, err := remote.NewRepository(ref)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "repository "+ref, err)
	}
	repo.PlainHTTP = plainHTTP
	repo.Client = &auth.Client{
		Client: registryHTTPClient,
		Cache:  auth.NewCache(),
		Credential: auth.StaticCredential(repo.Reference.Registry, auth.Credential{
			Username: os.Getenv("CANDIDATE_REGISTRY_USERNAME"), Password: os.Getenv("CANDIDATE_REGISTRY_PASSWORD"),
		}),
	}
	return repo, nil
}

// publish copies desc and everything it references from src to repo and tags
// it, then confirms the tag resolves to desc. Publishing the same content
// again is a no-op; a tag that already names other content is refused.
func publish(ctx context.Context, src content.ReadOnlyStorage, desc ocispec.Descriptor, repo *remote.Repository, tag string) error {
	ref := repo.Reference.Registry + "/" + repo.Reference.Repository + ":" + tag
	existing, err := repo.Resolve(ctx, tag)
	switch {
	case err == nil && existing.Digest != desc.Digest:
		return errors.New(errors.ErrCodeConflict, fmt.Sprintf(
			"%s already names %s, not this candidate's %s; a version names one candidate", ref, existing.Digest, desc.Digest))
	case err != nil && !stderrors.Is(err, errdef.ErrNotFound):
		return errors.Wrap(errors.ErrCodeUnavailable, "resolve "+ref, err)
	}
	if err = copyGraph(ctx, src, repo, desc); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, fmt.Sprintf("push %s@%s", ref, desc.Digest))
	}
	if err = tagManifest(ctx, src, desc, repo, tag); err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "tag "+ref)
	}
	tagged, err := resolveTagged(ctx, repo, tag)
	if err != nil {
		return errors.PropagateOrWrap(err, errors.ErrCodeUnavailable, "resolve "+ref)
	}
	if tagged.Digest != desc.Digest {
		return errors.New(errors.ErrCodeConflict,
			fmt.Sprintf("%s is %s, not the candidate's %s", ref, tagged.Digest, desc.Digest))
	}
	return nil
}

// tagManifest names desc in repo by pushing its manifest from src under tag.
// It avoids repo.Tag, which reads the manifest back from the registry first:
// GHCR can answer 404 for a manifest it has just accepted.
func tagManifest(ctx context.Context, src content.ReadOnlyStorage, desc ocispec.Descriptor, repo *remote.Repository, tag string) error {
	rc, err := src.Fetch(ctx, desc)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "read the candidate manifest "+desc.Digest.String(), err)
	}
	defer func() { _ = rc.Close() }()
	manifest, err := content.ReadAll(rc, desc)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "read the candidate manifest "+desc.Digest.String(), err)
	}
	return repo.PushReference(ctx, desc, bytes.NewReader(manifest), tag)
}

// resolveTagged resolves a tag just pushed, resolving again while the
// registry answers 404: GHCR does not always serve a manifest right after
// accepting it.
func resolveTagged(ctx context.Context, repo *remote.Repository, tag string) (ocispec.Descriptor, error) {
	desc, err := repo.Resolve(ctx, tag)
	for attempt := 1; attempt < unreadableAttempts && stderrors.Is(err, errdef.ErrNotFound); attempt++ {
		select {
		case <-ctx.Done():
			return ocispec.Descriptor{}, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout,
				fmt.Sprintf("resolve %s:%s, retrying after: %v", repo.Reference.Repository, tag, err))
		case <-time.After(time.Duration(attempt) * unreadableBackoff):
		}
		desc, err = repo.Resolve(ctx, tag)
	}
	if err != nil && ctx.Err() != nil {
		return ocispec.Descriptor{}, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout,
			fmt.Sprintf("resolve %s:%s: %v", repo.Reference.Repository, tag, err))
	}
	return desc, err
}

// copyGraph copies desc and everything it references from src to repo,
// copying again while the registry denies the push: a copy skips what
// already landed.
func copyGraph(ctx context.Context, src content.ReadOnlyStorage, repo *remote.Repository, desc ocispec.Descriptor) error {
	err := oras.CopyGraph(ctx, src, repo, desc, oras.DefaultCopyGraphOptions)
	for attempt := 1; attempt < deniedAttempts && denied(err); attempt++ {
		select {
		case <-ctx.Done():
			return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout,
				fmt.Sprintf("push %s@%s, retrying after: %v", repo.Reference.Repository, desc.Digest, err))
		case <-time.After(time.Duration(attempt) * deniedBackoff):
		}
		err = oras.CopyGraph(ctx, src, repo, desc, oras.DefaultCopyGraphOptions)
	}
	return err
}

// denied reports a registry response of 403 Forbidden.
func denied(err error) bool {
	var resp *errcode.ErrorResponse
	return stderrors.As(err, &resp) && resp.StatusCode == http.StatusForbidden
}

// packChart stores archive in dst as a Helm OCI chart, with Chart.yaml as JSON
// for the config and archive, unchanged, as the one layer. It returns the
// chart's metadata meta and manifest descriptor desc. The manifest's creation
// annotation is created, the candidate's commit date, so the same candidate
// always packs to the same digest.
func packChart(ctx context.Context, dst content.Pusher, archive []byte, created string) (meta *registry.ChartMeta, desc ocispec.Descriptor, err error) {
	meta, err = registry.ReadChartMeta(archive)
	if err != nil {
		return nil, ocispec.Descriptor{}, errors.Wrap(errors.ErrCodeInvalidRequest, "read the chart's metadata", err)
	}
	configDesc, err := oras.PushBytes(ctx, dst, registry.ChartConfigMediaType, meta.Config())
	if err != nil {
		return nil, ocispec.Descriptor{}, errors.Wrap(errors.ErrCodeInternal, "push the chart config", err)
	}
	layer, err := oras.PushBytes(ctx, dst, registry.ChartLayerMediaType, archive)
	if err != nil {
		return nil, ocispec.Descriptor{}, errors.Wrap(errors.ErrCodeInternal, "push the chart archive layer", err)
	}
	desc, err = oras.PackManifest(ctx, dst, oras.PackManifestVersion1_1, "", oras.PackManifestOptions{
		ConfigDescriptor: &configDesc,
		Layers:           []ocispec.Descriptor{layer},
		ManifestAnnotations: map[string]string{
			ocispec.AnnotationTitle:   meta.Name,
			ocispec.AnnotationVersion: meta.Version,
			ocispec.AnnotationCreated: created,
		},
	})
	if err != nil {
		return nil, ocispec.Descriptor{}, errors.Wrap(errors.ErrCodeInternal, "pack the chart manifest", err)
	}
	return meta, desc, nil
}
