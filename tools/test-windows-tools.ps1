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

[CmdletBinding()]
param()

$ErrorActionPreference = "Stop"
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$testPath = Join-Path $repoRoot "tools\tests\windows"
$module = Get-Module -ListAvailable Pester |
    Sort-Object Version -Descending |
    Select-Object -First 1

if ($null -eq $module) {
    throw "Pester is required. Install Pester 5 or later, or use a host with Pester 3.4.0+ available."
}

Import-Module $module -ErrorAction Stop

if ($module.Version.Major -ge 5) {
    $result = Invoke-Pester -Path $testPath -PassThru
    if ($null -ne $result.FailedCount -and $result.FailedCount -gt 0) {
        exit 1
    }
} else {
    Invoke-Pester -Path $testPath -EnableExit
}
