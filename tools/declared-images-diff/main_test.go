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
	"cmp"
	"context"
	"encoding/json"
	stderrors "errors"
	"flag"
	"log"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/errors"
	"aicr.run/pkg/errors/errorstest"
	"aicr.run/pkg/recipe/providertest"
)

const (
	digest      = "sha256:45aa299d92c21a1abc0e9731694f01be637ab5c6c9681a687aedf142b0468d45"
	otherDigest = "sha256:7cf394273374142370473cd3df191b9a40d2d1a7f0ac119b922e5c90c88a592b"
	agentDigest = "sha256:d4f0bc5a29de06b510f9aa428f1eedba926012b591fef7a518e776a7c9bd1824"
	natsDigest  = "sha256:3b4f1e0c2a7d9e8f6b5a4c3d2e1f0a9b8c7d6e5f4a3b2c1d0e9f8a7b6c5d4e3f"
	// unlistedDigest is a digest no listed image carries.
	unlistedDigest = "sha256:0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
	mirrorYAML     = `images:
  - nats:2.10.21-alpine
  - example.com/op/agent:1.0.0
  - example.com/op/pinned@` + digest + `
  - example.com/op/locked:2.0@` + digest + `
components: []
`
)

// ctr is a test container: its name, its requested image, and the imageID
// its status reports. statusImage is the image its status reports, image when
// empty. running marks its status as running, and noStatus leaves the
// container without a status.
type ctr struct {
	name, image, imageID, statusImage string
	running, noStatus                 bool
}

// pod returns a Pod named name in namespace "ns" whose regular containers
// are cs.
func pod(name string, cs ...ctr) corev1.Pod {
	p := corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name},
	}
	for _, c := range cs {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: c.name, Image: c.image})
		if !c.noStatus {
			statusImage := c.statusImage
			if statusImage == "" {
				statusImage = c.image
			}
			s := corev1.ContainerStatus{Name: c.name, Image: statusImage, ImageID: c.imageID}
			if c.running {
				s.State.Running = &corev1.ContainerStateRunning{}
			}
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, s)
		}
	}
	return p
}

// podList returns pods as a `kubectl get pods -o json` list.
func podList(pods ...corev1.Pod) string {
	data, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": pods})
	if err != nil {
		panic(err)
	}
	return string(data)
}

const emptyList = `{"apiVersion": "v1", "kind": "List", "items": []}`

// workloadPods has, in order: an image the list carries by tag only and that
// runs a digest, the same for a fully named image, an image the list lacks,
// and an image pinned by a listed digest.
var workloadPods = podList(
	pod("a", ctr{name: "nats", image: "nats:2.10.21-alpine", imageID: "docker.io/library/nats@" + natsDigest}),
	pod("b", ctr{name: "agent", image: "example.com/op/agent:1.0.0", imageID: "example.com/op/agent@" + agentDigest}),
	pod("c", ctr{name: "missing", image: "example.com/op/missing:2.0", imageID: "example.com/op/missing@" + otherDigest}),
	pod("d", ctr{name: "pinned", image: "example.com/op/pinned@" + digest, imageID: "example.com/op/pinned@" + digest}),
)

