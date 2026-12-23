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

# Hermetic tests for tools/recipe-image-scan (#1473).
# Run directly: bash tools/recipe-image-scan_test.sh
# Wired into CI via `make test` (test-shell target).
#
# The inventories are ImageAssessment documents trimmed to the fields the
# tool reads. grype is a stub on PATH, so no image is pulled.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TOOL="${SCRIPT_DIR}/recipe-image-scan"

if ! command -v jq >/dev/null 2>&1; then
    echo "SKIP: jq is not installed" >&2
    exit 0
fi

WORK_DIR="$(mktemp -d)" || exit 1
trap 'rm -rf "${WORK_DIR}"' EXIT

fails=0
fail() {
    echo "FAIL: $*" >&2
    fails=$((fails + 1))
}

D1="sha256:1111111111111111111111111111111111111111111111111111111111111111"
D2="sha256:2222222222222222222222222222222222222222222222222222222222222222"
D4="sha256:4444444444444444444444444444444444444444444444444444444444444444"
M1="sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
M2="sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
M3="sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
M4="sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

mkdir -p "${WORK_DIR}/inventory"
cat >"${WORK_DIR}/inventory/recipe-a.json" <<EOF
{"kind": "ImageAssessment", "images": [
  {"reference": "nvcr.io/nvidia/gpu-operator:v1", "digest": "${D1}",
   "requiredPlatforms": ["linux/amd64", "linux/arm64"],
   "platforms": [{"platform": "linux/amd64", "digest": "${M1}"},
                 {"platform": "linux/arm64/v8", "digest": "${M2}"},
                 {"platform": "linux/ppc64le", "digest": "${M3}"}]},
  {"reference": "docker.io/alpine/kubectl:1.36.2@${D2}", "digest": "${D2}",
   "requiredPlatforms": ["linux/amd64"]},
  {"reference": "602401143452.dkr.ecr.us-west-2.amazonaws.com/eks/plugin:v1",
   "requiredPlatforms": ["linux/arm64"]},
  {"reference": "localhost:5000/team/app:v2", "digest": "${D4}",
   "requiredPlatforms": ["linux/amd64"], "platforms": [{"platform": "linux/amd64", "digest": "${M4}"}]}
]}
EOF
cat >"${WORK_DIR}/inventory/recipe-b.json" <<EOF
{"kind": "ImageAssessment", "images": [
  {"reference": "nvcr.io/nvidia/gpu-operator:v1", "digest": "${D1}",
   "requiredPlatforms": ["linux/amd64"],
   "platforms": [{"platform": "linux/amd64", "digest": "${M1}"},
                 {"platform": "linux/arm64/v8", "digest": "${M2}"}]}
]}
EOF

# plan: one line per distinct manifest, the platforms a recipe needs only.
plan="${WORK_DIR}/plan.jsonl"
if ! bash "${TOOL}" plan "${WORK_DIR}/inventory" "${plan}"; then
    fail "plan-runs"
fi
[[ "$(wc -l <"${plan}")" -eq 4 ]] || fail "plan-has-one-line-per-manifest: $(cat "${plan}")"
[[ "$(jq -r --arg m "${M1}" 'select(.manifest == $m) | .recipes | join(",")' "${plan}")" == "recipe-a,recipe-b" ]] ||
    fail "plan-merges-recipes-sharing-a-manifest"
[[ "$(jq -r --arg m "${M2}" 'select(.manifest == $m) | .platform' "${plan}")" == "linux/arm64/v8" ]] ||
    fail "plan-scans-the-published-variant"
jq -e --arg m "${M3}" 'select(.manifest == $m)' "${plan}" >/dev/null && fail "plan-skips-unneeded-platforms"
grep -q 'eks/plugin' "${plan}" && fail "plan-skips-images-without-a-digest"
[[ "$(jq -r --arg d "${D2}" 'select(.digest == $d) | "\(.repository) \(.platform) \(.manifest)"' "${plan}")" == \
    "docker.io/alpine/kubectl linux/amd64 " ]] || fail "plan-uses-the-required-platform-when-none-is-listed"
[[ "$(jq -r --arg d "${D4}" 'select(.digest == $d) | .repository' "${plan}")" == "localhost:5000/team/app" ]] ||
    fail "plan-keeps-a-registry-port"
[[ "$(jq -r '.file' "${plan}" | sort -u | wc -l)" -eq 4 ]] || fail "plan-names-each-result-file-once"

