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

// slackLaneCap bounds how many lane lines the digest carries. A channel post
// longer than a screen is scrolled past rather than read; past the cap the
// message says how many more there are and links the page.
const slackLaneCap = 8

// SlackPayload renders the daily digest as a ready-to-POST incoming-webhook
// body.
//
// The JSON is encoded here rather than interpolated in the workflow's shell so
// a lane note or a failure detail containing a quote cannot produce a
// malformed request — or forge message structure.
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
	}

	// Failing lanes before silent ones: a failure has a run to open, while a
	// no-run needs someone to go looking, and the first is the cheaper start.
	var attn []Lane
	for _, want := range []string{StatusFail, StatusNoRun, StatusInProgress} {
		for _, l := range r.Lanes {
			if l.Status == want {
				attn = append(attn, l)
			}
		}
	}
	for i, l := range attn {
		if i == slackLaneCap {
			fmt.Fprintf(&b, "\n…and %d more", len(attn)-i)
			break
		}
		b.WriteString("\n• ")
		b.WriteString(laneLine(l))
	}

	if pageURL != "" {
		fmt.Fprintf(&b, "\n<%s|full dashboard>", pageURL)
	}

	payload, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: b.String()})
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "encode Slack payload", err)
	}
	return payload, nil
}

// escapeMrkdwn neutralizes the three characters Slack treats as control
// syntax. Order matters: & must be replaced first, or the entities written by
// the later replacements would themselves be escaped.
func escapeMrkdwn(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return strings.ReplaceAll(s, ">", "&gt;")
}

func laneLine(l Lane) string {
	var b strings.Builder
	b.WriteString(l.ID)
	b.WriteString(" — ")
	b.WriteString(l.Status)
	// Detail and Note are the only free text in the digest: a failing step
	// name from a workflow, and a human-written annotation. Both go through
	// mrkdwn escaping, because Slack reads `<...>` as control syntax — an
	// unescaped `<!here>` in a lane note would ping the channel on every
	// digest, and `<url|text>` would render a link whose visible text says
	// something other than where it goes.
	if l.Detail != "" {
		b.WriteString(": ")
		b.WriteString(escapeMrkdwn(l.Detail))
	}
	if l.Note != "" {
		fmt.Fprintf(&b, " (note: %s)", escapeMrkdwn(l.Note))
	}
	if l.LastRun != nil && l.LastRun.URL != "" {
		fmt.Fprintf(&b, " <%s|run>", l.LastRun.URL)
	}
	return b.String()
}
