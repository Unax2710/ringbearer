# Security policy

## Supported versions

Only the latest release gets security fixes. Please check that a problem still exists in it before reporting.

## Reporting a vulnerability

Please do not open a public issue. Report it privately through GitHub: on the [repository](https://github.com/Unax2710/ringbearer), open the **Security** tab and choose **Report a vulnerability** (GitHub private vulnerability reporting). This creates a private security advisory visible only to the maintainers and you.

Include the ringbearer version (`ringbearer version`), your OS, the flags the relay runs with (`ringbearer status` shows them), and the steps to reproduce. You will get an answer in that advisory; once a fix is released, the advisory is published with credit to you unless you prefer otherwise.

## Scope

In scope, for example:

- Bypassing the token check, or reaching the relay without a token in a setup where one is required.
- Bypassing the `Host`, `Origin` or `X-Ringbearer` checks, for example through DNS rebinding or a cross-site request from a web page.
- Running commands through the admin API (adding or editing a server) without the token, or from a web page.
- Leaking secrets: the token, or environment values the admin API is meant to hide.
- The relay listening beyond loopback without a token.

Out of scope, by design:

- Anything done by someone who holds the token: they are allowed to edit the config, and editing the config means running commands.
- Anything done by a local user or program on a relay that listens on loopback without a token: local processes are trusted in that setup.
- Problems in the MCP servers you configure, and what they do with the credentials you give them.
- Servers sharing one identity: every client of a relay uses the same server processes and credentials, as documented.

## Threat model

- ringbearer runs the commands written in its config. Whoever can change the config can run programs as the user running ringbearer.
- By default it listens on `127.0.0.1:8802` and refuses any other address, or any extra `-allow-host` name, without a token.
- Every request's `Host` must be a known local name, the listen host or an `-allow-host` name (against DNS rebinding), and a browser `Origin` must match the same list (against cross-site requests). Admin changes require an `X-Ringbearer: 1` header and MCP posts a JSON content type, which a web page cannot send without a CORS preflight that ringbearer never approves.
- With a token, every request except the static dashboard page needs `Authorization: Bearer <token>`. The token file must not be readable by other users (checked on Unix). The token variable is removed from the MCP servers' environment.
- Every response, including those refused without a token, carries a `Ringbearer-Version` header with the version: anyone who reaches the port can read it. It is not an authenticity signal (any program can send it); `connect` and `update` only use it to avoid mistaking another program for ringbearer.
- The bridge sends a token over plain HTTP only to this machine: it checks the peer of every connection (loopback or an address of a local interface, read at dial time), and closes any other before writing.
- The admin API never returns environment values other than exact `${VAR}` references, and never returns server definitions in its status.
- One relay is one identity: run one relay per user or trust boundary, and run servers that need per-client context (roots, sampling, elicitation) directly in each client.
- On Windows, `install` registers a per-user scheduled task named `ringbearer` (no administrator rights, visible in Task Scheduler). Security software on managed machines may flag any unsigned program that starts at logon: have it allowlisted by your IT team. Signed builds are planned.
- `ringbearer update` and the install scripts check the downloaded archive against the release's `checksums.txt`. Both come from the same release, so this detects a corrupted download, not a compromised release or account; for provenance, check the build attestation.
- From v0.1.0 on, release archives carry GitHub artifact attestations (`gh attestation verify <file> --repo Unax2710/ringbearer`). They are not code-signed yet: Windows Authenticode signing through SignPath Foundation is planned once the application is accepted. See [Verifying downloads and code signing](README.md#verifying-downloads-and-code-signing) and the [code signing policy](CODE_SIGNING_POLICY.md).

See the [Security model](README.md#security-model) section of the README for details.
