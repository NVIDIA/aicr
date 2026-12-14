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
# #2625: prove the NVSentinel health pipeline with fault injection. Adopts
# NVSentinel upstream's tests/uat/tests.sh ladder: write a synthetic XID 79
# ("GPU has fallen off the bus") line to a real node's /dev/kmsg and assert,
# in order:
#   Stage 1 (detection)  -- SysLogsXIDError appears on the node. Always run.
#   Stage 2 (quarantine) -- the node is cordoned. Run when the deployed recipe
#                           composes nvsentinel-quarantine or
#                           nvsentinel-remediation; SKIPPED otherwise.
#   Stage 3 (recovery)   -- the node's boot ID changes (janitor rebooted it)
#                           and lifecycle-manager uncordons it once its DCGM
#                           diagnostic passes. Run when the deployed recipe
#                           composes nvsentinel-remediation; SKIPPED otherwise.
#
# The stage gates come from the deployed recipe (bundle/recipe.yaml), not from
# hand-set env vars: see uat_nvsentinel_remediation_mode below. No shipped
# recipe composes either mixin, so nightly lanes run Stage 1 only. A manual
# uat-run dispatch with nvsentinel_remediation=quarantine|remediation composes
# the mixin in phase_prep (uat_compose_nvsentinel_mixin in phases.sh).
#
# A quarantine-only run leaves the node cordoned with SysLogsXIDError set,
# because a syslog fault clears only on a reboot. That is why the dispatch
# accepts the knob on the nightly lifecycle only, whose cluster is destroyed
# right after this phase. The one nightly cluster that survives, the standing
# azure-h100 cluster, has the node rebooted and the condition cleared by
# tests/uat/azure/reset-standing before the next run installs.
#
# Sourced by tests/uat/lib/phases.sh, which calls phase_fault_inject()
# from its phase dispatcher (uat_main) and runs it as the `faultinject` phase,
# AFTER phase_verify (see the function's own comment below for why).
#
# Results are recorded as CTRF (faultinject-result.json, mirroring phase_prep's
# snapshot-result.json pattern, #1806) so they show up in the UAT report
# alongside the other CUJ lanes, win or lose.
#
# Verified against upstream's tests/uat/tests.sh (not vendored in this
# repo): the circuit-breaker ConfigMap name/namespace/field (FAULT_INJECT_*
# below), the synthetic kmsg line format (see the XID 79 line below), and the
# reboot-then-uncordon recovery sequence match upstream as of this writing.

# uat_nvsentinel_remediation_mode prints the NVSentinel remediation step the
# recipe at $1 deploys: "remediation" (quarantine plus janitor repair),
# "quarantine" (cordon only), or "none". It reads the resolved nvsentinel
# overrides the nvsentinel-* mixins set; the dry-run nvsentinel-observe step
# cordons nothing and so reports "none". Returns non-zero when the recipe
# cannot be read, so a caller fails closed instead of skipping a stage.
uat_nvsentinel_remediation_mode() {
  local recipe="$1"
  if [[ ! -f "${recipe}" ]]; then
    echo "::error::recipe ${recipe} not found; cannot tell which NVSentinel remediation step it deploys" >&2
    return 1
  fi
  # One line of five booleans. An absent dryRun is live, the chart default;
  # every other absent key reads as disabled.
  local flags
  if ! flags="$(yq -r '
      [.componentRefs[]? | select(.name == "nvsentinel") | .overrides.global // {}][0] // {}
      | [.dryRun != true, .faultQuarantine.enabled == true, .faultRemediation.enabled == true,
         .janitor.enabled == true, .janitorProvider.enabled == true]
      | join(" ")' "${recipe}")"; then
    echo "::error::could not parse ${recipe}; cannot tell which NVSentinel remediation step it deploys" >&2
    return 1
  fi
  local live quarantine remediation janitor provider
  read -r live quarantine remediation janitor provider <<<"${flags}"
  if [[ "${live}" != "true" || "${quarantine}" != "true" ]]; then
    echo none
  elif [[ "${remediation}" == "true" && "${janitor}" == "true" && "${provider}" == "true" ]]; then
    echo remediation
  else
    echo quarantine
  fi
}

# uat_nvsentinel_validated_release succeeds when node $1 was returned to
# service by a passing post-reboot validation: lifecycle-manager labelled it
# k8saas.nvidia.com/uncordon-reason=ValidationSucceeded, and a ValidationRequest
# fault-quarantine created for it at or after $2 (RFC 3339, UTC) Succeeded.
# The label alone also follows a deleted failed request, and fault-quarantine
# releasing the node itself sets neither. A failed read fails.
uat_nvsentinel_validated_release() {
  local node="$1" since="$2" reason requests
  reason="$(kubectl get node "${node}" -o jsonpath='{.metadata.labels.k8saas\.nvidia\.com/uncordon-reason}')" || return 1
  [[ "${reason}" == "ValidationSucceeded" ]] || return 1
  requests="$(kubectl get validationrequests.nvsentinel.nvidia.com \
    -l nvsentinel.nvidia.com/created-by=fault-quarantine -o json)" || return 1
  jq -e --arg n "${node}" --arg since "${since}" 'any(.items[];
      any(.spec.nodes[]?; .name == $n) and .metadata.creationTimestamp >= $since and .status.phase == "Succeeded")' \
    <<<"${requests}" >/dev/null
}

