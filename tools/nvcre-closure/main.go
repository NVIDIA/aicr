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
// the commit the tag resolved to, because a tag can be repointed. The gcp x h100
// closure also depends on two AICR manifests, read relative to the repository
// root: the gke-nccl-tcpxo installer, whose plugin release selects the TCPXO
// profile, and the kubeflow-trainer runtime, whose tcpxo-daemon digest the
// closure records. Moving either pin makes that closure stale.
//
// Usage:
//
//	go run ./tools/nvcre-closure -version v0.16.0 -out recipes/components/nvcre/workload-images.yaml
//	go run ./tools/nvcre-closure -version v0.16.0 -check   # non-zero when the committed file is stale
//	go run ./tools/nvcre-closure -platform gcp -arch h100 -out recipes/components/nvcre/workload-images-gcp.yaml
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
	"strconv"
	"strings"
	"time"

	"github.com/distribution/reference"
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
	pathContextKey  = "path"
	imageContextKey = "image"
	lineContextKey  = "line"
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

// closure is the generated document. render emits its keys sorted.
type closure struct {
	Component     string         `yaml:"component"`
	SourceVersion string         `yaml:"sourceVersion"`
	SourceCommit  string         `yaml:"sourceCommit"`
	Platform      string         `yaml:"platform"`
	Architecture  string         `yaml:"gpuArchitecture"`
	Entries       []string       `yaml:"entries"`
	Images        []closureImage `yaml:"images"`
	RuntimeFetch  []runtimeFetch `yaml:"runtimeFetches,omitempty"`
	// TCPXOPluginVersion is the TCPXO NCCL plugin release whose profile
	// supplied the gcp x h100 images; empty for every other target.
	TCPXOPluginVersion string `yaml:"tcpxoPluginVersion,omitempty"`
}

// closureImage pairs a catalog image tag with its digest: what the tag resolved
// to at derivation time, or, for an image on the auth-gated registry, the
// digest AICR's own manifest pins for it. A Certification without
// options.image pulls by tag, so Digest names the bytes to mirror, not what such
// a pod runs after upstream repoints the tag. AICR's CRE checks pin these
// digests only on combinations whose qualification entry sets an image.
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
	flag.StringVar(&out, "out", "recipes/components/nvcre/workload-images.yaml",
		"path to write, or with -check to compare against; required for every target except aws x h100")
	flag.BoolVar(&check, "check", false, "compare against the committed file and fail when stale")
	flag.StringVar(&catalog, "catalog", "",
		"use the entries directory of a clean git checkout instead of cloning; "+
			"for gcp x h100, ../"+tcpxoSourceFile+" beside it is also read; check out the tag -version names")
	flag.Parse()

	outSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "out" {
			outSet = true
		}
	})
	if err := checkOut(platform, arch, outSet); err != nil {
		slog.Error("invalid flags", "error", err)
		os.Exit(2)
	}

	if version == "" {
		resolved, err := pinnedChartVersion(registryPath)
		if err != nil {
			slog.Error("resolve pinned chart version", "error", err)
			os.Exit(2)
		}
		version = resolved
		slog.Info("derived version from registry pin", "version", version)
	}

	cfg := deriveConfig{
		supported:     requireSupported(supportedVersions),
		lookupDigest:  resolveDigest,
		installerPath: tcpxoInstallerPath,
		pinFiles:      gatedPinFiles,
	}
	if err := run(context.Background(), cfg, version, platform, arch,
		strings.Split(entryList, ","), out, catalog, check); err != nil {
		slog.Error("closure generation failed")
		// Printed raw: an unsupported-version conflict carries a line to
		// paste, which a log attribute would quote and escape.
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// checkOut requires an explicit -out for every target except aws x h100, so
// neither a write nor a -check of another target falls back to the aws file.
// It does not check what an explicit -out names.
func checkOut(platform, arch string, outSet bool) error {
	if outSet || (platform == "aws" && arch == "h100") {
		return nil
	}
	return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
		"-out is required for any target other than aws x h100", nil,
		map[string]interface{}{"platform": platform, "arch": arch})
}

