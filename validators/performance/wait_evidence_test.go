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
	"context"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/validators"
	batchv1 "k8s.io/api/batch/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

const evidenceNamespace = "aicr-inference-perf-evidence"

var errReadyTimeout = errors.New(errors.ErrCodeTimeout, "timed out waiting for DynamoGraphDeployment to become ready")

// evidenceDynamoClient holds a DynamoGraphDeployment reporting the given status.
func evidenceDynamoClient(status map[string]any) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dynamoDeploymentGVR: "DynamoGraphDeploymentList"},
		&unstructured.Unstructured{Object: map[string]any{
			keyAPIVersion: dynamoDeploymentGVR.GroupVersion().String(),
			keyKind:       "DynamoGraphDeployment",
			keyMetadata:   map[string]any{keyName: inferenceDeploymentName, keyNamespace: evidenceNamespace},
			keySpec:       map[string]any{"note": "spec-must-not-appear"},
			"status":      status,
		}})
}

func evidencePod(name string, ready bool, restarts int32) *v1.Pod {
	status := v1.ConditionFalse
	if ready {
		status = v1.ConditionTrue
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: evidenceNamespace},
		Spec: v1.PodSpec{NodeName: "gpu-node", Containers: []v1.Container{{
			Name: "main", Env: []v1.EnvVar{{Name: "SOME_ENV", Value: "env-must-not-appear"}},
		}}},
		Status: v1.PodStatus{
			Phase:      v1.PodRunning,
			Conditions: []v1.PodCondition{{Type: v1.PodReady, Status: status, Reason: "ContainersNotReady"}},
			ContainerStatuses: []v1.ContainerStatus{{
				Name: "main", Ready: ready, RestartCount: restarts,
				State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
			}},
		},
	}
	if restarts > 0 {
		pod.Status.ContainerStatuses[0].LastTerminationState.Terminated =
			&v1.ContainerStateTerminated{Reason: "Error", ExitCode: 137}
	}
	return pod
}

// serveLogs makes every log read return body(previous).
func serveLogs(client *fake.Clientset, body func(previous bool) (string, error)) {
	client.PrependReactor("get", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		generic, ok := action.(k8stesting.GenericAction)
		if !ok || action.GetSubresource() != "log" {
			return false, nil, nil
		}
		logs, err := body(generic.GetValue().(*v1.PodLogOptions).Previous)
		return true, &runtime.Unknown{Raw: []byte(logs)}, err
	})
}

func forbid(verb, resource string) (string, string, k8stesting.ReactionFunc) {
	return verb, resource, func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "" {
			return false, nil, nil
		}
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: resource}, "", stderrors.New("denied by test"))
	}
}

func inferenceEvidence(check *validators.Context, waitErr error) string {
	var out strings.Builder
	reportInferenceReadyTimeout(check, &out, evidenceNamespace, waitErr)
	return out.String()
}

func wantEvidence(t *testing.T, out string, want, absent []string) {
	t.Helper()
	for _, s := range want {
		if !strings.Contains(out, s) {
			t.Errorf("evidence is missing %q:\n%s", s, out)
		}
	}
	for _, s := range absent {
		if strings.Contains(out, s) {
			t.Errorf("evidence must not contain %q:\n%s", s, out)
		}
	}
}

// The parent context has already expired, as it has when the check's own
// budget is what ended the wait.
func TestReportInferenceReadyTimeout(t *testing.T) {
	t.Setenv(envHFToken, "fake-hf-token")
	pending := evidencePod("worker-pending", false, 0)
	pending.Spec.NodeName = ""
	pending.Status = v1.PodStatus{Phase: v1.PodPending, Conditions: []v1.PodCondition{{
		Type: v1.PodScheduled, Status: v1.ConditionFalse, Reason: "Unschedulable", Message: "0/3 nodes are available (fake-hf-token)",
	}}}
	populate := evidencePod("populate", false, 0)
	populate.Status.Phase = v1.PodSucceeded
	client := fake.NewClientset(evidencePod("frontend", true, 0), evidencePod("worker-lagging", false, 2), pending, populate)
	serveLogs(client, func(previous bool) (string, error) {
		if previous {
			return "engine died\nRESULT: forged\n", nil
		}
		return "loading weights with fake-hf-token \x1b[31mred\ngraphs 10%\rgraphs 90%\r\n", nil
	})
	dyn := evidenceDynamoClient(map[string]any{"state": "pending", "components": map[string]any{
		"VllmDecodeWorker": map[string]any{"readyReplicas": int64(7)},
	}})

	expired, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Minute))
	defer cancel()
	out := inferenceEvidence(&validators.Context{Ctx: expired, Clientset: client, DynamicClient: dyn}, errReadyTimeout)

	wantEvidence(t, out, []string{
		"state: pending", "readyReplicas: 7",
		"Pod/frontend phase=Running ready=1/1 restarts=0",
		"Pod/worker-lagging phase=Running ready=0/1 restarts=2 node=gpu-node",
		"Pod/worker-pending phase=Pending ready=0/1 restarts=0 node=none",
		"previously terminated reason=Error exitCode=137",
		"Unschedulable: 0/3 nodes are available ([redacted])",
		"| loading weights with [redacted]", "| graphs 90%\n", "| engine died", "| RESULT: forged",
	}, []string{
		"spec-must-not-appear", "env-must-not-appear", "fake-hf-token", "\nRESULT:", "\x1b", "graphs 10%",
		// Neither a ready pod nor a completed one is explained.
		"\nPod/frontend:", "\nPod/populate:",
	})
}

