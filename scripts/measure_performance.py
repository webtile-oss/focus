#!/usr/bin/env python3
"""Measure webtile-focus on the machine that runs it.

F1: size of a stripped release-like build.
F2: resident memory (VmRSS) of the shared daemon when idle after start, and after one
    diagnostics request, with the language-server child processes counted separately.
F3: MCP stdio `initialize` latency for `webtile-focus mcp` (default: joins a running daemon,
    or auto-starts one) and for `webtile-focus mcp --standalone`.
F4: warm diagnostics settle latency per language for each language server that runs here.

Standard library only. The script builds the binary, creates fresh HOME and XDG_* directories,
and writes nothing outside the work directory, which must sit under $TMPDIR and must not exist yet.
It stops only processes it started (by PID) or identified by the unique socket path of its own
work directory. It never deletes files.

Usage, from the repository root (TMPDIR must be a disk-backed directory):

    python3 scripts/measure_performance.py --work "$TMPDIR/perf-1"

The JSON results are written to <work>/results.json and printed.
"""

from __future__ import annotations

import argparse
import datetime
import json
import math
import os
import platform
import signal
import socket
import statistics
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, NoReturn

DESCRIPTION = "Measure webtile-focus on this machine: binary size, daemon RSS, MCP initialize latency, warm diagnostics settle."

GO_FIXTURE_MOD = "module example.com/fx\n\ngo 1.27\n"
GO_FIXTURE_MAIN = (
    'package main\n\nimport "fmt"\n\nfunc main() {\n'
    '\tfmt.Println(greet("world"))\n}\n\n'
    'func greet(name string) string {\n\treturn "hello, " + name\n}\n'
)

RUST_FIXTURE_MANIFEST = (
    '[package]\nname = "fx"\nversion = "0.1.0"\nedition = "2021"\n\n[dependencies]\n'
)
RUST_FIXTURE_MAIN = (
    'fn main() {\n    println!("hello, {}", greet("world"));\n}\n\n'
    'fn greet(name: &str) -> String {\n    format!("hello, {name}")\n}\n'
)

# A Unix socket path is limited to 108 bytes on Linux.
SOCKET_PATH_LIMIT = 108
STOP_TIMEOUT_S = 20.0


def die(message: str) -> NoReturn:
    print(f"measure_performance.py: {message}", file=sys.stderr)
    sys.exit(1)


def elapsed_ms(start_ns: int) -> float:
    return (time.perf_counter_ns() - start_ns) / 1e6


def summarize(values: list[float]) -> dict[str, float | int]:
    ordered = sorted(values)
    n = len(ordered)
    # Nearest-rank 90th percentile: the smallest sample with at least 90% of the samples at or below it.
    p90 = ordered[math.ceil(0.9 * n) - 1]
    return {
        "n": n,
        "median": round(statistics.median(ordered), 1),
        "p90": round(p90, 1),
        "min": round(ordered[0], 1),
        "max": round(ordered[-1], 1),
    }


def read_rss_kb(pid: int) -> int:
    with open(f"/proc/{pid}/status", encoding="utf-8") as status:
        for line in status:
            if line.startswith("VmRSS:"):
                return int(line.split()[1])
    die(f"no VmRSS line for pid {pid}")


def proc_state(pid: int) -> str | None:
    try:
        stat = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8")
    except OSError:
        return None
    # The command name is in parentheses and may contain spaces; the state follows it.
    return stat.rsplit(")", 1)[1].split()[0]


def process_alive(pid: int) -> bool:
    state = proc_state(pid)
    return state is not None and state != "Z"


def child_pids(pid: int) -> list[int]:
    children = []
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / "stat").read_text(encoding="utf-8")
        except OSError:
            continue
        fields = stat.rsplit(")", 1)[1].split()
        if int(fields[1]) == pid:
            children.append(int(entry.name))
    return children


def command_name(pid: int) -> str:
    try:
        return Path(f"/proc/{pid}/comm").read_text(encoding="utf-8").strip()
    except OSError:
        return "?"


