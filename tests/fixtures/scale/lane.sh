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

# Driver for the scale-phase KWOK lane (.github/workflows/scale-validation-kwok.yaml).
#
# One subcommand per lane case, so the workflow reads as the seven cases
# ADR-033 phase two asks for and a failing case names itself in the job log.
# The cases share state through ${WORK}: case 3 and case 6 read the artifacts
# case 1 produced, and case 6's ordering assertion is about case 1's log. Run
# them in the order the workflow runs them.
#
# EVERY assertion here fails closed. A check that passes because its
# precondition is missing is worse than no check at all, so each one first
# proves the thing it is about exists (a report file, a pod, a namespace, a log
# line) and only then judges it. Where a command is EXPECTED to fail, its exit
# status is captured into rc and a zero rc is itself a failure.
#
# Usage: lane.sh <setup|case1|...|case7>
# Env:
#   AICR_BIN          path to the aicr binary (required)
#   KIND_CLUSTER_NAME kind cluster the lane runs against (required)
#   WORK              scratch directory (default /tmp/aicr-scale-lane)

set -euo pipefail

FIXTURES="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
WORK="${WORK:-/tmp/aicr-scale-lane}"

# Several assertions grep slog records out of the run's own output as
# key=value text, so the lane pins the two variables that choose the handler
# rather than inherit whatever the runner exports. AICR_LOG_JSON renders the
# same records as JSON (pkg/cli/root.go Before), and "operation":"restart"
# does not contain the operation=restart those assertions look for; AICR_DEBUG
# switches handlers too. Not AICR_LOG_LEVEL: the CLI does not read it -- it
# derives the level from --debug alone -- so exporting it pins nothing.
export AICR_LOG_JSON=false
export AICR_DEBUG=false

# The PID of the background `aicr validate` a case currently has in flight,
# empty between cases. Three cases launch a run and then assert against the
# cluster, and an assertion that fails in between would leave that run
# writing to the cluster for the rest of the lane -- every later case
# asserts cluster-wide, so the interference would land somewhere else
# entirely. The trap below ends it. EXIT, not RETURN: RETURN does not fire on
# the exit() that fail() performs. INT and TERM as well as EXIT, because bash
# does not run an EXIT trap when it dies on an untrapped signal -- which is
# what a cancelled job and an expired step timeout send, and those are
# precisely the paths that would leave a run writing to the cluster.
BACKGROUND_RUN_PID=""

reap_background_run() {
    [[ -n "${BACKGROUND_RUN_PID}" ]] || return 0
    kill -KILL "${BACKGROUND_RUN_PID}" 2>/dev/null || true
    wait "${BACKGROUND_RUN_PID}" 2>/dev/null || true
    BACKGROUND_RUN_PID=""
}
trap reap_background_run EXIT INT TERM

# The --data overlay. Only validators/catalog.yaml lives under it, so the
# layered provider sees exactly the scale entries and nothing else.
DATA_DIR="${FIXTURES}/data"
RECIPE="${FIXTURES}/recipe.yaml"
RECIPE_PROBE="${FIXTURES}/recipe-probe.yaml"

# The label kind-config.yaml puts on the single real worker, and the value the
# conflicting-selector case asks for instead. Spelled once: case 1 asserts the
# runner landed on the node carrying the first, and case 1's load assertions
# search the load pods for the same key.
RUNNER_LABEL_KEY='aicr.run/scale-runner'
RUNNER_SELECTOR="${RUNNER_LABEL_KEY}=true"
NOWHERE_SELECTOR="${RUNNER_LABEL_KEY}=no-such-node"

# The environment string every live run records. ADR-033 requires a live run to
# name the cluster it measured.
ENVIRONMENT='aicr ci: kind + KWOK scale lane'

# Three of the six ownership labels a generated scale load namespace carries
# (v1.ScaleLoadNamespaceLabels) -- enough to FIND one. Matching them proves
# nothing about deletability: sweep.acceptScaleLoadNamespace also requires
# aicr.run/run-id, a 32-hex aicr.run/gpu-test-run, and an aicr.run/scale-check
# that reconstructs the name, which is what the decoy case exercises.
LOAD_NS_SELECTOR='app.kubernetes.io/component=scale-load,app.kubernetes.io/managed-by=aicr-validator,app.kubernetes.io/name=aicr'

# The scale runner POD's labels. The aicr.run/phase label is on the Job only;
# the pod template carries name, component and validator, so the check name is
# what identifies the runner pod.
RUNNER_POD_SELECTOR='app.kubernetes.io/name=aicr,app.kubernetes.io/component=validation,aicr.run/validator=fixture-scale-churn'

# assert_gone_or_terminating fails unless the object is absent or already
# being deleted. It is deliberately not `! kubectl get`: a denial, a throttled
# apiserver or a dead context is also non-zero, and reading any of those as
# "the sweep recovered it" is how a recovery check reports green without the
# sweep having done anything. Only a NotFound counts as absent.
assert_gone_or_terminating() {
    local kind="${1}" name="${2}" message="${3}" out rc
    out="$(kubectl get "${kind}" "${name}" -o jsonpath='{.metadata.deletionTimestamp}' 2>&1)" && rc=0 || rc=$?
    if ((rc == 0)); then
        [[ -n "${out}" ]] || fail "${message}"
        return 0
    fi
    grep -qF 'NotFound' <<<"${out}" ||
        fail "cannot tell whether ${kind}/${name} survived: kubectl exited ${rc}: ${out}"
}

fail() {
    echo "::error::${*}" >&2
    exit 1
}

note() { echo "=== ${*}"; }

# require_file fails when path is absent or empty. Every CTRF assertion runs
# through it first, so a case can never pass on a report that was never
# written.
require_file() {
    local path="$1" what="$2"
    [[ -s "${path}" ]] || fail "${what}: ${path} is missing or empty"
}

# ctrf reads one jq expression out of a CTRF report, failing when jq fails or
# the expression yields null/empty. "no value" is never an answer here.
ctrf() {
    local path="$1" expr="$2" value
    require_file "${path}" "CTRF report"
    value="$(jq -r "${expr}" "${path}")" || fail "jq ${expr} failed on ${path}"
    if [[ -z "${value}" || "${value}" == "null" ]]; then
        fail "CTRF ${path}: ${expr} yielded no value"
    fi
    printf '%s\n' "${value}"
}

