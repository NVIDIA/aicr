#!/bin/bash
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

# =============================================================================
# Third-party catalog with gated evidence: shared setup and flow
# =============================================================================
#
# Sourced, never run. It defines defaults and functions and sets no shell
# options: callers run under `set -euo pipefail`. Every function that checks a
# result exits non-zero, with a message on stderr, when the check fails.
#
# Sourced by run.sh (the local runner), by each step of chainsaw-test.yaml (the
# suite kms-ministack-e2e.yaml runs), and by the CI workflow to start the
# registry, so all three share one implementation. Names start with cel_, for
# catalog evidence lane.
#
# Setup:
#   cel_aws_env            dummy AWS credentials for the emulator
#   cel_setup_tls          mkcert CA + localhost cert; exports SSL_CERT_FILE, AWS_CA_BUNDLE
#   cel_start_ministack    MiniStack KMS over TLS at MINISTACK_ENDPOINT
#   cel_provision_kms_key  ECDSA P-256 key; exports KMS_KEY_ARN, KMS_URI, KMS_PEM_FILE
#   cel_start_registry     TLS registry; exports CEL_REGISTRY (127.0.0.1:<port>)
#   cel_build_aicr         builds aicr unless AICR_BIN is set; exports AICR_BIN
#   cel_teardown           removes the containers and the generated cert
#
# Flow, in order (state under CEL_FLOW):
#   cel_flow_reset           empty partner/ and consumer/ directories
#   cel_publish_catalog      partner: publish and KMS-sign the catalog, no tlog;
#                            write the partner's own trust policy
#   cel_verify_catalog_ref   consumer: verify it by digest under the oci rule
#   cel_pull_catalog         consumer: pull it, pin its content digest, verify the dir
#   cel_resolve_recipe       consumer: resolve the partner recipe from it
#   cel_gen_bundles          partner: write the good/withheld/observed/missing-phase bundles
#   cel_publish_evidence     partner: KMS-sign and push one bundle, no tlog
#   cel_index_add            partner: verify a bundle under its own policy and
#                            add it to an index
#   cel_gate                 consumer: aicr recipe --require-catalog-evidence,
#                            which verifies again under the consumer's policy
#   cel_expect_admission     the gate admits the recipe by a given bundle
#   cel_expect_gate_refusal  the gate refuses with exit 4 and a given message
#
# Helpers: cel_write_policy (the consumer's trust policy),
# cel_write_partner_policy (the partner's), cel_bundle_ref (a pushed bundle's
# pinned reference), cel_index_with_bundle (an index whose one
# entry points at another bundle), cel_expect_refusal (any command, exit code
# and message), cel_run (prints, then runs). AICR_BIN is invoked directly, so
# tools/coverage counts what the suite runs.
#
# Environment (defaults below):
#   AICR_BIN            aicr binary
#   CEL_WORK            working directory; the flow keeps its state in CEL_WORK/flow
#   CEL_CERT_DIR        mkcert cert.pem/key.pem, mounted into both containers;
#                       defaults to MINISTACK_CERT_DIR, as the CI workflow sets it
#   CEL_REGISTRY        registry host:port, set by cel_start_registry
#   KMS_URI             awskms://<host:port>/<arn>, set by cel_provision_kms_key
#   KMS_PEM_FILE        the key's exported PEM public key
#   MINISTACK_ENDPOINT  https://localhost:<MINISTACK_PORT>
#   SSL_CERT_FILE       the mkcert root CA, trusted by aicr, catalog-release and oras
# =============================================================================

CEL_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CEL_ROOT="$(cd "${CEL_DIR}/../../../.." && pwd)"

