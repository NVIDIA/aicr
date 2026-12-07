#!/bin/bash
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

# Runs reset-standing against stubbed kubectl, helm and az. Hermetic: the stubs
# answer from a per-case state directory and record every call. Each case names
# the state flags that shape the fake cluster:
#   xid            node1 carries SysLogsXIDError=True
#   reboot-hangs   az restarts nothing, so the boot ID never changes
#   patch-noop     the condition-removal patch is accepted but changes nothing
#   foreign-rg     node1's providerID names a resource group other than the
#                  cluster's node resource group
#   xid-read-fails reading the node conditions fails
#   workload       default holds a Deployment and its pod until deleted
#   pod-sticks     the pod in default survives deletion
#   pod-read-fails listing the pods in default fails
#   planted        a previous run's stack beside the fresh-AKS baseline: Helm
#                  releases (one a -customizations release), a webhook, a CRD,
#                  a namespace, a nodewright taint and stack node labels and
#                  annotations; each is gone once deleted
#   hook-fails     uninstalling gpu-operator fails unless hooks are skipped
#   crd-sticks     the planted CRD stays until its instance's finalizers clear
#   release-sticks uninstalled releases are still listed
#   label-sticks   the stack node labels survive removal
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="${SCRIPT_DIR}/reset-standing"
CLUSTER=aicr-h100-standing

fail=0
pass() { echo "ok: $1"; }
flunk() { echo "FAIL: $1" >&2; fail=1; }

make_stubs() {
  local bin="$1"
  mkdir -p "${bin}"
  cat >"${bin}/kubectl" <<'EOF'
#!/bin/bash
echo "kubectl $*" >>"${STUB_STATE}/calls"
on() { [[ -e "${STUB_STATE}/$1" ]]; }
mark() { touch "${STUB_STATE}/$1"; }
args=()
for a in "$@"; do
  case "${a}" in
    --request-timeout=*) ;;
    *) args+=("${a}") ;;
  esac
done
set -- "${args[@]}"
if [[ "$1" == --context ]]; then
  [[ "$2" == "${STUB_CLUSTER}" ]] || { echo "wrong context $2" >&2; exit 1; }
  shift 2
