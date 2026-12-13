[CmdletBinding()]
param()
$ErrorActionPreference = 'Stop'
Push-Location -LiteralPath $PSScriptRoot
try {
    if (-not (Test-Path -LiteralPath '.env') -and -not $env:HEARTH_ADMIN_KEY) {
        $key = [byte[]]::new(32)
        $rng = [System.Security.Cryptography.RandomNumberGenerator]::Create()
        try { $rng.GetBytes($key) } finally { $rng.Dispose() }
        $value = [System.BitConverter]::ToString($key).Replace('-', '').ToLowerInvariant()
        New-Item -ItemType File -Path '.env' -Value "HEARTH_ADMIN_KEY=$value" | Out-Null
        Write-Host 'Created .env with a new admin key. Keep this file private.'
    }
    docker compose up --build -d
    if ($LASTEXITCODE -ne 0) { throw 'Docker Compose failed to start Hearth.' }
    Write-Host 'Open Hearth on the configured host at port 8080 (default http://127.0.0.1:8080).'
    Write-Host 'In Settings, enter the value of HEARTH_ADMIN_KEY from .env or your environment.'
} finally {
    Pop-Location
}
