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

# Hermetic tests for strict tool-version pins. Go binary metadata, command
# version output, and .settings.yaml reads are stubbed; no network is needed.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK_TOOLS="${SCRIPT_DIR}/check-tools"
# shellcheck source=tools/common
. "${SCRIPT_DIR}/common"
# Unreadable metadata and mismatches are part of the test matrix, so capture
# their exit codes instead of inheriting common's errexit setting.
set +e

STUB_DIR="$(mktemp -d)"
trap 'rm -rf "${STUB_DIR}"' EXIT

APIDIFF_PINNED_VERSION="v0.0.0-20260727155853-b88d891fe743"
APIDIFF_MISMATCH_VERSION="v0.0.0-20260701000000-deadbeefdead"
ADDLICENSE_PINNED_VERSION="v1.2.0"
ADDLICENSE_MISMATCH_VERSION="v1.1.1"
GO_LICENSES_PINNED_VERSION="v2.0.1"
GO_LICENSES_MISMATCH_VERSION="v1.6.0"
ORAS_PINNED_VERSION="1.3.3"
ORAS_MISMATCH_VERSION="1.3.4"
HELM_PINNED_VERSION="v4.3.0"
HELM_MISMATCH_VERSION="v4.2.4"
HAULER_PINNED_VERSION="v9.4.1"
HAULER_MISMATCH_VERSION="9.3.0"
FLUX_VERSION="9.8.7"
DOCKER_VERSION="27.3.1"
GO_PINNED_VERSION="1.27.5"
GO_PATCH_VERSION="1.27.3"
GO_MISMATCH_VERSION="1.26.9"
HOST_GOOS="$(host_goos)"
FOREIGN_GOOS="linux"
if [[ "${HOST_GOOS}" == "linux" ]]; then
    FOREIGN_GOOS="darwin"
fi
export HOST_GOOS FOREIGN_GOOS
export APIDIFF_PINNED_VERSION APIDIFF_MISMATCH_VERSION
export ADDLICENSE_PINNED_VERSION ADDLICENSE_MISMATCH_VERSION
export GO_LICENSES_PINNED_VERSION GO_LICENSES_MISMATCH_VERSION
export ORAS_PINNED_VERSION ORAS_MISMATCH_VERSION
export HELM_PINNED_VERSION HELM_MISMATCH_VERSION DOCKER_VERSION
export HAULER_PINNED_VERSION HAULER_MISMATCH_VERSION FLUX_VERSION
export GO_PINNED_VERSION GO_PATCH_VERSION GO_MISMATCH_VERSION

cat >"${STUB_DIR}/go" <<'STUB'
#!/usr/bin/env bash
if [[ "$#" -eq 1 && "${1}" == "version" ]]; then
    # Like cmd/go, switch to and report the toolchain GOTOOLCHAIN names, read
    # from the GOENV file that `go env -w` writes when the variable is unset.
    # Simplified: "+auto" and a bare "auto" never switch to a newer Go that the
    # repository's go.mod needs, as cmd/go would. No case relies on that switch.
    toolchain="${GOTOOLCHAIN-}"
    if [[ -z "${toolchain}" && -n "${GOENV:-}" && -r "${GOENV}" ]]; then
        toolchain=$(sed -n 's/^GOTOOLCHAIN=//p' "${GOENV}")
    fi
    toolchain="${toolchain%+auto}"
    if [[ -n "${toolchain}" && "${toolchain}" != "local" && "${toolchain}" != "auto" ]]; then
        printf 'go version %s %s/arm64\n' "${toolchain}" "${HOST_GOOS}"
        exit 0
    fi
    version="${GO_PINNED_VERSION}"
    if [[ "${TOOL_TARGET:-}" == "go" ]]; then
        case "${TOOL_MODE:-correct}" in
            correct)
                ;;
            patch)
                version="${GO_PATCH_VERSION}"
                ;;
            mismatch)
                version="${GO_MISMATCH_VERSION}"
                ;;
            unreadable)
                exit 1
                ;;
            *)
                exit 2
                ;;
        esac
    fi
    printf 'go version go%s %s/arm64\n' "${version}" "${HOST_GOOS}"
    exit 0
