#!/bin/sh
# Offline test suite for scripts/install.sh and scripts/webtile-install.sh.
#
# Serves stub release tarballs (containing module ownership markers) and real SHA-256 checksums.txt over 127.0.0.1 on
# an OS-assigned ephemeral port using python3 -m http.server, strictly inside a mktemp directory under TMPDIR.
set -eu

if ! command -v python3 >/dev/null 2>&1; then
  echo "install_test.sh: python3 is required" >&2
  exit 1
fi

# Run detached from any controlling terminal so installers never read /dev/tty or touch real user config.
if [ -z "${INSTALL_TEST_DETACHED:-}" ]; then
  INSTALL_TEST_DETACHED=1
  export INSTALL_TEST_DETACHED
  exec python3 -c 'import os, sys; os.setsid(); os.execvp(sys.argv[1], sys.argv[1:])' sh "$0" "$@" < /dev/null
fi

cd -- "$(dirname -- "$0")/.." || { echo "install_test.sh: cannot enter repo root" >&2; exit 1; }

INSTALL_SCRIPT=${INSTALL_SCRIPT:-./scripts/install.sh}
UNIFIED_SCRIPT=${UNIFIED_SCRIPT:-./scripts/webtile-install.sh}
[ -f "$INSTALL_SCRIPT" ] || { echo "install_test.sh: missing $INSTALL_SCRIPT" >&2; exit 1; }
[ -f "$UNIFIED_SCRIPT" ] || { echo "install_test.sh: missing $UNIFIED_SCRIPT" >&2; exit 1; }
command -v curl >/dev/null 2>&1 || { echo "install_test.sh: curl is required" >&2; exit 1; }

if [ -z "${TMPDIR:-}" ]; then
  echo "install_test.sh: TMPDIR must be set (never writes to /tmp)" >&2
  exit 1
fi

WORK=$(mktemp -d -p "$TMPDIR" installtest.XXXXXX)
SERVER_PID=""
FOCUS_ASSET=""
FOCUS_ASSET_V2=""
SCRAPE_ASSET=""

rm_file() {
  if [ -e "$1" ] || [ -L "$1" ]; then
    rm -f -- "$1"
  fi
}

