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

package job

import (
	"bytes"
	"context"
	stderrors "errors"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// shrinkRBACDeleteRetry makes the cleanup retry loop fast for a test. Tests
// using it must not run in parallel.
func shrinkRBACDeleteRetry(t *testing.T, budget time.Duration) {
	t.Helper()
	oldBudget, oldInterval := rbacDeleteRetryBudget, rbacDeleteRetryInterval
	rbacDeleteRetryBudget, rbacDeleteRetryInterval = budget, time.Millisecond
	t.Cleanup(func() { rbacDeleteRetryBudget, rbacDeleteRetryInterval = oldBudget, oldInterval })
}

// rbacTestNS is the namespace the cleanup retry tests run in.
const rbacTestNS = "ns"

// rbacClientset holds the per-run ServiceAccount and ClusterRoleBinding, and
// counts delete calls per resource. failCRB decides the error for the Nth
// ClusterRoleBinding delete (nil lets the delete through); failSA does the
// same for the ServiceAccount, and may itself be nil.
func rbacClientset(runID string, failCRB, failSA func(n int) error) (*k8sfake.Clientset, *int, *int) {
	const ns = rbacTestNS
	cs := k8sfake.NewSimpleClientset( //nolint:staticcheck // SA1019: fake.NewSimpleClientset is sufficient for tests
		&corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: ServiceAccountName(runID), Namespace: ns}},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: ClusterRoleBindingName(runID)}},
	)
	var crbDeletes, saDeletes int
	cs.PrependReactor("delete", "*", func(action clienttesting.Action) (bool, runtime.Object, error) {
		switch action.GetResource().Resource {
		case "clusterrolebindings":
			crbDeletes++
			if err := failCRB(crbDeletes); err != nil {
				return true, nil, err
			}
		case "serviceaccounts":
			saDeletes++
			if failSA != nil {
				if err := failSA(saDeletes); err != nil {
					return true, nil, err
				}
			}
		}
		return false, nil, nil
	})
	return cs, &crbDeletes, &saDeletes
}

func refused() error {
	return &url.Error{Op: "Delete", URL: "https://apiserver/apis/rbac.authorization.k8s.io/v1/clusterrolebindings/x",
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}}
}

// TestCleanupRBAC_RetriesTransientDelete pins #4393: a binding delete refused
// while the apiserver is briefly down is retried, so the cluster-admin
// binding is revoked once it is back instead of being left behind.
func TestCleanupRBAC_RetriesTransientDelete(t *testing.T) {
	shrinkRBACDeleteRetry(t, 5*time.Second)
	const ns, runID = rbacTestNS, "run-retry"
	cs, crbDeletes, saDeletes := rbacClientset(runID, func(n int) error {
		if n <= 2 {
			return refused()
		}
		return nil
	}, nil)

	if err := CleanupRBAC(context.Background(), cs, ns, runID); err != nil {
		t.Fatalf("CleanupRBAC() error = %v, want nil after the apiserver recovers", err)
	}
	if *crbDeletes != 3 {
		t.Errorf("ClusterRoleBinding deletes = %d, want 3 (two refused, then success)", *crbDeletes)
	}
	if *saDeletes != 1 {
		t.Errorf("ServiceAccount deletes = %d, want 1", *saDeletes)
	}
	if _, err := cs.RbacV1().ClusterRoleBindings().Get(context.Background(), ClusterRoleBindingName(runID), metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("ClusterRoleBinding still present after cleanup: err = %v", err)
	}
}

// TestCleanupRBAC_NonTransientNotRetried pins that a delete failing for a
// reason a retry cannot fix is reported on the first attempt, and the
// ServiceAccount delete still runs.
func TestCleanupRBAC_NonTransientNotRetried(t *testing.T) {
	shrinkRBACDeleteRetry(t, 5*time.Second)
	const ns, runID = rbacTestNS, "run-forbidden"
	cs, crbDeletes, saDeletes := rbacClientset(runID, func(int) error {
		return apierrors.NewForbidden(rbacv1.Resource("clusterrolebindings"), "x", stderrors.New("rbac"))
	}, nil)

	err := CleanupRBAC(context.Background(), cs, ns, runID)
	if want := "failed to delete ClusterRoleBinding " + ClusterRoleBindingName(runID); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("CleanupRBAC() error = %v, want it to name the binding (%q)", err, want)
	}
	if *crbDeletes != 1 {
		t.Errorf("ClusterRoleBinding deletes = %d, want 1 (no retry on Forbidden)", *crbDeletes)
	}
	if *saDeletes != 1 {
		t.Errorf("ServiceAccount deletes = %d, want 1 (still attempted)", *saDeletes)
	}
}

// TestCleanupRBAC_BudgetExhausted pins that an apiserver that stays down
// bounds the retry: cleanup returns within the budget, paced by the retry
// interval, reports the apiserver error rather than a bare deadline, and still
// attempts the ServiceAccount.
func TestCleanupRBAC_BudgetExhausted(t *testing.T) {
	const budget, interval = 200 * time.Millisecond, 20 * time.Millisecond
	shrinkRBACDeleteRetry(t, budget)
	rbacDeleteRetryInterval = interval
	const ns, runID = rbacTestNS, "run-down"
	cs, crbDeletes, saDeletes := rbacClientset(runID, func(int) error { return refused() }, nil)

	// The outer deadline only stops a regression that ignores the budget;
	// the elapsed check below is what catches it.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	err := CleanupRBAC(ctx, cs, ns, runID)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("CleanupRBAC() took %v, want it bounded by the retry budget", elapsed)
	}
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("CleanupRBAC() error = %v, want the refused-connection cause", err)
	}
	if want := "failed to delete ClusterRoleBinding " + ClusterRoleBindingName(runID); !strings.Contains(err.Error(), want) {
		t.Errorf("CleanupRBAC() error = %v, want it to name the binding (%q)", err, want)
	}
	if *crbDeletes < 2 {
		t.Errorf("ClusterRoleBinding deletes = %d, want at least 2 (retried within the budget)", *crbDeletes)
	}
	// Jitter only lengthens a wait, so the budget fits at most
	// budget/interval waits; a retry that ignored the interval would make
	// hundreds of attempts.
	if maxDeletes := int(budget/interval) + 1; *crbDeletes > maxDeletes {
		t.Errorf("ClusterRoleBinding deletes = %d, want at most %d (paced by the retry interval)", *crbDeletes, maxDeletes)
	}
	if *saDeletes != 1 {
		t.Errorf("ServiceAccount deletes = %d, want 1 (still attempted)", *saDeletes)
	}
}