# Set by _fault_inject_impl once it knows them, so the outer wrapper can
# clean up the debug pod on every exit path (including a `return` deep inside
# the impl) without threading the values back up as return values.
_FAULT_INJECT_POD_NAME=""
_FAULT_INJECT_NS=""
_FAULT_INJECT_START_MS=""

phase_fault_inject() {
  ctrf_init "aicr-uat"
  _FAULT_INJECT_START_MS="$(ctrf_now_ms)"

  trap 'uat_faultinject_on_signal TERM 15' TERM
  trap 'uat_faultinject_on_signal INT 2' INT

  local rc=0
  _fault_inject_impl || rc=$?

  trap - TERM INT

  local status message
  if (( rc == 0 )); then
    status=passed
    message=""
  else
    status=failed
    message="phase_fault_inject exited ${rc}; see the job log above for the failing stage"
  fi
  _fault_inject_finalize "${status}" "${message}"

  return "${rc}"
}

# Armed only while _fault_inject_impl runs. A TERM/INT (job cancellation
# or this step's own timeout-minutes firing) would otherwise kill this shell
# before it reaches the pod delete / CTRF write in _fault_inject_finalize
# -- #2625 requires the debug pod removed on every exit path, not just
# ordinary pass/fail. Mirrors uat_snapshot_on_signal's pattern.
uat_faultinject_on_signal() {
  local sig="$1" num="$2"
  trap - TERM INT
  _fault_inject_finalize other "fault injection interrupted by SIG${sig}"
  kill -"${sig}" "${BASHPID:-$$}"
  exit $(( 128 + num ))
}

_fault_inject_finalize() {
  local status="$1" message="${2:-}"
  if [[ -n "${_FAULT_INJECT_POD_NAME}" ]]; then
    kubectl delete pod "${_FAULT_INJECT_POD_NAME}" -n "${_FAULT_INJECT_NS}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  fi
  ctrf_add faultinject "${status}" "$(ctrf_elapsed_ms "${_FAULT_INJECT_START_MS}")" "${message}" || true
  if ! ctrf_write faultinject-result.json; then
    echo "::warning::failed to write faultinject-result.json; the faultinject outcome is unaffected" >&2
  fi
}

