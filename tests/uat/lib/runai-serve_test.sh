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
# that decide pass or fail from cluster state, the manifests the phase applies,
# and the preconditions phase_runai_serve fails closed on.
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

# --- phase_runai_serve preconditions ---------------------------------------
# Driven in a subshell because the phase exits. kubectl is a function stub, so
# reaching the cluster would be a test bug: it records every call.

# run_phase <namespace value, or "" for unset> <kubectl stub body>
run_phase() {
    (
        : > "${WORK}/kubectl.calls"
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

# --- runai_serve_cleanup ----------------------------------------------------
# kubectl is stubbed again: deletes succeed, and the pod list is a fixture.

# cleanup_rc <pods-json-file>
cleanup_rc() {
    (
        kubectl() { if [[ "$1" == "get" ]]; then cat "${CLEANUP_PODS}"; fi; }
        CLEANUP_PODS="$1"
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

if (( fails > 0 )); then
    echo "${fails} check(s) failed" >&2
    exit 1
fi
echo "all runai-serve checks passed"
