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

package assess

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/opencontainers/go-digest"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
)

// How a scan was matched to a recipe image: by a digest it records, or, for
// an image whose digest is unknown, by the reference it was given.
const (
	MatchedByDigest    = "digest"
	MatchedByReference = "reference"
)

// Scan is one scanner's result for one image platform, as read from a file
// the user produced. MatchedBy is set once the scan is matched to a recipe
// image. Counts holds the unsuppressed findings by severity.
type Scan struct {
	Name           string         `json:"name" yaml:"name"`
	Scanner        string         `json:"scanner" yaml:"scanner"`
	ScannerVersion string         `json:"scannerVersion,omitempty" yaml:"scannerVersion,omitempty"`
	DatabaseBuilt  string         `json:"databaseBuilt,omitempty" yaml:"databaseBuilt,omitempty"`
	ScannedAt      string         `json:"scannedAt,omitempty" yaml:"scannedAt,omitempty"`
	Reference      string         `json:"reference,omitempty" yaml:"reference,omitempty"`
	ManifestDigest string         `json:"manifestDigest,omitempty" yaml:"manifestDigest,omitempty"`
	RepoDigests    []string       `json:"repoDigests,omitempty" yaml:"repoDigests,omitempty"`
	Platform       string         `json:"platform,omitempty" yaml:"platform,omitempty"`
	MatchedBy      string         `json:"matchedBy,omitempty" yaml:"matchedBy,omitempty"`
	Counts         map[string]int `json:"counts,omitempty" yaml:"counts,omitempty"`
	Findings       []Finding      `json:"findings,omitempty" yaml:"findings,omitempty"`
}

// Finding is one advisory a scanner matched to one package. Aliases are the
// advisory's other IDs. Suppressed marks a match the scanner's own ignore
// rules or VEX input set aside, which stays visible with its reasons.
type Finding struct {
	ID                 string   `json:"id" yaml:"id"`
	Aliases            []string `json:"aliases,omitempty" yaml:"aliases,omitempty"`
	Severity           string   `json:"severity" yaml:"severity"`
	Package            Package  `json:"package" yaml:"package"`
	Fix                Fix      `json:"fix" yaml:"fix"`
	Suppressed         bool     `json:"suppressed,omitempty" yaml:"suppressed,omitempty"`
	SuppressionReasons []string `json:"suppressionReasons,omitempty" yaml:"suppressionReasons,omitempty"`
}

// Package is the package a finding names, with the paths it was found at.
type Package struct {
	Name      string   `json:"name" yaml:"name"`
	Version   string   `json:"version" yaml:"version"`
	Type      string   `json:"type,omitempty" yaml:"type,omitempty"`
	PURL      string   `json:"purl,omitempty" yaml:"purl,omitempty"`
	Locations []string `json:"locations,omitempty" yaml:"locations,omitempty"`
}

// Fix is the scanner's fix state for a finding, such as fixed or not-fixed,
// and the versions that fix it.
type Fix struct {
	State    string   `json:"state,omitempty" yaml:"state,omitempty"`
	Versions []string `json:"versions,omitempty" yaml:"versions,omitempty"`
}

// grypeDocument is the subset of Grype's JSON output an assessment reads.
// Grype's JSON carries no schema version and changes with its releases, so
// unknown fields are ignored and every field read is checked.
type grypeDocument struct {
	Matches        []grypeMatch `json:"matches"`
	IgnoredMatches []grypeMatch `json:"ignoredMatches"`
	Source         *struct {
		Type   string          `json:"type"`
		Target json.RawMessage `json:"target"`
	} `json:"source"`
	Descriptor struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Timestamp string `json:"timestamp"`
		DB        struct {
			Built  string `json:"built"`
			Status struct {
				Built string `json:"built"`
			} `json:"status"`
		} `json:"db"`
	} `json:"descriptor"`
}

type grypeTarget struct {
	UserInput      string   `json:"userInput"`
	ManifestDigest string   `json:"manifestDigest"`
	RepoDigests    []string `json:"repoDigests"`
	Architecture   string   `json:"architecture"`
	Variant        string   `json:"architectureVariant"`
	OS             string   `json:"os"`
}