# scale_test is the jq path to the one test result of a scale report.
scale_test() {
    printf '.results.tests[] | select(.name == "%s")' "$1"
}

# load_namespaces lists the generated scale load namespaces that carry the
# complete ownership label set.
load_namespaces() {
    kubectl get namespaces -l "${LOAD_NS_SELECTOR}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'
}

# wait_for runs a predicate until it succeeds or the deadline passes. It exits
# nonzero on timeout; callers decide whether that is fatal.
wait_for() {
    local what="$1" seconds="$2"
    shift 2
    local deadline=$((SECONDS + seconds))
    while ((SECONDS < deadline)); do
        if "$@"; then
            return 0
        fi
        sleep 2
    done
    echo "timed out after ${seconds}s waiting for ${what}" >&2
    return 1
}

# run_validate runs one live scale run. It never aborts the script on a
# nonzero exit: every case decides for itself what the exit status should be.
# The caller reads ${RC} and ${LOG}.
run_validate() {
    local log="$1" out="$2" recipe="$3" selector="$4"
    RC=0
    LOG="${log}"
    "${AICR_BIN}" validate \
        --recipe "${recipe}" \
        --data "${DATA_DIR}" \
        --phase scale \
        --environment "${ENVIRONMENT}" \
        --scale-runner-node-selector "${selector}" \
        --output "${out}" \
        >"${log}" 2>&1 || RC=$?
    echo "aicr validate exited ${RC}; log: ${log}"
}

# ---------------------------------------------------------------------------