# scan: shards partition the plan; a failed scan is recorded and the rest run.
mkdir -p "${WORK_DIR}/bin"
cat >"${WORK_DIR}/bin/grype" <<'EOF'
#!/usr/bin/env bash
echo "$*" >>"${GRYPE_LOG}"
out=""
while [[ $# -gt 0 ]]; do
    [[ "$1" == "--file" ]] && out="$2"
    shift
done
[[ "${out}" == *kubectl* ]] && exit 3
echo '{}' >"${out}"
EOF
chmod +x "${WORK_DIR}/bin/grype"
export GRYPE_LOG="${WORK_DIR}/grype.log"
for shard in 0 1; do
    if ! PATH="${WORK_DIR}/bin:${PATH}" bash "${TOOL}" scan "${plan}" "${shard}" 2 "${WORK_DIR}/scans-${shard}"; then
        fail "scan-shard-${shard}-runs"
    fi
done
[[ "$(wc -l <"${GRYPE_LOG}")" -eq 4 ]] || fail "scan-shards-cover-the-plan-once: $(cat "${GRYPE_LOG}")"
grep -q -- "registry:nvcr.io/nvidia/gpu-operator@${D1} --platform linux/arm64/v8" "${GRYPE_LOG}" ||
    fail "scan-pins-the-index-digest-and-platform"
cat "${WORK_DIR}"/scans-*/failures.txt 2>/dev/null | grep -q 'docker.io/alpine/kubectl' || fail "scan-records-a-failure"
[[ "$(find "${WORK_DIR}" -path '*/scans-*' -name '*.json' | wc -l)" -eq 3 ]] || fail "scan-keeps-going-after-a-failure"
grep -q -- '--vex' "${GRYPE_LOG}" && fail "scan-passes-no-vex-unless-asked"

# scan with SCAN_VEX: every grype call gets the document; a missing one stops
# the shard before anything is scanned.
echo '{}' >"${WORK_DIR}/vex.json"
export GRYPE_LOG="${WORK_DIR}/grype-vex.log"
if ! SCAN_VEX="${WORK_DIR}/vex.json" PATH="${WORK_DIR}/bin:${PATH}" \
    bash "${TOOL}" scan "${plan}" 0 2 "${WORK_DIR}/scans-vex" >/dev/null; then
    fail "scan-with-vex-runs"
fi
[[ -s "${GRYPE_LOG}" ]] || fail "scan-with-vex-scans"
grep -v -q -- "--vex ${WORK_DIR}/vex.json" "${GRYPE_LOG}" && fail "scan-passes-the-vex-document: $(cat "${GRYPE_LOG}")"
export GRYPE_LOG="${WORK_DIR}/grype-novex.log"
if SCAN_VEX="${WORK_DIR}/missing-vex.json" PATH="${WORK_DIR}/bin:${PATH}" \
    bash "${TOOL}" scan "${plan}" 0 2 "${WORK_DIR}/scans-novex" >/dev/null 2>&1; then
    fail "scan-fails-on-a-missing-vex-document"
fi
[[ -e "${GRYPE_LOG}" ]] && fail "scan-scans-nothing-without-its-vex-document"

# select: a recipe gets the results of its own manifests only.
mkdir -p "${WORK_DIR}/all"
cp "${WORK_DIR}"/scans-*/*.json "${WORK_DIR}/all/"
bash "${TOOL}" select "${plan}" recipe-b "${WORK_DIR}/all" "${WORK_DIR}/recipe-b" || fail "select-runs"
[[ "$(ls "${WORK_DIR}/recipe-b" | wc -l)" -eq 1 ]] || fail "select-copies-only-the-recipe's-manifests: $(ls "${WORK_DIR}/recipe-b")"

# select fails, rather than selecting nothing, when the plan cannot be read.
if bash "${TOOL}" select "${WORK_DIR}/missing.jsonl" recipe-b "${WORK_DIR}/all" "${WORK_DIR}/none" 2>/dev/null; then
    fail "select-fails-on-an-unreadable-plan"
fi

# leaves: one line per leaf a query can select, criteria mapped to flags.
cat >"${WORK_DIR}/list.json" <<'EOF'
[{"name":"b-leaf","criteria":{"service":"eks","accelerator":"h100","intent":"training"},"is_leaf":true},
 {"name":"a-leaf","criteria":{"service":"any","accelerator":"gb200"},"is_leaf":true},
 {"name":"mid","criteria":{"service":"eks"},"is_leaf":false},
 {"name":"all-any","criteria":{"intent":"any"},"is_leaf":true},
 {"name":"h100-gke-cos-training-kubeflow","criteria":{"service":"gke","accelerator":"h100","os":"cos","intent":"training","platform":"kubeflow"},"is_leaf":true}]
EOF
leaves="$(bash "${TOOL}" leaves "${WORK_DIR}/list.json")" || fail "leaves-runs"
[[ "$(sed -n 1p <<<"${leaves}")" == "a-leaf|--accelerator gb200" ]] || fail "leaves-drops-any-and-sorts: ${leaves}"
grep -qxF 'b-leaf|--accelerator h100 --intent training --service eks' <<<"${leaves}" || fail "leaves-maps-criteria-to-flags"
grep -q '^mid|' <<<"${leaves}" && fail "leaves-skips-non-leaves"
grep -q '^all-any|' <<<"${leaves}" && fail "leaves-skips-a-leaf-with-only-any"
bash "${TOOL}" leaves "${WORK_DIR}/list.json" 2>&1 >/dev/null | grep -q 'all-any' || fail "leaves-names-a-skipped-leaf"
grep -q '^h100-gke-cos-training-kubeflow|.* --gke-tcpxo-interfaces eth1=gpu-nic-0,.*eth8=gpu-nic-7$' <<<"${leaves}" ||
    fail "leaves-adds-the-tcpxo-placeholder"
echo '[{"name":"x","criteria":{"service":"eks; rm"},"is_leaf":true}]' >"${WORK_DIR}/bad.json"
if out="$(bash "${TOOL}" leaves "${WORK_DIR}/bad.json" 2>/dev/null)"; then
    fail "leaves-rejects-an-unsafe-value"
fi
[[ -z "${out}" ]] || fail "leaves-prints-nothing-when-it-rejects: ${out}"
bash "${TOOL}" leaves "${WORK_DIR}/missing.json" >/dev/null 2>&1 && fail "leaves-fails-on-an-unreadable-list"

# summary: one row per report, findings summed over every matched scan.
mkdir -p "${WORK_DIR}/reports"
# CVE-2 is High in one distro and Medium in another, CVE-3 is suppressed, and
# recipe-b's two scans, one image on two platforms, have no manifestDigest.
cat >"${WORK_DIR}/reports/recipe-a.json" <<EOF
{"coverage": {"images": 4, "nodeProvided": 1, "digests": 3, "unresolved": 1, "missingPlatforms": 0, "uncheckedPlatforms": 2, "unscannedPlatforms": 1, "scans": 2,
  "incompleteComponents": ["aws-efa"]},
 "images": [{"scans": [
   {"manifestDigest": "${M1}", "counts": {"Critical": 1, "High": 2},
    "findings": [{"id": "CVE-1", "severity": "Critical"}, {"id": "CVE-2", "severity": "High"}]},
   {"manifestDigest": "${M2}", "counts": {"High": 1, "Medium": 4},
    "findings": [{"id": "CVE-2", "severity": "Medium"}, {"id": "CVE-3", "severity": "Medium", "suppressed": true}]}]}, {}]}
EOF
cat >"${WORK_DIR}/reports/recipe-b.json" <<'EOF'
{"coverage": {"images": 1, "digests": 1, "unresolved": 0, "missingPlatforms": 0, "unscannedPlatforms": 0, "scans": 1},
 "images": [{"scans": [{"reference": "docker.io/library/r@sha256:r", "platform": "linux/amd64", "counts": {"Medium": 2},
   "findings": [{"id": "CVE-4", "severity": "Medium"}]},
   {"reference": "docker.io/library/r@sha256:r", "platform": "linux/arm64", "counts": {}}]}]}
EOF
summary="$(bash "${TOOL}" summary "${WORK_DIR}/reports" "${WORK_DIR}/scans-0/failures.txt" "${WORK_DIR}/scans-1/failures.txt")"
grep -qF '| recipe-a | 4 | 1 | 3 | 1 | 0 | 2 | 1 | 2 | no | 1 | 3 | 4 |' <<<"${summary}" || fail "summary-row: ${summary}"
grep -q '| Critical | High | Medium |$' <<<"${summary}" || fail "summary-has-a-medium-column: ${summary}"
grep -qxF 'Catalog: 2 recipes, 4 distinct manifests scanned, distinct advisories: 1 Critical, 1 High, 1 Medium.' <<<"${summary}" ||
    fail "summary-catalog-line: ${summary}"
grep -q 'docker.io/alpine/kubectl' <<<"${summary}" || fail "summary-lists-failed-scans"
# Without failure files, summary must not wait on stdin.
if ! timeout 10 bash "${TOOL}" summary "${WORK_DIR}/reports" < <(sleep 30) >/dev/null 2>&1; then
    fail "summary-without-failure-files-does-not-read-stdin"
fi

if [[ "${fails}" -gt 0 ]]; then
    echo "${fails} test(s) failed" >&2
    exit 1
fi
echo "All recipe-image-scan tests passed"
