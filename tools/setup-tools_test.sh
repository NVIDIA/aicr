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

# Verify no Go tool is installed in a way that depends on the checksum database.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SETUP_TOOLS="${SCRIPT_DIR}/setup-tools"

bash -n "${SETUP_TOOLS}"

# This guard used to assert that every `go install` cleared GOFLAGS. #2667
# removed the last one, so the contract is now stricter and the guard asserts
# the stricter thing: no `go install pkg@version` at all.
#
# `go install pkg@version` resolves outside the main module. Nothing it builds
# is covered by this repo's go.sum, so every transitive dependency is
# authenticated against sum.golang.org on each run, and an outage there fails
# the install -- which is what took down tests / E2E on the v0.21.1 release
# (#2664) and still reached the qualification gate afterwards (#2667). Building
# from the main module verifies against the committed go.sum instead and never
# consults the checksum database.
#
# Anchor on start-of-line or whitespace before `go`, not on "some character then
# whitespace": the latter cannot see an unindented `go install` at column 1,
# which is exactly the shape this guard exists to catch. Requiring whitespace
# (rather than any non-`#` character) also keeps `cargo install` from matching.
#
# Comment lines are excluded so prose mentioning `go install` does not trip it.
mapfile -t install_lines < <(
    grep -nE '(^|[[:space:]])go install ' "${SETUP_TOOLS}" \
        | grep -vE '^[0-9]+:[[:space:]]*#' || true
)

if [[ "${#install_lines[@]}" -ne 0 ]]; then
    echo "FAIL: found ${#install_lines[@]} 'go install' line(s) in setup-tools." >&2
    echo "      Each one reintroduces the sum.golang.org dependency #2667 removed." >&2
    echo "      Build from the main module with build_module_tool, or install a" >&2
    echo "      checksum-pinned binary release the way the oasdiff block does." >&2
    printf '        %s\n' "${install_lines[@]}" >&2
    exit 1
fi

# Assert the module-built tools BY PACKAGE, so deleting the installs outright
# cannot make the check above pass vacuously. Counting alone is not enough: two
# `build_module_tool apidiff ...` lines satisfy a floor of 2 while go-licenses
# silently disappears and `make license-check` loses its tool.
#
# These two are here because neither publishes a binary release. Tools that do
# (addlicense, oasdiff, ctlptl, ...) are downloaded and checksum-verified
# instead, and are deliberately not listed.
REQUIRED_MODULE_TOOLS=(
    "golang.org/x/exp/cmd/apidiff"
    "github.com/google/go-licenses/v2"
)

mapfile -t module_builds < <(
    grep -nE '(^|[[:space:]])build_module_tool ' "${SETUP_TOOLS}" \
        | grep -vE '^[0-9]+:[[:space:]]*#' | grep -v 'build_module_tool()' || true
)

missing_tools=0
for pkg in "${REQUIRED_MODULE_TOOLS[@]}"; do
    # Match the package as a whole argument, so a longer path that merely
    # contains this one cannot vouch for it.
    if ! printf '%s\n' "${module_builds[@]}" \
        | grep -qE "(^|[[:space:]])${pkg//./\\.}([[:space:]]|\$)"; then
        echo "FAIL: no 'build_module_tool' call builds ${pkg}." >&2
        echo "      It has no binary release, so building it from the main module is what" >&2
        echo "      keeps its install off sum.golang.org (#2667)." >&2
        missing_tools=1
    fi
done
[[ "${missing_tools}" -eq 0 ]] || exit 1

echo "No checksum-database-dependent installs; ${#REQUIRED_MODULE_TOOLS[@]} required tools built from the main module"

if ! grep -qE 'installed_helm_version.*==.*HELM_VERSION' "${SETUP_TOOLS}"; then
    echo "FAIL: helm install block no longer compares the installed version against HELM_VERSION" >&2
    exit 1
fi
echo "Helm install block still enforces its version pin"

# The grep checks above only prove the relevant tokens exist in the script,
# not that install_helm() actually picks the right Homebrew action or
# reports a mismatch. Exercise the real decision logic in a subshell with
# fake `helm`/`brew` binaries on PATH: setup-tools' own `set -euo pipefail`
# (sourced from tools/common) must not escape into this test process, and
# each scenario needs its own PATH/env without clobbering the others.
#
# homebrew_managed: "true" makes the fake `brew list --versions helm` exit 0
#   (a Homebrew-owned keg), "false" makes it exit 1 (a manually installed
#   binary Homebrew doesn't know about).
# post_install_version: what the fake `brew upgrade|install helm` leaves
#   installed, fed back to install_helm()'s post-install version check.
run_install_helm() {
    local homebrew_managed="$1" post_install_version="$2"
    (
        set -euo pipefail
        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT

        fake_bin="${scratch}/bin"
        mkdir -p "${fake_bin}"
        helm_version_file="${scratch}/helm_version"
        echo "9.8.0" > "${helm_version_file}" # stale, pre-install version
        brew_call_log="${scratch}/brew_calls"
        : > "${brew_call_log}"

        cat > "${fake_bin}/helm" << EOF
#!/usr/bin/env bash
if [[ "\$1" == "version" ]]; then
    cat "${helm_version_file}" 2>/dev/null
    exit 0
fi
exit 1
EOF
        chmod +x "${fake_bin}/helm"

        cat > "${fake_bin}/brew" << EOF
#!/usr/bin/env bash
echo "\$*" >> "${brew_call_log}"
case "\$1" in
    list)
        if [[ "${homebrew_managed}" == "true" ]]; then
            echo "helm 9.8.0"
            exit 0
        fi
        exit 1
        ;;
    upgrade|install)
        echo "${post_install_version}" > "${helm_version_file}"
        exit 0
        ;;
esac
EOF
        chmod +x "${fake_bin}/brew"

        export PATH="${fake_bin}:${PATH}"
        export HELM_VERSION="9.9.9" # fake pin, independent of any real Helm release
        export UPGRADE="false"
        export AUTO_MODE="true" # skip the interactive prompt_continue read
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"
        OS="darwin" # override the real-host detection sourcing just ran

        # Capture the exit code explicitly rather than relying on `set -e` to
        # halt this subshell on failure: this whole function runs as the
        # tested command of a caller's `if`, and bash ignores -e for the full
        # extent of a compound command under test that way -- including
        # nested subshells that re-enable it themselves. Without this, a
        # failing install_helm would silently fall through to the two lines
        # below and this subshell would still exit 0.
        rc=0
        install_helm || rc=$?
        echo "---BREW_CALLS---"
        cat "${brew_call_log}"
        exit "${rc}"
    )
}

output=$(run_install_helm "true" "9.9.9")
if ! printf '%s\n' "${output}" | grep -q '^upgrade helm$'; then
    echo "FAIL: a stale Homebrew-managed Helm did not run 'brew upgrade helm'" >&2
    echo "${output}" >&2
    exit 1
fi
if printf '%s\n' "${output}" | grep -q '^install helm$'; then
    echo "FAIL: a stale Homebrew-managed Helm ran 'brew install helm' instead of upgrading" >&2
    exit 1
fi
echo "Stale Homebrew-managed Helm runs 'brew upgrade helm'"

output=$(run_install_helm "false" "9.9.9")
if ! printf '%s\n' "${output}" | grep -q '^install helm$'; then
    echo "FAIL: a stale unmanaged PATH Helm did not run 'brew install helm'" >&2
    echo "${output}" >&2
    exit 1
