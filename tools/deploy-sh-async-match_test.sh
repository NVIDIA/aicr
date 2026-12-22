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

# Unit harness for the async-component match in the generated deploy.sh
# (pkg/bundler/deployer/helm/templates/deploy.sh.tmpl).
# Run directly: bash tools/deploy-sh-async-match_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: extracts is_async_component from the committed golden render. A
# registry deploy block with wait: false lists the component in
# ASYNC_COMPONENTS, and deploy.sh installs every listed component without
# --wait, so the match must be a whole entry: a component named like the tail
# of an async one (operator vs example-operator) keeps its --wait (#4605).
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GOLDEN="${SCRIPT_DIR}/../pkg/bundler/deployer/helm/testdata/kai_scheduler_present/deploy.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

sed -n '/^function is_async_component()/,/^}/p' "${GOLDEN}" >"${WORK}/fn.sh"
if [[ ! -s "${WORK}/fn.sh" ]]; then
    echo "FAIL: is_async_component not found in ${GOLDEN}"
    exit 1
fi

fails=0
# expect <async-list> <name> <0|1>: is_async_component's exit status.
expect() {
    local rc
    ASYNC_COMPONENTS="$1" bash -c 'set -euo pipefail; source "$1"; is_async_component "$2"' _ "${WORK}/fn.sh" "$2"
    rc=$?
    if [[ "${rc}" == "$3" ]]; then
        echo "PASS: [$1] ${2} -> ${rc}"
    else
        echo "FAIL: [$1] ${2} -> rc=${rc}, want ${3}"
        fails=$((fails + 1))
    fi
}

expect "kai-scheduler" "kai-scheduler" 0
expect "example-operator kai-scheduler" "example-operator" 0
expect "example-operator kai-scheduler" "kai-scheduler" 0
expect "example-operator kai-scheduler" "operator" 1
expect "example-operator kai-scheduler" "example" 1
expect "example-operator kai-scheduler" "kai-scheduler-post" 1
expect "kai-scheduler" "kai" 1
expect "" "kai-scheduler" 1

if [[ "${fails}" -ne 0 ]]; then
    echo "${fails} async-match case(s) failed"
    exit 1
fi
echo "All async-match cases passed"