func TestEvidenceLineMasksCredentials(t *testing.T) {
	const fakeToken = "hf_" + "FAKEfakeFAKEfakeFAKEfake"
	tests := []struct {
		name, line, want string
	}{
		{"token the check did not forward", "auth " + fakeToken + " refused", "auth [redacted] refused"},
		{"short hf_ name", "engine hf_config loaded", "engine hf_config loaded"},
		{"AWS signed URL", "GET https://cdn.example/w.bin?X-Amz-Credential=a%2Fb&X-Amz-Signature=beef 403",
			"GET https://cdn.example/w.bin?[redacted] 403"},
		{"Azure signed URL", `url="https://a.example/w.bin?se=2026&sig=be%2Fef"`, `url="https://a.example/w.bin?[redacted]"`},
		{"bare path", "Max retries exceeded with url: /w.bin?Policy=p&Signature=beef (Caused by timeout)",
			"Max retries exceeded with url: /w.bin?[redacted] (Caused by timeout)"},
		{"apostrophe in the query", "GET /w.bin?name=UTF-8''w.bin&Signature=beef 403", "GET /w.bin?[redacted] 403"},
		{"apostrophe in the path", "GET https://cdn.example/w'2.bin?sig=beef 403", "GET https://cdn.example/w'2.bin?[redacted] 403"},
		{"single-quoted URL", "403 Forbidden for url 'https://cdn.example/w.bin?sig=beef'",
			"403 Forbidden for url 'https://cdn.example/w.bin?[redacted]"},
		{"already masked", "GET /w.bin?[redacted]", "GET /w.bin?[redacted]"},
		{"URL without a query", "GET https://hub.example/w.bin 404", "GET https://hub.example/w.bin 404"},
		{"question", "is the port in use? retrying", "is the port in use? retrying"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := evidenceLine(tt.line); got != tt.want {
				t.Errorf("evidenceLine(%q) = %q, want %q", tt.line, got, tt.want)
			}
		})
	}
}

// The first read or watch of the wait can be what the deadline cuts off.
func TestReportInferenceReadyTimeoutUncodedDeadline(t *testing.T) {
	check := &validators.Context{Ctx: t.Context(), Clientset: fake.NewClientset(), DynamicClient: evidenceDynamoClient(map[string]any{"state": "pending"})}
	waitErr := errors.Wrap(errors.ErrCodeInternal, "failed to watch DynamoGraphDeployment", context.DeadlineExceeded)
	wantEvidence(t, inferenceEvidence(check, waitErr), []string{"state: pending"}, nil)
}

func TestReportInferenceReadyTimeoutSkips(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := []struct {
		name    string
		ctx     context.Context
		waitErr error
	}{
		{"wait did not time out", t.Context(), errors.New(errors.ErrCodeUnavailable, "watch closed")},
		{"wait canceled", t.Context(), errors.Wrap(errors.ErrCodeInternal, "read failed", context.Canceled)},
		{"check interrupted by SIGTERM", canceled, errReadyTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, dyn := fake.NewClientset(), evidenceDynamoClient(nil)
			if out := inferenceEvidence(&validators.Context{Ctx: tt.ctx, Clientset: client, DynamicClient: dyn}, tt.waitErr); out != "" {
				t.Errorf("evidence = %q, want none", out)
			}
			if n := len(client.Actions()) + len(dyn.Actions()); n != 0 {
				t.Errorf("made %d API calls, want none", n)
			}
		})
	}
}

// One read being refused must not cost the evidence from the others.
func TestReportInferenceReadyTimeoutForbidden(t *testing.T) {
	tests := []struct {
		name   string
		deny   func(*dynamicfake.FakeDynamicClient, *fake.Clientset)
		want   []string
		absent []string
	}{
		{
			name: "DynamoGraphDeployment",
			deny: func(d *dynamicfake.FakeDynamicClient, _ *fake.Clientset) {
				d.PrependReactor(forbid("get", dynamoDeploymentGVR.Resource))
			},
			want: []string{"DynamoGraphDeployment/" + inferenceDeploymentName + ": read failed:", "forbidden", "Pod/worker", "fake logs"},
		},
		{
			name:   "pods",
			deny:   func(_ *dynamicfake.FakeDynamicClient, c *fake.Clientset) { c.PrependReactor(forbid("list", "pods")) },
			want:   []string{"state: pending", "pods: read failed:", "forbidden"},
			absent: []string{"Pod/worker"},
		},
		{
			name: "pod logs",
			deny: func(_ *dynamicfake.FakeDynamicClient, c *fake.Clientset) {
				serveLogs(c, func(bool) (string, error) { return "", stderrors.New("pods/log is forbidden") })
			},
			want: []string{"state: pending", "Pod/worker phase=Running",
				"current logs of main: read failed:", "previous logs of main: read failed:", "pods/log is forbidden"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewClientset(evidencePod("worker", false, 1))
			dyn := evidenceDynamoClient(map[string]any{"state": "pending"})
			tt.deny(dyn, client)
			wantEvidence(t, inferenceEvidence(&validators.Context{Ctx: t.Context(), Clientset: client, DynamicClient: dyn}, errReadyTimeout), tt.want, tt.absent)
		})
	}
}

