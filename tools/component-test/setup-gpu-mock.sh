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

# setup-gpu-mock.sh - Deploy nvml-mock DaemonSet for GPU simulation
#
# Usage:
#   ./setup-gpu-mock.sh
#   GPU_PROFILE=h100 GPU_COUNT=4 ./setup-gpu-mock.sh
#
# Deploys nvml-mock to simulate GPU hardware in Kind clusters.
# Tries OCI Helm chart first, falls back to kubectl apply with bundled manifest.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../.." && pwd)"

# Source common utilities
# shellcheck source=../common
. "${REPO_ROOT}/tools/common"

has_tools kubectl yq

SETTINGS="${REPO_ROOT}/.settings.yaml"

# The pinned digests identify the pinned versions only. Overriding a version
# drops its digest unless one is passed too, because the pinned digest would
# otherwise win and silently replace the requested tag. A repository override
# keeps the image digest: a mirror serves the same digest, and one that does
# not fails the pull instead of running something else. Set a digest variable
# to the empty string to pull by tag.
if [[ -z "${NVML_MOCK_IMAGE_DIGEST+set}" && -z "${NVML_MOCK_VERSION+set}" ]]; then
    NVML_MOCK_IMAGE_DIGEST=$(yq -r '.testing.component_test.nvml_mock_image_digest // ""' "$SETTINGS" 2>/dev/null)
fi
if [[ -z "${NVML_MOCK_CHART_DIGEST+set}" && -z "${NVML_MOCK_CHART_VERSION+set}" ]]; then
    NVML_MOCK_CHART_DIGEST=$(yq -r '.testing.component_test.nvml_mock_chart_digest // ""' "$SETTINGS" 2>/dev/null)
fi
NVML_MOCK_IMAGE_DIGEST="${NVML_MOCK_IMAGE_DIGEST:-}"
NVML_MOCK_CHART_DIGEST="${NVML_MOCK_CHART_DIGEST:-}"

NVML_MOCK_VERSION="${NVML_MOCK_VERSION:-$(yq -r '.testing.component_test.nvml_mock_version // "v0.1.0"' "$SETTINGS" 2>/dev/null)}"
NVML_MOCK_IMAGE="${NVML_MOCK_IMAGE:-$(yq -r '.testing.component_test.nvml_mock_image // "ghcr.io/nvidia/nvml-mock"' "$SETTINGS" 2>/dev/null)}"
NVML_MOCK_CHART="${NVML_MOCK_CHART:-$(yq -r '.testing.component_test.nvml_mock_chart // "ghcr.io/nvidia/k8s-test-infra/chart/nvml-mock"' "$SETTINGS" 2>/dev/null)}"
NVML_MOCK_CHART_VERSION="${NVML_MOCK_CHART_VERSION:-$(yq -r '.testing.component_test.nvml_mock_chart_version // "0.3.0"' "$SETTINGS" 2>/dev/null)}"
GPU_PROFILE="${GPU_PROFILE:-$(yq -r '.testing.component_test.default_gpu_profile // "a100"' "$SETTINGS" 2>/dev/null)}"
GPU_COUNT="${GPU_COUNT:-$(yq -r '.testing.component_test.default_gpu_count // 8' "$SETTINGS" 2>/dev/null)}"
MOCK_READY_TIMEOUT="${MOCK_READY_TIMEOUT:-300s}"
MANIFEST_FILE="${SCRIPT_DIR}/manifests/nvml-mock.yaml"

# Charts before 0.9.0 and the fallback manifest render the image as
# "<repository>:<tag>", so the digest rides on the tag: "<version>@<digest>" is
# a reference the runtime pulls by digest, and the version stays readable in
# the pod spec. The Helm path also sets image.digest, which 0.9.0 and later
# charts render instead of the tag.
NVML_MOCK_IMAGE_TAG="${NVML_MOCK_VERSION}${NVML_MOCK_IMAGE_DIGEST:+@${NVML_MOCK_IMAGE_DIGEST}}"

# Map GPU profile to the driver version the pinned chart reports for it
# (system.driver_version in its profiles/<name>.yaml). Revisit on a chart bump.
profile_to_driver_version() {
    case "$1" in
        vrnvl72) echo "615.71.09" ;;
        *) echo "580.65.06" ;;
    esac
}
# Only a requested version is forwarded to Helm; unset leaves the chart's
# profile default, which the mapping above mirrors for the log and the fallback.
DRIVER_VERSION_OVERRIDE="${DRIVER_VERSION:-}"
DRIVER_VERSION="${DRIVER_VERSION:-$(profile_to_driver_version "$GPU_PROFILE")}"

log_info "Setting up GPU mock: profile=${GPU_PROFILE}, count=${GPU_COUNT}, driver=${DRIVER_VERSION}"
log_info "Image: ${NVML_MOCK_IMAGE}:${NVML_MOCK_IMAGE_TAG}"