def pids_with_cmdline_containing(needles: list[str]) -> list[int]:
    found = []
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            argv = (entry / "cmdline").read_bytes().split(b"\0")
        except OSError:
            continue
        joined = b" ".join(argv).decode("utf-8", "replace")
        if all(needle in joined for needle in needles):
            found.append(int(entry.name))
    return found


def stop_pid(pid: int) -> bool:
    """Stop one PID this script owns and is not the parent of: SIGTERM, poll, then SIGKILL."""
    if not process_alive(pid):
        return True
    try:
        os.kill(pid, signal.SIGTERM)
    except ProcessLookupError:
        return True
    deadline = time.monotonic() + STOP_TIMEOUT_S
    while time.monotonic() < deadline:
        if not process_alive(pid):
            return True
        time.sleep(0.05)
    try:
        os.kill(pid, signal.SIGKILL)
    except ProcessLookupError:
        return True
    time.sleep(0.2)
    return not process_alive(pid)


def stop_popen(proc: subprocess.Popen[bytes]) -> int | None:
    """Stop a child this script started: SIGTERM, wait, then SIGKILL if needed. Returns the exit code."""
    if proc.poll() is None:
        proc.send_signal(signal.SIGTERM)
        try:
            proc.wait(timeout=STOP_TIMEOUT_S)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=10)
    return proc.returncode


def unix_health(sock_path: str) -> bool:
    try:
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as conn:
            conn.settimeout(2.0)
            conn.connect(sock_path)
            conn.sendall(b"GET /healthz HTTP/1.1\r\nHost: webtile-focus\r\nConnection: close\r\n\r\n")
            data = b""
            while True:
                chunk = conn.recv(65536)
                if not chunk:
                    break
                data += chunk
    except OSError:
        return False
    head, _, body = data.partition(b"\r\n\r\n")
    if not head.startswith(b"HTTP/1.1 200"):
        return False
    try:
        return json.loads(body).get("ok") is True
    except (ValueError, AttributeError):
        return False


def wait_healthy(sock_path: str, timeout_s: float = 15.0) -> None:
    deadline = time.monotonic() + timeout_s
    while time.monotonic() < deadline:
        if unix_health(sock_path):
            return
        time.sleep(0.05)
    die(f"daemon did not answer /healthz on {sock_path} within {timeout_s}s")


def read_cpu_model() -> str:
    with open("/proc/cpuinfo", encoding="utf-8") as cpuinfo:
        for line in cpuinfo:
            if line.startswith("model name"):
                return line.split(":", 1)[1].strip()
    return "unknown"


def read_os_release() -> str:
    try:
        with open("/etc/os-release", encoding="utf-8") as release:
            for line in release:
                if line.startswith("PRETTY_NAME="):
                    return line.split("=", 1)[1].strip().strip('"')
    except OSError:
        pass
    return platform.platform()


def capture(argv: list[str], env: dict[str, str] | None = None) -> str:
    try:
        done = subprocess.run(argv, capture_output=True, text=True, timeout=60, env=env, check=False)
    except (OSError, subprocess.TimeoutExpired) as err:
        return f"unavailable ({err})"
    text = (done.stdout or done.stderr).strip()
    return text.splitlines()[0] if text else f"exit {done.returncode}"


def git_state(repo: Path) -> dict[str, Any]:
    commit = capture(["git", "-C", str(repo), "rev-parse", "--short", "HEAD"])
    status = subprocess.run(
        ["git", "-C", str(repo), "status", "--porcelain"],
        capture_output=True,
        text=True,
        timeout=60,
        check=False,
    )
    return {"commit": commit, "dirty": bool(status.stdout.strip())}


