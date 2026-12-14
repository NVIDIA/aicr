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
# Shared by the Kind E2E lanes. Sourcing it defines functions only. Needs
# kubectl and jq on the host.
#
# A pod the scheduler rejects stays Pending, and a lane that waits on it fails
# only when its rollout times out, often on a different workload each run
# (#4220). Listing the rejected pods with the scheduler's message names the
# cause: insufficient CPU or memory, a node selector or taint, a host port.

UNSCHEDULED_PODS_REQUEST_SECONDS=30

# unscheduled_pods_report <context> prints to stderr every pod the scheduler
# could not place, with its message, and returns 1 if there is one. It also
# returns 1 if the pods cannot be listed. A pod already placed and still
# starting, for example pulling its image, is not reported.
unscheduled_pods_report() {
  local ctx="$1" pods line
  pods=$(kubectl --context "${ctx}" get pods -A -o json \
    --request-timeout="${UNSCHEDULED_PODS_REQUEST_SECONDS}s" | jq -r '.items[] |
    (.status.conditions // [] | map(select(.type == "PodScheduled" and .status == "False")) | first) as $c |
    select($c != null) | "\(.metadata.namespace)/\(.metadata.name): \($c.message // $c.reason)"') || {
    echo "could not list pods to check scheduling" >&2
    return 1
  }
  [[ -z "${pods}" ]] && return 0
  echo "Pods the scheduler could not place:" >&2
  while IFS= read -r line; do printf '  %s\n' "${line}"; done <<<"${pods}" >&2
  return 1
}
