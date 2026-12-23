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

// Command nvcre-closure derives the NVCRE workload runtime closure: the set of
// container images the certification workloads pull, which AICR's mirror
// discovery cannot see.
//
// NVCRE compiles its workload catalog into the manager binary with go:embed, so
// the images the benchmarks run never appear in rendered chart output. Mirror
// discovery extracts images from rendered YAML and therefore reports a single
// controller image while missing every workload image behind it. ADR-025 makes
// closing that gap a benchmark execution safety gate, scoped to the supported
// certification paths rather than the whole catalog.
//
// The closure is read from the upstream repository at the tag matching the
// pinned chart version. That is equivalent to extracting the embedded files
// from the released manager and is reproducible without decompiling a binary.
// The tag is the same input the release builds from. The closure also records
// the commit the tag resolved to, because a tag can be repointed.
//
// Usage:
//
//	go run ./tools/nvcre-closure -version v0.2.0 -out recipes/components/nvcre/workload-images.yaml
//	go run ./tools/nvcre-closure -version v0.2.0 -check   # non-zero when the committed file is stale
package main

import (
	"context"
	stderrors "errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"gopkg.in/yaml.v3"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/lexpath"
	"aicr.run/pkg/serializer"
)

const (
	upstreamRepo = "https://github.com/NVIDIA/cluster-readiness-engine.git"
	entriesPath  = "pkg/catalog/entries"
	libPrefix    = "_lib"

	componentName = "nvcre"
	registryPath  = "recipes/registry.yaml"

	cloneTimeout    = 2 * time.Minute
	resolveTimeout  = 30 * time.Second
	revParseTimeout = 10 * time.Second

	dirContextKey   = "dir"
	entryContextKey = "entry"
)

// pinnedChartVersion reads the component's pinned chart version from the
// registry. Defaulting to it rather than to a literal is what makes the
// staleness check self-renewing: a `defaultVersion` bump re-derives against the
// new catalog and fails until the closure is regenerated, so the inventory
// cannot quietly describe a version AICR no longer ships.
func pinnedChartVersion(path string) (string, error) {
	data, err := os.ReadFile(path) //nolint:gosec // fixed repo-relative registry path
	if err != nil {
		return "", errors.Wrap(errors.ErrCodeNotFound, "read registry", err)
	}
	var reg struct {
		Components []struct {
			Name string `yaml:"name"`
			Helm struct {
				DefaultVersion string `yaml:"defaultVersion"`
			} `yaml:"helm"`
		} `yaml:"components"`
	}
	if err := yaml.Unmarshal(data, &reg); err != nil {
		return "", errors.Wrap(errors.ErrCodeInvalidRequest, "parse registry", err)
	}
	for _, c := range reg.Components {
		if c.Name != componentName {
			continue
		}
		if c.Helm.DefaultVersion == "" {
			return "", errors.New(errors.ErrCodeInvalidRequest,
				"component "+componentName+" has no pinned chart version")
		}
		return c.Helm.DefaultVersion, nil
	}
	return "", errors.New(errors.ErrCodeNotFound, "component "+componentName+" not found in registry")
}

// closure is the generated document. Field order is the emitted order.
type closure struct {
	Component     string         `yaml:"component"`
	SourceVersion string         `yaml:"sourceVersion"`
	SourceCommit  string         `yaml:"sourceCommit"`
	Platform      string         `yaml:"platform"`
	Architecture  string         `yaml:"gpuArchitecture"`
	Entries       []string       `yaml:"entries"`
	Images        []closureImage `yaml:"images"`
	RuntimeFetch  []runtimeFetch `yaml:"runtimeFetches,omitempty"`
}

// closureImage pairs a catalog image tag with the digest it resolved to at
// derivation time. A Certification without options.image pulls by tag, so
// Digest names the bytes to mirror, not what such a pod runs after upstream
// repoints the tag; AICR's CRE checks pin these digests.
type closureImage struct {
	Image  string `yaml:"image"`
	Digest string `yaml:"digest"`
}