def make_env(work: Path) -> dict[str, str]:
    """Return an environment whose HOME and XDG_* directories are fresh directories under work."""
    real_home = os.path.expanduser("~")
    env = dict(os.environ)
    env.setdefault("RUSTUP_HOME", os.path.join(real_home, ".rustup"))
    env.setdefault("CARGO_HOME", os.path.join(real_home, ".cargo"))
    for name in ("home", "xdg-config", "xdg-cache", "xdg-data", "xdg-state", "xdg-runtime"):
        (work / name).mkdir()
    os.chmod(work / "xdg-runtime", 0o700)
    env.update(
        HOME=str(work / "home"),
        XDG_CONFIG_HOME=str(work / "xdg-config"),
        XDG_CACHE_HOME=str(work / "xdg-cache"),
        XDG_DATA_HOME=str(work / "xdg-data"),
        XDG_STATE_HOME=str(work / "xdg-state"),
        XDG_RUNTIME_DIR=str(work / "xdg-runtime"),
    )
    return env


def write_fixture(root: Path, files: dict[str, str]) -> None:
    for rel, text in files.items():
        target = root / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(text, encoding="utf-8")


def run_diagnostics(exe: str, env: dict[str, str], workspace: Path, file: Path) -> tuple[dict[str, Any], float]:
    argv = [exe, "diagnostics", "--json", "--mode", "all", "--workspace", str(workspace), str(file)]
    start = time.perf_counter_ns()
    done = subprocess.run(argv, env=env, capture_output=True, text=True, timeout=300, check=False)
    wall = elapsed_ms(start)
    if done.returncode != 0:
        die(f"diagnostics failed (exit {done.returncode}): {done.stderr.strip()}")
    return json.loads(done.stdout), wall


def mcp_initialize(exe: str, mode_args: list[str], env: dict[str, str], stderr_log: Path) -> tuple[float, float]:
    """Spawn `mcp`, send one initialize request, and return (spawn-to-response ms, request-to-response ms)."""
    request = json.dumps(
        {
            "jsonrpc": "2.0",
            "id": 1,
            "method": "initialize",
            "params": {
                "protocolVersion": "2025-06-18",
                "capabilities": {},
                "clientInfo": {"name": "measure_performance", "version": "1"},
            },
        }
    )
    with open(stderr_log, "ab") as err:
        spawn_start = time.perf_counter_ns()
        proc = subprocess.Popen(
            [exe, "mcp", *mode_args],
            env=env,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=err,
        )
        stdin, stdout = proc.stdin, proc.stdout
        if stdin is None or stdout is None:
            die("mcp pipes were not created")
        request_start = time.perf_counter_ns()
        stdin.write((request + "\n").encode("utf-8"))
        stdin.flush()
        line = stdout.readline()
        response_at = time.perf_counter_ns()
        stdin.close()
        try:
            proc.wait(timeout=30)
        except subprocess.TimeoutExpired:
            proc.kill()
            die("mcp did not exit after stdin closed")
    try:
        answer = json.loads(line)
    except ValueError:
        die(f"mcp returned no JSON-RPC line: {line!r}")
    if "result" not in answer or proc.returncode != 0:
        die(f"mcp initialize failed: {answer!r} exit {proc.returncode}")
    return (response_at - spawn_start) / 1e6, (response_at - request_start) / 1e6


def start_daemon(exe: str, env: dict[str, str], sock_path: str, log_path: Path) -> subprocess.Popen[bytes]:
    # The arguments EnsureRunning passes for a Unix auto-start: the socket only, TCP listener off.
    argv = [exe, "serve", "--auto-started", "--socket", sock_path, "--listen", "off"]
    with open(log_path, "ab") as log:
        return subprocess.Popen(
            argv,
            env=env,
            stdin=subprocess.DEVNULL,
            stdout=log,
            stderr=log,
            start_new_session=True,
        )


def build_binary(repo: Path, out: Path) -> None:
    out.parent.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, CGO_ENABLED="0")
    argv = ["go", "build", "-trimpath", "-ldflags", "-s -w", "-o", str(out), "./cmd/webtile-focus"]
    done = subprocess.run(argv, cwd=repo, env=env, capture_output=True, text=True, timeout=900, check=False)
    if done.returncode != 0:
        die(f"go build failed: {done.stderr.strip()}")


