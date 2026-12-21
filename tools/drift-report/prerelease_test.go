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
	stderrors "errors"
	"io"
	"log"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/registry"

	"aicr.run/pkg/errors"
)

const groveDep = "ghcr.io/ai-dynamo/grove/grove-charts"

// groveTags is a slice of the tags ghcr.io/ai-dynamo/grove/grove-charts listed
// on 2026-12-21, including the signature and moving tags a repository carries.
var groveTags = []string{
	"latest", "sha256-0f3c.sig",
	"v0.1.0-alpha.10", "v0.1.0-alpha.10-rc1", "v0.1.0-alpha.16", "v0.1.0-alpha.17",
	"v0.2.0-beta1", "v0.2.1-beta1", "v0.2.2-beta1",
}

func TestNewerPrereleaseLines(t *testing.T) {
	tests := []struct {
		name    string
		current string
		tags    []string
		offered []Candidate
		want    []string
	}{
		{
			// The 2026-12-21 run reported grove current while three 0.2 betas
			// existed, and dynamo-platform 1.7.x needs one of them (#4598).
			name: "grove: the newer beta line is reported at its newest version", current: "v0.1.0-alpha.17",
			tags: groveTags, want: []string{"v0.2.2-beta1"},
		},
		{
			name: "prereleases of the pinned version are not a newer line", current: "v0.1.0-alpha.17",
			tags: []string{"v0.1.0-alpha.18", "v0.1.0-alpha.10-rc1", "v0.1.0-beta.1"},
		},
		{
			name: "a prerelease of a newer patch is a newer line", current: "v0.1.0-alpha.17",
			tags: []string{"v0.1.1-beta.1"}, want: []string{"v0.1.1-beta.1"},
		},
		{
			name: "stable versions are left to Renovate", current: "v0.1.0-alpha.17",
			tags: []string{"v0.1.0", "v0.2.0"},
		},
		{
			name: "older prereleases are ignored", current: "v0.2.0-beta1",
			tags: []string{"v0.1.0-alpha.17", "v0.1.5-rc.1", "v0.2.0-alpha.3"},
		},
		{
			name: "one version per line, lowest line first", current: "v1.0.0-rc.1",
			tags: []string{"v1.3.0-rc.2", "v2.0.0-alpha.1", "v1.2.0-beta.1", "v1.3.0-rc.1"},
			want: []string{"v1.2.0-beta.1", "v1.3.0-rc.2", "v2.0.0-alpha.1"},
		},
		{
			name: "nothing at or below what Renovate offered is repeated", current: "v0.1.0-alpha.17",
			tags:    []string{"v0.2.0-beta1", "v0.3.0-beta1"},
			offered: []Candidate{{Version: "v0.2.0", UpdateType: "minor"}},
			want:    []string{"v0.3.0-beta1"},
		},
		{
			// Helm pushes a chart version's + as _, since a tag cannot carry +.
			name: "build metadata is decoded from the tag", current: "v1.0.0-rc.1",
			tags: []string{"v1.1.0-rc.1_build.2", "v1.2.0-rc.1"},
			want: []string{"v1.1.0-rc.1+build.2", "v1.2.0-rc.1"},
		},
		{
			name: "no tags", current: "v0.1.0-alpha.17",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := newerPrereleaseLines(tt.current, tt.tags, tt.offered)
			if !reflect.DeepEqual(nonNil(got), nonNil(tt.want)) {
				t.Errorf("newerPrereleaseLines = %v, want %v", got, tt.want)
			}
		})
	}
}

type fakeTags struct {
	tags  map[string][]string
	asked []string
}

func (f *fakeTags) list(_ context.Context, repo string) ([]string, error) {
	f.asked = append(f.asked, repo)
	if tags, ok := f.tags[repo]; ok {
		return tags, nil
	}
	return nil, errors.New(errors.ErrCodeUnavailable, "registry unreachable")
}

