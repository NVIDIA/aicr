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

# Run on a disposable Kind cluster with the Argo CD chart from .settings.yaml
# installed in argocd. Pass the built AICR binary and the test kubeconfig.
# PREREQUISITES: Bash 4.4+, kubectl, helm, yq, jq, git, shasum.
set -euo pipefail
shopt -s inherit_errexit

aicr="$(cd "$(dirname "${1:?usage: run.sh AICR_BIN KUBECONFIG}")" && pwd)/$(basename "$1")"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
export KUBECONFIG="${2:?pass the disposable Kind kubeconfig}"
for tool in kubectl helm yq jq git shasum; do
  if ! command -v "$tool" >/dev/null; then
    printf 'Required tool not found: %s\n' "$tool" >&2
    exit 1
  fi
done
if [[ "$(kubectl config current-context)" != kind-* ]]; then
  printf 'The test kubeconfig must select a disposable Kind context\n' >&2
  exit 1
fi
kubectl -n argocd rollout status deployment/argocd-repo-server --timeout=120s
kubectl -n argocd rollout status statefulset/argocd-application-controller --timeout=120s
if ! kubectl -n argocd get statefulset argocd-application-controller -o json |
  jq -e 'any(.spec.template.spec.containers[]; .name == "application-controller" and (.image | test(":v3\\.6\\.")))' >/dev/null; then
  printf 'This regression test requires Argo CD 3.6.x\n' >&2
  exit 1
fi

