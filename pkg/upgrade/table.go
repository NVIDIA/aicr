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
	"io"
	"strings"
	"text/tabwriter"
	"unicode"

	"aicr.run/pkg/errors"
)

// reportWrapWidth is the column the detail blocks wrap prose at, indent
// included, leaving an 80-column terminal a margin rather than exactly filling
// it.
const reportWrapWidth = 78

// sourceLine is the label-and-value shape of the cluster-source block, padded
// wide enough for its longest label ("kubeconfig").
const sourceLine = "  %-10s  %s\n"

// zeroMatchAdvice is what the banner says when the read matched nothing. It
// names the causes rather than only the finding: "nothing was found" on its
// own has no next action, and the action differs entirely by cause.
const zeroMatchAdvice = "Nothing was compared, and every row below therefore reads \"added\". A cluster with " +
	"none of these components installed reads this way, and so do the two likelier causes: this is not the " +
	"cluster you meant, or these components were installed by a deployer other than the one this check was " +
	"given, whose releases it does not look for."

// atRiskIntro states what the section is and what it is not, above whatever
// the scan found. It is printed on every outcome including "not scanned",
// because that outcome is the one a reader is most likely to mistake for an
// all-clear.
const atRiskIntro = "Objects of the kinds the crossed transition records name that carry neither Helm nor " +
	"Argo CD ownership. AICR does not manage them and cannot restore them; removing a CRD takes its objects " +
	"with it. Advisory only: this never changes the exit code."

// sourceNotRead is a reader line for a source the deployer does not write.
const sourceNotRead = "not read: this deployer installs nothing there"

// atRiskNothingDeclared is the vacuous scan. Distinct from a clean one, which
// examined objects and found them owned.
const atRiskNothingDeclared = "No crossed transition record names a resource kind, so nothing was examined."

// atRiskClean is a scan that read objects and found every one of them owned.
const atRiskClean = "Nothing at risk: every object examined carries a Helm or Argo CD ownership marker."

// atRiskKindLine is the label-and-value shape of the per-kind accounting,
// padded to the width of its longest label ("not installed").
const atRiskKindLine = "  %-13s  %s\n"

// errWriter retains the first write error so a renderer checks once rather than
// after every line. Writes after an error are no-ops.
type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) printf(format string, args ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintf(ew.w, format, args...)
}

func (ew *errWriter) println(s string) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintln(ew.w, s)
}

// WriteTable writes the report as a human-readable table followed by the detail
// block each row that needs operator attention owns.
//
// A nil report is a malformed call rather than an empty check, and returns
// ErrCodeInvalidRequest: reporting "no component changes" for a programming
// error would read as an all-clear.
func WriteTable(w io.Writer, r *Report) error {
	if w == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "upgrade report table writer is required (got nil)")
	}
	if r == nil {
		return errors.New(errors.ErrCodeInvalidRequest, "upgrade report is required (got nil)")
	}

	ew := &errWriter{w: w}
	ew.println("UPGRADE CHECK")
	if r.From != "" {
		ew.printf("  from      %s\n", escapeControlChars(r.From))
	}
	if r.To != "" {
		ew.printf("  to        %s\n", escapeControlChars(r.To))
	}
	if r.Deployer != "" {
		ew.printf("  deployer  %s\n", escapeControlChars(r.Deployer))
	}
	ew.println("")

	if r.Source != nil {
		writeSource(ew, r.Source)
	}

	// Above the rows rather than below them, and before the no-changes early
	// return, because "NO COMPONENT CHANGES" is exactly where a reader would
	// otherwise conclude that object names held.
	if r.ObjectNamesSkipped != "" {
		writeParagraph(ew, "  ", "Object names were not compared: "+r.ObjectNamesSkipped)
		ew.println("")
	}
	if len(r.NotCompared) > 0 {
		writeParagraph(ew, "  ", "Renamed manifests whose renderings were not compared. One that no row "+
			"below reports as changed counts as unchanged, and fails this check from v2.0.0. Fix the reason "+
			"given, or rebuild the bundle it names, a deployed one only with the release that built it. "+
			"Then re-run this check:")
		for _, n := range r.NotCompared {
			writeParagraph(ew, "    ", fmt.Sprintf("%s %s, %s against %s, because %s.",
				n.Component, n.Field, n.From, n.To, n.Reason))
		}
		ew.println("")
	}

	if len(r.Components) == 0 {
		ew.println("NO COMPONENT CHANGES")
		ew.println("")
		if err := writeAtRisk(w, ew, &r.AtRisk); err != nil {
			return err
		}
		if err := writeCRDOwners(w, ew, &r.CRDOwners); err != nil {
			return err
		}
		return wrapTableErr(ew.err)
	}

	if err := writeRows(w, r.Components); err != nil {
		return err
	}

	for i := range r.Components {
		if err := writeDetail(ew, &r.Components[i], r.Deployer); err != nil {
			return err
		}
	}

	ew.println("")
	if err := writeAtRisk(w, ew, &r.AtRisk); err != nil {
		return err
	}
	if err := writeCRDOwners(w, ew, &r.CRDOwners); err != nil {
		return err
	}

	needs := "need"
	if r.Summary.Failing == 1 {
		needs = "needs"
	}
	ew.printf("%s, %d %s attention\n",
		plural(r.Summary.Components, "component change", "component changes"), r.Summary.Failing, needs)
	return wrapTableErr(ew.err)
}

