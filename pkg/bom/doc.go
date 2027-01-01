// Copyright (c) 2026, NVIDIA CORPORATION.  All rights reserved.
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

// Package bom builds CycloneDX 1.6 software bills-of-materials describing the
// container images AICR can deploy.
//
// It exposes the reusable pieces of the BOM pipeline:
//
//   - ExtractImagesFromYAML walks rendered Helm output (or any K8s manifest
//     bundle) and returns the unique sorted set of scalar `image:` references
//     plus recognized structured `image:` and `scalingPodImage:` descriptors,
//     and the tagged or digested references a container passes to its
//     process as a whole `args`, `command` or `env` value, or as the part
//     after the first "=" in an `args` or `command` element that starts with
//     "-". Shell commands are not parsed, so a reference inside one is not
//     returned. Such a reference is returned when its registry host contains
//     a "." or is "localhost", either with an optional port, and its tag is
//     not a Kubernetes taint effect such as NoSchedule.
//     Invalid members in a recognized descriptor return an error rather than
//     silently producing an incomplete inventory.
//   - ExtractImageSetFromYAML does the same but keeps operator-built driver
//     descriptors apart, and DriverImage.Qualify completes their tag with the
//     node OS (and architecture) the operator appends.
//   - ExtractImageSitesFromYAML returns the images other than drivers by
//     the site they are found at, with the lists that place each site by
//     position.
//   - ExtractContainerImagesFromYAML returns only the images of the
//     containers and init containers of core workload objects, such as a
//     Deployment or a Job.
//   - ParseImageRef splits a container image string into registry, repository,
//     tag, and digest components.
//   - ParseDeclaredImages reads a component's images.yaml, the images its
//     operator launches that no render shows, recorded against the chart
//     version, the vendored operator image or the component value and operator
//     version they were read for, and, when recorded for a chart version, the
//     images its chart renders by tag, each with the values paths that pin it
//     or the upstream issue that blocks pinning it. A launched image may
//     record its pin the same way, except on a manifests or values entry,
//     which takes no pins. An image of a chart version may name the chart
//     value that turns on what deploys it.
//     GateOn reports whether that value is on, and GateValues gives the
//     values that turn it on.
//     DeclaredImage.PinnableImage and RenderedImage.PinnableImage give either
//     kind as a PinnableImage, whose PinValues gives the values that pin it to
//     a digest.
//   - IndexRenderedContainers indexes the containers of rendered YAML, and
//     DeclaredImage.Resolve rebuilds a declared image's reference from them
//     with its template.
//   - CombineDeclaredImages combines AICR's images.yaml of a component with a
//     user's own, and picks the operator blocks that apply to what a render
//     deploys.
//   - BuildBOM assembles a CycloneDX 1.6 document from per-component image
//     surveys, modeling AICR as the root component, each AICR component
//     (gpu-operator, network-operator, ...) as an `application`, and each
//     unique image as a `container`. The dependency graph wires AICR to its
//     components and each component to its images.
//   - WriteMarkdown emits a stable human-readable summary suitable for docs.
//
// Two callers are anticipated:
//
//   - tools/bom — the repo-wide image inventory tool driven by
//     recipes/registry.yaml.
//   - pkg/bundler (planned) — per-bundle SBOM emitted alongside the Helm
//     install scripts produced by `aicr bundle`.
package bom
