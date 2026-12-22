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

# Unit harness for .github/scripts/uat-janitor.sh decision logic.
# Run directly: bash tools/uat-janitor_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: sources the janitor (its `main` guard means sourcing provisions
# nothing) and stubs `gh` on PATH, so no cloud CLI, credential, or network call
# is involved and no resource is ever touched. The assertions guard the
# safety-critical logic that decides whether a cloud deployment gets DESTROYED:
# the allowlist, the run-id requirement, the not-active liveness gate, the
# fail-closed handling of ambiguous GitHub API answers, and the age floors.
# Every ambiguous input must produce SKIP, never REAP.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
JANITOR="${REPO_ROOT}/.github/scripts/uat-janitor.sh"

STUB_DIR="$(mktemp -d)"
trap 'rm -rf "${STUB_DIR}"' EXIT

# --- Stub `gh` on PATH --------------------------------------------------------
# GH_STUB drives the response for `gh api repos/*/actions/runs/<id>`:
#   ok:<status>:<updated_at>  200 with that run JSON
#   nofield                   200 whose body lacks status/updated_at
#   404                       run-level Not Found (the exact `HTTP 404` token)
#   404plain                  failure whose text merely CONTAINS 404, no HTTP 404
#   500                       any other API failure
# `gh api <url> [--jq ...]`. Branch on the URL so the two distinct calls
# classify() can make are stubbed independently: the single-run status lookup
# (keyed by GH_STUB) and the uat-daytime liveness list (keyed by DAYTIME_STUB).
cat >"${STUB_DIR}/gh" <<'STUB'
#!/usr/bin/env bash
url="${2:-}"
case "${url}" in
  *"/actions/workflows/"*"/runs"*)
    # uat_lifecycle_active() queries ?status=in_progress, so the list is already
    # filtered server-side. LIFECYCLE_STUB=active => one in-progress run; error =>
    # API failure; malformed/nullruns => 200 with a body that is not a well-formed
    # run list (all three must fail SAFE => "active"); default idle => empty array.
    # classify()'s reap assertions never set it, so they see idle.
    case "${LIFECYCLE_STUB:-idle}" in
      active)    printf '{"workflow_runs":[{"status":"in_progress"}]}\n' ;;
      error)     echo "gh: Internal Server Error (HTTP 500)" >&2; exit 1 ;;
      malformed) printf '{"message":"partial response"}\n' ;;
      nullruns)  printf '{"workflow_runs":null}\n' ;;
      *)         printf '{"workflow_runs":[]}\n' ;;
    esac
    ;;
  *)
    case "${GH_STUB:-500}" in
      ok:*)
        rest="${GH_STUB#ok:}"
        printf '{"status":"%s","updated_at":"%s"}\n' "${rest%%:*}" "${rest#*:}"
        ;;
      nofield) printf '{"id":1}\n' ;;
      404) echo "gh: Not Found (HTTP 404)" >&2; exit 1 ;;
      404plain) echo "gh: gateway error code 404 upstream" >&2; exit 1 ;;
      *)   echo "gh: Internal Server Error (HTTP 500)" >&2; exit 1 ;;
    esac
    ;;
esac
STUB
chmod +x "${STUB_DIR}/gh"

# --- Stub `gcloud` on PATH ----------------------------------------------------
# Only the two calls discover_gcp_state makes are stubbed. `storage ls` echoes
# GCLOUD_LS_FIXTURE (a captured `gcloud storage ls -l` listing); `storage cat`
# serves ${GCLOUD_CAT_DIR}/<deployment-id>.json and FAILS when that file is
# absent, which is how a lost/unreadable state object is exercised. Any other
# invocation is a path this harness does not drive, so it errors loudly rather
# than returning a plausible empty answer.
cat >"${STUB_DIR}/gcloud" <<'STUB'
#!/usr/bin/env bash
sub="${1:-} ${2:-}"
shift 2 2>/dev/null || true
case "${sub}" in
  "storage ls")
    [ -n "${GCLOUD_LS_FIXTURE:-}" ] || { echo "gcloud: no listing" >&2; exit 1; }
    cat "${GCLOUD_LS_FIXTURE}"
    # GCLOUD_LS_TRUNCATED emits a valid listing and THEN fails, the shape a
    # throttled or interrupted `gcloud storage ls` takes.
    [ -z "${GCLOUD_LS_TRUNCATED:-}" ] || { echo "gcloud: 503 backend error" >&2; exit 1; }
    ;;
  "storage cat")
    url="${!#}"
    id="${url%/default.tfstate}"; id="${id##*/}"
    f="${GCLOUD_CAT_DIR:-/nonexistent}/${id}.json"
    [ -f "${f}" ] || { echo "gcloud: object not found: ${url}" >&2; exit 1; }
    cat "${f}"
    ;;
  *)
    echo "gcloud: unexpected invocation: ${sub} $*" >&2; exit 1
    ;;
esac
STUB
chmod +x "${STUB_DIR}/gcloud"

# The janitor uses GNU `date -u -d`; on a BSD-date host (macOS dev box) forward
# to gdate so the age assertions run everywhere CI does.
if ! date -u -d "2026-01-01T00:00:00Z" +%s >/dev/null 2>&1; then
    if command -v gdate >/dev/null 2>&1; then
        printf '#!/usr/bin/env bash\nexec gdate "$@"\n' >"${STUB_DIR}/date"
        chmod +x "${STUB_DIR}/date"
    else
        echo "SKIP: no GNU date (install coreutils for gdate)" >&2
        exit 0
    fi
fi
PATH="${STUB_DIR}:${PATH}"

# GH_STUB is read by the `gh` stub (a subprocess), REPO_REACHABLE by classify()
# from the sourced janitor — export both so later plain assignments carry over
# and shellcheck can see they are consumed.
export GH_STUB=500 REPO_REACHABLE=no
# Neutralize any host/CI export of the age floors so the SOURCED defaults are what
# we exercise (hermetic) AND the shipped default is actually asserted below — a
# regression flipping it would flip the assertion. Boundary cases set an explicit
# floor locally (a plain assignment; classify() reads the global at call time).
unset NIGHTLY_MIN_AGE_HOURS DAYTIME_MIN_AGE_HOURS
# Keyed independently of GH_STUB by the URL-aware `gh` stub above; idle so the
# daytime classify() reap assertions below (which don't set it) see no active run.
export LIFECYCLE_STUB=idle