type grypeMatch struct {
	Vulnerability struct {
		ID       string `json:"id"`
		Severity string `json:"severity"`
		Fix      struct {
			State    string   `json:"state"`
			Versions []string `json:"versions"`
		} `json:"fix"`
	} `json:"vulnerability"`
	RelatedVulnerabilities []struct {
		ID string `json:"id"`
	} `json:"relatedVulnerabilities"`
	Artifact struct {
		Name      string `json:"name"`
		Version   string `json:"version"`
		Type      string `json:"type"`
		PURL      string `json:"purl"`
		Locations []struct {
			Path string `json:"path"`
		} `json:"locations"`
	} `json:"artifact"`
	AppliedIgnoreRules []map[string]any `json:"appliedIgnoreRules"`
}

// ReadGrypeScan reads one Grype JSON result (grype -o json) of a container
// image. name labels the scan in the assessment, such as its file name. It
// returns an ErrCodeInvalidRequest error for input over
// defaults.ScanResultBytes, input that does not decode, a scan of anything
// but an image, an image without a digest, and a match without an ID or
// package name.
func ReadGrypeScan(name string, r io.Reader) (*Scan, error) {
	return readGrypeScan(name, r, defaults.ScanResultBytes)
}

func readGrypeScan(name string, r io.Reader, limit int64) (*Scan, error) {
	fields := map[string]any{"scan": name}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "read scan result", err, fields)
	}
	if int64(len(data)) > limit {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			fmt.Sprintf("scan result exceeds %d bytes", limit), fields)
	}
	var doc grypeDocument
	if err = json.Unmarshal(data, &doc); err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "decode Grype JSON", err, fields)
	}
	if doc.Source == nil || doc.Source.Type != "image" {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			"scan result is not a Grype scan of a container image", fields)
	}
	var target grypeTarget
	if err = json.Unmarshal(doc.Source.Target, &target); err != nil {
		return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "decode the scanned image", err, fields)
	}
	if target.ManifestDigest == "" && len(target.RepoDigests) == 0 {
		return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
			"scan result names no image digest, so it cannot be matched to a recipe image", fields)
	}
	if target.ManifestDigest != "" {
		if _, derr := digest.Parse(target.ManifestDigest); derr != nil {
			return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "invalid manifest digest in scan result", derr, fields)
		}
	}
	for _, rd := range target.RepoDigests {
		named, rerr := reference.ParseNormalizedNamed(rd)
		if _, digested := named.(reference.Digested); rerr != nil || !digested {
			return nil, errors.NewWithContext(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("invalid repository digest %q in scan result", rd), fields)
		}
	}

	scan := &Scan{
		Name:           name,
		Scanner:        doc.Descriptor.Name,
		ScannerVersion: doc.Descriptor.Version,
		DatabaseBuilt:  firstNonEmpty(doc.Descriptor.DB.Status.Built, doc.Descriptor.DB.Built),
		ScannedAt:      doc.Descriptor.Timestamp,
		Reference:      target.UserInput,
		ManifestDigest: target.ManifestDigest,
		RepoDigests:    slices.Clone(target.RepoDigests),
		Platform:       platformOf(target),
	}
	if scan.Scanner == "" {
		scan.Scanner = "grype"
	}
	for _, set := range []struct {
		matches    []grypeMatch
		suppressed bool
	}{{doc.Matches, false}, {doc.IgnoredMatches, true}} {
		for _, m := range set.matches {
			f, ferr := finding(m, set.suppressed)
			if ferr != nil {
				return nil, errors.WrapWithContext(errors.ErrCodeInvalidRequest, "read scan match", ferr, fields)
			}
			scan.Findings = append(scan.Findings, f)
		}
	}
	slices.SortFunc(scan.Findings, func(a, b Finding) int {
		switch {
		case findingLess(a, b):
			return -1
		case findingLess(b, a):
			return 1
		}
		return 0
	})
	scan.Findings = slices.CompactFunc(scan.Findings, func(a, b Finding) bool {
		return !findingLess(a, b) && !findingLess(b, a)
	})
	for _, f := range scan.Findings {
		if !f.Suppressed {
			if scan.Counts == nil {
				scan.Counts = map[string]int{}
			}
			scan.Counts[f.Severity]++
		}
	}
	return scan, nil
}

