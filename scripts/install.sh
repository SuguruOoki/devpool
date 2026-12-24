#!/bin/sh
# Build and install the local macOS CLI. No downloads or administrator access.
set -eu
umask 077

case "${1-}" in
  -h|--help) echo 'Usage: ./scripts/install.sh [--binary-only]'; exit 0 ;;
  ''|--binary-only) ;;
  *) echo 'Usage: ./scripts/install.sh [--binary-only]' >&2; exit 64 ;;
esac
[ "$#" -le 1 ] || exit 64
if [ "$(uname -s)" != Darwin ]; then
    echo "The devpool daemon requires macOS. The Go library and devpool-plan build separately." >&2
    exit 69
fi
source_dir=$(CDPATH= cd "$(dirname "$0")/.." && pwd -P)
case "${HOME-}" in
    /|""|*//*) echo 'Set HOME to your absolute home directory.' >&2; exit 64 ;;
    /*) ;;
    *) echo 'Set HOME to your absolute home directory.' >&2; exit 64 ;;
esac
root=${DEVPOOL_HOME:-"${HOME%/}/.devpool"}
root=${root%/}
case "$root" in
    /|""|*//*|*/../*|*/..|*/./*|*/.) echo "Use a dedicated absolute DEVPOOL_HOME directory." >&2; exit 64 ;;
    /*) ;;
    *) echo "DEVPOOL_HOME must be an absolute path." >&2; exit 64 ;;
esac
if [ -L "$root" ] || [ -L "$root/bin" ] || [ "$root" = "${HOME%/}" ] || [ "$root" -ef "$HOME" ] || [ "$root" -ef "${TMPDIR:-/tmp}" ]; then
    echo "Use a dedicated directory without symlinks for devpool and its bin directory." >&2
    exit 73
fi
cd "$source_dir"
export GOTOOLCHAIN=local GOWORK=off GOENV=off GOFLAGS= GOPROXY=off GOSUMDB=off GOTELEMETRY=off CGO_ENABLED=1
if ! command -v go >/dev/null 2>&1 || ! go version >/dev/null; then
    echo "Select Go $(awk '/^go / {print $2}' go.mod) or later on PATH, then retry." >&2
    exit 69
fi
dest="$root/bin/devpool"
# Refuse to replace an unrelated tool, even when it has the same filename.
if [ -L "$dest" ] || { [ -e "$dest" ] && { [ ! -f "$dest" ] ||
    ! go version -m "$dest" 2>/dev/null | awk '$1=="path" && $2=="github.com/SuguruOoki/devpool/cmd/devpool" {ok=1} END {exit !ok}'; }; }; then
    echo "Existing executable is not from this project. Leaving it in place: $dest" >&2
    exit 73
fi
mkdir -p "$root/bin"
tmp=$(mktemp -d "$root/bin/.install.XXXXXXXX")
trap 'rm -f "$tmp/devpool"; rmdir "$tmp"' EXIT
go build -mod=readonly -trimpath -buildvcs=false -o "$tmp/devpool" ./cmd/devpool
chmod 700 "$tmp/devpool"
if ! cmp -s "$tmp/devpool" "$dest"; then
    mv -f "$tmp/devpool" "$dest"
fi
printf 'Installed %s\n' "$dest"
if [ "${1-}" != --binary-only ]; then
    "$dest" init
fi
echo 'Add the following to the current shell to run devpool'
echo '  export PATH="${DEVPOOL_HOME:-$HOME/.devpool}/bin:$PATH"'
