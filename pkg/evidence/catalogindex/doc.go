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

// Package catalogindex defines the EvidenceIndex format (ADR-034): the
// operator-supplied list of evidence bundles for recipes from third-party
// catalogs. An entry is keyed by (recipeDigest, catalog) and only points at a
// bundle; listing it grants no trust, so a consumer verifies the bundle under
// its own trust policy. It provides the read gate, validation, lookup and a
// deterministic, atomic writer.
package catalogindex