cmd_setup() {
    # The binary, the cluster name and the context are main's business now,
    # because every subcommand needs them, not only this one.
    command -v jq >/dev/null || fail "jq is required by every assertion in this lane"
    command -v yq >/dev/null || fail "yq is required by the digest case"
    # WORK is caller-supplied; :- only guards the empty case.
    [[ "${WORK}" == /* && "${WORK}" != / ]] ||
        fail "refusing to rm -rf ${WORK}: WORK must be an absolute path below the root"
    rm -rf "${WORK}"
    mkdir -p "${WORK}"

    note "applying the disruptive target"
    kubectl apply -f "${FIXTURES}/target-workload.yaml"
    kubectl -n scale-fixture rollout status deployment/scale-fixture-target --timeout=120s

    # Fail closed on the precondition every later case rests on: the real
    # worker exists and carries the runner label. Without it case 1 would
    # assert placement against a node that is not there, and case 2's
    # "no node matches" would be true for the wrong reason.
    local workers
    workers="$(kubectl get nodes -l "${RUNNER_SELECTOR}" -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')"
    [[ "$(printf '%s\n' "${workers}" | grep -c .)" -eq 1 ]] ||
        fail "expected exactly one node labelled ${RUNNER_SELECTOR}, got: ${workers}"
    printf '%s' "${workers}" | tr -d '\n' >"${WORK}/runner-node"
    note "runner node: $(cat "${WORK}/runner-node")"

    local kwok_nodes
    kwok_nodes="$(kubectl get nodes -l type=kwok -o name | grep -c . || true)"
    ((kwok_nodes > 0)) || fail "no KWOK fake nodes; the load would have nowhere to go"
    note "KWOK nodes: ${kwok_nodes}"
}

# Case 7 — an oversized --data entry is rejected before any Job exists.
#
# It runs FIRST, on purpose: the assertion is cluster-wide
# (`kubectl get jobs -l aicr.run/phase=scale`), and it is only honest while no
# other case has left a scale Job behind.
cmd_case7() {
    note "case 7: oversized --data entry"
    local pre
    pre="$(count_scale_jobs)" || fail "cannot list scale Jobs; case 7's assertions would be vacuous"
    ((pre == 0)) || fail "case 7 must run before any scale Job exists; found ${pre}"

    # Built here rather than committed: defaults.ConfigMapMaxBytes is 1 MiB, so
    # a fixture large enough to trip it has no business in the tree.
    local big="${WORK}/oversized"
    rm -rf "${big}"
    mkdir -p "${big}/validators"
    # The layered provider requires a registry.yaml in any external data
    # directory; the lane's own empty one serves.
    cp "${DATA_DIR}/registry.yaml" "${big}/registry.yaml"
    local pad
    pad="$(head -c 1024 /dev/zero | tr '\0' 'x')"
    {
        cat <<'HEAD'
apiVersion: validator.nvidia.com/v1alpha1
kind: ValidatorCatalog
metadata:
  name: aicr-scale-oversized
  version: "1.0.0"
scale:
  - name: fixture-scale-churn
    description: An entry whose effective definition exceeds the ConfigMap limit.
    timeout: 5m
    runner:
      type: kube-burner
      config:
        jobs:
          - name: churn
            iterations: 1
            objects:
              - template: |
                  apiVersion: v1
                  kind: Pod
                  metadata:
                    name: scale-load-{{.Iteration}}-{{.Replica}}
                  spec:
                    containers:
                      - name: pause
                        image: registry.k8s.io/pause:3.10
                inputVars:
HEAD
        # 1.5 MiB of padding, as inputVars the digest binds byte for byte, so
        # the effective definition is over the limit however it is serialized.
        local i
        for ((i = 1; i <= 1536; i++)); do
            printf '                  pad%04d: "%s"\n' "${i}" "${pad}"
        done
        # Required even here: an entry without it is rejected for being
        # ill-formed, which is a different rejection from the one under test.
        printf '    disruptiveActions: []\n'
    } >"${big}/validators/catalog.yaml"
    [[ "$(wc -c <"${big}/validators/catalog.yaml")" -gt 1048576 ]] ||
        fail "the oversized catalog is not actually over 1 MiB"

    local rc=0
    "${AICR_BIN}" validate \
        --recipe "${RECIPE}" \
        --data "${big}" \
        --phase scale \
        --environment "${ENVIRONMENT}" \
        --scale-runner-node-selector "${RUNNER_SELECTOR}" \
        >"${WORK}/case7.log" 2>&1 || rc=$?
    cat "${WORK}/case7.log"

    ((rc != 0)) || fail "an oversized scale entry was accepted (exit 0)"
    # ExitInvalidInput: the entry is malformed input, not an infrastructure
    # failure, and the difference is what tells an operator to edit the catalog.
    ((rc == 2)) || fail "expected exit 2 (invalid input) for an oversized entry, got ${rc}"
    grep -qF 'ConfigMap limit' "${WORK}/case7.log" ||
        fail "the rejection does not name the ConfigMap limit it broke"

    local post
    post="$(count_scale_jobs)" || fail "cannot list scale Jobs; case 7's assertions would be vacuous"
    ((post == 0)) || fail "an oversized entry was rejected but ${post} scale Job(s) exist"
    note "case 7 passed"
}

# Case 1 — placement isolation.
#
# Runs with --no-cleanup so the runner pod survives the run and can be read
# back. The generated load does not: --no-cleanup gates the orchestrator's
# reclaim, while the runner pod deletes its own load unconditionally from a
# deferred cleanup (validators/scale, scaleRun.cleanup), and nothing plumbs a
# no-cleanup signal into the pod. So the load is snapshotted while the run is
# still in flight, as cases 4 and 5 do. Cases 3 and 6 read this run's
# artifacts.
cmd_case1() {
    note "case 1: placement isolation"
    LOG="${WORK}/case1.log"
    local load_json="${WORK}/case1-load-pods.json"
    "${AICR_BIN}" validate \
        --recipe "${RECIPE}" \
        --data "${DATA_DIR}" \
        --phase scale \
        --environment "${ENVIRONMENT}" \
        --scale-runner-node-selector "${RUNNER_SELECTOR}" \
        --no-cleanup \
        --output "${WORK}/case1.json" \
        >"${LOG}" 2>&1 &
    local pid=$!
    BACKGROUND_RUN_PID="${pid}"

    local load_ns=""
    if wait_for "the generated load, scheduled" 300 run_alive_and_load_scheduled "${pid}"; then
        load_ns="$(load_namespaces | awk 'NR==1')"
        # Immediately, before the churn check finishes and the pod's deferred
        # cleanup deletes the namespace out from under the read.
        kubectl get pods -n "${load_ns}" -o json >"${load_json}" || true
        echo "${load_ns}" >"${WORK}/case1-load-ns"
    fi

    RC=0
    wait "${pid}" || RC=$?
    BACKGROUND_RUN_PID=""
    cat "${LOG}"
    ((RC == 0)) || fail "the churn scenario did not pass (exit ${RC}); see ${LOG}"
    [[ -n "${load_ns}" ]] || fail "no scale load namespace carried the ownership labels while the run was in flight"

    local report="${WORK}/case1.json" test_path
    test_path="$(scale_test fixture-scale-churn)"
    local status execution
    status="$(ctrf "${report}" "${test_path} | .status")"
    [[ "${status}" == "passed" ]] || fail "fixture-scale-churn status is ${status}, want passed"
    execution="$(ctrf "${report}" "${test_path} | .scale.execution")"
    [[ "${execution}" == "started" ]] || fail "execution is ${execution}, want started"

    # (a) The runner pod ran on the one real node the selector names.
    #
    # Selected by aicr.run/validator, not aicr.run/phase: BuildScaleJobPlan's
    # labels go on the JOB, while the pod template carries only name,
    # component and validator (v1/job_plan.go, renderJob). The check name is
    # unique, so this selects exactly this scenario's pod.
    local runner_node want_node pod_count
    want_node="$(cat "${WORK}/runner-node")"
    # Failed and terminating pods are filtered out so .items[0] is not
    # whichever the apiserver listed first. Not for a backoff retry: the
    # scale Job sets BackoffLimit 0 (v1/job_plan.go), so there is never a
    # second attempt -- a pod left over from an earlier case is the shape
    # this guards against.
    local runner_json="${WORK}/case1-runner-pods.json"
    kubectl get pods --all-namespaces -l "${RUNNER_POD_SELECTOR}" -o json >"${runner_json}"
    jq '[.items[] | select(.status.phase != "Failed" and .metadata.deletionTimestamp == null)]' \
        "${runner_json}" >"${runner_json}.live"
    pod_count="$(jq 'length' "${runner_json}.live")"
    ((pod_count == 1)) || fail "expected exactly one live scale runner pod, found ${pod_count}"
    runner_node="$(jq -r '.[0].spec.nodeName // ""' "${runner_json}.live")"
    [[ "${runner_node}" == "${want_node}" ]] ||
        fail "the runner pod landed on ${runner_node}, not the selected node ${want_node}"

    # (b) The generated load landed on KWOK fake nodes.
    require_file "${load_json}" "the load pod snapshot"
    local load_count
    load_count="$(jq '.items | length' "${load_json}")"
    ((load_count > 0)) || fail "the load namespace ${load_ns} holds no pod"

    local kwok_nodes
    kwok_nodes="$(kubectl get nodes -l type=kwok -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' | sort)"
    # Read into a variable first: a process substitution hides its
    # producer's exit status, so a jq that failed here would yield zero
    # iterations and pass this assertion without evaluating anything.
    local node load_nodes
    load_nodes="$(jq -r '.items[].spec.nodeName // ""' "${load_json}")"
    while IFS= read -r node; do
        [[ -n "${node}" ]] || fail "a load pod has no node assigned"
        grep -qxF "${node}" <<<"${kwok_nodes}" ||
            fail "a load pod landed on ${node}, which is not a KWOK node"
    done <<<"${load_nodes}"

    # (c) The runner's selector never reached the load. Both directions:
    #     no load pod carries the selector key, and no load pod carries the
    #     required node affinity BuildScaleJobPlan gives the runner.
    # Counted rather than tested with jq -e: -e exits 1 for a false result
    # and >= 2 for a jq error, and `if jq -e` reads both as "the constraint
    # did not reach the load". A malformed snapshot would pass both
    # directions of an isolation check without either being evaluated.
    local leaked_selector leaked_affinity
    leaked_selector="$(jq --arg k "${RUNNER_LABEL_KEY}" \
        '[.items[] | select(.spec.nodeSelector[$k] != null)] | length' "${load_json}")" ||
        fail "cannot read ${load_json} to check the runner selector did not reach the load"
    ((leaked_selector == 0)) ||
        fail "${leaked_selector} load pod(s) carry the runner node selector key ${RUNNER_LABEL_KEY}"
    leaked_affinity="$(jq '[.items[] | select(.spec.affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution != null)] | length' \
        "${load_json}")" ||
        fail "cannot read ${load_json} to check the runner affinity did not reach the load"
    ((leaked_affinity == 0)) ||
        fail "${leaked_affinity} load pod(s) carry a required node affinity; the runner constraint reached the load"
    # (d) The disruption was observed, not merely issued. This is the only
    #     end-to-end proof the replacement observer works against a real
    #     apiserver: a pass condition cannot supply it, because none of them
    #     reads the replacement record.
    local action_count issued replacement_count replacement_complete
    action_count="$(ctrf "${report}" "${test_path} | .scale.actions | length")"
    ((action_count == 1)) ||
        fail "the record carries ${action_count} action(s), want the 1 the scenario declares"
    # ctrf fails on an absent or null value, which is what an action the
    # apiserver never accepted carries here.
    issued="$(ctrf "${report}" "${test_path} | .scale.actions[0].issuedAt")"
    note "the restart was accepted at ${issued}"
    # Absent, not zero, when nothing watched -- so this distinguishes "the
    # observer never started" from "it ran and saw no replacement".
    replacement_count="$(ctrf "${report}" "${test_path} | .scale.actions[0].replacement.count")"
    ((replacement_count >= 1)) ||
        fail "the restart observed ${replacement_count} replacement pod(s); the rollout replaced nothing"
    replacement_complete="$(ctrf "${report}" "${test_path} | .scale.actions[0].replacement.complete")"
    [[ "${replacement_complete}" == "true" ]] ||
        fail "the replacement observation is incomplete, so its count is only a lower bound"

    note "case 1 passed (runner on ${want_node}, ${load_count} load pod(s) in ${load_ns}," \
        "${replacement_count} replacement pod(s) observed)"
}

# Case 3 — the scale phase runs snapshot-free.
cmd_case3() {
    note "case 3: snapshot-free execution"
    require_file "${WORK}/case1.json" "case 1 report (run case1 first)"

    # Listed and matched in two steps: folded together, a kubectl that failed
    # would yield no output, match nothing, and read exactly like "no snapshot
    # ConfigMap exists".
    local all_cms snapshots
    all_cms="$(kubectl get configmaps --all-namespaces \
        -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}')" ||
        fail "cannot list ConfigMaps; 'no snapshot ConfigMap' would prove nothing"
    snapshots="$(printf '%s\n' "${all_cms}" | grep -F '/aicr-snapshot-' || true)"
    [[ -z "${snapshots}" ]] || fail "the scale run wrote a snapshot ConfigMap: ${snapshots}"

    local agent_jobs agents
    agent_jobs="$(kubectl get jobs --all-namespaces \
        -l 'app.kubernetes.io/component=snapshot-agent' -o name)" ||
        fail "cannot list snapshot-agent Jobs; 'no agent Job' would prove nothing"
    agents="$(printf '%s' "${agent_jobs}" | grep -c . || true)"
    ((agents == 0)) || fail "the scale run deployed ${agents} snapshot-agent Job(s)"

    # Fail closed on the inverse: the run must actually have reached the
    # cluster, or "no snapshot" is true of a run that did nothing.
    local jobs
    jobs="$(count_scale_jobs)" || fail "cannot list scale Jobs; case 3's inverse guard would be vacuous"
    ((jobs > 0)) || fail "no scale Job exists, so 'no snapshot was taken' proves nothing"
    note "case 3 passed (${jobs} scale Job(s), no snapshot ConfigMap, no agent Job)"
}

# Case 6 — the restart action's resolved target is printed before the first
# Job, and editing that target changes the definition digest.
cmd_case6() {
    note "case 6: restart action ordering and digest"
    require_file "${WORK}/case1.log" "case 1 log (run case1 first)"

    # Ordering. "scale scenario disruptive action" is logged by
    # scaleScenario.log(), which resolveScaleScenarios calls before it returns;
    # "running validator" is the first line runValidatorJob logs. The first
    # must precede the first occurrence of the second.
    local action_line job_line
    # || true on both: with pipefail a grep that matches nothing would make
    # the substitution fail and set -e would kill the case before it could
    # name what was missing, which is the whole point of the two checks below.
    action_line="$(grep -n 'scale scenario disruptive action' "${WORK}/case1.log" | awk -F: 'NR==1{print $1}' || true)"
    job_line="$(grep -n 'running validator' "${WORK}/case1.log" | awk -F: 'NR==1{print $1}' || true)"
    [[ -n "${action_line}" ]] || fail "the run printed no disruptive action"
    [[ -n "${job_line}" ]] || fail "the run never started a validator Job; the ordering proves nothing"
    ((action_line < job_line)) ||
        fail "the disruptive action was printed at line ${action_line}, after the Job started at ${job_line}"

    # The printed line carries the RESOLVED target: the namespace comes from
    # the recipe's componentRefs, not from the scenario.
    local printed
    printed="$(sed -n "${action_line}p" "${WORK}/case1.log")"
    local field
    for field in 'operation=restart' 'namespace=scale-fixture' 'kind=Deployment' 'name=scale-fixture-target'; do
        grep -qF "${field}" <<<"${printed}" ||
            fail "the printed action does not carry ${field}: ${printed}"
    done

    # Digest. Resolved offline twice, with the RECIPE edited between -- not
    # the catalog. ScaleDefinition hashes the catalog entry verbatim
    # (scale_digest.go), so editing the entry's target would change the
    # digest even if resolved targets had been dropped from the definition
    # altogether. Moving the component's namespace in the recipe leaves the
    # entry byte-identical and changes only Targets[].Namespace, which is the
    # property this case claims.
    local base="${WORK}/digest-base.json" edited="${WORK}/digest-edited.json"
    local edited_recipe="${WORK}/digest-recipe.yaml"
    cp "${RECIPE}" "${edited_recipe}"
    yq -i '(.componentRefs[] | select(.name == "gpu-operator")).namespace =
        "scale-fixture-elsewhere"' "${edited_recipe}"
    grep -qF 'scale-fixture-elsewhere' "${edited_recipe}" ||
        fail "the yq edit did not move the component; the digest comparison would be vacuous"

    "${AICR_BIN}" validate --recipe "${RECIPE}" --data "${DATA_DIR}" --phase scale \
        --no-cluster --output "${base}" >"${WORK}/case6-base.log" 2>&1 ||
        fail "the offline baseline run failed; see ${WORK}/case6-base.log"
    "${AICR_BIN}" validate --recipe "${edited_recipe}" --data "${DATA_DIR}" --phase scale \
        --no-cluster --output "${edited}" >"${WORK}/case6-edited.log" 2>&1 ||
        fail "the offline edited run failed; see ${WORK}/case6-edited.log"

    # --no-cluster records the digest in the skipped result's message:
    # "skipped - no-cluster mode (definition digest sha256:<64 hex>)".
    local base_digest edited_digest
    base_digest="$(ctrf "${base}" "$(scale_test fixture-scale-churn) | .message" |
        sed -n 's/.*definition digest \(sha256:[0-9a-f]\{64\}\).*/\1/p')"
    edited_digest="$(ctrf "${edited}" "$(scale_test fixture-scale-churn) | .message" |
        sed -n 's/.*definition digest \(sha256:[0-9a-f]\{64\}\).*/\1/p')"
    [[ -n "${base_digest}" ]] || fail "no definition digest in the baseline report"
    [[ -n "${edited_digest}" ]] || fail "no definition digest in the edited report"
    [[ "${base_digest}" != "${edited_digest}" ]] ||
        fail "moving the target's namespace left the definition digest at ${base_digest}"
    note "case 6 passed (${base_digest} -> ${edited_digest})"
}

# Case 2 — a runner node selector that matches no node.
cmd_case2() {
    note "case 2: conflicting selector"
    # Everything case 1 left behind goes first: this case asserts on the one
    # scale pod it creates, and case 1's --no-cleanup pod is still around.
    cleanup_residue

    run_validate "${WORK}/case2.log" "${WORK}/case2.json" "${RECIPE_PROBE}" "${NOWHERE_SELECTOR}"
    cat "${WORK}/case2.log"
    ((RC != 0)) || fail "a scenario whose runner can never schedule reported success"

    local report="${WORK}/case2.json" test_path
    test_path="$(scale_test fixture-scale-probe)"
    local status fail_reason execution message
    # The Job controller enforces the Job's deadline before the orchestrator's
    # wait envelope runs out, so a runner that never schedules is a failed
    # check whose failReason says it reached no verdict of its own. The
    # result classifier reads that as indeterminate, not as a cluster verdict.
    status="$(ctrf "${report}" "${test_path} | .status")"
    [[ "${status}" == "failed" ]] || fail "status is ${status}, want failed"
    fail_reason="$(ctrf "${report}" "${test_path} | .extra.failReason")"
    [[ "${fail_reason}" == "deadline-exceeded" ]] ||
        fail "failReason is ${fail_reason}, want deadline-exceeded"
    execution="$(ctrf "${report}" "${test_path} | .scale.execution")"
    [[ "${execution}" == "never-started" ]] || fail "execution is ${execution}, want never-started"
    message="$(ctrf "${report}" "${test_path} | .message")"
    grep -qF 'Unschedulable' <<<"${message}" ||
        fail "the message does not carry the Unschedulable pending reason: ${message}"
    note "case 2 passed (exit ${RC}, status failed, failReason deadline-exceeded, execution never-started)"
}

# Case 4 — SIGINT mid-scenario.
cmd_case4() {
    note "case 4: interrupt mid-scenario"
    cleanup_residue

    local out="${WORK}/case4.json" log="${WORK}/case4.log"
    "${AICR_BIN}" validate \
        --recipe "${RECIPE}" \
        --data "${DATA_DIR}" \
        --phase scale \
        --environment "${ENVIRONMENT}" \
        --scale-runner-node-selector "${RUNNER_SELECTOR}" \
        --output "${out}" \
        >"${log}" 2>&1 &
    local pid=$!
    BACKGROUND_RUN_PID="${pid}"

    # Waits for the generated load, not merely for a Job object: a Job exists
    # the instant it is applied, before the runner is scheduled and before
    # anything disruptive has happened, so interrupting on that signal tests
    # the preflight rather than a scenario cut short.
    if ! wait_for "the generated load namespace" 300 load_namespace_exists; then
        kill -KILL "${pid}" 2>/dev/null || true
        wait "${pid}" 2>/dev/null || true
        BACKGROUND_RUN_PID=""
        cat "${log}"
        fail "the run created no load, so there was nothing to interrupt"
    fi
    # The run may have exited in the window since wait_for returned; let the
    # assertions below report that rather than dying here with no diagnostic.
    kill -INT "${pid}" 2>/dev/null || true
    local rc=0
    wait "${pid}" || rc=$?
    BACKGROUND_RUN_PID=""
    cat "${log}"
    ((rc != 0)) || fail "an interrupted run reported success"

    local test_path status cleanup execution
    test_path="$(scale_test fixture-scale-churn)"
    # Checked before the rest: "not passed" and "clean" are both true of a run
    # that never got anywhere, so without this the case would be green for a
    # scenario that was never cut short. unknown is admitted because a run
    # interrupted during capture legitimately cannot classify itself -- but
    # it is also what a run interrupted in PREFLIGHT reports, so on its own
    # it would readmit the very case this check excludes. What rules that
    # out is the wait above: the load namespace existed before the signal,
    # which only a runner that reached the cluster creates.
    execution="$(ctrf "${out}" "${test_path} | .scale.execution")"
    case "${execution}" in
        started | unknown) ;;
        *) fail "execution is ${execution}; the runner never ran, so nothing was interrupted" ;;
    esac
    status="$(ctrf "${out}" "${test_path} | .status")"
    [[ "${status}" != "passed" ]] || fail "an interrupted scenario reported passed"
    cleanup="$(ctrf "${out}" "${test_path} | .scale.cleanup")"
    case "${cleanup}" in
        pending | clean) ;;
        *) fail "cleanup is ${cleanup}, want pending or clean" ;;
    esac
    note "case 4 passed (exit ${rc}, execution ${execution}, status ${status}, cleanup ${cleanup})"
}