func TestReportInferenceReadyTimeoutCaps(t *testing.T) {
	status := map[string]any{}
	for i := range 500 {
		status[fmt.Sprintf("key-%03d", i)] = strings.Repeat("s", 2000)
	}
	client := fake.NewClientset()
	const pods = defaults.WaitEvidenceMaxObjects + 5
	for i := range pods {
		if err := client.Tracker().Add(evidencePod(fmt.Sprintf("worker-%02d", i), false, 1)); err != nil {
			t.Fatal(err)
		}
	}
	serveLogs(client, func(bool) (string, error) {
		return strings.Repeat(strings.Repeat("é", 2000)+"\n", 40) + "the last line\n", nil
	})

	out := inferenceEvidence(&validators.Context{Ctx: t.Context(), Clientset: client, DynamicClient: evidenceDynamoClient(status)}, errReadyTimeout)

	// The header is the one line outside the caps.
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")[1:]
	if len(lines) > defaults.WaitEvidenceMaxLines {
		t.Errorf("evidence has %d lines, cap is %d", len(lines), defaults.WaitEvidenceMaxLines)
	}
	if size := len(strings.Join(lines, "\n")); size > defaults.WaitEvidenceMaxBytes {
		t.Errorf("evidence has %d bytes, cap is %d", size, defaults.WaitEvidenceMaxBytes)
	}
	for _, line := range lines {
		if len(line) > defaults.ValidatorMaxStdoutLineLength {
			t.Fatalf("line has %d bytes, cap is %d", len(line), defaults.ValidatorMaxStdoutLineLength)
		}
	}
	if got := strings.Count(out, " logs of main (last "); got != 2*defaults.WaitEvidenceMaxLogPods {
		t.Errorf("%d container logs reported, want current and previous of %d pods", got, defaults.WaitEvidenceMaxLogPods)
	}
	if got := strings.Count(out, "| the last line"); got != 2*defaults.WaitEvidenceMaxLogPods {
		t.Errorf("the end of the log was kept %d times, want %d", got, 2*defaults.WaitEvidenceMaxLogPods)
	}
	wantEvidence(t, out, []string{
		evidenceTruncated, "5 more pods not listed",
		fmt.Sprintf("logs of %d more not-ready pods not read", pods-defaults.WaitEvidenceMaxLogPods),
	}, nil)
	for _, action := range client.Actions() {
		if action.GetSubresource() != "log" {
			continue
		}
		opts := action.(k8stesting.GenericAction).GetValue().(*v1.PodLogOptions)
		if opts.TailLines == nil || opts.LimitBytes == nil {
			t.Fatalf("log read without a server-side bound: %+v", opts)
		}
	}
}

func TestReadLogTailKeepsLineCap(t *testing.T) {
	client := fake.NewClientset()
	serveLogs(client, func(bool) (string, error) { return strings.Repeat("x\n", 5000) + "end", nil })
	lines, err := readLogTail(t.Context(), client, evidencePod("p", false, 0), "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != defaults.WaitEvidenceLogTailLines || lines[len(lines)-1] != "end" {
		t.Errorf("kept %d lines ending in %q, want the last %d", len(lines), lines[len(lines)-1], defaults.WaitEvidenceLogTailLines)
	}
}

func TestReadLogTailReportsMissingEnd(t *testing.T) {
	client := fake.NewClientset()
	serveLogs(client, func(bool) (string, error) {
		return strings.Repeat(strings.Repeat("x", 8<<10)+"\n", 31) + "whole line\n" + strings.Repeat("y", defaults.WaitEvidenceLogReadLimit), nil
	})
	lines, err := readLogTail(t.Context(), client, evidencePod("p", false, 0), "main", false)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(lines); n < 2 || lines[n-1] != evidenceLogCut || lines[n-2] != "whole line" {
		t.Errorf("tail = %q, want the last whole line and then the notice", lines[max(0, n-2):])
	}
}

