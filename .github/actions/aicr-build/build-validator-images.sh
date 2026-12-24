#!/usr/bin/env bash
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

set -euo pipefail

VALIDATOR_PHASES="${VALIDATOR_PHASES:-}"
if [[ -n "${VALIDATOR_PHASES}" ]]; then
  if [[ "${VALIDATOR_PHASES}" == "none" ]]; then
    echo "Skipping validator builds (validator_phases=none)"
    exit 0
  fi
  PHASES="${VALIDATOR_PHASES}"
else
  # Default: build all phases (backwards compatible).
  PHASES="deployment,performance,conformance,scale"
fi

: "${KIND_CLUSTER_NAME:?KIND_CLUSTER_NAME must be set}"

TARGET_ARCH="$(go env GOARCH)"
VALIDATOR_PHASES="${PHASES}" VALIDATOR_ARCHES="${TARGET_ARCH}" \
  ./tools/build-validator-binaries

for phase in ${PHASES//,/ }; do
  # The requirement is the Dockerfile's, not every phase's: a build whose
  # Dockerfile copies testdata fails late and obscurely without it, while a
  # phase that ships none (scale) has nothing to miss.
  if [[ -f "validators/${phase}/Dockerfile" ]] &&
    grep -q "COPY validators/${phase}/testdata" "validators/${phase}/Dockerfile" \
    && [[ ! -d "validators/${phase}/testdata" ]]; then
    echo "::error::validators/${phase}/Dockerfile copies validators/${phase}/testdata, which is missing"
    exit 1
  fi
  docker build --build-arg "TARGETARCH=${TARGET_ARCH}" \
    -t "ko.local/aicr-validators/${phase}:latest" \
    -f "validators/${phase}/Dockerfile" .
  timeout 600 kind load docker-image "ko.local/aicr-validators/${phase}:latest" --name "${KIND_CLUSTER_NAME}" || {
    echo "::warning::kind load attempt 1 failed for ko.local/aicr-validators/${phase}:latest, retrying..."
    timeout 600 kind load docker-image "ko.local/aicr-validators/${phase}:latest" --name "${KIND_CLUSTER_NAME}"
  }
done
