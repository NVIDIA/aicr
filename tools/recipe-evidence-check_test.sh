#!/usr/bin/env bash
# Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES. All rights reserved.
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

# Cases for .github/scripts/recipe-evidence-check.sh, run in a temporary Git
# repository with a stub aicr. They cover the mapping that keeps evidence
# published under an overlay's earlier name attached to the renamed overlay:
# the Vera Rubin NVL72 overlays were renamed with their accelerator value, and
# their evidence stays in the directory named for the recipe as attested.
# yq, jq and timeout are not stubbed; the script needs the real ones.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="${SCRIPT_DIR}/../.github/scripts/recipe-evidence-check.sh"
TMP="$(mktemp -d)" || { echo "FAIL could not create a temporary directory" >&2; exit 1; }
trap 'rm -rf "${TMP}"' EXIT
failures=0

# Mirrors openapi-diff_test.sh: skip locally when a tool is missing (macOS
# ships no timeout), fail in CI where the check must actually run.
for tool in git yq jq timeout; do
    if ! command -v "${tool}" >/dev/null 2>&1; then
        if [[ -n "${CI:-}" ]]; then
            echo "FAIL ${tool} is not installed; the evidence check cannot be verified in CI" >&2
            exit 1
        fi
        echo "SKIP ${tool} is not installed; run 'make tools-setup' to install the pinned version"
        exit 0
    fi
done

# A stub aicr: every pointer verifies, and the recomputed digest matches.
STUB="${TMP}/aicr"
cat >"${STUB}" <<'STUB_EOF'
#!/usr/bin/env bash
case "$1 $2" in
    "evidence digest")
        if [[ -n "${STUB_LOG:-}" ]]; then printf '%s\n' "$*" >>"${STUB_LOG}"; fi
        case "$4" in
            */recipe.yaml)
                [[ -f "$4" ]] || { echo "stub: no such file $4" >&2; exit 2; }
                if [[ -n "${STUB_BUNDLE_DIGEST_FAIL:-}" ]]; then for n in {1..40}; do echo "INFO digest early line $n" >&2; done; echo "::error::injected" >&2; echo "stub bundle digest failure" >&2; exit 2; fi
                echo "${STUB_BUNDLE_DIGEST:-sha256:0000}" ;;
            *)
                if [[ -n "${STUB_OVERLAY_FAIL:-}" ]]; then echo "stub overlay digest failure" >&2; exit 2; fi
                if [[ -n "${STUB_PER_OVERLAY:-}" ]]; then
                    name=$(basename "$4" .yaml)
                    if [[ "${5:-}" == "--profile" && "${6:-}" != "gpuStack=default" ]]; then echo "sha256:profiled-${name}"; exit 0; fi
                    if [[ "${5:-}" != "--profile" && "${name}" == "${STUB_UNPROFILED_FAIL_FOR:-}" ]]; then echo "stub unprofiled digest failure" >&2; exit 2; fi
                    echo "sha256:overlay-${name}"; exit 0
                fi
                if [[ "${5:-}" == "--profile" ]]; then echo "${STUB_PROFILE_DIGEST:-sha256:profiled}"; exit 0; fi
                if [[ -n "${STUB_UNPROFILED_FAIL:-}" ]]; then echo "stub unprofiled digest failure" >&2; exit 2; fi
                echo "${STUB_OVERLAY_DIGEST:-sha256:overlay}" ;;
        esac ;;
    "bundle -r")
        if [[ -n "${STUB_LOG:-}" ]]; then printf '%s\n' "$*" >>"${STUB_LOG}"; fi
        if [[ -n "${STUB_BUNDLE_FAIL:-}" ]]; then for n in {1..40}; do echo "INFO early line $n" >&2; done; echo "::error::injected" >&2; echo "stub bundle failure" >&2; exit 2; fi
        out="" asel="" ssel=""
        while [[ $# -gt 0 ]]; do
            if [[ "$1" == "-o" ]]; then out="$2"; fi
            if [[ "$1" == "--accelerated-node-selector" ]]; then asel="$2"; fi
            if [[ "$1" == "--system-node-selector" ]]; then ssel="$2"; fi
            shift
        done
        if [[ -n "${STUB_BUNDLE_NEEDS_SELECTOR:-}" && -z "${asel}" ]]; then echo "stub: --accelerated-node-selector is not set" >&2; exit 2; fi
        if [[ -n "${STUB_BUNDLE_NEEDS_SYSTEM_SELECTOR:-}" && -z "${ssel}" ]]; then echo "stub: --system-node-selector is not set" >&2; exit 2; fi
        if [[ -n "${STUB_BUNDLE_NEEDS_DISJOINT_SELECTORS:-}" ]] && [[ "${asel%%=*}" != "${ssel%%=*}" || "${asel#*=}" == "${ssel#*=}" ]]; then echo "stub: no label key takes different values in the two selectors" >&2; exit 2; fi
        if [[ -n "${STUB_BUNDLE_NOFILE:-}" ]]; then mkdir -p "${out}"; exit 0; fi
        mkdir -p "${out}" && printf 'kind: bundle\n' >"${out}/recipe.yaml" ;;
    "evidence verify") printf '{"exit":0,"pending":false,"predicate":{"recipe":{"digest":"%s"}}}\n' "${STUB_SIGNED:-sha256:0000}" ;;
    *) echo '{}' ;;