def go_warm_rows(
    exe: str,
    env: dict[str, str],
    workspace: Path,
    file: Path,
    runs: int,
    edit_file: bool,
) -> list[dict[str, Any]]:
    rows = []
    base = file.read_text(encoding="utf-8")
    try:
        for i in range(runs):
            if edit_file:
                file.write_text(base + f"\nvar benchEdit = {i}\n", encoding="utf-8")
            result, wall = run_diagnostics(exe, env, workspace, file)
            servers = result.get("servers", [])
            rows.append(
                {
                    "status": result.get("status"),
                    "settle_ms": servers[0].get("durationMs") if servers else None,
                    "total_ms": result.get("durationMs"),
                    "wall_ms": round(wall, 1),
                }
            )
    finally:
        if edit_file:
            file.write_text(base, encoding="utf-8")
    return rows


def run_cold_mcp(exe: str, env: dict[str, str], sock_path: str, stderr_log: Path, runs: int) -> list[tuple[float, float]]:
    """Each sample starts with no daemon: `mcp` auto-starts one, the sample is taken, and that daemon is stopped by PID."""
    samples = []
    for _ in range(runs):
        before = set(pids_with_cmdline_containing([sock_path, "serve"]))
        samples.append(mcp_initialize(exe, [], env, stderr_log))
        started = [pid for pid in pids_with_cmdline_containing([sock_path, "serve"]) if pid not in before]
        for pid in started:
            if not stop_pid(pid):
                die(f"auto-started daemon pid {pid} did not stop")
    return samples


