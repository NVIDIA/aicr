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
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe"
	"aicr.run/pkg/validator/labels"
	v1 "aicr.run/pkg/validator/v1"
	"aicr.run/validators"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
)

// TestWaitForMetricsAPI covers the bounded-retry helper that wraps the
// custom-metrics discovery, which can race the prometheus-adapter warm-up
// right after the deployment phase. A tiny interval keeps the test fast.
func TestWaitForMetricsAPI(t *testing.T) {
	t.Run("immediate success runs the probe once", func(t *testing.T) {
		calls := 0
		err := waitForMetricsAPI(context.Background(), time.Second, time.Millisecond,
			func(context.Context) error { calls++; return nil })
		if err != nil {
			t.Fatalf("want nil, got %v", err)
		}
		if calls != 1 {
			t.Errorf("want 1 probe call, got %d", calls)
		}
	})

	t.Run("retries until the probe succeeds", func(t *testing.T) {
		calls := 0
		err := waitForMetricsAPI(context.Background(), 5*time.Second, time.Millisecond,
			func(context.Context) error {
				calls++
				if calls < 3 {
					return stderrors.New("not ready")
				}
				return nil
			})
		if err != nil {
			t.Fatalf("want success after retries, got %v", err)
		}
		if calls < 3 {
			t.Errorf("want >=3 probe calls, got %d", calls)
		}
	})

	t.Run("returns the last probe error on timeout (fail closed)", func(t *testing.T) {
		sentinel := stderrors.New("still not ready")
		err := waitForMetricsAPI(context.Background(), 30*time.Millisecond, time.Millisecond,
			func(context.Context) error { return sentinel })
		if !stderrors.Is(err, sentinel) {
			t.Fatalf("want last probe error %v, got %v", sentinel, err)
		}
	})

	t.Run("returns when the parent context is already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := waitForMetricsAPI(ctx, time.Second, time.Millisecond,
			func(context.Context) error { return stderrors.New("not ready") })
		if err == nil {
			t.Fatal("want non-nil error when parent context is canceled")
		}
	})
}

// withCustomMetricsAPI makes the fake discovery serve custom.metrics.k8s.io at
// the given versions (first listed is preferred, as the fake derives it).
func withCustomMetricsAPI(c *k8sfake.Clientset, versions ...string) {
	fd := c.Discovery().(*fakediscovery.FakeDiscovery)
	for _, v := range versions {
		fd.Resources = append(fd.Resources, &metav1.APIResourceList{
			GroupVersion: hpaCustomMetricsGroup + "/" + v,
			APIResources: []metav1.APIResource{{Name: "pods", Namespaced: true}},
		})
	}
}

