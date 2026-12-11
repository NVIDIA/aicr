#!/usr/bin/env bash
# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0

# Unit harness for lib/deployer-map.sh (matrix deployer -> aicr --deployer).
# Run directly: bash kwok/scripts/lib/deployer-map_test.sh
# Wired into CI by the kwok-recipes "KWOK Script Tests" job.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/../../.." && pwd)"
# Resolve the subject SCRIPT_DIR-relative, never a deployed copy.
# shellcheck source=deployer-map.sh
source "${SCRIPT_DIR}/deployer-map.sh"

fails=0
check() { # <name> <want_rc> <want_stdout> <got_rc> <got_stdout>
    local name="$1" want_rc="$2" want_out="$3" got_rc="$4" got_out="$5"
    if [[ "${got_rc}" == "${want_rc}" && "${got_out}" == "${want_out}" ]]; then
        echo "PASS: ${name}"
    else
        echo "FAIL: ${name} (want rc=${want_rc} out='${want_out}'; got rc=${got_rc} out='${got_out}')"
        fails=$((fails + 1))
    fi
}

# 1-6. Every matrix deployer maps to the aicr deployer that installed it.
# argocd-helm-oci is the case no prefix rule gets right.
for pair in \
    "helm:helm" \
    "argocd-oci:argocd" \
    "argocd-git:argocd" \
    "argocd-helm-oci:argocd-helm" \
    "flux-oci:flux" \
    "flux-git:flux"; do
    matrix="${pair%%:*}"
    want="${pair##*:}"
    out=$(aicr_deployer_for "${matrix}" 2>/dev/null); rc=$?
    check "maps-${matrix}" 0 "${want}" "${rc}" "${out}"
done

# 7-9. An unmapped, empty, or absent name fails closed with empty stdout.
# A caller that used the output anyway would pass aicr a deployer whose
# release naming matches nothing, and get a report claiming a bare cluster.
out=$(aicr_deployer_for "flux-tarball" 2>/dev/null); rc=$?
check "unmapped-fails-closed" 1 "" "${rc}" "${out}"
out=$(aicr_deployer_for "" 2>/dev/null); rc=$?
check "empty-fails-closed" 1 "" "${rc}" "${out}"
out=$(aicr_deployer_for 2>/dev/null); rc=$?
check "missing-arg-fails-closed" 1 "" "${rc}" "${out}"

# 10. Domain coverage: the table must answer for exactly the deployers the
# matrix dispatches. The workflow's `deployers=` JSON array is the single
# source of truth for that list (kwok-recipes.yaml, "Classify recipes into
# tiers"); a new lane added there without a mapping here would run
# upgrade-check with no deployer and abort mid-lane.
workflow="${REPO_ROOT}/.github/workflows/kwok-recipes.yaml"
matrix_deployers=$(sed -n "s/^[[:space:]]*deployers='\(\[.*\]\)'[[:space:]]*$/\1/p" "${workflow}" \
    | head -1 | tr -d '[]"' | tr ',' '\n' | sed '/^$/d' | sort)
if [[ -z "${matrix_deployers}" ]]; then
    echo "FAIL: could not read the deployers list from ${workflow}"
    fails=$((fails + 1))
else
    unmapped=""
    while IFS= read -r matrix; do
        if ! aicr_deployer_for "${matrix}" >/dev/null 2>&1; then
            unmapped="${unmapped}${matrix} "
        fi
    done <<< "${matrix_deployers}"
    check "workflow-matrix-fully-mapped" 0 "" 0 "${unmapped% }"
fi

# 11. Range validity: every value the table prints must be a deployer aicr
# accepts. pkg/bundler/config/config.go is where that set is declared, so
# read it there rather than restating it; a renamed DeployerType constant
# has to fail here, not on a live matrix cell.
config="${REPO_ROOT}/pkg/bundler/config/config.go"
aicr_deployers=$(sed -n 's/^[[:space:]]*Deployer[A-Za-z]* DeployerType = "\([a-z-]*\)".*$/\1/p' "${config}" | sort -u)
if [[ -z "${aicr_deployers}" ]]; then
    echo "FAIL: could not read the DeployerType constants from ${config}"
    fails=$((fails + 1))
else
    unknown=""
    while IFS= read -r matrix; do
        mapped=$(aicr_deployer_for "${matrix}" 2>/dev/null) || continue
        if ! grep -qx -- "${mapped}" <<< "${aicr_deployers}"; then
            unknown="${unknown}${matrix}->${mapped} "
        fi
    done <<< "${matrix_deployers}"
    check "mapped-values-are-aicr-deployers" 0 "" 0 "${unknown% }"
fi

# 12-15. Route selection over the workflow's own deployers list: for each
# group a .settings.yaml pin can select, exactly these cells run. `kwok`
# runs every cell; the -git, argocd- and flux- groups run their family.
selected_for() { # <groups-json>
    local d out=""
    while IFS= read -r d; do
        if kwok_cell_selected "${d}" "$1"; then out="${out}${d} "; fi
    done <<< "${matrix_deployers}"
    echo "${out% }"
}
check "route-kwok-runs-every-cell" 0 \
    "$(tr '\n' ' ' <<< "${matrix_deployers}" | sed 's/ $//')" 0 "$(selected_for '["kwok"]')"
