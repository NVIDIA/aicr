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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"aicr.run/pkg/errors"
)

// Run is one uat-run.yaml run as `gh run list --json` reports it. The tool
// performs no network I/O of its own: the workflow holds the credentials and
// feeds this in, matching uat-broker and drift-report.
type Run struct {
	DatabaseID   int64  `json:"databaseId"`
	DisplayTitle string `json:"displayTitle"`
	Conclusion   string `json:"conclusion"`
	Status       string `json:"status"`
	CreatedAt    string `json:"createdAt"`
	URL          string `json:"url"`
	// HeadBranch is the ref the run was dispatched against. It is NOT implied
	// by the title: the "@ main" token is the aicr_version input, so a run
	// dispatched from a feature branch to install main's artifacts is titled
	// "@ main" while its code came from elsewhere. Branch provenance has to be
	// checked separately.
	HeadBranch string `json:"headBranch"`
	// Event is the trigger that started the run. The nightly batch dispatches
	// every cell with workflow_dispatch, so anything else reaching this report
	// is an impostor — and HeadBranch does not catch one: a pull_request run
	// from a fork whose default branch is called main reports
	// headBranch "main" too.
	Event string `json:"event"`
}

// Detail is the per-run job breakdown the workflow collects for a failing run
// (`gh run view --json jobs`, plus the check-run annotations of each failed
// job). Absent details degrade to a bare "see run" detail rather than failing
// the report: a run whose jobs cannot be read is still a failing lane.
type Detail struct {
	Jobs        []Job                   `json:"jobs"`
	Annotations map[string][]Annotation `json:"annotations"`

	// collected records that this detail was actually read from a file,
	// which is NOT the same as it being empty. The collection step is
	// best-effort and warns when the jobs API refuses a run, so an empty
	// Detail means either "no jobs" or "never fetched" — and for a canceled
	// run those two have opposite meanings. Only LoadDetail sets it.
	collected bool
}

// Collected reports whether the workflow captured this run's jobs. A caller
// that must distinguish "no job started" from "nobody looked" has to ask.
func (d *Detail) Collected() bool {
	return d != nil && d.collected
}

// Job is one job of a run, with every step so the install/readiness split can
// be detected from the step list.
type Job struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	DatabaseID int64  `json:"databaseId"`
	Steps      []Step `json:"steps"`
	// StartedAt is empty for a job that never began. It is what separates a
	// cancel that superseded a queued run from a cancel that killed a run
	// already doing work — uat-superseded-notice.yaml draws the same line.
	StartedAt string `json:"startedAt"`
}

// AnyJobStarted reports whether any job of this run began executing.
func (d *Detail) AnyJobStarted() bool {
	if d == nil {
		return false
	}
	for _, j := range d.Jobs {
		if j.StartedAt != "" {
			return true
		}
	}
	return false
}

// Step is one step of a job.
type Step struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
}

// Annotation is a check-run annotation; the readiness gate emits one naming
// the validators that never converged.
type Annotation struct {
	Title   string `json:"title"`
	Message string `json:"message"`
}

// titlePattern matches the uat-run.yaml run-name,
// "UAT <reservation> <intent>[ [deployer]] @ <version|main>[ #dispatch-key]".
//
// The optional bracketed deployer appears when the dispatch is not helmfile
// (for example "UAT aws-h100 training [argocd] @ main").
//
// The pre-2026-07-21 title had no intent word and needed the dispatch-key cell
// index to recover it. That path is deliberately absent here: this report runs
// daily over a window of days, so it can never see a run that old. The
// aicr-uat-report skill keeps the legacy parser for its longer manual windows.
var titlePattern = regexp.MustCompile(
	`^UAT (\S+) (training|inference)(?: \[([^\]]+)\])? @ (\S+?)(?: #(\S+))?$`)

// nightlyCellKey matches a dispatch key whose final segment is a numeric cell
// index — the shape the nightly batch emits
// (`<run-id>-<attempt>-<reservation>-<cell>`). The daytime scheduler uses the
// same prefix but ends in `up` or `down`, which is what separates a
// provision-and-hold or a teardown from a real CUJ run.
var nightlyCellKey = regexp.MustCompile(`-[0-9]+$`)

// retryCellIndex is the tail of the nightly batch's one retry of a failed main
// cell (`<run-id>-<attempt>-<reservation>-retry-<cell>`, #4552). isRetryKey
// matches it only right after the run's own reservation, so a reservation
// whose name ends in "-retry" is not read as a retry. A retry key still ends
// in the cell index, so nightlyCellKey matches it too.
var retryCellIndex = regexp.MustCompile(`^-retry-[0-9]+$`)

