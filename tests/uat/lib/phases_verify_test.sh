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
# Tests for how phase_verify (tests/uat/lib/phases.sh) pins the evidence signer:
# a first-party EvidenceTrustPolicy when the binary has `--policy`, the
# equivalent --expected-* flags on an older release binary. The stub aicr keeps
# its own AICR_BIN so phases_test.sh's stubs stay untouched.

set -uo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if ! command -v jq >/dev/null 2>&1; then
    if [[ -n "${CI:-}" ]]; then
        echo "FAIL: jq is not installed; phase_verify cannot be verified in CI" >&2
        exit 1
    fi
    echo "SKIP: jq is not installed"
    exit 0
fi

WORK="$(mktemp -d "${TMPDIR:-/tmp}/phases-verify-test.XXXXXX")"
trap 'rm -rf "${WORK}"' EXIT
fails=0
ran=0
pass() { ran=$((ran + 1)); echo "  ok   $1"; }
fail() { ran=$((ran + 1)); echo "FAIL: $1" >&2; fails=$((fails + 1)); }

STUB_BIN="${WORK}/bin"; mkdir -p "${STUB_BIN}"
cat > "${STUB_BIN}/aicr" <<'STUB'
#!/usr/bin/env bash
echo "$*" >> "${STUB_DIR:?}/calls"
[[ "$1 $2" == "trust update" ]] && exit 0
[[ "$1 $2" == "evidence verify" ]] || exit 64
if [[ "$3" == --help ]]; then
    case "${STUB_HELP:-policy}" in
        policy)   printf 'OPTIONS:\n   --policy string  trust policy file\n' ;;
        nopolicy) printf 'OPTIONS:\n   --expected-issuer string  pin\n   --policy-file string  unrelated\n' ;;
        bigpolicy)
            echo '   --policy string  trust policy file'
            for ((i = 0; i < 20000; i++)); do echo "   filler line ${i}"; done ;;
    esac
    exit "${STUB_HELP_RC:-0}"
fi
printf '%s\n' "$@" > "${STUB_DIR}/args"
out=""
while (( $# )); do
    case "$1" in
        --policy) echo "$2" > "${STUB_DIR}/policy-path"; cp "$2" "${STUB_DIR}/policy" ;;
        -o) out="$2" ;;
    esac
    shift
done
echo '{"exit":0}' > "${out}"
exit "${STUB_VERIFY_RC:-0}"
STUB
chmod +x "${STUB_BIN}/aicr"
export AICR_BIN="${STUB_BIN}/aicr"
unset EVIDENCE_SIGNER_WORKFLOW EXPECTED_ISSUER EXPECTED_IDENTITY_REGEXP

# run_verify <case> [env...]: runs phase_verify in a subshell under the runners'
# set -euo pipefail. Call it plainly and read $? on the next line: in an ||
# list errexit is suppressed, subshell included.
run_verify() {
    dir="${WORK}/$1"; shift
    mkdir -p "${dir}/tmp"
    (
        cd "${dir}" || exit 99
        set -euo pipefail
        export STUB_DIR="${dir}" RUNNER_TEMP="${dir}/tmp"
        local kv; for kv in "$@"; do export "${kv?}"; done
        # shellcheck source=/dev/null
        source "${SCRIPT_DIR}/phases.sh"
        phase_verify
    ) > "${dir}/log" 2>&1
}

want_rc() { # <name> <got> <want>
    if [[ "$2" == "$3" ]]; then pass "$1: rc $3"; else fail "$1: rc $2, want $3: $(cat "${dir}/log")"; fi
}

want_args() { # <name> <expected arg>...
    local name="$1"; shift
    if diff <(printf '%s\n' "$@") "${dir}/args" >&2; then pass "${name}: args"; else fail "${name}: args differ"; fi
}

