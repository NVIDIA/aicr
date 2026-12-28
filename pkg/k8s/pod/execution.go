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

package pod

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
)

// JobExecution is what an observation of a Job's pods establishes about
// whether the Job's container ever began running.
//
// Only Continuous licenses a negative claim. SawRunning deliberately
// over-reports — any sighting of a pod past the Pending phase counts, an
// evicted pod included — because a consumer that must decide between "never
// ran" and "cannot tell" fails safe toward the latter, so a false sighting
// costs certainty while a missed one would cost correctness.
type JobExecution struct {
	// SawRunning reports that at least one pod of the Job was seen past the
	// Pending phase, or with the named container running or terminated.
	SawRunning bool

	// Continuous reports that the observation was established and never
	// interrupted: the first List succeeded and no relist, List or Watch
	// failure, or watch error event followed. A false value means pod states
	// may have been missed, so SawRunning being false establishes nothing.
	Continuous bool

	// PendingReason is the last reason seen for a pod of the Job that had not
	// started: the PodScheduled condition's reason when it is not True (for
	// example Unschedulable), otherwise the named container's waiting reason
	// (for example ImagePullBackOff). Empty when none was seen.
	PendingReason string

	// PendingMessage is the message that accompanied PendingReason.
	PendingMessage string
}

// JobExecutionObserver watches every pod of a Job — not only the terminal
// ones ObserveJobPods narrows to — so it can tell whether any pod ever
// reached a running state, and why one did not.
type JobExecutionObserver struct {
	cancel context.CancelFunc
	done   chan struct{}

	mu             sync.Mutex
	sawRunning     bool
	established    bool
	broken         bool
	pendingReason  string
	pendingMessage string
}

// ObserveJobExecution starts watching the pods of the named Job until Stop is
// called or ctx ends. The watch is resumed from a fresh List whenever it ends;
// unlike ObserveJobPods, each resume marks the observation discontinuous,
// because the states missed between the two streams are exactly what a
// negative verdict would have to rule out.
func ObserveJobExecution(ctx context.Context, client kubernetes.Interface, namespace, jobName, containerName string) *JobExecutionObserver {
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	o := &JobExecutionObserver{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(o.done)
		o.run(ctx, parent, client, namespace, jobName, containerName)
	}()
	return o
}

// Stop ends the observation and returns what it established.
//
// A caller that wants a negative verdict must end the observation itself,
// with the context it passed still alive: that leaves nothing unobserved. One
// whose context expires or is canceled first gets an observation that is
// reported as discontinuous however whole it looks, and so licenses nothing.
// That is the honest reading — the window it covers is then the caller's
// rather than the Job's, and a pod that had not started yet may have been
// seconds away.
func (o *JobExecutionObserver) Stop() JobExecution {
	o.cancel()
	<-o.done
	return o.snapshot()
}

// snapshot returns the current observation without ending it.
func (o *JobExecutionObserver) snapshot() JobExecution {
	o.mu.Lock()
	defer o.mu.Unlock()
	return JobExecution{
		SawRunning:     o.sawRunning,
		Continuous:     o.established && !o.broken,
		PendingReason:  o.pendingReason,
		PendingMessage: o.pendingMessage,
	}
}

// warn logs a non-context failure of the observation loop. Only the first
// failure of a streak warns; repeats are logged at debug, because an
// apiserver outage lasting the wait would otherwise produce one record per
// backoff interval for as long as the check runs. JobPodObserver.warn holds
// the same line for the same reason.
func (o *JobExecutionObserver) warn(ctx context.Context, msg, namespace, jobName string, failures int, err error) {
	level := slog.LevelWarn
	if failures > 0 {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, msg, "namespace", namespace, "job", jobName, "error", err)
}

func (o *JobExecutionObserver) run(ctx, parent context.Context, client kubernetes.Interface, namespace, jobName, containerName string) {
	// A parent that died under the observation truncates it, and a truncated
	// observation cannot license a negative verdict: the window it covers is
	// the caller's, not the Job's.
	//
	// The parent context is what decides, not a flag Stop sets, because Stop
	// may be called at any point after the parent dies — including before
	// this goroutine notices — and the question is not who called first but
	// whether the observation reached its own end.
	//
	// The common path has no error in it at all: the loop parked on a
	// healthy watch, the parent expiring, consume returning, the loop
	// condition failing. Nothing below would mark that gap.
	defer func() {
		if parent.Err() != nil {
			o.breakContinuity()
		}
	}()
	selector := jobNameLabel + "=" + jobName
	failures := 0
	for ctx.Err() == nil {
		list, err := client.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			// A failure caused by the caller ending the observation is not a
			// gap in it: nothing happened after it that could have been
			// missed, because nothing was being watched for any more. Every
			// other failure is a gap, the deferred break above included.
			if ctx.Err() == nil {
				o.warn(ctx, "failed to list the Job's pods, breaking the execution observation",
					namespace, jobName, failures, err)
				o.breakContinuity()
			}
			o.backoff(ctx, failures)
			failures++
			continue
		}
		o.establish()
		for i := range list.Items {
			o.record(&list.Items[i], jobName, containerName)
		}

		w, err := client.CoreV1().Pods(namespace).Watch(ctx, metav1.ListOptions{
			LabelSelector:   selector,
			ResourceVersion: list.ResourceVersion,
		})
		if err != nil {
			if ctx.Err() == nil {
				o.warn(ctx, "failed to watch the Job's pods, breaking the execution observation",
					namespace, jobName, failures, err)
				o.breakContinuity()
			}
			o.backoff(ctx, failures)
			failures++
			continue
		}
		started := time.Now()
		events, errored := o.consume(ctx, w, jobName, containerName)
		w.Stop()
		if errored {
			o.breakContinuity()
		}
		healthy := watchWasHealthy(events, time.Since(started))
		if healthy {
			failures = 0
		}
		o.backoff(ctx, failures)
		if !healthy {
			failures++
		}
	}
}

