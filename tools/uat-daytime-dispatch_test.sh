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

# Unit harness for how the daytime scheduler finds and waits for the run it
# dispatches (#4758). Run directly: bash tools/uat-daytime-dispatch_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: extracts the drive step's script from uat-daytime.yaml and runs it
# with gh and sleep stubbed on PATH, so nothing is dispatched and no API is
# called.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORKFLOW="${REPO_ROOT}/.github/workflows/uat-daytime.yaml"
STEP="Dispatch and watch the daytime run"

STUB_DIR="$(mktemp -d)" || { echo "FAIL: mktemp -d failed"; exit 1; }
trap 'rm -rf "${STUB_DIR}"' EXIT
export STUB_DIR
BIN="${STUB_DIR}/bin"
OUT="${STUB_DIR}/out"
mkdir -p "${BIN}"

DRIVE="${STUB_DIR}/drive.sh"
if ! STEP="${STEP}" yq -r '.jobs.drive.steps[] | select(.name == strenv(STEP)) | .run' "${WORKFLOW}" >"${DRIVE}" ||
   ! grep -q 'gh workflow run' "${DRIVE}"; then
    echo "FAIL: could not extract the '${STEP}' script from ${WORKFLOW}"
    exit 1
fi

# Render uat-run.yaml's own run-name for this dispatch, so a title that no
# longer matches it fails the fallback case.
TITLE="$(yq -r '."run-name"' "${REPO_ROOT}/.github/workflows/uat-run.yaml")"
TITLE="${TITLE//"\${{ inputs.reservation }}"/aws-h100}"
TITLE="${TITLE//"\${{ inputs.intent }}"/training}"
TITLE="${TITLE//"\${{ inputs.deployer != 'helmfile' && format(' [{0}]', inputs.deployer) || '' }}"/}"
TITLE="${TITLE//"\${{ inputs.aicr_version || 'main' }}"/main}"
TITLE="${TITLE//"\${{ inputs.dispatch_key != '' && format(' #{0}', inputs.dispatch_key) || '' }}"/ #900-1-aws-h100-down}"
export TITLE

# gh: `workflow run` prints the URL of run 1001 unless NO_URL is set. `run list`
# lists that run under TITLE, nothing when RUN_LIST=empty, and fails when
# RUN_LIST=err. `run watch` is counted. `run view --json status` pops the next
# word of STATUS_SEQ ("err" fails, the last one repeats; default completed).
# The conclusion is CONCLUSION (default success), with JOBS jobs (default 1).
cat >"${BIN}/gh" <<'STUB'
#!/usr/bin/env bash
case "$1 $2" in
    "workflow run") [ -n "${NO_URL:-}" ] || echo "https://github.com/NVIDIA/aicr/actions/runs/1001" ;;
    "run list")
        case "${RUN_LIST:-}" in
            empty) echo '[]' ;;
            err) echo "gh: HTTP 502 from run list" >&2; exit 1 ;;
            *) jq -n --arg t "${TITLE}" '[{databaseId: 1001, displayTitle: $t, createdAt: "2026-12-29T02:00:00Z"}]' ;;
        esac ;;
    "run watch") echo "$3" >>"${STUB_DIR}/watched"; exit 1 ;;
    "run view")
        case "$*" in
            *"--json status"*)
                echo x >>"${STUB_DIR}/status-calls"
                n=$(( $(wc -l <"${STUB_DIR}/status-calls") ))
                read -r -a seq <<<"${STATUS_SEQ:-completed}"
                s="${seq[$(( n <= ${#seq[@]} ? n - 1 : ${#seq[@]} - 1 ))]}"
                [ "${s}" = err ] && { echo "gh: HTTP 404" >&2; exit 1; }
                echo "${s}" ;;
            *) echo "${CONCLUSION:-success}" ;;
        esac ;;
    "api "*) echo "${JOBS:-1}" ;;
    *) echo "gh stub: unexpected $*" >&2; exit 1 ;;
esac
STUB
printf '#!/usr/bin/env bash\nexit 0\n' >"${BIN}/sleep"
chmod +x "${BIN}"/*

FAILED=0
check() { # check <label> <expected> <actual>
    if [[ "$2" == "$3" ]]; then
        echo "  ok   $1"
    else
        echo "  FAIL $1: expected '$2', got '$3'"
        FAILED=1
    fi
}

# drive [VAR=value...]: run the step for a daytime-down of aws-h100 with the
# given stub settings. Reports through RC, WATCHES and OUT.
drive() {
    : >"${STUB_DIR}/watched"; : >"${STUB_DIR}/status-calls"
    env "$@" PATH="${BIN}:${PATH}" GH_TOKEN=dummy REPO=NVIDIA/aicr REF=main \
        RESERVATION=aws-h100 INTENT=training ACTION=down LIFECYCLE=daytime-down \
        GITHUB_RUN_ID=900 GITHUB_RUN_ATTEMPT=1 bash "${DRIVE}" >"${OUT}" 2>&1
    RC=$?
    WATCHES="$(grep -c '^1001$' "${STUB_DIR}/watched")"
}

echo "finding the dispatched run:"
drive RUN_LIST=empty
check "run missing from the list: passes" "0" "${RC}"
check "run missing from the list: watches the printed run" "1" "${WATCHES}"
drive NO_URL=1
check "no URL: falls back to uat-run.yaml's run-name" "0" "${RC}"
check "no URL: watches the listed run" "1" "${WATCHES}"
drive NO_URL=1 RUN_LIST=empty
check "neither finds it: fails" "1" "${RC}"
check "neither finds it: ::error:: says the list did not show it" "1" \
    "$(grep -c '^::error::.*could not resolve its run id (0 of 24 run list calls failed' "${OUT}")"
drive NO_URL=1 RUN_LIST=err
check "list fails: fails" "1" "${RC}"
check "list fails: ::error:: says the calls failed" "1" \
    "$(grep -c '^::error::.*could not resolve its run id (24 of 24 run list calls failed' "${OUT}")"
check "list fails: gh's error is logged" "24" "$(grep -c 'HTTP 502 from run list' "${OUT}")"

echo "waiting for the run:"
drive STATUS_SEQ="err in_progress completed"
check "early watch exit: passes" "0" "${RC}"
check "early watch exit: watched until completed" "3" "${WATCHES}"
drive STATUS_SEQ="$(printf 'err %.0s' {1..59})in_progress err completed"
check "scattered read failures: passes" "0" "${RC}"
check "scattered read failures: only consecutive ones count" "62" "${WATCHES}"
drive STATUS_SEQ=err
check "status never readable: fails" "1" "${RC}"
check "status never readable: wait is bounded" "60" "${WATCHES}"
check "status never readable: ::error:: links the run" "1" \
    "$(grep -c '^::error::Could not read the status of .* (https://github.com/NVIDIA/aicr/actions/runs/1001) 60 times in a row; it may still be running\.$' "${OUT}")"

echo "conclusions (as before):"
drive CONCLUSION=failure
check "run fails: fails" "1" "${RC}"
drive CONCLUSION=cancelled JOBS=0
check "superseded: passes with a warning" "0 1" "${RC} $(grep -c '^::warning::.*was superseded while pending' "${OUT}")"

if [[ "${FAILED}" -eq 0 ]]; then
    echo "PASS: uat-daytime dispatch"
else
    echo "FAIL: uat-daytime dispatch"
fi
exit "${FAILED}"
