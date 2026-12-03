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

// Lane statuses. The vocabulary is deliberately small: a reader scanning the
// committed table decides "is this lane healthy, broken, or not reporting?"
// and nothing else belongs in that column.
const (
	// StatusPass — the most recent completed run in the window succeeded.
	StatusPass = "pass"
	// StatusFail — the most recent completed run in the window failed.
	StatusFail = "fail"
	// StatusNoRun — the lane is enrolled in the nightly batch but produced no
	// completed run in the window. This is the status the dashboard exists
	// for: a broken lane is at least red in the Actions tab, while a lane that
	// stopped dispatching is silent everywhere (#4137, azure-h100 went
	// unreported from 2026-11-22).
	StatusNoRun = "no-run"
	// StatusInProgress — runs exist in the window but none has completed.
	StatusInProgress = "in-progress"
	// StatusOptedOut — the reservation carries an explicit empty
	// nightly-intents (bring-up mode, manual dispatch only). Not a failure,
	// and deliberately not hidden: an opt-out that outlives its bring-up is
	// itself worth seeing.
	StatusOptedOut = "opted-out"
)

// Failure signal classification. It answers "is this a product bug or CI
// noise?" without opening the run.
//
// This is an INDEPENDENT Go implementation, not a port: the aicr-uat-report
// skill classifies the same failures in Python from its own step table, and
// the two tables are maintained separately. The constraint in #4159
// asked for shared logic; nothing here shares it, so the step tables can
// drift. TestStepPrefixesMatchRealWorkflowSteps anchors this side to the
// per-cloud workflows, which is what keeps the drift from being silent.
const (
	SignalProduct   = "product"
	SignalInfra     = "infra"
	SignalAmbiguous = "ambiguous"
)

// GitHub run and job conclusions this report reasons about.
//
// ConclusionCancelled is deliberately NOT a silent conclusion. A job that
// exceeds its `timeout-minutes` reaches it, and the nightly batch scores such
// a cell as failed; only a cancel that landed before any job started is a
// supersede. See runIsResult.
const (
	ConclusionSuccess        = "success"
	ConclusionFailure        = "failure"
	ConclusionTimedOut       = "timed_out"
	ConclusionStartupFailure = "startup_failure"
	ConclusionCancelled      = "cancelled"
)

// Service is the managed-Kubernetes product name for a reservation's cloud,
// which is how the team refers to a lane in release discussions. "kind" is the
// self-hosted nvkind runner lane, not a cloud.
var Service = map[string]string{
	"aws":   "EKS",
	"gcp":   "GKE",
	"azure": "AKS",
	"kind":  "Kind",
}

// Report is the machine-readable dashboard, written next to the Markdown so
// later consumers (release tooling, the UAT report skill) read a schema rather
// than scraping a table.
type Report struct {
	GeneratedAt string `json:"generatedAt,omitempty"`
	Repo        string `json:"repo"`
	WindowDays  int    `json:"windowDays"`
	Commit      string `json:"commit,omitempty"`
	RunURL      string `json:"runUrl,omitempty"`

	Summary  Summary  `json:"summary"`
	Excluded Excluded `json:"excluded"`
	Lanes    []Lane   `json:"lanes"`
}

// Excluded counts the runs that matched a lane's title but did not qualify to
// establish its health. They are reported rather than dropped silently: a
// sudden jump in either number means the run population changed shape, and a
// reader deserves to know the table was built from fewer runs than the window
// contained.
type Excluded struct {
	// OffBranch ran from a ref other than main. The "@ main" title token is
	// the aicr_version input, not the source ref.
	OffBranch int `json:"offBranch"`
	// OffEvent was not a workflow_dispatch. A `pull_request` run from a
	// fork whose branch is called main reports headBranch "main", so the
	// branch check alone lets an approved fork PR write a lane's status and
	// put its step names into the digest and the pinned issue.
	OffEvent int `json:"offEvent"`
	// Stale fell outside the --days window. Non-zero means the caller passed
	// a wider run list than the window it asked for; the report trims rather
	// than letting an out-of-window success keep a silent lane green.
	Stale int `json:"stale"`
	// NonNightly was not a nightly-batch cell — a daytime provision-and-hold
	// or teardown, or a manual dispatch. A teardown succeeds routinely
	// without running prep or validate, so counting one would mask a lane
	// that stopped running its CUJ.
	NonNightly int `json:"nonNightly"`
}

// Summary counts lanes by status, so the Slack digest and the "is anything
// wrong" question are answerable without walking Lanes.
type Summary struct {
	Total      int `json:"total"`
	Pass       int `json:"pass"`
	Fail       int `json:"fail"`
	NoRun      int `json:"noRun"`
	InProgress int `json:"inProgress"`
	OptedOut   int `json:"optedOut"`
}

// Lane is one row of the dashboard: one reservation x intent on main.
type Lane struct {
	// ID is "<reservation>/<intent>", or the bare reservation name for an
	// opted-out row (which has no intent). It is the key lane-notes.yaml
	// matches on.
	ID          string `json:"id"`
	Reservation string `json:"reservation"`
	Cloud       string `json:"cloud"`
	Service     string `json:"service"`
	Accelerator string `json:"accelerator"`
	Intent      string `json:"intent,omitempty"`

	Status string `json:"status"`
	// Detail explains the status: the failing validators or step for a
	// failure, the opt-out reason, or why a lane has no run.
	Detail string `json:"detail,omitempty"`
	// Signal classifies a failure as product or infra. Empty unless Status is
	// StatusFail.
	Signal string `json:"signal,omitempty"`
	// Note is the human annotation from infra/uat/lane-notes.yaml.
	Note string `json:"note,omitempty"`

	LastRun *RunRef `json:"lastRun,omitempty"`
	// Passed and Completed count every completed run for this lane in the
	// window, not just the latest, so a lane that flaps is distinguishable
	// from one that is steadily green.
	Passed    int `json:"passed"`
	Completed int `json:"completed"`
}

// RunRef points at the run a lane's status came from.
type RunRef struct {
	ID         string `json:"id"`
	URL        string `json:"url"`
	CreatedAt  string `json:"createdAt"`
	Conclusion string `json:"conclusion"`
}