// consume records events until the watch ends or ctx is done. It returns the
// number of events delivered before the watch ended, not counting an error
// event, and whether such an event ended it while ctx was still live. An
// Error event that arrives once ctx is done is the stream reporting its own
// cancellation, not a gap: nothing after it was being watched for.
func (o *JobExecutionObserver) consume(ctx context.Context, w watch.Interface, jobName, containerName string) (events int, errored bool) {
	for {
		select {
		case <-ctx.Done():
			// Drain what the watch already delivered: select picks at
			// random among ready cases, so a Running event buffered at the
			// moment of cancellation would otherwise be discarded half the
			// time, and it is the one event a negative verdict turns on.
			for {
				select {
				case event, ok := <-w.ResultChan():
					if !ok {
						return events, false
					}
					if event.Type == watch.Error {
						// Not a gap: the caller has already ended the
						// observation, and a canceled stream reports its own
						// cancellation as an Error event (the stream
						// watcher's decoder does not count "context
						// canceled" as an end of stream).
						return events, false
					}
					events++
					if p, isPod := event.Object.(*corev1.Pod); isPod {
						o.record(p, jobName, containerName)
					}
				default:
					return events, false
				}
			}
		case event, ok := <-w.ResultChan():
			if !ok {
				return events, false
			}
			if event.Type == watch.Error {
				// select picks at random when the context is done and an
				// event is ready, so this path can see the cancellation's
				// own Error event too.
				return events, ctx.Err() == nil
			}
			events++
			if p, isPod := event.Object.(*corev1.Pod); isPod {
				o.record(p, jobName, containerName)
			}
		}
	}
}

// establish marks the first successful List. A later one is a relist, which
// breaks continuity instead: the gap between the two streams may have held a
// pod state the observer never saw.
func (o *JobExecutionObserver) establish() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.established {
		o.broken = true
		return
	}
	o.established = true
}

// breakContinuity latches the observation as discontinuous.
func (o *JobExecutionObserver) breakContinuity() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.broken = true
}

// record folds p into the observation when p belongs to the Job.
func (o *JobExecutionObserver) record(p *corev1.Pod, jobName, containerName string) {
	if p.Labels[jobNameLabel] != jobName {
		return
	}
	running := podSawRunning(p, containerName)
	reason, message := pendingDiagnosis(p, containerName)

	o.mu.Lock()
	defer o.mu.Unlock()
	if running {
		o.sawRunning = true
	}
	if reason != "" {
		o.pendingReason, o.pendingMessage = reason, message
	}
}

// podSawRunning reports whether p shows that its container ever began
// running. A phase past Pending is enough on its own, since the kubelet only
// leaves Pending once a container has been created.
func podSawRunning(p *corev1.Pod, containerName string) bool {
	switch p.Status.Phase {
	case corev1.PodRunning, corev1.PodSucceeded, corev1.PodFailed:
		return true
	case corev1.PodPending, corev1.PodUnknown:
	}
	cs, found := ContainerStatus(p, containerName)
	if !found {
		return false
	}
	return cs.State.Running != nil || cs.State.Terminated != nil || cs.RestartCount > 0
}

// pendingDiagnosis returns why p has not started. An unscheduled pod is
// reported first: its containers carry no waiting reason worth reporting
// (ContainerCreating at best), while the scheduler's own reason names the
// cause. Both are empty when p is not pending for a stated reason.
func pendingDiagnosis(p *corev1.Pod, containerName string) (reason, message string) {
	if p.Status.Phase != corev1.PodPending {
		return "", ""
	}
	for _, c := range p.Status.Conditions {
		if c.Type != corev1.PodScheduled {
			continue
		}
		if c.Status != corev1.ConditionTrue {
			return strings.TrimSpace(c.Reason), strings.TrimSpace(c.Message)
		}
		break
	}
	cs, found := ContainerStatus(p, containerName)
	if !found || cs.State.Waiting == nil {
		return "", ""
	}
	return strings.TrimSpace(cs.State.Waiting.Reason), strings.TrimSpace(cs.State.Waiting.Message)
}

// backoff paces re-establishment so a stream that keeps ending cannot spin,
// on the same schedule as JobPodObserver.backoff.
func (o *JobExecutionObserver) backoff(ctx context.Context, failures int) {
	delay := observerRetryDelay(jobWatchResumeBackoff, failures)
	select {
	case <-ctx.Done():
	case <-time.After(wait.Jitter(delay, jobWatchResumeJitterFactor)):
	}
}