# cleanup removes only the exact files and directories created by this test run (never rm -rf).
# shellcheck disable=SC2329 # cleanup runs from the EXIT trap.
cleanup() {
  if [ -n "$SERVER_PID" ]; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  for f in \
    "$WORK/server.log" \
    "$WORK/out.log" \
    "$WORK/calls.log" \
    "$WORK/stage_focus/webtile-focus" \
    "$WORK/stage_focus_v2/webtile-focus" \
    "$WORK/stage_scrape/webtile-scrape" \
    "$WORK/multi/focus/checksums.txt" \
    "$WORK/multi/focus/${FOCUS_ASSET:-none}" \
    "$WORK/multi/focus/${FOCUS_ASSET_V2:-none}" \
    "$WORK/multi/scrape/checksums.txt" \
    "$WORK/multi/scrape/${SCRAPE_ASSET:-none}" \
    "$WORK/flat/checksums.txt" \
    "$WORK/flat/${FOCUS_ASSET:-none}" \
    "$WORK/flat/${SCRAPE_ASSET:-none}" \
    "$WORK/release_bad/checksums.txt" \
    "$WORK/release_bad/${FOCUS_ASSET:-none}" \
    "$WORK/release_missing/checksums.txt" \
    "$WORK/release_missing/${FOCUS_ASSET:-none}" \
    "$WORK/fake_uname_os/uname" \
    "$WORK/fake_uname_arch/uname" \
    "$WORK/fake_id_root/id" \
    "$WORK/bin_nosetup/webtile-focus" \
    "$WORK/bin_setup/webtile-focus" \
    "$WORK/bin_path/webtile-focus" \
    "$WORK/bin_nomod/webtile-focus" \
    "$WORK/bin_bad/webtile-focus" \
    "$WORK/bin_missing/webtile-focus" \
    "$WORK/bin_foreign/webtile-focus" \
    "$WORK/bin_symlink/webtile-focus" \
    "$WORK/bin_symlink/target" \
    "$WORK/go/bin/webtile-focus" \
    "$WORK/bin_root/webtile-focus" \
    "$WORK/bin_root_ok/webtile-focus" \
    "$WORK/bin_arch/webtile-focus" \
    "$WORK/bin_refused/webtile-focus" \
    "$WORK/bin_u_list/webtile-focus" \
    "$WORK/bin_u_list/webtile-scrape" \
    "$WORK/bin_u_focus/webtile-focus" \
    "$WORK/bin_u_focus/webtile-scrape" \
    "$WORK/bin_u_both/webtile-focus" \
    "$WORK/bin_u_both/webtile-scrape" \
    "$WORK/bin_u_flat/webtile-focus" \
    "$WORK/bin_u_flat/webtile-scrape" \
    "$WORK/bin_u_setup/webtile-focus" \
    "$WORK/bin_u_setup/webtile-scrape" \
    "$WORK/bin_u_ver/webtile-focus" \
    "$WORK/bin_u_ver/webtile-scrape" \
    "$WORK/bin_u_invalid/webtile-focus" \
    "$WORK/bin_u_invalid/webtile-scrape" \
    "$WORK/bin_u_nonint/webtile-focus" \
    "$WORK/bin_u_nonint/webtile-scrape" \
    "$WORK/bin_u_bad/webtile-focus" \
    "$WORK/bin_u_foreign/webtile-focus" \
    "$WORK/home_setup/.profile" \
    "$WORK/home_setup/.bashrc" \
    "$WORK/home_path/.bashrc" \
    "$WORK/home_path/.bash_profile" \
    "$WORK/home_nomod/.bashrc" \
    "$WORK/home_nomod/.bash_profile" \
    "$WORK/home_u_setup/.bashrc" \
    "$WORK/home_u_setup/.bash_profile" \
    "$WORK/home_root/.bashrc" \
    "$WORK/home_root/.bash_profile" \
    "$WORK/home_root/.profile"
  do
    rm_file "$f"
  done
  for d in \
    "$WORK/stage_focus" \
    "$WORK/stage_focus_v2" \
    "$WORK/stage_scrape" \
    "$WORK/multi/focus" \
    "$WORK/multi/scrape" \
    "$WORK/multi" \
    "$WORK/flat" \
    "$WORK/release_bad" \
    "$WORK/release_missing" \
    "$WORK/fake_uname_os" \
    "$WORK/fake_uname_arch" \
    "$WORK/fake_id_root" \
    "$WORK/bin_nosetup" \
    "$WORK/bin_setup" \
    "$WORK/bin_path" \
    "$WORK/bin_nomod" \
    "$WORK/bin_bad" \
    "$WORK/bin_missing" \
    "$WORK/bin_foreign" \
    "$WORK/bin_symlink" \
    "$WORK/go/bin" \
    "$WORK/go" \
    "$WORK/bin_root" \
    "$WORK/bin_root_ok" \
    "$WORK/bin_arch" \
    "$WORK/bin_refused" \
    "$WORK/bin_u_list" \
    "$WORK/bin_u_focus" \
    "$WORK/bin_u_both" \
    "$WORK/bin_u_flat" \
    "$WORK/bin_u_search" \
    "$WORK/bin_u_setup" \
    "$WORK/bin_u_ver" \
    "$WORK/bin_u_invalid" \
    "$WORK/bin_u_nonint" \
    "$WORK/bin_u_bad" \
    "$WORK/bin_u_foreign" \
    "$WORK/home_setup" \
    "$WORK/home_path" \
    "$WORK/home_nomod" \
    "$WORK/home_u_setup" \
    "$WORK/home_root" \
    "$WORK"
  do
    if [ -d "$d" ]; then
      rmdir -- "$d" 2>/dev/null || true
    fi
  done
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

fail() {
  printf 'install_test.sh: FAIL: %s\n' "$*" >&2
  exit 1
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{ print $1 }'
  else
    shasum -a 256 "$1" | awk '{ print $1 }'
  fi
}

case "$(uname -s)" in
  Linux)
    OS=linux
    BASH_PROFILE_NAME=".bashrc"
    ;;
  Darwin)
    OS=darwin
    BASH_PROFILE_NAME=".bash_profile"
    ;;
  *) fail "unsupported test host OS: $(uname -s)" ;;
