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

# =============================================================================
# Third-party catalog with gated evidence: local runner
# =============================================================================
#
# Sets up what kms-ministack-e2e.yaml sets up for this suite (mkcert TLS,
# MiniStack KMS, an ECDSA P-256 key and its PEM public key, a TLS registry and
# the aicr binary), then runs the chainsaw suite. Removes the containers and
# the generated certificate on exit, and the working directory on success.
#
# Prerequisites: docker, aws CLI, mkcert, chainsaw, go, jq, yq, oras, openssl,
# curl. `mkcert -install` may prompt for sudo the first time.
#
# Usage:
#   ./tests/chainsaw/signing/catalog-evidence-kms-ministack/run.sh
#
# Set AICR_BIN to test a prebuilt binary, CEL_WORK to choose the working
# directory, and MINISTACK_PORT to move the emulator off 4566.
# =============================================================================

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=tests/chainsaw/signing/catalog-evidence-kms-ministack/lib.sh
. "${DIR}/lib.sh"

on_exit() {
  local rc=$?
  cel_teardown
  if [ "${rc}" -eq 0 ]; then
    # Only the subdirectories lib.sh writes: CEL_WORK may be a caller's.
    rm -rf "${CEL_FLOW}" "${CEL_WORK}/setup"
    rmdir "${CEL_WORK}" 2>/dev/null || true
    cel_log "PASSED"
  else
    cel_log "FAILED (exit ${rc}); state kept in ${CEL_WORK}"
  fi
  exit "${rc}"
}

cel_require_tools docker aws mkcert chainsaw go jq yq oras openssl curl
trap on_exit EXIT

export CEL_WORK
cel_aws_env
cel_setup_tls
cel_start_ministack
cel_provision_kms_key
cel_start_registry
cel_build_aicr

cd "${CEL_ROOT}"
chainsaw test \
  --no-cluster \
  --config tests/chainsaw/chainsaw-config.yaml \
  --test-dir "${CEL_DIR}" \
  --selector 'requires=ministack'
