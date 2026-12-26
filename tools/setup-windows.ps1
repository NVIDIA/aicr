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
    [switch]$Install,
    [switch]$SkipDocker,
    [switch]$SkipCheck
)

$ErrorActionPreference = "Stop"
$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path

if (-not $env:OS -or $env:OS -ne "Windows_NT") {
    throw "This script is for Windows hosts."
}

# Reads the pins without yq, which this script may be about to install.
function Get-BootstrapPin {
    param([Parameter(Mandatory)][ValidateSet("go", "yq")][string]$Tool)

    if ($Tool -eq "go") {
        return (Get-Content (Join-Path $repoRoot ".go-version") -Raw).Trim()
    }
    $match = Select-String -Path (Join-Path $repoRoot ".settings.yaml") -Pattern "^  yq:\s*'?v?([0-9][^'\s]*)"
    if (@($match).Count -ne 1) {
        throw "Expected one testing_tools.yq pin in .settings.yaml, found $(@($match).Count)."
    }
    return $match.Matches[0].Groups[1].Value
}

# A package without a Version has no repository pin, so any installed version is kept.
function Get-WindowsBootstrapPackages {
    param([switch]$IncludeDocker)

    $packages = @(
        @{ Id = "Git.Git"; Name = "Git"; Command = "git" },
        @{ Id = "GoLang.Go"; Name = "Go"; Command = "go"; Version = (Get-BootstrapPin "go"); VersionArgs = @("version") },
        @{ Id = "MikeFarah.yq"; Name = "yq"; Command = "yq"; Version = (Get-BootstrapPin "yq"); VersionArgs = @("--version") }
    )
    if ($IncludeDocker) {
        $packages += @{ Id = "Docker.DockerDesktop"; Name = "Docker Desktop"; Command = "docker" }
    }
    return $packages
}

function Test-PackageInstalled {
    param([Parameter(Mandatory)][hashtable]$Package)

    if (-not (Get-Command $Package.Command -ErrorAction SilentlyContinue)) {
        return $false
    }
    if (-not $Package.Version) {
        return $true
    }
    # Without this, go reports the toolchain go.mod or the Makefile selects.
    $oldToolchain = $env:GOTOOLCHAIN
    try {
        $env:GOTOOLCHAIN = "local"
        $installed = (& $Package.Command @($Package.VersionArgs)) -join " "
    } finally {
        $env:GOTOOLCHAIN = $oldToolchain
    }
    return $installed -match "(?<![0-9.])$([regex]::Escape($Package.Version))(?![0-9.])"
}

function Update-ProcessPath {
    $machinePath = [Environment]::GetEnvironmentVariable("Path", "Machine")
    $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
    $processPath = [Environment]::GetEnvironmentVariable("Path", "Process")
    $merged = @($processPath, $machinePath, $userPath) |
        Where-Object { -not [string]::IsNullOrWhiteSpace($_) } |
        ForEach-Object { $_.TrimEnd(";") }
    $env:Path = ($merged -join ";")
}

Write-Host "AICR Windows setup"
Write-Host "Repository: $repoRoot"
Write-Host ""

if ($Install) {
    if (-not (Get-Command winget -ErrorAction SilentlyContinue)) {
        Write-Host "winget is required for -Install. Install App Installer from Microsoft Store, then rerun."
        exit 1
    }

    $packages = Get-WindowsBootstrapPackages -IncludeDocker:(-not $SkipDocker)

    $failed = @()
    foreach ($package in $packages) {
        $label = "$($package.Name) $($package.Version)".Trim()
        if (Test-PackageInstalled $package) {
            Write-Host "$label is already installed; skipping."
            continue
        }
        Write-Host "Installing $label..."
        $wingetArgs = @("install", "--exact", "--id", $package.Id, "--accept-package-agreements", "--accept-source-agreements")
        if ($package.Version) {
            $wingetArgs += @("--version", $package.Version)
        }
        winget @wingetArgs
        if ($LASTEXITCODE -ne 0) {
            $failed += $label
        }
    }
    if ($failed) {
        Write-Host "winget could not install: $($failed -join ', ')."
        Write-Host "Rerun in a new terminal, which picks up the tools installed so far."
        exit 1
    }
    Update-ProcessPath
    Write-Host ""
}

Write-Host "Native Windows support is suitable for code editing and some Go-based checks."
Write-Host "AICR's Make-based setup and qualification path is Linux-oriented."
Write-Host ""
Write-Host "Recommended setup:"
Write-Host "  1. Install WSL 2 and Ubuntu."
Write-Host "  2. Clone the repository inside WSL."
Write-Host "  3. Install make and Go 1.21 or newer inside Ubuntu."
Write-Host "  4. Run: make tools-setup"
Write-Host "  5. Run: make tools-check"
Write-Host ""
Write-Host "Alternative: open the WSL clone in a VS Code Dev Container. A clone made by"
Write-Host "Git for Windows can have CRLF shell scripts, which fail in the container."
Write-Host ""

if (-not $SkipCheck) {
    & (Join-Path $PSScriptRoot "check-tools.ps1")
    exit $LASTEXITCODE
}