esac

case "$(uname -m)" in
  x86_64 | amd64) ARCH=amd64 ;;
  aarch64 | arm64) ARCH=arm64 ;;
  *) fail "unsupported test host arch: $(uname -m)" ;;
esac

VER="0.0.1-test"
VER_V2="0.2.0-test"
FOCUS_ASSET="webtile-focus_${VER}_${OS}_${ARCH}.tar.gz"
FOCUS_ASSET_V2="webtile-focus_${VER_V2}_${OS}_${ARCH}.tar.gz"
SCRAPE_ASSET="webtile-scrape_${VER}_${OS}_${ARCH}.tar.gz"

mkdir -p \
  "$WORK/stage_focus" \
  "$WORK/stage_focus_v2" \
  "$WORK/stage_scrape" \
  "$WORK/multi/focus" \
  "$WORK/multi/scrape" \
  "$WORK/flat" \
  "$WORK/release_bad" \
  "$WORK/release_missing" \
  "$WORK/fake_uname_os" \
  "$WORK/fake_uname_arch" \
  "$WORK/fake_id_root" \
  "$WORK/bin_foreign" \
  "$WORK/bin_symlink" \
  "$WORK/go/bin" \
  "$WORK/bin_u_foreign" \
  "$WORK/home_setup" \
  "$WORK/home_path" \
  "$WORK/home_nomod" \
  "$WORK/home_u_setup" \
  "$WORK/home_root"

# Helper to build a realistic stub executable carrying the repo's Go module marker and recording setup invocations.
make_stub() {
  ms_dest=$1
  ms_bin=$2
  ms_repo=$3
  ms_ver=$4
  cat > "$ms_dest" <<EOF
#!/bin/sh
# marker: github.com/$ms_repo
case "\${1:-}" in
  version)
    printf '%s %s\n' "$ms_bin" "$ms_ver"
    exit 0
    ;;
  setup)
    shift
    if [ -n "\${SETUP_CALLS:-}" ]; then
      printf '%s setup' "$ms_bin" >> "\$SETUP_CALLS"
      for a in "\$@"; do
        printf ' [%s]' "\$a" >> "\$SETUP_CALLS"
      done
      printf '\n' >> "\$SETUP_CALLS"
    fi
    if [ "\${FAKE_SETUP_FAIL:-0}" = 1 ]; then
      printf '%s setup: failed on purpose\n' "$ms_bin" >&2
      exit 3
    fi
    printf '%s setup ok\n' "$ms_bin"
    exit 0
    ;;
  *)
    printf '%s: unexpected args: %s\n' "$ms_bin" "\$*" >&2
    exit 2
    ;;
esac
EOF
  chmod 755 "$ms_dest"
}

make_stub "$WORK/stage_focus/webtile-focus" "webtile-focus" "webtile-oss/focus" "$VER"
make_stub "$WORK/stage_focus_v2/webtile-focus" "webtile-focus" "webtile-oss/focus" "$VER_V2"
make_stub "$WORK/stage_scrape/webtile-scrape" "webtile-scrape" "webtile-oss/scrape" "$VER"

# Pack release tarballs and real SHA-256 checksums.txt files.
tar -czf "$WORK/multi/focus/$FOCUS_ASSET" -C "$WORK/stage_focus" webtile-focus
tar -czf "$WORK/multi/focus/$FOCUS_ASSET_V2" -C "$WORK/stage_focus_v2" webtile-focus
tar -czf "$WORK/multi/scrape/$SCRAPE_ASSET" -C "$WORK/stage_scrape" webtile-scrape

FOCUS_SUM=$(sha256_file "$WORK/multi/focus/$FOCUS_ASSET")
FOCUS_V2_SUM=$(sha256_file "$WORK/multi/focus/$FOCUS_ASSET_V2")
SCRAPE_SUM=$(sha256_file "$WORK/multi/scrape/$SCRAPE_ASSET")