# Source the janitor: the `main` guard keeps this inert. `gcp` only sets $CLOUD
# for log lines; no discovery or reaping is reachable from the pure helpers.
# shellcheck source=/dev/null
source "${JANITOR}" gcp
set +e   # the janitor's `set -e` would abort the harness on a failed assertion

ago() { date -u -d "-${1} hours" +%Y-%m-%dT%H:%M:%SZ; }

FAILED=0
check() { # check <label> <expected> <actual>
    if [[ "$2" == "$3" ]]; then
        echo "  ok   $1"
    else
        echo "  FAIL $1: expected '$2', got '$3'"
        FAILED=1
    fi
}

echo "shipped age-floor defaults:"
# Asserted from the sourced defaults (floors were unset above), so a change to the
# shipped floors is caught here, not silently pinned.
check "nightly default is 2h" "2" "${NIGHTLY_MIN_AGE_HOURS}"
check "daytime default is 24h" "24" "${DAYTIME_MIN_AGE_HOURS}"

echo "run_id_of:"
check "extracts trailing run id" "12345" "$(run_id_of aicr-uat-12345)"
check "extracts from daytime name" "999" "$(run_id_of aicr-uat-day-gh1-0-999)"
run_id_of aicr-uat-nightly >/dev/null 2>&1
check "rejects non-numeric tail" "1" "$?"
run_id_of aicr-uat >/dev/null 2>&1
check "rejects name with no id" "1" "$?"

echo "is_daytime:"
is_daytime aicr-uat-day-gh1-0-1; check "daytime name" "0" "$?"
is_daytime aicr-uat-1;           check "nightly name" "1" "$?"

echo "valid_dry_run:"
for v in true false; do
    valid_dry_run "$v"; check "accepts ${v}" "0" "$?"
done
# Anything else must be rejected outright: DRY_RUN is the last gate before the
# actuator, and only the exact string `true` holds it back, so a typo or a
# shell-truthy value must abort rather than resolve toward enforce.
for v in flase TRUE True 1 yes on "" " " "true "; do
    valid_dry_run "$v"; check "rejects '${v}'" "1" "$?"
done

echo "valid_age_floor:"
for v in 0 6 24 99999; do
    valid_age_floor "$v"; check "accepts '${v}'" "0" "$?"
done
# Empty, non-numeric, and negative are the obvious rejects; the last two guard the
# overflow class: >5 digits (and the 20-digit value that makes bash's `-lt` error
# with status 2) must be rejected up front, not read as REAP for a young run.
for v in "" " " -1 24h 1.5 100000 99999999999999999999; do
    valid_age_floor "$v"; check "rejects '${v}'" "1" "$?"
done

echo "age_hours_since:"
check "computes whole hours" "8" "$(age_hours_since "$(ago 8)")"
age_hours_since "not-a-timestamp" >/dev/null 2>&1
check "fails closed on garbage" "1" "$?"
age_hours_since "null" >/dev/null 2>&1
check "fails closed on literal null" "1" "$?"

echo "classify (allowlist + run id):"
GH_STUB="ok:completed:$(ago 99)"
# The allowlist is the outermost guard on a job that DESTROYS clusters, so both
# directions are asserted. Two schemas are accepted, anchored end to end:
#   aicr-uat-<run_id>                    nightly, all clouds
#   aicr-uat-day-<mid>-<run_id>          daytime, all clouds. <mid> is permissive
#                                        so it matches BOTH the current ADR-017
#                                        <slug>-<slot> form (gh1-0) AND the legacy
#                                        hyphenated <reservation> form (gcp-h100)
#                                        during the migration window.
#   aicr-<run_id>                        TRANSITIONAL, the pre-rename GCP short
#                                        form. Nothing generates it now; it is
#                                        admitted only until the six pre-rename
#                                        deployments still holding service
#                                        accounts are reaped, so this assertion is
#                                        expected to be deleted with the schema.
check "accepts nightly"                  "REAP" "$(classify aicr-uat-31021150393)"
check "accepts daytime (reservation)"    "REAP" "$(classify aicr-uat-day-gcp-h100-31021150393)"
check "accepts daytime (adr-017 slug)"   "REAP" "$(classify aicr-uat-day-gh1-0-31021150393)"
check "accepts daytime multi-digit slot" "REAP" "$(classify aicr-uat-day-gh1-12-31021150393)"
check "accepts legacy GCP short form"    "REAP" "$(classify aicr-31021150393)"
# Still anchored: the aicr-uat-day- prefix and a trailing numeric run_id are
# required, so these are rejected — empty middle, no run id, wrong/absent prefix,
# or a non-numeric nightly tail. The transitional aicr-<run_id> schema widens the
# gate the least it can: everything after `aicr-` must be digits, so persistent
# infra (aicr-testgrid*, aicr-demo1, aicr-day-gcp-h100) stays out of scope even
# though it shares the prefix.
for n in aicr-uat-unrelated-7 aicr-uat- aicr-testgrid-vpc aicr-uat-day--7 \
         aicr-testgrid aicr-testgrid-7 aicr-prod-7 aicr- aicr \
         some-aicr-uat-123 aicr-uat-123-vpc aicr-uat-day-h100- \
         aicr-demo1 aicr-day-gcp-h100 aicr-testgrid-staging \
         some-aicr-123 aicr-123-vpc ; do
    check "rejects '${n}'" "SKIP:not-allowlisted" "$(classify "$n")"
done
check "rejects missing run id" "SKIP:not-allowlisted" "$(classify aicr-uat-manual)"

echo "classify (liveness gate):"
for st in queued in_progress waiting pending requested; do
    GH_STUB="ok:${st}:$(ago 99)"
    check "skips active run (${st})" "SKIP:run-active(${st},run 7)" "$(classify aicr-uat-7)"
done
# Only `completed` may be reaped: a status GitHub adds later must fail closed,
# not fall through the case as "not active" and get destroyed on age alone.
for st in some_new_status neutral timed_out; do
    GH_STUB="ok:${st}:$(ago 99)"
    check "skips unsupported status (${st})" "SKIP:run-status-unsupported(${st},run 7)" "$(classify aicr-uat-7)"
done

