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

# Unit tests for the Run:ai inference CUJ (runai-serve.sh): the three readers
# that decide pass or fail from cluster state, the manifests the phase
# creates, the preconditions phase_runai_serve fails closed on, and the phase
# end to end against a stubbed kubectl: each decision of the run, and which
# objects it creates and deletes.
#
# Hermetic: kubectl is a stub. A missing yq or jq is a FAILURE, not a skip,
# because the readers under test are yq and jq programs.

set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

command -v yq >/dev/null 2>&1 || { echo "FAIL: yq is not on PATH; runai_serve_dependency_gaps is a yq program" >&2; exit 1; }
command -v jq >/dev/null 2>&1 || { echo "FAIL: jq is not on PATH; the pod and PodGroup readers are jq programs" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/runai-serve-test.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT
fails=0
pass() { echo "  ok   $1"; }
fail() { echo "FAIL: $1" >&2; fails=$((fails + 1)); }
check() { # <desc> <want> <got>
    if [[ "$2" == "$3" ]]; then pass "$1"; else fail "$1: want '$2', got '$3'"; fi
}

# shellcheck source=tests/uat/lib/runai-serve.sh
source "${SCRIPT_DIR}/runai-serve.sh"

# --- runai_serve_dependency_gaps -------------------------------------------

# report <file> <lws available> <knative available> <hpa available> <kourier available>
# The shape is Run:ai's: getOptionalComponentsStatus and GetKnativeStatus in
# runai-cluster/cluster/go-operator at tag 3.0.24.
report() {
    cat > "$1" <<EOF
dependencies:
  required:
    prometheus:
      available: true
  optional:
    lws:
      available: $2
      reason: "LeaderWorkerSet CRD is not installed in the cluster"
    knative:
      available: $3
      reason: "Feature kubernetes.podspec-schedulername is not enabled"
      components:
        hpa:
          available: $4
          reason: "hpa not found"
        kourier:
          available: $5
          reason: "kourier not found"
          components:
            external-config-domain:
              available: false
              reason: "no domain configured"
EOF
}

report "${WORK}/all.yaml" true true true true
check "every inference dependency available reports no gap" \
    "" "$(runai_serve_dependency_gaps "${WORK}/all.yaml")"

report "${WORK}/no-lws.yaml" false true true true
check "an unavailable lws is named with Run:ai's reason" \
    "lws: LeaderWorkerSet CRD is not installed in the cluster" \
    "$(runai_serve_dependency_gaps "${WORK}/no-lws.yaml")"

report "${WORK}/no-knative.yaml" true false true true
check "an unavailable knative is named with Run:ai's reason" \
    "knative: Feature kubernetes.podspec-schedulername is not enabled" \
    "$(runai_serve_dependency_gaps "${WORK}/no-knative.yaml")"

# Knative's own `available` does not cover these two, so a report with the
# controller up and Kourier missing must still be a gap.
report "${WORK}/no-kourier.yaml" true true true false
check "a missing Kourier is a gap although knative itself is available" \
    "knative kourier: kourier not found" \
    "$(runai_serve_dependency_gaps "${WORK}/no-kourier.yaml")"

report "${WORK}/no-hpa.yaml" true true false true
check "a missing HPA autoscaler is a gap although knative itself is available" \
    "knative hpa: hpa not found" \
    "$(runai_serve_dependency_gaps "${WORK}/no-hpa.yaml")"

# The external domain is unconfigured on purpose (cluster-local only), and
# Run:ai reports that below kourier. It must not count.
check "an unconfigured external domain is not a gap" \
    "" "$(runai_serve_dependency_gaps "${WORK}/all.yaml")"

printf 'dependencies:\n  optional:\n    pytorch:\n      available: true\n' > "${WORK}/absent.yaml"
check "a report with no lws or knative entry lists all four as gaps" \
    "4" "$(runai_serve_dependency_gaps "${WORK}/absent.yaml" | wc -l | tr -d ' ')"

: > "${WORK}/empty.yaml"
check "an empty report lists all four as gaps" \
    "4" "$(runai_serve_dependency_gaps "${WORK}/empty.yaml" | wc -l | tr -d ' ')"

# --- runai_serve_pod_gaps and runai_serve_pod_group -------------------------

# pod <name> <scheduler> <node> <pod group> [deleting]
pod() {
    jq -cn --arg n "$1" --arg s "$2" --arg node "$3" --arg g "$4" --arg d "${5:-}" '
      {metadata: ({name: $n, annotations: (if $g == "" then {} else {"pod-group-name": $g} end)}
                  + (if $d == "" then {} else {deletionTimestamp: "2026-11-22T10:00:00Z"} end)),
       spec: ({} + (if $s == "" then {} else {schedulerName: $s} end)
                 + (if $node == "" then {} else {nodeName: $node} end))}'
}
pods() { jq -cs '{items: .}' > "$1"; }

{ pod lws-0 runai-scheduler node-a pg-1; pod lws-0-1 runai-scheduler node-a pg-1; pod lws-0-2 runai-scheduler node-b pg-1; } \
    | pods "${WORK}/gang.json"
check "three bound pods in one PodGroup report no gap" \
    "" "$(runai_serve_pod_gaps "${WORK}/gang.json" 3)"
check "the PodGroup of a gang is the one its pods name" \
    "pg-1" "$(runai_serve_pod_group "${WORK}/gang.json")"

check "a pod count below the group size is a gap" \
    "found 3 pod(s), want 4" "$(runai_serve_pod_gaps "${WORK}/gang.json" 4)"

{ pod lws-0 runai-scheduler node-a pg-1; pod lws-0-1 default-scheduler node-a pg-1; } | pods "${WORK}/other-scheduler.json"
check "a pod another scheduler bound is a gap" \
    "pod lws-0-1 names scheduler default-scheduler, want runai-scheduler" \
    "$(runai_serve_pod_gaps "${WORK}/other-scheduler.json" 2)"

{ pod lws-0 runai-scheduler node-a pg-1; pod lws-0-1 runai-scheduler "" pg-1; } | pods "${WORK}/unbound.json"
check "a pod no scheduler bound is a gap" \
    "pod lws-0-1 is not bound to a node" "$(runai_serve_pod_gaps "${WORK}/unbound.json" 2)"

{ pod lws-0 runai-scheduler node-a ""; } | pods "${WORK}/ungrouped.json"
check "a pod the pod-grouper has not grouped is a gap" \
    "pod lws-0 has no pod-group-name annotation" "$(runai_serve_pod_gaps "${WORK}/ungrouped.json" 1)"

{ pod lws-0 runai-scheduler node-a pg-1; pod lws-0-1 runai-scheduler node-a pg-2; } | pods "${WORK}/split.json"
check "pods in separate PodGroups are a gap: that is not one gang" \
    "pods are spread over 2 PodGroups: pg-1, pg-2" "$(runai_serve_pod_gaps "${WORK}/split.json" 2)"

# A revision replaced during a cold start leaves its old pod Terminating.
{ pod ksvc-new runai-scheduler node-a pg-1; pod ksvc-old default-scheduler "" "" deleting; } | pods "${WORK}/terminating.json"
check "a pod being deleted is ignored" \
    "" "$(runai_serve_pod_gaps "${WORK}/terminating.json" 1)"

check "more pods than wanted is a gap: the count is exact, not a floor" \
    "found 3 pod(s), want 2" "$(runai_serve_pod_gaps "${WORK}/gang.json" 2)"

printf '{"items": []}' > "${WORK}/none.json"
check "no pods at all is a gap, never a pass" \
    "found 0 pod(s), want 1" "$(runai_serve_pod_gaps "${WORK}/none.json" 1)"

: > "${WORK}/empty.json"
check "an empty read of the pod list is a gap, never a pass" \
    "the pod list could not be read" "$(runai_serve_pod_gaps "${WORK}/empty.json" 1)"

# --- runai_serve_podgroup_gaps ---------------------------------------------

# podgroup <file> <queue> <minMember> <owner kind>
podgroup() {
    jq -n --arg q "$2" --argjson m "$3" --arg o "$4" \
        '{metadata: {name: "pg-1", ownerReferences: [{kind: $o, name: "x"}]}, spec: {queue: $q, minMember: $m}}' > "$1"
}

podgroup "${WORK}/pg.json" team-a 3 LeaderWorkerSet
check "a PodGroup in the Project queue with the gang size and owner reports no gap" \
    "" "$(runai_serve_podgroup_gaps "${WORK}/pg.json" team-a 3 LeaderWorkerSet)"
check "a PodGroup in another queue is a gap" \
    "PodGroup pg-1 is in queue team-a, want team-b" \
    "$(runai_serve_podgroup_gaps "${WORK}/pg.json" team-b 3 LeaderWorkerSet)"
# minMember 1 on a group of three is three pods scheduled one by one.
podgroup "${WORK}/pg-solo.json" team-a 1 LeaderWorkerSet
check "a PodGroup smaller than the group is a gap: the pods are not a gang" \
    "PodGroup pg-1 has minMember 1, want 3" \
    "$(runai_serve_podgroup_gaps "${WORK}/pg-solo.json" team-a 3 LeaderWorkerSet)"
# A Pod-owned group is KAI's per-pod fallback for a Knative revision.
podgroup "${WORK}/pg-pod.json" team-a 1 Pod
check "a Pod-owned PodGroup is a gap for a Knative revision" \
    "PodGroup pg-1 is owned by Pod, want Revision" \
    "$(runai_serve_podgroup_gaps "${WORK}/pg-pod.json" team-a 1 Revision)"

check "an empty read of the PodGroup is a gap, never a pass" \
    "the PodGroup could not be read" "$(runai_serve_podgroup_gaps "${WORK}/empty.json" team-a 1 Revision)"

# --- rendered manifests -----------------------------------------------------
# A missing schedulerName is invisible on a cluster where the Project enforces
# Run:ai's scheduler, and fails only where it does not. Read it off the render.

runai_serve_render_lws runai-team-a > "${WORK}/lws.yaml"
check "the LeaderWorkerSet is rendered into the Project namespace" \
    "runai-team-a" "$(yq -r '.metadata.namespace' "${WORK}/lws.yaml")"
check "the LeaderWorkerSet pods name runai-scheduler" \
    "runai-scheduler" "$(yq -r '.spec.leaderWorkerTemplate.workerTemplate.spec.schedulerName' "${WORK}/lws.yaml")"
check "the LeaderWorkerSet is a group of three" \
    "3" "$(yq -r '.spec.leaderWorkerTemplate.size' "${WORK}/lws.yaml")"
# With a leaderTemplate the leader would need its own schedulerName.
check "the LeaderWorkerSet has no separate leader template" \
    "null" "$(yq -r '.spec.leaderWorkerTemplate.leaderTemplate' "${WORK}/lws.yaml")"
check "the LeaderWorkerSet requests no GPU" \
    "0" "$(yq -r '[.. | select(has("nvidia.com/gpu"))] | length' "${WORK}/lws.yaml")"

runai_serve_render_ksvc runai-team-a > "${WORK}/ksvc.yaml"
check "the Knative Service pods name runai-scheduler" \
    "runai-scheduler" "$(yq -r '.spec.template.spec.schedulerName' "${WORK}/ksvc.yaml")"
# min-scale above zero would make the scale-to-zero assertion unreachable.
check "the Knative Service sets no min-scale" \
    "null" "$(yq -r '.spec.template.metadata.annotations["autoscaling.knative.dev/min-scale"]' "${WORK}/ksvc.yaml")"
check "the Knative Service listens on the port Knative probes" \
    "8080" "$(yq -r '.spec.template.spec.containers[0].ports[0].containerPort' "${WORK}/ksvc.yaml")"

runai_serve_render_client runai-team-a "http://aicr-uat-ksvc.runai-team-a.svc.cluster.local" > "${WORK}/client.yaml"
check "the client pod names runai-scheduler" \
    "runai-scheduler" "$(yq -r '.spec.schedulerName' "${WORK}/client.yaml")"
check "the client pod runs once" \
    "Never" "$(yq -r '.spec.restartPolicy' "${WORK}/client.yaml")"
# shellcheck disable=SC2016 # the pattern is the rendered text, unexpanded
case "$(yq -r '.spec.containers[0].command[2]' "${WORK}/client.yaml")" in
    *'wget -q -O- -T 30 "http://aicr-uat-ksvc.runai-team-a.svc.cluster.local"'*'$((i+1))'*)
        pass "the client requests the URL and keeps its retry counter for the pod's shell" ;;
    *) fail "client command: $(yq -r '.spec.containers[0].command[2]' "${WORK}/client.yaml")" ;;
