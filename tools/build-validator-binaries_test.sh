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

set -euo pipefail

tmp="$(mktemp -d)"
trap 'rm -rf "${tmp}"' EXIT
mkdir -p "${tmp}/bin"

cat > "${tmp}/bin/go" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
if [[ "${1:-}" == env && "${2:-}" == GOARCH ]]; then
  echo amd64
  exit 0
fi
printf '%s\n' "$*" >> "${VALIDATOR_TEST_CALLS}"
EOF
chmod +x "${tmp}/bin/go"

VALIDATOR_TEST_CALLS="${tmp}/calls" \
PATH="${tmp}/bin:${PATH}" \
VALIDATOR_PHASES="deployment,conformance" \
VALIDATOR_ARCHES="amd64,arm64" \
  ./tools/build-validator-binaries

[[ "$(wc -l < "${tmp}/calls" | tr -d ' ')" == 4 ]]
grep -q -- '-o dist/validator/amd64/deployment ./validators/deployment' "${tmp}/calls"
grep -q -- '-o dist/validator/arm64/conformance ./validators/conformance' "${tmp}/calls"

if PATH="${tmp}/bin:${PATH}" VALIDATOR_ARCHES=ppc64le \
  ./tools/build-validator-binaries >/dev/null 2>&1; then
  echo "unsupported architecture unexpectedly passed" >&2
  exit 1
fi

for phase in conformance deployment performance scale; do
  dockerfile="validators/${phase}/Dockerfile"
  if grep -q 'COPY vendor/' "${dockerfile}"; then
    echo "${dockerfile} still copies vendor/" >&2
    exit 1
  fi
  grep -q 'ARG TARGETARCH' "${dockerfile}"
  grep -Fq "COPY dist/validator/\${TARGETARCH}/${phase} /${phase}" "${dockerfile}"
done

# The scale image ships the load generator beside its binary. The Dockerfile
# must take it from the directory build-validator-binaries verified it into,
# never fetch it itself: a download inside the image build is unverified.
grep -Fq 'COPY dist/validator/${TARGETARCH}/kube-burner /usr/local/bin/kube-burner' \
  validators/scale/Dockerfile
if grep -qE 'curl|wget|ADD https' validators/scale/Dockerfile; then
  echo "validators/scale/Dockerfile downloads something during the image build" >&2
  exit 1
fi

# The digest check is the only integrity check the load generator gets, so it
# must fail closed. Both runs use a stub curl that serves a tarball this test
# built, against a settings fixture that pins a digest.
mkdir -p "${tmp}/fetch"
printf 'not really a load generator\n' > "${tmp}/fetch/kube-burner"
chmod +x "${tmp}/fetch/kube-burner"
tar -czf "${tmp}/kube-burner.tar.gz" -C "${tmp}/fetch" kube-burner
served_sha="$(sha256sum "${tmp}/kube-burner.tar.gz" | cut -d' ' -f1)"

# The stub records the URL it was handed as well as serving the tarball. The
# asset name is spelled out in two places — here and in
# tools/update-kube-burner-checksums, which greps the upstream checksums file
# for it — and upstream has changed its goreleaser template's casing before.
# A rename or a casing drift 404s at release time, which is the one moment
# there is no way back.
cat > "${tmp}/bin/curl" <<EOF
#!/usr/bin/env bash
set -euo pipefail
out=""
url=""
while [[ \$# -gt 0 ]]; do
  if [[ "\$1" == --output ]]; then out="\$2"; shift; fi
  if [[ "\$1" == https://* ]]; then url="\$1"; fi
  shift
done
echo "\${url}" >> "${tmp}/urls"
cp "${tmp}/kube-burner.tar.gz" "\${out}"
EOF
chmod +x "${tmp}/bin/curl"

write_settings() {
  cat > "${tmp}/settings.yaml" <<EOF
versions:
  kube_burner: '9.9.9'
  kube_burner_sha256_linux_amd64: '$1'
  kube_burner_sha256_linux_arm64: '$1'
EOF
}

write_settings "${served_sha}"
VALIDATOR_TEST_CALLS="${tmp}/calls-scale" \
PATH="${tmp}/bin:${PATH}" \
SETTINGS_FILE="${tmp}/settings.yaml" \
VALIDATOR_PHASES="scale" \
VALIDATOR_ARCHES="amd64" \
  ./tools/build-validator-binaries >/dev/null
if [[ ! -x dist/validator/amd64/kube-burner ]]; then
  echo "the verified load generator was not installed" >&2
  exit 1
fi
rm -f dist/validator/amd64/kube-burner dist/validator/amd64/scale

write_settings "$(printf 'a%.0s' {1..64})"
if VALIDATOR_TEST_CALLS="${tmp}/calls-scale" \
  PATH="${tmp}/bin:${PATH}" \
  SETTINGS_FILE="${tmp}/settings.yaml" \
  VALIDATOR_PHASES="scale" \
  VALIDATOR_ARCHES="amd64" \
  ./tools/build-validator-binaries >/dev/null 2>&1; then
  echo "a load generator whose digest did not match was accepted" >&2
  exit 1
fi
if [[ -e dist/validator/amd64/kube-burner ]]; then
  echo "a load generator whose digest did not match was installed anyway" >&2
  exit 1
fi
rm -f dist/validator/amd64/scale

for caller in \
  .github/actions/aicr-build/build-validator-images.sh \
  .github/workflows/on-push.yaml \
  .github/workflows/on-tag.yaml \
  .github/workflows/uat-aws.yaml \
  .github/workflows/uat-azure.yaml \
  .github/workflows/uat-gcp.yaml \
  .github/workflows/vuln-scan-images.yaml \
  Makefile; do
  grep -q 'build-validator-binaries' "${caller}"
done

echo "validator binary build tests passed"

# The URL the stub recorded, per architecture. amd64 maps to the x86_64 asset
# upstream publishes; nothing else asserts that mapping.
write_settings "${served_sha}"
want_amd64="https://github.com/kube-burner/kube-burner/releases/download/v9.9.9/kube-burner-V9.9.9-linux-x86_64.tar.gz"
want_arm64="https://github.com/kube-burner/kube-burner/releases/download/v9.9.9/kube-burner-V9.9.9-linux-arm64.tar.gz"
rm -f "${tmp}/urls"
VALIDATOR_TEST_CALLS="${tmp}/calls-url" \
PATH="${tmp}/bin:${PATH}" \
SETTINGS_FILE="${tmp}/settings.yaml" \
VALIDATOR_PHASES="scale" \
VALIDATOR_ARCHES="amd64 arm64" \
  ./tools/build-validator-binaries >/dev/null
for want in "${want_amd64}" "${want_arm64}"; do
  if ! grep -Fqx "${want}" "${tmp}/urls"; then
    echo "build-validator-binaries did not fetch ${want}; it fetched:" >&2
    cat "${tmp}/urls" >&2
    exit 1
  fi
done

# Apache-2.0 section 4(a): the image redistributes the binary, so it must
# carry the License text too. The release asset does not travel with a pull.
grep -Fq 'COPY validators/scale/licenses/binary-notices.md' validators/scale/Dockerfile
if grep -Fq 'validators/scale/licenses/binary-notices.md' .dockerignore; then
  grep -Fq '!validators/scale/licenses/binary-notices.md' .dockerignore
else
  echo ".dockerignore drops the attribution the scale image copies in" >&2
  exit 1
fi

echo "kube-burner asset URL and attribution tests passed"