fi
if [[ "${1:-}" != "version" || "${2:-}" != "-m" ]]; then
    exit 2
fi

binary_name="${3##*/}"
case "${binary_name}" in
    apidiff)
        command_path="golang.org/x/exp/cmd/apidiff"
        module_path="golang.org/x/exp"
        pinned_version="${APIDIFF_PINNED_VERSION}"
        mismatch_version="${APIDIFF_MISMATCH_VERSION}"
        ;;
    addlicense)
        command_path="github.com/google/addlicense"
        module_path="github.com/google/addlicense"
        pinned_version="${ADDLICENSE_PINNED_VERSION}"
        mismatch_version="${ADDLICENSE_MISMATCH_VERSION}"
        ;;
    go-licenses)
        command_path="github.com/google/go-licenses/v2"
        module_path="github.com/google/go-licenses/v2"
        pinned_version="${GO_LICENSES_PINNED_VERSION}"
        mismatch_version="${GO_LICENSES_MISMATCH_VERSION}"
        ;;
    docker)
        command_path="github.com/docker/cli/cmd/docker"
        module_path="github.com/docker/cli"
        pinned_version="v${DOCKER_VERSION}"
        mismatch_version="${pinned_version}"
        ;;
    *)
        exit 2
        ;;
esac

version="${pinned_version}"
goos="${HOST_GOOS}"
if [[ "${TOOL_TARGET:-}" == "${binary_name}" ]]; then
    case "${TOOL_MODE:-correct}" in
        correct)
            ;;
        mismatch)
            version="${mismatch_version}"
            ;;
        unreadable)
            exit 1
            ;;
        foreign-os)
            goos="${FOREIGN_GOOS}"
            ;;
        no-goos)
            goos=""
            ;;
        *)
            exit 2
            ;;
    esac
fi

printf '%s: go1.26.0\n' "$3"
printf '\tpath\t%s\n' "${command_path}"
printf '\tmod\t%s\t%s\th1:stub\n' "${module_path}" "${version}"
if [[ -n "${goos}" ]]; then
    printf '\tbuild\tGOOS=%s\n' "${goos}"
fi
STUB

cat >"${STUB_DIR}/yq" <<'STUB'
#!/usr/bin/env bash
case "${1:-}" in
    'keys | .[]')
        printf 'linting\nsecurity_tools\ntesting_tools\n'
        ;;
    '.linting | keys | .[]')
        printf 'addlicense\n'
        ;;
    '.security_tools | keys | .[]')
        echo oras
        ;;
    '.testing_tools | keys | .[]')
        printf 'hauler\nhelm\n'
        ;;
    '.linting.addlicense')
        echo "${ADDLICENSE_PINNED_VERSION}"
        ;;
    '.security_tools.oras')
        echo "${ORAS_PINNED_VERSION}"
        ;;
    '.testing_tools.hauler')
        echo "${HAULER_PINNED_VERSION}"
        ;;
    '.testing_tools.helm')
        echo "${HELM_PINNED_VERSION}"
        ;;
    *)
        exit 2
        ;;
esac
STUB

for tool_name in apidiff addlicense go-licenses; do
    cat >"${STUB_DIR}/${tool_name}" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB
done

cat >"${STUB_DIR}/oras" <<'STUB'
#!/usr/bin/env bash
version="${ORAS_PINNED_VERSION}"
if [[ "${TOOL_TARGET:-}" == "oras" ]]; then
    case "${TOOL_MODE:-correct}" in
        correct)
            ;;
        mismatch)
            version="${ORAS_MISMATCH_VERSION}"
            ;;
        unreadable)
            exit 1
            ;;
        *)
            exit 2
            ;;
    esac
fi
printf 'Version: %s+Homebrew\n' "${version}"
STUB

