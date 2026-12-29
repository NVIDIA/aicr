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

package upgrade

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// The ReportUnproven.Source values a cluster read writes.
const (
	unprovenSourceHelm = "helm"
	unprovenSourceArgo = "argocd"
)

// ReportOptions labels a report with the artifacts it was computed from and
// names the deployer whose steps are rendered.
type ReportOptions struct {
	From     string
	To       string
	Deployer string

	// Source is where the `from` table was read when it came from a cluster,
	// and nil for an artifact comparison. NewReport copies it rather than
	// retaining the pointer, so the report keeps the ownership contract the
	// rest of its fields hold.
	Source *ReportSource

	// AtRisk is the advisory scan's answer, and nil for a run that did not
	// scan. NewReport then fills the report's own section with NotScannedOffline
	// rather than leaving it zero, so silence is never publishable as an
	// all-clear. Copied for the reason Source is.
	AtRisk *AtRiskReport

	// CRDOwners is the CRD owner check's answer, and nil for a run that did
	// not scan. NewReport then fills the section as it does AtRisk.
	CRDOwners *CRDOwnersReport

	// Unproven names, per component, the cluster records that left it
	// unversioned. NewReport copies each list onto that component's row.
	Unproven map[string][]ReportUnproven

	// PredecessorUnproven names, per arriving component, the cluster records
	// that left a superseded predecessor unversioned on a replaced row.
	// They did not leave the arriving component unversioned, so they never
	// ride Unproven.
	PredecessorUnproven map[string][]ReportUnproven

	// PassedOverStamped names, per component, stamped records selection
	// passed over for an unstamped chosen install. They can appear on a
	// versioned row: they did not leave the component unversioned, so they
	// never ride Unproven. Predecessor records carried onto a replaced row
	// appear under the arriving component's name.
	PassedOverStamped map[string][]ReportPassedOver

	// ObjectNamesCompared says the object-name axis was assessed, and
	// ObjectNamesSkipped says why it was not.
	//
	// Stated rather than derived from the other being empty, because the zero
	// value has to mean "not compared": Match and every other versions-only
	// caller sets neither, and defaulting those to compared would claim an
	// axis was checked that nothing looked at.
	//
	// They are report-level rather than per-row because an unread axis is one
	// fact about the run, not one fact per component; a row each would bury
	// the rows that did find something. Saying nothing at all is not an
	// option: a source artifact that cannot state its object names is
	// indistinguishable from one whose names held, and reporting the second
	// when the first is true is the failure this axis exists to prevent.
	ObjectNamesCompared bool
	ObjectNamesSkipped  string

	// NotCompared lists the renamed manifests whose two renderings could not
	// be compared. NewReport copies it.
	NotCompared []ReportNotCompared
}

