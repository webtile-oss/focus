#!/bin/sh
# Unified installer for Webtile products (https://webtile.sh/install).
#
# Installs one or more Webtile binaries from GitHub releases, verifies each SHA-256 checksum against checksums.txt,
# updates PATH once when needed, and runs "<binary> setup" for each installed product.
#
# Usage:
#   curl -fsSL https://webtile.sh/install | sh
#   curl -fsSL https://webtile.sh/install | sh -s -- --list
#   curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
#   curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,focus --yes --harness claude
#   curl -fsSL https://webtile.sh/install | sh -s -- --products all --yes
#
# Install flags, consumed here:
#   --list             Print available Webtile products (id, binary, repo, summary) and exit 0.
#   --products <list>  Comma-separated product IDs (for example focus or scrape,focus) or "all". Same as PRODUCTS=...
#   --no-setup         Install binaries only; do not run "<binary> setup". Same as NO_SETUP=1.
#   --add-to-path      When INSTALL_DIR is not on PATH, add it to your shell profile once without asking.
#   --no-modify-path   Never edit a shell profile; print the line to add instead.
#   -h, --help         Show usage and exit 0.
#
# Every other argument (for example --yes, --harness claude,codex, --dry-run, --allow-root) is forwarded to each
# installed product's "<binary> setup".
#
# Environment:
#   PRODUCTS         Comma-separated product IDs or "all" when --products is omitted.
#   VERSION          Release version override for all selected products (with or without leading v).
#   VERSION_<ID>     Per-product release version override (for example VERSION_FOCUS=0.1.0, VERSION_SCRAPE=0.2.0).
#   INSTALL_DIR      Destination directory for all binaries. Default: $HOME/.local/bin.
#   BASE_URL         Override base URL for offline tests or mirrors. Supports both per-product layout
#                    (<BASE_URL>/<id>/checksums.txt and <BASE_URL>/<id>/<asset>) and flat layout
#                    (<BASE_URL>/checksums.txt and <BASE_URL>/<asset>).
#   BASE_URL_<ID>    Per-product base URL override (for example BASE_URL_FOCUS=http://127.0.0.1:8080/focus).
#   ALLOW_ROOT       Set to 1 to allow installing as root (uid 0). Default: 0 (refused). Passes --allow-root to setup.
#   FORCE            Set to 1 to overwrite an existing binary not owned by the product/current user.
#   NO_SETUP         Set to 1 to skip "<binary> setup". Default: 0.
set -eu

# ---------------------------------------------------------------------------
# Product catalog: id|binary|repo|summary
# To add a new Webtile product (for example search), append one line here.
# ---------------------------------------------------------------------------
WEBTILE_CATALOG='
scrape|webtile-scrape|webtile-oss/scrape|Single-binary web scraper and native MCP server.
focus|webtile-focus|webtile-oss/focus|Single-binary LSP code intelligence and native MCP server.
'

TMP_DIR=""
CUR_TMP_ASSET=""
CUR_TMP_SUMS=""
CUR_TMP_BIN=""
CUR_TMP_EXTRACT=""
CUR_TMP_PROD=""
INSTALL_TMP=""

die() {
  printf 'webtile-install: %s\n' "$*" >&2
  exit 1
}

usage() {
  cat <<'EOF'
Usage: webtile-install.sh [install flags] [setup flags]

Install flags:
  --list                List available Webtile products and exit
  --products <csv|all>  Products to install (for example: focus, scrape,focus, all)
  --no-setup            Install binaries only; skip "<binary> setup"
  --add-to-path         Add INSTALL_DIR to your shell profile once without prompting
  --no-modify-path      Never edit a shell profile; print the PATH line instead
  -h, --help            Show this help and exit

Setup flags (forwarded to each installed "<binary> setup"):
  --yes                 Accept setup plan without prompting
  --harness <csv>       Limit setup to specific agent harnesses (for example: claude,codex)
  --dry-run             Print the setup plan without changing anything
  --allow-root          Allow setup to configure agents as root (also needs ALLOW_ROOT=1)

Examples:
  curl -fsSL https://webtile.sh/install | sh
  curl -fsSL https://webtile.sh/install | sh -s -- --list
  curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
  curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,focus --yes
  curl -fsSL https://webtile.sh/install | sh -s -- --products all --yes
EOF
}

