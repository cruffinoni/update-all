#!/bin/sh
# goreleasekit installer for Linux and macOS.
#
# Installs a binary published with the goreleasekit release contract:
#   BINARY_VERSION_OS_ARCH.tar.gz plus checksums.txt (SHA-256) on a GitHub
#   release tagged vVERSION.
#
# Copy this file into your repository and set DEFAULT_REPO and DEFAULT_BINARY,
# or pass --repo and --binary. Usage:
#
#   curl -fsSL https://raw.githubusercontent.com/OWNER/REPO/master/install.sh | sh
#   curl -fsSL .../install.sh | sh -s -- --version v1.2.3-rc.1 --dir /usr/local/bin
#
# Options (environment variable in parentheses):
#   --repo OWNER/NAME   GitHub repository        (GORELEASEKIT_REPO)
#   --binary NAME       binary name              (GORELEASEKIT_BINARY)
#   --version VERSION   version, with or without v; default: latest stable
#                                                (GORELEASEKIT_VERSION)
#   --dir DIR           installation directory; default: $XDG_BIN_HOME or
#                       ~/.local/bin             (GORELEASEKIT_INSTALL_DIR)
#   GORELEASEKIT_BASE_URL overrides https://github.com (mirrors and tests).
#   GORELEASEKIT_MAX_DOWNLOAD_BYTES bounds each download (default 256 MiB).
set -eu

DEFAULT_REPO="cruffinoni/update-all"
DEFAULT_BINARY="update-all"

# Keep in sync with semver.Pattern; a Go test enforces it.
SEMVER_PATTERN='^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?$'
MAX_DOWNLOAD_BYTES="${GORELEASEKIT_MAX_DOWNLOAD_BYTES:-268435456}"

REPO="${GORELEASEKIT_REPO:-$DEFAULT_REPO}"
BINARY="${GORELEASEKIT_BINARY:-$DEFAULT_BINARY}"
VERSION="${GORELEASEKIT_VERSION:-}"
INSTALL_DIR="${GORELEASEKIT_INSTALL_DIR:-}"
BASE_URL="${GORELEASEKIT_BASE_URL:-https://github.com}"

log() {
	printf '%s\n' "$*" >&2
}

fail() {
	log "error: $*"
	exit 1
}

usage() {
	sed -n '2,22p' "$0" 2>/dev/null | sed 's/^# \{0,1\}//' >&2 || true
	exit "${1:-0}"
}

parse_args() {
	while [ $# -gt 0 ]; do
		case "$1" in
		--repo) [ $# -ge 2 ] || fail "--repo needs a value"; REPO="$2"; shift 2 ;;
		--repo=*) REPO="${1#*=}"; shift ;;
		--binary) [ $# -ge 2 ] || fail "--binary needs a value"; BINARY="$2"; shift 2 ;;
		--binary=*) BINARY="${1#*=}"; shift ;;
		--version) [ $# -ge 2 ] || fail "--version needs a value"; VERSION="$2"; shift 2 ;;
		--version=*) VERSION="${1#*=}"; shift ;;
		--dir) [ $# -ge 2 ] || fail "--dir needs a value"; INSTALL_DIR="$2"; shift 2 ;;
		--dir=*) INSTALL_DIR="${1#*=}"; shift ;;
		-h | --help) usage 0 ;;
		*) log "error: unknown argument: $1"; usage 2 ;;
		esac
	done
}

validate_inputs() {
	printf '%s' "$REPO" | grep -Eq '^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$' ||
		fail "invalid repository '$REPO': expected OWNER/NAME (set --repo)"
	case "$REPO" in
	./* | ../* | */. | */..) fail "invalid repository '$REPO': expected OWNER/NAME (set --repo)" ;;
	esac
	printf '%s' "$MAX_DOWNLOAD_BYTES" | grep -Eq '^[1-9][0-9]*$' ||
		fail "GORELEASEKIT_MAX_DOWNLOAD_BYTES must be a positive integer"
	printf '%s' "$BINARY" | grep -Eq '^[A-Za-z0-9][A-Za-z0-9._-]*$' ||
		fail "invalid binary name '$BINARY' (set --binary)"
	case "$BASE_URL" in
	https://* | http://*) BASE_URL="${BASE_URL%/}" ;;
	*) fail "GORELEASEKIT_BASE_URL must be an http or https URL" ;;
	esac
}