esac
STUB_EOF
chmod +x "${STUB}"

overlay() {
    # A leaf: the check skips overlays without a concrete service and accelerator.
    printf 'kind: RecipeMetadata\napiVersion: aicr.run/v1beta1\nmetadata:\n  name: %s\nspec:\n  criteria:\n    service: rke2\n    accelerator: h100\n' "$1"
}

# new_repo <dir> <overlay name at base> <overlay name at head> [remove]
# Builds a repository whose base commit has the overlay and one evidence
# pointer under its name, and whose head commit renames the overlay file and
# refreshes the pointer, which stays in the directory it was published under.
# With "remove", the head commit deletes the pointer instead.
new_repo() {
    local dir="$1" base_name="$2" head_name="$3" pointer="${4:-refresh}"
    mkdir -p "${dir}/recipes/overlays" "${dir}/recipes/evidence/${base_name}/source-a"
    (
        cd "${dir}" || exit 1
        git init -q
        git config user.email test@example.invalid
        git config user.name test
        git config commit.gpgsign false
        overlay "${base_name}" >"recipes/overlays/${base_name}.yaml"
        printf 'recipe: %s\n' "${base_name}" >"recipes/evidence/${base_name}/source-a/sha256-aaaa.yaml"
        git add -A && git commit -q -m base
        git mv "recipes/overlays/${base_name}.yaml" "recipes/overlays/${head_name}.yaml"
        overlay "${head_name}" >"recipes/overlays/${head_name}.yaml"
        if [[ "${pointer}" == "remove" ]]; then
            git rm -q -r "recipes/evidence/${base_name}"
        else
            printf 'refreshed: true\n' >>"recipes/evidence/${base_name}/source-a/sha256-aaaa.yaml"
        fi
        git add -A && git commit -q -m head
    ) || { echo "FAIL could not build the fixture repository" >&2; exit 1; }
}

# run_check <dir> -> writes <dir>/report.md and <dir>/log.txt
run_check() {
    local dir="$1"
    (
        cd "${dir}" || exit 1
        AICR="${STUB}" BASE_SHA="$(git rev-parse HEAD~1)" HEAD_SHA="$(git rev-parse HEAD)" \
            REPORT_OUT="${dir}/report.md" bash "${CHECK}" >"${dir}/log.txt" 2>&1
    )
}

expect() {
    local label="$1" file="$2" pattern="$3"
    if grep -qE -- "${pattern}" "${file}"; then
        echo "ok   ${label}"
    else
        echo "FAIL ${label}: ${file} has no line matching: ${pattern}" >&2
        sed 's/^/    /' "${file}" >&2
        failures=$((failures + 1))
    fi
}

expect_not() {
    local label="$1" file="$2" pattern="$3"
    if grep -qE -- "${pattern}" "${file}"; then
        echo "FAIL ${label}: ${file} has a line matching: ${pattern}" >&2
        sed 's/^/    /' "${file}" >&2
        failures=$((failures + 1))
    else
        echo "ok   ${label}"
    fi
}

