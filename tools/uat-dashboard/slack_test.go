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
	"testing"
)

type decodedAttachment struct {
	Color    string   `json:"color"`
	Text     string   `json:"text"`
	MrkdwnIn []string `json:"mrkdwn_in"`
}

type decodedMessage struct {
	Text        string              `json:"text"`
	Attachments []decodedAttachment `json:"attachments"`
	UnfurlLinks *bool               `json:"unfurl_links"`
	UnfurlMedia *bool               `json:"unfurl_media"`
}

func decodeMessage(t *testing.T, payload []byte) decodedMessage {
	t.Helper()
	var msg decodedMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("payload is not valid JSON: %v (%s)", err, payload)
	}
	return msg
}

// decodeSlack returns everything a reader can see: the headline, then each
// attachment's text, which is where a folded lane table lives.
func decodeSlack(t *testing.T, payload []byte) string {
	t.Helper()
	msg := decodeMessage(t, payload)
	parts := make([]string, 0, 1+len(msg.Attachments))
	parts = append(parts, msg.Text)
	for _, a := range msg.Attachments {
		parts = append(parts, a.Text)
	}
	return strings.Join(parts, "\n")
}

// tableRows returns the fenced lane rows, which is where every per-lane
// assertion below belongs: text outside the fence is the headline and the
// dashboard link.
func tableRows(t *testing.T, text string) []string {
	t.Helper()
	open := strings.Index(text, "```\n")
	if open < 0 {
		t.Fatalf("digest carries no code fence:\n%s", text)
	}
	rest := text[open+4:]
	close := strings.Index(rest, "```")
	if close < 0 {
		t.Fatalf("digest's code fence is never closed:\n%s", text)
	}
	return strings.Split(strings.TrimSuffix(rest[:close], "\n"), "\n")
}

// statusColumn is the rune offset of a row's status glyph. Runes, not bytes:
// the column alignment this asserts is what a reader sees, and a multi-byte
// lane name would make the two disagree.
func statusColumn(t *testing.T, line string) int {
	t.Helper()
	for i, r := range []rune(line) {
		if strings.ContainsRune("✅❌⚠⏳➖", r) {
			return i
		}
	}
	t.Fatalf("row carries no status glyph: %q", line)
	return -1
}

// The digest mirrors the page's first three columns for EVERY lane, passing
// ones included. A digest that named only what was broken left the reader
// unable to tell "nothing to report" from "the lane stopped reporting".
func TestSlackPayloadListsEveryLane(t *testing.T) {
	payload, err := SlackPayload(sampleReport(), "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	text := decodeSlack(t, payload)

	rows := tableRows(t, text)
	if len(rows) != 3 {
		t.Errorf("got %d lane rows, want one per lane\ngot: %s", len(rows), text)
	}
	for _, want := range []string{
		"aws-h100/training", "EKS / H100", "✅ pass",
		"azure-h100/inference", "AKS / H100", "❌ fail",
		"gcp-h100/training", "GKE / H100", "⚠️ no-run",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("digest is missing %q\ngot: %s", want, text)
		}
	}
	if !strings.Contains(text, "<https://example.invalid/page|full dashboard>") {
		t.Errorf("digest is missing the dashboard link\ngot: %s", text)
	}
}

// Only the first three columns. The run link, the failure detail and the
// lane note live on the page: a channel post that reproduced them was a
// screenful, which is how a daily digest becomes something people mute.
func TestSlackPayloadCarriesOnlyTheFirstThreeColumns(t *testing.T) {
	text := decodeSlack(t, mustPayload(t, sampleReport()))
	for _, unwanted := range []string{
		"readiness gate: dcgm-exporter", // Detail
		"known CDI void, #4096",         // Note
		"https://example.invalid/2",     // the lane's run link
		"3/3",                           // the window column
	} {
		if strings.Contains(text, unwanted) {
			t.Errorf("digest carries %q, which belongs to a dropped column\ngot: %s", unwanted, text)
		}
	}
}

