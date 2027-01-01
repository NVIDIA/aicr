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

# Hermetic tests for tools/vuln-scan-summary, the weekly image scan's Slack
# message body and job summary. Run directly: bash tools/vuln-scan-summary_test.sh
# Wired into CI via `make test` (test-shell target).
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
SUMMARY="${SCRIPT_DIR}/vuln-scan-summary"

WORK_DIR="$(mktemp -d)" || exit 1
trap 'rm -rf "${WORK_DIR}"' EXIT

fails=0
fail() {
  echo "FAIL: $*" >&2
  fails=$((fails + 1))
}

# result writes one per-image file in the scan job's format.
result() {
  local dir="$1" name="$2" critical="$3" high="$4" vex="$5" ids="${6:-}"
  mkdir -p "${dir}"
  {
    echo "${name}: ${critical} critical, ${high} high, 2 medium, 0 low, 1 negligible (${vex} VEX-suppressed)"
    [[ -n "${ids}" ]] && echo "  HIGH+: ${ids}"
  } > "${dir}/${name}.txt"
}

expect() {
  local name="$1" want="$2" got="$3"
  if [[ "${got}" != "${want}" ]]; then
    fail "${name}"$'\n'"--- want"$'\n'"${want}"$'\n'"--- got"$'\n'"${got}"
  fi
}

# The Slack body counts each kind across all images and names no image or
# advisory, however many findings there are.
dir="${WORK_DIR}/slack"
result "${dir}" nginx 2 5 3 "libssl3 CVE-1 (CVE-1), openssl CVE-1 (CVE-1), nginx BIT-2 (CVE-2,CVE-22)"
result "${dir}" pmm-client 1 4 0 "curl CVE-3"
result "${dir}" aicr 0 0 7
result "${dir}" aicrd 0 0 0
expect "slack counts" "• Critical: 3
• High: 9
• Images: 2 with findings, 2 clean
• VEX-suppressed: 10" "$("${SUMMARY}" "${dir}" </dev/null)"

# Scans that did not complete and unreadable result lines are counted, never
# taken for clean images.
echo "garbled" > "${dir}/broken.txt"
expect "slack incomplete" "• Critical: 3
• High: 9
• Images: 2 with findings, 2 clean
• VEX-suppressed: 10
• Incomplete: 2" "$(printf 'busybox: scan did not complete (failure)\n\n' | "${SUMMARY}" "${dir}")"

# The job summary tables every image, most critical first, then most high,
# then by name, with a total row; then the scans that did not complete; then
# each image's advisories, deduplicated across packages, with aliases that
# differ from the primary ID.
dir="${WORK_DIR}/markdown"
result "${dir}" b-image 1 9 0 "pkg GHSA-b"
result "${dir}" z-image 3 1 0 "pkg GHSA-z"
result "${dir}" few-high 0 1 0 "pkg GHSA-f"
result "${dir}" a-image 1 9 4 "libssl3 CVE-1 (CVE-1), openssl CVE-1 (CVE-1), nginx BIT-2 (CVE-2,CVE-22), nginx BIT-2 (CVE-2,CVE-22), dpkg CVE-5"
result "${dir}" clean 0 0 0
echo "garbled" > "${dir}/broken.txt"
want="| Image | Critical | High | Medium | Low | Negligible | VEX-suppressed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| z-image | 3 | 1 | 2 | 0 | 1 | 0 |
| a-image | 1 | 9 | 2 | 0 | 1 | 4 |
| b-image | 1 | 9 | 2 | 0 | 1 | 0 |
| few-high | 0 | 1 | 2 | 0 | 1 | 0 |
| clean | 0 | 0 | 2 | 0 | 1 | 0 |
| **Total** | **5** | **20** | **10** | **0** | **5** | **4** |

### Incomplete scans

- garbled: unreadable result line
- busybox: scan did not complete (failure)

### Critical and high findings

<details>
<summary>z-image: 3 critical, 1 high</summary>

| Advisory | Aliases | Packages |
| --- | --- | --- |
| GHSA-z |  | pkg |

</details>

<details>
<summary>a-image: 1 critical, 9 high (4 VEX-suppressed)</summary>

| Advisory | Aliases | Packages |
| --- | --- | --- |
| CVE-1 |  | libssl3, openssl |
| BIT-2 | CVE-2, CVE-22 | nginx |
| CVE-5 |  | dpkg |

</details>

<details>
<summary>b-image: 1 critical, 9 high</summary>

| Advisory | Aliases | Packages |
| --- | --- | --- |
| GHSA-b |  | pkg |

</details>

<details>
<summary>few-high: 0 critical, 1 high</summary>

| Advisory | Aliases | Packages |
| --- | --- | --- |
| GHSA-f |  | pkg |

</details>"
expect "markdown" "${want}" \
  "$(printf 'busybox: scan did not complete (failure)\n' | "${SUMMARY}" --markdown "${dir}")"

# Only clean images: the table, with no findings section.
dir="${WORK_DIR}/clean"
result "${dir}" aicr 0 0 0
expect "markdown all clean" "| Image | Critical | High | Medium | Low | Negligible | VEX-suppressed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| aicr | 0 | 0 | 2 | 0 | 1 | 0 |
| **Total** | **0** | **0** | **2** | **0** | **1** | **0** |" \
  "$("${SUMMARY}" --markdown "${dir}" </dev/null)"

# No result at all: only the reason, with no empty table.
mkdir -p "${WORK_DIR}/empty"
expect "markdown nothing scanned" "### Incomplete scans

- no image was scanned" \
  "$(echo "no image was scanned" | "${SUMMARY}" --markdown "${WORK_DIR}/empty")"
expect "slack nothing scanned" "• Critical: 0
• High: 0
• Images: 0 with findings, 0 clean
• VEX-suppressed: 0
• Incomplete: 1" \
  "$(echo "no image was scanned" | "${SUMMARY}" "${WORK_DIR}/empty")"

# The auth-gated line, which no leg writes today, is listed as not scanned,
# neither clean nor incomplete; any other "not scanned" wording is an unreadable
# line.
dir="${WORK_DIR}/gated"
result "${dir}" aicr 0 0 0
echo "daemon: not scanned (auth-gated)" > "${dir}/daemon.txt"
echo "other: not scanned (no reason)" > "${dir}/other.txt"
expect "slack not scanned" "• Critical: 0
• High: 0
• Images: 0 with findings, 1 clean
• VEX-suppressed: 0
• Incomplete: 1
• Not scanned: 1" "$("${SUMMARY}" "${dir}" </dev/null)"
expect "markdown not scanned" "| Image | Critical | High | Medium | Low | Negligible | VEX-suppressed |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| aicr | 0 | 0 | 2 | 0 | 1 | 0 |
| **Total** | **0** | **0** | **2** | **0** | **1** | **0** |

### Incomplete scans

- other: unreadable result line

### Not scanned

- daemon: auth-gated registry" "$("${SUMMARY}" --markdown "${dir}" </dev/null)"

# A missing directory or an unknown flag is a usage error.
for args in "" "--markdown" "--bogus ${WORK_DIR}/empty" "${WORK_DIR}/empty extra"; do
  # shellcheck disable=SC2086 # word splitting builds the argument list
  if "${SUMMARY}" ${args} </dev/null >/dev/null 2>&1; then
    fail "arguments '${args}' were accepted"
  fi
done

if [[ ${fails} -gt 0 ]]; then
  echo "${fails} vuln-scan-summary test(s) failed" >&2
  exit 1
fi
echo "vuln-scan-summary: all tests passed"
