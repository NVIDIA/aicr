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

package main

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/serializer"
	"aicr.run/validators"
	"golang.org/x/sync/errgroup"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"
)

const (
	evidenceTruncated = "[evidence truncated]"
	evidenceClipped   = "..."
	evidenceLogCut    = "[read limit reached: the end of this log is missing]"
	evidenceLogBroken = "[read interrupted: the end of this log is missing]"
	evidenceNone      = "none"
	evidenceRedacted  = "[redacted]"
)

var (
	// huggingFaceToken matches a token by its shape, for one the check did not
	// forward itself.
	huggingFaceToken = regexp.MustCompile(`hf_[A-Za-z0-9]{20,}`)

	// urlQuery matches a query string after a URL or a bare path, the form
	// Python HTTP errors print. A signed download URL carries its credential
	// there, under a name that differs by provider, so the whole query goes. An
	// apostrophe is legal in a URL, so it does not end one, and a closing single
	// quote is lost with the query.
	urlQuery = regexp.MustCompile(`(/[^\s?"<>]*)\?[^\s"<>]+`)

	// signalContext finds the SIGTERM-only context of a check. Tests replace it.
	signalContext = validators.SignalContext
)

// evidenceBuffer collects single-line evidence under a line cap and a byte
// cap. Once a line does not fit, a truncation marker is recorded and every
// later line is dropped.
type evidenceBuffer struct {
	maxLines  int
	maxBytes  int
	lines     []string
	bytes     int
	truncated bool
}

func newEvidenceBuffer(maxLines, maxBytes int) *evidenceBuffer {
	return &evidenceBuffer{maxLines: maxLines, maxBytes: maxBytes}
}

// addf records one line. Hugging Face tokens and URL query strings are masked,
// because the report is published. Control characters become spaces, so a value
// cannot start a line of its own, and the line is clipped to the length the
// orchestrator keeps.
func (b *evidenceBuffer) addf(format string, args ...any) {
	if b.truncated {
		return
	}
	line := evidenceLine(fmt.Sprintf(format, args...))
	// The marker's own line and bytes are held back for when they are needed.
	if len(b.lines)+1 >= b.maxLines || b.bytes+len(line)+1 > b.maxBytes-len(evidenceTruncated)-1 {
		b.truncated = true
		line = evidenceTruncated
	}
	b.lines = append(b.lines, line)
	b.bytes += len(line) + 1
}

// addAll records the lines of another buffer.
func (b *evidenceBuffer) addAll(other *evidenceBuffer) {
	for _, line := range other.lines {
		b.addf("%s", line)
	}
}

// writeTo prints the evidence under a header. A write failure is logged: the
// evidence explains a failure and must not replace it.
func (b *evidenceBuffer) writeTo(w io.Writer, header string) {
	if _, err := fmt.Fprintf(w, "--- %s ---\n%s\n", header, strings.Join(b.lines, "\n")); err != nil {
		slog.Warn("failed to write evidence", "header", header, "error", err)
	}
}

// summary joins the evidence into one line of at most maxBytes.
func (b *evidenceBuffer) summary(maxBytes int) string {
	return clipEvidence(strings.Join(b.lines, "; "), maxBytes)
}

// maskCredentials masks Hugging Face tokens and URL query strings in s.
func maskCredentials(s string) string {
	if token := strings.TrimSpace(os.Getenv(envHFToken)); token != "" {
		s = strings.ReplaceAll(s, token, evidenceRedacted)
	}
	s = huggingFaceToken.ReplaceAllString(s, evidenceRedacted)
	return urlQuery.ReplaceAllString(s, "${1}?"+evidenceRedacted)
}

func evidenceLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, maskCredentials(s))
	return clipEvidence(strings.TrimRight(s, " "), defaults.ValidatorMaxStdoutLineLength)
}

// clipEvidence cuts s to at most maxBytes, marking the cut.
func clipEvidence(s string, maxBytes int) string {
	s = strings.ToValidUTF8(s, "?")
	if len(s) <= maxBytes {
		return s
	}
	return strings.ToValidUTF8(s[:maxBytes-len(evidenceClipped)], "") + evidenceClipped
}