# --- an overlay renamed with the accelerator keeps its evidence -------------

RENAMED="${TMP}/renamed"
new_repo "${RENAMED}" vr200-x vera-rubin-nvl72-x
if run_check "${RENAMED}"; then
    echo "ok   the check runs on a renamed overlay"
else
    echo "FAIL the check exited non-zero on a renamed overlay" >&2
    sed 's/^/    /' "${RENAMED}/log.txt" >&2
    failures=$((failures + 1))
fi
expect "the renamed recipe is protected" "${RENAMED}/log.txt" 'Protected \(have pointers\): 1; other affected \(no evidence yet\): 0'
expect "its pointer is not an orphan" "${RENAMED}/log.txt" 'Orphan evidence pointers: 0'
expect "the report has a protected section" "${RENAMED}/report.md" '### Protected recipes'
# shellcheck disable=SC2016 # the backticks are literal Markdown
expect "the pointer is attributed to it under its current name" "${RENAMED}/report.md" \
    '^\| `vera-rubin-nvl72-x` \| `source-a` \| `sha256-aaaa` \|'
expect_not "the report lists no orphan" "${RENAMED}/report.md" 'Orphan evidence pointers'

# --- deleting the pointer of a renamed overlay is reported -------------------
# The pointer existed at base only under the earlier name. Without the
# base-side lookup of that name the recipe would read as "no evidence yet".

REMOVED="${TMP}/removed"
new_repo "${REMOVED}" vr200-x vera-rubin-nvl72-x remove
run_check "${REMOVED}" || true
# shellcheck disable=SC2016 # the backticks are literal Markdown
expect "the removed pointer is reported against the renamed recipe" "${REMOVED}/report.md" \
    '^\| `vera-rubin-nvl72-x` \| — \| — \| :warning: evidence pointer removed \|'
expect_not "the recipe does not read as never having had evidence" "${REMOVED}/log.txt" \
    'other affected \(no evidence yet\): 1'

# --- control: any other rename leaves the pointer behind --------------------
# Proves the assertions above can fail: without the mapping, a renamed
# overlay has no evidence and its old pointer is an orphan.

OTHER="${TMP}/other"
new_repo "${OTHER}" site-x site-renamed-x
run_check "${OTHER}" || true
expect "an unrelated rename is not protected" "${OTHER}/log.txt" 'Protected \(have pointers\): 0'
expect "an unrelated rename orphans the pointer" "${OTHER}/log.txt" 'Orphan evidence pointers: 1'

# --- the gate accepts the overlay digest or the bundle digest (#3044) ---------
# A pointer committed through `aicr validate -r recipes/overlays/<slug>.yaml` is
# signed over the hydrated overlay; UAT-lane evidence is signed over the bundle's
# recipe.yaml. A row is current when the signed digest equals either one.

# new_repo_edit <dir> <name> [profile] [extra] [extra-profile]: an overlay and
# its evidence pointer under one name, plus a second pointer when extra is set,
# recorded with extra-profile if given; the head commit edits the overlay so the
# recipe is affected.
new_repo_edit() {
    local dir="$1" name="$2" profile="${3:-}" extra="${4:-}" extra_profile="${5:-}"
    mkdir -p "${dir}/recipes/overlays" "${dir}/recipes/evidence/${name}/source-a"
    (
        cd "${dir}" || exit 1
        git init -q
        git config user.email test@example.invalid
        git config user.name test
        git config commit.gpgsign false
        overlay "${name}" >"recipes/overlays/${name}.yaml"
        printf 'recipe: %s\n' "${name}" >"recipes/evidence/${name}/source-a/sha256-aaaa.yaml"
        if [[ -n "${profile}" ]]; then
            printf 'profile: %s\n' "${profile}" >>"recipes/evidence/${name}/source-a/sha256-aaaa.yaml"
        fi
        if [[ -n "${extra}" ]]; then
            printf 'recipe: %s\n' "${name}" >"recipes/evidence/${name}/source-a/sha256-bbbb.yaml"
        fi
        if [[ -n "${extra_profile}" ]]; then
            printf 'profile: %s\n' "${extra_profile}" >>"recipes/evidence/${name}/source-a/sha256-bbbb.yaml"
        fi
        git add -A && git commit -q -m base
        printf '# touched\n' >>"recipes/overlays/${name}.yaml"
        git add -A && git commit -q -m head
    ) || { echo "FAIL could not build the fixture repository" >&2; exit 1; }
}

