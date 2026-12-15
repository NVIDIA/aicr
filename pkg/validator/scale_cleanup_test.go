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
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"k8s.io/client-go/kubernetes/fake"

	"aicr.run/pkg/validator/ctrf"
	v1 "aicr.run/pkg/validator/v1"
)

// TestCleanupDataConfigMapsRemovesTheScaleReport pins the other half of scale
// CTRF ownership: the run deletes its own report ConfigMap. The scale phase is
// explicit-only and so absent from PhaseOrder, which is exactly how a phase
// gets left out of a cleanup loop and leaks.
func TestCleanupDataConfigMapsRemovesTheScaleReport(t *testing.T) {
	const runID = "run-scale-cleanup"
	const namespace = "aicr-validation"

	objs := make([]runtime.Object, 0, len(v1.ReportingPhases))
	names := make([]string, 0, len(v1.ReportingPhases))
	for _, phase := range v1.ReportingPhases {
		name := ctrf.ConfigMapName(runID, string(phase))
		names = append(names, name)
		objs = append(objs, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}})
	}
	cs := fake.NewSimpleClientset(objs...)

	v := scaleValidator(t)
	v.RunID = runID
	v.Namespace = namespace
	if err := v.cleanupDataConfigMaps(t.Context(), cs); err != nil {
		t.Fatalf("cleanupDataConfigMaps() = %v", err)
	}
	for _, name := range names {
		if _, err := cs.CoreV1().ConfigMaps(namespace).Get(t.Context(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("ConfigMap %s survived cleanup (err = %v)", name, err)
		}
	}
	if !slices.Contains(names, ctrf.ConfigMapName(runID, string(PhaseScale))) {
		t.Error("the scale CTRF ConfigMap is not among the ones cleanup covers")
	}
}

// TestEveryOrderedPhaseReports keeps the superset claim on v1.ReportingPhases
// honest. v1 cannot import this package, so nothing on that side can check it:
// add a phase to PhaseOrder and forget ReportingPhases, and its report
// ConfigMap is written by the run and reclaimed by nobody.
func TestEveryOrderedPhaseReports(t *testing.T) {
	for _, p := range PhaseOrder {
		if !slices.Contains(v1.ReportingPhases, p) {
			t.Errorf("phase %q is in PhaseOrder but not in v1.ReportingPhases; its report ConfigMap would leak", p)
		}
	}
}
