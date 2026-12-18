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

package k8s

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/measurement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestWorkloadImagesMatchStatusByCategoryAndName(t *testing.T) {
	t.Setenv("NODE_NAME", testNodeName)
	sha := "sha256:" + strings.Repeat("a", 64)
	requested := "registry.invalid/team/worker:one@" + sha
	rawRuntimeID := "docker-pullable://registry.invalid/team/worker@" + sha
	restartAlways := corev1.ContainerRestartPolicyAlways
	pods := []corev1.Pod{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pod-a", Namespace: "workers", UID: "pod-uid-a"},
			Spec: corev1.PodSpec{
				NodeName: testNodeName,
				Containers: []corev1.Container{
					{Name: "worker", Image: requested},
					{Name: "pending", Image: "nginx"},
					{Name: "no-id", Image: "registry.invalid/team/no-id:stable"},
					{Name: "duplicate-status", Image: "registry.invalid/team/duplicate:stable"},
				},
				InitContainers: []corev1.Container{
					{Name: "init", Image: "registry.invalid/team/init:one"},
					{Name: "sidecar", Image: "registry.invalid/team/sidecar:one", RestartPolicy: &restartAlways},
				},
				EphemeralContainers: []corev1.EphemeralContainer{
					{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "registry.invalid/team/debug:one"}},
				},
			},
			Status: corev1.PodStatus{
				ContainerStatuses: []corev1.ContainerStatus{
					{Name: "duplicate-status", ImageID: "docker://" + sha},
					{Name: "worker", ImageID: rawRuntimeID},
					{Name: "no-id", Image: "registry.invalid/team/no-id:stable"},
					{Name: "duplicate-status", ImageID: "some-other-id"},
				},
				InitContainerStatuses: []corev1.ContainerStatus{
					{Name: "init", ImageID: "containerd://" + sha},
					{Name: "sidecar", ImageID: "registry.invalid/team/sidecar@" + sha},
				},
				EphemeralContainerStatuses: []corev1.ContainerStatus{{Name: "debug", ImageID: "custom://opaque"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "test-pod-b", Namespace: "workers", UID: "pod-uid-b"},
			Spec: corev1.PodSpec{
				NodeName:   "test-node-arm",
				Containers: []corev1.Container{{Name: "worker", Image: "other.invalid/other-team/worker:two"}},
			},
			// An unrelated category must not fill the missing regular-container status.
			Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: "worker", ImageID: "containerd://" + sha}}},
		},
	}
	collector := createTestCollector(pods...)
	nodes := collector.ClientSet.CoreV1().Nodes()
	amd, err := nodes.Get(t.Context(), testNodeName, metav1.GetOptions{})
	require.NoError(t, err)
	amd.UID = "node-amd-uid"
	amd.Status.NodeInfo = corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}
	_, err = nodes.Update(t.Context(), amd, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = nodes.Create(t.Context(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "test-node-arm", UID: types.UID("node-arm-uid")},
		Status:     corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "arm64"}},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	result, err := collector.Collect(t.Context())
	require.NoError(t, err)
	legacy := result.GetSubtype(SubtypeImage)
	require.NotNil(t, legacy)
	assert.Equal(t, "two", legacy.Data["worker"].Any())
	workload := result.GetSubtype(measurement.SubtypeK8sWorkloadImages)
	require.NotNil(t, workload)
	assert.Equal(t, "complete", workload.Data["coverage"].Any())
	require.Len(t, workload.Items, 8)
	assert.Equal(t, "ephemeral", workload.Items[0].Context["container-type"])
	assert.Equal(t, "init", workload.Items[1].Context["container-type"])

	cases := []struct {
		name, pod, kind, container, requested, raw, digest, state, nodeUID, arch string
	}{
		{"regular", "test-pod-a", "regular", "worker", requested, rawRuntimeID, sha, "observed", "node-amd-uid", "amd64"},
		{"init", "test-pod-a", "init", "init", "registry.invalid/team/init:one", "containerd://" + sha, sha, "observed", "node-amd-uid", "amd64"},
		{"restartable init", "test-pod-a", "init", "sidecar", "registry.invalid/team/sidecar:one", "registry.invalid/team/sidecar@" + sha, sha, "observed", "node-amd-uid", "amd64"},
		{"ephemeral", "test-pod-a", "ephemeral", "debug", "registry.invalid/team/debug:one", "custom://opaque", "", "observed", "node-amd-uid", "amd64"},
		{"missing status", "test-pod-a", "regular", "pending", "nginx", "", "", "status-missing", "node-amd-uid", "amd64"},
		{"missing ID", "test-pod-a", "regular", "no-id", "registry.invalid/team/no-id:stable", "", "", "image-id-missing", "node-amd-uid", "amd64"},
		{"duplicate status", "test-pod-a", "regular", "duplicate-status", "registry.invalid/team/duplicate:stable", "", "", "status-ambiguous", "node-amd-uid", "amd64"},
		{"same basename and different node", "test-pod-b", "regular", "worker", "other.invalid/other-team/worker:two", "", "", "status-missing", "node-arm-uid", "arm64"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, row := range workload.Items {
				if row.Context["pod"] != tc.pod || row.Context["container-type"] != tc.kind || row.Context["container"] != tc.container {
					continue
				}
				assert.Equal(t, "workers", row.Context["namespace"])
				assert.Equal(t, "pod-uid-"+tc.pod[len(tc.pod)-1:], row.Context["pod-uid"])
				assert.Equal(t, tc.nodeUID, row.Context["node-uid"])
				assert.Equal(t, "linux", row.Context["node-os"])
				assert.Equal(t, tc.arch, row.Context["node-architecture"])
				assert.Equal(t, tc.requested, row.Data["requested-image"].Any())
				assert.Equal(t, tc.state, row.Data["status"].Any())
				assert.NotContains(t, row.Data, "digest-kind")
				if tc.raw == "" {
					assert.NotContains(t, row.Data, "runtime-image-id")
				} else {
					assert.Equal(t, tc.raw, row.Data["runtime-image-id"].Any())
				}
				if tc.digest == "" {
					assert.NotContains(t, row.Data, "runtime-digest")
				} else {
					assert.Equal(t, tc.digest, row.Data["runtime-digest"].Any())
				}
				return
			}
			t.Fatal("no matching observation")
		})
	}
}