func TestRun(t *testing.T) {
	const (
		natsRef    = "docker.io/library/nats:2.10.21-alpine"
		missingRef = "example.com/op/missing:2.0"
		pinnedRef  = "example.com/op/pinned@" + digest
		locked     = "example.com/op/locked:2.0"
		// lockedPinned is locked as a rendered chart requests it, pinned by
		// the digest the list carries.
		lockedPinned = locked + "@" + digest
		agent        = "example.com/op/agent:1.0.0"
	)
	initAndEphemeral := pod("ie", ctr{name: "main", image: lockedPinned, imageID: "example.com/op/locked@" + digest})
	initAndEphemeral.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "example.com/op/missing:2.0"}}
	initAndEphemeral.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "init", Image: "example.com/op/missing:2.0", ImageID: "example.com/op/missing@" + otherDigest}}
	initAndEphemeral.Spec.EphemeralContainers = []corev1.EphemeralContainer{
		{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "debug", Image: "example.com/op/debug:1"}}}
	initAndEphemeral.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{
		{Name: "debug", Image: "example.com/op/debug:1", ImageID: "example.com/op/debug@" + unlistedDigest}}

	duplicateStatus := pod("dup", ctr{name: "c", image: agent, imageID: "example.com/op/agent@" + agentDigest})
	duplicateStatus.Status.ContainerStatuses = append(duplicateStatus.Status.ContainerStatuses,
		corev1.ContainerStatus{Name: "c", ImageID: "example.com/op/agent@" + otherDigest})

	tests := []struct {
		name          string
		mirror        string
		pods          []string
		requireDigest bool
		mirrorTool    string // mirrorToolZarf when empty
		want          []string
		wantTagOnly   []string
		wantOtherRepo []string
		wantNotByTag  []string // uncovered pulls by tag of a repository listed with a digest
		wantNoDigest  []string // containers with no usable runtime digest
		wantMismatch  []string // running containers whose status reports another image
		// wantMismatchStatus and wantNoDigestReason are the statusImage and
		// imageID of each mismatch and the reason of each missing digest,
		// unchecked when nil.
		wantMismatchStatus []string
		wantNoDigestReason []string
		wantDigests        map[string][]string // digests each image ran, unchecked when nil
		wantEmpty          []string            // base names of the pods files holding no container
		wantCode           errors.ErrorCode    // empty when no error is expected
		wantMsg            string
	}{
		{
			name:   "require digest reports every unverified match as not covered",
			mirror: mirrorYAML, pods: []string{workloadPods}, requireDigest: true,
			want: []string{natsRef, agent, missingRef},
		},
		{
			name:   "several pod lists",
			mirror: mirrorYAML, pods: []string{workloadPods,
				podList(pod("x", ctr{name: "bb", image: "busybox", imageID: "docker.io/library/busybox@" + unlistedDigest}))},
			want:        []string{"docker.io/library/busybox:latest", missingRef},
			wantTagOnly: []string{natsRef, agent},
			wantDigests: map[string][]string{natsRef: {natsDigest}, agent: {agentDigest}, missingRef: {otherDigest},
				pinnedRef: {digest}, "docker.io/library/busybox:latest": {unlistedDigest}},
		},
		{
			name:   "each pull reference prints once, with the digests it ran",
			mirror: mirrorYAML, pods: []string{podList(
				pod("tag", ctr{name: "c", image: "example.com/op/app:1", imageID: "example.com/op/app@" + unlistedDigest}),
				pod("pin", ctr{name: "c", image: "example.com/op/app:1@" + unlistedDigest,
					imageID: "example.com/op/app@" + unlistedDigest}),
				pod("rollout", ctr{name: "c", image: "example.com/op/app:1", imageID: "example.com/op/app@" + otherDigest}),
			)},
			want: []string{"example.com/op/app:1", "example.com/op/app:1@" + unlistedDigest},
			wantDigests: map[string][]string{"example.com/op/app:1": {unlistedDigest, otherDigest},
				"example.com/op/app:1@" + unlistedDigest: {unlistedDigest}},
		},
		{
			name:   "a pull by digest is covered by its digest listed with a tag",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/locked@" + digest,
				imageID: "example.com/op/locked@" + digest}))},
		},
		{
			name:   "a pull by tag of a repository listed only with a digest is not covered, whatever tag it pulls",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "listed-tag", image: locked, imageID: "example.com/op/locked@" + digest},
				ctr{name: "other-tag", image: "example.com/op/locked:latest", imageID: "example.com/op/locked@" + digest},
				ctr{name: "untagged", image: "example.com/op/pinned", imageID: "example.com/op/pinned@" + digest},
			))},
			want:         []string{locked, "example.com/op/locked:latest", "example.com/op/pinned:latest"},
			wantNotByTag: []string{locked, "example.com/op/locked:latest", "example.com/op/pinned:latest"},
		},
		{
			name:   "hauler serves the listed tag of an image listed with a digest, and no other tag",
			mirror: mirrorYAML, mirrorTool: mirrorToolHauler, pods: []string{podList(pod("a",
				ctr{name: "listed-tag", image: locked, imageID: "example.com/op/locked@" + digest},
				ctr{name: "other-tag", image: "example.com/op/locked:latest", imageID: "example.com/op/locked@" + digest},
				ctr{name: "untagged", image: "example.com/op/pinned", imageID: "example.com/op/pinned@" + digest},
				ctr{name: "pinned-other-digest", image: locked + "@" + unlistedDigest,
					imageID: "example.com/op/locked@" + unlistedDigest},
			))},
			want: []string{locked + "@" + unlistedDigest, "example.com/op/locked:latest",
				"example.com/op/pinned:latest"},
			wantNotByTag: []string{"example.com/op/locked:latest", "example.com/op/pinned:latest"},
			wantTagOnly:  []string{locked},
		},
		{
			name:   "require digest reports a pull by a tag hauler serves as not covered",
			mirror: mirrorYAML, mirrorTool: mirrorToolHauler, requireDigest: true,
			pods: []string{podList(pod("a", ctr{name: "c", image: locked, imageID: "example.com/op/locked@" + digest}))},
			want: []string{locked},
		},
		{
			name:   "a pull by digest is covered by its tag-only listed image",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: agent + "@" + unlistedDigest,
				imageID: "example.com/op/agent@" + unlistedDigest}))},
			wantTagOnly: []string{agent + "@" + unlistedDigest},
		},
		{
			name:   "a status mismatch in overlapping exports is logged once",
			mirror: mirrorYAML, pods: []string{
				podList(pod("a", ctr{name: "c", image: agent, running: true, statusImage: "example.com/op/agent:0.9",
					imageID: "example.com/op/agent@" + agentDigest})),
				podList(pod("a", ctr{name: "c", image: agent, running: true, statusImage: "example.com/op/agent:0.9",
					imageID: "example.com/op/agent@" + agentDigest})),
			},
			wantTagOnly: []string{agent}, wantMismatch: []string{"ns/a/c"},
			wantDigests: map[string][]string{agent: {agentDigest}},
		},
		{
			name:   "instances of a pod name in separate exports each log what they report",
			mirror: mirrorYAML, pods: []string{
				podList(
					pod("a", ctr{name: "c", image: agent, running: true, statusImage: "example.com/op/agent:0.9",
						imageID: "example.com/op/agent@" + agentDigest}),
					pod("p", ctr{name: "c", image: agent, noStatus: true}),
				),
				podList(
					pod("a", ctr{name: "c", image: agent, running: true, statusImage: "example.com/op/agent:0.8",
						imageID: "example.com/op/agent@" + otherDigest}),
					pod("p", ctr{name: "c", image: agent, imageID: agentDigest}),
				),
			},
			wantTagOnly:  []string{agent},
			wantNoDigest: []string{"ns/p/c", "ns/p/c"}, wantMismatch: []string{"ns/a/c", "ns/a/c"},
			wantMismatchStatus: []string{
				"example.com/op/agent:0.8 example.com/op/agent@" + otherDigest,
				"example.com/op/agent:0.9 example.com/op/agent@" + agentDigest,
			},
			wantNoDigestReason: []string{`imageID "` + agentDigest + `" is not a repository digest`, "no container status"},
		},
		{
			name:   "require digest keeps a pull by digest covered",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: lockedPinned, imageID: "example.com/op/locked@" + digest}))},
			requireDigest: true,
		},
		{
			name:   "runtime ID schemes",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "docker", image: agent, imageID: "docker-pullable://example.com/op/agent@" + agentDigest},
				ctr{name: "containerd", image: agent, imageID: "containerd://example.com/op/agent@" + agentDigest},
				ctr{name: "crio", image: agent, imageID: "cri-o://example.com/op/agent@" + agentDigest},
				ctr{name: "dockerd", image: agent, imageID: "docker://example.com/op/agent@" + agentDigest},
			))},
			wantTagOnly: []string{agent}, wantDigests: map[string][]string{agent: {agentDigest}},
		},
		{
			name:   "running container pinned by digest whose status reports another digest is compared by its pin and logged",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/pinned@" + digest,
				running: true, imageID: "example.com/op/pinned@" + otherDigest}))},
			wantMismatch: []string{"ns/a/c"}, wantDigests: map[string][]string{pinnedRef: {digest}},
		},
		{
			name:   "require digest reports the unlisted digest a pinned container's status reports",
			mirror: mirrorYAML, requireDigest: true, pods: []string{podList(pod("a",
				ctr{name: "other", image: pinnedRef, running: true, imageID: "example.com/op/pinned@" + otherDigest},
				ctr{name: "bare", image: pinnedRef, running: true, imageID: otherDigest},
			))},
			want:         []string{"example.com/op/pinned@" + otherDigest},
			wantMismatch: []string{"ns/a/other"},
			wantDigests: map[string][]string{pinnedRef: {digest},
				"example.com/op/pinned@" + otherDigest: {otherDigest}},
		},
		{
			name:          "require digest keeps a pinned container covered when the digest its status reports is listed",
			mirror:        "images: [example.com/op/app@" + digest + ", example.com/op/app@" + otherDigest + "]\n",
			requireDigest: true, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/app@" + digest,
				running: true, imageID: "example.com/op/app@" + otherDigest}))},
			wantMismatch: []string{"ns/a/c"},
		},
		{
			name:   "running container pinned by digest whose status reports that digest is not logged",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/pinned@" + digest,
				running: true, imageID: "docker-pullable://example.com/op/pinned@" + digest}))},
		},
		{
			name:   "requested digest wins over the runtime digest, whatever a stopped container's status names",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/pinned@" + digest,
				statusImage: "example.com/op/other:1", imageID: "example.com/op/other@" + otherDigest}))},
			wantDigests: map[string][]string{pinnedRef: {digest}},
		},
		{
			name:   "running status naming another repository keeps its digest and is logged",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/new/y:1", running: true,
				statusImage: locked, imageID: "example.com/op/locked@" + digest}))},
			want: []string{"example.com/new/y:1"}, wantMismatch: []string{"ns/a/c"},
			wantDigests: map[string][]string{"example.com/new/y:1": {digest}},
		},
		{
			name:   "a container logged without a digest in one export and with a status mismatch in another is logged both ways",
			mirror: mirrorYAML, pods: []string{
				podList(pod("a", ctr{name: "c", image: agent, noStatus: true})),
				podList(pod("a", ctr{name: "c", image: agent, running: true, statusImage: "example.com/op/agent:0.9",
					imageID: "example.com/op/agent@" + agentDigest})),
			},
			wantTagOnly:  []string{agent},
			wantNoDigest: []string{"ns/a/c"}, wantMismatch: []string{"ns/a/c"},
			wantDigests: map[string][]string{agent: {agentDigest}},
		},
		{
			name:   "runtime digest reported under another repository",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: agent, running: true,
				imageID: "mirror.internal/op/agent@" + agentDigest}))},
			wantTagOnly: []string{agent}, wantDigests: map[string][]string{agent: {agentDigest}},
		},
		{
			name:   "a pull by tag is covered by its tag-only listed image, not its digest in another repository",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/agent:1.0.0",
				imageID: "example.com/op/agent@" + digest}))},
			wantTagOnly: []string{agent}, wantDigests: map[string][]string{agent: {digest}},
		},
		{
			name:   "a pull by digest is covered by its digest in another repository before a tag-only listed image",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/agent:1.0.0@" + digest,
				imageID: "example.com/op/agent@" + digest}))},
			wantOtherRepo: []string{"example.com/op/agent:1.0.0@" + digest},
		},
		{
			name:   "status describing a previous image gives no runtime digest",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/locked:3.0",
				statusImage: locked, imageID: "example.com/op/locked@" + digest}))},
			want: []string{"example.com/op/locked:3.0"}, wantNotByTag: []string{"example.com/op/locked:3.0"},
			wantNoDigest: []string{"ns/a/c"}, wantDigests: map[string][]string{},
		},
		{
			name:   "status image spelled differently still describes the spec image",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "c", image: "nats:2.10.21-alpine", statusImage: "docker.io/library/nats:2.10.21-alpine",
					imageID: "docker.io/library/nats@" + natsDigest},
				ctr{name: "untagged", image: "busybox", statusImage: "docker.io/library/busybox:latest",
					imageID: "docker.io/library/busybox@" + unlistedDigest},
			))},
			want: []string{"docker.io/library/busybox:latest"}, wantTagOnly: []string{natsRef},
			wantDigests: map[string][]string{natsRef: {natsDigest}, "docker.io/library/busybox:latest": {unlistedDigest}},
		},
		{
			name:   "unknown runtime ID scheme gives no runtime digest",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: agent, imageID: "foo://example.com/op/agent@" + agentDigest}))},
			wantTagOnly: []string{agent}, wantNoDigest: []string{"ns/a/c"}, wantDigests: map[string][]string{},
		},
		{
			name:   "a status mismatch is logged without a runtime digest, and a pinned container needs none",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "tag", image: agent, running: true, statusImage: "example.com/op/agent:0.9", imageID: agentDigest},
				ctr{name: "pinned", image: pinnedRef, running: true, imageID: digest},
				ctr{name: "pinned-pending", image: pinnedRef, noStatus: true},
			))},
			wantTagOnly: []string{agent}, wantNoDigest: []string{"ns/a/tag"},
			wantMismatch: []string{"ns/a/tag"}, wantDigests: map[string][]string{pinnedRef: {digest}},
		},
		{
			name:   "bare digest image ID is not a repository digest",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: agent, imageID: agentDigest}))},
			wantTagOnly: []string{agent}, wantNoDigest: []string{"ns/a/c"}, wantDigests: map[string][]string{},
		},
		{
			name:   "container without a status is compared by its requested reference",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "example.com/op/missing:2.0", noStatus: true}))},
			want: []string{"example.com/op/missing:2.0"}, wantNoDigest: []string{"ns/a/c"},
		},
		{
			name:   "container with an empty image ID",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: agent}))},
			wantTagOnly: []string{agent}, wantNoDigest: []string{"ns/a/c"}, wantDigests: map[string][]string{},
		},
		{
			name:   "a container in overlapping exports is logged once",
			mirror: mirrorYAML, pods: []string{
				podList(pod("a", ctr{name: "c", image: agent, noStatus: true})),
				podList(pod("a", ctr{name: "c", image: agent, noStatus: true})),
			},
			wantTagOnly: []string{agent}, wantNoDigest: []string{"ns/a/c"},
		},
		{
			name:   "duplicate container status gives no runtime digest",
			mirror: mirrorYAML, pods: []string{podList(duplicateStatus)},
			wantTagOnly: []string{agent}, wantNoDigest: []string{"ns/dup/c"}, wantDigests: map[string][]string{},
		},
		{
			name:   "require digest reports a container without a runtime digest as not covered",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: locked, noStatus: true}))}, requireDigest: true,
			want: []string{locked}, wantNotByTag: []string{locked}, wantNoDigest: []string{"ns/a/c"},
		},
		{
			name:   "an untagged image matches the latest tag on either side",
			mirror: "images: [busybox:latest, alpine]\n", pods: []string{podList(pod("a",
				ctr{name: "digest", image: "busybox", imageID: "docker.io/library/busybox@" + digest},
				ctr{name: "pending", image: "busybox", noStatus: true},
				ctr{name: "listed-untagged", image: "alpine:latest", noStatus: true},
			))},
			wantTagOnly:  []string{"docker.io/library/alpine:latest", "docker.io/library/busybox:latest"},
			wantNoDigest: []string{"ns/a/listed-untagged", "ns/a/pending"},
			wantDigests:  map[string][]string{"docker.io/library/busybox:latest": {digest}},
		},
		{
			name:   "the same image spelled two ways is reported once",
			mirror: mirrorYAML, pods: []string{podList(
				pod("a", ctr{name: "c", image: "busybox:1.36", imageID: "docker.io/library/busybox@" + unlistedDigest}),
				pod("b", ctr{name: "c", image: "docker.io/library/busybox:1.36", imageID: "docker.io/library/busybox@" + unlistedDigest}),
			)},
			want:        []string{"docker.io/library/busybox:1.36"},
			wantDigests: map[string][]string{"docker.io/library/busybox:1.36": {unlistedDigest}},
		},
		{
			name:   "init and ephemeral containers are compared",
			mirror: mirrorYAML, pods: []string{podList(initAndEphemeral)},
			want: []string{"example.com/op/debug:1", missingRef},
			wantDigests: map[string][]string{lockedPinned: {digest}, missingRef: {otherDigest},
				"example.com/op/debug:1": {unlistedDigest}},
		},
		{
			name:   "relocated pull by digest matches a listed digest from another registry, a pull by tag does not",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "p", image: "registry.internal/mirror/pinned@" + digest, imageID: "registry.internal/mirror/pinned@" + digest},
				ctr{name: "l", image: "registry.internal/mirror/locked:2.0", imageID: "registry.internal/mirror/locked@" + digest},
			))},
			want:          []string{"registry.internal/mirror/locked:2.0"},
			wantOtherRepo: []string{"registry.internal/mirror/pinned@" + digest},
		},
		{
			name:   "require digest reports a digest found only in another repository as not covered",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "c", image: "example.com/other/pinned@" + digest, imageID: "example.com/other/pinned@" + digest}))},
			requireDigest: true,
			want:          []string{"example.com/other/pinned@" + digest},
		},
		{
			name:   "relocated tag-only image is not covered by the upstream tag",
			mirror: mirrorYAML, pods: []string{podList(pod("a",
				ctr{name: "c", image: "registry.internal/op/agent:1.0.0", imageID: "registry.internal/op/agent@" + agentDigest}))},
			want: []string{"registry.internal/op/agent:1.0.0"},
		},
		{
			name:   "every input without containers fails closed",
			mirror: mirrorYAML, pods: []string{emptyList, emptyList},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "no -pods input holds a container",
		},
		{
			name:   "an input without containers among several is compared",
			mirror: mirrorYAML, pods: []string{emptyList, workloadPods},
			want:        []string{missingRef},
			wantTagOnly: []string{natsRef, agent},
			wantEmpty:   []string{"pods0.json"},
		},
		{
			name:   "list item that is not a Pod",
			mirror: mirrorYAML, pods: []string{`{"kind": "List", "items": [{"kind": "Deployment"}]}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `item 0 is a "Deployment", not a Pod`,
		},
		{
			name:   "single object instead of a list",
			mirror: mirrorYAML, pods: []string{`{"kind": "Pod"}`},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "not a list of pods",
		},
		{
			name:   "not JSON",
			mirror: mirrorYAML, pods: []string{"images: []"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse JSON",
		},
		{
			name:   "parse error names the file",
			mirror: mirrorYAML, pods: []string{workloadPods, "images: []"},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "pods1.json",
		},
		{
			name:   "invalid requested image",
			mirror: mirrorYAML, pods: []string{podList(pod("a", ctr{name: "c", image: "Bad:Ref:1", noStatus: true}))},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `running image "Bad:Ref:1" in container ns/a/c`,
		},
		{
			name:   "empty mirror list",
			mirror: "images: []\n", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "mirror list has no images",
		},
		{
			name:   "invalid mirror list image",
			mirror: "images: [\"Bad:Ref:1\"]\n", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: `mirror list image "Bad:Ref:1"`,
		},
		{
			name:   "malformed mirror list",
			mirror: "images: {", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "parse mirror list",
		},
		{
			name:   "mirror list followed by a malformed document",
			mirror: mirrorYAML + "---\nimages: {", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "more than one document",
		},
		{
			name:   "mirror list followed by another document",
			mirror: mirrorYAML + "---\nimages: [busybox]\n", pods: []string{workloadPods},
			wantCode: errors.ErrCodeInvalidRequest, wantMsg: "more than one document",
		},
		{
			name:        "JSON mirror list",
			mirror:      `{"images": ["example.com/op/missing:2.0"], "components": []}` + "\n",
			pods:        []string{podList(pod("a", ctr{name: "c", image: "example.com/op/missing:2.0", noStatus: true}))},
			wantTagOnly: []string{"example.com/op/missing:2.0"}, wantNoDigest: []string{"ns/a/c"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string][]byte{"mirror.yaml": []byte(tt.mirror)}
			for i, p := range tt.pods {
				files["pods"+strconv.Itoa(i)+".json"] = []byte(p)
			}
			dir := providertest.WriteDir(t, files)
			var pods []string
			for i := range tt.pods {
				pods = append(pods, filepath.Join(dir, "pods"+strconv.Itoa(i)+".json"))
			}
			got, err := run(t.Context(), options{mirrorList: filepath.Join(dir, "mirror.yaml"), pods: pods,
				requireDigest: tt.requireDigest, mirrorTool: cmp.Or(tt.mirrorTool, mirrorToolZarf)})
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("run() error = %v", err)
			}
			if !slices.Equal(got.uncovered, tt.want) {
				t.Errorf("run() uncovered = %v, want %v", got.uncovered, tt.want)
			}
			if !slices.Equal(got.tagOnly, tt.wantTagOnly) {
				t.Errorf("run() tagOnly = %v, want %v", got.tagOnly, tt.wantTagOnly)
			}
			if !slices.Equal(got.otherRepository, tt.wantOtherRepo) {
				t.Errorf("run() otherRepository = %v, want %v", got.otherRepository, tt.wantOtherRepo)
			}
			if !slices.Equal(got.digestNotTag, tt.wantNotByTag) {
				t.Errorf("run() digestNotTag = %v, want %v", got.digestNotTag, tt.wantNotByTag)
			}
			var noDigest, reasons []string
			for _, r := range got.noRuntimeDigest {
				noDigest = append(noDigest, r.container)
				reasons = append(reasons, r.reason)
			}
			if !slices.Equal(noDigest, tt.wantNoDigest) {
				t.Errorf("run() noRuntimeDigest = %v, want %v", noDigest, tt.wantNoDigest)
			}
			if tt.wantNoDigestReason != nil && !slices.Equal(reasons, tt.wantNoDigestReason) {
				t.Errorf("run() noRuntimeDigest reasons = %q, want %q", reasons, tt.wantNoDigestReason)
			}
			var mismatch, statuses []string
			for _, r := range got.statusMismatch {
				mismatch = append(mismatch, r.container)
				statuses = append(statuses, r.statusImage+" "+r.imageID)
			}
			if !slices.Equal(mismatch, tt.wantMismatch) {
				t.Errorf("run() statusMismatch = %v, want %v", mismatch, tt.wantMismatch)
			}
			if tt.wantMismatchStatus != nil && !slices.Equal(statuses, tt.wantMismatchStatus) {
				t.Errorf("run() statusMismatch statuses = %q, want %q", statuses, tt.wantMismatchStatus)
			}
			var empty []string
			for _, p := range got.emptyInputs {
				empty = append(empty, filepath.Base(p))
			}
			if !slices.Equal(empty, tt.wantEmpty) {
				t.Errorf("run() emptyInputs = %v, want %v", empty, tt.wantEmpty)
			}
			if tt.wantDigests != nil && !maps.EqualFunc(got.digests, tt.wantDigests, slices.Equal[[]string]) {
				t.Errorf("run() digests = %v, want %v", got.digests, tt.wantDigests)
			}
		})
	}
}

func TestRealMain(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml": []byte(mirrorYAML),
		"mirror-warned.yaml": []byte(strings.Replace(mirrorYAML, "components: []",
			"components:\n  - component: gpu-operator\n    type: helm\n    images: []\n    warnings: [\"helm template failed\"]", 1)),
		"covered.json": []byte(podList(pod("a",
			ctr{name: "c", image: "example.com/op/locked:2.0@" + digest, imageID: "example.com/op/locked@" + digest}))),
		"workload.json": []byte(workloadPods),
		"tag-only.json": []byte(podList(pod("a",
			ctr{name: "c", image: "example.com/op/agent:1.0.0", imageID: "example.com/op/agent@" + agentDigest}))),
		"relocated.json": []byte(podList(pod("a",
			ctr{name: "c", image: "registry.internal/mirror/pinned@" + digest, imageID: "registry.internal/mirror/pinned@" + digest}))),
		"pending.json": []byte(podList(pod("p", ctr{name: "c", image: "example.com/op/agent:1.0.0", noStatus: true}))),
		"mismatch.json": []byte(podList(pod("m", ctr{name: "c", image: "example.com/op/agent:1.0.0", running: true,
			statusImage: "example.com/op/agent:0.9", imageID: "example.com/op/agent@" + agentDigest}))),
		"empty.json": []byte(emptyList),
		"tag-pull.json": []byte(podList(pod("t", ctr{name: "c", image: "example.com/op/locked:2.0", running: true,
			imageID: "example.com/op/locked@" + digest}))),
	})
	mirror := filepath.Join(dir, "mirror.yaml")
	var logs strings.Builder
	// slog.SetDefault also redirects the log package, and restoring the
	// previous slog default does not undo that.
	prev, prevWriter, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(prevWriter)
		log.SetFlags(prevFlags)
	})

	tagOnlyWarning := `digest not verified" image=example.com/op/agent:1.0.0 digests=[` + agentDigest + `]`
	tests := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout string
		wantLogs   []string
		noLogs     []string
	}{
		{
			name: "every image covered", args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "covered.json")},
			wantCode: exitCovered,
			wantLogs: []string{"digestUnverified=0", "repositoryUnverified=0", "noRuntimeDigest=0", "statusImageMismatch=0"},
			noLogs: []string{"digest not verified", "repository not verified", "adds nothing to the comparison",
				"discovery warned", "no usable runtime digest", "Export again once it stops"},
		},
		{
			name:     "mirror list discovery warnings are logged",
			args:     []string{"-mirror-list", filepath.Join(dir, "mirror-warned.yaml"), "-pods", filepath.Join(dir, "covered.json")},
			wantCode: exitCovered,
			wantLogs: []string{`discovery warned, so the component's images may print as uncovered" component=gpu-operator warning="helm template failed"`},
		},
		{
			name:     "an empty input among several is logged",
			args:     []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "covered.json"), "-pods", filepath.Join(dir, "empty.json")},
			wantCode: exitCovered,
			wantLogs: []string{`adds nothing to the comparison" ` + textAttr("pods", filepath.Join(dir, "empty.json"))},
		},
		{
			name: "covered by a tag-only listed image", args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "tag-only.json")},
			wantCode: exitCovered, wantLogs: []string{tagOnlyWarning, "digestUnverified=1"},
		},
		{
			name: "pending container is compared by its requested reference",
			args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "pending.json")}, wantCode: exitCovered,
			wantLogs: []string{
				`no usable runtime digest, so the digest it ran is not logged" container=ns/p/c image=example.com/op/agent:1.0.0 reason="no container status"`,
				`covered by a listed tag, digest not verified" image=example.com/op/agent:1.0.0 digests=[]`,
				"digestUnverified=1", "noRuntimeDigest=1",
			},
		},
		{
			name: "running container whose status names another image is logged",
			args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "mismatch.json")}, wantCode: exitCovered,
			wantLogs: []string{
				`Export again once it stops" container=ns/m/c image=example.com/op/agent:1.0.0` +
					` statusImage=example.com/op/agent:0.9 imageID=example.com/op/agent@` + agentDigest,
				"statusImageMismatch=1",
			},
		},
		{
			name: "covered by a digest in another repository", args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "relocated.json")},
			wantCode: exitCovered,
			wantLogs: []string{`repository not verified" image=registry.internal/mirror/pinned@` + digest +
				` digests=[` + digest + `]`, "repositoryUnverified=1"},
		},
		{
			name: "uncovered image printed", args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "workload.json")},
			wantCode: exitUncovered, wantStdout: "example.com/op/missing:2.0\n",
			wantLogs: []string{tagOnlyWarning,
				`not covered by the mirror list" image=example.com/op/missing:2.0 digests=[` + otherDigest + `]`},
		},
		{
			name: "a pull by tag of an image the list carries by digest is logged",
			args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "tag-pull.json")}, wantCode: exitUncovered,
			wantStdout: "example.com/op/locked:2.0\n",
			wantLogs: []string{`from a repository listed with a digest" image=example.com/op/locked:2.0 digests=[` +
				digest + `] mirrorTool=zarf`},
		},
		{
			name:     "hauler serves the listed tag of an image the list carries by digest",
			args:     []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "tag-pull.json"), "-mirror-tool", "hauler"},
			wantCode: exitCovered,
			wantLogs: []string{`digest not verified" image=example.com/op/locked:2.0 digests=[` + digest + `]`},
			noLogs:   []string{"from a repository listed with a digest"},
		},
		{name: "help", args: []string{"-h"}, wantCode: exitCovered},
		{name: "positional argument", args: []string{"-mirror-list", mirror, "-pods", "a.json", "b.json"}, wantCode: exitError},
		{name: "unreadable input", args: []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "absent.json")}, wantCode: exitError},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logs.Reset()
			var stdout strings.Builder
			if got := realMain(tt.args, &stdout); got != tt.wantCode {
				t.Errorf("realMain() = %d, want %d", got, tt.wantCode)
			}
			if stdout.String() != tt.wantStdout {
				t.Errorf("realMain() stdout = %q, want %q", stdout.String(), tt.wantStdout)
			}
			for _, s := range tt.wantLogs {
				if !strings.Contains(logs.String(), s) {
					t.Errorf("realMain() logs = %q, want them to contain %q", logs.String(), s)
				}
			}
			for _, s := range tt.noLogs {
				if strings.Contains(logs.String(), s) {
					t.Errorf("realMain() logs = %q, want them not to contain %q", logs.String(), s)
				}
			}
		})
	}
	t.Run("failed write to stdout", func(t *testing.T) {
		logs.Reset()
		args := []string{"-mirror-list", mirror, "-pods", filepath.Join(dir, "workload.json")}
		if got := realMain(args, failingWriter{}); got != exitError {
			t.Errorf("realMain() = %d, want %d", got, exitError)
		}
		// Exit 2 also covers input errors, so the log must show the failed write.
		if want := `write uncovered images" error="write failed"`; !strings.Contains(logs.String(), want) {
			t.Errorf("realMain() logs = %q, want them to contain %q", logs.String(), want)
		}
	})
}