print_catalog() {
  printf 'Available Webtile products:\n'
  printf '%s\n' "$WEBTILE_CATALOG" | while IFS='|' read -r c_id c_bin c_repo c_summary; do
    [ -n "$c_id" ] || continue
    printf '  %-8s %-16s %-22s %s\n' "$c_id" "$c_bin" "$c_repo" "$c_summary"
  done
}

all_catalog_ids() {
  printf '%s\n' "$WEBTILE_CATALOG" | awk -F'|' 'NF >= 4 && $1 != "" { ids = (ids == "" ? $1 : ids " " $1) } END { print ids }'
}

lookup_product() {
  lp_row=$(printf '%s\n' "$WEBTILE_CATALOG" | awk -F'|' -v target="$1" '$1 == target { print; exit }')
  [ -n "$lp_row" ] || return 1
  PROD_ID=${lp_row%%|*}
  lp_rest=${lp_row#*|}
  PROD_BIN=${lp_rest%%|*}
  lp_rest=${lp_rest#*|}
  PROD_REPO=${lp_rest%%|*}
  return 0
}

lookup_product_by_index() {
  printf '%s\n' "$WEBTILE_CATALOG" | awk -F'|' -v idx="$1" 'NF >= 4 && $1 != "" { n++; if (n == idx) { print $1; exit } }'
}

# fetch_text HTTPS_ONLY URL prints the response body of URL to stdout.
fetch_text() {
  ft_https=$1
  ft_url=$2
  if command -v curl >/dev/null 2>&1; then
    if [ "$ft_https" = 1 ]; then
      curl -fsSL --proto '=https' --proto-redir '=https' "$ft_url"
    else
      curl -fsSL "$ft_url"
    fi
  elif command -v wget >/dev/null 2>&1; then
    if [ "$ft_https" = 1 ]; then
      case "$ft_url" in
        https://*) ;;
        *) die "refusing non-HTTPS URL: $ft_url" ;;
      esac
    fi
    wget -q -O - "$ft_url"
  else
    die "curl or wget is required"
  fi
}

# fetch_to_file HTTPS_ONLY URL DEST downloads URL into DEST.
fetch_to_file() {
  ff_https=$1
  ff_url=$2
  ff_dest=$3
  if command -v curl >/dev/null 2>&1; then
    if [ "$ff_https" = 1 ]; then
      curl -fsSL --proto '=https' --proto-redir '=https' -o "$ff_dest" "$ff_url"
    else
      curl -fsSL -o "$ff_dest" "$ff_url"
    fi
  elif command -v wget >/dev/null 2>&1; then
    if [ "$ff_https" = 1 ]; then
      case "$ff_url" in
        https://*) ;;
        *) die "refusing non-HTTPS URL: $ff_url" ;;
      esac
    fi
    wget -q -O "$ff_dest" "$ff_url"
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

cleanup_current_product_tmp() {
  if [ -n "$CUR_TMP_ASSET" ]; then
    rm -f -- "$CUR_TMP_ASSET"
    CUR_TMP_ASSET=""
  fi
  if [ -n "$CUR_TMP_SUMS" ]; then
    rm -f -- "$CUR_TMP_SUMS"
    CUR_TMP_SUMS=""
  fi
  if [ -n "$CUR_TMP_BIN" ]; then
    rm -f -- "$CUR_TMP_BIN"
    CUR_TMP_BIN=""
  fi
  if [ -n "$CUR_TMP_EXTRACT" ] && [ -d "$CUR_TMP_EXTRACT" ]; then
    rmdir -- "$CUR_TMP_EXTRACT" 2>/dev/null || true
    CUR_TMP_EXTRACT=""
  fi
  if [ -n "$CUR_TMP_PROD" ] && [ -d "$CUR_TMP_PROD" ]; then
    rmdir -- "$CUR_TMP_PROD" 2>/dev/null || true
    CUR_TMP_PROD=""
  fi
}

# cleanup removes only the files and directories that this run created under TMP_DIR, and any unfinished staged binary.
# shellcheck disable=SC2329 # cleanup runs from the EXIT trap, which shellcheck does not follow.
cleanup() {
  cleanup_current_product_tmp
  if [ -n "$TMP_DIR" ] && [ -d "$TMP_DIR" ]; then
    rmdir -- "$TMP_DIR" 2>/dev/null || true
  fi
  if [ -n "$INSTALL_TMP" ] && [ -f "$INSTALL_TMP" ]; then
    rm -f -- "$INSTALL_TMP"
  fi
}

tty_available() {
  ( exec < /dev/tty ) 2>/dev/null
}

# resolve_products RAW ALLOW_NUMBERS sets SELECTED_LIST to space-separated unique product IDs.
resolve_products() {
  rp_raw=$1
  rp_allow_num=$2
  SELECTED_LIST=""
  rp_tokens=$(printf '%s' "$rp_raw" | tr ',\t' '  ' | tr '[:upper:]' '[:lower:]')
  set -f
  for rp_tok in $rp_tokens; do
    [ -n "$rp_tok" ] || continue
    if [ "$rp_tok" = "all" ] || { [ "$rp_allow_num" = 1 ] && [ "$rp_tok" = "a" ]; }; then
      rp_all=$(all_catalog_ids)
      for rp_id in $rp_all; do
        case " $SELECTED_LIST " in
          *" $rp_id "*) ;;
          *) SELECTED_LIST="${SELECTED_LIST:+$SELECTED_LIST }$rp_id" ;;
        esac
      done
      continue
    fi
    rp_resolved=""
    if [ "$rp_allow_num" = 1 ]; then
      case "$rp_tok" in
        *[!0-9]*) ;;
        [0-9]*)
          rp_resolved=$(lookup_product_by_index "$rp_tok")
          [ -n "$rp_resolved" ] || { set +f; die "unknown product number: $rp_tok"; }
          ;;
      esac
    fi
    if [ -z "$rp_resolved" ]; then
      if lookup_product "$rp_tok"; then
        rp_resolved=$PROD_ID
      else
        set +f
        die "unknown product: $rp_tok (valid products: $(all_catalog_ids), all; run with --list to inspect)"
      fi
    fi
    case " $SELECTED_LIST " in
      *" $rp_resolved "*) ;;
      *) SELECTED_LIST="${SELECTED_LIST:+$SELECTED_LIST }$rp_resolved" ;;
    esac
  done
  set +f
  [ -n "$SELECTED_LIST" ] || die "no products selected; specify --products <list|all> or run with --list"
}