# Overlay digest: sha256:overlay, or sha256:profiled with --profile
# (STUB_PROFILE_DIGEST; set it to sha256:overlay to make the profile the
# overlay's default). Bundle digest: sha256:0000 (STUB_BUNDLE_DIGEST).
# Signed digest: sha256:0000 unless STUB_SIGNED says otherwise.

# run_ok <dir>: run the gate and count a non-zero exit as a failure; the gate is
# warning-only, so stale evidence and a failed bundle must still exit 0.
run_ok() {
    if ! run_check "$1"; then
        echo "FAIL the check exited non-zero for $1" >&2
        sed 's/^/    /' "$1/log.txt" >&2
        failures=$((failures + 1))
    fi
}

OVERLAY_SIGNED="${TMP}/overlay-signed"
new_repo_edit "${OVERLAY_SIGNED}" site-x
STUB_SIGNED=sha256:overlay run_ok "${OVERLAY_SIGNED}"
expect "a pointer signed over the overlay is current" "${OVERLAY_SIGNED}/report.md" ':white_check_mark: matches \(overlay digest\)'
expect_not "a pointer signed over the overlay is not stale" "${OVERLAY_SIGNED}/report.md" ':warning: stale'

BUNDLE_SIGNED="${TMP}/bundle-signed"
new_repo_edit "${BUNDLE_SIGNED}" site-x
run_ok "${BUNDLE_SIGNED}"
expect "a pointer signed over the bundle recipe is current" "${BUNDLE_SIGNED}/report.md" ':white_check_mark: matches \(bundle digest\)'
expect_not "a pointer signed over the bundle recipe is not stale" "${BUNDLE_SIGNED}/report.md" ':warning: stale'

DRIFT="${TMP}/drift"
new_repo_edit "${DRIFT}" site-x
STUB_SIGNED=sha256:9999 run_ok "${DRIFT}"
expect "a signed digest matching neither is stale" "${DRIFT}/report.md" ':warning: stale'
expect "the stale cell names what was compared" "${DRIFT}/report.md" 'compared: overlay and bundle'
expect "the stale cell prints each digest by name" "${DRIFT}/report.md" 'overlay `sha256:overl…` / bundle recipe `sha256:0000…`'

FALLBACK="${TMP}/bundle-fails"
new_repo_edit "${FALLBACK}" site-x
STUB_BUNDLE_FAIL=1 run_ok "${FALLBACK}"
expect "a failing bundle is reported" "${FALLBACK}/log.txt" '^::warning::bundle failed for .*stub bundle failure$'
expect_not "the bundle warning neutralizes workflow commands in the error output" "${FALLBACK}/log.txt" '::error::injected'
expect "the warning quotes the tail of the error output" "${FALLBACK}/log.txt" 'stub bundle failure'
expect_not "the warning leaves out the start of the error output" "${FALLBACK}/log.txt" 'INFO early line 1( |$)'
expect "a failed bundle falls back to the overlay digest" "${FALLBACK}/report.md" 'compared: overlay only \(bundle failed\)'

PROFILED="${TMP}/profiled"
new_repo_edit "${PROFILED}" site-x gpuStack=a
STUB_LOG="${PROFILED}/calls.log" STUB_SIGNED=sha256:profiled run_ok "${PROFILED}"
expect "a profiled pointer digests the overlay with its profile" "${PROFILED}/calls.log" \
    '^evidence digest -r .*recipes/overlays/site-x\.yaml --profile gpuStack=a$'
expect "a profiled pointer digests the overlay without a profile to find the default" "${PROFILED}/calls.log" \
    '^evidence digest -r .*recipes/overlays/site-x\.yaml$'
