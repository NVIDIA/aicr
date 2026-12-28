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

// Artifact input and retained catalog bounds apply before publishing a provider.
const (
	ArtifactDocumentBytes    = 8 << 20
	ArtifactDocumentDepth    = 32
	ArtifactInventoryEntries = 10000
	ArtifactNameLength       = 128
	ArtifactChartTagBytes    = 128
	ArtifactCatalogBytes     = 128 << 20
	ArtifactCatalogFiles     = 20000
)

// Image assessment input bounds: the size of one scanner result, the number
// of results one assessment reads, and the size of an earlier assessment it
// reuses digests from.
const (
	ScanResultBytes      = 512 << 20
	ScanResultFiles      = 10000
	ImageAssessmentBytes = 128 << 20
)

// MaxTrustPolicyBytes bounds one EvidenceTrustPolicy document.
const MaxTrustPolicyBytes int64 = 1 << 20

// MaxEvidenceIndexBytes bounds one EvidenceIndex document.
const MaxEvidenceIndexBytes int64 = 1 << 20