policy_path_case() { # <name> <env>...
    local name="$1" rc; shift
    run_verify "${name}" EVIDENCE_SIGNER_WORKFLOW=uat-aws "$@"; rc=$?
    want_rc "${name}" "${rc}" 0
    local path; path="$(cat "${dir}/policy-path" 2>/dev/null)"
    want_args "${name}" evidence verify ./evidence/pointer.yaml --policy "${path}" -o evidence-result.json -t json
    if [[ "${path}" == "${dir}/tmp/evidence-trust-policy."* && ! -e "${path}" ]]; then
        pass "${name}: policy written under RUNNER_TEMP and removed"
    else
        fail "${name}: policy path '${path}' outside RUNNER_TEMP or left behind"
    fi
    if diff - "${dir}/policy" >&2 <<'YAML'
kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: uat-aws
spec:
  catalogs:
    - match: {name: nvidia, source: embedded}
      evidence:
        signers:
          - class: first-party
            firstParty: {workflows: [uat-aws], branches: ["*"]}
        transparencyLog: required
        legacyEvidence: reject
YAML
    then pass "${name}: policy bytes"; else fail "${name}: policy differs"; fi
}

policy_path_case has-policy STUB_HELP=policy
policy_path_case help-exits-3 STUB_HELP=policy STUB_HELP_RC=3
policy_path_case big-help STUB_HELP=bigpolicy

ISSUER=https://token.actions.githubusercontent.com
IDENTITY='^https://github\.com/NVIDIA/aicr/\.github/workflows/uat-aws\.yaml@refs/heads/.+$'

run_verify fallback EVIDENCE_SIGNER_WORKFLOW=uat-aws STUB_HELP=nopolicy; rc=$?
want_rc fallback "${rc}" 0
want_args fallback evidence verify ./evidence/pointer.yaml \
    --expected-issuer "${ISSUER}" --expected-identity-regexp "${IDENTITY}" -o evidence-result.json -t json

run_verify expected-only "EXPECTED_ISSUER=https://issuer.example" 'EXPECTED_IDENTITY_REGEXP=^a\.b$'; rc=$?
want_rc expected-only "${rc}" 0
want_args expected-only evidence verify ./evidence/pointer.yaml \
    --expected-issuer https://issuer.example --expected-identity-regexp '^a\.b$' -o evidence-result.json -t json

run_verify no-pin; rc=$?
want_rc no-pin "${rc}" 0
want_args no-pin evidence verify ./evidence/pointer.yaml -o evidence-result.json -t json

rejected_case() { # <name> <message substring> <env>...
    local name="$1" msg="$2" rc; shift 2
    run_verify "${name}" "$@"; rc=$?
    want_rc "${name}" "${rc}" 2
    if [[ ! -e "${dir}/calls" ]]; then pass "${name}: nothing invoked"; else fail "${name}: invoked $(cat "${dir}/calls")"; fi
    if grep -qF -- "${msg}" "${dir}/log"; then pass "${name}: message"; else fail "${name}: no '${msg}' in $(cat "${dir}/log")"; fi
}

rejected_case conflict-issuer 'EVIDENCE_SIGNER_WORKFLOW cannot be combined with EXPECTED_ISSUER' \
    EVIDENCE_SIGNER_WORKFLOW=uat-aws "EXPECTED_ISSUER=${ISSUER}"
rejected_case conflict-identity 'EXPECTED_IDENTITY_REGEXP' \
    EVIDENCE_SIGNER_WORKFLOW=uat-aws "EXPECTED_IDENTITY_REGEXP=${IDENTITY}"
rejected_case underscore-name '::error::EVIDENCE_SIGNER_WORKFLOW' EVIDENCE_SIGNER_WORKFLOW=uat_aws
rejected_case injection-name '::error::EVIDENCE_SIGNER_WORKFLOW' 'EVIDENCE_SIGNER_WORKFLOW=x; rm -rf /'

run_verify verify-fails EVIDENCE_SIGNER_WORKFLOW=uat-aws STUB_VERIFY_RC=2; rc=$?
want_rc verify-fails "${rc}" 2
if [[ -s "${dir}/policy-path" && ! -e "$(cat "${dir}/policy-path")" ]]; then
    pass "verify-fails: policy removed"
else
    fail "verify-fails: policy missing or left behind"
fi

echo "phases_verify_test: ${ran} checks, ${fails} failed"
(( fails == 0 ))