{
  printf '%s  %s\n' "$FOCUS_SUM" "$FOCUS_ASSET"
  printf '%s  %s\n' "$FOCUS_V2_SUM" "$FOCUS_ASSET_V2"
} > "$WORK/multi/focus/checksums.txt"

printf '%s  %s\n' "$SCRAPE_SUM" "$SCRAPE_ASSET" > "$WORK/multi/scrape/checksums.txt"

# Flat layout holding both products in one directory.
cp "$WORK/multi/focus/$FOCUS_ASSET" "$WORK/flat/$FOCUS_ASSET"
cp "$WORK/multi/scrape/$SCRAPE_ASSET" "$WORK/flat/$SCRAPE_ASSET"
{
  printf '%s  %s\n' "$FOCUS_SUM" "$FOCUS_ASSET"
  printf '%s  %s\n' "$SCRAPE_SUM" "$SCRAPE_ASSET"
} > "$WORK/flat/checksums.txt"

# Tampered archive: flip 1 byte while checksums.txt keeps the original SHA-256.
python3 - "$WORK/multi/focus/$FOCUS_ASSET" "$WORK/release_bad/$FOCUS_ASSET" <<'PY'
import sys
with open(sys.argv[1], "rb") as f:
    data = bytearray(f.read())
data[-1] ^= 0x01
with open(sys.argv[2], "wb") as f:
    f.write(data)
PY
printf '%s  %s\n' "$FOCUS_SUM" "$FOCUS_ASSET" > "$WORK/release_bad/checksums.txt"

# Missing checksum line variant.
cp "$WORK/multi/focus/$FOCUS_ASSET" "$WORK/release_missing/$FOCUS_ASSET"
printf '%s  webtile-focus_%s_other_arch.tar.gz\n' "$FOCUS_SUM" "$VER" > "$WORK/release_missing/checksums.txt"

# Start local HTTP server on 127.0.0.1 with an ephemeral port.
PYTHONUNBUFFERED=1 python3 -u -m http.server 0 --bind 127.0.0.1 --directory "$WORK" > "$WORK/server.log" 2>&1 &
SERVER_PID=$!

PORT=""
i=0
while [ "$i" -lt 50 ]; do
  if [ -s "$WORK/server.log" ]; then
    PORT=$(sed -n 's/.*port \([0-9][0-9]*\).*/\1/p' "$WORK/server.log" | head -n 1)
    if [ -n "$PORT" ]; then
      break
    fi
  fi
  sleep 0.1
  i=$((i + 1))
done
[ -n "$PORT" ] || fail "local http.server did not report a bound port"

BASE="http://127.0.0.1:$PORT"
SETUP_CALLS="$WORK/calls.log"
export SETUP_CALLS

# ---------------------------------------------------------------------------
# Part 1: scripts/install.sh (standalone webtile-focus installer)
# ---------------------------------------------------------------------------

# Case 1: happy path with --no-setup.
: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_nosetup" \
  HOME="$WORK/home_setup" SHELL=/bin/sh \
  sh "$INSTALL_SCRIPT" --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 1 (--no-setup) failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_nosetup/webtile-focus" ] || fail "case 1 binary missing"
VER_OUT=$("$WORK/bin_nosetup/webtile-focus" version) || fail "case 1 version failed"
[ "$VER_OUT" = "webtile-focus $VER" ] || fail "case 1 unexpected version: $VER_OUT"
[ ! -s "$SETUP_CALLS" ] || fail "case 1 --no-setup unexpectedly ran setup: $(cat "$SETUP_CALLS")"
grep -qF 'setup skipped' "$WORK/out.log" || fail "case 1 missing skip note: $(cat "$WORK/out.log")"

# Case 2: happy path with setup argument forwarding.
: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_setup" \
  HOME="$WORK/home_setup" SHELL=/bin/sh \
  sh "$INSTALL_SCRIPT" --yes --harness claude,codex --dry-run > "$WORK/out.log" 2>&1 \
  || fail "case 2 (setup forwarding) failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_setup/webtile-focus" ] || fail "case 2 binary missing"