// Report is the presentable form of a match: one row per component whose
// deployment changes, with every step list already narrowed to one deployer.
//
// It is a projection of []ComponentResult rather than an alias for it. A result
// points into the Set and inherits its read-only contract; a report owns
// everything it carries, renders each semver distance as the phrase a reader
// sees, and names its fields for JSON and YAML consumers.
type Report struct {
	From     string `json:"from,omitempty" yaml:"from,omitempty"`
	To       string `json:"to,omitempty" yaml:"to,omitempty"`
	Deployer string `json:"deployer,omitempty" yaml:"deployer,omitempty"`

	// Source names where the `from` table was read when it came from a
	// cluster. Nil for an artifact comparison, which needs no such statement.
	Source *ReportSource `json:"source,omitempty" yaml:"source,omitempty"`

	// ObjectNamesCompared reports whether the object-name axis was assessed at
	// all. False means no row can be read as evidence that object names held:
	// they were never looked at. ObjectNamesSkipped says why.
	ObjectNamesCompared bool   `json:"objectNamesCompared" yaml:"objectNamesCompared"`
	ObjectNamesSkipped  string `json:"objectNamesSkipped,omitempty" yaml:"objectNamesSkipped,omitempty"`

	// NotCompared names the renamed manifests whose two renderings could not
	// be compared. One that its component's row does not report as a change
	// counts as the same manifest, with a warning. From v2.0.0 every one is
	// reported as a change and fails the run. A manifest that one artifact
	// holds no rendering of is not listed.
	NotCompared []ReportNotCompared `json:"notCompared,omitempty" yaml:"notCompared,omitempty"`

	Components []ReportComponent `json:"components" yaml:"components"`
	Summary    ReportSummary     `json:"summary" yaml:"summary"`

	// AtRisk is always present, never omitted. A run that did not scan says
	// so: an absent warning reads as an all-clear, and the resources this
	// section covers are exactly the ones AICR cannot fix if it is wrong.
	//
	// It is not part of Summary and never reaches FailsRun, per ADR-021
	// Decision 3: AICR blocking an upgrade over resources it does not own is a
	// claim it has not earned.
	AtRisk AtRiskReport `json:"atRisk" yaml:"atRisk"`

	// CRDOwners is always present and stays out of Summary and FailsRun, as
	// AtRisk does.
	CRDOwners CRDOwnersReport `json:"crdOwners" yaml:"crdOwners"`
}

// ReportSource accounts for a cluster read: which cluster was read, how much
// of it the two readers examined, and how much of that became a `from` entry.
//
// It restates pkg/inventory's SourceInfo rather than embedding it, for the
// reason Component does: this package must not import pkg/inventory. The
// caller that holds both adapts.
//
// The readers are accounted for in two types that share no field name, and
// their counts must never be summed. The Helm side counts storage records, so
// one release with ten retained revisions contributes ten; the Argo side
// counts Applications, of which a component has one. A single total over the
// two reads fine and means nothing, and separate types are what leave no `+`
// to write by accident.
type ReportSource struct {
	// Kubeconfig is the file the read resolved to and Context the context
	// within it. Either can be empty: an in-cluster run has no file, a merged
	// multi-file KUBECONFIG has no single path, and the cluster read does not
	// yet report the context at all. WriteTable renders the gap rather than
	// dropping the line, so an unknown reads as unknown rather than as a line
	// the renderer skipped.
	Kubeconfig string `json:"kubeconfig,omitempty" yaml:"kubeconfig,omitempty"`
	Context    string `json:"context,omitempty" yaml:"context,omitempty"`

	// Matched is how many components the read resolved to an installed
	// version. It is carried rather than derived from Components, which cannot
	// answer it: a component installed at the target version produces no row
	// at all, so the rows do not distinguish "found, unchanged" from "never
	// found".
	Matched int `json:"matched" yaml:"matched"`

	Helm ReportSourceHelm `json:"helm" yaml:"helm"`
	Argo ReportSourceArgo `json:"argo" yaml:"argo"`
}

// ReportSourceHelm accounts for the Helm storage records a read examined.
type ReportSourceHelm struct {
	// Read reports whether the deployer installs through Helm releases and
	// the read therefore listed them. The counts are zero when it did not.
	Read bool `json:"read" yaml:"read"`

	// Records is every storage object examined, including the ones belonging
	// to no component. It is the denominator the other counts read against.
	Records int `json:"records" yaml:"records"`

	// Unattributed is records carrying no release name.
	Unattributed int `json:"unattributed" yaml:"unattributed"`

	// Unreadable is releases whose records could not be read, plus releases
	// with a well-formed record under each storage driver, whose rows say
	// dual-driver.
	Unreadable int `json:"unreadable" yaml:"unreadable"`

	// Uninstalled is releases excluded because `helm uninstall
	// --keep-history` left the record behind.
	Uninstalled int `json:"uninstalled" yaml:"uninstalled"`

	// StampedUnmatched is records stamped as AICR's that matched no
	// component. Anything above zero means the release-name mapping is broken
	// rather than that the cluster is bare: a release stamped as AICR's is
	// one this package no longer recognizes.
	StampedUnmatched int `json:"stampedUnmatched" yaml:"stampedUnmatched"`
}

