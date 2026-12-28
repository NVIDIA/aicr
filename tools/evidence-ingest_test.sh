#!/usr/bin/env bash
# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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

# Cases for .github/scripts/evidence-ingest.sh. They pin the arguments each
# mode passes to evidence-project, using a stub that records them. First-party
# mode once omitted --allowlist, which recorded uat-kind runs as community
# (#4707). git and yq are not stubbed; the script needs the real ones.
set -uo pipefail

SCRIPT_DIR="$(CDPATH='' cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INGEST_SCRIPT="${SCRIPT_DIR}/../.github/scripts/evidence-ingest.sh"
TMP="$(mktemp -d)" || { echo "FAIL could not create a temporary directory" >&2; exit 1; }
trap 'rm -rf "${TMP}"' EXIT
failures=0

# Skip locally when a tool is missing, fail in CI where the check must run.
for tool in git yq; do
    if ! command -v "${tool}" >/dev/null 2>&1; then
        if [[ -n "${CI:-}" ]]; then
            echo "FAIL ${tool} is not installed; evidence ingest cannot be verified in CI" >&2
            exit 1
        fi
        echo "SKIP ${tool} is not installed; run 'make tools-setup' to install the pinned version"
        exit 0
    fi
done

# A git hook exports GIT_DIR and friends, which would point the git commands
# below at the caller's repository.
while IFS= read -r var; do unset "${var?}"; done < <(git rev-parse --local-env-vars)
# Personal git config, such as a global hooksPath, must not affect the fixtures.
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_SYSTEM=/dev/null

STUB="${TMP}/evidence-project"
cat >"${STUB}" <<'STUB_EOF'
#!/usr/bin/env bash
printf '[%s]\n' "$@" >>"${STUB_LOG}"
STUB_EOF
chmod +x "${STUB}"

POINTER="recipes/evidence/example/source-a/sha256-aaaa.yaml"

# new_repo <dir> [allowlist]
# The head commit adds one pointer and, with "allowlist", the allowlist too.
new_repo() {
    local dir="$1"
    mkdir -p "${dir}/$(dirname "${POINTER}")"
    (
        cd "${dir}" || exit 1
        git init -q
        git config user.email test@example.invalid
        git config user.name test
        git config commit.gpgsign false
        git commit -q --allow-empty -m base
        printf 'attestations:\n  - signer:\n      identity: dev@example.invalid\n      issuer: https://issuer.example\n' >"${POINTER}"
        if [[ "${2:-}" == "allowlist" ]]; then
            # The signer makes the script ingest this file if it ever stops
            # skipping the allowlist.
            cp "${POINTER}" recipes/evidence/allowlist.yaml
        fi
        git add -A && git commit -q -m head
    ) || { echo "FAIL could not create the test repository ${dir}" >&2; exit 1; }
}

# check <name> <repo> <expected args, one per line> [VAR=value...]
check() {
    local name="$1" repo="$2" want="$3" got rc
    shift 3
    : >"${TMP}/args"
    (
        cd "${repo}" || exit 1
        unset BUNDLE_REF FIRST_PARTY_RUN_ID
        export INGEST="${STUB}" STUB_LOG="${TMP}/args" OUT_DIR="${TMP}/out" \
            TRUSTED_REGISTRIES=ghcr.io/nvidia
        for assignment in "$@"; do export "${assignment?}"; done
        bash "${INGEST_SCRIPT}"
    ) >"${TMP}/log" 2>&1
    rc=$?
    got="$(cat "${TMP}/args")"
    if [[ "${rc}" -eq 0 && "${got}" == "${want}" ]]; then
        echo "ok   ${name}"
        return
    fi
    echo "FAIL ${name}: rc=${rc}" >&2
    diff <(printf '%s\n' "${want}") <(printf '%s\n' "${got}") >&2
    cat "${TMP}/log" >&2
    failures=$((failures + 1))
}

# args <arg>... prints one bracketed argument per line, the form the stub
# records. The brackets keep an empty argument visible.
args() { printf '[%s]\n' "$@"; }

new_repo "${TMP}/with" allowlist
new_repo "${TMP}/without"

allowlist=(--allowlist recipes/evidence/allowlist.yaml)

bundle="ghcr.io/nvidia/aicr-evidence@sha256:aaaa"
first_party=(-in "${bundle}" -out "${TMP}/out"
    --expected-issuer https://issuer.example
    --expected-identity-regexp '^uat-kind$'
    --trusted-registry ghcr.io/nvidia)
first_party_env=(BUNDLE_REF="${bundle}"
    FIRST_PARTY_ISSUER=https://issuer.example FIRST_PARTY_IDENTITY='^uat-kind$')

check "first-party mode passes the allowlist" "${TMP}/with" \
    "$(args "${first_party[@]}" "${allowlist[@]}" --run-id run-1)" \
    "${first_party_env[@]}" FIRST_PARTY_RUN_ID=run-1
check "first-party mode omits an empty run id" "${TMP}/with" \
    "$(args "${first_party[@]}" "${allowlist[@]}")" \
    "${first_party_env[@]}"
check "first-party mode runs without an allowlist file" "${TMP}/without" \
    "$(args "${first_party[@]}" --run-id run-1)" \
    "${first_party_env[@]}" FIRST_PARTY_RUN_ID=run-1

push=(-in "${POINTER}" -out "${TMP}/out"
    --expected-issuer https://issuer.example
    --expected-identity-regexp '^dev@example\.invalid$'
    --trusted-registry ghcr.io/nvidia)

# The allowlist changes in the same push, so this also covers that it is not
# ingested as a pointer.
check "push mode passes the allowlist" "${TMP}/with" \
    "$(args "${push[@]}" "${allowlist[@]}")" \
    BEFORE_SHA=HEAD~1 HEAD_SHA=HEAD
check "push mode runs without an allowlist file" "${TMP}/without" \
    "$(args "${push[@]}")" \
    BEFORE_SHA=HEAD~1 HEAD_SHA=HEAD

if [[ "${failures}" -gt 0 ]]; then
    echo "${failures} evidence-ingest case(s) failed" >&2
    exit 1
fi
echo "all evidence-ingest cases passed"