func TestResolveCustomMetricsVersion(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		versions []string
		want     string
		wantErr  bool
	}{
		{name: "group not served reports absence without error", want: ""},
		{name: "v1beta1 only (prometheus-adapter chart)", versions: []string{"v1beta1"}, want: "v1beta1"},
		{name: "preferred v1beta2 wins", versions: []string{"v1beta2", "v1beta1"}, want: "v1beta2"},
		{name: "unsupported preferred falls back to a supported version", versions: []string{"v2", "v1beta1"}, want: "v1beta1"},
		{name: "only unsupported versions is an error", versions: []string{"v2"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := k8sfake.NewClientset()
			withCustomMetricsAPI(c, tt.versions...)
			got, err := resolveCustomMetricsVersion(c)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("version = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestCheckPodAutoscalingApplicabilityGate pins the #2122 contract for the
// custom metrics API: not served and no prometheus-adapter in the recipe
// skips; not served with the adapter declared fails (the recipe owns the
// adapter, so upstream's skip is a failure here).
func TestCheckPodAutoscalingApplicabilityGate(t *testing.T) {
	oldWarmup, oldInterval := metricsAPIWarmup, metricsAPIProbeInterval
	metricsAPIWarmup, metricsAPIProbeInterval = 50*time.Millisecond, time.Millisecond
	t.Cleanup(func() { metricsAPIWarmup, metricsAPIProbeInterval = oldWarmup, oldInterval })
	declares := func(name string) *v1.ValidationInput {
		return &v1.ValidationInput{ComponentRefs: []recipe.ComponentRef{{Name: name}}}
	}
	// resourcesUnavailable makes ServerResourcesForGroupVersion fail until
	// the given number of calls, the discovery shape of an APIService that
	// is registered but not yet available.
	resourcesUnavailable := func(c *k8sfake.Clientset, failUntil int) *int {
		calls := 0
		c.PrependReactor("get", "resource", func(k8stesting.Action) (bool, runtime.Object, error) {
			calls++
			if calls <= failUntil {
				return true, nil, stderrors.New("the server is currently unable to handle the request")
			}
			return false, nil, nil
		})
		return &calls
	}

	t.Run("nil clientset", func(t *testing.T) {
		err := CheckPodAutoscaling(&validators.Context{Ctx: context.Background()})
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
	})
	t.Run("not served, adapter not declared: skip", func(t *testing.T) {
		ctx := &validators.Context{Ctx: context.Background(), Clientset: k8sfake.NewClientset(),
			ValidationInput: &v1.ValidationInput{ComponentRefs: []recipe.ComponentRef{{Name: "gpu-operator"}}}}
		err := CheckPodAutoscaling(ctx)
		if !validators.IsSkip(err) {
			t.Fatalf("want skip, got %v", err)
		}
		if !strings.Contains(err.Error(), "prometheus-adapter not declared") {
			t.Errorf("skip reason %q does not name the adapter", err.Error())
		}
	})
	t.Run("not served, adapter declared: fail closed", func(t *testing.T) {
		ctx := &validators.Context{Ctx: context.Background(), Clientset: k8sfake.NewClientset(),
			ValidationInput: &v1.ValidationInput{ComponentRefs: []recipe.ComponentRef{{Name: "prometheus-adapter"}}}}
		err := CheckPodAutoscaling(ctx)
		if validators.IsSkip(err) {
			t.Fatalf("declared adapter must not skip, got %v", err)
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		if !strings.Contains(err.Error(), "recipe declares prometheus-adapter") {
			t.Errorf("error %q does not explain the declared-but-absent adapter", err.Error())
		}
	})
	t.Run("not served, OCP adapter declared: fail closed", func(t *testing.T) {
		ctx := &validators.Context{Ctx: context.Background(), Clientset: k8sfake.NewClientset(),
			ValidationInput: declares("prometheus-adapter-ocp")}
		err := CheckPodAutoscaling(ctx)
		if validators.IsSkip(err) {
			t.Fatalf("declared OCP adapter must not skip, got %v", err)
		}
		errorstest.WantReportedCode(t, err, errors.ErrCodeNotFound)
		if err == nil || !strings.Contains(err.Error(), "recipe declares prometheus-adapter-ocp") {
			t.Errorf("error %v does not name the declared OCP adapter", err)
		}
	})
	t.Run("registered with only an unsupported version, adapter declared: waits, then fails closed", func(t *testing.T) {
		c := k8sfake.NewClientset()
		withCustomMetricsAPI(c, "v2")
		ctx := &validators.Context{Ctx: context.Background(), Clientset: c, ValidationInput: declares("prometheus-adapter")}
		start := time.Now()
		err := CheckPodAutoscaling(ctx)
		if elapsed := time.Since(start); elapsed < metricsAPIWarmup {
			t.Errorf("returned after %s, want the %s warm-up window spent first", elapsed, metricsAPIWarmup)
		}
		if validators.IsSkip(err) {
			t.Fatalf("declared adapter must not skip, got %v", err)
		}
		if !stderrors.Is(err, errors.New(errors.ErrCodeUnavailable, "")) {
			t.Errorf("error %v does not carry the unavailable probe verdict", err)
		}
	})
	t.Run("registered but resources unavailable throughout, adapter declared: waits, then fails closed", func(t *testing.T) {
		c := k8sfake.NewClientset()
		withCustomMetricsAPI(c, "v1beta1")
		calls := resourcesUnavailable(c, 1<<30)
		ctx := &validators.Context{Ctx: context.Background(), Clientset: c, ValidationInput: declares("prometheus-adapter")}
		start := time.Now()
		err := CheckPodAutoscaling(ctx)
		if elapsed := time.Since(start); elapsed < metricsAPIWarmup {
			t.Errorf("returned after %s, want the %s warm-up window spent first", elapsed, metricsAPIWarmup)
		}
		if *calls < 2 {
			t.Errorf("discovery probed %d time(s), want the warm-up loop to retry", *calls)
		}
		if validators.IsSkip(err) {
			t.Fatalf("declared adapter must not skip, got %v", err)
		}
		if !stderrors.Is(err, errors.New(errors.ErrCodeUnavailable, "")) {
			t.Errorf("error %v does not carry the unavailable probe verdict", err)
		}
	})
	t.Run("registered, becomes available mid-window, adapter declared: proceeds", func(t *testing.T) {
		c := k8sfake.NewClientset()
		withCustomMetricsAPI(c, "v1beta1")
		resourcesUnavailable(c, 3)
		ctx := &validators.Context{Ctx: context.Background(), Clientset: c, ValidationInput: declares("prometheus-adapter")}
		err := CheckPodAutoscaling(ctx)
		// With no RESTConfig the check stops right after the gate, which is
		// the proof that the gate let it through.
		errorstest.WantReportedCode(t, err, errors.ErrCodeInvalidRequest)
		if err == nil || !strings.Contains(err.Error(), "RESTConfig is not available") {
			t.Errorf("error %v, want the gate passed and the dynamic client lookup to be what stops the check", err)
		}
	})
}

func hpaTestState(hpa *autoscalingv2.HorizontalPodAutoscaler, replicas int32, pods ...corev1.Pod) hpaState {
	return hpaState{
		hpa: hpa,
		deployment: &appsv1.Deployment{
			Spec:   appsv1.DeploymentSpec{Replicas: ptr.To(replicas)},
			Status: appsv1.DeploymentStatus{Replicas: replicas, UpdatedReplicas: replicas, ReadyReplicas: replicas},
		},
		pods: pods,
	}
}

func readyHPAPod(name string) corev1.Pod {
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: hpaWorkloadLabels()},
		Spec:       corev1.PodSpec{NodeName: "node-a"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
}

func hpaWithStatus(active corev1.ConditionStatus, reason string, average int, desired, current int32) *autoscalingv2.HorizontalPodAutoscaler {
	avg := resource.MustParse(strconv.Itoa(average))
	return &autoscalingv2.HorizontalPodAutoscaler{
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{
			DesiredReplicas: desired,
			CurrentReplicas: current,
			Conditions:      []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.ScalingActive, Status: active, Reason: reason}},
			CurrentMetrics: []autoscalingv2.MetricStatus{{
				Type: autoscalingv2.PodsMetricSourceType,
				Pods: &autoscalingv2.PodsMetricStatus{Metric: autoscalingv2.MetricIdentifier{Name: hpaMetricSeries},
					Current: autoscalingv2.MetricValueStatus{AverageValue: &avg}},
			}},
		},
	}
}

// TestCheckHPAScaledTo pins the per-observation assertions: ScalingActive,
// the exact phase average, desired and current replicas, and every pod
// Running and Ready.
func TestCheckHPAScaledTo(t *testing.T) {
	t.Parallel()
	notReady := readyHPAPod("hpa-workload-b")
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	tests := []struct {
		name    string
		state   hpaState
		want    int32
		value   int
		wantErr string
	}{
		{name: "one replica at baseline", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 1, 1, 1), 1, readyHPAPod("hpa-workload-a")), want: 1, value: 1},
		{name: "two replicas scaled up", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 100, 2, 2), 2, readyHPAPod("hpa-workload-a"), readyHPAPod("hpa-workload-b")), want: 2, value: 100},
		{name: "HPA missing", state: hpaTestState(nil, 1, readyHPAPod("hpa-workload-a")), want: 1, value: 1, wantErr: "HPA does not exist"},
		{name: "ScalingActive false", state: hpaTestState(hpaWithStatus(corev1.ConditionFalse, "FailedGetPodsMetric", 1, 1, 1), 1, readyHPAPod("hpa-workload-a")), want: 1, value: 1, wantErr: "ScalingActive is False"},
		{name: "stale average from the previous phase", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 1, 2, 2), 2, readyHPAPod("hpa-workload-a"), readyHPAPod("hpa-workload-b")), want: 2, value: 100, wantErr: "recorded average 1"},
		{name: "desired replicas disagree", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 100, 1, 1), 1, readyHPAPod("hpa-workload-a")), want: 2, value: 100, wantErr: "desiredReplicas=1, want 2"},
		{name: "current replicas lag", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 100, 2, 1), 2, readyHPAPod("hpa-workload-a"), readyHPAPod("hpa-workload-b")), want: 2, value: 100, wantErr: "currentReplicas=1, want 2"},
		{name: "a pod not Ready", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 100, 2, 2), 2, readyHPAPod("hpa-workload-a"), notReady), want: 2, value: 100, wantErr: "want Running and Ready"},
		{name: "fewer pods than replicas", state: hpaTestState(hpaWithStatus(corev1.ConditionTrue, "", 100, 2, 2), 2, readyHPAPod("hpa-workload-a")), want: 2, value: 100, wantErr: "found 1 active workload pods"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkHPAScaledTo(tt.state, tt.want, tt.value)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestCheckHPADecided pins the negative control's per-observation check. It
// judges the HPA's decision and the Deployment's spec.replicas, whatever the
// pods.
func TestCheckHPADecided(t *testing.T) {
	t.Parallel()
	deploy := func(n int32) *appsv1.Deployment {
		return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: ptr.To(n)}}
	}
	held := hpaWithStatus(corev1.ConditionTrue, "ValidMetricFound", hpaBaselineValue, hpaMinReplicas, hpaMinReplicas)
	tests := []struct {
		name    string
		st      hpaState
		wantErr string
	}{
		{name: "held at one replica with no pods", st: hpaState{hpa: held, deployment: deploy(hpaMinReplicas)}},
		{name: "HPA decided on two replicas", st: hpaState{
			hpa:        hpaWithStatus(corev1.ConditionTrue, "ValidMetricFound", hpaBaselineValue, hpaMaxReplicas, hpaMinReplicas),
			deployment: deploy(hpaMinReplicas)}, wantErr: "desiredReplicas=2, want 1"},
		{name: "Deployment scaled to two replicas", st: hpaState{hpa: held, deployment: deploy(hpaMaxReplicas)}, wantErr: "Deployment spec.replicas=2, want 1"},
		{name: "no Deployment", st: hpaState{hpa: held}, wantErr: "Deployment does not exist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkHPADecided(tt.st, hpaMinReplicas, hpaBaselineValue)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func metricSamples(namespace string, values map[string]int, extraKind string) []byte {
	type item struct {
		DescribedObject map[string]string `json:"describedObject"`
		MetricName      string            `json:"metricName"`
		Value           string            `json:"value"`
	}
	var items []item
	for pod, v := range values {
		items = append(items, item{
			DescribedObject: map[string]string{"kind": "Pod", "namespace": namespace, "name": pod},
			MetricName:      hpaMetricSeries, Value: strconv.Itoa(v),
		})
	}
	if extraKind != "" {
		items = append(items, item{DescribedObject: map[string]string{"kind": extraKind, "namespace": namespace, "name": "x"},
			MetricName: hpaMetricSeries, Value: "1"})
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return b
}

// TestCheckHPAMetricSamples pins "the custom metrics API reports the new
// value for every expected pod": a stale value, a missing pod or a foreign
// object fails; samples for pods no longer expected are ignored.
func TestCheckHPAMetricSamples(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		body     []byte
		expected []string
		want     int
		wantErr  string
	}{
		{name: "every pod reports the value", body: metricSamples("ns", map[string]int{"a": 100, "b": 100}, ""), expected: []string{"a", "b"}, want: 100},
		{name: "a terminating pod's sample is ignored", body: metricSamples("ns", map[string]int{"a": 2, "old": 100}, ""), expected: []string{"a"}, want: 2},
		{name: "stale value", body: metricSamples("ns", map[string]int{"a": 1, "b": 100}, ""), expected: []string{"a", "b"}, want: 100, wantErr: "pod a reports 1, want 100"},
		{name: "missing pod", body: metricSamples("ns", map[string]int{"a": 100}, ""), expected: []string{"a", "b"}, want: 100, wantErr: "no sample for pod b"},
		{name: "foreign object", body: metricSamples("ns", map[string]int{"a": 1}, "Service"), expected: []string{"a"}, want: 1, wantErr: "unexpected object Service"},
		{name: "wrong namespace", body: metricSamples("other", map[string]int{"a": 1}, ""), expected: []string{"a"}, want: 1, wantErr: "unexpected object Pod other/a"},
		{name: "garbage", body: []byte("{"), expected: []string{"a"}, want: 1, wantErr: "decode"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkHPAMetricSamples(tt.body, "ns", tt.expected, tt.want)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("want nil, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestBuildHPADeployment pins the accelerator request shape per allocation
// mode: exactly one device per pod, through a ResourceClaimTemplate under
// DRA or nvidia.com/gpu: 1 pinned to the device-plugin nodes otherwise.
func TestBuildHPADeployment(t *testing.T) {
	t.Parallel()
	t.Run("DRA", func(t *testing.T) {
		t.Parallel()
		d := buildHPADeployment("ns", true, nil, nil, nil)
		spec := d.Spec.Template.Spec
		if len(spec.ResourceClaims) != 1 || ptr.Deref(spec.ResourceClaims[0].ResourceClaimTemplateName, "") != hpaWorkloadName {
			t.Fatalf("resourceClaims = %+v, want one claim from template %s", spec.ResourceClaims, hpaWorkloadName)
		}
		c := spec.Containers[0]
		if len(c.Resources.Claims) != 1 || c.Resources.Claims[0].Name != gpuClaimName {
			t.Errorf("container claims = %+v, want %s", c.Resources.Claims, gpuClaimName)
		}
		if _, has := c.Resources.Limits[corev1.ResourceName(resourceNVIDIAGPU)]; has {
			t.Error("DRA pod must not also request nvidia.com/gpu")
		}
		if spec.Affinity != nil {
			t.Error("DRA pod must not pin nodes; the scheduler places it by claim")
		}
		if len(spec.Tolerations) != 1 || spec.Tolerations[0].Operator != corev1.TolerationOpExists {
			t.Errorf("tolerations = %+v, want tolerate-all default", spec.Tolerations)
		}
	})
	t.Run("device plugin", func(t *testing.T) {
		t.Parallel()
		tol := []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "gpu", Effect: corev1.TaintEffectNoSchedule}}
		d := buildHPADeployment("ns", false, []string{"node-a", "node-b"}, tol, nil)
		spec := d.Spec.Template.Spec
		if len(spec.ResourceClaims) != 0 {
			t.Errorf("device-plugin pod must not carry resourceClaims: %+v", spec.ResourceClaims)
		}
		q := spec.Containers[0].Resources.Limits[corev1.ResourceName(resourceNVIDIAGPU)]
		if q.Value() != 1 {
			t.Errorf("nvidia.com/gpu limit = %s, want 1", q.String())
		}
		terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		if len(terms) != 2 {
			t.Errorf("node affinity terms = %d, want one per device-plugin node", len(terms))
		}
		if len(spec.Tolerations) != 1 || spec.Tolerations[0].Key != "dedicated" {
			t.Errorf("tolerations = %+v, want the caller's", spec.Tolerations)
		}
	})
	t.Run("common shape", func(t *testing.T) {
		t.Parallel()
		d := buildHPADeployment("ns", false, nil, nil, nil)
		if ptr.Deref(d.Spec.Replicas, 0) != hpaMinReplicas {
			t.Errorf("replicas = %d, want %d", ptr.Deref(d.Spec.Replicas, 0), hpaMinReplicas)
		}
		if d.Spec.Template.Labels[hpaMetricSourceLabel] != "true" {
			t.Errorf("pod template lacks the %s label the PodMonitor selects", hpaMetricSourceLabel)
		}
		c := d.Spec.Template.Spec.Containers[0]
		if c.Image != "docker.io/library/python:3.13-alpine" {
			t.Errorf("image = %s", c.Image)
		}
		if len(c.Ports) != 1 || c.Ports[0].Name != hpaMetricsPortName || c.Ports[0].ContainerPort != hpaMetricsPort {
			t.Errorf("ports = %+v, want %s/%d", c.Ports, hpaMetricsPortName, hpaMetricsPort)
		}
		if c.ReadinessProbe == nil || c.ReadinessProbe.HTTPGet == nil || c.ReadinessProbe.HTTPGet.Path != "/healthz" {
			t.Errorf("readiness probe = %+v, want HTTP /healthz", c.ReadinessProbe)
		}
		if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].SubPath != "" {
			t.Errorf("volume mounts = %+v, want the whole ConfigMap directory (subPath mounts never update)", c.VolumeMounts)
		}
		if !strings.Contains(c.Args[0], "/dev/nvidia[0-9]*") || !strings.Contains(c.Args[0], `-ne 1`) {
			t.Errorf("command does not require exactly one accelerator device: %s", c.Args[0])
		}
	})
}

func TestBuildHPA(t *testing.T) {
	t.Parallel()
	h := buildHPA("ns", time.Minute)
	if ptr.Deref(h.Spec.MinReplicas, 0) != 1 || h.Spec.MaxReplicas != 2 {
		t.Errorf("replicas min=%d max=%d, want 1 and 2", ptr.Deref(h.Spec.MinReplicas, 0), h.Spec.MaxReplicas)
	}
	m := h.Spec.Metrics[0]
	if m.Type != autoscalingv2.PodsMetricSourceType || m.Pods.Metric.Name != hpaMetricSeries || m.Pods.Target.AverageValue.Value() != hpaTargetValue {
		t.Errorf("metric = %+v, want Pods %s averageValue %d", m, hpaMetricSeries, hpaTargetValue)
	}
	if got := ptr.Deref(h.Spec.Behavior.ScaleDown.StabilizationWindowSeconds, -1); got != 60 {
		t.Errorf("scale-down stabilization = %d, want 60", got)
	}
	if got := ptr.Deref(h.Spec.Behavior.ScaleUp.StabilizationWindowSeconds, -1); got != 0 {
		t.Errorf("scale-up stabilization = %d, want 0", got)
	}
}

func TestBuildHPAClaimTemplate(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"v1", "v1beta2", "v1beta1"} {
		tpl := buildHPAClaimTemplate("ns", version)
		if tpl.GetAPIVersion() != apiGroupResourceK8sIO+"/"+version || tpl.GetKind() != "ResourceClaimTemplate" {
			t.Errorf("%s: apiVersion/kind = %s/%s", version, tpl.GetAPIVersion(), tpl.GetKind())
		}
		requests, _, _ := unstructured.NestedSlice(tpl.Object, "spec", "spec", "devices", "requests")
		if len(requests) != 1 {
			t.Fatalf("%s: requests = %v, want one", version, requests)
		}
		req := requests[0].(map[string]any)
		if version == versionV1beta1 {
			if req["deviceClassName"] != draDriverGPU || req["count"] != int64(1) {
				t.Errorf("v1beta1 flat request = %v", req)
			}
		} else if exactly, ok := req["exactly"].(map[string]any); !ok || exactly["deviceClassName"] != draDriverGPU || exactly["count"] != int64(1) {
			t.Errorf("%s exactly request = %v", version, req)
		}
	}
}

func TestPhaseErrorKeepsCode(t *testing.T) {
	t.Parallel()
	err := phaseError(hpaPhaseScaleUp, errors.New(errors.ErrCodeTimeout, "slow"))
	errorstest.WantReportedCode(t, err, errors.ErrCodeTimeout)
	if !strings.Contains(err.Error(), "phase scale-up") {
		t.Errorf("error %q does not name the phase", err.Error())
	}
	err = phaseError(hpaPhaseBaseline, stderrors.New("plain"))
	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
}

// fakeHPAControlPlane stands in for the Deployment and HPA controllers against
// the fake clientset. It keeps the pods in step with spec.replicas, and once
// the HPA exists it decides replicas from the ConfigMap value exactly as a
// correct HPA would (max above target, min below), unless a behavior knob
// says otherwise. flipInNegativeControl and unreadableReads change only what
// the scenario reads, not the stored objects.
type fakeHPAControlPlane struct {
	c  *k8sfake.Clientset
	ns string

	// neverScaleUp keeps deciding on one replica whatever the metric.
	neverScaleUp bool
	// neverScaleDown keeps the maximum once reached.
	neverScaleDown bool
	// flipInNegativeControl makes every HPA read by the scenario during its
	// negative control show a decision on two replicas while the metric is
	// still at baseline.
	flipInNegativeControl bool
	// adapterBroken makes the custom metrics API answer NotFound.
	adapterBroken bool
	// unreadableReads answers this many HPA reads by the scenario, from its
	// first in the negative control, with the status of an HPA that cannot
	// read its metric and keeps its last decision, as during a brief custom
	// metrics API outage.
	unreadableReads int
	// replacePodDuringNegativeControl evicts the baseline pod at the
	// scenario's first HPA read in its negative control and lets a
	// differently named pod replace it at once, as a Deployment does after
	// an eviction.
	replacePodDuringNegativeControl bool
	// holdNewPodPendingFor keeps every pod the HPA adds Pending, with no
	// Ready condition and no sample, for this long before it becomes Ready.
	holdNewPodPendingFor time.Duration
	// poolLoadedAfter delays the PodMonitor's scrape pool from the fake's
	// creation, standing in for prometheus-operator's reconcile gap, and
	// poolNever withholds it; the adapter serves no sample before the pool
	// is loaded, as no scrape can happen before the configuration is.
	// noPrometheus leaves the scenario without a scrape pool lister, the
	// shape a recipe without kube-prometheus-stack produces.
	poolLoadedAfter time.Duration
	poolNever       bool
	noPrometheus    bool
	created         time.Time
	// monitorPool is the PodMonitor's scrape pool, set by newTestHPAScenario.
	monitorPool string

	mu       sync.Mutex
	scaledUp bool
	replaced bool
	// wentUnreadable records that the scenario read the HPA unable to read
	// its metric.
	wentUnreadable bool
	heldPending    bool
	pendingSince   map[string]time.Time
	stop           chan struct{}
	stopped        chan struct{}
	stopOnce       sync.Once
	// resyncDelay is how long after a ConfigMap change the kubelet updates
	// a running pod's mounted file; a pod created after the change mounts
	// the new value at once. refusePush, when set, answers a push in place
	// of the pod.
	resyncDelay time.Duration
	refusePush  func(pod string, value int) error

	// cmValue and cmGen are the ConfigMap's value and generation as of the
	// last reconcile and cmChangedAt when they last changed; podFile is each
	// pod's mounted file and podPushed the value pushed to it, each as
	// {value, generation}, served as the probe script does: the newer
	// generation wins.
	cmValue     int
	cmGen       int
	cmChangedAt time.Time
	podFile     map[string][2]int
	podPushed   map[string][2]int
	// lastServed is what each pod served at the last reconcile, which the
	// fake adapter reports, so a sample trails the reconcile the way a
	// scrape trails the pod. scraped is false until the first reconcile.
	lastServed map[string]int
	scraped    bool
	// pushed records each accepted push, by pod, in push order.
	pushed []string
}

// pushMetric stands in for the probe's POST /value: a token other than the
// one in the run's Secret (the probe's env) gets 401; unless refusePush
// refuses it, the pod serves value until a file of a newer generation lands,
// and a push older than what the pod holds is refused with 409.
func (f *fakeHPAControlPlane) pushMetric(ctx context.Context, ns, pod, token string, value, generation int) error {
	secret, err := f.c.CoreV1().Secrets(ns).Get(ctx, hpaPushTokenSecret, metav1.GetOptions{})
	if err != nil || token == "" || secret.StringData[hpaPushTokenKey] != token {
		return k8serrors.NewGenericServerResponse(http.StatusUnauthorized, "POST", schema.GroupResource{Resource: "pods"}, pod, "unauthorized", 0, true)
	}
	if f.refusePush != nil {
		if err := f.refusePush(pod, value); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	file, ok := f.podFile[pod]
	if !ok {
		file = [2]int{f.cmValue, f.cmGen}
	}
	held := file[1]
	if p, has := f.podPushed[pod]; has {
		held = max(held, p[1])
	}
	if generation < held {
		return k8serrors.NewGenericServerResponse(http.StatusConflict, "POST", schema.GroupResource{Resource: "pods"}, pod, "stale generation", 0, true)
	}
	f.podPushed[pod] = [2]int{value, generation}
	f.pushed = append(f.pushed, fmt.Sprintf("%s=%d", pod, value))
	return nil
}

// servedLocked returns what pod serves now. Call with f.mu held.
func (f *fakeHPAControlPlane) servedLocked(pod string) int {
	if p, ok := f.podPushed[pod]; ok {
		if p[1] > f.podFile[pod][1] {
			return p[0]
		}
		delete(f.podPushed, pod)
	}
	return f.podFile[pod][0]
}

func (f *fakeHPAControlPlane) pushes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pushed)
}

func newFakeHPAControlPlane(c *k8sfake.Clientset, ns string) *fakeHPAControlPlane {
	return &fakeHPAControlPlane{c: c, ns: ns, created: time.Now(), stop: make(chan struct{}), stopped: make(chan struct{}),
		pendingSince: map[string]time.Time{}, resyncDelay: time.Hour,
		podFile: map[string][2]int{}, podPushed: map[string][2]int{}, lastServed: map[string]int{}}
}

// poolLoaded reports whether Prometheus has the PodMonitor's scrape pool.
func (f *fakeHPAControlPlane) poolLoaded() bool {
	return !f.poolNever && time.Since(f.created) >= f.poolLoadedAfter
}

// listScrapePools answers as Prometheus's scrape_pools API would: an
// unrelated pool always, the PodMonitor's once loaded.
func (f *fakeHPAControlPlane) listScrapePools(context.Context) ([]byte, error) {
	pools := []string{"serviceMonitor/monitoring/kube-prometheus-stack-kubelet/0"}
	if f.poolLoaded() {
		pools = append(pools, f.monitorPool)
	}
	return promScrapePools(pools...), nil
}

