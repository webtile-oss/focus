#!/bin/sh
# Install the webtile-focus binary from a GitHub release, verifying its SHA-256 checksum first, then connect it to the agent
# tools on this machine with "webtile-focus setup".
#
# For installing multiple Webtile products together (for example scrape and focus), use the unified installer instead:
#   curl -fsSL https://webtile.sh/install | sh
#   curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
#
# Standalone usage:
#   sh install.sh [install flags] [setup flags]
#   curl -fsSL https://raw.githubusercontent.com/webtile-oss/focus/main/scripts/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/webtile-oss/focus/main/scripts/install.sh | sh -s -- --yes --harness claude
#
# Install flags, consumed here:
#   --no-setup         Install only; do not run "webtile-focus setup". Same as NO_SETUP=1.
#   --add-to-path      When INSTALL_DIR is not on PATH, add it to your shell profile without asking.
#   --no-modify-path   Never edit a shell profile; print the line to add instead.
#
# Every other argument is passed to "webtile-focus setup", for example --yes, --harness claude,codex, --dry-run, or
# --allow-root. setup reads its answers from /dev/tty, so it also works when this script was piped into sh. Without a
# terminal and without --yes, setup prints its plan and changes nothing.
#
# Environment:
#   VERSION      Release to install, with or without a leading v. Default: the latest
#                release, read from the GitHub API with curl or wget.
#   INSTALL_DIR  Destination directory. Default: $HOME/.local/bin.
#   BASE_URL     Directory URL that holds the release archive and checksums.txt. Default:
#                https://github.com/webtile-oss/focus/releases/download/v<VERSION>.
#                Set it to serve a release from another location, for example a local
#                mirror or an offline test layout. The archive is fetched from
#                <BASE_URL>/webtile-focus_<VERSION>_<os>_<arch>.tar.gz and the checksums from
#                <BASE_URL>/checksums.txt.
#   ALLOW_ROOT   Set to 1 to allow installing as root (uid 0). Default: 0 (refused). It also passes
#                --allow-root to setup.
#   FORCE        Set to 1 to overwrite an existing binary not owned by webtile-focus/current user.
#   NO_SETUP     Set to 1 to skip "webtile-focus setup". Default: 0.
set -eu

# The https-only curl flags apply to the public release sources. A BASE_URL override, used by tests, may be plain http.
if [ -n "${BASE_URL:-}" ]; then
  HTTPS_ONLY=0
else
  HTTPS_ONLY=1
fi

REPO="webtile-oss/focus"
BINARY="webtile-focus"
MODULE_MARKER="github.com/$REPO"
TMP_DIR=""
ASSET=""
INSTALL_TMP=""

die() {
  printf 'install.sh: %s\n' "$*" >&2
  exit 1
}

# fetch_text URL prints the response body of URL to stdout.
fetch_text() {
  if command -v curl >/dev/null 2>&1; then
    if [ "$HTTPS_ONLY" = 1 ]; then
      curl -fsSL --proto '=https' --proto-redir '=https' "$1"
    else
      curl -fsSL "$1"
    fi
  elif command -v wget >/dev/null 2>&1; then
    if [ "$HTTPS_ONLY" = 1 ]; then
      case "$1" in
        https://*) ;;
        *) die "refusing non-HTTPS URL: $1" ;;
      esac
    fi
    wget -q -O - "$1"
  else
    die "curl or wget is required"
  fi
}

# fetch_to_file URL DEST downloads URL into DEST.
fetch_to_file() {
  if command -v curl >/dev/null 2>&1; then
    if [ "$HTTPS_ONLY" = 1 ]; then
      curl -fsSL --proto '=https' --proto-redir '=https' -o "$2" "$1"
    else
      curl -fsSL -o "$2" "$1"
    fi
  elif command -v wget >/dev/null 2>&1; then
    if [ "$HTTPS_ONLY" = 1 ]; then
      case "$1" in
        https://*) ;;
        *) die "refusing non-HTTPS URL: $1" ;;
      esac
    fi
    wget -q -O "$2" "$1"
  else
    die "curl or wget is required"
  fi
}