# Case 5 — the CLI is killed outright, and `aicr sweep` recovers what it owns
# while two decoys survive.
cmd_case5() {
    note "case 5: killed CLI, recovered by sweep"
    cleanup_residue

    local log="${WORK}/case5.log"
    "${AICR_BIN}" validate \
        --recipe "${RECIPE}" \
        --data "${DATA_DIR}" \
        --phase scale \
        --environment "${ENVIRONMENT}" \
        --scale-runner-node-selector "${RUNNER_SELECTOR}" \
        --output "${WORK}/case5.json" \
        >"${log}" 2>&1 &
    local pid=$!
    BACKGROUND_RUN_PID="${pid}"

    # The load pods, not only their namespace: the runner creates the
    # namespace first, and a kill in the gap before it applies the load
    # leaves a namespace the sweep assertions below would read as empty.
    if ! wait_for "the generated load, scheduled" 300 run_alive_and_load_scheduled "${pid}"; then
        kill -KILL "${pid}" 2>/dev/null || true
        wait "${pid}" 2>/dev/null || true
        BACKGROUND_RUN_PID=""
        cat "${log}"
        fail "the run created no scheduled load, so there is no residue to recover"
    fi
    # As above: an exit in the race window is not this case's failure, and a
    # bare kill would abort it under set -e with nothing printed.
    kill -KILL "${pid}" 2>/dev/null || true
    wait "${pid}" 2>/dev/null || true
    BACKGROUND_RUN_PID=""

    local owned run_id token check_hash
    owned="$(load_namespaces | awk 'NR==1')"
    [[ -n "${owned}" ]] || fail "the load namespace vanished before the sweep"
    run_id="$(kubectl get ns "${owned}" -o jsonpath='{.metadata.labels.aicr\.run/run-id}')"
    token="$(kubectl get ns "${owned}" -o jsonpath='{.metadata.labels.aicr\.run/gpu-test-run}')"
    check_hash="$(kubectl get ns "${owned}" -o jsonpath='{.metadata.labels.aicr\.run/scale-check}')"
    [[ -n "${run_id}" && -n "${token}" && -n "${check_hash}" ]] ||
        fail "the load namespace ${owned} is missing an ownership label"

    # The RBAC the killed run left behind (job.ServiceAccountName /
    # ClusterRoleBindingName are both "aicr-validator-<runID>").
    local rbac="aicr-validator-${run_id}"
    kubectl get clusterrolebinding "${rbac}" >/dev/null ||
        fail "the killed run left no ClusterRoleBinding ${rbac}; there is nothing to recover"

    # A killed run's Job outlives it, and `aicr sweep` keeps a scale load
    # namespace and every run-scoped object while a validator Job carrying
    # their run ID still exists -- deliberately, because a Job is the one
    # signal that says a run may still be alive. In production that guard
    # lifts when the Job TTL controller reaps the Job, about an hour after it
    # finishes (defaults.JobTTLAfterFinished). Deleting it here stands in for
    # that reaping; waiting it out would make the lane an hour longer and
    # would test the TTL controller rather than the sweep. Fail closed: the
    # Job must be there to delete, or the SIGKILL did not leave what this
    # case is about.
    local job_ns job_name
    # The range form, not .items[0]: an index into an empty list is an error
    # kubectl exits 1 on, which under set -e kills the case before the fail()
    # below can say what was actually missing.
    job_ns="$(kubectl get jobs --all-namespaces -l "aicr.run/run-id=${run_id}" \
        -o jsonpath='{range .items[0:1]}{.metadata.namespace}{end}')"
    job_name="$(kubectl get jobs --all-namespaces -l "aicr.run/run-id=${run_id}" \
        -o jsonpath='{range .items[0:1]}{.metadata.name}{end}')"
    [[ -n "${job_ns}" && -n "${job_name}" ]] ||
        fail "the killed run left no validator Job carrying run ID ${run_id}"
    # The runner's container is SIGKILLed on its node, the way a lost node or
    # an OOM kill ends it, so its deferred cleanup never runs and the load it
    # applied is the killed-run residue this case is about. Deleting the pod
    # does not do that, forcibly or not: the kubelet still stops the
    # container with a stop signal and a grace period, and the runner then
    # deletes its own load namespace, leaving the sweep nothing to recover.
    # crictl stop with a zero timeout sends SIGKILL without a stop signal
    # first. The Job runs with restartPolicy Never and backoffLimit 0, so
    # nothing replaces the container.
    # By the pod's own labels, not the run ID: the run ID is on the Job, and
    # the pod template carries only name, component and validator (see
    # RUNNER_POD_SELECTOR).
    local runner_pod runner_node runner_container
    runner_pod="$(kubectl get pods -n "${job_ns}" -l "${RUNNER_POD_SELECTOR}" \
        -o jsonpath='{range .items[0:1]}{.metadata.name}{end}')" ||
        fail "cannot list the runner pod of run ${run_id}"
    [[ -n "${runner_pod}" ]] ||
        fail "the killed run left no runner pod to kill; the sweep would have nothing to recover"
    runner_node="$(kubectl get pod -n "${job_ns}" "${runner_pod}" -o jsonpath='{.spec.nodeName}')" ||
        fail "cannot read the node of runner pod ${runner_pod}"
    [[ -n "${runner_node}" ]] || fail "runner pod ${runner_pod} is not bound to a node"
    # A kind node is a container named after the node.
    runner_container="$(docker exec "${runner_node}" crictl ps -q --name validator \
        --label "io.kubernetes.pod.name=${runner_pod}")" ||
        fail "cannot list the containers on node ${runner_node}"
    [[ -n "${runner_container}" ]] ||
        fail "runner pod ${runner_pod} has no running validator container on ${runner_node}"
    docker exec "${runner_node}" crictl stop --timeout 0 "${runner_container}" >/dev/null ||
        fail "could not SIGKILL the runner container ${runner_container} on ${runner_node}"
    # Orphaned rather than cascaded, then the pod removed: its container is
    # already dead, so nothing is left to run the runner's cleanup.
    kubectl delete job -n "${job_ns}" "${job_name}" --cascade=orphan --wait=true
    kubectl delete pod -n "${job_ns}" "${runner_pod}" --grace-period=0 --force --wait=true

    # DECOY 1: the name shape of a load namespace, no labels at all. It is
    # the weaker of the two: Plan lists namespaces with a label selector, so
    # an unlabeled namespace is never even a candidate, and this catches only
    # a mutation that widens both the server-side selector and the predicate.
    # Decoy 2 is the one that tests the predicate itself.
    local decoy_unlabeled
    decoy_unlabeled="aicr-scale-$(printf '%s' "${run_id}" | sha256sum | cut -c1-8)-dead"
    # A name of the right family -- the aicr-scale- prefix and a trailing
    # segment -- and no labels. Not the real shape: a load namespace is
    # aicr-scale-<WorkloadNamespaceSuffix(runID)>-<4 hex> (v1/scale_load.go),
    # and neither middle nor trailing segment here matches that. It does not
    # need to: an unlabeled namespace is refused before its name is read.
    # Guard against the vanishingly
    # unlikely case where "dead" IS this check's hash: the decoy must be a
    # namespace the sweep would otherwise be entitled to delete, not the one it
    # is required to delete.
    [[ "${decoy_unlabeled}" != "${owned}" ]] ||
        fail "the unlabeled decoy collides with the owned namespace ${owned}"
    kubectl create namespace "${decoy_unlabeled}"

    # DECOY 2: this run's ownership labels copied verbatim onto a name the run
    # could never have derived. The trailing "-0" is the trap: the iteration
    # suffix is leading-zero-free and starts at 1, so iteration 0 is spelled
    # without a suffix and "-0" reconstructs from nothing.
    local decoy_labeled="${owned}-0"
    kubectl create namespace "${decoy_labeled}"
    kubectl label namespace "${decoy_labeled}" \
        'app.kubernetes.io/name=aicr' \
        'app.kubernetes.io/managed-by=aicr-validator' \
        'app.kubernetes.io/component=scale-load' \
        "aicr.run/run-id=${run_id}" \
        "aicr.run/gpu-test-run=${token}" \
        "aicr.run/scale-check=${check_hash}"

    # Both decoys must really be there before the sweep, or their survival
    # afterwards says nothing.
    kubectl get namespace "${decoy_unlabeled}" >/dev/null || fail "decoy 1 was not created"
    kubectl get namespace "${decoy_labeled}" >/dev/null || fail "decoy 2 was not created"

    # Below defaults.ValidationSweepMinAge (2h) the sweep consults its live-pod
    # guard (sweep/plan.go), and this fixture's generated load IS pods, held
    # Running forever by KWOK. Left alone the sweep would skip the namespace
    # with "still has live pods" and exit 0, and the assertion below would fail
    # on a sweep that behaved correctly. Deleting them stands in for the load
    # going terminal, the same way the Job deletion above stands in for the TTL
    # controller. Fail closed: they must be there to delete.
    local load_pods
    load_pods="$(kubectl get pods -n "${owned}" -o name)" ||
        fail "cannot list the load pods in ${owned}; the sweep assertion would be about nothing"
    [[ -n "${load_pods}" ]] || fail "the load namespace ${owned} holds no pods, so this case tests nothing"
    kubectl delete pods -n "${owned}" --all --wait=true
    local load_pods_after
    load_pods_after="$(kubectl get pods -n "${owned}" -o name)" ||
        fail "cannot list the load pods in ${owned} after deleting them"
    [[ -z "${load_pods_after}" ]] ||
        fail "the load pods in ${owned} outlived their deletion"

    # --older-than is the age floor; 5s with a short wait keeps the lane
    # bounded. The sweep then observes its own settle window (a few minutes)
    # before it deletes anything, which is why the workflow step's timeout is
    # generous.
    sleep 10

    # Re-checked here, not only before the Job deletion: a runner that got a
    # SIGTERM best-effort deletes its own load inside its termination grace,
    # so the namespace could be gone or Terminating by now -- and then "sweep
    # deleted it" would pass with the sweep having done nothing. The SIGKILL
    # above is what keeps that from being the normal path.
    [[ "$(kubectl get namespace "${owned}" -o jsonpath='{.status.phase}')" == "Active" ]] ||
        fail "the load namespace ${owned} was already going away before the sweep ran"
    local sweep_rc=0
    "${AICR_BIN}" sweep --older-than 5s --yes >"${WORK}/case5-sweep.log" 2>&1 || sweep_rc=$?
    # Exit 6 means the apiserver ended the settle watch early and NOTHING was
    # deleted; the command documents re-running as the response. Retried once,
    # and only for that code: any other nonzero exit is a real failure and
    # must not be retried into a green lane.
    if ((sweep_rc == 6)); then
        echo "sweep settle watch ended early; retrying once"
        sweep_rc=0
        "${AICR_BIN}" sweep --older-than 5s --yes >>"${WORK}/case5-sweep.log" 2>&1 || sweep_rc=$?
    fi
    cat "${WORK}/case5-sweep.log"
    ((sweep_rc == 0)) || fail "aicr sweep exited ${sweep_rc}; see ${WORK}/case5-sweep.log"

    # Gone or Terminating, the way the decoys are checked below: the sweep
    # deletes with background propagation and documents that it does not await
    # termination, so the namespace is still gettable when the command
    # returns. Asserting absence would race the namespace controller.
    assert_gone_or_terminating namespace "${owned}" \
        "sweep kept the owned load namespace ${owned}"
    assert_gone_or_terminating clusterrolebinding "${rbac}" \
        "sweep kept the run's ClusterRoleBinding ${rbac}"
    # Active, not merely gettable: the sweep deletes with background
    # propagation and does not wait, so a decoy it had just deleted would
    # still answer a plain `get` for a second or two -- caught in the act and
    # reported green. The jsonpath is empty for both "absent" and "field
    # absent", so it is compared rather than tested for emptiness.
    [[ "$(kubectl get namespace "${decoy_unlabeled}" -o jsonpath='{.status.phase}' 2>/dev/null)" == "Active" ]] ||
        fail "sweep DELETED the unlabeled decoy ${decoy_unlabeled}"
    [[ "$(kubectl get namespace "${decoy_labeled}" -o jsonpath='{.status.phase}' 2>/dev/null)" == "Active" ]] ||
        fail "sweep DELETED the mislabelled decoy ${decoy_labeled}"

    kubectl delete namespace "${decoy_unlabeled}" "${decoy_labeled}" --wait=false
    note "case 5 passed (${owned} and ${rbac} recovered, both decoys survived)"
}