fi
node_json() {
  local labels='"kubernetes.io/hostname":"node1","accelerator":"nvidia","nodeGroup":"gpu-worker","kubernetes.azure.com/agentpool":"gpuworker1"'
  local annotations='"node.alpha.kubernetes.io/ttl":"0"'
  if on planted && { ! on labels-cleared || on label-sticks; }; then
    labels+=',"feature.node.kubernetes.io/pci-15b3.present":"true","nvidia.com/gpu.present":"true","nodewright.nvidia.com/status":"complete"'
  fi
  if on planted && ! on annotations-cleared; then
    annotations+=',"nfd.node.kubernetes.io/feature-labels":"x","nvsentinel.dgxc.nvidia.com/dcgm-bootstrap-completed":"true"'
  fi
  printf '{"metadata":{"name":"node1","labels":{%s},"annotations":{%s}},"status":{"conditions":[{"type":"Ready"},{"type":"SysLogsXIDError"}]}}' \
    "${labels}" "${annotations}"
}
crd=clusterpolicies.nvidia.com
joined="$*"
case "${joined}" in
  "config current-context") cat "${STUB_STATE}/context" ;;
  "get --raw /readyz") echo ok ;;
  "get nodes -o jsonpath="*SysLogsXIDError*)
    on xid-read-fails && { echo "the server is unavailable" >&2; exit 1; }
    if on xid && ! on patched; then echo "node1 True"; else echo "node1 "; fi ;;
  "get nodes -o jsonpath="*) echo node1 ;;
  "get nodes -o json") printf '{"items":[%s]}\n' "$(node_json)" ;;
  "get node node1 -o json") node_json ;;
  "get node node1 -o jsonpath={.spec.providerID}")
    rg=MC_rg; on foreign-rg && rg=other-rg
    echo "azure:///subscriptions/s/resourceGroups/${rg}/providers/Microsoft.Compute/virtualMachineScaleSets/aks-gpu-vmss/virtualMachines/3" ;;
  "get node node1 -o jsonpath={.status.nodeInfo.bootID}")
    if on rebooted; then echo b2; else echo b1; fi ;;
  "get node node1 -o jsonpath="*Ready*) echo True ;;
  "get node node1 -o jsonpath="*taints*)
    if on planted; then
      printf 'nvidia.com/gpu NoSchedule\nkubernetes.azure.com/scalesetpriority NoSchedule\n'
      on taint-gone || printf 'nodewright.nvidia.com NoSchedule\n'
    fi ;;
  "taint node node1 nodewright.nvidia.com:NoSchedule-") mark taint-gone ;;
  "label node node1 "*) mark labels-cleared ;;
  "annotate node node1 "*) mark annotations-cleared ;;
  "patch node node1 --subresource=status"*) on patch-noop || mark patched ;;
  "get validatingwebhookconfigurations -o jsonpath="*)
    echo aks-node-validating-webhook
    on planted && ! on webhook-gone && echo gpu-operator-validator ;;
  "get mutatingwebhookconfigurations -o jsonpath="*) echo aks-webhook-admission-controller ;;
  "delete validatingwebhookconfigurations gpu-operator-validator --ignore-not-found") mark webhook-gone ;;
  "get crd -o jsonpath="*)
    printf 'volumesnapshots.snapshot.storage.k8s.io\nnodeconfigs.azure.com\n'
    on planted && ! on crd-gone && echo "${crd}" ;;
  "delete crd ${crd} --ignore-not-found --wait=false") on crd-sticks || mark crd-gone ;;
  "wait --for=delete crd ${crd} "*) on crd-gone; exit ;;
  "get crd ${crd}") ! on crd-gone; exit ;;
  "get crd ${crd} -o jsonpath={.spec.scope}") echo Namespaced ;;
  "get ${crd} -A -o jsonpath="*) echo "gpu-operator cluster-policy" ;;
  "patch ${crd} cluster-policy -n gpu-operator --type=merge -p "*finalizers*) mark crd-gone ;;
  "get ns -o jsonpath="*)
    printf 'default\nkube-system\naks-command\n'
    on planted && ! on ns-gone && echo gpu-operator ;;
  "delete ns gpu-operator --ignore-not-found --wait=false") mark ns-gone ;;
  "wait --for=delete ns gpu-operator "*) on ns-gone; exit ;;
  "get services -n default -o jsonpath="*) echo kubernetes ;;
  "get deployments,"*" -n default -o name")
    on workload && ! on workload-deleted && printf 'deployment.apps/web\npod/web-1\n' ;;
  "delete deployments,"*" -n default --all"*) mark workload-deleted ;;
  "get pods -n default -o name")
    on pod-read-fails && { echo "the server is unavailable" >&2; exit 1; }
    on workload && { ! on workload-deleted || on pod-sticks; } && echo pod/web-1 ;;
  "get pods -n default -o jsonpath="*)
    on workload && { ! on workload-deleted || on pod-sticks; } && echo web-1 ;;
  "wait --for=delete pod/"*) ;;
  uncordon*) ;;
  *) echo "unexpected kubectl ${joined}" >&2; exit 1 ;;
esac
exit 0
EOF
  # Accepts only the helm v4.3.2 flags reset-standing may use, so a flag the
  # pinned Helm rejects (v4 has no `list -a`) fails here too.
  cat >"${bin}/helm" <<'EOF'