func TestWorkloadImagesLimitsAndCoverage(t *testing.T) {
	t.Parallel()
	rowCap := defaults.K8sWorkloadImageMaxRows
	for _, tc := range []struct {
		name, coverage string
		pods           []corev1.Pod
		wantItems      int
	}{
		{name: "empty", coverage: "complete"},
		{name: "at row cap", coverage: "complete", pods: makePods(rowCap), wantItems: rowCap},
		{name: "past row cap", coverage: "limited", pods: makePods(rowCap + 1), wantItems: rowCap},
		{
			name: "oversize single row", coverage: "limited",
			pods: []corev1.Pod{{Spec: corev1.PodSpec{Containers: []corev1.Container{
				{Name: "worker", Image: strings.Repeat("x", defaults.K8sWorkloadImageMaxBytes)},
			}}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			collector := createTestCollector(tc.pods...)
			_, observations, err := collector.collectContainerImages(t.Context())
			require.NoError(t, err)
			observation := observations.subtype()
			assert.Equal(t, tc.coverage, observation.Data["coverage"].Any())
			assert.Len(t, observation.Items, tc.wantItems)
			raw, err := json.Marshal(observation.Items)
			require.NoError(t, err)
			assert.LessOrEqual(t, len(raw), defaults.K8sWorkloadImageMaxBytes)
		})
	}
}

func TestWorkloadImagesRowsStayAnAPIOrderPrefixAfterTruncation(t *testing.T) {
	t.Parallel()
	pod := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "default"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "first", Image: "repo/first:v1"},
			{Name: "oversize", Image: strings.Repeat("x", defaults.K8sWorkloadImageMaxBytes)},
			{Name: "small", Image: "repo/small:v1"},
		}},
	}
	later := corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "later", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "repo/later:v1"}}},
	}
	observations := workloadImageObservations{bytes: 2, coverage: workloadImageCoverageComplete}
	observations.recordPod(&pod)
	observations.recordPod(&later)

	observation := observations.subtype()
	assert.Equal(t, "limited", observation.Data["coverage"].Any())
	require.Len(t, observation.Items, 1)
	assert.Equal(t, "first", observation.Items[0].Context["container"])
}