func main() {
	var (
		version   string
		platform  string
		arch      string
		entryList string
		out       string
		check     bool
		catalog   string
	)
	flag.StringVar(&version, "version", "",
		"upstream tag to derive the closure from; defaults to the registry's pinned chart version")
	flag.StringVar(&platform, "platform", "aws", "platform selector to resolve the catalog against")
	flag.StringVar(&arch, "arch", "h100", "gpuArchitecture selector to resolve the catalog against")
	flag.StringVar(&entryList, "entries", "communication/nccl-all-reduce,training/nemotron5-8b",
		"comma-separated catalog entries in scope")
	flag.StringVar(&out, "out", "recipes/components/nvcre/workload-images.yaml", "path to write")
	flag.BoolVar(&check, "check", false, "compare against the committed file and fail when stale")
	flag.StringVar(&catalog, "catalog", "",
		"use the entries directory of a clean git checkout instead of cloning")
	flag.Parse()

	if version == "" {
		resolved, err := pinnedChartVersion(registryPath)
		if err != nil {
			slog.Error("resolve pinned chart version", "error", err)
			os.Exit(2)
		}
		version = resolved
		slog.Info("derived version from registry pin", "version", version)
	}

	if err := run(context.Background(), version, platform, arch,
		strings.Split(entryList, ","), out, catalog, check); err != nil {
		slog.Error("closure generation failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, version, platform, arch string, entries []string,
	out, catalog string, check bool,
) error {

	if catalog == "" {
		dir, cleanup, err := cloneEntries(ctx, version)
		if err != nil {
			return err
		}
		defer cleanup()
		catalog = dir
	}

	commit, err := sourceCommit(ctx, catalog)
	if err != nil {
		return err
	}

	doc, err := derive(ctx, catalog, version, commit, platform, arch, entries)
	if err != nil {
		return err
	}

	rendered, err := render(doc)
	if err != nil {
		return err
	}

	if check {
		committed, readErr := os.ReadFile(out) //nolint:gosec // operator-supplied path to a repo file
		if readErr != nil {
			return errors.Wrap(errors.ErrCodeNotFound, "read committed closure", readErr)
		}
		if string(committed) != string(rendered) {
			return errors.New(errors.ErrCodeConflict,
				fmt.Sprintf("%s is stale; regenerate with `make nvcre-closure`", out))
		}
		slog.Info("closure is current", "path", out, "version", version)
		return nil
	}

	if err := os.WriteFile(out, rendered, 0o600); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "write closure", err)
	}
	slog.Info("closure written", "path", out, "images", len(doc.Images), "runtimeFetches", len(doc.RuntimeFetch))
	return nil
}

// cloneEntries checks out the catalog at tag into a temporary directory.
func cloneEntries(ctx context.Context, tag string) (string, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()

	dir, err := os.MkdirTemp("", "nvcre-catalog-")
	if err != nil {
		return "", nil, errors.Wrap(errors.ErrCodeInternal, "create temp dir", err)
	}
	cleanup := func() {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			slog.Warn("remove temp catalog", "error", rmErr)
		}
	}

	cmd := exec.CommandContext(ctx, "git", "clone", "--quiet", "--depth", "1",
		"--branch", tag, upstreamRepo, dir)
	if combined, runErr := cmd.CombinedOutput(); runErr != nil {
		cleanup()
		return "", nil, errors.WrapWithContext(errors.ErrCodeUnavailable, "clone upstream catalog", runErr,
			map[string]interface{}{"tag": tag, "output": string(combined)})
	}
	return filepath.Join(dir, entriesPath), cleanup, nil
}

// sourceCommit returns the commit checked out at dir. It returns an error if dir
// is not inside a git checkout or has local changes under it.
func sourceCommit(ctx context.Context, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, revParseTimeout)
	defer cancel()

	out, err := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--verify", "HEAD^{commit}").Output()
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"resolve catalog commit, which requires the catalog to be a git checkout", err,
			map[string]interface{}{dirContextKey: dir})
	}
	commit := strings.TrimSpace(string(out))

	// A local change means the commit does not describe the files read.
	status, err := exec.CommandContext(ctx, "git", "-C", dir, "status", "--porcelain", "--", ".").Output()
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeInternal, "read catalog worktree status", err,
			map[string]interface{}{dirContextKey: dir})
	}
	if strings.TrimSpace(string(status)) != "" {
		return "", errors.WrapWithContext(errors.ErrCodeConflict,
			"catalog has local changes, so its commit does not describe the files read", nil,
			map[string]interface{}{dirContextKey: dir, "commit": commit})
	}
	return commit, nil
}