esac

for doc in lws ksvc client; do
    check "every image in the ${doc} manifest is pinned by digest" \
        "0" "$(yq -r '[.. | select(has("image")) | .image | select(test("@sha256:[0-9a-f]{64}$") | not)] | length' "${WORK}/${doc}.yaml")"
    check "the ${doc} manifest carries the phase label cleanup selects" \
        "runai-serve" "$(yq -r '.metadata.labels["aicr.run/uat-phase"]' "${WORK}/${doc}.yaml")"
done
# The cleanup's leftover-pod check selects pods, and a pod takes its labels
# from the template, not from the object that owns it.
check "the LeaderWorkerSet's pods carry the phase label cleanup selects" \
    "runai-serve" "$(yq -r '.spec.leaderWorkerTemplate.workerTemplate.metadata.labels["aicr.run/uat-phase"]' "${WORK}/lws.yaml")"
check "the Knative revision's pods carry the phase label cleanup selects" \
    "runai-serve" "$(yq -r '.spec.template.metadata.labels["aicr.run/uat-phase"]' "${WORK}/ksvc.yaml")"

# --- phase_runai_serve preconditions ---------------------------------------
# Driven in a subshell because the phase exits. kubectl is a function stub, so
# reaching the cluster would be a test bug: it records every call. timeout is
# stubbed too: the real one runs a program, and cannot run a shell function.
# The stub records the bound it was given and the kubectl arguments it bounds,
# one line per call, and runs the call.