// deriveConfig carries the inputs of run and derive outside the catalog
// files: which NVCRE versions are supported, how a public tag resolves to a
// digest, the AICR manifests that pin the TCPXO plugin and the auth-gated
// images, and how the catalog's commit is read.
type deriveConfig struct {
	// supported returns an error unless version, which the catalog checkout
	// at commit was taken from, is one the tool has been checked against.
	// run checks it; derive does not.
	supported     func(version, commit string) error
	lookupDigest  func(ctx context.Context, image string) (string, error)
	installerPath string
	pinFiles      []gatedManifest
	// committed returns a catalog file, by path relative to the entries
	// directory, as the catalog's commit records it; nil reads the files
	// from the directory.
	committed func(rel string) ([]byte, error)
	// profileSource is the verified upstream tcpxo.go; nil reads it from
	// beside the entries directory.
	profileSource []byte
}

func isTCPXOTarget(platform, arch string) bool {
	return platform == tcpxoPlatform && arch == tcpxoArch
}

func run(ctx context.Context, cfg deriveConfig, version, platform, arch string, entries []string,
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

	// Resolved once, so the commit, the entries and the profile source are all
	// read from the same checkout.
	catalog, err := canonicalCatalog(catalog)
	if err != nil {
		return err
	}

	commit, err := sourceCommit(ctx, catalog)
	if err != nil {
		return err
	}
	// The closure records that version's tag pointed to commit. A clone by
	// --branch also accepts a branch name, so both paths resolve the tag.
	if err = requireTagAt(ctx, catalog, version, commit); err != nil {
		return err
	}
	if cfg.supported == nil {
		return errors.New(errors.ErrCodeInternal, "run has no supported-version check")
	}
	if err = cfg.supported(version, commit); err != nil {
		return err
	}

	if isTCPXOTarget(platform, arch) {
		if cfg.profileSource, err = checkProfileSource(ctx, catalog, commit); err != nil {
			return err
		}
	}

	// The entries are read from the commit, so a working-tree edit git
	// status does not show cannot reach the closure.
	cfg.committed = func(rel string) ([]byte, error) {
		return readCommitBlob(ctx, catalog, commit, rel)
	}

	doc, err := derive(ctx, cfg, catalog, version, commit, platform, arch, entries)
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

	cmd := gitCommand(ctx, "clone", "--quiet", "--depth", "1",
		"--branch", tag, upstreamRepo, dir)
	if combined, runErr := cmd.CombinedOutput(); runErr != nil {
		cleanup()
		return "", nil, gitError(ctx, "clone upstream catalog", errors.ErrCodeUnavailable, "clone upstream catalog", runErr,
			map[string]interface{}{"tag": tag, "output": string(combined)})
	}
	return filepath.Join(dir, entriesPath), cleanup, nil
}

// requireTagAt returns an error unless tag in the checkout at dir resolves to
// commit.
func requireTagAt(ctx context.Context, dir, tag, commit string) error {
	ctx, cancel := context.WithTimeout(ctx, revParseTimeout)
	defer cancel()

	fields := map[string]interface{}{dirContextKey: dir, "tag": tag, "commit": commit}
	out, err := gitCommand(ctx, "-C", dir, "rev-parse", "--verify", "--quiet",
		"refs/tags/"+tag+"^{commit}").Output()
	if err != nil {
		return gitError(ctx, "resolve tag "+tag, errors.ErrCodeConflict,
			"catalog checkout has no tag "+tag+"; fetch it, or check out the catalog at it", err, fields)
	}
	if got := strings.TrimSpace(string(out)); got != commit {
		fields["tagCommit"] = got
		return errors.WrapWithContext(errors.ErrCodeConflict,
			"catalog checkout is at "+commit+", but tag "+tag+" points to "+got+"; check out the tag", nil, fields)
	}
	return nil
}

// gitCommand returns git run with args under ctx, with replacement refs
// ignored: a local refs/replace entry would otherwise change the bytes a
// recorded commit reads as.
func gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_NO_REPLACE_OBJECTS=1")
	return cmd
}

// gitError wraps the failure of the git command op ran under ctx: as a timeout
// or cancellation of op when ctx ended, which is what killed the command, else
// with code and message, which may say what the failure means.
func gitError(ctx context.Context, op string, code errors.ErrorCode, message string, err error,
	fields map[string]interface{},
) error {

	if ctxErr := ctx.Err(); ctxErr != nil {
		return errors.WrapCtxErrWithContext(ctxErr, errors.ErrCodeTimeout, op+" did not finish", fields)
	}
	return errors.WrapWithContext(code, message, err, fields)
}

// canonicalCatalog returns dir with symlinks resolved and the path cleaned.
func canonicalCatalog(dir string) (string, error) {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeNotFound, "resolve catalog directory", err,
			map[string]interface{}{dirContextKey: dir})
	}
	return filepath.Clean(resolved), nil
}

