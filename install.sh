#!/bin/sh
# One-line install: curl --proto '=https' --tlsv1.2 -fsSL https://raw.githubusercontent.com/Unax2710/ringbearer/main/install.sh | sh
# Installs the latest release into ~/.local/bin. No sudo; does not run `ringbearer install`.
# A given release, e.g. a release candidate (not "latest"), with or without the "v": ... | RINGBEARER_VERSION=v0.1.0-rc2 sh
set -eu

OWNER=Unax2710
BASE="https://github.com/$OWNER/ringbearer/releases/latest/download"
if [ -n "${RINGBEARER_VERSION:-}" ]; then
	BASE="https://github.com/$OWNER/ringbearer/releases/download/v${RINGBEARER_VERSION#v}"
fi
DEST="${RINGBEARER_INSTALL_DIR:-$HOME/.local/bin}"

detect_os() {
	case "$(uname -s)" in
	Linux) echo linux ;;
	Darwin) echo "macOS is not supported: ringbearer runs on Linux and Windows" >&2; return 1 ;;
	*) echo "unsupported OS: $(uname -s)" >&2; return 1 ;;
	esac
}

detect_arch() {
	case "$(uname -m)" in
	x86_64 | amd64) echo amd64 ;;
	aarch64 | arm64) echo arm64 ;;
	*) echo "unsupported architecture: $(uname -m)" >&2; return 1 ;;
	esac
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | cut -d ' ' -f 1
	else
		shasum -a 256 "$1" | cut -d ' ' -f 1
	fi
}

# verify_archive FILE CHECKSUMS: FILE's sha256 must match its line in CHECKSUMS.
verify_archive() {
	want=$(awk -v f="$(basename "$1")" '$2 == f { print $1 }' "$2")
	[ -n "$want" ] || { echo "no checksum for $(basename "$1")" >&2; return 1; }
	[ "$(sha256_of "$1")" = "$want" ] || { echo "checksum mismatch for $(basename "$1")" >&2; return 1; }
}

main() {
	os=$(detect_os)
	arch=$(detect_arch)
	# The version is in the archive name: read it from checksums.txt.
	# Inside DEST: the final mv stays on one filesystem (atomic) and replaces a running binary safely.
	mkdir -p "$DEST"
	tmp=$(mktemp -d "$DEST/.ringbearer-install.XXXXXX")
	trap 'rm -rf "$tmp"' EXIT
	curl --proto '=https' --tlsv1.2 -fsSL "$BASE/checksums.txt" -o "$tmp/checksums.txt"
	archive=$(awk -v s="_${os}_${arch}.tar.gz" 'index($2, s) { print $2; exit }' "$tmp/checksums.txt")
	[ -n "$archive" ] || { echo "no release for ${os}/${arch}" >&2; exit 1; }
	curl --proto '=https' --tlsv1.2 -fsSL "$BASE/$archive" -o "$tmp/$archive"
	verify_archive "$tmp/$archive" "$tmp/checksums.txt"
	tar -xzf "$tmp/$archive" -C "$tmp" ringbearer
	mv "$tmp/ringbearer" "$DEST/ringbearer"
	chmod +x "$DEST/ringbearer"
	# The version is the one in the archive name: the downloaded binary is not run.
	echo "ringbearer $(echo "$archive" | cut -d _ -f 2) installed to $DEST/ringbearer"
	case ":$PATH:" in
	*":$DEST:"*) ;;
	*) echo "note: $DEST is not on your PATH; add it, e.g.  export PATH=\"$DEST:\$PATH\"" ;;
	esac
	echo "next steps:"
	echo "  ringbearer install"
	echo "  ringbearer connect claude   # and/or: ringbearer connect codex"
}

# RINGBEARER_SOURCE_ONLY lets tests load the functions without installing.
[ -n "${RINGBEARER_SOURCE_ONLY:-}" ] || main