func writeRows(w io.Writer, rows []ReportComponent) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("COMPONENT\tFROM\tTO\tVERDICT\tNOTES")
	ew.println("---------\t----\t--\t-------\t-----")
	for _, c := range rows {
		from, to := rowCells(c)
		// Component and Notes go through escapeControlChars too. Every field
		// in this row is artifact-derived, and one unescaped cell is enough to
		// forge a row.
		ew.printf("%s\t%s\t%s\t%s\t%s\n",
			escapeControlChars(c.Component), from, to, tableCell(string(c.Verdict)), escapeControlChars(c.Notes))
	}
	if ew.err != nil {
		return wrapTableErr(ew.err)
	}
	return wrapTableErr(tw.Flush())
}

// rowCells renders the FROM and TO columns, which name whatever axis the row
// moved on.
//
// An identity row held its version, so printing that version in both columns
// is the one rendering that reads as nothing having happened, on the row where
// something did. The columns carry the fields that moved instead, as
// field=value so a reader is never left guessing what a bare namespace is.
// That substitution is the same one a replaced row makes when its FROM holds a
// component name: these two columns describe the move, not the version line.
// The displaced version moves into NOTES.
func rowCells(c ReportComponent) (from, to string) {
	if c.Change != ChangeIdentity || len(c.IdentityChanges) == 0 {
		return tableCell(c.From), tableCell(c.To)
	}
	fromFields := make([]string, len(c.IdentityChanges))
	toFields := make([]string, len(c.IdentityChanges))
	for i, ch := range c.IdentityChanges {
		fromFields[i] = ch.Field + "=" + identityValue(ch.Field, ch.From)
		toFields[i] = ch.Field + "=" + identityValue(ch.Field, ch.To)
	}
	return tableCell(strings.Join(fromFields, ", ")), tableCell(strings.Join(toFields, ", "))
}

// writeSource states which cluster the `from` table was read from, above the
// rows rather than below them.
//
// A cluster read that recognizes nothing is reported rather than failed, and
// every row under a zero match then reads "added". This block is the only
// thing that separates an empty cluster from a kubeconfig pointed at the wrong
// context, so it has to be read before the rows and not after: a reader who
// reaches a footnote under a long table has already drawn a conclusion from
// it.
//
// The per-reader lines come before the banner, because they are the evidence
// the banner's diagnosis rests on: records were read and none of them matched.
func writeSource(ew *errWriter, s *ReportSource) {
	ew.println("READ FROM CLUSTER")
	// Rendered even when empty. Neither is always knowable — an in-cluster run
	// has no kubeconfig file — and a dropped line reads as nothing to say
	// rather than as not known.
	ew.printf(sourceLine, "kubeconfig", tableCell(s.Kubeconfig))
	ew.printf(sourceLine, "context", tableCell(s.Context))
	ew.printf(sourceLine, "matched", plural(s.Matched, "component", "components"))
	// A reader the deployer does not use says so, rather than printing zeros
	// that read as a cluster with nothing in it.
	helm := sourceNotRead
	if s.Helm.Read {
		helm = strings.Join([]string{
			plural(s.Helm.Records, "storage record", "storage records"),
			fmt.Sprintf("%d unattributed", s.Helm.Unattributed),
			fmt.Sprintf("%d unreadable", s.Helm.Unreadable),
			fmt.Sprintf("%d uninstalled", s.Helm.Uninstalled),
			fmt.Sprintf("%d stamped but unmatched", s.Helm.StampedUnmatched),
		}, ", ")
	}
	ew.printf(sourceLine, "helm", helm)
	// The Argo line ends by saying the stamp check does not apply rather than
	// reporting it as zero: see ReportSourceArgo.
	argo := sourceNotRead
	if s.Argo.Read {
		argo = strings.Join([]string{
			plural(s.Argo.Applications, "application", "applications"),
			fmt.Sprintf("%d unattributed", s.Argo.Unattributed),
			fmt.Sprintf("%d unreadable", s.Argo.Unreadable),
			fmt.Sprintf("%d remote", s.Argo.Remote),
			fmt.Sprintf("%d unplaced", s.Argo.Unplaced),
			"no stamp to check",
		}, ", ")
	}
	ew.printf(sourceLine, "argo", argo)

	if s.Matched == 0 {
		ew.println("")
		ew.println("  NOTHING INSTALLED WAS RECOGNIZED")
		writeParagraph(ew, "  ", zeroMatchAdvice)
	}
	ew.println("")
}