// sourceCommit returns the commit checked out at dir. It returns an error if dir
// is not inside a git checkout or has local changes under it.
func sourceCommit(ctx context.Context, dir string) (string, error) {
	commit, err := headCommit(ctx, dir)
	if err != nil {
		return "", err
	}
	if err := requireClean(ctx, dir, "."); err != nil {
		return "", err
	}
	return commit, nil
}

func headCommit(ctx context.Context, dir string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, revParseTimeout)
	defer cancel()

	out, err := gitCommand(ctx, "-C", dir, "rev-parse", "--verify", "HEAD^{commit}").Output()
	if err != nil {
		return "", gitError(ctx, "resolve catalog commit", errors.ErrCodeInvalidRequest,
			"resolve catalog commit, which requires the catalog to be a git checkout", err,
			map[string]interface{}{dirContextKey: dir})
	}
	return strings.TrimSpace(string(out)), nil
}

// requireClean returns an error if git status reports a change under pathspec
// in dir, since the recorded commit would then not describe the files read. It
// sees only what git status reports; the profile source is read from the commit
// itself (readCommitBlob).
func requireClean(ctx context.Context, dir, pathspec string) error {
	ctx, cancel := context.WithTimeout(ctx, revParseTimeout)
	defer cancel()

	status, err := gitCommand(ctx, "-C", dir, "status", "--porcelain", "--untracked-files=all", "--", pathspec).Output()
	if err != nil {
		return gitError(ctx, "read catalog worktree status", errors.ErrCodeInternal, "read catalog worktree status", err,
			map[string]interface{}{dirContextKey: dir})
	}
	if strings.TrimSpace(string(status)) != "" {
		return errors.WrapWithContext(errors.ErrCodeConflict,
			"catalog has local changes, so its commit does not describe the files read", nil,
			map[string]interface{}{dirContextKey: dir, "pathspec": pathspec})
	}
	return nil
}

// checkProfileSource returns the bytes of the TCPXO profile source beside the
// canonical entries directory. It returns an error unless the file is a
// regular, unmodified file in the same checkout at commit.
func checkProfileSource(ctx context.Context, entriesDir, commit string) ([]byte, error) {
	parent := filepath.Dir(entriesDir)
	path := filepath.Join(parent, tcpxoSourceFile)
	fields := map[string]interface{}{pathContextKey: path}
	info, err := os.Lstat(path)
	if err != nil {
		code := errors.ErrCodeInternal
		if stderrors.Is(err, fs.ErrNotExist) {
			code = errors.ErrCodeNotFound
		}
		return nil, errors.WrapWithContext(code, "stat upstream TCPXO profile source", err, fields)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"upstream TCPXO profile source is not a regular file", nil, fields)
	}
	parentCommit, err := headCommit(ctx, parent)
	if err != nil {
		return nil, err
	}
	if parentCommit != commit {
		fields["commit"] = commit
		fields["profileCommit"] = parentCommit
		return nil, errors.WrapWithContext(errors.ErrCodeConflict,
			"upstream TCPXO profile source is not in the catalog's checkout", nil, fields)
	}
	if err := requireClean(ctx, parent, tcpxoSourceFile); err != nil {
		return nil, err
	}
	return readCommitBlob(ctx, parent, commit, tcpxoSourceFile)
}

// profileSource returns cfg.profileSource, or when it is nil the upstream
// tcpxo.go beside entriesDir.
func profileSource(cfg deriveConfig, entriesDir string) ([]byte, error) {
	if cfg.profileSource != nil {
		return cfg.profileSource, nil
	}
	return readSource(filepath.Join(filepath.Dir(entriesDir), tcpxoSourceFile))
}

// checkEntryFields returns an error unless entry's template image fields suit
// the target: gcp x h100 needs at least one, since the TCPXO profile fills
// them, and every other target, which has no profile, must have none.
func checkEntryFields(entry, platform, arch string, fields []string) error {
	switch {
	case !isTCPXOTarget(platform, arch) && len(fields) > 0:
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"entry "+entry+" has template image fields "+strings.Join(fields, ", ")+
				" on "+platform+" x "+arch+", which has no known profile", nil,
			map[string]interface{}{entryContextKey: entry, "fields": fields, "platform": platform, "arch": arch})
	case isTCPXOTarget(platform, arch) && len(fields) == 0:
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"entry "+entry+": gcp x h100 blocks reached no TCPXO template field, so the closure "+
				"would miss the TCPXO profile images", nil,
			map[string]interface{}{entryContextKey: entry})
	}
	return nil
}

