# One-line install: irm https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.ps1 | iex
# Installs the latest release into %LOCALAPPDATA%\Programs\ringbearer and adds it to the USER Path.
# A given release, e.g. a release candidate (not "latest"), with or without the "v", leaving no variable set behind:
#   & { $env:RINGBEARER_VERSION = 'v0.1.0-rc2'; try { irm ... | iex } finally { Remove-Item Env:RINGBEARER_VERSION } }
# Does not run `ringbearer install`. Compatible with Windows PowerShell 5.1.
# The body is a script block so $ErrorActionPreference and friends do not leak into the caller's session under `| iex`.
& {
    $ErrorActionPreference = 'Stop'
    $ProgressPreference = 'SilentlyContinue'   # 5.1: the progress bar makes Invoke-WebRequest very slow
    # 5.1 defaults to TLS 1.0/1.1, which GitHub refuses.
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $Owner = 'Unax2710'
    $Base = "https://github.com/$Owner/ringbearer/releases/latest/download"
    if ($env:RINGBEARER_VERSION) { $Base = "https://github.com/$Owner/ringbearer/releases/download/v$($env:RINGBEARER_VERSION -replace '^v', '')" }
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
        $exe = Join-Path $Dest 'ringbearer.exe'
        # A running exe can't be overwritten. Not renamed away either: security software flags that.
        try { Copy-Item (Join-Path $tmp 'ringbearer.exe') $exe -Force }
        catch { throw "$exe is in use: run 'schtasks /End /TN ringbearer' (and stop any other ringbearer), run this script again, then 'schtasks /Run /TN ringbearer'" }
    } finally {
        Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
    }

    # User Path only (no admin needed). Read it raw: the default read expands %VARS%, writing it back would freeze them.
    $key = Get-Item 'HKCU:\Environment'
    $userPath = $key.GetValue('Path', '', 'DoNotExpandEnvironmentNames')
    if (($userPath -split ';') -notcontains $Dest) {
        $newPath = (($userPath, $Dest) | Where-Object { $_ }) -join ';'
        Set-ItemProperty -Path 'HKCU:\Environment' -Name Path -Value $newPath -Type ExpandString
        # A direct registry write doesn't broadcast WM_SETTINGCHANGE; this round-trip does, so Explorer-launched terminals see the new Path.
        [Environment]::SetEnvironmentVariable('RINGBEARER_TMP', '1', 'User')
        [Environment]::SetEnvironmentVariable('RINGBEARER_TMP', $null, 'User')
        Write-Host "Added $Dest to your user Path (new terminals pick it up)."
    }
    if (($env:Path -split ';') -notcontains $Dest) { $env:Path = "$env:Path;$Dest" }
    # The version is the one in the archive name: the downloaded exe is not run.
    Write-Host "ringbearer $(($name -split '_')[1]) installed to $Dest\ringbearer.exe"
    Write-Host 'Next steps:'
    Write-Host '  ringbearer install'
    Write-Host '  ringbearer connect claude   # and/or: ringbearer connect codex'
}
