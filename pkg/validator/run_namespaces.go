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
	stderrors "errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/k8s/pod"
	"aicr.run/pkg/validator/ctrf"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
)

// runNamespaceRetryBackoff paces a re-List after a transient API failure or
// an early watch close, so a flapping apiserver is not hammered.
var runNamespaceRetryBackoff = defaults.K8sJobWatchResumeBackoff

// runNamespaceCleanup reports the namespaces cleanupRunNamespaces did not
// remove without failing. Skipped carries this run's ID but not a name its
// checks derive, so it was left alone; Terminating had its deletion accepted
// but still existed when the caller's deadline ended the wait.
type runNamespaceCleanup struct {
	Skipped     []string
	Terminating []string
}

// cleanupAbandonedCheck runs cleanupRunNamespaces, within
// defaults.ValidatorWorkloadNamespaceCleanupTimeout, after result's wait
// failed or its pod was killed, and appends to result's CTRF message what it
// could not remove. The result's status never changes.
func (v *Validator) cleanupAbandonedCheck(ctx context.Context, clientset kubernetes.Interface, builder *ctrf.Builder, result *ctrf.ValidatorResult) {
	nsCtx, cancel := context.WithTimeout(ctx, defaults.ValidatorWorkloadNamespaceCleanupTimeout)
	defer cancel()

	res, err := v.cleanupRunNamespaces(nsCtx, clientset)
	if len(res.Skipped) > 0 {
		builder.AppendMessage(result.Name, result.Phase,
			"run-labeled namespaces not named for this run left in place: "+strings.Join(res.Skipped, ", "))
	}
	switch {
	case err != nil:
		slog.Warn("failed to clean up workload namespaces of abandoned or killed validator",
			"name", result.Name, "runID", v.RunID, "error", err)
		builder.AppendMessage(result.Name, result.Phase, fmt.Sprintf("workload namespace cleanup failed: %v", err))
	case len(res.Terminating) > 0:
		slog.Warn("workload namespaces of abandoned or killed validator still terminating",
			"name", result.Name, "runID", v.RunID, "namespaces", res.Terminating,
			"timeout", defaults.ValidatorWorkloadNamespaceCleanupTimeout)
		builder.AppendMessage(result.Name, result.Phase, fmt.Sprintf(
			"workload namespace deletion requested but still terminating after %s: %s",
			defaults.ValidatorWorkloadNamespaceCleanupTimeout, strings.Join(res.Terminating, ", ")))
	}
}

// runNamespaceSelector selects the namespaces the performance checks create
// for runID: the run ID plus the ownership labels their ensureNamespace
// stamps.
func runNamespaceSelector(runID string) string {
	return fmt.Sprintf("%s=%s,%s=%s,%s in (%s,%s)",
		labels.RunID, runID,
		labels.ManagedBy, labels.ValueValidator,
		labels.Component, labels.ValueInferencePerf, labels.ValueNCCLPerf)
}

// namespaceOwnership is what cleanupOwnedNamespaces deletes: a server-side
// selector and the name test every selected namespace must also pass.
//
// The two are not redundant. A label is something anyone can stamp on a
// namespace they own, so it alone cannot license a delete; the name is
// derived from the run, so it cannot be guessed by accident. Requiring both
// is what keeps a lookalike namespace out of a destructive path, and it is
// the same pairing `aicr sweep` uses.
type namespaceOwnership struct {
	// selector is the server-side label selector.
	selector string

	// owns reports whether a selected namespace's NAME is one this run
	// derives. It is given the namespace so an implementation can require
	// the name to agree with a label the namespace carries.
	owns func(ns *corev1.Namespace) bool

	// what names the namespaces in log lines and error messages, for
	// example "workload" or "scale load".
	what string

	// reason says why the namespaces are being deleted, logged with each
	// delete. The two owners delete for different causes, and an operator
	// reading one line should not have to know which call site it came from.
	reason string
}

