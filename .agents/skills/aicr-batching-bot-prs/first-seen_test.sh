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
# Hermetic: a stub `gh` on PATH serves a canned PR timeline, file list and
# file contents, so no network call is made. A date earlier than the pin's
# arrival would let a fresh release skip the cooldown, so every case asserts
# the exact date, and every ambiguous or failed read must exit nonzero.
set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/first-seen.sh"

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

# --- Stub `gh` on PATH --------------------------------------------------------
# graphql.json answers the timeline query, files the PR's file list, and
# tree/<commit>/<path> each file at a commit; a missing file is a 404.
# FS_CONTENTS_FAIL=<commit> fails every contents read at that commit with a
# 502, and FS_CONTENTS_FAIL=all every read. Any other call is a path this
# harness does not drive, so it fails loudly.
mkdir -p "${WORK}/bin"
cat >"${WORK}/bin/gh" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
  "api graphql") cat "${FS_WORK}/graphql.json" ;;
  "pr diff") cat "${FS_WORK}/files" ;;
  "api repos/NVIDIA/aicr/contents/"*)
    path=${2#repos/NVIDIA/aicr/contents/}
    ref=${path#*\?ref=}
    if [[ ${FS_CONTENTS_FAIL:-} == all || ${FS_CONTENTS_FAIL:-} == "$ref" ]]; then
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
export FS_WORK="${WORK}" FS_CONTENTS_FAIL=""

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

# reset clears the fixture: one file, go.mod, and an empty base.
reset() {
  rm -rf "${WORK}/tree" "${WORK}/graphql.json"
  printf 'go.mod\n' >"${WORK}/files"
  put base go.mod "module example"
  FS_CONTENTS_FAIL=""
  AUTHORS="github-actions[bot] github-actions[bot]"
  COMMITS_TOTAL=""
}

# put <commit> <path> <content> stores <path> at <commit>.
put() {
  mkdir -p "$(dirname "${WORK}/tree/$1/$2")"
  printf '%s\n' "$3" >"${WORK}/tree/$1/$2"
}

# timeline <createdAt> <headRefOid> <filteredCount> [<at> <before> <after>]...
# writes the GraphQL answer; an empty <before> is a null beforeCommit. The PR's
# commits are one per login in AUTHORS ("-" for an author with no GitHub user,
# "none" for a commit with no author), and COMMITS_TOTAL overrides their
# totalCount.
timeline() {
  local created=$1 head=$2 count=$3 nodes='[]' commits
  shift 3
  commits=$(jq -nc --arg a "${AUTHORS}" '[$a | split(" ")[] | select(. != "")
    | {commit: {oid: "0123456789abcdef", authors: {nodes: (if . == "none" then [] else
        [{user: (if . == "-" then null else {login: .} end)}] end)}}}]')
  while (($# >= 3)); do
    nodes=$(jq -c --arg at "$1" --arg b "$2" --arg a "$3" \
      '. + [{createdAt: $at, beforeCommit: (if $b == "" then null else {oid: $b} end), afterCommit: {oid: $a}}]' <<<"${nodes}")
    shift 3
  done
  jq -n --arg c "${created}" --arg h "${head}" --argjson n "${count}" --argjson nodes "${nodes}" \
    --argjson commits "${commits}" --arg total "${COMMITS_TOTAL}" \
    '{data: {repository: {pullRequest: {createdAt: $c, baseRefOid: "base", headRefOid: $h,
      commits: {totalCount: (if $total == "" then ($commits | length) else ($total | tonumber) end), nodes: $commits},
      timelineItems: {filteredCount: $n, nodes: $nodes}}}}}' >"${WORK}/graphql.json"
}

# run <args>... sets OUT and RC.
run() {
  OUT=$(bash "${SCRIPT}" "$@" 2>/dev/null)
  RC=$?
}

NEW="example.com/mod v0.0.0-20261201000000-abcdef123456"
OLD="example.com/mod v0.0.0-20261101000000-012345abcdef"
T10=$(ago 10)
T5=$(ago 5)
T2=$(ago 2)

# Carried since the PR opened.
reset
put a go.mod "require ${NEW}"
timeline "${T10}" a 0
run 1 "${NEW}"
check "carried since opening, 10 days: PASS at createdAt" "0 ${T10} PASS" "${RC} ${OUT}"
run 1 "${NEW}" 11
check "carried since opening, 11-day threshold: FAIL" "0 ${T10} FAIL" "${RC} ${OUT}"