timeout() { echo "$1 ${*:3}" >> "${WORK}/timeout.calls"; shift; "$@"; }

# run_phase <namespace value, or "" for unset> <kubectl stub body>
run_phase() {
    (
        cd "${WORK}" || exit 2
        : > "${WORK}/kubectl.calls"
        : > "${WORK}/timeout.calls"
        eval "kubectl() { echo \"\$*\" >> \"${WORK}/kubectl.calls\"; $2; }"
        if [[ -n "$1" ]]; then
            export AICR_RUNAI_PROJECT_NAMESPACE="$1"
        else
            unset AICR_RUNAI_PROJECT_NAMESPACE
        fi
        phase_runai_serve
    )
}

out="$(run_phase "" 'return 0' 2>&1)"; rc=$?
check "an unset Project namespace fails the phase rather than skipping it" "1" "${rc}"
check "the failure names the missing input" \
    "::error::AICR_RUNAI_PROJECT_NAMESPACE is not set; the Run:ai inference CUJ runs in a Run:ai Project namespace" "${out}"
check "an unset Project namespace touches no cluster" "0" "$(wc -l < "${WORK}/kubectl.calls" | tr -d ' ')"

out="$(run_phase gone 'return 1' 2>&1)"; rc=$?
check "an unreadable namespace fails the phase" "1" "${rc}"
check "the failure names the namespace" "::error::could not read namespace gone" "${out}"

# kubectl prints "<no value>" for a label the namespace does not carry.
out="$(run_phase default 'echo "<no value>"' 2>&1)"; rc=$?
check "a namespace that is not a Run:ai Project fails the phase" "1" "${rc}"
check "the failure says why the namespace does not qualify" \
    "::error::namespace default has no runai/queue label, so it is not a Run:ai Project namespace" "${out}"
check "nothing is created in a namespace that is not a Project" \
    "0" "$(grep -c -E '^(apply|delete|create)' "${WORK}/kubectl.calls")"

# --- phase_runai_serve end to end -------------------------------------------
# The whole phase against a kubectl that answers from fixtures. Each FAKE_*
# variable is one thing the cluster says; a case changes one and reads the
# phase's exit status and the creates and deletes it issued.

{ pod ksvc-1 runai-scheduler node-a pg-ksvc; } | pods "${WORK}/ksvc-pods.json"
podgroup "${WORK}/podgroup-pg-1.json" team-a 3 LeaderWorkerSet
podgroup "${WORK}/podgroup-pg-ksvc.json" team-a 1 Revision