cat >"${STUB_DIR}/helm" <<'STUB'
#!/usr/bin/env bash
version="${HELM_PINNED_VERSION}"
if [[ "${TOOL_TARGET:-}" == "helm" ]]; then
    case "${TOOL_MODE:-correct}" in
        correct)
            ;;
        mismatch)
            version="${HELM_MISMATCH_VERSION}"
            ;;
        unreadable)
            exit 1
            ;;
        *)
            exit 2
            ;;
    esac
fi
printf '%s+g1234567\n' "${version}"
STUB

# hauler and flux print their versions with no leading v. hauler prints its
# under a banner.
cat >"${STUB_DIR}/hauler" <<'STUB'
#!/usr/bin/env bash
[[ "${1:-}" == "version" ]] || exit 2
version="${HAULER_PINNED_VERSION#v}"
if [[ "${TOOL_TARGET:-}" == "hauler" ]]; then
    case "${TOOL_MODE:-correct}" in
        correct)
            ;;
        mismatch)
            version="${HAULER_MISMATCH_VERSION}"
            ;;
        *)
            exit 2
            ;;
    esac
fi
printf 'hauler: Airgap Swiss Army Knife\n\n'
printf 'GitVersion:    %s\nGitCommit:     0123abc\nGoVersion:     go1.26.0\n' "${version}"
STUB

cat >"${STUB_DIR}/flux" <<'STUB'
#!/usr/bin/env bash
[[ "${1:-}" == "--version" ]] || exit 2
printf 'flux version %s\n' "${FLUX_VERSION}"
STUB

cat >"${STUB_DIR}/docker" <<'STUB'
#!/usr/bin/env bash
if [[ "${1:-}" != "version" ]]; then
    exit 2
fi
if [[ "${TOOL_MODE:-}" == "not-running" ]]; then
    exit 1
fi
printf '%s\n' "${DOCKER_VERSION}"
STUB

chmod +x "${STUB_DIR}/go" "${STUB_DIR}/yq" \
    "${STUB_DIR}/apidiff" "${STUB_DIR}/addlicense" \
    "${STUB_DIR}/go-licenses" "${STUB_DIR}/oras" "${STUB_DIR}/helm" "${STUB_DIR}/docker" \
    "${STUB_DIR}/hauler" "${STUB_DIR}/flux"

# Keep missing-tool cases hermetic: after a stub is moved aside, PATH must not
# fall through to a copy of that tool preinstalled on the host or CI runner.
UTILITY_DIR="${STUB_DIR}/utilities"
mkdir -p "${UTILITY_DIR}"
for utility in awk bash cut dirname env grep head mv rm sed tr; do
    ln -s "$(command -v "${utility}")" "${UTILITY_DIR}/${utility}"
done
export PATH="${STUB_DIR}:${UTILITY_DIR}"

fails=0
pass() { echo "PASS: $1"; }
fail() { echo "FAIL: $1 — $2"; fails=$((fails + 1)); }

check_helper() {
    local name="$1"
    local mode="$2"
    local want_rc="$3"
    local want_output="$4"
    local output
    local rc

    output=$(TOOL_TARGET=apidiff TOOL_MODE="${mode}" \
        go_binary_module_version "${STUB_DIR}/apidiff" golang.org/x/exp 2>/dev/null)
    rc=$?
    if [[ "${rc}" == "${want_rc}" && "${output}" == "${want_output}" ]]; then
        pass "${name}"
    else
        fail "${name}" "want rc=${want_rc} output='${want_output}', got rc=${rc} output='${output}'"
    fi
}

# go_mod_required_version underpins every reader of the module-built tool pins,
# so the shapes it must refuse matter as much as the one it must find: `exclude`
# and `replace` lines carry a version the build never uses.
check_gomod_version() {
    local name="$1"
    local fixture="$2"
    local want_rc="$3"
    local want_output="$4"
    local path="${STUB_DIR}/gomod-${name}.mod"
    local output
    local rc

    # %b so the \t in the fixtures becomes a real tab, which is how the go
    # tooling indents require blocks.
    printf '%b' "${fixture}" >"${path}"
    output=$(go_mod_required_version golang.org/x/exp "${path}")
    rc=$?
    if [[ "${rc}" == "${want_rc}" && "${output}" == "${want_output}" ]]; then
        pass "${name}"
    else
        fail "${name}" "want rc=${want_rc} output='${want_output}', got rc=${rc} output='${output}'"
    fi
}

