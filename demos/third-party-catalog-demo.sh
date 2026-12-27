#!/bin/bash
# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# third-party-catalog-demo.sh — guided walkthrough of a recipe catalog published
# by someone other than AICR, gated on signed evidence:
#
#   Partner:   publish + KMS-sign the catalog, sign evidence, index it
#   Consumer:  aicr recipe verify-catalog
#              aicr recipe --require-catalog-evidence --evidence-index --policy
#
# It runs on one machine with no cloud account and no cluster: MiniStack's KMS
# holds the signing key and a local TLS registry holds every artifact. The setup
# and each step are the cel_* functions of the CI suite in
# tests/chainsaw/signing/catalog-evidence-kms-ministack/lib.sh, so a step that
# stops behaving as described fails the demo. See demos/third-party-catalog.md
# and ADR-034.
#
# Linux only: a catalog directory is pinned by a content digest that AICR
# computes only on a case-sensitive filesystem.
#
# Needs: docker, aws, mkcert, go, jq, yq, oras, openssl, curl, base64.
# `mkcert -install` may prompt for sudo the first time.
#
# Usage:  ./demos/third-party-catalog-demo.sh
#
# All configuration is via environment variables; every knob has a default:
#
#   AICR_BIN=/path/to/aicr    aicr binary (default: built from this checkout)
#   CEL_WORK=<dir>            working directory, kept after the run
#                             (default: ${TMPDIR:-/tmp}/aicr-third-party-catalog-demo)
#   CEL_CERT_DIR=<dir>        localhost certificate, removed on exit
#                             (default: ~/.aicr-third-party-catalog-demo-tls)
#   MINISTACK_PORT=4566       host port of the KMS emulator
#   DEMO_NO_PAUSE=1           unattended: skip all the "Press Enter" prompts
#   NO_COLOR=1                disable ANSI color

set -euo pipefail

# --- configuration -----------------------------------------------------------

# Names of its own, so a run does not replace or remove what the CI suite's
# local runner started.
CEL_WORK="${CEL_WORK:-${TMPDIR:-/tmp}/aicr-third-party-catalog-demo}"
CEL_CERT_DIR="${CEL_CERT_DIR:-${HOME}/.aicr-third-party-catalog-demo-tls}"
CEL_MINISTACK_CONTAINER="${CEL_MINISTACK_CONTAINER:-aicr-demo-catalog-ministack}"
CEL_REGISTRY_CONTAINER="${CEL_REGISTRY_CONTAINER:-aicr-demo-catalog-registry}"

# --- presentation helpers -----------------------------------------------------

if [ -t 1 ] && [ -z "${NO_COLOR:-}" ]; then
  BOLD=$'\033[1m'; DIM=$'\033[2m'; CYAN=$'\033[36m'; GREEN=$'\033[32m'
  YELLOW=$'\033[33m'; RED=$'\033[31m'; RESET=$'\033[0m'
else
  BOLD=''; DIM=''; CYAN=''; GREEN=''; YELLOW=''; RED=''; RESET=''
fi

STEP=0

banner() {
  STEP=$((STEP + 1))
  printf '\n%s========================================================================%s\n' "$CYAN" "$RESET"
  printf '%sSTEP %s: %s%s\n' "$BOLD" "$STEP" "$1" "$RESET"
  printf '%s========================================================================%s\n' "$CYAN" "$RESET"
}

note() { printf '%s%s%s\n' "$DIM" "$1" "$RESET"; }

# pause reads from the terminal directly so it works even when stdin is piped.
pause() {
  local prompt="${1:-Press Enter to continue...}"
  if [ "${DEMO_NO_PAUSE:-0}" = "1" ]; then return 0; fi
  printf '\n%s▶ %s%s ' "$YELLOW" "$prompt" "$RESET"
  if [ -r /dev/tty ]; then read -r _ </dev/tty; else read -r _ || true; fi
}

# run echoes the command, then runs it with output streaming to the terminal.
run() {
  printf '\n%s$ %s%s\n' "$GREEN" "$*" "$RESET"
  "$@"
}

die() {
  printf '%sERROR: %s%s\n' "$RED" "$1" "$RESET" >&2
  exit 1
}

# --- preflight ----------------------------------------------------------------

[ "$(uname -s)" = Linux ] ||
  die "this demo runs on Linux only (found $(uname -s)): a \"dir\" catalog digest needs a case-sensitive filesystem, and macOS volumes are case-insensitive by default."

missing=()
for tool in docker aws mkcert go jq yq oras openssl curl base64; do
  command -v "$tool" >/dev/null 2>&1 || missing+=("$tool")
done
[ "${#missing[@]}" -eq 0 ] || die "missing required tools: ${missing[*]}"
docker info >/dev/null 2>&1 || die "docker is installed but its daemon is not reachable"