func (f *fakeHPAControlPlane) start() {
	go func() {
		defer close(f.stopped)
		for {
			select {
			case <-f.stop:
				return
			case <-time.After(2 * time.Millisecond):
				f.reconcile()
			}
		}
	}()
}

func (f *fakeHPAControlPlane) shutdown() {
	f.stopOnce.Do(func() { close(f.stop) })
	<-f.stopped
}

// metricValue reads the ConfigMap's "<value> <generation>".
func (f *fakeHPAControlPlane) metricValue(ctx context.Context) (int, int, bool) {
	cm, err := f.c.CoreV1().ConfigMaps(f.ns).Get(ctx, hpaWorkloadName, metav1.GetOptions{})
	if err != nil {
		return 0, 0, false
	}
	var v, g int
	if _, err := fmt.Sscanf(cm.Data[hpaMetricValueKey], "%d %d", &v, &g); err != nil {
		return 0, 0, false
	}
	return v, g, true
}

func (f *fakeHPAControlPlane) reconcile() {
	ctx := context.Background()
	value, gen, ok := f.metricValue(ctx)
	if !ok {
		return
	}
	deploy, err := f.c.AppsV1().Deployments(f.ns).Get(ctx, hpaWorkloadName, metav1.GetOptions{})
	if err != nil {
		return
	}
	pods, err := f.c.CoreV1().Pods(f.ns).List(ctx, metav1.ListOptions{LabelSelector: hpaWorkloadSelector()})
	if err != nil {
		return
	}
	served := f.syncPods(value, gen, pods.Items)
	// The HPA averages what the Ready pods serve.
	if len(served) > 0 {
		sum := 0
		for _, v := range served {
			sum += v
		}
		value = sum / len(served)
	}
	// Read from the tracker so that only the scenario's HPA reads reach the
	// reactor answerNegativeControlReads installs.
	if obj, err := f.c.Tracker().Get(hpaGVR, f.ns, hpaWorkloadName); err == nil {
		f.reconcileHPA(ctx, obj.(*autoscalingv2.HorizontalPodAutoscaler), deploy, value)
		deploy, err = f.c.AppsV1().Deployments(f.ns).Get(ctx, hpaWorkloadName, metav1.GetOptions{})
		if err != nil {
			return
		}
	}
	f.reconcilePods(ctx, deploy)
}

// syncPods advances the kubelet's view of the ConfigMap at value into the
// pods' mounted files and records what the Ready pods serve.
func (f *fakeHPAControlPlane) syncPods(value, gen int, pods []corev1.Pod) map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.scraped || gen != f.cmGen {
		f.cmValue, f.cmGen, f.cmChangedAt = value, gen, time.Now()
	}
	served := map[string]int{}
	for i := range pods {
		name := pods[i].Name
		file, ok := f.podFile[name]
		if !ok || (file[1] != gen && time.Since(f.cmChangedAt) >= f.resyncDelay) {
			f.podFile[name] = [2]int{value, gen}
		}
		if podIsReady(&pods[i]) {
			served[name] = f.servedLocked(name)
		}
	}
	f.lastServed, f.scraped = served, true
	return served
}

func (f *fakeHPAControlPlane) didHoldPodPending() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.heldPending
}

func (f *fakeHPAControlPlane) decide(value int) int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.neverScaleUp:
		return hpaMinReplicas
	case value > hpaTargetValue:
		f.scaledUp = true
		return hpaMaxReplicas
	case f.neverScaleDown && f.scaledUp:
		return hpaMaxReplicas
	default:
		return hpaMinReplicas
	}
}

// The resources the fake clientset's tracker stores HPAs and pods under, and
// the pod kind its List builds the list type from.
var (
	hpaGVR = autoscalingv2.SchemeGroupVersion.WithResource("horizontalpodautoscalers")
	podGVR = corev1.SchemeGroupVersion.WithResource("pods")
	podGVK = corev1.SchemeGroupVersion.WithKind("Pod")
)

// answerNegativeControlReads installs a reactor that makes the HPA reads the
// scenario s makes during its negative control show what
// flipInNegativeControl and unreadableReads ask for, and performs the
// eviction replacePodDuringNegativeControl asks for at the first of them.
// Call it before start, since installing a reactor is not synchronized with
// the fake's own calls.
func (f *fakeHPAControlPlane) answerNegativeControlReads(s *hpaScenario) {
	reads := 0
	f.c.PrependReactor("get", "horizontalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		// Only the scenario's goroutine reads the HPA through the clientset,
		// so s.phase needs no lock.
		if s.phase != hpaPhaseNegativeControl {
			return false, nil, nil
		}
		reads++
		if reads == 1 && f.replacePodDuringNegativeControl {
			if err := f.replacePod(); err != nil {
				return true, nil, err
			}
		}
		unreadable := reads <= f.unreadableReads
		if !unreadable && !f.flipInNegativeControl {
			return false, nil, nil
		}
		obj, err := f.c.Tracker().Get(hpaGVR, f.ns, hpaWorkloadName)
		if err != nil {
			return true, nil, err
		}
		hpa := obj.(*autoscalingv2.HorizontalPodAutoscaler)
		if f.flipInNegativeControl {
			hpa.Status.DesiredReplicas = hpaMaxReplicas
		}
		if unreadable {
			hpa.Status.CurrentMetrics = nil
			hpa.Status.Conditions = []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.ScalingActive,
				Status: corev1.ConditionFalse, Reason: "FailedGetPodsMetric", Message: "the server is currently unable to handle the request"}}
			f.mu.Lock()
			f.wentUnreadable = true
			f.mu.Unlock()
		}
		return true, hpa, nil
	})
}

func (f *fakeHPAControlPlane) didGoUnreadable() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wentUnreadable
}

func (f *fakeHPAControlPlane) reconcileHPA(ctx context.Context, hpa *autoscalingv2.HorizontalPodAutoscaler, deploy *appsv1.Deployment, value int) {
	desired := f.decide(value)
	avg := resource.MustParse(strconv.Itoa(value))
	hpa.Status = autoscalingv2.HorizontalPodAutoscalerStatus{
		DesiredReplicas: desired,
		CurrentReplicas: ptr.Deref(deploy.Spec.Replicas, 0),
		Conditions:      []autoscalingv2.HorizontalPodAutoscalerCondition{{Type: autoscalingv2.ScalingActive, Status: corev1.ConditionTrue, Reason: "ValidMetricFound"}},
		CurrentMetrics: []autoscalingv2.MetricStatus{{
			Type: autoscalingv2.PodsMetricSourceType,
			Pods: &autoscalingv2.PodsMetricStatus{Metric: autoscalingv2.MetricIdentifier{Name: hpaMetricSeries},
				Current: autoscalingv2.MetricValueStatus{AverageValue: &avg}},
		}},
	}
	_, _ = f.c.AutoscalingV2().HorizontalPodAutoscalers(f.ns).Update(ctx, hpa, metav1.UpdateOptions{})
	if ptr.Deref(deploy.Spec.Replicas, 0) != desired {
		deploy.Spec.Replicas = ptr.To(desired)
		_, _ = f.c.AppsV1().Deployments(f.ns).Update(ctx, deploy, metav1.UpdateOptions{})
	}
}

// replacePod deletes the workload's pods and creates a Ready pod under a new
// name in their place. It works on the tracker because it runs inside a
// reactor, and the fake clientset holds its own lock while a reactor runs, so
// a clientset call from there would never return.
func (f *fakeHPAControlPlane) replacePod() error {
	list, err := f.c.Tracker().List(podGVR, podGVK, f.ns)
	if err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "list pods to replace", err)
	}
	for _, p := range list.(*corev1.PodList).Items {
		if p.Labels[hpaAppLabelKey] != hpaWorkloadName {
			continue
		}
		if err := f.c.Tracker().Delete(podGVR, f.ns, p.Name); err != nil {
			return errors.Wrap(errors.ErrCodeInternal, "delete pod "+p.Name, err)
		}
	}
	pod := readyHPAPod(hpaWorkloadName + "-replacement")
	pod.Namespace = f.ns
	if err := f.c.Tracker().Create(podGVR, &pod, f.ns); err != nil {
		return errors.Wrap(errors.ErrCodeInternal, "create the replacement pod", err)
	}
	f.mu.Lock()
	f.replaced = true
	f.mu.Unlock()
	return nil
}

func (f *fakeHPAControlPlane) didReplacePod() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.replaced
}

func (f *fakeHPAControlPlane) reconcilePods(ctx context.Context, deploy *appsv1.Deployment) {
	want := int(ptr.Deref(deploy.Spec.Replicas, 0))
	list, err := f.c.CoreV1().Pods(f.ns).List(ctx, metav1.ListOptions{LabelSelector: hpaWorkloadSelector()})
	if err != nil {
		return
	}
	ready := 0
	for i := range list.Items {
		pod := &list.Items[i]
		if podIsReady(pod) {
			ready++
			continue
		}
		f.mu.Lock()
		since, held := f.pendingSince[pod.Name]
		f.mu.Unlock()
		if held && time.Since(since) >= f.holdNewPodPendingFor {
			pod.Status = readyHPAPod(pod.Name).Status
			_, _ = f.c.CoreV1().Pods(f.ns).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
			ready++
		}
	}
	for i := len(list.Items); i < want; i++ {
		pod := readyHPAPod(fmt.Sprintf("%s-%d", hpaWorkloadName, i))
		pod.Namespace = f.ns
		if f.holdNewPodPendingFor > 0 && i > 0 { // the first pod is the baseline pod
			pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
			f.mu.Lock()
			f.pendingSince[pod.Name] = time.Now()
			f.heldPending = true
			f.mu.Unlock()
		} else {
			ready++
		}
		_, _ = f.c.CoreV1().Pods(f.ns).Create(ctx, &pod, metav1.CreateOptions{})
	}
	for i := want; i < len(list.Items); i++ {
		_ = f.c.CoreV1().Pods(f.ns).Delete(ctx, list.Items[i].Name, metav1.DeleteOptions{})
	}
	n := int32(want)             //nolint:gosec // G115: tiny
	r := int32(min(ready, want)) //nolint:gosec // G115: tiny
	deploy.Status = appsv1.DeploymentStatus{Replicas: n, UpdatedReplicas: n, ReadyReplicas: r, ObservedGeneration: deploy.Generation}
	_, _ = f.c.AppsV1().Deployments(f.ns).Update(ctx, deploy, metav1.UpdateOptions{})
}

// readMetrics serves what each Ready pod served at the last reconcile, as
// the adapter would once Prometheus has scraped them; a pod that is not
// Ready, or not yet reconciled, has no series yet.
func (f *fakeHPAControlPlane) readMetrics(ctx context.Context) ([]byte, error) {
	if f.adapterBroken || !f.poolLoaded() {
		return nil, k8serrors.NewNotFound(schema.GroupResource{Group: hpaCustomMetricsGroup, Resource: "pods"}, hpaMetricSeries)
	}
	f.mu.Lock()
	served, ok := maps.Clone(f.lastServed), f.scraped
	f.mu.Unlock()
	if !ok {
		return nil, k8serrors.NewNotFound(schema.GroupResource{Group: hpaCustomMetricsGroup, Resource: "pods"}, hpaMetricSeries)
	}
	list, err := f.c.CoreV1().Pods(f.ns).List(ctx, metav1.ListOptions{LabelSelector: hpaWorkloadSelector()})
	if err != nil {
		return nil, err
	}
	values := map[string]int{}
	for i := range list.Items {
		if v, has := served[list.Items[i].Name]; has && podIsReady(&list.Items[i]) {
			values[list.Items[i].Name] = v
		}
	}
	return metricSamples(f.ns, values, ""), nil
}

// testPrometheusNamespace is where the recipe's Prometheus runs in these tests.
const testPrometheusNamespace = "monitoring"

// newTestHPAScenario builds a scenario against cp and c with short test
// timings. Call it before cp.start.
func newTestHPAScenario(t *testing.T, cp *fakeHPAControlPlane, c *k8sfake.Clientset) *hpaScenario {
	t.Helper()
	run, err := newGPUTestRun()
	if err != nil {
		t.Fatalf("newGPUTestRun: %v", err)
	}
	run.namespace = cp.ns
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podMonitorGVR: "PodMonitorList"})
	s := &hpaScenario{
		clientset:             c,
		dynClient:             dyn,
		testRun:               run,
		metricsVersion:        "v1beta1",
		readMetrics:           cp.readMetrics,
		pushMetric:            cp.pushMetric,
		pushToken:             "test-push-token",
		pushTimeout:           time.Second,
		pushRequestTimeout:    time.Second,
		promURL:               "http://prometheus.monitoring.svc:9090",
		listScrapePools:       cp.listScrapePools,
		newScrapePoolLister:   func(string) func(context.Context) ([]byte, error) { return cp.listScrapePools },
		pollInterval:          2 * time.Millisecond,
		workloadReadyTimeout:  2 * time.Second,
		monitorLoadTimeout:    3 * time.Second,
		metricTimeout:         time.Second,
		scaleTimeout:          time.Second,
		scaleDownTimeout:      time.Second,
		negativeControlWindow: 400 * time.Millisecond,
		unreadableGrace:       150 * time.Millisecond,
		stabilization:         time.Minute,
		timings:               map[hpaPhase]time.Duration{},
		monitorNamespace:      testPrometheusNamespace,
		monitorName:           hpaWorkloadName + "-" + run.token,
	}
	if cp.noPrometheus {
		s.promURL, s.listScrapePools = "", nil
		s.monitorNamespace, s.monitorName = cp.ns, hpaWorkloadName
	}
	cp.monitorPool = scrapePoolPrefix(monitorKindPod, s.monitorNamespace, s.monitorName) + "0"
	cp.answerNegativeControlReads(s)
	return s
}

