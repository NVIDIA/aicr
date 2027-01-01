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
param(
    [switch]$SkipCheck
)

$ErrorActionPreference = "Continue"
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
$failures = 0

function Test-Command {
    param([Parameter(Mandatory)][string]$Name)
    return $null -ne (Get-Command $Name -ErrorAction SilentlyContinue)
}

# Reads one "section: / key: value" pin from .settings.yaml, or .go-version for
# go. It does not use yq, which may itself be missing. Returns "" when the pin
# cannot be read.
function Get-ExpectedPin {
    param([Parameter(Mandatory)][string]$Pin)

    if ($Pin -eq "go") {
        $version = "$(Get-Content (Join-Path $repoRoot ".go-version") -TotalCount 1 -ErrorAction SilentlyContinue)".Trim()
        return $(if ($version -match '^\d+\.\d+\.\d+$') { $version } else { "" })
    }

    $section, $key = $Pin.Split(".")
    $current = ""
    foreach ($line in (Get-Content (Join-Path $repoRoot ".settings.yaml") -ErrorAction SilentlyContinue)) {
        if ($line -match '^([a-z_]+):') {
            $current = $Matches[1]
        } elseif ($current -eq $section -and $line -match "^  ${key}: *['`"]?v?(\d[^'`"\s]*)") {
            return $Matches[1]
        }
    }
    return ""
}

function Normalize-Version {
    param([AllowNull()][string]$Value)
    if ([string]::IsNullOrWhiteSpace($Value)) {
        return ""
    }
    $match = [regex]::Match($Value, "(?<![0-9])([0-9]+\.[0-9]+(?:\.[0-9]+)?(?:-[0-9A-Za-z.-]+)?)")
    if ($match.Success) {
        return $match.Groups[1].Value
    }
    return $Value.Trim()
}

# The strategies are those of tools/check-tools: only strict_exact fails the check.
function Compare-Version {
    param(
        [string]$Expected,
        [string]$Installed,
        [ValidateSet("strict_exact", "exact", "major", "major_minor", "presence")]
        [string]$Strategy = "presence"
    )

    if ($Strategy -eq "presence") {
        return "installed"
    }
    if ([string]::IsNullOrWhiteSpace($Expected)) {
        return "failed"
    }

    $parts = @{ major = 1; major_minor = 2; exact = 3; strict_exact = 3 }[$Strategy]
    $expectedVersion = (Normalize-Version $Expected).Split(".", $parts + 1) | Select-Object -First $parts
    $installedVersion = (Normalize-Version $Installed).Split(".", $parts + 1) | Select-Object -First $parts
    if (($expectedVersion -join ".") -eq ($installedVersion -join ".")) {
        return "match"
    }
    return $(if ($Strategy -eq "strict_exact") { "failed" } else { "mismatch" })
}

function Write-ToolStatus {
    param(
        [Parameter(Mandatory)][string]$Tool,
        [string]$Expected = "",
        [string]$Installed = "",
        [Parameter(Mandatory)][string]$Status
    )

    $symbol = switch ($Status) {
        "match" { "PASS"; break }
        "installed" { "PASS"; break }
        "mismatch" { "WARN"; break }
        "stopped" { "WARN"; break }
        "missing" { "MISSING"; break }
        default { "FAIL"; break }
    }
    $expectedDisplay = $(if ([string]::IsNullOrWhiteSpace($Expected)) { "-" } else { $Expected })
    $installedDisplay = $(if ([string]::IsNullOrWhiteSpace($Installed)) { "-" } else { $Installed })
    "{0,-18} {1,-15} {2,-15} {3}" -f $Tool, $expectedDisplay, $installedDisplay, $symbol

    if ($symbol -eq "FAIL") {
        $script:failures++
    }
}

function Get-DockerStatus {
    param([AllowNull()][string]$ServerVersion)

    if ([string]::IsNullOrWhiteSpace($ServerVersion)) {
        return @{ Installed = "not running"; Status = "stopped" }
    }
    return @{ Installed = (Normalize-Version $ServerVersion); Status = "installed" }
}

function Get-InstalledVersion {
    param(
        [Parameter(Mandatory)][string]$Command,
        [Parameter(Mandatory)][string[]]$Arguments
    )

    # The Makefile exports GOTOOLCHAIN, which would make any local Go report the
    # pinned version.
    $goToolchain = $env:GOTOOLCHAIN
    try {
        if ($Command -eq "go") {
            $env:GOTOOLCHAIN = $null
        }
        return Normalize-Version ((& $Command @Arguments 2>$null) -join " ")
    } finally {
        $env:GOTOOLCHAIN = $goToolchain
    }
}

# yq is the one tool whose absence fails, as in tools/check-tools. That script
# also fails without helm, but here cluster tools belong in WSL.
function Get-ToolChecks {
    return @(
        @{ Name = "git"; Args = @("--version"); Strategy = "presence" },
        @{ Name = "go"; Args = @("version"); Strategy = "exact"; Pin = "go" },
        @{ Name = "make"; Args = @("--version"); Strategy = "presence" },
        @{ Name = "yq"; Args = @("--version"); Strategy = "exact"; Pin = "testing_tools.yq"; Absent = "failed" },
        @{ Name = "golangci-lint"; Args = @("version", "--short"); Strategy = "major"; Pin = "linting.golangci_lint" },
        @{ Name = "kind"; Args = @("version"); Strategy = "major_minor"; Pin = "testing_tools.kind" },
        @{ Name = "kubectl"; Args = @("version", "--client"); Strategy = "major"; Pin = "testing_tools.kubectl" },
        @{ Name = "helm"; Args = @("version", "--short"); Strategy = "strict_exact"; Pin = "testing_tools.helm" }
    )
}

if (-not $SkipCheck) {
    Write-Host ""
    Write-Host "AICR Windows Development Prerequisites"
    Write-Host "Repository: $repoRoot"
    Write-Host ""
    Write-Host ("{0,-18} {1,-15} {2,-15} {3}" -f "Tool", "Expected", "Installed", "Status")
    Write-Host ("{0,-18} {1,-15} {2,-15} {3}" -f "----", "--------", "---------", "------")

    foreach ($tool in Get-ToolChecks) {
        $expected = $(if ($tool.Pin) { Get-ExpectedPin $tool.Pin } else { "" })
        $installed = ""
        if ($tool.Pin -and -not $expected) {
            $status = "failed"
        } elseif (-not (Test-Command $tool.Name)) {
            $status = $(if ($tool.Absent) { $tool.Absent } else { "missing" })
        } else {
            $installed = Get-InstalledVersion -Command $tool.Name -Arguments $tool.Args
            $status = Compare-Version -Expected $expected -Installed $installed -Strategy $tool.Strategy
        }
        Write-ToolStatus -Tool $tool.Name -Expected $expected -Installed $installed -Status $status
    }

    if (-not (Test-Command "docker")) {
        Write-ToolStatus -Tool "docker" -Status "missing"
    } else {
        $server = & docker version --format '{{.Server.Version}}' 2>$null | Select-Object -First 1
        $docker = Get-DockerStatus -ServerVersion $server
        Write-ToolStatus -Tool "docker" -Installed $docker.Installed -Status $docker.Status
    }

    Write-Host ""
    Write-Host "PASS = installed, WARN = version mismatch or not running, MISSING = not installed, FAIL = must be fixed"
    Write-Host "Run make test, lint, build, and qualify in WSL 2 or the Dev Container. See DEVELOPMENT.md."
    exit $(if ($failures -gt 0) { 1 } else { 0 })
}
