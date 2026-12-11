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

# Unit harness for first-seen.sh, the release-age gate the
# aicr-batching-bot-prs skill applies to digest PRs.
# Run directly: bash .agents/skills/aicr-batching-bot-prs/first-seen_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: a stub `gh` on PATH serves a canned PR, push record, file list and
# file contents, so no network call is made. A date earlier than the pin's
# arrival would let a fresh release skip the cooldown, so every case asserts
# the exact date, and every ambiguous or failed read must exit nonzero.
set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/first-seen.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# --- Stub `gh` on PATH --------------------------------------------------------
# graphql.json answers the PR query, activity.json the branch's push record,
# files the PR's file list, and tree/<commit>/<path> each file at a commit; a
# missing file is a 404. FS_CONTENTS_FAIL=<commit> fails every contents read
# at that commit with a 502, and FS_CONTENTS_FAIL=all every read;
# FS_ACTIVITY_FAIL=1 fails the push-record read. Any other call is a path this
# harness does not drive, so it fails loudly.
mkdir -p "${WORK}/bin"
cat >"${WORK}/bin/gh" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "api graphql") cat "${FS_WORK}/graphql.json" ;;
  "pr diff") cat "${FS_WORK}/files" ;;
  "api --paginate")
    if [[ $3 != "repos/NVIDIA/aicr/activity?ref=refs%2Fheads%2Frenovate%2Fexample&per_page=100" ]]; then
      echo "gh stub: unexpected activity call: $*" >&2
      exit 1
    fi
    if [[ -n ${FS_ACTIVITY_FAIL:-} ]]; then
      echo "gh: Bad Gateway (HTTP 502)" >&2
      exit 1
    fi
    cat "${FS_WORK}/activity.json"
    ;;
  "api repos/NVIDIA/aicr/contents/"*)
    path=${2#repos/NVIDIA/aicr/contents/}
    ref=${path#*\?ref=}
    if [[ -n ${FS_CONTENTS_FAIL:-} && ($FS_CONTENTS_FAIL == all || $FS_CONTENTS_FAIL == "$ref") ]]; then
      echo "gh: Bad Gateway (HTTP 502)" >&2
      exit 1
    fi
    f="${FS_WORK}/tree/${ref}/${path%%\?ref=*}"
    if [[ ! -f $f ]]; then
      echo "gh: Not Found (HTTP 404)" >&2
      exit 1
    fi
    cat "$f"
    ;;
  *) echo "gh stub: unexpected call: $*" >&2; exit 1 ;;
esac
STUB
chmod +x "${WORK}/bin/gh"
PATH="${WORK}/bin:${PATH}"
export FS_WORK="${WORK}" FS_CONTENTS_FAIL="" FS_ACTIVITY_FAIL=""

FAILED=0
check() {
  if [[ $2 == "$3" ]]; then
    echo "ok: $1"
  else
    echo "FAIL: $1: want [$2], got [$3]"
    FAILED=1
  fi
}

# ago <days> prints the UTC time <days> days before now, as GitHub writes it.
ago() { jq -rn --argjson d "$1" 'now - $d * 86400 | floor | todate'; }

# Commits as GitHub names them; Z is the all-zero commit of a branch that does
# not exist.
A=$(printf 'a%.0s' {1..40})
B=$(printf 'b%.0s' {1..40})
C=$(printf 'c%.0s' {1..40})
Z=$(printf '0%.0s' {1..40})

# reset clears the fixture: one file, go.mod, and an empty base.
reset() {
  rm -rf "${WORK}/tree" "${WORK}/graphql.json" "${WORK}/activity.json"
  printf 'go.mod\n' >"${WORK}/files"
  put base go.mod "module example"
  FS_CONTENTS_FAIL=""
  FS_ACTIVITY_FAIL=""
  AUTHORS="github-actions[bot] github-actions[bot]"
  COMMITS_TOTAL=""
  CROSS=false
}

# put <commit> <path> <content> stores <path> at <commit>.
put() {
  mkdir -p "$(dirname "${WORK}/tree/$1/$2")"
  printf '%s\n' "$3" >"${WORK}/tree/$1/$2"
}

# pr <headRefOid> writes the GraphQL answer. The PR's commits are one per login
# in AUTHORS ("-" for an author with no GitHub user, "none" for a commit with
# no author), COMMITS_TOTAL overrides their totalCount, and CROSS=true puts the
# branch in a fork.
pr() {
  local commits
  commits=$(jq -nc --arg a "${AUTHORS}" '[$a | split(" ")[] | select(. != "")
    | {commit: {oid: "0123456789abcdef", authors: {nodes: (if . == "none" then [] else
        [{user: (if . == "-" then null else {login: .} end)}] end)}}}]')
  jq -n --arg h "$1" --argjson commits "${commits}" --arg total "${COMMITS_TOTAL}" \
    --argjson cross "${CROSS}" \
    '{data: {repository: {pullRequest: {isCrossRepository: $cross,
      headRefName: "renovate/example", baseRefOid: "base", headRefOid: $h,
      commits: {totalCount: (if $total == "" then ($commits | length) else ($total | tonumber) end), nodes: $commits}}}}}' \
    >"${WORK}/graphql.json"
}

