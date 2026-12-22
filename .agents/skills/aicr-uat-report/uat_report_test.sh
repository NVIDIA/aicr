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

# Unit harness for uat_report.py's handling of the nightly batch's retry of a
# failed main cell (#4552). Run directly: bash .agents/skills/aicr-uat-report/uat_report_test.sh
# Wired into CI via `make test` (test-shell target). Hermetic: imports the
# script's pure helpers; no gh call.
set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/uat_report.py"

python3 -I - "${SCRIPT}" <<'PY'
import importlib.util
import sys

spec = importlib.util.spec_from_file_location("uat_report", sys.argv[1])
m = importlib.util.module_from_spec(spec)
spec.loader.exec_module(m)

failed = 0


def check(label, want, got):
    global failed
    if want == got:
        print(f"  ok   {label}")
    else:
        print(f"  FAIL {label}: expected {want!r}, got {got!r}")
        failed = 1


retry = "UAT aws-h100 training @ main #900-1-aws-h100-retry-1"
first = "UAT aws-h100 training @ main #900-1-aws-h100-1"
print("is_retry:")
check("retry key", True, m.is_retry(retry, "aws-h100"))
check("first-run key", False, m.is_retry(first, "aws-h100"))
check("reservation ending in -retry, first run", False,
      m.is_retry("UAT aws-retry training @ main #900-1-aws-retry-1", "aws-retry"))
check("reservation ending in -retry, its retry", True,
      m.is_retry("UAT aws-retry training @ main #900-1-aws-retry-retry-1", "aws-retry"))

print("first_run_title:")
check("maps a retry to the run it retries", first, m.first_run_title(retry, "aws-h100"))
check("reservation ending in -retry", "UAT aws-retry training @ main #900-1-aws-retry-1",
      m.first_run_title("UAT aws-retry training @ main #900-1-aws-retry-retry-1", "aws-retry"))

print("retry_verdict:")
check("same commit is a flake", "flake", m.retry_verdict("a5da27f21", "a5da27f21"))
# The 2026-12-18 GKE shape: the first run built a5da27f21, the rerun c2b24cecc.
check("different commit is not a flake", "different or unknown commit, not shown to be a flake",
      m.retry_verdict("c2b24cecc", "a5da27f21"))
check("first run not in the window is not a flake", "different or unknown commit, not shown to be a flake",
      m.retry_verdict("a5da27f21", ""))

print("PASS: uat_report retry handling" if not failed else "FAIL: uat_report retry handling")
sys.exit(failed)
PY
