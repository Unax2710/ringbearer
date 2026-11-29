# Changelog

All notable changes to ringbearer. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses [Semantic Versioning](https://semver.org/).

## [0.1.0-rc2]

### Upgrading from 0.1.0-rc1

Run `ringbearer install` again (with the flags you installed with; `ringbearer status` shows them) after replacing the binary. The autostart changed on every OS: on Windows a scheduled task replaces the `HKCU\...\Run` value, which install removes; on Linux and macOS the systemd unit and the launchd agent now start the supervisor. Without a new `install`, rc1's registration keeps running the old way.

### Added

- `ringbearer update`: downloads a release from GitHub, checks it against `checksums.txt` and never runs it before it is in place. On Linux and macOS it replaces the binary (the previous one is kept as `ringbearer.old`), restarts the autostart and checks that it answers; on Windows it prints the commands that finish the swap.
- Claude Desktop: `ringbearer bridge <server>` (a stdio to Streamable HTTP bridge), `ringbearer connect desktop` and `ringbearer import desktop`.
- Activity per client: the dashboard lists recent calls with the client that made them (Claude Code, Codex...), also at `/admin/calls`.
- Legacy HTTP+SSE transport at `/servers/<name>/sse`, for clients that still use that older transport.
- Dashboard: a Connect a client panel with ready-to-paste snippets for common clients, and the Total RAM of the relay and every running MCP server.
- Install scripts: `RINGBEARER_VERSION` installs a given release (release candidates included), and they print the installed version.
- `CHANGELOG.md`.

### Changed

- Windows autostart: a per-user scheduled task started at logon, instead of the Run registry value.
- A supervisor (`run --supervise`) runs the relay on every OS and restarts it with a backoff; the service manager only restarts a supervisor that died.

### Security

- `connect` infers that a token is needed only from a 401 that carries ringbearer's `Ringbearer-Version` header, which every response now has.
- The bridge refuses to send a token over plain HTTP to another machine (loopback and this machine's own addresses are allowed).
- `update` and the install scripts never run the downloaded binary; the Windows task XML is written in the logs folder and removed after use, and the old Run value is handled through the registry API.
- The config API refuses to overwrite `relay.json` when it changed since it was read (HTTP 409).
- Per-method call counters are capped, and the SSE transport limits concurrent requests per session.

[0.1.0-rc2]: https://github.com/Unax2710/ringbearer/releases/tag/v0.1.0-rc2