// TestHPAScenarioPhases drives the full cycle against the fake control plane
// and pins which phase produces each verdict. A correct HPA passes. An HPA
// that decides to scale during the negative control, never scales up, or
// never scales down fails in that phase. An adapter that does not serve the
// metric fails at baseline with a pipeline (not an HPA) error. Neither a
// baseline pod replaced during the negative control nor a pod the HPA adds
// that stays Pending longer than the metric wait allows fails scale-up. A
// PodMonitor Prometheus loads only after the metric timeout would have
// expired still passes, one never loaded fails at baseline naming the load,
// and a recipe without a Prometheus to ask skips that wait. The fake's kubelet
// never resyncs the mounted file unless a case says so, so a pass shows the
// push delivered each change; a push that does not land passes through the
// resync and is recorded as a fallback, and fails only when no resync comes.
func TestHPAScenarioPhases(t *testing.T) {
	t.Parallel()
	unreachable := k8serrors.NewServiceUnavailable("error trying to reach service: dial tcp: i/o timeout")
	tests := []struct {
		name      string
		configure func(*fakeHPAControlPlane)
		wantPhase hpaPhase
		wantCode  errors.ErrorCode
		wantMsg   string
		// wantFallback names, per phase, the pods left to the resync; a
		// passing case without refusePush wants none.
		wantFallback map[hpaPhase]string
	}{
		{
			// The baseline pod took the raise by push, so it converges only if
			// its resynced file drops that pushed value. The pod's own refusal
			// is not retried, so the resync, not a scale-down the fake HPA
			// makes without stabilization, is what reaches the pod.
			name: "a pod that misses the scale-down push converges through the resync",
			configure: func(f *fakeHPAControlPlane) {
				f.resyncDelay = 300 * time.Millisecond
				f.refusePush = func(pod string, value int) error {
					if pod == hpaWorkloadName+"-0" && value == hpaScaleDownValue {
						return k8serrors.NewGenericServerResponse(http.StatusBadRequest, "POST",
							schema.GroupResource{Resource: "pods"}, pod, "refused", 0, true)
					}
					return nil
				}
			},
			wantPhase:    hpaPhaseScaleDown,
			wantFallback: map[hpaPhase]string{hpaPhaseScaleUp: "", hpaPhaseScaleDown: hpaWorkloadName + "-0"},
		},
		{
			name: "pod proxy unreachable converges through the resync",
			configure: func(f *fakeHPAControlPlane) {
				f.resyncDelay = 300 * time.Millisecond
				f.refusePush = func(string, int) error { return unreachable }
			},
			wantPhase: hpaPhaseScaleDown,
			wantFallback: map[hpaPhase]string{
				hpaPhaseScaleUp:   hpaWorkloadName + "-0",
				hpaPhaseScaleDown: hpaWorkloadName + "-0," + hpaWorkloadName + "-1",
			},
		},
		{
			name:      "pod proxy unreachable and no resync fails scale-up",
			configure: func(f *fakeHPAControlPlane) { f.refusePush = func(string, int) error { return unreachable } },
			wantPhase: hpaPhaseScaleUp, wantCode: errors.ErrCodeNotFound,
			wantMsg: "custom metrics pipeline did not report the raised metric",
		},
		{name: "correct HPA passes", configure: func(*fakeHPAControlPlane) {}, wantPhase: hpaPhaseScaleDown},
		{
			name:      "baseline pod replaced during the negative control still passes",
			configure: func(f *fakeHPAControlPlane) { f.replacePodDuringNegativeControl = true },
			wantPhase: hpaPhaseScaleDown,
		},
		{
			// Longer than the scenario's metricTimeout: awaiting the raised
			// metric on the Pending pod too would exhaust the wait.
			name:      "pod added Pending during scale-up still passes",
			configure: func(f *fakeHPAControlPlane) { f.holdNewPodPendingFor = 1200 * time.Millisecond },
			wantPhase: hpaPhaseScaleDown,
		},
		{
			// Longer than the scenario's metricTimeout: judged from the
			// PodMonitor's creation, the metric wait would expire first.
			name:      "PodMonitor loaded after the metric timeout still passes",
			configure: func(f *fakeHPAControlPlane) { f.poolLoadedAfter = 1500 * time.Millisecond },
			wantPhase: hpaPhaseScaleDown,
		},
		{
			name:      "no Prometheus in the recipe skips the load wait",
			configure: func(f *fakeHPAControlPlane) { f.noPrometheus = true },
			wantPhase: hpaPhaseScaleDown,
		},
		{
			name:      "PodMonitor never loaded",
			configure: func(f *fakeHPAControlPlane) { f.poolNever = true },
			wantPhase: hpaPhaseBaseline, wantCode: errors.ErrCodeNotFound,
			wantMsg: "Prometheus did not load the PodMonitor",
		},
		{
			name:      "adapter does not serve the metric",
			configure: func(f *fakeHPAControlPlane) { f.adapterBroken = true },
			wantPhase: hpaPhaseBaseline, wantCode: errors.ErrCodeNotFound,
			wantMsg: "Prometheus loaded the PodMonitor, but the custom metrics pipeline does not serve the workload metric",
		},
		{
			name:      "adapter does not serve the metric and no Prometheus in the recipe",
			configure: func(f *fakeHPAControlPlane) { f.adapterBroken, f.noPrometheus = true, true },
			wantPhase: hpaPhaseBaseline, wantCode: errors.ErrCodeNotFound,
			wantMsg: "phase baseline: [NOT_FOUND] custom metrics pipeline does not serve the workload metric",
		},
		{
			name:      "HPA decides to scale while the metric is below target",
			configure: func(f *fakeHPAControlPlane) { f.flipInNegativeControl = true },
			wantPhase: hpaPhaseNegativeControl, wantCode: errors.ErrCodeInternal,
			wantMsg: "did not hold 1 replica",
		},
		{
			name:      "HPA never scales up",
			configure: func(f *fakeHPAControlPlane) { f.neverScaleUp = true },
			wantPhase: hpaPhaseScaleUp, wantCode: errors.ErrCodeInternal,
			wantMsg: "did not scale the Deployment to 2 replicas",
		},
		{
			name:      "HPA never scales down",
			configure: func(f *fakeHPAControlPlane) { f.neverScaleDown = true },
			wantPhase: hpaPhaseScaleDown, wantCode: errors.ErrCodeInternal,
			wantMsg: "did not scale back down to 1 replica",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := k8sfake.NewClientset()
			cp := newFakeHPAControlPlane(c, defaults.PodAutoscalingTestNamespacePrefix+"unit")
			tt.configure(cp)
			s := newTestHPAScenario(t, cp, c)
			cp.start()
			defer cp.shutdown()

			ctx := &validators.Context{Ctx: context.Background(), Clientset: c}
			err := s.runWithCleanup(ctx)
			if s.phase != tt.wantPhase {
				t.Errorf("verdict phase = %s, want %s (err=%v)", s.phase, tt.wantPhase, err)
			}
			if cp.replacePodDuringNegativeControl && !cp.didReplacePod() {
				t.Error("the fake never replaced the baseline pod, so the case did not exercise pod churn")
			}
			if cp.holdNewPodPendingFor > 0 && !cp.didHoldPodPending() {
				t.Error("the fake never held a new pod Pending, so the case did not exercise the scale-up wait set")
			}
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("want pass, got %v", err)
				}
				for _, phase := range []hpaPhase{hpaPhaseDeploy, hpaPhaseBaseline, hpaPhaseNegativeControl, hpaPhaseScaleUp, hpaPhaseScaleDown} {
					if _, ok := s.timings[phase]; !ok {
						t.Errorf("no timing recorded for phase %s", phase)
					}
				}
				for _, phase := range []hpaPhase{hpaPhaseScaleUp, hpaPhaseScaleDown} {
					if got := strings.Join(s.deliveries[phase].fallback, ","); got != tt.wantFallback[phase] {
						t.Errorf("phase %s fell back for %q, want %q (delivery: %s)", phase, got, tt.wantFallback[phase], s.deliveries[phase])
					}
				}
				if cp.refusePush == nil {
					// Each change reaches the pods Ready when it is made: the
					// baseline pod on the raise, both scaled-up pods on the lower.
					pushes := strings.Join(cp.pushes(), ",")
					for _, want := range []string{"=" + strconv.Itoa(hpaScaleUpValue), "=" + strconv.Itoa(hpaScaleDownValue)} {
						if !strings.Contains(pushes, want) {
							t.Errorf("pushes %q lack a push of %s", pushes, strings.TrimPrefix(want, "="))
						}
					}
					if n := strings.Count(pushes, "="+strconv.Itoa(hpaScaleDownValue)); n != int(hpaMaxReplicas) {
						t.Errorf("lowered value pushed to %d pods, want %d (pushes %q)", n, hpaMaxReplicas, pushes)
					}
				}
			} else {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				if !strings.Contains(err.Error(), tt.wantMsg) {
					t.Errorf("error %q lacks %q", err.Error(), tt.wantMsg)
				}
				if !strings.Contains(err.Error(), "phase "+string(tt.wantPhase)) {
					t.Errorf("error %q does not name phase %s", err.Error(), tt.wantPhase)
				}
			}
			if _, getErr := c.CoreV1().Namespaces().Get(context.Background(), cp.ns, metav1.GetOptions{}); !k8serrors.IsNotFound(getErr) {
				t.Errorf("namespace %s not deleted after the run: %v", cp.ns, getErr)
			}
			if _, getErr := s.dynClient.Resource(podMonitorGVR).Namespace(s.monitorNamespace).Get(context.Background(), s.monitorName, metav1.GetOptions{}); !k8serrors.IsNotFound(getErr) {
				t.Errorf("PodMonitor %s/%s not deleted after the run: %v", s.monitorNamespace, s.monitorName, getErr)
			}
		})
	}
}

// TestHPAScenarioNegativeControlToleratesMetricGap drives the full cycle with
// the HPA unable to read its metric on the first three reads of the negative
// control, and requires a pass whose evidence counts them as one gap. It is
// not parallel because it captures stdout, where the evidence is written.
func TestHPAScenarioNegativeControlToleratesMetricGap(t *testing.T) {
	c := k8sfake.NewClientset()
	cp := newFakeHPAControlPlane(c, defaults.PodAutoscalingTestNamespacePrefix+"gap-unit")
	cp.unreadableReads = 3
	s := newTestHPAScenario(t, cp, c)
	// The hold reads the clock at its start and at each observation, so the
	// three-read gap measures three steps, well under the grace, however long
	// the reads take.
	const step = 10 * time.Millisecond
	start, steps := time.Now(), 0
	s.clock = func() time.Time {
		steps++
		return start.Add(time.Duration(steps) * step)
	}
	cp.start()
	defer cp.shutdown()

	var err error
	out := captureStdout(t, func() {
		err = s.runWithCleanup(&validators.Context{Ctx: context.Background(), Clientset: c})
	})
	if err != nil {
		t.Fatalf("want pass, got %v", err)
	}
	if !cp.didGoUnreadable() {
		t.Fatal("the fake never reported FailedGetPodsMetric, so the case did not exercise a gap")
	}
	if !strings.Contains(out, "Metric read gaps: 1,") {
		t.Errorf("negative control evidence does not count one metric read gap:\n%s", out)
	}
}

// TestReadyLivePodsExcludesPending pins the scale-up wait set: a pod the HPA
// has added that is not yet Ready is not awaited for the raised metric,
// while livePods still counts it.
func TestReadyLivePodsExcludesPending(t *testing.T) {
	t.Parallel()
	const ns = defaults.PodAutoscalingTestNamespacePrefix + "ready-unit"
	ready := readyHPAPod(hpaWorkloadName + "-0")
	ready.Namespace = ns
	pending := readyHPAPod(hpaWorkloadName + "-1")
	pending.Namespace = ns
	pending.Status = corev1.PodStatus{Phase: corev1.PodPending}
	c := k8sfake.NewClientset(&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: hpaWorkloadName, Namespace: ns}}, &ready, &pending)
	s := newTestHPAScenario(t, newFakeHPAControlPlane(c, ns), c)

	got, err := s.readyLivePods(context.Background())
	if err != nil {
		t.Fatalf("readyLivePods: %v", err)
	}
	if want := ready.Name; strings.Join(got, ",") != want {
		t.Errorf("readyLivePods = %v, want [%s]", got, want)
	}
	all, err := s.livePods(context.Background())
	if err != nil {
		t.Fatalf("livePods: %v", err)
	}
	if want := ready.Name + "," + pending.Name; strings.Join(all, ",") != want {
		t.Errorf("livePods = %v, want [%s]", all, want)
	}
}

// TestHPAScenarioAttachPrometheus pins when the baseline waits for the
// PodMonitor to be loaded: a recipe that declares kube-prometheus-stack
// (enabled) with a reachable Prometheus Service turns the wait on, pointed
// at the discovered URL; one declaring it without the Service fails closed;
// one without it, or with it disabled as the OpenShift overlay does, skips
// the wait. The first case is what fails if the one line enabling the wait
// is dropped.
func TestHPAScenarioAttachPrometheus(t *testing.T) {
	t.Parallel()
	declared := []recipe.ComponentRef{{Name: prometheusComponentName, Namespace: "monitoring"}}
	promSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-prometheus-prometheus", Namespace: "monitoring", Labels: map[string]string{"self-monitor": "true"}},
		Spec:       corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9090}}},
	}
	tests := []struct {
		name       string
		refs       []recipe.ComponentRef
		objects    []runtime.Object
		wantCode   errors.ErrorCode
		wantWait   bool
		wantURL    string
		wantPolled bool
	}{
		{name: "declared and reachable: wait on", refs: declared, objects: []runtime.Object{promSvc},
			wantWait: true, wantURL: "http://kube-prometheus-prometheus.monitoring.svc:9090", wantPolled: true},
		{name: "declared without a Prometheus Service", refs: declared, wantCode: errors.ErrCodeNotFound},
		{name: "not declared: wait skipped", refs: []recipe.ComponentRef{enabledRef("prometheus-adapter-ocp")}},
		{name: "declared disabled: wait skipped", refs: []recipe.ComponentRef{disabledRef(prometheusComponentName)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := k8sfake.NewClientset(tt.objects...)
			cp := newFakeHPAControlPlane(c, defaults.PodAutoscalingTestNamespacePrefix+"attach")
			cp.noPrometheus = true
			s := newTestHPAScenario(t, cp, c)
			var gotURL string
			var polled atomic.Int32
			s.newScrapePoolLister = func(promURL string) func(context.Context) ([]byte, error) {
				gotURL = promURL
				return func(ctx context.Context) ([]byte, error) { polled.Add(1); return cp.listScrapePools(ctx) }
			}
			err := s.attachPrometheus(&validators.Context{Ctx: context.Background(), Clientset: c,
				ValidationInput: &v1.ValidationInput{ComponentRefs: tt.refs}})
			if tt.wantCode != "" {
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("attachPrometheus: %v", err)
			}
			if (s.listScrapePools != nil) != tt.wantWait {
				t.Errorf("listScrapePools set = %t, want %t", s.listScrapePools != nil, tt.wantWait)
			}
			if gotURL != tt.wantURL || s.promURL != tt.wantURL {
				t.Errorf("lister built for %q, scenario promURL %q, want %q", gotURL, s.promURL, tt.wantURL)
			}
			if (polled.Load() > 0) != tt.wantPolled {
				t.Errorf("preflight listed scrape pools %d times, want polled=%t", polled.Load(), tt.wantPolled)
			}
			// With the recipe's Prometheus the PodMonitor goes to its
			// namespace under a per-run name; without, it stays in the test
			// namespace.
			wantNS, wantName := cp.ns, hpaWorkloadName
			if tt.wantWait {
				wantNS, wantName = testPrometheusNamespace, hpaWorkloadName+"-"+s.testRun.token
			}
			if s.monitorNamespace != wantNS || s.monitorName != wantName {
				t.Errorf("PodMonitor at %s/%s, want %s/%s", s.monitorNamespace, s.monitorName, wantNS, wantName)
			}
		})
	}
}