func TestWorkloadImagesPartialCoverageWinsOverBudgetLimit(t *testing.T) {
	t.Parallel()
	rowCap := defaults.K8sWorkloadImageMaxRows
	collector := createTestCollector()
	clientSet := collector.ClientSet.(*fake.Clientset)
	pageCalls := 0
	clientSet.PrependReactor("list", "pods", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		pageCalls++
		if pageCalls == 1 {
			return true, &corev1.PodList{
				ListMeta: metav1.ListMeta{Continue: "next"},
				Items:    makePods(rowCap + 1),
			}, nil
		}
		return true, nil, stderrors.New("pod list unavailable")
	})

	_, observations, err := collector.collectContainerImages(t.Context())
	require.Error(t, err)
	observation := observations.subtype()
	assert.Equal(t, "partial", observation.Data["coverage"].Any())
	assert.Len(t, observation.Items, rowCap)
}

func TestWorkloadImagesRowOrderAcrossNamespaces(t *testing.T) {
	t.Parallel()
	newPod := func(namespace, name, uid string, regular, init []string) *corev1.Pod {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: namespace, Name: name, UID: types.UID(uid),
		}}
		for _, container := range regular {
			pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: container, Image: "repo/img:v1"})
		}
		for _, container := range init {
			pod.Spec.InitContainers = append(pod.Spec.InitContainers, corev1.Container{Name: container, Image: "repo/init:v1"})
		}
		return pod
	}
	// Admit in reverse of the expected order so a missing sort key leaves
	// its tied rows in admission order and fails the assertion.
	observations := workloadImageObservations{bytes: 2, coverage: workloadImageCoverageComplete}
	for _, pod := range []*corev1.Pod{
		newPod("b", "p1", "u1", []string{"c1"}, nil),
		newPod("a", "p2", "u1", []string{"c1"}, nil),
		newPod("a", "p1", "u2", []string{"c1"}, nil),
		newPod("a", "p1", "u1", []string{"c2", "c1"}, []string{"c1"}),
	} {
		observations.recordPod(pod)
	}

	items := observations.subtype().Items
	got := make([]string, 0, len(items))
	for _, item := range items {
		c := item.Context
		got = append(got, strings.Join([]string{
			c["namespace"], c["pod"], c["pod-uid"], c["container-type"], c["container"],
		}, "/"))
	}
	assert.Equal(t, []string{
		"a/p1/u1/init/c1",
		"a/p1/u1/regular/c1",
		"a/p1/u1/regular/c2",
		"a/p1/u2/regular/c1",
		"a/p2/u1/regular/c1",
		"b/p1/u1/regular/c1",
	}, got)
}

func TestWorkloadImagesPodReadFailure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, coverage string
		firstPage      bool
	}{
		{name: "before any Pod page", coverage: "unavailable"},
		{name: "after a Pod page", coverage: "partial", firstPage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			collector := createTestCollector()
			clientSet := collector.ClientSet.(*fake.Clientset)
			wantErr := stderrors.New("pod list unavailable")
			pageCalls := 0
			pod := makePods(1)[0]
			pod.Spec.NodeName = "partial-workload-node"
			clientSet.PrependReactor("list", "pods", func(_ clienttesting.Action) (bool, runtime.Object, error) {
				pageCalls++
				if tc.firstPage && pageCalls == 1 {
					return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: "next"}, Items: []corev1.Pod{pod}}, nil
				}
				return true, nil, wantErr
			})
			result, err := collector.Collect(t.Context())
			require.NoError(t, err)
			require.NotNil(t, result)
			observation := result.GetSubtype(measurement.SubtypeK8sWorkloadImages)
			require.NotNil(t, observation)
			assert.Equal(t, tc.coverage, observation.Data["coverage"].Any())
			assert.Len(t, observation.Items, pageCalls-1)
			for _, action := range clientSet.Actions() {
				if action.Matches("get", "nodes") {
					assert.NotEqual(t, pod.Spec.NodeName, action.(clienttesting.GetAction).GetName())
				}
			}
			assert.Empty(t, result.GetSubtype(SubtypeImage).Data)
		})
	}
}

