<#
Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
#>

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
    }

    It "normalizes tool version strings" {
        Assert-Equal (Normalize-Version "go version go1.27.1 windows/amd64") "1.27.1"
        Assert-Equal (Normalize-Version "kind v0.31.0") "0.31.0"
    }

    It "matches exact versions" {
        Assert-Equal (Compare-Version -Expected "1.27.1" -Installed "1.27.1" -Strategy exact) "match"
        Assert-Equal (Compare-Version -Expected "1.27.1" -Installed "1.27.0" -Strategy exact) "mismatch"
    }

    It "matches major and minor versions" {
        Assert-Equal (Compare-Version -Expected "v1.34.1" -Installed "1.34.9" -Strategy major_minor) "match"
        Assert-Equal (Compare-Version -Expected "v1.34.1" -Installed "1.35.0" -Strategy major_minor) "mismatch"
    }

    It "handles missing and present-only tools" {
        Assert-Equal (Compare-Version -Expected "" -Installed "" -Strategy presence) "missing"
        Assert-Equal (Compare-Version -Expected "" -Installed "2.53.0" -Strategy presence) "installed"
    }

    It "accepts a running Docker daemon" {
        $status = Get-DockerStatus -ServerVersion "27.1.1"
        Assert-Equal $status.Installed "27.1.1"
        Assert-Equal $status.Status "installed"
    }

    It "reports a stopped Docker daemon" {
        $status = Get-DockerStatus -ServerVersion "Cannot connect to the Docker daemon"
        Assert-Equal $status.Installed "daemon stopped"
        Assert-Equal $status.Status "missing"
    }
}