echo "classify (fail closed on ambiguity):"
GH_STUB=500
check "skips on API error" "SKIP:gh-api-error(run 7)" "$(classify aicr-uat-7)"
GH_STUB=nofield
check "skips on incomplete run JSON" "SKIP:incomplete-run-json(run 7)" "$(classify aicr-uat-7)"
GH_STUB="ok:completed:not-a-timestamp"
check "skips on unparsable updated_at" "SKIP:bad-updated-at(not-a-timestamp)" "$(classify aicr-uat-7)"

echo "classify (404 requires a reachable repo):"
GH_STUB=404
REPO_REACHABLE=no
check "skips 404 when repo unproven" "SKIP:gh-api-error(run 7)" "$(classify aicr-uat-7)"
REPO_REACHABLE=yes
check "reaps 404 when repo proven" "REAP" "$(classify aicr-uat-7)"
# Narrowness guard: only the exact `HTTP 404` token counts as a definitive
# run-level 404. An error that merely CONTAINS "404" must stay a fail-closed skip
# EVEN with the repo proven reachable, so a future loosening of classify()'s grep
# (e.g. to a bare "404") can't silently widen the purged-run reap path.
GH_STUB=404plain
check "skips bare-404 text even when repo proven" "SKIP:gh-api-error(run 7)" "$(classify aicr-uat-7)"

echo "classify (age floors):"
REPO_REACHABLE=yes
# Boundary cases use an explicit nightly floor (6h) via a plain assignment —
# classify() reads the global at call time — so the arithmetic is exercised at a
# known threshold independent of the shipped 2h default asserted above.
NIGHTLY_MIN_AGE_HOURS=6
GH_STUB="ok:completed:$(ago 2)"
check "nightly under floor" "SKIP:too-young(2h < 6h)" "$(classify aicr-uat-7)"
GH_STUB="ok:completed:$(ago 8)"
check "nightly over floor" "REAP" "$(classify aicr-uat-7)"
GH_STUB="ok:completed:$(ago 8)"
check "daytime under floor" "SKIP:too-young(8h < 24h)" "$(classify aicr-uat-day-gcp-h100-7)"
GH_STUB="ok:completed:$(ago 30)"
check "daytime over floor" "REAP" "$(classify aicr-uat-day-gcp-h100-7)"

echo "uat_lifecycle_active (fail-safe liveness):"
# Only the uat-run.yaml workflow list drives this, so GH_STUB is irrelevant here.
# The three fail-safe cases (error/malformed/nullruns) must all read as "active".
LIFECYCLE_STUB=active;    uat_lifecycle_active; check "active when a lifecycle run is in flight" "0" "$?"
LIFECYCLE_STUB=idle;      uat_lifecycle_active; check "idle when none in flight"                 "1" "$?"
LIFECYCLE_STUB=error;     uat_lifecycle_active; check "fails safe (active) on api error"         "0" "$?"
LIFECYCLE_STUB=malformed; uat_lifecycle_active; check "fails safe (active) on missing field"     "0" "$?"
LIFECYCLE_STUB=nullruns;  uat_lifecycle_active; check "fails safe (active) on null workflow_runs" "0" "$?"

echo "classify (lifecycle liveness):"
# A daytime deployment old enough to reap must still DEFER while an evening
# daytime-DOWN (a uat-run.yaml run) is tearing down the same reservation — its live
# run id differs from the daytime-UP id in the name, so this is the only gate that
# can see it. Nightly is unaffected: its owning run IS what the run-status gate
# already checked.
REPO_REACHABLE=yes
GH_STUB="ok:completed:$(ago 30)"
LIFECYCLE_STUB=active
check "defers daytime reap while a lifecycle run is active" "SKIP:lifecycle-active(run 7)" "$(classify aicr-uat-day-gcp-h100-7)"
check "nightly ignores lifecycle liveness"                  "REAP"                          "$(classify aicr-uat-7)"
LIFECYCLE_STUB=idle
check "reaps daytime when no lifecycle run active"          "REAP"                          "$(classify aicr-uat-day-gcp-h100-7)"

echo "has_managed_state:"
# The orphan class this gate exists for is a deployment whose every NAMED resource
# is gone but whose service accounts and IAM bindings survive, so "still holds a
# managed resource" is what nominates it. Every ambiguous answer must be "no":
# nominating nothing leaves the orphan for a later cycle, which is the safe
# direction, whereas a false yes hands an id to the destroy path.
STATE_DIR="${STUB_DIR}/states"
mkdir -p "${STATE_DIR}"
export GCLOUD_CAT_DIR="${STATE_DIR}"
printf '{"resources":[{"mode":"managed","type":"google_service_account"}]}\n' >"${STATE_DIR}/dep-managed.json"
printf '{"resources":[{"mode":"data","type":"google_project"},{"mode":"data","type":"http"}]}\n' >"${STATE_DIR}/dep-dataonly.json"
printf '{"resources":[]}\n' >"${STATE_DIR}/dep-emptied.json"
printf 'not json at all\n' >"${STATE_DIR}/dep-garbage.json"
BASE="gs://cluster-state-eidosx/deployments/us-central1"
has_managed_state "${BASE}/dep-managed/default.tfstate"
check "yes on a surviving managed resource" "0" "$?"
has_managed_state "${BASE}/dep-dataonly/default.tfstate"
check "no on a data-only state" "1" "$?"
has_managed_state "${BASE}/dep-emptied/default.tfstate"
check "no on an emptied state" "1" "$?"
has_managed_state "${BASE}/dep-garbage/default.tfstate"
check "no on unparsable state JSON" "1" "$?"
has_managed_state "${BASE}/dep-absent/default.tfstate"
check "no on an unreadable object" "1" "$?"

echo "discover_gcp_state:"
if ! command -v yq >/dev/null 2>&1; then
    echo "  SKIP: no yq (the .deployment.location lookup needs it)"
else
    CFG="${STUB_DIR}/cluster-config.yaml"
    LS_FIXTURE="${STUB_DIR}/listing.txt"
    export JANITOR_CONFIG="${CFG}" GCP_PROJECT_ID=eidosx GCLOUD_LS_FIXTURE="${LS_FIXTURE}"
    printf 'deployment:\n  id: aicr-uat\n  location: us-central1\n' >"${CFG}"
    # Sizes and the trailing summary mirror a real `gcloud storage ls -l`: an
    # emptied state is a few hundred bytes, one still holding resources is tens
    # of KB. Only dep-managed satisfies BOTH stages — dep-emptied is filtered on
    # size, dep-dataonly owns no cloud resource, and dep-absent cannot be read.
    cat >"${LS_FIXTURE}" <<EOF
    159556  2026-08-24T02:19:31Z  ${BASE}/dep-managed/default.tfstate
       181  2026-09-14T03:11:02Z  ${BASE}/dep-emptied/default.tfstate
     26486  2026-07-02T11:45:00Z  ${BASE}/dep-dataonly/default.tfstate
     73522  2026-07-05T09:00:00Z  ${BASE}/dep-absent/default.tfstate