// evidenceContext returns a context for reading evidence after a wait on ctx
// failed. It outlives ctx's deadline. If ctx derives from a check's context, it
// ends at once on SIGTERM, when the termination grace belongs to cleanup.
func evidenceContext(ctx context.Context) (context.Context, context.CancelFunc) {
	evidenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaults.WaitEvidenceTimeout)
	// A ctx that is not a check's comes back unchanged, so its deadline is told
	// apart from a cancellation here.
	signalCtx := signalContext(ctx)
	interrupted := func() bool { return stderrors.Is(signalCtx.Err(), context.Canceled) }
	if interrupted() {
		cancel()
	}
	stop := context.AfterFunc(signalCtx, func() {
		if interrupted() {
			cancel()
		}
	})
	return evidenceCtx, func() {
		stop()
		cancel()
	}
}

// reportInferenceReadyTimeout writes what kept the benchmark's
// DynamoGraphDeployment from becoming ready: its status, the pods in its
// namespace, and the end of each not-ready pod's logs. It does nothing unless
// waitErr is a timeout or an expired deadline, and a read that fails is reported
// in place of its result.
func reportInferenceReadyTimeout(ctx *validators.Context, w io.Writer, namespace string, waitErr error) {
	// A read or watch cut off by the deadline is wrapped with another code.
	if !stderrors.Is(waitErr, errors.New(errors.ErrCodeTimeout, "")) && !stderrors.Is(waitErr, context.DeadlineExceeded) {
		return
	}
	evidenceCtx, cancel := evidenceContext(ctx.Ctx)
	defer cancel()
	if evidenceCtx.Err() != nil {
		slog.Warn("skipping readiness evidence: the check was interrupted", "namespace", namespace)
		return
	}

	evidence := newEvidenceBuffer(defaults.WaitEvidenceMaxLines, defaults.WaitEvidenceMaxBytes)
	evidence.addAll(dynamoStatusEvidence(evidenceCtx, ctx.DynamicClient, namespace))
	addPodEvidence(evidenceCtx, evidence, ctx.Clientset, namespace)
	evidence.writeTo(w, "DynamoGraphDeployment readiness timeout evidence for namespace "+namespace)
}

func dynamoStatusEvidence(ctx context.Context, client dynamic.Interface, namespace string) *evidenceBuffer {
	out := newEvidenceBuffer(defaults.WaitEvidenceStatusMaxLines, defaults.WaitEvidenceStatusMaxBytes)
	getCtx, cancel := context.WithTimeout(ctx, defaults.WaitEvidenceRequestTimeout)
	defer cancel()

	obj, err := client.Resource(dynamoDeploymentGVR).Namespace(namespace).
		Get(getCtx, inferenceDeploymentName, metav1.GetOptions{})
	if err != nil {
		out.addf("DynamoGraphDeployment/%s: read failed: %v", inferenceDeploymentName, err)
		return out
	}
	status, found := obj.Object["status"]
	if !found {
		out.addf("DynamoGraphDeployment/%s: no status reported", inferenceDeploymentName)
		return out
	}
	rendered, err := serializer.MarshalYAMLDeterministic(status)
	if err != nil {
		out.addf("DynamoGraphDeployment/%s: status not renderable: %v", inferenceDeploymentName, err)
		return out
	}
	out.addf("DynamoGraphDeployment/%s status:", inferenceDeploymentName)
	for line := range strings.SplitSeq(strings.TrimSpace(string(rendered)), "\n") {
		out.addf("  %s", line)
	}
	return out
}

