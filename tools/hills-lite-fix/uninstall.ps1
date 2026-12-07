Write-Host "====================================================" -ForegroundColor Cyan
Write-Host "  Hills Lite Direct Stream 401 Fix - Uninstaller    " -ForegroundColor Cyan
Write-Host "====================================================" -ForegroundColor Cyan
Write-Host ""

$found = $false
$packages = Get-ChildItem -Path "$env:LOCALAPPDATA\Packages\Mountains.HillsLite_*" -Directory -ErrorAction SilentlyContinue

foreach ($pkg in $packages) {
    $target = Join-Path $pkg.FullName "LocalCache\Roaming\com.mountains\Hills\mpv\scripts\fix_emby_token.lua"
    if (Test-Path $target) {
        Remove-Item -Path $target -Force -ErrorAction SilentlyContinue
        Write-Host "[OK] Removed:" -ForegroundColor Green
        Write-Host "  $target" -ForegroundColor Gray
        $found = $true
    }
}

Write-Host ""
if (-not $found) {
    Write-Host "No installed fix_emby_token.lua found." -ForegroundColor Yellow
} else {
    Write-Host "====================================================" -ForegroundColor Green
    Write-Host "Done. Hills Lite restored to default state." -ForegroundColor Green
    Write-Host "====================================================" -ForegroundColor Green
}
