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
	"strings"
	"testing"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/measurement"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func imageVolume(name, reference string) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		Image: &corev1.ImageVolumeSource{Reference: reference},
	}}
}

func TestImageVolumesAreCollected(t *testing.T) {
	t.Setenv("NODE_NAME", testNodeName)
	pods := makePods(2)
	pods[0].Spec.Containers[0].Name = "model"
	pods[1].Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "weights", MountPath: "/weights"}}
	pods[1].Spec.Volumes = []corev1.Volume{
		imageVolume("weights", "registry.invalid/team/weights:v3"),
		{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		imageVolume("model", "registry.invalid/other/img-0:v2"),
	}

	result, err := createTestCollector(pods...).Collect(t.Context())
	require.NoError(t, err)

	summary := make(map[string]any)
	for name, reading := range result.GetSubtype(SubtypeImage).Data {
		summary[name] = reading.Any()
	}
	assert.Equal(t, map[string]any{"img-0": "v1", "img-1": "v1", "weights": "v3"}, summary)

	observations := result.GetSubtype(measurement.SubtypeK8sWorkloadImages)
	require.NotNil(t, observations)
	assert.Equal(t, "complete", observations.Data["coverage"].Any())
	require.Len(t, observations.Items, 4)
	// Rows sort by Pod, then container type, then volume name.
	for i, want := range []struct{ volume, requested string }{
		{"model", "registry.invalid/other/img-0:v2"},
		{"weights", "registry.invalid/team/weights:v3"},
	} {
		item := observations.Items[i+1]
		assert.Equal(t, map[string]string{
			"namespace": "default", "pod": "pod-1", "pod-uid": "", "node": "",
			"container-type": "image-volume", "volume": want.volume,
		}, item.Context)
		assert.Equal(t, map[string]measurement.Reading{
			"requested-image": measurement.Str(want.requested),
			"status":          measurement.Str("status-missing"),
		}, item.Data)
	}
	for path, want := range map[string]string{
		"K8s.workload-images[container=model].requested-image": "repo/img-0:v1",
		"K8s.workload-images[volume=model].requested-image":    "registry.invalid/other/img-0:v2",
	} {
		require.NoError(t, measurement.ValidatePath(path))
		parsed, parseErr := measurement.ParsePath(path)
		require.NoError(t, parseErr)
		got, extractErr := parsed.Extract([]*measurement.Measurement{result})
		require.NoError(t, extractErr)
		assert.Equal(t, want, got)
	}
}

func TestImageVolumeOverBudgetKeepsContainerRow(t *testing.T) {
	t.Parallel()
	pod := makePods(1)[0]
	pod.Spec.Volumes = []corev1.Volume{
		imageVolume("oversize", strings.Repeat("x", defaults.K8sWorkloadImageMaxBytes)),
	}
	_, observations, err := createTestCollector(pod).collectContainerImages(t.Context())
	require.NoError(t, err)
	observation := observations.subtype()
	assert.Equal(t, "limited", observation.Data["coverage"].Any())
	require.Len(t, observation.Items, 1)
	assert.Equal(t, "regular", observation.Items[0].Context["container-type"])
}