detect_platform() {
	case "$(uname -s)" in
	Linux) OS=linux ;;
	Darwin) OS=darwin ;;
	MINGW* | MSYS* | CYGWIN*) fail "use install.ps1 on Windows" ;;
	*) fail "unsupported operating system: $(uname -s)" ;;
	esac
	case "$(uname -m)" in
	x86_64 | amd64) ARCH=amd64 ;;
	arm64 | aarch64) ARCH=arm64 ;;
	*) fail "unsupported architecture: $(uname -m)" ;;
	esac
}

curl_cmd() {
	if [ "${BASE_URL#https://}" != "$BASE_URL" ]; then
		curl --proto '=https' --tlsv1.2 --fail --silent --show-error --location \
			--connect-timeout 30 --max-time 600 "$@"
	else
		curl --fail --silent --show-error --location --connect-timeout 30 --max-time 600 "$@"
	fi
}

is_semver() {
	printf '%s' "$1" | grep -Eq "$SEMVER_PATTERN"
}

resolve_tag() {
	if [ -n "$VERSION" ]; then
		is_semver "$VERSION" || fail "invalid version '$VERSION': expected MAJOR.MINOR.PATCH[-PRERELEASE]"
		TAG="v${VERSION#v}"
		return
	fi
	url="$(curl_cmd --head --output /dev/null --write-out '%{url_effective}' "$BASE_URL/$REPO/releases/latest")" ||
		fail "cannot resolve the latest release of $REPO"
	case "$url" in
	*/releases/tag/*) TAG="${url##*/releases/tag/}" ;;
	*) fail "$REPO has no published release" ;;
	esac
	case "$TAG" in
	v*) ;;
	*) fail "latest release tag '$TAG' does not start with v" ;;
	esac
	is_semver "$TAG" || fail "latest release tag '$TAG' is not a valid version"
	case "$TAG" in
	*-*) fail "latest release $TAG is a prerelease; pass --version to install it explicitly" ;;
	esac
}

sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	elif command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif command -v openssl >/dev/null 2>&1; then
		openssl dgst -sha256 -r "$1" | awk '{print $1}'
	else
		fail "no SHA-256 tool found (sha256sum, shasum or openssl)"
	fi
}

download() {
	# --max-filesize only applies when the size is announced, so the stream is
	# also cut by head; curl's status is recorded because sh has no pipefail.
	rm -f "$TMP/curl.status"
	{ curl_cmd --max-filesize "$MAX_DOWNLOAD_BYTES" "$1" || echo "$?" >"$TMP/curl.status"; } |
		head -c "$((MAX_DOWNLOAD_BYTES + 1))" >"$2"
	size="$(wc -c <"$2" | tr -d ' ')"
	status="$(cat "$TMP/curl.status" 2>/dev/null || echo 0)"
	# curl exits 63 when --max-filesize trips.
	if [ "$size" -gt "$MAX_DOWNLOAD_BYTES" ] || [ "$status" = 63 ]; then
		fail "download exceeds $MAX_DOWNLOAD_BYTES bytes: $1"
	fi
	[ "$status" = 0 ] || fail "download failed: $1"
}

verify_checksum() {
	expected="$(awk -v f="$ARCHIVE" '$2 == f || $2 == "*" f { print $1 }' "$TMP/checksums.txt")"
	[ -n "$expected" ] || fail "$ARCHIVE is not listed in checksums.txt"
	[ "$(printf '%s\n' "$expected" | wc -l | tr -d ' ')" = "1" ] || fail "checksums.txt lists $ARCHIVE more than once"
	printf '%s' "$expected" | grep -Eq '^[0-9A-Fa-f]{64}$' || fail "malformed checksum for $ARCHIVE"
	actual="$(sha256_of "$TMP/$ARCHIVE")"
	expected="$(printf '%s' "$expected" | tr 'A-F' 'a-f')"
	[ "$actual" = "$expected" ] || fail "checksum mismatch for $ARCHIVE: want $expected, got $actual"
}