// TestHPAScenarioDeployCreatesScrapeConfig pins that the check itself makes
// the recipe's Prometheus scrape its pods: a PodMonitor in the Prometheus
// namespace that selects the test namespace and the metric-source label on
// the metrics port, carrying the release label.
func TestHPAScenarioDeployCreatesScrapeConfig(t *testing.T) {
	t.Parallel()
	c := k8sfake.NewClientset()
	cp := newFakeHPAControlPlane(c, defaults.PodAutoscalingTestNamespacePrefix+"scrape")
	s := newTestHPAScenario(t, cp, c)
	if err := s.deploy(&validators.Context{Ctx: context.Background(), Clientset: c}); err != nil {
		t.Fatalf("deploy: %v", err)
	}
	pm, err := s.dynClient.Resource(podMonitorGVR).Namespace(testPrometheusNamespace).Get(context.Background(), s.monitorName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("PodMonitor not created in the Prometheus namespace: %v", err)
	}
	if targets, _, _ := unstructured.NestedStringSlice(pm.Object, "spec", "namespaceSelector", "matchNames"); !slices.Equal(targets, []string{cp.ns}) {
		t.Errorf("PodMonitor selects namespaces %v, want [%s]", targets, cp.ns)
	}
	if pm.GetLabels()[labels.GPUTestRun] != s.testRun.token {
		t.Errorf("PodMonitor labels = %v, want %s=%s", pm.GetLabels(), labels.GPUTestRun, s.testRun.token)
	}
	if pm.GetLabels()[prometheusReleaseLabel] != prometheusComponentName {
		t.Errorf("PodMonitor labels = %v, want %s=%s", pm.GetLabels(), prometheusReleaseLabel, prometheusComponentName)
	}
	sel, _, _ := unstructured.NestedStringMap(pm.Object, "spec", "selector", "matchLabels")
	if sel[hpaMetricSourceLabel] != "true" {
		t.Errorf("PodMonitor selector = %v, want %s=true", sel, hpaMetricSourceLabel)
	}
	endpoints, _, _ := unstructured.NestedSlice(pm.Object, "spec", "podMetricsEndpoints")
	if len(endpoints) != 1 || endpoints[0].(map[string]any)["port"] != hpaMetricsPortName {
		t.Errorf("PodMonitor endpoints = %v, want port %s", endpoints, hpaMetricsPortName)
	}
	cm, cmErr := c.CoreV1().ConfigMaps(cp.ns).Get(context.Background(), hpaWorkloadName, metav1.GetOptions{})
	if cmErr != nil {
		t.Errorf("metric ConfigMap not created: %v", cmErr)
	}
	// The push token lives in the test namespace, so the namespace teardown
	// removes it, and reaches the probe only through the Secret.
	secret, err := c.CoreV1().Secrets(cp.ns).Get(context.Background(), hpaPushTokenSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("push token Secret not created in the test namespace: %v", err)
	}
	if got := secret.StringData[hpaPushTokenKey]; got == "" || got != s.pushToken {
		t.Errorf("push token Secret holds %q, want the scenario's token", got)
	}
	if cmErr == nil && strings.Contains(fmt.Sprint(cm.Data), s.pushToken) {
		t.Error("the push token leaked into the metric ConfigMap")
	}
	deploy, err := c.AppsV1().Deployments(cp.ns).Get(context.Background(), hpaWorkloadName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Deployment not created: %v", err)
	}
	var tokenRef *corev1.SecretKeySelector
	tokenHeader := ""
	for _, e := range deploy.Spec.Template.Spec.Containers[0].Env {
		if e.Name == "HPA_METRIC_TOKEN" && e.ValueFrom != nil {
			tokenRef = e.ValueFrom.SecretKeyRef
		}
		if e.Name == "HPA_METRIC_TOKEN_HEADER" {
			tokenHeader = e.Value
		}
		if strings.Contains(e.Value, s.pushToken) {
			t.Errorf("env %s carries the push token in plain text", e.Name)
		}
	}
	// The probe exits at startup without the header name (see
	// TestHPAMetricServerScriptRequiresEnv), and the pusher sends this one.
	if tokenHeader != hpaPushTokenHeader {
		t.Errorf("HPA_METRIC_TOKEN_HEADER = %q, want %q", tokenHeader, hpaPushTokenHeader)
	}
	if tokenRef == nil || tokenRef.Name != hpaPushTokenSecret || tokenRef.Key != hpaPushTokenKey {
		t.Errorf("HPA_METRIC_TOKEN secretKeyRef = %+v, want %s/%s", tokenRef, hpaPushTokenSecret, hpaPushTokenKey)
	}
	if _, err := c.AutoscalingV2().HorizontalPodAutoscalers(cp.ns).Get(context.Background(), hpaWorkloadName, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
		t.Errorf("HPA must not exist before the baseline is established: %v", err)
	}
}

// namespaceCreateFailureCases drives the shared ambiguous-create contract for
// every GPU check that registers its teardown before createGPUTestNamespace
// (#3648): an AMBIGUOUS failure — the apiserver persisted the namespace, then
// the response was lost — must still issue the namespace delete and leave
// nothing behind, while a DEFINITIVE rejection must issue no delete at all.
// Either way the "Delete test namespace" artifact is recorded with the
// matching cleanup status (wantStatus). persists installs the namespace in
// the tracker before the error returns; surfacesLate installs it only after
// cleanup's first lookup has already answered NotFound (the server was still
// applying the Create when the client timed out), which a single Delete
// would miss; deleteErr, when set, makes every namespace Delete fail so the
// case proves the create error still wins over the cleanup error (the
// named-return guard).
var namespaceCreateFailureCases = []struct {
	name         string
	persists     bool
	surfacesLate bool
	createErr    func(name string) error
	deleteErr    error
	wantDeleted  bool
	wantStatus   string
}{
	{
		name:     "ambiguous create that persisted the namespace is cleaned up",
		persists: true,
		createErr: func(string) error {
			return k8serrors.NewTimeoutError("request timed out; object may have been persisted", 1)
		},
		wantDeleted: true,
		wantStatus:  "confirmed absent",
	},
	{
		name:         "ambiguous create that surfaces after the first NotFound is cleaned up",
		surfacesLate: true,
		createErr: func(string) error {
			return k8serrors.NewTimeoutError("request timed out; object may have been persisted", 1)
		},
		wantDeleted: true,
		wantStatus:  "confirmed absent",
	},
	{
		name: "definitively rejected create issues no delete",
		createErr: func(name string) error {
			return k8serrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, name,
				stderrors.New("namespaces is forbidden"))
		},
		wantStatus: "never created",
	},
	{
		name:     "failing delete after an ambiguous create keeps the create error",
		persists: true,
		createErr: func(string) error {
			return k8serrors.NewTimeoutError("request timed out; object may have been persisted", 1)
		},
		deleteErr: k8serrors.NewForbidden(schema.GroupResource{Resource: "namespaces"}, "",
			stderrors.New("namespaces is forbidden")),
		wantDeleted: true,
		wantStatus:  "CLEANUP FAILED",
	},
}

// failNamespaceDelete makes every namespace Delete return deleteErr.
func failNamespaceDelete(c *k8sfake.Clientset, deleteErr error) {
	c.PrependReactor("delete", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, deleteErr
	})
}

// shortenCleanupTimeout bounds the cleanup settle loop for the duration of a
// SEQUENTIAL test (cleanupTimeout is package state). It stays above the poll
// interval so a namespace that surfaces after the first lookup still gets a
// second one before the budget expires.
func shortenCleanupTimeout(t *testing.T) {
	t.Helper()
	old := cleanupTimeout
	cleanupTimeout = 3 * defaults.PodPollInterval
	t.Cleanup(func() { cleanupTimeout = old })
}

// failNamespaceCreate makes the fake apiserver answer the namespace Create
// with createErr. With persists the object is committed before the error
// returns; with surfacesLate it is committed only when cleanup first looks
// the namespace up, and that lookup still answers NotFound — the "server
// still applying the Create" shape a single Delete would miss. The returned
// function reports the name the Create used.
func failNamespaceCreate(c *k8sfake.Clientset, persists, surfacesLate bool, createErr func(name string) error) func() string {
	var pending *corev1.Namespace
	c.PrependReactor("create", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ns := action.(k8stesting.CreateAction).GetObject().(*corev1.Namespace).DeepCopy()
		ns.UID = "uid-ambiguous-create"
		pending = ns
		if persists {
			if err := c.Tracker().Add(ns); err != nil {
				return true, nil, err
			}
		}
		return true, nil, createErr(ns.Name)
	})
	if surfacesLate {
		// Whichever of Get or Delete reaches the namespace first answers
		// NotFound and commits the object behind that answer: a settle loop
		// sees it on its next lookup, a single Delete never does.
		fired := false
		late := func(name string) (handled bool, err error) {
			if fired || pending == nil || name != pending.Name {
				return false, nil // fall through to the tracker
			}
			fired = true
			if err := c.Tracker().Add(pending); err != nil {
				return true, err
			}
			return true, k8serrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, pending.Name)
		}
		c.PrependReactor("get", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
			handled, err := late(action.(k8stesting.GetAction).GetName())
			return handled, nil, err
		})
		c.PrependReactor("delete", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) {
			handled, err := late(action.(k8stesting.DeleteAction).GetName())
			return handled, nil, err
		})
	}
	return func() string {
		if pending == nil {
			return ""
		}
		return pending.Name
	}
}

// namespaceDeleteIssued reports whether the fake recorded a Delete of the
// named namespace.
func namespaceDeleteIssued(actions []k8stesting.Action, name string) bool {
	for _, action := range actions {
		del, ok := action.(k8stesting.DeleteAction)
		if ok && del.GetResource().Resource == "namespaces" && del.GetName() == name {
			return true
		}
	}
	return false
}

// assertNamespaceCreateFailureCleanup checks the outcome shared by every
// check's ambiguous-create case: the create error is the check's result, the
// cleanup artifact was recorded with the expected status (out is the captured
// stdout), the delete was issued exactly when the namespace may exist, a
// namespace that ever existed is gone unless the delete was made to fail,
// and a failed cleanup never replaces the create error.
func assertNamespaceCreateFailureCleanup(t *testing.T, c *k8sfake.Clientset, ns, out string, err error, existed bool, deleteErr error, wantDeleted bool, wantStatus string) {
	t.Helper()
	errorstest.WantReportedCode(t, err, errors.ErrCodeInternal)
	if err == nil || !strings.Contains(err.Error(), "failed to create test namespace") {
		t.Errorf("error = %v, want the namespace create failure as the check's result", err)
	}
	if err != nil && strings.Contains(err.Error(), "CLEANUP FAILED") {
		t.Errorf("error = %v, want the create error to win over the cleanup error", err)
	}
	if !strings.Contains(out, "--- Delete test namespace ---") {
		t.Error("evidence missing the \"Delete test namespace\" artifact")
	}
	if !strings.Contains(out, wantStatus) {
		t.Errorf("cleanup artifact lacks status %q in output:\n%s", wantStatus, out)
	}
	if got := namespaceDeleteIssued(c.Actions(), ns); got != wantDeleted {
		t.Errorf("namespace delete issued = %t, want %t", got, wantDeleted)
	}
	if existed && deleteErr == nil {
		if _, getErr := c.CoreV1().Namespaces().Get(context.Background(), ns, metav1.GetOptions{}); !k8serrors.IsNotFound(getErr) {
			t.Errorf("namespace %s leaked after an ambiguous create (get err = %v)", ns, getErr)
		}
	}
}

// TestHPAScenarioRunWithCleanup_NamespaceCreateFailure pins that the HPA
// check's teardown runs even when createGPUTestNamespace fails, and never
// starts the cycle on that path. Sequential: captureStdout swaps os.Stdout.
func TestHPAScenarioRunWithCleanup_NamespaceCreateFailure(t *testing.T) {
	shortenCleanupTimeout(t)
	for _, tt := range namespaceCreateFailureCases {
		t.Run(tt.name, func(t *testing.T) {
			c := k8sfake.NewClientset()
			failNamespaceCreate(c, tt.persists, tt.surfacesLate, tt.createErr)
			if tt.deleteErr != nil {
				failNamespaceDelete(c, tt.deleteErr)
			}
			run, err := newGPUTestRun()
			if err != nil {
				t.Fatalf("newGPUTestRun: %v", err)
			}
			run.namespace = defaults.PodAutoscalingTestNamespacePrefix + run.token
			s := &hpaScenario{
				clientset: c,
				dynClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
					map[schema.GroupVersionResource]string{podMonitorGVR: "PodMonitorList"}),
				testRun: run,
				timings: map[hpaPhase]time.Duration{},
			}

			out := captureStdout(t, func() {
				err = s.runWithCleanup(&validators.Context{Ctx: context.Background(), Clientset: c})
			})
			assertNamespaceCreateFailureCleanup(t, c, run.namespace, out, err, tt.persists || tt.surfacesLate, tt.deleteErr, tt.wantDeleted, tt.wantStatus)
			if s.phase != "" {
				t.Errorf("phase = %q, want none — the cycle must not start without a namespace", s.phase)
			}
		})
	}
}

// TestPruneStaleHPAPodMonitors pins which leftovers a run removes from the
// Prometheus namespace: a run-labeled PodMonitor whose test namespace is
// gone. One whose namespace still exists belongs to a live run, and one
// without the run label or the check's name is not this check's.
func TestPruneStaleHPAPodMonitors(t *testing.T) {
	t.Parallel()
	const liveNS, goneNS = defaults.PodAutoscalingTestNamespacePrefix + "live", defaults.PodAutoscalingTestNamespacePrefix + "gone"
	monitor := func(name, target string, labeled bool) *unstructured.Unstructured {
		pm := buildHPAPodMonitor(testPrometheusNamespace, name, target, "token-"+name)
		if !labeled {
			pm.SetLabels(map[string]string{prometheusReleaseLabel: prometheusComponentName})
		}
		return pm
	}
	c := k8sfake.NewClientset(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: liveNS}})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{podMonitorGVR: "PodMonitorList"},
		monitor(hpaWorkloadName+"-stale", goneNS, true),
		monitor(hpaWorkloadName+"-live", liveNS, true),
		monitor(hpaWorkloadName+"-unlabeled", goneNS, false),
		monitor("someone-elses", goneNS, true),
	)

	pruneStaleHPAPodMonitors(context.Background(), c, dyn, testPrometheusNamespace)

	list, err := dyn.Resource(podMonitorGVR).Namespace(testPrometheusNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	got := make([]string, 0, len(list.Items))
	for _, pm := range list.Items {
		got = append(got, pm.GetName())
	}
	slices.Sort(got)
	want := []string{hpaWorkloadName + "-live", hpaWorkloadName + "-unlabeled", "someone-elses"}
	if !slices.Equal(got, want) {
		t.Errorf("PodMonitors left = %v, want %v", got, want)
	}
}

// scriptedHold drives holdState against a scripted HPA on a test clock: read n
// (from 1) happens at holdStep*(n-1) after the hold starts, and script decides
// what it returns. Nothing else writes the HPA and nothing reads the wall
// clock, so every case sees the same sequence however the runner is loaded.
type scriptedHold struct {
	mu    sync.Mutex
	start time.Time
	now   time.Time
	reads int
}

// holdStep spaces reads as the HPA poll does; holdOffset keeps every read off
// the window's end, as in production, where the first read after the end
// always lands strictly after it.
const (
	holdStep   = 5 * time.Second
	holdOffset = time.Second
)

type holdRead struct {
	hpa *autoscalingv2.HorizontalPodAutoscaler
	err error
}

func (h *scriptedHold) clock() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.now
}