#!/bin/bash
echo "helm $*" >>"${STUB_STATE}/calls"
on() { [[ -e "${STUB_STATE}/$1" ]]; }
[[ "$1" == --kube-context && "$2" == "${STUB_CLUSTER}" ]] || { echo "helm: missing --kube-context ${STUB_CLUSTER}" >&2; exit 1; }
shift 2
cmd="$1"; shift
name="" no_hooks=""
while [[ $# -gt 0 ]]; do
  case "${cmd}:$1" in
    list:-A|list:--all-namespaces) shift ;;
    list:-o) [[ "$2" == json ]] || exit 1; shift 2 ;;
    uninstall:-n) shift 2 ;;
    uninstall:--timeout) shift 2 ;;
    uninstall:--no-hooks) no_hooks=1; shift ;;
    uninstall:--wait|uninstall:--ignore-not-found) shift ;;
    uninstall:-*) echo "Error: unknown flag: $1" >&2; exit 1 ;;
    uninstall:*) name="$1"; shift ;;
    *) echo "Error: unknown shorthand flag or argument: $1" >&2; exit 1 ;;
  esac
done
if [[ "${cmd}" == list ]]; then
  rows=()
  if on planted; then
    rows+=('{"name":"aks-managed-workload-identity","namespace":"kube-system"}')
    for r in gpu-operator:gpu-operator nodewright-customizations:nodewright aws-efa:kube-system; do
      n="${r%%:*}"
      if ! on "uninstalled-${n}" || on release-sticks; then
        rows+=("{\"name\":\"${n}\",\"namespace\":\"${r#*:}\"}")
      fi
    done
  fi
  (IFS=,; echo "[${rows[*]}]")
  exit 0
fi
if on hook-fails && [[ "${name}" == gpu-operator && -z "${no_hooks}" ]]; then
  echo "Error: pre-delete hook failed" >&2
  exit 1
fi
touch "${STUB_STATE}/uninstalled-${name}"
EOF
  cat >"${bin}/az" <<'EOF'
#!/bin/bash
echo "az $*" >>"${STUB_STATE}/calls"
case "$*" in
  "aks show --resource-group ${STUB_CLUSTER}-rg --name ${STUB_CLUSTER} --query nodeResourceGroup --output tsv") echo MC_rg ;;
  "vmss restart "*) [[ -e "${STUB_STATE}/reboot-hangs" ]] || touch "${STUB_STATE}/rebooted" ;;
  *) echo "unexpected az $*" >&2; exit 1 ;;
esac
EOF
  chmod +x "${bin}/kubectl" "${bin}/helm" "${bin}/az"
}

# run_case <context> <standing-cluster or -unset-> [state flag...]
# Sets rc, calls and out.
run_case() {
  local context="$1" standing="$2"
  shift 2
  STUB_STATE="$(mktemp -d)"
  export STUB_STATE STUB_CLUSTER="${CLUSTER}"
  make_stubs "${STUB_STATE}/bin"
  echo "${context}" >"${STUB_STATE}/context"
  local f
  for f in "$@"; do touch "${STUB_STATE}/${f}"; done
  if [[ "${standing}" == -unset- ]]; then
    PATH="${STUB_STATE}/bin:${PATH}" env -u STANDING_CLUSTER bash "${SUBJECT}" >"${STUB_STATE}/out" 2>&1
  else
    PATH="${STUB_STATE}/bin:${PATH}" STANDING_CLUSTER="${standing}" \
      REBOOT_TIMEOUT_SECONDS=1 REBOOT_POLL_SECONDS=0 \
      bash "${SUBJECT}" >"${STUB_STATE}/out" 2>&1
  fi
  rc=$?
  calls="$(cat "${STUB_STATE}/calls" 2>/dev/null || true)"
  out="$(cat "${STUB_STATE}/out")"
}