// readCommitBlob returns file under dir as commit records it, read from the
// object store rather than the working tree. git status trusts skip-worktree and
// assume-unchanged flags and honors ignore rules, and checkout filters such as
// core.autocrlf change the working-tree bytes, so only the committed blob is
// certain to be the content the recorded commit names.
func readCommitBlob(ctx context.Context, dir, commit, file string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, revParseTimeout)
	defer cancel()

	fields := map[string]interface{}{dirContextKey: dir, pathContextKey: file}
	object := commit + ":./" + file
	size, err := gitCommand(ctx, "-C", dir, "cat-file", "-s", object).Output()
	if err != nil {
		return nil, gitError(ctx, "look up "+file+" in catalog commit "+commit, errors.ErrCodeConflict,
			"catalog commit "+commit+" does not contain "+file, err, fields)
	}
	if n, convErr := strconv.Atoi(strings.TrimSpace(string(size))); convErr != nil || n > maxSourceBytes {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			file+" in the catalog commit exceeds the size limit", convErr, fields)
	}
	data, err := gitCommand(ctx, "-C", dir, "cat-file", "blob", object).Output()
	if err != nil {
		return nil, gitError(ctx, "read "+file+" from catalog commit "+commit, errors.ErrCodeInternal,
			"read "+file+" from catalog commit "+commit, err, fields)
	}
	return data, nil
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
// selectors and records a digest for every image the resulting blocks
// reference: resolved from the registry, or, for the auth-gated registry, taken
// from AICR's manifest pin.
// For gcp x h100 it adds the images the TCPXO profile of the installer's
// plugin release fills the entries' template fields with.
func derive(ctx context.Context, cfg deriveConfig, entriesDir, version, commit, platform, arch string,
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

	var images, fields []string
	var fetches []runtimeFetch
	// Shared by every entry, so a file several entries splice in is read once.
	read := map[string][]byte{}
	for _, entry := range scope {
		s, err := scanEntry(entriesDir, entry, platform, arch, read, cfg.committed)
		if err != nil {
			return nil, err
		}
		if err := checkEntryFields(entry, platform, arch, s.fields); err != nil {
			return nil, err
		}
		images = append(images, s.images...)
		fields = append(fields, s.fields...)
		fetches = append(fetches, s.fetches...)
	}

	if len(fields) > 0 {
		profileImages, release, err := tcpxoImages(cfg, entriesDir, sortedUnique(fields))
		if err != nil {
			return nil, err
		}
		images = append(images, profileImages...)
		doc.TCPXOPluginVersion = release
	}

	if len(images) == 0 {
		return nil, errors.New(errors.ErrCodeInternal,
			"no images resolved; the catalog layout or selector semantics changed upstream")
	}

	var pins map[string]string
	for _, img := range sortedUnique(images) {
		if err := requireTaggedRef(img); err != nil {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, errors.WrapCtxErr(err, errors.ErrCodeTimeout, "derive closure")
		}
		if !strings.HasPrefix(img, gatedRegistryPrefix) {
			digest, err := cfg.lookupDigest(ctx, img)
			if err != nil {
				return nil, err
			}
			doc.Images = append(doc.Images, closureImage{Image: img, Digest: digest})
			continue
		}
		if pins == nil {
			var err error
			if pins, err = gatedPins(cfg.pinFiles); err != nil {
				return nil, err
			}
		}
		digest, ok := pins[img]
		if !ok {
			pinned := make([]string, 0, len(pins))
			for ref := range pins {
				pinned = append(pinned, ref)
			}
			sort.Strings(pinned)
			paths := make([]string, 0, len(cfg.pinFiles))
			for _, f := range cfg.pinFiles {
				paths = append(paths, f.path)
			}
			return nil, errors.WrapWithContext(errors.ErrCodeNotFound,
				"auth-gated image "+img+" has no digest pinned in "+strings.Join(paths, ", ")+
					" (pinned: "+strings.Join(pinned, ", ")+"); point that file's single "+gatedRegistryPrefix+
					" pin at this image's tag and digest", nil,
				map[string]interface{}{imageContextKey: img, "pinned": pinned})
		}
		doc.Images = append(doc.Images, closureImage{Image: img, Digest: digest})
	}
	doc.RuntimeFetch = dedupeFetches(fetches)
	return doc, nil
}

