# One-line install: irm https://raw.githubusercontent.com/OWNER/ringbearer/main/install.ps1 | iex
# Installs the latest release into %LOCALAPPDATA%\Programs\ringbearer and adds it to the USER Path.
# Does not run `ringbearer install`. Compatible with Windows PowerShell 5.1.
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'   # 5.1: the progress bar makes Invoke-WebRequest very slow

$Owner = 'OWNER'
$Base = "https://github.com/$Owner/ringbearer/releases/latest/download"
$Dest = Join-Path $env:LOCALAPPDATA 'Programs\ringbearer'

# PROCESSOR_ARCHITEW6432 is set when a 32-bit PowerShell runs on a 64-bit OS.
$archName = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
switch ($archName) {
    'AMD64' { $arch = 'amd64' }
    'ARM64' { $arch = 'arm64' }
    default { throw "unsupported architecture: $archName" }
}

$tmp = Join-Path ([IO.Path]::GetTempPath()) ([IO.Path]::GetRandomFileName())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    $sums = Join-Path $tmp 'checksums.txt'
    Invoke-WebRequest -UseBasicParsing "$Base/checksums.txt" -OutFile $sums
    # The version is in the archive name: read it from checksums.txt.
    $line = Get-Content $sums | Where-Object { $_ -match "_windows_$arch\.zip$" } | Select-Object -First 1
    if (-not $line) { throw "no release for windows/$arch" }
    $want, $name = $line -split '\s+', 2
    $zip = Join-Path $tmp $name
    Invoke-WebRequest -UseBasicParsing "$Base/$name" -OutFile $zip
    $got = (Get-FileHash -Algorithm SHA256 $zip).Hash
    if ($got -ne $want.ToUpper()) { throw "checksum mismatch for $name" }

    Expand-Archive -Path $zip -DestinationPath $tmp -Force
    New-Item -ItemType Directory -Force -Path $Dest | Out-Null
    Copy-Item (Join-Path $tmp 'ringbearer.exe') (Join-Path $Dest 'ringbearer.exe') -Force
} finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
}

# User Path only (no admin needed); takes effect in new terminals.
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (($userPath -split ';') -notcontains $Dest) {
    [Environment]::SetEnvironmentVariable('Path', (($userPath, $Dest | Where-Object { $_ }) -join ';'), 'User')
    Write-Host "Added $Dest to your user Path (open a new terminal to use it)."
}
Write-Host "ringbearer installed to $Dest\ringbearer.exe"
Write-Host 'Next steps:'
Write-Host '  ringbearer install'
Write-Host '  ringbearer connect claude   # and/or: ringbearer connect codex'
