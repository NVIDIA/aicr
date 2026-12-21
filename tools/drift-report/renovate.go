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
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"

	"aicr.run/pkg/errors"
)

// Candidate is one version Renovate offers for a pin. Published is zero when
// no source recorded when the version was published.
type Candidate struct {
	Version    string    `json:"version"`
	UpdateType string    `json:"updateType"`
	Published  time.Time `json:"published,omitzero"`
}

// Lookup is what Renovate found for one annotated pin. No Candidates means the
// pin is current; a non-empty Problem means Renovate could not resolve it,
// which is reported as unknown and never as current.
//
// Candidates carries every recognized update, safest first, and choosing among
// them is BuildReport's job. Reporting only the largest step hid the safer one
// whenever both existed: in the 2026-09-28 run kube-prometheus-stack offered
// minor 84.5.0 next to major 91.5.2, and a reviewer reading the digest saw only
// the major (#2791).
//
// PrereleaseLines and PrereleaseProblem are FillPrereleaseLines' answer for a
// pin on a prerelease; Renovate sets neither.
type Lookup struct {
	DepName           string
	Datasource        string
	Current           string
	CurrentPublished  time.Time
	Candidates        []Candidate
	Problem           string
	PrereleaseLines   []string
	PrereleaseProblem string
}

// registryChartDepType is the depTypeTemplate set by the custom manager in
// .github/renovate.json5. Deps of any other type belong to another manager.
const registryChartDepType = "registry-chart"

// renovateUpdate is one entry in a dep's `updates` array. ReleaseTimestamp is
// absent for datasource=docker, where Renovate does not read publish dates.
type renovateUpdate struct {
	NewValue         string `json:"newValue"`
	UpdateType       string `json:"updateType"`
	ReleaseTimestamp string `json:"releaseTimestamp"`
}

type rawReport struct {
	Repositories map[string]struct {
		PackageFiles map[string][]struct {
			PackageFile string `json:"packageFile"`
			Deps        []struct {
				DepName      string `json:"depName"`
				DepType      string `json:"depType"`
				Datasource   string `json:"datasource"`
				CurrentValue string `json:"currentValue"`
				// Absent for datasource=docker, like ReleaseTimestamp.
				CurrentVersionTimestamp string `json:"currentVersionTimestamp"`
				SkipReason              string `json:"skipReason"`
				Warnings                []struct {
					Message string `json:"message"`
				} `json:"warnings"`
				// Pointer so an absent `updates` key (Renovate lookup never ran)
				// is distinguishable from a present, empty array (lookup ran,
				// dep is current) — a nil slice decodes identically to both.
				Updates *[]renovateUpdate `json:"updates"`
			} `json:"deps"`
		} `json:"packageFiles"`
	} `json:"repositories"`
}

// updateRank orders update types by distance traveled, so a dep offering both
// a patch and a minor reports the minor. Unknown types (rollback, replacement,
// lockFileMaintenance, bump, pinDigest) are not selectable — a rollback is not
// forward drift and must never be reported as Latest.
var updateRank = map[string]int{"digest": 1, "pin": 2, "patch": 3, "minor": 4, "major": 5}

// versionLess orders two chart versions by SemVer precedence. String order
// alone would be wrong here: "1.10.0" sorts before "1.9.0" lexically, which
// would put the larger step first and contradict the safest-first order
// Alternatives is documented to have.
//
// Not every chart version is valid SemVer, so the comparison is grouped:
// everything that parses sorts ahead of everything that does not, and each
// group is ordered on its own terms. Comparing a mixed pair on whichever basis
// happens to apply is not transitive -- "1.9.0" < "1.10.0" by SemVer,
// "1.10.0" < "1.5.0_invalid" by string, and "1.5.0_invalid" < "1.9.0" by
// string, which is a cycle. sort.Slice is undefined on a comparator that
// cycles, so that would have made the order depend on whatever sequence
// Renovate emitted -- the exact non-determinism this tiebreaker exists to
// remove.
//
// Within the parseable group, SemVer-equal versions that differ as strings
// ("1.0.0" and "v1.0.0") fall back to string order, which keeps the order
// total without breaking transitivity: it is a tiebreak inside an equivalence
// class, not a second basis for comparison.
func versionLess(a, b string) bool {
	av, aerr := semver.NewVersion(a)
	bv, berr := semver.NewVersion(b)
	switch {
	case aerr == nil && berr != nil:
		return true
	case aerr != nil && berr == nil:
		return false
	case aerr != nil && berr != nil:
		return a < b
	}
	if av.Equal(bv) {
		return a < b
	}
	return av.LessThan(bv)
}