// ReportSourceArgo accounts for the Argo CD Applications a read examined.
//
// There is deliberately no StampedUnmatched counterpart, and WriteTable says
// so rather than printing a zero. The generated Application carries no AICR
// stamp — it lives in the wrapper Chart.yaml the Application points at, which
// the reader never opens — so a zero would report a mapping verified against
// something nothing looked for.
type ReportSourceArgo struct {
	// Read reports whether the deployer installs through Argo CD and the read
	// therefore listed its Applications. The counts are zero when it did not.
	Read bool `json:"read" yaml:"read"`

	// Applications is every Application examined, including the ones belonging
	// to no component.
	Applications int `json:"applications" yaml:"applications"`

	Unattributed int `json:"unattributed" yaml:"unattributed"`
	Unreadable   int `json:"unreadable" yaml:"unreadable"`

	// Remote is Applications matching a component that deploy to another
	// cluster, excluded so a remote install is never this cluster's baseline.
	Remote int `json:"remote" yaml:"remote"`

	// Unplaced is Applications matched to a component by a prefixed name that
	// deploy into none of its namespaces.
	Unplaced int `json:"unplaced" yaml:"unplaced"`
}

// ReportUnproven names one cluster record that placed a component without
// establishing its version.
type ReportUnproven struct {
	// Source is "helm" for a Helm release record or "argocd" for an Argo CD
	// Application.
	Source string `json:"source" yaml:"source"`

	Name string `json:"name" yaml:"name"`

	// Namespace is where a Helm record is stored, or an Application's
	// destination. Empty for an unreadable Application that states none.
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`

	// Reason is "unreadable" for a record the read could not decode,
	// "dual-driver" for a Helm release with a well-formed record under each
	// storage driver, whose revisions cannot be compared, or "unplaced" for an
	// Application matched by a prefixed name that deploys into none of the
	// component's namespaces.
	Reason string `json:"reason" yaml:"reason"`
}

// ReportPassedOver names one stamped cluster record selection passed over
// for an unstamped chosen install. It did not place the component and did
// not leave it unversioned: the chosen record supplied the version, so
// these records never appear in ReportComponent.Unproven. Records of a
// superseded predecessor can appear here on the arriving component's
// replaced row, carried over from that predecessor.
type ReportPassedOver struct {
	// Source is "helm" for a Helm release record. Only a Helm record can
	// carry a stamp, so no other source appears here.
	Source string `json:"source" yaml:"source"`

	Name string `json:"name" yaml:"name"`

	// Namespace is where the Helm record is stored.
	Namespace string `json:"namespace,omitempty" yaml:"namespace,omitempty"`
}

// ReportComponent is one row.
type ReportComponent struct {
	Component string     `json:"component" yaml:"component"`
	Change    ChangeKind `json:"change" yaml:"change"`

	// From is the source version, or on a replaced row the departing
	// component's name: two different pieces of software share no version
	// line to compare. Empty on an added row, as To is on a removed one.
	From string `json:"from,omitempty" yaml:"from,omitempty"`
	To   string `json:"to,omitempty" yaml:"to,omitempty"`

	// IdentityChanges are the moves the version columns cannot show: a
	// component that held its version and relocated anyway, or one that moved
	// on both axes in the same hop. Explanation names them in prose too, but a
	// machine consumer reads them here rather than parsing a sentence.
	IdentityChanges []ReportIdentityChange `json:"identityChanges,omitempty" yaml:"identityChanges,omitempty"`

	// Verdict is empty on an added or removed row, which made no transition.
	Verdict Verdict `json:"verdict,omitempty" yaml:"verdict,omitempty"`

	// Notes is the one-line justification the table's last column shows.
	Notes string `json:"notes,omitempty" yaml:"notes,omitempty"`

	// Unproven names the cluster records that left this component
	// unversioned.
	Unproven []ReportUnproven `json:"unproven,omitempty" yaml:"unproven,omitempty"`

	// PredecessorUnproven names, on a replaced row, the cluster records that
	// left the superseded predecessor unversioned. They did not leave this
	// component unversioned, so they are not part of Unproven.
	PredecessorUnproven []ReportUnproven `json:"predecessorUnproven,omitempty" yaml:"predecessorUnproven,omitempty"`

	// PassedOverStamped names stamped records selection passed over for
	// an unstamped chosen install, which can appear on a versioned row.
	// They did not leave this component unversioned, so they are not part
	// of Unproven. Predecessor records carried onto a replaced row appear
	// here too, under the arriving component's name.
	PassedOverStamped []ReportPassedOver `json:"passedOverStamped,omitempty" yaml:"passedOverStamped,omitempty"`

	// Reason is the stable code for why Verdict is what it is, and Explanation
	// the sentence an operator reads. Both are empty exactly when Verdict is.
	Reason      Reason `json:"reason,omitempty" yaml:"reason,omitempty"`
	Explanation string `json:"explanation,omitempty" yaml:"explanation,omitempty"`

	// Jump is the distance between the two versions compared, and Covers the
	// wider distance the matched record's claim reaches over, both as phrases
	// ("1 patch", "11 minors"). Covers is empty when no single record matched
	// or the record names no ceiling.
	Jump   string `json:"jump,omitempty" yaml:"jump,omitempty"`
	Covers string `json:"covers,omitempty" yaml:"covers,omitempty"`

	Breaking  bool `json:"breaking" yaml:"breaking"`
	Downgrade bool `json:"downgrade" yaml:"downgrade"`

	// StoppedAt is the row's ComponentResult.StoppedAt.
	StoppedAt string `json:"stoppedAt,omitempty" yaml:"stoppedAt,omitempty"`

	// Route is the row's ComponentResult.Route.
	Route []ReportRouteStop `json:"route,omitempty" yaml:"route,omitempty"`

	// Summary and Precondition are set on a blocked row only when one record
	// describes the whole jump.
	Summary      string `json:"summary,omitempty" yaml:"summary,omitempty"`
	Precondition string `json:"precondition,omitempty" yaml:"precondition,omitempty"`

	// Steps are the selected deployer's steps only. Empty when no deployer was
	// named, when the verdict needs none, when no single record describes the
	// jump, or when the record's groups do not cover the named deployer.
	Steps []ReportStep `json:"steps,omitempty" yaml:"steps,omitempty"`

	// FailsRun mirrors ComponentResult.FailsRun so a consumer reading only the
	// report reaches the same conclusion the exit code did.
	FailsRun bool `json:"failsRun" yaml:"failsRun"`
}

// ReportIdentityChange is one move on the identity axis, restated with JSON
// names.
//
// Field is one of namespace, type, chart, source, path, manifestFiles or
// preManifestFiles. For the two file sets From and To are the whole sorted sets
// joined by commas.
type ReportIdentityChange struct {
	Field string `json:"field" yaml:"field"`
	From  string `json:"from" yaml:"from"`
	To    string `json:"to" yaml:"to"`
}

// ReportNotCompared is a renamed manifest whose two renderings could not be
// compared. Field is the ReportIdentityChange field that lists it, and From and
// To are its paths in the two artifacts. Reason says why, as a clause that
// follows "because".
type ReportNotCompared struct {
	Component string `json:"component" yaml:"component"`
	Field     string `json:"field" yaml:"field"`
	From      string `json:"from" yaml:"from"`
	To        string `json:"to" yaml:"to"`
	Reason    string `json:"reason" yaml:"reason"`
}

// ReportRouteStop is one upgrade of a route, restated with JSON names.
type ReportRouteStop struct {
	Versions string  `json:"versions" yaml:"versions"`
	Verdict  Verdict `json:"verdict" yaml:"verdict"`
}

// ReportStep is one operator action, restated with JSON names.
type ReportStep struct {
	ID          string `json:"id" yaml:"id"`
	Description string `json:"description" yaml:"description"`
	Reason      string `json:"reason,omitempty" yaml:"reason,omitempty"`
}

// ReportSummary is the aggregate a pipeline reads instead of the rows.
type ReportSummary struct {
	// Components counts the rows, which is the number of components whose
	// deployment changes rather than the size of either table.
	Components int `json:"components" yaml:"components"`
	// Failing counts the rows whose verdict stops a strict run.
	Failing int `json:"failing" yaml:"failing"`
}

// FailsRun reports whether the report stops a strict run: a row that does, or
// a cluster read whose name mapping is shown broken.
//
// The second has no row to carry it. A record AICR stamped that matched no
// component is one this build no longer recognizes as its own, and the
// component it belongs to has dropped out of the `from` table, where it reads
// as newly installed and fails nothing. Left to the count alone, a broken
// mapping exits zero.
func (r *Report) FailsRun() bool {
	if r == nil {
		return false
	}

	return r.Summary.Failing > 0 || r.UnmatchedStamps() > 0
}

// UnmatchedStamps is the AICR-stamped records a cluster read matched to no
// component, zero for an artifact comparison.
func (r *Report) UnmatchedStamps() int {
	if r == nil || r.Source == nil {
		return 0
	}

	return r.Source.Helm.StampedUnmatched
}

// RequiresDeployer reports whether rendering these results would print steps,
// and therefore whether a deployer must be named.
//
// A blocked row counts only when one record describes the whole jump: the
// blocked results computed from several records, or from none that names the
// operator's starting point, deliberately render no steps, so demanding a
// deployer for one would reject a report over a flag nothing would consume.
//
// ADR-021 Decision 5 would infer the deployer from a `--to` bundle. A bundle
// does carry it, in bundle-info.yaml's build.deployer, but the check never
// reads that file, so every caller supplies it instead. Rendering every
// deployer's path is the failure deployer-scoping exists to prevent.
func RequiresDeployer(results []ComponentResult) bool {
	for _, r := range results {
		if r.Verdict == VerdictManual {
			return true
		}
		// A replacement carries its guidance on Replaces rather than
		// Transition, and checkReplaces admits a blocked one with required
		// step groups, so keying on Transition alone would let a blocked
		// replacement through with no deployer and then render nothing.
		if r.Verdict == VerdictBlocked && (r.Transition != nil || r.Replaces != nil) {
			return true
		}
	}
	return false
}

// NewReport projects match results into a report.
//
// It is pure and copies everything it reads, so the returned Report can outlive
// the Set the results point into.
func NewReport(results []ComponentResult, opts ReportOptions) *Report {
	rep := &Report{
		From:                opts.From,
		To:                  opts.To,
		Deployer:            opts.Deployer,
		ObjectNamesCompared: opts.ObjectNamesCompared,
		ObjectNamesSkipped:  opts.ObjectNamesSkipped,
		NotCompared:         slices.Clone(opts.NotCompared),
		Components:          make([]ReportComponent, 0, len(results)),
	}
	if opts.Source != nil {
		source := *opts.Source
		rep.Source = &source
	}
	rep.AtRisk = AtRiskReport{Reason: NotScannedOffline}
	if opts.AtRisk != nil {
		rep.AtRisk = opts.AtRisk.clone()
	}
	rep.CRDOwners = CRDOwnersReport{Reason: NotScannedOffline}
	if opts.CRDOwners != nil {
		rep.CRDOwners = opts.CRDOwners.clone()
	}
	for _, r := range results {
		rep.Components = append(rep.Components, reportComponent(
			r, opts.Deployer, opts.Unproven[r.Component], opts.PredecessorUnproven[r.Component], opts.PassedOverStamped[r.Component]))
	}
	rep.Summary.Components = len(rep.Components)
	for _, c := range rep.Components {
		if c.FailsRun {
			rep.Summary.Failing++
		}
	}
	return rep
}

func reportComponent(r ComponentResult, deployer string, unproven, predecessorUnproven []ReportUnproven, passedOver []ReportPassedOver) ReportComponent {
	c := ReportComponent{
		Component:           r.Component,
		Change:              r.Change,
		From:                r.From,
		To:                  r.To,
		IdentityChanges:     reportIdentityChanges(r.IdentityChanges),
		Verdict:             r.Verdict,
		Jump:                spanPhrase(r.Jump),
		Covers:              spanPhrase(r.Span),
		Breaking:            r.Breaking,
		Downgrade:           r.Downgrade,
		StoppedAt:           r.StoppedAt,
		Route:               reportRoute(r.Route),
		Reason:              r.Reason,
		Explanation:         r.Explanation,
		FailsRun:            r.FailsRun(),
		Unproven:            slices.Clone(unproven),
		PredecessorUnproven: slices.Clone(predecessorUnproven),
		PassedOverStamped:   slices.Clone(passedOver),
	}
	if r.Change == ChangeReplaced {
		c.From = r.ReplacedComponent
	}
	switch {
	case r.Replaces != nil:
		c.Summary = r.Replaces.Summary
		c.Steps = reportSteps(stepsFor(r.Replaces.StepsByDeployer, deployer))
	case r.Transition != nil:
		c.Summary = r.Transition.Summary
		c.Precondition = r.Transition.Precondition
		c.Steps = reportSteps(stepsFor(r.Transition.StepsByDeployer, deployer))
	}
	c.Notes = notesCell(r, c)
	if len(c.Unproven) > 0 {
		c.Notes = appendNote(c.Notes, unprovenPhrase(c.Unproven))
	}
	if len(c.PredecessorUnproven) > 0 {
		c.Notes = appendNote(c.Notes, unprovenPhrase(c.PredecessorUnproven))
	}
	if len(c.PassedOverStamped) > 0 {
		c.Notes = appendNote(c.Notes, passedOverPhrase(c.PassedOverStamped))
	}
	return c
}

func appendNote(notes, addition string) string {
	return strings.TrimPrefix(notes+", "+addition, ", ")
}

// unprovenPhrase renders a row's unproven records for its notes cell.
func unprovenPhrase(records []ReportUnproven) string {
	parts := make([]string, len(records))
	for i, u := range records {
		noun, preposition := "record", "in"
		switch u.Source {
		case unprovenSourceHelm:
			noun = "release"
		case unprovenSourceArgo:
			noun, preposition = "application", "deploying to"
		}
		words := []string{noun, u.Name}
		if u.Reason != "" {
			words = append([]string{u.Reason}, words...)
		}
		if u.Namespace != "" {
			words = append(words, preposition, u.Namespace)
		}
		parts[i] = strings.Join(words, " ")
	}
	return strings.Join(parts, ", ")
}

// passedOverPhrase renders a row's passed-over stamped records for its
// notes cell, in the unproven notes format with the reason
// stamped-passed-over.
func passedOverPhrase(records []ReportPassedOver) string {
	unproven := make([]ReportUnproven, len(records))
	for i, record := range records {
		unproven[i] = ReportUnproven{
			Source:    record.Source,
			Name:      record.Name,
			Namespace: record.Namespace,
			Reason:    "stamped-passed-over",
		}
	}
	return unprovenPhrase(unproven)
}

// StepsFor returns the steps the transition records for deployer: the group
// naming it, else the remainder group. Nil when no group covers it, which
// Set.Validate rules out for a manual or blocked transition.
func (t *Transition) StepsFor(deployer string) []Step {
	return stepsFor(t.StepsByDeployer, deployer)
}

// stepsFor selects the group covering deployer: the one naming it, else the
// remainder group that omits deployers entirely. It mirrors checkStepGroups'
// partition, including that `deployers: []` is not the remainder: an explicit
// empty list claims nothing.
//
// An unnamed deployer selects nothing. There is no neutral group to fall back
// on: a remainder group is still one deployer's instructions, and handing it to
// a caller who named none is the guess the ADR forbids.
func stepsFor(groups []StepGroup, deployer string) []Step {
	if deployer == "" {
		return nil
	}
	var remainder []Step
	for _, g := range groups {
		if g.Deployers == nil {
			remainder = g.Steps
			continue
		}
		for _, d := range g.Deployers {
			if d == deployer {
				return g.Steps
			}
		}
	}
	return remainder
}

func reportIdentityChanges(changes []IdentityChange) []ReportIdentityChange {
	if len(changes) == 0 {
		return nil
	}
	out := make([]ReportIdentityChange, len(changes))
	for i, c := range changes {
		out[i] = ReportIdentityChange{Field: c.Field, From: c.From, To: c.To}
	}
	return out
}

func reportRoute(route []RouteStop) []ReportRouteStop {
	if len(route) == 0 {
		return nil
	}
	out := make([]ReportRouteStop, len(route))
	for i, s := range route {
		out[i] = ReportRouteStop(s)
	}
	return out
}

func reportSteps(steps []Step) []ReportStep {
	if len(steps) == 0 {
		return nil
	}
	out := make([]ReportStep, len(steps))
	for i, s := range steps {
		// The two shapes differ only in their tags, so the conversion is
		// exact. A field added to Step stops compiling here, which is the
		// point: whether it belongs in the report is a decision, not a
		// default.
		out[i] = ReportStep(s)
	}
	return out
}

// notesCell returns the table's notes column for r: what changed, what the
// verdict rests on, and how far the verdict's claim reaches when that is wider
// than the jump.
func notesCell(r ComponentResult, c ReportComponent) string {
	switch r.Change {
	case ChangeAdded:
		return "new component, nothing to do"
	case ChangeRemoved:
		return "stays installed; AICR does not uninstall it"
	case ChangeReplaced:
		parts := []string{"replaces " + r.ReplacedComponent}
		if r.Verdict == VerdictBlocked {
			// The version rows signal a block with "stops at <range>", which a
			// replacement has no boundary to fill in, so it would otherwise
			// read as an ordinary migration.
			parts = append(parts, "not in one step")
		}
		if len(c.Steps) > 0 {
			parts = append(parts, plural(len(c.Steps), "step", "steps"))
		}
		return strings.Join(parts, ", ")
	case ChangeIdentity:
		// The FROM and TO columns carry the move on this row, so the version
		// they displaced is stated here. No coverage gap is named alongside
		// it: none can be closed, because the record vocabulary describes
		// version boundaries and this row crossed none.
		version := r.From
		if version == "" {
			version = "version"
		}
		return version + " unchanged, no record covers " + identityNoun(c.IdentityChanges)
	case ChangeVersion:
		// Composed below: a version change is the only kind whose notes
		// depend on the verdict.
	}

	var parts []string
	switch {
	case r.Downgrade:
		parts = append(parts, "downgrade")
	case c.Jump != "":
		parts = append(parts, c.Jump)
	}
	switch r.Verdict {
	case VerdictSafe:
		if r.Transition != nil && r.Transition.VerifiedBy != "" {
			parts = append(parts, "verified")
		}
	case VerdictManual:
		parts = append(parts, plural(len(c.Steps), "step", "steps"))
	case VerdictBlocked:
		if r.Reason == ReasonBeyondRecordCeiling && sourcePastStop(r) {
			parts = append(parts, "assessed only to "+r.StoppedAt)
		} else {
			parts = append(parts, "stops at "+r.StoppedAt)
		}
		if len(c.Steps) > 0 {
			parts = append(parts, plural(len(c.Steps), "step", "steps"))
		}
	case VerdictUnknown:
		// The three gaps behind unknown get three cells because they close
		// differently: somebody authoring the first record, widening one that
		// exists, or nothing at all.
		switch {
		case r.Downgrade:
			parts = append(parts, "unassessable")
		case r.Reason == ReasonIdentityChanged:
			// Nothing is named here because the relocation appended below is
			// the whole gap: the version hop may well be recorded, and "no
			// record" would send the reader to author one that cannot exist.
		case r.Reason == ReasonNoBoundaryCrossed:
			parts = append(parts, "record exists, no boundary here")
		default:
			parts = append(parts, "no record")
		}
		if r.Breaking && !r.Downgrade {
			// Descriptive: it sizes the gap for a reader deciding how hard to
			// look, having stopped deciding the exit code. Suppressed on a
			// downgrade, where "unassessable" is the whole story.
			parts = append(parts, "breaking boundary")
		}
	case VerdictUnversioned:
		parts = append(parts, "versions are not comparable")
	}
	// Covers is the matched record's claim, so it is withheld where a
	// relocation withdrew that record's verdict: "unknown across 1 minor"
	// would put the withdrawn verdict back into the sentence.
	if c.Covers != "" && r.Span != r.Jump && r.Reason != ReasonIdentityChanged {
		parts = append(parts, fmt.Sprintf("%s across %s", r.Verdict, c.Covers))
	}
	// Last, so the fragments about the version axis stay together: this one is
	// about the other axis entirely.
	if len(c.IdentityChanges) > 0 {
		parts = append(parts, movedFieldsPhrase(c.IdentityChanges))
	}
	return strings.Join(parts, ", ")
}

// sourcePastStop reports whether r's source sits at or past the ceiling of
// r.StoppedAt, so that range is behind the cluster and no place to stop.
func sourcePastStop(r ComponentResult) bool {
	src, err := semver.NewVersion(r.From)
	if err != nil {
		return false
	}
	b, err := parseRange(r.StoppedAt)
	if err != nil || b.upper.unbounded {
		return false
	}
	return atOrPastCeiling(b.upper, src)
}

// movedFieldsPhrase states the identity moves the way the FROM and TO columns
// state a version move, so a row carrying both axes reads the same on each.
func movedFieldsPhrase(changes []ReportIdentityChange) string {
	parts := make([]string, len(changes))
	for i, c := range changes {
		parts[i] = fmt.Sprintf("%s %s -> %s", c.Field, identityValue(c.Field, c.From), identityValue(c.Field, c.To))
	}
	return strings.Join(parts, ", ")
}

// identityValue renders one side of an identity move for the table and the
// notes. An object name that appeared or disappeared, or a manifest set that
// emptied, has an empty side, and printing nothing there leaves a dangling
// "fullnameOverride=" on the row where that is the whole finding. A set reads
// "(none)" rather than "(unset)": listing no manifests is a statement.
func identityValue(field, v string) string {
	if v != "" {
		return v
	}
	if field == fieldManifestFiles || field == fieldPreManifestFiles {
		return "(none)"
	}
	return "(unset)"
}

// identityNoun names the kind of move a row carries, so the notes do not call
// a rename a relocation or either one a chart swap. The remedies differ, and
// the notes cell is the only thing many readers see.
func identityNoun(changes []ReportIdentityChange) string {
	var relocated, renamed, other bool
	for _, c := range changes {
		switch {
		case c.Field == fieldNamespace:
			relocated = true
		case isObjectNameField(c.Field):
			renamed = true
		default:
			other = true
		}
	}
	switch {
	case relocated && !renamed && !other:
		return "a relocation"
	case renamed && !relocated && !other:
		return "a rename"
	default:
		return "a change of identity"
	}
}

// spanPhrase names a semver distance at the one level it is measured on.
func spanPhrase(s Span) string {
	switch {
	case s.Majors > 0:
		return plural(s.Majors, "major", "majors")
	case s.Minors > 0:
		return plural(s.Minors, "minor", "minors")
	case s.Patches > 0:
		return plural(s.Patches, "patch", "patches")
	}
	return ""
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