# The default threshold is 7 days, either side of it.
reset
put a go.mod "require ${NEW}"
T71=$(ago 7.1)
timeline "${T71}" a 0
run 1 "${NEW}"
check "carried 7.1 days, default threshold: PASS" "0 ${T71} PASS" "${RC} ${OUT}"
T69=$(ago 6.9)
timeline "${T69}" a 0
run 1 "${NEW}"
check "carried 6.9 days, default threshold: FAIL" "0 ${T69} FAIL" "${RC} ${OUT}"

# Arrived with a force-push: dated at the push, not at the opening.
reset
put a go.mod "require ${OLD}"
put b go.mod "require ${NEW}"
timeline "${T10}" b 1 "${T2}" a b
run 1 "${NEW}"
check "arrived by force-push 2 days ago: FAIL at the push" "0 ${T2} FAIL" "${RC} ${OUT}"
run 1 "${NEW}" 1
check "arrived by force-push, 1-day threshold: PASS at the push" "0 ${T2} PASS" "${RC} ${OUT}"

# Carried, dropped, carried again: dated at the latest arrival.
reset
put a go.mod "require ${NEW}"
put b go.mod "require ${OLD}"
put c go.mod "require ${NEW}"
timeline "${T10}" c 2 "${T5}" a b "${T2}" b c
run 1 "${NEW}"
check "carried, dropped, carried: dated at the last arrival" "0 ${T2} FAIL" "${RC} ${OUT}"

# Kept through a rebase force-push: the run does not break.
reset
put a go.mod "require ${NEW}"
put b go.mod "require ${NEW}"
timeline "${T10}" b 1 "${T2}" a b
run 1 "${NEW}"
check "kept through a rebase: dated at the opening" "0 ${T10} PASS" "${RC} ${OUT}"

# The opening commit is gone (null beforeCommit): dated at the first push.
reset
put b go.mod "require ${NEW}"
timeline "${T10}" b 1 "${T5}" "" b
run 1 "${NEW}"
check "unknown opening commit: dated at the first force-push" "0 ${T5} FAIL" "${RC} ${OUT}"

# A file missing at a state reads as not carried.
reset
put b go.mod "require ${NEW}"
timeline "${T10}" b 1 "${T5}" a b
run 1 "${NEW}"
check "file absent at the opening: dated at the push" "0 ${T5} FAIL" "${RC} ${OUT}"

# The pin in the PR's second file only.
reset
printf 'go.mod\ngo.sum\n' >"${WORK}/files"
put a go.mod "require ${OLD}"
put a go.sum "${NEW} h1:abc="
timeline "${T10}" a 0
run 1 "${NEW}"
check "pin in the second file: carried" "0 ${T10} PASS" "${RC} ${OUT}"

# Failures: every one exits 1 and prints no verdict.
reset
put a go.mod "require ${OLD}"
timeline "${T10}" a 0
run 1 "${NEW}"
check "no state carries the pin: rc 1" "1 " "${RC} ${OUT}"

reset
put base go.mod "require ${NEW}"
put a go.mod "require ${NEW}"
timeline "${T10}" a 0
run 1 "${NEW}"
check "base already carries the pin: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
timeline "${T10}" a 0
FS_CONTENTS_FAIL=all
run 1 "${NEW}"
check "every contents read fails with 502: rc 1" "1 " "${RC} ${OUT}"

reset
put base go.mod "require ${NEW}"
put a go.mod "require ${NEW}"
timeline "${T10}" a 0
FS_CONTENTS_FAIL=base
run 1 "${NEW}"
check "base read fails with 502 while the PR carries the pin: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
put b go.mod "require ${NEW}"
timeline "${T10}" b 1 "${T2}" a b
FS_CONTENTS_FAIL=a
run 1 "${NEW}"
check "a state read fails with 502: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
timeline "${T10}" a 101
run 1 "${NEW}"
check "more force-pushes than one query reads: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
AUTHORS="github-actions[bot] octocat"
timeline "${T10}" a 0
run 1 "${NEW}"
check "a commit by another author: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
AUTHORS="github-actions[bot] -"
timeline "${T10}" a 0
run 1 "${NEW}"
check "a commit with no GitHub author: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
AUTHORS="github-actions[bot] none"
timeline "${T10}" a 0
run 1 "${NEW}"
check "a commit with no author at all: rc 1" "1 " "${RC} ${OUT}"

reset
put a go.mod "require ${NEW}"
COMMITS_TOTAL=101
timeline "${T10}" a 0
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
