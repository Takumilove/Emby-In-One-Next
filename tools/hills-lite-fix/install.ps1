$src = Join-Path $PSScriptRoot "fix_emby_token.lua"

Write-Host "====================================================" -ForegroundColor Cyan
Write-Host "  Hills Lite Direct Stream 401 Fix - Installer      " -ForegroundColor Cyan
Write-Host "====================================================" -ForegroundColor Cyan
Write-Host ""

if (-not (Test-Path $src)) {
    Write-Host "[ERROR] fix_emby_token.lua not found in: $PSScriptRoot" -ForegroundColor Red
    return
}

$found = $false
$packages = Get-ChildItem -Path "$env:LOCALAPPDATA\Packages\Mountains.HillsLite_*" -Directory -ErrorAction SilentlyContinue

foreach ($pkg in $packages) {
    $scriptsDir = Join-Path $pkg.FullName "LocalCache\Roaming\com.mountains\Hills\mpv\scripts"
    try {
        if (-not (Test-Path $scriptsDir)) {
            New-Item -ItemType Directory -Path $scriptsDir -Force | Out-Null
        }
        Copy-Item -Path $src -Destination (Join-Path $scriptsDir "fix_emby_token.lua") -Force
        Write-Host "[OK] Installed to:" -ForegroundColor Green
        Write-Host "  $scriptsDir\fix_emby_token.lua" -ForegroundColor Gray
        $found = $true
    } catch {
        Write-Host "[ERROR] Failed to write to $scriptsDir : $_" -ForegroundColor Red
    }
}

Write-Host ""
if (-not $found) {
    Write-Host "[WARN] Hills Lite app data directory not found." -ForegroundColor Yellow
    Write-Host "Make sure Hills Lite is installed from Microsoft Store and has been launched at least once." -ForegroundColor Yellow
} else {
    Write-Host "====================================================" -ForegroundColor Green
    Write-Host "Done. Please fully quit and relaunch Hills Lite." -ForegroundColor Green
    Write-Host "====================================================" -ForegroundColor Green
}