# fake_kubectl <kubectl arguments...>
fake_kubectl() {
    local args="$*" kind manifest
    echo "${args}" >> "${WORK}/kubectl.calls"
    case "$1" in
    create)
        # Read stdin once: the stub needs both the kind and, for the
        # FAKE_CREATE_LOST path below, the run-label value actually present
        # in the submitted manifest (not an assumed one), so that removing
        # the label from a renderer is a change this stub can detect too.
        manifest="$(cat)"
        kind="$(printf '%s' "${manifest}" | yq -r '.kind' -)"
        if [[ " ${FAKE_EXISTING:-} " == *" ${kind} "* ]]; then
            echo "Error from server (AlreadyExists): ${kind} already exists" >&2
            return 1
        fi
        # FAKE_CREATE_LOST names a kind whose create response is lost: the
        # object is stored (a later get-by-token finds it, below) but this
        # call still reports failure, as a dropped connection or a timeout
        # would. What gets stored for that later read is whatever label
        # value the manifest actually carried, including none at all --
        # so a renderer that stops setting the label makes the read-back
        # come back empty, same as it would against a real API server.
        if [[ " ${FAKE_CREATE_LOST:-} " == *" ${kind} "* ]]; then
            printf '%s' "${manifest}" | yq -r ".metadata.labels.\"${RUNAI_SERVE_RUN_LABEL_KEY}\" // \"\"" - \
                > "${WORK}/lost-create-token"
            echo "error: timed out waiting for the response" >&2
            return 1
        fi
        echo "created ${kind}" >> "${WORK}/kubectl.calls"
        ;;
    delete)
        # FAKE_DELETE_FAILS names the one resource whose delete fails.
        if [[ "$2" == "${FAKE_DELETE_FAILS:-}" ]]; then
            return 1
        fi
        return "${FAKE_DELETE_RC:-0}"
        ;;
    logs)
        printf '%b' "${FAKE_LOG-ok\n}"
        ;;
    get)
        case "${args}" in
        "get namespace "*) echo "team-a" ;;
        "get configmap runai-public "*) cat "${FAKE_REPORT:-${WORK}/all.yaml}" ;;
        *"jsonpath={.status.conditions"*'"Available"'*) echo "${FAKE_AVAILABLE-True}" ;;
        *"jsonpath={.status.conditions"*'"Ready"'*) echo "${FAKE_READY-True}" ;;
        *"jsonpath={.status.url}"*) echo "${FAKE_URL-http://aicr-uat-ksvc.runai-team-a.svc.cluster.local}" ;;
        *"jsonpath={.status.phase}"*) echo "${FAKE_PHASE-Succeeded}" ;;
        "get deployments "*) echo "${FAKE_REPLICAS-0}" ;;
        "get podgroups.scheduling.run.ai "*" -o json") cat "${FAKE_PODGROUPS-${WORK}}/podgroup-$3.json" ;;
        "get pods "*"leaderworkerset.sigs.k8s.io/name="*) cat "${FAKE_GANG-${WORK}/gang.json}" ;;
        # The revision's pods: one while the request is checked, and
        # FAKE_REVISION_PODS once the phase has asked for the replica count.
        "get pods "*"serving.knative.dev/service="*" -o json")
            if grep -q '^get deployments ' "${WORK}/kubectl.calls"; then
                cat "${FAKE_REVISION_PODS-${WORK}/none.json}"
            else
                cat "${FAKE_KSVC_PODS-${WORK}/ksvc-pods.json}"
            fi
            ;;
        "get pods "*"aicr.run/uat-phase=runai-serve -o json") cat "${WORK}/none.json" ;;
        # The lost-create recovery read: whatever run-label value the
        # submitted manifest actually carried (captured by the `create`
        # case above), not an assumed match -- so a renderer that drops the
        # label makes this come back empty, exactly as a real API server's
        # object would, and the recovery check in runai_serve_create fails
        # to match it against RUNAI_SERVE_RUN_ID.
        *"-o go-template="*'uat-run'*)
            if [[ -n "${FAKE_CREATE_LOST:-}" ]]; then
                cat "${WORK}/lost-create-token" 2>/dev/null
            fi
            ;;
        esac
        ;;
    esac
}

# run_serve [VAR=value ...]: the phase with the fixtures above, each timeout
# cut to a second so a check that never passes costs one poll. An assignment
# can lengthen one of them again.
run_serve() {
    (
        cd "${WORK}" || exit 2
        : > "${WORK}/kubectl.calls"
        : > "${WORK}/timeout.calls"
        rm -rf "${WORK}/serve-logs"
        kubectl() { fake_kubectl "$@"; }
        RUNAI_SERVE_DEPENDENCY_TIMEOUT_SECONDS=1
        RUNAI_SERVE_READY_TIMEOUT_SECONDS=1
        RUNAI_SERVE_REQUEST_TIMEOUT_SECONDS=1
        RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS=1
        RUNAI_SERVE_POLL_SECONDS=1
        for assignment in "$@"; do
            export "${assignment?}"
        done
        # Simulates a write failure in the debug capture (a full disk, a
        # read-only serve-logs/) without actually needing a read-only
        # filesystem. `set -e` matters here: this script itself only runs
        # under `-u`/`pipefail`, but phases.sh invokes this phase under
        # `set -euo pipefail`, which is exactly the setting the `|| true`
        # on runai_serve_debug's tee line guards against. Without turning
        # it on here too, this case would pass whether or not that guard
        # is there, since nothing else downstream of the bare tee statement
        # looks at its exit status.
        if [[ -n "${FAKE_SERVE_LOGS_READONLY:-}" ]]; then
            tee() { return 1; }
            set -e
        fi
        export AICR_RUNAI_PROJECT_NAMESPACE=runai-team-a
        phase_runai_serve
    ) > "${WORK}/serve.out" 2>&1
}
creates() { grep -c '^created ' "${WORK}/kubectl.calls"; }
deletes() { grep -c '^delete ' "${WORK}/kubectl.calls"; }
deleted() { grep '^delete ' "${WORK}/kubectl.calls" | awk '{print $2}' | tr '\n' ' '; }