// addPodEvidence lists the pods in namespace, not-ready ones first, and adds a
// section with container states and logs for each not-ready pod.
func addPodEvidence(ctx context.Context, out *evidenceBuffer, client kubernetes.Interface, namespace string) {
	listCtx, cancel := context.WithTimeout(ctx, defaults.WaitEvidenceRequestTimeout)
	defer cancel()
	list, err := client.CoreV1().Pods(namespace).List(listCtx, metav1.ListOptions{Limit: defaults.WaitEvidenceListLimit})
	if err != nil {
		out.addf("pods: read failed: %v", err)
		return
	}

	pods := list.Items
	slices.SortStableFunc(pods, func(a, b v1.Pod) int {
		if ra, rb := podSettled(&a), podSettled(&b); ra != rb {
			if rb {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(podRestarts(&b), podRestarts(&a)), cmp.Compare(a.Name, b.Name))
	})

	more := ""
	if list.Continue != "" {
		more = " (first page only)"
	}
	out.addf("pods: %d%s", len(pods), more)
	for i := range pods {
		if i == defaults.WaitEvidenceMaxObjects {
			out.addf("  %d more pods not listed", len(pods)-i)
			break
		}
		out.addf("  %s", podLine(&pods[i]))
	}

	notReady := slices.IndexFunc(pods, func(p v1.Pod) bool { return podSettled(&p) })
	if notReady < 0 {
		notReady = len(pods)
	}
	logged := min(notReady, defaults.WaitEvidenceMaxLogPods)
	sections := make([]*evidenceBuffer, logged)
	// Read together, so one slow kubelet does not use up the other pods' time.
	var g errgroup.Group
	for i := range logged {
		g.Go(func() error {
			sections[i] = podSection(ctx, client, &pods[i])
			return nil
		})
	}
	_ = g.Wait()
	for _, section := range sections {
		out.addAll(section)
	}
	if skipped := notReady - logged; skipped > 0 {
		out.addf("logs of %d more not-ready pods not read", skipped)
	}
}

// podSettled reports whether p needs no explanation: it is ready, or it ran to
// completion.
func podSettled(p *v1.Pod) bool {
	if p.Status.Phase == v1.PodSucceeded {
		return true
	}
	return p.DeletionTimestamp == nil && slices.ContainsFunc(p.Status.Conditions, func(c v1.PodCondition) bool {
		return c.Type == v1.PodReady && c.Status == v1.ConditionTrue
	})
}

func podRestarts(p *v1.Pod) int32 {
	var restarts int32
	for _, cs := range podContainerStatuses(p) {
		restarts += cs.RestartCount
	}
	return restarts
}

func podContainerStatuses(p *v1.Pod) []v1.ContainerStatus {
	return slices.Concat(p.Status.InitContainerStatuses, p.Status.ContainerStatuses)
}

func podLine(p *v1.Pod) string {
	ready := 0
	for _, cs := range p.Status.ContainerStatuses {
		if cs.Ready {
			ready++
		}
	}
	line := fmt.Sprintf("Pod/%s phase=%s ready=%d/%d restarts=%d node=%s",
		p.Name, p.Status.Phase, ready, len(p.Spec.Containers), podRestarts(p), cmp.Or(p.Spec.NodeName, evidenceNone))
	if p.DeletionTimestamp != nil {
		line += " deletionTimestamp=" + p.DeletionTimestamp.UTC().Format(time.RFC3339)
	}
	return line
}

// podSection explains one not-ready pod: its unmet conditions, the state of
// each container that is not ready, and the end of those containers' logs.
func podSection(ctx context.Context, client kubernetes.Interface, p *v1.Pod) *evidenceBuffer {
	out := newEvidenceBuffer(defaults.WaitEvidencePodMaxLines, defaults.WaitEvidencePodMaxBytes)
	out.addf("Pod/%s:", p.Name)
	for _, c := range p.Status.Conditions {
		if c.Status != v1.ConditionTrue && (c.Reason != "" || c.Message != "") {
			out.addf("  condition %s=%s %s: %s", c.Type, c.Status, c.Reason, c.Message)
		}
	}
	statuses := podContainerStatuses(p)
	// A pod held back only by a readiness gate or its deletion has every
	// container ready, and then all of them are of interest.
	unready := slices.DeleteFunc(slices.Clone(statuses), func(cs v1.ContainerStatus) bool {
		done := cs.State.Terminated != nil && cs.State.Terminated.ExitCode == 0
		return cs.Ready || done
	})
	if len(unready) > 0 {
		statuses = unready
	}
	for _, cs := range statuses {
		out.addf("  container %s: %s restarts=%d", cs.Name, containerStateEvidence(cs.State), cs.RestartCount)
		if cs.LastTerminationState.Terminated != nil {
			out.addf("  container %s: previously %s", cs.Name, containerStateEvidence(cs.LastTerminationState))
		}
	}
	for _, cs := range statuses {
		restarted := cs.RestartCount > 0 || cs.LastTerminationState.Terminated != nil
		if restarted || cs.State.Running != nil || cs.State.Terminated != nil {
			addLogTail(ctx, out, client, p, cs.Name, false)
		}
		if restarted {
			addLogTail(ctx, out, client, p, cs.Name, true)
		}
	}
	return out
}

func containerStateEvidence(state v1.ContainerState) string {
	switch {
	case state.Terminated != nil:
		return fmt.Sprintf("terminated reason=%s exitCode=%d %s",
			state.Terminated.Reason, state.Terminated.ExitCode, state.Terminated.Message)
	case state.Waiting != nil:
		return fmt.Sprintf("waiting reason=%s %s", state.Waiting.Reason, state.Waiting.Message)
	case state.Running != nil:
		return "running since " + state.Running.StartedAt.UTC().Format(time.RFC3339)
	default:
		return "state unknown"
	}
}

func addLogTail(ctx context.Context, out *evidenceBuffer, client kubernetes.Interface, p *v1.Pod, container string, previous bool) {
	source := "current"
	if previous {
		source = "previous"
	}
	lines, err := readLogTail(ctx, client, p, container, previous)
	if err != nil {
		out.addf("  %s logs of %s: read failed: %v", source, container, err)
		return
	}
	out.addf("  %s logs of %s (last %d lines):", source, container, len(lines))
	for _, line := range lines {
		// The bar keeps a workload's line from passing for one of the check's.
		out.addf("  | %s", line)
	}
}

// readLogTail returns the end of one container log, within the per-log caps. Of
// a line redrawn with carriage returns, such as a progress bar, it keeps the
// last state. The server applies the byte limit from the start of the tail, so a
// log that reaches it has lost its end, as has one whose read failed partway. The
// last line then says so.
func readLogTail(ctx context.Context, client kubernetes.Interface, p *v1.Pod, container string, previous bool) ([]string, error) {
	readCtx, cancel := context.WithTimeout(ctx, defaults.WaitEvidenceRequestTimeout)
	defer cancel()
	stream, err := client.CoreV1().Pods(p.Namespace).GetLogs(p.Name, &v1.PodLogOptions{
		Container:  container,
		Previous:   previous,
		TailLines:  ptr.To(int64(defaults.WaitEvidenceLogTailLines)),
		LimitBytes: ptr.To(int64(defaults.WaitEvidenceLogReadLimit)),
	}).Stream(readCtx)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to open pod logs", err)
	}
	defer func() { _ = stream.Close() }()
	raw, err := io.ReadAll(io.LimitReader(stream, defaults.WaitEvidenceLogReadLimit))
	if err != nil && len(raw) == 0 {
		return nil, errors.Wrap(errors.ErrCodeInternal, "failed to read pod logs", err)
	}

	logs, notice := string(raw), ""
	switch {
	case err != nil:
		notice = evidenceLogBroken
	case len(raw) >= defaults.WaitEvidenceLogReadLimit:
		notice = evidenceLogCut
	}
	if notice != "" {
		// Drop the line that was cut, which could end in part of a token.
		logs = logs[:strings.LastIndexByte(logs, '\n')+1] + notice
	}
	logs = strings.TrimSpace(logs)
	if logs == "" {
		return nil, nil
	}
	lines := strings.Split(logs, "\n")
	lines = lines[max(0, len(lines)-defaults.WaitEvidenceLogTailLines):]
	kept, size := len(lines), 0
	for kept > 0 {
		line := strings.TrimRight(lines[kept-1], "\r")
		lines[kept-1] = evidenceLine(line[strings.LastIndexByte(line, '\r')+1:])
		if size += len(lines[kept-1]) + 1; size > defaults.WaitEvidenceLogTailBytes {
			break
		}
		kept--
	}
	return lines[kept:], nil
}
