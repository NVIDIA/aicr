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

package validator

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	restclient "k8s.io/client-go/rest"
	fakerest "k8s.io/client-go/rest/fake"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
)

// checkOutcome is what one fake validator check does, as a real validator
// image built on validators.Run would.
type checkOutcome struct {
	// Exit is the validator container's exit code.
	Exit int32 `json:"exit,omitempty"`
	// Stamp prints the result-schema stamp, carrying the Job's result nonce,
	// and the platform line, as validators.Run does before the check runs.
	Stamp bool `json:"stamp,omitempty"`
	// Termination is the container's termination message; validators.Run
	// writes one for every deliberate skip and failure.
	Termination string `json:"termination,omitempty"`
	// Log lines follow the stamp in the container's stdout.
	Log []string `json:"log,omitempty"`
	// Never leaves the Job running: no condition, no pod.
	Never bool `json:"never,omitempty"`
	// Deadline ends the Job as Kubernetes does when it outlives its
	// activeDeadlineSeconds: Failed/DeadlineExceeded, with the pod deleted.
	Deadline bool `json:"deadline,omitempty"`
	// CancelOnStart cancels the run when this check's Job is created.
	CancelOnStart bool `json:"cancelOnStart,omitempty"`
}

// baselineImageDigest is the registry digest every fake validator pod reports
// as its container's imageID.
const baselineImageDigest = "sha256:0000000000000000000000000000000000000000000000000000000000000001"

// defaultOutcome is what a check a scenario does not name does: it passes,
// and an observation-only check marks its pass as an observation, as a real
// image built on validators.Run does.
func defaultOutcome(check string) checkOutcome {
	o := checkOutcome{Stamp: true}
	if v1.IsObservationOnlyCheck(check) {
		o.Log = []string{ctrf.ExtraLinePrefix + `{"` + ctrf.ExtraKeyObservationOnly + `":"true"}`}
	}
	return o
}

// stdout renders the container's stdout for a Job carrying nonce.
func (o checkOutcome) stdout(nonce string) string {
	var lines []string
	if o.Stamp {
		stamp, err := json.Marshal(map[string]string{
			ctrf.ExtraKeyResultSchema: ctrf.ResultSchemaVersion,
			ctrf.ExtraKeyInputVersion: strconv.Itoa(v1.ValidationInputVersion),
			ctrf.ExtraKeyResultNonce:  nonce,
		})
		if err != nil {
			panic(err)
		}
		platform, err := json.Marshal("linux/amd64")
		if err != nil {
			panic(err)
		}
		lines = append(lines, ctrf.ExtraLinePrefix+string(stamp), ctrf.PlatformLinePrefix+string(platform))
	}
	return strings.Join(append(lines, o.Log...), "\n")
}

// baselineClient is a fake cluster whose validator Jobs end as outcomes says,
// keyed by check name; a check outcomes does not name takes defaultOutcome.
// cancel runs when a CancelOnStart check's Job is created.
func baselineClient(t *testing.T, outcomes map[string]checkOutcome, cancel context.CancelFunc) kubernetes.Interface {
	t.Helper()
	cs := fake.NewSimpleClientset()
	// prepareCluster applies the run's namespace, ServiceAccount and RBAC
	// with server-side apply; answer each with the object it sent.
	applied := map[string]func() runtime.Object{
		"namespaces":          func() runtime.Object { return &corev1.Namespace{} },
		"serviceaccounts":     func() runtime.Object { return &corev1.ServiceAccount{} },
		"roles":               func() runtime.Object { return &rbacv1.Role{} },
		"rolebindings":        func() runtime.Object { return &rbacv1.RoleBinding{} },
		"clusterroles":        func() runtime.Object { return &rbacv1.ClusterRole{} },
		"clusterrolebindings": func() runtime.Object { return &rbacv1.ClusterRoleBinding{} },
	}
	cs.PrependReactor("patch", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		newObj, ok := applied[a.GetResource().Resource]
		if !ok {
			return false, nil, nil
		}
		obj := newObj()
		if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), obj); err != nil {
			t.Error(err)
			return true, nil, err
		}
		return true, obj, nil
	})
	var mu sync.Mutex
	podLogs := map[string]string{}
	cs.PrependReactor("patch", "jobs", func(a clienttesting.Action) (bool, runtime.Object, error) {
		var j batchv1.Job
		if err := json.Unmarshal(a.(clienttesting.PatchAction).GetPatch(), &j); err != nil {
			t.Error(err)
			return true, nil, err
		}
		check := j.Labels[labels.Validator]
		outcome, named := outcomes[check]
		if !named {
			outcome = defaultOutcome(check)
		}
		if outcome.CancelOnStart {
			cancel()
		}
		if outcome.Deadline {
			j.Status.Conditions = []batchv1.JobCondition{{
				Type: batchv1.JobFailed, Status: corev1.ConditionTrue,
				Reason: batchv1.JobReasonDeadlineExceeded, Message: "Job was active longer than specified deadline",
			}}
		}
		if !outcome.Never && !outcome.Deadline {
			cond := batchv1.JobComplete
			phase := corev1.PodSucceeded
			if outcome.Exit != 0 {
				cond, phase = batchv1.JobFailed, corev1.PodFailed
			}
			j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue}}
			p := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: j.Name + "-pod", Namespace: j.Namespace,
					Labels: map[string]string{"batch.kubernetes.io/job-name": j.Name},
				},
				Spec: j.Spec.Template.Spec,
				Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{{
					Name:    "validator",
					ImageID: validatorImageID(&j),
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
						ExitCode: outcome.Exit, Message: outcome.Termination,
					}},
				}}},
			}
			if err := cs.Tracker().Add(p); err != nil {
				t.Error(err)
				return true, nil, err
			}
			mu.Lock()
			podLogs[j.Namespace+"/"+p.Name] = outcome.stdout(jobNonce(&j))
			mu.Unlock()
		}
		if err := cs.Tracker().Add(&j); err != nil {
			t.Error(err)
			return true, nil, err
		}
		return true, &j, nil
	})
	cs.PrependReactor("patch", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, &corev1.ConfigMap{}, nil
	})
	return logsClient{Interface: cs, logs: func(namespace, pod string) string {
		mu.Lock()
		defer mu.Unlock()
		return podLogs[namespace+"/"+pod]
	}}
}