run_serve; rc=$?
check "the phase passes when every check holds" "0" "${rc}"
check "a passing phase creates its three objects" "3" "$(creates)"
check "a passing phase deletes its three objects, the client first" \
    "pod services.serving.knative.dev leaderworkersets.leaderworkerset.x-k8s.io " "$(deleted)"
check "no object is applied: apply would adopt one that already exists" \
    "0" "$(grep -c '^apply' "${WORK}/kubectl.calls")"
# A foreground delete returns once the pods the object owns are gone. Without
# it the leftover-pod check that follows would race the garbage collector.
check "every delete cascades in the foreground" \
    "0" "$(grep '^delete ' "${WORK}/kubectl.calls" | grep -c -v -- '--cascade=foreground')"
# The state of a passing run is kept too: it is the record of what Run:ai
# built, and the only one once the cleanup has run.
check "a passing phase leaves its captured state in serve-logs" \
    "yes" "$(if grep -q -- '--- podgroups ---' "${WORK}/serve-logs/runai-serve.log" 2>/dev/null; then echo yes; else echo no; fi)"

# The cleanup's exit status is the phase's, even when every check passed.
run_serve FAKE_DELETE_RC=1; rc=$?
check "a delete that fails makes a passing phase fail" "1" "${rc}"
# One at a time: failing them all at once would pass with two of the three
# statuses dropped.
for resource in pod services.serving.knative.dev leaderworkersets.leaderworkerset.x-k8s.io; do
    run_serve FAKE_DELETE_FAILS="${resource}"; rc=$?
    check "a failed delete of the ${resource} alone makes a passing phase fail" "1" "${rc}"
    check "the other two deletes are still issued when the ${resource} delete fails" "3" "$(deletes)"
done

# Ownership. The Project namespace is not the phase's own, and the three names
# can be overridden, so a run must never delete an object it did not create.
run_serve FAKE_REPORT="${WORK}/no-lws.yaml"; rc=$?
check "an unavailable dependency fails the phase" "1" "${rc}"
check "a phase that failed before creating anything creates nothing" "0" "$(creates)"
check "a phase that failed before creating anything deletes nothing" "0" "$(deletes)"

run_serve FAKE_EXISTING=LeaderWorkerSet; rc=$?
check "a LeaderWorkerSet that already exists under the name fails the phase" "1" "${rc}"
check "the LeaderWorkerSet that already existed is not deleted" "0" "$(deletes)"

run_serve FAKE_EXISTING=Service; rc=$?
check "a Knative Service that already exists under the name fails the phase" "1" "${rc}"
check "only the LeaderWorkerSet the run created is deleted, not the Service that already existed" \
    "leaderworkersets.leaderworkerset.x-k8s.io " "$(deleted)"

# A client pod left Succeeded by an interrupted run would answer the request
# check with its old log. It must fail the run instead, and stay.
run_serve FAKE_EXISTING=Pod; rc=$?
check "a client pod that already exists under the name fails the phase" "1" "${rc}"
check "the client pod that already existed is not read as this run's result" \
    "0" "$(grep -c '^logs ' "${WORK}/kubectl.calls")"
check "the client pod that already existed is not deleted" \
    "services.serving.knative.dev leaderworkersets.leaderworkerset.x-k8s.io " "$(deleted)"

# The decisions of the run, one at a time.
run_serve FAKE_URL=http://aicr-uat-ksvc.runai-team-a.example.com; rc=$?
check "a Knative Service URL that is not cluster-local fails the phase" "1" "${rc}"
check "no request is sent to a URL that is not cluster-local" \
    "0" "$(grep -c '^created Pod' "${WORK}/kubectl.calls")"

run_serve FAKE_LOG='wget: server returned error\n'; rc=$?
check "a client pod that Succeeded without the ok body fails the phase" "1" "${rc}"

run_serve FAKE_PHASE=Failed; rc=$?
check "a client pod that Failed fails the phase although its log ends in ok" "1" "${rc}"

# What the phase is there to prove: Run:ai scheduled the pods, as one gang.
# Each case breaks one thing Run:ai would have done and leaves the rest right,
# so a phase that stopped checking it would pass.
said() { if grep -q -F -- "$1" "${WORK}/serve.out"; then echo yes; else echo no; fi; }

run_serve FAKE_AVAILABLE=False; rc=$?
check "a LeaderWorkerSet that never becomes Available fails the phase" "1" "${rc}"
check "the failure names the LeaderWorkerSet's condition" \
    "yes" "$(said 'did not become Available within 1s')"
check "no Knative Service is created once the LeaderWorkerSet has failed" \
    "0" "$(grep -c '^created Service' "${WORK}/kubectl.calls")"

run_serve FAKE_READY=False; rc=$?
check "a Knative Service that never becomes Ready fails the phase" "1" "${rc}"
check "the failure names the Knative Service's condition" \
    "yes" "$(said 'did not become Ready within 1s')"
check "no request is sent to a Knative Service that is not Ready" \
    "0" "$(grep -c '^created Pod' "${WORK}/kubectl.calls")"

{ pod lws-0 runai-scheduler node-a pg-1; pod lws-0-1 default-scheduler node-a pg-1; pod lws-0-2 runai-scheduler node-b pg-1; } \
    | pods "${WORK}/gang-other-scheduler.json"