fi
if printf '%s\n' "${output}" | grep -q '^upgrade helm$'; then
    echo "FAIL: a stale unmanaged PATH Helm ran 'brew upgrade helm', which fails on a binary Homebrew doesn't own" >&2
    exit 1
fi
echo "Stale unmanaged PATH Helm runs 'brew install helm'"

if output=$(run_install_helm "true" "9.9.8"); then
    echo "FAIL: a post-install version mismatch (got 9.9.8, pinned 9.9.9) did not fail install_helm" >&2
    echo "${output}" >&2
    exit 1
fi
if ! printf '%s\n' "${output}" | grep -q 'is pinned in .settings.yaml'; then
    echo "FAIL: a post-install version mismatch (got 9.9.8, pinned 9.9.9) did not report the pin-mismatch error" >&2
    echo "${output}" >&2
    exit 1
fi
echo "Post-install version mismatch fails install_helm and reports the pin-mismatch error"

# --- module-built tool pins (apidiff, go-licenses) --------------------------
# #2741 removed these tools' .settings.yaml keys in favour of the go.mod
# require line, but setup-tools kept reading the keys. yq exits 0 and prints
# "null" for a missing key, so the required version became the string "null":
# it never equalled an installed version, so apidiff rebuilt on every run
# while reporting success. These cover the retain/replace decision that
# regression turned into "always replace".
#
# Sourced in a subshell for the reason install_helm is: setup-tools defines
# these at top level and the source-only hook returns before the installers.
check_module_tool_pins() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        module_tool_up_to_date "v1.2.3" "v1.2.3" ||
            { echo "an exactly-matching installed version was not retained"; exit 1; }
        ! module_tool_up_to_date "v1.2.3" "v1.2.4" ||
            { echo "a stale installed version was retained instead of replaced"; exit 1; }
        ! module_tool_up_to_date "" "v1.2.3" ||
            { echo "an unreadable installed version was treated as up to date"; exit 1; }

        # The regression itself: yq printed "null" for the removed key, and an
        # unresolved pin must never look like a match.
        ! module_tool_up_to_date "v1.2.3" "null" ||
            { echo "the literal 'null' from a missing settings key was treated as a pin"; exit 1; }
        ! module_tool_up_to_date "" "" ||
            { echo "an unresolved required version was treated as up to date"; exit 1; }

        # Both pins must resolve from go.mod, not from the removed keys.
        for module in golang.org/x/exp github.com/google/go-licenses/v2; do
            resolved=$(go_mod_required_version "${module}" "${REPO_ROOT}/go.mod") ||
                { echo "could not resolve ${module} from go.mod"; exit 1; }
            [[ -n "${resolved}" && "${resolved}" != "null" ]] ||
                { echo "${module} resolved to '${resolved}' rather than a version"; exit 1; }
        done
    )
}

if ! reason=$(check_module_tool_pins); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Module-built tool pins: exact retained, stale/unreadable/unresolved replaced, both resolve from go.mod"

# --- Go toolchain target ----------------------------------------------------
# .go-version is the only pin for the Go toolchain, and .settings.yaml has no
# `languages` section. yq prints "null" for a missing key, so reading the target
# from .settings.yaml yields "null" and reports every install as a mismatch.
mapfile -t settings_go_reads < <(
    grep -nE '\.languages([^[:alnum:]_]|$)' "${SETUP_TOOLS}" | grep -vE '^[0-9]+:[[:space:]]*#' || true
)
if [[ "${#settings_go_reads[@]}" -ne 0 ]]; then
    echo "FAIL: setup-tools reads a .languages key, which .settings.yaml does not have." >&2
    echo "      The Go toolchain version is pinned in .go-version." >&2
    printf '        %s\n' "${settings_go_reads[@]}" >&2
    exit 1
fi
if ! grep -qE '^if ! GO_VERSION=\$\(go_toolchain_version \.go-version\); then$' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools no longer resolves GO_VERSION through go_toolchain_version .go-version" >&2
    exit 1
fi
# Without the exit, setup-tools runs on with an empty target, prints
# "target: " and tries to install Go with no version.
go_target_block=$(awk '
    $0 == "if ! GO_VERSION=$(go_toolchain_version .go-version); then" { inside = 1; next }
    inside && $0 == "fi" { exit }
    inside { print }
' "${SETUP_TOOLS}")
if ! grep -qE '^[[:space:]]+exit 1$' <<<"${go_target_block}"; then
    echo "FAIL: setup-tools no longer exits when .go-version does not resolve" >&2
    exit 1
fi
# Under make, the exported GOTOOLCHAIN makes a bare `go version` report the pin,
# so the check would pass whatever Go is on PATH. GOTOOLCHAIN=local instead
# would ignore a `go env -w GOTOOLCHAIN` selection such as the Dev Container's.
if ! grep -qE '^[[:space:]]+CURRENT_GO=\$\(installed_go_version ' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools no longer probes the installed Go with installed_go_version" >&2
    exit 1
fi
# The summary at the end has the same trap. With a bare `go version` it would
# list the pin as installed whatever Go runs.
if ! grep -qxE '[[:space:]]+"go:installed_go_version"' "${SETUP_TOOLS}"; then
    echo "FAIL: the setup-tools summary no longer reads the installed Go with installed_go_version" >&2
    exit 1
fi
if ! grep -qE '^[[:space:]]+if \[\[ "\$\{CURRENT_GO\}" == "\$\{GO_VERSION\}" \]\]; then$' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools no longer requires the installed Go to equal the .go-version pin" >&2
    exit 1
fi

check_go_toolchain_version() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT

        real=$(go_toolchain_version "${REPO_ROOT}/.go-version") ||
            { echo "the real .go-version did not resolve"; exit 1; }
        [[ "${real}" == "$(tr -d '[:space:]' < "${REPO_ROOT}/.go-version")" ]] ||
            { echo "the real .go-version resolved to '${real}'"; exit 1; }

        printf '1.27.5\n' > "${scratch}/patch"
        [[ "$(go_toolchain_version "${scratch}/patch")" == "1.27.5" ]] ||
            { echo "an X.Y.Z version with a trailing newline was not read"; exit 1; }
        printf '1.27.5' > "${scratch}/no-newline"
        [[ "$(go_toolchain_version "${scratch}/no-newline")" == "1.27.5" ]] ||
            { echo "an X.Y.Z version with no trailing newline was not read"; exit 1; }

        : > "${scratch}/empty"
        printf '\n' > "${scratch}/blank"
        printf 'null\n' > "${scratch}/null"
        printf 'go1.27.5\n' > "${scratch}/prefixed"
        printf '1.27.5\n1.26.0\n' > "${scratch}/two-lines"
        printf '1.27\n' > "${scratch}/minor"
        for bad in missing empty blank null prefixed two-lines minor; do
            if got=$(go_toolchain_version "${scratch}/${bad}" 2>&1); then
                echo "the '${bad}' file resolved to '${got}' instead of failing"
                exit 1
            fi
        done
    )
}

if ! reason=$(check_go_toolchain_version); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Go toolchain target: read from .go-version, never .settings.yaml, fails closed on missing, empty, X.Y or malformed, probed with make's GOTOOLCHAIN unset, matched exactly"

