# Configuration

`relay.json`, the commands and flags, the dashboard, and how to save RAM. Back to the [README](../README.md).

## Where the files are

| | Config | Logs |
|---|---|---|
| Portable layout: a `relay.json` exists next to the executable | that file | `logs/` next to the executable |
| Otherwise, Linux | `~/.config/ringbearer/relay.json` | `~/.cache/ringbearer/logs` |
| Otherwise, Windows | `%APPDATA%\ringbearer\relay.json` | `%LOCALAPPDATA%\ringbearer\logs` |

On Linux, `XDG_CONFIG_HOME` and `XDG_CACHE_HOME` are honored. `-config` and `-logs` override both. If the default config does not exist, it is created empty (`{"mcpServers":{}}`). An explicit `-config` that does not exist is an error.

In the logs folder: `relay.log` (the relay), `<name>.log` (each server's stderr), `watch.log` (the supervisor, `run --supervise`, on any OS), `calls-YYYY-MM-DD.jsonl` (the calls history, one file per day; see Activity), `calls.salt`, `supervisor.pid` and `spill/` (the responses the [spill](#optimize) rule put aside, deleted after 7 days). The `.log` files roll over at 5 MB, and one previous file is kept as `.1`; the history files do not roll over, they are deleted after `-history-days` days.

## Format

The `mcpServers` format of Claude Desktop and mcp-proxy. Only command-based (stdio) servers are supported: an entry with only a `url` has nothing to run.

You can also add and edit servers from the [dashboard](#dashboard) (**Add server**). The relay picks up changes within a few seconds.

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
| `instructions` | Text for the model, at most 2,000 characters, added after the server's own instructions (separated by a blank line) in the `initialize` result, or in `server/discover` for 2026-07-28 clients. It never replaces them; a server without instructions gets this text alone. See [Instructions](#instructions). |
| `optimize` | How the relay rewrites this server's `tools/call` responses: `{"compact": …, "dropEmpty": …, "spill": …}`, each `"off"`, `"observe"` or `"on"`. Absent (the whole object or one rule): `"observe"`. See [Optimize](#optimize). |
| `spillBytes` | For the `spill` rule: a text item longer than this many bytes is spilled to a file. A whole number, at least `2000`. Absent: `20000`. |
| `callTimeout` | A Go duration such as `"10m"` (at least `1s`): the longest a `tools/call` waits for its answer. After that the call is cancelled on the server and the client gets an `isError` result: `server <name>: no response within <delay> (callTimeout), call cancelled`. Progress notifications do not extend it. `"0"`: no limit. Absent: `"6m"`. Changing it does not restart the server. Also, a server that stops during a `tools/call`, or is stopped when one arrives, answers `isError` rather than a protocol error. |
| `intent` | `"off"`: the relay does not add the `intent` argument to this server's tools. Absent or `"on"`: it does. See [Intent](#intent). |
| `intentExclude` | Tool names that get no `intent` argument, as a list. |

**`${VAR}` substitution.** `${NAME}` in `command`, `args` and `env` values is replaced with the variable from the relay's environment, so secrets can stay out of the file. If a variable is missing, that server does not start: the error appears as its last exit in the dashboard and in `relay.log`, and it is retried with a backoff. The other servers are not affected.

When installed as a service on Linux, the relay only gets your `PATH`: variables exported in `.bashrc` or `.zshrc` do not reach it. Put such values directly in the server's `env`, and keep `relay.json` readable only by you (`chmod 600`).

**Hot reload.** The file is checked every 2 seconds (or press **Reload config** in the dashboard). Only servers that were added, removed or changed are touched: a changed server restarts, the others keep running and keep their clients. A change to `instructions`, `optimize`, `spillBytes`, `callTimeout`, `intent` or `intentExclude` alone does not restart it. A file that is not valid JSON is ignored as a whole and nothing changes. A single invalid entry (no `command`, an `idleTimeout` that is not a duration of at least `1s`, `instructions` over 2,000 characters, an `optimize` key other than `compact`, `dropEmpty` or `spill`, or a value other than `off`, `observe` or `on`, a `spillBytes` under `2000`, an `intent` other than `on` or `off`, the reserved name `relay` in any case, or a name that contains `/` or `\` or is `.` or `..`) is skipped with a line in `relay.log`; if that server was running, it keeps its previous definition.

### Instructions

`instructions` gives the model a few lines about a server, its tools or your conventions, without changing the server:

```json
"github": {
  "command": "github-mcp-server",
  "args": ["stdio"],
  "instructions": "Use the org acme by default. Never push to main."
}
```

- **Appended, never replacing.** The text comes after the server's own instructions, separated by a blank line. A server without instructions gets this text alone; a server whose instructions are not text keeps them unchanged.
- **At most 2,000 characters**, counted after leading and trailing spaces and blank lines are removed (a blank text means none). A longer text makes the entry invalid in `relay.json` (skipped, see above) and is refused by the dashboard.
- **A cost in every session.** Clients that use instructions usually put them in the model's context at the start of each session, so every character costs tokens in every session of every client, whether the server's tools are used or not. Keep it short.
- **Clients that ignore `instructions` get nothing.** The field is part of the MCP `initialize` result, and not every client reads it: with those, this text never reaches the model.
- **Changes.** Editing only `instructions` does not restart the server. New sessions get the new text; sessions already open keep the previous one until they reconnect, because MCP sends instructions once, at `initialize`.

### Optimize

`optimize` lets the relay shrink what a server's tools send to the model, without losing anything the model needs:

```json
"obsidian": {
  "command": "obsidian-mcp",
  "optimize": { "compact": "on", "dropEmpty": "observe" }
}
```

- **`compact`**: a text that is a JSON object or array is sent without its spaces and line breaks (`json.Compact`): nothing is lost, keys keep their order and numbers their exact form. Any other text is never touched. All tools.
- **`dropEmpty`**: in such a JSON text, the keys whose value is `null`, `""`, `[]` or `{}` are removed, at any depth (an object left empty is removed too, except as an array item: `[{"a": null}]` becomes `[{}]`); array items are kept. Key order, numbers and layout are kept. Only for tools marked read-only (`readOnlyHint`) in the server's last tool list (after a restart, until a client lists the tools again, it is not run).
- **`spill`**: each text item longer than `spillBytes` (default 20,000 bytes; the limit is per item, not per response) is written whole to its own file in the `spill` folder of the logs folder, and the client gets its first 2,000 bytes (cut on a whole character) followed by a line giving its size and the file's absolute path, which the model reads with its own file tool. Only for read-only tools, never when the result has `structuredContent` (a client reading it would not see the cut), never when the start and the line would not be shorter, and only for a client on the same machine, which can read the file: the request must come over loopback (`127.0.0.1`, `::1`), to `localhost` or a loopback address, with none of the headers `Forwarded`, `X-Forwarded-For`, `X-Forwarded-Host`, `X-Real-IP`, `Via`, `CF-Connecting-IP` or `True-Client-IP` (a reverse proxy or tunnel on the machine connects over loopback, but its clients may be anywhere). A stdio bridge (`ringbearer bridge`, Claude Desktop) dialing a relay on this machine's loopback counts as local; a client of a relay on another machine, or on this machine's LAN address, does not. In `observe`, no file is written, and the measure is what the client would have got. The files are created `0600` with a random name, and deleted after 7 days, at start and at most once an hour when a new one is written (only the files spill names; others in the folder stay). If the file cannot be written, the client gets the whole response and `relay.log` says why. See the [security model](security-model.md).
- **Turn `spill` on only if every client of that server can read a local file and runs on this machine.** Claude Code and Codex have a file tool; Claude Desktop often has none (unless a filesystem server is connected), and would only get the first 2,000 bytes. A tunnel (`ssh -L` or `ssh -R`) or a reverse proxy that rewrites `Host` to a loopback address and adds none of the headers above looks local to the relay while its clients are elsewhere: they would get the start and a path they cannot read. In those setups, keep `spill` in `observe` or `off`.
- **Values**: `off` (nothing), `observe` (measured, the client gets the server's response unchanged), `on` (applied). Absent, for the whole object or one rule: `observe`. So by default the relay only measures.
- **What it touches**: successful `tools/call` responses only (not `isError`), the `text` items of `content` only. Images, other items and `structuredContent` are unchanged. `dropEmpty` runs first, then `compact` on its result, then `spill` on the text as the client would get it.
- **Measured**: per rule, server, tool and day, the responses changed and the bytes of their text before and after, the observed apart from the applied, in the calls history; `GET /admin/analysis/gains` sums them. The sizes in the Analysis stay those delivered to the client.
- **Changes** to `optimize` (or `spillBytes`) do not restart the server: the next response uses them.
- **Careful with `on` and files.** A read tool that returns a file's content (`read_file` on a `package.json`, say) also gets it compacted, or without its empty keys. A model that then edits that file by matching text, or writes it back whole, works from a text that is not the file on disk. Do not turn a rule `on` for a server whose JSON files the model edits; `observe` never changes anything.
- **The measures do not add up.** In `observe`, each rule is measured on the text the client gets, so each figure is the gain of turning that rule on alone. Turning both on saves less than the sum, since both count the spaces of the keys `dropEmpty` removes.

### Intent

The relay asks the model why it calls each tool, so the Analysis can say "38 calls to check the VAT of invoice 3640" rather than "38 identical calls":

- **`tools/list`**: each tool gets an optional `intent` argument, last in its `inputSchema.properties` (the other properties keep their order): `{"type": "string", "description": "Why you call this tool (the user's goal), e.g. 'check VAT of invoice 3640'."}`. The text is fixed and in English; the model writes the intent in its own words, often in the language of the conversation. A tool without `properties` gets them. The list the relay keeps for sleeping servers is the server's own: the argument is added to each answer.
- **`tools/call`**: the relay removes `intent` from the arguments before the server sees the call (a replay after a crash sends it without it too), and keeps its first 200 characters as `intent` on the call, in the Activity and the calls history. A value that is not a string is kept as its JSON text; a call without it works as before.
- **A tool that already has an `intent` argument** keeps its own: nothing is added, nothing is removed, nothing is recorded. The relay learns it from the tool lists it passes on; until a client lists the tools after the relay starts, a call's `intent` is removed.
- **Cost**: about 120 bytes per tool in each `tools/list` (about 30 tokens), and the few words the model writes in each call. The Cleanup view's list size is the server's own list, without them. The tool detail reads the intents from the day files when it opens; they are not kept in memory.
- **Privacy**: the intent is free text from the model; like an error message, it may quote a value. It stays in the local history and is deleted with it.
- **Off**: `"intent": "off"` on a server, or its tool names in `"intentExclude"`: nothing is added and nothing is recorded. Neither restarts the server. A client that listed the tools before keeps the argument until it lists them again, so a call's `intent` is still removed from a tool whose list went through the relay without one (a strict server would refuse an argument it does not declare); before the relay has seen the list, it reaches the server unchanged.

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
| `connect claude\|codex` | Register the servers in Claude Code or Codex (see [Claude Code and Codex](clients.md#claude-code-and-codex)). |
| `connect desktop`, `import desktop` | Point Claude Desktop at the relay, and copy its own servers into the relay (see [Claude Desktop](clients.md#claude-desktop)). |
| `bridge <server>` | stdio to Streamable HTTP bridge to one relay server; what `connect desktop` registers. |
| `update` | Download the latest stable release from GitHub (or the release `-tag vX.Y.Z`, pre-releases included), check it against the release's `checksums.txt`. Without `-tag`, only a release newer than this binary is installed; before the first stable release, use `-tag` (for example `-tag v0.1.0-rc2`). The downloaded binary is never run before it is in place. Linux: replace this binary, keeping the previous one as `ringbearer.old`, restart the autostart if it runs this binary, and wait up to 10 s for it to answer; if it does not, it points at `watch.log` and prints how to put `ringbearer.old` back. Windows: a running program cannot replace itself, so it leaves the checked `ringbearer.new.exe` next to `ringbearer.exe` and prints the commands (`cmd /c ...`, for cmd.exe or PowerShell) that finish (end the task, copy the current exe to `ringbearer.old.exe`, move the file, run the task). |
| `version` | Print the version (`-version` and `--version` work too). |

Run `install`, `uninstall` and, on Linux, `update` from an ordinary terminal, not from a process the relay started (for example a shell MCP server): they stop the relay, and that process with it, halfway through. The same goes for the commands `update` prints on Windows.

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
| `-history-days` | `45` | Days of calls history kept on disk (1 or more). `install` passes it on to the autostart. |
| `-sync-claude` | off | Mirror the dashboard's Enable/Disable into Claude Code: a server disabled in the relay gets a `{"serverUrl": "<relay URL>/servers/<name>/mcp"}` entry in `deniedMcpServers` of Claude Code's user `settings.json` (`$CLAUDE_CONFIG_DIR` or `~/.claude`), and enabling it again removes that entry. Claude Code then hides it in every project, as `/mcp` Disable does in one, instead of listing it as connected with no tools. Only entries for the servers of `relay.json` are touched; the first change keeps the original as `settings.json.bak`. A server denied this way can only be re-enabled from the dashboard. Removing a disabled server, or dropping the flag, leaves its entry: delete it by hand. A failed write (Claude Code saving the file at the same moment, a file held open) is retried every 2 s. Uses the URL built from `-addr`, as `connect claude` registers it. |
| `-supervise` (alias `-watch`) | off | Run a supervisor that restarts the relay within about 1 s if it crashes, not if another program stops it. This is what the autostart runs, on every OS. |

## Dashboard

Open <http://127.0.0.1:8802/> (the URL `install` and `status` print).

- **Sidebar**: one entry per view, each with its own address: **Overview** (`#overview`, the default), **Servers** (`#servers`), **Activity** (`#activity`), **Analysis** (`#analysis`, and `#errors` for its Errors view), **Clients** (`#clients`), **Logs** (`#logs`) and **Settings** (`#settings`). The browser's back and forward buttons follow them. `#connect` opens **Connect a client**, `#servers/add` the **Add server** form. Below the sidebar, the relay's address, uptime, RAM and version (`version` in `GET /admin/status`). Below 1100 px wide the sidebar becomes a bar above the page whose views scroll sideways.
- **Top bar**: a search box (**Ctrl K** or **Cmd K**; Esc clears it) that jumps to a server, a tool or a client; the number of healthy servers (running or asleep), with every state on hover; the theme (system by default, light or dark) and the language (English, French, German or Spanish, the browser's by default), both kept in the browser; **Enter token** when the relay asks for one; **Add server**. `?lang=en`, `fr`, `de` or `es` in the address picks the language for that page only.
- **Overview**: servers running out of the total and asleep; sessions and the clients seen since the relay started, each with its open sessions; calls, error rate (with the change in points) and tool-call latency over 24 hours, 7 or 30 days, with the change against the previous period of the same length. The latency is each tool's slowest 10 % time (p90) averaged with its number of calls as weight: an indicator, not a percentile over all calls. A chart of the calls per hour (24 h) or per day; **RAM saved**, an estimate from the current figures: each running server's RAM times its sessions minus one, the copies the clients would start on their own (shared pages are counted once per process, so it is approximate); the server cards; the last calls.
- **Servers**: filters by state (all, running, sleeping, stopped), one card per server: state, pid and uptime, a 5-minute RAM history, sessions, calls, errors and RAM of the server's whole process tree. Buttons: **Restart** (or **Wake** for a sleeping server, **Start** for a stopped one), **Stop**, **Logs**, and **⋯** for **Edit** and **Remove**. **Reload config** sits in the header.
- **Details panel** (click a server name or **Logs**): its MCP endpoint URL with a copy button, uptime, CPU with its 5-minute history, idle timeout, restarts, requests in flight, the last exit, calls per method, and a live tail of its log.
- **Activity**: who calls what, live. Filter by client (chips), by server, failed calls only, or pause the list. Each request shows its time, client (Claude Code, Codex, ... with a stable color), server, tool, prompt or resource, duration, response size and status (`ok`, `error <code>`, `tool error`, `cancelled`, `replayed` for a read-only call whose server crashed and that was sent again). Filter by client and by server; a summary gives calls, errors and share per client since the relay started. The client is the `clientInfo` name the client sends (through the bridge too, which passes on the real client's `initialize`), else its `User-Agent`. Arguments and results are never recorded, with one exception: the first 200 characters of the error message of a failed call are kept, and it may quote a value. A failure whose error or result exceeds 64 KB keeps no text: reading it would delay the replies of the other clients of that server. A resource URI loses its user info and query. The response size is shown as **Size delivered** (`≈ bytes / 4`: an estimate of what the server sent back, not of what the model consumes), with the size in KB on hover. The status shows the kept error message on hover. Calls also carry a hashed session id (never the real one; absent for 2026-07-28 requests, which have no session), whether a list was served from the cache while the server slept (`cached`), and, on the call that woke a sleeping server, how long it waited (`wakeMs`). The relay shows the last 500 calls (`GET /admin/calls?since=<seq>`) and also appends every call to the history in the logs folder, so it survives a restart: the relay reloads the last 500 at start. The per-client counters per server in `/admin/status` (`calls`, `errors`) count since the relay started; `sessions` is the number of sessions the client has open now.
  - **Day files**: one `calls-YYYY-MM-DD.jsonl` per day, kept for `-history-days` days (default 45). Files older than that are deleted at start and then daily. The day is the one at which the line is written. A day file stops growing at 64 MB: the rest of that day's lines are dropped, and `relay.log` says so once. The first start after an update from a version that wrote `calls.jsonl` (and `calls.jsonl.1`) moves its calls into day files and removes the old files.
  - **Call lines** hold the same fields as the dashboard, plus `argsHash` on tool calls: a salted hash of the tool arguments, to spot repeated calls (not for a call whose params exceed 64 KB, nor on a `replayed` row). The salt is in `calls.salt` in the logs folder; the arguments themselves are never written. A failed tool call also has `argNames`, the sorted names of its arguments (at most 32, never their values; `[]` when it had none, absent on lines written before this field). A tool call with an [intent](#intent) has `intent`, on the dashboard too; `argsHash` is computed without it.
  - **Event lines** record what happened to the relay and its servers: `relay start` (the detail is the version), `start`, `ready`, `crash` (the detail is the exit text, 200 characters at most), `hung` (a frozen server killed, see [Limitations](faq.md#limitations-and-faq); its `crash` line follows), `restart` and `stop` (the detail is `dashboard`, or `idle` for an idle stop), `wake`, and `config` (the detail is `changed`, `added` or `removed`). They do not show in the Activity list.
  - **Tool-list lines** (`"event":"tools"`) record the tool names a server offers, never their descriptions, with the size of the list in `bytes` and `"partial":true` when the server paginates its list. A line is written when the list changes, and the known lists are written again at the top of each new day file, so a purge never removes the only copy.
  - **Clear history** (Activity header, or `POST /admin/history/clear` with the `X-Ringbearer: 1` header) deletes every day file (never `calls.salt`) and empties the Activity list. It answers 200 with `{"seq": n}`, the last cleared call number, or 500 with the reason. It is not a config change, so `-read-only-config` does not hide it.

  ```json
  {"time":"2026-12-02T09:14:03.512Z","client":"claude-code","server":"s4m-db","method":"tools/call","name":"run_select","ms":84.2,"status":"ok","seq":1021}
  {"time":"2026-12-02T09:14:03.100Z","event":"crash","server":"s4m-db","detail":"exit status 1"}
  {"time":"2026-12-02T09:14:05.900Z","event":"tools","server":"s4m-db","tools":["describe","run_select"],"bytes":5321,"partial":true}
  ```
- **Clients**: the clients with an open session (how many), then the others seen since the relay started, with their calls, errors and newest call; and the configuration snippet or command for Claude Code, Codex, Claude Desktop, Cursor and VS Code, with this relay's real URLs. **More clients** opens **Connect a client**, which has every client (see [Works with](clients.md#works-with)).
- **Logs**: `relay.log` and each server's log, colored by level (from the words of each line), following the end.
- **Settings**: what the relay reports: the address, the config file and whether it can be edited from the dashboard, the version, the servers, **Reload config**, the theme, the language and the access token.
- **Add, edit, remove** servers in a form (name, command, arguments, environment, idle timeout, instructions with a character counter, enabled). Disabled servers are listed separately so they can be enabled again. Names added from the dashboard are 1 to 64 characters among `A-Z a-z 0-9 . _ -` (starting with a letter or digit) and unique regardless of case; `relay` is reserved.
- **Saving** rewrites `relay.json` atomically, keeps the previous version as `relay.json.bak`, and refuses a file the relay could not load. Keys come out sorted, and keys the dashboard does not know are kept. On Unix, both files are `0600` after an edit. A `relay.json` that is a symlink stays one: the target is replaced, and the `.bak` goes next to the target.
- **Secrets in the form**: `command` and `args` are returned in clear, so put secrets in `env` as `${VAR}` references. An environment value is shown only if it is exactly one `${VAR}`; any other value is never sent back by the API: it shows as `•••• (unchanged)` and is kept if you leave it empty. This hides values from casual viewing, but it is not a barrier against someone who can edit the config (they can change the command). The real barrier is the access checks: a token when the relay is exposed, and `-read-only-config` if you want the dashboard to stay read-only.

**With a token**, the page loads without it (it contains no data) and asks for it: press **Enter token** and paste it. It is kept in that browser tab only (`sessionStorage`). A link ending in `#token=<token>` also works and is removed from the address bar right away, but the token may still end up in your browser or shell history, so pasting it is the better habit.

## Analysis

The dashboard's **Analysis** view reads the calls history (the day files above) and shows how the servers are used. Its segments are **Overview**, **Compare**, **Cleanup** and **Errors**:

- **Overview**: counters (Calls, Errors, Size delivered by `tools/call`, Size delivered by `tools/list`, never-used tools out of the tools exposed, as server and tool pairs) with the change; the replays of the period and their change under Calls against the previous period of the same length; the slowest tools (p90) and the failing tools as bars; the never-used tools (from the Cleanup figures); and a chart per hour (24 h) or per day (7 d, 30 d, 45 d) with calls and errors. Vertical markers show `relay start`, `crash`, `restart` and `config` events. A line gives each server's share of the calls.
- **Tools table**: one row per server, method and tool, with calls, error rate, the usual time, the slowest 10 % time, average and maximum size delivered (`tools/call` responses only: other methods show a dash), and replays. Click a header to sort.
- **Tool detail** (click a row): chart per bucket, the error messages grouped by text ("Why it fails"), the [intents](#intent) of its calls with their count ("Why it is called", the 20 most frequent), who calls it per client, repeated calls, and the 5 heaviest responses (for a method other than `tools/call`, the sizes of its own responses, which the tools table leaves out).
- **Compare**: two date ranges, before and after (by default the last 7 days against the 7 before). One row per tool with calls (per day when the two ranges differ in length), error rate, usual time and average size delivered (a dash when no response was sized), and the change. A tool found in only one range is marked "new" or "gone". When the history does not reach back to the start of a range, its figures are partial and no change is shown.
- **Cleanup**: one row per server that is configured and enabled (a removed or disabled server is not shown). It shows the server's latest tool list in the history (number of tools and size, `≈ bytes / 4`), the tools never called in the period, how many `tools/list` requests were asked and how many the relay answered from its cache while the server slept, and the wakes with their average and longest wait. Use it to spot tools you can switch off.
- **Errors** (`#errors`): the failed calls of the period, the repeated attempts and the calls without a kept message; the failures grouped by tool and normalized message, with their kind, count, first and last time, callers, argument names (never the values) and intents; and the repeated attempts, newest first (the same tool failing again within the chosen delay, 10 s to 1 h, default 1 min; calls without a session are paired by client name and marked "no session", so those are an estimate). A call without a kept message shows as "no message kept", never as no error. It reads, it does not change anything.

Pick the period (24 h, 7 d, 30 d, 45 d) and a client at the top. Data loads when you open the view, change a filter or press **Refresh**, never with the 2 s refresh of the other views. The Overview view reads the same figures for its period when it opens, then every minute.

### Endpoints

All five answer JSON and, like the other `/admin` endpoints, need the token when the relay has one.

| Endpoint | Parameters |
|---|---|
| `GET /admin/analysis` | `period` (`24h`, `7d`, `30d` or `45d`), or `from` and `to` (`YYYY-MM-DD`, local dates, both days included, the range ends at now at most); one of the two forms is required. `client` (optional, exact name) |
| `GET /admin/analysis/tool` | the same, plus `server` and `method` (required) and `name` (may be empty, for methods with no name such as `tools/list`) |
| `GET /admin/analysis/cleanup` | `period` (`24h`, `7d`, `30d` or `45d`, required; no `from` and `to`). `client` (optional, exact name) |
| `GET /admin/analysis/errors` | as `/admin/analysis`, plus `within` (optional, seconds from 1 to 3600, default 60) |
| `GET /admin/analysis/gains` | as `/admin/analysis` |

`/admin/analysis/gains` sums what the [optimize](#optimize) rules did in the period: `rules`, always `compact`, `dropEmpty` and `spill` in that order, each with `rule`, `observed` and `applied` (`calls`: responses changed, `before` and `after`: bytes of their text items as the model reads them, before JSON escaping); and `tools`, one row per server, tool and rule that changed something (`server`, `name`, `rule`, `observed`, `applied`), the most bytes saved first. `previous` has the same form for the previous period, left out under the same rule as the overview's `prev`. `truncated` is the overview's: older days left out by the line cap.

`/admin/analysis/errors` groups the failed calls of the period (`error` and `tool error`, as `totals.errors`) by server, method, tool and message, with the quoted values and the tokens holding a digit (numbers, ids) replaced. Each group has a `kind` (`invalid`, `guard`, `timeout`, `cancelled`, `crash`, `other`, or `unknown` when no message was kept), its count, first and last time, callers, and the argument names (never the values) of its calls. A **repeated attempt** is the same tool failing again in the same session (the same client when there is none) less than `within` seconds after the previous failure ended. Calls without a kept message are counted in `noMessage`: a gap in the data, not an absence of errors. The exact fields are listed at the top of `errors.go`.

`/admin/analysis/cleanup` answers 400 on a missing or invalid period. It returns `period`, `from`, `to`, `truncated`, `covered` and `servers`, sorted by name. Each server has `server`, `listed` (time of its latest tool list in the days read, left out when there is none; a list only in days left out by the line cap, see `truncated`, is not seen), `tools`, `partial`, `listBytes` (the size of that latest list, not the `listBytes` of the overview totals), `used`, `unused` (sorted names), `listCalls`, `listCached`, `wakes`, `wakeAvgMs` and `wakeMaxMs`. The rules:

- The tool list is the latest one in the history, even from before the period, and the client filter does not apply to it. The size shown is `listBytes` / 4. `partial` is `true` when the server paged its list: only the first page is known.
- A tool counts as used when it has at least one `tools/call` in the period, whatever the status. The client filter applies to calls, not to the list. A tool called but missing from the list is not shown.
- A wake is a call that woke a sleeping server (it waited for it to start). `listCached` counts the `tools/list` requests answered from the relay's cache while the server slept.
- Computed when the view opens, never during a call.

An invalid period or a missing `server` or `method` answers 400 with a text. So does `/admin/analysis` when `period` is sent together with `from` or `to`, when only one of `from` and `to` is sent, when a date cannot be read, when `from` is after `to` or after today, or when the range is longer than 1000 days. With `from` and `to`, the answer has `"period":"range"` and daily buckets. Every overview answer has `covered`: `false` when the history files do not reach back to the start of the period, so its figures are partial. The overview returns `period`, `bucket` (`hour` or `day`), `from`, `to`, `first` (time of the oldest call read, left out when there is none), `truncated`, `clients` (all clients seen in the period, before the client filter), `totals`, `prev` (left out when the previous period has no call, or when the oldest day file is dated after the previous period's start: a partly deleted period would show a false rise; with the default 45 days of history, always for `30d` and `45d`), `buckets`, `events`, `servers` and `tools`. The tool detail returns `period`, `bucket`, `from`, `to`, `truncated`, `totals`, `buckets`, `events`, `errors` (`text`, `count`), `intents` (`text`, `count`: the 20 most frequent intents, calls without one left out), `duplicates` (`repeated`, `groups`, `top`), `clients`, `heaviest` and `p50Ms`, `p90Ms`.

In both answers, `totals`, `prev` (overview only) and each bucket have `calls`, `requests`, `errors`, `bytes` (every counted response, `initialize` included), `callBytes` (the `tools/call` responses only), `listBytes` (the `tools/list` responses only) and `replayed`. In the overview's `tools`, `avgBytes` and `maxBytes` count `tools/call` responses only: they are 0 for the rows of other methods (`tools/list`, `prompts/get`, ...).

### What is counted

| Figure | Rule |
|---|---|
| Period | `24h` is the last 24 hours, in 24 hourly buckets. `7d`, `30d` and `45d` are that many calendar days in local time, today included, in daily buckets. The previous period is the same length just before. |
| Placement | A call is placed by its start time (`time`), not by the day file it was written in. A call started at 23:59 counts that day. |
| Calls | Every call line except `replayed` ones. |
| Replays | The number of `replayed` lines. |
| Requests | Calls without `initialize` and `notifications/*`. This is the base of the error rate. |
| Errors | Status `error` or `tool error`. `cancelled` is not an error. |
| Size delivered | About bytes / 4 of the counted responses: an estimate of what the servers sent back, not of what the model consumes. `tools/call` and `tools/list` are counted apart, since a client reads the tool list once per turn and the calls are what the model asked for. |
| Usual time | The median (50th percentile) duration, without `cancelled` calls. |
| Slowest 10 % | The 90th percentile duration, without `cancelled` calls. |
| Duplicates | For one tool, calls with the same `argsHash`. `repeated` is the calls minus the distinct hashes, `groups` the hashes seen at least twice, `top` the most calls with one hash. |
| Error messages | Grouped by exact text, the 20 most frequent. A call with no message is shown as "(no message)". |
| Markers | `relay start`, `crash`, `hung`, `restart` and `config` events (200 at most). The client filter does not apply to them. |

### Cost

Nothing is computed during an MCP call, except the [optimize](#optimize) measure of each successful `tools/call` response, in the request's own goroutine. The relay reads the day files only when the dashboard asks, in the dashboard's own request, and closes each file right after reading it. Finished days are kept in memory and read again only if their file changed. The current day is read every time. Files removed by the purge or by **Clear history** leave the memory too.

The analysis keeps at most 2 million call lines. Past that, the oldest days are skipped; `truncated` is `true` when a skipped day falls in the period or the previous one, and the tab says so. When the history starts after the start of the period, the tab shows the date it starts.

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
