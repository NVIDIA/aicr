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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"
)

func jobWith(steps ...Step) Job {
	return Job{Name: "aws (training)", Conclusion: "failure", DatabaseID: 7, Steps: steps}
}

func TestClassify(t *testing.T) {
	tests := []struct {
		name       string
		detail     *Detail
		wantDetail string
		wantSignal string
	}{
		{
			name:       "no detail available",
			detail:     nil,
			wantDetail: "",
			wantSignal: SignalAmbiguous,
		},
		{
			name: "bring-up failure is infra, not a product regression",
			detail: &Detail{Jobs: []Job{jobWith(
				Step{Name: "Bringup Infra", Conclusion: "failure"},
			)}},
			wantDetail: "bringup infra failed",
			wantSignal: SignalInfra,
		},
		{
			name: "buildx setup failure is infra",
			detail: &Detail{Jobs: []Job{jobWith(
				Step{Name: "Set up Docker Buildx", Conclusion: "failure"},
			)}},
			wantDetail: "set up docker buildx failed",
			wantSignal: SignalInfra,
		},
		{
			name: "validate failure is product signal",
			detail: &Detail{Jobs: []Job{jobWith(
				Step{Name: "UAT - validate (phase all)", Conclusion: "failure"},
			)}},
			wantDetail: "validate (phase all) failed",
			wantSignal: SignalProduct,
		},
		{
			// Post-#2630 the install step is apply-only, so a failure there is
			// a helmfile/Argo problem, not necessarily the product's.
			name: "apply-only install failure is ambiguous",
			detail: &Detail{Jobs: []Job{jobWith(
				Step{Name: "UAT - install (helmfile apply)", Conclusion: "failure"},
				Step{Name: "UAT - readiness gate", Conclusion: "skipped"},
			)}},
			wantDetail: "install (apply) failed",
			wantSignal: SignalAmbiguous,
		},
		{
			// Pre-#2630 the one step covered apply AND the readiness gate, so
			// the step name alone cannot attribute the failure to either.
			name: "legacy combined install step stays ambiguous",
			detail: &Detail{Jobs: []Job{jobWith(
				Step{Name: "UAT - install (helmfile apply + readiness gate)", Conclusion: "failure"},
			)}},
			wantDetail: "install (legacy apply+readiness)",
			wantSignal: SignalAmbiguous,
		},
		{
			name: "successful job is not classified",
			detail: &Detail{Jobs: []Job{{
				Name: "aws (training)", Conclusion: "success",
				Steps: []Step{{Name: "UAT - validate", Conclusion: "failure"}},
			}}},
			wantDetail: "",
			wantSignal: SignalAmbiguous,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			detail, signal := Classify(tt.detail)
			if detail != tt.wantDetail {
				t.Errorf("detail = %q, want %q", detail, tt.wantDetail)
			}
			if signal != tt.wantSignal {
				t.Errorf("signal = %q, want %q", signal, tt.wantSignal)
			}
		})
	}
}

// The readiness annotation names the validators that never converged, which is
// the single most useful thing the Detail column can carry.
func TestClassifyUsesTheReadinessAnnotation(t *testing.T) {
	d := &Detail{
		Jobs: []Job{jobWith(Step{Name: "UAT - readiness gate", Conclusion: "failure"})},
		Annotations: map[string][]Annotation{
			"7": {{Title: readinessAnnotationTitle, Message: "nvsentinel, dcgm-exporter: not ready\nattempt 6"}},
		},
	}
	detail, signal := Classify(d)
	if !strings.Contains(detail, "nvsentinel, dcgm-exporter") {
		t.Errorf("detail = %q, want the annotated validators", detail)
	}
	// Only the first line: the rest is attempt noise that would blow out the
	// table cell.
	if strings.Contains(detail, "attempt 6") {
		t.Errorf("detail = %q, want only the annotation's first line", detail)
	}
	if signal != SignalProduct {
		t.Errorf("signal = %q, want %q", signal, SignalProduct)
	}
}