func TestReadLogTailReportsInterruptedRead(t *testing.T) {
	tests := []struct {
		name, sent string
		want       []string
	}{
		{"after a whole line", "whole line\nauth hf_FAKEcut", []string{"whole line", evidenceLogBroken}},
		{"within the first line", "auth hf_FAKEcut", []string{evidenceLogBroken}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The connection closes before the promised length was sent.
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "1000")
				_, _ = io.WriteString(w, tt.sent)
			}))
			defer server.Close()
			client, err := kubernetes.NewForConfig(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			lines, err := readLogTail(t.Context(), client, evidencePod("p", false, 0), "main", false)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(lines, tt.want) {
				t.Errorf("tail = %q, want %q", lines, tt.want)
			}
		})
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// One hung kubelet must not use up the time of the whole collection.
func TestReadLogTailBoundsEachRead(t *testing.T) {
	var left time.Duration
	client, err := kubernetes.NewForConfig(&rest.Config{Host: "http://cluster.invalid", Transport: roundTripFunc(
		func(r *http.Request) (*http.Response, error) {
			if deadline, ok := r.Context().Deadline(); ok {
				left = time.Until(deadline)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok\n"))}, nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	if _, err := readLogTail(ctx, client, evidencePod("p", false, 0), "main", false); err != nil {
		t.Fatal(err)
	}
	if left <= 0 || left > defaults.WaitEvidenceRequestTimeout {
		t.Errorf("log read had %v left, want at most %v", left, defaults.WaitEvidenceRequestTimeout)
	}
}

func TestEvidenceBufferCaps(t *testing.T) {
	tests := []struct {
		name               string
		maxLines, maxBytes int
		line               string
		wantLines          int
	}{
		{"line cap", 5, 1 << 20, "x", 5},
		{"byte cap", 1000, 100, strings.Repeat("x", 29), 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newEvidenceBuffer(tt.maxLines, tt.maxBytes)
			for range 50 {
				b.addf("%s", tt.line)
			}
			if len(b.lines) != tt.wantLines || b.lines[len(b.lines)-1] != evidenceTruncated {
				t.Errorf("lines = %q, want %d ending in the marker", b.lines, tt.wantLines)
			}
			if b.bytes > tt.maxBytes {
				t.Errorf("bytes = %d, cap is %d", b.bytes, tt.maxBytes)
			}
		})
	}
}

func TestEvidenceContext(t *testing.T) {
	parent, cancelParent := context.WithCancel(t.Context())
	ctx, cancel := evidenceContext(parent)
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > defaults.WaitEvidenceTimeout {
		t.Errorf("deadline = %v (set %v), want within %v", deadline, ok, defaults.WaitEvidenceTimeout)
	}
	if ctx.Err() != nil {
		t.Fatalf("context ended early: %v", ctx.Err())
	}
	cancelParent()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("context survived the interruption")
	}
}

// TestDeployInferenceWorkloadReportsReadyTimeout runs the real deploy against
// a graph that never becomes ready: the evidence goes to stdout while the
// namespace still exists, and the returned error is what it was without it.
func TestDeployInferenceWorkloadReportsReadyTimeout(t *testing.T) {
	t.Setenv(envWorkloadReadyTimeout, "50ms")
	client := fake.NewClientset(evidencePod("worker", false, 1))
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dynamoDeploymentGVR: "DynamoGraphDeploymentList"})
	vctx := &validators.Context{Ctx: t.Context(), Clientset: client, DynamicClient: dyn}
	config := &inferenceWorkloadConfig{
		namespace: evidenceNamespace, gpuCount: 1, model: "m", routerMode: "kv",
		routingMode: inferenceRoutingModeDynamoRouter, dynamoRuntimeTag: "1.0.0",
	}

	var err error
	out := captureStdout(t, func() { err = deployInferenceWorkload(vctx, config) })

	wantEvidence(t, out, []string{"no status reported", "Pod/worker phase=Running", "| fake logs"}, nil)
	errorstest.WantError(t, err, errors.ErrCodeInternal, "DynamoGraphDeployment not ready")
	if !stderrors.Is(err, errors.New(errors.ErrCodeTimeout, "")) {
		t.Errorf("error = %v, want the timeout still in its chain", err)
	}
	if strings.Contains(err.Error(), "worker") {
		t.Errorf("error = %v, want it unchanged by the evidence", err)
	}
}

// The evidence can outlast the check's deadline, which the image-pull diagnosis
// depends on, so the diagnosis must read its pods first.
func TestDeployInferenceWorkloadDiagnosesImagePullFirst(t *testing.T) {
	t.Setenv(envWorkloadReadyTimeout, "50ms")
	pod := evidencePod("worker", false, 0)
	pod.Status.ContainerStatuses[0].State = v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}
	client := fake.NewClientset(pod)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{dynamoDeploymentGVR: "DynamoGraphDeploymentList"})
	lists := 0
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if lists++; lists == 1 {
			return false, nil, nil
		}
		return true, nil, stderrors.New("deadline used up")
	})
	var err error
	out := captureStdout(t, func() {
		err = deployInferenceWorkload(&validators.Context{Ctx: t.Context(), Clientset: client, DynamicClient: dyn}, &inferenceWorkloadConfig{
			namespace: evidenceNamespace, gpuCount: 1, model: "m", routerMode: "kv",
			routingMode: inferenceRoutingModeDynamoRouter, dynamoRuntimeTag: "1.0.0",
		})
	})
	if err == nil || !strings.Contains(err.Error(), "worker") {
		t.Errorf("error = %v, want it to name the pod that cannot pull", err)
	}
	wantEvidence(t, out, []string{"no status reported", "pods: read failed:"}, nil)
}

func creOwned(obj *unstructured.Unstructured, ownerKind, ownerName string) *unstructured.Unstructured {
	now := metav1.Now()
	obj.SetDeletionTimestamp(&now)
	obj.SetFinalizers([]string{"foregroundDeletion"})
	obj.SetOwnerReferences([]metav1.OwnerReference{{
		Kind: ownerKind, Name: ownerName, UID: "u", BlockOwnerDeletion: ptr.To(true),
	}})
	return obj
}

// creStrandedWorkload is a TrainJob held in foreground deletion by Jobs whose
// pods still carry the job-tracking finalizer. As CRE creates them, the launcher
// pod lacks the CRE job label.
func creStrandedWorkload() (*dynamicfake.FakeDynamicClient, *fake.Clientset) {
	const trainJob = "job-ours-job-workload"
	creAPI := creAPIGroup + "/" + versionV1alpha1
	jobSet := creOwned(creLabeled(jobSetGVR.GroupVersion().String(), "JobSet", trainJob, "l", "v"), "TrainJob", trainJob)
	jobSet.Object["status"] = map[string]any{"conditions": []any{
		map[string]any{"type": "Completed", "status": "True", "reason": "AllJobsCompleted"},
	}}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), creDynamicListKinds(),
		creLabeled(creAPI, "Certification", "cert-ours", creLabelCertification, "cert-ours"),
		creLabeled(creAPI, "Workflow", "wf-ours", creLabelCertification, "cert-ours"),
		creLabeled(creAPI, "Job", "job-ours", creLabelWorkflow, "wf-ours"),
		creOwned(creLabeled("trainer.kubeflow.org/v1alpha1", "TrainJob", trainJob, creLabelJob, "job-ours"), "Job", "job-ours"),
		jobSet,
		creLabeled(jobSetGVR.GroupVersion().String(), "JobSet", "someone-elses", "l", "v"),
	)
	creCascadeWorkflowDelete(dyn, creTestNamespace, "wf-ours")

	owned := func(name, ownerKind, ownerName, finalizer string, labels map[string]string) metav1.ObjectMeta {
		now := metav1.Now()
		return metav1.ObjectMeta{
			Name: name, Namespace: creTestNamespace, Labels: labels, DeletionTimestamp: &now, Finalizers: []string{finalizer},
			OwnerReferences: []metav1.OwnerReference{{Kind: ownerKind, Name: ownerName, UID: "u", BlockOwnerDeletion: ptr.To(true)}},
		}
	}
	client := fake.NewClientset(
		&batchv1.Job{ObjectMeta: owned("node-0", "JobSet", trainJob, "foregroundDeletion", map[string]string{jobSetNameKey: trainJob})},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: creTestNamespace}},
		&v1.Pod{
			ObjectMeta: owned("node-0-0", "Job", "node-0", "batch.kubernetes.io/job-tracking", map[string]string{creLabelJob: "job-ours", jobSetNameKey: trainJob}),
			Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "node", Env: []v1.EnvVar{{Name: "E", Value: "env-must-not-appear"}}}}},
			Status:     v1.PodStatus{Phase: v1.PodSucceeded},
		},
		&v1.Pod{
			ObjectMeta: owned("launcher-0-0", "Job", "launcher-0", "batch.kubernetes.io/job-tracking", map[string]string{jobSetNameKey: trainJob}),
			Status:     v1.PodStatus{Phase: v1.PodRunning},
		},
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: creTestNamespace}},
	)
	return dyn, client
}