# count_scale_jobs prints how many scale Jobs exist, and FAILS when it cannot
# tell. Separating the listing from the counting is the whole point: folded
# into one pipeline, a kubectl that failed counts zero, which is the answer
# every negative assertion in this lane is hoping for.
count_scale_jobs() {
    local listed
    listed="$(kubectl get jobs --all-namespaces -l 'aicr.run/phase=scale' -o name)" || return 1
    printf '%s' "${listed}" | grep -c . || true
}

load_namespace_exists() {
    [[ -n "$(load_namespaces | awk 'NR==1')" ]]
}

# load_pods_scheduled waits for what the assertions actually read, not for
# the namespace that precedes it. The ownership labels are on the namespace,
# which the runner creates before it generates anything into it, so a wait on
# the namespace alone returns in the gap before the four load pods exist or
# are bound — and the caller then snapshots an empty list and fails a correct
# run for holding no pod, or for a pod with no node.
load_pods_scheduled() {
    local ns scheduled
    ns="$(load_namespaces | awk 'NR==1')" || return 1
    [[ -n "${ns}" ]] || return 1
    scheduled="$(kubectl get pods -n "${ns}" \
        -o jsonpath='{range .items[?(@.spec.nodeName)]}{.metadata.name}{"\n"}{end}')" || return 1
    [[ -n "${scheduled}" ]]
}