check_tools_row() {
    local name="$1"
    local tool_name="$2"
    local mode="$3"
    local want_rc="$4"
    local want_row="$5"
    local goenv="${6:-${STUB_DIR}/go-env-unset}"
    local executable="${STUB_DIR}/${tool_name}"
    local unavailable="${executable}.unavailable"
    local output
    local rc
    local row

    if [[ "${mode}" == "missing" ]]; then
        mv "${executable}" "${unavailable}"
    fi
    # GOTOOLCHAIN as make exports it, so the Go row must probe past it.
    output=$(TOOL_TARGET="${tool_name}" TOOL_MODE="${mode}" \
        GOTOOLCHAIN="go${GO_PINNED_VERSION}" GOENV="${goenv}" \
        CHECK_TOOLS_GO_MOD_FILE="${STUB_DIR}/go.mod" \
        CHECK_TOOLS_GO_VERSION_FILE="${STUB_DIR}/go-version" \
        bash "${CHECK_TOOLS}" 2>&1)
    rc=$?
    if [[ "${mode}" == "missing" ]]; then
        mv "${unavailable}" "${executable}"
    fi

    row=$(printf '%s\n' "${output}" | awk -v tool="${tool_name}" \
        '$1 == tool {
            if ($3 == "not" && $4 == "running") {
                print $2 "|" $3 " " $4 "|" $5
            } else {
                print $2 "|" $3 "|" $4
            }
        }')
    if [[ "${rc}" == "${want_rc}" && "${row}" == "${want_row}" ]]; then
        pass "${name}"
    else
        fail "${name}" "want rc=${want_rc} row='${want_row}', got rc=${rc} row='${row}'"
    fi
}

# .settings.yaml has no Go key, so a .go-version that does not resolve must fail
# the check outright. Skipping the row would hide the Go check entirely.
check_unresolved_go_version() {
    local name="$1"
    local fixture="$2"
    local path="${STUB_DIR}/go-version-${name}"
    local output
    local rc
    local row

    if [[ "${fixture}" != "<missing>" ]]; then
        printf '%b' "${fixture}" >"${path}"
    fi
    output=$(CHECK_TOOLS_GO_MOD_FILE="${STUB_DIR}/go.mod" \
        CHECK_TOOLS_GO_VERSION_FILE="${path}" \
        bash "${CHECK_TOOLS}" 2>&1)
    rc=$?
    row=$(printf '%s\n' "${output}" | awk '$1 == "go"')
    if [[ "${rc}" == 1 && -z "${row}" && "${output}" == *"holds no Go version"* ]]; then
        pass "${name}"
    else
        fail "${name}" "want rc=1, no go row and the .go-version error, got rc=${rc} row='${row}'"
    fi
}

# printf rather than a cat heredoc: PATH is hermetic from here on and cat is
# deliberately absent from the utility allowlist above, so only builtins work.
printf 'module aicr.run\n\ngo 1.26\n\nrequire (\n\t%s %s\n\t%s %s\n)\n' \
    github.com/google/go-licenses/v2 "${GO_LICENSES_PINNED_VERSION}" \
    golang.org/x/exp "${APIDIFF_PINNED_VERSION}" \
    >"${STUB_DIR}/go.mod"
printf '%s\n' "${GO_PINNED_VERSION}" >"${STUB_DIR}/go-version"
printf 'GOTOOLCHAIN=go%s\n' "${GO_PINNED_VERSION}" >"${STUB_DIR}/go-env-pinned"
printf 'GOTOOLCHAIN=go%s+auto\n' "${GO_PINNED_VERSION}" >"${STUB_DIR}/go-env-pinned-auto"

check_helper "extracts-exact-module-version" correct 0 \
    "${APIDIFF_PINNED_VERSION}"
check_helper "extracts-mismatched-module-version" mismatch 0 \
    "${APIDIFF_MISMATCH_VERSION}"