work="$(mktemp -d)"
export TEST_NS="aicr-gate-e2e-$$"
export TEST_IMAGE="docker.io/library/python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7"
export REPO_URL="http://git.${TEST_NS}.svc.cluster.local:8000/gates.git"
deployers=(argocd argocd-helm)
namespace_created=false
cleanup() {
  local status=$?
  if [[ "$namespace_created" == true ]]; then
    if ((status != 0)); then
      kubectl -n argocd get application -l "aicr-test=${TEST_NS}" -o yaml >&2 || true
      kubectl -n "$TEST_NS" get jobs,pods >&2 || true
    fi
    kubectl -n argocd delete application -l "aicr-test=${TEST_NS}" --ignore-not-found --wait=false || true
    kubectl delete namespace "$TEST_NS" --ignore-not-found --wait=false || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT

criteria=(--service eks --accelerator h100 --os ubuntu --intent training)
"$aicr" recipe "${criteria[@]}" -o "$work/recipe.yaml"
stock_test="$root/recipes/components/gpu-operator/readiness.yaml"
catalog="$work/catalog"
replacement_test="$catalog/components/gpu-operator/readiness.yaml"
mkdir -p "$(dirname "$replacement_test")"
printf 'apiVersion: aicr.run/v1beta1\nkind: ComponentRegistry\ncomponents: []\n' > "$catalog/registry.yaml"
yq eval '.metadata.name = "gpu-operator-readiness-upgraded"' "$stock_test" > "$replacement_test"
"$aicr" recipe "${criteria[@]}" --data "$catalog" -o "$work/payload-recipe.yaml"
stock_digest="$(shasum -a 256 < "$stock_test")"
replacement_digest="$(shasum -a 256 < "$replacement_test")"
stock_digest="${stock_digest%% *}"
replacement_digest="${replacement_digest%% *}"
[[ "$stock_digest" != "$replacement_digest" ]]

git init -q "$work/source"
git -C "$work/source" config user.name "AICR test"
git -C "$work/source" config user.email "aicr-test@example.invalid"

# Keep the generated Job, volume and Application policy. The stub checks that
# the mounted bytes match the source test without GPU hardware or the gate image.
render_gate() {
  local bundle="$1" variant="$2" mode="$3" digest="$4"
  local folder
  folder="$(printf '%s\n' "$bundle"/*-gpu-operator-readiness/)"
  [[ -d "$folder" ]]
  local -a values=()
  if [[ "$mode" == broken || "$mode" == fixed || "$mode" == payload ]]; then
    values=(--set 'operator.nodeSelector.kubernetes\.io/os=linux')
  fi
  helm template readiness "$folder" --namespace "$TEST_NS" "${values[@]}" |
    MODE="$mode" VARIANT="$variant" TEST_DIGEST="$digest" yq eval '
      select(.kind == "Job" or .kind == "ConfigMap") |
      .metadata.namespace = strenv(TEST_NS) |
      .metadata.name = strenv(VARIANT) + "-" + .metadata.name |
      with(select(.kind == "Job");
        .spec.template.spec.containers[0].image = strenv(TEST_IMAGE) |
        .spec.template.spec.containers[0].command = ["python", "-c",
          "import hashlib, pathlib, sys; actual = hashlib.sha256(pathlib.Path(\"/bundle/gpu-operator.yaml\").read_bytes()).hexdigest(); assert actual == sys.argv[1], actual",
          strenv(TEST_DIGEST)] |
        del(.spec.template.spec.containers[0].args) |
        .spec.template.spec.serviceAccountName = "default" |
        .spec.template.spec.volumes[0].configMap.name = strenv(VARIANT) + "-" + .spec.template.spec.volumes[0].configMap.name) |
      with(select(strenv(MODE) == "legacy" or strenv(MODE) == "broken");
        with(select(.kind == "Job");
          .metadata.name = strenv(VARIANT) + "-gpu-operator-readiness-gate" |
          .spec.template.spec.volumes[0].configMap.name = strenv(VARIANT) + "-gpu-operator-readiness-bundle" |
          .metadata.annotations."argocd.argoproj.io/sync-options" = "Replace=true,Force=true") |
        with(select(.kind == "ConfigMap");
          .metadata.name = strenv(VARIANT) + "-gpu-operator-readiness-bundle" |
          .data."gpu-operator.yaml" = (.binaryData."gpu-operator.yaml" | @base64d) |
          del(.immutable, .binaryData)))
    ' -
}

for variant in "${deployers[@]}"; do
  "$aicr" bundle -r "$work/recipe.yaml" -o "$work/$variant" --deployer "$variant" --readiness-hooks
  "$aicr" bundle -r "$work/payload-recipe.yaml" --data "$catalog" -o "$work/payload-$variant" \
    --deployer "$variant" --readiness-hooks
  mkdir -p "$work/source/$variant"
  if [[ "$variant" == argocd ]]; then
    yq eval '.' "$work/$variant"/*-gpu-operator-readiness/application.yaml > "$work/$variant-app.yaml"
  else
    helm template aicr "$work/$variant" --set "repoURL=oci://example.invalid/aicr" |
      yq eval 'select(.kind == "Application" and .metadata.name == "gpu-operator-readiness")' - > "$work/$variant-app.yaml"
  fi
done

commit() {
  local mode="$1" variant prefix="" digest="$stock_digest"
  if [[ "$mode" == payload ]]; then
    prefix="payload-"
    digest="$replacement_digest"
  fi
  if [[ "$mode" != unchanged ]]; then
    for variant in "${deployers[@]}"; do
      render_gate "$work/$prefix$variant" "$variant" "$mode" "$digest" > "$work/source/$variant/gate.yaml"
      yq -e 'select(.kind == "Job") | .metadata.name' "$work/source/$variant/gate.yaml" >/dev/null
      yq -e 'select(.kind == "ConfigMap") | .metadata.name' "$work/source/$variant/gate.yaml" >/dev/null
    done
  fi
  git -C "$work/source" add .
  git -C "$work/source" -c commit.gpgsign=false commit -qm "$mode" --allow-empty
  git -C "$work/source" rev-parse HEAD
}

legacy="$(commit legacy)"
broken="$(commit broken)"
migrated="$(commit migrated)"
fixed="$(commit fixed)"
payload="$(commit payload)"
unchanged="$(commit unchanged)"
git clone -q --bare "$work/source" "$work/gates.git"
git -C "$work/gates.git" update-server-info
tar -C "$work" -cf "$work/repo.tar" gates.git

kubectl create namespace "$TEST_NS"
namespace_created=true
kubectl -n "$TEST_NS" create configmap git-data --from-file="$work/repo.tar"
kubectl -n "$TEST_NS" run git --image="$TEST_IMAGE" --port=8000 --overrides='{
  "spec":{"volumes":[{"name":"repo","configMap":{"name":"git-data"}}],
  "containers":[{"name":"git","image":"'"$TEST_IMAGE"'","ports":[{"containerPort":8000}],
  "volumeMounts":[{"name":"repo","mountPath":"/repo","readOnly":true}],
  "command":["/bin/sh","-ec","tar -xf /repo/repo.tar -C /tmp && exec python -m http.server 8000 --directory /tmp"]}]}
}'
kubectl -n "$TEST_NS" expose pod git --port=8000
kubectl -n "$TEST_NS" wait --for=condition=Ready pod/git --timeout=120s

apply_revision() {
  VARIANT="$1" REVISION="$2" yq eval '
    .metadata.name = strenv(TEST_NS) + "-" + strenv(VARIANT) |
    .metadata.labels."aicr-test" = strenv(TEST_NS) |
    .spec.destination.namespace = strenv(TEST_NS) |
    .spec.source = {"repoURL": strenv(REPO_URL), "targetRevision": strenv(REVISION), "path": strenv(VARIANT)}
  ' "$work/$1-app.yaml" | kubectl apply -f -
}

wait_healthy() {
  kubectl -n argocd wait \
    --for="jsonpath={.status.sync.revision}=$2" \
    --for='jsonpath={.status.sync.status}=Synced' \
    --for='jsonpath={.status.health.status}=Healthy' \
    "application/$1" --timeout=120s
}

sync_again() {
  local app="$1" revision="$2" initiator="aicr-readiness-e2e"
  # Argo CD clears .operation when a running sync finishes, which would drop
  # the request below, so wait for the last sync to succeed first.
  kubectl -n argocd wait --for='jsonpath={.status.operationState.phase}=Succeeded' \
    "application/$app" --timeout=120s
  kubectl -n argocd patch "application/$app" --type=merge --patch "$(
    jq -cn --arg revision "$revision" --arg username "$initiator" \
      '{operation:{initiatedBy:{username:$username},sync:{revision:$revision,prune:true}}}'
  )"
  kubectl -n argocd wait \
    --for="jsonpath={.status.operationState.operation.initiatedBy.username}=$initiator" \
    --for="jsonpath={.status.operationState.syncResult.revision}=$revision" \
    --for='jsonpath={.status.operationState.phase}=Succeeded' \
    "application/$app" --timeout=120s
}

gate_name() {
  local revision="$1" variant="$2" kind="$3"
  git -C "$work/source" show "${revision}:${variant}/gate.yaml" |
    KIND="$kind" yq -er 'select(.kind == strenv(KIND)) | .metadata.name' -
}

job_config() {
  kubectl -n "$TEST_NS" get "job/$1" -o jsonpath='{.spec.template.spec.volumes[0].configMap.name}'
}

immutable_uid() {
  kubectl -n "$TEST_NS" get "configmap/$1" -o json |
    jq -er 'select(.immutable == true) | .metadata.uid'
}

for variant in "${deployers[@]}"; do
  app="${TEST_NS}-${variant}"
  old_job="${variant}-gpu-operator-readiness-gate"
  old_config="${variant}-gpu-operator-readiness-bundle"
  migrated_job="$(gate_name "$migrated" "$variant" Job)"
  fixed_job="$(gate_name "$fixed" "$variant" Job)"
  payload_job="$(gate_name "$payload" "$variant" Job)"
  stock_config="$(gate_name "$migrated" "$variant" ConfigMap)"
  payload_config="$(gate_name "$payload" "$variant" ConfigMap)"
  [[ "$old_job" != "$migrated_job" && "$migrated_job" != "$fixed_job" && "$fixed_job" != "$payload_job" ]]
  [[ "$stock_config" == "$(gate_name "$fixed" "$variant" ConfigMap)" && "$stock_config" != "$payload_config" ]]

  apply_revision "$variant" "$legacy"
  wait_healthy "$app" "$legacy"
  kubectl -n "$TEST_NS" wait --for=condition=Complete "job/$old_job" --timeout=120s

  apply_revision "$variant" "$broken"
  kubectl -n argocd wait --for='jsonpath={.status.conditions[?(@.type=="ComparisonError")].type}=ComparisonError' \
    "application/$app" --timeout=120s
  kubectl -n argocd get "application/$app" -o json |
    jq -e '.status.conditions[] | select(.type == "ComparisonError") | .message | contains("field is immutable")' >/dev/null

  apply_revision "$variant" "$migrated"
  wait_healthy "$app" "$migrated"
  kubectl -n "$TEST_NS" wait --for=delete "job/$old_job" --timeout=120s
  kubectl -n "$TEST_NS" wait --for=delete "configmap/$old_config" --timeout=120s
  kubectl -n "$TEST_NS" wait --for=condition=Complete "job/$migrated_job" --timeout=120s
  [[ "$(job_config "$migrated_job")" == "$stock_config" ]]
  stock_uid="$(immutable_uid "$stock_config")"

  apply_revision "$variant" "$fixed"
  wait_healthy "$app" "$fixed"
  kubectl -n "$TEST_NS" wait --for=delete "job/$migrated_job" --timeout=120s
  kubectl -n "$TEST_NS" wait --for=condition=Complete "job/$fixed_job" --timeout=120s
  [[ "$(job_config "$fixed_job")" == "$stock_config" && "$(immutable_uid "$stock_config")" == "$stock_uid" ]]

  apply_revision "$variant" "$payload"
  wait_healthy "$app" "$payload"
  kubectl -n "$TEST_NS" wait --for=delete "job/$fixed_job" --timeout=120s
  kubectl -n "$TEST_NS" wait --for=delete "configmap/$stock_config" --timeout=120s
  kubectl -n "$TEST_NS" wait --for=condition=Complete "job/$payload_job" --timeout=120s
  [[ "$(job_config "$payload_job")" == "$payload_config" ]]
  payload_uid="$(immutable_uid "$payload_config")"
  identity="$(kubectl -n "$TEST_NS" get "job/$payload_job" -o jsonpath='{.metadata.uid}:{.status.succeeded}')"

  apply_revision "$variant" "$unchanged"
  wait_healthy "$app" "$unchanged"
  sync_again "$app" "$unchanged"
  [[ "$identity" == "$(kubectl -n "$TEST_NS" get "job/$payload_job" -o jsonpath='{.metadata.uid}:{.status.succeeded}')" ]]
  [[ "$(immutable_uid "$payload_config")" == "$payload_uid" ]]
  printf '%s: reproduced immutable Job failure, verified placement reuse and upgraded payload, explicit resync kept both objects\n' "$variant"
done