# run_alive_and_load_scheduled is load_pods_scheduled for a wait that must
# not outlive the run it is waiting on. A run that died early — a bad image,
# a preflight rejection — can never create the load, and waiting the full
# envelope for it buries the real failure under a timeout.
#
# The early arm returns 0 meaning STOP WAITING, not "found": the caller
# distinguishes the two by the emptiness of the namespace it then reads, and
# fails on an empty one. (It fires rarely in any case — an exited child this
# shell has not reaped is a zombie, for which kill -0 still succeeds.)
run_alive_and_load_scheduled() {
    local pid="$1"
    if ! kill -0 "${pid}" 2>/dev/null; then
        return 0
    fi
    load_pods_scheduled
}

# require_context pins kubectl to the lane's own cluster. Without it the
# cluster-wide negatives ("no scale Job", "no snapshot ConfigMap") are
# assertions about whichever cluster the runner happens to point at, which
# could be one where they are trivially true.
require_context() {
    local want="kind-${KIND_CLUSTER_NAME}"
    kubectl config use-context "${want}" >/dev/null ||
        fail "no kube context ${want}; the lane would assert against another cluster"
    local got
    got="$(kubectl config current-context)"
    [[ "${got}" == "${want}" ]] || fail "kube context is ${got}, want ${want}"
}

