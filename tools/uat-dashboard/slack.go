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
	"unicode"

	"aicr.run/pkg/errors"
)

// maxLaneRunes bounds a lane identifier named in the headline, so a malformed
// registry row cannot push the dashboard link off the end of the line.
const maxLaneRunes = 48

// slackHeadlineLaneCap bounds how many lanes the headline names. The page
// lists every lane; the headline only says where to look first.
const slackHeadlineLaneCap = 5

type slackMessage struct {
	Text        string `json:"text"`
	UnfurlLinks bool   `json:"unfurl_links"`
	UnfurlMedia bool   `json:"unfurl_media"`
}

// SlackPayload renders the daily digest as a ready-to-POST incoming-webhook
// body: one headline line that counts the lanes, names those needing
// attention, and links the page, which carries the lane table.
//
// No attachment carries the table. Slack folds attachment text only past 700
// characters or 5 line breaks, and a folded attachment still shows its first
// lines, so the table would have made a bad night's post several lines tall.
//
// The JSON is encoded here rather than interpolated in the workflow's shell so
// a lane identifier containing a quote cannot produce a malformed request — or
// forge message structure.
//
// Healthy days still post. A digest that appears only on failure trains the
// channel to read silence as "no news", which is indistinguishable from the
// dashboard itself having broken — the same blindness this replaces.
func SlackPayload(r Report, pageURL string) ([]byte, error) {
	var b strings.Builder

	date := r.GeneratedAt
	if i := strings.Index(date, "T"); i > 0 {
		date = date[:i]
	}

	// A lane still running is not a green lane. Counting only failures and
	// silence would let one in-progress lane print "all 0 lanes green",
	// which is the most misleading sentence this digest could carry.
	attention := r.Summary.Fail + r.Summary.NoRun + r.Summary.InProgress
	if attention == 0 {
		fmt.Fprintf(&b, "Nightly UAT — %s: all %d lanes green", date, r.Summary.Pass)
		if r.Summary.OptedOut > 0 {
			fmt.Fprintf(&b, " (%d opted out)", r.Summary.OptedOut)
		}
	} else {
		fmt.Fprintf(&b, "Nightly UAT — %s: %d/%d lanes passing, %d failing, %d not reporting",
			date, r.Summary.Pass, r.Summary.Total-r.Summary.OptedOut,
			r.Summary.Fail, r.Summary.NoRun)
		if r.Summary.InProgress > 0 {
			fmt.Fprintf(&b, ", %d still running", r.Summary.InProgress)
		}
		if named := attentionLanes(r.Lanes); named != "" {
			fmt.Fprintf(&b, " · %s", named)
		}
	}

	if pageURL != "" {
		fmt.Fprintf(&b, " · <%s|full dashboard>", pageURL)
	}

	payload, err := json.Marshal(slackMessage{Text: b.String()})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode Slack payload", err)
	}
	return payload, nil
}

// attentionLanes names the lanes someone has to act on, in page order, with
// their status, up to slackHeadlineLaneCap of them.
func attentionLanes(lanes []Lane) string {
	var named []string
	more := 0
	for _, l := range lanes {
		if !needsAttention(l.Status) {
			continue
		}
		if len(named) == slackHeadlineLaneCap {
			more++
			continue
		}
		named = append(named, laneText(truncate(l.ID, maxLaneRunes))+" "+statusLabel(l.Status))
	}
	if more > 0 {
		named = append(named, fmt.Sprintf("+%d more", more))
	}
	return strings.Join(named, ", ")
}

// needsAttention reports whether a lane is one someone has to act on.
func needsAttention(status string) bool {
	return status == StatusFail || status == StatusNoRun || status == StatusInProgress
}

// laneText prepares a lane identifier for the headline: control characters
// and backticks out, mrkdwn control syntax escaped. A newline would split the
// headline and a backtick would open a code span, neither of which
// escapeMrkdwn addresses.
func laneText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '`':
			return '\''
		case unicode.Is(unicode.Cc, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			// Format characters, which is where the bidirectional overrides
			// live. One of those reorders the glyphs AFTER it on the line, so
			// a lane could read as carrying another lane's status in any
			// client that honors them.
			return -1
		default:
			return r
		}
	}, s)
	return escapeMrkdwn(s)
}

// statusLabel reuses the page's glyph table, so the two surfaces cannot drift
// into describing the same status differently.
func statusLabel(status string) string {
	if mark, ok := statusMark[status]; ok {
		return mark
	}
	return status
}

// escapeMrkdwn neutralizes the three characters Slack treats as control
// syntax. Order matters: & must be replaced first, or the entities written by
// the later replacements would themselves be escaped.
func escapeMrkdwn(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return strings.ReplaceAll(s, ">", "&gt;")
}