TOTAL: 4 objects, 259745 bytes.
EOF
    check "nominates only states holding managed resources" "dep-managed" "$(discover_gcp_state 2>/dev/null)"

    # The summary row, a non-numeric size, and a neighbouring object whose name
    # merely STARTS with default.tfstate must all fall out of the listing parse.
    cat >"${LS_FIXTURE}" <<EOF
TOTAL: 1 objects, 100 bytes.
garbage row carrying no size at all
       abc  2026-01-01T00:00:00Z  ${BASE}/dep-managed/default.tfstate
    159556  2026-08-24T02:19:31Z  ${BASE}/dep-managed/default.tfstate.backup
EOF
    check "ignores summary, malformed, and non-tfstate rows" "" "$(discover_gcp_state 2>/dev/null)"

    # Both inputs the discovery depends on must nominate NOTHING when unavailable,
    # rather than falling back to a bucket path built from an empty location.
    printf 'deployment:\n  id: aicr-uat\n' >"${CFG}"
    check "nominates nothing when location is absent" "" "$(discover_gcp_state 2>/dev/null)"
    printf 'deployment:\n  id: aicr-uat\n  location: us-central1\n' >"${CFG}"
    check "nominates nothing when the listing fails" "" "$(GCLOUD_LS_FIXTURE='' discover_gcp_state 2>/dev/null)"

    # A listing that emits rows and THEN fails stays best-effort, matching
    # run_discovery's documented contract for all three clouds: the partial
    # result is still reconciled and the failure is surfaced as a ::warning::,
    # because discarding it would look identical to an empty fleet. Safe here
    # because a short listing can only UNDER-nominate, and each row it does
    # yield is re-verified against the state object and then against the run.
    cat >"${LS_FIXTURE}" <<EOF
    159556  2026-08-24T02:19:31Z  ${BASE}/dep-managed/default.tfstate
EOF
    check "keeps a truncated listing's rows" "dep-managed" \
        "$(GCLOUD_LS_TRUNCATED=1 discover_gcp_state 2>/dev/null)"
    check "warns about the truncated listing" "1" \
        "$(GCLOUD_LS_TRUNCATED=1 discover_gcp_state 2>&1 >/dev/null | grep -c '^::warning::.*tfstate.*failed')"
fi

echo "azure reap re-login:"
# Every Azure reap must re-login before it touches state or runs the actuator:
# the job's azure/login session expires mid-sweep, and a reap that skipped the
# refresh would fail AADSTS700024 for every deployment after the first. A failed
# re-login must count as a failed reap with no destroy attempted. `az` and
# `docker` are stubbed to append to a trace; az_federated_relogin is overridden.
AZ_TRACE="${STUB_DIR}/az-trace"
cat >"${STUB_DIR}/az" <<STUB
#!/usr/bin/env bash
echo "az \$1" >>"${AZ_TRACE}"
exit 1
STUB
cat >"${STUB_DIR}/docker" <<STUB
#!/usr/bin/env bash
echo "docker" >>"${AZ_TRACE}"
STUB
chmod +x "${STUB_DIR}/az" "${STUB_DIR}/docker"
mkdir -p "${STUB_DIR}/home/.azure"
AZ_CFG="${STUB_DIR}/azure-config.yaml"
printf 'deployment:\n  id: aicr-uat\n  location: westus\n  destroy: false\n' >"${AZ_CFG}"
AZ_REAP_LOG="${STUB_DIR}/azure-reap.log"
azure_reap() { # azure_reap <relogin-rc>; echoes "rc=<n> trace=<calls>"; output in AZ_REAP_LOG
    rm -f "${AZ_TRACE}"
    local rc relogin_rc="$1"
    (
        export CLOUD=azure DRY_RUN=false HOME="${STUB_DIR}/home"
        export JANITOR_CONFIG="${AZ_CFG}" JANITOR_ACTUATOR_IMAGE=stub
        export AZURE_SUBSCRIPTION_ID=sub
        # shellcheck disable=SC2329  # invoked by the sourced reap()
        az_federated_relogin() { echo "relogin" >>"${AZ_TRACE}"; return "${relogin_rc}"; }
        reap aicr-uat-7 >"${AZ_REAP_LOG}" 2>&1
    )
    rc=$?
    echo "rc=${rc} trace=$(tr '\n' ',' <"${AZ_TRACE}" 2>/dev/null)"
}
# reap() stages its config with GNU `mktemp --suffix`; on a BSD host forward to
# gmktemp, as for date above.
if ! mktemp -u --suffix=.yaml >/dev/null 2>&1 && command -v gmktemp >/dev/null 2>&1; then
    printf '#!/usr/bin/env bash\nexec gmktemp "$@"\n' >"${STUB_DIR}/mktemp"
    chmod +x "${STUB_DIR}/mktemp"
    hash -r # mktemp already resolved to the BSD binary when STUB_DIR was created
fi
if ! mktemp -u --suffix=.yaml >/dev/null 2>&1; then
    echo "  SKIP: no GNU mktemp (install coreutils for gmktemp)"
