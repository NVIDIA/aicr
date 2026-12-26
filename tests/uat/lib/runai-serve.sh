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
#
# shellcheck shell=bash
#
# The Run:ai inference CUJ (phase_runai_serve), the platform=runai counterpart
# of phase_serve. A platform=runai inference recipe installs no Dynamo, and
# Run:ai refuses hand-made Queues, so phase_serve cannot run there. This phase
# proves instead what those recipes exist for: Run:ai reports LeaderWorkerSet
# and Knative Serving usable, and a LeaderWorkerSet and a Knative Service in a
# Run:ai Project namespace are scheduled by runai-scheduler. Both workloads
# run a small image and load no model. It is also ADR-024 Gate 6 for lws.
#
# Needs a cluster registered with a Run:ai control plane and a Project with
# CPU and memory quota, named by AICR_RUNAI_PROJECT_NAMESPACE, the input the
# gang-scheduling conformance check already takes on these recipes.
#
# Source guard: constants and functions only, no side effects at source time
# (same contract as kwok/scripts/lib/sync-budget.sh).

# Knobs (overridable for local reproduction).
RUNAI_SERVE_OPERATOR_NAMESPACE="${RUNAI_SERVE_OPERATOR_NAMESPACE:-runai}"
RUNAI_SERVE_SCHEDULER="${RUNAI_SERVE_SCHEDULER:-runai-scheduler}"
RUNAI_SERVE_LWS_NAME="${RUNAI_SERVE_LWS_NAME:-aicr-uat-lws}"
# Leader plus workers. Three, so the pod group has more than one worker.
RUNAI_SERVE_LWS_SIZE="${RUNAI_SERVE_LWS_SIZE:-3}"
RUNAI_SERVE_KSVC_NAME="${RUNAI_SERVE_KSVC_NAME:-aicr-uat-ksvc}"
RUNAI_SERVE_CLIENT_NAME="${RUNAI_SERVE_CLIENT_NAME:-aicr-uat-ksvc-client}"
# One image for every pod: it sleeps in the LeaderWorkerSet, serves a static
# page in the Knative Service, and fetches that page in the client pod. Pinned
# by digest, which also spares the Knative controller its tag lookup against
# the registry.
RUNAI_SERVE_IMAGE="${RUNAI_SERVE_IMAGE:-docker.io/library/busybox:1.38.0@sha256:fd7dc98638c8e305f4dc34e979f1c0fdfdcaeb0fbf8fcff77ae834b6da3d7e6e}"
# The Run:ai operator rewrites its dependency report on its own reconcile, so
# a report read right after install may predate lws or Knative.
RUNAI_SERVE_DEPENDENCY_TIMEOUT_SECONDS="${RUNAI_SERVE_DEPENDENCY_TIMEOUT_SECONDS:-300}"
RUNAI_SERVE_READY_TIMEOUT_SECONDS="${RUNAI_SERVE_READY_TIMEOUT_SECONDS:-600}"
RUNAI_SERVE_REQUEST_TIMEOUT_SECONDS="${RUNAI_SERVE_REQUEST_TIMEOUT_SECONDS:-180}"
# Knative's defaults scale an idle revision to zero about 90 seconds after
# its last request (60s stable window, 30s grace).
RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS="${RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS:-300}"
RUNAI_SERVE_POLL_SECONDS="${RUNAI_SERVE_POLL_SECONDS:-10}"
# Bound on one kubectl call outside a polling loop. Inside a loop the bound is
# what is left of the loop's own budget.
RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS="${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS:-60}"
# How long a delete may wait for the object and the pods it owns to go.
RUNAI_SERVE_DELETE_TIMEOUT_SECONDS="${RUNAI_SERVE_DELETE_TIMEOUT_SECONDS:-180}"

# Every object the phase creates carries this label, so the debug dump and the
# cleanup select them and nothing else in the Project namespace.
RUNAI_SERVE_LABEL_KEY="aicr.run/uat-phase"
RUNAI_SERVE_LABEL_VALUE="runai-serve"

# Every object also carries this label, set fresh by phase_runai_serve before
# each run. It tells this run's objects apart from a pre-existing object of
# the same name: that one never carries today's token. runai_serve_create
# reads it back to recover from a lost create response (see there).
RUNAI_SERVE_RUN_LABEL_KEY="aicr.run/uat-run"
RUNAI_SERVE_RUN_ID=""

# What this run created, one entry per object: "lws", "ksvc", "client". An
# object is recorded once its create is known to have succeeded, or found to
# exist under this run's token after a create whose response was lost, and
# the cleanup deletes only what is recorded. The Project namespace is not the
# phase's own, so an object that was already there under one of the three
# names is someone else's and must survive the run.
RUNAI_SERVE_CREATED=""

