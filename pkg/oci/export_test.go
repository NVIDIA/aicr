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

package oci

// PackageToOCILayoutForTest exposes packageToOCILayout to the external test package.
var PackageToOCILayoutForTest = packageToOCILayout

// ExtractFilesFromOCIArtifactForTest exposes extractFilesFromOCIArtifact to the
// external test package.
var ExtractFilesFromOCIArtifactForTest = extractFilesFromOCIArtifact

// ArtifactTypeForTest is the OCI artifact type of AICR artifacts.
const ArtifactTypeForTest = artifactType