expect_not "a pointer with a non-default profile runs no bundle" "${PROFILED}/calls.log" '^bundle '
expect "a profiled pointer is compared against the overlay" "${PROFILED}/report.md" ':white_check_mark: matches \(overlay digest\)'

PROFILED_DRIFT="${TMP}/profiled-drift"
new_repo_edit "${PROFILED_DRIFT}" site-x gpuStack=a
STUB_SIGNED=sha256:9999 run_ok "${PROFILED_DRIFT}"
expect "a drifted non-default profile names the overlay-only comparison" "${PROFILED_DRIFT}/report.md" 'compared: overlay only \(non-default profile\)'
expect "a drifted non-default profile prints no bundle digest" "${PROFILED_DRIFT}/report.md" 'bundle recipe `n/a`'

# A pointer whose profile is the overlay's default hydrates to the same digest
# as no selection; the default bundle carries that profile, so it is compared.
PROFILED_DEFAULT="${TMP}/profiled-default"
new_repo_edit "${PROFILED_DEFAULT}" site-x gpuStack=default
STUB_LOG="${PROFILED_DEFAULT}/calls.log" STUB_PROFILE_DIGEST=sha256:overlay run_ok "${PROFILED_DEFAULT}"
expect "a default-profile pointer builds the default bundle" "${PROFILED_DEFAULT}/calls.log" '^bundle -r .*recipes/overlays/site-x\.yaml'
expect "a default-profile pointer signed over the bundle recipe is current" "${PROFILED_DEFAULT}/report.md" ':white_check_mark: matches \(bundle digest\)'

PROFILED_DEFAULT_DRIFT="${TMP}/profiled-default-drift"
new_repo_edit "${PROFILED_DEFAULT_DRIFT}" site-x gpuStack=default
STUB_PROFILE_DIGEST=sha256:overlay STUB_SIGNED=sha256:9999 run_ok "${PROFILED_DEFAULT_DRIFT}"
expect "a drifted default-profile pointer was compared with both digests" "${PROFILED_DEFAULT_DRIFT}/report.md" 'compared: overlay and bundle'

PROFILED_DEFAULT_BUNDLE_FAILS="${TMP}/profiled-default-bundle-fails"
new_repo_edit "${PROFILED_DEFAULT_BUNDLE_FAILS}" site-x gpuStack=default
STUB_PROFILE_DIGEST=sha256:overlay STUB_BUNDLE_FAIL=1 STUB_SIGNED=sha256:9999 run_ok "${PROFILED_DEFAULT_BUNDLE_FAILS}"
expect "a default-profile pointer reports a failed bundle" "${PROFILED_DEFAULT_BUNDLE_FAILS}/report.md" 'compared: overlay only \(bundle failed\)'

# An overlay whose bundle needs an accelerated node selector (GB300 OKE,
# Mistral and Slurm) or a system node selector (Slurm) still builds the default
# bundle, and a Slurm drain through slinky-drainer needs the two to give one
# label key different values.
NEEDS_SELECTOR="${TMP}/needs-selector"
new_repo_edit "${NEEDS_SELECTOR}" site-x gpuStack=default
STUB_PROFILE_DIGEST=sha256:overlay STUB_BUNDLE_NEEDS_SELECTOR=1 run_ok "${NEEDS_SELECTOR}"
expect "a bundle that needs a node selector is built" "${NEEDS_SELECTOR}/report.md" ':white_check_mark: matches \(bundle digest\)'
expect_not "a bundle that needs a node selector does not fail" "${NEEDS_SELECTOR}/log.txt" 'bundle failed'
NEEDS_SYSTEM_SELECTOR="${TMP}/needs-system-selector"
new_repo_edit "${NEEDS_SYSTEM_SELECTOR}" site-x
STUB_BUNDLE_NEEDS_SYSTEM_SELECTOR=1 run_ok "${NEEDS_SYSTEM_SELECTOR}"
expect "a bundle that needs a system node selector is built" "${NEEDS_SYSTEM_SELECTOR}/report.md" ':white_check_mark: matches \(bundle digest\)'
expect_not "a bundle that needs a system node selector does not fail" "${NEEDS_SYSTEM_SELECTOR}/log.txt" 'bundle failed'
DISJOINT_SELECTORS="${TMP}/disjoint-selectors"
new_repo_edit "${DISJOINT_SELECTORS}" site-x
STUB_BUNDLE_NEEDS_SELECTOR=1 STUB_BUNDLE_NEEDS_SYSTEM_SELECTOR=1 STUB_BUNDLE_NEEDS_DISJOINT_SELECTORS=1 run_ok "${DISJOINT_SELECTORS}"
expect "a bundle whose selectors must not overlap is built" "${DISJOINT_SELECTORS}/report.md" ':white_check_mark: matches \(bundle digest\)'

