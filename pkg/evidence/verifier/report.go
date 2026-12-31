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

package verifier

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"aicr.run/pkg/errors"
	"aicr.run/pkg/evidence/attestation"
	"aicr.run/pkg/fingerprint"
	"aicr.run/pkg/internal/termtext"
)

// RenderMarkdown produces the PR-comment-shaped summary. Signed
// predicate fields (fingerprint, phase counts, BOM info) are surfaced
// directly — when the signature step passed, the predicate body is
// cryptographically anchored to the Fulcio cert claims shown on the
// Signer line. Text that can come from the bundle is rendered inert, through
// escapeMD, escapeDetail or codeSpan, and never starts a line, where it could open a block
// such as a code fence.
func RenderMarkdown(r *VerifyResult) string {
	if r == nil {
		return "## Evidence verification — (no result)\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Evidence verification")
	if r.RecipeName != "" {
		fmt.Fprintf(&b, " — %s", escapeMD(r.RecipeName))
	}
	b.WriteString("\n\n")

	writeHeader(&b, r)
	writeTrust(&b, r.Trust)
	writeFingerprint(&b, r.Predicate)
	writePhases(&b, r)
	writeBOM(&b, r.Predicate)
	writeRedaction(&b, r.Predicate)
	writeSteps(&b, r)
	writeStepDetails(&b, r, StepFailed, "Failed check details")
	writeStepDetails(&b, r, StepInformational, "Check warnings")
	writeStrictResults(&b, r)
	writeVerdict(&b, r)
	return b.String()
}

// writeStepDetails enumerates the sub-rows of the steps with the given status
// under heading, so the maintainer sees exactly which files / dimensions /
// constraints they name. Markdown tables can't render nested lists; this
// section follows the steps table and breaks the rows out as bullets.
func writeStepDetails(b *strings.Builder, r *VerifyResult, status StepStatus, heading string) {
	written := false
	for _, s := range r.Steps {
		if s.Status != status || len(s.SubRows) == 0 {
			continue
		}
		if !written {
			fmt.Fprintf(b, "### %s\n", heading)
			written = true
		}
		fmt.Fprintf(b, "- **%s**\n", s.Name)
		for _, row := range s.SubRows {
			fmt.Fprintf(b, "  - %s — %s\n", codeSpan(row.Key), escapeMD(row.Value))
		}
	}
	if written {
		b.WriteString("\n")
	}
}

// writeStrictResults lists the strict findings and says whether they counted
// toward the verdict. It is omitted when there is nothing to list and strict
// results was not requested. A recount that judged the results leaves an
// outcome or a finding, so with neither, nothing was judged and an empty list
// does not mean the results pass.
func writeStrictResults(b *strings.Builder, r *VerifyResult) {
	if !r.StrictResults && len(r.StrictFindings) == 0 {
		return
	}
	b.WriteString("### Strict results\n")
	if len(r.StrictFindings) == 0 && r.Outcome == nil {
		if recountRan(r) {
			b.WriteString("Not evaluated: the results recount did not complete.\n\n")
		} else {
			b.WriteString("Not evaluated: the results recount did not run.\n\n")
		}
		return
	}
	if r.StrictResults {
		b.WriteString("Applied (`--strict-results`): a finding fails an otherwise passing verdict.\n")
	} else {
		b.WriteString("Not applied: these findings do not change the verdict. Pass `--strict-results` to fail on them.\n")
	}
	if len(r.StrictFindings) == 0 {
		b.WriteString("No findings.\n")
	}
	for _, f := range r.StrictFindings {
		fmt.Fprintf(b, "- %s\n", escapeMD(f))
	}
	b.WriteString("\n")
}

func writeHeader(b *strings.Builder, r *VerifyResult) {
	switch {
	case r.Signer != nil && r.Signer.Identity != "":
		fmt.Fprintf(b, "**Signer:** %s", escapeMD(r.Signer.Identity))
		if r.Signer.Issuer != "" {
			fmt.Fprintf(b, " (issuer %s)", escapeMD(r.Signer.Issuer))
		}
		if r.Signer.RekorLogIndex != nil {
			fmt.Fprintf(b, "  •  **Rekor:** index %d", *r.Signer.RekorLogIndex)
		}
		b.WriteString("\n")
	case signatureStepStatus(r) == StepFailed:
		// A signed bundle whose signature didn't verify is meaningfully
		// different from a bundle that carries no signature at all —
		// don't claim "unsigned" when verification actually failed.
		b.WriteString("**Signer:** _signature verification failed (see Verification steps)_\n")
	default:
		b.WriteString("**Signer:** _unsigned bundle_\n")
	}
	if r.Predicate != nil {
		fmt.Fprintf(b, "**AICR:** %s  •  **Schema:** %s",
			escapeMD(r.Predicate.AICRVersion), escapeMD(r.Predicate.SchemaVersion))
	}
	if r.BundleDigest != "" {
		fmt.Fprintf(b, "  •  **Bundle digest:** %s", escapeMD(r.BundleDigest))
	}
	b.WriteString("\n\n")
}