# cel_abs_path prints $1, anchored at the current directory when relative. The
# configured paths are anchored here, at the caller's directory, because the
# helpers and the Chainsaw scripts run from others and docker needs them
# absolute.
cel_abs_path() {
  case "$1" in
    /*) printf '%s\n' "$1" ;;
    *) printf '%s/%s\n' "${PWD}" "$1" ;;
  esac
}

if [ -n "${AICR_BIN:-}" ]; then
  AICR_BIN="$(cel_abs_path "${AICR_BIN}")"
fi
CEL_WORK="$(cel_abs_path "${CEL_WORK:-${TMPDIR:-/tmp}/aicr-catalog-evidence-kms}")"
CEL_FLOW="${CEL_WORK}/flow"
# Under $HOME by default so Colima shares it into its VM; a /tmp path is not
# visible inside the containers there.
CEL_CERT_DIR="$(cel_abs_path "${CEL_CERT_DIR:-${MINISTACK_CERT_DIR:-${HOME}/.aicr-catalog-evidence-tls}}")"

MINISTACK_PORT="${MINISTACK_PORT:-4566}"
MINISTACK_ENDPOINT="${MINISTACK_ENDPOINT:-https://localhost:${MINISTACK_PORT}}"
CEL_MINISTACK_CONTAINER="${CEL_MINISTACK_CONTAINER:-aicr-catalog-evidence-ministack}"
CEL_REGISTRY_CONTAINER="${CEL_REGISTRY_CONTAINER:-aicr-catalog-evidence-registry}"

# The partner, its catalog and its recipe.
CEL_CATALOG_NAME="partner-x"
CEL_CATALOG_SRC="${CEL_DIR}/testdata/partner-catalog"
CEL_CATALOG_REPO="partner-x/catalog"
CEL_EVIDENCE_REPO="partner-x/evidence"
CEL_CRITERIA=(--service partner-cloud --accelerator h100 --intent training)
# A recipe of the embedded catalog, which the layered partner catalog also
# resolves: the recipe a rewritten index entry claims evidence for. Used by
# chainsaw-test.yaml.
# shellcheck disable=SC2034
CEL_OTHER_CRITERIA=(--service eks --accelerator h100 --intent training)

# --- helpers -----------------------------------------------------------------

cel_log() {
  printf '[catalog-evidence] %s\n' "$*" >&2
}

cel_fail() {
  printf '[catalog-evidence] FAIL: %s\n' "$*" >&2
  exit 1
}

# cel_run prints a command, then runs it.
cel_run() {
  printf '[catalog-evidence] $ %s\n' "$*" >&2
  "$@"
}

cel_require_tools() {
  local tool
  for tool in "$@"; do
    command -v "${tool}" >/dev/null 2>&1 || cel_fail "required tool ${tool} is not installed"
  done
}

# cel_setting prints a .settings.yaml value, the pins CI also reads.
cel_setting() {
  local value
  value="$(yq -r "$1" "${CEL_ROOT}/.settings.yaml")"
  if [ -z "${value}" ] || [ "${value}" = "null" ]; then
    cel_fail "$1 is not set in .settings.yaml"
  fi
  printf '%s\n' "${value}"
}

cel_ca_file() {
  printf '%s/rootCA.pem\n' "$(mkcert -CAROOT)"
}

# --- setup -------------------------------------------------------------------

# cel_aws_env points the AWS SDKs at the emulator with dummy credentials. It
# clears any ambient session, so real credentials never reach it.
cel_aws_env() {
  unset AWS_SESSION_TOKEN AWS_SECURITY_TOKEN AWS_PROFILE
  export AWS_ACCESS_KEY_ID=test
  export AWS_SECRET_ACCESS_KEY=test
  export AWS_DEFAULT_REGION="${AWS_DEFAULT_REGION:-us-east-1}"
}

# cel_setup_tls installs the mkcert CA, which may prompt for sudo the first
# time, and issues the localhost certificate MiniStack and the registry serve.
cel_setup_tls() {
  cel_log "issuing a localhost certificate with mkcert into ${CEL_CERT_DIR}"
  mkcert -install
  mkdir -p "${CEL_CERT_DIR}"
  mkcert -cert-file "${CEL_CERT_DIR}/cert.pem" -key-file "${CEL_CERT_DIR}/key.pem" localhost 127.0.0.1 ::1
  # Readable by the containers' users; a throwaway localhost key.
  chmod 644 "${CEL_CERT_DIR}/cert.pem" "${CEL_CERT_DIR}/key.pem"
  # Go reads SSL_CERT_FILE in addition to the system certificate directories;
  # the aws CLI reads only AWS_CA_BUNDLE.
  SSL_CERT_FILE="$(cel_ca_file)"
  AWS_CA_BUNDLE="${SSL_CERT_FILE}"
  export SSL_CERT_FILE AWS_CA_BUNDLE
}

cel_start_ministack() {
  local image retries=45
  image="${MINISTACK_IMAGE:-$(cel_setting .testing_tools.ministack_image)}"
  cel_log "starting MiniStack (${image}) at ${MINISTACK_ENDPOINT}"
  docker rm -f "${CEL_MINISTACK_CONTAINER}" >/dev/null 2>&1 || true
  docker run -d --name "${CEL_MINISTACK_CONTAINER}" \
    -p "127.0.0.1:${MINISTACK_PORT}:4566" \
    -e USE_SSL=1 \
    -e MINISTACK_SSL_CERT=/certs/cert.pem \
    -e MINISTACK_SSL_KEY=/certs/key.pem \
    -v "${CEL_CERT_DIR}:/certs:ro" \
    "${image}" >/dev/null
  until [ "${retries}" -eq 0 ]; do
    if [ "$(docker inspect -f '{{.State.Running}}' "${CEL_MINISTACK_CONTAINER}" 2>/dev/null)" != "true" ]; then
      docker logs "${CEL_MINISTACK_CONTAINER}" 2>&1 | tail -15 >&2
      cel_fail "MiniStack exited"
    fi
    if AWS_MAX_ATTEMPTS=1 aws kms list-keys --endpoint-url "${MINISTACK_ENDPOINT}" \
        --cli-connect-timeout 3 --cli-read-timeout 5 --output text >/dev/null 2>&1; then
      cel_log "MiniStack KMS is ready"
      return 0
    fi
    retries=$((retries - 1))
    sleep 2
  done
  cel_fail "MiniStack did not become ready (docker logs ${CEL_MINISTACK_CONTAINER})"
}

cel_provision_kms_key() {
  local host
  KMS_KEY_ARN="$(aws kms create-key --endpoint-url "${MINISTACK_ENDPOINT}" \
    --key-spec ECC_NIST_P256 --key-usage SIGN_VERIFY \
    --description "aicr-catalog-evidence-e2e" \
    --query 'KeyMetadata.Arn' --output text)"
  # The sigstore awskms client reads the authority as the endpoint.
  host="${MINISTACK_ENDPOINT#https://}"
  host="${host%/}"
  KMS_URI="awskms://${host}/${KMS_KEY_ARN}"
  KMS_PEM_FILE="${CEL_WORK}/setup/signing-key.pem"
  mkdir -p "${CEL_WORK}/setup"
  aws kms get-public-key --endpoint-url "${MINISTACK_ENDPOINT}" --key-id "${KMS_KEY_ARN}" \
    --query 'PublicKey' --output text | base64 -d |
    openssl pkey -pubin -inform DER -outform PEM -out "${KMS_PEM_FILE}"
  export KMS_KEY_ARN KMS_URI KMS_PEM_FILE
  cel_log "KMS key ${KMS_URI}, public key ${KMS_PEM_FILE}"
}

# cel_start_registry serves the pinned registry image over TLS with the
# certificate in CEL_CERT_DIR, on an ephemeral 127.0.0.1 port.
cel_start_registry() {
  local image port i=0
  image="${CEL_REGISTRY_IMAGE:-$(cel_setting .testing_tools.registry_image)}"
  [ -s "${CEL_CERT_DIR}/cert.pem" ] || cel_fail "no certificate in ${CEL_CERT_DIR}: run cel_setup_tls first"
  cel_log "starting the TLS registry (${image})"
  docker rm -f "${CEL_REGISTRY_CONTAINER}" >/dev/null 2>&1 || true
  docker run -d --name "${CEL_REGISTRY_CONTAINER}" -p 127.0.0.1::5000 \
    -e REGISTRY_HTTP_TLS_CERTIFICATE=/certs/cert.pem \
    -e REGISTRY_HTTP_TLS_KEY=/certs/key.pem \
    -v "${CEL_CERT_DIR}:/certs:ro" \
    "${image}" >/dev/null
  port="$(docker port "${CEL_REGISTRY_CONTAINER}" 5000/tcp | head -n1 | sed 's/.*://')"
  [ -n "${port}" ] || cel_fail "could not resolve the registry port"
  CEL_REGISTRY="127.0.0.1:${port}"
  until curl -fsS --cacert "$(cel_ca_file)" "https://${CEL_REGISTRY}/v2/" >/dev/null 2>&1; do
    i=$((i + 1))
    if [ "${i}" -ge 60 ]; then
      docker logs "${CEL_REGISTRY_CONTAINER}" 2>&1 | tail -15 >&2
      cel_fail "the registry did not serve TLS on ${CEL_REGISTRY}"
    fi
    sleep 1
  done
  export CEL_REGISTRY
  cel_log "registry ready at https://${CEL_REGISTRY}"
}

cel_build_aicr() {
  if [ -n "${AICR_BIN:-}" ]; then
    [ -x "${AICR_BIN}" ] || cel_fail "AICR_BIN=${AICR_BIN} is not executable"
    cel_log "using ${AICR_BIN}"
    return 0
  fi
  AICR_BIN="${CEL_WORK}/setup/aicr"
  mkdir -p "${CEL_WORK}/setup"
  (cd "${CEL_ROOT}" && cel_run go build -o "${AICR_BIN}" ./cmd/aicr)
  export AICR_BIN
}

# cel_teardown removes what setup started. It removes only the two cert files
# it issued, and their directory only when that leaves it empty.
cel_teardown() {
  docker rm -f "${CEL_MINISTACK_CONTAINER}" "${CEL_REGISTRY_CONTAINER}" >/dev/null 2>&1 || true
  rm -f "${CEL_CERT_DIR}/cert.pem" "${CEL_CERT_DIR}/key.pem"
  rmdir "${CEL_CERT_DIR}" 2>/dev/null || true
}

# --- flow --------------------------------------------------------------------

cel_flow_reset() {
  : "${AICR_BIN:?set AICR_BIN or run cel_build_aicr}"
  rm -rf "${CEL_FLOW}"
  mkdir -p "${CEL_FLOW}/partner" "${CEL_FLOW}/consumer"
}

# cel_publish_catalog packages the partner catalog, pushes it and signs its
# manifest digest with the KMS key, without a transparency-log entry. It writes
# the digest-pinned reference to partner/catalog.ref.
cel_publish_catalog() {
  local out="${CEL_FLOW}/partner/publish.json" ref
  : "${CEL_REGISTRY:?run cel_start_registry first}" "${KMS_URI:?run cel_provision_kms_key first}"
  (cd "${CEL_ROOT}" && cel_run go run ./tools/catalog-release publish \
    -dir "${CEL_CATALOG_SRC}" \
    -repository "${CEL_REGISTRY}/${CEL_CATALOG_REPO}" \
    -tag v1.0.0 -version v1.0.0 -aicr-versions '>=0.0.0' \
    -sign -signing-key "${KMS_URI}" -tlog=false \
    -out "${out}")
  [ "$(jq -r .signed "${out}")" = true ] || cel_fail "the catalog was published unsigned"
  ref="$(jq -r .reference "${out}")"
  case "${ref}" in
    "${CEL_REGISTRY}/${CEL_CATALOG_REPO}@sha256:"*) ;;
    *) cel_fail "publish.json reference ${ref} is not pinned by digest" ;;
  esac
  printf '%s\n' "${ref}" >"${CEL_FLOW}/partner/catalog.ref"
  cel_write_partner_policy "${CEL_FLOW}/partner/policy.yaml"
  cel_log "published ${ref}"
}

# cel_write_policy writes a consumer trust policy to $1. Its oci rule admits
# catalog partner-x from the partner's repository when the KMS key signed it.
# With $2, a content digest, it adds a dir rule pinning that digest; with $3
# set to "evidence", that rule also names the KMS key as who may sign the
# catalog's evidence. Both rules accept a signature without a transparency-log
# entry. The public key is copied beside the policy.
cel_write_policy() {
  local path=$1 digest=${2:-} evidence=${3:-}
  cp "${KMS_PEM_FILE:?run cel_provision_kms_key first}" "$(dirname "${path}")/partner-x.pub"
  cat >"${path}" <<EOF
kind: EvidenceTrustPolicy
apiVersion: aicr.run/v1beta1
metadata:
  name: consumer
spec:
  catalogs:
    - match:
        name: ${CEL_CATALOG_NAME}
        source: oci
        repository: ${CEL_REGISTRY:?run cel_start_registry first}/${CEL_CATALOG_REPO%/*}/
      catalog:
        signers:
          - class: partner
            key: {publicKey: partner-x.pub}
        transparencyLog: ignore
EOF
  [ -n "${digest}" ] || return 0
  cat >>"${path}" <<EOF
    - match:
        name: ${CEL_CATALOG_NAME}
        source: dir
        digest: ${digest}
EOF
  [ "${evidence}" = evidence ] || return 0
  cat >>"${path}" <<EOF
      evidence:
        signers:
          - class: partner
            key: {publicKey: partner-x.pub}
        transparencyLog: ignore
EOF
}

# cel_write_partner_policy writes the partner's own trust policy to $1: the oci
# rule of cel_write_policy for its own repository, with an evidence block naming
# the signer and transparency-log setting of its catalog block.
cel_write_partner_policy() {
  cel_write_policy "$1"
  yq -i '.metadata.name = "partner" | .spec.catalogs[0].evidence = .spec.catalogs[0].catalog' "$1"
}

# cel_verify_catalog_ref verifies the published catalog by digest under the
# policy's oci rule and records its content digest in consumer/catalog.digest.
cel_verify_catalog_ref() {
  local c="${CEL_FLOW}/consumer" ref out digest
  ref="$(cat "${CEL_FLOW}/partner/catalog.ref")"
  cel_write_policy "${c}/policy.yaml"
  out="$(cel_run "${AICR_BIN}" recipe verify-catalog --ref "${ref}" --policy "${c}/policy.yaml" \
    --report "${c}/catalog-report.json")"
  printf '%s\n' "${out}" >&2
  grep -q '^catalog verified' <<<"${out}" || cel_fail "verify-catalog --ref did not verify the catalog"
  jq -e --arg name "${CEL_CATALOG_NAME}" \
    '.admitted == true and .catalogName == $name and .class == "partner" and (.rekorLogIndex == null)' \
    "${c}/catalog-report.json" >/dev/null || cel_fail "unexpected verification record: $(cat "${c}/catalog-report.json")"
  digest="$(jq -r .contentDigest "${c}/catalog-report.json")"
  case "${digest}" in sha256:*) ;; *) cel_fail "the record has no content digest" ;; esac
  printf '%s\n' "${digest}" >"${c}/catalog.digest"
}

# cel_pull_catalog pulls the verified digest into consumer/catalog, pins its
# content digest in a dir rule (policy.yaml with an evidence block,
# policy-no-evidence.yaml without) and verifies the directory against it.
cel_pull_catalog() {
  local c="${CEL_FLOW}/consumer" ref digest out
  ref="$(cat "${CEL_FLOW}/partner/catalog.ref")"
  digest="$(cat "${c}/catalog.digest")"
  cel_run oras pull "${ref}" -o "${c}/catalog" >&2
  cel_write_policy "${c}/policy.yaml" "${digest}" evidence
  cel_write_policy "${c}/policy-no-evidence.yaml" "${digest}"
  out="$(cel_run "${AICR_BIN}" recipe verify-catalog --dir "${c}/catalog" --policy "${c}/policy.yaml")"
  printf '%s\n' "${out}" >&2
  grep -Eq "^  content digest: +${digest}\$" <<<"${out}" ||
    cel_fail "the pulled directory's content digest is not ${digest}"
}

# cel_resolve_recipe resolves the partner recipe from the pulled catalog into
# consumer/recipe.yaml.
cel_resolve_recipe() {
  local c="${CEL_FLOW}/consumer"
  cel_run "${AICR_BIN}" recipe --data "${c}/catalog" "${CEL_CRITERIA[@]}" -o "${c}/recipe.yaml"
  [ "$(yq -r '.metadata.catalog.mode' "${c}/recipe.yaml")" = layered ] ||
    cel_fail "recipe.yaml was not resolved from the layered partner catalog"
  [ "$(yq -r '.validation | keys | sort | join(",")' "${c}/recipe.yaml")" = "conformance,deployment" ] ||
    cel_fail "recipe.yaml does not declare exactly the deployment and conformance phases"
}

# cel_gen_bundles writes partner/bundles/<name>/summary-bundle for good,
# withheld, observed and missing-phase (testdata/gen.go).
cel_gen_bundles() {
  (cd "${CEL_ROOT}" && cel_run go run ./tests/chainsaw/signing/catalog-evidence-kms-ministack/testdata/gen.go \
    -recipe "${CEL_FLOW}/consumer/recipe.yaml" -out "${CEL_FLOW}/partner/bundles")
}

# cel_publish_evidence signs bundle $1 with the KMS key, without a
# transparency-log entry, pushes it and writes its pinned reference to
# partner/$1.ref.
cel_publish_evidence() {
  local name=$1 dir="${CEL_FLOW}/partner/bundles/$1" oci digest
  cel_run "${AICR_BIN}" evidence publish "${dir}" \
    --push "${CEL_REGISTRY}/${CEL_EVIDENCE_REPO}:${name}" \
    --signing-key "${KMS_URI}" --tlog-upload=false
  [ "$(yq -r '.attestations[0].signer.issuer' "${dir}/pointer.yaml")" = key ] ||
    cel_fail "bundle ${name} is not key-signed"
  oci="$(yq -r '.attestations[0].bundle.oci' "${dir}/pointer.yaml")"
  digest="$(yq -r '.attestations[0].bundle.digest' "${dir}/pointer.yaml")"
  case "${digest}" in sha256:*) ;; *) cel_fail "bundle ${name} was not pushed" ;; esac
  printf '%s@%s\n' "${oci#oci://}" "${digest}" >"${CEL_FLOW}/partner/${name}.ref"
}

cel_bundle_ref() {
  cat "${CEL_FLOW}/partner/$1.ref"
}

# cel_index_add verifies bundle $2 under the partner's policy and adds it to
# the evidence index $1.
cel_index_add() {
  cel_run "${AICR_BIN}" evidence index add --index "$1" --bundle "$(cel_bundle_ref "$2")" \
    --catalog "${CEL_CATALOG_NAME}" --policy "${CEL_FLOW}/partner/policy.yaml"
}

# cel_index_with_bundle copies the one-entry index $1 to $3 with its bundle
# replaced by bundle $2, for evidence index add refuses to list.
cel_index_with_bundle() {
  local ref
  ref="$(cel_bundle_ref "$2")"
  [ "$(yq -r '.spec.entries | length' "$1")" = 1 ] || cel_fail "$1 must hold exactly one entry"
  OCI="${ref%@*}" DIGEST="${ref##*@}" \
    yq '.spec.entries[0].bundle.oci = strenv(OCI) | .spec.entries[0].bundle.digest = strenv(DIGEST)' "$1" >"$3"
}

# cel_gate resolves from the pulled catalog with the evidence gate on:
# cel_gate <index> <policy> <output> [criteria flags], the partner criteria by
# default.
cel_gate() {
  local index=$1 policy=$2 out=$3
  shift 3
  [ "$#" -gt 0 ] || set -- "${CEL_CRITERIA[@]}"
  cel_run "${AICR_BIN}" recipe --data "${CEL_FLOW}/consumer/catalog" "$@" \
    --require-catalog-evidence --evidence-index "${index}" --policy "${policy}" -o "${out}"
}

# cel_expect_refusal <exit-code> <message> <command...> runs the command and
# requires that it exit with the code and say the message on stderr.
cel_expect_refusal() {
  local want_rc=$1 want=$2 rc=0 errf
  shift 2
  errf="$(mktemp)"
  "$@" >/dev/null 2>"${errf}" || rc=$?
  if [ "${rc}" -ne "${want_rc}" ] || ! grep -qF -- "${want}" "${errf}"; then
    cat "${errf}" >&2
    rm -f "${errf}"
    cel_fail "want exit ${want_rc} with \"${want}\", got exit ${rc}"
  fi
  grep -F -- "${want}" "${errf}" | tail -n1 >&2
  rm -f "${errf}"
  cel_log "refused as expected (exit ${rc})"
}

# cel_expect_gate_refusal <index> <policy> <message> [criteria flags] requires
# the gate to refuse with UNAUTHORIZED (exit 4) and the message, and to write no
# recipe.
cel_expect_gate_refusal() {
  local index=$1 policy=$2 want=$3 out
  shift 3
  out="${CEL_FLOW}/consumer/refused-recipe.yaml"
  rm -f "${out}"
  cel_expect_refusal 4 "${want}" cel_gate "${index}" "${policy}" "${out}" "$@"
  [ ! -e "${out}" ] || cel_fail "the gate refused but wrote ${out}"
}

# cel_expect_admission <index> <policy> <bundle> [criteria flags] requires the
# gate to admit the recipe by the bundle cel_publish_evidence pushed as
# <bundle>, signed by a partner-class key, and to write the recipe.
cel_expect_admission() {
  local index=$1 policy=$2 bundle=$3 out log line
  shift 3
  out="${CEL_FLOW}/consumer/gated-recipe.yaml"
  log="${CEL_FLOW}/consumer/gate.log"
  rm -f "${out}"
  if ! cel_gate "${index}" "${policy}" "${out}" "$@" 2>"${log}"; then
    cat "${log}" >&2
    cel_fail "the gate refused the recipe"
  fi
  line="$(grep '^catalog evidence: ' "${log}" || true)"
  printf '%s\n' "${line}" >&2
  if ! grep -qF "admitted by $(cel_bundle_ref "${bundle}") (signer sha256:" <<<"${line}" ||
    ! grep -qF ", partner)" <<<"${line}"; then
    cat "${log}" >&2
    cel_fail "the gate did not report admission by bundle ${bundle} under a partner signer"
  fi
  [ -s "${out}" ] || cel_fail "the gate admitted the recipe but wrote no ${out}"
}
