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

# Unit tests for the workload CRs collect_cluster_debug puts in the bundle.
# Hermetic: kubectl is a stub that serves the CRDs named in STUB_CRDS.

set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/collect-debug-test.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT

mkdir -p "${WORK}/bin"
cat > "${WORK}/bin/kubectl" <<'STUB'
#!/bin/bash
if [[ "$1 $2" == "get crd" ]]; then
  [[ " ${STUB_CRDS} " == *" $3 "* ]]
  exit
fi
if [[ "$*" == "get jobsets.jobset.x-k8s.io -A -o json" ]]; then
  cat <<'JSON'
{"items": [{
  "metadata": {
    "name": "stuck", "namespace": "team-a", "finalizers": ["foregroundDeletion"],
    "deletionTimestamp": "2026-12-18T00:00:00Z", "ownerReferences": [{"kind": "TrainJob", "name": "stuck"}],
    "annotations": {"kubectl.kubernetes.io/last-applied-configuration": "env-must-not-appear"}
  },
  "spec": {"replicatedJobs": [{"template": {"env": [{"name": "TOKEN", "value": "env-must-not-appear"}]}}]},
  "status": {"terminalState": "Completed"}
}]}
JSON
  exit
fi
echo "stub: $*"
STUB
chmod +x "${WORK}/bin/kubectl"
export PATH="${WORK}/bin:${PATH}"

# shellcheck source=./collect-debug.sh
source "${SCRIPT_DIR}/collect-debug.sh"

fail=0
check() {
  local desc="$1" want="$2" got="$3"
  if [[ "${want}" != "${got}" ]]; then
    echo "FAIL: ${desc}: want '${want}', got '${got}'" >&2
    fail=1
  else
    echo "ok: ${desc}"
  fi
}

# collected <file> prints yes when the last bundle has a non-empty <file>.
collected() { [[ -s "${CLUSTER_DEBUG_DIR}/$1" ]] && echo yes || echo no; }

CLUSTER_DEBUG_DIR="${WORK}/training"
STUB_CRDS="trainjobs.trainer.kubeflow.org jobsets.jobset.x-k8s.io" collect_cluster_debug >/dev/null 2>&1
check "TrainJobs are collected" yes "$(collected cr-trainjobs.yaml)"
jobsets="$(cat "${CLUSTER_DEBUG_DIR}/cr-jobsets.json" 2>/dev/null)"
for want in '"namespace": "team-a"' '"deletionTimestamp": "2026-12-18T00:00:00Z"' foregroundDeletion \
  '"kind": "TrainJob"' '"terminalState": "Completed"'; do
  check "JobSet state is collected: ${want}" yes "$([[ "${jobsets}" == *"${want}"* ]] && echo yes || echo no)"
done
check "JobSet pod templates are not collected" no "$([[ "${jobsets}" == *env-must-not-appear* ]] && echo yes || echo no)"

CLUSTER_DEBUG_DIR="${WORK}/inference"
STUB_CRDS="dynamographdeployments.nvidia.com" collect_cluster_debug >/dev/null 2>&1
check "the sweep ran without the JobSet CRD" yes "$(collected cr-dynamographdeployments.yaml)"
check "JobSets are skipped when the CRD is absent" no "$(collected cr-jobsets.json)"

exit "${fail}"
