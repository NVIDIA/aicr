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

// Package catalog provides signing and verification for the AICR recipe
// catalog (registry.yaml + validators/catalog.yaml). It reuses the
// pkg/bundler/attestation and pkg/bundler/verifier primitives so catalog
// attestations are structurally identical to bundle attestations — same
// Sigstore bundle format, same SLSA predicate, different buildType URI
// (https://aicr.run/recipe-catalog/v1).
//
// Sign computes a deterministic SHA-256 over the merged catalog content,
// builds an in-toto statement, and delegates to an attestation.Attester
// (keyless OIDC in CI, NoOpAttester in tests).
//
// Verify recomputes the same digest and calls
// verifier.VerifyBinaryAttestation so the consumer gets the same identity-
// pinned verification path used for binary attestations.
//
// VerifyArtifact checks a catalog published as an OCI artifact before
// extracting it: a catalog statement attached as a referrer must verify
// against the built-in nvidia rule or the caller's trust policy rule for the
// artifact's repository, and the extracted catalog must declare the name that
// rule admits. With a policy, or with Enforce set, a catalog that fails either
// check is refused. With neither, it is still extracted and returned with
// Admitted false and the reason in Warnings, so such a caller must inspect
// both. ContentDigest is the extracted tree's standalone identity.
package catalog
