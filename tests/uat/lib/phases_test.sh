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
# Tests for the snapshot CTRF record in tests/uat/lib/phases.sh (#1806).
# phase_prep is driven with a stub aicr on PATH: pass, fail, interruption by
# TERM while the agent runs, and an unwritable report path. Each case pins the
# phase's exit status and the record on disk, because a wrapper that changed
# the phase's verdict, or lost the record on interruption, would defeat the
# point of adding it.
#
# Also covers the readiness phase split out of install (#2630): phase dispatch,
# install no longer running the gate, extraction of failing validators' output
# from each gate attempt's CTRF report, and the fallback when that report is
# missing or malformed -- which must never turn a failed gate into a pass.

set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if ! command -v jq >/dev/null 2>&1; then
    if [[ -n "${CI:-}" ]]; then
        echo "FAIL: jq is not installed; the snapshot CTRF record cannot be verified in CI" >&2
        exit 1
    fi
    echo "SKIP: jq is not installed"
    exit 0
fi

WORK="$(mktemp -d "${TMPDIR:-/tmp}/phases-test.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT
fails=0
ran=0
pass() { ran=$((ran + 1)); echo "  ok   $1"; }
fail() { ran=$((ran + 1)); echo "FAIL: $1" >&2; fails=$((fails + 1)); }

# Stubs: yq answers the namespace lookup, kubectl is a no-op for the failure
# debug dump, aicr behaves per AICR_STUB_MODE. `recipe` exits 7 so a passing
# snapshot stops phase_prep right after the record, with a recognizable code.
STUB_BIN="${WORK}/bin"; mkdir -p "${STUB_BIN}"
printf '#!/usr/bin/env bash\necho aicr-validation\n' > "${STUB_BIN}/yq"
printf '#!/usr/bin/env bash\nexit 0\n' > "${STUB_BIN}/kubectl"
cat > "${STUB_BIN}/aicr" <<'STUB'
#!/usr/bin/env bash
case "$1" in
    snapshot)
        case "${AICR_STUB_MODE:-pass}" in
            pass) : > snapshot.yaml; exit 0 ;;
            fail) echo "stub: agent pod never became ready" >&2; exit 3 ;;
            nofile) exit 0 ;;
            # The sleep stays a CHILD of this stub, and `wait` keeps the stub
            # in the foreground, because that grandchild is the point: the
            # phase tears the tree down by signalling the snapshot's process
            # group (phases.sh, uat_snapshot_on_signal), and only a child can
            # show that the group -- not just the direct process -- was
            # reached. Backgrounding does not create a new process group here,
            # job control being off in a non-interactive shell, so the group
            # signal still reaches it.
            #
            # Its PID is recorded so the test can follow this exact process. A
            # command-line pattern cannot: it matches any process on the
            # machine, including one an earlier run left behind.
            # Order matters: the PID is written first and the readiness marker
            # published last. The test waits on the marker and then reads the
            # PID, so anything it gates on must already be on disk when the
            # marker appears. Touching first leaves a window -- however brief,
            # and a preemption between the two lines is enough -- in which the
            # test proceeds and reads a PID that is not there yet.
            hang) sleep 2149 & echo $! > "${AICR_STUB_STARTED:?}.pid"
                  touch "${AICR_STUB_STARTED}"; wait $! ;;
        esac ;;
    recipe) exit 7 ;;
    validate)
        # Readiness-gate attempts: write the CTRF report to --output per
        # AICR_STUB_GATE, then exit with the matching verdict.
        printf '%s\n' "$*" > "${PWD}/validate-args"
        out=""; while (( $# )); do [[ "$1" == --output ]] && out="$2"; shift; done
        case "${AICR_STUB_GATE:-pass}" in
            pass)      cp "${AICR_STUB_FIXTURES:?}/ctrf-pass.json" "${out}"; exit 0 ;;
            fail)      cp "${AICR_STUB_FIXTURES:?}/ctrf-fail.json" "${out}"
                       echo "validator completed: name=expected-resources status=failed"; exit 1 ;;
            malformed) echo '{"results": not json' > "${out}"; exit 1 ;;
            noreport)  exit 1 ;;
        esac ;;
    *) exit 0 ;;