func writeTrust(b *strings.Builder, t *TrustResult) {
	if t == nil {
		return
	}
	b.WriteString("### Trust\n")
	source := escapeMD(t.Source)
	if t.Policy != "" {
		source += " (" + escapeMD(t.Policy) + ")"
	}
	fmt.Fprintf(b, "- Source: %s\n", source)
	for _, line := range []KV{{"Catalog", t.Catalog}, {"Signer", t.Signer}, {"Class", t.Class}} {
		if line.Value != "" {
			fmt.Fprintf(b, "- %s: %s\n", line.Key, escapeMD(line.Value))
		}
	}
	for _, w := range t.Warnings {
		fmt.Fprintf(b, "- Warning: %s\n", escapeMD(w))
	}
	b.WriteString("\n")
}

// recountRan reports whether the results-recount step was recorded as run.
func recountRan(r *VerifyResult) bool {
	return slices.ContainsFunc(r.Steps, func(s StepResult) bool {
		return s.Step == stepRecount && s.Status != StepSkipped
	})
}

// signatureStepStatus returns the recorded status of the signature
// step, or "" if no signature step was recorded.
func signatureStepStatus(r *VerifyResult) StepStatus {
	for _, s := range r.Steps {
		if s.Step == stepSignature {
			return s.Status
		}
	}
	return ""
}

func writeFingerprint(b *strings.Builder, p *attestation.Predicate) {
	if p == nil || len(p.CriteriaMatch.PerDimension) == 0 {
		return
	}
	verdict := fingerprintVerdict(p.CriteriaMatch)
	fmt.Fprintf(b, "### Cluster fingerprint\n%s\n\n| Dimension | Outcome |\n|---|---|\n", escapeMD(verdict))
	for _, d := range p.CriteriaMatch.PerDimension {
		req := d.RecipeRequires
		got := d.FingerprintProvides
		if req == "" {
			req = "(any)"
		}
		if got == "" {
			got = "(not captured)"
		}
		fmt.Fprintf(b, "| %s | %s recipe=%s snapshot=%s |\n",
			escapeMD(string(d.Dimension)), escapeMD(string(d.Match)), escapeMD(req), escapeMD(got))
	}
	b.WriteString("\n")
}

// fingerprintVerdict summarizes a MatchResult in one line.
//
// A mismatch is the only outcome that fails: it alone clears Matched, and it
// subsumes any caveat, so it is reported on its own.
//
// Otherwise the two absent outcomes are listed by name rather than ranked, and
// both are reported when both occur. Naming them is what makes the line worth
// reading: intent and platform are recorded as unknown whenever the recipe
// declares them, because pkg/fingerprint.MatchWith passes
// fingerprintCaptured=false for them and no measurement can yield them. Every
// leaf recipe declares an intent, so a bare "some dimension is unknown" would
// be true of nearly every report and would distinguish nothing. Naming them
// separates that routine case from the one this exists for — an accelerator
// the recipe specified and the snapshot never resolved.
func fingerprintVerdict(m fingerprint.MatchResult) string {
	if !m.Matched {
		return "✗ one or more criteria dimensions mismatched"
	}
	unknown := dimensionsWith(m, fingerprint.DimensionUnknown)
	notInferable := dimensionsWith(m, fingerprint.DimensionNotInferable)
	if len(unknown) == 0 && len(notInferable) == 0 {
		return "✓ all recipe criteria dimensions satisfied"
	}
	verdict := "✓ no criteria dimensions mismatched"
	if len(unknown) > 0 {
		verdict += "; not verified: " + strings.Join(unknown, ", ")
	}
	if len(notInferable) > 0 {
		verdict += "; opt-in-only, not inferable: " + strings.Join(notInferable, ", ")
	}
	return verdict + " (see rows)"
}

// dimensionsWith names the dimensions carrying the given match outcome, in the
// order MatchWith emits them.
func dimensionsWith(m fingerprint.MatchResult, want fingerprint.DimensionMatch) []string {
	var names []string
	for _, d := range m.PerDimension {
		if d.Match == want {
			names = append(names, string(d.Dimension))
		}
	}
	return names
}

