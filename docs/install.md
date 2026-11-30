# Installing ringbearer

Install the binary, then register it to start at logon. To add servers and connect clients afterwards, see [Configuration](configuration.md) and [Connecting clients](clients.md). Back to the [README](../README.md).

## Install the binary

**Linux / macOS** (installs into `~/.local/bin`, no sudo, checks the SHA-256 checksum):

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.sh | sh
```

Set `RINGBEARER_INSTALL_DIR` to install somewhere else. If `ringbearer` is not found afterwards, add `~/.local/bin` to your `PATH` (the script tells you how).

**Windows** (PowerShell 5.1 or later; installs into `%LOCALAPPDATA%\Programs\ringbearer` and adds it to your user `Path`, no admin):

```powershell
irm https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.ps1 | iex
```

**Windows with [Scoop](https://scoop.sh)** (the manifest is [bucket/ringbearer.json](../bucket/ringbearer.json) in this repository; Scoop checks the SHA-256):

```powershell
scoop bucket add ringbearer https://github.com/Unax2710/ringbearer
scoop install ringbearer/ringbearer
```

Then continue with [Start it at logon](#start-it-at-logon). Scoop does not replace a running program, so quit Claude Desktop first if it uses the bridge, and update with `ringbearer uninstall`, `scoop update ringbearer`, then `ringbearer install` with your flags (config and logs are kept), not with `ringbearer update`. Run `ringbearer uninstall` before `scoop uninstall ringbearer` too, or the scheduled task stays behind.

**A release candidate** (or any given release): the scripts install the latest stable release by default, which does not include pre-releases. Name the version instead (with or without the `v`):

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.sh | RINGBEARER_VERSION=v0.1.0-rc2 sh
```

```powershell
& { $env:RINGBEARER_VERSION = 'v0.1.0-rc2'; try { irm https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.ps1 | iex } finally { Remove-Item Env:RINGBEARER_VERSION } }
```

The PowerShell form removes the variable afterwards, so a later run of the script in that session installs the latest stable release again.

**Managed or corporate machines: install by hand from the release archive** (recommended there). Security software (EDR, antivirus) often flags a script piped from the internet into a shell. Instead, download the archive for your OS and architecture and `checksums.txt` from the [releases page](https://github.com/Unax2710/ringbearer/releases), check the SHA-256 (`sha256sum -c checksums.txt --ignore-missing`, `shasum -a 256` on macOS, `Get-FileHash` on Windows), extract `ringbearer` (`ringbearer.exe`) into a folder on your `PATH`, such as `~/.local/bin` or `%LOCALAPPDATA%\Programs\ringbearer`, and continue with [Start it at logon](#start-it-at-logon). How to check the checksum and the build attestation: [Verifying downloads and code signing](security-model.md#verifying-downloads-and-code-signing).

**With Go 1.27+**:

```sh
go install github.com/Unax2710/ringbearer@latest
```

Note: on Windows this builds a console program (a console window at each logon); prefer `install.ps1` there.

**Release archives** (linux, darwin, windows; amd64 and arm64; with `checksums.txt`) are on the [releases page](https://github.com/Unax2710/ringbearer/releases).

The install scripts only copy the binary: the next steps are separate commands.

## Start it at logon

```sh
ringbearer install
```

This registers ringbearer for the **current user** and starts it right away. On every OS, the service runs a built-in supervisor (`run --supervise`), which starts the relay and restarts it within about 1 s if it crashes:

| OS | Mechanism | Restart if the supervisor itself exits |
|---|---|---|
| Linux | systemd user unit `~/.config/systemd/user/ringbearer.service` | `Restart=on-failure` after 5 s, at most 5 times in 5 min |
| macOS | LaunchAgent `~/Library/LaunchAgents/io.github.ringbearer.plist` | `KeepAlive` on a failed exit (launchd waits at least 10 s between starts) |
| Windows | Scheduled task `ringbearer` (Task Scheduler, current user, at logon) | not before the next logon or `ringbearer install` |

`install` prints the dashboard URL and the config and log paths, then checks that the relay answers.

On Windows, the supervisor is started by Task Scheduler, not by the terminal that ran `install`, so closing that terminal does not stop it. If the supervisor itself is killed, nothing restarts it: it comes back at the next logon, or right away with `ringbearer install`. `ringbearer status` says when the task is disabled.

**Crash or stop:** the supervisor restarts the relay only when it stopped by itself: a crash, or its own error such as a port already taken (exit codes 2 and 3). When another program stops it (Task Manager, `taskkill`, `kill`, security software), the relay is not restarted: fighting a kill by security software is what gets a program quarantined. The supervisor then writes "relay stopped by another program: not restarted" in `watch.log` and exits with code 0, which systemd and launchd leave alone. It is the same when the relay can no longer start (exe deleted or quarantined). To bring it back: sign out and in, or run `ringbearer install` again with the same flags.

A relay that keeps crashing (three times or more in a row, for example a config error at startup) is restarted after a growing delay, up to 1 min, instead of every second; `watch.log` says so ("relay exited N times in a row, next attempt in X"). Five minutes up starts the count over.

**Corporate machines:** security software (EDR, antivirus) may flag or quarantine a program that starts at logon, unsigned ones more so. Prefer the manual install from the release archive (see [Install the binary](#install-the-binary)) to building it on that machine, and check its attestation; ringbearer never restarts a relay that another program stopped. If you can, ask your IT team to allow `ringbearer.exe`.

- Re-running `install` replaces the registered flags: pass the full set each time (a flag left out goes back to its default).
- Headless Linux: `loginctl enable-linger $USER` so it starts without a login session. No systemd (some WSL setups, containers): run `ringbearer run --supervise` from your session startup.
- To run in the foreground without installing: `ringbearer run` (or just `ringbearer`).

All flags of `install` are listed in [Commands and flags](configuration.md#commands-and-flags).

## Updating

`ringbearer update` (see [Commands and flags](configuration.md#commands-and-flags)). It keeps the registered flags. You can also replace the binary yourself with the install scripts. On Windows, run `schtasks /End /TN ringbearer` first (the script refuses to overwrite a running `ringbearer.exe`) and `schtasks /Run /TN ringbearer` after; with either way, quit Claude Desktop first if it uses the bridge, since each bridge runs from the same `ringbearer.exe`; on Linux and macOS, run `ringbearer install` again with all the flags it was installed with (`ringbearer status` shows them). Coming from 0.1.0-rc1, run `ringbearer install` again in any case: the autostart changed (see [CHANGELOG.md](../CHANGELOG.md)).

Installed with Scoop: see the Scoop paragraph in [Install the binary](#install-the-binary).

## Uninstalling

1. `ringbearer connect claude -remove`, `ringbearer connect codex -remove` and `ringbearer connect desktop -remove` (do this first: `connect` reads the installed relay's settings);
2. `ringbearer uninstall`;
3. delete the binary, and if you want, the config and logs folders (paths shown by `ringbearer status`). On Windows, also remove `%LOCALAPPDATA%\Programs\ringbearer` from your user `Path` if `install.ps1` added it.