func finding(m grypeMatch, suppressed bool) (Finding, error) {
	if m.Vulnerability.ID == "" || m.Artifact.Name == "" {
		return Finding{}, errors.New(errors.ErrCodeInvalidRequest, "match carries no advisory ID or package name")
	}
	f := Finding{
		ID:       m.Vulnerability.ID,
		Severity: m.Vulnerability.Severity,
		Package: Package{
			Name:    m.Artifact.Name,
			Version: m.Artifact.Version,
			Type:    m.Artifact.Type,
			PURL:    m.Artifact.PURL,
		},
		Fix:        Fix{State: m.Vulnerability.Fix.State, Versions: slices.Clone(m.Vulnerability.Fix.Versions)},
		Suppressed: suppressed,
	}
	for _, rel := range m.RelatedVulnerabilities {
		if rel.ID != "" && rel.ID != f.ID && !slices.Contains(f.Aliases, rel.ID) {
			f.Aliases = append(f.Aliases, rel.ID)
		}
	}
	slices.Sort(f.Aliases)
	for _, loc := range m.Artifact.Locations {
		if loc.Path != "" && !slices.Contains(f.Package.Locations, loc.Path) {
			f.Package.Locations = append(f.Package.Locations, loc.Path)
		}
	}
	slices.Sort(f.Package.Locations)
	for _, rule := range m.AppliedIgnoreRules {
		for _, key := range []string{"reason", "vex-status", "vex-justification", "fix-state", "match-type"} {
			if v, ok := rule[key].(string); ok && v != "" {
				f.SuppressionReasons = append(f.SuppressionReasons, key+": "+v)
			}
		}
	}
	if suppressed && len(f.SuppressionReasons) == 0 {
		f.SuppressionReasons = []string{"ignored by the scanner"}
	}
	return f, nil
}

// severityRank orders the severities Grype reports. One it does not list,
// such as Unknown, has no rank.
var severityRank = map[string]int{"Negligible": 1, "Low": 2, "Medium": 3, "High": 4, "Critical": 5}

// ParseSeverity returns the canonical spelling of a minimum severity given in
// any case: negligible, low, medium, high or critical. Empty stays empty, and
// anything else is an ErrCodeInvalidRequest error.
func ParseSeverity(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	for name := range severityRank {
		if strings.EqualFold(name, s) {
			return name, nil
		}
	}
	return "", errors.New(errors.ErrCodeInvalidRequest,
		fmt.Sprintf("unknown severity %q: want negligible, low, medium, high or critical", s))
}

// atLeast reports whether a finding of severity is listed under min. A
// severity without a rank cannot be shown to fall below min, so it is.
func atLeast(severity, min string) bool {
	rank, rated := severityRank[severity]
	return !rated || rank >= severityRank[min]
}

// findingLess orders findings by advisory, then package, then the rest of
// their fields, so two findings neither of which is less are identical.
func findingLess(a, b Finding) bool {
	if c := slices.Compare(findingKey(a), findingKey(b)); c != 0 {
		return c < 0
	}
	return !a.Suppressed && b.Suppressed
}

func findingKey(f Finding) []string {
	join := func(s []string) string { return strings.Join(s, "\x00") }
	return []string{f.ID, f.Package.Name, f.Package.Version, f.Package.Type, f.Package.PURL,
		join(f.Package.Locations), f.Severity, f.Fix.State, join(f.Fix.Versions), join(f.Aliases),
		join(f.SuppressionReasons)}
}

func platformOf(t grypeTarget) string {
	if t.OS == "" || t.Architecture == "" {
		return ""
	}
	p := t.OS + "/" + t.Architecture
	if t.Variant != "" {
		p += "/" + t.Variant
	}
	return p
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