// writeAtRisk renders the advisory scan, below the rows it is scoped to.
//
// Unlike every other section it is rendered on every run, including the ones
// with nothing to say. An absent warning reads as an all-clear, and the
// objects this covers are exactly the ones AICR cannot put back if it is
// wrong, so "not scanned" has to be printed rather than skipped.
func writeAtRisk(w io.Writer, ew *errWriter, a *AtRiskReport) error {
	ew.println("AT RISK (advisory)")
	writeParagraph(ew, "  ", atRiskIntro)
	ew.println("")

	if !a.Scanned {
		writeParagraph(ew, "  ", "not scanned: "+a.Reason)
		ew.println("")

		return nil
	}
	if len(a.Kinds) == 0 {
		writeParagraph(ew, "  ", atRiskNothingDeclared)
		ew.println("")

		return nil
	}

	for _, kind := range a.Kinds {
		label, detail := "examined", plural(kind.Examined, "object", "objects")
		if !kind.Present {
			// Said rather than shown as a zero: "0 objects" on an uninstalled
			// CRD reads as a kind that was checked and found empty, which is
			// the one conclusion the scan did not reach.
			label, detail = "not installed", "the cluster does not serve this kind"
		}
		ew.printf(atRiskKindLine, label, fmt.Sprintf("%s%s: %s",
			escapeControlChars(atRiskKindName(kind.Group, kind.Kind)), atRiskOwners(kind.Components), detail))
	}
	ew.println("")

	if len(a.Findings) == 0 {
		writeParagraph(ew, "  ", atRiskClean)
		ew.println("")

		return nil
	}

	if err := writeAtRiskRows(w, a.Findings); err != nil {
		return err
	}
	ew.println("")
	writeParagraph(ew, "  ", fmt.Sprintf(
		"%s at risk. Confirm each is expected to survive this upgrade, or back it up, before applying.",
		plural(len(a.Findings), "object", "objects")))
	ew.println("")

	return nil
}

// writeAtRiskRows is the findings table. It is written through its own
// tabwriter rather than the rows', whose column widths are set by component
// names and versions that share no scale with a namespaced object's identity.
func writeAtRiskRows(w io.Writer, findings []AtRiskFinding) error {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	ew := &errWriter{w: tw}
	ew.println("  COMPONENT\tKIND\tNAMESPACE\tNAME")
	ew.println("  ---------\t----\t---------\t----")
	for _, f := range findings {
		// Every cell is cluster- or artifact-derived, and escaped for the same
		// reason: a crafted object name is as able to forge a row as a crafted
		// component name.
		ew.printf("  %s\t%s\t%s\t%s\n", tableCell(strings.Join(f.Components, ", ")),
			escapeControlChars(atRiskKindName(f.Group, f.Kind)), tableCell(f.Namespace), escapeControlChars(f.Name))
	}
	if ew.err != nil {
		return wrapTableErr(ew.err)
	}

	return wrapTableErr(tw.Flush())
}

// atRiskOwners is the parenthetical naming whose upgrade reaches a kind, or
// empty when the matcher attributed it to nobody. A kind line is the only
// place an uninstalled kind is named at all, since it produces no finding row,
// so the attribution has to appear here too and not only in the table.
func atRiskOwners(components []string) string {
	if len(components) == 0 {
		return ""
	}

	return " (" + escapeControlChars(strings.Join(components, ", ")) + ")"
}

// atRiskKindName is Kind.group, the form an operator writes into kubectl. The
// core group has no suffix to write.
func atRiskKindName(group, kind string) string {
	if group == "" {
		return kind
	}

	return kind + "." + group
}