grep -qFx 'webtile-focus setup [--yes] [--harness] [claude,codex] [--dry-run]' "$SETUP_CALLS" \
  || fail "case 2 unexpected setup args: $(cat "$SETUP_CALLS")"
[ ! -e "$WORK/home_setup/.profile" ] || fail "case 2 modified profile without --add-to-path"

# Case 3: --add-to-path idempotency, --no-modify-path, and contradicting flags.
: > "$SETUP_CALLS"
PATH_LINE="export PATH=\"$WORK/bin_path:\$PATH\" # added by webtile-focus install.sh"
for run in 1 2; do
  env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_path" \
    HOME="$WORK/home_path" SHELL=/bin/bash \
    sh "$INSTALL_SCRIPT" --add-to-path > "$WORK/out.log" 2>&1 \
    || fail "case 3a (--add-to-path run $run) failed: $(cat "$WORK/out.log")"
done
[ "$(grep -cFx -- "$PATH_LINE" "$WORK/home_path/$BASH_PROFILE_NAME")" = 1 ] \
  || fail "case 3a profile did not hold exactly one PATH line: $(cat "$WORK/home_path/$BASH_PROFILE_NAME")"

env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_nomod" \
  HOME="$WORK/home_nomod" SHELL=/bin/bash \
  sh "$INSTALL_SCRIPT" --no-modify-path > "$WORK/out.log" 2>&1 \
  || fail "case 3b (--no-modify-path) failed: $(cat "$WORK/out.log")"
[ ! -e "$WORK/home_nomod/$BASH_PROFILE_NAME" ] || fail "case 3b wrote profile despite --no-modify-path"

if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_refused" \
  sh "$INSTALL_SCRIPT" --add-to-path --no-modify-path > "$WORK/out.log" 2>&1; then
  fail "case 3c contradicting PATH flags unexpectedly succeeded"
fi
grep -qF 'cannot be used together' "$WORK/out.log" || fail "case 3c missing error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_refused/webtile-focus" ] || fail "case 3c installed despite flag error"

# Case 4: SHA-256 mismatch rejection.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release_bad" INSTALL_DIR="$WORK/bin_bad" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 4 tampered archive unexpectedly succeeded"
fi
grep -qi 'SHA-256 mismatch' "$WORK/out.log" || fail "case 4 missing SHA-256 mismatch error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_bad/webtile-focus" ] || fail "case 4 installed binary despite bad checksum"

# Case 5: missing checksums.txt entry rejection.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release_missing" INSTALL_DIR="$WORK/bin_missing" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 5 missing checksum line unexpectedly succeeded"
fi
grep -qi 'checksums\.txt' "$WORK/out.log" || fail "case 5 missing checksums.txt error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_missing/webtile-focus" ] || fail "case 5 installed binary despite missing checksum"

# Case 6: overwrite refusal on foreign binary, and FORCE=1 replacement.
printf '#!/bin/sh\necho foreign\n' > "$WORK/bin_foreign/webtile-focus"
chmod 755 "$WORK/bin_foreign/webtile-focus"
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_foreign" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 6a overwrote foreign binary without FORCE=1"
fi
grep -q 'foreign' "$WORK/bin_foreign/webtile-focus" || fail "case 6a altered foreign binary"

env NO_SETUP=1 FORCE=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_foreign" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1 \
  || fail "case 6b FORCE=1 failed: $(cat "$WORK/out.log")"
grep -qi 'warning:' "$WORK/out.log" || fail "case 6b FORCE=1 did not warn: $(cat "$WORK/out.log")"
[ "$("$WORK/bin_foreign/webtile-focus" version)" = "webtile-focus $VER" ] || fail "case 6b replaced binary failed"

# Case 7: symlink refusal without FORCE=1.
printf '#!/bin/sh\necho target\n' > "$WORK/bin_symlink/target"
ln -s "$WORK/bin_symlink/target" "$WORK/bin_symlink/webtile-focus"
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_symlink" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 7 replaced symlink without FORCE=1"
fi
grep -qi 'symlink' "$WORK/out.log" || fail "case 7 missing symlink error: $(cat "$WORK/out.log")"