# One overlay with an unprofiled and a default-profile pointer builds one bundle.
SHARED_BUNDLE="${TMP}/shared-bundle"
new_repo_edit "${SHARED_BUNDLE}" site-x gpuStack=default extra
STUB_LOG="${SHARED_BUNDLE}/calls.log" STUB_PROFILE_DIGEST=sha256:overlay run_ok "${SHARED_BUNDLE}"
bundle_runs=$(grep -c '^bundle ' "${SHARED_BUNDLE}/calls.log" || true)
if [[ "${bundle_runs}" -eq 1 ]]; then
    echo "ok   two pointers of one overlay build one bundle"
else
    echo "FAIL two pointers of one overlay built ${bundle_runs} bundles, want 1" >&2
    failures=$((failures + 1))
fi
pointer_rows=$(grep -c 'matches (bundle digest)' "${SHARED_BUNDLE}/report.md" || true)
if [[ "${pointer_rows}" -eq 2 ]]; then
    echo "ok   both pointers of one overlay match the shared bundle digest"
else
    echo "FAIL ${pointer_rows} of 2 pointers matched the shared bundle digest" >&2
    sed 's/^/    /' "${SHARED_BUNDLE}/report.md" >&2
    failures=$((failures + 1))
fi

# new_two_overlays <dir> [profile-x] [profile-y]: affected overlays site-x and
# site-y, one pointer each, with an optional recorded profile.
new_two_overlays() {
    local dir="$1" profile_x="${2:-}" profile_y="${3:-}"
    mkdir -p "${dir}/recipes/overlays" "${dir}/recipes/evidence/site-x/source-a" "${dir}/recipes/evidence/site-y/source-a"
    (
        cd "${dir}" || exit 1
        git init -q
        git config user.email test@example.invalid
        git config user.name test
        git config commit.gpgsign false
        for name in site-x site-y; do
            overlay "${name}" >"recipes/overlays/${name}.yaml"
            printf 'recipe: %s\n' "${name}" >"recipes/evidence/${name}/source-a/sha256-aaaa.yaml"
        done
        if [[ -n "${profile_x}" ]]; then printf 'profile: %s\n' "${profile_x}" >>recipes/evidence/site-x/source-a/sha256-aaaa.yaml; fi
        if [[ -n "${profile_y}" ]]; then printf 'profile: %s\n' "${profile_y}" >>recipes/evidence/site-y/source-a/sha256-aaaa.yaml; fi
        git add -A && git commit -q -m base
        for name in site-x site-y; do printf '# touched\n' >>"recipes/overlays/${name}.yaml"; done
        git add -A && git commit -q -m head
    ) || { echo "FAIL could not build the two-overlay fixture" >&2; exit 1; }
}

# Two affected overlays each build their own default bundle and digest their
# own overlay: the caches are per overlay, not per run.
TWO_OVERLAYS="${TMP}/two-overlays"
new_two_overlays "${TWO_OVERLAYS}"
STUB_LOG="${TWO_OVERLAYS}/calls.log" run_ok "${TWO_OVERLAYS}"
expect "the first overlay builds its own bundle" "${TWO_OVERLAYS}/calls.log" '^bundle -r .*recipes/overlays/site-x\.yaml'
expect "the second overlay builds its own bundle" "${TWO_OVERLAYS}/calls.log" '^bundle -r .*recipes/overlays/site-y\.yaml'