// normalizeEntries returns the sorted, trimmed, non-empty entry scope. It runs
// before the scope is recorded rather than during resolution: the closure
// otherwise keeps the raw flag value, so `-entries "a, b,"` writes " b" and ""
// into the committed file and the leading space reorders it. Copying also keeps
// the sort off the caller's slice.
func normalizeEntries(entries []string) []string {
	out := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	sort.Strings(out)
	return out
}

// derive resolves the in-scope entries against the platform and architecture
// selectors and digest-resolves every image the resulting blocks reference.
func derive(ctx context.Context, entriesDir, version, commit, platform, arch string,
	entries []string,
) (*closure, error) {

	scope := normalizeEntries(entries)
	doc := &closure{
		Component:     "nvcre",
		SourceVersion: version,
		SourceCommit:  commit,
		Platform:      platform,
		Architecture:  arch,
		Entries:       scope,
	}

	var images []string
	var fetches []runtimeFetch
	for _, entry := range scope {
		imgs, fs, err := resolveEntry(entriesDir, entry, platform, arch)
		if err != nil {
			return nil, err
		}
		images = append(images, imgs...)
		fetches = append(fetches, fs...)
	}

	if len(images) == 0 {
		return nil, errors.New(errors.ErrCodeInternal,
			"no images resolved; the catalog layout or selector semantics changed upstream")
	}

	for _, img := range sortedUnique(images) {
		digest, err := resolveDigest(ctx, img)
		if err != nil {
			return nil, err
		}
		doc.Images = append(doc.Images, closureImage{Image: img, Digest: digest})
	}
	doc.RuntimeFetch = dedupeFetches(fetches)
	return doc, nil
}

// resolveEntry returns the images and runtime fetches that entry's blocks
// matching platform and arch reach, including files spliced in at any depth.
// It returns an error if a file it reads resolves outside entriesDir.
func resolveEntry(entriesDir, entry, platform, arch string) (images []string, fetches []runtimeFetch, err error) {
	fields := map[string]interface{}{entryContextKey: entry}
	root, err := filepath.EvalSymlinks(entriesDir)
	if err != nil {
		return nil, nil, errors.WrapWithContext(errors.ErrCodeNotFound, "resolve catalog root", err, fields)
	}
	path, err := resolveInRoot(root, filepath.Join(root, entry+".yaml"), fields)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(path) //nolint:gosec // confined to root by resolveInRoot
	if err != nil {
		return nil, nil, errors.WrapWithContext(errors.ErrCodeInternal, "read catalog entry", err, fields)
	}

	s := &entryScan{root: root, entry: entry, seen: map[string]struct{}{}}
	for _, b := range splitBlocks(string(data)) {
		if !b.sel.matches(platform, arch) {
			continue
		}
		if err = s.scan(b.body, true); err != nil {
			return nil, nil, err
		}
	}
	return s.images, s.fetches, nil
}

// resolveInRoot returns path with symlinks resolved. It returns an error if the
// resolved path does not exist or is not under root, which must itself be
// symlink-free.
func resolveInRoot(root, path string, fields map[string]interface{}) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		code := errors.ErrCodeInternal
		if stderrors.Is(err, fs.ErrNotExist) {
			code = errors.ErrCodeNotFound
		}
		return "", errors.WrapWithContext(code, "resolve catalog file", err, fields)
	}
	if !lexpath.Contains(root, resolved) {
		// The cause is set only when the two paths cannot be related at all.
		_, relErr := filepath.Rel(root, resolved)
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"catalog file resolves outside the catalog", relErr, fields)
	}
	return resolved, nil
}

// entryScan accumulates the images and runtime fetches one catalog entry
// reaches. root is the catalog's entries directory with symlinks resolved.
type entryScan struct {
	root    string
	entry   string
	seen    map[string]struct{}
	images  []string
	fetches []runtimeFetch
}