run_serve FAKE_GANG="${WORK}/gang-other-scheduler.json"; rc=$?
check "a LeaderWorkerSet pod on another scheduler fails the phase" "1" "${rc}"
check "the failure names the pod and its scheduler" \
    "yes" "$(said 'pod lws-0-1 names scheduler default-scheduler, want runai-scheduler')"

{ pod lws-0 runai-scheduler node-a pg-1; pod lws-0-1 runai-scheduler node-a pg-1; pod lws-0-2 runai-scheduler node-b pg-1; pod lws-0-3 runai-scheduler node-b pg-1; } \
    | pods "${WORK}/gang-four.json"
run_serve FAKE_GANG="${WORK}/gang-four.json"; rc=$?
check "a LeaderWorkerSet with more pods than its size fails the phase" "1" "${rc}"
check "the failure gives the pod count" "yes" "$(said 'found 4 pod(s), want 3')"

run_serve FAKE_GANG="${WORK}/no-such-file.json"; rc=$?
check "a LeaderWorkerSet pod list that cannot be read fails the phase" "1" "${rc}"
check "the failure says the pods could not be listed" \
    "yes" "$(said 'could not list the LeaderWorkerSet pods in runai-team-a')"

# Read with exit status 0 and no content: not the same as a failed read.
: > "${WORK}/empty.json"
run_serve FAKE_GANG="${WORK}/empty.json"; rc=$?
check "an empty LeaderWorkerSet pod list fails the phase" "1" "${rc}"
check "the failure says the list could not be read" \
    "yes" "$(said 'the pod list could not be read')"

{ pod ksvc-1 default-scheduler node-a pg-ksvc; } | pods "${WORK}/ksvc-other-scheduler.json"
run_serve FAKE_KSVC_PODS="${WORK}/ksvc-other-scheduler.json"; rc=$?
check "a Knative revision pod on another scheduler fails the phase" "1" "${rc}"
check "the failure names the revision pod and its scheduler" \
    "yes" "$(said 'pod ksvc-1 names scheduler default-scheduler, want runai-scheduler')"

# A PodGroup owned by a Pod is what KAI builds for a pod it groups alone: the
# pods were scheduled one by one, not as the workload's gang.
mkdir -p "${WORK}/lws-pod-owned" "${WORK}/ksvc-pod-owned"
podgroup "${WORK}/lws-pod-owned/podgroup-pg-1.json" team-a 3 Pod
cp "${WORK}/podgroup-pg-ksvc.json" "${WORK}/lws-pod-owned/"
podgroup "${WORK}/ksvc-pod-owned/podgroup-pg-ksvc.json" team-a 1 Pod
cp "${WORK}/podgroup-pg-1.json" "${WORK}/ksvc-pod-owned/"

run_serve FAKE_PODGROUPS="${WORK}/lws-pod-owned"; rc=$?
check "a LeaderWorkerSet PodGroup owned by a Pod fails the phase" "1" "${rc}"
check "the failure names the LeaderWorkerSet PodGroup's owner" \
    "yes" "$(said 'PodGroup pg-1 is owned by Pod, want LeaderWorkerSet')"

run_serve FAKE_PODGROUPS="${WORK}/ksvc-pod-owned"; rc=$?
check "a Knative revision PodGroup owned by a Pod fails the phase" "1" "${rc}"
check "the failure names the revision PodGroup's owner" \
    "yes" "$(said 'PodGroup pg-1 is owned by Pod, want Revision')"

run_serve FAKE_PODGROUPS="${WORK}/no-such-dir"; rc=$?
check "a PodGroup that cannot be read fails the phase" "1" "${rc}"
check "the failure names the missing PodGroup" \
    "yes" "$(said 'PodGroup pg-1 named by the LeaderWorkerSet pods does not exist')"

run_serve FAKE_REPLICAS=1; rc=$?
check "a revision that never scales to zero fails the phase" "1" "${rc}"
check "a failed phase leaves its debug dump in serve-logs" \
    "yes" "$(if grep -q -- '--- podgroups ---' "${WORK}/serve-logs/runai-serve.log" 2>/dev/null; then echo yes; else echo no; fi)"
check "a phase that failed at its last check still deletes its three objects" "3" "$(deletes)"

# 0 replicas is what the Deployment asks for, not what is running: a pod of the
# revision that is still there, running or terminating, is not scale to zero.
run_serve FAKE_REVISION_PODS="${WORK}/ksvc-pods.json"; rc=$?
check "a revision pod that remains at 0 desired replicas fails the phase" "1" "${rc}"
check "the failure names the pod that remains" \
    "1" "$(grep -c 'its pods were not gone within 1s (ksvc-1)' "${WORK}/serve.out")"

run_serve FAKE_REVISION_PODS="${WORK}/no-such-file.json"; rc=$?
check "a revision pod list that cannot be read fails the phase" "1" "${rc}"
check "the failure says the list could not be read" \
    "1" "$(grep -c 'its pods were not gone within 1s (could not list the pods)' "${WORK}/serve.out")"

# A read that succeeds with no content is not "no pod left": kubectl prints a
# list even when it is empty.
run_serve FAKE_REVISION_PODS="${WORK}/empty.json"; rc=$?
check "an empty answer for the revision's pods fails the phase" "1" "${rc}"
check "the failure treats the empty answer as unread" \
    "1" "$(grep -c 'its pods were not gone within 1s (could not list the pods)' "${WORK}/serve.out")"

# Every kubectl call runs under a bound, and inside a polling loop the bound is
# what is left of the loop's budget: a stalled call cannot outlive it.
run_serve
check "every kubectl call of the phase runs under timeout" \
    "$(grep -c -v '^created ' "${WORK}/kubectl.calls")" "$(wc -l < "${WORK}/timeout.calls" | tr -d ' ')"
