# ringbearer

**One MCP to rule them all.** A small relay that runs one shared copy of each of your stdio MCP servers and serves it to every client session over Streamable HTTP.

If you run several Claude Code or Codex sessions, each session usually starts its own copy of every MCP server. Five sessions and six servers means thirty processes. ringbearer replaces that with one process per server.

**An example** (one Windows machine, measured on 2026-11-30; an example, not a benchmark): four stdio servers behind the relay. One awake copy of each uses about 107 MB (Azure DevOps), 82–95 MB (a filesystem server for an Obsidian vault), 58–71 MB (a private .NET database server) and 65 MB (Freshservice, .NET): about 320 MB for the set. The relay itself uses 13–24 MB. Clients connected at the same time: several Claude Code sessions, Claude Desktop (chat and agent mode) and Codex. Without the relay, every client session starts its own copy of every server, so five sessions would need about 5 × 320 MB ≈ 1.6 GB, against about 320 MB plus the relay. With `idleTimeout` set to `15m`, a server nobody calls is stopped (0 MB) until the next call, which waits for it to start (see [Saving RAM](#saving-ram)).

- **One copy per server, shared by every session** (Claude Code, Codex, or any MCP client that speaks Streamable HTTP), at `http://127.0.0.1:8802/servers/<name>/mcp`. Claude Desktop, which only runs stdio servers, reaches the same copies through a small built-in bridge.
- **Crashed servers restart by themselves** (with a backoff from 1 s to 1 min), without touching the other servers. Client sessions stay open across the restart.
- **Idle servers can sleep**: with `idleTimeout`, a server starts on first use and stops after a quiet period.
- **A dashboard** shows state, RAM, CPU, logs and who calls what (per client), and lets you start, stop, restart, add and edit servers.
- **A single static binary** with no runtime dependencies, for Windows, macOS and Linux. It installs as a per-user autostart (no admin rights).

![ringbearer dashboard: server card with sessions, calls, RAM and CPU, and the live activity list per client](docs/dashboard.png)

*The dashboard during a CI run: one test server, called by test clients built on the official TypeScript and Python MCP SDKs.*

## How it works

```
 Claude Code ----+
 Claude Code ----+   HTTP    +-------------------------------+  stdio   +---------------------+
 Codex ----------+---------->| ringbearer     127.0.0.1:8802 |--------->| filesystem (1 copy) |
 Claude Desktop  |           |  /servers/<name>/mcp          |--------->| postgres   (1 copy) |
   > bridge -----+           |  /         dashboard          |--------->| fetch      (1 copy) |
                             |  /admin/*  admin API          |          +---------------------+
                             +-------------------------------+
```

- Each server in the config gets one child process, started with its `command`, `args` and `env`.
- The child is initialized once, with the first client's `initialize` parameters. Later sessions get the cached result, and their requests are multiplexed onto the same child: ringbearer rewrites request ids and progress tokens so sessions never see each other's traffic.
- ringbearer relays raw JSON-RPC and has no MCP SDK inside. It only touches ids, progress tokens and `initialize`. Methods it does not know, extensions and new capabilities pass through unchanged. For example, the MCP skills extension (`skills/list`, `skills/get`) reaches the server; whether a client shows or uses those skills is up to the client.
- Clients on protocol revisions **2025-06-18**, **2025-11-25** and **2026-07-28** can be connected at the same time, and on **2024-11-05** and **2025-03-26** through the legacy SSE endpoint (`/sse`, see [Works with](#works-with)). Children always stay on 2025-11-25. For 2026-07-28 clients (no `initialize`, no session), the relay answers `server/discover` and `subscriptions/listen` itself and forwards everything else. In our tests (2026-11), Claude Code 2.1.332 used the 2026-07-28 path and Codex 0.172.0 the `initialize` path (including `skills/list`), both through the same relay.
- Each server's stderr goes to its own log file. Relay events (starts, exits, restarts, config changes) go to `relay.log`.

## Quick start

### 1. Install the binary

**Linux / macOS** (installs into `~/.local/bin`, no sudo, checks the SHA-256 checksum):

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.sh | sh
```

Set `RINGBEARER_INSTALL_DIR` to install somewhere else. If `ringbearer` is not found afterwards, add `~/.local/bin` to your `PATH` (the script tells you how).

**Windows** (PowerShell 5.1 or later; installs into `%LOCALAPPDATA%\Programs\ringbearer` and adds it to your user `Path`, no admin):

```powershell
irm https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.ps1 | iex
```

**Windows with [Scoop](https://scoop.sh)** (the manifest is [bucket/ringbearer.json](bucket/ringbearer.json) in this repository; Scoop checks the SHA-256):

```powershell
scoop bucket add ringbearer https://github.com/Unax2710/ringbearer
scoop install ringbearer/ringbearer
```

Then continue with step 2. Scoop does not replace a running program, so quit Claude Desktop first if it uses the bridge, and update with `ringbearer uninstall`, `scoop update ringbearer`, then `ringbearer install` with your flags (config and logs are kept), not with `ringbearer update`. Run `ringbearer uninstall` before `scoop uninstall ringbearer` too, or the scheduled task stays behind.

**A release candidate** (or any given release): the scripts install the latest stable release by default, which does not include pre-releases. Name the version instead (with or without the `v`):

```sh
curl --proto '=https' --tlsv1.2 -fsSL https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.sh | RINGBEARER_VERSION=v0.1.0-rc2 sh
```

```powershell
& { $env:RINGBEARER_VERSION = 'v0.1.0-rc2'; try { irm https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.ps1 | iex } finally { Remove-Item Env:RINGBEARER_VERSION } }
```

The PowerShell form removes the variable afterwards, so a later run of the script in that session installs the latest stable release again.

**Managed or corporate machines: install by hand from the release archive** (recommended there). Security software (EDR, antivirus) often flags a script piped from the internet into a shell. Instead, download the archive for your OS and architecture and `checksums.txt` from the [releases page](https://github.com/Unax2710/ringbearer/releases), check the SHA-256 (`sha256sum -c checksums.txt --ignore-missing`, `shasum -a 256` on macOS, `Get-FileHash` on Windows), extract `ringbearer` (`ringbearer.exe`) into a folder on your `PATH`, such as `~/.local/bin` or `%LOCALAPPDATA%\Programs\ringbearer`, and continue with step 2.

**With Go 1.27+**:

```sh
go install github.com/Unax2710/ringbearer@latest
```

Note: on Windows this builds a console program (a console window at each logon); prefer `install.ps1` there.

**Release archives** (linux, darwin, windows; amd64 and arm64; with `checksums.txt`) are on the [releases page](https://github.com/Unax2710/ringbearer/releases).

The install scripts only copy the binary: the next steps are separate commands.

### 2. Start it at logon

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

**Corporate machines:** security software (EDR, antivirus) may flag or quarantine a program that starts at logon, unsigned ones more so. Prefer the manual install from the release archive (see step 1) to building it on that machine, and check its attestation; ringbearer never restarts a relay that another program stopped. If you can, ask your IT team to allow `ringbearer.exe`.

- Re-running `install` replaces the registered flags: pass the full set each time (a flag left out goes back to its default).
- Headless Linux: `loginctl enable-linger $USER` so it starts without a login session. No systemd (some WSL setups, containers): run `ringbearer run --supervise` from your session startup.
- To run in the foreground without installing: `ringbearer run` (or just `ringbearer`).

### 3. Add your servers

Either open the dashboard at <http://127.0.0.1:8802/> and press **Add server**, or edit `relay.json` (path printed by `install`; see [Configuration](#configuration)). The relay picks up changes within a few seconds. A minimal config:

```json
{
  "mcpServers": {
    "fetch": { "command": "uvx", "args": ["mcp-server-fetch"] }
  }
}
```

### 4. Point your clients at it

```sh
ringbearer connect claude
ringbearer connect codex
```

`connect` registers every enabled server in the client, at user scope, through the client's own CLI (`claude mcp add --transport http -s user ...`, `codex mcp add ... --url ...`). It never edits the clients' config files. It reads the address, TLS and token settings from the installed relay (or uses the defaults if none is installed). A relay installed without a token flag that still asks for a token (it got `RINGBEARER_TOKEN` from its environment, for example set with `setx` on Windows) is registered with `RINGBEARER_TOKEN`. Servers already registered with the same URL and token variable are skipped.

| Option | Effect |
|---|---|
| `-only a,b` | only these servers |
| `-remove` | unregister the entries instead |
| `-dry-run` | print the commands without running them |

If the client's CLI is not on your `PATH`, `connect` prints the commands for you to run yourself.

Then restart your Claude Code / Codex session, and check with `claude mcp list` / `codex mcp list`.

`connect claude` replaces a user-scope Claude Code entry that has the same name as a ringbearer server (it prints a notice, but does not ask). If you already have such an entry, copy its command and env into `relay.json` first (try `-dry-run` to see what will change).

Remove the per-session copies of these servers from your client config, or you will still have them running alongside the shared ones.

### 5. Claude Desktop

Claude Desktop only launches local stdio servers: it ignores a `url` entry in `claude_desktop_config.json`, and its custom connectors go through Anthropic's cloud, which cannot reach `127.0.0.1`. So it normally runs its own copy of every server. Instead, it can run `ringbearer bridge <name>`, a small process that forwards stdio to the shared server in the relay.

To get the same servers everywhere, each running once, first quit Claude Desktop completely (from the tray or menu bar: closing the window is not enough), since it may rewrite its config file while running. Then:

```sh
ringbearer import desktop    # copy Desktop's own stdio servers into relay.json
ringbearer connect desktop   # point Desktop's entries at the relay
ringbearer connect claude    # and/or: ringbearer connect codex
```

Then start Claude Desktop again. The config file is `%APPDATA%\Claude\claude_desktop_config.json` on Windows, `~/Library/Application Support/Claude/` on macOS and `~/.config/Claude/` on Linux.

- `import desktop` adds each stdio entry of the Desktop file whose name `relay.json` does not have yet (same checks, `.bak` and atomic write as the dashboard). It skips `url` entries, entries that are already bridges, and names already in the relay, and says why for each. It never changes the Desktop file. `env` values are copied as they are: move secrets to `${VAR}` afterwards if you prefer. It is refused when the relay runs with `-read-only-config`.
- `connect desktop` sets `mcpServers.<name>` to `{"command": "<path of ringbearer>", "args": ["bridge", ..., "<name>"]}` for each enabled server, with the relay's `-addr`, `-tls-cert` and `-token-file` when they are not the defaults. The path is that of the installed relay. Other keys and servers are kept, in their order. The file as it was before the first run is kept as `claude_desktop_config.json.bak` (later runs do not replace it). When it replaces a different entry with the same name, it prints that entry's command and its number of arguments (arguments, `env` values and URLs may hold secrets: see the `.bak`).
- **Token:** Claude Desktop passes only a few of its environment variables to its servers, so a relay that reads its token from a variable (`-token-env`, `RINGBEARER_TOKEN`) cannot be reached that way: `connect desktop` refuses. Install the relay with `-token-file <path>`; the bridge reads the same file. The token is never written into the Desktop file. `-only`, `-remove` (bridge entries only) and `-dry-run` work as for the other clients.
- **Another machine:** the bridge refuses to send a token over plain HTTP to an address that is not on its own machine (loopback or one of the machine's own addresses are fine): give it the relay's certificate with `-tls-cert` (the relay then serves HTTPS with that certificate), or run it on the relay's machine. A relay behind a reverse proxy with a public certificate is not supported by the bridge (it pins the relay's own certificate and dials the relay's own address); the dashboard does not offer the bridge snippets there. Clients that speak Streamable HTTP can use the proxy's URL.
- The bridge re-opens its relay session by itself when the relay restarts (update, crash, sleep). A request sent while the relay is down waits up to 30 s, then gets an error; the Desktop session stays up. A request already running when the relay goes down gets an error and is not sent again (a tool call could run twice). A server removed from `relay.json` answers each request with an error right away; a disabled one answers with no tools (see [Limitations](#limitations-and-faq)).
- Memory per bridge, measured on a GitHub Windows runner: about 2 MB private working set (Task Manager's "Memory" column) and 10 MB working set (the dashboard's measure, which also counts the program's pages shared with the relay and the other bridges). On a Windows 11 workstation with endpoint security, the working set was 19 MB. Windows also reports about 45 MB committed, of which 32 MB is a buffer of Go's crypto package that is reserved but never touched. A duplicate Node.js or Python server usually takes far more.
- Logs go to stderr, which Claude Desktop keeps in its own MCP log files.

### Works with

ringbearer speaks plain MCP, so any MCP client can use it. The dashboard's **Connect a client** button shows the exact snippet for each client below, with your real URLs (open `http://127.0.0.1:8802/#connect` to go straight there).

| Client | Transport | How to connect |
|---|---|---|
| Claude Code | Streamable HTTP | `ringbearer connect claude`, or `claude mcp add --transport http -s user <name> <url>` ([docs](https://code.claude.com/docs/en/mcp)) |
| Codex | Streamable HTTP | `ringbearer connect codex`, or `codex mcp add <name> --url <url>` ([docs](https://developers.openai.com/codex/mcp)) |
| Claude Desktop | stdio, through `ringbearer bridge` | `ringbearer connect desktop` (Desktop only starts local programs; see [Claude Desktop](#5-claude-desktop)) ([docs](https://modelcontextprotocol.io/docs/develop/connect-local-servers)) |
| Cursor | Streamable HTTP | `~/.cursor/mcp.json`: `"url"` ([docs](https://cursor.com/docs/context/mcp)) |
| VS Code (Copilot) | Streamable HTTP | `mcp.json`: `"servers"`, `"type": "http"`, `"url"` ([docs](https://code.visualstudio.com/docs/copilot/reference/mcp-configuration)) |
| Windsurf | Streamable HTTP | `mcp_config.json`: `"serverUrl"` ([docs](https://docs.devin.ai/windsurf/plugins/cascade/mcp)) |
| Gemini CLI | Streamable HTTP | `~/.gemini/settings.json`: `"httpUrl"` (`"url"` means SSE there) ([docs](https://geminicli.com/docs/tools/mcp-server/)) |
| Zed | Streamable HTTP, or the bridge with a token | `settings.json`: `"context_servers"`, `"url"` ([docs](https://zed.dev/docs/ai/mcp)) |
| Cline | Streamable HTTP | `"type": "streamableHttp"`, `"url"` (without `type` it assumes SSE) ([docs](https://docs.cline.bot/mcp/configuring-mcp-servers)) |
| Continue, Goose, OpenCode, LM Studio | Streamable HTTP, or the bridge | see their MCP docs: [Continue](https://docs.continue.dev/customize/deep-dives/mcp), [Goose](https://goose-docs.ai/docs/getting-started/using-extensions), [OpenCode](https://opencode.ai/docs/mcp-servers/), [LM Studio](https://lmstudio.ai/docs/app/mcp) |
| Any stdio-only client | stdio | command `ringbearer bridge <name>` |
| Clients that only speak the old HTTP+SSE transport (2024-11-05) | HTTP+SSE | `http://127.0.0.1:8802/servers/<name>/sse` |

`<url>` is `http://127.0.0.1:8802/servers/<name>/mcp`. With a token, clients send `Authorization: Bearer <token>`; the snippets read it from the `RINGBEARER_TOKEN` environment variable of the client (`${RINGBEARER_TOKEN}`, `${env:RINGBEARER_TOKEN}` or `bearer_token_env_var`, depending on the client), never from the file itself. The bridge reads `RINGBEARER_TOKEN` from its own environment, but a GUI app such as Claude Desktop usually does not pass your shell's variables on to it: give it `-token-file <path>` instead (the dashboard snippets do).

CI connects to a real relay with the official MCP SDK clients that most apps embed: the TypeScript SDK (Streamable HTTP and SSE) and the Python SDK (Streamable HTTP with `initialize` and with the 2026-07-28 `server/discover`, and SSE), each doing a handshake, `tools/list` and `tools/call`.

**Not supported: cloud web apps** such as claude.ai or ChatGPT connectors. They reach MCP servers from the vendor's cloud, not from your machine, so they need a public HTTPS URL with OAuth. ringbearer is a local relay with a bearer token: putting it on the internet would expose every server it runs, with your credentials. It does not implement OAuth.

**Legacy SSE.** `/servers/<name>/sse` serves the HTTP+SSE transport of protocol 2024-11-05: `GET` opens an event stream whose first `endpoint` event gives the URL to `POST` messages to, and the replies come back on the stream. It uses the same shared server, sessions and access checks as `/mcp`. A client that asks for 2024-11-05 or 2025-03-26 gets that version back. One SSE session serves at most 32 requests at a time; more get an error. Prefer `/mcp` whenever the client supports it.

## Configuration

### Where the files are

| | Config | Logs |
|---|---|---|
| Portable layout: a `relay.json` exists next to the executable | that file | `logs/` next to the executable |
| Otherwise, Linux | `~/.config/ringbearer/relay.json` | `~/.cache/ringbearer/logs` |
| Otherwise, macOS | `~/Library/Application Support/ringbearer/relay.json` | `~/Library/Caches/ringbearer/logs` |
| Otherwise, Windows | `%APPDATA%\ringbearer\relay.json` | `%LOCALAPPDATA%\ringbearer\logs` |

On Linux, `XDG_CONFIG_HOME` and `XDG_CACHE_HOME` are honored. `-config` and `-logs` override both. If the default config does not exist, it is created empty (`{"mcpServers":{}}`). An explicit `-config` that does not exist is an error.

In the logs folder: `relay.log` (the relay), `<name>.log` (each server's stderr), `watch.log` (the supervisor, `run --supervise`, on any OS) and `supervisor.pid`. Log files roll over at 5 MB, and one previous file is kept as `.1`.

### Format

The `mcpServers` format of Claude Desktop and mcp-proxy. Only command-based (stdio) servers are supported: an entry with only a `url` has nothing to run.

```json
{
  "mcpServers": {
    "filesystem": {
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-filesystem", "/path/to/projects"],
      "env": { "NODE_OPTIONS": "--max-old-space-size=128" },
      "idleTimeout": "15m"
    },
    "fetch": {
      "command": "uvx",
      "args": ["mcp-server-fetch"]
    },
    "old-experiment": {
      "command": "node",
      "args": ["./tools/experiment.js"],
      "enabled": false
    }
  }
}
```

| Field | Meaning |
|---|---|
| `command` | Program to run. Relative paths are resolved against the folder of `relay.json`. |
| `args` | Arguments, as a list. |
| `env` | Variables added to the relay's own environment for this server. |
| `enabled` | `false` keeps the entry without running it. Its URL `/servers/<name>/mcp` then answers as an MCP server with no tools and no instructions, so clients show it connected and empty instead of failed, and nothing of it reaches the model. A name that is not in `relay.json` at all answers 404. Default `true`. |
| `idleTimeout` | A Go duration such as `"15m"` or `"1h30m"` (at least `1s`): start on first use, stop after that long without requests. Absent or `"0"`: always running. See [Saving RAM](#saving-ram). |

**`${VAR}` substitution.** `${NAME}` in `command`, `args` and `env` values is replaced with the variable from the relay's environment, so secrets can stay out of the file. If a variable is missing, that server does not start: the error appears as its last exit in the dashboard and in `relay.log`, and it is retried with a backoff. The other servers are not affected.

When installed as a service on Linux or macOS, the relay only gets your `PATH`: variables exported in `.bashrc` or `.zshrc` do not reach it. Put such values directly in the server's `env`, and keep `relay.json` readable only by you (`chmod 600`).

**Hot reload.** The file is checked every 2 seconds (or press **Reload config** in the dashboard). Only servers that were added, removed or changed are touched: a changed server restarts, the others keep running and keep their clients. A file that is not valid JSON is ignored as a whole and nothing changes. A single invalid entry (an `idleTimeout` that is not a duration of at least `1s`, or the reserved name `relay` in any case) is skipped with a line in `relay.log`; if that server was running, it keeps its previous definition.

## Commands and flags

```
ringbearer [run|install|uninstall|status] [flags]
ringbearer connect claude|codex|desktop [-only a,b] [-remove] [-dry-run]
ringbearer import desktop
ringbearer bridge [-addr host:port] [-tls-cert file] [-token-file file | -token-env VAR] <server>
ringbearer update [-tag vX.Y.Z]
ringbearer version
```

| Command | What it does |
|---|---|
| `run` (or no command) | Run the relay in the foreground. |
| `install` | Register the autostart for the current user with the given flags, start it, and wait until it answers. |
| `uninstall` | Stop the relay and remove the autostart. Config, logs and the binary stay. |
| `status` | Show whether the autostart is registered, the registered command line, whether the relay answers, and the config and log paths. Exits non-zero if not registered or not running. |
| `connect claude\|codex` | Register the servers in Claude Code or Codex (see [Quick start](#4-point-your-clients-at-it)). |
| `connect desktop`, `import desktop` | Point Claude Desktop at the relay, and copy its own servers into the relay (see [Claude Desktop](#5-claude-desktop)). |
| `bridge <server>` | stdio to Streamable HTTP bridge to one relay server; what `connect desktop` registers. |
| `update` | Download the latest stable release from GitHub (or the release `-tag vX.Y.Z`, pre-releases included), check it against the release's `checksums.txt`. Without `-tag`, only a release newer than this binary is installed; before the first stable release, use `-tag` (for example `-tag v0.1.0-rc2`). The downloaded binary is never run before it is in place. Linux and macOS: replace this binary, keeping the previous one as `ringbearer.old`, restart the autostart if it runs this binary, and wait up to 10 s for it to answer; if it does not, it points at `watch.log` and prints how to put `ringbearer.old` back. Windows: a running program cannot replace itself, so it leaves the checked `ringbearer.new.exe` next to `ringbearer.exe` and prints the commands (`cmd /c ...`, for cmd.exe or PowerShell) that finish (end the task, copy the current exe to `ringbearer.old.exe`, move the file, run the task). |
| `version` | Print the version (`-version` and `--version` work too). |

Run `install`, `uninstall` and, on Linux and macOS, `update` from an ordinary terminal, not from a process the relay started (for example a shell MCP server): they stop the relay, and that process with it, halfway through. The same goes for the commands `update` prints on Windows.

Flags of `run`, `install` and `status`:

| Flag | Default | Meaning |
|---|---|---|
| `-addr` | `127.0.0.1:8802` | Listen address. Anything other than loopback requires a token. |
| `-config` | see [Where the files are](#where-the-files-are) | Config file. |
| `-logs` | see [Where the files are](#where-the-files-are) | Log folder. |
| `-token-file` | none | File holding the access token (must be `chmod 600` on Unix). Every request except the dashboard page then needs `Authorization: Bearer <token>`. Required by `install` when the relay is reachable beyond this machine. |
| `-token-env` | `RINGBEARER_TOKEN` | Environment variable holding the token, for ad-hoc runs. Without `-token-file`, the relay always reads this variable, so a set `RINGBEARER_TOKEN` turns the token on. The variable is removed from the servers' environment. Exclusive with `-token-file`. |
| `-allow-host` | none | Extra host name accepted in `Host` and `Origin`, for example the public name behind a reverse proxy. Repeatable. Requires a token. |
| `-tls-cert`, `-tls-key` | none | Serve HTTPS with this certificate and key (both or neither). The certificate is loaded once at startup. |
| `-read-only-config` | off | Forbid adding, editing and removing servers from the dashboard. Start, stop, restart and reload still work, and the file can still be edited on disk. |
| `-sync-claude` | off | Mirror the dashboard's Enable/Disable into Claude Code: a server disabled in the relay gets a `{"serverUrl": "<relay URL>/servers/<name>/mcp"}` entry in `deniedMcpServers` of Claude Code's user `settings.json` (`$CLAUDE_CONFIG_DIR` or `~/.claude`), and enabling it again removes that entry. Claude Code then hides it in every project, as `/mcp` Disable does in one, instead of listing it as connected with no tools. Only entries for the servers of `relay.json` are touched; the first change keeps the original as `settings.json.bak`. A server denied this way can only be re-enabled from the dashboard. Removing a disabled server, or dropping the flag, leaves its entry: delete it by hand. A failed write (Claude Code saving the file at the same moment, a file held open) is retried every 2 s. Uses the URL built from `-addr`, as `connect claude` registers it. |
| `-supervise` (alias `-watch`) | off | Run a supervisor that restarts the relay within about 1 s if it crashes, not if another program stops it. This is what the autostart runs, on every OS. |

## Dashboard

Open <http://127.0.0.1:8802/> (the URL `install` and `status` print).

- **Header**: health, relay uptime, relay RAM, total RAM (the relay plus every running MCP server; memory pages shared between processes are counted once per process, so it is slightly overestimated), total sessions, and buttons for **Connect a client**, **Relay log**, **Reload config** and **Add server**.
- **One card per server**: state (running, idle, starting, crashed, stopped), sessions, requests in flight, calls, restarts, uptime, and RAM and CPU of the server's whole process tree with a 5-minute history. Buttons: **Restart**, **Stop**, **Start**.
- **Details panel** (click a server name): its MCP endpoint URL with a copy button, the last exit, calls per method, and a live tail of its log.
- **Activity**: who calls what, live. Each request shows its time, client (Claude Code, Codex, ... with a stable color), server, tool, prompt or resource, duration and status (`ok`, `error <code>`, `tool error`, `cancelled`). Filter by client and by server; a summary gives calls, errors and share per client since the relay started. The client is the `clientInfo` name the client sends (through the bridge too, which passes on the real client's `initialize`), else its `User-Agent`. Arguments and results are never recorded, and a resource URI loses its user info and query. The relay keeps the last 500 calls in memory only (`GET /admin/calls?since=<seq>`), and per-client counters per server in `/admin/status`.
- **Connect a client**: the configuration snippet or command for each client, with this relay's real URLs (see [Works with](#works-with)).
- **Add, edit, remove** servers in a form (name, command, arguments, environment, enabled, idle timeout). Disabled servers are listed separately so they can be enabled again. Names added from the dashboard are 1 to 64 characters among `A-Z a-z 0-9 . _ -` (starting with a letter or digit) and unique regardless of case; `relay` is reserved.
- **Saving** rewrites `relay.json` atomically, keeps the previous version as `relay.json.bak`, and refuses a file the relay could not load. Keys come out sorted, and keys the dashboard does not know are kept. On Unix, both files are `0600` after an edit. A `relay.json` that is a symlink stays one: the target is replaced, and the `.bak` goes next to the target.
- **Secrets in the form**: `command` and `args` are returned in clear, so put secrets in `env` as `${VAR}` references. An environment value is shown only if it is exactly one `${VAR}`; any other value is never sent back by the API: it shows as `•••• (unchanged)` and is kept if you leave it empty. This hides values from casual viewing, but it is not a barrier against someone who can edit the config (they can change the command). The real barrier is the access checks: a token when the relay is exposed, and `-read-only-config` if you want the dashboard to stay read-only.

**With a token**, the page loads without it (it contains no data) and asks for it: press **Enter token** and paste it. It is kept in that browser tab only (`sessionStorage`). A link ending in `#token=<token>` also works and is removed from the address bar right away, but the token may still end up in your browser or shell history, so pasting it is the better habit.

## Saving RAM

### Idle servers

Set `idleTimeout` on a server (for example `"15m"`):

- It does not start with the relay. The first request that needs it starts it.
- It stops once no request has arrived for that long and none is in flight. Open client sessions and streams do not keep it alive: the relay keeps them, and the next request starts a fresh child initialized with the same parameters.
- While it sleeps, the relay answers from memory without waking it:
  - new sessions (`initialize`, and `server/discover` for 2026-07-28 clients), from the cached `initialize` result;
  - un-paginated `tools/list`, `prompts/list`, `resources/list`, `resources/templates/list` and `skills/list`, from the child's last answer;
  - pings.

  So opening a new Claude Code or Codex session does not wake every sleeping server.
- **What wakes it**: any other request (a tool call, a resource read, a prompt, a paginated list or a list it has never answered), and **Start** in the dashboard. These caches live in memory only: right after the relay starts, the first session still starts each server once. A list cache is dropped when the server sends a `list_changed` notification, when it crashes or is restarted, and when its definition changes.
- When a server wakes up (or restarts), connected clients get `list_changed` notifications for its tools, prompts and resources, so they re-list in case anything changed.

**Stateful servers:** a server that keeps state in memory between calls (an open browser, a "plan then apply" workflow, an in-memory cache) loses it at each idle stop. Leave `idleTimeout` off for those.

### Per-server runtime limits

Many servers run on Node.js, Python or .NET, whose default heap sizes are generous. You can cap them per server through `env`. These are tips, not guarantees: how much a server really needs depends on the server, and too low a cap makes it crash (it is then restarted, see the dashboard's restart count).

```json
"filesystem": {
  "command": "npx",
  "args": ["-y", "@modelcontextprotocol/server-filesystem", "/path/to/projects"],
  "env": { "NODE_OPTIONS": "--max-old-space-size=128" }
}
```

- Node.js: `NODE_OPTIONS=--max-old-space-size=<MB>`.
- .NET: `DOTNET_GCHeapHardLimit=<bytes, in hexadecimal>` (for example `0x10000000` for 256 MB).

The dashboard's RAM column (whole process tree) tells you which servers are worth tuning.

## Security model

ringbearer can start any command written in its config, and the dashboard can edit that config. Whoever can change the config can run programs as you. Everything below follows from that.

- **Loopback by default.** It listens on `127.0.0.1:8802`. It refuses to listen on any other address without a token.
- **Browser attacks are blocked.** Every request's `Host` must be `localhost`, `127.0.0.1`, `::1`, the listen host or an `-allow-host` name, which stops DNS rebinding. A browser `Origin` must match the same list, which stops cross-site requests. Admin changes also require an `X-Ringbearer: 1` header, and MCP posts require `Content-Type: application/json`: a web page cannot send either without a CORS preflight, which ringbearer never approves.
- **Token.** With `-token-file` (or the `RINGBEARER_TOKEN` variable), every request except the static dashboard page needs `Authorization: Bearer <token>`. A token is required for any non-loopback address and for `-allow-host`. Keep the file `chmod 600`; ringbearer refuses a token file other users can read (on Unix). Clients registered by `connect` read the token from `RINGBEARER_TOKEN` (or the `-token-env` name) in their own environment.
- **On loopback without a token, local processes are trusted.** The checks above stop web pages, not programs running on your machine. On a shared machine, use a token, and consider `-read-only-config`.
- **TLS** is optional (`-tls-cert`, `-tls-key`). Alternatively, put a reverse proxy in front that terminates TLS, and start ringbearer with `-allow-host <public name>` and `-token-file` (Streamable HTTP clients only: the Claude Desktop bridge does not go through such a proxy).
- **Secrets.** Environment values are never returned by the admin API, except exact `${VAR}` references, and the status API never includes server definitions. This does not protect a secret from someone who can edit the config: they can run a command that prints it.
- **One relay = one identity.** Every client connected to a relay uses the same server processes with the same credentials (tokens in `env`, logged-in sessions, file access). Run one relay per user or trust boundary.
- **Servers that need per-client context are not a fit.** A shared child cannot know which client a request comes from, so client capabilities `roots`, `sampling` and `elicitation` are not offered to it, and its requests for them are refused. Run such servers directly in each client.

To report a vulnerability, see [SECURITY.md](SECURITY.md).

## Verifying downloads and code signing

**Today, release binaries are not code-signed.** From v0.1.0 on, every release archive has a GitHub build attestation (see below). Every release archive is listed with its SHA-256 in the release's `checksums.txt` (the install scripts and `ringbearer update` check it for you). To check a manual download, put the archive and `checksums.txt` in one folder:

```sh
sha256sum -c checksums.txt --ignore-missing          # Linux
shasum -a 256 -c checksums.txt 2>&1 | grep ': OK$'   # macOS: the line of your archive must say OK
```

```powershell
(Get-FileHash .\ringbearer_0.1.0-rc2_windows_amd64.zip -Algorithm SHA256).Hash   # compare with its line in checksums.txt
```

`checksums.txt` comes from the same release as the archives, so a match only proves the download is not corrupted. It does not protect against a compromised release or account.

**Build attestations (v0.1.0 and later):** each archive and `checksums.txt` carries a GitHub artifact attestation (Sigstore build provenance) proving it was built by this repository's [release workflow](.github/workflows/release.yml) from the tagged commit. Check one with the [GitHub CLI](https://cli.github.com):

```sh
gh attestation verify ringbearer_0.1.0_windows_amd64.zip --repo Unax2710/ringbearer \
  --signer-workflow Unax2710/ringbearer/.github/workflows/release.yml --source-ref refs/tags/v0.1.0
```

Planned:

- **Windows Authenticode signing through [SignPath Foundation](https://signpath.org)** (free code signing for open source): the application is pending. Signed releases will say so on their release page, with SignPath's credit.

**Windows SmartScreen** may warn the first time you run an unsigned `ringbearer.exe`: choose **More info**, then **Run anyway**, if you trust the file you checked. Even signed programs only stop getting this warning once they have built up reputation over time.

**Managed or corporate machines:** endpoint security (EDR, antivirus) may block or quarantine any unsigned program that starts at logon. Prefer the manual archive install there, and ask your IT team to allowlist ringbearer (by path or file hash today, by certificate once releases are signed). Never try to bypass endpoint security.

### Code signing policy

Who can approve signing, how releases are built, and the privacy statement are in the [code signing policy](CODE_SIGNING_POLICY.md). In short: releases are built by GitHub Actions with GoReleaser from the tagged commit, and the program sends nothing to other networked systems unless you ask it to (it talks to the MCP servers you configure, and to GitHub when you run `ringbearer update`).

## Limitations and FAQ

- **Roots, sampling, elicitation** are not forwarded to shared servers (see above). A filesystem server that relies on the client's roots should be configured with explicit paths in `args`, or run directly.
- **A request in flight when its server crashes fails** with an error. It is never replayed, since it may already have had an effect.
- **Codex per-tool settings:** when `connect codex` replaces an existing entry with the same name but a different URL or token variable, Codex drops its per-tool settings (`[mcp_servers.<name>.tools.*]`). `connect` says so, and skips entries that are already identical.
- **macOS:** if the relay itself is killed with `SIGKILL`, its servers are not killed with it; most MCP servers exit on their own when their stdin closes. On Linux, the kernel kills the direct child; a process it started (for example the `node` started by `npx`) also exits when its stdin closes.
- **Windows:** a supervisor killed by hand (Task Manager, `taskkill`) is not restarted before the next logon; run `ringbearer install` again to start it now.
- **Linux and macOS services only get your `PATH`** (see [Configuration](#format)).
- **JSON-RPC batches** (removed from MCP in 2025-06-18) are refused.
- **Disabled servers** answer with no tools on `/servers/<name>/mcp` only; the legacy HTTP+SSE endpoint `/servers/<name>/sse` of a disabled server answers 404. Disabling a running server tells its connected clients that its lists changed, so they re-list and get nothing. Enabling it again tells them nothing: a client attached to a disabled server has no stream to hear it on and no reason to re-list, so Claude Code, Codex, VS Code, Cursor and Claude Desktop keep showing it empty until you reconnect it (`/mcp` in Claude Code) or restart the client.
- **Updating:** `ringbearer update` (see [Commands and flags](#commands-and-flags)). It keeps the registered flags. You can also replace the binary yourself with the install scripts. On Windows, run `schtasks /End /TN ringbearer` first (the script refuses to overwrite a running `ringbearer.exe`) and `schtasks /Run /TN ringbearer` after; with either way, quit Claude Desktop first if it uses the bridge, since each bridge runs from the same `ringbearer.exe`; on Linux and macOS, run `ringbearer install` again with all the flags it was installed with (`ringbearer status` shows them). Coming from 0.1.0-rc1, run `ringbearer install` again in any case: the autostart changed (see [CHANGELOG.md](CHANGELOG.md)).
- **Uninstalling:**
  1. `ringbearer connect claude -remove`, `ringbearer connect codex -remove` and `ringbearer connect desktop -remove` (do this first: `connect` reads the installed relay's settings);
  2. `ringbearer uninstall`;
  3. delete the binary, and if you want, the config and logs folders (paths shown by `ringbearer status`). On Windows, also remove `%LOCALAPPDATA%\Programs\ringbearer` from your user `Path` if `install.ps1` added it.

## Why not X?

Other projects solve related problems. As of 2026-11:

| Project | What it is | Difference from ringbearer |
|---|---|---|
| [mcp-proxy](https://github.com/sparfenyuk/mcp-proxy) (Python) | Exposes stdio servers over HTTP | In our tests with v0.15.0 (Windows): the whole proxy stopped when one child died, and MCP `extensions` capabilities were not passed through (`skills/list` rejected with -32602) |
| [mcpmu](https://github.com/bigsy/mcpmu) (Go) | Shares one child per server by default | From reading its code: aggregates servers behind one endpoint; unknown JSON-RPC methods return method-not-found; no automatic restart of crashed children found; no OS service install |
| [mcp-mux](https://github.com/thebtf/mcp-mux) (Go) | Shares children, with an idle timeout, through a stdio shim and a daemon | Clients go through its stdio shim; ringbearer clients connect over Streamable HTTP |
| [MetaMCP](https://github.com/metatool-ai/metamcp) (TypeScript) | Aggregator with an admin UI | Archived on 2026-11-12; lists 2-4 GB of RAM as a requirement |
| [IBM ContextForge](https://github.com/IBM/mcp-context-forge) (Python) | Enterprise MCP gateway | A larger system aimed at organizations; ringbearer is a single binary for one user's machine |

If one of them fits your setup better, use it.

## Building from source

Requires Go 1.27 or later. No third-party dependencies.

```sh
git clone https://github.com/Unax2710/ringbearer
cd ringbearer
go build                                # ringbearer, or ringbearer.exe
go vet ./... && go test ./...
```

On Windows, add `-ldflags "-H windowsgui"` to get the release behavior (no console window at logon; command output still goes to the terminal you run it from). Release builds also set the version with `-X main.version=<version>`; other builds report `dev`.

**Testing rule for contributors:** never build or run test binaries on a managed work machine (with an EDR): the tests start, kill and restart processes, which security software reads as malware. Push a branch instead: CI runs everything on disposable GitHub runners (unit tests on three OSes, a real install with the scheduled task, systemd unit and launchd agent, kill and Disable/Enable scenarios, the official MCP SDKs, a release dry run), and uploads the logs as artifacts (`gh run download`). `gh workflow run ci --ref <branch>` runs it again on demand. A work machine only gets published releases.

## License

[MIT](LICENSE)
