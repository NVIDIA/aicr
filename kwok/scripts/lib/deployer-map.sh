#!/usr/bin/env bash
# shellcheck shell=bash
# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0

# Matrix-deployer name -> aicr `--deployer` value.
#
# The KWOK matrix names a {deployer, bundle source} pair (argocd-git,
# flux-oci) because the source is what those lanes exist to vary. aicr's
# --deployer names only the deployer. The transform is a table rather than a
# string operation: argocd-helm-oci maps to argocd-helm, not to argocd, and
# no prefix rule produces both that and argocd-git -> argocd.
#
# It lives here because several call sites need the same answer: `aicr
# bundle` in every generate_bundle branch, and both halves of the
# upgrade-check inventory read-back. A deployer name that disagrees between
# them is not a visible error: pkg/inventory maps release names per
# deployer, so the wrong one simply matches nothing and reports a bare
# cluster.
#
# Source guard: functions only, no side effects at source time (same
# contract as lib/cleanup.sh).

# aicr_deployer_for <matrix-deployer>
#
# Prints the aicr --deployer value for a matrix deployer name on stdout.
# Returns 1, printing a diagnostic to stderr and nothing to stdout, for a
# name the table does not cover: a new matrix entry has to be mapped here
# deliberately, because every wrong answer is the silent kind above.
aicr_deployer_for() {
    case "${1:-}" in
        helm)
            echo "helm"
            ;;
        argocd-oci|argocd-git)
            echo "argocd"
            ;;
        argocd-helm-oci)
            echo "argocd-helm"
            ;;
        flux-oci|flux-git)
            echo "flux"
            ;;
        *)
            echo "no aicr --deployer mapping for matrix deployer '${1:-}'" >&2
            return 1
            ;;
    esac
}

# kwok_route_groups_for <matrix-deployer>
#
# Prints, as a JSON array, the .github/settings-routes.yaml groups whose pins
# a KWOK cell of this deployer reads: every cell is in `kwok`, and the -git,
# argocd- and flux- cells are also in the group named after them. Returns 1
# for an empty name.
kwok_route_groups_for() {
    local deployer="${1:-}" groups='"kwok"'
    if [[ -z "${deployer}" ]]; then
        echo "no route groups for an empty matrix deployer" >&2
        return 1
    fi
    [[ "${deployer}" == *-git ]] && groups+=',"kwok-git"'
    [[ "${deployer}" == argocd-* ]] && groups+=',"kwok-argocd"'
    [[ "${deployer}" == flux-* ]] && groups+=',"kwok-flux"'
    echo "[${groups}]"
}

# kwok_cell_selected <matrix-deployer> <selected-groups-json>
#
# Returns 0 when the route's selected groups include one of the cell's
# groups, 1 when they do not, and 2 on any other failure: an empty deployer,
# input that is not a JSON array, or jq itself failing. Callers must treat 2
# as an error, never as "not selected", or a broken input would skip the
# cell and report success.
kwok_cell_selected() {
    local cell rc=0
    cell=$(kwok_route_groups_for "${1:-}") || return 2
    jq -e --argjson cell "${cell}" '
        if type != "array" then error("selected groups are not a JSON array")
        else any(.[]; . as $g | $cell | index($g) != null) end
    ' <<<"${2:-}" >/dev/null 2>&1 || rc=$?
    case "${rc}" in
        0) return 0 ;;
        1) return 1 ;;
        *) return 2 ;;
    esac
}