(
    : > "${WORK}/timeout.calls"
    kubectl() { echo "False"; }
    RUNAI_SERVE_POLL_SECONDS=1
    runai_serve_wait_condition pods x ns Ready 2 >/dev/null
    echo "$?" > "${WORK}/wait.rc"
)
check "a condition that never turns True times the wait out" "1" "$(cat "${WORK}/wait.rc")"
check "no read in the wait loop is given more than the loop's budget" \
    "0" "$(awk '$1 > 2 || $1 < 1' "${WORK}/timeout.calls" | wc -l | tr -d ' ')"

# The other three loops, each held open for a 3 s budget by a check that never
# passes. The 60 s default of a single call would show up as a bound above 3.
# How many times a loop goes round in its budget is not asserted: on a loaded
# machine one pass can use all of it.
# bounds <text in the kubectl arguments>: the bounds given to those reads.
bounds() { grep -F -- "$1" "${WORK}/timeout.calls" | awk '{print $1}'; }
# outside <budget>: how many of the bounds on stdin are not within 1..budget.
outside() { awk -v max="$1" '$1 > max || $1 < 1' | wc -l | tr -d ' '; }
# some: "yes" when stdin holds at least one bound, so the read was made.
some() { if (( $(wc -l) > 0 )); then echo yes; else echo no; fi; }

run_serve FAKE_REPORT="${WORK}/no-lws.yaml" RUNAI_SERVE_DEPENDENCY_TIMEOUT_SECONDS=3
# The last read of the report is the debug dump of the failed phase, which is
# outside the loop and takes the default of a single call.
check "the dependency report is read inside the loop" \
    "yes" "$(bounds 'get configmap runai-public' | sed '$d' | some)"
check "no read of the dependency report is given more than the loop's budget" \
    "0" "$(bounds 'get configmap runai-public' | sed '$d' | outside 3)"
check "the debug dump reads the report under the default of a single call" \
    "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" "$(bounds 'get configmap runai-public' | tail -n 1)"

run_serve FAKE_PHASE=Pending RUNAI_SERVE_REQUEST_TIMEOUT_SECONDS=3
check "the client pod phase is read inside the loop" \
    "yes" "$(bounds 'jsonpath={.status.phase}' | some)"
check "no read of the client pod phase is given more than the loop's budget" \
    "0" "$(bounds 'jsonpath={.status.phase}' | outside 3)"

run_serve FAKE_REVISION_PODS="${WORK}/ksvc-pods.json" RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS=3
check "the revision's replica count is read inside the loop" \
    "yes" "$(bounds 'get deployments' | some)"
check "no read of the replica count is given more than the loop's budget" \
    "0" "$(bounds 'get deployments' | outside 3)"
# The first read of the revision's pods is the scheduling check, before the
# loop. In the loop the list is read after the replica count in the same pass,
# so its bound can be what is left at the very end of the budget: zero,
# clamped to one.
check "no read of the revision's pods is given more than the loop's budget" \
    "0" "$(bounds 'get pods -n runai-team-a -l serving.knative.dev/service=' | sed '1d' | outside 3)"

# `timeout 0` would mean no timeout at all, so a spent budget is clamped to 1.
(
    : > "${WORK}/timeout.calls"
    kubectl() { :; }
    runai_serve_kubectl 0 get pods
    runai_serve_kubectl -4 get pods
)
check "a spent budget still bounds the call, at one second" \
    "1 1 " "$(awk '{print $1}' "${WORK}/timeout.calls" | tr '\n' ' ')"

# --- runai_serve_nap --------------------------------------------------------
# sleep is stubbed to record what it was asked for.
(
    : > "${WORK}/sleep.calls"
    sleep() { echo "$1" >> "${WORK}/sleep.calls"; }
    RUNAI_SERVE_POLL_SECONDS=10
    runai_serve_nap $(( SECONDS + 100 ))
    runai_serve_nap $(( SECONDS + 3 ))
    runai_serve_nap $(( SECONDS ))
    runai_serve_nap $(( SECONDS - 5 ))
)
check "a nap far from the deadline lasts one poll interval" \
    "10" "$(sed -n 1p "${WORK}/sleep.calls")"
check "a nap near the deadline is cut to what is left of it" \
    "0" "$(sed -n 2p "${WORK}/sleep.calls" | awk '$1 > 3 || $1 < 1' | wc -l | tr -d ' ')"
check "no nap is taken at or past the deadline" \
    "2" "$(wc -l < "${WORK}/sleep.calls" | tr -d ' ')"

# --- runai_serve_cleanup ----------------------------------------------------
# kubectl is stubbed again: deletes succeed, and the pod list is a fixture.

# cleanup_rc <pods-json-file>
cleanup_rc() {
    (
        kubectl() { if [[ "$1" == "get" ]]; then cat "${CLEANUP_PODS}"; fi; }
        CLEANUP_PODS="$1"
        RUNAI_SERVE_CREATED=" lws ksvc client"
        runai_serve_cleanup runai-team-a >/dev/null 2>&1
        echo "$?"
    )
}

check "a cleanup that leaves no pod behind succeeds" "0" "$(cleanup_rc "${WORK}/none.json")"
# Knative deletes a revision's pods in the background, so one still
# Terminating after the Service is gone is expected.
{ pod ksvc-old runai-scheduler node-a pg-1 deleting; } | pods "${WORK}/only-terminating.json"
check "a pod already being deleted does not fail the cleanup" "0" "$(cleanup_rc "${WORK}/only-terminating.json")"
check "a pod that is not being deleted fails the cleanup" "1" "$(cleanup_rc "${WORK}/gang.json")"
: > "${WORK}/unreadable.json"
check "an unreadable pod list fails the cleanup" "1" "$(cleanup_rc "${WORK}/unreadable.json")"