check_helper "rejects-unreadable-build-metadata" unreadable 1 ""
check_helper "rejects-binary-built-for-another-os" foreign-os 1 ""
check_helper "accepts-binary-without-recorded-goos" no-goos 0 \
    "${APIDIFF_PINNED_VERSION}"

check_gomod_version "reads-block-require" \
    'module m

go 1.26

require (
	golang.org/x/exp v1.1.1 // indirect
)
' 0 v1.1.1
check_gomod_version "reads-single-line-require" \
    'module m

go 1.26

require golang.org/x/exp v1.2.2
' 0 v1.2.2
check_gomod_version "ignores-exclude-block" \
    'module m

go 1.26

exclude (
	golang.org/x/exp v9.9.9
)

require (
	golang.org/x/exp v1.3.3 // indirect
)
' 0 v1.3.3
check_gomod_version "ignores-replace-left-hand-side" \
    'module m

go 1.26

replace (
	golang.org/x/exp v9.9.9 => ./fork
)

require (
	golang.org/x/exp v1.4.4 // indirect
)
' 0 v1.4.4
check_gomod_version "reads-require-without-space-before-paren" \
    'module m

go 1.26

require(
\tgolang.org/x/exp v1.6.6 // indirect
)
' 0 v1.6.6
check_gomod_version "fails-when-module-is-absent" \
    'module m

go 1.26

require (
	golang.org/x/tools v1.5.5 // indirect
)
' 1 ""

check_tools_row "accepts-go-matching-go-version" go correct 0 \
    "${GO_PINNED_VERSION}|${GO_PINNED_VERSION}|✓"
check_tools_row "warns-on-go-patch-mismatch" go patch 0 \
    "${GO_PINNED_VERSION}|${GO_PATCH_VERSION}|⚠"
check_tools_row "warns-on-go-minor-mismatch" go mismatch 0 \
    "${GO_PINNED_VERSION}|${GO_MISMATCH_VERSION}|⚠"
check_tools_row "warns-on-unreadable-go-version" go unreadable 0 \
    "${GO_PINNED_VERSION}|unknown|⚠"
# The Dev Container selects the pin with `go env -w GOTOOLCHAIN` over an older
# bootstrap Go on PATH. Every terminal command runs the pin, so it must pass.
check_tools_row "accepts-go-selected-by-go-env-w" go mismatch 0 \
    "${GO_PINNED_VERSION}|${GO_PINNED_VERSION}|✓" "${STUB_DIR}/go-env-pinned"
# setup-tools writes the "+auto" form when the user's previous setting let a
# module download a newer Go.
check_tools_row "accepts-go-selected-by-go-env-w-auto" go mismatch 0 \
    "${GO_PINNED_VERSION}|${GO_PINNED_VERSION}|✓" "${STUB_DIR}/go-env-pinned-auto"
check_unresolved_go_version "fails-when-go-version-is-missing" "<missing>"
check_unresolved_go_version "fails-when-go-version-is-empty" ""
check_unresolved_go_version "fails-when-go-version-is-null" 'null\n'
check_unresolved_go_version "fails-when-go-version-is-major-minor" '1.27\n'

check_tools_row "accepts-exact-apidiff" apidiff correct 0 \
    "${APIDIFF_PINNED_VERSION}|${APIDIFF_PINNED_VERSION}|✓"
check_tools_row "rejects-mismatched-apidiff" apidiff mismatch 1 \
    "${APIDIFF_PINNED_VERSION}|${APIDIFF_MISMATCH_VERSION}|⚠"
check_tools_row "rejects-unreadable-apidiff" apidiff unreadable 1 \
    "${APIDIFF_PINNED_VERSION}|unknown|⚠"
check_tools_row "rejects-missing-apidiff" apidiff missing 1 \
    "${APIDIFF_PINNED_VERSION}|-|✗"
check_tools_row "names-apidiff-built-for-another-os" apidiff foreign-os 1 \
    "${APIDIFF_PINNED_VERSION}|${FOREIGN_GOOS}-binary|⚠"

