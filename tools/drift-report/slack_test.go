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
	"strings"
	"testing"
)

const reviewCall = "Review with `/aicr-reviewing-component-drift` (Codex: `$aicr-reviewing-component-drift`)"

type slackMessage struct {
	Text        string `json:"text"`
	UnfurlLinks *bool  `json:"unfurl_links"`
	UnfurlMedia *bool  `json:"unfurl_media"`
}

func payload(t *testing.T, r Report) slackMessage {
	t.Helper()
	b, err := SlackPayload(r)
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	var p slackMessage
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	return p
}

func payloadText(t *testing.T, r Report) string {
	t.Helper()
	return payload(t, r).Text
}

func driftReport() Report {
	return Report{
		SchemaVersion: schemaVersion,
		GeneratedAt:   "2026-09-21T07:00:11Z",
		RunURL:        "https://example/run/1",
		Summary:       Summary{Tracked: 34, Behind: 2, Unresolved: 1},
		Drift: []Row{
			{Components: []string{"nvsentinel"}, Chart: "nvsentinel", Current: "v1.20.0", Latest: "v1.23.0", UpdateType: "minor"},
			{Components: []string{"prometheus-adapter", "prometheus-adapter-ocp"},
				Chart: "prometheus-community/prometheus-adapter", Current: "5.3.0", Latest: "5.4.0", UpdateType: "minor"},
		},
		Unresolved: []Unresolved{{Components: []string{"dynamo-platform"}, Chart: "dynamo-platform", Reason: "lookup failed"}},
	}
}

func TestSlackPayloadDrift(t *testing.T) {
	p := payload(t, driftReport())
	want := "AICR component drift - 2026-09-21: 2 charts behind, 1 unresolved (34 pins tracked) · <https://example/run/1|details>"
	if p.Text != want {
		t.Errorf("text = %q, want %q", p.Text, want)
	}
	if p.UnfurlLinks == nil || *p.UnfurlLinks || p.UnfurlMedia == nil || *p.UnfurlMedia {
		t.Errorf("link previews must be off: unfurl_links=%v unfurl_media=%v", p.UnfurlLinks, p.UnfurlMedia)
	}
}

func TestSlackPayloadIsOneLine(t *testing.T) {
	r := driftReport()
	r.Summary.Withheld, r.Summary.Unscreened = 1, 1
	text := payloadText(t, r)
	if strings.Contains(text, "\n") {
		t.Errorf("digest must be one line:\n%s", text)
	}
	// Per-chart rows and the call to action belong to the job summary.
	for _, unwanted := range []string{"nvsentinel", "prometheus-adapter", "dynamo-platform", "v1.20.0", "aicr-reviewing-component-drift"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("message must not carry %q:\n%s", unwanted, text)
		}
	}
}