func TestWorkloadImageCancellationOnLaterPageFailsCollection(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{name: "canceled", cause: context.Canceled},
		{name: "deadline", cause: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			collector := createTestCollector()
			clientSet := collector.ClientSet.(*fake.Clientset)
			pageCalls := 0
			clientSet.PrependReactor("list", "pods", func(_ clienttesting.Action) (bool, runtime.Object, error) {
				pageCalls++
				if pageCalls == 1 {
					return true, &corev1.PodList{ListMeta: metav1.ListMeta{Continue: "next"}, Items: makePods(1)}, nil
				}
				return true, nil, tc.cause
			})
			result, err := collector.Collect(t.Context())
			require.ErrorIs(t, err, tc.cause)
			assert.Nil(t, result)
			assert.Equal(t, 2, pageCalls)
		})
	}
}

func TestObservedImageDigest(t *testing.T) {
	t.Parallel()
	sha := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct{ name, input, want string }{
		{"CRI-O", "cri-o://" + sha, sha},
		{"Docker", "docker://" + sha, sha},
		{"bare digest", sha, sha},
		{"bare sha512 digest", "sha512:" + strings.Repeat("a", 128), "sha512:" + strings.Repeat("a", 128)},
		{"bare sha384 digest", "sha384:" + strings.Repeat("a", 96), ""},
		{"repository sha384 digest", "registry.invalid/team/worker@sha384:" + strings.Repeat("a", 96), ""},
		{"repository sha512 digest", "registry.invalid/team/worker@sha512:" + strings.Repeat("a", 128), "sha512:" + strings.Repeat("a", 128)},
		{"repository digest without scheme", "registry.invalid/team/worker@" + sha, sha},
		{"repository with two digests", "registry.invalid/team/worker@" + sha + "@" + sha, ""},
		{"digest with an empty repository", "@" + sha, ""},
		{"digest with an invalid repository", "registry.invalid/Team/worker@" + sha, ""},
		{"unknown scheme", "custom://" + sha, ""},
		{"tag without digest", "docker-pullable://registry.invalid/team/worker:stable", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, observedImageDigest(tc.input))
		})
	}
}

func TestWorkloadImagesAggregateByteLimit(t *testing.T) {
	t.Parallel()
	pods := makePods(150)
	for i := range pods {
		pods[i].Spec.Containers[0].Image = "registry.invalid/" + strings.Repeat("x", 350) + ":stable"
	}

	collector := createTestCollector(pods...)
	_, observations, err := collector.collectContainerImages(t.Context())
	require.NoError(t, err)
	observation := observations.subtype()
	assert.Equal(t, "limited", observation.Data["coverage"].Any())
	require.NotEmpty(t, observation.Items)
	assert.Less(t, len(observation.Items), len(pods))
	raw, err := json.Marshal(observation.Items)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), defaults.K8sWorkloadImageMaxBytes)
}

func TestWorkloadImagesNodeFactsOverflowByteLimit(t *testing.T) {
	t.Parallel()
	nodes := []*corev1.Node{
		{ObjectMeta: metav1.ObjectMeta{Name: "test-node-amd", UID: "amd-node-uid"},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "amd64"}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "test-node-arm", UID: "arm-node-uid"},
			Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OperatingSystem: "linux", Architecture: "arm64"}}},
	}
	pods := makePods(100)
	sha := "sha256:" + strings.Repeat("a", 64)
	withoutFacts := workloadImageObservations{bytes: 2}
	for i := range pods {
		pod := &pods[i]
		pod.Spec.NodeName = nodes[i%len(nodes)].Name
		pod.UID = types.UID(fmt.Sprintf("pod-%03d-uid", i))
		pod.Spec.Containers[0].Image = "registry.invalid/team/worker@" + sha
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: "c", ImageID: "docker-pullable://registry.invalid/team/worker@" + sha,
		}}
		withoutFacts.recordPod(pod)
	}
	require.Len(t, withoutFacts.items, len(pods))
	raw, err := json.Marshal(withoutFacts.items)
	require.NoError(t, err)
	// Bring the Pod-only rows near the cap, leaving room for the first
	// observed Node's facts but not for the facts of every retained row.
	padding := (defaults.K8sWorkloadImageMaxBytes - len(raw) - 160) / len(pods)
	require.Positive(t, padding)
	for i := range pods {
		pods[i].Spec.Containers[0].Image =
			"registry.invalid/team/" + strings.Repeat("x", padding) + "worker@" + sha
	}

	collector := createTestCollector(pods...)
	nodeClient := collector.ClientSet.CoreV1().Nodes()
	for _, node := range nodes {
		_, createErr := nodeClient.Create(t.Context(), node, metav1.CreateOptions{})
		require.NoError(t, createErr)
	}

	result, err := collector.Collect(t.Context())
	require.NoError(t, err)
	observation := result.GetSubtype(measurement.SubtypeK8sWorkloadImages)
	require.NotNil(t, observation)
	require.Len(t, observation.Items, len(pods))
	assert.Equal(t, "limited", observation.Data["coverage"].Any())
	raw, err = json.Marshal(observation.Items)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(raw), defaults.K8sWorkloadImageMaxBytes)

	withFacts, withoutNodeFacts := 0, 0
	for _, row := range observation.Items {
		if arch, ok := row.Context["node-architecture"]; ok {
			withFacts++
			node := strings.TrimPrefix(row.Context[workloadImageNodeKey], "test-node-")
			assert.Equal(t, node+"64", arch)
			assert.Equal(t, "linux", row.Context["node-os"])
			assert.Equal(t, node+"-node-uid", row.Context["node-uid"])
		} else {
			withoutNodeFacts++
			assert.NotContains(t, row.Context, "node-os")
			assert.NotContains(t, row.Context, "node-uid")
		}
	}
	assert.Positive(t, withFacts)
	assert.Positive(t, withoutNodeFacts)
}

