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

Describe "AICR Windows tool checks" {
    BeforeAll {
        $repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
        $checkScript = Join-Path $repoRoot "tools\check-tools.ps1"
        . $checkScript -SkipCheck

        function Assert-Equal {
            param([AllowNull()]$Actual, [AllowNull()]$Expected)
            $pester = Get-Module Pester
            if ($pester -and $pester.Version.Major -ge 5) {
                $Actual | Should -Be $Expected
            } else {
                $Actual | Should Be $Expected
            }
        }

        # Runs check-tools.ps1 in a child process whose PATH holds only stand-in
        # tools. Outputs maps a tool to the line it prints; "" prints nothing.
        function Invoke-Check {
            param([hashtable]$Outputs, [string]$Script = $checkScript)

            $bin = Join-Path $TestDrive ([guid]::NewGuid())
            New-Item -ItemType Directory -Path $bin | Out-Null
            foreach ($name in $Outputs.Keys) {
                $body = $(if ($Outputs[$name]) { "@echo $($Outputs[$name])" } else { "@exit /b 1" })
                Set-Content -Path (Join-Path $bin "$name.cmd") -Value $body -Encoding ascii
            }
            $oldPath = $env:Path
            $shell = (Get-Process -Id $PID).Path
            try {
                $env:Path = $bin
                $output = & $shell -NoProfile -ExecutionPolicy Bypass -File $Script
                $exitCode = $LASTEXITCODE
            } finally {
                $env:Path = $oldPath
            }
            $rows = @{}
            foreach ($line in $output) {
                if ($line -match '^(\S+) .* (PASS|WARN|MISSING|FAIL)\s*$') {
                    $rows[$Matches[1]] = $Matches[2]
                }
            }
            return @{ ExitCode = $exitCode; Rows = $rows }
        }

        function Get-RecommendedHost {
            return @{
                git    = "git version 2.53.0.windows.1"
                go     = "go version go$(Get-ExpectedPin "go") windows/amd64"
                yq     = "yq version v$(Get-ExpectedPin "testing_tools.yq")"
                docker = "29.4.0"
            }
        }
    }

    It "normalizes tool version strings" {
        Assert-Equal (Normalize-Version "go version go1.27.1 windows/amd64") "1.27.1"
        Assert-Equal (Normalize-Version "kind v0.31.0") "0.31.0"
    }

    It "compares versions by strategy" {
        Assert-Equal (Compare-Version -Expected "1.27.1" -Installed "1.27.1" -Strategy exact) "match"
        Assert-Equal (Compare-Version -Expected "1.27.1" -Installed "1.27.0" -Strategy exact) "mismatch"
        Assert-Equal (Compare-Version -Expected "4.3.3" -Installed "4.3.3" -Strategy strict_exact) "match"
        Assert-Equal (Compare-Version -Expected "4.3.3" -Installed "4.3.2" -Strategy strict_exact) "failed"
        Assert-Equal (Compare-Version -Expected "0.33.0" -Installed "0.33.9" -Strategy major_minor) "match"
        Assert-Equal (Compare-Version -Expected "0.33.0" -Installed "0.34.0" -Strategy major_minor) "mismatch"
        Assert-Equal (Compare-Version -Expected "1.38.0" -Installed "1.34.1" -Strategy major) "match"
        Assert-Equal (Compare-Version -Expected "2.16.0" -Installed "1.64.8" -Strategy major) "mismatch"
        Assert-Equal (Compare-Version -Installed "2.53.0" -Strategy presence) "installed"
    }

    It "does not pass an unreadable version or pin" {
        Assert-Equal (Compare-Version -Expected "1.27.1" -Installed "" -Strategy exact) "mismatch"
        Assert-Equal (Compare-Version -Expected "" -Installed "1.27.1" -Strategy major) "failed"
    }

    It "maps each status to its symbol" {
        $symbols = [ordered]@{
            match = "PASS"; installed = "PASS"; mismatch = "WARN"; stopped = "WARN"; missing = "MISSING"; failed = "FAIL"
        }
        foreach ($status in $symbols.Keys) {
            $row = Write-ToolStatus -Tool "tool" -Status $status
            Assert-Equal "$status $($row.Split(" ")[-1])" "$status $($symbols[$status])"
        }
    }

    It "reads every pin from the real pin files" {
        $pins = @(Get-ToolChecks | Where-Object { $_.Pin } | ForEach-Object { $_.Pin })
        Assert-Equal $pins.Count 6
        foreach ($pin in $pins) {
            Assert-Equal "$pin $((Get-ExpectedPin $pin) -match '^\d+\.\d+\.\d+$')" "$pin True"
        }
        Assert-Equal (Get-ExpectedPin "linting.kind") ""
        Assert-Equal (Get-ExpectedPin "testing_tools.no_such_tool") ""
    }

    It "reports the Docker daemon" {
        Assert-Equal (Get-DockerStatus -ServerVersion "27.1.1").Installed "27.1.1"
        Assert-Equal (Get-DockerStatus -ServerVersion "27.1.1").Status "installed"
        Assert-Equal (Get-DockerStatus -ServerVersion "").Installed "not running"
        Assert-Equal (Get-DockerStatus -ServerVersion "").Status "stopped"
    }

    It "exits 0 with only Git, Go, yq, and Docker" {
        $result = Invoke-Check (Get-RecommendedHost)
        Assert-Equal $result.ExitCode 0
        foreach ($tool in "git", "go", "yq", "docker") {
            Assert-Equal "$tool $($result.Rows[$tool])" "$tool PASS"
        }
        foreach ($tool in "make", "golangci-lint", "kind", "kubectl", "helm") {
            Assert-Equal "$tool $($result.Rows[$tool])" "$tool MISSING"
        }
    }

    It "accepts the drift tools/check-tools accepts" {
        $tools = Get-RecommendedHost
        $kind = (Get-ExpectedPin "testing_tools.kind").Split(".")
        $tools.kind = "kind v$($kind[0]).$($kind[1]).999 go1.27.5 windows/amd64"
        $tools.kubectl = "Client Version: v$((Get-ExpectedPin "testing_tools.kubectl").Split(".")[0]).999.0"
        $tools["golangci-lint"] = "$((Get-ExpectedPin "linting.golangci_lint").Split(".")[0]).999.0"
        $result = Invoke-Check $tools
        foreach ($tool in "kind", "kubectl", "golangci-lint") {
            Assert-Equal "$tool $($result.Rows[$tool])" "$tool PASS"
        }
    }

    It "warns without failing on drift and a stopped daemon" {
        $tools = Get-RecommendedHost
        $tools.go = "go version go1.2.3 windows/amd64"
        $tools.yq = "yq version v4.0.0"
        $tools.docker = ""
        $tools["golangci-lint"] = "1.0.0"
        $tools.kind = "kind v0.1.0 go1.27.5 windows/amd64"
        $tools.kubectl = "Client Version: v0.1.0"
        $result = Invoke-Check $tools
        Assert-Equal $result.ExitCode 0
        foreach ($tool in "go", "yq", "docker", "golangci-lint", "kind", "kubectl") {
            Assert-Equal "$tool $($result.Rows[$tool])" "$tool WARN"
        }
    }

    It "exits 1 on a helm mismatch" {
        $tools = Get-RecommendedHost
        $tools.helm = "v1.0.0+g0000000"
        $result = Invoke-Check $tools
        Assert-Equal $result.Rows["helm"] "FAIL"
        Assert-Equal $result.ExitCode 1
    }

    It "exits 1 without yq" {
        $tools = Get-RecommendedHost
        $tools.Remove("yq")
        $result = Invoke-Check $tools
        Assert-Equal $result.Rows["yq"] "FAIL"
        Assert-Equal $result.ExitCode 1
    }

    It "exits 1 when a pin cannot be read" {
        $copy = Join-Path $TestDrive "unpinned"
        New-Item -ItemType Directory -Path (Join-Path $copy "tools") | Out-Null
        Copy-Item $checkScript (Join-Path $copy "tools")
        Copy-Item (Join-Path $repoRoot ".go-version") $copy
        (Get-Content (Join-Path $repoRoot ".settings.yaml")) -replace '^  (kubectl|helm):', '  no_$1:' |
            Set-Content (Join-Path $copy ".settings.yaml")
        $tools = Get-RecommendedHost
        $tools.kubectl = "Client Version: v1.38.0"
        $result = Invoke-Check $tools -Script (Join-Path $copy "tools\check-tools.ps1")
        Assert-Equal $result.Rows["kubectl"] "FAIL"
        Assert-Equal $result.Rows["helm"] "FAIL"
        Assert-Equal $result.Rows["yq"] "PASS"
        Assert-Equal $result.ExitCode 1
    }

    It "exits 1 when .go-version is malformed" {
        $copy = Join-Path $TestDrive "malformed-go"
        New-Item -ItemType Directory -Path (Join-Path $copy "tools") | Out-Null
        Copy-Item $checkScript (Join-Path $copy "tools")
        Copy-Item (Join-Path $repoRoot ".settings.yaml") $copy
        Set-Content (Join-Path $copy ".go-version") "1.27"
        $result = Invoke-Check (Get-RecommendedHost) -Script (Join-Path $copy "tools\check-tools.ps1")
        Assert-Equal $result.Rows["go"] "FAIL"
        Assert-Equal $result.Rows["yq"] "PASS"
        Assert-Equal $result.ExitCode 1
    }

    It "ignores GOTOOLCHAIN in the go row and restores it" {
        $bin = Join-Path $TestDrive "gotoolchain"
        New-Item -ItemType Directory -Path $bin | Out-Null
        Set-Content -Path (Join-Path $bin "go.cmd") -Encoding ascii -Value @(
            "@if defined GOTOOLCHAIN (echo go version %GOTOOLCHAIN% windows/amd64) else (echo go version go1.2.3 windows/amd64)"
        )
        $oldPath = $env:Path
        $oldToolchain = $env:GOTOOLCHAIN
        try {
            $env:Path = "$bin;$oldPath"
            $env:GOTOOLCHAIN = "go$(Get-ExpectedPin "go")"
            $version = Get-InstalledVersion -Command "go" -Arguments "version"
            Assert-Equal $env:GOTOOLCHAIN "go$(Get-ExpectedPin "go")"
            $tools = Get-RecommendedHost
            $tools.go = "go version %GOTOOLCHAIN% windows/amd64"
            $result = Invoke-Check $tools
        } finally {
            $env:Path = $oldPath
            $env:GOTOOLCHAIN = $oldToolchain
        }
        Assert-Equal $version "1.2.3"
        Assert-Equal $result.Rows["go"] "WARN"
    }
}