else
    check "re-logins before state access and destroy" "rc=0 trace=relogin,az storage,docker," "$(azure_reap 0)"
    check "failed re-login fails the reap, no destroy"  "rc=1 trace=relogin,"                  "$(azure_reap 1)"
    check "failed re-login is an ::error::"             "1" \
        "$(grep -c '^::error::janitor could not refresh the az session for aicr-uat-7 ' "${AZ_REAP_LOG}")"
    STAGE_LOG="${STUB_DIR}/stage-fail.log"
    (
        export CLOUD=gcp DRY_RUN=true JANITOR_CONFIG="${STUB_DIR}/no-such-config.yaml"
        reap aicr-uat-7 >"${STAGE_LOG}" 2>&1
    )
    check "unreadable config fails the reap"            "1" "$?"
    check "unreadable config is an ::error::"           "1" \
        "$(grep -c '^::error::janitor could not stage destroy config for aicr-uat-7 ' "${STAGE_LOG}")"

    echo "aws reap staging:"
    # GB300's committed config carries a placeholder instanceType that the
    # actuator's pre-destroy `terraform refresh` would look up, so reap() must
    # substitute it from GPU_INSTANCE_TYPE while staging, or refuse before any
    # LB helper, docker, or aws call. These stubs live in their own directory,
    # prepended to PATH only inside aws_reap's subshell. aws and kubectl fail;
    # docker records the config it was handed.
    AWS_STUBS="${STUB_DIR}/aws-stubs"
    AWS_TRACE="${AWS_STUBS}/trace"
    AWS_STAGED="${AWS_STUBS}/staged.yaml"
    AWS_LOG="${AWS_STUBS}/reap.log"
    mkdir -p "${AWS_STUBS}"
    for cli in aws kubectl; do
        printf '#!/usr/bin/env bash\necho "%s $*" >>"%s"\nexit 1\n' "${cli}" "${AWS_TRACE}" >"${AWS_STUBS}/${cli}"
    done
    cat >"${AWS_STUBS}/docker" <<STUB
#!/usr/bin/env bash
echo "docker" >>"${AWS_TRACE}"
for a in "\$@"; do
    case "\${a}" in CONFIG_CONTENT=*) printf '%s' "\${a#CONFIG_CONTENT=}" | base64 -d >"${AWS_STAGED}" ;; esac
done
exit 0
STUB
    chmod +x "${AWS_STUBS}/aws" "${AWS_STUBS}/kubectl" "${AWS_STUBS}/docker"

    # aws_reap <config> <dry-run> [gpu-instance-type]: reap aicr-uat-7 with
    # CLOUD=aws; GPU_INSTANCE_TYPE is unset when the third argument is absent.
    # Reports through REAP_RC, REAP_DOCKER and REAP_AWS (call counts); reap's
    # output lands in AWS_LOG and the config docker received in AWS_STAGED.
    aws_reap() {
        : >"${AWS_TRACE}"
        rm -f "${AWS_STAGED}"
        (
            PATH="${AWS_STUBS}:${PATH}"
            export CLOUD=aws DRY_RUN="$2" JANITOR_CONFIG="$1" JANITOR_ACTUATOR_IMAGE=stub
            export AWS_REGION=us-east-2 AWS_ACCESS_KEY_ID=dummy AWS_SECRET_ACCESS_KEY=dummy AWS_SESSION_TOKEN=dummy
            if [ "$#" -ge 3 ]; then export GPU_INSTANCE_TYPE="$3"; else unset GPU_INSTANCE_TYPE; fi
            reap aicr-uat-7 >"${AWS_LOG}" 2>&1
        )
        REAP_RC=$?
        REAP_DOCKER="$(grep -c '^docker$' "${AWS_TRACE}")"
        REAP_AWS="$(grep -c '^aws ' "${AWS_TRACE}")"
    }
    staged() { yq -r "$1" "${AWS_STAGED}" 2>/dev/null; }
    # committed <config> <expr>: the value as committed, so a config edit does
    # not read as a staging regression. A missing value prints a sentinel that
    # no staged value matches, so the check cannot pass on two empties.
    committed() {
        local v
        v="$(yq -r "$2" "$1" 2>/dev/null)"
        if [ -n "${v}" ] && [ "${v}" != null ]; then echo "${v}"; else echo "<no $2 in $1>"; fi
    }
    nonzero() { [ "$1" -ne 0 ] && echo nonzero || echo zero; }

    PLACEHOLDER=gb300-instance-type-from-secret
    GB300_CFG="${STUB_DIR}/cluster-config-gb300.yaml"
    GB300_LABELLED="${STUB_DIR}/cluster-config-gb300-labelled.yaml"
    CT_CFG="${STUB_DIR}/cluster-config-ct.yaml"
    cp "${REPO_ROOT}/tests/uat/aws/cluster-config-gb300.yaml" "${GB300_CFG}"
    cp "${REPO_ROOT}/tests/uat/aws/cluster-config-ct.yaml" "${CT_CFG}"
    cp "${GB300_CFG}" "${GB300_LABELLED}"
    PLACEHOLDER="${PLACEHOLDER}" yq -i '.compute.eks.nodeGroups.system.labels.note = strenv(PLACEHOLDER)' "${GB300_LABELLED}"

    # Only the fields named here are asserted, so a later staging change leaves
    # these cases valid.
    # (a) the placeholder is substituted in every instanceType map, and only there.
    aws_reap "${GB300_CFG}" false gb300-test.type
    check "gb300 with the secret: reap succeeds"        "0" "${REAP_RC}"
    check "gb300 with the secret: one docker call"      "1" "${REAP_DOCKER}"
    check "gb300 with the secret: gpu-worker instanceType is the secret" "gb300-test.type" \
        "$(staged '.compute.eks.nodeGroups.workers[] | select(.name == "gpu-worker") | .instanceType')"
    check "gb300 with the secret: system instanceType unchanged" \
        "$(committed "${GB300_CFG}" '.compute.eks.nodeGroups.system.instanceType')" \
        "$(staged '.compute.eks.nodeGroups.system.instanceType')"
    check "gb300 with the secret: no placeholder staged" "0" "$(grep -c "${PLACEHOLDER}" "${AWS_STAGED}" 2>/dev/null)"
    check "gb300 with the secret: staged id"            "aicr-uat-7" "$(staged '.deployment.id')"
    check "gb300 with the secret: staged destroy"       "true" "$(staged '.deployment.destroy')"
    # Guard (passes before and after by design): reap() does not touch the
    # backend/provider region split, so it reaches the actuator as committed.
    check "guard: gb300 location staged unchanged" \
        "$(committed "${GB300_CFG}" '.deployment.location')" "$(staged '.deployment.location')"
    check "guard: gb300 stateLocation staged unchanged" \
        "$(committed "${GB300_CFG}" '.deployment.stateLocation')" "$(staged '.deployment.stateLocation')"

    # (b) without the secret, staging refuses before any LB helper, docker, or aws call.
    for secret in empty unset; do
        if [ "${secret}" = empty ]; then aws_reap "${GB300_CFG}" false ""; else aws_reap "${GB300_CFG}" false; fi
        check "gb300 with the secret ${secret}: reap fails"     "nonzero" "$(nonzero "${REAP_RC}")"
        check "gb300 with the secret ${secret}: no docker call" "0" "${REAP_DOCKER}"
        check "gb300 with the secret ${secret}: no aws call"    "0" "${REAP_AWS}"
        check "gb300 with the secret ${secret}: ::error:: names AWS_GB300_INSTANCE_TYPE" "1" \
            "$(grep -c '^::error::.*AWS_GB300_INSTANCE_TYPE' "${AWS_LOG}")"
    done

    # (c) staging, so a dry run fails the same way rather than reporting a reap
    # that could not run.
    aws_reap "${GB300_CFG}" true ""
    check "gb300 dry-run without the secret: reap fails"     "nonzero" "$(nonzero "${REAP_RC}")"
    check "gb300 dry-run without the secret: no docker call" "0" "${REAP_DOCKER}"

    # (d) a placeholder outside any instanceType survives substitution: refuse.
    aws_reap "${GB300_LABELLED}" false gb300-test.type
    check "gb300 placeholder as a label value: reap fails"     "nonzero" "$(nonzero "${REAP_RC}")"
    check "gb300 placeholder as a label value: no docker call" "0" "${REAP_DOCKER}"

    # Guard (passes before and after by design): a config without the
    # placeholder stages exactly as before, whatever GPU_INSTANCE_TYPE holds.
    aws_reap "${CT_CFG}" false ""
    check "guard: ct without the secret: reap succeeds"   "0" "${REAP_RC}"
    check "guard: ct without the secret: one docker call" "1" "${REAP_DOCKER}"
    check "guard: ct gpu-worker instanceType unchanged" \
        "$(committed "${CT_CFG}" '.compute.eks.nodeGroups.workers[] | select(.name == "gpu-worker") | .instanceType')" \
        "$(staged '.compute.eks.nodeGroups.workers[] | select(.name == "gpu-worker") | .instanceType')"
    check "guard: ct system instanceType unchanged" \
        "$(committed "${CT_CFG}" '.compute.eks.nodeGroups.system.instanceType')" \
        "$(staged '.compute.eks.nodeGroups.system.instanceType')"

    echo "aws reap staging (admin roles):"
    # The actuator's pre-destroy refresh reads every adminRoles name with
    # iam:GetRole, which the janitor's role may not hold, so every AWS destroy
    # is staged with none. The CT config commits nvsentinel-e2e-runner-role.
    # admin_roles_case <label> <gpu-worker type> <location> <stateLocation> <aws_reap args...>
    admin_roles_case() {
        local label="$1" itype="$2" loc="$3" sloc="$4"
        shift 4
        aws_reap "$@"
        check "${label}: reap succeeds"            "0" "${REAP_RC}"
        check "${label}: staged adminRoles empty"  "[]" "$(staged '.cluster.eks.adminRoles')"
        check "${label}: gpu-worker instanceType"  "${itype}" \
            "$(staged '.compute.eks.nodeGroups.workers[] | select(.name == "gpu-worker") | .instanceType')"
        check "${label}: staged id"                "aicr-uat-7" "$(staged '.deployment.id')"
        check "${label}: staged destroy"           "true" "$(staged '.deployment.destroy')"
        check "${label}: location unchanged"       "${loc}" "$(staged '.deployment.location')"
        check "${label}: stateLocation unchanged"  "${sloc}" "$(staged '.deployment.stateLocation')"
    }
    admin_roles_case "gb300 admin roles" gb300-test.type \
        "$(committed "${GB300_CFG}" '.deployment.location')" "$(committed "${GB300_CFG}" '.deployment.stateLocation')" \
        "${GB300_CFG}" false gb300-test.type
    # CT commits no stateLocation, so the staged one stays null.
    admin_roles_case "ct admin roles" \
        "$(committed "${CT_CFG}" '.compute.eks.nodeGroups.workers[] | select(.name == "gpu-worker") | .instanceType')" \
        "$(committed "${CT_CFG}" '.deployment.location')" null "${CT_CFG}" false ""

    echo "aws reap retry (#4609):"
    # A node group left outside Terraform state fails every destroy at
    # DeleteCluster, so the retry after a failed destroy must sweep the
    # deployment's node groups first. SCRIPT_DIR points reap() at stub helpers
    # that only record their argv, and docker fails its first call.
    AWS_RETRY="${STUB_DIR}/aws-retry"
    AWS_RETRY_TRACE="${AWS_RETRY}/trace"
    mkdir -p "${AWS_RETRY}"
    for helper in uat-aws-cleanup-lb.sh uat-aws-cleanup-nodegroups.sh; do
        printf '#!/usr/bin/env bash\necho "%s $*" >>"%s"\nexit 0\n' "${helper}" "${AWS_RETRY_TRACE}" >"${AWS_RETRY}/${helper}"
        chmod +x "${AWS_RETRY}/${helper}"
    done
    cat >"${AWS_RETRY}/docker" <<STUB