# sha256_of FILE prints the SHA-256 hex digest of FILE.
sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{ print $1 }'
  else
    die "sha256sum or shasum is required"
  fi
}

# cleanup removes only the files and directories that this run created under TMP_DIR, and the staged binary
# INSTALL_TMP when an install did not finish.
# shellcheck disable=SC2329 # cleanup runs from the EXIT trap, which shellcheck does not follow.
cleanup() {
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    if [ -n "$ASSET" ]; then
      rm -f -- "$TMP_DIR/$ASSET"
    fi
    rm -f -- "$TMP_DIR/checksums.txt"
    rm -f -- "$TMP_DIR/extract/$BINARY"
    if [ -d "$TMP_DIR/extract" ]; then
      rmdir -- "$TMP_DIR/extract" 2>/dev/null || true
    fi
    rmdir -- "$TMP_DIR" 2>/dev/null || true
  fi
  if [ -n "$INSTALL_TMP" ] && [ -f "$INSTALL_TMP" ]; then
    rm -f -- "$INSTALL_TMP"
  fi
}

# tty_available succeeds when the process has a controlling terminal to answer on. The probe runs in a subshell:
# a failed redirection on a special builtin such as : would end the whole script.
tty_available() {
  ( exec < /dev/tty ) 2>/dev/null
}

# Split the arguments: install flags are consumed here, and every other argument is kept in order for setup. Rotating
# the positional parameters keeps each argument intact, including values that contain spaces.
RUN_SETUP=1
ADD_TO_PATH=0
NO_MODIFY_PATH=0
HAS_ALLOW_ROOT_ARG=0
if [ "${NO_SETUP:-0}" = 1 ]; then
  RUN_SETUP=0
fi
ARG_COUNT=$#
while [ "$ARG_COUNT" -gt 0 ]; do
  arg=$1
  shift
  ARG_COUNT=$((ARG_COUNT - 1))
  case $arg in
    --no-setup) RUN_SETUP=0 ;;
    --add-to-path) ADD_TO_PATH=1 ;;
    --no-modify-path) NO_MODIFY_PATH=1 ;;
    --allow-root)
      HAS_ALLOW_ROOT_ARG=1
      set -- "$@" "$arg"
      ;;
    *) set -- "$@" "$arg" ;;
  esac
done
if [ "$ADD_TO_PATH" = 1 ] && [ "$NO_MODIFY_PATH" = 1 ]; then
  die "--add-to-path and --no-modify-path cannot be used together"
fi

if [ "$(id -u)" = 0 ] && [ "${ALLOW_ROOT:-0}" != 1 ]; then
  die "refusing to run as root; install as a regular user or set ALLOW_ROOT=1"
fi

case "$(uname -s)" in
  Linux) OS=linux ;;
  Darwin) OS=darwin ;;
  *) die "unsupported OS: $(uname -s)" ;;
esac

case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) die "unsupported architecture: $(uname -m)" ;;
esac

if [ -z "${VERSION:-}" ]; then
  VERSION=$(fetch_text "https://api.github.com/repos/$REPO/releases/latest" |
    sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1)
  [ -n "$VERSION" ] || die "could not read the latest release version from the GitHub API"
