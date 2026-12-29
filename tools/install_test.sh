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

# Hermetic tests for the release installer (./install): provenance verification
# fails closed, is skipped with a warning for a missing or old cosign, pins the
# identity to the installed tag, a malformed latest tag is rejected, and the
# post-install steps run the new binary wherever the install dir is on PATH.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
INSTALLER="${SCRIPT_DIR}/../install"
SCRATCH=$(mktemp -d)
trap 'rm -rf "${SCRATCH}"' EXIT

TAG=v1.2.3
case "$(uname -s)" in
  Linux) OS=linux ;;
  Darwin) OS=darwin ;;
  *) echo "Unsupported test OS" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  arm64|aarch64) ARCH=arm64 ;;
  *) echo "Unsupported test architecture" >&2; exit 1 ;;
esac
ASSET="aicr_${TAG#v}_${OS}_${ARCH}.tar.gz"
ATTESTATION=aicr-attestation.sigstore.json
IDENTITY_RE='^https://github\.com/NVIDIA/aicr/\.github/workflows/on-tag\.yaml@refs/tags/v1\.2\.3$'

# An explicit tool PATH keeps an installed cosign, sudo, or aicr from affecting
# the fixtures, and prevents downloads from reaching the network.
mkdir -p "${SCRATCH}/bin"
for tool in bash uname tar gzip shasum grep tr awk sed sort tail head mktemp chmod dirname mkdir mv rm; do
  ln -s "$(command -v "${tool}")" "${SCRATCH}/bin/${tool}"
done
cat > "${SCRATCH}/bin/curl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
destination= url= head=false
while [[ $# -gt 0 ]]; do
  case "$1" in
    -o) destination="$2"; shift 2 ;;
    -w|-H) shift 2 ;;
    -sI) head=true; shift ;;
    https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