check_tools_row "accepts-exact-addlicense" addlicense correct 0 \
    "${ADDLICENSE_PINNED_VERSION}|${ADDLICENSE_PINNED_VERSION}|✓"
check_tools_row "rejects-mismatched-addlicense" addlicense mismatch 1 \
    "${ADDLICENSE_PINNED_VERSION}|${ADDLICENSE_MISMATCH_VERSION}|⚠"
check_tools_row "rejects-unreadable-addlicense" addlicense unreadable 1 \
    "${ADDLICENSE_PINNED_VERSION}|unknown|⚠"
check_tools_row "rejects-missing-addlicense" addlicense missing 1 \
    "${ADDLICENSE_PINNED_VERSION}|-|✗"

check_tools_row "accepts-exact-go-licenses" go-licenses correct 0 \
    "${GO_LICENSES_PINNED_VERSION}|${GO_LICENSES_PINNED_VERSION}|✓"
check_tools_row "rejects-mismatched-go-licenses" go-licenses mismatch 1 \
    "${GO_LICENSES_PINNED_VERSION}|${GO_LICENSES_MISMATCH_VERSION}|⚠"
check_tools_row "rejects-unreadable-go-licenses" go-licenses unreadable 1 \
    "${GO_LICENSES_PINNED_VERSION}|unknown|⚠"
check_tools_row "rejects-missing-go-licenses" go-licenses missing 1 \
    "${GO_LICENSES_PINNED_VERSION}|-|✗"

check_tools_row "accepts-exact-oras-and-normalizes-build-metadata" oras correct 0 \
    "${ORAS_PINNED_VERSION}|${ORAS_PINNED_VERSION}|✓"
check_tools_row "rejects-mismatched-oras" oras mismatch 1 \
    "${ORAS_PINNED_VERSION}|${ORAS_MISMATCH_VERSION}|⚠"
check_tools_row "rejects-unreadable-oras" oras unreadable 1 \
    "${ORAS_PINNED_VERSION}|unknown|⚠"
check_tools_row "rejects-missing-oras" oras missing 1 \
    "${ORAS_PINNED_VERSION}|-|✗"

check_tools_row "accepts-exact-helm" helm correct 0 \
    "${HELM_PINNED_VERSION}|${HELM_PINNED_VERSION}|✓"
check_tools_row "rejects-mismatched-helm" helm mismatch 1 \
    "${HELM_PINNED_VERSION}|${HELM_MISMATCH_VERSION}|⚠"
check_tools_row "rejects-unreadable-helm" helm unreadable 1 \
    "${HELM_PINNED_VERSION}|unknown|⚠"
check_tools_row "rejects-missing-helm" helm missing 1 \
    "${HELM_PINNED_VERSION}|-|✗"

check_tools_row "reads-hauler-version-without-leading-v" hauler correct 0 \
    "${HAULER_PINNED_VERSION}|${HAULER_PINNED_VERSION#v}|✓"
check_tools_row "warns-on-mismatched-hauler" hauler mismatch 0 \
    "${HAULER_PINNED_VERSION}|${HAULER_MISMATCH_VERSION}|⚠"

# flux has no row in check-tools, so its probe is called directly.
flux_version=$(installed_flux_version)
if [[ "${flux_version}" == "${FLUX_VERSION}" ]]; then
    pass "reads-flux-version-without-leading-v"
else
    fail "reads-flux-version-without-leading-v" "want '${FLUX_VERSION}', got '${flux_version}'"
fi

check_tools_row "reports-any-running-docker-version" docker correct 0 \
    "any|${DOCKER_VERSION}|✓"
check_tools_row "warns-when-docker-is-not-running" docker not-running 0 \
    "any|not running|⚠"
check_tools_row "reports-missing-docker" docker missing 0 \
    "any|-|✗"
check_tools_row "names-docker-built-for-another-os" docker foreign-os 0 \
    "any|${FOREIGN_GOOS}-binary|⚠"

if (( fails > 0 )); then
    echo "${fails} test(s) failed"
    exit 1
fi
echo "All strict tool-version tests passed"