fi
VERSION=${VERSION#v}

ASSET="${BINARY}_${VERSION}_${OS}_${ARCH}.tar.gz"
BASE_URL=${BASE_URL:-https://github.com/$REPO/releases/download/v$VERSION}
BASE_URL=${BASE_URL%/}
INSTALL_DIR=${INSTALL_DIR:-${HOME:?HOME is not set}/.local/bin}
case "$INSTALL_DIR" in
  /*) ;;
  *) INSTALL_DIR="$(pwd)/$INSTALL_DIR" ;;
esac

TMP_DIR=$(mktemp -d) || die "mktemp -d failed"
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fetch_to_file "$BASE_URL/$ASSET" "$TMP_DIR/$ASSET" ||
  die "download failed: $BASE_URL/$ASSET"
fetch_to_file "$BASE_URL/checksums.txt" "$TMP_DIR/checksums.txt" ||
  die "download failed: $BASE_URL/checksums.txt"

EXPECTED=$(awk -v name="$ASSET" '$2 == name { count++; sum = $1 } END { if (count == 1) print sum }' \
  "$TMP_DIR/checksums.txt")
[ -n "$EXPECTED" ] || die "checksums.txt has no unique entry for $ASSET"

ACTUAL=$(sha256_of "$TMP_DIR/$ASSET")
if [ "$ACTUAL" != "$EXPECTED" ]; then
  die "SHA-256 mismatch for $ASSET: expected $EXPECTED, got $ACTUAL"
fi

mkdir -p "$TMP_DIR/extract"
tar -xzf "$TMP_DIR/$ASSET" -C "$TMP_DIR/extract" "$BINARY"
[ -f "$TMP_DIR/extract/$BINARY" ] || die "archive $ASSET does not contain $BINARY"

mkdir -p "$INSTALL_DIR"
DEST="$INSTALL_DIR/$BINARY"
# mv -f would move the staged file inside a directory of the same name instead of replacing it.
[ ! -d "$DEST" ] || die "$DEST is a directory; remove it or set INSTALL_DIR"
case "$DEST" in
  */Cellar/* | */Caskroom/* | */homebrew/* | */linuxbrew/* | /usr/bin/* | /bin/* | /usr/sbin/* | /usr/lib/* | */nix/store/* | */snap/* | */go/bin/*)
    if [ "${FORCE:-0}" != 1 ]; then
      die "$DEST is in a package-manager path; upgrade with your package manager or set FORCE=1"
    fi
    printf 'install.sh: warning: overwriting package-managed path %s\n' "$DEST" >&2
    ;;
esac
if [ -L "$DEST" ]; then
  if [ "${FORCE:-0}" != 1 ]; then
    die "$DEST is a symlink not owned by install.sh; remove it or set FORCE=1 to replace"
  fi
  printf 'install.sh: warning: replacing symlink %s\n' "$DEST" >&2
elif [ -e "$DEST" ]; then
  # shellcheck disable=SC2012 # DEST ends in /webtile-focus and ls -ldn prints numeric UID portably on Linux and macOS.
  OWNER_UID=$(ls -ldn "$DEST" | awk '{ print $3 }')
  CUR_UID=$(id -u)
  if [ "$OWNER_UID" != "$CUR_UID" ]; then
    if [ "${FORCE:-0}" != 1 ]; then
      die "$DEST is owned by uid $OWNER_UID (current uid $CUR_UID); remove it or set FORCE=1 to overwrite"
    fi
    printf 'install.sh: warning: overwriting %s owned by uid %s\n' "$DEST" "$OWNER_UID" >&2
  elif ! LC_ALL=C grep -q -F "$MODULE_MARKER" "$DEST" 2>/dev/null; then
    if [ "${FORCE:-0}" != 1 ]; then
      die "$DEST already exists and does not appear to be $BINARY; remove it or set FORCE=1 to overwrite"
    fi
    printf 'install.sh: warning: overwriting existing file %s\n' "$DEST" >&2
  fi
fi
INSTALL_TMP="$INSTALL_DIR/.${BINARY}.tmp.$$"
cp "$TMP_DIR/extract/$BINARY" "$INSTALL_TMP"
chmod 755 "$INSTALL_TMP"
mv -f "$INSTALL_TMP" "$DEST"
INSTALL_TMP=""

printf 'installed %s %s to %s/%s\n' "$BINARY" "$VERSION" "$INSTALL_DIR" "$BINARY"

# shell_profile sets PROFILE_FILE and PATH_LINE: the file that the user's login shell reads, and the line that puts
# INSTALL_DIR on PATH in that shell. PATH_LINE carries a marker comment so that the line is recognizable later.
shell_profile() {
  shell_name=${SHELL##*/}
  case "$shell_name" in
    zsh)
      PROFILE_FILE="${ZDOTDIR:-$HOME}/.zshrc"
      PATH_LINE="export PATH=\"$INSTALL_DIR:\$PATH\""
      ;;
    bash)
      if [ "$OS" = darwin ]; then
        PROFILE_FILE="$HOME/.bash_profile"
      else
        PROFILE_FILE="$HOME/.bashrc"
      fi
      PATH_LINE="export PATH=\"$INSTALL_DIR:\$PATH\""
      ;;
    fish)
      PROFILE_FILE="${XDG_CONFIG_HOME:-$HOME/.config}/fish/config.fish"
      PATH_LINE="fish_add_path \"$INSTALL_DIR\""
      ;;
    *)
      PROFILE_FILE="$HOME/.profile"
      PATH_LINE="export PATH=\"$INSTALL_DIR:\$PATH\""
      ;;
  esac
  PATH_LINE="$PATH_LINE # added by $BINARY install.sh"
}

