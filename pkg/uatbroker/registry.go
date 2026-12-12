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

package uatbroker

import (
	"bytes"
	stderrors "errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"aicr.run/pkg/errors"
	"gopkg.in/yaml.v3"
)

// maxRegistryBytes bounds the registry file read so an attacker-influenced
// path cannot OOM the process; the registry is a small hand-edited file.
const maxRegistryBytes int64 = 1 << 20 // 1 MiB

// slugPattern constrains a reservation slug to 2-4 lowercase-alphanumeric
// characters starting with a letter (ADR-017). The slug is the discovery key
// embedded in the daytime cluster name (aicr-uat-day-<slug>-<slot>-<run_id>),
// so it must be a safe cluster-name segment and short enough to keep the name
// inside GKE's 40-char cap.
var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9]{1,3}$`)

// namePattern constrains a reservation name to lowercase alphanumerics and
// internal hyphens, starting with a letter and ending with an alphanumeric.
// Beyond being the lease key, the name is interpolated verbatim into the
// daytime guard/teardown `grep -E` scans as the legacy discovery prefix
// (aicr-uat-day-<name>-) during the ADR-017 migration; a name carrying an ERE
// metacharacter ((, ), |, +, ?, .) would make that pattern invalid, and the
// scans' `|| true` would then read the grep error as "no match" — silently
// letting the guard provision into a held reservation or daytime-down skip a
// teardown. Validating the charset here closes that at the single data source,
// mirroring slugPattern. (It also keeps the name a valid cluster-name segment.)
var namePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// ParseRegistry parses and validates a reservations.yaml document. Decoding
// is strict (KnownFields): a mistyped key like `nightly-intnts:` must fail
// the parse rather than silently leave the real field on its default and
// fail open (e.g. re-enrolling an opted-out row in the nightly batch). It
// also rejects the retired nightly-intent-min-versions key, whose floors now
// live in tests/uat/compat.yaml.
func ParseRegistry(data []byte) (*Registry, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var reg Registry
	if err := dec.Decode(&reg); err != nil {
		if stderrors.Is(err, io.EOF) {
			// Empty document: report the canonical "no reservations"
			// validation error instead of a cryptic EOF.
			return nil, reg.Validate()
		}
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse reservation registry", err)
	}
	if err := reg.Validate(); err != nil {
		return nil, err
	}
	return &reg, nil
}

// LoadRegistryFile reads, size-bounds, parses, and validates the
// reservation registry at path.
func LoadRegistryFile(path string) (*Registry, error) {
	data, err := readFileBounded(path, "reservation registry", maxRegistryBytes)
	if err != nil {
		return nil, err
	}
	return ParseRegistry(data)
}

// readFileBounded reads at most limit bytes of the operator-supplied file at
// path, failing rather than truncating when the file is larger.
func readFileBounded(path, what string, limit int64) ([]byte, error) {
	f, err := os.Open(path) //nolint:gosec // operator-supplied path (CLI flag), size-bounded below
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "open "+what+" "+path, err)
	}
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "read "+what+" "+path, err)
	}
	if int64(len(data)) > limit {
		return nil, errors.New(errors.ErrCodeInvalidRequest, what+" "+path+" exceeds size limit")
	}
	return data, nil
}

// Validate enforces registry invariants: at least one row; every row has the
// required fields (reservation-id is optional — quota-backed rows have none);
// cloud is recognized; gpu-count is positive; names are unique (the name is the
// lease key, so a duplicate would make the lease ambiguous) and match the
// cluster-name/ERE-safe charset (the name becomes the legacy daytime discovery
// prefix in a `grep -E` scan, ADR-017); and slugs are non-empty, unique, and
// match the ADR-017 charset (the slug is the daytime cluster's cross-run
// discovery key, so a duplicate would collide two reservations' guard/teardown
// scans).
func (r *Registry) Validate() error {
	if len(r.Reservations) == 0 {
		return errors.New(errors.ErrCodeInvalidRequest, "reservation registry has no reservations")
	}
	seen := make(map[string]bool, len(r.Reservations))
	// seenSlug tracks which reservation already claimed each slug. The slug is
	// the daytime cluster name's discovery key, so a duplicate would make the
	// guard/teardown prefix scan ambiguous across reservations (ADR-017).
	seenSlug := make(map[string]string, len(r.Reservations))
	// daytimeCloud tracks which reservation already claimed each cloud's daytime
	// slot. At most one reservation per cloud may opt into the daytime rotation
	// (see below).
	daytimeCloud := make(map[string]string, len(r.Reservations))
	for i := range r.Reservations {
		res := &r.Reservations[i]
		if strings.TrimSpace(res.Name) == "" {
			return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf("reservation[%d] has an empty name", i))
		}
		// The name is interpolated into the daytime guard/teardown `grep -E`
		// scans as the legacy discovery prefix (ADR-017 migration), so reject any
		// name carrying an ERE metacharacter — otherwise a malformed pattern's
		// error is swallowed by the scans' `|| true` and read as "no match",
		// silently letting the guard provision into a held reservation. Fail
		// closed at the data source (see namePattern).
		if !namePattern.MatchString(res.Name) {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("reservation %s has an invalid name (want ^[a-z]([a-z0-9-]*[a-z0-9])?$: lowercase alnum + internal hyphens)", res.Name))
		}
		if seen[res.Name] {
			return errors.New(errors.ErrCodeInvalidRequest, "duplicate reservation name "+res.Name)
		}
		seen[res.Name] = true
		// slug is the daytime cluster name's cross-run discovery key (ADR-017):
		// required, registry-unique, and constrained to a short cluster-name-safe
		// charset so the derived name stays inside GKE's 40-char cap. Fail closed
		// on an empty, malformed, or duplicate slug — a collision would let two
		// reservations' guard/teardown scans match each other's daytime cluster.
		if strings.TrimSpace(res.Slug) == "" {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("reservation %s has an empty slug", res.Name))
		}
		if !slugPattern.MatchString(res.Slug) {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("reservation %s has an invalid slug %q (want 2-4 chars matching ^[a-z][a-z0-9]{1,3}$)",
					res.Name, res.Slug))
		}
		if prev, ok := seenSlug[res.Slug]; ok {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("duplicate reservation slug %q (%s and %s)", res.Slug, prev, res.Name))
		}
		seenSlug[res.Slug] = res.Name
		if !validClouds[res.Cloud] {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("reservation %s has unknown cloud %q (want %s, %s, %s, or %s)",
					res.Name, res.Cloud, CloudAWS, CloudGCP, CloudAzure, CloudKind))
		}
		// reservation-id is intentionally NOT required: quota-backed rows
		// (Azure subscription quota) have no capacity-reservation identifier.
		for _, f := range []struct{ key, val string }{
			{"accelerator", res.Accelerator},
			{"cluster-config-path", res.ClusterConfigPath},
			{"test-config-dir", res.TestConfigDir},
		} {
			if strings.TrimSpace(f.val) == "" {
				return errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("reservation %s has an empty %s", res.Name, f.key))
			}
		}
		if res.GPUCount <= 0 {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("reservation %s has a non-positive gpu-count (%d)", res.Name, res.GPUCount))
		}
		// nightly-intents is optional (empty defaults to [training]), but every
		// listed value must be a recognized intent — a typo would otherwise
		// dispatch a nonexistent per-intent config in the nightly batch — and
		// must be unique, since a duplicate would double-run the same cell. There
		// is no one-per-cloud limit (unlike daytime-intent): every reservation
		// runs the nightly batch, and each may run any subset of the intents.
		seenIntent := make(map[string]bool, len(res.NightlyIntents))
		for _, intent := range res.NightlyIntents {
			if !validIntents[intent] {
				return errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("reservation %s has unknown nightly-intent %q (want %s or %s)",
						res.Name, intent, IntentTraining, IntentInference))
			}
			if seenIntent[intent] {
				return errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("reservation %s lists duplicate nightly-intent %q", res.Name, intent))
			}
			seenIntent[intent] = true
		}
		// daytime-intent is optional (empty = not in the daytime rotation), but
		// when set it must be a recognized intent — a typo would otherwise
		// silently drop the reservation from the daytime rotation or dispatch a
		// nonexistent per-intent config.
		if res.DaytimeIntent != "" && !validIntents[res.DaytimeIntent] {
			return errors.New(errors.ErrCodeInvalidRequest,
				fmt.Sprintf("reservation %s has unknown daytime-intent %q (want %s or %s, or empty to opt out)",
					res.Name, res.DaytimeIntent, IntentTraining, IntentInference))
		}
		// At most one daytime reservation per cloud: a single reservation cannot
		// host both a held daytime cluster and the nightly batch at once, so two
		// daytime reservations on one cloud would contend. Enforced here (not just
		// in a test on the committed file) so every caller of ParseRegistry /
		// LoadRegistryFile — future tooling, alternate registries — upholds the
		// invariant the lease/scheduler relies on.
		if res.DaytimeIntent != "" {
			if prev, ok := daytimeCloud[res.Cloud]; ok {
				return errors.New(errors.ErrCodeInvalidRequest,
					fmt.Sprintf("cloud %s has more than one daytime-intent reservation (%s and %s); at most one is allowed",
						res.Cloud, prev, res.Name))
			}
			daytimeCloud[res.Cloud] = res.Name
		}
	}
	return nil
}

// CheckSkipDelete returns an error unless a uat-run.yaml dispatch with
// lifecycle may skip its teardown on r: always when skipDelete is false, on
// the kind lane, and with LifecycleDaytimeUp or LifecycleDaytimeDown. Any
// other lifecycle on a cloud reservation is refused (#3670).
func (r *Reservation) CheckSkipDelete(lifecycle string, skipDelete bool) error {
	if !skipDelete || r.Cloud == CloudKind {
		return nil
	}
	switch lifecycle {
	case LifecycleDaytimeUp, LifecycleDaytimeDown:
		return nil
	}
	return errors.New(errors.ErrCodeInvalidRequest, fmt.Sprintf(
		"skip_delete=true is refused for lifecycle=%s on reservation %s (cloud %s): the run would release "+
			"its lease with the cluster still up, and the UAT janitor treats a per-run aicr-uat-<run_id> "+
			"cluster as an orphan once its run is 2 hours old (#3670). For a debugging hold, dispatch: "+
			"gh workflow run uat-run.yaml -f reservation=%s -f intent=<intent> -f lifecycle=daytime-up, "+
			"with this run's intent; lifecycle=daytime-down, "+
			"or the 02:00 UTC evening teardown, removes that held cluster. Where nightly runs reuse a "+
			"standing cluster (azure-h100), debug on that cluster instead: see Debugging holds in "+
			"docs/contributor/uat.md",
		lifecycle, r.Name, r.Cloud, r.Name))
}

// DaytimeAssignments returns the daytime human-access rotation (#1281, DC8):
// one entry per reservation that opts in via a non-empty daytime-intent, in
// registry (document) order. Reservations with an empty daytime-intent are
// omitted.
func (r *Registry) DaytimeAssignments() []DaytimeAssignment {
	out := make([]DaytimeAssignment, 0, len(r.Reservations))
	for i := range r.Reservations {
		if r.Reservations[i].DaytimeIntent == "" {
			continue
		}
		out = append(out, DaytimeAssignment{
			Reservation: r.Reservations[i].Name,
			Intent:      r.Reservations[i].DaytimeIntent,
		})
	}
	return out
}

// DaytimeTeardownAssignments returns the evening daytime-down set: one entry
// per non-kind reservation, in registry (document) order, with its
// daytime-intent, or IntentTraining when it has none. daytime-up can be
// dispatched against any reservation, so a teardown of only the
// DaytimeAssignments rotation would leave such a cluster held.
func (r *Registry) DaytimeTeardownAssignments() []DaytimeAssignment {
	out := make([]DaytimeAssignment, 0, len(r.Reservations))
	for i := range r.Reservations {
		res := &r.Reservations[i]
		if res.Cloud == CloudKind {
			continue
		}
		intent := res.DaytimeIntent
		if intent == "" {
			intent = IntentTraining
		}
		out = append(out, DaytimeAssignment{Reservation: res.Name, Intent: intent})
	}
	return out
}

// Lookup returns the reservation row with the given name, or an
// ErrCodeNotFound error when no row matches.
func (r *Registry) Lookup(name string) (*Reservation, error) {
	for i := range r.Reservations {
		if r.Reservations[i].Name == name {
			// Return a copy so callers cannot mutate the registry's internal
			// slice (and bypass Validate) through the returned pointer.
			res := r.Reservations[i]
			return &res, nil
		}
	}
	return nil, errors.New(errors.ErrCodeNotFound, "reservation "+name+" not found in registry")
}

// Names returns the reservation names in registry (document) order.
func (r *Registry) Names() []string {
	names := make([]string, 0, len(r.Reservations))
	for i := range r.Reservations {
		names = append(names, r.Reservations[i].Name)
	}
	return names
}