func TestClassifyReadinessWithoutAnnotationStillReportsProduct(t *testing.T) {
	d := &Detail{Jobs: []Job{jobWith(Step{Name: "UAT - readiness gate", Conclusion: "failure"})}}
	detail, signal := Classify(d)
	if detail != "readiness gate did not converge" {
		t.Errorf("detail = %q, want the fallback", detail)
	}
	if signal != SignalProduct {
		t.Errorf("signal = %q, want %q", signal, SignalProduct)
	}
}

// A teardown that fails after validate already failed must not downgrade the
// run to infra noise — the product failure is the one worth acting on.
func TestClassifyPrefersProductSignalOverInfra(t *testing.T) {
	d := &Detail{Jobs: []Job{jobWith(
		Step{Name: "UAT - validate", Conclusion: "failure"},
		Step{Name: "Destroy Cluster", Conclusion: "failure"},
	)}}
	detail, signal := Classify(d)
	if signal != SignalProduct {
		t.Errorf("signal = %q, want %q (detail %q)", signal, SignalProduct, detail)
	}
	if !strings.Contains(detail, "validate failed") {
		t.Errorf("detail = %q, want it to keep the validate failure", detail)
	}
}

// The readiness gate's message runs long enough to push the run link off a
// table row. Truncation must keep the leading validator names, which identify
// the owner.
func TestClassifyTruncatesALongDetail(t *testing.T) {
	long := "expected-resources, gpu-operator, nvsentinel: deployment phase did not pass 2x consecutively within 3600s (last streak 0, 10 attempts, see the readiness log)"
	d := &Detail{
		Jobs: []Job{jobWith(Step{Name: "UAT - readiness gate", Conclusion: "failure"})},
		Annotations: map[string][]Annotation{
			"7": {{Title: readinessAnnotationTitle, Message: long}},
		},
	}
	detail, _ := Classify(d)
	if len([]rune(detail)) > maxDetailLen {
		t.Errorf("detail is %d runes, want at most %d: %q", len([]rune(detail)), maxDetailLen, detail)
	}
	if !strings.HasSuffix(detail, "…") {
		t.Errorf("detail = %q, want a truncation marker", detail)
	}
	if !strings.Contains(detail, "expected-resources, gpu-operator") {
		t.Errorf("detail = %q, want the leading validator names kept", detail)
	}
}

// Truncation counts runes, so a multi-byte character cannot be cut into
// invalid UTF-8.
func TestTruncateIsRuneSafe(t *testing.T) {
	got := truncate(strings.Repeat("é", 200), 10)
	if len([]rune(got)) != 10 {
		t.Errorf("got %d runes, want 10", len([]rune(got)))
	}
	if !utf8.ValidString(got) {
		t.Errorf("truncation produced invalid UTF-8: %q", got)
	}
}

func TestLoadRuns(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "runs.json")
	if err := os.WriteFile(good, []byte(`[
	  {"databaseId": 1, "displayTitle": "UAT aws-h100 training @ main",
	   "conclusion": "success", "status": "completed",
	   "createdAt": "2026-12-02T04:10:00Z", "url": "https://example.invalid/1"}
	]`), 0o600); err != nil {
		t.Fatalf("write runs file: %v", err)
	}
	runs, err := LoadRuns(good)
	if err != nil {
		t.Fatalf("LoadRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].DatabaseID != 1 || runs[0].Conclusion != ConclusionSuccess {
		t.Errorf("got %+v, want the one successful run decoded", runs)
	}

	// A truncated or malformed run list must fail loudly. Treating it as an
	// empty list would silently turn every lane no-run, which reads as an
	// infrastructure outage rather than as the tooling bug it is.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`[{"databaseId":`), 0o600); err != nil {
		t.Fatalf("write bad runs file: %v", err)
	}
	if _, err := LoadRuns(bad); err == nil {
		t.Error("expected an error for a malformed run list, got none")
	}

	if _, err := LoadRuns(filepath.Join(dir, "absent.json")); err == nil {
		t.Error("expected an error for a missing run list, got none")
	}
}