# install_pinned_go writes a per-user Go setting. One that names a toolchain Go
# cannot download fails every go command the user runs, so the download comes
# before the write, and a failure after the write puts the previous setting
# back unless someone else has changed it since.
#
# The go stub keeps GOTOOLCHAIN in the GOENV file, as `go env -w` does. Like
# Go, it runs `env GOTOOLCHAIN` and `env -w GOTOOLCHAIN=` itself and every
# other command on the toolchain GOTOOLCHAIN names. Its modes:
#   stuck          no toolchain can be downloaded
#   kill-download  the installer is killed during the download
#   read-only      the file cannot be written
#   unusable       the downloaded toolchain does not run once the setting names it
#   signal-<NAME>  the installer gets that signal during the check after the write
#   replaced       another writer changes the setting before that check fails
#   no-restore     that check fails and the previous setting cannot be put back
#   unreadable     that check fails and the setting can no longer be read
#   no-setting-read, no-goenv-read  the setting, or the path of the Go config, cannot be read at all
run_install_pinned_go() {
    local scratch="$1" mode="$2" answer="$3"
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        cat > "${scratch}/go" << 'STUB'
#!/usr/bin/env bash
setting=$(sed -n 's/^GOTOOLCHAIN=//p' "${GOENV}")
selected="${GOTOOLCHAIN:-${setting}}"
case "$*" in
    "env GOTOOLCHAIN")
        [[ "${STUB_GO_MODE}" != "no-setting-read" ]] || exit 1
        [[ "${STUB_GO_MODE}" != "unreadable" || "${setting}" != go9.8.2* ]] || exit 1
        echo "${GOTOOLCHAIN:-${setting:-auto}}"
        exit 0
        ;;
    "env -w GOTOOLCHAIN="*)
        [[ "${STUB_GO_MODE}" != "read-only" ]] || exit 1
        [[ "${STUB_GO_MODE}" != "no-restore" || "$3" == GOTOOLCHAIN=go9.8.2* ]] || exit 1
        echo "$3" > "${GOENV}"
        exit 0
        ;;
esac
if [[ "${selected}" == go* ]]; then
    if [[ "${STUB_GO_MODE}" == "stuck" ]] ||
        [[ -z "${GOTOOLCHAIN:-}" && "${STUB_GO_MODE}" =~ ^(unusable|no-restore|unreadable)$ ]]; then
        echo "go: download ${selected}: toolchain not available" >&2
        exit 1
    fi
fi
case "$*" in
    "env GOENV")
        [[ "${STUB_GO_MODE}" != "no-goenv-read" ]] || exit 1
        echo "${GOENV}"
        ;;
    "env -u GOTOOLCHAIN")
        [[ "${STUB_GO_MODE}" != "no-restore" ]] || exit 1
        : > "${GOENV}"
        ;;
    "version")
        if [[ "${GOTOOLCHAIN:-}" == "go9.8.2" ]]; then
            # The download, which the installer runs with GOTOOLCHAIN set to the pin.
            [[ "${STUB_GO_MODE}" != "kill-download" ]] || kill -KILL "${STUB_INSTALLER_PID}"
        elif [[ -z "${GOTOOLCHAIN:-}" ]]; then
            # The check after the write.
            case "${STUB_GO_MODE}" in
                signal-*) kill -"${STUB_GO_MODE#signal-}" "${STUB_INSTALLER_PID}" ;;
                replaced)
                    [[ "${setting}" != go9.8.2* ]] || echo "GOTOOLCHAIN=go9.9.9" > "${GOENV}"
                    selected=""
                    ;;
            esac
        fi
        if [[ "${selected}" == go* ]]; then
            echo "go version ${selected%+auto} linux/amd64"
        else
            echo "go version go9.8.1 linux/amd64"
        fi
        ;;
    *)
        exit 2
        ;;
esac
STUB
        chmod +x "${scratch}/go"
        PATH="${scratch}:${PATH}"
        export GOENV="${scratch}/goenv" STUB_GO_MODE="${mode}" STUB_INSTALLER_PID="${BASHPID}"
        # The caller's own GOTOOLCHAIN, as make exports one. The install has to
        # read and write past it, and set the pin itself for the download. An
        # empty CALLER_GOTOOLCHAIN runs the install with none, as a terminal does.
        export GOTOOLCHAIN="${CALLER_GOTOOLCHAIN-go9.8.1}"
        [[ -n "${GOTOOLCHAIN}" ]] || unset GOTOOLCHAIN
        AUTO_MODE="false"

        rc=0
        install_pinned_go "9.8.2" <<< "${answer}" || rc=$?
        [[ -z "$(trap -p HUP INT TERM)" ]] || echo "TRAP LEFT SET"
        exit "${rc}"
    ) 2>&1
}

check_install_pinned_go() {
    local name="$1" mode="$2" setting="$3" answer="$4" want_rc="$5" want_setting="$6"
    local want_text="${7:-}" also_want_text="${8:-}"
    local scratch output got_setting rc=0

    scratch=$(mktemp -d)
    printf '%s' "${setting:+${setting}$'\n'}" > "${scratch}/goenv"
    # The redirect keeps bash's notice about a killed installer out of the output.
    output=$(run_install_pinned_go "${scratch}" "${mode}" "${answer}" 2> /dev/null) || rc=1
    got_setting=$(tr -d '\n' < "${scratch}/goenv")
    rm -rf "${scratch}"
    if [[ "${rc}" != "${want_rc}" || "${got_setting}" != "${want_setting}" ]] ||
        ! grep -qF -- "${want_text}" <<< "${output}" || ! grep -qF -- "${also_want_text}" <<< "${output}" ||
        grep -qx 'TRAP LEFT SET' <<< "${output}"; then
        echo "FAIL: install_pinned_go ${name}: want rc=${want_rc}, setting '${want_setting}', text '${want_text}' '${also_want_text}'" >&2
        echo "got rc=${rc}, setting '${got_setting}'" >&2
        echo "${output}" >&2
        exit 1
    fi
}

go_pin_setting="GOTOOLCHAIN=go9.8.2"
check_install_pinned_go "with no setting" ok "" y 0 "${go_pin_setting}+auto" \
    "installed. To go back to the previous setting, run 'GOTOOLCHAIN=local go env -u GOTOOLCHAIN'"
check_install_pinned_go "over a setting that allows a newer Go" ok "GOTOOLCHAIN=go9.8.0+auto" y 0 \
    "${go_pin_setting}+auto" "installed. To go back to the previous setting, run 'go env -w GOTOOLCHAIN=go9.8.0+auto'"
for no_switch in local path go9.8.0 go9.8.0+path; do
    check_install_pinned_go "over ${no_switch}" ok "GOTOOLCHAIN=${no_switch}" y 0 \
        "${go_pin_setting}" "installed. To go back to the previous setting, run 'go env -w GOTOOLCHAIN=${no_switch}'"
done
check_install_pinned_go "of a toolchain that cannot be downloaded" stuck "GOTOOLCHAIN=local" y 1 "GOTOOLCHAIN=local" \
    "could not be installed"
check_install_pinned_go "of a toolchain that cannot be downloaded, with no setting" stuck "" y 1 "" \
    "could not be installed"
check_install_pinned_go "over a setting that does not run either" stuck "GOTOOLCHAIN=go9.7.0" y 1 \
    "GOTOOLCHAIN=go9.7.0" "(go9.7.0) names a Go that does not run. Remove it with 'GOTOOLCHAIN=local go env -u GOTOOLCHAIN'"