prompt_products_tty() {
  printf 'Available Webtile products:\n' > /dev/tty
  pt_idx=0
  printf '%s\n' "$WEBTILE_CATALOG" | while IFS='|' read -r pt_id pt_bin _pt_repo pt_summary; do
    [ -n "$pt_id" ] || continue
    pt_idx=$((pt_idx + 1))
    printf '  %d) %-8s - %s (%s)\n' "$pt_idx" "$pt_id" "$pt_summary" "$pt_bin" > /dev/tty
  done
  printf '  a) %-8s - Install all Webtile products\n' "all" > /dev/tty
  printf 'Select products by number, name, or "all" (comma-separated, e.g. 1,2 or focus): ' > /dev/tty
  pt_answer=""
  if ! IFS= read -r pt_answer < /dev/tty; then
    printf '\nno products selected; nothing installed\n' >&2
    exit 0
  fi
  pt_trimmed=$(printf '%s' "$pt_answer" | tr -d ' \t\r\n')
  case "$(printf '%s' "$pt_trimmed" | tr '[:upper:]' '[:lower:]')" in
    "" | q | quit)
      printf 'no products selected; nothing installed\n'
      exit 0
      ;;
  esac
  resolve_products "$pt_answer" 1
}

print_non_interactive_guidance() {
  printf 'No products selected and no terminal available to prompt. Nothing was installed.\n\n'
  print_catalog
  cat <<'EOF'

Re-run with --products <list|all> (or set PRODUCTS=...):
  curl -fsSL https://webtile.sh/install | sh -s -- --list
  curl -fsSL https://webtile.sh/install | sh -s -- --products focus --yes
  curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,focus --yes
  curl -fsSL https://webtile.sh/install | sh -s -- --products all --yes
EOF
}

