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

package outcome

import (
	"runtime"
	"runtime/debug"
	"strconv"
	"testing"
	"time"

	"aicr.run/pkg/validator/ctrf"
)

func test(name, status string, extra map[string]string) ctrf.TestResult {
	return ctrf.TestResult{Name: name, Status: status, Extra: extra}
}

func TestClassifyTest(t *testing.T) {
	tests := []struct {
		name       string
		in         ctrf.TestResult
		want       Result
		wantReason string
	}{
		{"pass", test("a", ctrf.StatusPassed, nil), Demonstrated, ""},
		{"pass with marker", test("a", ctrf.StatusPassed, map[string]string{ctrf.ExtraKeyObservationOnly: ctrf.ExtraValueTrue}), Observed, ""},
		{"pass of a listed check", test("cluster-autoscaling", ctrf.StatusPassed, nil), Observed, ""},
		{"fail", test("a", ctrf.StatusFailed, nil), Failed, ""},
		{"fail at the Job deadline", test("a", ctrf.StatusFailed, map[string]string{ctrf.ExtraKeyFailReason: ctrf.FailReasonDeadlineExceeded}), Indeterminate, ctrf.FailReasonDeadlineExceeded},
		{"fail with an unknown fail reason", test("a", ctrf.StatusFailed, map[string]string{ctrf.ExtraKeyFailReason: "bogus"}), Failed, ""},
		{"other", test("a", ctrf.StatusOther, nil), Indeterminate, ""},
		{"pending", test("a", ctrf.StatusPending, nil), Indeterminate, ""},
		{"crashed", skippedWith(ctrf.SkipReasonCrashed), Indeterminate, ctrf.SkipReasonCrashed},
		{"unattributed", skippedWith(ctrf.SkipReasonUnattributed), Skipped, ctrf.SkipReasonUnattributed},
		{"withheld", skippedWith(ctrf.SkipReasonWithheld), Withheld, ctrf.SkipReasonWithheld},
		{"fail-fast", skippedWith(ctrf.SkipReasonFailFast), NotRun, ctrf.SkipReasonFailFast},
		{"canceled", skippedWith(ctrf.SkipReasonCanceled), NotRun, ctrf.SkipReasonCanceled},
		{"timed out", skippedWith(ctrf.SkipReasonTimedOut), NotRun, ctrf.SkipReasonTimedOut},
		{"no-cluster", skippedWith(ctrf.SkipReasonNoCluster), NotRun, ctrf.SkipReasonNoCluster},
		{"not applicable", skippedWith(ctrf.SkipReasonNotApplicable), NotApplicable, ctrf.SkipReasonNotApplicable},
		{"unsupported", skippedWith(ctrf.SkipReasonUnsupported), Unsupported, ctrf.SkipReasonUnsupported},
		{"a check's own skip reason", skippedWith("no-gpu-nodes"), Skipped, "no-gpu-nodes"},
		{"skip with no reason", test("a", ctrf.StatusSkipped, nil), Skipped, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, reason := ClassifyTest(tt.in)
			if got != tt.want || reason != tt.wantReason {
				t.Errorf("ClassifyTest() = (%q, %q), want (%q, %q)", got, reason, tt.want, tt.wantReason)
			}
		})
	}
}

func skippedWith(code string) ctrf.TestResult {
	return test("a", ctrf.StatusSkipped, map[string]string{ctrf.ExtraKeySkipReason: code})
}

func TestClassifyTestUnknownStatus(t *testing.T) {
	if got, _ := ClassifyTest(test("a", "bogus", nil)); got != Indeterminate {
		t.Errorf("ClassifyTest(unknown status) = %q, want %q", got, Indeterminate)
	}
}

func report(tests ...ctrf.TestResult) *ctrf.Report {
	r := &ctrf.Report{}
	r.Results.Tests = tests
	return r
}

func phaseState(t *testing.T, declared []string, r *ctrf.Report) ctrf.PhaseOutcome {
	t.Helper()
	out := Classify([]PhaseInput{{Phase: "deployment", Declared: declared, Report: r}})
	if out == nil || len(out.Phases) != 1 {
		t.Fatalf("Classify() = %+v, want one phase", out)
	}
	return out.Phases[0]
}