func (h *scriptedHold) client(ns string, script func(read int) holdRead) *k8sfake.Clientset {
	c := k8sfake.NewClientset(&appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: hpaWorkloadName, Namespace: ns},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To(hpaMinReplicas)},
	})
	c.PrependReactor("get", "horizontalpodautoscalers", func(k8stesting.Action) (bool, runtime.Object, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.reads++
		h.now = h.start.Add(holdOffset + time.Duration(h.reads-1)*holdStep)
		r := script(h.reads)
		if r.err != nil {
			return true, nil, r.err
		}
		r.hpa.Name, r.hpa.Namespace = hpaWorkloadName, ns
		return true, r.hpa, nil
	})
	return c
}

// TestHoldStateToleratesMetricReadGaps pins the negative control's hold with
// a 60s window and 30s grace, read every 5s from 1s in (read 13, at 61s, is
// the first after the window's end). A gap in which the HPA cannot read its
// metric while still at one replica is tolerated if the metric is readable
// again within the grace, measured to the recovering read, even when that
// read comes after the window's end.
func TestHoldStateToleratesMetricReadGaps(t *testing.T) {
	t.Parallel()
	const window, grace = time.Minute, 30 * time.Second
	ok := func() holdRead {
		return holdRead{hpa: hpaWithStatus(corev1.ConditionTrue, "ValidMetricFound", hpaBaselineValue, hpaMinReplicas, hpaMinReplicas)}
	}
	unreadable := func() holdRead {
		return holdRead{hpa: hpaWithStatus(corev1.ConditionFalse, "FailedGetPodsMetric", hpaBaselineValue, hpaMinReplicas, hpaMinReplicas)}
	}
	apiDown := holdRead{err: k8serrors.NewServiceUnavailable("apiserver unavailable")}
	unreadableAt := func(reads ...int) func(int) holdRead {
		return func(read int) holdRead {
			if slices.Contains(reads, read) {
				return unreadable()
			}
			return ok()
		}
	}
	tests := []struct {
		name        string
		script      func(read int) holdRead
		wantErr     string
		wantGaps    int
		wantLongest time.Duration
		wantReads   int
	}{
		{name: "always readable passes at the window end", script: unreadableAt(), wantReads: 13},
		{name: "one brief gap passes", script: unreadableAt(3, 4), wantGaps: 1, wantLongest: 10 * time.Second, wantReads: 13},
		{name: "two separate gaps pass and are counted", script: unreadableAt(3, 6), wantGaps: 2, wantLongest: 5 * time.Second, wantReads: 13},
		{name: "the longest gap is reported when it comes first", script: unreadableAt(3, 4, 5, 9), wantGaps: 2, wantLongest: 15 * time.Second, wantReads: 13},
		{
			name:    "a gap outlasting the grace fails",
			script:  unreadableAt(2, 3, 4, 5, 6, 7, 8, 9, 10),
			wantErr: "not recovered within 30s", wantGaps: 1, wantLongest: 35 * time.Second, wantReads: 9,
		},
		{
			// API reads fail in between, so the gap is seen to end only at
			// the recovering read, 35s after it opened.
			name: "a recovery read past the grace fails",
			script: func(read int) holdRead {
				switch {
				case read == 2:
					return unreadable()
				case read < 9:
					return apiDown
				}
				return ok()
			},
			wantErr: "not recovered within 30s", wantGaps: 1, wantLongest: 35 * time.Second, wantReads: 9,
		},
		{
			// The API stays down after the gap opens, so no read recovers;
			// the grace still bounds the gap.
			name: "API read errors past the grace fail without a recovering read",
			script: func(read int) holdRead {
				if read == 2 {
					return unreadable()
				}
				if read > 2 {
					return apiDown
				}
				return ok()
			},
			wantErr: "not recovered within 30s", wantGaps: 1, wantLongest: 35 * time.Second, wantReads: 9,
		},
		{
			name: "the gap is measured through the recovering read",
			script: func(read int) holdRead {
				switch {
				case read == 2:
					return unreadable()
				case read < 5:
					return apiDown
				}
				return ok()
			},
			wantGaps: 1, wantLongest: 15 * time.Second, wantReads: 13,
		},
		{
			name:     "a gap that recovers on the first read after the window passes",
			script:   unreadableAt(12),
			wantGaps: 1, wantLongest: 5 * time.Second, wantReads: 13,
		},
		{
			name:     "a gap open at the window end passes once it recovers within the grace",
			script:   unreadableAt(12, 13),
			wantGaps: 1, wantLongest: 10 * time.Second, wantReads: 14,
		},
		{
			// An API read error at the window end leaves the gap open; the
			// hold ends only on the accepted read that closes it.
			name: "an API error at the window end keeps the gap open until it recovers",
			script: func(read int) holdRead {
				switch read {
				case 12:
					return unreadable()
				case 13:
					return apiDown
				}
				return ok()
			},
			wantGaps: 1, wantLongest: 10 * time.Second, wantReads: 14,
		},
		{
			name:    "a gap open at the window end that outlasts the grace fails",
			script:  unreadableAt(12, 13, 14, 15, 16, 17, 18, 19, 20),
			wantErr: "not recovered within 30s", wantGaps: 1, wantLongest: 35 * time.Second, wantReads: 19,
		},
		{
			name: "a scale decision is not tolerated",
			script: func(int) holdRead {
				return holdRead{hpa: hpaWithStatus(corev1.ConditionTrue, "ValidMetricFound", hpaBaselineValue, hpaMaxReplicas, hpaMinReplicas)}
			},
			wantErr: "desiredReplicas=2, want 1", wantReads: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			const ns = defaults.PodAutoscalingTestNamespacePrefix + "hold-unit"
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			h := &scriptedHold{start: start, now: start}
			s := &hpaScenario{clientset: h.client(ns, tt.script), testRun: &gpuTestRun{namespace: ns},
				pollInterval: time.Millisecond, clock: h.clock}
			// Bounds a hold that never ends, so a regression fails this case
			// instead of hanging the package.
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			last, gaps, err := s.holdState(ctx, window, grace,
				func(st hpaState) error { return checkHPADecided(st, hpaMinReplicas, hpaBaselineValue) },
				hpaHeldWhileUnreadable)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("holdState() error = %v, want pass", err)
				}
				if _, unreadable := hpaMetricsUnreadable(last.hpa); unreadable {
					t.Error("the hold passed on an unreadable observation")
				}
			} else {
				if err == nil {
					t.Fatalf("holdState() passed, want an error containing %q", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("holdState() error = %v, want it to contain %q", err, tt.wantErr)
				}
				if tt.wantGaps > 0 {
					if _, unreadable := hpaMetricsUnreadable(last.hpa); !unreadable {
						t.Error("a gap failure returned a readable observation, so it would not be reported as an unreadable metric")
					}
				}
			}
			if gaps.count != tt.wantGaps || gaps.longest != tt.wantLongest {
				t.Errorf("gaps = %+v, want count %d longest %s", gaps, tt.wantGaps, tt.wantLongest)
			}
			if h.reads != tt.wantReads {
				t.Errorf("hold made %d reads, want %d", h.reads, tt.wantReads)
			}
		})
	}
}

// TestHPAHeldWhileUnreadable pins what the negative control tolerates: only
// an unreadable metric with the Deployment still at one replica.
func TestHPAHeldWhileUnreadable(t *testing.T) {
	t.Parallel()
	deploy := func(n int32) *appsv1.Deployment {
		return &appsv1.Deployment{Spec: appsv1.DeploymentSpec{Replicas: ptr.To(n)}}
	}
	unreadable := hpaWithStatus(corev1.ConditionFalse, "FailedGetPodsMetric", 1, 1, 1)
	tests := []struct {
		name string
		st   hpaState
		want bool
	}{
		{name: "unreadable at one replica", st: hpaState{hpa: unreadable, deployment: deploy(1)}, want: true},
		{name: "unreadable after scaling", st: hpaState{hpa: unreadable, deployment: deploy(2)}},
		{name: "unreadable with a scale-up decision", st: hpaState{
			hpa: hpaWithStatus(corev1.ConditionFalse, "FailedGetPodsMetric", 1, 2, 1), deployment: deploy(1)}},
		{name: "unreadable without a Deployment", st: hpaState{hpa: unreadable}},
		{name: "readable", st: hpaState{hpa: hpaWithStatus(corev1.ConditionTrue, "ValidMetricFound", 1, 1, 1), deployment: deploy(1)}},
		{name: "inactive for another reason", st: hpaState{hpa: hpaWithStatus(corev1.ConditionFalse, "InvalidSelector", 1, 1, 1), deployment: deploy(1)}},
		{name: "no HPA", st: hpaState{deployment: deploy(1)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hpaHeldWhileUnreadable(tt.st); got != tt.want {
				t.Errorf("hpaHeldWhileUnreadable() = %v, want %v", got, tt.want)
			}
		})
	}
}

// pushTestScenario builds a scenario over a ConfigMap at the baseline value
// and the given pods, pushing through push with short test bounds.
func pushTestScenario(t *testing.T, push hpaMetricPusher, pods ...corev1.Pod) (*hpaScenario, *k8sfake.Clientset) {
	t.Helper()
	const ns = defaults.PodAutoscalingTestNamespacePrefix + "push-unit"
	objs := make([]runtime.Object, 0, 2+len(pods))
	objs = append(objs,
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: hpaWorkloadName, Namespace: ns}},
		buildHPAMetricConfigMap(ns, hpaBaselineValue, 0))
	for i := range pods {
		pods[i].Namespace = ns
		objs = append(objs, &pods[i])
	}
	c := k8sfake.NewClientset(objs...)
	s := newTestHPAScenario(t, newFakeHPAControlPlane(c, ns), c)
	s.pushMetric = push
	s.pushTimeout = 200 * time.Millisecond
	s.pushRequestTimeout = 100 * time.Millisecond
	return s, c
}

func configMapValue(ctx context.Context, t *testing.T, c *k8sfake.Clientset, ns string) string {
	t.Helper()
	cm, err := c.CoreV1().ConfigMaps(ns).Get(ctx, hpaWorkloadName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get ConfigMap: %v", err)
	}
	return cm.Data[hpaMetricValueKey]
}