check_install_pinned_go "killed during the download" kill-download "GOTOOLCHAIN=local" y 1 "GOTOOLCHAIN=local"
check_install_pinned_go "with a Go config that cannot be written" read-only "GOTOOLCHAIN=local" y 1 "GOTOOLCHAIN=local"
check_install_pinned_go "of a toolchain that does not run" unusable "GOTOOLCHAIN=local" y 1 "GOTOOLCHAIN=local" \
    "could not be installed"
check_install_pinned_go "of a toolchain that does not run, with no setting" unusable "" y 1 "" \
    "could not be installed"
# With no GOTOOLCHAIN from the caller, a restore that did not force the local
# toolchain would run on the setting it is removing.
CALLER_GOTOOLCHAIN="" check_install_pinned_go "of a toolchain that does not run, with no setting, from a terminal" \
    unusable "" y 1 "" "could not be installed"
for signal in HUP INT TERM; do
    check_install_pinned_go "interrupted by ${signal} after the write" "signal-${signal}" \
        "GOTOOLCHAIN=local" y 1 "GOTOOLCHAIN=local"
done
# A kill cannot be trapped. The setting then names the toolchain that was just
# downloaded, and the way back was printed before the write.
check_install_pinned_go "killed after the write" signal-KILL "GOTOOLCHAIN=local" y 1 \
    "${go_pin_setting}" "To undo that later, run 'go env -w GOTOOLCHAIN=local'"
check_install_pinned_go "whose setting another writer replaced" replaced "GOTOOLCHAIN=local" y 1 \
    "GOTOOLCHAIN=go9.9.9"
check_install_pinned_go "whose previous setting cannot be put back" no-restore "GOTOOLCHAIN=local" y 1 \
    "${go_pin_setting}" "Could not put back your previous GOTOOLCHAIN setting"
check_install_pinned_go "whose missing setting cannot be put back" no-restore "" y 1 \
    "${go_pin_setting}+auto" "Could not put back your previous GOTOOLCHAIN setting" \
    "(go9.8.2+auto) names a Go that does not run"
check_install_pinned_go "whose setting cannot be read back" unreadable "GOTOOLCHAIN=local" y 1 \
    "${go_pin_setting}" "Could not put back your previous GOTOOLCHAIN setting"
check_install_pinned_go "whose setting cannot be read" no-setting-read "GOTOOLCHAIN=local" y 1 \
    "GOTOOLCHAIN=local" "Could not read the current GOTOOLCHAIN setting"
check_install_pinned_go "whose Go config path cannot be read" no-goenv-read "GOTOOLCHAIN=local" y 1 \
    "GOTOOLCHAIN=local" "Could not read the current GOTOOLCHAIN setting"
check_install_pinned_go "declined at the prompt" ok "" n 0 "" "sets ${go_pin_setting}+auto for your user"
# Calling install_pinned_go directly proves nothing if setup-tools stops calling it.
if ! grep -qE '^[[:space:]]+install_pinned_go "\$\{GO_VERSION\}" \|\| exit 1$' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools no longer installs the pinned Go with install_pinned_go, or no longer exits when it fails" >&2
    exit 1
fi
echo "Pinned Go: downloads before it writes the per-user setting, keeps a no-switch choice, restores the previous setting on failure or a signal unless another writer changed it, names a setting that does not run, writes nothing when declined"

# --- checksum verification core (#2666) ------------------------------------
# verify_digest is the single comparison every binary install passes through
# before it reaches /usr/local/bin, so it has to fail closed: an empty or
# unrecognized expectation is a missing check, not a passed one. verify_sha256
# used to return 0 for "" and "SKIP", so a caller whose checksum lookup came
# back empty went on to install an unverified binary.
#
# The digests are fixed rather than computed here, so the test does not lean on
# the same shasum/sha256sum the code under test uses. Each call runs in its own
# subshell because a failed verification exits rather than returns.
DIGEST_PAYLOAD_SHA256="36e355979e671af2ffddc498d4b7e5d431b2b25bf27618beaf7a8d2d52e3d4d2"
DIGEST_PAYLOAD_SHA512="64cc424eb1d30d5546e61c31cd7deb22b733809a42715c59230e415255b5a107ce431eb310548ebe09103a74f8fdb0cc167c07c1c37a27889ab9c202eeb4585f"

check_digest_verification() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT
        payload="${scratch}/payload"
        printf 'aicr' > "${payload}"

        # expect <pass|fail> <label> <command...>
        expect() {
            local want="$1" label="$2"; shift 2
            local rc=0
            ( "$@" ) >/dev/null 2>&1 || rc=$?
            if [[ "${want}" == "pass" && "${rc}" -ne 0 ]]; then
                echo "${label}: expected to pass, exited ${rc}"; exit 1
            fi
            if [[ "${want}" == "fail" && "${rc}" -eq 0 ]]; then
                echo "${label}: expected to fail, but passed"; exit 1
            fi
        }

        expect pass "matching sha256"  verify_digest "${payload}" sha256 "${DIGEST_PAYLOAD_SHA256}"
        expect pass "matching sha512"  verify_digest "${payload}" sha512 "${DIGEST_PAYLOAD_SHA512}"
        expect fail "mismatched sha256" verify_digest "${payload}" sha256 "${DIGEST_PAYLOAD_SHA256/3/4}"
        expect fail "sha512 digest checked as sha256" verify_digest "${payload}" sha256 "${DIGEST_PAYLOAD_SHA512}"
        expect fail "empty expectation" verify_digest "${payload}" sha256 ""
        expect fail "unknown algorithm" verify_digest "${payload}" md5 "${DIGEST_PAYLOAD_SHA256}"

        # The fail-open this replaces, asserted on the old entry point too.
        expect pass "verify_sha256 on a match" verify_sha256 "${payload}" "${DIGEST_PAYLOAD_SHA256}"
        expect fail "verify_sha256 with an empty expectation" verify_sha256 "${payload}" ""
        expect fail "verify_sha256 with SKIP" verify_sha256 "${payload}" "SKIP"
    )
}

if ! reason=$(check_digest_verification); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Digest verification: sha256 and sha512 match, and a mismatch, empty expectation, unknown algorithm or SKIP all fail closed"

# A sidecar source names the digest algorithm and, optionally, the file suffix
# the digest is published under. The suffix is not derivable from the algorithm:
# dl.k8s.io serves kubectl's SHA-256 at `.sha256` and 404s on `.sha256sum`.
check_sidecar_specs() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        expect_spec() {
            local source="$1" want="$2" got
            got=$(release_sidecar_spec "${source}") || { echo "${source} was rejected"; exit 1; }
            [[ "${got}" == "${want}" ]] || { echo "${source} resolved to '${got}', want '${want}'"; exit 1; }
        }
        expect_spec sidecar:sha256         "sha256 .sha256sum"
        expect_spec sidecar:sha512         "sha512 .sha512"
        expect_spec sidecar:sha256:.sha256 "sha256 .sha256"

        if ( release_sidecar_spec sidecar:md5 ) >/dev/null 2>&1; then
            echo "an unsupported algorithm was accepted"; exit 1
        fi
    )
}

if ! reason=$(check_sidecar_specs); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Sidecar sources: default suffix per algorithm, explicit suffix honored, unsupported algorithm rejected"

# curl does the transient-failure retrying, so these checks pin what this script
# controls: the retry count it hands curl, the diagnosis it prints for each
# failure, and the retry loop around installer scripts. A fake curl reads its
# behavior from a script file. Each line is "<http_code> <exit>", and the last
# line repeats once exhausted. Every call's arguments are appended to a log.
check_download_retry() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true" RETRY_ATTEMPTS=3 RETRY_BASE_DELAY=0
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT
        cat > "${scratch}/curl" <<'FAKE'
