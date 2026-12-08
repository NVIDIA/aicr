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
#
# Hermetic tests for unscheduled-pods.sh. kubectl is a stub that serves a
# fixture pod list.

set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
command -v jq >/dev/null 2>&1 || { echo "FAIL: jq is not on PATH" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/unscheduled-pods-test.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT
fails=0
ran=0
pass() { ran=$((ran + 1)); echo "  ok   $1"; }
fail() { ran=$((ran + 1)); echo "FAIL: $1" >&2; fails=$((fails + 1)); }

# shellcheck source=tests/e2e/lib/unscheduled-pods.sh
. "${SCRIPT_DIR}/unscheduled-pods.sh"

# kubectl serves WORK/pods.json for `get pods -A -o json`, and fails when the
# file is absent, as a failed list would.
kubectl() {
  local args="$*"
  [[ ${args} == *"--request-timeout="* ]] || { echo "kubectl called without --request-timeout" >&2; return 1; }
  [[ ${args} == *"get pods -A -o json"* ]] || { echo "unexpected kubectl call: ${args}" >&2; return 1; }
  cat "${WORK}/pods.json"
}

# pod <namespace/name> <PodScheduled status|none> [message] prints one pod.
pod() {
  local ns=${1%%/*} name=${1#*/} status=$2 message=${3:-}
  if [[ ${status} == none ]]; then
    jq -n --arg ns "${ns}" --arg name "${name}" '{metadata: {namespace: $ns, name: $name}, status: {phase: "Pending"}}'
  else
    jq -n --arg ns "${ns}" --arg name "${name}" --arg s "${status}" --arg m "${message}" \
      '{metadata: {namespace: $ns, name: $name}, status: {phase: "Pending",
        conditions: [{type: "PodScheduled", status: $s, reason: "Unschedulable", message: $m},
                     {type: "Ready", status: "False"}]}}'
  fi
}

# pods <pod JSON>... writes the fixture list.
pods() { jq -s '{items: .}' >"${WORK}/pods.json"; }

# run_case <name> <want-rc> <want-stderr-substring|-> [unwanted-stderr-substring]
run_case() {
  local name=$1 want_rc=$2 want=$3 unwanted=${4:-} rc err
  err=$(unscheduled_pods_report test-ctx 2>&1 >/dev/null)
  rc=$?
  if [[ ${rc} != "${want_rc}" ]]; then
    fail "${name}: want rc=${want_rc}, got rc=${rc}; stderr: ${err}"
  elif [[ ${want} != - && ${err} != *"${want}"* ]]; then
    fail "${name}: stderr does not contain '${want}': ${err}"
  elif [[ ${want} == - && -n ${err} ]]; then
    fail "${name}: want no output, got: ${err}"
  elif [[ -n ${unwanted} && ${err} == *"${unwanted}"* ]]; then
    fail "${name}: stderr should not contain '${unwanted}': ${err}"
  else
    pass "${name}"
  fi
}

{ pod nvsentinel/fault-remediation False "0/1 nodes are available: 1 Insufficient cpu."
  pod nvsentinel/labeler True; } | pods
run_case "an unschedulable pod is listed with the scheduler's message" 1 \
  "nvsentinel/fault-remediation: 0/1 nodes are available: 1 Insufficient cpu." "labeler"

{ pod nvsentinel/fault-remediation False "0/1 nodes are available: 1 Insufficient cpu."
  pod nvsentinel/syslog-health-monitor-regular-x False "0/1 nodes are available: 1 Insufficient cpu."; } | pods
run_case "every unschedulable pod is listed, each on its own indented line" 1 \
  "  nvsentinel/syslog-health-monitor-regular-x: 0/1"

{ pod nvsentinel/pod-device-mapper-x True
  pod nvsentinel/fault-quarantine none; } | pods
run_case "a placed pod still starting and a pod not yet considered are not reported" 0 -

pods </dev/null
run_case "an empty pod list passes" 0 -

rm -f "${WORK}/pods.json"
run_case "a failed pod list fails" 1 "could not list pods to check scheduling"

printf 'not json' >"${WORK}/pods.json"
run_case "an unparsable pod list fails" 1 "could not list pods to check scheduling"

echo "${ran} cases, ${fails} failed"
[[ ${fails} -eq 0 ]]
