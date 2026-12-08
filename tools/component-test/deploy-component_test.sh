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

# Unit harness for the per-component fixture hook in deploy-component.sh.
# Run directly: bash tools/component-test/deploy-component_test.sh
# Wired into CI via `make test` (test-shell target).
#
# Hermetic: stubs `kubectl`, `helm` and the aicr binary, so no cluster or
# registry is touched. The snapshot fixture must reach `aicr bundle` with its
# claim flags and apply a ReadWriteOnce claim; otherwise the Kind run falls back
# to the chart's ReadWriteMany claim, which cannot bind.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUBJECT="${SCRIPT_DIR}/deploy-component.sh"

command -v yq >/dev/null 2>&1 || { echo "FAIL: yq is not on PATH; deploy-component.sh reads the registry with it" >&2; exit 1; }

STUB_DIR="$(mktemp -d)"
trap 'rm -rf "${STUB_DIR}"' EXIT
ALOG="${STUB_DIR}/aicr.log"
KLOG="${STUB_DIR}/kubectl.log"
export ALOG KLOG

# kubectl: records what `apply -f -` receives. `create namespace` prints a
# Namespace only in the `--dry-run=client -o yaml` form, as the real one does;
# otherwise it prints the status line. aicr: one argument per line, so an
# assertion matches a whole argument, and a bundle with a no-op deploy.sh.
cat >"${STUB_DIR}/kubectl" <<'STUB'
#!/usr/bin/env bash
if [[ "$1" == "apply" ]]; then cat >>"${KLOG}"; fi
if [[ "$1" == "create" && "$2" == "namespace" ]]; then
    if [[ " $* " == *" --dry-run=client "* && " $* " == *" -o yaml "* ]]; then
        printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n' "$3"
    else
        echo "namespace/$3 created"
    fi
fi
exit 0
STUB

cat >"${STUB_DIR}/helm" <<'STUB'
#!/usr/bin/env bash
exit 0
STUB

cat >"${STUB_DIR}/aicr" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$@" >>"${ALOG}"
out=""
while [[ $# -gt 0 ]]; do
    if [[ "$1" == "--output" ]]; then out="$2"; fi
    shift
done
mkdir -p "${out}"
printf '#!/usr/bin/env bash\nexit 0\n' >"${out}/deploy.sh"
STUB

chmod +x "${STUB_DIR}/kubectl" "${STUB_DIR}/helm" "${STUB_DIR}/aicr"

OUT=""
RC=0
AICR_ARGS=""
APPLIED=""
# run <component> [bundle-extra-args]: run the script for one component,
# capturing its output in $OUT, its exit code in $RC, aicr's argv in $AICR_ARGS
# and the applied manifests in $APPLIED. The second argument is the caller's
# BUNDLE_EXTRA_ARGS; without it the variable is unset.
run() {
    : >"${ALOG}"
    : >"${KLOG}"
    local extra=(-u BUNDLE_EXTRA_ARGS)
    if [[ $# -gt 1 ]]; then extra=(BUNDLE_EXTRA_ARGS="$2"); fi
    OUT="$(env -u HELM_NAMESPACE "${extra[@]}" \
        PATH="${STUB_DIR}:${PATH}" AICR_BIN="${STUB_DIR}/aicr" COMPONENT="$1" \
        bash "${SUBJECT}" 2>&1)"
    RC=$?
    AICR_ARGS="$(cat "${ALOG}")"
    APPLIED="$(cat "${KLOG}")"
}

fails=0
pass() { echo "PASS: $1"; }
fail() { echo "FAIL: $1: $2"; fails=$((fails + 1)); }

check_rc() { # <name> <want_rc>
    if [[ "${RC}" == "$2" ]]; then pass "$1"; else fail "$1" "want rc=$2 got rc=${RC}: ${OUT}"; fi
}
check_set() { # <name> <value>: --set immediately followed by <value>
    if grep -qxF -- "$2" <<<"${AICR_ARGS}" &&
        [[ "$(grep -B1 -xF -- "$2" <<<"${AICR_ARGS}" | head -1)" == "--set" ]]; then
        pass "$1"
    else
        fail "$1" "aicr bundle was not passed --set $2"
    fi
}
check_no_arg() { # <name> <substring>
    if grep -qF -- "$2" <<<"${AICR_ARGS}"; then
        fail "$1" "aicr bundle was passed: $(grep -F -- "$2" <<<"${AICR_ARGS}")"
    else
        pass "$1"
    fi
}
check_applied() { # <name> <needle>
    if [[ "${APPLIED}" == *"$2"* ]]; then pass "$1"; else fail "$1" "applied manifests lack: $2"; fi
}
check_first_applied() { # <name> <kind> <metadata.name>: the first object applied
    local kind name
    kind="$(grep -m1 '^kind:' <<<"${APPLIED}")"
    name="$(grep -m1 '^  name:' <<<"${APPLIED}")"
    if [[ "${kind}" == "kind: $2" && "${name}" == "  name: $3" ]]; then
        pass "$1"
    else
        fail "$1" "first applied object is '${kind}' '${name}', want kind $2 named $3"
    fi
}

# 1. The snapshot fixture points the bundle at its own claim and creates that
#    claim as ReadWriteOnce in the component's namespace.
run snapshot
check_rc "snapshot-deploys" 0
check_set "snapshot-claim-not-created" "snapshot:storage.pvc.create=false"
check_set "snapshot-claim-named" "snapshot:storage.pvc.name=snapshot-pvc"
check_applied "snapshot-claim-kind" "kind: PersistentVolumeClaim"
check_applied "snapshot-claim-name" "name: snapshot-pvc"
check_applied "snapshot-claim-namespace" "namespace: snapshot"
check_applied "snapshot-claim-rwo" 'accessModes: ["ReadWriteOnce"]'
check_first_applied "snapshot-namespace-first" Namespace snapshot

# 2. The fixture appends to the caller's BUNDLE_EXTRA_ARGS instead of
#    replacing them.
run snapshot "--set snapshot:daemonset.resources.limits.memory=8Gi"
check_rc "snapshot-caller-args-deploys" 0
check_set "snapshot-caller-args-kept" "snapshot:daemonset.resources.limits.memory=8Gi"
check_set "snapshot-caller-args-claim" "snapshot:storage.pvc.name=snapshot-pvc"

# 3. A component without a fixture gets no fixture flags.
run cert-manager
check_rc "no-fixture-deploys" 0
check_no_arg "no-fixture-no-claim-flags" "storage.pvc"

if [[ "${fails}" -gt 0 ]]; then
    echo "${fails} check(s) failed"
    exit 1
fi
echo "all checks passed"
