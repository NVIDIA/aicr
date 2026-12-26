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

// Package verifier implements `aicr evidence verify`: offline
// verification of a recipe-evidence bundle (v4 for new evidence; v1 through
// v3 stay verifiable) produced by
// `aicr validate --emit-attestation`. Six steps run:
//
//  1. Materialize — resolve the input (directory / pointer file / OCI
//     reference) to a bundle root on disk. Pointer and OCI forms pull
//     the artifact via ORAS, then discover the Sigstore Bundle attached
//     as an OCI Referrer and stage it as attestation.intoto.jsonl so
//     the signature step finds it on disk the same way it does for
//     directory input.
//  2. Signature verify — when attestation.intoto.jsonl is present,
//     sigstore-go verifies the DSSE-wrapped in-toto Statement against
//     the Sigstore trusted root (Fulcio cert chain, optional Rekor
//     entry), or, with VerifyOptions.Key, against that public key. The
//     cryptographically anchored predicate body is extracted from the
//     verified payload.
//  3. Predicate parse — use the verified predicate when the signature
//     step produced one; otherwise fall back to the unsigned
//     statement.intoto.json (self-consistency only).
//  4. Manifest hash check — sha256(manifest.json) must match
//     predicate.Manifest.Digest, and every file the manifest names
//     must match its recorded sha256. Together these transitively
//     bind every bundled file to the (now signature-anchored)
//     predicate.
//  5. Results recount — reclassify the run (ADR-034) from the verified
//     recipe and phase report bytes. Schema 1.2.0 evidence is rejected when
//     its signed requested phase set, status counts, states, expected
//     checks, result counts, verdict, run.withheld (when present),
//     run.failFast (when present and false) or stamped outcomes disagree.
//     A manifest-listed ctrf/<name>.json whose phase has no predicate entry is
//     rejected too. Older evidence only has its status counts compared, and a
//     disagreement or such a report is reported, not rejected. A recount that the context
//     ends reaches no verdict (exit 3). With VerifyOptions.StrictResults,
//     results that fail the strict results rule turn a passing verdict into
//     exit 1.
//  6. Render — Markdown / JSON; surfaces signer identity, fingerprint,
//     phase counts and recomputed states, and BOM info.
//
// The trust chain when a signature is present:
//
//	Sigstore trusted root → Fulcio cert (Rekor-logged), or the operator's key
//	  → DSSE-signed Statement
//	    → predicate.Manifest.Digest
//	      → manifest.json
//	        → every bundled file's sha256
//
// Tampering anywhere below the signature breaks the chain. The OCI
// input form adds a freshness check: the signed Statement's subject
// digest is locked to the pulled artifact's OCI manifest digest, so a
// substituted artifact paired with a stale signature fails too.
//
// See docs/design/007-recipe-evidence.md for the full trust model.
package verifier