func TestClassifyPhaseStates(t *testing.T) {
	pass := test("a", ctrf.StatusPassed, nil)
	tests := []struct {
		name     string
		declared []string
		report   *ctrf.Report
		want     State
	}{
		{"any failed", []string{"a", "b"}, report(pass, test("b", ctrf.StatusFailed, nil)), StateFailed},
		{"failed before indeterminate", []string{"a", "b"}, report(test("a", ctrf.StatusOther, nil), test("b", ctrf.StatusFailed, nil)), StateFailed},
		{"any indeterminate", []string{"a", "b"}, report(pass, test("b", ctrf.StatusOther, nil)), StateIndeterminate},
		{"any missing", []string{"a", "b"}, report(pass), StateIndeterminate},
		{"any withheld", []string{"a", "b"}, report(pass, skippedNamed("b", ctrf.SkipReasonWithheld)), StateIncomplete},
		{"any not run", []string{"a", "b"}, report(pass, skippedNamed("b", ctrf.SkipReasonFailFast)), StateIncomplete},
		{"any unsupported", []string{"a", "b"}, report(pass, skippedNamed("b", ctrf.SkipReasonUnsupported)), StateIncomplete},
		{"demonstrated", []string{"a", "b"}, report(pass, skippedNamed("b", "no-gpu-nodes")), StateDemonstrated},
		{"observed only", []string{"cluster-autoscaling"}, report(test("cluster-autoscaling", ctrf.StatusPassed, nil)), StateObserved},
		{"all skipped themselves", []string{"a", "b"}, report(skippedNamed("a", "no-gpu-nodes"), skippedNamed("b", "nodes-busy")), StateSkipped},
		{"declares no checks", nil, report(), StateSkipped},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := phaseState(t, tt.declared, tt.report); got.State != string(tt.want) {
				t.Errorf("state = %q, want %q (checks %+v)", got.State, tt.want, got.Checks)
			}
		})
	}
}

func skippedNamed(name, code string) ctrf.TestResult {
	return test(name, ctrf.StatusSkipped, map[string]string{ctrf.ExtraKeySkipReason: code})
}

func TestClassifyMissingAndUnexpected(t *testing.T) {
	got := phaseState(t, []string{"a", "b"}, report(
		test("x", ctrf.StatusPassed, nil),
		test("a", ctrf.StatusPassed, nil),
		test(InterruptedTestName, ctrf.StatusOther, nil),
	))
	want := []ctrf.CheckOutcome{
		{Name: "a", Result: string(Demonstrated)},
		{Name: "b", Result: string(Missing)},
		{Name: "x", Result: string(Unexpected)},
	}
	if len(got.Checks) != len(want) {
		t.Fatalf("checks = %+v, want %+v", got.Checks, want)
	}
	for i := range want {
		if got.Checks[i] != want[i] {
			t.Errorf("checks[%d] = %+v, want %+v", i, got.Checks[i], want[i])
		}
	}
	if !got.Interrupted || got.State != string(StateIndeterminate) {
		t.Errorf("interrupted = %v, state = %q, want true and %q", got.Interrupted, got.State, StateIndeterminate)
	}
}

func TestClassifyPhaseNeverStarted(t *testing.T) {
	got := phaseState(t, []string{"a", "b"}, nil)
	for _, c := range got.Checks {
		if c.Result != string(NotRun) {
			t.Errorf("check %s = %q, want %q", c.Name, c.Result, NotRun)
		}
	}
	if len(got.Checks) != 2 || got.State != string(StateIncomplete) {
		t.Errorf("phase = %+v, want two not-run checks and state %q", got, StateIncomplete)
	}
}

func TestClassifyVerdict(t *testing.T) {
	out := Classify([]PhaseInput{
		{Phase: "deployment", Declared: []string{"a"}, Report: report(test("a", ctrf.StatusPassed, nil))},
		{Phase: "conformance", Declared: []string{"b"}, Report: report(skippedNamed("b", ctrf.SkipReasonWithheld))},
		{Phase: "performance", Declared: []string{"c"}, Report: report(skippedNamed("c", "no-gpu-nodes"))},
	})
	if out.ResultVocabulary != ResultVocabulary || ResultVocabulary != 1 {
		t.Errorf("resultVocabulary = %d, want 1", out.ResultVocabulary)
	}
	if out.Verdict != string(StateIncomplete) {
		t.Errorf("verdict = %q, want %q", out.Verdict, StateIncomplete)
	}
	if empty := Classify(nil); empty.Verdict != string(StateSkipped) || len(empty.Phases) != 0 {
		t.Errorf("Classify(nil) = %+v, want verdict %q and no phases", empty, StateSkipped)
	}
}

func TestClassifyDuplicateResultKeepsWorst(t *testing.T) {
	marked := map[string]string{ctrf.ExtraKeyObservationOnly: ctrf.ExtraValueTrue}
	tests := []struct {
		name  string
		tests []ctrf.TestResult
		want  Result
	}{
		{"pass then fail", []ctrf.TestResult{test("a", ctrf.StatusPassed, nil), test("a", ctrf.StatusFailed, nil)}, Failed},
		{"marked pass then unmarked pass", []ctrf.TestResult{test("a", ctrf.StatusPassed, marked), test("a", ctrf.StatusPassed, nil)}, Observed},
		{"unmarked pass then marked pass", []ctrf.TestResult{test("a", ctrf.StatusPassed, nil), test("a", ctrf.StatusPassed, marked)}, Observed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := phaseState(t, []string{"a"}, report(tt.tests...))
			if len(got.Checks) != 1 || got.Checks[0].Result != string(tt.want) {
				t.Errorf("checks = %+v, want one %s check", got.Checks, tt.want)
			}
		})
	}
}