# Parse CLI flags while keeping all forwarded setup arguments intact in "$@".
LIST_ONLY=0
SHOW_HELP=0
RUN_SETUP=1
ADD_TO_PATH=0
NO_MODIFY_PATH=0
HAS_ALLOW_ROOT_ARG=0
PRODUCTS_SET=0
RAW_PRODUCTS=""

if [ -n "${PRODUCTS+x}" ]; then
  PRODUCTS_SET=1
  RAW_PRODUCTS=$PRODUCTS
fi
if [ "${NO_SETUP:-0}" = 1 ]; then
  RUN_SETUP=0
fi

ARG_COUNT=$#
while [ "$ARG_COUNT" -gt 0 ]; do
  arg=$1
  shift
  ARG_COUNT=$((ARG_COUNT - 1))
  case "$arg" in
    --list) LIST_ONLY=1 ;;
    -h | --help) SHOW_HELP=1 ;;
    --no-setup) RUN_SETUP=0 ;;
    --add-to-path) ADD_TO_PATH=1 ;;
    --no-modify-path) NO_MODIFY_PATH=1 ;;
    --products)
      [ "$ARG_COUNT" -gt 0 ] || die "--products requires a value (for example --products focus or --products all)"
      val=$1
      shift
      ARG_COUNT=$((ARG_COUNT - 1))
      PRODUCTS_SET=1
      if [ -n "$RAW_PRODUCTS" ]; then
        RAW_PRODUCTS="$RAW_PRODUCTS,$val"
      else
        RAW_PRODUCTS=$val
      fi
      ;;
    --products=*)
      val=${arg#--products=}
      PRODUCTS_SET=1
      if [ -n "$RAW_PRODUCTS" ]; then
        RAW_PRODUCTS="$RAW_PRODUCTS,$val"
      else
        RAW_PRODUCTS=$val
      fi
      ;;
    --allow-root)
      HAS_ALLOW_ROOT_ARG=1
      set -- "$@" "$arg"
      ;;
    *)
      set -- "$@" "$arg"
      ;;
  esac
done

if [ "$SHOW_HELP" = 1 ]; then
  usage
  exit 0
fi

if [ "$LIST_ONLY" = 1 ]; then
  print_catalog
  exit 0
fi

if [ "$ADD_TO_PATH" = 1 ] && [ "$NO_MODIFY_PATH" = 1 ]; then
  die "--add-to-path and --no-modify-path cannot be used together"
fi

if [ "$PRODUCTS_SET" = 1 ]; then
  resolve_products "$RAW_PRODUCTS" 0
elif tty_available; then
  prompt_products_tty
else
  print_non_interactive_guidance
  exit 0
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

