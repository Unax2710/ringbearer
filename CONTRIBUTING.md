# Contributing to ringbearer

Thanks for taking the time. ringbearer is maintained by [Unax2710](https://github.com/Unax2710); this page says how to propose a change and what a pull request needs.

## Questions, bugs and ideas

- **Questions** and open-ended ideas: [Discussions](https://github.com/Unax2710/ringbearer/discussions).
- **Bugs** and concrete feature requests: [open an issue](https://github.com/Unax2710/ringbearer/issues/new/choose) with the matching form.
- **Security problems**: never in a public issue. Use the private form described in [SECURITY.md](SECURITY.md).

For anything larger than a small fix, open an issue or a discussion first, so we can agree on the approach before you spend time on it.

## Proposing a change

1. Fork the repository and create a branch from `main`.
2. Make the change. Update the docs in [docs/](docs/) or the [README](README.md) if behaviour or flags change, and add a line under `## [Unreleased]` in [CHANGELOG.md](CHANGELOG.md).
3. Push the branch and open a pull request against `main`. The template asks what changed and why.
4. CI must be green before review.

## Testing: CI only

Never build or run the tests on a managed work machine (with an EDR, antivirus or other endpoint security): the tests start, kill and restart processes, which security software reads as malware. Push your branch instead: CI runs everything on disposable GitHub runners (unit tests on Linux, macOS and Windows, real installs of the autostart, kill and Disable/Enable scenarios, the official MCP SDK clients, a release dry run) and uploads the logs as artifacts (`gh run download`).

To run CI again on demand on a branch of this repository:

```sh
gh workflow run ci --ref <branch>
```

On a personal machine without endpoint security, `go vet ./... && go test ./...` works too (see [Development](docs/development.md)).

## Code style

- Plain Go, standard library only. **No new dependencies**: the program has no third-party Go dependencies, and that is on purpose.
- Comments explain **why**, not what the code does.
- A known limit you accept on purpose gets a `shortcut:` comment that says the limit and when to do better, for example:

  ```go
  // shortcut: names past the first 32 per server are counted as "other"; raise it if a real setup has more.
  ```

- Keep changes focused: one topic per pull request, no unrelated reformatting.
- Docs use a plain, factual tone: say what the program does and its limits, without superlatives.

## Code of conduct

This project follows the [Contributor Covenant](CODE_OF_CONDUCT.md). By taking part, you agree to it.
