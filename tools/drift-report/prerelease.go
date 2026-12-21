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
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"aicr.run/pkg/errors"
)

// tagsFunc lists the tags of repo, an OCI repository reference.
type tagsFunc func(ctx context.Context, repo string) ([]string, error)

// ociTags lists a chart repository's tags anonymously, as ociPublished reads
// a manifest.
func ociTags(ctx context.Context, repo string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, publishedFetchTimeout)
	defer cancel()

	fields := map[string]interface{}{"repository": repo}
	ref, err := name.NewRepository(repo)
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "parse chart repository", err, fields)
	}
	tags, err := remote.List(ref, remote.WithContext(ctx), remote.WithAuth(authn.Anonymous))
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeUnavailable, "list chart tags", err, fields)
	}
	return tags, nil
}

func isPrerelease(version string) bool {
	v, err := semver.NewVersion(version)
	return err == nil && v.Prerelease() != ""
}

// newerPrereleaseLines returns the newest prerelease tag of each major.minor
// line whose version core is above current's and which is newer than every
// offered version, lowest line first. Tags that are not SemVer, such as
// signatures and moving tags, are skipped, and stable versions are left to
// Renovate. A tag is read as the chart version Helm pushed it from, which
// spells build metadata's + as _.
//
// Comparing cores keeps prereleases of the pinned version out. SemVer ranks
// grove's v0.1.0-alpha.10-rc1, an rc of alpha.10, above v0.1.0-alpha.17,
// because an alphanumeric identifier outranks a numeric one.
func newerPrereleaseLines(current string, tags []string, offered []Candidate) []string {
	floor, err := semver.NewVersion(current)
	if err != nil {
		return nil
	}
	pinnedCore := versionCore(floor)
	for _, c := range offered {
		if v, cerr := semver.NewVersion(c.Version); cerr == nil && v.GreaterThan(floor) {
			floor = v
		}
	}

	newest := map[string]string{}
	for _, tag := range tags {
		version := strings.ReplaceAll(tag, "_", "+")
		v, terr := semver.NewVersion(version)
		if terr != nil || v.Prerelease() == "" || !versionCore(v).GreaterThan(pinnedCore) || !v.GreaterThan(floor) {
			continue
		}
		line := fmt.Sprintf("%d.%d", v.Major(), v.Minor())
		if prev, seen := newest[line]; !seen || versionLess(prev, version) {
			newest[line] = version
		}
	}

	out := make([]string, 0, len(newest))
	for _, version := range newest {
		out = append(out, version)
	}
	sort.Slice(out, func(i, j int) bool { return versionLess(out[i], out[j]) })
	return out
}

func versionCore(v *semver.Version) *semver.Version {
	return semver.New(v.Major(), v.Minor(), v.Patch(), "", "")
}

// FillPrereleaseLines lists the tags of each docker dep pinned to a prerelease
// and records the newer prerelease lines Renovate did not offer. Renovate does
// not move a prerelease pin to another line's prerelease: the 2026-12-21 run
// reported grove current at v0.1.0-alpha.17 while v0.2.0-beta1 through
// v0.2.2-beta1 existed (#4598). Only docker deps are listed, since reading a
// Helm repository's index is a separate client. Run it after FillPublished:
// the floor is what screen offers, so a version it withholds, such as a
// retracted line above the pin, cannot hide a newer prerelease line.
//
// A failed lookup, or one the budget leaves unrun, sets PrereleaseProblem so
// the pin reads as unchecked rather than as having nothing newer. Like
// FillPublished, it never fails the report.
func FillPrereleaseLines(ctx context.Context, lookups map[string]Lookup, list tagsFunc) {
	var deps []string
	for dep, l := range lookups {
		if l.Datasource == dockerDatasource && l.Problem == "" && isPrerelease(l.Current) {
			deps = append(deps, dep)
		}
	}
	sort.Strings(deps)

	for _, dep := range deps {
		l := lookups[dep]
		if ctxErr := ctx.Err(); ctxErr != nil {
			l.PrereleaseProblem = "tag lookup not run: " + ctxErr.Error()
			lookups[dep] = l
			continue
		}
		tags, err := list(ctx, dep)
		if err != nil {
			slog.Warn("chart tags unavailable", "repository", dep, "error", err)
			l.PrereleaseProblem = "tag lookup failed: " + err.Error()
			lookups[dep] = l
			continue
		}
		if lines := newerPrereleaseLines(l.Current, tags, screen(l).offered); len(lines) > 0 {
			l.PrereleaseLines = lines
			lookups[dep] = l
		}
	}
}