func TestWorkloadImagesCallerCancellationDuringNodeRead(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pod := makePods(1)[0]
	pod.Spec.NodeName = "test-node-enrichment"
	collector := createTestCollector(pod)
	collector.ClientSet.(*fake.Clientset).PrependReactor("get", "nodes", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if action.(clienttesting.GetAction).GetName() != pod.Spec.NodeName {
			return false, nil, nil
		}
		cancel()
		return true, nil, ctx.Err()
	})

	result, err := collector.Collect(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, result)
}

func TestWorkloadImagesCancellationAfterFinalPageFailsCollection(t *testing.T) {
	t.Parallel()
	collector := createTestCollector()
	clientSet := collector.ClientSet.(*fake.Clientset)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pageCalls := 0
	clientSet.PrependReactor("list", "pods", func(_ clienttesting.Action) (bool, runtime.Object, error) {
		pageCalls++
		cancel() // The final page is empty, so no per-Pod check can observe this.
		return true, &corev1.PodList{}, nil
	})

	images, observations, err := collector.collectContainerImages(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, images)
	assert.Equal(t, 1, pageCalls)
	assert.Equal(t, "unavailable", observations.subtype().Data["coverage"].Any())
	assert.Empty(t, observations.items)
}

func TestWorkloadImagesByteLimitIncludesArrayDelimiters(t *testing.T) {
	t.Parallel()
	// One row is admitted when its size, separator and the two array delimiters
	// add up to exactly the cap, and rejected one byte beyond it.
	podWithPadding := func(padding int) []corev1.Pod {
		pods := makePods(1)
		pods[0].Spec.Containers[0].Image = "repo/img" + strings.Repeat("x", padding) + ":v1"
		return pods
	}
	probe := workloadImageObservations{bytes: 2}
	probe.recordPod(&podWithPadding(0)[0])
	require.Len(t, probe.items, 1)
	exact := defaults.K8sWorkloadImageMaxBytes - probe.bytes

	for _, tc := range []struct {
		name      string
		padding   int
		wantItems int
		coverage  string
	}{
		{name: "exactly at cap", padding: exact, wantItems: 1, coverage: "complete"},
		{name: "one byte over cap", padding: exact + 1, coverage: "limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			collector := createTestCollector(podWithPadding(tc.padding)...)
			_, observations, err := collector.collectContainerImages(t.Context())
			require.NoError(t, err)
			if tc.wantItems == 1 {
				assert.Equal(t, defaults.K8sWorkloadImageMaxBytes, observations.bytes)
			}
			observation := observations.subtype()
			assert.Equal(t, tc.coverage, observation.Data["coverage"].Any())
			assert.Len(t, observation.Items, tc.wantItems)
			raw, marshalErr := json.Marshal(observation.Items)
			require.NoError(t, marshalErr)
			assert.LessOrEqual(t, len(raw), defaults.K8sWorkloadImageMaxBytes)
		})
	}
}
