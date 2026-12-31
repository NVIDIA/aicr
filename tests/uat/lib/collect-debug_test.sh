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

# Unit tests for the custom resources the debug collector puts in the bundle.
# Hermetic: kubectl is a stub that serves the CRDs named in STUB_CRDS and the
# objects in ${STUB_OBJECTS}/<resource>.json.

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
# Either output format gets the whole object, so a dump that skips the filter leaks.
if [[ "$1 $3 $4" == "get -A -o" && -f "${STUB_OBJECTS}/$2.json" ]]; then
  cat "${STUB_OBJECTS}/$2.json"
  exit
fi
echo "stub: $*"
STUB
chmod +x "${WORK}/bin/kubectl"
export PATH="${WORK}/bin:${PATH}"

export STUB_OBJECTS="${WORK}/objects"
mkdir -p "${STUB_OBJECTS}"

# serve <resource> <apiVersion> <kind> <spec> [<status>] adds one object, named
# after its kind, to what the stub returns for <resource>. The metadata fields
# that can repeat the spec carry the marker.
serve() {
  jq -n --arg v "$2" --arg k "$3" --argjson spec "$4" --argjson status "${5:-null}" '{items: [{
    apiVersion: $v, kind: $k,
    metadata: {
      name: ("kept-" + $k), namespace: "team-a", labels: {app: "kept-label"},
      finalizers: ["foregroundDeletion"], deletionTimestamp: "2026-12-18T00:00:00Z",
      ownerReferences: [{kind: "TrainJob", name: "owner"}],
      annotations: {"kubectl.kubernetes.io/last-applied-configuration": "must-not-appear"},
      managedFields: [{manager: "must-not-appear"}]
    },
    spec: ($spec + {fieldAddedLater: "must-not-appear"}), status: $status}]}' > "${STUB_OBJECTS}/$1.json"
}

ENV='"env": [{"name": "TOKEN", "value": "must-not-appear"}]'
# A pod spec with the marker everywhere a literal can sit.
POD='{
  "nodeSelector": {"pool": "kept-pool"}, "tolerations": [{"key": "kept-taint", "operator": "Exists"}],
  "volumes": [{"name": "v", "csi": {"driver": "d", "volumeAttributes": {"token": "must-not-appear"}}}],
  "initContainers": [{"name": "kept-init", '"${ENV}"'}],
  "containers": [{
    "name": "main", "image": "kept-image", "resources": {"limits": {"nvidia.com/gpu": "kept-gpus"}},
    "command": ["sh", "-c", "must-not-appear"], "args": ["--token=must-not-appear"], '"${ENV}"',
    "livenessProbe": {"httpGet": {"httpHeaders": [{"name": "Authorization", "value": "must-not-appear"}]}}
  }]}'
NODEWRIGHT='{"runtimeRequired": true, "packages": {"kept-package": {
  "version": "kept-version", "image": "kept-image", "interrupt": {"type": "kept-interrupt"},
  "dependsOn": {"kept-dependency": "1"}, '"${ENV}"',
  "configMap": {"intent": "kept-intent", "apply.sh": "must-not-appear"}}}}'

serve nodewrights.nodewright.nvidia.com nodewright.nvidia.com/v1alpha1 NodeWright "${NODEWRIGHT}" \
  '{"status": "in_progress", "nodeState": {"kept-node": {"kept-package|1": {"stage": "kept-stage"}}}}'
serve skyhooks.skyhook.nvidia.com skyhook.nvidia.com/v1alpha1 Skyhook "${NODEWRIGHT}" '{"status": "kept-status"}'
serve clusterpolicies.nvidia.com nvidia.com/v1 ClusterPolicy '{
  "driver": {"enabled": false, "version": "kept-version", "rdma": {"useHostMofed": "kept-rdma"},
    "args": ["must-not-appear"], "manager": {'"${ENV}"'}, '"${ENV}"'},
  "toolkit": {"installDir": "kept-dir", '"${ENV}"'},
  "operator": {"defaultRuntime": "kept-runtime", "annotations": {"a": "must-not-appear"}},
  "daemonsets": {"tolerations": [{"key": "kept-taint"}], "annotations": {"a": "must-not-appear"}},
  "sectionAddedLater": {"image": "must-not-appear"}
}' '{"state": "kept-status"}'
serve nodefeatures.nfd.k8s-sigs.io nfd.k8s-sigs.io/v1alpha1 NodeFeature '{
  "labels": {"feature": "kept-feature"}, "features": {
    "attributes": {"local.feature": {"elements": {"token": "must-not-appear"}}},
    "instances": {"pci.device": {"elements": [{"attributes": {"vendor": "kept-vendor"}}]},
      "local.x": {"elements": [{"attributes": {"token": "must-not-appear"}}]}}}}'
serve resourceslices.resource.k8s.io resource.k8s.io/v1 ResourceSlice \
  '{"driver": "kept-driver", "nodeName": "kept-node", "pool": {"name": "kept-pool"}, "devices": [{"name": "kept-device"}]}'
serve deviceclasses.resource.k8s.io resource.k8s.io/v1 DeviceClass '{
  "selectors": [{"cel": {"expression": "kept-selector"}}],
  "config": [{"opaque": {"driver": "d", "parameters": {"token": "must-not-appear"}}}]}'