#!/usr/bin/env bash
n=$(( $(cat "${FAKE_DIR}/count" 2>/dev/null || echo 0) + 1 ))
echo "${n}" > "${FAKE_DIR}/count"
echo "$*" >> "${FAKE_DIR}/args"
line=$(sed -n "${n}p" "${FAKE_DIR}/script"); [[ -n "${line}" ]] || line=$(tail -n1 "${FAKE_DIR}/script")
read -r code rc <<< "${line}"
printf '%s' "${code}"
exit "${rc}"
FAKE
        chmod +x "${scratch}/curl"
        export PATH="${scratch}:${PATH}" FAKE_DIR="${scratch}"

        # probe <want-rc> <want-calls> <want-message> <label> <script-lines...>
        probe() {
            local want_rc="$1" want_n="$2" want_msg="$3" label="$4" rc=0 out; shift 4
            printf '%s\n' "$@" > "${scratch}/script"; rm -f "${scratch}/count" "${scratch}/args"
            out=$(verify_download_url "https://example.invalid/x" "${label}" 2>&1) || rc=$?
            [[ "${rc}" -eq "${want_rc}" ]] || { echo "${label}: exit ${rc}, want ${want_rc}"; exit 1; }
            [[ "${out}" == *"${want_msg}"* ]] || { echo "${label}: output lacks '${want_msg}': ${out}"; exit 1; }
            [[ "$(wc -l < "${scratch}/args")" -eq "${want_n}" ]] ||
                { echo "${label}: $(wc -l < "${scratch}/args") curl calls, want ${want_n}"; exit 1; }
        }

        probe 0 1 ""                       "healthy URL"      "200 0"
        probe 1 1 "File not found (404)"   "404 fails fast"   "404 22"
        probe 1 3 "Access forbidden (403)" "403 keeps failing" "403 22"
        probe 0 3 ""                       "403 clears"       "403 22" "403 22" "200 0"
        probe 1 3 "redirect target did not answer" "dead redirect" "302 35"
        probe 0 3 ""                       "redirect recovers" "302 35" "302 35" "200 0"
        probe 1 1 "Could not resolve host" "no DNS"           "000 6"

        # A first-hop reset, empty reply, or TLS error is not retried by curl, so
        # the probe retries it. A timeout after a redirect is already retried by
        # curl, so the probe must not retry it again.
        probe 0 3 ""                       "first hop reset clears" "000 56" "000 56" "200 0"
        probe 1 3 "curl exit 52"           "first hop empty reply"  "000 52"
        probe 1 1 "redirect target did not answer" "redirect timeout is not retried twice" "302 28"
        probe 1 1 "curl exit 7"            "refused is not retried twice" "000 7"

        # N attempts is N-1 curl retries. Only downloads retry a 404, since the
        # probe has already confirmed their URL.
        probe 0 1 "" "flags" "200 0"
        grep -q -- '--retry 2 ' "${scratch}/args" && ! grep -q -- '--retry-all-errors' "${scratch}/args" ||
            { echo "the probe must pass --retry 2 without --retry-all-errors: $(cat "${scratch}/args")"; exit 1; }
        [[ " ${CURL_RETRY_ALL[*]} " == *" --retry-all-errors "* ]] || { echo "downloads do not retry all errors"; exit 1; }

        # A Retry-After wait is bounded, and the last --retry-max-time wins.
        grep -q -- '--retry-max-time 60 ' "${scratch}/args" ||
            { echo "the probe must bound retries with --retry-max-time 60: $(cat "${scratch}/args")"; exit 1; }
        [[ " ${CURL_RETRY_ALL[*]} " == *" --retry-max-time 600 "* ]] ||
            { echo "downloads do not bound retries with --retry-max-time 600"; exit 1; }

        # retry_transient wraps installer scripts. Check the attempt count, the
        # final status, and that the warning names the label.
        flaky() { local n; n=$(( $(cat "${scratch}/runs" 2>/dev/null || echo 0) + 1 )); echo "${n}" > "${scratch}/runs"; [[ "${n}" -ge "$1" ]]; }
        attempt() {
            local want_rc="$1" want_n="$2" label="$3" succeed_on="$4" rc=0 out
            rm -f "${scratch}/runs"
            out=$(retry_transient "${label}" flaky "${succeed_on}" 2>&1) || rc=$?
            [[ "${rc}" -eq "${want_rc}" ]] || { echo "${label}: exit ${rc}, want ${want_rc}"; exit 1; }
            [[ "$(cat "${scratch}/runs")" -eq "${want_n}" ]] || { echo "${label}: $(cat "${scratch}/runs") attempts, want ${want_n}"; exit 1; }
            [[ "${want_rc}" -eq 0 && "${want_n}" -eq 1 ]] || [[ "${out}" == *"${label} attempt 1/3 failed"* ]] ||
                { echo "${label}: warning does not name the label: ${out}"; exit 1; }
        }
        attempt 0 1 "installer clean"       1
        attempt 0 3 "installer blip"        3
        attempt 1 3 "installer down"        99
    )
}

# Retry knobs reach shell arithmetic, so a malformed override must fall back to
# the default rather than abort the install or silently disable retrying.
check_retry_overrides() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        expect_knobs() {
            local attempts="$1" delay="$2" want_attempts="$3" want_delay="$4" got
            got=$(RETRY_ATTEMPTS="${attempts}" RETRY_BASE_DELAY="${delay}" bash -c \
                'source "$1"; echo "${RETRY_ATTEMPTS} ${RETRY_BASE_DELAY}"' _ "${SETUP_TOOLS}") \
                || { echo "attempts='${attempts}' delay='${delay}' aborted the script"; exit 1; }
            [[ "${got}" == "${want_attempts} ${want_delay}" ]] \
                || { echo "attempts='${attempts}' delay='${delay}' gave '${got}', want '${want_attempts} ${want_delay}'"; exit 1; }
        }
        expect_knobs ""    ""    3 5
        expect_knobs 5     0     5 0
        expect_knobs abc   1.5   3 5
        expect_knobs 0     08    3 5
        expect_knobs -1    09    3 5
        expect_knobs 007   10    3 10
    )
}

if ! reason=$(check_retry_overrides); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Retry overrides: valid values honored, malformed attempts and delays fall back to the defaults"

if ! reason=$(check_download_retry); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Download retry: curl gets RETRY_ATTEMPTS-1 retries, each failure is diagnosed once, installer scripts retry under a labeled loop"

# Runs install_release_binary end to end with a fake curl and sudo. The probe
# passes, the asset and its sidecar digest come from separate downloads, and the
# binary lands only when the sidecar digest matches the asset.
check_sidecar_install() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT
        cat > "${scratch}/curl" <<'FAKE'
#!/usr/bin/env bash
out=""; url=""
while [[ $# -gt 0 ]]; do
    [[ "$1" == "-o" ]] && { out="$2"; shift; }
    url="$1"; shift
done
case "${url}" in
    *.sha256sum) printf '%s  tool\n' "${FAKE_DIGEST}" > "${out}" ;;
    *) if [[ "${out}" == /dev/null ]]; then printf '200'; else printf 'aicr' > "${out}"; fi ;;