// writePhases lists each phase's signed counts beside its state in the
// recomputed outcome, when the recount produced one.
func writePhases(b *strings.Builder, r *VerifyResult) {
	p := r.Predicate
	if p == nil || len(p.Phases) == 0 {
		return
	}
	states := map[string]string{}
	if r.Outcome != nil {
		for _, po := range r.Outcome.Phases {
			states[po.Phase] = po.State
		}
	}
	b.WriteString("### Phase results\n")
	for _, ph := range attestation.AllPhases {
		s, ok := p.Phases[ph]
		if !ok {
			continue
		}
		marker := "✓"
		if s.Failed > 0 || s.Other > 0 {
			marker = "✗"
		}
		fmt.Fprintf(b, "- %s **%s** passed=%d failed=%d skipped=%d",
			marker, ph, s.Passed, s.Failed, s.Skipped)
		// Absent from predicates before schema 1.1.0, so not shown as zero.
		if s.Other > 0 {
			fmt.Fprintf(b, " other=%d", s.Other)
		}
		if state, ok := states[string(ph)]; ok {
			fmt.Fprintf(b, " state=%s", state)
		}
		b.WriteString("\n")
	}
	if r.Outcome != nil && !schemaAtLeast(p.SchemaVersion, outcomeSchemaVersion) {
		b.WriteString("\nStates were recomputed from evidence recorded before predicate schema 1.2.0, so no signed state backs them.\n")
	}
	b.WriteString("\n")
}

func writeBOM(b *strings.Builder, p *attestation.Predicate) {
	if p == nil || p.BOM.Format == "" {
		return
	}
	fmt.Fprintf(b, "### BOM\nFormat: %s %s — %d components (digest %s)\n\n",
		escapeMD(p.BOM.Format), escapeMD(p.BOM.Version), p.BOM.ImageCount, escapeMD(p.BOM.Digest))
}

// writeRedaction surfaces the minimal-bundle redaction policy so a reader
// knows the backing content (snapshot, CTRF logs) was reduced and exactly
// which rules ran. Absent for full (unredacted) bundles.
func writeRedaction(b *strings.Builder, p *attestation.Predicate) {
	if p == nil || p.Redaction == nil {
		return
	}
	fmt.Fprintf(b, "### Redaction\nPolicy **%s** (version %s) — backing content minimized; the cryptographic binding is unaffected.\n",
		escapeMD(p.Redaction.Policy), escapeMD(p.Redaction.Version))
	for _, rule := range p.Redaction.Applied {
		fmt.Fprintf(b, "- %s\n", codeSpan(rule))
	}
	b.WriteString("\n")
}

func writeSteps(b *strings.Builder, r *VerifyResult) {
	b.WriteString("### Verification steps\n| # | Step | Status | Detail |\n|---|---|---|---|\n")
	for _, s := range r.Steps {
		fmt.Fprintf(b, "| %d | %s | %s | %s |\n",
			s.Step, s.Name, s.Status, escapeDetail(s.Detail, true))
	}
	b.WriteString("\n")
}

func writeVerdict(b *strings.Builder, r *VerifyResult) {
	b.WriteString("---\n")
	switch r.Exit {
	case ExitValidPassed:
		if r.Pending {
			b.WriteString("**Verdict:** bundle valid but unsigned — pending signature (exit 0)\n")
		} else {
			b.WriteString("**Verdict:** bundle valid — all checks passed (exit 0)\n")
		}
	case ExitValidPhaseFailures:
		// With no recorded failure, only strict results can have set this.
		if r.StrictResults && !r.HasPhaseFailures() {
			b.WriteString("**Verdict:** bundle valid; recorded validator results fail strict results (exit 1)\n")
			return
		}
		b.WriteString("**Verdict:** bundle valid; recorded validator phase results show failures (exit 1, informational)\n")
	case ExitInvalid:
		b.WriteString("**Verdict:** bundle invalid — verification failed (exit 2)\n")
		writeFailureCause(b, r.FailureCause)
	case ExitIncomplete:
		b.WriteString("**Verdict:** verification did not complete (exit 3) — no verdict was reached. " +
			"This is NOT a statement about the bundle's validity.\n")
		writeFailureCause(b, r.FailureCause)
	}
}

// writeFailureCause appends a classified, actionable cause line so a reader
// of the PR comment sees *why* verification failed (e.g. a registry 403),
// not just "invalid".
func writeFailureCause(b *strings.Builder, c *FailureCause) {
	if c == nil {
		return
	}
	fmt.Fprintf(b, "**Cause:** `%s`", c.Class)
	if c.HTTPStatus != 0 {
		fmt.Fprintf(b, " (HTTP %d)", c.HTTPStatus)
	}
	b.WriteString("\n")
	if c.Hint != "" {
		fmt.Fprintf(b, "**Hint:** %s\n", c.Hint)
	}
	if c.Detail != "" {
		fmt.Fprintf(b, "\n> Detail: %s\n", escapeDetail(c.Detail, false))
	}
}

// flattenLines replaces line breaks with spaces, because table rows and list
// items are single-line.
var flattenLines = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")

// oneLine flattens s and escapes the control characters left in it.
func oneLine(s string) string {
	return termtext.Escape(flattenLines.Replace(s))
}