#!/usr/bin/env bash
echo "docker" >>"${AWS_RETRY_TRACE}"
[ "\$(grep -c '^docker\$' "${AWS_RETRY_TRACE}")" -ge "\${DOCKER_OK_FROM:-1}" ]
STUB
    chmod +x "${AWS_RETRY}/docker"
    # aws_retry_reap <first docker call that succeeds>: enforce-mode reap of
    # aicr-uat-7 with the CT config. Reports through REAP_RC and REAP_ORDER (the
    # helper and docker calls, comma-joined in call order).
    aws_retry_reap() {
        : >"${AWS_RETRY_TRACE}"
        (
            PATH="${AWS_RETRY}:${AWS_STUBS}:${PATH}"
            # shellcheck disable=SC2034  # read by the sourced reap()
            SCRIPT_DIR="${AWS_RETRY}"
            export CLOUD=aws DRY_RUN=false JANITOR_CONFIG="${CT_CFG}" JANITOR_ACTUATOR_IMAGE=stub
            export AWS_REGION=us-east-2 AWS_ACCESS_KEY_ID=dummy AWS_SECRET_ACCESS_KEY=dummy AWS_SESSION_TOKEN=dummy
            export DOCKER_OK_FROM="$1"
            reap aicr-uat-7 >"${AWS_LOG}" 2>&1
        )
        REAP_RC=$?
        REAP_ORDER="$(tr '\n' ',' <"${AWS_RETRY_TRACE}")"
    }
    aws_retry_reap 2
    check "failed first destroy: reap succeeds on the retry" "0" "${REAP_RC}"
    check "failed first destroy: node groups swept between the two destroys" \
        "uat-aws-cleanup-lb.sh graceful aicr-uat-7,docker,uat-aws-cleanup-lb.sh sweep aicr-uat-7,uat-aws-cleanup-nodegroups.sh aicr-uat-7,docker," \
        "${REAP_ORDER}"
    aws_retry_reap 1
    check "guard: clean destroy: no sweep, no retry" \
        "uat-aws-cleanup-lb.sh graceful aicr-uat-7,docker," "${REAP_ORDER}"
    aws_retry_reap 3
    check "both destroys fail: reap fails" "nonzero" "$(nonzero "${REAP_RC}")"
    check "both destroys fail: still exactly one retry" "2" "$(grep -c '^docker$' "${AWS_RETRY_TRACE}")"

    echo "gcp/azure reap staging:"
    # Guard (passes before and after by design): only AWS staging touches
    # .cluster.eks. The AWS stubs' docker captures the staged config.
    printf '{}\n' >"${AWS_STUBS}/gcp-key.json"
    # stage_reap <cloud>: reap aicr-uat-7 in enforce mode with that cloud's committed config.
    stage_reap() {
        rm -f "${AWS_STAGED}"
        (
            PATH="${AWS_STUBS}:${PATH}"
            export CLOUD="$1" DRY_RUN=false JANITOR_CONFIG="${REPO_ROOT}/tests/uat/$1/cluster-config.yaml"
            export JANITOR_ACTUATOR_IMAGE=stub GCP_PROJECT_ID=eidosx GOOGLE_GHA_CREDS_PATH="${AWS_STUBS}/gcp-key.json"
            export AZURE_SUBSCRIPTION_ID=sub HOME="${STUB_DIR}/home"
            # shellcheck disable=SC2329  # invoked by the sourced reap()
            az_federated_relogin() { return 0; }
            reap aicr-uat-7 >"${AWS_LOG}" 2>&1
        )
    }
    for cloud in gcp azure; do
        stage_reap "${cloud}"
        check "guard: ${cloud} staged id"                 "aicr-uat-7" "$(staged '.deployment.id')"
        check "guard: ${cloud} staged with no .cluster.eks" "false" "$(staged '.cluster | has("eks")')"
    done

    echo "azure_sweep_aks:"
    # Azure sweep-and-retry stubs, in their own directory and prepended only
    # inside the helpers' subshells. az logs its argv to AZR_ARGV; `aks show`
    # exits AZ_SHOW_RC (printing an error when nonzero), `aks delete` exits
    # AZ_DELETE_RC and `aks wait` exits AZ_WAIT_RC, each appending to AZR_TRACE;
    # any other az call fails. docker appends "destroy" to AZR_TRACE when its
    # az config mount exists (else "destroy-without-az-config"), records the
    # staged deployment id in AZR_IDS, and exits 1 for DOCKER_FAIL_ID when set,
    # otherwise the next code in DOCKER_RCS (0 past the end).
    AZR_STUBS="${STUB_DIR}/azure-retry-stubs"
    export AZR_TRACE="${AZR_STUBS}/trace" AZR_ARGV="${AZR_STUBS}/az-argv" AZR_IDS="${AZR_STUBS}/actuator-ids"
    AZR_LOG="${AZR_STUBS}/out.log"
    mkdir -p "${AZR_STUBS}"
    cat >"${AZR_STUBS}/az" <<'STUB'
