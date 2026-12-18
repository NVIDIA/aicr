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

package ctrf

import (
	"encoding/json"
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"aicr.run/pkg/defaults"
	"aicr.run/pkg/digestform"
	"aicr.run/pkg/k8s/pod"
	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
)

// PodImage is one image a check ran or planned to run.
type PodImage struct {
	// Image is the reference the pod spec named, or the planned reference
	// when no pod was read.
	Image string `json:"image"`
	// Digest is the registry digest, such as sha256:<hex>, from the
	// container's imageID. Depending on the container runtime it is the image
	// index digest or the platform manifest digest, so it identifies one image
	// only together with Platform. It is empty when no container status
	// shows a registry digest for Image's repository.
	Digest string `json:"digest"`
	// Platform is the os/arch, with optional variant, that the image's own
	// process reported running as. It is empty when the process's output was
	// not read, or reported none or conflicting ones.
	Platform string `json:"platform,omitempty"`
}

var platformPattern = regexp.MustCompile(`^[a-z0-9_]{1,32}/[a-z0-9_]{1,32}(/[a-z0-9]{1,16})?$`)

// ValidPlatform reports whether s has the os/arch form, with an optional
// variant, and bounded segment lengths. It checks only the form, not whether
// the platform exists.
func ValidPlatform(s string) bool {
	return platformPattern.MatchString(s)
}

// PlatformLines folds the PlatformLinePrefix payloads of one process's output.
// A process reports one platform, so lines naming two different platforms are
// a conflict and leave the platform unknown. The zero value has seen no line.
type PlatformLines struct {
	platform string
	conflict bool
}

// Add folds the payload of one PlatformLinePrefix line. A payload that is not
// a JSON string with the os/arch form is logged and ignored. Every line after
// a conflict is ignored.
func (p *PlatformLines) Add(payload string) {
	if p.conflict {
		return
	}
	var got string
	if err := json.Unmarshal([]byte(payload), &got); err != nil {
		slog.Warn("dropping malformed platform sentinel", "error", err)
		return
	}
	if !ValidPlatform(got) {
		// Quoted and capped, since a relayed line can carry control bytes
		// and any length to the operator's terminal.
		slog.Warn("dropping platform sentinel without the os/arch form",
			"platform", strconv.Quote(got[:min(len(got), defaults.ValidatorMaxStdoutLineLength)]))
		return
	}
	switch p.platform {
	case "":
		p.platform = got
	case got:
	default:
		slog.Warn("image process reported conflicting platforms; recording none",
			"first", p.platform, "second", got)
		p.platform, p.conflict = "", true
	}
}

// Platform returns the platform every valid line named, or "" when there was
// none or the lines conflicted.
func (p *PlatformLines) Platform() string { return p.platform }

// ReportedPlatform returns the platform on the first line of logs, or "" when
// that line is not a valid PlatformLinePrefix line. Later lines are ignored
// because the process prints its platform before any output it relays, which
// can carry PlatformLinePrefix lines of its own.
func ReportedPlatform(logs string) string {
	first, _, _ := strings.Cut(logs, "\n")
	payload, ok := strings.CutPrefix(first, PlatformLinePrefix)
	if !ok {
		return ""
	}
	var p PlatformLines
	p.Add(payload)
	return p.Platform()
}

// Valid reports whether r.Image is at most defaults.ValidatorMaxImageRefLength
// characters and parses as an image reference, r.Digest is empty or a digest
// digestform.IsAccepted accepts, and r.Platform is empty or has the
// os/arch[/variant] form.
func (r PodImage) Valid() bool {
	if len(r.Image) > defaults.ValidatorMaxImageRefLength {
		return false
	}
	if _, err := reference.ParseNormalizedNamed(r.Image); err != nil {
		return false
	}
	if r.Digest != "" && !digestform.IsAccepted(r.Digest) {
		return false
	}
	return r.Platform == "" || ValidPlatform(r.Platform)
}

// ContainerImage returns the image and registry digest of p's container named
// containerName, leaving Platform for the caller. It returns false when p is
// nil or has no such container with an image. Digest is empty when the
// container's status shows no sha256 registry digest for the image's
// repository.
func ContainerImage(p *corev1.Pod, containerName string) (PodImage, bool) {
	if p == nil {
		return PodImage{}, false
	}
	var img PodImage
	for _, c := range p.Spec.Containers {
		if c.Name == containerName {
			img.Image = c.Image
			break
		}
	}
	if img.Image == "" {
		return PodImage{}, false
	}
	if cs, ok := pod.ContainerStatus(p, containerName); ok {
		img.Digest = registryDigest(img.Image, cs.ImageID)
	}
	return img, true
}

// registryDigest returns the registry digest in a container status imageID
// for image, ignoring a runtime scheme prefix such as docker-pullable://. It
// returns "" when imageID names no registry manifest, as a bare sha256:<hex>
// local image ID does, names a repository other than image's, or carries a
// digest that is not sha256.
//
// It reports only sha256 although Valid accepts more. A validator image
// writes these records for an orchestrator that may be older, and an older
// Valid drops a record with any other digest, so its image would go
// unchecked by the publication guard rather than reported as unverified.
func registryDigest(image, imageID string) string {
	if _, rest, ok := strings.Cut(imageID, "://"); ok {
		imageID = rest
	}
	at := strings.LastIndex(imageID, "@")
	if at <= 0 || !digestform.IsSHA256(imageID[at+1:]) {
		return ""
	}
	// An image loaded onto the node without a registry can carry a digest
	// under a runtime-generated name, such as docker.io/library/import-<date>.
	got, err := reference.ParseNormalizedNamed(imageID[:at])
	if err != nil {
		return ""
	}
	want, err := reference.ParseNormalizedNamed(image)
	if err != nil || got.Name() != want.Name() {
		return ""
	}
	return imageID[at+1:]
}
