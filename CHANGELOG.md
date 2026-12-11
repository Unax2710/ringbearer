# Changelog

All notable changes to ringbearer. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project uses [Semantic Versioning](https://semver.org/).

## [Unreleased]

## [0.14.0] - 2026-12-11

### Added

- Intent per call: every tool in `tools/list` gets an optional `intent` argument (last in its properties), asking the model why it calls the tool. The relay removes it from the `tools/call` before the server sees it, and keeps its first 200 characters in the calls history as `intent`. The Activity list has an Intent column, the tool detail of the Analysis lists the intents of the tool's calls, and each group of the Errors view lists those of its failures. On by default; `"intent": "off"` on a server turns it off, `"intentExclude"` leaves some of its tools out, neither restarts the server. A tool that already has an `intent` argument keeps its own. `argsHash` is computed without it, so calls that differ only by their intent are still duplicates.

## [0.13.0] - 2026-12-11

### Added

- `callTimeout` on a server (default `6m`, `"0"` for no limit): a `tools/call` with no answer by then is cancelled on the server and answered with an `isError` result naming the server and the delay. Changing it does not restart the server.

### Changed

- A `tools/call` whose server stops during the call, or is stopped (maintenance) or not ready when it arrives, now gets an `isError` result with the same text instead of a JSON-RPC error, so the agent reads it as a tool failure. Other methods keep their JSON-RPC errors.

## [0.12.0] - 2026-12-09

### Added

- `optimize` on a server: `compact` (a JSON text sent without its spaces) and `dropEmpty` (keys at `null`, `""`, `[]` or `{}` removed, read-only tools only) on successful `tools/call` text responses, each `off`, `observe` or `on`; absent is `observe`, which only measures. Changing them does not restart the server.
- `spill`, the third `optimize` rule: a read-only tool's text over `spillBytes` (default 20,000 bytes) is written whole to a `0600` file in `spill/` of the logs folder, deleted after 7 days, and a local client gets its first 2,000 bytes and the file's path. Never with `structuredContent` or for a client that is not on the relay's machine.
- `GET /admin/analysis/gains`: per rule and per tool, the responses and bytes the rules changed (`applied`) or would have (`observed`), from the calls history.
- Dashboard **Gains** (`#gains`): for each rule, the bytes saved and the bytes it would save if turned on (with % and estimated size), the top tools, and the change against the previous period. The Add / Edit server form has the three `optimize` choices and `spillBytes`.

## [0.11.1] - 2026-12-07

### Fixed

- `instructions`: when the server's own instructions end with a newline, the config text now follows after one blank line, not two.
- Saving a server from the dashboard no longer restarts it when the only change is an empty `"env": {}` or `"args": []` written by hand, which the dashboard drops.

## [0.11.0] - 2026-12-07

### Added

- `instructions` on a server (at most 2,000 characters, trimmed): text the relay appends after the server's own instructions in `initialize` (and `server/discover`), or serves alone when the server has none. A change to `instructions` only does not restart the server; new sessions get the new text, open sessions keep the old one. The Add / Edit form has the field, with a character counter (#92).
- Dashboard **Analysis**: the heaviest `tools/call` responses of the period across all servers (server, tool, client, time, size delivered), and the share of the size delivered by tool (top 5). Cancelled and replayed calls are left out; `tools/list` stays apart.

### Fixed

- A server whose process lives but no longer answers is now detected: when a request has waited more than 60 s with no output from the server, the relay sends it a `ping`; with no answer within 10 s it stops the server, logs a `hung` event and restarts it (read-only calls are replayed as after a crash).
- The bridge's notification stream (GET) retried every second without end and without a log: it now waits from 1 s up to 30 s between tries, back to 1 s once the stream delivers again, and logs one line when it fails (with the HTTP status) and one when it is restored.

## [0.10.0] - 2026-12-03

### Added

- `GET /admin/status` reports the relay's `version`, and `sessions` (open sessions) next to `calls` and `errors` for each client of each server.
- The dashboard opens on an **Overview**: servers running and sleeping, sessions and the clients seen, calls, error rate and tool-call latency (each tool's p90, weighted by its calls) over 24 hours, 7 or 30 days with the change against the previous period, calls per hour or per day, the RAM the shared servers save (an estimate), the server cards and the live calls. One view per sidebar entry (Overview, Servers, Activity, Analysis, Clients, Logs, Settings), each with its own address (`#overview`, `#servers`, … and `#errors` for the Errors view); back and forward follow them.
- Dashboard search (Ctrl K) across servers, tools and clients; a health pill; a light / dark / system theme switch; the dashboard in English, French, German and Spanish (browser language by default, `?lang=en|fr|de|es` for one page). Both choices are kept in the browser.
- Dashboard views of their own: **Clients** (the clients seen with their calls and newest call, and the snippets for Claude Code, Codex, Claude Desktop, Cursor and VS Code), **Logs** (`relay.log` and each server's log, colored by level, following the end) and **Settings** (address, config file, editing allowed or not, version, servers, theme, language, token). `#servers/add` opens the Add server form.

### Changed

- Dashboard **Servers**: filters by state, an Add server card, and server cards with Restart (Wake for a sleeping server, Start for a stopped one), Stop, Logs and a menu for Edit and Remove; uptime, CPU (with its 5-minute history), idle timeout, restarts and requests in flight moved to the details panel. **Activity** has client chips, Errors only and Pause. **Analysis** uses segments for its period and for Overview, Compare, Cleanup and Errors, and its overview adds the never-used tools, the slowest tools (p90) and the failing tools; the replays of the period, with their change, show under the Calls card. The Add / Edit form is a side drawer.

## [0.9.0] - 2026-12-02

### Added

- An **Errors** view in the Analysis tab, next to Compare periods and Cleanup: failed calls, repeated attempts and calls without a kept message, the failures grouped by tool and normalized message (kind, first and last time, callers, argument names) and the repeated attempts, newest first. A call without a kept message shows as such, never as no error.
- `GET /admin/analysis/errors`, which serves it: `period`, or `from` and `to`, as `GET /admin/analysis`, plus `client` and `within` (seconds from 1 to 3600, default 60). The failed calls are grouped by server, tool and normalized message, with a kind (invalid argument, guard refusal, timeout, cancelled, crash, other, or unknown when no message was kept), callers, and repeated attempts (the same tool failing again within `within` seconds in the same session, or from the same client when there is no session).
- A failed tool call records its argument names (never their values) as `argNames`; older history lines are read as before.

### Changed

- The dashboard is redesigned: a sidebar for the views and the relay tools (it folds into a bar on narrow screens), the relay figures as cards, rounded cards with an indigo to cyan accent, gradient sparklines and charts, switches for on/off settings, side sheets for adding, editing and connecting. Light and dark follow the system theme. Accessibility: the tabs work with the arrow keys and announce their orientation, focus comes back where it was after a view, a sort or a detail, every control works from the keyboard, and text contrast meets WCAG AA in both themes. Same features.
- "Tokens" is now **Size delivered** (response bytes / 4: what the servers sent back, not what the model consumes), with tool calls (`tools/call`) and tool lists (`tools/list`) apart in the Analysis tab. Rows that are not tool calls show a dash in the size columns.
- `GET /admin/analysis` and `GET /admin/analysis/tool` add `callBytes` and `listBytes` (the `tools/call` and `tools/list` responses) next to `bytes` in `totals`, `prev` and each bucket. In the tools of `/admin/analysis`, `avgBytes` and `maxBytes` now count `tools/call` responses only (0 for other methods).
- The README is redesigned to match the dashboard: a banner, feature cards, a RAM comparison, an architecture diagram (SVG files in `docs/assets/`), collapsible install variants and a documentation table. The content is unchanged.

## [0.8.0] - 2026-12-02

### Added

- An **Analysis** tab in the dashboard, built from the calls history: an overview (calls, error rate, tokens and replays against the previous period, a chart per hour or day with relay events), a tools table (usual and slowest times, tokens, errors) and a detail per tool (error messages, callers, repeated calls, heaviest responses). It is served by `GET /admin/analysis` and `GET /admin/analysis/tool` and computed only when the tab is opened.

- A **Compare periods** view in the Analysis tab: two date ranges (by default the last 7 days against the 7 before), tool by tool, with calls, error rate, usual time, average tokens and the change. `GET /admin/analysis` accepts `from` and `to` dates instead of `period`, and every answer has a `covered` field.

- A **Cleanup** view in the Analysis tab: per server, the tools never called, the size of the tool list, `tools/list` requests answered from the cache, and wakes with their wait. It is served by `GET /admin/analysis/cleanup`.

## [0.7.0] - 2026-12-02

### Added

- The activity shows the size of each response as estimated tokens (about bytes / 4), with the size in KB on hover.
- The activity shows the start of the error message (200 characters at most) of a failed call on hover of its status (none when the error or result exceeds 64 KB). It is the only part of a call's content ever kept, and it may quote a value.
- Calls record a hashed session id (never the real one), whether a list was served from the cache while the server slept, and how long the call that woke a sleeping server waited.
- The calls history also holds `argsHash` on tool calls up to 64 KB of params, a salted hash of the arguments to spot repeated calls (salt in `calls.salt`, never the arguments).
- The calls history is kept as one file per day, `calls-YYYY-MM-DD.jsonl`, for 45 days by default (`-history-days`, passed on by `install`), instead of `calls.jsonl` (5 MB) and `calls.jsonl.1`. Older files are deleted at start and daily, a day file stops at 64 MB, and the first start moves an existing `calls.jsonl` into day files.
- The history files also record events (`relay start`, `start`, `ready`, `crash`, `restart`, `stop`, `wake`, `config`) and the tool names each server offers (never their descriptions).
- A **Clear history** button in the dashboard's Activity section (`POST /admin/history/clear`) deletes the history files and empties the list.

## [0.6.0] - 2026-12-02

### Added

- A call of a read-only tool (`readOnlyHint: true` in the server's `tools/list`) that was in flight when its server crashed is replayed once on the restarted server, so the client gets its answer instead of an error and does not have to ask again. The failed attempt shows as `replayed` in the activity and in `relay.log`. Any other request is still never replayed, since it may already have had an effect.
- The calls history survives a relay restart: every call (time, client, server, tool, duration, status, never arguments or results) is also appended to `calls.jsonl` in the logs folder (5 MB, then `calls.jsonl.1`), and the relay reloads the last 500 at start, so the dashboard and `/admin/calls` show them again. Until now a restart (logon, update, crash) wiped it.

## [0.5.0] - 2026-11-30

### Removed

- macOS support: 0.4.0 is the last release with macOS archives. `install.sh` now stops with a clear message on macOS.

### Fixed

- An enabled entry without a `command` in `relay.json` (for example a Claude Desktop entry with only a `url`) was restarted forever, with a line in `relay.log` at every try. It is now skipped at load with one clear line, like the other invalid entries.
- A server name in `relay.json` that contains `/` or `\`, or is `.` or `..`, put its log outside the logs folder or in a folder that does not exist, and the server's error output was lost without a trace. Such an entry is now skipped at load with a clear line in `relay.log`: rename it.
- Linux: the default `relay.json`, the log files, `supervisor.pid` and the folders ringbearer creates were readable by every local user, and `relay.json` may hold secrets in `env`. They are now created readable by you only (`0600` files, `0700` folders). Existing files and folders keep their permissions: run `chmod 600` on `relay.json` and the logs to tighten them.
- Windows: after a supervisor ended without removing its `supervisor.pid`, `ringbearer install` (or `uninstall`) could kill, with its whole process tree, a `ringbearer bridge` started by Claude Desktop that had got the same process id. Only a process that was already running when the pid file was written is now stopped.
- A server whose `env` sets `PATH` (as entries imported from Claude Desktop often do) now finds its command in that `PATH`, not only in the relay's. Under systemd or launchd, where the relay's `PATH` is short, such a server failed with "executable file not found".
- A sleeping server (`idleTimeout`) whose definition changed no longer introduces itself to new sessions with the previous server's name, capabilities and instructions: their `initialize` (or `server/discover`) now starts the new command and returns its own answer.
- A slow client whose notification stream is full no longer loses a `tools/list_changed` (or `prompts`, `resources`) that comes after a burst of log messages: it is kept and sent as soon as the stream has room, so the client does not keep a stale list. Other notifications are still dropped in that case.
- The relay's answer to a request from a server (a `ping`) can no longer reach a restarted instance of that server, which could take it for the answer to one of its own requests.
- Removing a server from the config now closes its open notification streams (Streamable HTTP GET, legacy SSE, 2026-07-28 `subscriptions/listen`): their clients reconnect and learn the server is gone, instead of staying attached to it until they disconnect.
- Streamable HTTP: a second GET stream on a session now replaces the first one, which ends. The first stream used to stay open but receive nothing once the second one had ended.

## [0.4.0] - 2026-11-30

### Changed

- Documentation: the README is now a short landing page; the details moved to `docs/` (install, clients, configuration, security model, FAQ, development). New `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, issue and pull request templates.

### Fixed

- Windows: when a server could not be put in its Job Object, Stop, Restart and the idle stop left it running and the server stuck until the relay restarted. The relay now kills the process directly in that case (its own children are not reached, as when Job Objects are unavailable).
- A server that answers `initialize` with a result that is not an object (`"result": null`, a string...) no longer crashes the whole relay when a legacy SSE client (2024-11-05, 2025-03-26) initializes: the reply is refused like a failed start, and the server is restarted.
- A Streamable HTTP client that asks for a known older protocol version (2024-11-05, 2025-03-26, 2025-06-18) now gets that version back in the `initialize` reply, as on the legacy SSE endpoint, instead of the shared child's version. Legacy SSE clients in 2025-06-18 get theirs too.
- A server removed or disabled in the config no longer leaks its supervisor goroutine and its open log file (on Windows, the open file blocked the log rotation). Re-enabling it starts a fresh server.
- Two config reloads at once (the file watcher and a dashboard save) can no longer apply an older read of `relay.json` last.
- Streamable HTTP: a request cancelled by the client (`notifications/cancelled`) to a server that honors the cancellation stayed in flight forever, which blocked the idle stop. It is now released on every transport, and its POST ends (202 for a JSON-only client).
- Streamable HTTP: sessions were only removed by a `DELETE`, so memory grew and the dashboard's session count drifted. A session with no GET stream open and no request in flight now expires after 30 minutes unused; its client gets 404 and opens a new one, as the MCP spec provides.
- A server that sent a request (e.g. `ping`) while its stdin was full could deadlock with the relay: the answer was written from the loop that reads the server's output. Answers are now written outside that loop.

## [0.3.0] - 2026-11-30

### Added

- Scoop bucket in this repository (`scoop bucket add ringbearer https://github.com/Unax2710/ringbearer`). Part of #23.
- README: a measured RAM example and a dashboard screenshot.

### Changed

- A server disabled in `relay.json` (`"enabled": false`) now answers on `/servers/<name>/mcp` as an MCP server with no tools, instead of 404. Codex, VS Code, Cursor and Claude Desktop (through `ringbearer bridge`) show it connected and empty instead of failed, and nothing of it reaches the model. Disabling a running server sends its clients a list_changed, so they re-list and get nothing. After enabling it again, reconnect the server in the client (`/mcp` in Claude Code) or restart the client to get its tools back. A name not in `relay.json` still answers 404; the legacy `/sse` endpoint of a disabled server too. Part of #27.

## [0.2.0] - 2026-11-30

### Changed

- The supervisor restarts the relay only after a crash or the relay's own error (exit codes 2 and 3). A relay stopped by another program (Task Manager, `taskkill`, `kill`, security software) or that can no longer start is not restarted: the supervisor logs why and exits with code 0. Bringing back what security software stopped is what gets a program quarantined. To start it again: sign out and in, or `ringbearer install`.
- macOS: the launch agent restarts the supervisor only after a failed exit (`KeepAlive` `SuccessfulExit` false). `ringbearer update` now rewrites the agent with its registered command, so an upgraded install gets this setting too.
- Linux: a relay killed by the kernel's out-of-memory killer (SIGKILL) counts as stopped by another program and is not restarted.

### Added

- `-sync-claude`: disabling a server in the dashboard (or in `relay.json`) adds its relay URL to Claude Code's `deniedMcpServers`, so it is hidden in every project instead of showing as failed; enabling it removes the entry. Off by default.
- CI: the install smoke tests cover the kill scenario and Disable/Enable with `-sync-claude`, upload their logs as artifacts, and can be run on demand (`workflow_dispatch`). README: testing rule for contributors (CI only, never on a managed work machine).

### Upgrading

- Windows: end the task, replace the exe, run `ringbearer install` again with your flags (add `-sync-claude` if you want it).
- Linux and macOS: `ringbearer update`, or `ringbearer install` again with your flags.

## [0.1.0] - 2026-11-29

First public release: same program as 0.1.0-rc2.

### Added

- Build provenance: every release archive and `checksums.txt` carries a GitHub artifact attestation (`gh attestation verify <file> --repo Unax2710/ringbearer`).

## [0.1.0-rc2] - 2026-11-29

### Upgrading from an earlier pre-release build

If you installed an earlier pre-release build, run `ringbearer install` again (with the flags you installed with; `ringbearer status` shows them) after replacing the binary. The autostart changed on every OS: on Windows a scheduled task replaces the `HKCU\...\Run` value, which install removes; on Linux and macOS the systemd unit and the launchd agent now start the supervisor. Without a new `install`, the old registration keeps running the old way.

### Added

- `ringbearer update`: downloads a release from GitHub, checks it against `checksums.txt` and never runs it before it is in place. On Linux and macOS it replaces the binary (the previous one is kept as `ringbearer.old`), restarts the autostart (on Linux after `systemctl --user reset-failed`, as `install` does, so that a unit that hit its start limit restarts too) and checks that the new version answers; on Windows it prints the commands that finish the swap, and those that put the previous version back.
- Claude Desktop: `ringbearer bridge <server>` (a stdio to Streamable HTTP bridge), `ringbearer connect desktop` and `ringbearer import desktop`.
- Activity per client: the dashboard lists recent calls with the client that made them (Claude Code, Codex...), also at `/admin/calls`.
- Legacy HTTP+SSE transport at `/servers/<name>/sse`, for clients that still use that older transport.
- Dashboard: a Connect a client panel with ready-to-paste snippets for common clients, and the Total RAM of the relay and every running MCP server.
- `/admin/status` reports the `port` the relay listens on (the dashboard uses it to recognize a reverse proxy).
- Every response carries a `Ringbearer-Version` header.
- Install scripts: `RINGBEARER_VERSION` installs a given release (release candidates included), and they print the installed version.
- Windows binaries carry version information (product name and version).
- `CHANGELOG.md` and `CODE_SIGNING_POLICY.md`.

### Changed

- Windows autostart: a per-user scheduled task started at logon, instead of the Run registry value.
- A supervisor (`run --supervise`) runs the relay on every OS and restarts it with a backoff; the service manager only restarts a supervisor that died.
- `install` reports success only when the relay answers with its own version, not when an older relay still holds the port.
- `connect` infers that a token is needed only from a 401 that carries the `Ringbearer-Version` header, so that another program on the port is not mistaken for ringbearer.

### Security

- The bridge refuses to send a token over plain HTTP to another machine: every connection is checked, and only loopback and this machine's own addresses are allowed.
- `update` and the install scripts never run the downloaded binary; the Windows task XML is written in the logs folder and removed after use, and the old Run value is handled through the registry API.
- The config API refuses to overwrite `relay.json` when it changed since it was read (HTTP 409).
- Per-method call counters are capped, and the SSE transport limits concurrent requests per session.

[Unreleased]: https://github.com/Unax2710/ringbearer/compare/v0.14.0...HEAD
[0.14.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.14.0
[0.13.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.13.0
[0.12.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.12.0
[0.11.1]: https://github.com/Unax2710/ringbearer/releases/tag/v0.11.1
[0.11.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.11.0
[0.10.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.10.0
[0.9.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.9.0
[0.8.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.8.0
[0.7.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.7.0
[0.6.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.6.0
[0.5.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.5.0
[0.4.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.4.0
[0.3.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.3.0
[0.2.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.2.0
[0.1.0]: https://github.com/Unax2710/ringbearer/releases/tag/v0.1.0
[0.1.0-rc2]: https://github.com/Unax2710/ringbearer/releases/tag/v0.1.0-rc2
