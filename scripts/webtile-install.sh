#!/bin/sh
# Unified installer for Webtile products (https://webtile.sh/install).
#
# Installs or uninstalls one or more Webtile binaries from GitHub releases, verifies each SHA-256
# checksum against checksums.txt, updates PATH once when needed, and coordinates setup (Q5: single
# combined preview + single confirmation across multiple products).
#
# Usage:
#   curl -fsSL https://webtile.sh/install | sh
#   curl -fsSL https://webtile.sh/install | sh -s -- --list
#   curl -fsSL https://webtile.sh/install | sh -s -- --products search --yes
#   curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,search --yes --harness claude
#   curl -fsSL https://webtile.sh/install | sh -s -- --all --yes
#   curl -fsSL https://webtile.sh/install | sh -s -- --uninstall search --yes
set -eu

# ---------------------------------------------------------------------------
# Product catalog: id|binary|repo|summary (synced with catalog.json)
# ---------------------------------------------------------------------------
WEBTILE_CATALOG='
scrape|webtile-scrape|webtile-oss/scrape|Single-binary web scraper and native MCP server.
focus|webtile-focus|webtile-oss/focus|Single-binary LSP code intelligence and native MCP server.
search|webtile-search|webtile-oss/search|Single-binary web and vertical search engine and native MCP server.
track|webtile-track|webtile-oss/track|Single-binary codebase bug-pattern memory and native MCP server.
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
  --list                   List available Webtile products and exit
  --products <csv|all>     Products to install (for example: search, scrape,search, all)
  --all                    Shortcut for --products all
  --uninstall <csv|all>    Uninstall selected Webtile products cleanly
  --dir <path>             Destination directory (overrides INSTALL_DIR; default: ~/.local/bin)
  --no-setup               Install binaries only; skip "<binary> setup"
  --dry-run                Preview planned install, uninstall, or setup actions without changing files
  --yes                    Apply setup/uninstall without prompting (D6: leaves update-check off unless --update-check=on)
  --add-to-path            Add INSTALL_DIR to your shell profile once without prompting
  --no-modify-path         Never edit a shell profile; print the PATH line instead
  --harness <csv>          Limit setup to specific agent harnesses
  --hooks <on|off>         Wire silent agent hooks for products that support them (default: ask interactively, off with --yes)
  --update-check <on|off>  Explicitly set daily release check preference
  --allow-root             Allow install/setup/uninstall as root (also needs ALLOW_ROOT=1)
  -h, --help               Show this help and exit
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

# shellcheck disable=SC2329 # cleanup runs from the EXIT trap.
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
  printf 'Select products by number, name, or "all" (comma-separated, e.g. 1,3 or search): ' > /dev/tty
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
  curl -fsSL https://webtile.sh/install | sh -s -- --products search --yes
  curl -fsSL https://webtile.sh/install | sh -s -- --products scrape,search --yes
  curl -fsSL https://webtile.sh/install | sh -s -- --all --yes
EOF
}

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

add_path_line() {
  if [ -f "$PROFILE_FILE" ] && grep -Fqx -- "$PATH_LINE" "$PROFILE_FILE"; then
    printf 'already in %s\n' "$PROFILE_FILE"
    return 0
  fi
  mkdir -p -- "$(dirname -- "$PROFILE_FILE")"
  printf '%s\n' "$PATH_LINE" >> "$PROFILE_FILE"
  printf 'added to %s; open a new terminal to use installed Webtile commands\n' "$PROFILE_FILE"
}

remove_path_line_if_empty() {
  [ "$NO_MODIFY_PATH" = 0 ] || return 0
  for rem_id in $(all_catalog_ids); do
    lookup_product "$rem_id"
    if [ -e "$INSTALL_DIR/$PROD_BIN" ] || [ -L "$INSTALL_DIR/$PROD_BIN" ]; then
      return 0
    fi
  done
  shell_profile
  if [ -f "$PROFILE_FILE" ] && grep -Fqx -- "$PATH_LINE" "$PROFILE_FILE"; then
    rp_tmp="$PROFILE_FILE.webtile-tmp.$$"
    (umask 077 && grep -Fvx -- "$PATH_LINE" "$PROFILE_FILE" > "$rp_tmp") || true
    cat "$rp_tmp" > "$PROFILE_FILE"
    rm -f -- "$rp_tmp"
    printf 'removed %s PATH entry from %s\n' "$INSTALL_DIR" "$PROFILE_FILE"
  fi
}