#!/usr/bin/env bash
echo "az $*" >>"${AZR_ARGV}"
case "${1:-} ${2:-}" in
    "aks show")
        echo show >>"${AZR_TRACE}"
        [ "${AZ_SHOW_RC:-0}" -eq 0 ] || printf '(ResourceNotFound) stub\nsecond line\n' >&2
        exit "${AZ_SHOW_RC:-0}" ;;
    "aks delete") echo delete >>"${AZR_TRACE}"; exit "${AZ_DELETE_RC:-0}" ;;
    "aks wait")   echo wait >>"${AZR_TRACE}"; exit "${AZ_WAIT_RC:-0}" ;;
esac
exit 1
STUB
    cat >"${AZR_STUBS}/docker" <<'STUB'
#!/usr/bin/env bash
id="" mount=""
for a in "$@"; do
    case "${a}" in
        CONFIG_CONTENT=*) id="$(printf '%s' "${a#CONFIG_CONTENT=}" | base64 -d | yq -r '.deployment.id')" ;;
        *:/home/builder/.azure) mount="${a%:/home/builder/.azure}" ;;
    esac
done
if [ -n "${mount}" ] && [ -d "${mount}" ]; then echo destroy; else echo destroy-without-az-config; fi >>"${AZR_TRACE}"
echo "${id}" >>"${AZR_IDS}"
if [ -n "${DOCKER_FAIL_ID:-}" ]; then
    [ "${id}" = "${DOCKER_FAIL_ID}" ] && exit 1
    exit 0