// TestCleanupRBAC_ServiceAccountRetriesOnItsOwnBudget pins that the
// ServiceAccount delete retries a transient failure too, under a budget of its
// own: the binding delete uses its whole budget first, and the ServiceAccount
// delete must still get fresh time to retry to success rather than run on an
// expired context.
func TestCleanupRBAC_ServiceAccountRetriesOnItsOwnBudget(t *testing.T) {
	shrinkRBACDeleteRetry(t, 200*time.Millisecond)
	const ns, runID = rbacTestNS, "run-sa"
	cs, _, saDeletes := rbacClientset(runID,
		func(int) error { return refused() },
		func(n int) error {
			if n <= 2 {
				return refused()
			}
			return nil
		})

	err := CleanupRBAC(context.Background(), cs, ns, runID)
	if err == nil || !strings.Contains(err.Error(), "ClusterRoleBinding") {
		t.Fatalf("CleanupRBAC() error = %v, want the ClusterRoleBinding failure", err)
	}
	if strings.Contains(err.Error(), "ServiceAccount") {
		t.Errorf("CleanupRBAC() error = %v, want no ServiceAccount failure", err)
	}
	if *saDeletes != 3 {
		t.Errorf("ServiceAccount deletes = %d, want 3 (two refused, then success)", *saDeletes)
	}
	if _, getErr := cs.CoreV1().ServiceAccounts(ns).Get(context.Background(), ServiceAccountName(runID), metav1.GetOptions{}); !apierrors.IsNotFound(getErr) {
		t.Errorf("ServiceAccount still present after cleanup: err = %v", getErr)
	}
}

// TestCleanupRBAC_RetryLogLevels pins the log levels of a failure streak: the
// first failure warns, repeats log at debug. It replaces the default logger,
// so it must not run in parallel.
func TestCleanupRBAC_RetryLogLevels(t *testing.T) {
	shrinkRBACDeleteRetry(t, 5*time.Second)
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	defer slog.SetDefault(prev)

	const ns, runID = rbacTestNS, "run-log"
	cs, _, _ := rbacClientset(runID, func(n int) error {
		if n <= 3 {
			return refused()
		}
		return nil
	}, nil)
	if err := CleanupRBAC(context.Background(), cs, ns, runID); err != nil {
		t.Fatalf("CleanupRBAC() error = %v", err)
	}

	var levels []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if !strings.Contains(line, "RBAC delete failed on a transient apiserver error") {
			continue
		}
		for _, lvl := range []string{"WARN", "DEBUG"} {
			if strings.Contains(line, "level="+lvl) {
				levels = append(levels, lvl)
			}
		}
	}
	if got, want := strings.Join(levels, ","), "WARN,DEBUG,DEBUG"; got != want {
		t.Errorf("retry log levels = %s, want %s", got, want)
	}
}

// TestRBACDeleteRetryBudgetFitsCleanupTimeout pins the invariant the budget's
// doc comment states: both deletes can use their whole budget inside the
// callers' cleanup context, so the ServiceAccount delete always gets a turn.
func TestRBACDeleteRetryBudgetFitsCleanupTimeout(t *testing.T) {
	if defaults.K8sRBACDeleteRetryInterval <= 0 {
		t.Errorf("K8sRBACDeleteRetryInterval = %v, want > 0 so retries are paced", defaults.K8sRBACDeleteRetryInterval)
	}
	if 2*defaults.K8sRBACDeleteRetryBudget >= defaults.K8sCleanupTimeout {
		t.Errorf("2 x K8sRBACDeleteRetryBudget (%v) must be less than K8sCleanupTimeout (%v)",
			2*defaults.K8sRBACDeleteRetryBudget, defaults.K8sCleanupTimeout)
	}
}

// TestDeleteWithRetry_BudgetBoundsAHungDelete pins that each delete runs under
// the retry budget, not the caller's context: a delete that never gets a reply
// is cut off when the budget expires, so it cannot use up the cleanup timeout
// the ServiceAccount delete and ConfigMap cleanup also need.
func TestDeleteWithRetry_BudgetBoundsAHungDelete(t *testing.T) {
	shrinkRBACDeleteRetry(t, 50*time.Millisecond)

	// The outer deadline only stops a regression that ignores the budget.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	attempts := 0
	start := time.Now()
	err := deleteWithRetry(ctx, "ClusterRoleBinding", "x", func(ctx context.Context) error {
		attempts++
		<-ctx.Done()
		return ctx.Err()
	})
	elapsed := time.Since(start)

	if !stderrors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deleteWithRetry() error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Errorf("deleteWithRetry() took %v, want it cut off by the 50ms retry budget", elapsed)
	}
	if attempts != 1 {
		t.Errorf("attempts = %d, want 1 (the budget expired during the first attempt)", attempts)
	}
}