# Verify the mock staged what its consumers actually read.
#
# This previously looked for nvidia.com/gpu.present=true and only warned when
# it was absent. nvml-mock does not write node labels: that one comes from
# NFD/GFD, which this single-component harness never deploys, so the check
# could not pass on a passing run and could not fail on a broken one. It then
# printed "setup complete" either way.
#
# What nvml-mock does produce is the mock driver tree that the device plugin
# and GFD read through NVIDIA_DRIVER_ROOT, plus the NFD feature file. Assert
# both and fail closed: a DaemonSet that rolls out with nothing staged leaves
# a cluster reporting zero GPUs with no error anywhere. Called on the reuse
# path too, so an already-running but empty mock cannot pass unexamined.
verify_mock_staged() {
    log_info "Verifying nvml-mock staged the mock driver..."
    local mock_pod
    # A wildcard, not items[0]: indexing an empty list is a jsonpath error,
    # which set -e turns into a silent exit before the diagnostic below.
    mock_pod=$(kubectl get pods -n nvml-mock -l app.kubernetes.io/name=nvml-mock \
        -o jsonpath='{.items[*].metadata.name}')
    mock_pod="${mock_pod%% *}"
    if [[ -z "$mock_pod" ]]; then
        log_error "nvml-mock DaemonSet present but no pod matches app.kubernetes.io/name=nvml-mock"
        exit 1
    fi

    if ! kubectl exec -n nvml-mock "$mock_pod" -c node-agent -- \
        sh -c 'ls /host/var/lib/nvml-mock/driver/usr/lib*/libnvidia-ml.so.1' >/dev/null 2>&1; then
        log_error "mock libnvidia-ml.so.1 is not staged under /var/lib/nvml-mock/driver on the node."
        log_error "Consumers pointed at NVIDIA_DRIVER_ROOT would find no driver and advertise no GPUs."
        exit 1
    fi
    log_info "  mock driver staged: /var/lib/nvml-mock/driver/usr/lib*/libnvidia-ml.so.1"

    if ! kubectl exec -n nvml-mock "$mock_pod" -c node-agent -- \
        cat /host/etc/kubernetes/node-feature-discovery/features.d/nvml-mock.features >/dev/null 2>&1; then
        log_error "NFD feature file missing; NFD cannot derive the PCI vendor label."
        exit 1
    fi
    log_info "  NFD feature file written"

    # Node labels are NFD's to create, so report rather than assert.
    local gpu_nodes
    gpu_nodes=$(kubectl get nodes -l nvidia.com/gpu.present=true \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}' 2>/dev/null)
    if [[ -z "$gpu_nodes" ]]; then
        log_info "No node carries nvidia.com/gpu.present=true. Expected unless NFD and GFD are"
        log_info "deployed: nvml-mock supplies the feature file, they create the label."
    else
        log_info "Nodes labelled by NFD/GFD from the mock:"
        echo "$gpu_nodes" | while IFS= read -r line; do
            log_info "  $line"
        done
    fi
}

# Check if nvml-mock is already deployed and healthy
if kubectl get daemonset nvml-mock -n nvml-mock &>/dev/null; then
    desired=$(kubectl get daemonset nvml-mock -n nvml-mock -o jsonpath='{.status.desiredNumberScheduled}' 2>/dev/null || echo "0")
    ready=$(kubectl get daemonset nvml-mock -n nvml-mock -o jsonpath='{.status.numberReady}' 2>/dev/null || echo "0")
    if [[ "$desired" -gt 0 ]] && [[ "$ready" -eq "$desired" ]]; then
        log_info "nvml-mock DaemonSet already running (${ready}/${desired} ready)"
        verify_mock_staged
        exit 0
    fi
    log_info "nvml-mock exists but not fully ready, redeploying..."
    # Deleting only the DaemonSet leaves a Helm release registered, and the
    # `helm install` below then fails on the name and falls back to the
    # single-profile manifest. Same order as cleanup.sh.
    if command -v helm &>/dev/null && helm status nvml-mock -n nvml-mock &>/dev/null; then
        helm uninstall nvml-mock -n nvml-mock --wait 2>/dev/null || true
    else
        kubectl delete daemonset nvml-mock -n nvml-mock --ignore-not-found 2>/dev/null || true
    fi
fi

