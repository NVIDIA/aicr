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

# Unit harness for the nightly batch's cell loop: its one retry of a failed main
# cell (#4552), and how it finds and waits for a dispatched run (#4758).
# Run directly: bash tools/uat-nightly-retry_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: extracts the drive step's script from uat-nightly-batch.yaml and
# runs it with gh, go, git, date and sleep stubbed on PATH, so nothing is
# dispatched and no API is called. The gh stub records every dispatch and
# answers each run's conclusion from OUTCOMES, keyed by dispatch key.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORKFLOW="${REPO_ROOT}/.github/workflows/uat-nightly-batch.yaml"
STEP="Run version-matrix cells (sequential, time-boxed)"

STUB_DIR="$(mktemp -d)" || { echo "FAIL: mktemp -d failed"; exit 1; }
trap 'rm -rf "${STUB_DIR}"' EXIT
BIN="${STUB_DIR}/bin"
WORK="${STUB_DIR}/work"
DISPATCHED="${STUB_DIR}/dispatched"
WATCHED="${STUB_DIR}/watched"
OUT="${STUB_DIR}/out"
SUMMARY="${STUB_DIR}/summary"
mkdir -p "${BIN}" "${WORK}"

DRIVE="${STUB_DIR}/drive.sh"
if ! STEP="${STEP}" yq -r '.jobs.drive.steps[] | select(.name == strenv(STEP)) | .run' "${WORKFLOW}" >"${DRIVE}" ||
   ! grep -q 'run_cell' "${DRIVE}"; then
    echo "FAIL: could not extract the '${STEP}' script from ${WORKFLOW}"
    exit 1
fi