func isRetryKey(key, reservation string) bool {
	i := strings.LastIndex(key, "-"+reservation+"-retry-")
	return i >= 0 && retryCellIndex.MatchString(key[i+len(reservation)+1:])
}

// ParsedTitle is what a run-name encodes.
type ParsedTitle struct {
	Reservation string
	Intent      string
	Deployer    string
	Version     string
	DispatchKey string
	// NightlyCell reports whether the nightly batch dispatched this run.
	//
	// This is the load-bearing distinction. The run-name does NOT carry the
	// lifecycle, so a daytime teardown is titled identically to a nightly CUJ
	// run — and a teardown succeeds routinely, every working day, without
	// running prep or validate. Counting one as a result would let a daily
	// teardown paint a lane green forever after nightly dispatch stopped,
	// which is the precise failure this dashboard exists to catch.
	NightlyCell bool
	// Retry reports whether the run is the nightly batch's retry of a main
	// cell whose first run failed.
	Retry bool
}

// ParseTitle reads a uat-run.yaml run-name. ok is false for any other title,
// which the caller counts and reports rather than discarding silently — an
// unparsed title means the run-name format moved and the dashboard has gone
// blind.
func ParseTitle(title string) (ParsedTitle, bool) {
	m := titlePattern.FindStringSubmatch(title)
	if m == nil {
		return ParsedTitle{}, false
	}
	return ParsedTitle{
		Reservation: m[1],
		Intent:      m[2],
		Deployer:    m[3],
		Version:     m[4],
		DispatchKey: m[5],
		NightlyCell: m[5] != "" && nightlyCellKey.MatchString(m[5]),
		Retry:       isRetryKey(m[5], m[1]),
	}, true
}

// LoadRuns reads the `gh run list --json ...` array the workflow captured.
func LoadRuns(path string) ([]Run, error) {
	data, err := readBounded(path, maxRunsBytes)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeNotFound, "read runs file", err)
	}
	var runs []Run
	if err := json.Unmarshal(data, &runs); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest, "parse runs file", err)
	}
	return runs, nil
}

// LoadDetail reads the per-run detail file the workflow wrote for a failing
// run.
//
// A missing file yields an EMPTY detail, not an error and not a nil: the
// collection step is best-effort (a run whose jobs the API would not serve is
// skipped there), and its absence must cost the Detail column its specifics
// and nothing else. The lane has already been established as failing.
func LoadDetail(dir string, runID int64) (*Detail, error) {
	if dir == "" {
		return &Detail{}, nil
	}
	path := filepath.Join(dir, fmt.Sprintf("%d.json", runID))
	data, err := readBounded(path, maxDetailBytes)
	if err != nil {
		if os.IsNotExist(err) {
			return &Detail{}, nil //nolint:nilerr // absence is expected; see doc comment
		}
		return nil, errors.Wrap(errors.ErrCodeInternal, "read run detail "+path, err)
	}
	var d Detail
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, errors.Wrap(errors.ErrCodeInvalidRequest,
			"parse run detail "+path, err)
	}
	d.collected = true
	return &d, nil
}

// Step-name prefixes of the per-cloud workflows. A job carrying a readiness
// step uses the post-#2630 split layout, where the install step is apply-only;
// a job without one predates the split and its install step covered both
// halves, so a failure there cannot be attributed from the name alone.
const (
	installStep   = "UAT - install"
	readinessStep = "UAT - readiness"

	// readinessAnnotationTitle heads the annotation whose message lists the
	// validators that never converged.
	readinessAnnotationTitle = "UAT readiness gate failed"

	// maxDetailLen caps the Detail field. It is a one-line summary sharing a
	// Markdown table row with five other columns, and the readiness gate's
	// message in particular runs long enough to push the run link off the
	// screen. The validator names lead the message, so the truncation keeps
	// the part that identifies the owner; the full text is one click away in
	// the run itself.
	maxDetailLen = 120

	// wordBoundarySlack is how far truncate may back up to avoid cutting
	// mid-word. Beyond this the elision would discard more than it saves, so
	// the hard cut stands.
	wordBoundarySlack = 18
)

// productStepPrefixes mark a failure inside the CUJ itself — the product
// under test. These are the step names the per-cloud pipelines own; anything
// not listed here stays ambiguous by design.
//
// Every entry is a REAL step name from uat-{aws,gcp,azure,kind}.yaml.
// TestStepPrefixesMatchRealWorkflowSteps holds this list to those files, so a
// renamed step fails the suite instead of silently degrading the page to
// "ambiguous".
var productStepPrefixes = []string{
	"UAT - prep",
	"UAT - validate",
	"UAT - train",
	"UAT - serve",
	"UAT - verify",
}

