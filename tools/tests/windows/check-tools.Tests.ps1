$repoRoot = (Resolve-Path (Join-Path $PSScriptRoot "..\..\..")).Path
$script = Join-Path $repoRoot "tools\check-tools.ps1"
. $script -SkipCheck

Describe "AICR Windows tool checks" {
    It "normalizes tool version strings" {
        Normalize-Version "go version go1.27.1 windows/amd64" | Should Be "1.27.1"
        Normalize-Version "kind v0.31.0" | Should Be "0.31.0"
    }

    It "matches exact versions" {
        Compare-Version -Expected "1.27.1" -Installed "1.27.1" -Strategy exact | Should Be "match"
        Compare-Version -Expected "1.27.1" -Installed "1.27.0" -Strategy exact | Should Be "mismatch"
    }

    It "matches major and minor versions" {
        Compare-Version -Expected "v1.34.1" -Installed "1.34.9" -Strategy major_minor | Should Be "match"
        Compare-Version -Expected "v1.34.1" -Installed "1.35.0" -Strategy major_minor | Should Be "mismatch"
    }

    It "handles missing and present-only tools" {
        Compare-Version -Expected "" -Installed "" -Strategy presence | Should Be "missing"
        Compare-Version -Expected "" -Installed "2.53.0" -Strategy presence | Should Be "installed"
    }
}
