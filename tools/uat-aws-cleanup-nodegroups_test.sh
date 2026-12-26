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

# Unit harness for .github/scripts/uat-aws-cleanup-nodegroups.sh.
# Run directly: bash tools/uat-aws-cleanup-nodegroups_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: stubs `aws` on PATH, so no credential or network call is involved
# and nothing is deleted. The stub records every call, so the assertions check
# which node groups the helper asks AWS to delete and that it never exits
# nonzero once its arguments are valid.
set -uo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HELPER="${REPO_ROOT}/.github/scripts/uat-aws-cleanup-nodegroups.sh"

STUB_DIR="$(mktemp -d)"
trap 'rm -rf "${STUB_DIR}"' EXIT
TRACE="${STUB_DIR}/trace"
OUT="${STUB_DIR}/out"

# Stub `aws eks <op> ...`, driven by:
#   LIST_STUB      ok:<space-separated names> | none | error
#   DELETE_RC      exit code of delete-nodegroup (default 0)
#   DESCRIBE_LIVE  calls of describe-nodegroup that report the group present
#                  before it reports it gone, per node group (default 1);
#                  "forever" keeps every group present; "throttled" fails
#                  every call with a non-NotFound error
#   DESCRIBE_SLEEP seconds each describe-nodegroup call takes (default 0)
cat >"${STUB_DIR}/aws" <<STUB
#!/usr/bin/env bash
echo "aws \$*" >>"${TRACE}"
op="\$2"
ng=""
prev=""
for a in "\$@"; do
    [ "\${prev}" = "--nodegroup-name" ] && ng="\${a}"
    prev="\${a}"
done
case "\${op}" in
    list-nodegroups)
        case "\${LIST_STUB}" in
            ok:*)  echo "\${LIST_STUB#ok:}" ;;
            none)  echo "None" ;;
            *)     echo "An error occurred (ResourceNotFoundException): No cluster found" >&2; exit 254 ;;
        esac ;;
    delete-nodegroup)
        exit "\${DELETE_RC:-0}" ;;
    describe-nodegroup)
        sleep "\${DESCRIBE_SLEEP:-0}"
        if [ "\${DESCRIBE_LIVE:-1}" = throttled ]; then
            echo "An error occurred (ThrottlingException): Rate exceeded" >&2; exit 254
        fi
        [ "\${DESCRIBE_LIVE:-1}" = forever ] && exit 0
        n="\$(grep -cE "describe-nodegroup .*--nodegroup-name \${ng}( |\\\$)" "${TRACE}")"
        [ "\${n}" -le "\${DESCRIBE_LIVE:-1}" ] && exit 0
        echo "An error occurred (ResourceNotFoundException)" >&2; exit 254 ;;
esac
exit 0
STUB
chmod +x "${STUB_DIR}/aws"

FAILED=0
check() { # check <label> <expected> <actual>
    if [[ "$2" == "$3" ]]; then
        echo "  ok   $1"
    else
        echo "  FAIL $1: expected '$2', got '$3'"
        FAILED=1
    fi
}

# run_helper [args...]: run the helper with the stub first on PATH, a zero
# poll interval and the given timeout. Reports through RC, and the trace and
# output files.
run_helper() {
    : >"${TRACE}"
    (
        PATH="${STUB_DIR}:${PATH}"
        export AWS_REGION=us-east-2 NODEGROUP_POLL_INTERVAL=0
        [ "${NO_REGION:-}" = 1 ] && unset AWS_REGION
        export NODEGROUP_DELETE_TIMEOUT="${TIMEOUT:-600}"
        bash "${HELPER}" "$@" >"${OUT}" 2>&1
    )
    RC=$?
}
calls() { grep -c "^aws eks $1 " "${TRACE}"; }

echo "argument validation:"
LIST_STUB=error run_helper
check "missing cluster name exits 2"           "2" "${RC}"
check "missing cluster name makes no aws call" "0" "$(grep -c . "${TRACE}")"
for bad in "aicr-uat-*" "aicr uat" "-aicr" "aicr'uat"; do
    LIST_STUB=error run_helper "${bad}"
    check "invalid name '${bad}' exits 2"           "2" "${RC}"
    check "invalid name '${bad}' makes no aws call" "0" "$(grep -c . "${TRACE}")"
done

NO_REGION=1 LIST_STUB=error run_helper aicr-uat-7
check "unset AWS_REGION exits nonzero"           "nonzero" "$( [ "${RC}" -ne 0 ] && echo nonzero || echo zero)"
check "unset AWS_REGION makes no aws call"       "0" "$(grep -c . "${TRACE}")"

echo "nothing to delete:"
LIST_STUB=error run_helper aicr-uat-7
check "cluster gone: exits 0"          "0" "${RC}"
check "cluster gone: no delete call"   "0" "$(calls delete-nodegroup)"
check "cluster gone: lists this cluster in its region, as text" "1" \
    "$(grep -cx 'aws eks list-nodegroups --region us-east-2 --cluster-name aicr-uat-7 --query nodegroups --output text --cli-connect-timeout 10 --cli-read-timeout 30' "${TRACE}")"
LIST_STUB=none run_helper aicr-uat-7
check "no node groups: exits 0"        "0" "${RC}"
check "no node groups: no delete call" "0" "$(calls delete-nodegroup)"
check "no node groups: says so"        "1" "$(grep -c 'none attached to aicr-uat-7' "${OUT}")"

