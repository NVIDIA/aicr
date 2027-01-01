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

package defaults

const (
	// ProbeImage is the multi-arch (amd64+arm64) toolbox used by validator
	// probe Pods. busybox provides /bin/sh, grep, ls, sleep in ~2 MB. The
	// name is fully qualified because CRI-O in enforcing short-name mode
	// (OKE) rejects a bare name that more than one search registry serves.
	ProbeImage = "docker.io/library/busybox:1.37"

	// PythonProbeImage is the multi-arch image for validator probe workloads
	// that serve HTTP (the HPA metric server and the AI service metrics
	// stub): /bin/sh plus python3's standard-library http.server, as the
	// kubernetes-sigs/ai-conformance tests use. Fully qualified for the
	// same short-name reason as ProbeImage.
	PythonProbeImage = "docker.io/library/python:3.13-alpine"
)

// DynamoImageRepository and DynamoRuntimeImageTag locate the Dynamo runtime
// images the inference-perf validator and the dynamo-snapshot-restore
// conformance check run. Both tag them with the recipe's dynamo-platform
// version and fall back to DynamoRuntimeImageTag when the recipe's ref carries
// none. DynamoRuntimeImageTag must equal the
// dynamo-platform chart version in recipes/registry.yaml, as enforced by
// make check-dynamo-runtime-image.
const (
	DynamoImageRepository = "nvcr.io/nvidia/ai-dynamo"
	DynamoRuntimeImageTag = "1.6.2"
)

// NICDaemonImageVersion and NICDaemonImageDigest pin the image the NIC
// configuration daemon bootstrap runs. NICDaemonImageVersion must equal
// k8s-launch-kit's default Network Operator component version, which the
// bootstrap checks, so a module bump cannot keep running the previous
// release's digest.
const (
	NICDaemonImageVersion = "network-operator-v26.10.0"
	NICDaemonImageDigest  = "sha256:77437fd7b9b6737b811d639266d77e46b50527fda192c6dd0d639fe0cb0468a4"
)
