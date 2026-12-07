# FAQ

Known limits, and how ringbearer compares with similar projects. Back to the [README](../README.md).

## Limitations and FAQ

- **Roots, sampling, elicitation** are not forwarded to shared servers (see [Security model](security-model.md#security-model)). A filesystem server that relies on the client's roots should be configured with explicit paths in `args`, or run directly.
- **A request in flight when its server crashes fails** with an error, since it may already have had an effect. One exception: a call of a tool the server marks read-only (`readOnlyHint: true` in its `tools/list`) is replayed once on the restarted server, so the client gets its answer without asking again. The dashboard shows the failed attempt as `replayed`. `readOnlyHint` is the server's own claim: a server that marks a tool read-only although it changes something (consumes a message, a token) gets it replayed.
- **A frozen server is restarted.** When a request has waited over a minute and the server has written nothing for a minute (no reply, no progress), the relay sends it an MCP `ping` (one at a time, none while no request waits). Nothing at all from it within 10 s: the relay kills it, records a `hung` event, and restarts it like a crashed one (read-only calls are replayed). A server that handles one message at a time, so cannot answer a ping during a call, is taken for frozen by a call that runs over about 70 s without sending any progress.
- **Codex per-tool settings:** when `connect codex` replaces an existing entry with the same name but a different URL or token variable, Codex drops its per-tool settings (`[mcp_servers.<name>.tools.*]`). `connect` says so, and skips entries that are already identical.
- **macOS is not supported.** 0.4.0 is the last release with macOS archives.
- **Linux:** if the relay itself is killed with `SIGKILL`, the kernel kills its servers (its direct children); a process one of them started (for example the `node` started by `npx`) exits when its stdin closes.
- **Windows:** a supervisor killed by hand (Task Manager, `taskkill`) is not restarted before the next logon; run `ringbearer install` again to start it now.
- **Linux services only get your `PATH`** (see [Configuration](configuration.md#format)).
- **JSON-RPC batches** (removed from MCP in 2025-06-18) are refused.
- **Disabled servers** answer with no tools on `/servers/<name>/mcp` only; the legacy HTTP+SSE endpoint `/servers/<name>/sse` of a disabled server answers 404. Disabling a running server tells its connected clients that its lists changed, so they re-list and get nothing. Enabling it again tells them nothing: a client attached to a disabled server has no stream to hear it on and no reason to re-list, so Claude Code, Codex, VS Code, Cursor and Claude Desktop keep showing it empty until you reconnect it (`/mcp` in Claude Code) or restart the client.
- **Can I compare two periods?** Yes: the Analysis view has a **Compare** segment with two date ranges, tool by tool. A range the history does not fully cover shows no change. Details: [Analysis](configuration.md#analysis).
- **Which tools are never used?** The Analysis view has a **Cleanup** segment (and its Overview lists them): per server, the tools of its latest list that were never called in the period, with the size of the list (bytes / 4). A server's list is only known if it was listed while the history was kept. Details: [Analysis](configuration.md#analysis).
- **What does the Analysis view count?** Calls from the history, placed by their start time. Replayed attempts are counted apart as replays, not as calls. The error rate is errors over requests, where requests leave out `initialize` and notifications, and `cancelled` is not an error. Tokens are about bytes / 4. "Usual" is the median duration and "slowest 10 %" the 90th percentile. It reads at most 2 million lines and says so when it skips the oldest days. Details: [Analysis](configuration.md#analysis).
- **Updating:** see [Updating](install.md#updating).
- **Uninstalling:** see [Uninstalling](install.md#uninstalling).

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