// writeDetail renders the block below the table for a row the operator has to
// act on. A safe row can require a check before the upgrade but has no steps.
func writeDetail(ew *errWriter, c *ReportComponent, deployer string) error {
	safeCheck := c.Verdict == VerdictSafe && c.Precondition != ""
	if !safeCheck && c.Verdict != VerdictManual && c.Verdict != VerdictBlocked {
		return nil
	}
	ew.println("")
	ew.printf("%s  (%s)\n", heading(c), c.Verdict)
	if c.Summary != "" {
		writeParagraph(ew, "  ", c.Summary)
	}
	if c.Explanation != "" {
		// The NOTES column stays terse, so the sentence naming the versions
		// and the action lives here rather than in the row.
		if c.Summary != "" {
			ew.println("")
		}
		writeParagraph(ew, "  ", c.Explanation)
	}
	if len(c.IdentityChanges) > 0 {
		// A row reaches this block on its version verdict, and the steps below
		// were authored for that boundary alone. Without this line an operator
		// works through them and ships the relocation unannounced.
		if c.Summary != "" || c.Explanation != "" {
			ew.println("")
		}
		writeParagraph(ew, "  ", "This hop also carries "+identityNoun(c.IdentityChanges)+": "+
			movedFieldsPhrase(c.IdentityChanges)+". No record assesses it, and the "+
			"steps below neither perform it nor account for it.")
	}

	if c.Verdict == VerdictBlocked && c.Reason != ReasonRecorded {
		// Deliberately no steps: no single record describes the whole jump,
		// and an intermediate record's work never runs on one straight past it.
		// A blocked row whose own record covers the move falls through, because
		// those steps are that author saying how to make it safely.
		return wrapTableErr(ew.err)
	}

	if c.Precondition != "" {
		ew.println("")
		ew.println("  PRECONDITION")
		writeParagraph(ew, "    ", c.Precondition)
	}
	if safeCheck {
		return wrapTableErr(ew.err)
	}

	ew.println("")
	ew.printf("  STEPS (deployer: %s)\n", escapeControlChars(deployer))
	if len(c.Steps) == 0 {
		writeParagraph(ew, "    ", fmt.Sprintf(
			"This record declares no steps for deployer %q. Its verdict says operator action is "+
				"required, so treat the absence as an authoring gap rather than as nothing to do.", deployer))
		return wrapTableErr(ew.err)
	}
	for i, s := range c.Steps {
		ew.printf("    %d. %s\n", i+1, escapeControlChars(s.ID))
		writeParagraph(ew, "       ", s.Description)
		if s.Reason != "" {
			writeParagraph(ew, "       ", "Why: "+s.Reason)
		}
	}
	return wrapTableErr(ew.err)
}

// heading names what the row is about, which differs by change kind: a
// replacement joins two components rather than two versions of one.
func heading(c *ReportComponent) string {
	if c.Change == ChangeReplaced {
		return fmt.Sprintf("%s replaces %s", escapeControlChars(c.Component), escapeControlChars(c.From))
	}
	return fmt.Sprintf("%s %s -> %s", escapeControlChars(c.Component), escapeControlChars(c.From), escapeControlChars(c.To))
}

// writeParagraph emits record prose at a fixed indent, wrapped to a width a
// standard terminal shows without folding.
func writeParagraph(ew *errWriter, indent, text string) {
	// Every caller passes record prose: summary, precondition, explanation, a
	// step description or its reason. Escaping at this one point covers them all.
	for _, line := range wrapText(escapeControlChars(text), reportWrapWidth-len(indent)) {
		ew.println(indent + line)
	}
}

// wrapText greedily re-flows text to width columns.
//
// Whitespace is normalized rather than preserved: record prose is folded YAML,
// so its line breaks are an artifact of how the author wrapped the source file
// and carry no meaning here. A word longer than width is left whole, because a
// URL or a semver range split across lines is worse than a long line.
func wrapText(text string, width int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	if width <= 0 {
		return []string{strings.Join(words, " ")}
	}
	var lines []string
	line := words[0]
	for _, w := range words[1:] {
		if len(line)+1+len(w) > width {
			lines = append(lines, line)
			line = w
			continue
		}
		line += " " + w
	}
	return append(lines, line)
}

// escapeControlChars returns s with each control character written as \n, \r,
// \t or \xNN, so artifact-derived text cannot forge or recolor a table row.
func escapeControlChars(s string) string {
	// Component names, versions and paths come from artifacts the operator
	// may not have written. JSON output needs no such step, since
	// encoding/json already escapes these bytes.
	if strings.IndexFunc(s, unicode.IsControl) < 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
func tableCell(s string) string {
	if s == "" {
		return "-"
	}
	return escapeControlChars(s)
}

func wrapTableErr(err error) error {
	if err == nil {
		return nil
	}
	return errors.Wrap(errors.ErrCodeInternal, "failed to write upgrade report table output", err)
}