check "route-kwok-git" 0 "argocd-git flux-git" 0 "$(selected_for '["kwok-git"]')"
check "route-kwok-argocd" 0 "argocd-git argocd-helm-oci argocd-oci" 0 "$(selected_for '["kwok-argocd"]')"
check "route-kwok-flux" 0 "flux-git flux-oci" 0 "$(selected_for '["kwok-flux"]')"

# 16-17. A group no KWOK cell reads, or none at all, runs no cell.
check "route-other-group-runs-none" 0 "" 0 "$(selected_for '["operator"]')"
check "route-no-group-runs-none" 0 "" 0 "$(selected_for '[]')"

# 18-21. Anything but a JSON array of groups, or an empty deployer, is an
# error (2), never "not selected" (1): a caller that skipped on it would
# report the cell as passed without running it.
for case in "not-json:helm:groups" "object:helm:{}" "empty-input:helm:" "empty-deployer::[\"kwok\"]"; do
    name="${case%%:*}"; rest="${case#*:}"; d="${rest%%:*}"; g="${rest#*:}"
    kwok_cell_selected "${d}" "${g}" 2>/dev/null; rc=$?
    check "route-error-${name}" 0 2 0 "${rc}"
done

# 22-29. Each workflow's own gate, extracted with yq and run verbatim, on
# groups that make kwok_cell_selected return 0, 1 and 2. This tests the case
# arms that act on its rc, and fails if a gate stops calling it.
command -v yq >/dev/null 2>&1 || { echo "FAIL: yq is required to extract the workflow gates"; exit 1; }
WORK="$(mktemp -d)" || { echo "FAIL: could not create a temporary directory"; exit 1; }
trap 'rm -rf "${WORK}"' EXIT

extract() { # <workflow> <yq step selector> <dest>
    yq -r "$2" "${REPO_ROOT}/.github/workflows/$1" > "$3" 2>/dev/null
    if [[ ! -s "$3" || "$(cat "$3")" == "null" ]] || ! grep -q '^[^#]*kwok_cell_selected' "$3"; then
        echo "FAIL: could not extract the route gate from $1 (renamed or removed?)"
        exit 1
    fi
}

# kwok-recipes: the Routing block of the discover step, which filters the
# Tier 1 pairs and drops Tier 2.
extract kwok-recipes.yaml \
    '.jobs.discover.steps[] | select(.name == "Classify recipes into tiers") | .run' "${WORK}/discover.sh"
sed -n '/# --- Routing (#4281) ---/,/# --- Output ---/p' "${WORK}/discover.sh" > "${WORK}/recipes-gate.sh"
# shellcheck disable=SC2016 # expanded by the extracted script, not here
echo 'echo "tier1=$(jq -c "[.[].deployer]" <<<"${tier1_pairs}") tier2=${tier2_pairs}"' >> "${WORK}/recipes-gate.sh"
recipes_gate() { # <route-full> <groups-json>
    local out rc=0
    out=$(cd "${REPO_ROOT}" && ROUTE_FULL="$1" ROUTE_GROUPS="$2" \
        tier1_pairs='[{"recipe":"r","deployer":"helm"},{"recipe":"r","deployer":"argocd-git"}]' \
        tier2_pairs='[{"recipe":"r","deployer":"helm"}]' \
        bash -eo pipefail "${WORK}/recipes-gate.sh" 2>/dev/null | tail -n 1) || rc=$?
    echo "rc=${rc} ${out}"
}
check "recipes-gate-keeps-selected" 0 'rc=0 tier1=["argocd-git"] tier2=[]' 0 "$(recipes_gate false '["kwok-git"]')"
check "recipes-gate-drops-unselected" 0 'rc=0 tier1=[] tier2=[]' 0 "$(recipes_gate false '["operator"]')"
check "recipes-gate-fails-on-error" 0 \
    'rc=1 ::error::could not decide whether the route selects helm (groups=groups)' 0 "$(recipes_gate false 'groups')"
check "recipes-gate-full-keeps-all" 0 'rc=0 tier1=["helm","argocd-git"] tier2=[{"recipe":"r","deployer":"helm"}]' 0 \
    "$(recipes_gate true 'groups')"

# kwok-nvsentinel-remediation: the per-cell step that sets run=.
extract kwok-nvsentinel-remediation.yaml \
    '.jobs.test.steps[] | select(.name == "Check that the route selects this cell") | .run' "${WORK}/remediation-gate.sh"
remediation_gate() { # <full> <groups-json> <deployer>
    local rc=0
    : > "${WORK}/out"
    (cd "${REPO_ROOT}" && FULL="$1" GROUPS_JSON="$2" DEPLOYER="$3" GITHUB_OUTPUT="${WORK}/out" \
        bash "${WORK}/remediation-gate.sh" >/dev/null 2>&1) || rc=$?
    echo "rc=${rc} $(tr '\n' ' ' < "${WORK}/out" | sed 's/ $//')"
}
check "remediation-gate-runs-selected" 0 "rc=0 run=true" 0 "$(remediation_gate false '["kwok-git"]' argocd-git)"
check "remediation-gate-skips-unselected" 0 "rc=0 run=false" 0 "$(remediation_gate false '["kwok-git"]' helm)"
check "remediation-gate-fails-on-error" 0 "rc=1 " 0 "$(remediation_gate false 'groups' helm)"
check "remediation-gate-full-runs" 0 "rc=0 run=true" 0 "$(remediation_gate true 'groups' helm)"

if ((fails > 0)); then
    echo "deployer-map_test.sh: ${fails} failure(s)"
    exit 1
fi
echo "deployer-map_test.sh: all checks passed"