# --- runai_serve_create: lost create response -------------------------------
# kubectl create can report failure while the API server kept the object: the
# response was lost, not the write. runai_serve_create must tell that case
# apart from a name collision with someone else's object by reading back the
# run's own token, and must still return failure either way (the caller does
# not learn from this call alone whether the rest of the phase can proceed;
# phase_runai_serve's own cleanup is what acts on the recording).

create_rc_and_record() { # <kubectl stub body>
    local stub="$1"
    (
        eval "kubectl() { $stub
        }"
        RUNAI_SERVE_CREATED=""
        RUNAI_SERVE_RUN_ID=mytoken
        runai_serve_create lws "LeaderWorkerSet x" leaderworkersets.leaderworkerset.x-k8s.io aicr-uat-lws ns \
            < /dev/null >/dev/null 2>&1
        echo "$? ${RUNAI_SERVE_CREATED}"
    )
}

out="$(create_rc_and_record '
    if [[ "$1" == "create" ]]; then return 1; fi
    if [[ "$1" == "get" ]]; then echo mytoken; fi
')"
check "a lost create response, recognized by this run's token, is still recorded for cleanup" \
    "1  lws" "${out}"

out="$(create_rc_and_record '
    if [[ "$1" == "create" ]]; then return 1; fi
    if [[ "$1" == "get" ]]; then echo someone-elses-token; fi
')"
check "a pre-existing object under the same name, carrying no match for the token, is not recorded" \
    "1 " "${out}"

out="$(create_rc_and_record '
    if [[ "$1" == "create" ]]; then return 1; fi
    if [[ "$1" == "get" ]]; then return 1; fi
')"
check "a create failure with no object to read back is not recorded" \
    "1 " "${out}"

# End to end: a create whose kubectl call fails, but whose object exists under
# this run's token, is deleted by the phase's cleanup.
run_serve FAKE_CREATE_LOST=LeaderWorkerSet; rc=$?
check "a lost create response still leaves the phase failing" "1" "${rc}"
check "the object behind a lost create response is still deleted by cleanup" \
    "leaderworkersets.leaderworkerset.x-k8s.io " "$(deleted)"

# --- phase_runai_serve: SIGTERM leaves nothing behind ------------------------
# An interrupted run (a cancelled workflow, a job timeout) must still clean up
# whatever it had created, rather than exiting straight through the trap-free
# gap that used to exist between a create and the cleanup at the end of the
# phase. The LeaderWorkerSet's Available-condition read sleeps briefly (it
# runs right after the create, before anything else is created), which gives
# the test a window to deliver SIGTERM while exactly that one object exists.
# Bounded throughout: a `sleep` inside the stub, not a fifo or other
# construct that could block indefinitely if the timing assumption is wrong.
(
    cd "${WORK}" || exit 2
    : > "${WORK}/kubectl.calls"
    kubectl() {
        if [[ "$*" == *'"Available"'* ]] && [[ ! -e "${WORK}/stalled-once" ]]; then
            : > "${WORK}/stalled-once"
            sleep 2
        fi
        fake_kubectl "$@"
    }
    RUNAI_SERVE_DEPENDENCY_TIMEOUT_SECONDS=1
    RUNAI_SERVE_READY_TIMEOUT_SECONDS=1
    RUNAI_SERVE_REQUEST_TIMEOUT_SECONDS=1
    RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS=1
    RUNAI_SERVE_POLL_SECONDS=1
    export AICR_RUNAI_PROJECT_NAMESPACE=runai-team-a
    phase_runai_serve
) > "${WORK}/sigterm.out" 2>&1 &
sigterm_pid=$!
for _ in $(seq 1 50); do
    [[ -f "${WORK}/stalled-once" ]] && break
    sleep 0.1
done
kill -TERM "${sigterm_pid}" 2>/dev/null
sigterm_rc=""
for _ in $(seq 1 100); do
    if ! kill -0 "${sigterm_pid}" 2>/dev/null; then
        wait "${sigterm_pid}"
        sigterm_rc=$?
        break
    fi
    sleep 0.1
done
if [[ -z "${sigterm_rc}" ]]; then
    kill -9 "${sigterm_pid}" 2>/dev/null
    fail "the phase did not exit within bounded time after SIGTERM"
else
    # 143 = 128 + SIGTERM(15): the phase re-raises the signal once its
    # cleanup is done, rather than exiting 1 as an ordinary failure would.
    check "a SIGTERM during the run dies by the signal, after cleaning up" "143" "${sigterm_rc}"
    # Only the LeaderWorkerSet had been created before the signal; the trap's
    # cleanup must delete exactly that, and nothing it never created.
    check "the objects created before SIGTERM are deleted, and only those" \
        "leaderworkersets.leaderworkerset.x-k8s.io " \
        "$(grep '^delete ' "${WORK}/kubectl.calls" | awk '{print $2}' | tr '\n' ' ')"
fi
rm -f "${WORK}/stalled-once"

# --- runai_serve_debug: a failing capture must not skip cleanup -------------
# Under `set -euo pipefail`, `... | tee file` previously propagated a tee
# failure (e.g. a read-only serve-logs/) as the function's exit status, and
# `set -e` would abort phase_runai_serve right there, before its cleanup.
run_serve FAKE_SERVE_LOGS_READONLY=1; rc=$?
check "a phase still cleans up when capturing its debug state fails" "0" "${rc}"
check "all three objects are still deleted when the debug capture fails" "3" "$(deletes)"

if (( fails > 0 )); then
    echo "${fails} check(s) failed" >&2
    exit 1
fi
echo "all runai-serve checks passed"