// infraStepPrefixes mark a failure in bring-up, image build or teardown
// rather than in the product under test. Same reality constraint as above:
// the earlier "Buildx" and "Teardown" entries matched no step that exists,
// so the commonest pure-infra failure rendered as "ambiguous".
// "Build and push" is deliberately ABSENT. It matches "Build and push
// validator images" and "Build and push snapshot-agent image", which compile
// the main source under test — a product break there would render "(infra)"
// and be triaged as a runner flake, the exact misdirection this column is
// meant to prevent. Those steps fall through to ambiguous.
var infraStepPrefixes = []string{
	"Bringup Infra",
	"Set up Docker Buildx",
	"Destroy Cluster",
	"Delete LoadBalancer Services",
	"Re-authenticate to",
}

// Classify reduces a failing run's detail to a one-line cause and a product /
// infra / ambiguous signal. A nil or empty detail yields no cause, which the
// caller renders as a bare conclusion.
//
// It fails toward ambiguous rather than toward either verdict: a wrong
// "infra" hides a real regression, and a wrong "product" sends someone
// chasing a runner flake. Only the step names the per-cloud workflows own are
// claimed either way.
func Classify(d *Detail) (detail, signal string) {
	if d == nil || len(d.Jobs) == 0 {
		return "", SignalAmbiguous
	}
	var causes []string
	signal = ""
	for _, job := range d.Jobs {
		if job.Conclusion != ConclusionFailure {
			continue
		}
		hasReadiness := false
		for _, s := range job.Steps {
			if strings.HasPrefix(s.Name, readinessStep) {
				hasReadiness = true
				break
			}
		}
		for _, s := range job.Steps {
			if s.Conclusion != ConclusionFailure {
				continue
			}
			cause, sig := classifyStep(s.Name, hasReadiness, job, d)
			if cause == "" {
				continue
			}
			causes = append(causes, cause)
			signal = strongerSignal(signal, sig)
		}
	}
	if len(causes) == 0 {
		return "", SignalAmbiguous
	}
	if signal == "" {
		signal = SignalAmbiguous
	}
	return truncate(strings.Join(dedupe(causes), "; "), maxDetailLen), signal
}

// truncate shortens s to at most n characters, marking that it did so.
//
// It counts runes, not bytes, so a multi-byte character cannot be cut in half
// into invalid UTF-8, and it backs up to the last word boundary when one is
// close enough. Cutting mid-word ("10 atte…") reads as a rendering bug rather
// than as a deliberate elision; falling back to the hard cut keeps the
// guarantee when a single token is longer than the slack allows.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	cut := string(r[:n-1])
	if i := strings.LastIndexAny(cut, " \t"); i > 0 && len([]rune(cut))-len([]rune(cut[:i])) <= wordBoundarySlack {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " \t,;:-") + "…"
}

func classifyStep(name string, hasReadiness bool, job Job, d *Detail) (string, string) {
	switch {
	case strings.HasPrefix(name, readinessStep):
		if msg := readinessValidators(job, d); msg != "" {
			return "readiness gate: " + msg, SignalProduct
		}
		return "readiness gate did not converge", SignalProduct
	case strings.HasPrefix(name, installStep):
		if hasReadiness {
			return "install (apply) failed", SignalAmbiguous
		}
		// Pre-#2630: the step ran apply AND the readiness gate, so the name
		// alone cannot say which half failed. readiness-gate.log in the debug
		// bundle can; that is the skill's job, not this report's.
		return "install (legacy apply+readiness)", SignalAmbiguous
	}
	for _, p := range productStepPrefixes {
		if strings.HasPrefix(name, p) {
			return strings.ToLower(strings.TrimPrefix(name, "UAT - ")) + " failed", SignalProduct
		}
	}
	for _, p := range infraStepPrefixes {
		if strings.HasPrefix(name, p) {
			return strings.ToLower(p) + " failed", SignalInfra
		}
	}
	return name + " failed", SignalAmbiguous
}

// readinessValidators returns the comma-separated failing-validator list the
// readiness gate annotated, or "" when the annotation is absent.
func readinessValidators(job Job, d *Detail) string {
	for _, a := range d.Annotations[fmt.Sprintf("%d", job.DatabaseID)] {
		if a.Title == readinessAnnotationTitle {
			return strings.TrimSpace(firstLine(a.Message))
		}
	}
	return ""
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// strongerSignal keeps the most actionable classification when one run fails
// several steps: a product signal anywhere outranks infra, because the infra
// failure may well be the product failure's consequence (a teardown that
// fails after the validate step already did).
func strongerSignal(a, b string) string {
	rank := map[string]int{"": 0, SignalInfra: 1, SignalAmbiguous: 2, SignalProduct: 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