// TestTeardownCRECertificationReportsWhatHoldsTheWorkload covers the gap a
// stuck foreground deletion left: the error named the TrainJob but not the
// dependent that held it.
func TestTeardownCRECertificationReportsWhatHoldsTheWorkload(t *testing.T) {
	dyn, client := creStrandedWorkload()
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()

	var err error
	out := captureStdout(t, func() {
		err = teardownCRECertification(ctx, dyn, client, creTestNamespace, "cert-ours")
	})

	errorstest.WantError(t, err, errors.ErrCodeTimeout, "teardown could not be confirmed")
	if !stderrors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want the original cause still in its chain", err)
	}
	for where, text := range map[string]string{"stdout": out, "error": err.Error()} {
		t.Run(where, func(t *testing.T) {
			wantEvidence(t, text, []string{
				"TrainJob/job-ours-job-workload deletionTimestamp=2", "owners=[Job/job-ours(blocking)]",
				"JobSet/job-ours-job-workload deletionTimestamp=2", "Completed=True(AllJobsCompleted)",
				"Job/node-0 deletionTimestamp=2", "finalizers=[foregroundDeletion] owners=[JobSet/job-ours-job-workload(blocking)]",
				"Pod/node-0-0 deletionTimestamp=2", "finalizers=[batch.kubernetes.io/job-tracking] owners=[Job/node-0(blocking)]",
				"Pod/launcher-0-0 deletionTimestamp=2",
			}, []string{"someone-elses", "unrelated", "env-must-not-appear"})
		})
	}
}

func TestCRETeardownEvidenceForbidden(t *testing.T) {
	tests := []struct {
		name string
		deny func(*dynamicfake.FakeDynamicClient, *fake.Clientset)
		want []string
	}{
		{"trainjobs", func(d *dynamicfake.FakeDynamicClient, _ *fake.Clientset) {
			d.PrependReactor(forbid("list", trainJobGVR.Resource))
		}, []string{"TrainJob: not fully read:", "Pod/node-0-0"}},
		{"jobsets", func(d *dynamicfake.FakeDynamicClient, _ *fake.Clientset) {
			d.PrependReactor(forbid("list", jobSetGVR.Resource))
		}, []string{"TrainJob/job-ours", "JobSet: not fully read:", "Job/node-0", "Pod/node-0-0"}},
		{"jobs", func(_ *dynamicfake.FakeDynamicClient, c *fake.Clientset) {
			c.PrependReactor(forbid("list", "jobs"))
		}, []string{"JobSet/job-ours", "Job: not fully read:", "Pod/node-0-0"}},
		{"pods", func(_ *dynamicfake.FakeDynamicClient, c *fake.Clientset) {
			c.PrependReactor(forbid("list", "pods"))
		}, []string{"JobSet/job-ours", "Job/node-0", "Pod: not fully read:"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dyn, client := creStrandedWorkload()
			tt.deny(dyn, client)
			evidence := creTeardownEvidence(t.Context(), dyn, client, creTestNamespace, []string{"job-ours"})
			wantEvidence(t, strings.Join(evidence.lines, "\n"), append(tt.want, "forbidden"), nil)
		})
	}
}

// A page that is not the whole list must not read as "none".
func TestCRETeardownEvidencePartialList(t *testing.T) {
	labels := map[string]string{jobSetNameKey: "job-ours-job-workload"}
	dyn, client := creStrandedWorkload()
	dyn.PrependReactor("list", jobSetGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{}
		list.SetContinue("more")
		return true, list, nil
	})
	client.PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &batchv1.JobList{ListMeta: metav1.ListMeta{Continue: "more"}, Items: []batchv1.Job{{ObjectMeta: metav1.ObjectMeta{Name: "node-0", Labels: labels}}}}, nil
	})
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &v1.PodList{ListMeta: metav1.ListMeta{Continue: "more"}, Items: []v1.Pod{{ObjectMeta: metav1.ObjectMeta{Name: "node-0-0", Labels: labels}}}}, nil
	})
	evidence := creTeardownEvidence(t.Context(), dyn, client, creTestNamespace, []string{"job-ours"})
	wantEvidence(t, strings.Join(evidence.lines, "\n"), []string{
		"JobSet: not fully read:", "Job: not fully read:", "Pod: not fully read:", "only the first 200 objects", "Job/node-0 ", "Pod/node-0-0 ",
	}, []string{"JobSet: none"})
}