// scan records the images and runtime fetches in body and, if render is true,
// in the files its template directives splice in.
func (s *entryScan) scan(body string, render bool) error {
	s.images = append(s.images, scanImages(body)...)
	fetches, err := scanRuntimeFetches(body)
	if err != nil {
		return err
	}
	s.fetches = append(s.fetches, fetches...)
	if !render {
		return nil
	}

	directives, err := scanDirectives(body)
	if err != nil {
		return err
	}
	for _, d := range directives {
		if err := s.include(d); err != nil {
			return err
		}
	}
	return nil
}

// include scans the file d splices in, at most once per entry. It returns an
// error if the target is outside the catalog, including through a symlink, or
// missing, including a missing includeTemplate or includeFile target, which
// upstream renders as empty.
func (s *entryScan) include(d directive) error {
	fields := map[string]interface{}{"directive": d.fn, "ref": d.ref, entryContextKey: s.entry}
	if !filepath.IsLocal(d.ref) {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"template directive target is not a path inside the catalog", nil, fields)
	}
	base := filepath.Join(s.root, s.entry)
	if d.fn == directiveLib {
		base = filepath.Join(s.root, libPrefix)
	}

	// An optional file and one a catalog layout change moved look the same
	// here, and rendering the moved one as empty would drop its content from
	// the closure with no diff.
	path, err := resolveInRoot(s.root, filepath.Join(base, d.ref), fields)
	if err != nil {
		return err
	}

	// Reading each target once also terminates a reference cycle. A target
	// carries no selectors, since the block that splices it in already matched.
	key := d.fn + "\x00" + path
	if _, ok := s.seen[key]; ok {
		return nil
	}
	s.seen[key] = struct{}{}

	data, err := os.ReadFile(path) //nolint:gosec // confined to root by resolveInRoot
	if err != nil {
		return errors.WrapWithContext(errors.ErrCodeInternal, "read template directive target", err, fields)
	}
	return s.scan(string(data), d.fn != directiveIncludeFile)
}

// resolveDigest resolves a tag reference to the digest a mirror must copy.
func resolveDigest(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()

	ref, err := name.ParseReference(image)
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest, "parse image reference", err,
			map[string]interface{}{"image": image})
	}
	desc, err := remote.Get(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeUnavailable, "resolve image digest", err,
			map[string]interface{}{"image": image})
	}
	return desc.Digest.String(), nil
}

func dedupeFetches(in []runtimeFetch) []runtimeFetch {
	seen := map[string]struct{}{}
	out := make([]runtimeFetch, 0, len(in))
	for _, f := range in {
		key := f.URL + "@" + f.Ref
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].URL != out[j].URL {
			return out[i].URL < out[j].URL
		}
		return out[i].Ref < out[j].Ref
	})
	return out
}

// render emits the document with the generated-file header. Marshaling goes
// through the deterministic serializer so a regeneration with no input change
// produces identical bytes and the -check comparison stays meaningful.
func render(doc *closure) ([]byte, error) {
	body, err := serializer.MarshalYAMLDeterministic(doc)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "marshal closure", err)
	}

	var b strings.Builder
	b.WriteString(generatedHeader)
	b.Write(body)
	return []byte(b.String()), nil
}

const generatedHeader = `# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# GENERATED FILE - DO NOT EDIT. Regenerate with ` + "`make nvcre-closure`" + `.
#
# The NVCRE workload runtime closure: the images the certification workloads
# pull, which rendering the chart cannot reveal because the workload catalog is
# go:embed-compiled into the manager binary. Mirror tooling reads this file to
# learn what a disconnected install has to carry beyond the controller image.
#
# Scope follows ADR-025's benchmark execution safety gate, which covers the
# supported certification paths only, not every dormant catalog entry.
# Re-derive whenever the chart pin moves, because the catalog ships inside the
# manager image.
#
# Each digest is what its tag resolved to when this file was derived. The
# catalog names its workloads by tag, so a Certification that sets no
# options.image pulls by tag, not by digest: the digest tells a mirror which
# bytes to copy but does not guarantee what runs, and if upstream repoints a
# tag, pods pull bytes this file does not describe. AICR's
# nccl-cre-all-reduce-bw and cre-training-goodput checks pin their workload
# image to the digest recorded here. A mirror has to serve each tag at the
# recorded digest, which those two checks require.
#
# sourceCommit is the upstream commit sourceVersion pointed to at derivation.
# Tags are mutable, so the commit is the input that reproduces this file.
`