esac
STUB
chmod +x "${STUB_BIN}"/*
export PATH="${STUB_BIN}:${PATH}"
export AICR_BIN="${STUB_BIN}/aicr"

# run_prep <case-dir> [env...]: runs phase_prep in a subshell from a fresh
# directory so snapshot-result.json lands there; prints nothing, returns rc.
# Callers must NOT invoke it as `run_prep ... || rc=$?`: a function in an ||
# list runs with errexit suppressed, subshell included, and the phase would
# then continue past a failing step exactly as it never does under the real
# runner. Call it plainly and read $? on the next line.
run_prep() {
    local dir="$1"; shift
    mkdir -p "${dir}"
    (
        cd "${dir}" || exit 99
        # This subshell is the process a signal must reach. Publish its PID so
        # the interruption case below need not go looking for it: deriving it
        # with `pgrep -P` fails wherever process enumeration is restricted
        # (macOS sandboxes return "Cannot get process list"), and the empty
        # result there silently retargets the signal at the wrong process.
        echo "${BASHPID}" > "${dir}/phase.pid"
        # The per-cloud runners run the phase library under set -euo pipefail.
        set -euo pipefail
        local kv; for kv in "$@"; do export "${kv?}"; done
        # shellcheck source=tests/uat/lib/phases.sh
        source "${SCRIPT_DIR}/phases.sh"
        config="${dir}/config.yaml"; : > "${config}"
        phase_prep
    ) > "${dir}/log" 2>&1
}

record_ok() { # <dir> <jq filter>
    jq -e "$2" "$1/snapshot-result.json" >/dev/null 2>&1
}

# --- pass ----------------------------------------------------------------
d="${WORK}/pass"; run_prep "${d}" AICR_STUB_MODE=pass; rc=$?
[[ "${rc}" == 7 ]] && pass "passing snapshot continues into the recipe step" || { fail "passing snapshot: want rc 7 (stub recipe), got ${rc}"; sed "s/^/    | /" "${d}/log" >&2; }
record_ok "${d}" '.results.summary.passed == 1 and .results.tests[0].name == "snapshot" and .results.tests[0].status == "passed"' \
    && pass "passing snapshot records passed" || fail "passing snapshot record wrong: $(cat "${d}/snapshot-result.json" 2>/dev/null)"

# --- fail ----------------------------------------------------------------
d="${WORK}/fail"; run_prep "${d}" AICR_STUB_MODE=fail; rc=$?
[[ "${rc}" == 1 ]] && pass "failing snapshot exits 1" || fail "failing snapshot: want rc 1, got ${rc}"
record_ok "${d}" '.results.summary.failed == 1 and (.results.tests[0].message | test("rc=3"))' \
    && pass "failing snapshot records failed with the agent rc" || fail "failing snapshot record wrong: $(cat "${d}/snapshot-result.json" 2>/dev/null)"
grep -q "Snapshot failure debug" "${d}/log" && pass "failing snapshot still runs the debug dump" || fail "debug dump missing on failure"

# --- exit 0 without snapshot.yaml ----------------------------------------
d="${WORK}/nofile"; run_prep "${d}" AICR_STUB_MODE=nofile; rc=$?
[[ "${rc}" == 1 ]] && pass "missing snapshot.yaml is a failure" || fail "missing snapshot.yaml: want rc 1, got ${rc}"
record_ok "${d}" '.results.summary.failed == 1' && pass "missing snapshot.yaml records failed" || fail "missing snapshot.yaml record wrong"

# --- interrupted by TERM -------------------------------------------------
d="${WORK}/hang"; mkdir -p "${d}"; started="${d}/started"
run_prep "${d}" AICR_STUB_MODE=hang AICR_STUB_STARTED="${started}" &
prep_pid=$!
for _ in $(seq 1 100); do [[ -f "${started}" ]] && break; sleep 0.2; done
if [[ ! -f "${started}" ]]; then
    fail "interrupted snapshot: stub never started"; kill "${prep_pid}" 2>/dev/null || true
else
    # run_prep is a function in this shell; the phase runs in its subshell,
    # which is the process that must receive the signal. Both PIDs are read
    # from files the processes wrote themselves. Deriving the phase's with
    # `pgrep -P` fails wherever process enumeration is restricted -- a macOS
    # sandbox answers "Cannot get process list" -- and because that only
    # produced an empty string, the signal silently went to this shell's child
    # instead, leaving the agent behind to fail some later run.
    phase_pid="$(cat "${d}/phase.pid" 2>/dev/null || true)"
    agent_pid="$(cat "${started}.pid" 2>/dev/null || true)"
    kill -TERM "${phase_pid:-${prep_pid}}"
    rc=0; wait "${prep_pid}" || rc=$?
    [[ "${rc}" == 143 ]] && pass "interrupted snapshot terminates with 143" || fail "interrupted snapshot: want rc 143, got ${rc}"
    # Wait for the teardown instead of sampling once after a fixed sleep:
    # signal delivery and reaping are asynchronous, so a fixed delay is a
    # guess. `kill -0` asks about the one process this run started, so a
    # stray sleep belonging to anything else cannot answer for it.
    if [[ -z "${agent_pid}" ]]; then
        fail "interrupted snapshot: agent never recorded its PID"
    else
        for _ in $(seq 1 100); do kill -0 "${agent_pid}" 2>/dev/null || break; sleep 0.2; done
        if kill -0 "${agent_pid}" 2>/dev/null; then
            fail "interrupted snapshot left the agent's child process running"
        else
            pass "interrupted snapshot stops the agent's process tree"
        fi
    fi
    # The record is written by the phase's trap, after the signal arrives.
    for _ in $(seq 1 100); do [[ -s "${d}/snapshot-result.json" ]] && break; sleep 0.2; done
    record_ok "${d}" '.results.summary.other == 1 and (.results.tests[0].message | test("interrupted by SIGTERM"))' \
        && pass "interrupted snapshot records other" || fail "interrupted snapshot record wrong: $(cat "${d}/snapshot-result.json" 2>/dev/null)"
fi
# Belt and braces if an assertion above failed. Scoped to this run's PID: the
# old `pkill -f "sleep 2149"` would also have killed another run's agent.
[[ -n "${agent_pid:-}" ]] && kill "${agent_pid}" 2>/dev/null || true

# --- unwritable report ---------------------------------------------------
d="${WORK}/unwritable"; mkdir -p "${d}/snapshot-result.json"   # a directory blocks the write
run_prep "${d}" AICR_STUB_MODE=pass; rc=$?
[[ "${rc}" == 7 ]] && pass "unwritable report does not change the phase outcome" || fail "unwritable report: want rc 7, got ${rc}"
grep -q "failed to write snapshot-result.json" "${d}/log" && pass "unwritable report is logged as a warning" || fail "unwritable report warning missing"

# --- readiness phase (#2630) ----------------------------------------------
FIX="${WORK}/fixtures"; mkdir -p "${FIX}"
export AICR_STUB_FIXTURES="${FIX}"
cat > "${FIX}/ctrf-fail.json" <<'JSON'
{"reportFormat":"CTRF","specVersion":"0.0.0","results":{"tool":{"name":"aicr"},
 "summary":{"tests":3,"passed":1,"failed":1,"skipped":1,"pending":0,"other":0,"start":0,"stop":0},
 "tests":[
  {"name":"gpu-operator-health","status":"passed","duration":1},
  {"name":"expected-resources","status":"failed","duration":360,
   "message":"deployment validation failed: 1 resource(s) unhealthy",
   "stdout":["Checking 12 expected resources","Failed resources:","  DaemonSet gpu-operator/nvidia-driver-daemonset: 1/2 ready"]},
  {"name":"nodewright-tuning","status":"skipped","duration":0,"message":"not applicable"}]}}
JSON
cat > "${FIX}/ctrf-pass.json" <<'JSON'
{"reportFormat":"CTRF","results":{"tool":{"name":"aicr"},"summary":{"tests":1,"passed":1},
 "tests":[{"name":"expected-resources","status":"passed","duration":5}]}}
JSON

# run_lib <case-dir> <commands> [env...]: sources phases.sh under the runners'
# set -euo pipefail in a subshell rooted at <case-dir> and evals <commands>.
# TMPDIR points into the case so leaked gate scratch files are observable, and
# sleep advances SECONDS instead of waiting so the gate loop runs in no time.
# Same errexit caveat as run_prep: call plainly and read $? on the next line.
run_lib() {
    local dir="$1" cmds="$2"; shift 2
    mkdir -p "${dir}/tmp"
    (
        cd "${dir}" || exit 99
        set -euo pipefail
        export TMPDIR="${dir}/tmp" CLUSTER_DEBUG_DIR="${dir}/cluster-debug" RUN_ID=test
        local kv; for kv in "$@"; do export "${kv?}"; done
        # shellcheck source=tests/uat/lib/phases.sh
        source "${SCRIPT_DIR}/phases.sh"
        sleep() { SECONDS=$(( SECONDS + ${1%.*} )); }
        config="${dir}/config.yaml"; : > "${config}"
        eval "${cmds}"
    ) > "${dir}/log" 2>&1
}

# Dispatch: stub every phase so only the routing is under test.
stub_phases='for p in prep install readiness conformance train serve verify; do
    eval "phase_${p}() { echo \"ran ${p}\" >> \"${PWD}/order\"; }"; done'
d="${WORK}/dispatch-readiness"
run_lib "${d}" "${stub_phases}; uat_main readiness \"\${config}\""; rc=$?
[[ "${rc}" == 0 && "$(cat "${d}/order" 2>/dev/null)" == "ran readiness" ]] \
    && pass "readiness phase dispatches to phase_readiness only" \
    || fail "readiness dispatch: rc=${rc}, order=$(cat "${d}/order" 2>/dev/null)"
d="${WORK}/dispatch-all"
run_lib "${d}" "${stub_phases}; uat_main all \"\${config}\""; rc=$?
[[ "${rc}" == 0 && "$(tr '\n' ' ' < "${d}/order" 2>/dev/null)" == "ran prep ran install ran readiness ran conformance ran train ran verify " ]] \
    && pass "all runs readiness between install and conformance" \
    || fail "all dispatch: rc=${rc}, order=$(tr '\n' ' ' < "${d}/order" 2>/dev/null)"
d="${WORK}/dispatch-unknown"
run_lib "${d}" "uat_main bogus \"\${config}\""; rc=$?
[[ "${rc}" == 2 ]] && grep -q "prep | install | readiness | conformance" "${d}/log" \
    && pass "unknown phase lists readiness in the usage" || fail "unknown phase: rc=${rc}"

# Install is apply-only: the gate must not run inside it any more.
d="${WORK}/install-no-gate"
run_lib "${d}" 'yq() { echo helmfile; }
    install_helmfile() { echo applied >> "${PWD}/order"; }
    install_readiness_gate() { echo gate >> "${PWD}/order"; }
    phase_install'; rc=$?
[[ "${rc}" == 0 && "$(cat "${d}/order" 2>/dev/null)" == "applied" ]] \
    && pass "install applies without running the readiness gate" \
    || fail "install: rc=${rc}, order=$(cat "${d}/order" 2>/dev/null)"

# Pure extraction against the fixture report.
d="${WORK}/extract"; mkdir -p "${d}"
out="$( (source "${SCRIPT_DIR}/phases.sh"; readiness_gate_report_extract "${FIX}/ctrf-fail.json") 2>&1)"; rc=$?
if [[ "${rc}" == 0 ]] && grep -q '^- expected-resources status=failed: deployment validation failed' <<<"${out}" \
    && grep -q '^    Failed resources:$' <<<"${out}" \
    && grep -q 'nvidia-driver-daemonset: 1/2 ready' <<<"${out}" \
    && ! grep -q gpu-operator-health <<<"${out}"; then
    pass "extract carries the failing test's message and Failed resources block"
else
    fail "extract wrong (rc=${rc}): ${out}"
fi
out="$( (source "${SCRIPT_DIR}/phases.sh"; readiness_gate_report_failed_names "${FIX}/ctrf-fail.json") 2>&1)"; rc=$?
[[ "${rc}" == 0 && "${out}" == "expected-resources" ]] \
    && pass "failed names exclude passed and skipped tests" || fail "failed names (rc=${rc}): ${out}"
printf '{"results": not json' > "${d}/bad.json"
printf '{"results":{"tests":"nope"}}' > "${d}/wrongshape.json"
: > "${d}/empty.json"
for f in bad.json wrongshape.json empty.json missing.json; do
    rc_e=0; rc_n=0
    (source "${SCRIPT_DIR}/phases.sh"; readiness_gate_report_extract "${d}/${f}") >/dev/null 2>&1 || rc_e=$?
    (source "${SCRIPT_DIR}/phases.sh"; readiness_gate_report_failed_names "${d}/${f}") >/dev/null 2>&1 || rc_n=$?
    (( rc_e != 0 && rc_n != 0 )) && pass "unusable report (${f}) is reported, not parsed" \
        || fail "unusable report (${f}): extract rc=${rc_e}, names rc=${rc_n}"
done

# Gate end to end: a failing attempt records the validator's own output in the
# gate log and names it in the annotation; the scratch dir is cleaned up.
gate_env=(EXPECTED_GPU_NODES=skip READINESS_TIMEOUT_SECONDS=20 READINESS_CONSECUTIVE_PASSES=2)
d="${WORK}/gate-fail"
run_lib "${d}" 'phase_readiness' "${gate_env[@]}" AICR_STUB_GATE=fail; rc=$?
gl="${d}/cluster-debug/readiness-gate.log"
[[ "${rc}" == 1 ]] && pass "failed gate exits 1" || fail "failed gate: want rc 1, got ${rc}"
grep -q -- '^--- failed validator output (attempt 1) ---$' "${gl}" 2>/dev/null \
    && grep -q '^    Failed resources:$' "${gl}" \
    && pass "gate log carries each failed attempt's validator output" \
    || { fail "gate log missing failed validator output"; sed "s/^/    | /" "${gl}" >&2 2>/dev/null; }
grep -q '^::error title=UAT readiness gate failed::expected-resources: deployment phase did not pass 2x' "${d}/log" \
    && pass "failed gate annotates the failing validator by name" \
    || { fail "readiness annotation missing"; sed "s/^/    | /" "${d}/log" >&2; }
[[ -z "$(ls -A "${d}/tmp")" ]] && pass "failed gate removes its scratch files" || fail "failed gate leaked: $(ls -A "${d}/tmp")"

for mode in malformed noreport; do
    d="${WORK}/gate-${mode}"
    run_lib "${d}" 'phase_readiness' "${gate_env[@]}" AICR_STUB_GATE="${mode}"; rc=$?
    [[ "${rc}" == 1 ]] && pass "gate with ${mode} report still fails" || fail "gate ${mode}: want rc 1, got ${rc}"
    grep -q 'no usable CTRF report from this attempt' "${d}/cluster-debug/readiness-gate.log" 2>/dev/null \
        && grep -q '^::error title=UAT readiness gate failed::unknown validator: ' "${d}/log" \
        && pass "gate with ${mode} report falls back to a note and unknown validator" \
        || { fail "gate ${mode}: fallback note/annotation missing"; sed "s/^/    | /" "${d}/log" >&2; }
done

# A streak still short at the deadline, with a passing last attempt, must not
# blame an "unknown validator".
d="${WORK}/gate-short-streak"
run_lib "${d}" 'phase_readiness' EXPECTED_GPU_NODES=skip READINESS_TIMEOUT_SECONDS=20 READINESS_CONSECUTIVE_PASSES=5 AICR_STUB_GATE=pass; rc=$?
[[ "${rc}" == 1 ]] && grep -q '^::error title=UAT readiness gate failed::none on the last attempt: ' "${d}/log" \
    && pass "short streak with a passing last attempt names no validator" \
    || { fail "short streak: rc=${rc}"; sed "s/^/    | /" "${d}/log" >&2; }

d="${WORK}/gate-pass"
run_lib "${d}" 'phase_readiness' "${gate_env[@]}" AICR_STUB_GATE=pass; rc=$?
[[ "${rc}" == 0 ]] && pass "passing gate exits 0" || { fail "passing gate: want rc 0, got ${rc}"; sed "s/^/    | /" "${d}/log" >&2; }
# The deployed set lives in bundle/recipe.yaml (#2848); the gate must read it
# rather than the config's input recipe.
grep -q -- '--recipe bundle/recipe.yaml' "${d}/validate-args" 2>/dev/null \
    && pass "gate validates the bundle's recipe.yaml" \
    || { fail "gate validate args lack --recipe bundle/recipe.yaml"; cat "${d}/validate-args" >&2 2>/dev/null; }
! grep -q -- '--- failed validator output' "${d}/cluster-debug/readiness-gate.log" 2>/dev/null \
    && [[ -z "$(ls -A "${d}/tmp")" ]] \
    && pass "passing gate logs no failure block and cleans up" || fail "passing gate: stray failure block or leaked scratch"

# Exercise the serve phase with a fake cluster and endpoint. A stale AIBOM
# can have the right workload name and Ready condition, so match the current
# graph's owner UID as well.
serve_stubs='
kubectl() {
    case "$*" in
        "apply -f -") cat > serve-manifest.yaml ;;
        *"get dynamographdeployments.nvidia.com "*" -o jsonpath="*)
            case "${TEST_GRAPH_UID_LOOKUP:-}" in
                error) echo graph-uid; return 1 ;;
                empty) return 0 ;;
                *) echo graph-uid ;;
            esac ;;
        *"get dynamographdeployments.nvidia.com "*" -o json") echo "{\"spec\":{\"components\":[{},{}]}}" ;;
        *"get pods "*" -o json")
            local pod="{\"status\":{\"conditions\":[{\"type\":\"Ready\",\"status\":\"True\"}]}}"
            printf "{\"items\":[%s,%s]}\n" "${pod}" "${pod}" ;;
        *"get aiboms.aibom.k8saibom.dev -o json")
            : > aibom-queried
            if [[ "${TEST_AIBOM_MISSING:-}" == true ]]; then
                echo "{\"items\":[]}"
                return 0
            fi
            jq -n --arg uid "${TEST_AIBOM_OWNER_UID:-graph-uid}" --arg ready "${TEST_AIBOM_READY:-True}" \
                "{items:[{metadata:{name:\"graph-inventory\",ownerReferences:[{uid:\$uid,controller:true}]},
                 spec:{workloadRef:{kind:\"DynamoGraphDeployment\",name:\"vllm-agg\"}},
                 status:{conditions:[{type:\"Ready\",status:\$ready}]}}]}" ;;
        *"get aiboms.aibom.k8saibom.dev -o yaml")
            : > aibom-yaml-queried
            if [[ "${TEST_AIBOM_DEBUG_FAIL:-}" == true ]]; then
                echo "AIBOM YAML query failed" >&2
                return 1
            fi
            echo "kind: AIBOMList" ;;
        *"logs deployment/k8s-aibom --tail=200")
            : > aibom-logs-queried
            if [[ "${TEST_AIBOM_DEBUG_FAIL:-}" == true ]]; then
                echo "AIBOM controller log query failed" >&2
                return 1
            fi
            echo "AIBOM controller log" ;;
        *) return 0 ;;
    esac
}
curl() { printf "%s\n" "{\"choices\":[{\"message\":{\"content\":\"ok\"}}]}"; }
sleep() { SECONDS=$(( SECONDS + 120 )); }
phase_serve'

d="${WORK}/serve-aibom-ready"
run_lib "${d}" "${serve_stubs}" SERVE_REQUIRE_AIBOM=true; rc=$?
[[ "${rc}" == 0 ]] && grep -q '^    aibom.k8saibom.dev/enabled: "true"$' "${d}/serve-manifest.yaml" \
    && grep -q '^inventory OK: AIBOM dynamo-workload/graph-inventory is Ready' "${d}/log" \
    && [[ ! -e "${d}/aibom-yaml-queried" && ! -e "${d}/aibom-logs-queried" ]] \
    && pass "Dynamo serve opts in the namespace and requires a Ready AIBOM for the current graph" \
    || { fail "Dynamo serve did not verify the current graph AIBOM (rc=${rc})"; cat "${d}/log" >&2; }

for lookup in error empty; do
    d="${WORK}/serve-graph-uid-${lookup}"
    run_lib "${d}" "${serve_stubs}" SERVE_REQUIRE_AIBOM=true "TEST_GRAPH_UID_LOOKUP=${lookup}"; rc=$?
    [[ "${rc}" == 1 && ! -e "${d}/aibom-queried" && ! -e "${d}/aibom-yaml-queried" && ! -e "${d}/aibom-logs-queried" ]] \
        && grep -q '^::error::Could not read the UID of DynamoGraphDeployment ' "${d}/log" \
        && pass "Dynamo serve rejects a graph UID lookup with ${lookup} before querying inventory" \
        || { fail "Dynamo serve did not fail closed on graph UID lookup ${lookup} (rc=${rc})"; cat "${d}/log" >&2; }
done

for mode in TEST_AIBOM_MISSING=true TEST_AIBOM_OWNER_UID=stale-uid TEST_AIBOM_READY=False; do
    d="${WORK}/serve-aibom-${mode}"
    run_lib "${d}" "${serve_stubs}" SERVE_REQUIRE_AIBOM=true "${mode}"; rc=$?
    diagnostics="${d}/serve-logs/vllm-agg-aibom.log"
    [[ "${rc}" == 1 ]] && grep -q '^::error::No Ready AIBOM for DynamoGraphDeployment ' "${d}/log" \
        && grep -q 'dynamo-workload/vllm-agg (expected graph UID graph-uid)' "${diagnostics}" \
        && grep -q '^kind: AIBOMList$' "${diagnostics}" \
        && grep -q '^AIBOM controller log$' "${diagnostics}" \
        && pass "Dynamo serve fails and records inventory diagnostics for ${mode}" \
        || { fail "Dynamo serve did not fail with diagnostics for ${mode} (rc=${rc})"; cat "${d}/log" >&2; }
done

d="${WORK}/serve-aibom-debug-error"
run_lib "${d}" "${serve_stubs}" SERVE_REQUIRE_AIBOM=true TEST_AIBOM_MISSING=true TEST_AIBOM_DEBUG_FAIL=true; rc=$?
diagnostics="${d}/serve-logs/vllm-agg-aibom.log"
[[ "${rc}" == 1 ]] && grep -q '^::error::No Ready AIBOM for DynamoGraphDeployment ' "${d}/log" \
    && grep -q '^AIBOM YAML query failed$' "${diagnostics}" \
    && grep -q '^AIBOM controller log query failed$' "${diagnostics}" \
    && pass "inventory diagnostic failures preserve the Dynamo serve timeout" \
    || { fail "inventory diagnostic failures obscured the Dynamo serve timeout (rc=${rc})"; cat "${d}/log" >&2; }

d="${WORK}/serve-without-inventory"
run_lib "${d}" "${serve_stubs}" SERVE_REQUIRE_AIBOM=false; rc=$?
[[ "${rc}" == 0 && ! -e "${d}/aibom-queried" && ! -e "${d}/aibom-yaml-queried" && ! -e "${d}/aibom-logs-queried" ]] \
    && ! grep -q 'aibom.k8saibom.dev/enabled' "${d}/serve-manifest.yaml" \
    && pass "other serve lanes do not opt in or query inventory" \
    || { fail "serve unexpectedly required inventory (rc=${rc})"; cat "${d}/log" >&2; }

if (( fails > 0 )); then
    echo "${fails} test(s) failed (${ran} attempted)" >&2
    exit 1
fi
echo "All ${ran} phases_test cases passed"
