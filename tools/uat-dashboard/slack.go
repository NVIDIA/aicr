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
	"unicode/utf8"

	"aicr.run/pkg/errors"
)

// slackLaneCap bounds how many lane rows the digest carries. The table is the
// message, so the cap is not an editorial choice about what deserves a line;
// it only stops a registry that grew unexpectedly from producing a post no
// one can scroll past. The page carries any remainder.
const slackLaneCap = 24

// maxCellRunes bounds one table cell. Column width is the widest cell, so an
// unbounded value does not merely widen its own row — it pads EVERY row to
// that width. `accelerator` carries no charset or length rule in the
// reservation registry, so one long label could push the post past Slack's
// message limit and cost the whole digest its delivery, or its trailing
// elision summary and dashboard link. With the row cap, this bounds the table
// at roughly 24 x (2 x 48) characters.
const maxCellRunes = 48

// slackHeadlineLaneCap bounds how many lanes the headline names. The table
// carries every lane; the headline only says where to look first.
const slackHeadlineLaneCap = 5

type slackAttachment struct {
	Color    string   `json:"color,omitempty"`
	Text     string   `json:"text"`
	MrkdwnIn []string `json:"mrkdwn_in"`
}

type slackMessage struct {
	Text        string            `json:"text"`
	Attachments []slackAttachment `json:"attachments,omitempty"`
	UnfurlLinks bool              `json:"unfurl_links"`
	UnfurlMedia bool              `json:"unfurl_media"`
}

// SlackPayload renders the daily digest as a ready-to-POST incoming-webhook
// body: a one-line headline, and on a day with a lane needing attention, the
// lane table in an attachment, whose text Slack folds behind "Show more".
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

	// In the headline, not after the table: Slack renders no link syntax
	// inside a code block, and the folded table would hide a link below it.
	if pageURL != "" {
		fmt.Fprintf(&b, " · <%s|full dashboard>", pageURL)
	}

	msg := slackMessage{Text: b.String()}
	if attention > 0 {
		if table := foldedTable(r.Lanes); table != "" {
			color := "warning"
			if r.Summary.Fail > 0 {
				color = "danger"
			}
			msg.Attachments = []slackAttachment{{Color: color, Text: table, MrkdwnIn: []string{"text"}}}
		}
	}

	payload, err := json.Marshal(msg)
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
		named = append(named, cellText(truncate(l.ID, maxCellRunes))+" "+statusLabel(l.Status))
	}
	if more > 0 {
		named = append(named, fmt.Sprintf("+%d more", more))
	}
	return strings.Join(named, ", ")
}

// foldedTable is the attachment text: the fenced lane table, then what the
// row cap elided.
//
// Lane order is the page's own, not a digest-specific ranking: the two
// surfaces are read side by side, and a reader who finds a lane in one
// expects the same position in the other.
func foldedTable(lanes []Lane) string {
	var b strings.Builder
	rows, elided := capRows(lanes, slackLaneCap)
	if len(rows) > 0 {
		b.WriteString("```\n")
		b.WriteString(laneTable(rows))
		b.WriteString("```")
	}
	if len(elided) > 0 {
		fmt.Fprintf(&b, "\n…and %d more (%s)", len(elided), elidedSummary(elided))
	}
	return strings.TrimPrefix(b.String(), "\n")
}

// laneTable renders the page's first three columns — lane, service / GPU,
// status — as fixed-width rows.
//
// Slack has no table markup, so the columns are padded here and the block is
// fenced, a code fence being the only element Slack renders monospaced. The
// status glyph is last on every line because an emoji is not one cell wide:
// a column padded after it would not line up.
func laneTable(lanes []Lane) string {
	type row struct{ lane, target, status string }

	rows := make([]row, 0, len(lanes))
	laneWidth, targetWidth := 0, 0
	for _, l := range lanes {
		r := row{
			lane:   truncate(l.ID, maxCellRunes),
			target: truncate(target(l), maxCellRunes),
			status: statusLabel(l.Status),
		}
		laneWidth = max(laneWidth, utf8.RuneCountInString(r.lane))
		targetWidth = max(targetWidth, utf8.RuneCountInString(r.target))
		rows = append(rows, r)
	}

	// Measured unescaped, escaped on the way out. Slack decodes the entities
	// before display, so a column padded to the width of `&amp;` would render
	// four positions short of every other row.
	//
	// Both cells are data from the reservation registry, bounded above by
	// maxCellRunes, and a code fence is not a sanitizer. The lane identifier is constrained by the registry's
	// own name pattern, but the Service / GPU cell carries `accelerator`,
	// which the registry checks only for non-emptiness — so the cell can hold
	// a backtick that closes this fence, or a newline that forges a row.
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s  %s  %s\n",
			cellText(pad(r.lane, laneWidth)),
			cellText(pad(r.target, targetWidth)),
			r.status)
	}
	return b.String()
}