# list_daemon_pids prints this user's "<dest> serve|daemon" process ids. With mode "auto" it prints only
# daemons a client started on demand (serve --auto-started, or the "serve --listen off --socket" command
# line that earlier builds spawned); with mode "explicit" only the others; with "all" every one.
list_daemon_pids() {
  ldp_dest=$1
  ldp_mode=$2
  ps -u "$(id -u)" -o pid=,args= 2>/dev/null | awk -v target="$ldp_dest" -v mode="$ldp_mode" '
    {
      pid = $1
      line = $0
      sub(/^[ \t]*[0-9]+[ \t]+/, "", line)
      tlen = length(target)
      if (substr(line, 1, tlen) != target) {
        next
      }
      rest = substr(line, tlen + 1)
      if (rest !~ /^[ \t]+(serve|daemon)([ \t]|$)/) {
        next
      }
      auto = (rest ~ /[ \t]--auto-started(=true)?([ \t]|$)/ || rest ~ /^[ \t]+serve[ \t]+--listen[ \t]+off[ \t]+--socket[ \t]/)
      if (mode == "all" || (mode == "auto" && auto) || (mode == "explicit" && !auto)) {
        print pid
      }
    }
  ' || true
}

# stop_daemon_for_bin sends SIGTERM to this user's "<dest> serve|daemon" processes selected by mode (see
# list_daemon_pids; default "all") and sets SD_STOPPED to how many it signaled.
stop_daemon_for_bin() {
  sd_dest=$1
  sd_mode=${2:-all}
  SD_STOPPED=0
  for sd_pid in $(list_daemon_pids "$sd_dest" "$sd_mode"); do
    if kill -TERM "$sd_pid" 2>/dev/null; then
      SD_STOPPED=$((SD_STOPPED + 1))
    fi
  done
}

# refresh_daemons_after_install makes an update take effect for running daemons. Auto-started daemons keep
# running the old code until they exit, so they are stopped; the next use starts the new version. An
# active "<binary>.service" systemd user unit whose ExecStart runs this destination is restarted instead
# of killed (a SIGTERM exit would leave it stopped under Restart=on-failure). Any other explicitly started
# serve is left alone with a note.
refresh_daemons_after_install() {
  rd_dest=$1
  rd_bin=$2
  rd_ver=$3
  stop_daemon_for_bin "$rd_dest" auto
  if [ "$SD_STOPPED" -gt 0 ]; then
    printf 'stopped %s running %s daemon process(es) from the previous version; the next use starts %s\n' "$SD_STOPPED" "$rd_bin" "$rd_ver"
  fi
  if command -v systemctl >/dev/null 2>&1 && systemctl --user is-active --quiet "$rd_bin.service" 2>/dev/null &&
    systemctl --user show -p ExecStart --value "$rd_bin.service" 2>/dev/null | grep -qF "path=$rd_dest "; then
    if systemctl --user try-restart "$rd_bin.service" 2>/dev/null; then
      printf 'restarted the %s.service user unit so it runs %s\n' "$rd_bin" "$rd_ver"
      return 0
    fi
    printf 'note: could not restart %s.service; run "systemctl --user restart %s.service"\n' "$rd_bin" "$rd_bin"
    return 0
  fi
  rd_explicit=$(list_daemon_pids "$rd_dest" explicit | tr '\n' ' ')
  if [ -n "$rd_explicit" ]; then
    printf 'note: an explicitly started "%s serve" (pid %s) still runs the previous version; restart it to use %s\n' "$rd_bin" "${rd_explicit% }" "$rd_ver"
  fi
}

