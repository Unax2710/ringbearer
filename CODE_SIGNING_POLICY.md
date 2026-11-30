# Code signing policy

Windows code signing through [SignPath Foundation](https://signpath.org) (free code signing for open source projects) is **pending**: the application has not been accepted yet, so no release is signed today. Until then, see [Verifying downloads and code signing](docs/security-model.md#verifying-downloads-and-code-signing) for how to check a download.

## Team roles

- Committers and reviewers: [Unax2710](https://github.com/Unax2710)
- Approvers: [Unax2710](https://github.com/Unax2710)

Only an approver can approve a signing request. Every signing request is for a release built from a tagged commit of this repository, as described below.

## How releases are built

- A release is a `vX.Y.Z` tag on this repository. Pushing the tag starts the [release workflow](.github/workflows/release.yml) on GitHub Actions, which runs the tests and builds every archive with [GoReleaser](https://goreleaser.com) ([.goreleaser.yaml](.goreleaser.yaml)) from the tagged commit, without manual steps.
- The program has no third-party Go dependencies. The Windows version information (product name and version) is generated at build time by a pinned build tool; it is not part of the program.
- Every archive is listed with its SHA-256 in the release's `checksums.txt`.
- From v0.1.0 on, every archive and `checksums.txt` has a GitHub artifact attestation (Sigstore build provenance) created by the release workflow; check it with `gh attestation verify <file> --repo Unax2710/ringbearer`.
- Packaging after a release: the Scoop manifest [bucket/ringbearer.json](bucket/ringbearer.json) gets the new version, archive URLs and SHA-256 hashes (from that release's `checksums.txt`) in a PR that `release.yml` opens (`.github/scoop-bump.sh`).

## Privacy

This program will not transfer any information to other networked systems unless specifically requested by the user or the person installing or operating it.

ringbearer only talks to the MCP servers that the user configures (programs it starts on the same machine, which do what the user set them up to do) and to the clients that connect to it. It contacts GitHub only when the user runs `ringbearer update` (or the install scripts), to download a release. It sends no telemetry.
