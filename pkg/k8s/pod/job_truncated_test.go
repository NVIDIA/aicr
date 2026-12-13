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

package pod_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"aicr.run/pkg/k8s/pod"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// truncatingAPIServer serves just enough of the batch/v1 Jobs API for a Job
// wait: the initial Get returns a running Job, every watch closes at once, the
// first resync List is cut off mid-body, and later Lists return the Job
// complete.
func truncatingAPIServer(t *testing.T, http2 bool) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var lists atomic.Int32
	job := batchv1.Job{
		TypeMeta:   metav1.TypeMeta{APIVersion: "batch/v1", Kind: "Job"},
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default", ResourceVersion: "1"},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/apis/batch/v1/namespaces/default/jobs/j", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(job)
	})
	mux.HandleFunc("/apis/batch/v1/namespaces/default/jobs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("watch") == "true" {
			// An empty stream: the watch ends immediately, forcing a resume.
			w.WriteHeader(http.StatusOK)
			return
		}
		if lists.Add(1) == 1 {
			// Promise a body longer than what is sent, flush part of it,
			// then abort the response: the client sees a truncated body.
			w.Header().Set("Content-Length", "4096")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"kind":"JobList","apiVersion":"batch/v1","items":[`))
			w.(http.Flusher).Flush()
			panic(http.ErrAbortHandler)
		}
		done := job
		done.ResourceVersion = "5"
		done.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
		_ = json.NewEncoder(w).Encode(batchv1.JobList{
			TypeMeta: metav1.TypeMeta{APIVersion: "batch/v1", Kind: "JobList"},
			ListMeta: metav1.ListMeta{ResourceVersion: "5"},
			Items:    []batchv1.Job{done},
		})
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.EnableHTTP2 = http2
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, &lists
}

// TestWaitForJobTerminal_TruncatedReListRetries pins that a resync List whose
// response body is cut off, as when the control plane drops mid-response, is
// retried like any other transient failure, over HTTP/1.1 and HTTP/2, using
// the real client-go REST client rather than a fake.
func TestWaitForJobTerminal_TruncatedReListRetries(t *testing.T) {
	for _, tt := range []struct {
		name  string
		http2 bool
	}{{"http1.1", false}, {"http2", true}} {
		t.Run(tt.name, func(t *testing.T) {
			srv, lists := truncatingAPIServer(t, tt.http2)
			cfg := &rest.Config{Host: srv.URL, TLSClientConfig: rest.TLSClientConfig{Insecure: true}}
			if !tt.http2 {
				cfg.NextProtos = []string{"http/1.1"}
			}
			client, err := kubernetes.NewForConfig(cfg)
			if err != nil {
				t.Fatalf("client: %v", err)
			}

			job, err := pod.WaitForJobTerminal(context.Background(), client, "default", "j", 10*time.Second)
			if err != nil {
				t.Fatalf("WaitForJobTerminal() error = %v, want the completed Job after a retried List", err)
			}
			if job == nil || len(job.Status.Conditions) == 0 {
				t.Fatalf("expected the completed Job, got %+v", job)
			}
			if got := lists.Load(); got < 2 {
				t.Errorf("List calls = %d, want at least 2 (truncated, then complete)", got)
			}
		})
	}
}