LIST_ONLY=0
SHOW_HELP=0
RUN_SETUP=1
DRY_RUN=0
HAS_YES=0
HAS_UPDATE_CHECK=0
HOOKS_OPT=""
ADD_TO_PATH=0
NO_MODIFY_PATH=0
HAS_ALLOW_ROOT_ARG=0
PRODUCTS_SET=0
RAW_PRODUCTS=""
UNINSTALL_SET=0
RAW_UNINSTALL=""
DIR_OVERRIDE=""

if [ -n "${PRODUCTS+x}" ]; then
  PRODUCTS_SET=1
  RAW_PRODUCTS=$PRODUCTS
fi
if [ "${NO_SETUP:-0}" = 1 ]; then
  RUN_SETUP=0
fi

# Clear positional params after reading into loop via ARG_COUNT so setup flags stay intact.
ARG_COUNT=$#
while [ "$ARG_COUNT" -gt 0 ]; do
  arg=$1
  shift
  ARG_COUNT=$((ARG_COUNT - 1))
  case "$arg" in
    --list) LIST_ONLY=1 ;;
    -h | --help) SHOW_HELP=1 ;;
    --no-setup) RUN_SETUP=0 ;;
    --dry-run)
      DRY_RUN=1
      set -- "$@" "$arg"
      ;;
    --yes)
      HAS_YES=1
      set -- "$@" "$arg"
      ;;
    --add-to-path) ADD_TO_PATH=1 ;;
    --no-modify-path) NO_MODIFY_PATH=1 ;;
    --dir)
      [ "$ARG_COUNT" -gt 0 ] || die "--dir requires a directory path"
      DIR_OVERRIDE=$1
      shift
      ARG_COUNT=$((ARG_COUNT - 1))
      ;;
    --dir=*)
      DIR_OVERRIDE=${arg#--dir=}
      ;;
    --all)
      PRODUCTS_SET=1
      RAW_PRODUCTS="${RAW_PRODUCTS:+$RAW_PRODUCTS,}all"
      ;;
    --products)
      [ "$ARG_COUNT" -gt 0 ] || die "--products requires a value (for example --products search or --products all)"
      val=$1
      shift
      ARG_COUNT=$((ARG_COUNT - 1))
      PRODUCTS_SET=1
      RAW_PRODUCTS="${RAW_PRODUCTS:+$RAW_PRODUCTS,}$val"
      ;;
    --products=*)
      val=${arg#--products=}
      PRODUCTS_SET=1
      RAW_PRODUCTS="${RAW_PRODUCTS:+$RAW_PRODUCTS,}$val"
      ;;
    --uninstall)
      [ "$ARG_COUNT" -gt 0 ] || die "--uninstall requires a product list or all"
      val=$1
      shift
      ARG_COUNT=$((ARG_COUNT - 1))
      UNINSTALL_SET=1
      RAW_UNINSTALL="${RAW_UNINSTALL:+$RAW_UNINSTALL,}$val"
      ;;
    --uninstall=*)
      val=${arg#--uninstall=}
      UNINSTALL_SET=1
      RAW_UNINSTALL="${RAW_UNINSTALL:+$RAW_UNINSTALL,}$val"
      ;;
    --hooks)
      [ "$ARG_COUNT" -gt 0 ] || die "--hooks requires on or off"
      val=$1
      shift
      ARG_COUNT=$((ARG_COUNT - 1))
      case "$val" in
        on | off) HOOKS_OPT=$val ;;
        *) die "--hooks must be on or off (got: $val)" ;;
      esac
      ;;
    --hooks=*)
      val=${arg#--hooks=}
      case "$val" in
        on | off) HOOKS_OPT=$val ;;
        *) die "--hooks must be on or off (got: $val)" ;;
      esac
      ;;
    --update-check)
      [ "$ARG_COUNT" -gt 0 ] || die "--update-check requires on or off"
      val=$1
      shift
      ARG_COUNT=$((ARG_COUNT - 1))
      HAS_UPDATE_CHECK=1
      set -- "$@" "--update-check=$val"
      ;;
    --update-check=*)
      HAS_UPDATE_CHECK=1
      set -- "$@" "$arg"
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
if [ "$PRODUCTS_SET" = 1 ] && [ "$UNINSTALL_SET" = 1 ]; then
  die "--products and --uninstall cannot be used together"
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

