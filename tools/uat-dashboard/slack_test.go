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

func decodeSlack(t *testing.T, payload []byte) string {
	t.Helper()
	var msg struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("payload is not valid JSON: %v (%s)", err, payload)
	}
	return msg.Text
}

func TestSlackPayloadListsLanesNeedingAttention(t *testing.T) {
	payload, err := SlackPayload(sampleReport(), "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	text := decodeSlack(t, payload)
	for _, want := range []string{
		"azure-h100/inference", "readiness gate: dcgm-exporter",
		"gcp-h100/training", "known CDI void, #4096",
		"<https://example.invalid/page|full dashboard>",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("digest is missing %q\ngot: %s", want, text)
		}
	}
	// Green lanes are summarized, never listed: the digest is read for what
	// needs action.
	if strings.Contains(text, "aws-h100/training") {
		t.Errorf("digest listed a passing lane\ngot: %s", text)
	}
}

// A green day still posts. A digest that appears only on failure trains the
// channel to read silence as "all clear", which is indistinguishable from the
// dashboard itself having broken — the exact blindness this replaces.
func TestSlackPayloadPostsOnAGreenDay(t *testing.T) {
	r := sampleReport()
	r.Lanes = r.Lanes[:1]
	r.Summary = Summary{Total: 1, Pass: 1}
	text := decodeSlack(t, mustPayload(t, r))
	if !strings.Contains(text, "all 1 lanes green") {
		t.Errorf("green digest = %q, want an explicit all-clear", text)
	}
}

// Long failure details and notes are operator-supplied text. Encoding them
// through encoding/json rather than shell interpolation is what stops a quote
// producing a malformed request or forging message structure.
func TestSlackPayloadEscapesQuotesAndNewlines(t *testing.T) {
	r := sampleReport()
	r.Lanes[1].Detail = `readiness "gate" failed` + "\nsecond line"
	text := decodeSlack(t, mustPayload(t, r))
	if !strings.Contains(text, `readiness "gate" failed`) {
		t.Errorf("quoted detail did not survive the round trip: %q", text)
	}
}

func TestSlackPayloadCapsTheLaneList(t *testing.T) {
	r := sampleReport()
	r.Lanes = nil
	for i := 0; i < slackLaneCap+4; i++ {
		r.Lanes = append(r.Lanes, Lane{
			ID: "lane-" + string(rune('a'+i)) + "/training", Status: StatusFail,
		})
	}
	r.Summary = Summary{Total: len(r.Lanes), Fail: len(r.Lanes)}
	text := decodeSlack(t, mustPayload(t, r))
	if strings.Count(text, "\n• ") != slackLaneCap {
		t.Errorf("listed %d lanes, want the %d cap\ngot: %s",
			strings.Count(text, "\n• "), slackLaneCap, text)
	}
	if !strings.Contains(text, "…and 4 more") {
		t.Errorf("capped digest does not say how many were elided\ngot: %s", text)
	}
}

// Failures sort before silent lanes: a failure has a run to open, which is the
// cheaper place to start.
func TestSlackPayloadOrdersFailuresBeforeNoRuns(t *testing.T) {
	text := decodeSlack(t, mustPayload(t, sampleReport()))
	fail := strings.Index(text, "azure-h100/inference")
	noRun := strings.Index(text, "gcp-h100/training")
	if fail < 0 || noRun < 0 || fail > noRun {
		t.Errorf("want the failing lane before the no-run lane\ngot: %s", text)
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

// A lane still running is not a green lane. Counting only failures and
// silence let one in-progress lane print "all 0 lanes green", which is the
// most misleading sentence this digest could carry.
func TestSlackPayloadDoesNotCallARunningLaneGreen(t *testing.T) {
	r := Report{
		GeneratedAt: "2026-12-02T10:00:00Z",
		Summary:     Summary{Total: 1, InProgress: 1},
		Lanes: []Lane{{
			ID: "aws-h100/training", Status: StatusInProgress, Detail: "run in progress",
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

// Detail and Note are the only free text in the digest, and Slack reads
// `<...>` as control syntax. An unescaped `<!here>` in a lane note would ping
// the whole channel on every digest, and `<url|text>` would render a link
// whose visible text says something other than where it goes.
func TestSlackPayloadEscapesMrkdwnControlCharacters(t *testing.T) {
	tests := []struct {
		name     string
		lane     Lane
		wantGone string
		wantSeen string
	}{
		{
			name: "a channel ping in a note",
			lane: Lane{ID: "aws-h100/training", Status: StatusFail,
				Note: "paging <!here> until this is triaged"},
			wantGone: "<!here>",
			wantSeen: "&lt;!here&gt;",
		},
		{
			name: "a disguised link in a note",
			lane: Lane{ID: "aws-h100/training", Status: StatusFail,
				Note: "<https://example.invalid/evil|the run>"},
			wantGone: "|the run>",
			wantSeen: "&lt;https://example.invalid/evil|the run&gt;",
		},
		{
			name: "an ampersand in a failing step name",
			lane: Lane{ID: "aws-h100/training", Status: StatusFail,
				Detail: "Build & push failed"},
			wantSeen: "Build &amp; push failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			payload, err := SlackPayload(Report{
				GeneratedAt: "2026-12-02T10:00:00Z",
				Summary:     Summary{Total: 1, Fail: 1},
				Lanes:       []Lane{tt.lane},
			}, "")
			if err != nil {
				t.Fatalf("SlackPayload: %v", err)
			}
			var got struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(payload, &got); err != nil {
				t.Fatalf("payload is not valid JSON: %v", err)
			}
			if tt.wantGone != "" && strings.Contains(got.Text, tt.wantGone) {
				t.Errorf("digest still carries %q:\n%s", tt.wantGone, got.Text)
			}
			if !strings.Contains(got.Text, tt.wantSeen) {
				t.Errorf("digest is missing the escaped form %q:\n%s", tt.wantSeen, got.Text)
			}
		})
	}
}

// Escaping must not reach the links the digest builds itself, or every run
// link would render as literal text.
func TestSlackPayloadKeepsItsOwnLinksIntact(t *testing.T) {
	payload, err := SlackPayload(Report{
		GeneratedAt: "2026-12-02T10:00:00Z",
		Summary:     Summary{Total: 1, Fail: 1},
		Lanes: []Lane{{
			ID: "aws-h100/training", Status: StatusFail,
			LastRun: &RunRef{ID: "1", URL: "https://example.invalid/1"},
		}},
	}, "https://example.invalid/page")
	if err != nil {
		t.Fatalf("SlackPayload: %v", err)
	}
	// Decoded, not raw: Go's JSON encoder writes < and > as \u003c / \u003e,
	// which Slack unescapes on receipt. The assertion belongs on the text
	// Slack will actually render.
	text := decodeSlack(t, payload)
	for _, want := range []string{"<https://example.invalid/1|run>", "<https://example.invalid/page|full dashboard>"} {
		if !strings.Contains(text, want) {
			t.Errorf("payload is missing the link %q:\n%s", want, text)
		}
	}
}