// TestHPAScenarioSetMetric pins how a metric change reaches the workload: the
// ConfigMap first (so a pod created later starts at the new value), then a
// push to every Ready pod and to no other. Pushing is best-effort: a pod that
// does not take the value is left to the kubelet's resync and recorded, never
// failing the change. A failure on the way to a pod (unreachable, Forbidden)
// stops pushing to the pods after it; the pod's own refusal (4xx, a different
// echo) does not. A transient failure is retried within the bound, a
// definitive one is not, a pod deleted before it accepted is skipped, and a
// canceled context ends the change.
func TestHPAScenarioSetMetric(t *testing.T) {
	t.Parallel()
	pod0, pod1, pod2 := hpaWorkloadName+"-0", hpaWorkloadName+"-1", hpaWorkloadName+"-2"
	pending := readyHPAPod(hpaWorkloadName + "-pending")
	pending.Status = corev1.PodStatus{Phase: corev1.PodPending}
	forbidden := k8serrors.NewForbidden(schema.GroupResource{Resource: "pods/proxy"}, pod0, stderrors.New("denied"))
	unreachable := k8serrors.NewServiceUnavailable("error trying to reach service: dial tcp: i/o timeout")
	probeAnswer := func(code int) error {
		return k8serrors.NewGenericServerResponse(code, "POST", schema.GroupResource{Resource: "pods"}, pod0, "refused", 0, true)
	}
	refuseOnly := func(target string, err error) func(string, int) error {
		return func(pod string, _ int) error {
			if pod == target {
				return err
			}
			return nil
		}
	}
	ready := func(names ...string) []corev1.Pod {
		pods := make([]corev1.Pod, 0, len(names))
		for _, n := range names {
			pods = append(pods, readyHPAPod(n))
		}
		return pods
	}

	type attemptBound struct{ min, max int }
	tests := []struct {
		name string
		pods []corev1.Pod
		// refuse answers a push to pod on its attempt (from 1); nil accepts.
		refuse         func(pod string, attempt int) error
		deleteOnTry    bool          // delete the refused pod at its first attempt
		terminateOnTry bool          // mark the refused pod terminating at its first attempt
		cancel         bool          // cancel the context at the first push
		cancelOnList   bool          // cancel the context during the pod List
		expired        bool          // run with the check budget already past its deadline
		blockFirstPush bool          // the first push blocks until its request context ends
		blockList      bool          // the pod List blocks until its request context ends
		blockLookup    bool          // re-reading a pod that did not accept blocks until its request context ends
		budget         time.Duration // a check budget (parent deadline) for the change, when set
		pushTimeout    time.Duration // overrides the per-pod push bound, when set
		wantPushed     []string
		wantFallback   []string
		wantAttempts   map[string]attemptBound
		wantCode       errors.ErrorCode
		listErr        bool // fail the pod List the push targets come from
		wantSkipped    []string
		// wantDelivery is the delivery's rendering: exact, or a prefix when
		// it ends in ": " (the rest is an error message); wantContains lists
		// fragments it must also contain.
		wantDelivery string
		wantContains []string
	}{
		{
			name:         "every Ready pod, and only Ready pods, gets the value",
			pods:         append(ready(pod0, pod1), pending),
			wantPushed:   []string{pod0 + "=100", pod1 + "=100"},
			wantDelivery: "pushed to " + pod0 + "," + pod1 + " through the pod proxy",
		},
		{
			name:         "an unreachable pod falls back after bounded retries and stops the change's pushes",
			pods:         ready(pod0, pod1, pod2),
			refuse:       refuseOnly(pod1, unreachable),
			wantPushed:   []string{pod0 + "=100"},
			wantFallback: []string{pod1, pod2},
			wantAttempts: map[string]attemptBound{pod1: {2, 200}, pod2: {0, 0}},
			wantDelivery: "pushed to " + pod0 + " through the pod proxy; fell back to kubelet ConfigMap resync for " + pod1 + "," + pod2 + " (" + pod1 + ": ",
		},
		{
			name: "a transient failure is retried",
			pods: ready(pod0),
			refuse: func(_ string, attempt int) error {
				if attempt < 3 {
					return unreachable
				}
				return nil
			},
			wantPushed:   []string{pod0 + "=100"},
			wantAttempts: map[string]attemptBound{pod0: {3, 3}},
			wantDelivery: "pushed to " + pod0 + " through the pod proxy",
		},
		{
			name:         "Forbidden is not retried and stops the change's pushes",
			pods:         ready(pod0, pod1),
			refuse:       refuseOnly(pod0, forbidden),
			wantFallback: []string{pod0, pod1},
			wantAttempts: map[string]attemptBound{pod0: {1, 1}, pod1: {0, 0}},
			wantDelivery: "fell back to kubelet ConfigMap resync for " + pod0 + "," + pod1 + " (" + pod0 + ": ",
		},
		{
			name:         "the probe's 400 is not retried and the next pod is still pushed",
			pods:         ready(pod0, pod1),
			refuse:       refuseOnly(pod0, probeAnswer(http.StatusBadRequest)),
			wantPushed:   []string{pod1 + "=100"},
			wantFallback: []string{pod0},
			wantAttempts: map[string]attemptBound{pod0: {1, 1}},
			wantDelivery: "pushed to " + pod1 + " through the pod proxy; fell back to kubelet ConfigMap resync for " + pod0 + " (" + pod0 + ": ",
		},
		{
			name:         "the probe's 411 is not retried and the next pod is still pushed",
			pods:         ready(pod0, pod1),
			refuse:       refuseOnly(pod0, probeAnswer(http.StatusLengthRequired)),
			wantPushed:   []string{pod1 + "=100"},
			wantFallback: []string{pod0},
			wantAttempts: map[string]attemptBound{pod0: {1, 1}},
			wantDelivery: "pushed to " + pod1 + " through the pod proxy; fell back to kubelet ConfigMap resync for " + pod0 + " (" + pod0 + ": ",
		},
		{
			name:         "the probe's 413 is not retried and the next pod is still pushed",
			pods:         ready(pod0, pod1),
			refuse:       refuseOnly(pod0, probeAnswer(http.StatusRequestEntityTooLarge)),
			wantPushed:   []string{pod1 + "=100"},
			wantFallback: []string{pod0},
			wantAttempts: map[string]attemptBound{pod0: {1, 1}},
			wantDelivery: "pushed to " + pod1 + " through the pod proxy; fell back to kubelet ConfigMap resync for " + pod0 + " (" + pod0 + ": ",
		},
		{
			name:         "a pod echoing a different value is not retried and the next pod is still pushed",
			pods:         ready(pod0, pod1),
			refuse:       refuseOnly(pod0, errors.New(errors.ErrCodeInternal, "pod answered \"1.0\" to the metric push, want 100")),
			wantPushed:   []string{pod1 + "=100"},
			wantFallback: []string{pod0},
			wantAttempts: map[string]attemptBound{pod0: {1, 1}},
			wantDelivery: "pushed to " + pod1 + " through the pod proxy; fell back to kubelet ConfigMap resync for " + pod0 + " (" + pod0 + ": ",
		},
		{
			name:         "a pod deleted before it accepted is skipped",
			pods:         ready(pod0),
			refuse:       func(string, int) error { return unreachable },
			deleteOnTry:  true,
			wantSkipped:  []string{pod0},
			wantDelivery: "skipped " + pod0 + " (gone or terminating before accepting)",
		},
		{
			name:           "a pod terminating before it accepted is skipped",
			pods:           ready(pod0),
			refuse:         func(string, int) error { return unreachable },
			terminateOnTry: true,
			wantSkipped:    []string{pod0},
			wantDelivery:   "skipped " + pod0 + " (gone or terminating before accepting)",
		},
		{
			name:         "no Ready pod leaves the change to the resync",
			pods:         []corev1.Pod{pending},
			wantDelivery: "no Ready pod to push to; ConfigMap resync only",
		},
		{
			name:         "a failed pod List leaves the change to the resync and says why",
			pods:         ready(pod0),
			listErr:      true,
			wantDelivery: "ConfigMap resync only (listing the pods failed: ",
		},
		{
			name:         "a context canceled during the pod List ends the change as canceled",
			pods:         ready(pod0),
			cancelOnList: true,
			wantCode:     errors.ErrCodeCanceled,
		},
		{
			name:     "a context canceled during the pushes ends the change as canceled",
			pods:     ready(pod0, pod1),
			refuse:   func(string, int) error { return unreachable },
			cancel:   true,
			wantCode: errors.ErrCodeCanceled,
		},
		{
			name:     "a context canceled between pushes ends the change as canceled",
			pods:     ready(pod0, pod1),
			cancel:   true,
			wantCode: errors.ErrCodeCanceled,
		},
		{
			name:        "a check budget that expires while a push is retrying ends the change as a timeout",
			pods:        ready(pod0),
			refuse:      func(string, int) error { return unreachable },
			budget:      150 * time.Millisecond,
			pushTimeout: 5 * time.Second,
			wantCode:    errors.ErrCodeTimeout,
		},
		{
			name:         "a pod re-read that hangs past its request timeout falls back to the resync",
			pods:         ready(pod0),
			refuse:       func(string, int) error { return unreachable },
			blockLookup:  true,
			budget:       3 * time.Second,
			wantFallback: []string{pod0},
			wantDelivery: "fell back to kubelet ConfigMap resync for " + pod0 + " (" + pod0 + ": ",
		},
		{
			name:     "an expired check budget at the pod List ends the change as a timeout",
			pods:     ready(pod0),
			listErr:  true,
			expired:  true,
			wantCode: errors.ErrCodeTimeout,
		},
		{
			name:     "an expired check budget before the pushes ends the change as a timeout",
			pods:     ready(pod0),
			expired:  true,
			wantCode: errors.ErrCodeTimeout,
		},
		{
			name:           "a push that hangs past its request timeout is retried",
			pods:           ready(pod0),
			blockFirstPush: true,
			wantPushed:     []string{pod0 + "=100"},
			wantAttempts:   map[string]attemptBound{pod0: {2, 2}},
			wantDelivery:   "pushed to " + pod0 + " through the pod proxy",
		},
		{
			name:         "a pod List that hangs past its request timeout falls back to the resync",
			pods:         ready(pod0),
			blockList:    true,
			wantDelivery: "ConfigMap resync only (listing the pods failed: ",
			wantContains: []string{"deadline exceeded"},
		},
		{
			name: "every refusing pod's reason is recorded",
			pods: ready(pod0, pod1, pod2),
			refuse: func(pod string, _ int) error {
				if pod == pod2 {
					return nil
				}
				return probeAnswer(http.StatusBadRequest)
			},
			wantPushed:   []string{pod2 + "=100"},
			wantFallback: []string{pod0, pod1},
			wantDelivery: "pushed to " + pod2 + " through the pod proxy; fell back to kubelet ConfigMap resync for " + pod0 + "," + pod1 + " (" + pod0 + ": ",
			wantContains: []string{"; " + pod1 + ": "},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			switch {
			case tt.expired:
				ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
			case tt.blockList:
				// Bounds the case if the List's own timeout is lost.
				ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
			case tt.budget > 0:
				ctx, cancel = context.WithTimeout(context.Background(), tt.budget)
				defer cancel()
			}
			var mu sync.Mutex
			var pushed []string
			attempts := map[string]int{}
			var s *hpaScenario
			var c *k8sfake.Clientset
			push := func(pushCtx context.Context, ns, pod, token string, value, generation int) error {
				if token != s.pushToken {
					t.Errorf("push to %s carried token %q, want the scenario's", pod, token)
				}
				// The ConfigMap must already hold the value at the push's
				// generation, so a pod created while the push runs starts at it.
				if got, want := configMapValue(context.WithoutCancel(pushCtx), t, c, ns), hpaMetricUpdate(value, generation); got != want {
					t.Errorf("push to %s ran with the ConfigMap at %q, want %q", pod, got, want)
				}
				mu.Lock()
				attempts[pod]++
				attempt := attempts[pod]
				mu.Unlock()
				if tt.cancel {
					cancel()
				}
				if tt.blockFirstPush && attempt == 1 {
					<-pushCtx.Done()
					return pushCtx.Err()
				}
				if tt.refuse != nil {
					if err := tt.refuse(pod, attempt); err != nil {
						if tt.deleteOnTry && attempt == 1 {
							if delErr := c.CoreV1().Pods(ns).Delete(context.WithoutCancel(pushCtx), pod, metav1.DeleteOptions{}); delErr != nil {
								t.Errorf("delete pod %s: %v", pod, delErr)
							}
						}
						if tt.terminateOnTry && attempt == 1 {
							bg := context.WithoutCancel(pushCtx)
							p, getErr := c.CoreV1().Pods(ns).Get(bg, pod, metav1.GetOptions{})
							if getErr != nil {
								t.Errorf("get pod %s: %v", pod, getErr)
							} else {
								p.DeletionTimestamp = ptr.To(metav1.Now())
								if _, updErr := c.CoreV1().Pods(ns).Update(bg, p, metav1.UpdateOptions{}); updErr != nil {
									t.Errorf("mark pod %s terminating: %v", pod, updErr)
								}
							}
						}
						return err
					}
				}
				mu.Lock()
				pushed = append(pushed, fmt.Sprintf("%s=%d", pod, value))
				mu.Unlock()
				return nil
			}
			s, c = pushTestScenario(t, push, tt.pods...)
			if tt.listErr {
				c.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewServiceUnavailable("etcd leader changed")
				})
			}
			if tt.cancelOnList {
				c.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					cancel()
					return true, nil, context.Canceled
				})
			}
			if tt.blockFirstPush {
				s.pushTimeout = time.Second
			}
			if tt.blockList {
				s.listPushTargets = func(listCtx context.Context) ([]string, error) {
					<-listCtx.Done()
					return nil, listCtx.Err()
				}
			}
			if tt.pushTimeout > 0 {
				s.pushTimeout = tt.pushTimeout
			}
			if tt.blockLookup {
				s.getPushTarget = func(getCtx context.Context, _ string) (*corev1.Pod, error) {
					<-getCtx.Done()
					return nil, getCtx.Err()
				}
			}

			d, err := s.setMetric(ctx, hpaScaleUpValue)
			if got, want := configMapValue(context.WithoutCancel(ctx), t, c, s.testRun.namespace), hpaMetricUpdate(hpaScaleUpValue, 1); got != want {
				t.Errorf("ConfigMap value = %q, want %q", got, want)
			}
			if tt.wantCode != "" {
				if err == nil {
					t.Fatal("setMetric passed, want an error")
				}
				errorstest.WantReportedCode(t, err, tt.wantCode)
				return
			}
			if err != nil {
				t.Fatalf("setMetric: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(pushed, tt.wantPushed) {
				t.Errorf("accepted pushes = %v, want %v", pushed, tt.wantPushed)
			}
			prefix := strings.HasSuffix(tt.wantDelivery, ": ")
			mismatch := (prefix && !strings.HasPrefix(d.String(), tt.wantDelivery)) ||
				(!prefix && tt.wantDelivery != "" && d.String() != tt.wantDelivery)
			if mismatch {
				t.Errorf("delivery = %q, want %q (prefix: %t)", d, tt.wantDelivery, prefix)
			}
			for _, frag := range tt.wantContains {
				if !strings.Contains(d.String(), frag) {
					t.Errorf("delivery %q lacks %q", d, frag)
				}
			}
			if !slices.Equal(d.skipped, tt.wantSkipped) {
				t.Errorf("skipped = %v, want %v", d.skipped, tt.wantSkipped)
			}
			if !slices.Equal(d.fallback, tt.wantFallback) {
				t.Errorf("fallback = %v, want %v (delivery: %s)", d.fallback, tt.wantFallback, d)
			}
			if len(tt.wantFallback) > 0 && !strings.Contains(d.String(), "fell back to kubelet ConfigMap resync for "+strings.Join(tt.wantFallback, ",")) {
				t.Errorf("delivery %q does not record the fallback", d)
			}
			for pod, b := range tt.wantAttempts {
				if n := attempts[pod]; n < b.min || n > b.max {
					t.Errorf("pod %s: %d push attempts, want %d..%d", pod, n, b.min, b.max)
				}
			}
		})
	}
}

// TestProxyHPAMetricPusher pins the pod proxy request (POST to the metrics
// port's /value through pods/proxy, the value as the body) and that only the
// pod's echo of exactly that value at that generation confirms the push. The
// push token travels in hpaPushTokenHeader, separate from the client's own
// Authorization, which the API server strips. The probe's own 4xx answers
// (401 and 409 included) and a different echo classify as the pod's refusal;
// a 503 (what the API server answers when it cannot reach the pod) does not.
func TestProxyHPAMetricPusher(t *testing.T) {
	t.Parallel()
	const ns, pod = "hpa-ns", "hpa-workload-0"
	tests := []struct {
		name        string
		status      int
		body        string
		wantCode    errors.ErrorCode
		wantRefused bool
	}{
		{name: "echoed value and generation confirm", status: http.StatusOK, body: "100.0 3\n"},
		{name: "different echoed value fails", status: http.StatusOK, body: "1.0 3\n", wantCode: errors.ErrCodeInternal, wantRefused: true},
		{name: "different echoed generation fails", status: http.StatusOK, body: "100.0 2\n", wantCode: errors.ErrCodeInternal, wantRefused: true},
		{name: "echo without generation fails", status: http.StatusOK, body: "100.0\n", wantCode: errors.ErrCodeInternal, wantRefused: true},
		{name: "probe 401 fails", status: http.StatusUnauthorized, body: "unauthorized\n", wantCode: errors.ErrCodeUnavailable, wantRefused: true},
		{name: "probe 409 fails", status: http.StatusConflict, body: "stale generation\n", wantCode: errors.ErrCodeUnavailable, wantRefused: true},
		{name: "non-numeric echo fails", status: http.StatusOK, body: "ok\n", wantCode: errors.ErrCodeInternal, wantRefused: true},
		{name: "probe 400 fails", status: http.StatusBadRequest, body: "could not convert\n", wantCode: errors.ErrCodeUnavailable, wantRefused: true},
		{name: "probe 411 fails", status: http.StatusLengthRequired, body: "Content-Length required\n", wantCode: errors.ErrCodeUnavailable, wantRefused: true},
		{name: "probe 413 fails", status: http.StatusRequestEntityTooLarge, body: "body too large\n", wantCode: errors.ErrCodeUnavailable, wantRefused: true},
		{name: "unreachable pod fails", status: http.StatusServiceUnavailable, body: "error trying to reach service\n", wantCode: errors.ErrCodeUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy/%s", ns, pod, hpaMetricsPort, hpaMetricPushPath)
				if r.Method != http.MethodPost || r.URL.Path != wantPath {
					t.Errorf("request %s %s, want POST %s", r.Method, r.URL.Path, wantPath)
				}
				if b, _ := io.ReadAll(r.Body); string(b) != "100 3\n" {
					t.Errorf("body %q, want %q", b, "100 3\n")
				}
				if got := r.Header.Get(hpaPushTokenHeader); got != "push-token" {
					t.Errorf("%s = %q, want the push token", hpaPushTokenHeader, got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer cluster-credential" {
					t.Errorf("Authorization = %q, want the client's own credential, untouched", got)
				}
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			}))
			defer srv.Close()
			cs, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, BearerToken: "cluster-credential"})
			if err != nil {
				t.Fatalf("NewForConfig: %v", err)
			}
			err = newProxyHPAMetricPusher(cs.CoreV1().RESTClient())(context.Background(), ns, pod, "push-token", hpaScaleUpValue, 3)
			if tt.wantCode == "" {
				if err != nil {
					t.Fatalf("push: %v", err)
				}
				return
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if got := hpaPushRefusedByPod(err); got != tt.wantRefused {
				t.Errorf("hpaPushRefusedByPod(%v) = %t, want %t", err, got, tt.wantRefused)
			}
		})
	}
}

