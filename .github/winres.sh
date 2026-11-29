#!/bin/sh
# Windows version resource (product name and version, required for code signing): writes rsrc_windows_amd64.syso
# and rsrc_windows_arm64.syso (gitignored), which only the Windows builds link. Run it before goreleaser.
# go-winres is a pinned build tool, not a dependency of the program; run this in a step without secrets.
# Usage: winres.sh <version>
set -eu
[ -n "${1:-}" ] || { echo "usage: winres.sh <version>" >&2; exit 2; }
go run github.com/tc-hib/go-winres@v0.3.3 make --in winres/winres.json --arch amd64,arm64 --product-version "$1" --file-version "$1"
ls -l rsrc_windows_amd64.syso rsrc_windows_arm64.syso