esac
FAKE
        # A Mac may have no /usr/local/bin, so the install has to make it first.
        # The fake sudo records its calls.
        cat > "${scratch}/sudo" <<'FAKE'
#!/usr/bin/env bash
echo "$1 $2 $3" >> "${FAKE_DIR}/sudo-calls"
[[ "$1" != install ]] || cp "$4" "${FAKE_DIR}/installed"
FAKE
        chmod +x "${scratch}/curl" "${scratch}/sudo"
        export PATH="${scratch}:${PATH}" FAKE_DIR="${scratch}"

        FAKE_DIGEST="${DIGEST_PAYLOAD_SHA256}" install_release_binary \
            "https://example.invalid/tool" "sidecar:sha256" tool "tool" >/dev/null 2>&1 ||
            { echo "a matching sidecar digest did not install"; exit 1; }
        [[ "$(cat "${scratch}/installed")" == "aicr" ]] || { echo "the verified binary was not installed"; exit 1; }
        [[ "$(cat "${scratch}/sudo-calls")" == $'mkdir -p /usr/local/bin\ninstall -m 0755' ]] ||
            { echo "the install did not make /usr/local/bin first"; exit 1; }

        rm -f "${scratch}/installed"
        if ( FAKE_DIGEST="${DIGEST_PAYLOAD_SHA256/3/4}" install_release_binary \
            "https://example.invalid/tool" "sidecar:sha256" tool "tool" ) >/dev/null 2>&1; then
            echo "a mismatched sidecar digest installed"; exit 1
        fi
        [[ ! -e "${scratch}/installed" ]] || { echo "a binary was installed despite a mismatched sidecar digest"; exit 1; }
    )
}

if ! reason=$(check_sidecar_install); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Sidecar install: a matching digest installs the binary, a mismatched one installs nothing"

# A combined checksums file comes in two shapes: GNU (`<digest>  <file>`, or
# `<digest> *<file>` in binary mode) and BSD (`SHA256 (<file>) = <digest>`,
# which yq publishes). The lookup matches the asset name exactly, because real
# manifests list near-misses beside it: cosign's has
# `cosign-linux-amd64_<ver>_linux_amd64.sbom.json` next to the binary.
check_manifest_lookup() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT
        manifest="${scratch}/checksums"
        cat > "${manifest}" << 'EOF'
aaaa000000000000000000000000000000000000000000000000000000000001  tool-linux-amd64.sig
aaaa000000000000000000000000000000000000000000000000000000000002  tool-linux-amd64_1.0_linux_amd64.sbom.json
aaaa000000000000000000000000000000000000000000000000000000000003  tool-linux-amd64
bbbb000000000000000000000000000000000000000000000000000000000004 *tool-binary-mode
MD5 (yq_linux_amd64) = 53db061387e8d051f450d49d0cfd367c
SHA256 (yq_linux_amd64.sig) = cccc000000000000000000000000000000000000000000000000000000000005
SHA256 (yq_linux_amd64) = cccc000000000000000000000000000000000000000000000000000000000006
SHA512 (yq_linux_amd64) = dddd
EOF
        expect_digest() {
            local asset="$1" want="$2" got
            got=$(manifest_digest "${manifest}" "${asset}")
            [[ "${got}" == "${want}" ]] || { echo "${asset} resolved to '${got}', want '${want}'"; exit 1; }
        }
        expect_digest tool-linux-amd64 aaaa000000000000000000000000000000000000000000000000000000000003
        expect_digest tool-binary-mode bbbb000000000000000000000000000000000000000000000000000000000004
        expect_digest yq_linux_amd64   cccc000000000000000000000000000000000000000000000000000000000006
        expect_digest tool-linux-arm64 ""
    )
}

if ! reason=$(check_manifest_lookup); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "Manifest lookup: GNU and BSD formats, SHA256 picked from BSD, near-miss names and absent assets not matched"

# yq reads .settings.yaml, so its own pin has to be read without it:
# settings_yq_version is what lets a machine with no yq install the pinned one.
# It must agree with yq on the real file -- that is the property that matters,
# and it catches the file being reshaped under it -- and must take the key from
# testing_tools, the section CI's pin check reads, not a `yq:` anywhere else.
check_yq_pin_reader() {
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT

        real=$(settings_yq_version "${REPO_ROOT}/.settings.yaml")
        [[ "${real}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
            { echo "the real .settings.yaml yielded '${real}', not a vX.Y.Z version"; exit 1; }
        if command -v yq >/dev/null 2>&1; then
            via_yq=$(yq '.testing_tools.yq' "${REPO_ROOT}/.settings.yaml")
            [[ "${real}" == "${via_yq}" ]] ||
                { echo "read '${real}' without yq, but yq reads '${via_yq}'"; exit 1; }
        fi

        cat > "${scratch}/other-section-first.yaml" << 'EOF'
build_tools:
  yq: 'v9.9.9'
testing_tools:
  kind: '0.1.0'
  # renovate: datasource=github-releases depName=mikefarah/yq
  yq: 'v4.1.2'
security_tools:
  yq: 'v8.8.8'
EOF
        got=$(settings_yq_version "${scratch}/other-section-first.yaml")
        [[ "${got}" == "v4.1.2" ]] ||
            { echo "took '${got}' instead of the testing_tools key v4.1.2"; exit 1; }

        printf 'testing_tools:\n  yq: "v4.1.3"\n' > "${scratch}/double.yaml"
        [[ "$(settings_yq_version "${scratch}/double.yaml")" == "v4.1.3" ]] ||
            { echo "a double-quoted pin was not read"; exit 1; }
        printf 'testing_tools:\n  yq: v4.1.4  # trailing\n' > "${scratch}/bare.yaml"
        [[ "$(settings_yq_version "${scratch}/bare.yaml")" == "v4.1.4" ]] ||
            { echo "an unquoted pin with a trailing comment was not read"; exit 1; }

        printf 'testing_tools:\n  kind: "0.1.0"\nsecurity_tools:\n  yq: v8.8.8\n' > "${scratch}/absent.yaml"
        [[ -z "$(settings_yq_version "${scratch}/absent.yaml")" ]] ||
            { echo "testing_tools has no yq pin, but a later section's was read"; exit 1; }
    )
}

if ! reason=$(check_yq_pin_reader); then
    echo "FAIL: ${reason}" >&2
    exit 1
fi
echo "yq pin reader: agrees with yq on .settings.yaml, reads only testing_tools, handles quoting, empty when absent"

# install_pinned_yq writes the pinned yq to /usr/local/bin, but the yq that runs
# afterwards is whichever comes first on PATH. An earlier one shadowing the pin
# must fail the install, not leave the unpinned yq in use behind a success line.
run_install_pinned_yq() {
    local settings="$1" active_version="$2" install_rc="${3:-0}"
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT
        printf '%b' "${settings}" > "${scratch}/settings.yaml"
        VERSIONS_FILE="${scratch}/settings.yaml"
        GO_ARCH="amd64"
        mkdir "${scratch}/bin"
        printf '#!/usr/bin/env bash\necho "yq (https://github.com/mikefarah/yq/) version %s"\n' \
            "${active_version}" > "${scratch}/bin/yq"
        chmod +x "${scratch}/bin/yq"
        PATH="${scratch}/bin:${PATH}"
        install_release_binary() { echo "INSTALL $*"; return "${install_rc}"; }

        rc=0
        install_pinned_yq || rc=$?
        exit "${rc}"
    ) 2>&1
}