func TestFillPrereleaseLines(t *testing.T) {
	const unreachable = "ghcr.io/example/unreachable"
	reg := &fakeTags{tags: map[string][]string{groveDep: groveTags}}
	lookups := map[string]Lookup{
		groveDep:    {DepName: groveDep, Datasource: "docker", Current: "v0.1.0-alpha.17"},
		unreachable: {DepName: unreachable, Datasource: "docker", Current: "v1.0.0-rc.1"},
		"stable":    {DepName: "stable", Datasource: "docker", Current: "v1.0.0"},
		"helm":      {DepName: "helm", Datasource: "helm", Current: "1.0.0-rc.1"},
		"broken":    {DepName: "broken", Datasource: "docker", Current: "v1.0.0-rc.1", Problem: "lookup failed"},
	}

	FillPrereleaseLines(context.Background(), lookups, reg.list)

	if got := lookups[groveDep].PrereleaseLines; !reflect.DeepEqual(got, []string{"v0.2.2-beta1"}) {
		t.Errorf("grove lines = %v, want [v0.2.2-beta1]", got)
	}
	if got := lookups[unreachable].PrereleaseProblem; !strings.Contains(got, "tag lookup failed") {
		t.Errorf("unreachable problem = %q, want a failed tag lookup", got)
	}
	for _, dep := range []string{"stable", "helm", "broken"} {
		if l := lookups[dep]; l.PrereleaseLines != nil || l.PrereleaseProblem != "" {
			t.Errorf("%s: lines %v, problem %q; want neither", dep, l.PrereleaseLines, l.PrereleaseProblem)
		}
	}
	if want := []string{groveDep, unreachable}; !reflect.DeepEqual(sortedCopy(reg.asked), want) {
		t.Errorf("asked = %v, want %v: only docker deps pinned to a prerelease are listed", reg.asked, want)
	}
}

// A version the screen withholds is not an offer, so it must not hide a newer
// prerelease line beneath it.
func TestFillPrereleaseLinesIgnoresWithheldCandidates(t *testing.T) {
	reg := &fakeTags{tags: map[string][]string{groveDep: groveTags}}
	lookups := map[string]Lookup{groveDep: {
		DepName: groveDep, Datasource: "docker", Current: "v0.1.0-alpha.17",
		CurrentPublished: mustTime(t, "2026-11-01T00:00:00Z"),
		Candidates: []Candidate{
			{Version: "v1.0.0", UpdateType: "major", Published: mustTime(t, "2025-01-01T00:00:00Z")},
		},
	}}

	FillPrereleaseLines(context.Background(), lookups, reg.list)

	if got := lookups[groveDep].PrereleaseLines; !reflect.DeepEqual(got, []string{"v0.2.2-beta1"}) {
		t.Errorf("lines = %v, want [v0.2.2-beta1]: the withheld v1.0.0 is no offer", got)
	}
}

// A budget that ran out must leave the pin visibly unchecked, never silently
// without newer lines.
func TestFillPrereleaseLinesAfterBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reg := &fakeTags{tags: map[string][]string{groveDep: groveTags}}
	lookups := map[string]Lookup{groveDep: {DepName: groveDep, Datasource: "docker", Current: "v0.1.0-alpha.17"}}

	FillPrereleaseLines(ctx, lookups, reg.list)

	if len(reg.asked) != 0 {
		t.Errorf("asked = %v after the budget ended", reg.asked)
	}
	if got := lookups[groveDep].PrereleaseProblem; !strings.Contains(got, "not run") {
		t.Errorf("problem = %q, want the lookup reported as not run", got)
	}
}