// cleanupRunNamespaces deletes the workload namespaces this run's performance
// checks created and waits until each is gone. A check deletes its own
// namespace; the orchestrator calls this only after abandoning a check, whose
// pod was killed with its Job before that cleanup could run, or after a
// check's Job ended Failed because its pod was killed.
//
// A namespace is deleted only when it carries the run ID and the checks'
// ownership labels and its name is one the checks derive for the run
// (v1.IsRunWorkloadNamespace); a labeled namespace with any other name is
// left alone and returned in Skipped. Deletes are pinned to the listed UID,
// so a namespace recreated under the same name is not touched or waited for.
// Transient API failures, Delete included, are retried within the caller's
// context. A refused List, Delete or Watch is returned as an error naming the
// namespaces still present, and so is a context that ends before every delete
// was accepted, naming the namespaces whose deletion was not accepted or never
// attempted. A wait cut short by the deadline after every delete was accepted
// is not an error, and returns those namespaces in Terminating.
func (v *Validator) cleanupRunNamespaces(ctx context.Context, clientset kubernetes.Interface) (runNamespaceCleanup, error) {
	return v.cleanupOwnedNamespaces(ctx, clientset, namespaceOwnership{
		selector: runNamespaceSelector(v.RunID),
		owns:     func(ns *corev1.Namespace) bool { return v1.IsRunWorkloadNamespace(ns.Name, v.RunID) },
		what:     "workload",
		reason:   "the check was abandoned or its pod was killed",
	})
}

// cleanupOwnedNamespaces is cleanupRunNamespaces for any ownership rule: the
// performance checks' workload namespaces, or a scale scenario's generated
// load. The deletion, retry, UID-pinning and wait behavior documented on
// cleanupRunNamespaces is this function's, and is shared so that a second
// destructive path cannot acquire weaker guards than the first.
func (v *Validator) cleanupOwnedNamespaces(
	ctx context.Context,
	clientset kubernetes.Interface,
	own namespaceOwnership,
) (runNamespaceCleanup, error) {

	var res runNamespaceCleanup
	if v.RunID == "" {
		return res, nil
	}
	selector := own.selector
	client := clientset.CoreV1().Namespaces()

	list, err := listRunNamespaces(ctx, client, selector, own.what)
	if err != nil {
		return res, errors.WrapWithContext(reportedCode(err), "failed to list the run's "+own.what+" namespaces", err,
			map[string]any{keyRunID: v.RunID})
	}

	pending := make(map[string]types.UID, len(list.Items))
	for i := range list.Items {
		ns := &list.Items[i]
		if !own.owns(ns) {
			slog.Warn("leaving run-labeled namespace whose name the run's checks do not derive",
				"namespace", ns.Name, "runID", v.RunID, "kind", own.what)
			res.Skipped = append(res.Skipped, ns.Name)
			continue
		}
		pending[ns.Name] = ns.UID
	}

	var undeleted []string
	var deleteErr error
	// requested holds the namespaces whose deletion the apiserver accepted,
	// or that were already terminating: only those can be reported as
	// terminating when the wait runs out. unaccepted is the namespace whose
	// delete was still failing transiently when the budget ran out.
	requested := make(map[string]bool, len(pending))
	var unaccepted string
	stopped := false
	for i := range list.Items {
		ns := &list.Items[i]
		if _, owned := pending[ns.Name]; !owned {
			continue
		}
		if ns.DeletionTimestamp != nil {
			requested[ns.Name] = true
			continue
		}
		if ctx.Err() != nil {
			stopped = true
			break
		}
		slog.Info("deleting "+own.what+" namespace",
			"namespace", ns.Name, "runID", v.RunID, "reason", own.reason)
		delErr := deleteRunNamespace(ctx, client, ns)
		switch {
		case delErr == nil:
			requested[ns.Name] = true
		case apierrors.IsNotFound(delErr), apierrors.IsConflict(delErr):
			// Gone, or the name now holds a namespace this run did not list.
			delete(pending, ns.Name)
		case ctx.Err() != nil:
			unaccepted = ns.Name
			stopped = true
		default:
			delete(pending, ns.Name)
			undeleted = append(undeleted, ns.Name)
			if deleteErr == nil {
				deleteErr = delErr
			}
		}
		if stopped {
			break
		}
	}

	if stopped {
		return res, v.unsentDeletesError(ctx, pending, requested, unaccepted, undeleted)
	}

	waitErr := waitForNamespacesGone(ctx, client, selector, pending, own.what)
	remaining := slices.Sorted(maps.Keys(pending))
	if deleteErr == nil && waitErr == nil {
		return res, nil
	}
	if deleteErr == nil && stderrors.Is(waitErr, errors.New(errors.ErrCodeTimeout, "")) {
		res.Terminating = remaining
		return res, nil
	}
	remaining = append(remaining, undeleted...)
	slices.Sort(remaining)
	msg := own.what + " namespaces still present: " + strings.Join(remaining, ", ")
	errCtx := map[string]any{keyRunID: v.RunID, "namespaces": remaining}
	if deleteErr != nil {
		return res, errors.WrapWithContext(apiErrorCode(ctx, deleteErr), msg, deleteErr, errCtx)
	}
	return res, errors.WrapWithContext(reportedCode(waitErr), msg, waitErr, errCtx)
}