serve trainjobs.trainer.kubeflow.org trainer.kubeflow.org/v1alpha1 TrainJob '{
  "runtimeRef": {"name": "kept-runtime"}, "suspend": false,
  "initializer": {"dataset": {"storageUri": "https://user:must-not-appear@host/", '"${ENV}"'}},
  "trainer": {"image": "kept-image", "numNodes": 2, "resourcesPerNode": {"limits": {"gpu": "kept-gpus"}},
    "command": ["must-not-appear"], "args": ["must-not-appear"], '"${ENV}"'},
  "runtimePatches": [{"trainingRuntimeSpec": {"template": {"spec": {"replicatedJobs": [
    {"template": {"spec": {"template": {"spec": '"${POD}"'}}}}]}}}}]
}' '{"jobsStatus": [{"name": "kept-status"}]}'
serve dynamographdeployments.nvidia.com nvidia.com/v1beta1 DynamoGraphDeployment '{
  "backendFramework": "kept-backend", "annotations": {"a": "must-not-appear"}, '"${ENV}"',
  "components": [{"name": "kept-component", "type": "worker", "replicas": 2, "podTemplate": {
    "metadata": {"annotations": {"a": "must-not-appear"}}, "spec": '"${POD}"'}}]
}' '{"state": "kept-status"}'
serve nodesets.slinky.slurm.net slinky.slurm.net/v1beta1 NodeSet '{
  "controllerRef": {"name": "kept-controller"}, "replicas": 2, "extraConf": "must-not-appear",
  "partition": {"enabled": true, "config": "must-not-appear"}, "ssh": {"extraSshdConfig": "must-not-appear"},
  "slurmd": {"image": "kept-slurmd", "args": ["must-not-appear"], '"${ENV}"'},
  "logfile": {'"${ENV}"'}, "template": {"spec": '"${POD}"'}
}' '{"readyReplicas": 1, "selector": "kept-status"}'
serve jobsets.jobset.x-k8s.io jobset.x-k8s.io/v1alpha2 JobSet \
  '{"replicatedJobs": [{"template": {"spec": {"template": {"spec": '"${POD}"'}}}}]}' '{"terminalState": "Completed"}'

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

# has <file> <text> prints yes when <text> is in <file> of the last bundle.
has() { grep -qF -- "$2" "${CLUSTER_DEBUG_DIR}/$1" 2>/dev/null && echo yes || echo no; }

# leaked prints the bundle files, and the step log, that hold the marker. The
# match is on its start: jq shortens values in its errors.
leaked() { grep -rl must-not "${CLUSTER_DEBUG_DIR}" "${CLUSTER_DEBUG_DIR}.log"; }

CLUSTER_DEBUG_DIR="${WORK}/all"
crds="jobsets.jobset.x-k8s.io"
for platform in $(platform_workload_platforms); do crds+=" $(platform_workload_crd "${platform}")"; done
STUB_CRDS="${crds}" collect_cluster_debug >"${CLUSTER_DEBUG_DIR}.log" 2>&1
capture_skyhook_snapshot test >>"${CLUSTER_DEBUG_DIR}.log" 2>&1
check "no literal value reaches the bundle or the step log" "" "$(leaked)"

while read -r file wants; do
  for want in ${wants}; do
    check "${file} keeps ${want}" yes "$(has "${file}" "${want}")"
  done
done <<'EOF'
cr-nodewrights.yaml kept-NodeWright kept-label kept-package kept-version kept-image kept-interrupt kept-dependency kept-intent runtimeRequired in_progress kept-node kept-stage
cr-skyhooks.yaml kept-Skyhook kept-package kept-intent kept-status
skyhook-at-failure-test.txt kept-NodeWright kept-Skyhook in_progress kept-stage
cr-clusterpolicies.yaml kept-ClusterPolicy enabled kept-version kept-rdma kept-dir kept-runtime kept-taint kept-status
cr-nodefeatures.yaml kept-NodeFeature kept-feature kept-vendor
cr-resourceslices.yaml kept-ResourceSlice kept-driver kept-node kept-pool kept-device
cr-deviceclasses.yaml kept-DeviceClass kept-selector
cr-trainjobs.yaml kept-TrainJob kept-runtime suspend kept-image numNodes kept-gpus kept-status
cr-dynamographdeployments.yaml kept-DynamoGraphDeployment kept-backend kept-component replicas kept-pool kept-taint kept-init kept-image kept-gpus kept-status
cr-nodesets.yaml kept-NodeSet kept-controller replicas kept-slurmd kept-pool kept-taint kept-image kept-status readyReplicas
cr-jobsets.txt kept-JobSet team-a 2026-12-18T00:00:00Z foregroundDeletion TrainJob Completed
EOF

# A spec, or a whole list, that the filter cannot read is withheld without ending
# the collection. jq quotes the offending value in its errors.
CLUSTER_DEBUG_DIR="${WORK}/broken"
nodewrights="${STUB_OBJECTS}/nodewrights.nodewright.nvidia.com.json"
jq '.items = [(.items[0] | .spec.packages = "must-not-appear"), .items[0]]' "${nodewrights}" > "${WORK}/broken.json"
mv "${WORK}/broken.json" "${nodewrights}"
echo '{"items": "must-not-appear"}' > "${STUB_OBJECTS}/skyhooks.skyhook.nvidia.com.json"
STUB_CRDS="" collect_cluster_debug >"${CLUSTER_DEBUG_DIR}.log" 2>&1
check "a failed projection does not leak" "" "$(leaked)"
check "an unreadable spec is reported" yes "$(has cr-nodewrights.yaml "withheld: unexpected shape")"
check "the next object is still collected" yes "$(has cr-nodewrights.yaml kept-package)"
check "an unreadable list is reported" yes "$(has cr-skyhooks.yaml "the raw objects are withheld")"
check "the next resource is still collected" yes "$(has cr-clusterpolicies.yaml kept-status)"
check "a workload CR is skipped when its CRD is absent" no "$(collected cr-trainjobs.yaml)"
check "JobSets are skipped when the CRD is absent" no "$(collected cr-jobsets.txt)"

exit "${fail}"