LIB_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../tests/chainsaw/signing/catalog-evidence-kms-ministack" && pwd)"
# shellcheck source=tests/chainsaw/signing/catalog-evidence-kms-ministack/lib.sh
. "${LIB_DIR}/lib.sh"

PARTNER="${CEL_FLOW}/partner"
CONSUMER="${CEL_FLOW}/consumer"
INDEX="${CONSUMER}/idx.yaml"
POLICY="${CONSUMER}/policy.yaml"

# === FRAME ====================================================================

banner "Why this matters"
note "AICR can resolve recipes from a catalog that someone else publishes. A signature"
note "on that catalog says who published it, not that its recipes were validated."
note "With --require-catalog-evidence, a recipe from such a catalog is returned only"
note "when an evidence index holds signed validation evidence for that exact recipe,"
note "and the evidence verifies under your own trust policy."
pause

# === TELL =====================================================================

banner "What we'll do"
note "Setup:    local KMS (MiniStack), local TLS registry, aicr build"
note "Partner:  publish and sign the catalog '${CEL_CATALOG_NAME}'"
note "Consumer: verify it, pin it, resolve the partner recipe"
note "Partner:  sign validation evidence; index it"
note "Consumer: run the gate, which admits the recipe; then see one refusal"
note ""
note "Heads-up: the first run pulls two images and compiles aicr, and mkcert may"
note "ask for sudo. Containers and the certificate are removed on exit."
pause

# === SHOW =====================================================================

banner "Setup"
note "A localhost certificate, a KMS emulator with one ECDSA P-256 key, and a registry."
note "The evidence in this demo is generated test data, not the result of a cluster run."
pause "Press Enter to start the local services"
trap cel_teardown EXIT
cel_aws_env
cel_setup_tls
cel_start_ministack
cel_provision_kms_key
cel_start_registry
cel_build_aicr
cel_flow_reset

banner "Partner: publish and sign the catalog"
note "The catalog is packaged, pushed, and its manifest digest signed with the KMS key."
note "No transparency-log entry is written, so no public Sigstore service is involved."
pause
run ls -R "${CEL_CATALOG_SRC}"
cel_publish_catalog
run cat "${PARTNER}/publish.json"

banner "Consumer: verify the catalog by digest"
note "The consumer's policy names who may sign catalog '${CEL_CATALOG_NAME}' from that repository."
pause
cel_verify_catalog_ref
run cat "${POLICY}"

banner "Consumer: pull the catalog and pin its content"
note "The policy gains a 'dir' rule: it pins the pulled directory's content digest,"
note "and its 'evidence' block names who may sign this catalog's evidence."
pause
cel_pull_catalog
run cat "${POLICY}"

banner "Resolve the partner recipe"
note "The partner catalog is layered over the embedded one. This recipe declares the"
note "deployment and conformance phases, so its evidence must cover both."
pause
cel_resolve_recipe
run yq '{"catalog": .metadata.catalog, "phases": (.validation | keys), "components": [.componentRefs[].name]}' \
  "${CONSUMER}/recipe.yaml"

banner "Partner: sign and push the evidence"
note "Two bundles for that recipe: 'good', where every declared check passed, and"
note "'withheld', where one conformance check was skipped."
pause
cel_gen_bundles
cel_publish_evidence good
cel_publish_evidence withheld

banner "Partner: index the evidence"
note "The partner builds the index in its CI, under its own policy: 'evidence index add'"
note "verifies the bundle before it lists it. The index holds pointers pinned by digest,"
note "and the consumer's gate verifies each one again under the consumer's policy."
pause
run cat "${PARTNER}/policy.yaml"
cel_index_add "${INDEX}" good
run cat "${INDEX}"

banner "Consumer: the gate admits the recipe"
note "Same resolve command as before, now with the gate on, under the consumer's policy."
pause
cel_expect_admission "${INDEX}" "${POLICY}" good
run cat "${CONSUMER}/gate.log"

banner "Consumer: the gate refuses incomplete evidence"
note "'index add' does not list the 'withheld' bundle, so we point a copy of the"
note "index at it by hand. The gate verifies the bundle itself: expect exit 4."
pause
WITHHELD_INDEX="${CONSUMER}/idx-withheld.yaml"
cel_index_with_bundle "${INDEX}" withheld "${WITHHELD_INDEX}"
run cat "${WITHHELD_INDEX}"
note "Same gate command as above, with --evidence-index idx-withheld.yaml:"
cel_expect_gate_refusal "${WITHHELD_INDEX}" "${POLICY}" "verdict incomplete, want demonstrated"
note "No recipe was written."

# === CLOSE ====================================================================

banner "Done"
note "The partner's recipe was returned with evidence that verified, and refused"
note "with evidence that did not cover every declared check."
note "Files from this run: ${CEL_FLOW}"
note "Page: demos/third-party-catalog.md   ADR: docs/design/034-validation-results-and-evidence-trust.md"
note "Related: demos/evidence-demo.sh"