# Case 8: package-manager path refusal without FORCE=1.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/go/bin" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 8 installed into package-manager path without FORCE=1"
fi
grep -qi 'package-manager' "$WORK/out.log" || fail "case 8 missing package-manager error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/go/bin/webtile-focus" ] || fail "case 8 wrote to go/bin"

# Case 9: root guard refusal without ALLOW_ROOT=1, and ALLOW_ROOT=1 forwarding --allow-root.
cat > "$WORK/fake_id_root/id" <<'SH'
#!/bin/sh
echo 0
SH
chmod 755 "$WORK/fake_id_root/id"
if PATH="$WORK/fake_id_root:$PATH" NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_root" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 9a root guard did not refuse uid 0"
fi
grep -qi 'root' "$WORK/out.log" || fail "case 9a missing root refusal: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_root/webtile-focus" ] || fail "case 9a installed as root without ALLOW_ROOT=1"

: > "$SETUP_CALLS"
PATH="$WORK/fake_id_root:$PATH" ALLOW_ROOT=1 NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi/focus" \
  INSTALL_DIR="$WORK/bin_root_ok" HOME="$WORK/home_root" SHELL=/bin/sh \
  sh "$INSTALL_SCRIPT" --yes > "$WORK/out.log" 2>&1 \
  || fail "case 9b ALLOW_ROOT=1 failed: $(cat "$WORK/out.log")"
grep -qFx 'webtile-focus setup [--yes] [--allow-root]' "$SETUP_CALLS" \
  || fail "case 9b did not forward --allow-root: $(cat "$SETUP_CALLS")"

# Case 10: unsupported OS and arch refusal.
cat > "$WORK/fake_uname_os/uname" <<'SH'
#!/bin/sh
if [ "${1:-}" = "-s" ]; then echo "Plan9"; else echo "x86_64"; fi
SH
chmod 755 "$WORK/fake_uname_os/uname"
if PATH="$WORK/fake_uname_os:$PATH" NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_arch" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 10a unsupported OS unexpectedly succeeded"
fi
grep -qi 'unsupported OS' "$WORK/out.log" || fail "case 10a missing unsupported OS error: $(cat "$WORK/out.log")"

cat > "$WORK/fake_uname_arch/uname" <<'SH'
#!/bin/sh
if [ "${1:-}" = "-s" ]; then echo "Linux"; else echo "riscv64"; fi
SH
chmod 755 "$WORK/fake_uname_arch/uname"
if PATH="$WORK/fake_uname_arch:$PATH" NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi/focus" INSTALL_DIR="$WORK/bin_arch" \
  sh "$INSTALL_SCRIPT" > "$WORK/out.log" 2>&1; then
  fail "case 10b unsupported arch unexpectedly succeeded"
fi
grep -qi 'unsupported architecture' "$WORK/out.log" || fail "case 10b missing unsupported arch error: $(cat "$WORK/out.log")"

# ---------------------------------------------------------------------------
# Part 2: scripts/webtile-install.sh (unified multi-product Webtile installer)
# ---------------------------------------------------------------------------

# Case 11: --list prints catalog and installs nothing.
env INSTALL_DIR="$WORK/bin_u_list" sh "$UNIFIED_SCRIPT" --list > "$WORK/out.log" 2>&1 \
  || fail "case 11 (--list) failed: $(cat "$WORK/out.log")"
grep -qF 'scrape' "$WORK/out.log" || fail "case 11 missing scrape in --list: $(cat "$WORK/out.log")"
grep -qF 'webtile-scrape' "$WORK/out.log" || fail "case 11 missing webtile-scrape in --list: $(cat "$WORK/out.log")"
grep -qF 'webtile-oss/scrape' "$WORK/out.log" || fail "case 11 missing webtile-oss/scrape in --list: $(cat "$WORK/out.log")"
grep -qF 'focus' "$WORK/out.log" || fail "case 11 missing focus in --list: $(cat "$WORK/out.log")"
grep -qF 'webtile-focus' "$WORK/out.log" || fail "case 11 missing webtile-focus in --list: $(cat "$WORK/out.log")"
grep -qF 'webtile-oss/focus' "$WORK/out.log" || fail "case 11 missing webtile-oss/focus in --list: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_list/webtile-focus" ] || fail "case 11 --list installed focus"
[ ! -e "$WORK/bin_u_list/webtile-scrape" ] || fail "case 11 --list installed scrape"