func TestSlackPayloadCleanWeek(t *testing.T) {
	r := Report{
		SchemaVersion: schemaVersion,
		GeneratedAt:   "2026-09-28T07:00:09Z",
		RunURL:        "https://example/run/2",
		Summary:       Summary{Tracked: 34},
	}
	if got, want := payloadText(t, r), "AICR component drift - 2026-09-28: all 34 pins current · <https://example/run/2|details>"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

func TestSlackPayloadWithoutRunURL(t *testing.T) {
	r := driftReport()
	r.RunURL = ""
	if text := payloadText(t, r); strings.Contains(text, "details") || strings.Contains(text, "·") {
		t.Errorf("a report without a run URL must not link one:\n%s", text)
	}
}

// A chart whose every candidate predates its pin proposes nothing, but it is
// not current either: a reviewer has to decide it explicitly (#2791). The
// digest must count it and must not announce a clean week.
func TestSlackPayloadWithheldOnly(t *testing.T) {
	r := Report{
		SchemaVersion: schemaVersion,
		GeneratedAt:   "2026-09-21T07:00:11Z",
		Summary:       Summary{Tracked: 34, Withheld: 1},
	}
	if got, want := payloadText(t, r), "AICR component drift - 2026-09-21: 1 chart withheld (34 pins tracked)"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

// If a registry refuses the publish-date lookups, every affected row goes back
// to offering whatever Renovate ranked highest -- the #2791 failure. That must
// be visible in the channel, not only in the artifact.
func TestSlackPayloadCountsUnscreenedRows(t *testing.T) {
	r := Report{
		SchemaVersion: schemaVersion,
		GeneratedAt:   "2026-09-21T07:00:11Z",
		Summary:       Summary{Tracked: 34, Behind: 2, Unscreened: 2},
	}
	if text := payloadText(t, r); !strings.Contains(text, "2 charts behind, 2 unscreened") {
		t.Errorf("unscreened rows missing from the digest:\n%s", text)
	}
	r.Summary.Unscreened = 0
	if text := payloadText(t, r); strings.Contains(text, "unscreened") {
		t.Errorf("a fully screened week must not mention unscreened rows:\n%s", text)
	}
}

func TestSummaryMarkdown(t *testing.T) {
	r := driftReport()
	r.Summary.Withheld, r.Summary.Unscreened = 1, 1
	r.Drift[0].Unscreened = "no publish date for v1.23.0; offered without the check"
	r.Withheld = []Row{{Components: []string{"agentgateway"}, Chart: "agentgateway", Current: "v1.5.0",
		Predating: []Candidate{{Version: "v2.2.1", UpdateType: "major"}, {Version: "v2.1.0", UpdateType: "major"}}}}
	r.Unresolved[0].Reason = "registry said a|b\nthen gave up"

	md := SummaryMarkdown(r)
	for _, want := range []string{
		"## Registry chart drift\n\nAICR component drift - 2026-09-21: 2 charts behind, 1 unresolved, 1 withheld, 1 unscreened (34 pins tracked)\n",
		reviewCall,
		"### Behind (2)",
		"| nvsentinel | nvsentinel | v1.20.0 | v1.23.0 (unscreened) | minor |",
		"| prometheus-community/prometheus-adapter | prometheus-adapter, prometheus-adapter-ocp | 5.3.0 | 5.4.0 | minor |",
		"### Withheld (1)",
		"| agentgateway | agentgateway | v1.5.0 | v2.2.1, v2.1.0 |",
		"### Unresolved (1)",
		`| dynamo-platform | dynamo-platform | registry said a\|b then gave up |`,
	} {
		if !strings.Contains(md, want) {
			t.Errorf("summary missing %q:\n%s", want, md)
		}
	}
	if strings.Contains(md, "<https://") {
		t.Errorf("summary must not carry Slack link syntax:\n%s", md)
	}
}

func TestSummaryMarkdownCleanWeek(t *testing.T) {
	r := Report{SchemaVersion: schemaVersion, GeneratedAt: "2026-09-28T07:00:09Z", Summary: Summary{Tracked: 34}}
	want := "## Registry chart drift\n\nAICR component drift - 2026-09-28: all 34 pins current\n"
	if got := SummaryMarkdown(r); got != want {
		t.Errorf("summary = %q, want %q", got, want)
	}
}

func TestSummaryMarkdownOmitsEmptySections(t *testing.T) {
	r := Report{
		SchemaVersion: schemaVersion,
		Summary:       Summary{Tracked: 34, Unresolved: 1},
		Unresolved:    []Unresolved{{Components: []string{"dynamo-platform"}, Chart: "dynamo-platform", Reason: "lookup failed"}},
	}
	md := SummaryMarkdown(r)
	if !strings.Contains(md, reviewCall) {
		t.Errorf("an unresolved-only report needs the call to action:\n%s", md)
	}
	for _, unwanted := range []string{"### Behind", "### Withheld", "### Newer prerelease lines"} {
		if strings.Contains(md, unwanted) {
			t.Errorf("summary carries empty section %q:\n%s", unwanted, md)
		}
	}
}

// A newer prerelease line is shown, with the call to review it, even in a week
// with nothing behind: Renovate never raises it and the digest does not count it.
func TestSummaryMarkdownPrerelease(t *testing.T) {
	prerelease := []PrereleaseRow{
		{Components: []string{"grove"}, Chart: "grove-charts", Current: "v0.1.0-alpha.17", Lines: []string{"v0.2.2-beta1"}},
		{Components: []string{"example"}, Chart: "example", Current: "v1.0.0-rc.1", Problem: "tag lookup failed: a|b"},
	}
	wants := []string{
		"### Newer prerelease lines (2)",
		"| grove-charts | grove | v0.1.0-alpha.17 | v0.2.2-beta1 |",
		`| example | example | v1.0.0-rc.1 | not checked: tag lookup failed: a\|b |`,
	}
	clean := Report{SchemaVersion: schemaVersion, GeneratedAt: "2026-12-28T07:00:09Z", Summary: Summary{Tracked: 34},
		Prerelease: prerelease}
	drift := driftReport()
	drift.Prerelease = prerelease
	for name, r := range map[string]Report{"clean week": clean, "drift week": drift} {
		md := SummaryMarkdown(r)
		for _, want := range wants {
			if !strings.Contains(md, want) {
				t.Errorf("%s: summary missing %q:\n%s", name, want, md)
			}
		}
	}
	if !strings.Contains(SummaryMarkdown(clean), reviewCall) {
		t.Error("a prerelease line alone must still call for a review")
	}
	if got, want := payloadText(t, clean), payloadText(t, Report{SchemaVersion: schemaVersion,
		GeneratedAt: "2026-12-28T07:00:09Z", Summary: Summary{Tracked: 34}}); got != want {
		t.Errorf("Slack text changed by a prerelease line:\n got %q\nwant %q", got, want)
	}
}