// A detail file that exists but is malformed is a tooling bug and must be
// reported, unlike a missing one, which is expected.
func TestLoadDetailMalformedFileIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "5.json"), []byte("{"), 0o600); err != nil {
		t.Fatalf("write detail: %v", err)
	}
	if _, err := LoadDetail(dir, 5); err == nil {
		t.Error("expected an error for a malformed detail file, got none")
	}
	// A missing one is not an error, and yields an empty detail rather than nil.
	d, err := LoadDetail(dir, 6)
	if err != nil {
		t.Fatalf("missing detail file returned an error: %v", err)
	}
	if d == nil || len(d.Jobs) != 0 {
		t.Errorf("got %+v, want an empty detail", d)
	}
}

// Cutting mid-word ("10 atte…") reads as a rendering bug rather than a
// deliberate elision, so truncate backs up to the last word boundary when one
// is close enough.
func TestTruncateBacksUpToAWordBoundary(t *testing.T) {
	const msg = "expected-resources, gpu-operator, nvsentinel: deployment phase did not pass twice consecutively within 3600 seconds, last streak zero, ten attempts, see the readiness gate log"
	got := truncate(msg, maxDetailLen)
	if len([]rune(got)) > maxDetailLen {
		t.Errorf("got %d runes, want at most %d", len([]rune(got)), maxDetailLen)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("got %q, want a truncation marker", got)
	}
	trimmed := strings.TrimSuffix(got, "…")
	if strings.HasSuffix(trimmed, " ") {
		t.Errorf("got %q, want no trailing space before the marker", got)
	}
	// What was kept must be a prefix of the input that ends on a word
	// boundary: the next character in the input is a space, so no token was
	// cut in half. Trailing punctuation is trimmed, so allow for it.
	stem := strings.TrimRight(trimmed, ",;:-")
	if !strings.HasPrefix(msg, stem) {
		t.Fatalf("kept text %q is not a prefix of the input", stem)
	}
	if rest := msg[len(stem):]; rest != "" && !strings.HasPrefix(rest, " ") && !strings.HasPrefix(rest, ",") {
		t.Errorf("truncation cut mid-word: kept %q, input continues %q", stem, rest[:min(12, len(rest))])
	}
}

// A single token longer than the slack allows still has to be cut, or the
// length guarantee would not hold.
func TestTruncateFallsBackToAHardCut(t *testing.T) {
	got := truncate(strings.Repeat("x", 300), 40)
	if len([]rune(got)) != 40 {
		t.Errorf("got %d runes, want exactly 40", len([]rune(got)))
	}
}

// The step-prefix tables name steps in the per-cloud UAT pipelines. Nothing
// but this test holds them to reality: an earlier version listed "Buildx" and
// "Teardown", which match no step that exists, so the commonest pure-infra
// failure rendered as "ambiguous". A renamed step must fail the suite rather
// than silently degrade the page.
func TestStepPrefixesMatchRealWorkflowSteps(t *testing.T) {
	var steps []string
	for _, wf := range []string{"aws", "gcp", "azure", "kind"} {
		path := filepath.Join("..", "..", ".github", "workflows", "uat-"+wf+".yaml")
		body, err := os.ReadFile(path) //nolint:gosec // repo-relative test fixture
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		for _, line := range strings.Split(string(body), "\n") {
			line = strings.TrimSpace(line)
			if name, ok := strings.CutPrefix(line, "- name: "); ok {
				steps = append(steps, strings.Trim(name, `"'`))
			}
		}
	}
	if len(steps) == 0 {
		t.Fatal("found no step names; the parser or the workflow layout changed")
	}

	matchesSome := func(prefix string) bool {
		for _, s := range steps {
			if strings.HasPrefix(s, prefix) {
				return true
			}
		}
		return false
	}
	for _, group := range []struct {
		name     string
		prefixes []string
	}{
		{"infraStepPrefixes", infraStepPrefixes},
		{"productStepPrefixes", productStepPrefixes},
	} {
		for _, p := range group.prefixes {
			if !matchesSome(p) {
				t.Errorf("%s entry %q matches no step in uat-{aws,gcp,azure,kind}.yaml", group.name, p)
			}
		}
	}
	for _, p := range []string{installStep, readinessStep} {
		if !matchesSome(p) {
			t.Errorf("step constant %q matches no real step", p)
		}
	}
}

