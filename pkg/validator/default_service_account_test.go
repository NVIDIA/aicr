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
	stderrors "errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
)

func TestEnsureNamespaceDefaultServiceAccount(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		wantPatch bool
	}{
		{"validation namespace stops mounting tokens", defaults.ValidationNamespace, true},
		{"custom namespace is left alone", "monitoring", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cs := newFakeClusterClient()
			if err := ensureNamespace(context.Background(), cs, tt.namespace); err != nil {
				t.Fatalf("ensureNamespace() error = %v", err)
			}

			patched := false
			for _, action := range cs.Actions() {
				patch, ok := action.(clienttesting.PatchActionImpl)
				if !ok || patch.GetResource().Resource != "serviceaccounts" {
					continue
				}
				if patch.GetName() != "default" || patch.GetNamespace() != tt.namespace {
					t.Errorf("patched ServiceAccount %s/%s, want %s/default", patch.GetNamespace(), patch.GetName(), tt.namespace)
				}
				opts := patch.GetPatchOptions()
				if opts.FieldManager != validatorFieldManager {
					t.Errorf("FieldManager = %q, want %q", opts.FieldManager, validatorFieldManager)
				}
				if opts.Force == nil || !*opts.Force {
					t.Error("Force is not true, want true so a field owned by another manager is reset")
				}
				var sa corev1.ServiceAccount
				if err := json.Unmarshal(patch.GetPatch(), &sa); err != nil {
					t.Fatalf("decode ServiceAccount patch: %v", err)
				}
				if sa.AutomountServiceAccountToken == nil || *sa.AutomountServiceAccountToken {
					t.Errorf("automountServiceAccountToken = %v, want false", sa.AutomountServiceAccountToken)
				}
				patched = true
			}
			if patched != tt.wantPatch {
				t.Errorf("default ServiceAccount patched = %v, want %v", patched, tt.wantPatch)
			}
		})
	}
}

func TestEnsureNamespaceDefaultServiceAccountApplyError(t *testing.T) {
	cs := newFakeClusterClient()
	cs.PrependReactor("patch", "serviceaccounts", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, stderrors.New("apiserver unavailable")
	})

	err := ensureNamespace(context.Background(), cs, defaults.ValidationNamespace)
	errorstest.WantError(t, err, errors.ErrCodeInternal, "default ServiceAccount")
}