// capRows splits the lanes into what the digest prints and what it elides.
//
// Rows are taken from the lanes needing no action first. The page groups
// healthy lanes ahead of broken ones, so cutting the tail would keep every
// green row and elide exactly the rows this digest exists to carry. Both
// halves keep page order.
func capRows(lanes []Lane, limit int) (kept, elided []Lane) {
	if len(lanes) <= limit {
		return lanes, nil
	}
	drop := make(map[int]bool, len(lanes)-limit)
	budget := len(lanes) - limit
	for i := len(lanes) - 1; i >= 0 && budget > 0; i-- {
		if !needsAttention(lanes[i].Status) {
			drop[i] = true
			budget--
		}
	}
	// The attention rows alone exceed the cap. Cut them from the tail too:
	// an unscrollable post is worse than a truncated one, and the count says
	// what is missing.
	for i := len(lanes) - 1; i >= 0 && budget > 0; i-- {
		if !drop[i] {
			drop[i] = true
			budget--
		}
	}
	for i, l := range lanes {
		if drop[i] {
			elided = append(elided, l)
			continue
		}
		kept = append(kept, l)
	}
	return kept, elided
}

// elidedSummary names the statuses that were cut, so "…and 12 more" cannot be
// read as "12 more of whatever you were already looking at".
func elidedSummary(elided []Lane) string {
	counted := make(map[string]int, len(elided))
	for _, l := range elided {
		counted[l.Status]++
	}
	var parts []string
	for _, status := range []string{StatusPass, StatusFail, StatusNoRun, StatusInProgress, StatusOptedOut} {
		if n := counted[status]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, status))
		}
	}
	return strings.Join(parts, ", ")
}

// needsAttention reports whether a lane is one someone has to act on. It is
// the inverse of "safe to elide".
func needsAttention(status string) bool {
	return status == StatusFail || status == StatusNoRun || status == StatusInProgress
}

// cellText prepares one table cell for the wire: control characters and
// backticks out, mrkdwn control syntax escaped. A newline in a cell would
// forge a row boundary and a backtick run would close the fence, neither of
// which escapeMrkdwn addresses.
func cellText(s string) string {
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '`':
			return '\''
		case unicode.Is(unicode.Cc, r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			// Format characters, which is where the bidirectional overrides
			// live. One of those reorders the glyphs AFTER it on the line, so
			// a label could make a lane's row read as another lane's status
			// in any client that honors them. They are dropped rather than
			// spaced: a width this cell never asked for is still a lie about
			// the column.
			return -1
		default:
			return r
		}
	}, s)
	return escapeMrkdwn(s)
}

// target is the page's "Service / GPU" cell. A lane carries both or neither,
// but neither is rendered as an em dash rather than a bare separator, so a
// registry row missing its metadata reads as absent instead of malformed.
func target(l Lane) string {
	if l.Service == "" && l.Accelerator == "" {
		return "—"
	}
	return fmt.Sprintf("%s / %s", l.Service, strings.ToUpper(l.Accelerator))
}

// statusLabel reuses the page's glyph table, so the two surfaces cannot drift
// into describing the same status differently.
func statusLabel(status string) string {
	if mark, ok := statusMark[status]; ok {
		return mark
	}
	return status
}

// pad right-pads to a rune width. len() would count UTF-8 bytes, which is the
// wrong unit for a column: one multi-byte rune in a lane name would shorten
// every row below it.
func pad(s string, width int) string {
	if n := width - utf8.RuneCountInString(s); n > 0 {
		return s + strings.Repeat(" ", n)
	}
	return s
}

// escapeMrkdwn neutralizes the three characters Slack treats as control
// syntax. Order matters: & must be replaced first, or the entities written by
// the later replacements would themselves be escaped.
func escapeMrkdwn(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return strings.ReplaceAll(s, ">", "&gt;")
}