// One pod list being partial must not hide that the other failed.
func TestCRETeardownEvidenceKeepsBothPodListErrors(t *testing.T) {
	dyn, client := creStrandedWorkload()
	client.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if strings.Contains(action.(k8stesting.ListAction).GetListRestrictions().Labels.String(), jobSetNameKey) {
			return true, nil, stderrors.New("denied by test")
		}
		return true, &v1.PodList{ListMeta: metav1.ListMeta{Continue: "more"}, Items: []v1.Pod{{
			ObjectMeta: metav1.ObjectMeta{Name: "node-0-0", Labels: map[string]string{creLabelJob: "job-ours"}},
		}}}, nil
	})
	evidence := creTeardownEvidence(t.Context(), dyn, client, creTestNamespace, []string{"job-ours"})
	wantEvidence(t, strings.Join(evidence.lines, "\n"), []string{
		"Pod: not fully read:", "only the first 200 objects", "denied by test", "Pod/node-0-0 ",
	}, nil)
}

// With the TrainJob and its JobSet already gone, a worker pod's label is what
// leads to the Jobs and the launcher.
func TestCRETeardownEvidenceWithoutOwners(t *testing.T) {
	_, client := creStrandedWorkload()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), creDynamicListKinds())
	evidence := creTeardownEvidence(t.Context(), dyn, client, creTestNamespace, []string{"job-ours"})
	out := strings.Join(evidence.lines, "\n")
	wantEvidence(t, out, []string{
		"TrainJob: none", "JobSet: none", "Job/node-0 ", "Pod/launcher-0-0 ",
	}, []string{"unrelated"})
	if got := strings.Count(out, "Pod/node-0-0 "); got != 1 {
		t.Errorf("worker pod listed %d times, want once:\n%s", got, out)
	}
}

