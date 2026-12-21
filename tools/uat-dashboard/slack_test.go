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
	"sort"
	"strings"
	"testing"
)

type decodedMessage struct {
	Text        string `json:"text"`
	UnfurlLinks *bool  `json:"unfurl_links"`
	UnfurlMedia *bool  `json:"unfurl_media"`
}

// headline decodes the payload and returns the text Slack renders. Decoded,
// not raw: Go's JSON encoder writes < and > as \u003c / \u003e, which Slack
// unescapes on receipt.
func headline(t *testing.T, payload []byte) string {
	t.Helper()
	var msg decodedMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("payload is not valid JSON: %v (%s)", err, payload)
	}
	return msg.Text
}

// The post is the headline and nothing else. Slack folds attachment text
// only past 700 characters or 5 line breaks, and a folded attachment still
// shows its first lines, so any attachment makes the post taller than a line.
func TestSlackPayloadPostsOnlyAOneLineHeadline(t *testing.T) {
	tests := []struct {
		name   string
		status string
		sum    Summary
	}{
		{"a green day", StatusPass, Summary{Total: 1, Pass: 1}},
		{"a failing lane", StatusFail, Summary{Total: 1, Fail: 1}},
		{"a silent lane", StatusNoRun, Summary{Total: 1, NoRun: 1}},
		{"a running lane", StatusInProgress, Summary{Total: 1, InProgress: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := SlackPayload(Report{
				GeneratedAt: "2026-12-02T10:00:00Z",
				Summary:     tt.sum,
				Lanes: []Lane{{
					ID: "aws-h100/training", Status: tt.status,
					Service: "EKS", Accelerator: "h100",
				}},
			}, "https://example.invalid/page")
			if err != nil {
				t.Fatalf("SlackPayload: %v", err)
			}
			var fields map[string]any
			if err := json.Unmarshal(payload, &fields); err != nil {
				t.Fatalf("payload is not valid JSON: %v (%s)", err, payload)
			}
			keys := make([]string, 0, len(fields))
			for k := range fields {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if got := strings.Join(keys, ","); got != "text,unfurl_links,unfurl_media" {
				t.Errorf("payload fields = %s, want text and the two unfurl switches only", got)
			}
			if fields["unfurl_links"] != false || fields["unfurl_media"] != false {
				t.Errorf("link previews are not turned off: unfurl_links=%v unfurl_media=%v",
					fields["unfurl_links"], fields["unfurl_media"])
			}
			if text := headline(t, payload); strings.Contains(text, "\n") {
				t.Errorf("headline spans more than one line\ngot: %s", text)
			}
		})
	}
}

// The run link, the failure detail, the lane note, the service / GPU cell and
// the passing lanes live on the page. The headline only says where to look.
func TestSlackPayloadLeavesLaneDetailToThePage(t *testing.T) {
	text := headline(t, mustPayload(t, sampleReport()))
	for _, unwanted := range []string{
		"aws-h100/training",        // a passing lane
		"EKS / H100", "AKS / H100", // the service / GPU cell
		"readiness gate: dcgm-exporter", // Detail
		"known CDI void, #4096",         // Note
		"https://example.invalid/2",     // the lane's run link
		"```",                           // a table
	} {
		if strings.Contains(text, unwanted) {
			t.Errorf("headline carries %q, which belongs on the page\ngot: %s", unwanted, text)
		}
	}
}

func TestSlackPayloadLinksTheDashboard(t *testing.T) {
	payload, err := SlackPayload(sampleReport(), "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	text := headline(t, payload)
	if !strings.HasSuffix(text, " · <https://example.invalid/page|full dashboard>") {
		t.Errorf("headline does not end with the dashboard link\ngot: %s", text)
	}
}

// The headline is all the channel sees, so it names which lanes need a look.
func TestSlackPayloadNamesTheLanesNeedingAttentionInTheHeadline(t *testing.T) {
	text := headline(t, mustPayload(t, sampleReport()))
	want := "1/3 lanes passing, 1 failing, 1 not reporting · azure-h100/inference ❌ fail, gcp-h100/training ⚠️ no-run"
	if !strings.Contains(text, want) {
		t.Errorf("headline does not name the lanes in page order\ngot:  %s\nwant: %s", text, want)
	}
}

func TestSlackPayloadCapsTheLanesNamedInTheHeadline(t *testing.T) {
	r := Report{GeneratedAt: "2026-12-02T10:00:00Z"}
	for i := range slackHeadlineLaneCap + 2 {
		r.Lanes = append(r.Lanes, Lane{
			ID: fmt.Sprintf("broken-%02d/training", i), Status: StatusFail,
			Service: "EKS", Accelerator: "h100",
		})
	}
	r.Summary = Summary{Total: len(r.Lanes), Fail: len(r.Lanes)}
	text := headline(t, mustPayload(t, r))
	if got := strings.Count(text, "❌ fail"); got != slackHeadlineLaneCap {
		t.Errorf("headline names %d lanes, want the %d cap\ngot: %s", got, slackHeadlineLaneCap, text)
	}
	if !strings.Contains(text, "+2 more") {
		t.Errorf("headline does not count the lanes it left out\ngot: %s", text)
	}
}

// A green day still posts. A digest that appears only on failure trains the
// channel to read silence as "all clear", which is indistinguishable from the
// dashboard itself having broken — the exact blindness this replaces.
func TestSlackPayloadPostsOnAGreenDay(t *testing.T) {
	r := sampleReport()
	r.Lanes = r.Lanes[:1]
	r.Summary = Summary{Total: 1, Pass: 1}
	payload, err := SlackPayload(r, "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	want := "Nightly UAT — 2026-12-02: all 1 lanes green · <https://example.invalid/page|full dashboard>"
	if got := headline(t, payload); got != want {
		t.Errorf("green digest = %q, want %q", got, want)
	}
}

// A lane identifier is bounded, so a malformed registry row cannot push the
// dashboard link off the end of the headline.
func TestSlackPayloadBoundsALongLaneIdentifier(t *testing.T) {
	r := sampleReport()
	r.Lanes[1].ID = strings.Repeat("h", 4000)
	payload, err := SlackPayload(r, "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	text := headline(t, payload)
	if !strings.Contains(text, "<https://example.invalid/page|full dashboard>") {
		t.Errorf("the dashboard link did not survive a long lane identifier\ngot: %s", text[:200])
	}
	if strings.Contains(text, strings.Repeat("h", maxLaneRunes+1)) {
		t.Errorf("headline carries more than %d runes of one lane identifier", maxLaneRunes)
	}
}

// A lane still running is not a green lane. Counting only failures and
// silence let one in-progress lane print "all 0 lanes green", which is the
// most misleading sentence this digest could carry.
func TestSlackPayloadDoesNotCallARunningLaneGreen(t *testing.T) {
	r := Report{
		GeneratedAt: "2026-12-02T10:00:00Z",
		Summary:     Summary{Total: 1, InProgress: 1},
		Lanes: []Lane{{
			ID: "aws-h100/training", Status: StatusInProgress,
			Service: "EKS", Accelerator: "h100",
		}},
	}
	text := headline(t, mustPayload(t, r))
	if strings.Contains(text, "green") {
		t.Errorf("digest called a running-only day green\ngot: %s", text)
	}
	if !strings.Contains(text, "1 still running") {
		t.Errorf("digest does not report the running lane\ngot: %s", text)
	}
	if !strings.Contains(text, "aws-h100/training") {
		t.Errorf("running lane was not named\ngot: %s", text)
	}
}

// The lane identifier is the one field of this message that is data. Slack
// reads `<...>` as control syntax, so an unescaped `<!here>` would ping the
// whole channel on every digest; a newline would split the headline, a
// backtick would open a code span, and a bidirectional override would make a
// lane read as carrying another lane's status.
func TestSlackPayloadNeutralizesALaneIdentifier(t *testing.T) {
	tests := []struct {
		name     string
		id       string
		wantGone string
		wantSeen string
	}{
		{
			name:     "a channel ping",
			id:       "<!here>/training",
			wantGone: "<!here>",
			wantSeen: "&lt;!here&gt;",
		},
		{
			name:     "a disguised link",
			id:       "<https://example.invalid/evil|the run>",
			wantGone: "|the run>",
			wantSeen: "&lt;https://example.invalid/evil|the run&gt;",
		},
		{
			name:     "an ampersand",
			id:       "aws&gcp/training",
			wantSeen: "aws&amp;gcp/training",
		},
		{
			name:     "a code span",
			id:       "aws`h100`/training",
			wantGone: "`",
			wantSeen: "aws'h100'/training",
		},
		{
			name:     "a newline",
			id:       "aws-h100\nforged/training",
			wantGone: "\n",
			wantSeen: "aws-h100 forged/training",
		},
		{
			name:     "a bidirectional override",
			id:       "aws-h100\u202e/training",
			wantGone: "\u202e",
			wantSeen: "aws-h100/training",
		},
		{
			name:     "a zero-width space",
			id:       "aws-h100\u200b/training",
			wantGone: "\u200b",
			wantSeen: "aws-h100/training",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := headline(t, mustPayload(t, Report{
				GeneratedAt: "2026-12-02T10:00:00Z",
				Summary:     Summary{Total: 1, Fail: 1},
				Lanes:       []Lane{{ID: tt.id, Status: StatusFail}},
			}))
			if tt.wantGone != "" && strings.Contains(text, tt.wantGone) {
				t.Errorf("headline still carries %q:\n%s", tt.wantGone, text)
			}
			if !strings.Contains(text, tt.wantSeen) {
				t.Errorf("headline is missing the neutralized form %q:\n%s", tt.wantSeen, text)
			}
		})
	}
}

func mustPayload(t *testing.T, r Report) []byte {
	t.Helper()
	payload, err := SlackPayload(r, "")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	return payload
}
