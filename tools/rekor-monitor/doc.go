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

// Command rekor-monitor is AICR's transparency-log monitor for the release
// signer, running against Rekor v2.
//
// # Why this exists (and not the upstream reusable workflow)
//
// AICR opted into Rekor v2 early (NVIDIA/aicr#1650) via the separate
// signing_config_rekor_v2.v0.2.json TUF target; Sigstore's default signing
// config (signing_config.v0.2.json) lists only Rekor v1. Before
// sigstore/rekor-monitor#1118 the upstream monitor read only the default
// config, so a v2 shard URL fell through to its v1 client and failed. From
// #1118 on it reads the v2 target first, but it still has no release
// allowlist (--known-tags-file), no identity scan that resumes across runs and
// reports degraded when it stops converging, and no classification that lets
// the workflow page only on a security signal.
//
// This tool adds those, reads the v2 signing config AICR signs against
// (pkg/trust), and reuses the upstream rekor-monitor *library* packages for the
// security-critical work (tile-based consistency proofs and identity search),
// so we do not reimplement transparency-log verification. See
// docs/contributor/maintaining.md for the operator-facing version.
//
// # Structure
//
// The work splits into three cohesive pieces:
//   - checkpointStore (checkpoint.go) owns the cursor: restore it from the
//     fetched artifact zip, read the last checkpoint, write the new one. It also
//     persists a scan-progress companion so a large identity-scan backlog is
//     caught up in bounded slices across several runs (observe advances the
//     signed checkpoint only once the scan reaches head) instead of re-scanning
//     and timing out on the whole window every pass, plus a scan-trend companion
//     so a catch-up that never converges (the log outpacing the scan) degrades
//     loudly rather than reporting clean forever.
//   - monitor (monitor.go) owns the resolved v2 shards and the watched identity,
//     and exposes the two checks: checkConsistency and scanIdentity.
//   - outcome (monitor.go) carries the result of one pass so run() can report it
//     and decide the exit status separately from the monitoring mechanics.
//
// run() (main.go) is the orchestration: restore -> resolve -> read ->
// consistency -> identity -> persist -> report. It is a single-shot job (run
// once, exit). realMain classifies a failure and maps it to an exit code so the
// workflow can distinguish a security signal from infrastructure noise: 0 clean,
// 1 security (tamper = a failed consistency proof, or identity = an entry under
// the release identity for a tag with no corresponding release), 3 operational
// (transport/timeout/setup, retried a few times first) or degraded (the identity
// catch-up is not converging -- a completed but non-security failure, not
// retried), 2 a pre-run input error (invalid arguments or an unreadable
// --known-tags-file). On a completed run (exit 0/1/3) it prints a
// CLASSIFICATION=<value> line for the workflow to
// branch on; a pre-run input error (exit 2) returns before the run and prints
// none. Identity matches for known release tags are suppressed via
// --known-tags-file.
package main