// "Build and push validator images" and "Build and push snapshot-agent image"
// compile the main source under test, so a break there is a product break.
// Calling it infra renders "(infra)" on a real regression and sends it to be
// triaged as a runner flake — the misdirection the Detail column exists to
// prevent. These steps must fall through to ambiguous.
func TestClassifyDoesNotCallImageBuildsInfra(t *testing.T) {
	tests := []struct {
		name       string
		step       string
		wantSignal string
	}{
		{"validator images", "Build and push validator images", SignalAmbiguous},
		{"snapshot agent image", "Build and push snapshot-agent image", SignalAmbiguous},
		// The genuine infra steps still classify, so the fix is not just
		// "stop classifying anything".
		{"cluster bring-up", "Bringup Infra (aws)", SignalInfra},
		{"teardown", "Destroy Cluster", SignalInfra},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Detail{Jobs: []Job{{
				Name: "aws (training)", Conclusion: ConclusionFailure, DatabaseID: 1,
				Steps: []Step{{Name: tt.step, Conclusion: ConclusionFailure}},
			}}}
			detail, signal := Classify(d)
			if signal != tt.wantSignal {
				t.Errorf("Classify(%q) signal = %q, want %q", tt.step, signal, tt.wantSignal)
			}
			if detail == "" {
				t.Errorf("Classify(%q) produced no detail", tt.step)
			}
		})
	}
}

// A single token longer than the slack must still be cut, or the cap is not a
// cap. Backing up to a word boundary is only worth it when it discards little.
func TestTruncateWordBoundarySlack(t *testing.T) {
	tests := []struct {
		name string
		in   string
		n    int
		want string
	}{
		{
			// The last space is 3 runes back, well inside the slack, so the
			// cut backs up to it rather than splitting "words".
			name: "backs up to a near word boundary",
			in:   "alpha beta gamma words",
			n:    20,
			want: "alpha beta gamma…",
		},
		{
			// One unbroken token far longer than the slack: there is no
			// boundary close enough, so the hard cut has to stand.
			name: "falls back to a hard cut on a long token",
			in:   strings.Repeat("x", 60),
			n:    20,
			want: strings.Repeat("x", 19) + "…",
		},
		{
			// THE case the cap is for, and the only shape that exercises it:
			// a word boundary exists but is 27 runes back, far outside the
			// slack. Backing up to it would discard almost the whole line to
			// avoid splitting one token, so the hard cut must stand.
			// Without the bound this renders as "ab…".
			name: "ignores a word boundary beyond the slack",
			in:   "ab " + strings.Repeat("x", 40),
			n:    30,
			want: "ab " + strings.Repeat("x", 26) + "…",
		},
		{
			name: "shorter than the cap is untouched",
			in:   "readiness gate failed",
			n:    40,
			want: "readiness gate failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := truncate(tt.in, tt.n); got != tt.want {
				t.Errorf("truncate(%q, %d) = %q, want %q", tt.in, tt.n, got, tt.want)
			}
			if len([]rune(truncate(tt.in, tt.n))) > tt.n {
				t.Errorf("truncate(%q, %d) exceeded the cap", tt.in, tt.n)
			}
		})
	}
}

// os.ReadFile allocates the whole file before anything can check its size.
// The cap turns a runaway input into a named error instead of an OOM, and
// must REJECT rather than truncate: a truncated JSON prefix can still parse
// into a silently partial report.
func TestReadBoundedRejectsAnOversizeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.json")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 128)), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	if _, err := readBounded(path, 64); err == nil {
		t.Error("expected an error for a file over the cap, got none")
	}
	if got, err := readBounded(path, 128); err != nil || len(got) != 128 {
		t.Errorf("a file exactly at the cap must be read: got %d bytes, err %v", len(got), err)
	}
}