extract_binary() {
	# Same rules as the Go updater: the whole archive must be free of absolute
	# paths, parent references, backslashes, links and special files.
	tar -tzf "$TMP/$ARCHIVE" >"$TMP/entries" || fail "cannot read $ARCHIVE"
	while IFS= read -r entry; do
		case "$entry" in
		"" | /* | *\\* | [A-Za-z]:* | .. | ../* | */../* | */..) fail "unsafe archive entry: $entry" ;;
		esac
	done <"$TMP/entries"
	tar -tvzf "$TMP/$ARCHIVE" >"$TMP/listing" || fail "cannot read $ARCHIVE"
	while IFS= read -r line; do
		case "$line" in
		*" link to "* | *" -> "*) fail "unsafe archive entry: $line" ;;
		[-d]*) ;;
		*) fail "unsafe archive entry: $line" ;;
		esac
	done <"$TMP/listing"

	matches="$(grep -Fxc -e "$BINARY" -e "./$BINARY" "$TMP/entries" || true)"
	[ "$matches" = "1" ] || fail "$ARCHIVE must contain exactly one $BINARY at its root (found $matches)"
	member="$BINARY"
	grep -Fxq "$BINARY" "$TMP/entries" || member="./$BINARY"

	mkdir "$TMP/extract"
	tar -xzf "$TMP/$ARCHIVE" -C "$TMP/extract" "$member" || fail "cannot extract $BINARY"
	[ -f "$TMP/extract/$BINARY" ] && [ ! -L "$TMP/extract/$BINARY" ] || fail "$BINARY is not a regular file"
}

default_dir() {
	case "${XDG_BIN_HOME:-}" in
	/*) printf '%s' "$XDG_BIN_HOME" ;;
	*)
		[ -n "${HOME:-}" ] || fail "HOME is not set; pass --dir"
		printf '%s' "$HOME/.local/bin"
		;;
	esac
}

install_binary() {
	[ -n "$INSTALL_DIR" ] || INSTALL_DIR="$(default_dir)"
	mkdir -p "$INSTALL_DIR" || fail "cannot create $INSTALL_DIR"
	target="$INSTALL_DIR/$BINARY"
	staged="$INSTALL_DIR/.$BINARY.new.$$"
	cp "$TMP/extract/$BINARY" "$staged" || fail "cannot write to $INSTALL_DIR"
	chmod 755 "$staged"
	# Rename within one directory is atomic, so a running copy is never torn.
	mv -f "$staged" "$target" || { rm -f "$staged"; fail "cannot install $target"; }
}

report() {
	log "Installed $BINARY $TAG to $target"
	case ":${PATH:-}:" in
	*":$INSTALL_DIR:"* | *":$INSTALL_DIR/:"*) ;;
	*)
		log "$INSTALL_DIR is not in your PATH. Add it with:"
		log "  export PATH=\"$INSTALL_DIR:\$PATH\""
		;;
	esac
}

main() {
	parse_args "$@"
	validate_inputs
	detect_platform
	command -v curl >/dev/null 2>&1 || fail "curl is required"
	command -v tar >/dev/null 2>&1 || fail "tar is required"

	resolve_tag
	ARCHIVE="${BINARY}_${TAG#v}_${OS}_${ARCH}.tar.gz"
	TMP="$(mktemp -d 2>/dev/null || mktemp -d -t goreleasekit)"
	trap 'rm -rf "$TMP"' EXIT
	trap 'exit 130' INT TERM

	log "Downloading $BINARY $TAG for $OS/$ARCH"
	download "$BASE_URL/$REPO/releases/download/$TAG/checksums.txt" "$TMP/checksums.txt"
	download "$BASE_URL/$REPO/releases/download/$TAG/$ARCHIVE" "$TMP/$ARCHIVE"
	verify_checksum
	extract_binary
	install_binary
	report
}

main "$@"