// hpaProbeHarness loads hpaMetricServerScript without starting its server and
// drives its handler through the steps in HPA_TEST_STEPS (JSON), with no
// socket: each request is a handler instance over in-memory streams. A "race"
// step serves a GET whose first file read is hooked: right after it, the file
// takes the step's body (a kubelet projection) and a concurrent /healthz
// runs, given up to half a second before the GET decides. It exits non-zero
// on the first step whose status or body differs.
const hpaProbeHarness = `
import email.message, io, json, os, sys, threading
g = {"__name__": "hpa_probe_harness"}
exec(compile(os.environ["HPA_METRIC_SERVER"], "hpa-metric-server", "exec"), g)
Handler = g["Handler"]

def call(method, path, body, length, token):
    h = Handler.__new__(Handler)
    h.command, h.path, h.request_version = method, path, "HTTP/1.1"
    h.requestline = "%s %s HTTP/1.1" % (method, path)
    h.client_address = ("harness", 0)
    h.close_connection = True
    h.headers = email.message.Message()
    data = body.encode() if body is not None else b""
    if length is not None:
        h.headers["Content-Length"] = str(length)
    if token is not None:
        h.headers[os.environ["HPA_METRIC_TOKEN_HEADER"]] = token
    h.rfile, h.wfile = io.BytesIO(data), io.BytesIO()
    getattr(h, "do_" + method)()
    head, _, payload = h.wfile.getvalue().partition(b"\r\n\r\n")
    return int(head.split(b" ", 2)[1]), payload.decode()

def race(path, projection):
    original, state = g["read_file"], {"hooked": False}
    def hooked():
        result = original()
        if not state["hooked"]:
            state["hooked"] = True
            with open(os.environ["HPA_METRIC_FILE"], "w") as f:
                f.write(projection)
            state["thread"] = threading.Thread(target=call, args=("GET", "/healthz", None, None, None))
            state["thread"].start()
            state["thread"].join(0.5)
        return result
    g["read_file"] = hooked
    try:
        return call("GET", path, None, None, None)
    finally:
        g["read_file"] = original
        state["thread"].join(5)

for i, step in enumerate(json.loads(os.environ["HPA_TEST_STEPS"])):
    if step["op"] == "race":
        status, payload = race(step["path"], step["body"])
        if status != step["status"] or step.get("want", "") not in payload:
            print("step %d %s: got %d %r, want %d containing %r" % (i, json.dumps(step), status, payload, step["status"], step.get("want", "")))
            sys.exit(1)
        continue
    if step["op"] == "file":
        with open(os.environ["HPA_METRIC_FILE"], "w") as f:
            f.write(step["body"])
        continue
    if step["op"] == "rm":
        os.remove(os.environ["HPA_METRIC_FILE"])
        continue
    body = step.get("body")
    length = step.get("length", len(body) if body is not None else None)
    status, payload = call(step["op"], step["path"], body, length, step.get("token"))
    if status != step["status"] or step.get("want", "") not in payload:
        print("step %d %s: got %d %r, want %d containing %r" % (i, json.dumps(step), status, payload, step["status"], step.get("want", "")))
        sys.exit(1)
print("ok")
`

// TestHPAMetricServerScript runs the probe's metric server script under
// python3 (skipped when absent). The gauge follows the mounted file; the newer
// generation wins between the file and a push, so a delayed projection of an
// older ConfigMap version cannot undo a newer push, a stale push is refused
// with 409, and a pod that missed a push still converges on the ConfigMap. A
// scrape decides against the file it read and the pushed value in one
// critical section, so a projection and a concurrent read landing between
// its read and its decision cannot make it serve the older value.
// Writes need the token (401 without it or with a wrong one) while reads stay
// open, and malformed pushes get 400, 411 or 413.
func TestHPAMetricServerScript(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	const token = "probe-push-token"
	type step struct {
		Op     string  `json:"op"`
		Path   string  `json:"path,omitempty"`
		Body   *string `json:"body,omitempty"`
		Length *int    `json:"length,omitempty"`
		Token  *string `json:"token,omitempty"`
		Status int     `json:"status,omitempty"`
		Want   string  `json:"want,omitempty"`
	}
	str := func(v string) *string { return &v }
	gauge := func(v string) string { return hpaMetricSeries + " " + v + "\n" }
	file := func(v string) step { return step{Op: "file", Body: str(v + "\n")} }
	get := func(path string, status int, want string) step {
		return step{Op: "GET", Path: path, Status: status, Want: want}
	}
	post := func(body string, status int, want string) step {
		return step{Op: "POST", Path: "/" + hpaMetricPushPath, Body: str(body), Token: str(token), Status: status, Want: want}
	}
	tests := []struct {
		name  string
		steps []step
	}{
		{name: "serves the mounted file", steps: []step{
			file("1 0"), get("/metrics", 200, gauge("1.0")), get("/healthz", 200, "ok"),
			file("7 1"), get("/metrics", 200, gauge("7.0")),
		}},
		{name: "a newer push overrides the file", steps: []step{
			file("1 0"), post("100 1", 200, "100.0 1"), get("/metrics", 200, gauge("100.0")), get("/metrics", 200, gauge("100.0")),
		}},
		{name: "a delayed older projection does not undo a newer push", steps: []step{
			file("1 0"), post("100 1", 200, "100.0 1"), post("2 2", 200, "2.0 2"),
			file("100 1"), get("/metrics", 200, gauge("2.0")),
			file("2 2"), get("/metrics", 200, gauge("2.0")),
		}},
		{name: "a projection racing a scrape cannot make it serve the older value", steps: []step{
			file("1 0"), post("100 1", 200, "100.0 1"), post("2 2", 200, "2.0 2"), file("100 1"),
			{Op: "race", Path: "/metrics", Body: str("2 2\n"), Status: 200, Want: gauge("2.0")},
			get("/metrics", 200, gauge("2.0")),
		}},
		{name: "a push at the held generation is accepted", steps: []step{
			file("2 2"), post("2 2", 200, "2.0 2"), get("/metrics", 200, gauge("2.0")),
			post("5 3", 200, "5.0 3"), post("6 3", 200, "6.0 3"), get("/metrics", 200, gauge("6.0")),
		}},
		{name: "an unreadable value file answers 503 to reads and pushes", steps: []step{
			file("1 0"), {Op: "rm"},
			get("/metrics", 503, "No such file"), get("/healthz", 503, "No such file"),
			post("5 1", 503, "No such file"),
			file("1 0"), get("/metrics", 200, gauge("1.0")),
		}},
		{name: "a stale push is refused and ignored", steps: []step{
			file("1 0"), post("2 2", 200, "2.0 2"), post("100 1", 409, "stale generation 1"), get("/metrics", 200, gauge("2.0")),
			file("2 2"), post("100 1", 409, "stale generation 1"), get("/metrics", 200, gauge("2.0")),
		}},
		{name: "a missed push converges on the resynced file", steps: []step{
			file("1 0"), post("100 1", 200, "100.0 1"), file("100 1"), get("/metrics", 200, gauge("100.0")),
			file("2 2"), get("/metrics", 200, gauge("2.0")),
		}},
		{name: "writes need the token and reads do not", steps: []step{
			file("1 0"),
			{Op: "POST", Path: "/" + hpaMetricPushPath, Body: str("100 1"), Status: 401, Want: "unauthorized"},
			{Op: "POST", Path: "/" + hpaMetricPushPath, Body: str("100 1"), Token: str(token + "x"), Status: 401, Want: "unauthorized"},
			{Op: "POST", Path: "/" + hpaMetricPushPath, Body: str("100 1"), Token: str(""), Status: 401, Want: "unauthorized"},
			get("/metrics", 200, gauge("1.0")),
			post("100 1", 200, "100.0 1"), get("/metrics", 200, gauge("100.0")),
		}},
		{name: "malformed pushes are refused and change nothing", steps: []step{
			file("1 0"),
			post("nan 1", 400, "not finite"), post("abc 1", 400, "could not convert"),
			post("5", 400, "want '<value> <generation>'"), post("5 -1", 400, "negative"),
			post(strings.Repeat("1", 65), 413, "too large"),
			{Op: "POST", Path: "/" + hpaMetricPushPath, Body: str("5 1"), Length: ptr.To(-1), Token: str(token), Status: 413, Want: "too large"},
			{Op: "POST", Path: "/" + hpaMetricPushPath, Token: str(token), Status: 411, Want: "Content-Length"},
			{Op: "POST", Path: "/other", Body: str("5 1"), Token: str(token), Status: 404, Want: "not found"},
			get("/metrics", 200, gauge("1.0")),
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			steps, err := json.Marshal(tt.steps)
			if err != nil {
				t.Fatalf("marshal steps: %v", err)
			}
			dir := t.TempDir()
			harness := dir + "/harness.py"
			if writeErr := os.WriteFile(harness, []byte(hpaProbeHarness), 0o600); writeErr != nil {
				t.Fatalf("write harness: %v", writeErr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-I", harness)
			cmd.Env = append(os.Environ(),
				"HPA_METRIC_SERVER="+hpaMetricServerScript,
				"HPA_METRIC_FILE="+dir+"/value",
				"HPA_METRIC_SERIES="+hpaMetricSeries,
				"HPA_METRIC_PORT="+strconv.Itoa(hpaMetricsPort),
				"HPA_METRIC_TOKEN="+token,
				"HPA_METRIC_TOKEN_HEADER="+hpaPushTokenHeader,
				"HPA_TEST_STEPS="+string(steps))
			out, err := cmd.CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != "ok" {
				t.Fatalf("probe script harness failed (%v):\n%s", err, out)
			}
		})
	}
}

// TestHPAMetricServerScriptRequiresEnv pins that the probe fails at startup,
// naming the variable, when the Deployment does not set one it needs, rather
// than serving with a default: a missing token header name would otherwise
// leave every push unauthenticated or unmatched.
func TestHPAMetricServerScriptRequiresEnv(t *testing.T) {
	t.Parallel()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	full := map[string]string{
		"HPA_METRIC_FILE":         "/nonexistent/value",
		"HPA_METRIC_SERIES":       hpaMetricSeries,
		"HPA_METRIC_PORT":         strconv.Itoa(hpaMetricsPort),
		"HPA_METRIC_TOKEN":        "token",
		"HPA_METRIC_TOKEN_HEADER": hpaPushTokenHeader,
	}
	for _, missing := range []string{"HPA_METRIC_TOKEN_HEADER", "HPA_METRIC_TOKEN"} {
		t.Run(missing, func(t *testing.T) {
			t.Parallel()
			env := []string{"PATH=" + os.Getenv("PATH")}
			for k, v := range full {
				if k != missing {
					env = append(env, k+"="+v)
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, python, "-I", "-c", hpaMetricServerScript)
			cmd.Env = env
			out, runErr := cmd.CombinedOutput()
			if runErr == nil || ctx.Err() != nil || !strings.Contains(string(out), "KeyError: '"+missing+"'") {
				t.Fatalf("script without %s: err=%v ctxErr=%v, want a startup KeyError naming it; output:\n%s", missing, runErr, ctx.Err(), out)
			}
		})
	}
}

// TestHPAMetricDeliveryString pins the delivery artifact's text for each way
// a change reaches the pods, alone and combined, so the evidence names every
// pod's path: pushed, left to the resync with the reason, or skipped.
func TestHPAMetricDeliveryString(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		d    hpaMetricDelivery
		want string
	}{
		{name: "pushed", d: hpaMetricDelivery{pushed: []string{"a", "b"}},
			want: "pushed to a,b through the pod proxy"},
		{name: "fell back", d: hpaMetricDelivery{fallback: []string{"a"}, reason: "a: unreachable"},
			want: "fell back to kubelet ConfigMap resync for a (a: unreachable)"},
		{name: "skipped", d: hpaMetricDelivery{skipped: []string{"a"}},
			want: "skipped a (gone or terminating before accepting)"},
		{name: "all three", d: hpaMetricDelivery{pushed: []string{"a"}, fallback: []string{"b"}, skipped: []string{"c"}, reason: "b: 401"},
			want: "pushed to a through the pod proxy; fell back to kubelet ConfigMap resync for b (b: 401); skipped c (gone or terminating before accepting)"},
		{name: "pod List failed", d: hpaMetricDelivery{reason: "listing the pods failed: timeout"},
			want: "ConfigMap resync only (listing the pods failed: timeout)"},
		{name: "no Ready pod", d: hpaMetricDelivery{},
			want: "no Ready pod to push to; ConfigMap resync only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.d.String(); got != tt.want {
				t.Errorf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestHPAScenarioDeliverMetricArtifact pins the recorded "HPA metric
// delivery" artifact: the phase, the value with its generation, the
// ConfigMap written first, and the delivery. Not parallel: it captures
// stdout, where the evidence is written.
func TestHPAScenarioDeliverMetricArtifact(t *testing.T) {
	push := func(context.Context, string, string, string, int, int) error { return nil }
	s, c := pushTestScenario(t, push, readyHPAPod(hpaWorkloadName+"-0"))
	s.phase = hpaPhaseScaleUp
	var err error
	out := captureStdout(t, func() {
		err = s.deliverMetric(&validators.Context{Ctx: context.Background(), Clientset: c}, hpaScaleUpValue)
	})
	if err != nil {
		t.Fatalf("deliverMetric: %v", err)
	}
	for _, want := range []string{
		"HPA metric delivery: scale-up",
		fmt.Sprintf("Value:     100, generation 1 (ConfigMap %s/%s updated first)", s.testRun.namespace, hpaWorkloadName),
		"Delivery:  pushed to " + hpaWorkloadName + "-0 through the pod proxy",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("artifact lacks %q:\n%s", want, out)
		}
	}
	if got := s.deliveries[hpaPhaseScaleUp].String(); got != "pushed to "+hpaWorkloadName+"-0 through the pod proxy" {
		t.Errorf("recorded delivery = %q", got)
	}
}

// TestHPAScenarioDeliverMetricFailures pins that a change that fails, at the
// ConfigMap update or by the context ending during the pod List, returns its
// error and records neither a delivery nor an artifact, so the evidence never
// claims a delivery for a change that did not happen. Not parallel: it
// captures stdout, where the evidence is written.
func TestHPAScenarioDeliverMetricFailures(t *testing.T) {
	tests := []struct {
		name     string
		inject   func(c *k8sfake.Clientset, cancel context.CancelFunc)
		wantCode errors.ErrorCode
	}{
		{
			name: "the ConfigMap update fails",
			inject: func(c *k8sfake.Clientset, _ context.CancelFunc) {
				c.PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, k8serrors.NewServiceUnavailable("etcd leader changed")
				})
			},
			wantCode: errors.ErrCodeInternal,
		},
		{
			name: "the context is canceled during the pod List",
			inject: func(c *k8sfake.Clientset, cancel context.CancelFunc) {
				c.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
					cancel()
					return true, nil, context.Canceled
				})
			},
			wantCode: errors.ErrCodeCanceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pushed := 0
			push := func(context.Context, string, string, string, int, int) error {
				pushed++
				return nil
			}
			s, c := pushTestScenario(t, push, readyHPAPod(hpaWorkloadName+"-0"))
			s.phase = hpaPhaseScaleUp
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			tt.inject(c, cancel)
			var err error
			out := captureStdout(t, func() {
				err = s.deliverMetric(&validators.Context{Ctx: ctx, Clientset: c}, hpaScaleUpValue)
			})
			if err == nil {
				t.Fatal("deliverMetric passed, want an error")
			}
			errorstest.WantReportedCode(t, err, tt.wantCode)
			if d, ok := s.deliveries[hpaPhaseScaleUp]; ok {
				t.Errorf("a delivery was recorded for a failed change: %s", d)
			}
			if strings.Contains(out, "HPA metric delivery") {
				t.Errorf("an artifact was recorded for a failed change:\n%s", out)
			}
			if pushed != 0 {
				t.Errorf("%d pushes for a failed change, want 0", pushed)
			}
		})
	}
}