if [ -n "$DIR_OVERRIDE" ]; then
  INSTALL_DIR=$DIR_OVERRIDE
else
  INSTALL_DIR=${INSTALL_DIR:-${HOME:?HOME is not set}/.local/bin}
fi
case "$INSTALL_DIR" in
  /*) ;;
  *) INSTALL_DIR="$(pwd)/$INSTALL_DIR" ;;
esac

# Uninstall mode
if [ "$UNINSTALL_SET" = 1 ]; then
  resolve_products "$RAW_UNINSTALL" 0
  if [ "$DRY_RUN" = 1 ]; then
    printf 'dry run uninstall plan (INSTALL_DIR=%s):\n' "$INSTALL_DIR"
    for prod_id in $SELECTED_LIST; do
      lookup_product "$prod_id"
      dest="$INSTALL_DIR/$PROD_BIN"
      if [ -e "$dest" ] || [ -L "$dest" ]; then
        printf '  %s: would run %s setup --undo --yes and remove %s\n' "$PROD_ID" "$PROD_BIN" "$dest"
      else
        printf '  %s: %s not found in %s (nothing to remove)\n' "$PROD_ID" "$PROD_BIN" "$INSTALL_DIR"
      fi
    done
    exit 0
  fi

  if [ "$HAS_YES" = 0 ]; then
    if tty_available; then
      printf 'Uninstall %s from %s? [y/N] ' "$SELECTED_LIST" "$INSTALL_DIR" > /dev/tty
      ans=""
      IFS= read -r ans < /dev/tty || ans=n
      case "$ans" in
        y | Y | yes | YES | Yes) ;;
        *)
          printf 'uninstall cancelled; nothing removed\n'
          exit 0
          ;;
      esac
    else
      die "uninstall requires --yes when no terminal is available"
    fi
  fi

  for prod_id in $SELECTED_LIST; do
    lookup_product "$prod_id"
    dest="$INSTALL_DIR/$PROD_BIN"
    marker="github.com/$PROD_REPO"
    [ ! -d "$dest" ] || die "$dest is a directory; refusing to remove"
    if [ ! -e "$dest" ] && [ ! -L "$dest" ]; then
      printf '%s: not installed at %s\n' "$PROD_BIN" "$dest"
      continue
    fi
    safe_to_exec=1
    case "$dest" in
      */Cellar/* | */Caskroom/* | */homebrew/* | */linuxbrew/* | /usr/bin/* | /bin/* | /usr/sbin/* | /usr/lib/* | */nix/store/* | */snap/* | */go/bin/*)
        safe_to_exec=0
        if [ "${FORCE:-0}" != 1 ]; then
          die "$dest is in a package-manager path; uninstall with your package manager or set FORCE=1"
        fi
        printf 'webtile-install: warning: removing package-managed path %s\n' "$dest" >&2
        ;;
    esac
    if [ -L "$dest" ]; then
      safe_to_exec=0
      if [ "${FORCE:-0}" != 1 ]; then
        die "$dest is a symlink not owned by webtile-install; remove it or set FORCE=1"
      fi
      printf 'webtile-install: warning: removing symlink %s\n' "$dest" >&2
    else
      # shellcheck disable=SC2012 # dest ends in /$PROD_BIN and ls -ldn prints numeric UID portably.
      un_owner_uid=$(ls -ldn "$dest" | awk '{ print $3 }')
      un_cur_uid=$(id -u)
      if [ "$un_owner_uid" != "$un_cur_uid" ]; then
        safe_to_exec=0
        if [ "${FORCE:-0}" != 1 ]; then
          die "$dest is owned by uid $un_owner_uid (current uid $un_cur_uid); refusing to remove (set FORCE=1 to override)"
        fi
        printf 'webtile-install: warning: removing %s owned by uid %s\n' "$dest" "$un_owner_uid" >&2
      fi
      if [ ! -f "$dest" ] || ! LC_ALL=C grep -q -F "$marker" "$dest" 2>/dev/null; then
        safe_to_exec=0
        if [ "${FORCE:-0}" != 1 ]; then
          die "$dest does not carry $marker marker; refusing to remove (set FORCE=1 to override)"
        fi
        printf 'webtile-install: warning: removing unmarked file %s without executing it\n' "$dest" >&2
      fi
    fi
    if [ "$RUN_SETUP" = 1 ] && [ "$safe_to_exec" = 1 ] && [ -x "$dest" ]; then
      "$dest" setup --undo --yes || true
    fi
    if [ "$safe_to_exec" = 1 ]; then
      stop_daemon_for_bin "$dest"
    fi
    rm -f -- "$dest"
    printf 'removed %s from %s\n' "$PROD_BIN" "$dest"
  done
  remove_path_line_if_empty
  exit 0
fi

if [ "$PRODUCTS_SET" = 1 ]; then
  resolve_products "$RAW_PRODUCTS" 0
elif tty_available; then
  prompt_products_tty
else
  print_non_interactive_guidance
  exit 0
fi

if [ "$DRY_RUN" = 1 ]; then
  printf 'dry run install plan (INSTALL_DIR=%s):\n' "$INSTALL_DIR"
  for prod_id in $SELECTED_LIST; do
    lookup_product "$prod_id"
    printf '  %s: would install %s (%s) to %s/%s\n' "$PROD_ID" "$PROD_BIN" "$PROD_REPO" "$INSTALL_DIR" "$PROD_BIN"
  done
  if [ "$RUN_SETUP" = 1 ]; then
    printf '  setup: would run "<binary> setup" for selected products\n'
  else
    printf '  setup: skipped (--no-setup)\n'
  fi
  exit 0
fi

PATH_AT_START=0
case ":$PATH:" in
  *":$INSTALL_DIR:"*) PATH_AT_START=1 ;;
esac

TMP_DIR=$(mktemp -d) || die "mktemp -d failed"
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

mkdir -p "$INSTALL_DIR"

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

  ip_expected=$(awk -v name="$ip_asset" '{ f = $2; sub(/^\*/, "", f); if (f == name) { count++; sum = $1 } } END { if (count == 1) print sum }' \
    "$CUR_TMP_SUMS")
  [ -n "$ip_expected" ] || die "checksums.txt has no unique entry for $ip_asset"

  ip_actual=$(sha256_of "$CUR_TMP_ASSET")
  if [ "$ip_actual" != "$ip_expected" ]; then
    die "SHA-256 mismatch for $ip_asset: expected $ip_expected, got $ip_actual"
  fi

  tar -xzf "$CUR_TMP_ASSET" -C "$CUR_TMP_EXTRACT" "$PROD_BIN"
  [ ! -L "$CUR_TMP_BIN" ] && [ -f "$CUR_TMP_BIN" ] || die "archive $ip_asset does not contain regular $PROD_BIN"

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
    # shellcheck disable=SC2012 # ip_dest ends in /$PROD_BIN and ls -ldn prints numeric UID portably.
    ip_owner_uid=$(ls -ldn "$ip_dest" | awk '{ print $3 }')
    ip_cur_uid=$(id -u)
    if [ "$ip_owner_uid" != "$ip_cur_uid" ]; then
      if [ "${FORCE:-0}" != 1 ]; then
        die "$ip_dest is owned by uid $ip_owner_uid (current uid $ip_cur_uid); remove it or set FORCE=1 to overwrite"
      fi
      printf 'webtile-install: warning: overwriting %s owned by uid %s\n' "$ip_dest" "$ip_owner_uid" >&2
    elif [ ! -f "$ip_dest" ] || ! LC_ALL=C grep -q -F "$ip_marker" "$ip_dest" 2>/dev/null; then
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
  refresh_daemons_after_install "$ip_dest" "$PROD_BIN" "$ip_ver"
}