# Case 12: --products focus --no-setup (nested <BASE_URL>/<id>/... layout).
: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_focus" \
  sh "$UNIFIED_SCRIPT" --products focus --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 12 (--products focus --no-setup) failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_u_focus/webtile-focus" ] || fail "case 12 webtile-focus missing"
[ ! -e "$WORK/bin_u_focus/webtile-scrape" ] || fail "case 12 unexpectedly installed webtile-scrape"
[ "$("$WORK/bin_u_focus/webtile-focus" version)" = "webtile-focus $VER" ] || fail "case 12 focus version mismatch"
[ ! -s "$SETUP_CALLS" ] || fail "case 12 ran setup despite --no-setup"

# Case 13: --products scrape,focus --no-setup (nested <BASE_URL>/<id>/... layout).
: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_both" \
  sh "$UNIFIED_SCRIPT" --products scrape,focus --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 13 (--products scrape,focus --no-setup) failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_u_both/webtile-scrape" ] || fail "case 13 webtile-scrape missing"
[ -x "$WORK/bin_u_both/webtile-focus" ] || fail "case 13 webtile-focus missing"
[ "$("$WORK/bin_u_both/webtile-scrape" version)" = "webtile-scrape $VER" ] || fail "case 13 scrape version mismatch"
[ "$("$WORK/bin_u_both/webtile-focus" version)" = "webtile-focus $VER" ] || fail "case 13 focus version mismatch"
[ ! -s "$SETUP_CALLS" ] || fail "case 13 ran setup despite --no-setup"

# Case 14: --products scrape,focus --no-setup (flat <BASE_URL>/... layout). The flat layout holds no search or track release.
: > "$SETUP_CALLS"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/flat" INSTALL_DIR="$WORK/bin_u_flat" \
  sh "$UNIFIED_SCRIPT" --products scrape,focus --no-setup > "$WORK/out.log" 2>&1 \
  || fail "case 14 (--products scrape,focus --no-setup flat) failed: $(cat "$WORK/out.log")"
[ -x "$WORK/bin_u_flat/webtile-scrape" ] || fail "case 14 webtile-scrape missing"
[ -x "$WORK/bin_u_flat/webtile-focus" ] || fail "case 14 webtile-focus missing"
[ ! -s "$SETUP_CALLS" ] || fail "case 14 ran setup despite --no-setup"

# Case 15: --products scrape,focus with --add-to-path and setup forwarding (PATH updated once, both setups invoked).
: > "$SETUP_CALLS"
UNIFIED_PATH_LINE="export PATH=\"$WORK/bin_u_setup:\$PATH\" # added by webtile install"
env NO_SETUP=0 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_setup" \
  HOME="$WORK/home_u_setup" SHELL=/bin/bash \
  sh "$UNIFIED_SCRIPT" --products scrape,focus --add-to-path --yes --harness claude > "$WORK/out.log" 2>&1 \
  || fail "case 15 (multi setup + single PATH update) failed: $(cat "$WORK/out.log")"
[ "$(grep -cFx -- "$UNIFIED_PATH_LINE" "$WORK/home_u_setup/$BASH_PROFILE_NAME")" = 1 ] \
  || fail "case 15 PATH line not written exactly once: $(cat "$WORK/home_u_setup/$BASH_PROFILE_NAME")"
grep -qFx 'webtile-scrape setup [--yes] [--harness] [claude] [--update-check=off]' "$SETUP_CALLS" \
  || fail "case 15 scrape setup call missing: $(cat "$SETUP_CALLS")"
grep -qFx 'webtile-focus setup [--yes] [--harness] [claude] [--update-check=off]' "$SETUP_CALLS" \
  || fail "case 15 focus setup call missing: $(cat "$SETUP_CALLS")"