// requireTaggedRef returns an error unless img is repository:tag with no
// digest under the distribution reference grammar, which the weekly scan
// policy also parses closure images with. The closure records the digest
// beside the tag, and its readers (the BOM, the weekly scan) expect exactly
// that shape.
func requireTaggedRef(img string) error {
	ref, err := reference.Parse(img)
	_, digested := ref.(reference.Digested)
	_, tagged := ref.(reference.Tagged)
	if err != nil || digested || !tagged {
		return errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"closure image "+img+" must be repository:tag with no digest", nil,
			map[string]interface{}{imageContextKey: img})
	}
	return nil
}

// tcpxoImages returns the images the profile for the installer's plugin
// release fills fields with, and that release.
func tcpxoImages(cfg deriveConfig, entriesDir string, fields []string) (images []string, release string, err error) {
	release, err = pinnedTCPXOPlugin(cfg.installerPath)
	if err != nil {
		return nil, "", err
	}
	source, err := profileSource(cfg, entriesDir)
	if err != nil {
		return nil, "", err
	}
	path := filepath.Join(filepath.Dir(entriesDir), tcpxoSourceFile)
	profile, err := parseTCPXOProfile(path, source, release)
	if err != nil {
		return nil, "", err
	}
	images = make([]string, 0, len(fields))
	for _, f := range fields {
		pf, ok := tcpxoTemplateFields[f]
		if !ok {
			return nil, "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"catalog template field "+f+" maps to no TCPXO profile field", nil,
				map[string]interface{}{"field": f})
		}
		// The closure records a tag and its digest separately, so a profile image
		// already pinned by digest would be recorded with two.
		if strings.Contains(profile[pf], "@") {
			return nil, "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
				"TCPXO profile field "+pf+" image "+profile[pf]+" is pinned by digest; the closure needs repo:tag", nil,
				map[string]interface{}{"field": pf, imageContextKey: profile[pf]})
		}
		images = append(images, profile[pf])
	}
	return images, release, nil
}

// scanEntry returns the images, template image fields and runtime fetches
// that entry's blocks matching platform and arch reach, including files
// spliced in at any depth, and returns an error if a file it reads resolves
// outside entriesDir. It records each file it reads in read, keyed by path
// relative to the entries directory, and reads a file already there from read
// instead.
func scanEntry(entriesDir, entry, platform, arch string, read map[string][]byte,
	committed func(rel string) ([]byte, error),
) (*entryScan, error) {

	ctxFields := map[string]interface{}{entryContextKey: entry}
	root, err := filepath.EvalSymlinks(entriesDir)
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeNotFound, "resolve catalog root", err, ctxFields)
	}
	s := &entryScan{root: root, entry: entry, seen: map[string]struct{}{}, read: read, committed: committed}
	path, err := s.resolve(filepath.Join(root, entry+".yaml"), ctxFields)
	if err != nil {
		return nil, err
	}
	data, err := s.readFile(path)
	if err != nil {
		return nil, err
	}
	// A CRLF checkout must split into the same blocks, and a template comment
	// can span blocks, so both are settled before splitting.
	source := goTemplateCommentPattern.ReplaceAllString(data, "")

	for _, b := range splitBlocks(source) {
		if !b.sel.matches(platform, arch) {
			continue
		}
		if err = s.scan(entry+".yaml", b.body, true); err != nil {
			return nil, err
		}
	}
	return s, nil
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

// entryScan accumulates the images, template image fields and runtime fetches
// one catalog entry reaches. read caches the files it has read, keyed by path
// relative to root, the catalog's entries directory with symlinks resolved.
type entryScan struct {
	root  string
	entry string
	seen  map[string]struct{}
	read  map[string][]byte
	// committed, when set, reads a file from the catalog commit instead
	// of the working tree.
	committed func(rel string) ([]byte, error)
	images    []string
	fields    []string
	fetches   []runtimeFetch
}

// resolve is resolveInRoot under s.root. When files are read from the commit,
// it also rejects a path reached through a working-tree symlink, which would
// otherwise choose which committed file is read.
func (s *entryScan) resolve(path string, fields map[string]interface{}) (string, error) {
	resolved, err := resolveInRoot(s.root, path, fields)
	if err != nil {
		return "", err
	}
	if s.committed != nil && resolved != filepath.Clean(path) {
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest,
			"catalog file "+path+" is reached through a symlink in the working tree, so the committed file "+
				"to read is not certain", nil, fields)
	}
	return resolved, nil
}