_fault_inject_impl() {
  local node_selector="${FAULT_INJECT_NODE_SELECTOR:-nvidia.com/gpu.present=true}"
  local nvs_ns="${FAULT_INJECT_NVSENTINEL_NAMESPACE:-nvsentinel}"
  local condition="${FAULT_INJECT_CONDITION:-SysLogsXIDError}"
  local breaker_cm="${FAULT_INJECT_CIRCUIT_BREAKER_CONFIGMAP:-circuit-breaker}"
  local breaker_field="${FAULT_INJECT_CIRCUIT_BREAKER_FIELD:-status}"
  local poll_wait_seconds="${FAULT_INJECT_MONITOR_POLL_SECONDS:-60}"
  local detect_timeout_seconds="${FAULT_INJECT_DETECT_TIMEOUT_SECONDS:-300}"
  local quarantine_timeout_seconds="${FAULT_INJECT_QUARANTINE_TIMEOUT_SECONDS:-180}"
  local recovery_timeout_seconds="${FAULT_INJECT_RECOVERY_TIMEOUT_SECONDS:-720}"
  # A rebooted node is uncordoned only after nvsentinel-remediation's
  # post-reboot DCGM level-2 diagnostic passes: the GPU stack coming back, the
  # diagnostic image pull and one passing level-2 run. A node that fails it is
  # held for hours of retries, which fails the phase either way.
  local unquarantine_timeout_seconds="${FAULT_INJECT_UNQUARANTINE_TIMEOUT_SECONDS:-1500}"
  _FAULT_INJECT_NS="${nvs_ns}"
  _FAULT_INJECT_POD_NAME="fault-inject-${RUN_ID}"

  # Read before injecting: a recipe that cannot be read must fail the phase,
  # not inject a fault and then skip the stages that would have acted on it.
  local mode
  if ! mode="$(uat_nvsentinel_remediation_mode bundle/recipe.yaml)"; then
    ctrf_add faultinject-detect failed 0 "could not read the deployed recipe's NVSentinel remediation step"
    return 1
  fi
  echo "NVSentinel remediation step in the deployed recipe: ${mode}"

  echo "::group::Fault-injection circuit-breaker precheck"
  local breaker_json="" breaker_rc=0
  breaker_json="$(kubectl get configmap "${breaker_cm}" -n "${nvs_ns}" -o json 2>/tmp/breaker-err.log)" || breaker_rc=$?
  if (( breaker_rc != 0 )); then
    if grep -qi "notfound" /tmp/breaker-err.log; then
      echo "circuit-breaker ConfigMap ${breaker_cm} not found in ${nvs_ns} (remediation step: ${mode}); a breaker that does not exist has not tripped, continuing"
    else
      cat /tmp/breaker-err.log >&2
      echo "::error::could not read circuit-breaker ConfigMap ${breaker_cm} in ${nvs_ns} (see above); failing closed rather than assuming the breaker is clear" >&2
      rm -f /tmp/breaker-err.log
      ctrf_add faultinject-detect failed 0 "circuit-breaker precheck failed closed"
      return 1
    fi
  else
    local breaker_state breaker_jq_rc=0
    breaker_state="$(jq -r --arg f "${breaker_field}" '.data[$f] // "UNKNOWN"' <<<"${breaker_json}")" || breaker_jq_rc=$?
    if (( breaker_jq_rc != 0 )); then
      echo "::error::could not parse circuit-breaker ConfigMap ${breaker_cm} JSON in ${nvs_ns}; failing closed rather than assuming the breaker is clear" >&2
      rm -f /tmp/breaker-err.log
      ctrf_add faultinject-detect failed 0 "circuit-breaker precheck failed closed (unparseable JSON)"
      return 1
    fi
    echo "circuit-breaker ${breaker_cm}.${breaker_field}=${breaker_state}"
    if [[ "${breaker_state}" == "TRIPPED" ]]; then
      echo "::error::fault-quarantine circuit breaker is TRIPPED; refusing to inject another fault" >&2
      rm -f /tmp/breaker-err.log
      ctrf_add faultinject-detect failed 0 "circuit breaker TRIPPED"
      return 1
    fi
  fi
  rm -f /tmp/breaker-err.log
  echo "::endgroup::"

  echo "::group::Select a GPU node"
  local candidates
  candidates="$(kubectl get nodes -l "${node_selector}" -o json | jq -r '
    .items[]
    | select(.spec.unschedulable != true)
    | select((.status.conditions[]? | select(.type=="Ready") | .status) == "True")
    | .metadata.name')"
  if [[ -z "${candidates}" ]]; then
    echo "::error::no Ready, uncordoned, GPU-labeled (${node_selector}) node found; cannot run fault injection" >&2
    ctrf_add faultinject-detect failed 0 "no eligible GPU node"
    return 1
  fi

  local node pod_ready=""
  for node in ${candidates}; do
    pod_ready="$(kubectl get pods -n "${nvs_ns}" --field-selector "spec.nodeName=${node}" -o json | jq -r '
      [.items[]
        | select(.metadata.ownerReferences[]?.name // "" | startswith("syslog-health-monitor"))
        | (.status.conditions[]? | select(.type=="Ready") | .status) == "True"]
      | any')"
    if [[ "${pod_ready}" == "true" ]]; then
      break
    fi
    node=""
  done
  if [[ -z "${node}" ]]; then
    echo "::error::no candidate node has a Ready syslog-health-monitor pod; cannot run fault injection" >&2
    ctrf_add faultinject-detect failed 0 "no node with a Ready syslog-health-monitor pod"
    return 1
  fi
  echo "selected node: ${node}"

  local pre_state
  if ! pre_state="$(kubectl get node "${node}" -o jsonpath="{.status.conditions[?(@.type==\"${condition}\")].status}")"; then
    echo "::error::could not read ${condition} on ${node} before injection; refusing to proceed on an unconfirmed baseline" >&2
    ctrf_add faultinject-detect failed 0 "could not read pre-injection node condition"
    return 1
  fi
  if [[ "${pre_state}" == "True" ]]; then
    echo "::error::${node} already carries ${condition}=True before injection; a pre-existing condition cannot produce a trustworthy pass" >&2
    ctrf_add faultinject-detect failed 0 "${node} already carried ${condition}=True before injection"
    return 1
  fi

  local pre_boot_id
  if ! pre_boot_id="$(kubectl get node "${node}" -o jsonpath='{.status.nodeInfo.bootID}')" || [[ -z "${pre_boot_id}" ]]; then
    echo "::error::could not read ${node}'s bootID before injection; refusing to proceed on an unconfirmed baseline" >&2
    ctrf_add faultinject-detect failed 0 "could not read pre-injection bootID"
    return 1
  fi
  echo "::endgroup::"

  echo "::group::Wait for syslog-health-monitor's first poll"
  sleep "${poll_wait_seconds}"
  echo "::endgroup::"

  local runtime_class="nvidia"
  if kubectl get runtimeclass nvidia-container-runtime >/dev/null 2>&1; then
    runtime_class="nvidia-container-runtime"
  fi

  local inject_time
  inject_time="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "::group::Inject synthetic XID 79"
  cat <<MANIFEST | kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: ${_FAULT_INJECT_POD_NAME}
  namespace: ${nvs_ns}
  labels:
    app.kubernetes.io/name: fault-inject
    app.kubernetes.io/part-of: aicr-uat
spec:
  nodeName: ${node}
  runtimeClassName: ${runtime_class}
  restartPolicy: Never
  tolerations:
    - operator: Exists
  containers:
    - name: inject
      image: busybox:1.36
      securityContext:
        privileged: true
      command: ["sleep", "300"]
      volumeMounts:
        - name: host-root
          mountPath: /host
  volumes:
    - name: host-root
      hostPath:
        path: /
MANIFEST

  kubectl wait pod "${_FAULT_INJECT_POD_NAME}" -n "${nvs_ns}" --for=condition=Ready --timeout=120s &
  wait $!
  if [[ $? -ne 0 ]]; then
    echo "::error::fault-injection debug pod did not become Ready" >&2
    kubectl describe pod "${_FAULT_INJECT_POD_NAME}" -n "${nvs_ns}" || true
    ctrf_add faultinject-detect failed 0 "debug pod never became Ready"
    return 1
  fi

  local kmsg_line="<3>[6085126.134786] NVRM: Xid (PCI:0002:00:00): 79, pid=1582259, name=nvc:[driver], GPU has fallen off the bus."
  if ! kubectl exec "${_FAULT_INJECT_POD_NAME}" -n "${nvs_ns}" -- chroot /host sh -c "echo '${kmsg_line}' > /dev/kmsg"; then
    echo "::error::failed to write synthetic XID to ${node}'s /dev/kmsg" >&2
    ctrf_add faultinject-detect failed 0 "could not write to ${node}'s /dev/kmsg"
    return 1
  fi
  echo "wrote synthetic XID 79 to ${node}:/dev/kmsg"
  # Cleanup only: the pod runs in a node-drainer system namespace, so the drain
  # never waits on it. The finalize step deletes it again on every exit.
  kubectl delete pod "${_FAULT_INJECT_POD_NAME}" -n "${nvs_ns}" --ignore-not-found --wait=false >/dev/null 2>&1 || true
  echo "::endgroup::"

  echo "::group::Stage 1 -- wait for ${condition}=True"
  local waited=0 start=${SECONDS}
  local state="${pre_state}"
  while (( waited < detect_timeout_seconds )); do
    state="$(kubectl get node "${node}" -o jsonpath="{.status.conditions[?(@.type==\"${condition}\")].status}")"
    if [[ "${state}" == "True" ]]; then
      break
    fi
    sleep 10 &
    if ! wait $!; then
      return 1
    fi
    waited=$(( SECONDS - start ))
  done
  echo "::endgroup::"

  if [[ "${state}" != "True" ]]; then
    echo "::error::${condition} did not appear on ${node} within ${detect_timeout_seconds}s of injection -- a missing signal is a FAIL, not a pass" >&2
    ctrf_add faultinject-detect failed "$(( waited * 1000 ))" "${condition} never reached True"
    return 1
  fi
  echo "Stage 1 (detection) OK: ${node} carries ${condition}=True ${waited}s after injection"
  ctrf_add faultinject-detect passed "$(( waited * 1000 ))" ""

  if [[ "${mode}" == "none" ]]; then
    echo "Stage 2 (quarantine) SKIPPED: the deployed recipe composes neither nvsentinel-quarantine nor nvsentinel-remediation"
    ctrf_add faultinject-quarantine skipped 0 "fault quarantine not enabled"
  else
    echo "::group::Stage 2 -- wait for ${node} to be cordoned"
    local qwaited=0 cordoned=false start=${SECONDS}
    while (( qwaited < quarantine_timeout_seconds )); do
      if [[ "$(kubectl get node "${node}" -o jsonpath='{.spec.unschedulable}')" == "true" ]]; then
        cordoned=true
        break
      fi
      sleep 10 &
      if ! wait $!; then
        return 1
      fi
      qwaited=$(( SECONDS - start ))
    done
    echo "::endgroup::"
    if [[ "${cordoned}" != "true" ]]; then
      echo "::error::${node} was not cordoned within ${quarantine_timeout_seconds}s of ${condition}=True, with fault quarantine enabled -- a missing quarantine is a FAIL" >&2
      ctrf_add faultinject-quarantine failed "$(( qwaited * 1000 ))" "${node} was never cordoned"
      return 1
    fi
    echo "Stage 2 (quarantine) OK: ${node} cordoned ${qwaited}s after detection"
    ctrf_add faultinject-quarantine passed "$(( qwaited * 1000 ))" ""
  fi

  if [[ "${mode}" != "remediation" ]]; then
    echo "Stage 3 (recovery) SKIPPED: the deployed recipe does not compose nvsentinel-remediation, so nothing repairs the node"
    ctrf_add faultinject-recovery skipped 0 "janitor-driven recovery not enabled"
  else
    echo "::group::Stage 3 -- wait for ${node}'s boot ID to change (reboot)"
    local rwaited=0 rebooted=false post_boot_id="" start=${SECONDS}
    while (( rwaited < recovery_timeout_seconds )); do
      post_boot_id="$(kubectl get node "${node}" -o jsonpath='{.status.nodeInfo.bootID}' 2>/dev/null || true)"
      if [[ -n "${post_boot_id}" && "${post_boot_id}" != "${pre_boot_id}" ]]; then
        rebooted=true
        break
      fi
      sleep 15 &
      if ! wait $!; then
        return 1
      fi
      rwaited=$(( SECONDS - start ))
    done
    echo "::endgroup::"
    if [[ "${rebooted}" != "true" ]]; then
      echo "::error::${node}'s boot ID did not change within ${recovery_timeout_seconds}s, with nvsentinel-remediation deployed -- a missing reboot is a FAIL" >&2
      ctrf_add faultinject-recovery failed "$(( rwaited * 1000 ))" "${node} never rebooted (boot ID unchanged)"
      return 1
    fi
    echo "${node} rebooted ${rwaited}s after quarantine (boot ID ${pre_boot_id} -> ${post_boot_id})"

    # A reboot alone is not recovery: the fault clears on the new boot ID,
    # fault-quarantine hands the node to a ValidationRequest, and
    # lifecycle-manager uncordons it when the diagnostic passes. Mirrors
    # upstream's wait_for_node_unquarantine after wait_for_boot_id_change.
    echo "::group::Stage 3 -- wait for ${node} to be uncordoned"
    # Only a successful read counts: an apiserver error must keep waiting, not
    # read as an empty, uncordoned spec.
    local uwaited=0 uncordoned=false unschedulable start=${SECONDS}
    while (( uwaited < unquarantine_timeout_seconds )); do
      if unschedulable="$(kubectl get node "${node}" -o jsonpath='{.spec.unschedulable}' 2>/dev/null)" \
          && [[ "${unschedulable}" != "true" ]]; then
        uncordoned=true
        break
      fi
      sleep 10 &
      if ! wait $!; then
        return 1
      fi
      uwaited=$(( SECONDS - start ))
    done
    echo "::endgroup::"
    if [[ "${uncordoned}" != "true" ]]; then
      echo "::error::${node} rebooted but was still cordoned ${unquarantine_timeout_seconds}s later -- a node that never returns to service is a FAIL" >&2
      ctrf_add faultinject-recovery failed "$(( (rwaited + uwaited) * 1000 ))" "${node} rebooted but was never uncordoned"
      return 1
    fi
    # The uncordon must come from a passing diagnostic, not from
    # fault-quarantine releasing the node untested. The request's phase and
    # the node's label land in separate writes, so allow a short settle.
    local validated=false settle_start=${SECONDS}
    while (( SECONDS - settle_start < 60 )); do
      if uat_nvsentinel_validated_release "${node}" "${inject_time}"; then
        validated=true
        break
      fi
      sleep 10 &
      if ! wait $!; then
        return 1
      fi
    done
    if [[ "${validated}" != "true" ]]; then
      echo "::error::${node} was uncordoned without a passing post-reboot validation: no k8saas.nvidia.com/uncordon-reason=ValidationSucceeded with a Succeeded fault-quarantine ValidationRequest created since ${inject_time} -- an untested release is a FAIL" >&2
      kubectl get validationrequests.nvsentinel.nvidia.com -o wide >&2 || true
      ctrf_add faultinject-recovery failed "$(( (rwaited + uwaited) * 1000 ))" "${node} was uncordoned without a passing post-reboot validation"
      return 1
    fi
    echo "Stage 3 (recovery) OK: ${node} rebooted, passed its post-reboot validation and was uncordoned $(( rwaited + uwaited ))s after quarantine"
    ctrf_add faultinject-recovery passed "$(( (rwaited + uwaited) * 1000 ))" ""
  fi

  return 0
}