// unsentDeletesError is cleanupRunNamespaces' error when ctx ended before
// every delete was accepted: it names unaccepted, whose delete was still
// failing transiently, and every pending namespace whose delete was never
// sent, as opposed to those in requested, whose deletion was accepted.
func (v *Validator) unsentDeletesError(
	ctx context.Context,
	pending map[string]types.UID,
	requested map[string]bool,
	unaccepted string,
	undeleted []string,
) error {

	var problems, notAttempted []string
	if unaccepted != "" {
		problems = append(problems, "deletion not accepted: "+unaccepted)
	}
	for name := range pending {
		if !requested[name] && name != unaccepted {
			notAttempted = append(notAttempted, name)
		}
	}
	if len(notAttempted) > 0 {
		slices.Sort(notAttempted)
		problems = append(problems, "deletion not attempted: "+strings.Join(notAttempted, ", "))
	}
	remaining := append(slices.Sorted(maps.Keys(pending)), undeleted...)
	slices.Sort(remaining)
	return errors.WrapCtxErrWithContext(ctx.Err(), errors.ErrCodeTimeout,
		strings.Join(problems, "; "),
		map[string]any{keyRunID: v.RunID, "namespaces": remaining})
}

// deleteRunNamespace deletes ns in the background, pinned to its listed UID
// on every attempt, retrying transient API failures until ctx ends. It
// returns nil once the apiserver accepts the delete and otherwise the last
// error, NotFound and Conflict included.
func deleteRunNamespace(ctx context.Context, client typedcorev1.NamespaceInterface, ns *corev1.Namespace) error {
	uid := ns.UID
	background := metav1.DeletePropagationBackground
	opts := metav1.DeleteOptions{
		Preconditions:     &metav1.Preconditions{UID: &uid},
		PropagationPolicy: &background,
	}
	for {
		err := client.Delete(ctx, ns.Name, opts)
		if err == nil || !isTransientAPIError(err) || ctx.Err() != nil {
			return err
		}
		slog.Debug("retrying workload namespace delete after a transient failure", "namespace", ns.Name, "error", err)
		if waitErr := pauseBeforeRetry(ctx); waitErr != nil {
			return waitErr
		}
	}
}

// reportedCode is err's outermost structured code, so wrapping it to add
// context does not change what a consumer reads; ErrCodeInternal otherwise.
func reportedCode(err error) errors.ErrorCode {
	if se, ok := stderrors.AsType[*errors.StructuredError](err); ok {
		return se.Code
	}
	return errors.ErrCodeInternal
}

// listRunNamespaces lists the namespaces matching selector, retrying
// transient API failures until ctx ends. what names them in the errors it
// returns, so a scale-load failure is not reported as a workload one.
func listRunNamespaces(
	ctx context.Context,
	client typedcorev1.NamespaceInterface,
	selector string,
	what string,
) (*corev1.NamespaceList, error) {

	for {
		list, err := client.List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err == nil {
			return list, nil
		}
		if ctx.Err() != nil {
			return nil, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "listing "+what+" namespaces")
		}
		if !isTransientAPIError(err) {
			return nil, errors.Wrap(apiErrorCode(ctx, err), "failed to list "+what+" namespaces", err)
		}
		slog.Debug("retrying namespace list after a transient failure", "kind", what, "error", err)
		if waitErr := pauseBeforeRetry(ctx); waitErr != nil {
			return nil, waitErr
		}
	}
}

