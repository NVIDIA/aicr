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

// Package catalogevidence decides whether a recipe from a third-party catalog
// has evidence that passes under the caller's trust policy (ADR-034).
//
// The caller admits the catalog first and passes its name and the policy rule
// that admitted it. [Require] looks up the EvidenceIndex entries for the
// recipe's v4 digest and that name, verifies each bundle pinned by its digest
// under the rule's evidence signers, and admits the recipe on the first entry
// that passes. [VerifyEntry] applies the same checks to one entry.
//
// An entry passes when the verifier's recomputed outcome, not the predicate's
// own report, shows all of the following:
//   - predicate schema 1.2.0 or later;
//   - a signed bundle that verifies with exit 0;
//   - verdict demonstrated;
//   - no withheld check;
//   - every phase the bundled recipe declares, demonstrated or observed;
//   - the resolved recipe's v4 digest, when one is given.
//
// The index only points at bundles, so listing an entry grants no trust.
package catalogevidence
