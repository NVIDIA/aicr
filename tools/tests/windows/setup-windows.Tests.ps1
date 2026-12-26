<#
Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
#>

Describe "AICR Windows setup" {
    BeforeAll {
        $repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
        $setupScript = Join-Path $repoRoot "tools\setup-windows.ps1"
        . $setupScript -SkipCheck

        $goPin = (Get-Content (Join-Path $repoRoot ".go-version") -Raw).Trim()
        $yqPin = [regex]::Match((Get-Content (Join-Path $repoRoot ".settings.yaml") -Raw), "(?m)^  yq: 'v([^']+)'").Groups[1].Value

        function Assert-Equal {
            param([AllowNull()]$Actual, [AllowNull()]$Expected)
            $pester = Get-Module Pester
            if ($pester -and $pester.Version.Major -ge 5) {
                $Actual | Should -Be $Expected
            } else {
                $Actual | Should Be $Expected
            }
        }

        # Runs setup-windows.ps1 in a child process whose PATH holds only
        # stand-in commands. GitHub's Windows runners keep docker.exe in
        # System32, so that is left out too. The stand-in winget records its
        # arguments and installs nothing.
        function Invoke-Setup {
            param(
                [string[]]$Arguments, [hashtable]$Commands = @{}, [int]$WingetExit = 0,
                [string]$Script = $setupScript
            )

            $bin = Join-Path $TestDrive ([guid]::NewGuid())
            New-Item -ItemType Directory $bin | Out-Null
            $log = Join-Path $bin "winget.log"
            Set-Content (Join-Path $bin "winget.cmd") "@echo %*>>`"$log`"`r`n@exit /b $WingetExit" -Encoding Ascii
            foreach ($name in $Commands.Keys) {
                Set-Content (Join-Path $bin "$name.cmd") "@echo $($Commands[$name])" -Encoding Ascii
            }

            $powershell = Join-Path $env:SystemRoot "System32\WindowsPowerShell\v1.0\powershell.exe"
            $oldPath = $env:Path
            try {
                $env:Path = $bin
                if ((Get-Command winget).Source -ne (Join-Path $bin "winget.cmd")) {
                    throw "the stand-in winget is not first on PATH"
                }
                $output = & $powershell -NoProfile -ExecutionPolicy Bypass -File $Script @Arguments
                $exitCode = $LASTEXITCODE
            } finally {
                $env:Path = $oldPath
            }
            $calls = @(if (Test-Path $log) { Get-Content $log })
            return @{ ExitCode = $exitCode; Output = ($output -join "`n"); Calls = $calls }
        }

        function Get-InstallCall {
            param([string]$Id, [string]$Version)
            $call = "install --exact --id $Id --accept-package-agreements --accept-source-agreements"
            if ($Version) { $call += " --version $Version" }
            return $call
        }
    }

    It "installs every package at its pin by default, even with -SkipCheck" {
        $result = Invoke-Setup -Arguments "-Install", "-SkipCheck"
        $expected = @(
            (Get-InstallCall "Git.Git"),
            (Get-InstallCall "GoLang.Go" $goPin),
            (Get-InstallCall "MikeFarah.yq" $yqPin),
            (Get-InstallCall "Docker.DockerDesktop")
        )
        Assert-Equal ($result.Calls -join "`n") ($expected -join "`n")
        Assert-Equal $result.ExitCode 0
        Assert-Equal ($result.Output -match "Development Prerequisites") $false
    }

    It "omits Docker Desktop with -SkipDocker" {
        $result = Invoke-Setup -Arguments "-Install", "-SkipCheck", "-SkipDocker"
        Assert-Equal $result.Calls.Count 3
        Assert-Equal (($result.Calls -join "`n") -match "Docker") $false
    }

    It "keeps unpinned tools and tools already at their pin" {
        $result = Invoke-Setup -Arguments "-Install", "-SkipCheck" -Commands @{
            git = "git version 2.1.0"; docker = "Docker version 1.0"
            go = "go version go$goPin windows/amd64"; yq = "yq version v$yqPin"
        }
        Assert-Equal $result.Calls.Count 0
        Assert-Equal $result.ExitCode 0
    }

    It "requests the pin when another version is installed" {
        $result = Invoke-Setup -Arguments "-Install", "-SkipCheck", "-SkipDocker" -Commands @{
            git = "git version 2.1.0"; go = "go version go${goPin}1 windows/amd64"; yq = "yq version v3.0.0"
        }
        $expected = (Get-InstallCall "GoLang.Go" $goPin), (Get-InstallCall "MikeFarah.yq" $yqPin)
        Assert-Equal ($result.Calls -join "`n") ($expected -join "`n")
    }

    It "reads the installed Go, not the toolchain GOTOOLCHAIN selects" {
        $oldToolchain = $env:GOTOOLCHAIN
        try {
            $env:GOTOOLCHAIN = "go$goPin"
            $result = Invoke-Setup -Arguments "-Install", "-SkipCheck", "-SkipDocker" -Commands @{
                git = "git version 2.1.0"; go = "go version %GOTOOLCHAIN% windows/amd64"; yq = "yq version v$yqPin"
            }
        } finally {
            $env:GOTOOLCHAIN = $oldToolchain
        }
        Assert-Equal ($result.Calls -join "`n") (Get-InstallCall "GoLang.Go" $goPin)
    }

    It "fails naming each pin winget cannot supply" {
        $result = Invoke-Setup -Arguments "-Install", "-SkipCheck", "-SkipDocker" -WingetExit 1
        Assert-Equal $result.ExitCode 1
        Assert-Equal ($result.Output.Contains("could not install: Git, Go $goPin, yq $yqPin.")) $true
    }

    It "stops -Install unless .settings.yaml has exactly one yq pin" {
        $copy = Join-Path $TestDrive "two-yq"
        New-Item -ItemType Directory -Path (Join-Path $copy "tools") | Out-Null
        Copy-Item $setupScript (Join-Path $copy "tools")
        Copy-Item (Join-Path $repoRoot ".go-version") $copy
        $settings = Get-Content (Join-Path $repoRoot ".settings.yaml")
        $yqLine = $settings -match "^  yq:"
        $run = @{ Arguments = "-Install", "-SkipCheck"; Script = (Join-Path $copy "tools\setup-windows.ps1") }

        Set-Content (Join-Path $copy ".settings.yaml") $settings
        $result = Invoke-Setup @run
        Assert-Equal $result.Calls.Count 4
        Assert-Equal $result.ExitCode 0

        Set-Content (Join-Path $copy ".settings.yaml") ($settings + $yqLine)
        $result = Invoke-Setup @run
        Assert-Equal $result.Calls.Count 0
        Assert-Equal $result.ExitCode 1
    }

    It "installs nothing without -Install and returns the check's exit code" {
        $result = Invoke-Setup -Arguments @()
        Assert-Equal $result.Calls.Count 0
        Assert-Equal ($result.Output -match "Development Prerequisites") $true
        Assert-Equal $result.ExitCode 1
    }

    It "refreshes PATH before the final check" {
        $oldPath = $env:Path
        try {
            $env:Path = ""
            Update-ProcessPath
            $expected = $(if (Get-Command git -ErrorAction SilentlyContinue) { "PASS" } else { "MISSING" })
        } finally {
            $env:Path = $oldPath
        }
        $result = Invoke-Setup -Arguments "-Install"
        Assert-Equal ([regex]::Match($result.Output, "(?m)^git .* (\w+)\s*$").Groups[1].Value) $expected
    }

    It "merges the machine and user PATH into the process PATH" {
        $oldPath = $env:Path
        try {
            $env:Path = "C:\AICR-Process-Path"
            Update-ProcessPath
            $actual = $env:Path.Split(";")
        } finally {
            $env:Path = $oldPath
        }
        $expected = @("C:\AICR-Process-Path")
        foreach ($scope in "Machine", "User") {
            $expected += "$([Environment]::GetEnvironmentVariable('Path', $scope))".Split(";")
        }
        $missing = @($expected | Where-Object { $_ -and $actual -notcontains $_ })
        Assert-Equal ($missing -join ";") ""
    }
}
