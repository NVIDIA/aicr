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
	"bytes"
	"html"
	"regexp"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	goldmarkhtml "github.com/yuin/goldmark/renderer/html"
)

func TestEscapeDetail(t *testing.T) {
	tests := []struct {
		name  string
		in    string
		quote string
		cell  string // defaults to quote
	}{
		{name: "span is untouched", in: "value `<missing> &amp; [x](y)` <b>",
			quote: "value `<missing> &amp; [x](y)` &lt;b&gt;"},
		{name: "span closes on the same length only", in: "``a ` <b>`` <b>", quote: "``a ` <b>`` &lt;b&gt;"},
		{name: "unmatched backtick", in: "a ` <img src=x> [x](http://y)",
			quote: "a ` &lt;img src=x&gt; [x]\\(http://y)"},
		{name: "unmatched run before a span", in: "`` <a> `<b>` <c>", quote: "`` &lt;a&gt; `<b>` &lt;c&gt;"},
		{name: "escaped backtick opens nothing", in: "\\`<img>`", quote: "\\`&lt;img&gt;`"},
		{name: "two backslashes do not escape it", in: "\\\\`<img>`", quote: "\\\\`<img>`"},
		{name: "backslash does not escape the closer", in: "`a\\` <b>", quote: "`a\\` &lt;b&gt;"},
		{name: "newlines", in: "`a\nb`\n<c>", quote: "`a b` &lt;c&gt;"},
		{name: "pipe in a span", in: "`a|<b>` c|d", quote: "`a|<b>` c\\|d", cell: "`a\\|<b>` c\\|d"},
		{name: "escaped pipe in a span", in: "`a\\|<b>`", quote: "`a\\|<b>`", cell: "`a\\\\\\|&lt;b&gt;`"},
		// GitHub's bare-URL autolink runs over a backtick that touches it.
		{name: "backtick touching a URL", in: "see http://x`a <img>` `<b>`",
			quote: "see http://x`a &lt;img&gt;` `&lt;b&gt;`"},
		{name: "backtick touching a www link", in: "WWW.x`<img>`", quote: "WWW.x`&lt;img&gt;`"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := escapeDetail(tt.in, false); got != tt.quote {
				t.Errorf("quote: escapeDetail(%q) = %q, want %q", tt.in, got, tt.quote)
			}
			want := tt.cell
			if want == "" {
				want = tt.quote
			}
			if got := escapeDetail(tt.in, true); got != want {
				t.Errorf("cell: escapeDetail(%q) = %q, want %q", tt.in, got, want)
			}
		})
	}
}

// The rendered detail shows its original text, in the step table and in the
// cause quote, and carries no element taken from it. A case with no shown text
// is checked for elements only.
func TestRenderMarkdown_DetailAsRendered(t *testing.T) {
	gfm := goldmark.New(goldmark.WithExtensions(extension.GFM),
		goldmark.WithRendererOptions(goldmarkhtml.WithUnsafe()))
	tags := regexp.MustCompile(`<[^>]*>`)
	tests := []struct{ name, detail, shown string }{
		{"entity-like value in a span", "unexpected value `<missing>`", "unexpected value <missing>"},
		{"entity in a span", "got `&lt;x&gt; &`", "got &lt;x&gt; &"},
		{"pipe in a span", "got `a|<b>` or c|d", "got a|<b> or c|d"},
		{"html and link outside spans", "<img src=x> [x](http://y)", "<img src=x> [x](http://y)"},
		{"unmatched backtick", "a ` <img src=x> [x](z)", "a ` <img src=x> [x](z)"},
		{"escaped backtick", "\\`<img src=x>`", "`<img src=x>`"},
		// goldmark, unlike GitHub, still reads a span here and so shows the
		// entities of the fallback escaping.
		{"backtick touching a URL", "http://h`a <img src=x>`", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var out bytes.Buffer
			md := RenderMarkdown(&VerifyResult{
				Exit:         ExitInvalid,
				FailureCause: &FailureCause{Class: CauseIntegrity, Detail: tt.detail},
				Steps:        []StepResult{{Step: stepRecount, Name: "results-recount", Status: StepFailed, Detail: tt.detail}},
			})
			if err := gfm.Convert([]byte(md), &out); err != nil {
				t.Fatalf("Convert: %v", err)
			}
			rendered := out.String()
			if strings.Contains(rendered, "<img") || strings.Contains(rendered, "<b>") ||
				strings.Contains(rendered, `href="z"`) {

				t.Errorf("detail produced an element:\n%s", rendered)
			}
			if tt.shown == "" {
				return
			}
			text := html.UnescapeString(tags.ReplaceAllString(rendered, ""))
			if n := strings.Count(text, tt.shown); n != 2 {
				t.Errorf("text shows %q %d times, want 2 (cell and quote):\n%s\n%s", tt.shown, n, md, rendered)
			}
		})
	}
}

// A detail can carry text from a bundle that is not trusted, so escaping it
// stays linear in the number of code spans. As TestClassifyScalesLinearly does,
// it compares the best of three alternating runs at n and 4n spans, so machine
// speed and steady load cancel: linear measures about 4x and quadratic about
// 16x. The GC is held off so no collection lands in one run alone.
func TestEscapeDetailScalesLinearly(t *testing.T) {
	const (
		minRun   = 2 * time.Millisecond
		maxN     = 1 << 17
		maxRatio = 10.0
	)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	timeEscape := func(in string) time.Duration {
		runtime.GC()
		start := time.Now()
		escapeDetail(in, true)
		return time.Since(start)
	}
	// No space, so every span belongs to one ever longer token.
	const span = "`a`,"
	n := 1 << 12
	for timeEscape(strings.Repeat(span, n)) < minRun && n < maxN {
		n *= 2
	}
	small, large := strings.Repeat(span, n), strings.Repeat(span, 4*n)
	best := [2]time.Duration{time.Hour, time.Hour}
	for range 3 {
		best[0] = min(best[0], timeEscape(small))
		best[1] = min(best[1], timeEscape(large))
	}
	ratio := float64(best[1]) / float64(best[0])
	t.Logf("n=%d: %v, 4n: %v, ratio %.1f", n, best[0], best[1], ratio)
	if ratio >= maxRatio {
		t.Errorf("escaping %d spans took %.1fx as long as %d (%v against %v), want under %.0fx",
			4*n, ratio, n, best[1], best[0], maxRatio)
	}
	if got := escapeDetail(large, false); got != large {
		t.Error("spans were not kept as written")
	}
}