// validatorImageID is the imageID a kubelet reports for the Job's validator
// container: its repository at baselineImageDigest.
func validatorImageID(j *batchv1.Job) string {
	for _, c := range j.Spec.Template.Spec.Containers {
		if c.Name != "validator" {
			continue
		}
		repo := c.Image
		if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
			repo = repo[:i]
		}
		return repo + "@" + baselineImageDigest
	}
	return ""
}

// jobNonce returns the result nonce DeployJob gave the Job's containers.
func jobNonce(j *batchv1.Job) string {
	for _, c := range j.Spec.Template.Spec.Containers {
		for _, env := range c.Env {
			if env.Name == v1.ResultNonceEnv {
				return env.Value
			}
		}
	}
	return ""
}

// logsClient serves pod logs from logs instead of the fake clientset's fixed
// "fake logs" body.
type logsClient struct {
	kubernetes.Interface
	logs func(namespace, pod string) string
}

func (c logsClient) CoreV1() corev1client.CoreV1Interface {
	return logsCoreV1{CoreV1Interface: c.Interface.CoreV1(), logs: c.logs}
}

type logsCoreV1 struct {
	corev1client.CoreV1Interface
	logs func(namespace, pod string) string
}

func (c logsCoreV1) Pods(namespace string) corev1client.PodInterface {
	return logsPods{PodInterface: c.CoreV1Interface.Pods(namespace), namespace: namespace, logs: c.logs}
}

type logsPods struct {
	corev1client.PodInterface
	namespace string
	logs      func(namespace, pod string) string
}

func (p logsPods) GetLogs(name string, _ *corev1.PodLogOptions) *restclient.Request {
	body := p.logs(p.namespace, name)
	client := &fakerest.RESTClient{
		NegotiatedSerializer: scheme.Codecs.WithoutConversion(),
		GroupVersion:         corev1.SchemeGroupVersion,
		VersionedAPIPath:     "/api/v1",
		Client: fakerest.CreateHTTPClient(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}
	return client.Request().Namespace(p.namespace).Name(name).Resource("pods").SubResource("log")
}

// TestBaselineFakeCheckOutcome proves the baseline's fake checks reach the CTRF
// report the way a real validator image's output does: exit code, skip reason,
// termination message and result stamp.
func TestBaselineFakeCheckOutcome(t *testing.T) {
	const check = "operator-health"
	tests := []struct {
		name       string
		outcome    checkOutcome
		wantStatus string
		wantExtra  map[string]string
	}{
		{
			name:       "exit 1 fails",
			outcome:    checkOutcome{Exit: 1, Stamp: true},
			wantStatus: ctrf.StatusFailed,
		},
		{
			name: "exit 2 with a skip reason skips with that reason",
			outcome: checkOutcome{
				Exit: 2, Stamp: true, Termination: "operator not in recipe",
				Log: []string{ctrf.ExtraLinePrefix + `{"skipReason":"component-not-in-recipe"}`},
			},
			wantStatus: ctrf.StatusSkipped,
			wantExtra:  map[string]string{ctrf.ExtraKeySkipReason: "component-not-in-recipe"},
		},
		{
			name:       "exit 0 with the stamp passes",
			outcome:    checkOutcome{Exit: 0, Stamp: true},
			wantStatus: ctrf.StatusPassed,
			wantExtra:  map[string]string{ctrf.ExtraKeyResultSchema: ctrf.ResultSchemaVersion},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cs := baselineClient(t, map[string]checkOutcome{check: tt.outcome}, cancel)
			v := New(WithVersion("0.0.0-baseline"), WithRunID("baseline"))
			result, err := v.runPhase(ctx, cs, nil, loadEmbeddedCatalog(t), catalogSelection{}, PhaseDeployment,
				validationWithChecks(map[Phase][]string{PhaseDeployment: {check}}))
			if err != nil {
				t.Fatalf("runPhase: %v", err)
			}
			tests := result.Report.Results.Tests
			if len(tests) != 1 {
				t.Fatalf("tests = %+v, want one", tests)
			}
			if tests[0].Status != tt.wantStatus {
				t.Errorf("status = %q, want %q (message %q)", tests[0].Status, tt.wantStatus, tests[0].Message)
			}
			for k, want := range tt.wantExtra {
				if got := tests[0].Extra[k]; got != want {
					t.Errorf("extra[%s] = %q, want %q (extra %v)", k, got, want, tests[0].Extra)
				}
			}
			if tt.outcome.Stamp {
				if imgs := tests[0].Images; len(imgs) == 0 || imgs[0].Platform != "linux/amd64" || imgs[0].Digest != baselineImageDigest {
					t.Errorf("images = %+v, want the validator image with platform linux/amd64 and digest %s", imgs, baselineImageDigest)
				}
			}
			if tt.outcome.Termination != "" && tests[0].Message != tt.outcome.Termination {
				t.Errorf("message = %q, want the termination message %q", tests[0].Message, tt.outcome.Termination)
			}
		})
	}
}