INSTALL_DIR=${INSTALL_DIR:-${HOME:?HOME is not set}/.local/bin}
case "$INSTALL_DIR" in
  /*) ;;
  *) INSTALL_DIR="$(pwd)/$INSTALL_DIR" ;;
esac

# Check PATH before installing or editing any shell profile.
PATH_AT_START=0
case ":$PATH:" in
  *":$INSTALL_DIR:"*) PATH_AT_START=1 ;;
esac

TMP_DIR=$(mktemp -d) || die "mktemp -d failed"
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

mkdir -p "$INSTALL_DIR"

# install_product ID downloads, verifies, and atomically installs one catalog product into INSTALL_DIR.
install_product() {
  lookup_product "$1" || die "internal error: unknown product $1"
  ip_upper=$(printf '%s' "$PROD_ID" | tr '[:lower:]-' '[:upper:]_')
  case "$ip_upper" in
    *[!A-Z0-9_]*) die "invalid catalog product ID: $PROD_ID" ;;
  esac

  eval "ip_ver=\${VERSION_${ip_upper}:-}"
  if [ -z "$ip_ver" ]; then
    ip_ver=${VERSION:-}
  fi
  eval "ip_base_override=\${BASE_URL_${ip_upper}:-}"

  if [ -n "$ip_base_override" ] || [ -n "${BASE_URL:-}" ]; then
    ip_https_only=0
  else
    ip_https_only=1
  fi

  if [ -z "$ip_ver" ]; then
    ip_ver=$(fetch_text 1 "https://api.github.com/repos/$PROD_REPO/releases/latest" |
      sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1)
    [ -n "$ip_ver" ] || die "could not read the latest release version for $PROD_ID ($PROD_REPO) from the GitHub API"
  fi
  ip_ver=${ip_ver#v}

  ip_asset="${PROD_BIN}_${ip_ver}_${OS}_${ARCH}.tar.gz"
  ip_marker="github.com/$PROD_REPO"

  CUR_TMP_PROD="$TMP_DIR/$PROD_ID"
  CUR_TMP_EXTRACT="$CUR_TMP_PROD/extract"
  CUR_TMP_SUMS="$CUR_TMP_PROD/checksums.txt"
  CUR_TMP_ASSET="$CUR_TMP_PROD/$ip_asset"
  CUR_TMP_BIN="$CUR_TMP_EXTRACT/$PROD_BIN"
  mkdir -p "$CUR_TMP_EXTRACT"

  if [ -n "$ip_base_override" ]; then
    ip_base=${ip_base_override%/}
    fetch_to_file "$ip_https_only" "$ip_base/checksums.txt" "$CUR_TMP_SUMS" ||
      die "download failed: $ip_base/checksums.txt"
  elif [ -n "${BASE_URL:-}" ]; then
    ip_root=${BASE_URL%/}
    if fetch_to_file 0 "$ip_root/$PROD_ID/checksums.txt" "$CUR_TMP_SUMS" 2>/dev/null; then
      ip_base="$ip_root/$PROD_ID"
    elif fetch_to_file 0 "$ip_root/checksums.txt" "$CUR_TMP_SUMS"; then
      ip_base="$ip_root"
    else
      die "download failed: $ip_root/$PROD_ID/checksums.txt (and $ip_root/checksums.txt)"
    fi
  else
    ip_base="https://github.com/$PROD_REPO/releases/download/v$ip_ver"
    fetch_to_file 1 "$ip_base/checksums.txt" "$CUR_TMP_SUMS" ||
      die "download failed: $ip_base/checksums.txt"
  fi

  fetch_to_file "$ip_https_only" "$ip_base/$ip_asset" "$CUR_TMP_ASSET" ||
    die "download failed: $ip_base/$ip_asset"

  ip_expected=$(awk -v name="$ip_asset" '$2 == name { count++; sum = $1 } END { if (count == 1) print sum }' \
    "$CUR_TMP_SUMS")
  [ -n "$ip_expected" ] || die "checksums.txt has no unique entry for $ip_asset"

  ip_actual=$(sha256_of "$CUR_TMP_ASSET")
  if [ "$ip_actual" != "$ip_expected" ]; then
    die "SHA-256 mismatch for $ip_asset: expected $ip_expected, got $ip_actual"
  fi

  tar -xzf "$CUR_TMP_ASSET" -C "$CUR_TMP_EXTRACT" "$PROD_BIN"
  [ -f "$CUR_TMP_BIN" ] || die "archive $ip_asset does not contain $PROD_BIN"

  ip_dest="$INSTALL_DIR/$PROD_BIN"
  [ ! -d "$ip_dest" ] || die "$ip_dest is a directory; remove it or set INSTALL_DIR"
  case "$ip_dest" in
    */Cellar/* | */Caskroom/* | */homebrew/* | */linuxbrew/* | /usr/bin/* | /bin/* | /usr/sbin/* | /usr/lib/* | */nix/store/* | */snap/* | */go/bin/*)
      if [ "${FORCE:-0}" != 1 ]; then
        die "$ip_dest is in a package-manager path; upgrade with your package manager or set FORCE=1"
      fi
      printf 'webtile-install: warning: overwriting package-managed path %s\n' "$ip_dest" >&2
      ;;
  esac
  if [ -L "$ip_dest" ]; then
    if [ "${FORCE:-0}" != 1 ]; then
      die "$ip_dest is a symlink not owned by webtile-install; remove it or set FORCE=1 to replace"
    fi
    printf 'webtile-install: warning: replacing symlink %s\n' "$ip_dest" >&2
  elif [ -e "$ip_dest" ]; then
    # shellcheck disable=SC2012 # ip_dest ends in /$PROD_BIN and ls -ldn prints numeric UID portably on Linux and macOS.
    ip_owner_uid=$(ls -ldn "$ip_dest" | awk '{ print $3 }')
    ip_cur_uid=$(id -u)
    if [ "$ip_owner_uid" != "$ip_cur_uid" ]; then
      if [ "${FORCE:-0}" != 1 ]; then
        die "$ip_dest is owned by uid $ip_owner_uid (current uid $ip_cur_uid); remove it or set FORCE=1 to overwrite"
      fi
      printf 'webtile-install: warning: overwriting %s owned by uid %s\n' "$ip_dest" "$ip_owner_uid" >&2
    elif ! LC_ALL=C grep -q -F "$ip_marker" "$ip_dest" 2>/dev/null; then
      if [ "${FORCE:-0}" != 1 ]; then
        die "$ip_dest already exists and does not appear to be $PROD_BIN; remove it or set FORCE=1 to overwrite"
      fi
      printf 'webtile-install: warning: overwriting existing file %s\n' "$ip_dest" >&2
    fi
  fi

  INSTALL_TMP="$INSTALL_DIR/.${PROD_BIN}.tmp.$$"
  cp "$CUR_TMP_BIN" "$INSTALL_TMP"
  chmod 755 "$INSTALL_TMP"
  mv -f "$INSTALL_TMP" "$ip_dest"
  INSTALL_TMP=""

  cleanup_current_product_tmp
  printf 'installed %s %s to %s\n' "$PROD_BIN" "$ip_ver" "$ip_dest"
}

INSTALLED_BINS=""
for prod_id in $SELECTED_LIST; do
  install_product "$prod_id"
  INSTALLED_BINS="${INSTALLED_BINS:+$INSTALLED_BINS }$PROD_BIN"
done

# shell_profile sets PROFILE_FILE and PATH_LINE for the user's login shell.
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
  PATH_LINE="$PATH_LINE # added by webtile install"
}

# add_path_line appends PATH_LINE to PROFILE_FILE once.
add_path_line() {
  if [ -f "$PROFILE_FILE" ] && grep -Fqx -- "$PATH_LINE" "$PROFILE_FILE"; then
    printf 'already in %s\n' "$PROFILE_FILE"
    return 0
  fi
  mkdir -p -- "$(dirname -- "$PROFILE_FILE")"
  printf '%s\n' "$PATH_LINE" >> "$PROFILE_FILE"
  printf 'added to %s; open a new terminal to use installed Webtile commands\n' "$PROFILE_FILE"
}

# Update PATH once cleanly after all selected binaries are installed.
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
  for bin in $INSTALLED_BINS; do
    printf 'note: setup skipped; run "%s/%s setup" to connect %s to your agents\n' "$INSTALL_DIR" "$bin" "$bin"
  done
  exit 0
fi

if [ "${ALLOW_ROOT:-0}" = 1 ] && [ "$HAS_ALLOW_ROOT_ARG" = 0 ]; then
  set -- "$@" --allow-root
fi

overall_status=0
for bin in $INSTALLED_BINS; do
  setup_status=0
  if [ "$PATH_AT_START" = 1 ]; then
    PATH="$INSTALL_DIR:$PATH" "$INSTALL_DIR/$bin" setup "$@" || setup_status=$?
  else
    "$INSTALL_DIR/$bin" setup "$@" || setup_status=$?
  fi
  if [ "$setup_status" -ne 0 ] && [ "$overall_status" = 0 ]; then
    overall_status=$setup_status
  fi
done
exit "$overall_status"