TWO_OVERLAY_DIGESTS="${TMP}/two-overlay-digests"
new_two_overlays "${TWO_OVERLAY_DIGESTS}"
STUB_PER_OVERLAY=1 STUB_SIGNED=sha256:overlay-site-y run_ok "${TWO_OVERLAY_DIGESTS}"
expect "the second overlay is compared with its own overlay digest" "${TWO_OVERLAY_DIGESTS}/report.md" '^\| `site-y` .*matches \(overlay digest\)'

# A failed default probe on one overlay does not suppress the probe on the next.
TWO_OVERLAY_PROBES="${TMP}/two-overlay-probes"
new_two_overlays "${TWO_OVERLAY_PROBES}" gpuStack=a gpuStack=default
STUB_PER_OVERLAY=1 STUB_UNPROFILED_FAIL_FOR=site-x run_ok "${TWO_OVERLAY_PROBES}"
expect "the next overlay's default-profile pointer still uses the bundle" "${TWO_OVERLAY_PROBES}/report.md" '^\| `site-y` .*matches \(bundle digest\)'

# A failed default probe is remembered, so a second profiled pointer of the
# same overlay does not run it again.
PROBE_ONCE="${TMP}/probe-once"
new_repo_edit "${PROBE_ONCE}" site-x gpuStack=a extra gpuStack=b
STUB_LOG="${PROBE_ONCE}/calls.log" STUB_UNPROFILED_FAIL=1 STUB_SIGNED=sha256:profiled run_ok "${PROBE_ONCE}"
probes=$(grep -cE '^evidence digest -r [^ ]*site-x\.yaml$' "${PROBE_ONCE}/calls.log")
if [[ "${probes}" == 1 ]]; then
    echo "ok   a failed default probe runs once per overlay"
else
    echo "FAIL a failed default probe runs once per overlay: ${probes} unprofiled digest calls" >&2
    sed 's/^/    /' "${PROBE_ONCE}/calls.log" >&2
    failures=$((failures + 1))
fi

# A failed default probe for a profiled pointer does not hide the warning
# for an unprofiled pointer of the same overlay that runs after it.
PROBE_THEN_WARN="${TMP}/probe-then-warn"
new_repo_edit "${PROBE_THEN_WARN}" site-x gpuStack=a extra
STUB_UNPROFILED_FAIL=1 STUB_SIGNED=sha256:profiled run_ok "${PROBE_THEN_WARN}"
expect "the unprofiled pointer still warns about its failed digest" "${PROBE_THEN_WARN}/log.txt" "^::warning::digest failed for .*site-x\.yaml \(profile ''\)"

# A profiled pointer whose overlay cannot be hydrated without a selection is
# compared against its own overlay digest, and the probe logs no warning.
PROFILED_NO_DEFAULT="${TMP}/profiled-no-default"
new_repo_edit "${PROFILED_NO_DEFAULT}" site-x gpuStack=a
STUB_LOG="${PROFILED_NO_DEFAULT}/calls.log" STUB_UNPROFILED_FAIL=1 STUB_SIGNED=sha256:profiled run_ok "${PROFILED_NO_DEFAULT}"
expect "a profiled pointer without a default still matches its overlay digest" "${PROFILED_NO_DEFAULT}/report.md" ':white_check_mark: matches \(overlay digest\)'
expect_not "the default probe logs no warning" "${PROFILED_NO_DEFAULT}/log.txt" "profile ''"
expect_not "a profiled pointer without a default runs no bundle" "${PROFILED_NO_DEFAULT}/calls.log" '^bundle '

# With no overlay digest at all the default is unknown, so a profiled pointer
# is not compared with the bundle.
PROFILED_NO_DIGEST="${TMP}/profiled-no-digest"
new_repo_edit "${PROFILED_NO_DIGEST}" site-x gpuStack=a
STUB_LOG="${PROFILED_NO_DIGEST}/calls.log" STUB_OVERLAY_FAIL=1 STUB_SIGNED=sha256:0000 run_ok "${PROFILED_NO_DIGEST}"
expect "a profiled pointer with no overlay digest reports no current digest" "${PROFILED_NO_DIGEST}/report.md" ':warning: could not compute current digest'
expect_not "a profiled pointer with no overlay digest runs no bundle" "${PROFILED_NO_DIGEST}/calls.log" '^bundle '