// The dashboard link belongs to the headline: Slack renders no link syntax
// inside a code block, and the table is folded, so a link after it would be
// hidden behind "Show more".
func TestSlackPayloadPutsTheDashboardLinkInTheHeadline(t *testing.T) {
	payload, err := SlackPayload(sampleReport(), "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	// Decoded, not raw: Go's JSON encoder writes < and > as \u003c / \u003e,
	// which Slack unescapes on receipt. The assertion belongs on the text
	// Slack will actually render.
	msg := decodeMessage(t, payload)
	link := "<https://example.invalid/page|full dashboard>"
	if !strings.Contains(msg.Text, link) {
		t.Errorf("headline is missing the dashboard link\ngot: %s", msg.Text)
	}
	for _, a := range msg.Attachments {
		if strings.Contains(a.Text, link) {
			t.Errorf("the folded attachment repeats the dashboard link\ngot: %s", a.Text)
		}
	}
}

// The table goes in an attachment, whose text Slack folds behind "Show more",
// so a bad night costs the channel one headline line plus the fold.
func TestSlackPayloadFoldsTheLaneTableIntoAnAttachment(t *testing.T) {
	tests := []struct {
		name      string
		status    string
		summary   Summary
		wantColor string
	}{
		{"a failing lane", StatusFail, Summary{Total: 1, Fail: 1}, "danger"},
		{"a silent lane", StatusNoRun, Summary{Total: 1, NoRun: 1}, "warning"},
		{"a running lane", StatusInProgress, Summary{Total: 1, InProgress: 1}, "warning"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := decodeMessage(t, mustPayload(t, Report{
				GeneratedAt: "2026-12-02T10:00:00Z",
				Summary:     tt.summary,
				Lanes: []Lane{{
					ID: "aws-h100/training", Status: tt.status,
					Service: "EKS", Accelerator: "h100",
				}},
			}))
			if strings.Contains(msg.Text, "```") {
				t.Errorf("headline carries the table\ngot: %s", msg.Text)
			}
			if len(msg.Attachments) != 1 {
				t.Fatalf("got %d attachments, want 1", len(msg.Attachments))
			}
			a := msg.Attachments[0]
			if rows := tableRows(t, a.Text); len(rows) != 1 {
				t.Errorf("attachment carries %d rows, want 1\ngot: %s", len(rows), a.Text)
			}
			if a.Color != tt.wantColor {
				t.Errorf("attachment color = %q, want %q", a.Color, tt.wantColor)
			}
			if len(a.MrkdwnIn) != 1 || a.MrkdwnIn[0] != "text" {
				t.Errorf("mrkdwn_in = %v, want [text], or Slack shows the fence as literal backticks", a.MrkdwnIn)
			}
			if msg.UnfurlLinks == nil || *msg.UnfurlLinks || msg.UnfurlMedia == nil || *msg.UnfurlMedia {
				t.Errorf("link previews are not turned off: unfurl_links=%v unfurl_media=%v", msg.UnfurlLinks, msg.UnfurlMedia)
			}
		})
	}
}

