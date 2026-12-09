# Security model

ringbearer can start any command written in its config, and the dashboard can edit that config. Whoever can change the config can run programs as you. Everything below follows from that.

- **Loopback by default.** It listens on `127.0.0.1:8802`. It refuses to listen on any other address without a token.
- **Browser attacks are blocked.** Every request's `Host` must be `localhost`, `127.0.0.1`, `::1`, the listen host or an `-allow-host` name, which stops DNS rebinding. A browser `Origin` must match the same list, which stops cross-site requests. Admin changes also require an `X-Ringbearer: 1` header, and MCP posts require `Content-Type: application/json`: a web page cannot send either without a CORS preflight, which ringbearer never approves.
- **Token.** With `-token-file` (or the `RINGBEARER_TOKEN` variable), every request except the static dashboard page needs `Authorization: Bearer <token>`. A token is required for any non-loopback address and for `-allow-host`. Keep the file `chmod 600`; ringbearer refuses a token file other users can read (on Unix). Clients registered by `connect` read the token from `RINGBEARER_TOKEN` (or the `-token-env` name) in their own environment.
- **On loopback without a token, local processes are trusted.** The checks above stop web pages, not programs running on your machine. On a shared machine, use a token, and consider `-read-only-config`.
- **TLS** is optional (`-tls-cert`, `-tls-key`). Alternatively, put a reverse proxy in front that terminates TLS, and start ringbearer with `-allow-host <public name>` and `-token-file` (Streamable HTTP clients only: the Claude Desktop bridge does not go through such a proxy).
- **Secrets.** Environment values are never returned by the admin API, except exact `${VAR}` references, and the status API never includes server definitions. This does not protect a secret from someone who can edit the config: they can run a command that prints it.
- **Spilled responses are on disk.** With the `spill` rule `on` (see [Optimize](configuration.md#optimize)), a large read-only tool response is written whole to `spill/` in the logs folder: the file holds the response's data, whatever the server returned (tickets, documents, personal data). Each file has a random name (nothing from the server or tool name), is created `0600` in a `0700` folder, and is deleted after 7 days (at start, and at most once an hour when a new one is written; a relay that is not running, or that writes none, deletes nothing until its next start). On Windows, `0600` only means not read-only: the file gets the access rights of the folder it is in, which by default (`%LOCALAPPDATA%`) only your account and administrators can read; with `-logs` elsewhere, check that folder's rights. Only clients on this machine get a path, since only they can read it. The relay cannot tell a tunnel (`ssh -L`, `ssh -R`) or a reverse proxy that rewrites `Host` to loopback without any forwarding header from a local client: with such a setup, keep `spill` in `observe` or `off`, or a remote client gets a cut response and a path it cannot read. In `observe`, the default, nothing is written.
- **One relay = one identity.** Every client connected to a relay uses the same server processes with the same credentials (tokens in `env`, logged-in sessions, file access). Run one relay per user or trust boundary.
- **Servers that need per-client context are not a fit.** A shared child cannot know which client a request comes from, so client capabilities `roots`, `sampling` and `elicitation` are not offered to it, and its requests for them are refused. Run such servers directly in each client.

To report a vulnerability, see [SECURITY.md](../SECURITY.md). Back to the [README](../README.md).

## Verifying downloads and code signing

**Today, release binaries are not code-signed.** From v0.1.0 on, every release archive has a GitHub build attestation (see below). Every release archive is listed with its SHA-256 in the release's `checksums.txt` (the install scripts and `ringbearer update` check it for you). To check a manual download, put the archive and `checksums.txt` in one folder:

```sh
sha256sum -c checksums.txt --ignore-missing          # Linux
```

```powershell
(Get-FileHash .\ringbearer_0.1.0-rc2_windows_amd64.zip -Algorithm SHA256).Hash   # compare with its line in checksums.txt
```

`checksums.txt` comes from the same release as the archives, so a match only proves the download is not corrupted. It does not protect against a compromised release or account.

**Build attestations (v0.1.0 and later):** each archive and `checksums.txt` carries a GitHub artifact attestation (Sigstore build provenance) proving it was built by this repository's [release workflow](../.github/workflows/release.yml) from the tagged commit. Check one with the [GitHub CLI](https://cli.github.com):

```sh
gh attestation verify ringbearer_0.1.0_windows_amd64.zip --repo Unax2710/ringbearer \
  --signer-workflow Unax2710/ringbearer/.github/workflows/release.yml --source-ref refs/tags/v0.1.0
```

Planned:

- **Windows Authenticode signing through [SignPath Foundation](https://signpath.org)** (free code signing for open source): the application is pending. Signed releases will say so on their release page, with SignPath's credit.

**Windows SmartScreen** may warn the first time you run an unsigned `ringbearer.exe`: choose **More info**, then **Run anyway**, if you trust the file you checked. Even signed programs only stop getting this warning once they have built up reputation over time.

**Managed or corporate machines:** endpoint security (EDR, antivirus) may block or quarantine any unsigned program that starts at logon. Prefer the [manual archive install](install.md#install-the-binary) there, and ask your IT team to allowlist ringbearer (by path or file hash today, by certificate once releases are signed). Never try to bypass endpoint security.

### Code signing policy

Who can approve signing, how releases are built, and the privacy statement are in the [code signing policy](../CODE_SIGNING_POLICY.md). In short: releases are built by GitHub Actions with GoReleaser from the tagged commit, and the program sends nothing to other networked systems unless you ask it to (it talks to the MCP servers you configure, and to GitHub when you run `ringbearer update`).