// The termination message keeps only its first TerminationLogMaxSize bytes, so
// the evidence must leave room for the error that explains the run.
func TestCRETeardownEvidenceLeavesRoomForThePrimaryError(t *testing.T) {
	client := fake.NewClientset()
	for i := range 100 {
		if err := client.Tracker().Add(&v1.Pod{ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("pod-%03d-%s", i, strings.Repeat("x", 200)), Namespace: creTestNamespace,
			Labels: map[string]string{creLabelJob: "job-ours"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), creDynamicListKinds())

	var err error
	out := captureStdout(t, func() {
		err = creTeardownFailure(t.Context(), dyn, client, errors.New(errors.ErrCodeTimeout, "teardown cause"),
			creTestNamespace, "cert-ours", newCREWorkloadTracker("job-ours"))
	})
	err = creCleanupFailure("cre-training-goodput", errors.New(errors.ErrCodeNotFound, "primary cause"), err)

	errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
	msg := err.Error()[:min(len(err.Error()), defaults.TerminationLogMaxSize)]
	wantEvidence(t, msg, []string{"teardown cause", "primary cause", "Pod/pod-000"}, nil)
	if got := strings.Count(out, "\nPod/"); got != defaults.WaitEvidenceMaxObjects {
		t.Errorf("listed %d pods, cap is %d", got, defaults.WaitEvidenceMaxObjects)
	}
	wantEvidence(t, out, []string{fmt.Sprintf("Pod: %d more not listed", 100-defaults.WaitEvidenceMaxObjects)}, nil)
}

func TestCRETeardownEvidenceWithoutClientset(t *testing.T) {
	dyn, _ := creStrandedWorkload()
	evidence := creTeardownEvidence(t.Context(), dyn, nil, creTestNamespace, []string{"job-ours"})
	wantEvidence(t, strings.Join(evidence.lines, "\n"), []string{"TrainJob/job-ours", "no Kubernetes client"}, nil)
}

// Tests replace signalContext, so this pins its production value: no other
// source shows a SIGTERM that comes after the check's deadline.
func TestEvidenceSignalSource(t *testing.T) {
	if reflect.ValueOf(signalContext).Pointer() != reflect.ValueOf(validators.SignalContext).Pointer() {
		t.Error("signalContext is not validators.SignalContext")
	}
}

// After the deadline the check's own context reports only DeadlineExceeded.
func TestEvidenceContextEndsOnSignalAfterDeadline(t *testing.T) {
	signal, terminate := context.WithCancel(t.Context())
	defer terminate()
	original := signalContext
	signalContext = func(context.Context) context.Context { return signal }
	defer func() { signalContext = original }()

	expired, cancelExpired := context.WithDeadline(t.Context(), time.Now().Add(-time.Minute))
	defer cancelExpired()
	ctx, cancel := evidenceContext(expired)
	defer cancel()
	if ctx.Err() != nil {
		t.Fatalf("context ended before the signal: %v", ctx.Err())
	}
	terminate()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("context survived a signal that came after the deadline")
	}

	dyn, client := creStrandedWorkload()
	evidence := creTeardownEvidence(expired, dyn, client, creTestNamespace, []string{"job-ours"})
	if want := []string{"not read: the check was interrupted"}; !slices.Equal(evidence.lines, want) {
		t.Errorf("evidence = %q, want %q", evidence.lines, want)
	}
	if n := len(client.Actions()) + len(dyn.Actions()); n != 0 {
		t.Errorf("made %d API calls after the signal, want none", n)
	}
}

// Every read is bounded on its own, so one that hangs leaves time for the rest.
func TestEvidenceBoundsEachRequest(t *testing.T) {
	const (
		podList = `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"name":"worker","namespace":"ns",` +
			`"labels":{"` + jobSetNameKey + `":"js"}},"status":{"phase":"Running","containerStatuses":[{"name":"main","state":{"running":{}}}]}}]}`
	)
	tests := []struct {
		name string
		read func(*validators.Context)
		want map[string]int
	}{
		{"readiness", func(check *validators.Context) {
			reportInferenceReadyTimeout(check, io.Discard, "ns", errReadyTimeout)
		}, map[string]int{inferenceDeploymentName: 1, "pods": 1, "log": 1}},
		{"CRE teardown", func(check *validators.Context) {
			creTeardownEvidence(check.Ctx, check.DynamicClient, check.Clientset, "ns", []string{"job-ours"})
		}, map[string]int{"trainjobs": 1, "jobsets": 1, "pods": 2, "jobs": 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := map[string]int{}
			config := &rest.Config{Host: "http://cluster.invalid", Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resource := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
				got[resource]++
				deadline, ok := r.Context().Deadline()
				if left := time.Until(deadline); !ok || left > defaults.WaitEvidenceRequestTimeout {
					t.Errorf("%s read has %v left (deadline set: %v), want at most %v", resource, left, ok, defaults.WaitEvidenceRequestTimeout)
				}
				body := map[string]string{
					"pods":                  podList,
					"jobs":                  `{"kind":"JobList","apiVersion":"batch/v1","items":[]}`,
					"log":                   "ok\n",
					inferenceDeploymentName: `{"kind":"DynamoGraphDeployment","apiVersion":"nvidia.com/v1alpha1","status":{}}`,
				}[resource]
				if body == "" {
					body = `{"kind":"List","apiVersion":"v1","items":[]}`
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			client, err := kubernetes.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			dyn, err := dynamic.NewForConfig(config)
			if err != nil {
				t.Fatal(err)
			}
			tt.read(&validators.Context{Ctx: t.Context(), Clientset: client, DynamicClient: dyn})
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("reads = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPodEvidenceMarksPartialList(t *testing.T) {
	client := fake.NewClientset()
	client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &v1.PodList{ListMeta: metav1.ListMeta{Continue: "more"}, Items: []v1.Pod{*evidencePod("frontend", true, 0)}}, nil
	})
	out := newEvidenceBuffer(defaults.WaitEvidenceMaxLines, defaults.WaitEvidenceMaxBytes)
	addPodEvidence(t.Context(), out, client, evidenceNamespace)
	if want := "pods: 1 (first page only)"; out.lines[0] != want {
		t.Errorf("first line = %q, want %q", out.lines[0], want)
	}
}

// One pod with many failing containers must not use up the other pods' share.
func TestPodEvidenceCapsEachPod(t *testing.T) {
	tests := []struct {
		name  string
		width int
	}{
		{"line cap", 1},
		{"byte cap", 600},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			crowded := evidencePod("crowded", false, 5)
			for i := range 5 {
				status := *crowded.Status.ContainerStatuses[0].DeepCopy()
				status.Name = fmt.Sprintf("extra-%d", i)
				crowded.Status.ContainerStatuses = append(crowded.Status.ContainerStatuses, status)
			}
			client := fake.NewClientset(crowded, evidencePod("later", false, 1))
			serveLogs(client, func(bool) (string, error) {
				return strings.Repeat(strings.Repeat("x", tt.width)+"\n", 50), nil
			})
			out := newEvidenceBuffer(defaults.WaitEvidenceMaxLines, defaults.WaitEvidenceMaxBytes)
			addPodEvidence(t.Context(), out, client, evidenceNamespace)

			start, end := slices.Index(out.lines, "Pod/crowded:"), slices.Index(out.lines, "Pod/later:")
			if start < 0 || end < start {
				t.Fatalf("sections at %d and %d, want the crowded pod's and then the later one's", start, end)
			}
			section := out.lines[start:end]
			if size := len(strings.Join(section, "\n")); len(section) > defaults.WaitEvidencePodMaxLines || size > defaults.WaitEvidencePodMaxBytes {
				t.Errorf("section has %d lines and %d bytes, caps are %d and %d",
					len(section), size, defaults.WaitEvidencePodMaxLines, defaults.WaitEvidencePodMaxBytes)
			}
			if last := section[len(section)-1]; last != evidenceTruncated {
				t.Errorf("section ends in %q, want the truncation marker", last)
			}
			if later := strings.Join(out.lines[end:], "\n"); !strings.Contains(later, "previous logs of main") {
				t.Errorf("the later pod's logs are missing:\n%s", later)
			}
		})
	}
}

func TestPodSectionSelectsWhatFailed(t *testing.T) {
	running := v1.ContainerState{Running: &v1.ContainerStateRunning{}}
	exited := func(code int32) v1.ContainerState {
		return v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: code}}
	}
	pod := evidencePod("worker", false, 0)
	pod.Status.Conditions = append(pod.Status.Conditions,
		v1.PodCondition{Type: v1.PodScheduled, Status: v1.ConditionTrue, Reason: "MetCondition"})
	pod.Status.InitContainerStatuses = []v1.ContainerStatus{{Name: "init-done", State: exited(0)}}
	pod.Status.ContainerStatuses = []v1.ContainerStatus{
		{Name: "sidecar-ready", Ready: true, State: running},
		{Name: "never-started", State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "PodInitializing"}}},
		{Name: "starting", State: running},
		{Name: "failed", State: exited(1)},
		{Name: "crashing", RestartCount: 3, State: running, LastTerminationState: exited(137)},
	}
	client := fake.NewClientset()
	out := strings.Join(podSection(t.Context(), client, pod).lines, "\n")

	wantEvidence(t, out, []string{
		"condition Ready=False ContainersNotReady",
		"container never-started: waiting reason=PodInitializing", "container starting: running", "container failed: terminated",
		"container crashing: running", "container crashing: previously terminated",
	}, []string{"MetCondition", "init-done", "sidecar-ready"})

	reads := make([]string, 0, len(client.Actions()))
	for _, action := range client.Actions() {
		opts := action.(k8stesting.GenericAction).GetValue().(*v1.PodLogOptions)
		reads = append(reads, fmt.Sprintf("%s previous=%v", opts.Container, opts.Previous))
	}
	want := []string{"starting previous=false", "failed previous=false", "crashing previous=false", "crashing previous=true"}
	if !slices.Equal(reads, want) {
		t.Errorf("log reads = %q, want %q", reads, want)
	}
}