// waitForNamespacesGone watches the namespaces matching selector until none
// of pending (name to UID) remains, removing each from pending as it goes. A
// listed namespace with another UID is a recreation and counts as gone. The
// watch starts from each List's ResourceVersion so no deletion between the
// two is missed; a watch that closes early or fails transiently is followed
// by a fresh List rather than treated as failure, until ctx ends.
func waitForNamespacesGone(
	ctx context.Context,
	client typedcorev1.NamespaceInterface,
	selector string,
	pending map[string]types.UID,
	what string,
) error {

	for len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return errors.WrapCtxErr(err, errors.ErrCodeTimeout, "waiting for "+what+" namespace deletion")
		}
		list, err := listRunNamespaces(ctx, client, selector, what)
		if err != nil {
			return err
		}
		present := make(map[string]types.UID, len(list.Items))
		for i := range list.Items {
			present[list.Items[i].Name] = list.Items[i].UID
		}
		for name, uid := range pending {
			if got, ok := present[name]; !ok || got != uid {
				delete(pending, name)
			}
		}
		if len(pending) == 0 {
			return nil
		}

		retry, err := waitForNamespaceDeletion(ctx, client, selector, list.ResourceVersion, pending)
		if err != nil {
			return err
		}
		if retry {
			if waitErr := pauseBeforeRetry(ctx); waitErr != nil {
				return waitErr
			}
		}
	}
	return nil
}

// waitForNamespaceDeletion returns once a pending namespace is deleted, so the
// caller re-lists. retry reports a watch that ended without cancellation (a
// channel close, 410 Expired/Gone, or a transient failure), after which the
// caller pauses and re-lists.
func waitForNamespaceDeletion(
	ctx context.Context,
	client typedcorev1.NamespaceInterface,
	selector, resourceVersion string,
	pending map[string]types.UID,
) (retry bool, err error) {

	watcher, err := client.Watch(ctx, metav1.ListOptions{LabelSelector: selector, ResourceVersion: resourceVersion})
	if err != nil {
		if ctx.Err() != nil {
			return false, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "waiting for workload namespace deletion")
		}
		if apierrors.IsResourceExpired(err) || apierrors.IsGone(err) || isTransientAPIError(err) {
			return true, nil
		}
		return false, errors.Wrap(apiErrorCode(ctx, err), "failed to watch workload namespace deletion", err)
	}
	defer watcher.Stop()
	for {
		select {
		case <-ctx.Done():
			return false, errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "waiting for workload namespace deletion")
		case event, ok := <-watcher.ResultChan():
			if !ok {
				return true, nil
			}
			if event.Type == watch.Error {
				cause := apierrors.FromObject(event.Object)
				if apierrors.IsResourceExpired(cause) || apierrors.IsGone(cause) || isTransientAPIError(cause) {
					return true, nil
				}
				return false, errors.Wrap(apiErrorCode(ctx, cause), "workload namespace watch error", cause)
			}
			if ns, isNS := event.Object.(*corev1.Namespace); isNS && event.Type == watch.Deleted {
				if uid, tracked := pending[ns.Name]; tracked && uid == ns.UID {
					return false, nil
				}
			}
		}
	}
}

// pauseBeforeRetry waits runNamespaceRetryBackoff, or returns the context's
// error if it ends first.
func pauseBeforeRetry(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return errors.WrapCtxErr(ctx.Err(), errors.ErrCodeTimeout, "retrying a workload namespace API call")
	case <-time.After(runNamespaceRetryBackoff):
		return nil
	}
}

// isTransientAPIError reports whether a namespace List or Watch failed for a
// reason a retry within the remaining budget can clear: an unavailable,
// overloaded or timed-out apiserver, or a dropped connection.
func isTransientAPIError(err error) bool {
	return apierrors.IsServiceUnavailable(err) ||
		apierrors.IsServerTimeout(err) ||
		apierrors.IsTimeout(err) ||
		apierrors.IsTooManyRequests(err) ||
		utilnet.IsConnectionReset(err) ||
		utilnet.IsConnectionRefused(err) ||
		utilnet.IsHTTP2ConnectionLost(err) ||
		utilnet.IsProbableEOF(err) ||
		errors.IsNetworkError(err)
}

// apiErrorCode classifies a failed namespace API call: a Forbidden or
// Unauthorized response is ErrCodeUnauthorized, anything else follows
// pod.APIErrorCode.
func apiErrorCode(ctx context.Context, err error) errors.ErrorCode {
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		return errors.ErrCodeUnauthorized
	}
	return pod.APIErrorCode(ctx, err)
}
