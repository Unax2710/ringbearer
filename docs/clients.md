# Connecting clients

How to point Claude Code, Codex, Claude Desktop and other MCP clients at the relay. This assumes the relay is installed and running ([Installing](install.md)) and has servers in `relay.json` ([Configuration](configuration.md)). Back to the [README](../README.md).

## Claude Code and Codex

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

**Disabled servers in Claude Code:** install the relay with `-sync-claude` to mirror the dashboard's Enable/Disable into Claude Code's `deniedMcpServers`, so a disabled server is hidden in every project instead of listed as connected with no tools. See the `-sync-claude` row in [Commands and flags](configuration.md#commands-and-flags) for what it writes and its limits.

## Claude Desktop

Claude Desktop only launches local stdio servers: it ignores a `url` entry in `claude_desktop_config.json`, and its custom connectors go through Anthropic's cloud, which cannot reach `127.0.0.1`. So it normally runs its own copy of every server. Instead, it can run `ringbearer bridge <name>`, a small process that forwards stdio to the shared server in the relay.

To get the same servers everywhere, each running once, first quit Claude Desktop completely (from the tray or menu bar: closing the window is not enough), since it may rewrite its config file while running. Then:

```sh
ringbearer import desktop    # copy Desktop's own stdio servers into relay.json
ringbearer connect desktop   # point Desktop's entries at the relay
ringbearer connect claude    # and/or: ringbearer connect codex
```

Then start Claude Desktop again. The config file is `%APPDATA%\Claude\claude_desktop_config.json` on Windows and `~/.config/Claude/` on Linux.

- `import desktop` adds each stdio entry of the Desktop file whose name `relay.json` does not have yet (same checks, `.bak` and atomic write as the dashboard). It skips `url` entries, entries that are already bridges, and names already in the relay, and says why for each. It never changes the Desktop file. `env` values are copied as they are: move secrets to `${VAR}` afterwards if you prefer. It is refused when the relay runs with `-read-only-config`.
- `connect desktop` sets `mcpServers.<name>` to `{"command": "<path of ringbearer>", "args": ["bridge", ..., "<name>"]}` for each enabled server, with the relay's `-addr`, `-tls-cert` and `-token-file` when they are not the defaults. The path is that of the installed relay. Other keys and servers are kept, in their order. The file as it was before the first run is kept as `claude_desktop_config.json.bak` (later runs do not replace it). When it replaces a different entry with the same name, it prints that entry's command and its number of arguments (arguments, `env` values and URLs may hold secrets: see the `.bak`).
- **Token:** Claude Desktop passes only a few of its environment variables to its servers, so a relay that reads its token from a variable (`-token-env`, `RINGBEARER_TOKEN`) cannot be reached that way: `connect desktop` refuses. Install the relay with `-token-file <path>`; the bridge reads the same file. The token is never written into the Desktop file. `-only`, `-remove` (bridge entries only) and `-dry-run` work as for the other clients.
- **Another machine:** the bridge refuses to send a token over plain HTTP to an address that is not on its own machine (loopback or one of the machine's own addresses are fine): give it the relay's certificate with `-tls-cert` (the relay then serves HTTPS with that certificate), or run it on the relay's machine. A relay behind a reverse proxy with a public certificate is not supported by the bridge (it pins the relay's own certificate and dials the relay's own address); the dashboard does not offer the bridge snippets there. Clients that speak Streamable HTTP can use the proxy's URL.
- The bridge re-opens its relay session by itself when the relay restarts (update, crash, sleep). A request sent while the relay is down waits up to 30 s, then gets an error; the Desktop session stays up. A request already running when the relay goes down gets an error and is not sent again (a tool call could run twice). A server removed from `relay.json` answers each request with an error right away; a disabled one answers with no tools (see [Limitations](faq.md#limitations-and-faq)).
- Memory per bridge, measured on a GitHub Windows runner: about 2 MB private working set (Task Manager's "Memory" column) and 10 MB working set (the dashboard's measure, which also counts the program's pages shared with the relay and the other bridges). On a Windows 11 workstation with endpoint security, the working set was 19 MB. Windows also reports about 45 MB committed, of which 32 MB is a buffer of Go's crypto package that is reserved but never touched. A duplicate Node.js or Python server usually takes far more.
- Logs go to stderr, which Claude Desktop keeps in its own MCP log files.

## Works with

ringbearer speaks plain MCP, so any MCP client can use it. The dashboard's **Clients** view shows the snippet for Claude Code, Codex, Claude Desktop, Cursor and VS Code, and its **More clients** button the exact snippet for each client below, with your real URLs (open `http://127.0.0.1:8802/#connect` to go straight there).

| Client | Transport | How to connect |
|---|---|---|
| Claude Code | Streamable HTTP | `ringbearer connect claude`, or `claude mcp add --transport http -s user <name> <url>` ([docs](https://code.claude.com/docs/en/mcp)) |
| Codex | Streamable HTTP | `ringbearer connect codex`, or `codex mcp add <name> --url <url>` ([docs](https://developers.openai.com/codex/mcp)) |
| Claude Desktop | stdio, through `ringbearer bridge` | `ringbearer connect desktop` (Desktop only starts local programs; see [Claude Desktop](#claude-desktop)) ([docs](https://modelcontextprotocol.io/docs/develop/connect-local-servers)) |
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

## Protocol versions

- ringbearer relays raw JSON-RPC and has no MCP SDK inside. It only touches ids, progress tokens and `initialize`. Methods it does not know, extensions and new capabilities pass through unchanged. For example, the MCP skills extension (`skills/list`, `skills/get`) reaches the server; whether a client shows or uses those skills is up to the client.
- Clients on protocol revisions **2025-06-18**, **2025-11-25** and **2026-07-28** can be connected at the same time, and on **2024-11-05** and **2025-03-26** through the legacy SSE endpoint (`/sse`, see [Works with](#works-with)). Children always stay on 2025-11-25. For 2026-07-28 clients (no `initialize`, no session), the relay answers `server/discover` and `subscriptions/listen` itself and forwards everything else. In our tests (2026-11), Claude Code 2.1.332 used the 2026-07-28 path and Codex 0.172.0 the `initialize` path (including `skills/list`), both through the same relay.
