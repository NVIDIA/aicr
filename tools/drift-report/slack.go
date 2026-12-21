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
	"strings"

	"aicr.run/pkg/errors"
)

// SlackPayload renders the weekly digest as a ready-to-POST incoming-webhook
// body. The JSON is encoded here rather than interpolated in the workflow's
// shell so a chart name containing a quote cannot produce a malformed request.
//
// The digest is one line: counts and a link to the run. The per-chart rows and
// the call to action live in the run's job summary (SummaryMarkdown), so the
// channel pays one line a week.
func SlackPayload(r Report) ([]byte, error) {
	text := headline(r)
	if r.RunURL != "" {
		text += fmt.Sprintf(" · <%s|details>", r.RunURL)
	}

	payload, err := json.Marshal(struct {
		Text        string `json:"text"`
		UnfurlLinks bool   `json:"unfurl_links"`
		UnfurlMedia bool   `json:"unfurl_media"`
	}{Text: text})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode Slack payload", err)
	}
	return payload, nil
}

func needsReview(s Summary) bool {
	return s.Behind > 0 || s.Unresolved > 0 || s.Withheld > 0
}

// headline is the digest line shared by the Slack post and the job summary. It
// names only the non-zero counts. Tracked counts pins; the rest count chart
// rows (the OpenShift twins share a row), so the two carry distinct labels.
func headline(r Report) string {
	date := r.GeneratedAt
	if i := strings.Index(date, "T"); i > 0 {
		date = date[:i]
	}
	if !needsReview(r.Summary) {
		return fmt.Sprintf("AICR component drift - %s: all %d pins current", date, r.Summary.Tracked)
	}

	var counts []string
	for _, c := range []struct {
		n     int
		label string
	}{
		{r.Summary.Behind, "behind"},
		{r.Summary.Unresolved, "unresolved"},
		{r.Summary.Withheld, "withheld"},
		// Normally zero; when a registry refuses the date lookups, these rows
		// are back to offering Renovate's highest version unchecked.
		{r.Summary.Unscreened, "unscreened"},
	} {
		if c.n == 0 {
			continue
		}
		if len(counts) == 0 {
			noun := "charts"
			if c.n == 1 {
				noun = "chart"
			}
			counts = append(counts, fmt.Sprintf("%d %s %s", c.n, noun, c.label))
			continue
		}
		counts = append(counts, fmt.Sprintf("%d %s", c.n, c.label))
	}
	return fmt.Sprintf("AICR component drift - %s: %s (%d pins tracked)", date, strings.Join(counts, ", "), r.Summary.Tracked)
}

var cellEscaper = strings.NewReplacer("|", `\|`, "\r", " ", "\n", " ")

func cell(s string) string {
	return cellEscaper.Replace(s)
}

// SummaryMarkdown renders the digest for the run's job summary, the page the
// Slack line links: the headline, the call to action, and a table per
// non-empty section. drift-report.json stays the authoritative source the
// review skill reads.
func SummaryMarkdown(r Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## Registry chart drift\n\n%s\n", headline(r))
	if !needsReview(r.Summary) {
		writePrerelease(&b, r.Prerelease)
		return b.String()
	}
	b.WriteString("\nReview with `/aicr-reviewing-component-drift` (Codex: `$aicr-reviewing-component-drift`). " +
		"It reads this run's `drift-report` artifact, which also lists each chart's alternatives and why a version went unscreened.\n")

	if len(r.Drift) > 0 {
		fmt.Fprintf(&b, "\n### Behind (%d)\n\n| Chart | Components | Current | Offered | Update |\n|---|---|---|---|---|\n", len(r.Drift))
		for _, row := range r.Drift {
			offered := row.Latest
			if row.Unscreened != "" {
				offered += " (unscreened)"
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s | %s |\n", cell(row.Chart), cell(strings.Join(row.Components, ", ")),
				cell(row.Current), cell(offered), cell(row.UpdateType))
		}
	}
	if len(r.Withheld) > 0 {
		fmt.Fprintf(&b, "\n### Withheld (%d)\n\n| Chart | Components | Current | Predating |\n|---|---|---|---|\n", len(r.Withheld))
		for _, row := range r.Withheld {
			predating := make([]string, 0, len(row.Predating))
			for _, c := range row.Predating {
				predating = append(predating, c.Version)
			}
			fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", cell(row.Chart), cell(strings.Join(row.Components, ", ")),
				cell(row.Current), cell(strings.Join(predating, ", ")))
		}
	}
	if len(r.Unresolved) > 0 {
		fmt.Fprintf(&b, "\n### Unresolved (%d)\n\n| Chart | Components | Reason |\n|---|---|---|\n", len(r.Unresolved))
		for _, u := range r.Unresolved {
			fmt.Fprintf(&b, "| %s | %s | %s |\n", cell(u.Chart), cell(strings.Join(u.Components, ", ")), cell(u.Reason))
		}
	}
	writePrerelease(&b, r.Prerelease)
	return b.String()
}

// writePrerelease lists newer prerelease lines whether or not anything needs
// review: Renovate never raises them, so this table is where they surface.
func writePrerelease(b *strings.Builder, rows []PrereleaseRow) {
	if len(rows) == 0 {
		return
	}
	fmt.Fprintf(b, "\n### Newer prerelease lines (%d)\n\n| Chart | Components | Current | Newer lines |\n|---|---|---|---|\n", len(rows))
	for _, row := range rows {
		lines := strings.Join(row.Lines, ", ")
		if row.Problem != "" {
			lines = "not checked: " + row.Problem
		}
		fmt.Fprintf(b, "| %s | %s | %s | %s |\n", cell(row.Chart), cell(strings.Join(row.Components, ", ")),
			cell(row.Current), cell(lines))
	}
}