# cleanup_residue removes what an earlier case deliberately left behind, so the
# next case's cluster-wide assertions are about its own run. Deliberately NOT
# `aicr sweep`: the sweep is itself under test in case 5.
cleanup_residue() {
    # kubectl delete takes no --all-namespaces, so the Jobs are deleted one by
    # one from an explicit namespace/name listing.
    # Listed into a variable first: a process substitution hides its
    # producer's exit status, so a failed listing would clean nothing and
    # still return 0, leaving the next case's cluster-wide assertions to run
    # against the previous case's residue.
    local entry ns name jobs namespaces
    jobs="$(kubectl get jobs --all-namespaces -l 'aicr.run/phase=scale' \
        -o jsonpath='{range .items[*]}{.metadata.namespace}/{.metadata.name}{"\n"}{end}')" ||
        fail "cannot list scale Jobs to clean up; the next case would not be isolated"
    while IFS=/ read -r ns name; do
        [[ -n "${ns}" && -n "${name}" ]] || continue
        kubectl delete job -n "${ns}" "${name}" --ignore-not-found --wait=true
    done <<<"${jobs}"
    namespaces="$(load_namespaces)" ||
        fail "cannot list scale load namespaces to clean up; the next case would not be isolated"
    while IFS= read -r entry; do
        [[ -n "${entry}" ]] || continue
        kubectl delete namespace "${entry}" --ignore-not-found --wait=true
    done <<<"${namespaces}"
}

main() {
    [[ $# -eq 1 ]] || { echo "Usage: $0 <setup|case1|case2|case3|case4|case5|case6|case7>" >&2; exit 1; }
    : "${AICR_BIN:?set AICR_BIN to the aicr binary}"
    : "${KIND_CLUSTER_NAME:?set KIND_CLUSTER_NAME to the kind cluster the lane runs against}"
    # Every subcommand, not only setup: a maintainer running one case by hand
    # would otherwise have its cluster-wide negatives evaluated against
    # whatever context kubectl points at, which is what this prevents.
    require_context
    case "$1" in
        setup) cmd_setup ;;
        case1) cmd_case1 ;;
        case2) cmd_case2 ;;
        case3) cmd_case3 ;;
        case4) cmd_case4 ;;
        case5) cmd_case5 ;;
        case6) cmd_case6 ;;
        case7) cmd_case7 ;;
        *) echo "unknown subcommand: $1" >&2; exit 1 ;;
    esac
}

main "$@"