pinned_settings='testing_tools:\n  yq: "v4.1.2"\n'
yq_release="https://github.com/mikefarah/yq/releases/download/v4.1.2"
if ! output=$(run_install_pinned_yq "${pinned_settings}" "v4.1.2"); then
    echo "FAIL: install_pinned_yq failed although the pinned yq is the one on PATH" >&2
    echo "${output}" >&2
    exit 1
fi
if ! grep -qxF "INSTALL ${yq_release}/yq_linux_amd64 manifest:${yq_release}/checksums-bsd yq yq v4.1.2 for Linux amd64" <<< "${output}"; then
    echo "FAIL: install_pinned_yq did not install the pinned asset against checksums-bsd" >&2
    echo "${output}" >&2
    exit 1
fi
if output=$(run_install_pinned_yq "${pinned_settings}" "v4.0.9"); then
    echo "FAIL: a yq v4.0.9 ahead of the pinned v4.1.2 on PATH did not fail install_pinned_yq" >&2
    echo "${output}" >&2
    exit 1
fi
if ! grep -q 'v4.0.9' <<< "${output}"; then
    echo "FAIL: the shadowing error does not name the yq that runs (v4.0.9)" >&2
    echo "${output}" >&2
    exit 1
fi
if output=$(run_install_pinned_yq "${pinned_settings}" "v4.1.2" 1); then
    echo "FAIL: install_pinned_yq succeeded although the download failed" >&2
    echo "${output}" >&2
    exit 1
fi
if ! grep -q 'Failed to install yq' <<< "${output}"; then
    echo "FAIL: a failed yq download was not reported" >&2
    echo "${output}" >&2
    exit 1
fi
if output=$(run_install_pinned_yq 'testing_tools:\n  kind: "0.1.0"\n' "v4.1.2"); then
    echo "FAIL: install_pinned_yq succeeded with no yq pin" >&2
    exit 1
fi
if grep -q '^INSTALL' <<< "${output}"; then
    echo "FAIL: install_pinned_yq installed something with no yq pin" >&2
    exit 1
fi
echo "Pinned yq: installs the pinned asset against checksums-bsd; fails when the download fails, when shadowed on PATH, or when unpinned"

# Homebrew installs its latest oras, not the pin, and `make tools-check`
# requires the exact version. macOS therefore downloads the pinned release, and
# an oras earlier on PATH that shadows it must fail the install.
run_install_pinned_oras() {
    local os="$1" active_version="$2" install_rc="${3:-0}"
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"

        scratch=$(mktemp -d)
        trap 'rm -rf "${scratch}"' EXIT
        OS="${os}"
        GO_ARCH="arm64"
        mkdir "${scratch}/bin"
        printf '#!/usr/bin/env bash\necho "Version:        %s"\n' "${active_version}" > "${scratch}/bin/oras"
        chmod +x "${scratch}/bin/oras"
        PATH="${scratch}/bin:${PATH}"
        install_release_binary() { echo "INSTALL $*"; return "${install_rc}"; }

        rc=0
        install_pinned_oras "v7.6.5" || rc=$?
        echo "RETURNED"
        exit "${rc}"
    ) 2>&1
}

oras_release="https://github.com/oras-project/oras/releases/download/v7.6.5"
if ! output=$(run_install_pinned_oras darwin "7.6.5"); then
    echo "FAIL: install_pinned_oras failed although the pinned oras is the one on PATH" >&2
    echo "${output}" >&2
    exit 1
fi
if ! grep -qxF "INSTALL ${oras_release}/oras_7.6.5_darwin_arm64.tar.gz manifest:${oras_release}/oras_7.6.5_checksums.txt oras oras 7.6.5 for darwin arm64" <<< "${output}"; then
    echo "FAIL: install_pinned_oras did not install the pinned macOS asset against the release checksums" >&2
    echo "${output}" >&2
    exit 1
fi
if output=$(run_install_pinned_oras darwin "7.6.4"); then
    echo "FAIL: an oras 7.6.4 ahead of the pinned 7.6.5 on PATH did not fail install_pinned_oras" >&2
    echo "${output}" >&2
    exit 1
fi
if ! grep -q '7.6.4' <<< "${output}"; then
    echo "FAIL: the shadowing error does not name the oras that runs (7.6.4)" >&2
    echo "${output}" >&2
    exit 1
fi
# The caller logs a failed install and carries on, so a shadowed oras has to
# exit, and only a release that cannot be reached may return.
if grep -qx 'RETURNED' <<< "${output}"; then
    echo "FAIL: install_pinned_oras returned to its caller with a shadowing oras on PATH" >&2
    exit 1
fi
if output=$(run_install_pinned_oras darwin "7.6.5" 1) || ! grep -qx 'RETURNED' <<< "${output}"; then
    echo "FAIL: install_pinned_oras did not return non-zero when the release could not be reached" >&2
    echo "${output}" >&2
    exit 1
fi
# Calling install_pinned_oras directly proves nothing if setup-tools stops
# calling it, or calls Homebrew first.
if ! grep -qE '^[[:space:]]+if install_pinned_oras "\$\{ORAS_VERSION\}"; then$' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools no longer installs oras with install_pinned_oras" >&2
    exit 1
fi
if grep -nE '^[^#]*brew install oras' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools installs oras with Homebrew, which gives the latest release, not the pin" >&2
    exit 1
fi
echo "Pinned oras: installs the pinned macOS asset against the release checksums, exits when shadowed on PATH, returns non-zero when the release cannot be reached"

# A Linux oasdiff archive installs on macOS without error, then fails every run
# with "exec format error". CI runs only on Linux, so this is the only guard.
oasdiff_asset_for() {
    local os="$1" arch="$2" version="$3"
    (
        export SETUP_TOOLS_SOURCE_ONLY="true"
        # shellcheck source=tools/setup-tools
        source "${SETUP_TOOLS}"
        OS="${os}"
        GO_ARCH="${arch}"
        oasdiff_release_asset "${version}"
    )
}

for oasdiff_case in "darwin arm64 darwin_all" "darwin amd64 darwin_all" \
    "linux amd64 linux_amd64" "linux arm64 linux_arm64"; do
    read -r case_os case_arch case_platform <<< "${oasdiff_case}"
    want="oasdiff_1.33.0_${case_platform}.tar.gz"
    got=$(oasdiff_asset_for "${case_os}" "${case_arch}" "v1.33.0")
    if [[ "${got}" != "${want}" ]]; then
        echo "FAIL: oasdiff asset for ${case_os}/${case_arch} = '${got}', want '${want}'" >&2
        exit 1
    fi
done
echo "oasdiff release asset: darwin_all on macOS, linux_<arch> on Linux"

# Calling install_pinned_yq directly proves nothing if setup-tools stops calling it.
if ! grep -qE '^[^#]*(^|[[:space:]])install_pinned_yq([[:space:]]|$)' "${SETUP_TOOLS}"; then
    echo "FAIL: setup-tools no longer calls install_pinned_yq" >&2
    exit 1
fi

# A `releases/latest` URL installs whatever upstream shipped last, not the pin,
# and its checksums move with it -- verified, but not the version CI expects.
# yq installed that way until #2939.
if latest=$(grep -nE '^[^#]*/releases/latest' "${SETUP_TOOLS}"); then
    echo "FAIL: setup-tools downloads from a moving releases/latest URL instead of a pinned version:" >&2
    echo "${latest}" >&2
    exit 1
