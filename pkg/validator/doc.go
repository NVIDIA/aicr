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

// Package validator evaluates a recipe's constraints and validation checks
// against a cluster snapshot and the live cluster.
//
// The validator runs in two phases:
//
//  1. Readiness pre-flight: top-level constraint expressions, plus any
//     declared under validation.readiness.constraints, are evaluated
//     against the snapshot inline (no cluster access required). A malformed
//     expression fails closed so misconfigured rules cannot masquerade as
//     passing. A scale run skips it.
//
//  2. In-cluster checks: each declared check is materialized as a
//     short-lived Kubernetes Job. RBAC (ServiceAccount + a per-run
//     ClusterRoleBinding to the built-in cluster-admin ClusterRole) is
//     provisioned via server-side apply under the "aicr" field manager
//     so concurrent validators converge on a single owner, unless
//     WithServiceAccountName names an administrator-provisioned
//     ServiceAccount, in which case the run creates no RBAC and verifies
//     that ServiceAccount's cluster-admin grant instead. Job logs and
//     exit codes are aggregated into a CTRF-formatted report.
//
// The explicit-only scale phase (ADR-033) takes a different route through
// both: PreflightScale resolves its whole contract offline — the recipe's opt-in, the catalog entry, its
// disruptive targets and its timeout envelope — before any cluster call.
// Its Jobs mount no snapshot, and the load a scenario generates lives in
// run-owned namespaces reclaimed after each scenario, or by aicr sweep.
//
// Test isolation is mandatory: callers operating without cluster credentials
// must pass WithNoCluster(true) (or --no-cluster on the CLI). In that mode
// constraint evaluation still runs, but RBAC creation and Job deployment
// are skipped and each check is reported as "skipped - no-cluster mode".
//
// Subpackages:
//   - catalog: built-in validation check catalog
//   - ctrf: Common Test Report Format emitter
//   - derive: catalog-derived check inputs
//   - job: Job lifecycle, RBAC, and result extraction
//   - labels: standard label/annotation set applied to validator resources
//   - sweep: label-based reclaim of orphaned per-run resources
//   - v1: Validation YAML schema and decoders
//
// Shared constraint extraction helpers live in the top-level pkg/constraints
// package, not under validator.
package validator
