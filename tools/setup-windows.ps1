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

function Get-WindowsBootstrapPackages {
    param([switch]$IncludeDocker)

    $packages = @(
        @{ Id = "Git.Git"; Name = "Git" },
        @{ Id = "GoLang.Go"; Name = "Go" },
        @{ Id = "MikeFarah.yq"; Name = "yq" }
    )
    if ($IncludeDocker) {
        $packages += @{ Id = "Docker.DockerDesktop"; Name = "Docker Desktop" }
    }
    return $packages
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

if ($SkipCheck) {
    return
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

    foreach ($package in $packages) {
        Write-Host "Installing $($package.Name)..."
        winget install --exact --id $package.Id --accept-package-agreements --accept-source-agreements
        if ($LASTEXITCODE -ne 0) {
            Write-Warning "winget failed to install $($package.Name). Continue with the remaining checks."
        }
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
Write-Host "  3. Run: make tools-setup"
Write-Host "  4. Run: make tools-check"
Write-Host ""
Write-Host "Alternative: open this repository in a VS Code Dev Container."
Write-Host ""

& (Join-Path $PSScriptRoot "check-tools.ps1")