echo "orphaned node groups:"
# The #4609 shape: one system node group left outside Terraform state, plus a
# second to prove every attached group is handled.
LIST_STUB="ok:aicr-uat-7-system aicr-uat-7-gpu-worker" run_helper aicr-uat-7
check "two groups: exits 0"            "0" "${RC}"
check "two groups: deletes the system group" "1" \
    "$(grep -c '^aws eks delete-nodegroup --region us-east-2 --cluster-name aicr-uat-7 --nodegroup-name aicr-uat-7-system --cli-connect-timeout 10 --cli-read-timeout 30$' "${TRACE}")"
check "two groups: deletes the gpu group" "1" \
    "$(grep -c '^aws eks delete-nodegroup --region us-east-2 --cluster-name aicr-uat-7 --nodegroup-name aicr-uat-7-gpu-worker --cli-connect-timeout 10 --cli-read-timeout 30$' "${TRACE}")"
check "two groups: no other delete"    "2" "$(calls delete-nodegroup)"
check "two groups: lists this cluster in its region, as text" "1" \
    "$(grep -cx 'aws eks list-nodegroups --region us-east-2 --cluster-name aicr-uat-7 --query nodegroups --output text --cli-connect-timeout 10 --cli-read-timeout 30' "${TRACE}")"
for ng in aicr-uat-7-system aicr-uat-7-gpu-worker; do
    check "two groups: describes ${ng} on this cluster in its region" "nonzero" \
        "$( grep -qx "aws eks describe-nodegroup --region us-east-2 --cluster-name aicr-uat-7 --nodegroup-name ${ng} --cli-connect-timeout 10 --cli-read-timeout 30" "${TRACE}" && echo nonzero || echo zero)"
done
check "two groups: every describe is one of those exact lines" "0" \
    "$(grep '^aws eks describe-nodegroup ' "${TRACE}" | grep -vcxE 'aws eks describe-nodegroup --region us-east-2 --cluster-name aicr-uat-7 --nodegroup-name aicr-uat-7-(system|gpu-worker) --cli-connect-timeout 10 --cli-read-timeout 30')"
check "two groups: waits until both are gone" "1" "$(grep -c 'all node groups of aicr-uat-7 deleted' "${OUT}")"
check "two groups: no warning"         "0" "$(grep -c '^::warning::' "${OUT}")"
# Every call is bounded, so one slow request cannot hold the wait far past its deadline.
check "two groups: every aws call carries the per-call timeouts" "0" \
    "$(grep -vc -- ' --cli-connect-timeout 10 --cli-read-timeout 30$' "${TRACE}")"
check "two groups: the trace is not empty" "nonzero" "$( [ -s "${TRACE}" ] && echo nonzero || echo empty)"

echo "failures stay best-effort:"
LIST_STUB="ok:aicr-uat-7-system" DELETE_RC=254 run_helper aicr-uat-7
check "delete refused: exits 0"        "0" "${RC}"
check "delete refused: still waits on the group" "2" "$(calls describe-nodegroup)"
LIST_STUB="ok:aicr-uat-7-system" DESCRIBE_LIVE=forever TIMEOUT=0 run_helper aicr-uat-7
check "still present at the deadline: exits 0" "0" "${RC}"
check "still present at the deadline: ::warning:: names it" "1" \
    "$(grep -c '^::warning::nodegroups: aicr-uat-7-system on aicr-uat-7 still present' "${OUT}")"
# Only ResourceNotFoundException means deleted: a throttled describe must not
# end the wait with a false "deleted".
LIST_STUB="ok:aicr-uat-7-system" DESCRIBE_LIVE=throttled TIMEOUT=1 run_helper aicr-uat-7
check "describe throttled: the describe ran" "nonzero" "$( [ "$(calls describe-nodegroup)" -gt 0 ] && echo nonzero || echo zero)"
check "describe throttled: exits 0"            "0" "${RC}"
check "describe throttled: not reported deleted" "0" "$(grep -c 'deleted' "${OUT}")"
check "describe throttled: ::warning:: names it as still present" "1" \
    "$(grep -c '^::warning::nodegroups: aicr-uat-7-system on aicr-uat-7 still present' "${OUT}")"

# The deadline is checked before every call: once it has passed, no further
# describe starts, however many groups are still pending.
LIST_STUB="ok:aicr-uat-7-system aicr-uat-7-gpu-worker" DESCRIBE_LIVE=forever TIMEOUT=0 run_helper aicr-uat-7
check "past the deadline: no describe starts"  "0" "$(calls describe-nodegroup)"
check "past the deadline: both still reported" "1" \
    "$(grep -c '^::warning::nodegroups: aicr-uat-7-system aicr-uat-7-gpu-worker on aicr-uat-7 still present' "${OUT}")"
# The deadline passes during the first describe of a pass. A check made once
# per pass would still describe the second group; a check before every call
# does not.
LIST_STUB="ok:aicr-uat-7-system aicr-uat-7-gpu-worker" DESCRIBE_LIVE=forever DESCRIBE_SLEEP=3 TIMEOUT=2 run_helper aicr-uat-7
check "deadline passes mid-pass: one describe only" "1" "$(calls describe-nodegroup)"
check "deadline passes mid-pass: both still reported" "1" \
    "$(grep -c '^::warning::nodegroups: aicr-uat-7-system aicr-uat-7-gpu-worker on aicr-uat-7 still present' "${OUT}")"

if [[ "${FAILED}" -eq 0 ]]; then
    echo "PASS: uat-aws-cleanup-nodegroups"
else
    echo "FAIL: uat-aws-cleanup-nodegroups"
fi
exit "${FAILED}"
