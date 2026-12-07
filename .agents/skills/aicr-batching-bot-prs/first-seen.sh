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

# Prints the time from which the branch of bot PR <number> has carried <value>
# without a break, then PASS when that is at least <days> (default 7) days ago,
# else FAIL.
#
# The time comes from GitHub's own record of every push to the branch (the
# repository activity API): the commit each push left at the head, and when.
# Nobody can push a pin before its release is published, so this time is never
# earlier than the release, and the release's publisher cannot set it.
# Renovate stops updating a branch once anyone else commits to it, after which
# it would no longer move the PR off a release that upstream withdrew, so a PR
# with a commit by any author but the bot fails.
#
# <value> must be a string that only the new pin's line contains, on the base
# branch and in every earlier state of the branch: an image's `sha256:` digest,
# a commit SHA, or `<module> <version>` as go.mod writes it.
#
# Exits 1 when the PR has a commit by another author, when its base branch
# already contains <value>, when no recorded push left it at the head, when the
# push record has a gap or does not end at the PR's head, or when GitHub returns
# an error or more commits than one query reads. Exits 2 on bad arguments.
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
# The identity both Renovate and render-golden-refresh.yaml commit as.
bot='github-actions[bot]'

# shellcheck disable=SC2016 # $n is a GraphQL variable, not a shell one
query='query($n: Int!) {
  repository(owner: "NVIDIA", name: "aicr") {
    pullRequest(number: $n) {
      isCrossRepository
      headRefName
      baseRefOid
      headRefOid
      commits(first: 100) {
        totalCount
        nodes { commit { oid authors(first: 10) { nodes { user { login } } } } }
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
    [[ -n $f ]] || continue
    content=$(show "$f" "$1") || exit 1
    if [[ $content == *"$value"* ]]; then
      return 0
    fi
  done <<<"$files"
  return 1
}

pr_json=$(gh api graphql -F n="$pr" -f query="$query") || exit 1
files=$(gh pr diff "$pr" -R "$repo" --name-only) || exit 1

foreign=$(jq -r --arg bot "$bot" '
  .data.repository.pullRequest.commits as $c
  | if $c.totalCount > ($c.nodes | length) then "has more commits than one query reads"
    else [$c.nodes[]
          | select([.commit.authors.nodes[] | .user.login // ""] | length == 0 or any(. != $bot))
          | .commit.oid[0:9]]
      | if length > 0
        then "has commits by another author (\(join(" "))); Renovate no longer updates a branch someone else pushed to"
        else "" end
    end' <<<"$pr_json") || exit 1
if [[ -n $foreign ]]; then
  echo "PR #$pr $foreign" >&2
  exit 1
fi

base=$(jq -r '.data.repository.pullRequest.baseRefOid' <<<"$pr_json") || exit 1
if carries "$base"; then
  echo "PR #$pr: its base branch already contains $value, so it cannot date the new value" >&2
  exit 1
fi

# GitHub's activity record lives on the base repository, so it covers only a
# branch there.
head_ref=$(jq -r '.data.repository.pullRequest
  | if .isCrossRepository then error("its branch is in a fork") else .headRefName end' <<<"$pr_json") || exit 1
head=$(jq -r '.data.repository.pullRequest.headRefOid' <<<"$pr_json") || exit 1
ref=$(jq -rn --arg r "refs/heads/$head_ref" '$r | @uri')
activity=$(gh api --paginate "repos/$repo/activity?ref=$ref&per_page=100") || exit 1

# One "<time><TAB><commit>" line per push, oldest first; a deletion leaves the
# all-zero commit. Each push must start where the one before it ended, and the
# last must end at the PR's head, so a push the record misses fails the PR
# instead of crediting its change to an earlier time.
states=$(jq -rs --arg head "$head" '
  add | reverse as $a
  | if $a[-1].after != $head
    then error("the last recorded push left \($a[-1].after), not the PR head \($head)") else . end
  | range(0; $a | length) as $i
  | $a[$i]
  | if (.after | type) != "string" or (.after | test("^[0-9a-f]{40}$") | not)
    then error("a push at \(.timestamp) records no commit") else . end
  | if $i > 0 and .before != $a[$i - 1].after
    then error("the push record has a gap before \(.timestamp)") else . end
  | [.timestamp, .after]
  | @tsv' <<<"$activity") || exit 1

since=""
while IFS=$'\t' read -r at oid; do
  if [[ ! $oid =~ ^0+$ ]] && carries "$oid"; then
    since=${since:-$at}
  else
    since=""
  fi
done <<<"$states"

if [[ -z $since ]]; then
  echo "PR #$pr: no recorded push left $value at the head of $head_ref" >&2
  exit 1
fi

jq -rn --arg since "$since" --argjson days "$days" '
  "\($since) \(if ($since | fromdateiso8601) <= now - $days * 86400
               then "PASS" else "FAIL" end)"'