// The fold hides the table, so the headline has to say which lanes need a
// look. Page order puts healthy lanes first, so the first rows a folded
// table shows are the ones that need nothing.
func TestSlackPayloadNamesTheLanesNeedingAttentionInTheHeadline(t *testing.T) {
	msg := decodeMessage(t, mustPayload(t, sampleReport()))
	for _, want := range []string{"azure-h100/inference ❌ fail", "gcp-h100/training ⚠️ no-run"} {
		if !strings.Contains(msg.Text, want) {
			t.Errorf("headline does not name %q\ngot: %s", want, msg.Text)
		}
	}
	if strings.Contains(msg.Text, "aws-h100/training") {
		t.Errorf("headline names a passing lane\ngot: %s", msg.Text)
	}
	if strings.Contains(msg.Text, "\n") {
		t.Errorf("headline spans more than one line\ngot: %s", msg.Text)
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
	msg := decodeMessage(t, mustPayload(t, r))
	if got := strings.Count(msg.Text, "❌ fail"); got != slackHeadlineLaneCap {
		t.Errorf("headline names %d lanes, want the %d cap\ngot: %s", got, slackHeadlineLaneCap, msg.Text)
	}
	if !strings.Contains(msg.Text, "+2 more") {
		t.Errorf("headline does not count the lanes it left out\ngot: %s", msg.Text)
	}
}

// Columns are padded by rune, not byte. A single multi-byte rune in a lane
// name would otherwise shorten its row and break the alignment below it.
func TestSlackPayloadAlignsColumnsByRune(t *testing.T) {
	r := sampleReport()
	// Deliberately NOT the widest row: a multi-byte name that is already the
	// longest gets no padding either way, so byte-counting would survive it.
	r.Lanes[0].ID = "café/training"
	rows := tableRows(t, decodeSlack(t, mustPayload(t, r)))
	want := statusColumn(t, rows[0])
	for _, line := range rows[1:] {
		if got := statusColumn(t, line); got != want {
			t.Errorf("status column at rune %d, want %d (rows are not aligned)\ngot: %q", got, want, line)
		}
	}
}

// Lane order is the page's own. The two surfaces are read side by side, and
// a reader who finds a lane in one expects the same position in the other.
func TestSlackPayloadFollowsPageOrder(t *testing.T) {
	r := sampleReport()
	rows := tableRows(t, decodeSlack(t, mustPayload(t, r)))
	if len(rows) != len(r.Lanes) {
		t.Fatalf("got %d rows, want %d", len(rows), len(r.Lanes))
	}
	for i, l := range r.Lanes {
		if !strings.HasPrefix(rows[i], l.ID) {
			t.Errorf("row %d is %q, want it to start with %q", i, rows[i], l.ID)
		}
	}
}

// A green day still posts. A digest that appears only on failure trains the
// channel to read silence as "all clear", which is indistinguishable from the
// dashboard itself having broken — the exact blindness this replaces. It
// posts one line: the count already says every lane reported and passed.
func TestSlackPayloadPostsOneLineOnAGreenDay(t *testing.T) {
	r := sampleReport()
	r.Lanes = r.Lanes[:1]
	r.Summary = Summary{Total: 1, Pass: 1}
	payload, err := SlackPayload(r, "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	msg := decodeMessage(t, payload)
	want := "Nightly UAT — 2026-12-02: all 1 lanes green · <https://example.invalid/page|full dashboard>"
	if msg.Text != want {
		t.Errorf("green digest = %q, want %q", msg.Text, want)
	}
	if len(msg.Attachments) != 0 {
		t.Errorf("green digest carries %d attachments, want none", len(msg.Attachments))
	}
}

func TestSlackPayloadCapsTheLaneList(t *testing.T) {
	r := sampleReport()
	r.Lanes = nil
	for i := 0; i < slackLaneCap+4; i++ {
		r.Lanes = append(r.Lanes, Lane{
			ID: "lane-" + string(rune('a'+i)) + "/training", Status: StatusFail,
			Service: "EKS", Accelerator: "h100",
		})
	}
	r.Summary = Summary{Total: len(r.Lanes), Fail: len(r.Lanes)}
	text := decodeSlack(t, mustPayload(t, r))
	if rows := tableRows(t, text); len(rows) != slackLaneCap {
		t.Errorf("listed %d lanes, want the %d cap\ngot: %s", len(rows), slackLaneCap, text)
	}
	if !strings.Contains(text, "…and 4 more") {
		t.Errorf("capped digest does not say how many were elided\ngot: %s", text)
	}
}

// The page groups healthy lanes ahead of broken ones, so a cap that cut the
// tail would keep every green row and elide exactly the rows this digest
// exists to carry.
func TestSlackPayloadElidesHealthyLanesBeforeBrokenOnes(t *testing.T) {
	r := sampleReport()
	r.Lanes = nil
	add := func(n int, status, prefix string) {
		for i := 0; i < n; i++ {
			r.Lanes = append(r.Lanes, Lane{
				ID: fmt.Sprintf("%s-%02d/training", prefix, i), Status: status,
				Service: "EKS", Accelerator: "h100",
			})
		}
	}
	// Page order: pass, then fail, then opted-out.
	add(slackLaneCap-1, StatusPass, "green")
	add(2, StatusFail, "broken")
	add(1, StatusOptedOut, "parked")
	r.Summary = Summary{Total: len(r.Lanes), Pass: slackLaneCap - 1, Fail: 2, OptedOut: 1}

	text := decodeSlack(t, mustPayload(t, r))
	rows := tableRows(t, text)
	if len(rows) != slackLaneCap {
		t.Fatalf("got %d rows, want the %d cap\ngot: %s", len(rows), slackLaneCap, text)
	}
	for i := 0; i < 2; i++ {
		want := fmt.Sprintf("broken-%02d/training", i)
		if !strings.Contains(text, want) {
			t.Errorf("failing lane %q was elided; the digest kept green rows instead\ngot: %s", want, text)
		}
	}
	if !strings.Contains(text, "\u2026and 2 more (1 pass, 1 opted-out)") {
		t.Errorf("elision line does not name the statuses that were cut\ngot: %s", text)
	}
}

// Past the cap, even the attention rows have to give. The count still has to
// say what went missing rather than implying more of the same.
func TestSlackPayloadNamesElidedStatusesWhenAllNeedAttention(t *testing.T) {
	r := sampleReport()
	r.Lanes = nil
	for i := 0; i < slackLaneCap+3; i++ {
		r.Lanes = append(r.Lanes, Lane{
			ID: fmt.Sprintf("broken-%02d/training", i), Status: StatusFail,
			Service: "EKS", Accelerator: "h100",
		})
	}
	r.Summary = Summary{Total: len(r.Lanes), Fail: len(r.Lanes)}
	text := decodeSlack(t, mustPayload(t, r))
	if !strings.Contains(text, "\u2026and 3 more (3 fail)") {
		t.Errorf("elision line does not name the statuses that were cut\ngot: %s", text)
	}
}

// `accelerator` is the one digest field the registry does not constrain: it
// is checked for non-emptiness and nothing else. A backtick run in it would
// close the fence and a newline would forge a row, neither of which mrkdwn
// escaping addresses.
func TestSlackPayloadNeutralizesAHostileAccelerator(t *testing.T) {
	tests := []struct {
		name        string
		accelerator string
		wantGone    []string
		wantSeen    string
	}{
		{
			name:        "a channel ping",
			accelerator: "<!here>",
			wantGone:    []string{"<!here>", "<!HERE>"},
			wantSeen:    "&lt;!HERE&gt;",
		},
		{
			name:        "a fence terminator",
			accelerator: "h100```",
			wantGone:    []string{"h100```"},
			wantSeen:    "H100'''",
		},
		{
			name:        "a bidirectional override",
			accelerator: "h100\u202efail",
			wantGone:    []string{"\u202e"},
			wantSeen:    "H100FAIL",
		},
		{
			name:        "a zero-width joiner",
			accelerator: "h100\u200bx",
			wantGone:    []string{"\u200b"},
			wantSeen:    "H100X",
		},
		{
			name:        "a forged row",
			accelerator: "h100\nforged-lane/training  EKS / H100  pass",
			wantGone:    []string{"\nforged-lane", "\nFORGED-LANE"},
			wantSeen:    "FORGED-LANE/TRAINING",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := decodeSlack(t, mustPayload(t, Report{
				GeneratedAt: "2026-12-02T10:00:00Z",
				Summary:     Summary{Total: 1, Fail: 1},
				Lanes: []Lane{{
					ID: "aws-h100/training", Status: StatusFail,
					Service: "EKS", Accelerator: tt.accelerator,
				}},
			}))
			for _, gone := range tt.wantGone {
				if strings.Contains(text, gone) {
					t.Errorf("digest still carries %q:\n%s", gone, text)
				}
			}
			if !strings.Contains(text, tt.wantSeen) {
				t.Errorf("digest is missing the neutralized form %q:\n%s", tt.wantSeen, text)
			}
			// Whatever the cell held, it stays one row inside one fence.
			if rows := tableRows(t, text); len(rows) != 1 {
				t.Errorf("hostile accelerator produced %d rows, want 1:\n%s", len(rows), text)
			}
		})
	}
}

// Column width is the widest cell, so one unbounded value pads every row to
// its width. Past Slack's message limit the post is rejected outright, or
// truncated past the elision summary and the dashboard link — a whole-digest
// failure caused by one lane's registry label.
func TestSlackPayloadBoundsAWideCell(t *testing.T) {
	r := sampleReport()
	r.Lanes[0].Accelerator = strings.Repeat("h", 4000)
	payload, err := SlackPayload(r, "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	text := decodeSlack(t, payload)

	for i, line := range tableRows(t, text) {
		if n := len([]rune(line)); n > 4*maxCellRunes {
			t.Errorf("row %d is %d runes wide; one cell widened the whole table", i, n)
		}
	}
	// The tail is what a reader needs most when something is wrong.
	if !strings.Contains(text, "<https://example.invalid/page|full dashboard>") {
		t.Errorf("the dashboard link did not survive a wide cell\ngot: %s", text[:200])
	}
	if n := len([]rune(text)); n > 4000 {
		t.Errorf("digest is %d runes; a bounded table cannot reach that", n)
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
	text := decodeSlack(t, mustPayload(t, r))
	if strings.Contains(text, "green") {
		t.Errorf("digest called a running-only day green\ngot: %s", text)
	}
	if !strings.Contains(text, "1 still running") {
		t.Errorf("digest does not report the running lane\ngot: %s", text)
	}
	if !strings.Contains(text, "aws-h100/training") {
		t.Errorf("running lane was not listed\ngot: %s", text)
	}
}

// A lane carries both of its registry fields or neither. Neither renders as
// an em dash, so a row missing its metadata reads as absent rather than as a
// malformed "/" cell.
func TestSlackPayloadRendersAMissingTargetAsAnEmDash(t *testing.T) {
	text := decodeSlack(t, mustPayload(t, Report{
		GeneratedAt: "2026-12-02T10:00:00Z",
		Summary:     Summary{Total: 1, Fail: 1},
		Lanes:       []Lane{{ID: "mystery/training", Status: StatusFail}},
	}))
	// On the row, not on the whole message: the headline carries an em dash
	// of its own ("Nightly UAT — ..."), so a message-wide assertion would
	// pass even if the target cell came out empty.
	rows := tableRows(t, text)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1\ngot: %s", len(rows), text)
	}
	cell := strings.TrimPrefix(rows[0], "mystery/training")
	if !strings.Contains(cell, "—") {
		t.Errorf("target cell is %q, want an em dash", cell)
	}
	if strings.Contains(cell, "/") {
		t.Errorf("target cell %q rendered a bare separator", cell)
	}
}

// Slack decodes `&amp;` back to `&` before displaying it, so a column padded
// to the width of the ESCAPED text renders short by one position per entity.
// Widths are therefore measured on the text a reader sees.
func TestSlackPayloadPadsToDisplayWidthNotEscapedWidth(t *testing.T) {
	rows := tableRows(t, decodeSlack(t, mustPayload(t, Report{
		GeneratedAt: "2026-12-02T10:00:00Z",
		Summary:     Summary{Total: 2, Fail: 2},
		Lanes: []Lane{
			{ID: "aws&gcp/training", Status: StatusFail, Service: "EKS", Accelerator: "h100"},
			{ID: "a-much-longer-lane/training", Status: StatusFail, Service: "EKS", Accelerator: "h100"},
		},
	})))
	want := statusColumn(t, displayed(rows[0]))
	if got := statusColumn(t, displayed(rows[1])); got != want {
		t.Errorf("status column at rune %d, want %d: an escaped entity cost the row its padding\nrows: %q", got, want, rows)
	}
}

// displayed undoes mrkdwn escaping, which is what Slack does before laying the
// row out. Column alignment is a property of that text, not of the wire form.
func displayed(line string) string {
	r := strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&")
	return r.Replace(line)
}

// The lane identifier is the one field of this message that is data, and a
// code fence is not a sanitizer: Slack reads `<...>` as control syntax, so an
// unescaped `<!here>` would ping the whole channel on every digest.
func TestSlackPayloadEscapesMrkdwnControlCharacters(t *testing.T) {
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := decodeSlack(t, mustPayload(t, Report{
				GeneratedAt: "2026-12-02T10:00:00Z",
				Summary:     Summary{Total: 1, Fail: 1},
				Lanes:       []Lane{{ID: tt.id, Status: StatusFail}},
			}))
			if tt.wantGone != "" && strings.Contains(text, tt.wantGone) {
				t.Errorf("digest still carries %q:\n%s", tt.wantGone, text)
			}
			if !strings.Contains(text, tt.wantSeen) {
				t.Errorf("digest is missing the escaped form %q:\n%s", tt.wantSeen, text)
			}
		})
	}
}

// The table is newline-separated, so the payload is only postable because the
// text is JSON-encoded rather than interpolated into the workflow's shell.
func TestSlackPayloadEncodesTheTableAsOneJSONString(t *testing.T) {
	payload := mustPayload(t, sampleReport())
	if strings.Contains(string(payload), "\n") {
		t.Errorf("payload carries a raw newline, which would break the POST body:\n%s", payload)
	}
	if rows := tableRows(t, decodeSlack(t, payload)); len(rows) != 3 {
		t.Errorf("decoded payload lost its rows: %v", rows)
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