# runai_serve_kubectl <seconds> <kubectl arguments...>
#
# Runs kubectl under a wall-clock bound, so a call that stalls (an API server
# that stops answering, a credential plugin that hangs) cannot outlive the
# budget of the step it belongs to and hold up the cleanup. Clamped to one
# second: `timeout 0` means no timeout.
runai_serve_kubectl() {
    local seconds="$1"
    shift
    (( seconds < 1 )) && seconds=1
    timeout "${seconds}" kubectl "$@"
}

# runai_serve_nap <deadline>
#
# Sleeps one poll interval, or what is left until the deadline if that is less.
runai_serve_nap() {
    local nap=$(( $1 - SECONDS ))
    (( nap > RUNAI_SERVE_POLL_SECONDS )) && nap="${RUNAI_SERVE_POLL_SECONDS}"
    (( nap > 0 )) && sleep "${nap}"
    return 0
}

# runai_serve_create <what> <kind for messages> <resource> <name> <namespace>
#
# Creates the manifest on stdin and records it for the cleanup. Call it with a
# redirect, never at the end of a pipe: a pipe would run it in a subshell and
# lose the record. `create`, not
# `apply`: an object that already exists under the name is a failure, never
# something to adopt. That keeps a workload the run does not own untouched,
# and it keeps a client pod left Succeeded by an interrupted run from passing
# the request check for this one.
#
# `kubectl create` can report failure even though the API server stored the
# object: a timeout or a dropped connection loses the response, not the
# write. Recording nothing then would leave that object behind, unreachable
# by name to any later run (create, not apply, refuses it) and invisible to
# this run's cleanup. So on a reported failure, this does one bounded read of
# the object by name and checks its run-token label: a match means the write
# landed and the object is this run's, so it is recorded for cleanup even
# though the call still reports failure to its caller; a pre-existing object
# under the same name carries no token, or an older one, and is left alone.
runai_serve_create() {
    local what="$1" kind="$2" resource="$3" name="$4" namespace="$5" token
    if runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" create -f -; then
        RUNAI_SERVE_CREATED="${RUNAI_SERVE_CREATED} ${what}"
        return 0
    fi
    if token="$(runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get "${resource}" "${name}" -n "${namespace}" \
        -o go-template="{{ index .metadata.labels \"${RUNAI_SERVE_RUN_LABEL_KEY}\" }}" 2>/dev/null)" \
        && [[ -n "${RUNAI_SERVE_RUN_ID}" ]] && [[ "${token}" == "${RUNAI_SERVE_RUN_ID}" ]]; then
        echo "::warning::create of the ${kind} reported failure, but it exists in the namespace carrying this run's token; recording it for cleanup" >&2
        RUNAI_SERVE_CREATED="${RUNAI_SERVE_CREATED} ${what}"
    else
        echo "::error::could not create the ${kind}; if one with that name already exists in the namespace, this run does not own it and will not delete it" >&2
    fi
    return 1
}

# runai_serve_created <what>
runai_serve_created() {
    [[ " ${RUNAI_SERVE_CREATED} " == *" $1 "* ]]
}

# runai_serve_dependency_gaps <report-file>
#
# Reads Run:ai's dependency report (the runai-public key of the runai-public
# ConfigMap) and prints one line per inference dependency Run:ai does not
# report available, with Run:ai's reason. Prints nothing when LeaderWorkerSet,
# Knative Serving, its HPA autoscaler and Kourier are all available.
#
# Knative's own `available` covers the Serving controller and the two required
# feature flags only; the HPA autoscaler and Kourier are reported beside it,
# so each is read by name. A missing entry counts as unavailable.
runai_serve_dependency_gaps() {
    local report="$1" entry name available reason
    while IFS='=' read -r name entry; do
        available="$(yq -r "${entry}.available // false" "${report}" 2>/dev/null)" || available="false"
        if [[ "${available}" == "true" ]]; then
            continue
        fi
        reason="$(yq -r "${entry}.reason // \"\"" "${report}" 2>/dev/null)" || reason=""
        printf '%s: %s\n' "${name}" "${reason:-not reported available}"
    done <<'EOF'
lws=.dependencies.optional.lws
knative=.dependencies.optional.knative
knative hpa=.dependencies.optional.knative.components.hpa
knative kourier=.dependencies.optional.knative.components.kourier
EOF
}

# runai_serve_pod_gaps <pods-json-file> <want-count>
#
# Prints one line per way the pods in a `kubectl get pods -o json` document
# fall short of "scheduled together by Run:ai": the count, a pod that names
# another scheduler, a pod no scheduler has bound, a pod KAI's pod-grouper has
# not assigned to a PodGroup, or pods spread over more than one PodGroup.
# Pods being deleted are ignored. Prints nothing when all of it holds. A file
# that is not one pod list is itself a gap: an empty read must not pass.
runai_serve_pod_gaps() {
    local pods="$1" want="$2"
    jq -rs --arg scheduler "${RUNAI_SERVE_SCHEDULER}" --argjson want "${want}" '
      if length != 1 or (.[0] | type != "object" or (has("items") | not))
      then "the pod list could not be read"
      else
        [.[0].items[]? | select(.metadata.deletionTimestamp == null)] as $pods
        | ( if ($pods | length) != $want
            then ["found \($pods | length) pod(s), want \($want)"] else [] end )
        + [ $pods[] | select(.spec.schedulerName != $scheduler)
            | "pod \(.metadata.name) names scheduler \(.spec.schedulerName // "<none>"), want \($scheduler)" ]
        + [ $pods[] | select((.spec.nodeName // "") == "")
            | "pod \(.metadata.name) is not bound to a node" ]
        + [ $pods[] | select((.metadata.annotations["pod-group-name"] // "") == "")
            | "pod \(.metadata.name) has no pod-group-name annotation" ]
        + ( [ $pods[] | .metadata.annotations["pod-group-name"] // empty ] | unique
            | if length > 1 then ["pods are spread over \(length) PodGroups: \(join(", "))"] else [] end )
        | .[]
      end' "${pods}"
}

# runai_serve_pod_group <pods-json-file>
#
# Prints the PodGroup the pods belong to: the first pod-group-name annotation.
# runai_serve_pod_gaps has already established there is exactly one.
runai_serve_pod_group() {
    jq -r '[.items[]? | select(.metadata.deletionTimestamp == null)
            | .metadata.annotations["pod-group-name"] // empty] | first // ""' "$1"
}

# runai_serve_podgroup_gaps <podgroup-json-file> <queue> <min-member> <owner-kind>
#
# Prints one line per way a PodGroup differs from what KAI's pod-grouper builds
# for the workload: the Project's queue, the gang size, and the owner. The
# owner tells a gang-scheduled Knative revision (owned by the Revision) from
# per-pod groups (owned by a Pod). Prints nothing when all three match. A file
# that is not one PodGroup is itself a gap.
runai_serve_podgroup_gaps() {
    local podgroup="$1" queue="$2" min_member="$3" owner_kind="$4"
    jq -rs --arg queue "${queue}" --argjson min "${min_member}" --arg owner "${owner_kind}" '
      if length != 1 or (.[0] | type != "object" or (has("spec") | not))
      then "the PodGroup could not be read"
      else
        .[0]
        | ( if .spec.queue != $queue
            then ["PodGroup \(.metadata.name) is in queue \(.spec.queue // "<none>"), want \($queue)"] else [] end )
        + ( if .spec.minMember != $min
            then ["PodGroup \(.metadata.name) has minMember \(.spec.minMember // "<none>"), want \($min)"] else [] end )
        + ( if ([.metadata.ownerReferences[]?.kind] | index($owner)) == null
            then ["PodGroup \(.metadata.name) is owned by \([.metadata.ownerReferences[]?.kind] | join(", ")), want \($owner)"] else [] end )
        | .[]
      end' "${podgroup}"
}

# runai_serve_tolerations
#
# Prints the tolerations every pod of the phase carries, as a YAML flow
# sequence: the taints the UAT clusters put on their node pools. The pods
# request no GPU and select no node, so they may land on any pool.
runai_serve_tolerations() {
    printf '%s' '[{key: dedicated, operator: Equal, value: worker-workload, effect: NoSchedule}, {key: dedicated, operator: Equal, value: worker-workload, effect: NoExecute}, {key: dedicated, operator: Equal, value: gpu-workload, effect: NoSchedule}, {key: dedicated, operator: Equal, value: system-workload, effect: NoSchedule}, {key: dedicated, operator: Equal, value: system-workload, effect: NoExecute}, {key: nvidia.com/gpu, operator: Exists, effect: NoSchedule}]'
}

# runai_serve_render_lws <namespace>
#
# Prints the LeaderWorkerSet and touches no cluster, so the scheduling contract
# is assertable off-cluster (runai-serve_test.sh). The worker template is also
# the leader's: with no leaderTemplate, LWS builds the leader from it. It names
# runai-scheduler the way the Run:ai control plane does in the LeaderWorkerSet
# it composes for a distributed inference workload.
runai_serve_render_lws() {
    local namespace="$1"
    cat <<EOF
apiVersion: leaderworkerset.x-k8s.io/v1
kind: LeaderWorkerSet
metadata:
  name: ${RUNAI_SERVE_LWS_NAME}
  namespace: ${namespace}
  labels:
    ${RUNAI_SERVE_LABEL_KEY}: ${RUNAI_SERVE_LABEL_VALUE}
    ${RUNAI_SERVE_RUN_LABEL_KEY}: ${RUNAI_SERVE_RUN_ID}
spec:
  replicas: 1
  leaderWorkerTemplate:
    size: ${RUNAI_SERVE_LWS_SIZE}
    workerTemplate:
      metadata:
        labels:
          ${RUNAI_SERVE_LABEL_KEY}: ${RUNAI_SERVE_LABEL_VALUE}
      spec:
        schedulerName: ${RUNAI_SERVE_SCHEDULER}
        terminationGracePeriodSeconds: 1
        tolerations: $(runai_serve_tolerations)
        containers:
          - name: main
            image: ${RUNAI_SERVE_IMAGE}
            command: ["sleep", "86400"]
            resources:
              requests: {cpu: 50m, memory: 32Mi}
              limits: {cpu: 100m, memory: 64Mi}
EOF
}

# runai_serve_render_ksvc <namespace>
#
# Prints the Knative Service and touches no cluster. schedulerName and
# tolerations are pod spec fields Knative rejects unless config-features
# enables them, which the knative-serving component does. No min-scale, so the
# revision may scale to zero. The shell traps TERM because httpd as PID 1
# would ignore it, and a pod scaled away would then sit Terminating for the
# revision's five-minute grace period while still holding Project quota.
runai_serve_render_ksvc() {
    local namespace="$1"
    cat <<EOF
apiVersion: serving.knative.dev/v1
kind: Service
metadata:
  name: ${RUNAI_SERVE_KSVC_NAME}
  namespace: ${namespace}
  labels:
    ${RUNAI_SERVE_LABEL_KEY}: ${RUNAI_SERVE_LABEL_VALUE}
    ${RUNAI_SERVE_RUN_LABEL_KEY}: ${RUNAI_SERVE_RUN_ID}
spec:
  template:
    metadata:
      labels:
        ${RUNAI_SERVE_LABEL_KEY}: ${RUNAI_SERVE_LABEL_VALUE}
    spec:
      schedulerName: ${RUNAI_SERVE_SCHEDULER}
      tolerations: $(runai_serve_tolerations)
      containers:
        - name: main
          image: ${RUNAI_SERVE_IMAGE}
          command:
            - sh
            - -c
            - trap 'exit 0' TERM; mkdir -p /tmp/www; echo ok > /tmp/www/index.html; httpd -f -p 8080 -h /tmp/www & wait
          ports:
            - containerPort: 8080
          resources:
            requests: {cpu: 50m, memory: 32Mi}
            limits: {cpu: 100m, memory: 64Mi}
EOF
}

# runai_serve_render_client <namespace> <url>
#
# Prints the pod that requests the Knative Service from inside the cluster,
# which is the only place a cluster-local URL resolves. It retries, because
# the first request to a revision at zero waits for a pod to start.
runai_serve_render_client() {
    local namespace="$1" url="$2"
    cat <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: ${RUNAI_SERVE_CLIENT_NAME}
  namespace: ${namespace}
  labels:
    ${RUNAI_SERVE_LABEL_KEY}: ${RUNAI_SERVE_LABEL_VALUE}
    ${RUNAI_SERVE_RUN_LABEL_KEY}: ${RUNAI_SERVE_RUN_ID}
spec:
  restartPolicy: Never
  schedulerName: ${RUNAI_SERVE_SCHEDULER}
  terminationGracePeriodSeconds: 1
  tolerations: $(runai_serve_tolerations)
  containers:
    - name: main
      image: ${RUNAI_SERVE_IMAGE}
      command:
        - sh
        - -c
        - i=0; until wget -q -O- -T 30 "${url}"; do i=\$((i+1)); [ "\$i" -ge 10 ] && exit 1; sleep 5; done
      resources:
        requests: {cpu: 50m, memory: 32Mi}
        limits: {cpu: 100m, memory: 64Mi}
EOF
}

# runai_serve_debug <namespace>
#
# Dumps the phase's objects and Run:ai's dependency report into serve-logs/
# and the step log. Best-effort; never fails the run, and every call is
# bounded so a stalled one cannot keep the cleanup from running. The Project namespace
# may hold other workloads, so the dump selects the phase's own objects; only
# PodGroups and events, which carry no workload spec, are listed whole.
runai_serve_debug() {
    local namespace="$1" selector="${RUNAI_SERVE_LABEL_KEY}=${RUNAI_SERVE_LABEL_VALUE}"
    mkdir -p serve-logs
    {
        echo "--- Run:ai dependency report (optional) ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get configmap runai-public -n "${RUNAI_SERVE_OPERATOR_NAMESPACE}" \
            -o jsonpath='{.data.runai-public}' 2>&1 | yq '.dependencies.optional' 2>&1 || true
        echo "--- leaderworkersets ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get leaderworkersets.leaderworkerset.x-k8s.io -n "${namespace}" -l "${selector}" -o yaml 2>&1 || true
        echo "--- knative service and revisions ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get services.serving.knative.dev,revisions.serving.knative.dev -n "${namespace}" \
            -l "serving.knative.dev/service=${RUNAI_SERVE_KSVC_NAME}" -o yaml 2>&1 || true
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get services.serving.knative.dev "${RUNAI_SERVE_KSVC_NAME}" -n "${namespace}" -o yaml 2>&1 || true
        echo "--- pods ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get pods -n "${namespace}" -l "${selector}" -o wide 2>&1 || true
        echo "--- describe pods ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" describe pods -n "${namespace}" -l "${selector}" 2>&1 || true
        echo "--- podgroups ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get podgroups.scheduling.run.ai -n "${namespace}" -o yaml 2>&1 || true
        echo "--- events ---"
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get events -n "${namespace}" --sort-by=.lastTimestamp 2>&1 || true
    # Best-effort, including the write itself: under `set -o pipefail` a tee
    # failure (a full disk, a read-only serve-logs/) would otherwise be this
    # function's exit status, and `set -e` would abort phase_runai_serve here,
    # before runai_serve_cleanup ever runs.
    } | tee serve-logs/runai-serve.log || true
}

# runai_serve_cleanup <namespace>
#
# Deletes what this run created (RUNAI_SERVE_CREATED) and nothing else: an
# object the run did not create is not deleted, whatever its name. The
# namespace belongs to the Run:ai Project and is left alone, so no namespace
# delete sweeps up afterwards. The deletes cascade in the foreground: each
# returns once the pods it owns are gone, not when the garbage collector gets
# to them. Returns non-zero if an object could not be deleted, or if a pod
# carrying the phase label remains that is not already being deleted, so a run
# cannot leave pods holding the Project's quota unnoticed. That last check
# only reads; pods an earlier, interrupted run left behind are reported, not
# removed.
runai_serve_cleanup() {
    local namespace="$1" rc=0 leftover
    local bound=$(( RUNAI_SERVE_DELETE_TIMEOUT_SECONDS + 30 ))
    if runai_serve_created client; then
        runai_serve_kubectl "${bound}" delete pod "${RUNAI_SERVE_CLIENT_NAME}" -n "${namespace}" \
            --ignore-not-found --cascade=foreground --wait=true \
            --timeout="${RUNAI_SERVE_DELETE_TIMEOUT_SECONDS}s" || rc=1
    fi
    if runai_serve_created ksvc; then
        runai_serve_kubectl "${bound}" delete services.serving.knative.dev "${RUNAI_SERVE_KSVC_NAME}" -n "${namespace}" \
            --ignore-not-found --cascade=foreground --wait=true \
            --timeout="${RUNAI_SERVE_DELETE_TIMEOUT_SECONDS}s" || rc=1
    fi
    if runai_serve_created lws; then
        runai_serve_kubectl "${bound}" delete leaderworkersets.leaderworkerset.x-k8s.io "${RUNAI_SERVE_LWS_NAME}" -n "${namespace}" \
            --ignore-not-found --cascade=foreground --wait=true \
            --timeout="${RUNAI_SERVE_DELETE_TIMEOUT_SECONDS}s" || rc=1
    fi
    if leftover="$(runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get pods -n "${namespace}" \
        -l "${RUNAI_SERVE_LABEL_KEY}=${RUNAI_SERVE_LABEL_VALUE}" -o json \
        | jq -rs 'if length != 1 or (.[0] | type != "object" or (has("items") | not))
                   then error("not a pod list")
                   else [.[0].items[]? | select(.metadata.deletionTimestamp == null) | .metadata.name] | join(" ") end')"; then
        if [[ -n "${leftover}" ]]; then
            echo "::error::pods of the phase remain in ${namespace} and are not being deleted: ${leftover}" >&2
            rc=1
        fi
    else
        echo "::error::could not list the pods of the phase in ${namespace}" >&2
        rc=1
    fi
    return "${rc}"
}

# runai_serve_wait_condition <resource> <name> <namespace> <condition-type> <timeout-seconds>
#
# Polls until the object reports the condition True. Returns 1 on timeout.
# Each read is bounded by what is left of the budget, so one stalled call
# cannot carry the wait past it (same shape as the Argo CD root-app loop in
# phases.sh).
runai_serve_wait_condition() {
    local resource="$1" name="$2" namespace="$3" condition="$4" budget="$5"
    local deadline=$(( SECONDS + budget )) status=""
    while (( SECONDS < deadline )); do
        status="$(runai_serve_kubectl $(( deadline - SECONDS )) get "${resource}" "${name}" -n "${namespace}" \
            -o jsonpath="{.status.conditions[?(@.type==\"${condition}\")].status}" 2>/dev/null || true)"
        if [[ "${status}" == "True" ]]; then
            return 0
        fi
        echo "${resource}/${name} ${condition}=${status:-<unset>}; retrying in ${RUNAI_SERVE_POLL_SECONDS}s..."
        runai_serve_nap "${deadline}"
    done
    return 1
}

# runai_serve_check_scheduling <namespace> <pod-selector> <want-count> <queue> <owner-kind> <min-member> <what>
#
# Asserts the selected pods were scheduled by Run:ai as one gang: every pod
# names runai-scheduler and is bound, and they share one PodGroup in the
# Project's queue with the expected owner and size.
runai_serve_check_scheduling() {
    local namespace="$1" selector="$2" want="$3" queue="$4" owner="$5" min_member="$6" what="$7"
    local work gaps group
    work="$(mktemp -d "${TMPDIR:-/tmp}/runai-serve.XXXXXX")" || return 1

    if ! runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get pods -n "${namespace}" -l "${selector}" -o json > "${work}/pods.json"; then
        echo "::error::could not list the ${what} pods in ${namespace}" >&2
        rm -rf "${work}"
        return 1
    fi
    gaps="$(runai_serve_pod_gaps "${work}/pods.json" "${want}")" || gaps="could not read the pod list"
    if [[ -n "${gaps}" ]]; then
        echo "::error::${what} pods were not scheduled by ${RUNAI_SERVE_SCHEDULER} as one group:" >&2
        echo "${gaps}" >&2
        rm -rf "${work}"
        return 1
    fi

    group="$(runai_serve_pod_group "${work}/pods.json")"
    if ! runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get podgroups.scheduling.run.ai "${group}" -n "${namespace}" -o json > "${work}/podgroup.json"; then
        echo "::error::PodGroup ${group} named by the ${what} pods does not exist in ${namespace}" >&2
        rm -rf "${work}"
        return 1
    fi
    gaps="$(runai_serve_podgroup_gaps "${work}/podgroup.json" "${queue}" "${min_member}" "${owner}")" \
        || gaps="could not read PodGroup ${group}"
    rm -rf "${work}"
    if [[ -n "${gaps}" ]]; then
        echo "::error::${what} PodGroup is not the one Run:ai should build:" >&2
        echo "${gaps}" >&2
        return 1
    fi
    echo "${what}: ${want} pod(s) bound by ${RUNAI_SERVE_SCHEDULER}, PodGroup ${group} in queue ${queue} (minMember ${min_member}, owner ${owner})"
}

# runai_serve_run <namespace> <queue>
#
# The assertions of the phase, in order. Returns 1 at the first that fails;
# phase_runai_serve owns the debug dump and the cleanup.
runai_serve_run() {
    local namespace="$1" queue="$2"
    local work deadline gaps url phase replicas remaining

    echo "::group::Run:ai dependency report (lws, knative)"
    work="$(mktemp -d "${TMPDIR:-/tmp}/runai-serve.XXXXXX")" || return 1
    deadline=$(( SECONDS + RUNAI_SERVE_DEPENDENCY_TIMEOUT_SECONDS ))
    gaps="not read"
    while (( SECONDS < deadline )); do
        if runai_serve_kubectl $(( deadline - SECONDS )) get configmap runai-public -n "${RUNAI_SERVE_OPERATOR_NAMESPACE}" \
            -o jsonpath='{.data.runai-public}' > "${work}/report.yaml" 2>/dev/null \
            && [[ -s "${work}/report.yaml" ]]; then
            gaps="$(runai_serve_dependency_gaps "${work}/report.yaml")"
        else
            gaps="could not read ConfigMap runai-public in ${RUNAI_SERVE_OPERATOR_NAMESPACE}"
        fi
        if [[ -z "${gaps}" ]]; then
            break
        fi
        echo "Run:ai does not report every inference dependency available yet; retrying in ${RUNAI_SERVE_POLL_SECONDS}s..."
        runai_serve_nap "${deadline}"
    done
    rm -rf "${work}"
    if [[ -n "${gaps}" ]]; then
        echo "::error::Run:ai does not report its inference dependencies available:" >&2
        echo "${gaps}" >&2
        echo "::endgroup::"
        return 1
    fi
    echo "Run:ai reports lws, knative, its HPA autoscaler and Kourier available"
    echo "::endgroup::"

    echo "::group::LeaderWorkerSet ${RUNAI_SERVE_LWS_NAME} (size ${RUNAI_SERVE_LWS_SIZE}) in ${namespace}"
    if ! runai_serve_create lws "LeaderWorkerSet ${RUNAI_SERVE_LWS_NAME}" \
        leaderworkersets.leaderworkerset.x-k8s.io "${RUNAI_SERVE_LWS_NAME}" "${namespace}" \
        < <(runai_serve_render_lws "${namespace}"); then
        echo "::endgroup::"
        return 1
    fi
    if ! runai_serve_wait_condition leaderworkersets.leaderworkerset.x-k8s.io "${RUNAI_SERVE_LWS_NAME}" \
        "${namespace}" Available "${RUNAI_SERVE_READY_TIMEOUT_SECONDS}"; then
        echo "::error::LeaderWorkerSet ${RUNAI_SERVE_LWS_NAME} did not become Available within ${RUNAI_SERVE_READY_TIMEOUT_SECONDS}s" >&2
        echo "::endgroup::"
        return 1
    fi
    if ! runai_serve_check_scheduling "${namespace}" "leaderworkerset.sigs.k8s.io/name=${RUNAI_SERVE_LWS_NAME}" \
        "${RUNAI_SERVE_LWS_SIZE}" "${queue}" LeaderWorkerSet "${RUNAI_SERVE_LWS_SIZE}" LeaderWorkerSet; then
        echo "::endgroup::"
        return 1
    fi
    echo "::endgroup::"

    echo "::group::Knative Service ${RUNAI_SERVE_KSVC_NAME} in ${namespace}"
    if ! runai_serve_create ksvc "Knative Service ${RUNAI_SERVE_KSVC_NAME}" \
        services.serving.knative.dev "${RUNAI_SERVE_KSVC_NAME}" "${namespace}" \
        < <(runai_serve_render_ksvc "${namespace}"); then
        echo "::endgroup::"
        return 1
    fi
    if ! runai_serve_wait_condition services.serving.knative.dev "${RUNAI_SERVE_KSVC_NAME}" \
        "${namespace}" Ready "${RUNAI_SERVE_READY_TIMEOUT_SECONDS}"; then
        echo "::error::Knative Service ${RUNAI_SERVE_KSVC_NAME} did not become Ready within ${RUNAI_SERVE_READY_TIMEOUT_SECONDS}s" >&2
        echo "::endgroup::"
        return 1
    fi
    url="$(runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get services.serving.knative.dev "${RUNAI_SERVE_KSVC_NAME}" -n "${namespace}" \
        -o jsonpath='{.status.url}' 2>/dev/null || true)"
    if [[ "${url}" != "http://${RUNAI_SERVE_KSVC_NAME}.${namespace}.svc.cluster.local" ]]; then
        echo "::error::Knative Service URL is '${url}', want the cluster-local http://${RUNAI_SERVE_KSVC_NAME}.${namespace}.svc.cluster.local" >&2
        echo "::endgroup::"
        return 1
    fi
    echo "::endgroup::"

    echo "::group::Request ${url} from inside the cluster"
    if ! runai_serve_create client "client pod ${RUNAI_SERVE_CLIENT_NAME}" \
        pod "${RUNAI_SERVE_CLIENT_NAME}" "${namespace}" \
        < <(runai_serve_render_client "${namespace}" "${url}"); then
        echo "::endgroup::"
        return 1
    fi
    deadline=$(( SECONDS + RUNAI_SERVE_REQUEST_TIMEOUT_SECONDS ))
    phase=""
    while (( SECONDS < deadline )); do
        phase="$(runai_serve_kubectl $(( deadline - SECONDS )) get pod "${RUNAI_SERVE_CLIENT_NAME}" -n "${namespace}" \
            -o jsonpath='{.status.phase}' 2>/dev/null || true)"
        if [[ "${phase}" == "Succeeded" || "${phase}" == "Failed" ]]; then
            break
        fi
        runai_serve_nap "${deadline}"
    done
    # The last line: a retried attempt leaves wget's error above the body.
    if [[ "${phase}" != "Succeeded" ]] \
        || [[ "$(runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" logs "${RUNAI_SERVE_CLIENT_NAME}" -n "${namespace}" 2>/dev/null | tail -n 1)" != "ok" ]]; then
        echo "::error::the Knative Service did not answer on ${url} (client pod phase '${phase:-<none>}')" >&2
        runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" logs "${RUNAI_SERVE_CLIENT_NAME}" -n "${namespace}" >&2 || true
        echo "::endgroup::"
        return 1
    fi
    echo "the Knative Service answered on its cluster-local URL"
    # Checked after the request, which leaves a pod of the revision running
    # whether or not the revision had already scaled to zero.
    if ! runai_serve_check_scheduling "${namespace}" "serving.knative.dev/service=${RUNAI_SERVE_KSVC_NAME}" \
        1 "${queue}" Revision 1 "Knative Service"; then
        echo "::endgroup::"
        return 1
    fi
    echo "::endgroup::"

    echo "::group::Scale to zero (timeout ${RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS}s)"
    # Two things must hold before the deadline. The revision Deployment asks
    # for 0 replicas, which is only the desired count, and no pod of the
    # revision is left, running or terminating. A pod list that cannot be read
    # is not an empty one, so it never passes the check.
    deadline=$(( SECONDS + RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS ))
    replicas=""
    remaining="not read"
    while (( SECONDS < deadline )); do
        replicas="$(runai_serve_kubectl $(( deadline - SECONDS )) get deployments -n "${namespace}" \
            -l "serving.knative.dev/service=${RUNAI_SERVE_KSVC_NAME}" \
            -o jsonpath='{.items[*].spec.replicas}' 2>/dev/null || true)"
        if [[ "${replicas}" == "0" ]]; then
            if ! remaining="$(runai_serve_kubectl $(( deadline - SECONDS )) get pods -n "${namespace}" \
                -l "serving.knative.dev/service=${RUNAI_SERVE_KSVC_NAME}" -o json 2>/dev/null \
                | jq -rs 'if length != 1 or (.[0] | type != "object" or (has("items") | not))
                           then error("not a pod list")
                           else [.[0].items[]? | .metadata.name] | join(" ") end' 2>/dev/null)"; then
                remaining="could not list the pods"
            fi
            if [[ -z "${remaining}" ]]; then
                break
            fi
        fi
        echo "revision Deployment replicas: ${replicas:-<none>}, revision pods: ${remaining}; retrying in ${RUNAI_SERVE_POLL_SECONDS}s..."
        runai_serve_nap "${deadline}"
    done
    if [[ "${replicas}" != "0" ]]; then
        echo "::error::the Knative Service did not scale to zero within ${RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS}s (replicas '${replicas:-<none>}')" >&2
        echo "::endgroup::"
        return 1
    fi
    if [[ -n "${remaining}" ]]; then
        echo "::error::the revision Deployment asks for 0 replicas, but its pods were not gone within ${RUNAI_SERVE_SCALE_TO_ZERO_TIMEOUT_SECONDS}s (${remaining})" >&2
        echo "::endgroup::"
        return 1
    fi
    echo "the Knative Service scaled to zero"
    echo "::endgroup::"
}

# phase_runai_serve
#
# Fails closed on a missing Project namespace instead of skipping: a skip here
# would report the cell green without Run:ai having scheduled anything.
phase_runai_serve() {
    local namespace="${AICR_RUNAI_PROJECT_NAMESPACE:-}" queue rc=0

    if [[ -z "${namespace}" ]]; then
        echo "::error::AICR_RUNAI_PROJECT_NAMESPACE is not set; the Run:ai inference CUJ runs in a Run:ai Project namespace" >&2
        exit 1
    fi
    # go-template, not jsonpath: the label key has a slash and dots.
    if ! queue="$(runai_serve_kubectl "${RUNAI_SERVE_KUBECTL_TIMEOUT_SECONDS}" get namespace "${namespace}" \
        -o go-template='{{ index .metadata.labels "runai/queue" }}' 2>/dev/null)"; then
        echo "::error::could not read namespace ${namespace}" >&2
        exit 1
    fi
    if [[ -z "${queue}" || "${queue}" == "<no value>" ]]; then
        echo "::error::namespace ${namespace} has no runai/queue label, so it is not a Run:ai Project namespace" >&2
        exit 1
    fi
    echo "Run:ai Project namespace ${namespace}, queue ${queue}"

    RUNAI_SERVE_CREATED=""
    # A fresh token per run, so runai_serve_create can tell this run's object
    # apart from a pre-existing one of the same name after a lost create
    # response (see runai_serve_create). $RANDOM repeats only within the same
    # second and pid, which $$ and SECONDS already rule out.
    RUNAI_SERVE_RUN_ID="${SECONDS}-$$-${RANDOM}"

    # The phase sets no trap by default: a SIGINT or SIGTERM (a cancelled
    # workflow, a job timeout) would exit here before the cleanup below ever
    # runs, leaving whatever was created in the namespace. This trap runs
    # that same cleanup for whatever runai_serve_create has recorded so far,
    # then re-raises the signal so the phase still dies by it. The flag
    # guards against running the cleanup twice: once here, once more on the
    # normal path below if the signal arrived after that path had already
    # started.
    local runai_serve_cleaned_up=0
    runai_serve_on_signal() {
        local sig="$1"
        if (( runai_serve_cleaned_up )); then
            return
        fi
        runai_serve_cleaned_up=1
        trap - INT TERM
        echo "::warning::phase_runai_serve received ${sig}; cleaning up ${namespace} before exiting" >&2
        runai_serve_cleanup "${namespace}" || true
        # $$ stays the enclosing script's PID inside a subshell (phase_runai_serve
        # may be running inside one here); $BASHPID is this process, which is
        # the one that must die by the signal once the trap is gone.
        kill -s "${sig}" "${BASHPID}"
    }
    trap 'runai_serve_on_signal INT' INT
    trap 'runai_serve_on_signal TERM' TERM

    runai_serve_run "${namespace}" "${queue}" || rc=$?

    if (( rc != 0 )); then
        echo "::group::Run:ai serve failure debug"
        runai_serve_debug "${namespace}"
        echo "::endgroup::"
    else
        echo "::group::Capture Run:ai serve state"
        runai_serve_debug "${namespace}" >/dev/null
        echo "::endgroup::"
    fi

    echo "::group::Clean up ${namespace}"
    trap - INT TERM
    if (( ! runai_serve_cleaned_up )); then
        runai_serve_cleaned_up=1
        if ! runai_serve_cleanup "${namespace}"; then
            echo "::error::could not delete every object the phase created in ${namespace}" >&2
            rc=1
        fi
    fi
    echo "::endgroup::"

    if (( rc != 0 )); then
        exit 1
    fi
    echo "Run:ai inference OK: LeaderWorkerSet and Knative Service scheduled by ${RUNAI_SERVE_SCHEDULER}"
}
