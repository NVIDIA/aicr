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
joined="$*"
case "${joined}" in
  "config current-context") cat "${STUB_STATE}/context" ;;
  "get --raw /readyz") echo ok ;;
  "get nodes -o jsonpath="*SysLogsXIDError*)
    on xid-read-fails && { echo "the server is unavailable" >&2; exit 1; }
    if on xid && ! on patched; then echo "node1 True"; else echo "node1 "; fi ;;
  "get nodes -o jsonpath="*) echo node1 ;;
  "get node node1 -o jsonpath={.spec.providerID}")
    rg=MC_rg; on foreign-rg && rg=other-rg
    echo "azure:///subscriptions/s/resourceGroups/${rg}/providers/Microsoft.Compute/virtualMachineScaleSets/aks-gpu-vmss/virtualMachines/3" ;;
  "get node node1 -o jsonpath={.status.nodeInfo.bootID}")
    if on rebooted; then echo b2; else echo b1; fi ;;
  "get node node1 -o jsonpath="*Ready*) echo True ;;
  "get node node1 -o jsonpath="*taints*) ;;
  "get node node1 -o json")
    echo '{"status":{"conditions":[{"type":"Ready"},{"type":"SysLogsXIDError"}]}}' ;;
  "patch node node1 --subresource=status"*) on patch-noop || touch "${STUB_STATE}/patched" ;;
  "get ns -o jsonpath="*) printf 'default\nkube-system\n' ;;
  "get services -n default -o jsonpath="*) echo kubernetes ;;
  "get deployments,"*" -n default -o name")
    on workload && ! on workload-deleted && printf 'deployment.apps/web\npod/web-1\n' ;;
  "delete deployments,"*" -n default --all"*) touch "${STUB_STATE}/workload-deleted" ;;
  "get pods -n default -o name")
    on workload && { ! on workload-deleted || on pod-sticks; } && echo pod/web-1 ;;
  "get pods -n default -o jsonpath="*)
    on workload && { ! on workload-deleted || on pod-sticks; } && echo web-1 ;;
  wait*) ;;
  get*) ;;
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
[[ "$1" == --kube-context && "$2" == "${STUB_CLUSTER}" ]] || { echo "helm: missing --kube-context ${STUB_CLUSTER}" >&2; exit 1; }
shift 2
cmd="$1"; shift
while [[ $# -gt 0 ]]; do
  case "${cmd}:$1" in
    list:-A|list:--all-namespaces) shift ;;
    list:-o) [[ "$2" == json ]] || exit 1; shift 2 ;;
    uninstall:-n) shift 2 ;;
    uninstall:--timeout) shift 2 ;;
    uninstall:--wait|uninstall:--no-hooks|uninstall:--ignore-not-found) shift ;;
    uninstall:-*) echo "Error: unknown flag: $1" >&2; exit 1 ;;
    uninstall:*) shift ;;
    *) echo "Error: unknown shorthand flag or argument: $1" >&2; exit 1 ;;
  esac
done
[[ "${cmd}" == list ]] && echo '[]'
exit 0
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

mutating='(delete|patch|uncordon|taint|uninstall|vmss restart)'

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

run_case "${CLUSTER}" "${CLUSTER}" workload pod-sticks
expect_rc 1 "fails when a pod survives in default"
expect_out "pods left in default: web-1" "names the pod left in default"

exit "${fail}"