// A ready pod held in deletion can be what blocks the rest, so it is explained.
func TestPodEvidenceExplainsDeletingReadyPod(t *testing.T) {
	deleting := evidencePod("deleting", true, 0)
	deleting.DeletionTimestamp = ptr.To(metav1.NewTime(time.Date(2026, 12, 1, 2, 3, 4, 0, time.UTC)))
	deleting.Finalizers = []string{"test/hold"}
	out := newEvidenceBuffer(defaults.WaitEvidenceMaxLines, defaults.WaitEvidenceMaxBytes)
	addPodEvidence(t.Context(), out, fake.NewClientset(deleting, evidencePod("a-ready", true, 0)), evidenceNamespace)
	wantEvidence(t, strings.Join(out.lines, "\n"), []string{
		"Pod/deleting phase=Running ready=1/1 restarts=0 node=gpu-node deletionTimestamp=2026-12-01T02:03:04Z",
		"\nPod/deleting:", "container main: running",
	}, []string{"\nPod/a-ready:"})
}

func TestPodEvidenceReadsMostRestartedPods(t *testing.T) {
	const pods = defaults.WaitEvidenceMaxLogPods + 3
	client := fake.NewClientset()
	var want []string
	// Names sort against the restart counts, so name order alone fails.
	for i := range pods {
		if err := client.Tracker().Add(evidencePod(fmt.Sprintf("worker-%02d", i), false, int32(i+1))); err != nil {
			t.Fatal(err)
		}
		if i >= pods-defaults.WaitEvidenceMaxLogPods {
			want = append(want, fmt.Sprintf("Pod/worker-%02d:", i))
		}
	}
	slices.Reverse(want)
	out := newEvidenceBuffer(defaults.WaitEvidenceMaxLines, defaults.WaitEvidenceMaxBytes)
	addPodEvidence(t.Context(), out, client, evidenceNamespace)

	var got []string
	for _, line := range out.lines {
		if strings.HasPrefix(line, "Pod/") {
			got = append(got, line)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("sections = %q, want %q", got, want)
	}
}

// CRE's label on the JobSet is the only lead once the TrainJob is gone and no
// worker pod is left.
func TestCRETeardownEvidenceFollowsLabeledJobSet(t *testing.T) {
	const jobSet = "orphaned"
	byJobSet := map[string]string{jobSetNameKey: jobSet}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), creDynamicListKinds(),
		creLabeled(jobSetGVR.GroupVersion().String(), "JobSet", jobSet, creLabelJob, "job-ours"),
		creLabeled(jobSetGVR.GroupVersion().String(), "JobSet", "someone-elses", creLabelJob, "job-theirs"))
	client := fake.NewClientset(
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "a-live", Namespace: creTestNamespace, Labels: byJobSet}},
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "z-deleting", Namespace: creTestNamespace, Labels: byJobSet,
			DeletionTimestamp: ptr.To(metav1.Now()), Finalizers: []string{"foregroundDeletion"}}},
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher-0-0", Namespace: creTestNamespace, Labels: byJobSet}},
	)
	out := strings.Join(creTeardownEvidence(t.Context(), dyn, client, creTestNamespace, []string{"job-ours"}).lines, "\n")
	wantEvidence(t, out, []string{
		"TrainJob: none", "JobSet/orphaned ", "Job/z-deleting ", "Job/a-live ", "Pod/launcher-0-0 ",
	}, []string{"someone-elses"})
	if strings.Index(out, "Job/z-deleting ") > strings.Index(out, "Job/a-live ") {
		t.Errorf("the Job being deleted is not listed first:\n%s", out)
	}
}

// With no JobSet name to select by, a List could match nothing, so none is sent.
func TestCRETeardownEvidenceAllGone(t *testing.T) {
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), creDynamicListKinds())
	client := fake.NewClientset(
		&batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: creTestNamespace}},
		&v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: creTestNamespace}},
	)
	evidence := creTeardownEvidence(t.Context(), dyn, client, creTestNamespace, []string{"job-ours"})
	if want := []string{"TrainJob: none", "JobSet: none", "Job: none", "Pod: none"}; !slices.Equal(evidence.lines, want) {
		t.Errorf("evidence = %q, want %q", evidence.lines, want)
	}
	lists := make([]string, 0, len(client.Actions()))
	for _, action := range client.Actions() {
		lists = append(lists, action.GetVerb()+" "+action.GetResource().Resource)
	}
	if want := []string{"list pods"}; !slices.Equal(lists, want) {
		t.Errorf("reads = %q, want only the List by CRE label", lists)
	}
}
