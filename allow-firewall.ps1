$ErrorActionPreference = 'Stop'
$exe = Join-Path $PSScriptRoot 'bin\lanbeam.exe'

if (-not (Test-Path $exe)) {
    Write-Host "Warning: $exe not found yet. Build lanbeam.exe first or run from project root." -ForegroundColor Yellow
}

Write-Host 'Removing old LanBeam firewall rules...' -ForegroundColor Yellow
Get-NetFirewallRule -DisplayName '*lanbeam*' -ErrorAction SilentlyContinue | Remove-NetFirewallRule

Write-Host 'Adding Allow rules for LanBeam (TCP 8765-8785 + UDP 47891, All Profiles)...' -ForegroundColor Cyan
New-NetFirewallRule -DisplayName 'LanBeam Server (TCP 8765-8785)' -Direction Inbound -Action Allow -Program $exe -Protocol TCP -LocalPort 8765-8785 -Profile Any | Out-Null
New-NetFirewallRule -DisplayName 'LanBeam Discovery (UDP 47891)' -Direction Inbound -Action Allow -Program $exe -Protocol UDP -LocalPort 47891 -Profile Any | Out-Null

Write-Host 'Done! Current LanBeam rules:' -ForegroundColor Green
Get-NetFirewallRule -DisplayName '*lanbeam*' | Select-Object DisplayName, Direction, Action, Enabled, Profile | Format-Table -AutoSize
Start-Sleep -Seconds 2