fi
read -r -a rcs <<<"${DOCKER_RCS:-0}"
n="$(grep -c . "${AZR_IDS}")"
exit "${rcs[n - 1]:-0}"
STUB
    chmod +x "${AZR_STUBS}/az" "${AZR_STUBS}/docker"

    # azure_sweep <id> [show-rc] [delete-rc] [wait-rc]: echoes "rc=<n> az=<argv
    # lines, ;-terminated>"; the sweep's output lands in AZR_LOG.
    azure_sweep() {
        : >"${AZR_TRACE}"
        : >"${AZR_ARGV}"
        (
            PATH="${AZR_STUBS}:${PATH}"
            export AZURE_SUBSCRIPTION_ID=sub AZ_SHOW_RC="${2:-0}" AZ_DELETE_RC="${3:-0}" AZ_WAIT_RC="${4:-0}"
            azure_sweep_aks "$1" >"${AZR_LOG}" 2>&1
        )
        echo "rc=$? az=$(tr '\n' ';' <"${AZR_ARGV}")"
    }
    SHOW7="az aks show --resource-group aicr-uat-7-rg --name aicr-uat-7 --subscription sub"
    DELETE7="az aks delete --resource-group aicr-uat-7-rg --name aicr-uat-7 --subscription sub --yes --no-wait"
    WAIT7="az aks wait --deleted --resource-group aicr-uat-7-rg --name aicr-uat-7 --subscription sub --timeout 900"
    check "deletes the deployment's own AKS cluster, bounded wait" \
        "rc=0 az=${SHOW7};${DELETE7};${WAIT7};" "$(azure_sweep aicr-uat-7)"
    check "no delete when show fails"                "rc=0 az=${SHOW7};"            "$(azure_sweep aicr-uat-7 1)"
    check "show failure is logged with its error on one line" "1" \
        "$(grep -c "no AKS cluster aicr-uat-7 to sweep, or az aks show failed: (ResourceNotFound) stub second line" "${AZR_LOG}")"
    check "no wait when delete fails"                "rc=0 az=${SHOW7};${DELETE7};" "$(azure_sweep aicr-uat-7 0 1)"
    check "delete failure is logged"                 "1" \
        "$(grep -c 'AKS delete failed for aicr-uat-7; the retry decides the reap' "${AZR_LOG}")"
    check "failed wait still returns 0"              "rc=0 az=${SHOW7};${DELETE7};${WAIT7};" \
        "$(azure_sweep aicr-uat-7 0 0 1)"
    check "failed wait is logged"                    "1" \
        "$(grep -c 'AKS delete of aicr-uat-7 did not complete; the retry decides the reap' "${AZR_LOG}")"
    check "deletes a daytime deployment's AKS cluster" "1" \
        "$(azure_sweep aicr-uat-day-gh1-0-7 | grep -c 'az aks delete --resource-group aicr-uat-day-gh1-0-7-rg --name aicr-uat-day-gh1-0-7 ')"
    for n in '' aicr-uat-identity aicr-uat-7-rg 'aicr-uat-7 x' 'aicr-uat-*'; do
        check "no az call for '${n}'" "rc=0 az=" "$(azure_sweep "${n}")"
    done

    echo "azure reap sweep and retry:"
    # azure_retry_reap <docker-rcs> <relogin-rcs>: reap aicr-uat-7 on azure in
    # enforce mode, docker and az_federated_relogin returning the listed codes
    # call by call (0 past the end). Echoes "rc=<n> trace=<calls>".
    azure_retry_reap() {
        : >"${AZR_TRACE}"
        : >"${AZR_ARGV}"
        : >"${AZR_IDS}"
        (
            PATH="${AZR_STUBS}:${PATH}"
            export CLOUD=azure DRY_RUN=false HOME="${STUB_DIR}/home" DOCKER_RCS="$1"
            export JANITOR_CONFIG="${AZ_CFG}" JANITOR_ACTUATOR_IMAGE=stub AZURE_SUBSCRIPTION_ID=sub
            read -r -a relogin_rcs <<<"$2"
            # shellcheck disable=SC2329  # invoked by the sourced reap()
            az_federated_relogin() {
                echo relogin >>"${AZR_TRACE}"
                return "${relogin_rcs[$(grep -c '^relogin$' "${AZR_TRACE}") - 1]:-0}"
            }
            reap aicr-uat-7 >"${AZR_LOG}" 2>&1
        )
        echo "rc=$? trace=$(tr '\n' ',' <"${AZR_TRACE}")"
    }
    check "retry after a failed destroy succeeds" \
        "rc=0 trace=relogin,destroy,relogin,show,delete,wait,relogin,destroy," "$(azure_retry_reap '1 0' '0')"
    check "both destroys fail: the retry's rc is the result" \
        "rc=3 trace=relogin,destroy,relogin,show,delete,wait,relogin,destroy," "$(azure_retry_reap '1 3' '0')"
    check "relogin fails after the first failure: no sweep, no retry" \
        "rc=1 trace=relogin,destroy,relogin,"                             "$(azure_retry_reap '1' '0 1')"
    check "relogin fails after the sweep: no retry" \
        "rc=1 trace=relogin,destroy,relogin,show,delete,wait,relogin,"         "$(azure_retry_reap '1' '0 0 1')"
    # Guard (passes before and after by design): a first destroy that succeeds sweeps nothing.
    check "guard: a successful destroy sweeps nothing" "rc=0 trace=relogin,destroy," "$(azure_retry_reap '0' '0')"

    echo "main (failed reap):"
    # main_run <dry-run>: main() over three allowlisted azure candidates whose
    # runs finished long ago, the actuator failing only for aicr-uat-8. In a
    # subshell, because main() installs its own EXIT trap.
    main_run() {
        : >"${AZR_TRACE}"
        : >"${AZR_ARGV}"
        : >"${AZR_IDS}"
        (
            PATH="${AZR_STUBS}:${PATH}"
            export CLOUD=azure DRY_RUN="$1" HOME="${STUB_DIR}/home" DOCKER_FAIL_ID=aicr-uat-8
            export JANITOR_CONFIG="${AZ_CFG}" JANITOR_ACTUATOR_IMAGE=stub AZURE_SUBSCRIPTION_ID=sub
            GH_STUB="ok:completed:$(ago 99)"   # exported at the top
            unset ACTIONS_ID_TOKEN_REQUEST_URL GITHUB_STEP_SUMMARY
            # shellcheck disable=SC2329  # invoked by the sourced main()
            discover_azure() { printf '%s\n' aicr-uat-7 aicr-uat-8 aicr-uat-9; }
            # shellcheck disable=SC2329  # invoked by the sourced reap()
            az_federated_relogin() { return 0; }
            main >"${AZR_LOG}" 2>&1
        )
        MAIN_RC=$?
    }
    main_run false
    check "enforce: a failed reap fails the run"         "nonzero" "$(nonzero "${MAIN_RC}")"
    check "enforce: actuator reached for every candidate" "aicr-uat-7,aicr-uat-8,aicr-uat-9," \
        "$(sort -u "${AZR_IDS}" | tr '\n' ',')"
    check "enforce: ::error:: names the failed id"       "1" \
        "$(grep -c '^::error::janitor reap failed for aicr-uat-8 ' "${AZR_LOG}")"
    check "enforce: no retry promise"                    "0" "$(grep -c 'will retry next run' "${AZR_LOG}")"
    main_run true
    check "guard: dry-run returns 0"                     "0" "${MAIN_RC}"
    check "guard: dry-run reaches no actuator"           "0" "$(grep -c . "${AZR_IDS}")"
    check "guard: dry-run makes no az aks call"          "0" "$(grep -c '^az aks ' "${AZR_ARGV}")"
fi

if [[ "${FAILED}" -eq 0 ]]; then
    echo "PASS: uat-janitor decision logic"
else
    echo "FAIL: uat-janitor decision logic"
fi
exit "${FAILED}"