// textAttr returns key=value as slog.TextHandler writes it, with value quoted
// when it needs to be.
func textAttr(key, value string) string {
	var b strings.Builder
	h := slog.NewTextHandler(&b, &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key != key {
			return slog.Attr{}
		}
		return a
	}})
	slog.New(h).Info("", key, value)
	return strings.TrimSuffix(b.String(), "\n")
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, stderrors.New("write failed")
}

func TestParseFlags(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		want    options
		wantMsg string // empty when no error is expected
	}{
		{
			name: "every flag",
			args: []string{"-mirror-list", "m.json", "-pods", "a.json", "-pods", "b.json", "-require-digest",
				"-mirror-tool", "hauler"},
			want: options{mirrorList: "m.json", pods: []string{"a.json", "b.json"}, requireDigest: true,
				mirrorTool: mirrorToolHauler},
		},
		{
			name: "zarf is the default mirror tool",
			args: []string{"-mirror-list", "m.json", "-pods", "a.json"},
			want: options{mirrorList: "m.json", pods: []string{"a.json"}, mirrorTool: mirrorToolZarf},
		},
		{
			name:    "unknown mirror tool",
			args:    []string{"-mirror-list", "m.json", "-pods", "a.json", "-mirror-tool", "skopeo"},
			wantMsg: `-mirror-tool "skopeo" is not zarf or hauler`,
		},
		{
			name:    "glob expanded after one -pods",
			args:    []string{"-mirror-list", "m.json", "-pods", "a.json", "b.json", "-require-digest"},
			wantMsg: `unexpected argument "b.json"`,
		},
		{name: "unknown flag", args: []string{"-nope"}, wantMsg: "parse flags"},
		{
			name:    "repeated mirror list",
			args:    []string{"-mirror-list", "a.json", "-mirror-list", "b.json", "-pods", "x.json"},
			wantMsg: "-mirror-list is set more than once",
		},
		{
			name:    "empty mirror list before another",
			args:    []string{"-mirror-list=", "-mirror-list=m.json", "-pods=x.json"},
			wantMsg: "-mirror-list is empty",
		},
		{
			name:    "empty pods",
			args:    []string{"-mirror-list", "m.json", "-pods", ""},
			wantMsg: "-pods is empty",
		},
	}
	t.Run("help", func(t *testing.T) {
		if _, err := parseFlags([]string{"-h"}); !stderrors.Is(err, flag.ErrHelp) {
			t.Errorf("parseFlags(-h) error = %v, want flag.ErrHelp", err)
		}
	})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseFlags(tt.args)
			if tt.wantMsg != "" {
				errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
				return
			}
			if err != nil {
				t.Fatalf("parseFlags() error = %v", err)
			}
			if got.mirrorList != tt.want.mirrorList || !slices.Equal(got.pods, tt.want.pods) ||
				got.requireDigest != tt.want.requireDigest || got.mirrorTool != tt.want.mirrorTool {

				t.Errorf("parseFlags() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRunInputErrors(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{"mirror.yaml": []byte(mirrorYAML)})
	mirror := filepath.Join(dir, "mirror.yaml")
	huge := filepath.Join(dir, "huge.json")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := f.Truncate(defaults.MaxClusterExportBytes + 1); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	tests := []struct {
		name    string
		mirror  string
		pods    []string
		wantMsg string
	}{
		{"no inputs", "", nil, "are required"},
		{"no pods", mirror, nil, "are required"},
		{"missing mirror list", filepath.Join(dir, "absent.yaml"), []string{huge}, "open"},
		{"missing pods file", mirror, []string{filepath.Join(dir, "absent.json")}, "open"},
		{"pods file not a regular file", mirror, []string{dir}, "is not a regular file"},
		{"oversized pods file", mirror, []string{huge}, "exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := run(t.Context(), options{mirrorList: tt.mirror, pods: tt.pods})
			errorstest.WantError(t, err, errors.ErrCodeInvalidRequest, tt.wantMsg)
		})
	}
}

