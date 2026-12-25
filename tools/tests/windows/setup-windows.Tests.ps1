<#
Copyright (c) 2026, NVIDIA CORPORATION & AFFILIATES.  All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
#>

Describe "AICR Windows setup arguments" {
    BeforeAll {
        $repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
        $setupScript = Join-Path $repoRoot "tools\setup-windows.ps1"
        . $setupScript -SkipCheck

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

    It "includes Docker Desktop by default" {
        $packages = Get-WindowsBootstrapPackages -IncludeDocker
        Assert-Equal (@($packages.Name) -contains "Docker Desktop") $true
        Assert-Equal (@($packages.Name) -contains "Git") $true
        Assert-Equal (@($packages.Name) -contains "Go") $true
        Assert-Equal (@($packages.Name) -contains "yq") $true
    }

    It "can omit Docker Desktop" {
        $packages = Get-WindowsBootstrapPackages
        Assert-Equal (@($packages.Name) -contains "Docker Desktop") $false
        Assert-Equal $packages.Count 3
    }

    It "refreshes the process PATH" {
        $oldPath = $env:Path
        try {
            $env:Path = "C:\AICR-Process-Path"
            Update-ProcessPath
            Assert-Equal ($env:Path.Contains("C:\AICR-Process-Path")) $true
        } finally {
            $env:Path = $oldPath
        }
    }
}