# gh: `workflow run` appends "<key>|<title>" to DISPATCHED and prints the run's
# URL unless NO_URL is set; `run list` lists every dispatched title with id
# 1000+<line>, nothing when RUN_LIST=empty, and fails when RUN_LIST=err. Each
# `run watch` appends its run id to WATCHED. `run view --json status` pops the
# next word of STATUS_SEQ ("err" fails, the last one repeats; default
# completed). Other `run view` calls and `api .../jobs` answer from OUTCOMES
# ("<key>=<conclusion>[:<jobs>[:<head sha>]]",
# comma-separated; default success, one job, sha "aaaa"). A conclusion of
# "unreadable" or a job count of "err" makes that call fail. The failed-steps
# query answers "run-aws / uat-aws > UAT - validate".
cat >"${BIN}/gh" <<STUB
#!/usr/bin/env bash
outcome_of() { # outcome_of <run id> -> "<conclusion> <jobs> <sha>"
    local key spec c j h
    key="\$(sed -n "\$(( \$1 - 1000 ))p" "${DISPATCHED}" | cut -d'|' -f1)"
    spec="\$(tr ',' '\n' <<<"\${OUTCOMES:-}" | sed -n "s/^\${key}=//p" | tail -1)"
    IFS=: read -r c j h <<<"\${spec:-success}"
    echo "\${c:-success} \${j:-1} \${h:-aaaa}"
}
case "\$1 \$2" in
    "workflow run")
        res="" intent="" ver="" key=""
        while [ \$# -gt 0 ]; do
            case "\$1" in
                -f) case "\$2" in
                        reservation=*) res="\${2#*=}" ;;
                        intent=*) intent="\${2#*=}" ;;
                        aicr_version=*) ver="\${2#*=}" ;;
                        dispatch_key=*) key="\${2#*=}" ;;
                    esac; shift 2 ;;
                *) shift ;;
            esac
        done
        echo "\${key}|UAT \${res} \${intent} @ \${ver:-main} #\${key}" >>"${DISPATCHED}"
        [ -n "\${NO_URL:-}" ] || echo "https://github.com/NVIDIA/aicr/actions/runs/\$(( 1000 + \$(wc -l <"${DISPATCHED}") ))" ;;
    "run list")
        case "\${RUN_LIST:-}" in
            empty) echo '[]'; exit 0 ;;
            err) echo "gh: HTTP 502 from run list" >&2; exit 1 ;;
        esac
        n=0; first=1; printf '['
        while IFS='|' read -r _ title; do
            n=\$((n + 1)); [ \$first -eq 1 ] || printf ','; first=0
            printf '{"databaseId":%d,"displayTitle":"%s","createdAt":"2026-12-21T04:00:%02dZ"}' "\$((1000 + n))" "\${title}" "\${n}"
        done <"${DISPATCHED}"
        printf ']\n' ;;
    "run watch") echo "\$3" >>"${WATCHED}"; exit 0 ;;
    "run view")
        read -r c _ h <<<"\$(outcome_of "\$3")"
        case "\$*" in
            *headSha*) echo "\${h}" ;;
            *"--json status"*)
                n=\$(( \$(cat "${STUB_DIR}/status-calls" 2>/dev/null || echo 0) + 1 ))
                echo "\${n}" >"${STUB_DIR}/status-calls"
                read -r -a seq <<<"\${STATUS_SEQ:-completed}"
                s="\${seq[\$(( n <= \${#seq[@]} ? n - 1 : \${#seq[@]} - 1 ))]}"
                [ "\${s}" = err ] && { echo "gh: HTTP 404" >&2; exit 1; }; echo "\${s}" ;;
            *) [ "\${c}" = unreadable ] && { echo "gh: HTTP 502" >&2; exit 1; }; echo "\${c}" ;;
        esac ;;
    "api "*)
        id="\${2##*/runs/}"
        case "\$*" in
            *steps*) echo "run-aws / uat-aws > UAT - validate" ;;
            *) read -r _ j _ <<<"\$(outcome_of "\${id%%/*}")"
               [ "\${j}" = err ] && { echo "gh: HTTP 502" >&2; exit 1; }; echo "\${j}" ;;
        esac ;;
    *) echo "gh stub: unexpected \$*" >&2; exit 1 ;;
esac
STUB

# go: `go build -o ./bin/uat-broker ...` installs a broker that resolves the
# lane's nightly intents and prints SCHEDULE as the schedule.
cat >"${BIN}/go" <<'STUB'
#!/usr/bin/env bash
mkdir -p ./bin
cat >./bin/uat-broker <<'BROKER'
#!/usr/bin/env bash
case "$1" in
    reservations) echo "nightly-intents=training" ;;
    schedule) cat >/dev/null; printf '%s\n' "${SCHEDULE}" ;;
esac
BROKER
chmod +x ./bin/uat-broker
STUB

# git: the drive step only lists release tags, which the stubbed schedule ignores.
printf '#!/usr/bin/env bash\nexit 0\n' >"${BIN}/git"
printf '#!/usr/bin/env bash\nexit 0\n' >"${BIN}/sleep"

# date +%s pops the next value from DATE_SEQ (the last one repeats); anything
# else goes to the real date. Calls in order: DRIVE_START, then one before
# each cell and one before each retry.
cat >"${BIN}/date" <<STUB
#!/usr/bin/env bash
if [ "\$1" = "+%s" ]; then
    n=\$(( \$(cat "${STUB_DIR}/date-calls" 2>/dev/null || echo 0) + 1 ))
    echo "\${n}" >"${STUB_DIR}/date-calls"
    read -r -a seq <<<"\${DATE_SEQ:-0}"
    i=\$(( n <= \${#seq[@]} ? n - 1 : \${#seq[@]} - 1 ))
    echo "\${seq[\$i]}"
    exit 0
fi
exec /bin/date "\$@"
STUB
chmod +x "${BIN}"/*

# One main cell and one release cell, training only; and main alone with both intents.
SCHEDULE_MAIN_TWO='{"aws-h100":[{"aicr_version":"","intents":["training","inference"]}]}'
SCHEDULE_TWO='{"aws-h100":[{"aicr_version":"","intents":["training"]},{"aicr_version":"v1.5.0","intents":["training"]}]}'

FAILED=0
check() { # check <label> <expected> <actual>
    if [[ "$2" == "$3" ]]; then
        echo "  ok   $1"
    else
        echo "  FAIL $1: expected '$2', got '$3'"
        FAILED=1
    fi
}

# drive <outcomes> [date-seq]: run the drive script for aws-h100 with
# SCHEDULE (default SCHEDULE_TWO). A batch start of 0 and the default 5h time-box put the
# deadline at 18000, so the default date sequence leaves room for everything.
# Reports through RC, KEYS (dispatched keys, comma-joined in order), OUT and
# SUMMARY.
drive() {
    : >"${DISPATCHED}" ; : >"${SUMMARY}" ; : >"${WATCHED}"
    rm -f "${STUB_DIR}/date-calls" "${STUB_DIR}/status-calls"
    (
        cd "${WORK}" || exit 9
        PATH="${BIN}:${PATH}"
        export OUTCOMES="$1" DATE_SEQ="${2:-0}" SCHEDULE="${SCHEDULE:-${SCHEDULE_TWO}}"
        export NO_URL="${NO_URL:-}" RUN_LIST="${RUN_LIST:-}" STATUS_SEQ="${STATUS_SEQ:-}"
        export GH_TOKEN=dummy REPO=NVIDIA/aicr REF=main RESERVATION=aws-h100
        export PREVIOUS_N=1 DEADLINE_OFFSET_HOURS=5 MAX_CELL_MINUTES=150 DRIVE_JOB_TIMEOUT_MINUTES=350
        export BATCH_START=0 COMPAT_FILE=tests/uat/compat.yaml IGNORE_FLOOR_LINES="" COMPAT_REJECTIONS_FILE=""
        export GITHUB_RUN_ID=900 GITHUB_RUN_ATTEMPT=1 GITHUB_STEP_SUMMARY="${SUMMARY}"
        bash "${DRIVE}" >"${OUT}" 2>&1
    )
    RC=$?
    KEYS="$(cut -d'|' -f1 "${DISPATCHED}" | paste -sd, -)"
}
nonzero() { [ "$1" -ne 0 ] && echo nonzero || echo zero; }

echo "title format:"
# Without a run URL the controller finds the run by the title it builds. Render
# uat-run.yaml's own run-name for a nightly helmfile dispatch, so a change on
# either side fails here rather than only in a real nightly.
RUN_NAME="$(yq -r '."run-name"' "${REPO_ROOT}/.github/workflows/uat-run.yaml")"
RUN_NAME="${RUN_NAME//"\${{ inputs.reservation }}"/aws-h100}"
RUN_NAME="${RUN_NAME//"\${{ inputs.intent }}"/training}"
RUN_NAME="${RUN_NAME//"\${{ inputs.deployer != 'helmfile' && format(' [{0}]', inputs.deployer) || '' }}"/}"
RUN_NAME="${RUN_NAME//"\${{ inputs.aicr_version || 'main' }}"/main}"
RUN_NAME="${RUN_NAME//"\${{ inputs.dispatch_key != '' && format(' #{0}', inputs.dispatch_key) || '' }}"/ #900-1-aws-h100-retry-1}"
drive "900-1-aws-h100-1=failure"
check "retry title equals uat-run.yaml's run-name" "${RUN_NAME}" \
    "$(grep '^900-1-aws-h100-retry-1|' "${DISPATCHED}" | cut -d'|' -f2)"

echo "clean night:"
drive ""
check "all pass: leg passes"         "0" "${RC}"
check "all pass: no retry"           "900-1-aws-h100-1,900-1-aws-h100-2" "${KEYS}"

echo "main fails once:"
drive "900-1-aws-h100-1=failure"
check "retry passes: leg passes"     "0" "${RC}"
check "retry runs before the release cell, keyed to the main cell" \
    "900-1-aws-h100-1,900-1-aws-h100-retry-1,900-1-aws-h100-2" "${KEYS}"
check "retry passes: ::warning:: names both runs" "1" \
    "$(grep -c '^::warning title=UAT passed on retry::UAT aws-h100 training @ main passed on retry (https://github.com/NVIDIA/aicr/actions/runs/1002); the first run failed at run-aws / uat-aws > UAT - validate (https://github.com/NVIDIA/aicr/actions/runs/1001); same commit aaaa\.$' "${OUT}")"
check "retry passes: step summary says so" "1" "$(grep -c '^### UAT passed on retry$' "${SUMMARY}")"
check "retry passes: no ::error::"   "0" "$(grep -c '^::error::' "${OUT}")"

echo "retry on a newer commit:"
drive "900-1-aws-h100-1=failure:1:aaaa,900-1-aws-h100-retry-1=success:1:bbbb"
check "newer commit: leg passes"     "0" "${RC}"
check "newer commit: not called a flake" "1" \
    "$(grep -c '^::warning title=UAT passed on retry::.*different or unknown commits (aaaa then bbbb), so the first failure is not shown to be a flake\.$' "${OUT}")"
check "newer commit: summary says so" "1" "$(grep -c 'not shown to be a flake' "${SUMMARY}")"

echo "unconfirmed failures are not retried:"
drive "900-1-aws-h100-1=unreadable"
check "unreadable conclusion: leg fails"  "nonzero" "$(nonzero "${RC}")"
check "unreadable conclusion: no retry"   "900-1-aws-h100-1,900-1-aws-h100-2" "${KEYS}"
check "unreadable conclusion: ::error::"  "1" "$(grep -c "^::error::UAT aws-h100 training @ main #900-1-aws-h100-1 \[intent=training\] finished with conclusion 'unknown'\.$" "${OUT}")"
drive "900-1-aws-h100-1=cancelled:err"
check "cancelled, jobs unreadable: leg fails" "nonzero" "$(nonzero "${RC}")"
check "cancelled, jobs unreadable: no retry"  "900-1-aws-h100-1,900-1-aws-h100-2" "${KEYS}"

echo "main fails twice:"
drive "900-1-aws-h100-1=failure,900-1-aws-h100-retry-1=timed_out"
check "fails twice: leg fails"       "nonzero" "$(nonzero "${RC}")"
check "fails twice: exactly one retry" "900-1-aws-h100-1,900-1-aws-h100-retry-1,900-1-aws-h100-2" "${KEYS}"
check "fails twice: ::error:: links both runs" "1" \
    "$(grep -c '^::error::UAT aws-h100 training @ main failed twice: first run https://github.com/NVIDIA/aicr/actions/runs/1001, retry https://github.com/NVIDIA/aicr/actions/runs/1002 (conclusion .timed_out.)\.$' "${OUT}")"
check "fails twice: no passed-on-retry summary" "0" "$(grep -c 'passed on retry' "${SUMMARY}")"

echo "retry outcome unreadable:"
drive "900-1-aws-h100-1=failure,900-1-aws-h100-retry-1=unreadable"
check "retry unreadable: leg fails"  "nonzero" "$(nonzero "${RC}")"
check "retry unreadable: not reported as failed twice" "0" "$(grep -c 'failed twice' "${OUT}")"
check "retry unreadable: ::error:: says it could not be confirmed" "1" \
    "$(grep -c "^::error::UAT aws-h100 training @ main failed (https://github.com/NVIDIA/aicr/actions/runs/1001) and its retry's outcome could not be confirmed (https://github.com/NVIDIA/aicr/actions/runs/1002, conclusion 'unknown')\.$" "${OUT}")"

echo "retry superseded:"
drive "900-1-aws-h100-1=failure,900-1-aws-h100-retry-1=cancelled:0"
check "retry superseded: leg fails"  "nonzero" "$(nonzero "${RC}")"
check "retry superseded: ::error:: says so" "1" "$(grep -c '^::error::.*its retry was superseded while pending' "${OUT}")"

echo "no room left:"
# DRIVE_START, main cell, then the retry check lands past 18000; the release
# cell after it is dropped by the same cutoff.
drive "900-1-aws-h100-1=failure" "0 0 20000"
check "no room: leg fails"           "nonzero" "$(nonzero "${RC}")"
check "no room: no retry dispatched" "900-1-aws-h100-1" "${KEYS}"
check "no room: ::error:: links the failed run" "1" \
    "$(grep -c '^::error::UAT aws-h100 training @ main failed (https://github.com/NVIDIA/aicr/actions/runs/1001) and the dispatch window has no room left to retry it\.$' "${OUT}")"

echo "cutoff reached during main:"
# Main training fails, then the cutoff lands before main inference: the cell
# loop stops early, and the queued retry must still be reported, not dropped.
SCHEDULE="${SCHEDULE_MAIN_TWO}" drive "900-1-aws-h100-1=failure" "0 0 20000"
check "cutoff during main: leg fails"           "nonzero" "$(nonzero "${RC}")"
check "cutoff during main: nothing more dispatched" "900-1-aws-h100-1" "${KEYS}"
check "cutoff during main: ::error:: reports the unretried failure" "1" \
    "$(grep -c '^::error::UAT aws-h100 training @ main failed (https://github.com/NVIDIA/aicr/actions/runs/1001) and the dispatch window has no room left to retry it\.$' "${OUT}")"
echo "two main intents:"
SCHEDULE="${SCHEDULE_MAIN_TWO}" drive "900-1-aws-h100-1=failure"
check "retry waits for main's other intent" "900-1-aws-h100-1,900-1-aws-h100-2,900-1-aws-h100-retry-1" "${KEYS}"
check "retry passes: leg passes"     "0" "${RC}"

echo "guards (single-shot as before):"
drive "900-1-aws-h100-2=failure"
check "release cell fails: leg fails" "nonzero" "$(nonzero "${RC}")"
check "release cell fails: no retry"  "900-1-aws-h100-1,900-1-aws-h100-2" "${KEYS}"
check "release cell fails: ::error:: as before" "1" \
    "$(grep -c "^::error::UAT aws-h100 training @ v1.5.0 #900-1-aws-h100-2 \[intent=training\] finished with conclusion 'failure'\.$" "${OUT}")"
drive "900-1-aws-h100-1=cancelled:0"
check "main superseded: leg passes"   "0" "${RC}"
check "main superseded: no retry"     "900-1-aws-h100-1,900-1-aws-h100-2" "${KEYS}"
check "main superseded: warning as before" "1" "$(grep -c '^::warning::.*was superseded while pending' "${OUT}")"
drive "900-1-aws-h100-1=cancelled:3"
check "main cancelled with jobs: retried like a failure" \
    "900-1-aws-h100-1,900-1-aws-h100-retry-1,900-1-aws-h100-2" "${KEYS}"

echo "finding the dispatched run:"
BOTH="900-1-aws-h100-1,900-1-aws-h100-2"
RUN_LIST=empty drive ""
check "run missing from the list: leg passes" "0" "${RC}"
check "run missing from the list: both cells dispatched" "${BOTH}" "${KEYS}"
check "run missing from the list: watches the printed runs" "1001,1002" "$(paste -sd, - <"${WATCHED}")"
NO_URL=1 drive ""
check "no URL: falls back to the title" "0" "${RC}"
check "no URL: watches the listed runs" "1001,1002" "$(paste -sd, - <"${WATCHED}")"
NO_URL=1 RUN_LIST=empty drive ""
check "neither finds it: leg fails" "nonzero" "$(nonzero "${RC}")"
check "neither finds it: nothing more dispatched" "900-1-aws-h100-1" "${KEYS}"
check "neither finds it: ::error:: says the list did not show it" "1" \
    "$(grep -c '^::error::.*could not resolve its run id (0 of 24 run list calls failed' "${OUT}")"
NO_URL=1 RUN_LIST=err drive ""
check "list fails: leg fails" "nonzero" "$(nonzero "${RC}")"
check "list fails: ::error:: says the calls failed" "1" \
    "$(grep -c '^::error::.*could not resolve its run id (24 of 24 run list calls failed' "${OUT}")"
check "list fails: gh's error is logged" "24" "$(grep -c 'HTTP 502 from run list' "${OUT}")"

echo "waiting for the run:"
STATUS_SEQ="err pending completed" drive ""
check "early watch exit: leg passes" "0" "${RC}"
check "early watch exit: watched until completed" "1001,1001,1001,1002" "$(paste -sd, - <"${WATCHED}")"
STATUS_SEQ="$(printf 'err %.0s' {1..59})pending err completed" drive ""
check "scattered read failures: leg passes" "0" "${RC}"
check "scattered read failures: only consecutive ones count" "62" "$(grep -c '^1001$' "${WATCHED}")"
STATUS_SEQ="err" drive ""
check "status never readable: leg fails" "nonzero" "$(nonzero "${RC}")"
check "status never readable: wait is bounded" "60" "$(grep -c '^1001$' "${WATCHED}")"
check "status never readable: nothing more dispatched" "900-1-aws-h100-1" "${KEYS}"
check "status never readable: ::error:: links the run" "1" \
    "$(grep -c '^::error::Could not read the status of UAT aws-h100 training @ main #900-1-aws-h100-1 (https://github.com/NVIDIA/aicr/actions/runs/1001) 60 times in a row; stopping this reservation leg to preserve version ordering\.$' "${OUT}")"

if [[ "${FAILED}" -eq 0 ]]; then
    echo "PASS: uat-nightly-batch cell loop"
else
    echo "FAIL: uat-nightly-batch cell loop"
fi
exit "${FAILED}"
