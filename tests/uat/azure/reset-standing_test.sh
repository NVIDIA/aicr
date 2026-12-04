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
# answer from a per-case state directory and record every call.
set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="${SCRIPT_DIR}/reset-standing"

fail=0
pass() { echo "ok: $1"; }
flunk() { echo "FAIL: $1" >&2; fail=1; }

make_stubs() {
  local bin="$1"
  mkdir -p "${bin}"
  cat >"${bin}/kubectl" <<'EOF'
#!/bin/bash
echo "kubectl $*" >>"${STUB_STATE}/calls"
args=()
for a in "$@"; do [[ "${a}" == --request-timeout=* ]] || args+=("${a}"); done
set -- "${args[@]}"
joined="$*"
rebooted=false
[[ -e "${STUB_STATE}/rebooted" ]] && rebooted=true
case "${joined}" in
  "config current-context") cat "${STUB_STATE}/context" ;;
  "get --raw /readyz") echo ok ;;
  "get nodes -o jsonpath="*SysLogsXIDError*)
    if ${rebooted} && [[ -e "${STUB_STATE}/patched" ]]; then echo "node1 "; else echo "node1 True"; fi ;;
  "get nodes -o jsonpath="*) echo node1 ;;
  "get node node1 -o jsonpath={.spec.providerID}")
    echo "azure:///subscriptions/s/resourceGroups/MC_rg/providers/Microsoft.Compute/virtualMachineScaleSets/aks-gpu-vmss/virtualMachines/3" ;;
  "get node node1 -o jsonpath={.status.nodeInfo.bootID}")
    if ${rebooted}; then echo b2; else echo b1; fi ;;
  "get node node1 -o jsonpath="*Ready*) echo True ;;
  "get node node1 -o jsonpath="*taints*) ;;
  "get node node1 -o json")
    echo '{"status":{"conditions":[{"type":"Ready"},{"type":"SysLogsXIDError"}]}}' ;;
  "patch node node1 --subresource=status"*) touch "${STUB_STATE}/patched" ;;
  "get ns -o jsonpath="*) printf 'default\nkube-system\n' ;;
  "get services -n default -o jsonpath="*) echo kubernetes ;;
  get*) ;;
  uncordon*) ;;
  *) echo "unexpected kubectl ${joined}" >&2; exit 1 ;;
esac
EOF
  cat >"${bin}/helm" <<'EOF'
#!/bin/bash
echo "helm $*" >>"${STUB_STATE}/calls"
[[ "$1" == list ]] && echo '[]'
EOF
  cat >"${bin}/az" <<'EOF'
#!/bin/bash
echo "az $*" >>"${STUB_STATE}/calls"
[[ -e "${STUB_STATE}/reboot-hangs" ]] || touch "${STUB_STATE}/rebooted"
EOF
  chmod +x "${bin}/kubectl" "${bin}/helm" "${bin}/az"
}

# run_case <context> [STANDING_CLUSTER] -> sets rc and calls
run_case() {
  local context="$1"
  STUB_STATE="$(mktemp -d)"
  export STUB_STATE
  make_stubs "${STUB_STATE}/bin"
  echo "${context}" >"${STUB_STATE}/context"
  [[ -n "${HANG:-}" ]] && touch "${STUB_STATE}/reboot-hangs"
  if [[ $# -ge 2 ]]; then
    PATH="${STUB_STATE}/bin:${PATH}" STANDING_CLUSTER="$2" \
      REBOOT_TIMEOUT_SECONDS="${REBOOT_TIMEOUT_SECONDS:-5}" REBOOT_POLL_SECONDS=0 \
      bash "${SUBJECT}" >"${STUB_STATE}/out" 2>&1
  else
    PATH="${STUB_STATE}/bin:${PATH}" env -u STANDING_CLUSTER bash "${SUBJECT}" >"${STUB_STATE}/out" 2>&1
  fi
  rc=$?
  calls="$(cat "${STUB_STATE}/calls" 2>/dev/null || true)"
}

mutating='(delete|patch|uncordon|taint|uninstall|vmss restart)'

run_case aicr-h100-standing
if [[ "${rc}" -ne 0 ]] && ! grep -qE "${mutating}" <<<"${calls}"; then
  pass "refuses to run without STANDING_CLUSTER"
else
  flunk "ran without STANDING_CLUSTER (rc=${rc})"
fi

run_case some-other-cluster aicr-h100-standing
if [[ "${rc}" -ne 0 ]] && ! grep -qE "${mutating}" <<<"${calls}"; then
  pass "refuses a context that is not the standing cluster"
else
  flunk "reset a cluster other than STANDING_CLUSTER (rc=${rc})"
fi

run_case aicr-h100-standing aicr-h100-standing
if [[ "${rc}" -eq 0 ]]; then pass "resets the standing cluster"; else flunk "reset failed (rc=${rc}): $(cat "${STUB_STATE}/out")"; fi
if [[ "$(grep -c '^helm list -A -a -o json$' <<<"${calls}")" -eq 2 ]]; then
  pass "lists Helm releases in every state, before and after"
else
  flunk "helm list must use -a at both sites"
fi
if grep -qxF "az vmss restart --resource-group MC_rg --name aks-gpu-vmss --instance-ids 3 --output none" <<<"${calls}"; then
  pass "reboots the XID node through its scale-set instance"
else
  flunk "XID node not rebooted from its providerID"
fi
if grep -q 'patch node node1 --subresource=status.*"op":"remove","path":"/status/conditions/1"' <<<"${calls}"; then
  pass "removes the stale XID condition"
else
  flunk "stale XID condition not removed"
fi
untimed="$(grep '^kubectl ' <<<"${calls}" | grep -v -e '--request-timeout=' -e '^kubectl config ' -e '^kubectl wait ' || true)"
if [[ -z "${untimed}" ]]; then
  pass "every kubectl API call carries a request timeout"
else
  flunk "kubectl calls without --request-timeout: ${untimed}"
fi

HANG=1 REBOOT_TIMEOUT_SECONDS=0 run_case aicr-h100-standing aicr-h100-standing
if [[ "${rc}" -ne 0 ]]; then
  pass "fails closed when the XID node does not come back with a new boot ID"
else
  flunk "passed although the XID node never rebooted"
fi

exit "${fail}"