func sortedCopy(s []string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

func grovePin() Pin {
	return Pin{
		Component: "grove", Chart: "grove-charts", Repository: "oci://ghcr.io/ai-dynamo/grove",
		Datasource: "docker", Version: "v0.1.0-alpha.17", DepName: groveDep,
	}
}

// A newer prerelease line is information beside the pin, not a candidate: the
// pin stays where Renovate's answer put it and the counts do not move.
func TestBuildReportPrerelease(t *testing.T) {
	tests := []struct {
		name   string
		lookup Lookup
		want   []PrereleaseRow
	}{
		{
			name: "newer line reported beside a current pin",
			lookup: Lookup{Current: "v0.1.0-alpha.17", Candidates: nil,
				PrereleaseLines: []string{"v0.2.2-beta1"}},
			want: []PrereleaseRow{{Components: []string{"grove"}, Chart: "grove-charts",
				Registry: "oci://ghcr.io/ai-dynamo/grove", Current: "v0.1.0-alpha.17", Lines: []string{"v0.2.2-beta1"}}},
		},
		{
			name:   "failed tag lookup reported",
			lookup: Lookup{Current: "v0.1.0-alpha.17", PrereleaseProblem: "tag lookup failed: registry unreachable"},
			want: []PrereleaseRow{{Components: []string{"grove"}, Chart: "grove-charts",
				Registry: "oci://ghcr.io/ai-dynamo/grove", Current: "v0.1.0-alpha.17",
				Problem: "tag lookup failed: registry unreachable"}},
		},
		{
			name:   "nothing newer: no row",
			lookup: Lookup{Current: "v0.1.0-alpha.17"},
			want:   []PrereleaseRow{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.lookup.DepName, tt.lookup.Datasource = groveDep, "docker"
			r, err := BuildReport([]Pin{grovePin()}, map[string]Lookup{groveDep: tt.lookup}, Meta{})
			if err != nil {
				t.Fatalf("BuildReport: %v", err)
			}
			if !reflect.DeepEqual(r.Prerelease, tt.want) {
				t.Errorf("prerelease = %+v, want %+v", r.Prerelease, tt.want)
			}
			if r.Summary != (Summary{Tracked: 1}) || !reflect.DeepEqual(r.Current, []string{"grove"}) {
				t.Errorf("summary = %+v, current = %v; want grove counted as current only", r.Summary, r.Current)
			}
			blob, err := json.Marshal(r)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if !strings.Contains(string(blob), `"prerelease":[`) {
				t.Errorf("report JSON lacks a prerelease array: %s", blob)
			}
		})
	}
}

func TestOCITags(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	pushManifest(t, host, "charts/listed", `{}`)

	tests := []struct {
		name     string
		repo     string
		want     []string
		wantCode errors.ErrorCode
	}{
		{"tags listed", host + "/charts/listed", []string{"v1.0.0"}, ""},
		{"unknown repository", host + "/charts/missing", nil, errors.ErrCodeUnavailable},
		{"malformed repository", "UPPER/Case", nil, errors.ErrCodeInvalidRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ociTags(context.Background(), tt.repo)
			if tt.wantCode != "" {
				if !stderrors.Is(err, errors.New(tt.wantCode, "")) {
					t.Errorf("error %v, want code %s", err, tt.wantCode)
				}
				return
			}
			if err != nil {
				t.Fatalf("ociTags: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tags = %v, want %v", got, tt.want)
			}
		})
	}
}

// Two components on one chart pin share one prerelease row, as they share one
// drift row.
func TestBuildReportPrereleaseCollapsesSharedPin(t *testing.T) {
	twin := grovePin()
	twin.Component = "grove-twin"
	lookups := map[string]Lookup{groveDep: {DepName: groveDep, Datasource: "docker", Current: "v0.1.0-alpha.17",
		PrereleaseLines: []string{"v0.2.2-beta1"}}}
	r, err := BuildReport([]Pin{twin, grovePin()}, lookups, Meta{})
	if err != nil {
		t.Fatalf("BuildReport: %v", err)
	}
	if len(r.Prerelease) != 1 {
		t.Fatalf("prerelease rows = %d, want 1", len(r.Prerelease))
	}
	if got, want := r.Prerelease[0].Components, []string{"grove", "grove-twin"}; !reflect.DeepEqual(got, want) {
		t.Errorf("components = %v, want %v", got, want)
	}
}