// markdownEscaper neutralizes HTML and inline links and images. Emphasis, code spans and brackets are left alone: they cannot
// inject anything, and the summary is also read unrendered in a terminal. It
// replaces in one pass, so no output is escaped twice.
var markdownEscaper = strings.NewReplacer(
	"&", "&amp;", "<", "&lt;", ">", "&gt;", "](", `]\(`,
)

// pipeRun matches a table cell separator with the backslashes before it.
var pipeRun = regexp.MustCompile(`\\*\|`)

// escapeMD renders s as inert single-line Markdown text. A pipe preceded by n
// backslashes gets 2n+1, so that each stays literal and the pipe cannot end a
// table cell. It must not be used inside a code span, where its escapes would
// show. Use codeSpan there.
func escapeMD(s string) string {
	s = markdownEscaper.Replace(oneLine(s))
	return pipeRun.ReplaceAllStringFunc(s, func(run string) string {
		return strings.Repeat(`\`, 2*len(run)-1) + "|"
	})
}

// escapeDetail is escapeMD for an error or step detail, which may quote values
// in code spans. Markdown shows entities and backslashes literally inside a
// span, so span content is kept as it is. cell says s is a table cell, where
// pipes are split before spans are read and so are escaped inside them too.
//
// Keeping content is safe only if the renderer sees the same spans, so s must
// be the only bundle text in its block. From a backtick that touches a bare
// URL, which GitHub's autolink can swallow, or a span in a cell holding an
// escaped pipe, the rest of s is escaped as ordinary text.
func escapeDetail(s string, cell bool) string {
	s = oneLine(s)
	var b strings.Builder
	done := 0 // s[:done] is already written to b
	// s[:checked] holds no URL in the token that reaches checked, so each check
	// reads only what follows and the whole escape stays linear.
	checked := 0
	closers := backtickRunEnds(s)
	for i := 0; i < len(s); {
		if s[i] != '`' {
			i++
			continue
		}
		n := backtickRun(s, i)
		before := s[:i]
		if (len(before)-len(strings.TrimRight(before, `\`)))%2 == 1 {
			// The backslash makes the first backtick literal.
			i++
			if n--; n == 0 {
				continue
			}
		}
		end := closers.after(i+n, n)
		if end < 0 {
			i += n
			continue
		}
		// s[checked] is a backtick or the start, so no match straddles it.
		token := s[checked:i]
		token = strings.ToLower(token[strings.LastIndexByte(token, ' ')+1:])
		checked = i
		span := s[i:end]
		if strings.Contains(token, "://") || strings.Contains(token, "www.") ||
			(cell && strings.Contains(span, `\|`)) {

			break
		}
		if cell {
			span = strings.ReplaceAll(span, "|", `\|`)
		}
		b.WriteString(escapeMD(s[done:i]))
		b.WriteString(span)
		i, done = end, end
	}
	b.WriteString(escapeMD(s[done:]))
	return b.String()
}

// backtickRun returns the number of consecutive backticks in s from i.
func backtickRun(s string, i int) int {
	n := 0
	for i+n < len(s) && s[i+n] == '`' {
		n++
	}
	return n
}

// runEnds maps a length to the ends of the backtick runs of exactly that length,
// in order.
type runEnds map[int][]int

// backtickRunEnds indexes the backtick runs of s. Searching s for each closer
// instead would rescan it once for every run length that has none.
func backtickRunEnds(s string) runEnds {
	ends := runEnds{}
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			n := backtickRun(s, i)
			i += n - 1
			ends[n] = append(ends[n], i+1)
		}
	}
	return ends
}

// after returns the end of the first run of exactly n backticks that starts at
// from or later, which closes a code span opened by n, or -1. It drops the
// runs before from, so from must not decrease between calls for one n.
func (r runEnds) after(from, n int) int {
	q := r[n]
	for len(q) > 0 && q[0]-n < from {
		q = q[1:]
	}
	r[n] = q
	if len(q) == 0 {
		return -1
	}
	return q[0]
}

// codeSpan renders s as a single-line code span that s cannot close. The
// delimiter is one backtick longer than the longest run in s.
func codeSpan(s string) string {
	s = oneLine(s)
	longest, run := 0, 0
	for _, c := range s {
		if c != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", longest+1)
	// A space keeps an edge backtick apart from the delimiter; Markdown drops
	// it from the output.
	if strings.HasPrefix(s, "`") || strings.HasSuffix(s, "`") {
		s = " " + s + " "
	}
	return fence + s + fence
}

// RenderJSON serializes the VerifyResult deterministically.
func RenderJSON(r *VerifyResult) ([]byte, error) {
	out, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to marshal verify result", err)
	}
	return append(out, '\n'), nil
}