expect_rc() {
  local want="$1" desc="$2"
  if [[ "${want}" == 0 && "${rc}" -eq 0 ]] || [[ "${want}" != 0 && "${rc}" -ne 0 ]]; then
    pass "${desc}"
  else
    flunk "${desc} (rc=${rc}): ${out}"
  fi
}
expect_call() {
  if grep -qE "$1" <<<"${calls}"; then pass "$2"; else flunk "$2: no call matching /$1/"; fi
}
expect_no_call() {
  if grep -qE "$1" <<<"${calls}"; then flunk "$2: unexpected call matching /$1/"; else pass "$2"; fi
}
expect_out() {
  if grep -qF "$1" <<<"${out}"; then pass "$2"; else flunk "$2: output lacks '$1': ${out}"; fi
}

mutating='(delete|patch|uncordon|taint|label|annotate|uninstall|vmss restart)'

run_case "${CLUSTER}" -unset-
expect_rc 1 "refuses to run without STANDING_CLUSTER"
expect_no_call "${mutating}" "changes nothing without STANDING_CLUSTER"

run_case some-other-cluster "${CLUSTER}"
expect_rc 1 "refuses a current context that is not the standing cluster"
expect_no_call "${mutating}" "changes nothing on a mismatched context"

run_case "${CLUSTER}" "${CLUSTER}" xid workload
expect_rc 0 "resets the standing cluster"
if [[ "$(grep -cxF "helm --kube-context ${CLUSTER} list -A -o json" <<<"${calls}")" -eq 2 ]]; then
  pass "lists Helm releases with flags the pinned Helm accepts, before and after"
else
  flunk "helm list must run as 'list -A -o json' at both sites"
fi
expect_call "^kubectl --context ${CLUSTER} --request-timeout=60s delete deployments,.* -n default --all" \
  "deletes the workloads in default"
expect_call "^az vmss restart --resource-group MC_rg --name aks-gpu-vmss --instance-ids 3 --output none$" \
  "reboots the XID node through its scale-set instance"
expect_call 'patch node node1 --subresource=status.*"op":"remove","path":"/status/conditions/1"' \
  "removes the stale XID condition"
untimed="$(grep '^kubectl ' <<<"${calls}" | grep -v -e '--request-timeout=' -e '^kubectl config ' -e ' wait ' || true)"
if [[ -z "${untimed}" ]]; then pass "every kubectl API call carries a request timeout"; else flunk "kubectl calls without --request-timeout: ${untimed}"; fi
unpinned="$(grep '^kubectl ' <<<"${calls}" | grep -v -e "^kubectl --context ${CLUSTER} " -e '^kubectl config current-context$' || true)"
if [[ -z "${unpinned}" ]]; then pass "every kubectl call names the standing context"; else flunk "kubectl calls without --context: ${unpinned}"; fi
first_patch=$(grep -n 'patch node node1' <<<"${calls}" | head -1 | cut -d: -f1)
first_uncordon=$(grep -n ' uncordon ' <<<"${calls}" | head -1 | cut -d: -f1)
if [[ -n "${first_patch}" && -n "${first_uncordon}" && "${first_patch}" -lt "${first_uncordon}" ]]; then
  pass "clears the XID node before uncordoning any node"
else
  flunk "uncordon ran before the XID node recovered (patch line ${first_patch:-none}, uncordon line ${first_uncordon:-none})"
fi

run_case "${CLUSTER}" "${CLUSTER}" xid reboot-hangs
expect_rc 1 "fails when the XID node does not come back"
expect_out "did not come back Ready with a new boot ID" "names the boot-ID timeout"
expect_no_call 'patch node' "leaves the XID condition when the reboot is unconfirmed"
expect_no_call ' uncordon ' "keeps nodes quarantined when the reboot is unconfirmed"

run_case "${CLUSTER}" "${CLUSTER}" xid foreign-rg
expect_rc 1 "refuses a reboot target outside the node resource group"
expect_no_call 'vmss restart' "restarts nothing outside the node resource group"

run_case "${CLUSTER}" "${CLUSTER}" xid-read-fails
expect_rc 1 "fails when node conditions cannot be read"
expect_no_call ' uncordon ' "uncordons nothing when node conditions cannot be read"

