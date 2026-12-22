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
# UAT teardown cleanup for EKS managed node groups that Terraform does not own
# (issue #4609).
#
# A bring-up can create a node group in AWS without recording it in Terraform
# state: CreateNodegroup answered 409 "NodeGroup already exists" on the first
# apply of aicr-uat-50231520969, so state never held it. Every later destroy
# then deletes what state knows and fails at DeleteCluster with "Cluster has
# nodegroups attached", and at the node IAM role with AccessDenied on
# iam:RemoveRoleFromInstanceProfile for the instance profile EKS created for
# that node group. Deleting the node group removes that instance profile too,
# so both errors clear and the next destroy attempt succeeds.
#
# Run it only between destroy attempts for a cluster that is being torn down:
# it deletes EVERY node group still attached to the named cluster, tracked or
# not, which is correct only when the cluster itself is going away.
#
# Usage:
#   AWS_REGION=us-east-1 ./uat-aws-cleanup-nodegroups.sh <cluster-name>
#
# Best-effort and always exits 0 once its arguments are valid: the
# terraform-destroy retry remains the source of truth for teardown.
set -uo pipefail

CLUSTER="${1:-}"

if [[ -z "${CLUSTER}" ]]; then
  echo "Usage: $0 <cluster-name>" >&2
  exit 2
fi
: "${AWS_REGION:?Set AWS_REGION}"

# Same guard as uat-aws-cleanup-lb.sh: the name is passed straight to the EKS
# API, and EKS cluster names are [A-Za-z0-9-] anyway.
if ! [[ "${CLUSTER}" =~ ^[A-Za-z0-9][A-Za-z0-9-]*$ ]]; then
  echo "refusing to run: invalid cluster name '${CLUSTER}' (want ^[A-Za-z0-9][A-Za-z0-9-]*\$)" >&2
  exit 2
fi

# Seconds to wait for the deletions to finish. A managed node group usually
# deletes in 5-10 minutes. Kept bounded because the per-run teardown has little
# headroom under the uat-aws job cap; an unfinished delete is picked up by the
# next destroy attempt or the next janitor run.
NODEGROUP_DELETE_TIMEOUT="${NODEGROUP_DELETE_TIMEOUT:-600}"
NODEGROUP_POLL_INTERVAL="${NODEGROUP_POLL_INTERVAL:-20}"
# Per-call bounds. The deadline is checked between calls, so a slow request can
# still hold the wait past it. These cap each attempt at 10s to connect and 30s
# to read, down from the CLI's 60s defaults. The CLI makes up to 3 attempts per
# call, so the call in flight at the deadline can still overrun it by about 2
# minutes. This is best-effort cleanup, so that residual overrun is accepted.
AWS_CALL_OPTS=(--cli-connect-timeout 10 --cli-read-timeout 30)

echo "nodegroups: listing node groups still attached to ${CLUSTER}"
if ! groups="$(aws eks list-nodegroups --region "${AWS_REGION}" --cluster-name "${CLUSTER}" \
    --query 'nodegroups' --output text "${AWS_CALL_OPTS[@]}" 2>&1)"; then
  # ResourceNotFoundException means the cluster is already gone, which is the
  # common case after a destroy that got past DeleteCluster.
  echo "nodegroups: could not list node groups for ${CLUSTER} (cluster gone or unreachable): ${groups}"
  exit 0
fi
# --output text prints "None" for an empty or null list.
if [[ -z "${groups//[[:space:]]/}" || "${groups}" == "None" ]]; then
  echo "nodegroups: none attached to ${CLUSTER}; nothing to do"
  exit 0
fi

pending=()
for ng in ${groups}; do
  echo "nodegroups: deleting ${CLUSTER}/${ng}"
  # A node group already DELETING answers ResourceInUseException; still wait on it.
  aws eks delete-nodegroup --region "${AWS_REGION}" --cluster-name "${CLUSTER}" \
    --nodegroup-name "${ng}" "${AWS_CALL_OPTS[@]}" >/dev/null \
    || echo "nodegroups: delete request for ${ng} failed (it may already be deleting); waiting on it anyway"
  pending+=("${ng}")
done

deadline=$(( SECONDS + NODEGROUP_DELETE_TIMEOUT ))
while (( ${#pending[@]} > 0 )); do
  still=()
  for ng in "${pending[@]}"; do
    # Checked before every call, not once per pass, so once the deadline has
    # passed no further request starts; the overrun is at most the one call
    # already in flight.
    if (( SECONDS >= deadline )); then
      still+=("${ng}")
      continue
    fi
    # Gone only on ResourceNotFoundException. Any other failure (throttling,
    # expired credentials) proves nothing, so keep waiting on that group.
    if ! err="$(aws eks describe-nodegroup --region "${AWS_REGION}" --cluster-name "${CLUSTER}" \
        --nodegroup-name "${ng}" "${AWS_CALL_OPTS[@]}" 2>&1 >/dev/null)" &&
       [[ "${err}" == *ResourceNotFoundException* ]]; then
      continue
    fi
    still+=("${ng}")
  done
  # The ${a[@]+...} form keeps an empty array legal under set -u on bash < 4.4.
  pending=(${still[@]+"${still[@]}"})
  if (( ${#pending[@]} == 0 )); then
    echo "nodegroups: all node groups of ${CLUSTER} deleted"
    exit 0
  fi
  if (( SECONDS >= deadline )); then
    echo "::warning::nodegroups: ${pending[*]} on ${CLUSTER} still present after ${NODEGROUP_DELETE_TIMEOUT}s; the next destroy attempt may fail at DeleteCluster again"
    exit 0
  fi
  echo "nodegroups: waiting for ${pending[*]} to delete..."
  sleep "${NODEGROUP_POLL_INTERVAL}"
done
exit 0