# Try Helm chart first (preferred when OCI chart is published)
deploy_via_helm() {
    if ! command -v helm &>/dev/null; then
        return 1
    fi

    # The chart lives at a different registry path from the image; see the
    # component_test block in .settings.yaml. The image IS forced here, by
    # digest when one is pinned: the chart's default is its appVersion tag,
    # which upstream can re-push, so pinning only the chart leaves what
    # actually runs unpinned. The repository is forced too, or a
    # mirror set through NVML_MOCK_IMAGE is logged here and never pulled.
    # A digest-pinned chart gets no --version: helm would re-resolve the tag
    # and fail on an upstream re-tag of a chart the digest already pins.
    local chart_ref="oci://${NVML_MOCK_CHART}"
    local -a version_args=()
    if [[ -n "$NVML_MOCK_CHART_DIGEST" ]]; then
        chart_ref+="@${NVML_MOCK_CHART_DIGEST}"
    else
        version_args=(--version "$NVML_MOCK_CHART_VERSION")
    fi
    local -a image_args=(--set image.tag="$NVML_MOCK_IMAGE_TAG")
    if [[ -n "$NVML_MOCK_IMAGE_DIGEST" ]]; then
        image_args+=(--set image.digest="$NVML_MOCK_IMAGE_DIGEST")
    fi
    local -a driver_args=()
    if [[ -n "$DRIVER_VERSION_OVERRIDE" ]]; then
        driver_args=(--set driverVersion="$DRIVER_VERSION_OVERRIDE")
    fi
    log_info "Attempting Helm install from: ${chart_ref} (version ${NVML_MOCK_CHART_VERSION})"

    local helm_err
    helm_err=$(mktemp)
    if helm install nvml-mock "$chart_ref" \
        ${version_args[@]+"${version_args[@]}"} \
        --namespace nvml-mock --create-namespace \
        --set gpu.profile="$GPU_PROFILE" \
        --set gpu.count="$GPU_COUNT" \
        --set image.repository="$NVML_MOCK_IMAGE" \
        "${image_args[@]}" \
        ${driver_args[@]+"${driver_args[@]}"} \
        --wait --timeout "$MOCK_READY_TIMEOUT" 2>"$helm_err"; then
        rm -f "$helm_err"
        return 0
    fi

    # Report why. Discarding this is what let a chart reference that could
    # never resolve look like "the chart is not published yet" for months.
    log_warning "Helm install failed, falling back to manifest. helm said:"
    sed 's/^/    /' "$helm_err" >&2
    rm -f "$helm_err"
    # Clean up partial Helm install
    helm uninstall nvml-mock -n nvml-mock 2>/dev/null || true
    return 1
}

# Fallback: deploy via kubectl with bundled manifest
deploy_via_manifest() {
    if [[ ! -f "$MANIFEST_FILE" ]]; then
        log_error "Fallback manifest not found: $MANIFEST_FILE"
        exit 1
    fi

    # The manifest is one rendering of the pinned chart for one GPU profile.
    # Deploying it for another profile would advertise GPUs nobody asked for,
    # and deploying it past a chart bump would stage a tree the verifier and
    # the pinned image no longer agree on, so either mismatch stops here.
    local manifest_chart manifest_digest manifest_profile
    manifest_chart=$(sed -n 's/^# nvml-mock-chart-version: //p' "$MANIFEST_FILE")
    manifest_digest=$(sed -n 's/^# nvml-mock-chart-digest: //p' "$MANIFEST_FILE")
    manifest_profile=$(sed -n 's/^# nvml-mock-profile: //p' "$MANIFEST_FILE")
    if [[ "$manifest_chart" != "$NVML_MOCK_CHART_VERSION" ]]; then
        log_error "Fallback manifest was rendered from nvml-mock chart ${manifest_chart:-<unknown>}, but ${NVML_MOCK_CHART_VERSION} is pinned."
        log_error "Regenerate it as its header describes."
        exit 1
    fi
    if [[ -n "$NVML_MOCK_CHART_DIGEST" && "$manifest_digest" != "$NVML_MOCK_CHART_DIGEST" ]]; then
        log_error "Fallback manifest was rendered from nvml-mock chart digest ${manifest_digest:-<unknown>}, but ${NVML_MOCK_CHART_DIGEST} is pinned."
        log_error "Regenerate it as its header describes."
        exit 1
    fi
    if [[ "$manifest_profile" != "$GPU_PROFILE" ]]; then
        log_error "Fallback manifest serves GPU profile ${manifest_profile:-<unknown>} only, not ${GPU_PROFILE}."
        log_error "Install helm to use another profile."
        exit 1
    fi

    log_info "Deploying nvml-mock via manifest: $MANIFEST_FILE"

    # Substitute placeholders in manifest
    sed \
        -e "s|NVML_MOCK_IMAGE_PLACEHOLDER|${NVML_MOCK_IMAGE}|g" \
        -e "s|NVML_MOCK_VERSION_PLACEHOLDER|${NVML_MOCK_IMAGE_TAG}|g" \
        -e "s|GPU_COUNT_PLACEHOLDER|${GPU_COUNT}|g" \
        -e "s|DRIVER_VERSION_PLACEHOLDER|${DRIVER_VERSION}|g" \
        "$MANIFEST_FILE" | kubectl apply -n nvml-mock -f -
}

# Try Helm, fall back to manifest
if ! deploy_via_helm; then
    deploy_via_manifest
fi

# Wait for DaemonSet readiness
log_info "Waiting for nvml-mock DaemonSet to be ready (timeout: ${MOCK_READY_TIMEOUT})..."
kubectl rollout status daemonset/nvml-mock -n nvml-mock --timeout="$MOCK_READY_TIMEOUT"

verify_mock_staged

log_info "GPU mock setup complete"
