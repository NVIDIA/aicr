$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
$script = Join-Path $repoRoot "tools\setup-windows.ps1"
. $script -SkipCheck

Describe "AICR Windows setup arguments" {
    It "includes Docker Desktop by default" {
        $packages = Get-WindowsBootstrapPackages -IncludeDocker
        @($packages.Name) -contains "Docker Desktop" | Should Be $true
        @($packages.Name) -contains "Git" | Should Be $true
        @($packages.Name) -contains "Go" | Should Be $true
        @($packages.Name) -contains "yq" | Should Be $true
    }

    It "can omit Docker Desktop" {
        $packages = Get-WindowsBootstrapPackages
        @($packages.Name) -contains "Docker Desktop" | Should Be $false
        $packages.Count | Should Be 3
    }
}