fi
echo "No install downloads from a moving releases/latest URL"

# --- every binary install is checksum-verified (#2666) ----------------------
# install_release_binary will not run without a checksum source, so routing
# every install through it is what makes verification impossible to skip. This
# guard fails if an install into /usr/local/bin appears anywhere else -- the
# shape a tool takes when it is added the quick way, which is how eight installs
# ended up with no integrity check at all.
#
# Exceptions are named rather than pattern-matched, each with its reason:
#   grype    -- installs through anchore's install.sh, which is itself
#               checksum-pinned (GRYPE_INSTALL_SHA256) and verifies what it fetches.
#   yamllint -- a pip package at a pinned version in a venv, symlinked in. pip
#               resolves it rather than a release checksum, so it is outside
#               what install_release_binary covers.
BIN_INSTALL_EXCEPTIONS=(
    "/usr/local/bin/grype"
    "/usr/local/bin/yamllint"
)

helper_start=$(grep -nE '^install_release_binary\(\) *\{' "${SETUP_TOOLS}" | cut -d: -f1 || true)
if [[ -z "${helper_start}" ]]; then
    echo "FAIL: install_release_binary() is not defined in setup-tools." >&2
    exit 1
fi
helper_end=$(awk -v s="${helper_start}" 'NR > s && /^\}/ { print NR; exit }' "${SETUP_TOOLS}")

# An allowlist, not a list of forbidden verbs. The first version of this check
# enumerated the ways to write a file (mv, cp, curl, ...) and missed `sudo ln`,
# which put yamllint into /usr/local/bin unseen: a verb list fails open for
# every verb nobody anticipated. Instead, every line outside the helper that
# touches /usr/local/bin must be a named exception or a plain read -- a [[ ]]
# test or a log_* message, and never under sudo. Anything else fails.
#
# Both read patterns match the whole line, so a read is a line that is only a
# test or only a log call. Anchoring the start alone let
# `[[ -f x ]] && cp x /usr/local/bin/x` pass as a test, and an unanchored log
# match let `install ... /usr/local/bin/x || log_error "..."` pass as a message.
# [^;&|] keeps a command separator from hiding inside the test.
read_test_re='^[[:space:]]*((el)?if[[:space:]]+)?\[\[[^;&|]*\]\]([[:space:]]*;[[:space:]]*then)?[[:space:]]*$'
read_log_re='^[[:space:]]*log_(info|warning|error|success|debug)[[:space:]]+"[^"]*"[[:space:]]*$'
#
# A command substitution runs before the command it sits in, so a test or log
# line containing one can write while looking like a read:
# `log_info "$(cp x /usr/local/bin/x)"`. The only substitution setup-tools uses
# beside this path is `$(command -v <tool>)`, which is read-only; that one is
# stripped, and any other $() or backtick disqualifies the line.
safe_subst_re='\$\(command -v [[:alnum:]_-]+\)'
bin_dest_re=$'/usr/local/bin/[^[:space:]"\'`;&|()<>]+'

mapfile -t bin_refs < <(
    grep -nE '/usr/local/bin' "${SETUP_TOOLS}" | grep -vE '^[0-9]+:[[:space:]]*#' || true
)

bypasses=()
for entry in "${bin_refs[@]}"; do
    line_no="${entry%%:*}"
    code="${entry#*:}"
    if (( line_no > helper_start && line_no < helper_end )); then
        continue
    fi
    # Excepted only when every /usr/local/bin path the line names is an
    # exception, each compared whole. A substring test let `/usr/local/bin/yq`
    # vouch for `/usr/local/bin/yq-helper`, and let a trailing comment that
    # mentions an excepted path vouch for whatever the line actually installs.
    #
    # "Whole" means up to the next shell delimiter, not the next character
    # outside a filename class: that stopped at `$` and `+`, so
    # "/usr/local/bin/yq${SUFFIX}" and /usr/local/bin/yq+helper both read as yq.
    # This guard stops at the destination as written. A directory assembled in
    # a variable, or a path walked through `..` or a symlink, is past what a
    # text match can see; code review covers those.
    mapfile -t named_paths < <(grep -oE "${bin_dest_re}" <<< "${code}" || true)
    excepted=false
    if (( ${#named_paths[@]} > 0 )); then
        excepted=true
        for named in "${named_paths[@]}"; do
            listed=false
            for exception in "${BIN_INSTALL_EXCEPTIONS[@]}"; do
                [[ "${named}" == "${exception}" ]] && listed=true
            done
            "${listed}" || { excepted=false; break; }
        done
    fi
    "${excepted}" && continue
    unsubstituted="${code}"
    while [[ "${unsubstituted}" =~ ${safe_subst_re} ]]; do
        unsubstituted="${unsubstituted/"${BASH_REMATCH[0]}"/}"
    done
    if [[ "${code}" != *sudo* && "${unsubstituted}" != *'$('* && "${unsubstituted}" != *'`'* ]] \
        && [[ "${code}" =~ ${read_test_re} || "${code}" =~ ${read_log_re} ]]; then
        continue
    fi
    bypasses+=("${entry}")
done

if [[ "${#bypasses[@]}" -ne 0 ]]; then
    echo "FAIL: ${#bypasses[@]} line(s) write to /usr/local/bin outside install_release_binary." >&2
    echo "      Each one can land a binary with no checksum comparison. Route it through" >&2
    echo "      install_release_binary, which will not run without a checksum source, or" >&2
    echo "      add it to BIN_INSTALL_EXCEPTIONS with the reason it cannot be." >&2
    printf '        %s\n' "${bypasses[@]}" >&2
    exit 1
fi

# Assert the installs BY BINARY, for the reason the module-tool check above
# does: the bypass check alone passes vacuously if an install is deleted.
REQUIRED_RELEASE_BINARIES=(
    addlicense chainsaw cosign crane ctlptl flux git-cliff goreleaser hauler
    helm helmfile kind ko kubectl mkcert oasdiff oras syft tilt yq zarf
)

# Join backslash-continued lines first. The binary argument usually sits on a
# continuation line, so matching the first line of each call alone misses it --
# and passes only for the calls where the name happens to appear up front.
mapfile -t helper_calls < <(
    awk '{ if (sub(/\\$/, "")) { buf = buf $0; next } print buf $0; buf = "" }' "${SETUP_TOOLS}" \
        | grep -E '(^|[[:space:]])install_release_binary[[:space:]]' \
        | grep -vE '^[[:space:]]*#' || true
)

missing_binaries=0
for binary in "${REQUIRED_RELEASE_BINARIES[@]}"; do
    # Match the binary as the bare argument that precedes the quoted
    # description, not as any occurrence of the name. The description always
    # contains the tool's name ("ko ${KO_VERSION} for Linux"), so a looser match
    # lets it vouch for a call whose binary argument is gone. Anchoring on the
    # trailing `"` also keeps "helm" from vouching for "helmfile".
    if ! printf '%s\n' "${helper_calls[@]}" | grep -qE "[[:space:]]${binary}[[:space:]]+\""; then
        echo "FAIL: no install_release_binary call installs ${binary}." >&2
        missing_binaries=1
    fi
done
[[ "${missing_binaries}" -eq 0 ]] || exit 1

echo "Every write to /usr/local/bin is accounted for: ${#REQUIRED_RELEASE_BINARIES[@]} checksum-verified through install_release_binary, ${#BIN_INSTALL_EXCEPTIONS[@]} named exceptions"
