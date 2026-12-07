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

# Prints the time from which bot PR <number> has carried <value> without a
# break, then PASS when that is at least <days> (default 7) days ago, else FAIL.
#
# The time comes from what GitHub records about the PR: when it was opened and
# when each force-push landed. Renovate force-pushes whenever it moves a PR to
# a newer release, and it cannot see a release before it is published, so this
# time is never earlier than the release and its publisher cannot set it.
#
# <value> must be a string only the new value's line contains: an image's
# `sha256:` digest, or `<module> <version>` as go.mod writes it.
#
# Exits 1 when the PR's base branch already contains <value>, when no recorded
# state of the PR carries it, or when GitHub returns an error or more
# force-pushes than one query reads.
#
# Usage: first-seen.sh <pr-number> <value> [days]

set -euo pipefail

if [[ $# -lt 2 || $# -gt 3 || ! $1 =~ ^[0-9]+$ || ! ${3:-7} =~ ^[0-9]+$ || -z $2 ]]; then
  echo "usage: $0 <pr-number> <value> [days]" >&2
  exit 2
fi
pr=$1
value=$2
days=${3:-7}
repo=NVIDIA/aicr

query='query($n: Int!) {
  repository(owner: "NVIDIA", name: "aicr") {
    pullRequest(number: $n) {
      createdAt
      baseRefOid
      headRefOid
      timelineItems(itemTypes: [HEAD_REF_FORCE_PUSHED_EVENT], first: 100) {
        filteredCount
        nodes {
          ... on HeadRefForcePushedEvent {
            createdAt
            beforeCommit { oid }
            afterCommit { oid }
          }
        }
      }
    }
  }
}'

# Prints <file> at <commit>, or nothing when the file does not exist there.
show() {
  local err
  err=$(mktemp)
  if gh api "repos/$repo/contents/$1?ref=$2" -H 'Accept: application/vnd.github.raw' 2>"$err"; then
    rm -f "$err"
    return 0
  fi
  if grep -q 'HTTP 404' "$err"; then
    rm -f "$err"
    return 0
  fi
  cat "$err" >&2
  rm -f "$err"
  return 1
}

# Whether any of the PR's files carries <value> at <commit>. Callers test it
# with `if`, which suspends `set -e`, so a failed fetch exits explicitly.
carries() {
  local f content
  while IFS= read -r f; do
    content=$(show "$f" "$1") || exit 1
    if [[ $content == *"$value"* ]]; then
      return 0
    fi
  done <<<"$files"
  return 1
}

pr_json=$(gh api graphql -F n="$pr" -f query="$query")
files=$(gh pr diff "$pr" -R "$repo" --name-only)

base=$(jq -r '.data.repository.pullRequest.baseRefOid' <<<"$pr_json")
if carries "$base"; then
  echo "PR #$pr: its base branch already contains $value, so it cannot date the new value" >&2
  exit 1
fi

# One "<time><TAB><commit>" line per recorded state, oldest first: the PR as
# opened (the commit the first force-push replaced, or the head if there was
# none), then each force-push.
states=$(jq -r '
  .data.repository.pullRequest as $p
  | if $p.timelineItems.filteredCount > ($p.timelineItems.nodes | length)
    then error("more force-pushes than one query reads") else . end
  | $p.timelineItems.nodes as $fp
  | [[$p.createdAt,
      (if ($fp | length) > 0 then $fp[0].beforeCommit.oid else $p.headRefOid end)]]
    + [$fp[] | [.createdAt, .afterCommit.oid]]
  | .[]
  | select(.[1] != null)
  | @tsv' <<<"$pr_json")

since=""
while IFS=$'\t' read -r at oid; do
  if carries "$oid"; then
    since=${since:-$at}
  else
    since=""
  fi
done <<<"$states"

if [[ -z $since ]]; then
  echo "PR #$pr: no recorded state carries $value" >&2
  exit 1
fi

jq -rn --arg since "$since" --argjson days "$days" '
  "\($since) \(if ($since | fromdateiso8601) <= now - $days * 86400
               then "PASS" else "FAIL" end)"'