func TestClassifyEmptyReportIsMissing(t *testing.T) {
	got := phaseState(t, []string{"a"}, report())
	if len(got.Checks) != 1 || got.Checks[0].Result != string(Missing) || got.State != string(StateIndeterminate) {
		t.Errorf("phase = %+v, want a missing check and state %q", got, StateIndeterminate)
	}
}

func TestObservationOnlyList(t *testing.T) {
	if !IsObservationOnly("cluster-autoscaling") || IsObservationOnly("dra-support") {
		t.Errorf("IsObservationOnly mismatch")
	}
	if got := ObservationOnlyChecks(); len(got) != 1 || got[0] != "cluster-autoscaling" {
		t.Errorf("ObservationOnlyChecks() = %v, want [cluster-autoscaling]", got)
	}
}

// manyTests returns n passed tests named check-0 to check-(n-1), each reported
// twice, so the classifier also sees every name repeat.
func manyTests(n int) (names []string, r *ctrf.Report) {
	names = make([]string, n)
	tests := make([]ctrf.TestResult, 0, 2*n)
	for i := range n {
		names[i] = "check-" + strconv.Itoa(i)
		tests = append(tests, test(names[i], ctrf.StatusPassed, nil))
	}
	tests = append(tests, tests...)
	return names, report(tests...)
}

// TestClassifyScalesLinearly pins that classification stays linear in the
// declared checks and the report's tests, which the evidence verifier reads from
// bundles it does not trust. It compares the best of three alternating runs at
// n and 4n checks, so machine speed and steady load cancel: a linear classifier
// measures about 5x and the quadratic one it replaced about 15x. n doubles until
// a run takes minRun, well above timer noise, and the GC is held off while
// timing so that no collection lands in one run alone.
func TestClassifyScalesLinearly(t *testing.T) {
	const (
		minRun   = 20 * time.Millisecond
		maxN     = 1 << 16
		maxRatio = 10.0
	)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	tests := []struct {
		name    string
		declare bool
		want    Result
	}{
		{"unexpected", false, Unexpected},
		{"declared", true, Demonstrated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := func(n int) []PhaseInput {
				names, r := manyTests(n)
				if !tt.declare {
					names = nil
				}
				return []PhaseInput{{Phase: "deployment", Declared: names, Report: r}}
			}
			n := 1 << 12
			small := input(n)
			for timeClassify(small) < minRun && n < maxN {
				n *= 2
				small = input(n)
			}
			large := input(4 * n)
			best := [2]time.Duration{time.Hour, time.Hour}
			for range 3 {
				best[0] = min(best[0], timeClassify(small))
				best[1] = min(best[1], timeClassify(large))
			}
			ratio := float64(best[1]) / float64(best[0])
			t.Logf("n=%d: %v, 4n: %v, ratio %.1f", n, best[0], best[1], ratio)
			if ratio >= maxRatio {
				t.Errorf("classifying %d checks took %.1fx as long as %d (%v against %v), want under %.0fx",
					4*n, ratio, n, best[1], best[0], maxRatio)
			}

			checks := Classify(large).Phases[0].Checks
			first, last := "check-0", "check-"+strconv.Itoa(4*n-1)
			if len(checks) != 4*n || checks[0].Name != first || checks[4*n-1].Name != last {
				t.Fatalf("got %d checks, want %d in report order", len(checks), 4*n)
			}
			if checks[0].Result != string(tt.want) {
				t.Errorf("result = %q, want %q", checks[0].Result, tt.want)
			}
		})
	}
}

// timeClassify returns how long Classify takes on in, timed after a collection.
func timeClassify(in []PhaseInput) time.Duration {
	runtime.GC()
	start := time.Now()
	Classify(in)
	return time.Since(start)
}

func BenchmarkClassify(b *testing.B) {
	for _, n := range []int{20_000, 40_000, 80_000} {
		names, r := manyTests(n)
		b.Run("unexpected/"+strconv.Itoa(n), func(b *testing.B) {
			for b.Loop() {
				Classify([]PhaseInput{{Phase: "deployment", Report: r}})
			}
		})
		b.Run("declared/"+strconv.Itoa(n), func(b *testing.B) {
			for b.Loop() {
				Classify([]PhaseInput{{Phase: "deployment", Declared: names, Report: r}})
			}
		})
	}
}