func TestReadWithin(t *testing.T) {
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	stalled := func() ([]byte, error) {
		<-block
		return nil, nil
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	tests := []struct {
		name     string
		ctx      context.Context
		timeout  time.Duration
		read     func() ([]byte, error)
		want     string
		wantCode errors.ErrorCode // empty when no error is expected
		wantMsg  string
	}{
		{name: "read returns", ctx: t.Context(), timeout: time.Minute,
			read: func() ([]byte, error) { return []byte("data"), nil }, want: "data"},
		{name: "read stalls past the timeout", ctx: t.Context(), timeout: time.Millisecond, read: stalled,
			wantCode: errors.ErrCodeTimeout, wantMsg: "read pods.json within 1ms"},
		{name: "context canceled while the read stalls", ctx: canceled, timeout: time.Minute, read: stalled,
			wantCode: errors.ErrCodeCanceled, wantMsg: "read pods.json"},
		{name: "context canceled before a read that returns at once", ctx: canceled, timeout: time.Minute,
			read:     func() ([]byte, error) { return []byte("data"), nil },
			wantCode: errors.ErrCodeCanceled, wantMsg: "read pods.json"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := readWithin(tt.ctx, tt.timeout, "pods.json", tt.read)
			if tt.wantCode != "" {
				errorstest.WantError(t, err, tt.wantCode, tt.wantMsg)
				return
			}
			if err != nil || string(got) != tt.want {
				t.Errorf("readWithin() = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

func TestRunOpensPathThroughSymlink(t *testing.T) {
	dir := providertest.WriteDir(t, map[string][]byte{
		"mirror.yaml":         []byte(mirrorYAML),
		"pods.json":           []byte(emptyList),
		"real/pods.json":      []byte(workloadPods),
		"real/inner/.gitkeep": nil,
	})
	if err := os.Symlink(filepath.Join(dir, "real", "inner"), filepath.Join(dir, "link")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	// Joined by hand, since filepath.Join would drop the .. as text.
	pods := filepath.Join(dir, "link") + "/../pods.json"
	got, err := run(t.Context(), options{mirrorList: filepath.Join(dir, "mirror.yaml"), pods: []string{pods}})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	if want := []string{"example.com/op/missing:2.0"}; !slices.Equal(got.uncovered, want) {
		t.Errorf("run() uncovered = %v, want %v", got.uncovered, want)
	}
}
