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

// Package assess builds the image inventory an assessment of a resolved
// recipe stands on: every image the recipe deploys, the components that use
// it, the platforms the recipe's nodes need, the digest each reference names
// and the platforms each digest publishes (#4599).
//
// Coverage is reported rather than assumed. An image without a digest, a
// required platform the image does not publish, a platform list that could
// not be read and a component whose discovery recorded a warning each leave
// the assessment incomplete, so a filter or a failed chart render can never
// read as a complete inventory.
//
// The package runs no scanner. It answers what a scan must cover and which
// digest a scan result has to match.
package assess