def main() -> None:
    parser = argparse.ArgumentParser(description=DESCRIPTION)
    parser.add_argument("--work", required=True, help="new work directory under $TMPDIR")
    parser.add_argument("--mcp-runs", type=int, default=15, help="initialize samples per mode (F3)")
    parser.add_argument("--cold-mcp-runs", type=int, default=5, help="cold auto-start samples (F3)")
    parser.add_argument("--diag-runs", type=int, default=10, help="warm diagnostics samples per condition (F4)")
    parser.add_argument("--idle-seconds", type=float, default=10.0, help="idle wait before the idle RSS sample (F2)")
    args = parser.parse_args()

    tmpdir = os.environ.get("TMPDIR")
    if not tmpdir:
        die("TMPDIR must be set to the disk-backed scratch directory")
    work = Path(args.work).resolve()
    if not work.is_relative_to(Path(tmpdir).resolve()):
        die(f"--work must be under TMPDIR ({tmpdir})")
    if work.exists():
        die(f"{work} already exists; choose a new work directory (nothing is deleted)")
    repo = Path(__file__).resolve().parent.parent
    work.mkdir(parents=True)

    exe = str(work / "bin" / "webtile-focus")
    build_binary(repo, Path(exe))
    env = make_env(work)

    sock_path = str(work / "xdg-runtime" / "webtile" / "focus" / "daemon.sock")
    if len(sock_path.encode("utf-8")) >= SOCKET_PATH_LIMIT:
        die(f"socket path is {len(sock_path)} bytes; shorten --work (limit {SOCKET_PATH_LIMIT})")
    stderr_log = work / "mcp.stderr.log"

    go_ws = work / "fixtures" / "go"
    write_fixture(go_ws, {"go.mod": GO_FIXTURE_MOD, "main.go": GO_FIXTURE_MAIN})
    rs_ws = work / "fixtures" / "rust"
    write_fixture(rs_ws, {"Cargo.toml": RUST_FIXTURE_MANIFEST, "src/main.rs": RUST_FIXTURE_MAIN})

    size = os.path.getsize(exe)
    f2: dict[str, Any] = {}
    results: dict[str, Any] = {
        "meta": {
            "utc": datetime.datetime.now(datetime.UTC).isoformat(timespec="seconds"),
            "repo": str(repo),
            "git": git_state(repo),
            "os": read_os_release(),
            "kernel": capture(["uname", "-sr"]),
            "cpu_model": read_cpu_model(),
            "cpu_threads": os.cpu_count(),
            "go": capture(["go", "version"]),
            "python": platform.python_version(),
            "gopls": capture(["gopls", "version"]),
            "rust_analyzer": capture(["rust-analyzer", "--version"], env),
            "build": 'CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" ./cmd/webtile-focus',
            "isolation": "fresh HOME and XDG_CONFIG/CACHE/DATA/STATE/RUNTIME_DIR under --work; "
            "RUSTUP_HOME and CARGO_HOME pass through from the real environment",
        },
        "F1_binary": {"bytes": size, "MiB": round(size / (1 << 20), 2)},
        "F2_daemon_rss": f2,
    }

    daemon = start_daemon(exe, env, sock_path, work / "daemon.log")
    try:
        wait_healthy(sock_path)
        time.sleep(args.idle_seconds)
        f2["idle_after_start_kB"] = read_rss_kb(daemon.pid)
        f2["idle_children"] = [command_name(pid) for pid in child_pids(daemon.pid)]

        first, first_wall = run_diagnostics(exe, env, go_ws, go_ws / "main.go")
        time.sleep(2.0)
        warm_children = child_pids(daemon.pid)
        f2["after_one_go_diagnostics_kB"] = read_rss_kb(daemon.pid)
        f2["after_one_go_diagnostics_children"] = [
            {"name": command_name(pid), "rss_kB": read_rss_kb(pid)} for pid in warm_children
        ]
        f2["first_go_request_status"] = first.get("status")
        f2["first_go_request_total_ms"] = first.get("durationMs")
        f2["first_go_request_settle_ms"] = (first.get("servers") or [{}])[0].get("durationMs")
        f2["first_go_request_wall_ms"] = round(first_wall, 1)

        unchanged = go_warm_rows(exe, env, go_ws, go_ws / "main.go", args.diag_runs, edit_file=False)
        edited = go_warm_rows(exe, env, go_ws, go_ws / "main.go", args.diag_runs, edit_file=True)
        results["F4_warm_diagnostics"] = {
            "go_gopls": {
                "unchanged_file": {
                    "settle_ms": summarize([r["settle_ms"] for r in unchanged]),
                    "total_ms": summarize([r["total_ms"] for r in unchanged]),
                    "wall_ms": summarize([r["wall_ms"] for r in unchanged]),
                    "statuses": sorted({str(r["status"]) for r in unchanged}),
                },
                "after_one_edit": {
                    "settle_ms": summarize([r["settle_ms"] for r in edited]),
                    "total_ms": summarize([r["total_ms"] for r in edited]),
                    "wall_ms": summarize([r["wall_ms"] for r in edited]),
                    "statuses": sorted({str(r["status"]) for r in edited}),
                },
            }
        }

        mcp_default = [mcp_initialize(exe, [], env, stderr_log) for _ in range(args.mcp_runs)]
        mcp_standalone = [mcp_initialize(exe, ["--standalone"], env, stderr_log) for _ in range(args.mcp_runs)]
        results["F3_mcp_initialize"] = {
            "default_daemon_running": {
                "spawn_to_response_ms": summarize([s for s, _ in mcp_default]),
                "request_to_response_ms": summarize([r for _, r in mcp_default]),
            },
            "standalone": {
                "spawn_to_response_ms": summarize([s for s, _ in mcp_standalone]),
                "request_to_response_ms": summarize([r for _, r in mcp_standalone]),
            },
        }
    finally:
        descendants = child_pids(daemon.pid)
        f2["stopped_daemon_exit_code"] = stop_popen(daemon)
        f2["stopped_children"] = []
        for pid in descendants:
            name = command_name(pid)
            if not stop_pid(pid):
                die(f"child pid {pid} ({name}) did not stop")
            f2["stopped_children"].append(name)

    cold = run_cold_mcp(exe, env, sock_path, stderr_log, args.cold_mcp_runs)
    results["F3_mcp_initialize"]["default_cold_auto_start"] = {
        "spawn_to_response_ms": summarize([s for s, _ in cold]),
        "request_to_response_ms": summarize([r for _, r in cold]),
    }

    out_path = work / "results.json"
    out_path.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(results, indent=2))
    print(f"\nwrote {out_path}")


if __name__ == "__main__":
    main()