OVERLAY_FAILS="${TMP}/overlay-fails"
new_repo_edit "${OVERLAY_FAILS}" site-x
STUB_OVERLAY_FAIL=1 run_ok "${OVERLAY_FAILS}"
expect "a bundle-signed pointer still matches when the overlay digest fails" "${OVERLAY_FAILS}/report.md" ':white_check_mark: matches \(bundle digest\)'
OVERLAY_FAILS_DRIFT="${TMP}/overlay-fails-drift"
new_repo_edit "${OVERLAY_FAILS_DRIFT}" site-x
STUB_OVERLAY_FAIL=1 STUB_SIGNED=sha256:9999 run_ok "${OVERLAY_FAILS_DRIFT}"
expect "a failed overlay digest is not reported as compared" "${OVERLAY_FAILS_DRIFT}/report.md" 'overlay `n/a` / bundle recipe `sha256:0000…`; compared: bundle only \(overlay digest failed\)'

BUNDLE_DIGEST_FAILS="${TMP}/bundle-digest-fails"
new_repo_edit "${BUNDLE_DIGEST_FAILS}" site-x
STUB_BUNDLE_DIGEST_FAIL=1 STUB_SIGNED=sha256:9999 run_ok "${BUNDLE_DIGEST_FAILS}"
expect "a failed bundle digest is warned about" "${BUNDLE_DIGEST_FAILS}/log.txt" '^::warning::bundle digest failed for .*stub bundle digest failure$'
expect_not "the bundle digest warning neutralizes workflow commands in the error output" "${BUNDLE_DIGEST_FAILS}/log.txt" '::error::injected'
expect "the warning quotes the digest error" "${BUNDLE_DIGEST_FAILS}/log.txt" 'stub bundle digest failure'
expect "a failed bundle digest falls back to the overlay" "${BUNDLE_DIGEST_FAILS}/report.md" 'compared: overlay only \(bundle digest failed\)'
expect "a failed bundle digest prints n/a for the bundle recipe" "${BUNDLE_DIGEST_FAILS}/report.md" 'bundle recipe `n/a`'
expect_not "the bundle digest warning leaves out the start of the error output" "${BUNDLE_DIGEST_FAILS}/log.txt" 'INFO digest early line 1( |$)'

BUNDLE_NOFILE="${TMP}/bundle-nofile"
new_repo_edit "${BUNDLE_NOFILE}" site-x
STUB_BUNDLE_NOFILE=1 STUB_SIGNED=sha256:9999 run_ok "${BUNDLE_NOFILE}"
expect "a bundle without recipe.yaml is reported as failed" "${BUNDLE_NOFILE}/log.txt" '^::warning::bundle failed for '
expect "a bundle without recipe.yaml falls back to the overlay" "${BUNDLE_NOFILE}/report.md" 'compared: overlay only \(bundle failed\)'

BOTH_FAIL="${TMP}/both-fail"
new_repo_edit "${BOTH_FAIL}" site-x
STUB_OVERLAY_FAIL=1 STUB_BUNDLE_DIGEST_FAIL=1 STUB_SIGNED=sha256:9999 run_ok "${BOTH_FAIL}"
expect "no computable digest is reported as such" "${BOTH_FAIL}/report.md" ':warning: could not compute current digest'

FLAG="${TMP}/bundle-flag"
new_repo_edit "${FLAG}" site-x
STUB_LOG="${FLAG}/calls.log" run_ok "${FLAG}"
expect "the default bundle passes the toleration the AKS overlays need" "${FLAG}/calls.log" '^bundle -r .* --accelerated-node-toleration nvidia\.com/gpu:NoSchedule( |$)'

if [[ "${failures}" -ne 0 ]]; then
    echo "recipe-evidence-check: ${failures} case(s) failed" >&2
    exit 1
fi

echo "recipe-evidence-check keeps a renamed overlay's evidence attached to it"
