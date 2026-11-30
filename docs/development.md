# Development

Building from source, the testing rule, and how releases are made. To propose a change, see [CONTRIBUTING.md](../CONTRIBUTING.md). Back to the [README](../README.md).

## Building from source

Requires Go 1.27 or later. No third-party dependencies.

```sh
git clone https://github.com/Unax2710/ringbearer
cd ringbearer
go build                                # ringbearer, or ringbearer.exe
go vet ./... && go test ./...
```

On Windows, add `-ldflags "-H windowsgui"` to get the release behavior (no console window at logon; command output still goes to the terminal you run it from). Release builds also set the version with `-X main.version=<version>`; other builds report `dev`.

## Testing

**Testing rule for contributors:** never build or run test binaries on a managed work machine (with an EDR): the tests start, kill and restart processes, which security software reads as malware. Push a branch instead: CI runs everything on disposable GitHub runners (unit tests on three OSes, a real install with the scheduled task, systemd unit and launchd agent, kill and Disable/Enable scenarios, the official MCP SDKs, a release dry run), and uploads the logs as artifacts (`gh run download`). `gh workflow run ci --ref <branch>` runs it again on demand. A work machine only gets published releases.

The workflow is [.github/workflows/ci.yml](../.github/workflows/ci.yml); it runs on every push and pull request.

## Release process

1. Add the version's section to [CHANGELOG.md](../CHANGELOG.md), with its link at the bottom.
2. Push a `vX.Y.Z` tag. The [release workflow](../.github/workflows/release.yml) runs the tests and builds every archive with [GoReleaser](https://goreleaser.com) ([.goreleaser.yaml](../.goreleaser.yaml)) from the tagged commit, without manual steps. A tag such as `v1.2.3-rc1` is published as a pre-release.
3. Every archive is listed with its SHA-256 in the release's `checksums.txt`, and every archive and `checksums.txt` gets a GitHub artifact attestation (Sigstore build provenance).
4. Scoop: `release.yml` opens a PR that points [bucket/ringbearer.json](../bucket/ringbearer.json) at the new version (archive URLs and SHA-256 hashes from that release's `checksums.txt`, script `.github/scoop-bump.sh`) and starts CI on it; merge it once green. Pre-releases are skipped. The release notes are also posted in Discussions (Announcements).

Who can approve releases and signing: [code signing policy](../CODE_SIGNING_POLICY.md).
