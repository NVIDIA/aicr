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
$issues = 0

function Test-Command {
    param([Parameter(Mandatory)][string]$Name)
    return $null -ne (Get-Command $Name -ErrorAction SilentlyContinue)
}

function Get-ExpectedPin {
    param([Parameter(Mandatory)][string]$Expression)

    if (-not (Test-Command "yq")) {
        return $null
    }

    $value = & yq -r $Expression (Join-Path $repoRoot ".settings.yaml") 2>$null
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace($value) -or $value -eq "null") {
        return $null
    }
    return $value.Trim().TrimStart("v")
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

function Compare-Version {
    param(
        [string]$Expected,
        [string]$Installed,
        [ValidateSet("exact", "major_minor", "presence")]
        [string]$Strategy = "presence"
    )

    if ([string]::IsNullOrWhiteSpace($Installed)) {
        return "missing"
    }
    if ([string]::IsNullOrWhiteSpace($Expected)) {
        return "installed"
    }

    $expectedVersion = Normalize-Version $Expected
    $installedVersion = Normalize-Version $Installed
    if ($Strategy -eq "exact") {
        return $(if ($expectedVersion -eq $installedVersion) { "match" } else { "mismatch" })
    }
    if ($Strategy -eq "major_minor") {
        $expectedParts = $expectedVersion.Split(".")
        $installedParts = $installedVersion.Split(".")
        $match = $expectedParts.Count -ge 2 -and $installedParts.Count -ge 2 -and
            $expectedParts[0] -eq $installedParts[0] -and
            $expectedParts[1] -eq $installedParts[1]
        return $(if ($match) { "match" } else { "mismatch" })
    }
    return "match"
}

function Write-ToolStatus {
    param(
        [Parameter(Mandatory)][string]$Tool,
        [string]$Expected = "",
        [string]$Installed = "",
        [string]$Status = ""
    )

    if ([string]::IsNullOrWhiteSpace($Status)) {
        $Status = "missing"
    }
    $symbol = switch ($Status) {
        "match" { "PASS"; break }
        "installed" { "PASS"; break }
        "mismatch" { "WARN"; break }
        default { "FAIL"; break }
    }
    $expectedDisplay = $(if ([string]::IsNullOrWhiteSpace($Expected)) { "-" } else { $Expected })
    $installedDisplay = $(if ([string]::IsNullOrWhiteSpace($Installed)) { "-" } else { $Installed })
    "{0,-18} {1,-15} {2,-15} {3}" -f $Tool, $expectedDisplay, $installedDisplay, $symbol

    if ($symbol -ne "PASS") {
        $script:issues++
    }
}

function Get-DockerStatus {
    param([AllowNull()][string]$ServerVersion)

    if ([string]::IsNullOrWhiteSpace($ServerVersion) -or $ServerVersion -match "Cannot connect|not running") {
        return @{ Installed = "daemon stopped"; Status = "missing" }
    }
    return @{ Installed = (Normalize-Version $ServerVersion); Status = "installed" }
}

if (-not $SkipCheck) {
    Write-Host ""
    Write-Host "AICR Windows Development Prerequisites"
    Write-Host "Repository: $repoRoot"
    Write-Host ""
    Write-Host ("{0,-18} {1,-15} {2,-15} {3}" -f "Tool", "Expected", "Installed", "Status")
    Write-Host ("{0,-18} {1,-15} {2,-15} {3}" -f "----", "--------", "---------", "------")

    if (-not (Test-Command "git")) {
        Write-ToolStatus -Tool "git"
    } else {
        $installed = (& git --version 2>$null | Select-Object -First 1)
        Write-ToolStatus -Tool "git" -Installed (Normalize-Version $installed) -Status "installed"
    }

    if (-not (Test-Command "go")) {
        Write-ToolStatus -Tool "go"
    } else {
        $goVersionFile = Join-Path $repoRoot ".go-version"
        $expected = $(if (Test-Path $goVersionFile) { (Get-Content $goVersionFile -Raw).Trim() } else { "" })
        $installed = (& go version 2>$null)
        $installedVersion = Normalize-Version ($installed -join " ")
        $status = Compare-Version -Expected $expected -Installed $installedVersion -Strategy exact
        Write-ToolStatus -Tool "go" -Expected $expected -Installed $installedVersion -Status $status
    }

    if (-not (Test-Command "make")) {
        Write-ToolStatus -Tool "make"
    } else {
        $installed = (& make --version 2>$null | Select-Object -First 1)
        Write-ToolStatus -Tool "make" -Installed (Normalize-Version $installed) -Status "installed"
    }

    if (-not (Test-Command "yq")) {
        Write-ToolStatus -Tool "yq"
    } else {
        $installed = (& yq --version 2>$null)
        $installedVersion = Normalize-Version (($installed -join " "))
        Write-ToolStatus -Tool "yq" -Installed $installedVersion -Status "installed"
    }

    if (-not (Test-Command "docker")) {
        Write-ToolStatus -Tool "docker"
    } else {
        $dockerOutput = (& docker version --format '{{.Server.Version}}' 2>$null)
        $installed = $dockerOutput | Select-Object -First 1
        $dockerStatus = Get-DockerStatus -ServerVersion $installed
        Write-ToolStatus -Tool "docker" -Installed $dockerStatus.Installed -Status $dockerStatus.Status
    }

    $toolPins = @(
        @{ Name = "golangci-lint"; Expression = ".linting.golangci_lint"; Command = "golangci-lint"; Args = @("version", "--short") },
        @{ Name = "kind"; Expression = ".testing_tools.kind"; Command = "kind"; Args = @("version") },
        @{ Name = "kubectl"; Expression = ".testing_tools.kubectl"; Command = "kubectl"; Args = @("version", "--client") },
        @{ Name = "helm"; Expression = ".testing_tools.helm"; Command = "helm"; Args = @("version", "--short") }
    )

    foreach ($tool in $toolPins) {
        if (-not (Test-Command $tool.Command)) {
            Write-ToolStatus -Tool $tool.Name
            continue
        }

        $expected = Get-ExpectedPin $tool.Expression
        $installedOutput = & $tool.Command @($tool.Args) 2>$null
        $installed = Normalize-Version (($installedOutput -join " "))
        $strategy = $(if ($tool.Name -eq "helm") { "exact" } else { "major_minor" })
        $status = Compare-Version -Expected $expected -Installed $installed -Strategy $strategy
        Write-ToolStatus -Tool $tool.Name -Expected $expected -Installed $installed -Status $status
    }

    Write-Host ""
    if ($issues -gt 0) {
        Write-Host "Windows prerequisites or version matches need attention."
        Write-Host "Recommended: run in WSL 2 with Ubuntu and follow DEVELOPMENT.md."
        Write-Host "For native PowerShell, install Git, Go, yq, Docker Desktop, and use a Linux environment for make/qualify."
        exit 1
    }

    Write-Host "All checked Windows prerequisites are available."
}