# add_path_line appends PATH_LINE to PROFILE_FILE unless that exact line is already there.
add_path_line() {
  if [ -f "$PROFILE_FILE" ] && grep -Fqx -- "$PATH_LINE" "$PROFILE_FILE"; then
    printf 'already in %s\n' "$PROFILE_FILE"
    return 0
  fi
  mkdir -p -- "$(dirname -- "$PROFILE_FILE")"
  printf '%s\n' "$PATH_LINE" >> "$PROFILE_FILE"
  printf 'added to %s; open a new terminal to use %s\n' "$PROFILE_FILE" "$BINARY"
}

# PATH: when INSTALL_DIR is not on PATH, show the line for the user's shell and, with consent, add it to the profile.
# PATH_AT_START is 1 only when the directory was on PATH when this script started. Only then does setup register the bare
# name webtile-focus. A profile change made here does not count: a terminal or agent that is already running does not see it,
# so setup registers the absolute path, which works for every agent.
PATH_AT_START=0
case ":$PATH:" in
  *":$INSTALL_DIR:"*) PATH_AT_START=1 ;;
esac
if [ "$PATH_AT_START" = 0 ]; then
  shell_profile
  printf 'note: %s is not in PATH. For your shell, add this line to %s:\n  %s\n' "$INSTALL_DIR" "$PROFILE_FILE" "$PATH_LINE"
  if [ "$NO_MODIFY_PATH" = 1 ]; then
    printf 'note: --no-modify-path set; %s was not changed\n' "$PROFILE_FILE"
  elif [ "$ADD_TO_PATH" = 1 ]; then
    add_path_line
  elif tty_available; then
    printf 'Add it to %s? [Y/n] ' "$PROFILE_FILE" > /dev/tty
    answer=""
    IFS= read -r answer < /dev/tty || answer=n
    case "$answer" in
      "" | y | Y | yes | YES | Yes)
        add_path_line
        ;;
      *) printf 'note: %s was not changed\n' "$PROFILE_FILE" ;;
    esac
  else
    printf 'note: no terminal to ask on; %s was not changed. Add the line yourself, or rerun with --add-to-path\n' "$PROFILE_FILE"
  fi
fi

if [ "$RUN_SETUP" = 0 ]; then
  printf 'note: setup skipped; run "%s/%s setup" to connect %s to your agents\n' "$INSTALL_DIR" "$BINARY" "$BINARY"
  exit 0
fi

# ALLOW_ROOT=1 lets setup configure the root user's agents too; without it, setup refuses to run as root.
if [ "${ALLOW_ROOT:-0}" = 1 ] && [ "$HAS_ALLOW_ROOT_ARG" = 0 ]; then
  set -- "$@" --allow-root
fi

setup_status=0
if [ "$PATH_AT_START" = 1 ]; then
  PATH="$INSTALL_DIR:$PATH" "$DEST" setup "$@" || setup_status=$?
else
  "$DEST" setup "$@" || setup_status=$?
fi
exit "$setup_status"