// readFile returns path, which resolveInRoot confined to s.root, read with
// readSource's size limit and CRLF normalization, or from s.read when an
// earlier read cached it.
func (s *entryScan) readFile(path string) (string, error) {
	rel, err := filepath.Rel(s.root, path)
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeInternal, "relate catalog file to its root", err,
			map[string]interface{}{pathContextKey: path})
	}
	rel = filepath.ToSlash(rel)
	if data, ok := s.read[rel]; ok {
		return string(data), nil
	}
	var data []byte
	if s.committed != nil {
		data, err = s.committed(rel)
		data = []byte(strings.ReplaceAll(string(data), "\r\n", "\n"))
	} else {
		data, err = readSource(path)
	}
	if err != nil {
		return "", err
	}
	s.read[rel] = data
	return string(data), nil
}

// scan records the images, template image fields and runtime fetches in body,
// read from file, and, if render is true, in the files its template directives
// splice in.
func (s *entryScan) scan(file, body string, render bool) error {
	if render {
		// A Go template comment renders to nothing, so a field inside one is not
		// part of the rendered workload.
		body = goTemplateCommentPattern.ReplaceAllString(body, "")
	}
	images, fields, err := scanImages(body, render)
	if err != nil {
		return withPath(err, "scan catalog file", file)
	}
	s.images = append(s.images, images...)
	s.fields = append(s.fields, fields...)
	fetches, err := scanRuntimeFetches(body)
	if err != nil {
		return withPath(err, "scan catalog file", file)
	}
	s.fetches = append(s.fetches, fetches...)
	if !render {
		return nil
	}

	directives, err := scanDirectives(body)
	if err != nil {
		return withPath(err, "scan catalog file", file)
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
	path, err := s.resolve(filepath.Join(base, d.ref), fields)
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

	data, err := s.readFile(path)
	if err != nil {
		return err
	}
	file, err := filepath.Rel(s.root, path)
	if err != nil {
		file = path
	}
	return s.scan(filepath.ToSlash(file), data, d.fn != directiveIncludeFile)
}

// resolveDigest resolves a tag reference to the digest a mirror must copy.
func resolveDigest(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()

	ref, err := name.ParseReference(image)
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeInvalidRequest, "parse image reference", err,
			map[string]interface{}{imageContextKey: image})
	}
	desc, err := remote.Get(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		return "", errors.WrapWithContext(errors.ErrCodeUnavailable, "resolve image digest", err,
			map[string]interface{}{imageContextKey: image})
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

	digestParagraph := pinnedDigestParagraph
	if doc.TCPXOPluginVersion != "" {
		digestParagraph = tcpxoDigestParagraph
	}
	var b strings.Builder
	b.WriteString(headerIntro)
	b.WriteString(digestParagraph)
	b.WriteString(sourceCommitParagraph)
	b.Write(body)
	return []byte(b.String()), nil
}

// The generated header is the intro, one paragraph on what the digests mean
// for the target, and the sourceCommit paragraph.
const (
	headerIntro = `# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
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
`
	pinnedDigestParagraph = `# Each digest is what its tag resolved to when this file was derived. The
# catalog names its workloads by tag, so a Certification that sets no
# options.image pulls by tag, not by digest: the digest tells a mirror which
# bytes to copy but does not guarantee what runs, and if upstream repoints a
# tag, pods pull bytes this file does not describe. AICR's
# nccl-cre-all-reduce-bw and cre-training-goodput checks pin their workload
# image to the digest recorded here. A mirror has to serve each tag at the
# recorded digest, which those two checks require.
#
`
	tcpxoDigestParagraph = `# tcpxoPluginVersion is the GKE TCPXO NCCL plugin release AICR's
# gke-nccl-tcpxo installer pins. NVCRE renders the gcp x h100 workload and
# tcpxo-daemon images from the profile for the plugin it detects on the nodes,
# so this set holds for that release only; re-derive when the installer or the
# daemon pin moves. The set is a union: it also lists the base-block images the
# entries name before the gcp override replaces them. Images off the auth-gated
# registry carry the digest their tag resolved to at derivation.
# Images on the auth-gated us-docker.pkg.dev/gce-ai-infra registry carry the
# digest AICR's own manifests pin for the same tag, not a registry lookup.
# AICR's gke CRE checks set no options.image, so pods pull by tag and run
# whatever the mirror serves for it; serving each tag at the recorded digest
# keeps the cluster on the bytes this file describes.
#
`
	sourceCommitParagraph = `# sourceCommit is the upstream commit sourceVersion pointed to at derivation.
# Tags are mutable, so the commit is the input that reproduces this file.
`
)