if [[ "${head}" == true ]]; then
  [[ "${url}" == https://github.com/NVIDIA/aicr/releases/latest ]] || exit 22
  printf 'HTTP/2 302\r\nlocation: https://github.com/NVIDIA/aicr/releases/tag/%s\r\n\r\n' "${INSTALL_TEST_TAG}"
  exit 0
fi
printf '%s\n' "${url}" >> "${INSTALL_TEST_DOWNLOADS}"
if [[ -n "${destination}" && -f "${INSTALL_TEST_FIXTURES}/${url##*/}" ]]; then
  cp "${INSTALL_TEST_FIXTURES}/${url##*/}" "${destination}"
  printf '200'
else
  printf '404'
fi
STUB
chmod +x "${SCRATCH}/bin/curl"
ln -s "$(command -v cp)" "${SCRATCH}/bin/cp"

failures=0
fail() {
  echo "FAIL: $*" >&2
  failures=$((failures + 1))
}

make_release() {
  local root="$1"
  mkdir -p "${root}/contents" "${root}/assets" "${root}/home"
  printf '#!/usr/bin/env bash\nprintf "aicr fixture\\n"\nprintf "%%s\\n" "$*" >> "${INSTALL_TEST_AICR_CALLS}"\n[[ "$1" != trust ]] || exit "${INSTALL_TEST_TRUST_RESULT:-0}"\n' > "${root}/contents/aicr"
  chmod +x "${root}/contents/aicr"
  printf '{"fixture":"%s"}\n' "${TAG}" > "${root}/contents/${ATTESTATION}"
  tar -czf "${root}/assets/${ASSET}" -C "${root}/contents" aicr "${ATTESTATION}"
  (cd "${root}/assets" && shasum -a 256 "${ASSET}" > aicr_checksums.txt)
}

make_existing_install() {
  local root="$1"
  mkdir -p "${root}/install dir"
  printf 'old binary\n' > "${root}/install dir/aicr"
  printf 'old attestation\n' > "${root}/install dir/${ATTESTATION}"
  cp "${root}/install dir/aicr" "${root}/before-binary"
  cp "${root}/install dir/${ATTESTATION}" "${root}/before-attestation"
}

# The stub accepts only the exact verify-blob-attestation shape and the
# extracted release files, so a call with the wrong blob or bundle fails.
make_cosign() {
  local root="$1"
  mkdir -p "${root}/bin"
  cat > "${root}/bin/cosign" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
if [[ "$1" == version ]]; then
  printf 'GitVersion: %s\n' "${INSTALL_TEST_COSIGN_VERSION}"
  exit 0
fi
printf '%s\n' "$@" > "${INSTALL_TEST_COSIGN_CALLS}"
[[ "$1" == verify-blob-attestation ]] || exit 22
shift
bundle=
while [[ $# -gt 1 ]]; do
  case "$1" in
    --bundle) bundle="$2"; shift 2 ;;
    --type|--certificate-oidc-issuer|--certificate-identity-regexp) shift 2 ;;
    *) exit 22 ;;
  esac
done
cmp -s "${INSTALL_TEST_CONTENTS}/aicr" "$1" || exit 22
cmp -s "${INSTALL_TEST_CONTENTS}/aicr-attestation.sigstore.json" "${bundle}" || exit 22
exit "${INSTALL_TEST_COSIGN_RESULT:-0}"
STUB
  chmod +x "${root}/bin/cosign"
  ln -sf "$(command -v cmp)" "${root}/bin/cmp"
}

# INSTALL_TEST_PATH_DIR replaces the install dir as the last PATH entry.
run_installer() {
  local root="$1"
  PATH="${root}/bin:${SCRATCH}/bin:${INSTALL_TEST_PATH_DIR:-${root}/install dir}" HOME="${root}/home" \
    XDG_DATA_HOME='' XDG_CONFIG_HOME='' SUDO_USER="${INSTALL_TEST_SUDO_USER:-}" \
    AICR_NO_COMPLETIONS="${INSTALL_TEST_NO_COMPLETIONS:-1}" \
    INSTALL_TEST_TAG="${INSTALL_TEST_TAG:-${TAG}}" \
    INSTALL_TEST_FIXTURES="${root}/assets" \
    INSTALL_TEST_CONTENTS="${root}/contents" \
    INSTALL_TEST_DOWNLOADS="${root}/downloads" \
    INSTALL_TEST_COSIGN_CALLS="${root}/cosign-calls" \
    INSTALL_TEST_AICR_CALLS="${root}/aicr-calls" \
    bash "${INSTALLER}" -d "${INSTALL_TEST_DIR-${root}/install dir}" > "${root}/install.log" 2>&1
}

assert_installed() {
  local root="$1"
  cmp -s "${root}/contents/aicr" "${root}/install dir/aicr" || fail "${root##*/}: release binary was not installed"
  cmp -s "${root}/contents/${ATTESTATION}" "${root}/install dir/${ATTESTATION}" \
    || fail "${root##*/}: release attestation was not installed"
}

assert_new_binary_ran() {
  local root="$1" call
  for call in '--version' 'trust update'; do
    grep -Fxq -- "${call}" "${root}/aicr-calls" 2>/dev/null \
      || fail "${root##*/}: the installed binary was not run with '${call}'"
  done
}

assert_no_path_warning() {
  ! grep -q 'on your PATH' "$1/install.log" || fail "${1##*/}: a PATH warning was printed"
}

assert_path_advice() {
  local dir="$1/${2:-install dir}" advice
  advice=$(grep -o 'export PATH=.*' "$1/install.log" | sed $'s/\033.*//') || { fail "${1##*/}: the PATH advice is missing"; return; }
  # Run the advice as a user would. It must put the directory first and keep the
  # rest of the user's PATH, which differs from the installer's.
  [[ "$(PATH="$1/user bin:${PATH}" bash -c "${advice}"$'\necho "${PATH}"')" == "${dir}:$1/user bin:${PATH}" ]] \
    || fail "${1##*/}: the PATH advice does not work: ${advice}"
}

assert_update_hint() {
  local root="$1" hint
  hint=$(grep 'aicr trust update' "${root}/install.log") || { fail "${root##*/}: the update hint is missing"; return; }
  : > "${root}/aicr-calls"
  INSTALL_TEST_AICR_CALLS="${root}/aicr-calls" bash -c "${hint}" >/dev/null 2>&1 || true
  grep -qx 'trust update' "${root}/aicr-calls" || fail "${root##*/}: the update hint does not run the installed binary: ${hint}"
}

assert_untouched() {
  local root="$1"
  cmp -s "${root}/before-binary" "${root}/install dir/aicr" || fail "${root##*/}: existing binary was replaced"
  cmp -s "${root}/before-attestation" "${root}/install dir/${ATTESTATION}" \
    || fail "${root##*/}: existing attestation was changed"
}

root="${SCRATCH}/verified"
make_release "${root}"
make_existing_install "${root}"
make_cosign "${root}"
if INSTALL_TEST_COSIGN_VERSION=v3.1.0 run_installer "${root}"; then
  assert_installed "${root}"
  grep -q 'Provenance verified' "${root}/install.log" || fail "verified: success was not reported"
  for argument in verify-blob-attestation https://slsa.dev/provenance/v1 \
    https://token.actions.githubusercontent.com "${IDENTITY_RE}"; do
    grep -Fxq -- "${argument}" "${root}/cosign-calls" || fail "verified: cosign was not given ${argument}"
  done
else
  fail "installation with a passing provenance check failed"
  cat "${root}/install.log" >&2
fi

root="${SCRATCH}/cosign-failure"
make_release "${root}"
make_existing_install "${root}"
make_cosign "${root}"
if INSTALL_TEST_COSIGN_VERSION=v3.1.0 INSTALL_TEST_COSIGN_RESULT=1 run_installer "${root}"; then
  fail "failed provenance verification still installed the binary"
elif ! grep -q 'Provenance verification failed' "${root}/install.log"; then
  fail "cosign-failure: failed for the wrong reason"
  cat "${root}/install.log" >&2
fi
assert_untouched "${root}"
grep -Fxq -- "${IDENTITY_RE}" "${root}/cosign-calls" 2>/dev/null \
  || fail "cosign-failure: cosign was not given the tag-pinned identity"

# Release provenance is logged to Rekor v2, which cosign verifies only from
# v3.1.0, so an older cosign must skip the check rather than fail closed.
root="${SCRATCH}/old-cosign"
make_release "${root}"
make_cosign "${root}"
if INSTALL_TEST_COSIGN_VERSION=v3.0.6 run_installer "${root}"; then
  assert_installed "${root}"
  [[ ! -e "${root}/cosign-calls" ]] || fail "old-cosign: an unsupported cosign was used for verification"
  grep -q 'older than the minimum required' "${root}/install.log" || fail "old-cosign: skip was not reported"
else
  fail "installation with an older cosign failed"
  cat "${root}/install.log" >&2
fi

root="${SCRATCH}/no-cosign"
make_release "${root}"
if run_installer "${root}"; then
  assert_installed "${root}"
  grep -q 'cosign not found' "${root}/install.log" || fail "no-cosign: skip was not reported"
  assert_new_binary_ran "${root}"
  assert_no_path_warning "${root}"
else
  fail "installation without cosign failed"
  cat "${root}/install.log" >&2
fi

# A tag with a regexp metacharacter would widen the anchored identity, so it is
# rejected before anything is downloaded.
root="${SCRATCH}/malformed-tag"
make_release "${root}"
make_existing_install "${root}"
make_cosign "${root}"
if INSTALL_TEST_TAG='v1.2.3|.*' INSTALL_TEST_COSIGN_VERSION=v3.1.0 run_installer "${root}"; then
  fail "a malformed latest tag was accepted"
elif ! grep -q 'does not look like a release tag' "${root}/install.log"; then
  fail "malformed-tag: failed for the wrong reason"
  cat "${root}/install.log" >&2
fi
assert_untouched "${root}"
[[ ! -e "${root}/downloads" ]] || fail "malformed-tag: assets were downloaded"
[[ ! -e "${root}/cosign-calls" ]] || fail "malformed-tag: cosign was called"

root="${SCRATCH}/not-on-path"
make_release "${root}"
if INSTALL_TEST_PATH_DIR="${SCRATCH}/bin" INSTALL_TEST_NO_COMPLETIONS=0 run_installer "${root}"; then
  assert_installed "${root}"
  assert_new_binary_ran "${root}"
  assert_path_advice "${root}"
  for completion in bash-completion/completions/aicr zsh/site-functions/_aicr; do
    [[ -s "${root}/home/.local/share/${completion}" ]] || fail "not-on-path: ${completion} was not installed"
  done
else
  fail "installation to a directory that is not on PATH failed"
  cat "${root}/install.log" >&2
fi

# The trust update also fails here, which must not fail the installation.
root="${SCRATCH}/shadowed"
make_release "${root}"
mkdir -p "${root}/old"
printf '#!/usr/bin/env bash\necho old >> "%s"\n' "${root}/old-calls" > "${root}/old/aicr"
chmod +x "${root}/old/aicr"
if INSTALL_TEST_PATH_DIR="${root}/old:${root}/install dir" INSTALL_TEST_TRUST_RESULT=1 run_installer "${root}"; then
  assert_installed "${root}"
  assert_new_binary_ran "${root}"
  assert_path_advice "${root}"
  [[ ! -e "${root}/old-calls" ]] || fail "shadowed: the older aicr on PATH was run"
  assert_update_hint "${root}"
else
  fail "installation behind an older aicr on PATH failed"
  cat "${root}/install.log" >&2
fi

root="${SCRATCH}/linked-dir"
make_release "${root}"
ln -s "install dir" "${root}/link"
INSTALL_TEST_PATH_DIR="${root}/link" run_installer "${root}" || fail "installation behind a linked PATH entry failed"
assert_no_path_warning "${root}"

root="${SCRATCH}/relative-dir"
make_release "${root}"
(cd "${root}" && INSTALL_TEST_PATH_DIR="${SCRATCH}/bin" INSTALL_TEST_DIR='install $dir#1' INSTALL_TEST_TRUST_RESULT=1 run_installer "${root}") \
  || fail "installation to a relative directory failed"
assert_path_advice "${root}" 'install $dir#1'
assert_update_hint "${root}"
# zsh with EXTENDED_GLOB treats a bare # in a command as a pattern.
grep -Fq 'dir\#1/aicr trust update' "${root}/install.log" || fail "relative-dir: the update hint does not escape #"

# An empty directory must fail, not install into the current directory.
root="${SCRATCH}/empty-dir"
make_release "${root}"
mkdir "${root}/cwd"
if (cd "${root}/cwd" && INSTALL_TEST_DIR='' run_installer "${root}"); then
  fail "installation to an empty directory name succeeded"
fi
[[ ! -e "${root}/cwd/aicr" ]] || fail "empty-dir: aicr was installed into the current directory"

# sudo replaces PATH, so a warning about it would be about the wrong one.
root="${SCRATCH}/sudo"
make_release "${root}"
INSTALL_TEST_PATH_DIR="${SCRATCH}/bin" INSTALL_TEST_SUDO_USER=someone run_installer "${root}" \
  || fail "installation under sudo failed"
assert_no_path_warning "${root}"

if [[ "${failures}" -ne 0 ]]; then
  echo "${failures} installer assertion(s) failed" >&2
  exit 1
fi
echo "Installer fails closed on provenance, skips for missing or old cosign, rejects malformed tags, and runs the binary it installed"