INSTALLED_BINS=""
for prod_id in $SELECTED_LIST; do
  install_product "$prod_id"
  INSTALLED_BINS="${INSTALLED_BINS:+$INSTALLED_BINS }$PROD_BIN"
done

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

supports_hooks_flag() {
  "$1" setup --help 2>&1 | grep -Eq '(^|[[:space:]])--?hooks([[:space:]=]|$)'
}

run_product_setup() {
  rps_bin=$1
  shift
  if [ "$PATH_AT_START" = 1 ]; then
    PATH="$INSTALL_DIR:$PATH" "$INSTALL_DIR/$rps_bin" setup "$@"
  else
    "$INSTALL_DIR/$rps_bin" setup "$@"
  fi
}

# Q5: Coordinated single preview + single confirmation across multiple installed products.
if [ "$HAS_YES" = 0 ] && tty_available; then
  printf '\nCombined setup preview:\n'
  for bin in $INSTALLED_BINS; do
    printf -- '--- %s ---\n' "$bin"
    if [ -n "$HOOKS_OPT" ] && supports_hooks_flag "$INSTALL_DIR/$bin"; then
      run_product_setup "$bin" --dry-run "$@" "--hooks=$HOOKS_OPT" || true
    else
      run_product_setup "$bin" --dry-run "$@" || true
    fi
  done

  printf 'Apply setup for %s? [Y/n] ' "$INSTALLED_BINS" > /dev/tty
  apply_ans=""
  IFS= read -r apply_ans < /dev/tty || apply_ans=n
  case "$apply_ans" in
    "" | y | Y | yes | YES | Yes) ;;
    *)
      printf 'setup skipped; nothing changed in agent configs\n'
      exit 0
      ;;
  esac

  if [ -z "$HOOKS_OPT" ]; then
    ANY_HOOKS=0
    for bin in $INSTALLED_BINS; do
      if supports_hooks_flag "$INSTALL_DIR/$bin"; then
        ANY_HOOKS=1
        break
      fi
    done
    if [ "$ANY_HOOKS" = 1 ]; then
      printf 'Wire silent agent hooks for products that support them? [y/N] ' > /dev/tty
      hooks_ans=""
      IFS= read -r hooks_ans < /dev/tty || hooks_ans=n
      case "$hooks_ans" in
        y | Y | yes | YES | Yes) HOOKS_OPT=on ;;
        *) HOOKS_OPT=off ;;
      esac
    fi
  fi

  if [ "$HAS_UPDATE_CHECK" = 0 ]; then
    printf 'Enable opt-in daily release checks for installed Webtile tools? [y/N] ' > /dev/tty
    uc_ans=""
    IFS= read -r uc_ans < /dev/tty || uc_ans=n
    case "$uc_ans" in
      y | Y | yes | YES | Yes)
        set -- "$@" --update-check=on
        ;;
      *)
        set -- "$@" --update-check=off
        ;;
    esac
  fi
  set -- "$@" --yes
fi

# D6: --yes reaches setup as given; without an explicit --update-check, the daily release check stays off.
if [ "$HAS_YES" = 1 ] && [ "$HAS_UPDATE_CHECK" = 0 ]; then
  set -- "$@" --update-check=off
fi

overall_status=0
for bin in $INSTALLED_BINS; do
  setup_status=0
  if [ -n "$HOOKS_OPT" ] && supports_hooks_flag "$INSTALL_DIR/$bin"; then
    run_product_setup "$bin" "$@" "--hooks=$HOOKS_OPT" || setup_status=$?
  else
    run_product_setup "$bin" "$@" || setup_status=$?
  fi
  if [ "$setup_status" -ne 0 ] && [ "$overall_status" = 0 ]; then
    overall_status=$setup_status
  fi
done
exit "$overall_status"