# pushes [<at> <before> <after>]... writes the push record, oldest first as
# given, newest first as GitHub serves it, split into pages of two the way
# `gh api --paginate` prints them. A <before> or <after> of "null" is a JSON
# null.
pushes() {
  local all='[]'
  while (($# >= 3)); do
    all=$(jq -c --arg at "$1" --arg b "$2" --arg a "$3" \
      '. + [{timestamp: $at, activity_type: "push",
             before: (if $b == "null" then null else $b end),
             after: (if $a == "null" then null else $a end)}]' <<<"${all}")
    shift 3
  done
  jq -c 'reverse | [range(0; length; 2) as $i | .[$i:$i + 2]] | if length == 0 then [[]] else . end | .[]' \
    <<<"${all}" >"${WORK}/activity.json"
}

# run <args>... sets OUT and RC.
run() {
  OUT=$(bash "${SCRIPT}" "$@" 2>/dev/null)
  RC=$?
}

NEW="example.com/mod v0.0.0-20261201000000-abcdef123456"
OLD="example.com/mod v0.0.0-20261101000000-012345abcdef"
T10=$(ago 10)
T6=$(ago 6)
T5=$(ago 5)
T2=$(ago 2)

# Carried since the branch was created.
reset
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "carried since creation, 10 days: PASS at the creation" "0 ${T10} PASS" "${RC} ${OUT}"
run 1 "${NEW}" 11
check "carried since creation, 11-day threshold: FAIL" "0 ${T10} FAIL" "${RC} ${OUT}"

# The default threshold is 7 days, either side of it.
reset
put "$A" go.mod "require ${NEW}"
pr "$A"
T71=$(ago 7.1)
pushes "${T71}" "$Z" "$A"
run 1 "${NEW}"
check "carried 7.1 days, default threshold: PASS" "0 ${T71} PASS" "${RC} ${OUT}"
T69=$(ago 6.9)
pushes "${T69}" "$Z" "$A"
run 1 "${NEW}"
check "carried 6.9 days, default threshold: FAIL" "0 ${T69} FAIL" "${RC} ${OUT}"

# Arrived with a later push, force or not: dated at that push.
reset
put "$A" go.mod "require ${OLD}"
put "$B" go.mod "require ${NEW}"
pr "$B"
pushes "${T10}" "$Z" "$A" "${T2}" "$A" "$B"
run 1 "${NEW}"
check "arrived by a push 2 days ago: FAIL at the push" "0 ${T2} FAIL" "${RC} ${OUT}"
run 1 "${NEW}" 1
check "arrived by a push, 1-day threshold: PASS at the push" "0 ${T2} PASS" "${RC} ${OUT}"

# Carried, dropped, carried again: dated at the latest arrival.
reset
put "$A" go.mod "require ${NEW}"
put "$B" go.mod "require ${OLD}"
put "$C" go.mod "require ${NEW}"
pr "$C"
pushes "${T10}" "$Z" "$A" "${T5}" "$A" "$B" "${T2}" "$B" "$C"
run 1 "${NEW}"
check "carried, dropped, carried: dated at the last arrival" "0 ${T2} FAIL" "${RC} ${OUT}"

# Kept through a later push, such as a rebase or a golden refresh.
reset
put "$A" go.mod "require ${NEW}"
put "$B" go.mod "require ${NEW}"
pr "$B"
pushes "${T10}" "$Z" "$A" "${T2}" "$A" "$B"
run 1 "${NEW}"
check "kept through a later push: dated at the creation" "0 ${T10} PASS" "${RC} ${OUT}"

# Deleted and recreated: dated at the recreation.
reset
put "$A" go.mod "require ${NEW}"
put "$B" go.mod "require ${NEW}"
pr "$B"
pushes "${T10}" "$Z" "$A" "${T6}" "$A" "$Z" "${T5}" "$Z" "$B"
FS_CONTENTS_FAIL=$Z
run 1 "${NEW}"
check "deleted and recreated: dated at the recreation, deletion not read" "0 ${T5} FAIL" "${RC} ${OUT}"

# A file missing at a state reads as not carried.
reset
put "$B" go.mod "require ${NEW}"
pr "$B"
pushes "${T10}" "$Z" "$A" "${T5}" "$A" "$B"
run 1 "${NEW}"
check "file absent at the creation: dated at the push" "0 ${T5} FAIL" "${RC} ${OUT}"

# The pin in the PR's second file only.
reset
printf 'go.mod\ngo.sum\n' >"${WORK}/files"
put "$A" go.mod "require ${OLD}"
put "$A" go.sum "${NEW} h1:abc="
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "pin in the second file: carried" "0 ${T10} PASS" "${RC} ${OUT}"

# Failures: every one exits 1 and prints no verdict.
reset
put "$A" go.mod "require ${OLD}"
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "no push left the pin at the head: rc 1" "1 " "${RC} ${OUT}"

reset
put base go.mod "require ${NEW}"
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "base already carries the pin: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes "${T10}" "$Z" "$A"
FS_CONTENTS_FAIL=all
run 1 "${NEW}"
check "every contents read fails with 502: rc 1" "1 " "${RC} ${OUT}"

reset
put base go.mod "require ${NEW}"
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes "${T10}" "$Z" "$A"
FS_CONTENTS_FAIL=base
run 1 "${NEW}"
check "base read fails with 502 while the PR carries the pin: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
put "$B" go.mod "require ${NEW}"
pr "$B"
pushes "${T10}" "$Z" "$A" "${T2}" "$A" "$B"
FS_CONTENTS_FAIL=$A
run 1 "${NEW}"
check "a state read fails with 502: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes "${T10}" "$Z" "$A"
FS_ACTIVITY_FAIL=1
run 1 "${NEW}"
check "push-record read fails with 502: rc 1" "1 " "${RC} ${OUT}"

# A push the record misses between A and C: C's pin is not credited to A's time.
reset
put "$A" go.mod "require ${NEW}"
put "$C" go.mod "require ${NEW}"
pr "$C"
pushes "${T10}" "$Z" "$A" "${T2}" "$B" "$C"
run 1 "${NEW}"
check "gap in the push record: rc 1" "1 " "${RC} ${OUT}"

# The PR head moved past the last recorded push.
reset
put "$A" go.mod "require ${NEW}"
put "$B" go.mod "require ${NEW}"
pr "$B"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "record does not end at the PR head: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes "${T10}" "$Z" "$A" "${T5}" "$A" null "${T2}" null "$A"
run 1 "${NEW}"
check "a push with no commit: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
pr "$A"
pushes
run 1 "${NEW}"
check "no recorded push: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
CROSS=true
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "branch in a fork: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
AUTHORS="github-actions[bot] octocat"
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "a commit by another author: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
AUTHORS="github-actions[bot] -"
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "a commit with no GitHub author: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
AUTHORS="github-actions[bot] none"
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "a commit with no author at all: rc 1" "1 " "${RC} ${OUT}"

reset
put "$A" go.mod "require ${NEW}"
COMMITS_TOTAL=101
pr "$A"
pushes "${T10}" "$Z" "$A"
run 1 "${NEW}"
check "more commits than one query reads: rc 1" "1 " "${RC} ${OUT}"

run 1
check "missing value: rc 2" "2 " "${RC} ${OUT}"
run 1 "${NEW}" seven
check "non-numeric days: rc 2" "2 " "${RC} ${OUT}"
run x "${NEW}"
check "non-numeric PR: rc 2" "2 " "${RC} ${OUT}"

if [[ ${FAILED} -eq 0 ]]; then
  echo "PASS: first-seen.sh"
else
  echo "FAIL: first-seen.sh"
fi
exit "${FAILED}"