run_case "${CLUSTER}" "${CLUSTER}" xid patch-noop
expect_rc 1 "fails when the XID condition survives"
expect_out "nodes still carrying SysLogsXIDError=True: node1" "names the node still carrying the XID"

run_case "${CLUSTER}" "${CLUSTER}" workload pod-read-fails
expect_rc 1 "fails when the pods in default cannot be listed"
expect_no_call " uncordon " "stops before the nodes when the pods in default cannot be listed"

run_case "${CLUSTER}" "${CLUSTER}" workload pod-sticks
expect_rc 1 "fails when a pod survives in default"
expect_out "pods left in default: web-1" "names the pod left in default"

run_case "${CLUSTER}" "${CLUSTER}" planted hook-fails
expect_rc 0 "removes a previous run's stack"
first_custom=$(grep -n 'uninstall nodewright-customizations ' <<<"${calls}" | head -1 | cut -d: -f1)
first_operator=$(grep -n 'uninstall gpu-operator ' <<<"${calls}" | head -1 | cut -d: -f1)
if [[ -n "${first_custom}" && -n "${first_operator}" && "${first_custom}" -lt "${first_operator}" ]]; then
  pass "uninstalls -customizations releases before the operators they depend on"
else
  flunk "release order: customizations line ${first_custom:-none}, operator line ${first_operator:-none}"
fi
expect_call "uninstall gpu-operator -n gpu-operator --no-hooks --ignore-not-found" "retries a failed uninstall without hooks"
expect_no_call "uninstall aks-managed-" "keeps AKS's own add-on releases"
expect_call "uninstall aws-efa -n kube-system " "uninstalls other releases in kube-system"
expect_call "delete validatingwebhookconfigurations gpu-operator-validator " "deletes the planted webhook"
expect_no_call "delete (validating|mutating)webhookconfigurations aks-" "keeps the AKS webhooks"
expect_call "delete crd clusterpolicies.nvidia.com --ignore-not-found" "deletes the planted CRD"
expect_no_call "delete crd .*(snapshot\.storage\.k8s\.io|\.azure\.com)" "keeps the baseline CRDs"
expect_call "delete ns gpu-operator " "deletes the planted namespace"
expect_no_call "delete ns .*(default|kube-system|aks-command)" "keeps the baseline namespaces"
expect_call "taint node node1 nodewright.nvidia.com:NoSchedule-$" "removes the nodewright taint"
expect_no_call "taint node node1 (nvidia\.com/gpu|kubernetes\.azure\.com/)" "keeps the GPU pool and AKS taints"
expect_call "label node node1 feature.node.kubernetes.io/pci-15b3.present- nodewright.nvidia.com/status- nvidia.com/gpu.present-$" \
  "removes exactly the stack node labels"
expect_call "annotate node node1 nfd.node.kubernetes.io/feature-labels- nvsentinel.dgxc.nvidia.com/dcgm-bootstrap-completed-$" \
  "removes exactly the stack node annotations"
expect_no_call "patch clusterpolicies" "leaves finalizers alone when the CRD deletes in time"

run_case "${CLUSTER}" "${CLUSTER}" planted crd-sticks
expect_rc 0 "unblocks a CRD whose instances keep their finalizers"
expect_call "patch clusterpolicies.nvidia.com cluster-policy -n gpu-operator --type=merge -p .*finalizers\":null" \
  "clears the stuck instance's finalizers"

run_case "${CLUSTER}" "${CLUSTER}" planted release-sticks
expect_rc 1 "fails when a release survives"
expect_out "releases left: gpu-operator nodewright-customizations aws-efa" "names the releases left"

run_case "${CLUSTER}" "${CLUSTER}" planted label-sticks
expect_rc 1 "fails when stack node labels survive"
expect_out "stack node labels or annotations left: node1 label feature.node.kubernetes.io/pci-15b3.present" \
  "names the node label left"

exit "${fail}"