# Case 16: per-product VERSION_FOCUS and VERSION_SCRAPE overrides.
env NO_SETUP=1 VERSION_FOCUS="$VER_V2" VERSION_SCRAPE="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_ver" \
  sh "$UNIFIED_SCRIPT" --products scrape,focus > "$WORK/out.log" 2>&1 \
  || fail "case 16 (VERSION_<ID>) failed: $(cat "$WORK/out.log")"
[ "$("$WORK/bin_u_ver/webtile-focus" version)" = "webtile-focus $VER_V2" ] \
  || fail "case 16 focus version expected $VER_V2"
[ "$("$WORK/bin_u_ver/webtile-scrape" version)" = "webtile-scrape $VER" ] \
  || fail "case 16 scrape version expected $VER"

# Case 17: invalid product rejection.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_invalid" \
  sh "$UNIFIED_SCRIPT" --products focus,bogus > "$WORK/out.log" 2>&1; then
  fail "case 17 invalid product unexpectedly succeeded"
fi
grep -qi 'unknown product: bogus' "$WORK/out.log" || fail "case 17 missing unknown product error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_invalid/webtile-focus" ] || fail "case 17 installed binary before rejecting invalid product"

# Case 18: non-interactive without --products prints catalog + guidance and exits cleanly without installing.
env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_nonint" \
  sh "$UNIFIED_SCRIPT" > "$WORK/out.log" 2>&1 \
  || fail "case 18 non-interactive guidance did not exit cleanly: $(cat "$WORK/out.log")"
grep -qF 'Available Webtile products:' "$WORK/out.log" || fail "case 18 missing catalog: $(cat "$WORK/out.log")"
grep -qF -- '--products search --yes' "$WORK/out.log" || fail "case 18 missing non-interactive example: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_nonint/webtile-focus" ] || fail "case 18 installed focus without --products"
[ ! -e "$WORK/bin_u_nonint/webtile-scrape" ] || fail "case 18 installed scrape without --products"

# Case 19: SHA-256 mismatch rejection in unified installer.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/release_bad" INSTALL_DIR="$WORK/bin_u_bad" \
  sh "$UNIFIED_SCRIPT" --products focus > "$WORK/out.log" 2>&1; then
  fail "case 19 tampered archive unexpectedly succeeded in unified installer"
fi
grep -qi 'SHA-256 mismatch' "$WORK/out.log" || fail "case 19 missing SHA-256 mismatch error: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_bad/webtile-focus" ] || fail "case 19 installed binary despite bad checksum"

# Case 20: overwrite refusal on foreign binary in unified installer without FORCE=1.
printf '#!/bin/sh\necho foreign-unified\n' > "$WORK/bin_u_foreign/webtile-focus"
chmod 755 "$WORK/bin_u_foreign/webtile-focus"
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_foreign" \
  sh "$UNIFIED_SCRIPT" --products focus > "$WORK/out.log" 2>&1; then
  fail "case 20 unified installer overwrote foreign binary without FORCE=1"
fi
grep -q 'foreign-unified' "$WORK/bin_u_foreign/webtile-focus" || fail "case 20 modified foreign binary"

# Case 21: search is a catalog product, so the unified installer resolves it and then fails the download (the multi layout has no search release) without installing anything.
if env NO_SETUP=1 VERSION="$VER" BASE_URL="$BASE/multi" INSTALL_DIR="$WORK/bin_u_search" \
  sh "$UNIFIED_SCRIPT" --products search > "$WORK/out.log" 2>&1; then
  fail "case 21 search install without a search release unexpectedly succeeded"
fi
grep -qF 'download failed' "$WORK/out.log" || fail "case 21 missing download failure: $(cat "$WORK/out.log")"
! grep -qF 'unknown product' "$WORK/out.log" || fail "case 21 rejected search as unknown product: $(cat "$WORK/out.log")"
[ ! -e "$WORK/bin_u_search/webtile-search" ] || fail "case 21 installed webtile-search without a release"

echo "install_test.sh: ALL 21 CASES PASSED"
