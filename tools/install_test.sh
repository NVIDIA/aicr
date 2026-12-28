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
# archive checksum is verified with whichever SHA-256 tool the host has.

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
mkdir -p "${SCRATCH}/bin" "${SCRATCH}/shasum" "${SCRATCH}/sha256sum" "${SCRATCH}/both" "${SCRATCH}/no-sha256"
for tool in bash uname tar gzip grep tr awk sed sort tail head mktemp chmod mkdir mv rm; do
  ln -s "$(command -v "${tool}")" "${SCRATCH}/bin/${tool}"
done
# Each SHA-256 tool has its own directory, so a case picks the one the installer
# finds. The sha256sum stand-in takes only -c, as busybox does.
ln -s "$(command -v shasum)" "${SCRATCH}/shasum/shasum"
cat > "${SCRATCH}/sha256sum/sha256sum" <<STUB
#!/usr/bin/env bash
[[ "\$#" -eq 1 && "\$1" == -c ]] || { echo "sha256sum: unexpected arguments: \$*" >&2; exit 1; }
exec "${SCRATCH}/shasum/shasum" -a 256 -c
STUB
chmod +x "${SCRATCH}/sha256sum/sha256sum"
# macOS ships both tools, and its sha256sum prints usage for -c with no file.
ln -s "${SCRATCH}/shasum/shasum" "${SCRATCH}/both/shasum"
cat > "${SCRATCH}/both/sha256sum" <<'STUB'
#!/usr/bin/env bash
echo "usage: sha256sum [-bctwz] [files ...]" >&2
exit 1
STUB
chmod +x "${SCRATCH}/both/sha256sum"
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
  printf '#!/usr/bin/env bash\nprintf "aicr fixture\\n"\n' > "${root}/contents/aicr"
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

# The install dir is last on PATH so the post-install `aicr --version` and
# `aicr trust update` run the fixture binary.
run_installer() {
  local root="$1"
  PATH="${root}/bin:${SCRATCH}/bin:${SCRATCH}/${INSTALL_TEST_SHA256:-shasum}:${root}/install dir" HOME="${root}/home" \
    AICR_NO_COMPLETIONS=1 \
    INSTALL_TEST_TAG="${INSTALL_TEST_TAG:-${TAG}}" \
    INSTALL_TEST_FIXTURES="${root}/assets" \
    INSTALL_TEST_CONTENTS="${root}/contents" \
    INSTALL_TEST_DOWNLOADS="${root}/downloads" \
    INSTALL_TEST_COSIGN_CALLS="${root}/cosign-calls" \
    bash "${INSTALLER}" -d "${root}/install dir" > "${root}/install.log" 2>&1
}

assert_installed() {
  local root="$1"
  cmp -s "${root}/contents/aicr" "${root}/install dir/aicr" || fail "${root##*/}: release binary was not installed"
  cmp -s "${root}/contents/${ATTESTATION}" "${root}/install dir/${ATTESTATION}" \
    || fail "${root##*/}: release attestation was not installed"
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

root="${SCRATCH}/sha256sum-only"
make_release "${root}"
if INSTALL_TEST_SHA256=sha256sum run_installer "${root}"; then
  assert_installed "${root}"
  grep -q 'Checksum verified' "${root}/install.log" || fail "sha256sum-only: success was not reported"
else
  fail "installation with sha256sum and no shasum failed"
  cat "${root}/install.log" >&2
fi

for sha256_tool in shasum sha256sum; do
  root="${SCRATCH}/corrupt-${sha256_tool}"
  make_release "${root}"
  make_existing_install "${root}"
  printf 'corrupt' >> "${root}/assets/${ASSET}"
  if INSTALL_TEST_SHA256="${sha256_tool}" run_installer "${root}"; then
    fail "corrupt-${sha256_tool}: a corrupt archive was installed"
  elif ! grep -q 'Checksum verification failed' "${root}/install.log"; then
    fail "corrupt-${sha256_tool}: failed for the wrong reason"
    cat "${root}/install.log" >&2
  fi
  assert_untouched "${root}"
done

root="${SCRATCH}/both-tools"
make_release "${root}"
if INSTALL_TEST_SHA256=both run_installer "${root}"; then
  assert_installed "${root}"
else
  fail "both-tools: installation with the macOS sha256sum failed"
  cat "${root}/install.log" >&2
fi

# shasum stays strict about malformed lines.
root="${SCRATCH}/shasum-strict"
make_release "${root}"
printf 'malformed %s\n' "${ASSET}" >> "${root}/assets/aicr_checksums.txt"
if INSTALL_TEST_SHA256=shasum run_installer "${root}"; then
  fail "shasum-strict: a malformed checksum line was accepted"
elif ! grep -q 'Checksum verification failed' "${root}/install.log"; then
  fail "shasum-strict: failed for the wrong reason"
  cat "${root}/install.log" >&2
fi

# A missing tool is named before anything is downloaded, not reported as tampering.
root="${SCRATCH}/no-sha256-tool"
make_release "${root}"
if INSTALL_TEST_SHA256=no-sha256 run_installer "${root}"; then
  fail "installation without a SHA-256 tool succeeded"
elif ! grep -q 'Required tools not installed: sha256sum or shasum' "${root}/install.log"; then
  fail "no-sha256-tool: failed for the wrong reason"
  cat "${root}/install.log" >&2
fi
[[ ! -e "${root}/downloads" ]] || fail "no-sha256-tool: assets were downloaded"

if [[ "${failures}" -ne 0 ]]; then
  echo "${failures} installer assertion(s) failed" >&2
  exit 1
fi
echo "Installer fails closed on provenance, skips for missing or old cosign, rejects malformed tags, and checks SHA-256 with sha256sum or shasum"