// candidateLess orders candidates safest first: by update rank, then by
// version so the order is total. separateMultipleMajor and
// separateMultipleMinor make Renovate emit one update per release line, so
// several candidates routinely share a type, and falling back to Renovate's
// array order on that tie is exactly the non-contractual ordering this sort
// exists to remove.
func candidateLess(a, b Candidate) bool {
	if ra, rb := updateRank[a.UpdateType], updateRank[b.UpdateType]; ra != rb {
		return ra < rb
	}
	return versionLess(a.Version, b.Version)
}

// parseTimestamp reads a Renovate timestamp, returning zero for an absent or
// malformed one so the version is treated as undated rather than failing the
// whole report.
func parseTimestamp(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

// ParseRenovateReport extracts the registry-chart deps from a Renovate report
// written with RENOVATE_REPORT_TYPE=file.
func ParseRenovateReport(data []byte) (map[string]Lookup, error) {
	var rr rawReport
	if err := json.Unmarshal(data, &rr); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse Renovate report", err)
	}
	out := make(map[string]Lookup)
	for _, repo := range rr.Repositories {
		for _, files := range repo.PackageFiles {
			for _, file := range files {
				for _, dep := range file.Deps {
					if dep.DepType != registryChartDepType {
						continue
					}
					l := Lookup{
						DepName:          dep.DepName,
						Datasource:       dep.Datasource,
						Current:          dep.CurrentValue,
						CurrentPublished: parseTimestamp(dep.CurrentVersionTimestamp),
					}
					var msgs []string
					if dep.SkipReason != "" {
						msgs = append(msgs, dep.SkipReason)
					}
					for _, w := range dep.Warnings {
						msgs = append(msgs, w.Message)
					}
					if dep.Updates == nil {
						// No `updates` key at all: the Renovate lookup did not run
						// for this dep. Report it as unresolved, never as current.
						msgs = append(msgs, "no updates array: Renovate lookup did not run for this dep")
					}
					var updates []renovateUpdate
					if dep.Updates != nil {
						updates = *dep.Updates
					}
					var unsupportedType string
					var malformed []string
					for _, u := range updates {
						if u.NewValue == "" {
							// Missing newValue: the update can never be selected, and
							// it must not be silently dropped either — an unresolved
							// pin is reported as unknown, never as current.
							malformed = append(malformed, "update missing newValue")
							continue
						}
						if u.UpdateType == "" {
							malformed = append(malformed, "update missing updateType")
							continue
						}
						if _, ok := updateRank[u.UpdateType]; !ok {
							// Unrecognized type; remember it but don't select it.
							if unsupportedType == "" {
								unsupportedType = u.UpdateType
							}
							continue
						}
						l.Candidates = append(l.Candidates, Candidate{
							Version:    u.NewValue,
							UpdateType: u.UpdateType,
							Published:  parseTimestamp(u.ReleaseTimestamp),
						})
					}
					// Renovate's array order is not contractual, and an unstable
					// order here would churn the artifact between identical runs --
					// the reproducibility the report is read for.
					sort.Slice(l.Candidates, func(i, j int) bool {
						return candidateLess(l.Candidates[i], l.Candidates[j])
					})
					// If no recognized updates exist, surface the unsupported type and
					// any malformed entries as diagnostics instead of leaving the pin
					// looking current.
					if len(l.Candidates) == 0 {
						if unsupportedType != "" {
							msgs = append(msgs, "unsupported update type: "+unsupportedType)
						}
						msgs = append(msgs, malformed...)
					}
					l.Problem = strings.Join(msgs, ": ")
					out[dep.DepName] = l
				}
			}
		}
	}
	return out, nil
}
