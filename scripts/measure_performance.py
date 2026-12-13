#!/usr/bin/env python3
"""Measure webtile-focus on the machine that runs it.

F1: size of a stripped release-like build.
F2: resident memory (VmRSS) of the shared daemon when idle after start, after one Go
    diagnostics request, and after all available language servers are warm, with
    language-server child process trees counted separately.
F3: MCP stdio `initialize` latency for `webtile-focus mcp` (default: joins a running daemon,
    or auto-starts one) and for `webtile-focus mcp --standalone`.
F4: cold and warm diagnostics settle latency and child RSS per language for every
    language server available on PATH (Go/gopls, TypeScript/tsgo or
    typescript-language-server, Python/basedpyright-langserver or pyright-langserver,
    Rust/rust-analyzer, and C++/clangd). Missing or non-functional servers are skipped
    cleanly and recorded in F4_skipped.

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
import dataclasses
import datetime
import json
import math
import os
import platform
import shutil
import signal
import socket
import statistics
import subprocess
import sys
import time
from pathlib import Path
from typing import Any, NoReturn

DESCRIPTION = (
    "Measure webtile-focus on this machine: binary size, daemon RSS, "
    "MCP initialize latency, and multi-language diagnostics settle."
)

GO_FIXTURE_MOD = "module example.com/fx\n\ngo 1.27\n"
GO_FIXTURE_MAIN = (
    'package main\n\nimport "fmt"\n\nfunc main() {\n'
    '\tfmt.Println(greet("world"))\n}\n\n'
    'func greet(name string) string {\n\treturn "hello, " + name\n}\n'
)

TS_FIXTURE_CONFIG = (
    json.dumps(
        {
            "compilerOptions": {
                "target": "ES2022",
                "module": "ESNext",
                "strict": True,
                "noEmit": True,
            },
            "include": ["src/**/*.ts"],
        },
        indent=2,
    )
    + "\n"
)
TS_FIXTURE_MAIN = (
    "export function greet(name: string): string {\n"
    '  return "hello, " + name;\n'
    "}\n\n"
    'export const message: string = greet("world");\n'
)

PY_FIXTURE_TOML = '[project]\nname = "fx"\nversion = "0.1.0"\n'
PY_FIXTURE_CONFIG = (
    json.dumps(
        {
            "typeCheckingMode": "standard",
            "include": ["main.py"],
        },
        indent=2,
    )
    + "\n"
)
PY_FIXTURE_MAIN = (
    "def greet(name: str) -> str:\n"
    '    return "hello, " + name\n\n'
    'message: str = greet("world")\n'
)

RS_FIXTURE_TOML = (
    '[package]\nname = "fx"\nversion = "0.1.0"\nedition = "2021"\n'
)
RS_FIXTURE_MAIN = (
    "fn main() {\n"
    '    let msg = greet("world");\n'
    '    println!("{msg}");\n'
    "}\n\n"
    "fn greet(name: &str) -> String {\n"
    '    format!("hello, {name}")\n'
    "}\n"
)

CPP_FIXTURE_MAIN = (
    "#include <string>\n\n"
    "std::string greet(const std::string& name) {\n"
    '    return "hello, " + name;\n'
    "}\n\n"
    "int main() {\n"
    '    std::string msg = greet("world");\n'
    "    return msg.empty() ? 1 : 0;\n"
    "}\n"
)

# A Unix socket path is limited to 108 bytes on Linux.
SOCKET_PATH_LIMIT = 108
STOP_TIMEOUT_S = 20.0
COLD_TIMEOUT_MS = 60_000
READY_POLL_TIMEOUT_S = 90.0


@dataclasses.dataclass(frozen=True)
class LanguageSpec:
    key: str
    language: str
    server_name: str
    binary: str
    version_argv: list[str]
    fixture_dir: str
    entry_relpath: str
    edit_template: str
    error_append: str
    wait_for_indexing: bool = False
    alternate_error_on_edit: bool = False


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


def try_read_rss_kb(pid: int) -> int | None:
    try:
        with open(f"/proc/{pid}/status", encoding="utf-8") as status:
            for line in status:
                if line.startswith("VmRSS:"):
                    return int(line.split()[1])
    except OSError:
        return None
    return None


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


def descendant_pids(pid: int) -> list[int]:
    children_by_parent: dict[int, list[int]] = {}
    for entry in Path("/proc").iterdir():
        if not entry.name.isdigit():
            continue
        try:
            stat = (entry / "stat").read_text(encoding="utf-8")
        except OSError:
            continue
        fields = stat.rsplit(")", 1)[1].split()
        ppid = int(fields[1])
        children_by_parent.setdefault(ppid, []).append(int(entry.name))

    out: list[int] = []
    stack = list(children_by_parent.get(pid, []))
    seen: set[int] = set()
    while stack:
        current = stack.pop()
        if current in seen:
            continue
        seen.add(current)
        out.append(current)
        stack.extend(children_by_parent.get(current, []))
    return sorted(out)


def command_name(pid: int) -> str:
    try:
        return Path(f"/proc/{pid}/comm").read_text(encoding="utf-8").strip()
    except OSError:
        return "?"


def snapshot_process_rss(pids: list[int]) -> list[dict[str, Any]]:
    rows = []
    for pid in pids:
        rss = try_read_rss_kb(pid)
        if rss is not None:
            rows.append({"name": command_name(pid), "rss_kB": rss})
    return rows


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


def capture_status(argv: list[str], env: dict[str, str] | None = None) -> tuple[int, str]:
    try:
        done = subprocess.run(argv, capture_output=True, text=True, timeout=60, env=env, check=False)
    except (OSError, subprocess.TimeoutExpired) as err:
        return -1, f"unavailable ({err})"
    text = (done.stdout or done.stderr).strip()
    first_line = text.splitlines()[0] if text else f"exit {done.returncode}"
    return done.returncode, first_line


def capture(argv: list[str], env: dict[str, str] | None = None) -> str:
    _, line = capture_status(argv, env)
    return line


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
        (work / name).mkdir(exist_ok=True)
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


def prepare_fixtures(work: Path, env: dict[str, str]) -> dict[str, Path]:
    fx_root = work / "fixtures"
    go_ws = fx_root / "go"
    write_fixture(go_ws, {"go.mod": GO_FIXTURE_MOD, "main.go": GO_FIXTURE_MAIN})

    ts_ws = fx_root / "ts"
    write_fixture(ts_ws, {"tsconfig.json": TS_FIXTURE_CONFIG, "src/main.ts": TS_FIXTURE_MAIN})

    py_ws = fx_root / "py"
    write_fixture(
        py_ws,
        {
            "pyproject.toml": PY_FIXTURE_TOML,
            "pyrightconfig.json": PY_FIXTURE_CONFIG,
            "main.py": PY_FIXTURE_MAIN,
        },
    )

    rs_ws = fx_root / "rs"
    write_fixture(rs_ws, {"Cargo.toml": RS_FIXTURE_TOML, "src/main.rs": RS_FIXTURE_MAIN})

    cpp_ws = fx_root / "cpp"
    cpp_file = cpp_ws / "main.cpp"
    compiler = (
        shutil.which("clang++", path=env.get("PATH"))
        or shutil.which("g++", path=env.get("PATH"))
        or shutil.which("c++", path=env.get("PATH"))
        or "c++"
    )
    compile_db = (
        json.dumps(
            [
                {
                    "directory": str(cpp_ws),
                    "command": f"{compiler} -std=c++20 -Wall -Wextra -c {cpp_file}",
                    "file": str(cpp_file),
                }
            ],
            indent=2,
        )
        + "\n"
    )
    write_fixture(cpp_ws, {"main.cpp": CPP_FIXTURE_MAIN, "compile_commands.json": compile_db})

    return {
        "go": go_ws,
        "ts": ts_ws,
        "py": py_ws,
        "rs": rs_ws,
        "cpp": cpp_ws,
    }


def run_diagnostics(
    exe: str,
    env: dict[str, str],
    workspace: Path,
    file: Path,
    timeout_ms: int = 0,
) -> tuple[dict[str, Any], float]:
    argv = [exe, "diagnostics", "--json", "--mode", "all"]
    if timeout_ms > 0:
        argv.extend(["--timeout-ms", str(timeout_ms)])
    argv.extend(["--workspace", str(workspace), str(file)])
    start = time.perf_counter_ns()
    done = subprocess.run(argv, env=env, capture_output=True, text=True, timeout=300, check=False)
    wall = elapsed_ms(start)
    if done.returncode != 0:
        die(f"diagnostics failed (exit {done.returncode}): {done.stderr.strip()}")
    return json.loads(done.stdout), wall


def run_status(exe: str, env: dict[str, str], workspace: Path) -> dict[str, Any]:
    argv = [exe, "status", "--json", "--workspace", str(workspace)]
    done = subprocess.run(argv, env=env, capture_output=True, text=True, timeout=30, check=False)
    if done.returncode != 0:
        die(f"status failed (exit {done.returncode}): {done.stderr.strip()}")
    return json.loads(done.stdout)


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


def stop_daemon_and_descendants(daemon: subprocess.Popen[bytes]) -> tuple[int | None, list[str]]:
    descendants = [(pid, command_name(pid)) for pid in descendant_pids(daemon.pid)]
    exit_code = stop_popen(daemon)
    for pid, name in descendants:
        if not stop_pid(pid):
            die(f"child pid {pid} ({name}) did not stop")
    return exit_code, [name for _, name in descendants]


def build_binary(repo: Path, out: Path) -> None:
    out.parent.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, CGO_ENABLED="0")
    argv = ["go", "build", "-trimpath", "-ldflags", "-s -w", "-o", str(out), "./cmd/webtile-focus"]
    done = subprocess.run(argv, cwd=repo, env=env, capture_output=True, text=True, timeout=900, check=False)
    if done.returncode != 0:
        die(f"go build failed: {done.stderr.strip()}")


def probe_server(spec: LanguageSpec, env: dict[str, str]) -> tuple[bool, str]:
    path_str = env.get("PATH", "")
    binary_path = shutil.which(spec.binary, path=path_str)
    if not binary_path:
        return False, f"{spec.binary} not found on PATH"
    rc, line = capture_status(spec.version_argv, env)
    if rc != 0:
        return False, f"{spec.binary} failed version check ({line})"
    return True, line


def warm_rows(
    exe: str,
    env: dict[str, str],
    workspace: Path,
    file: Path,
    runs: int,
    edit_template: str | None,
    alternate_error_append: str | None = None,
) -> list[dict[str, Any]]:
    rows = []
    base = file.read_text(encoding="utf-8")
    try:
        for i in range(runs):
            if edit_template is not None:
                if alternate_error_append is not None and i % 2 == 0:
                    file.write_text(base + alternate_error_append, encoding="utf-8")
                else:
                    file.write_text(base + edit_template.format(i=i), encoding="utf-8")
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
        if edit_template is not None:
            file.write_text(base, encoding="utf-8")
    return rows


def measure_language(
    spec: LanguageSpec,
    version: str,
    exe: str,
    env: dict[str, str],
    daemon_pid: int,
    workspace: Path,
    diag_runs: int,
    rss_wait_s: float = 1.0,
) -> tuple[dict[str, Any], dict[str, Any], list[dict[str, Any]]]:
    """Measure cold request, error detection, child RSS, and warm unchanged/edited settles."""
    file_path = workspace / spec.entry_relpath
    base = file_path.read_text(encoding="utf-8")
    before_pids = set(descendant_pids(daemon_pid))

    cold_start_ns = time.perf_counter_ns()
    first, first_wall = run_diagnostics(exe, env, workspace, file_path, timeout_ms=COLD_TIMEOUT_MS)
    first_server = (first.get("servers") or [{}])[0]
    actual_server = first_server.get("server")
    if actual_server != spec.server_name:
        die(f"{spec.key} expected server {spec.server_name!r}, got {actual_server!r}")

    # Verify the server is fully indexed and actually reports a real type error.
    error_res: dict[str, Any] = {}
    error_wall = 0.0
    try:
        file_path.write_text(base + spec.error_append, encoding="utf-8")
        if spec.wait_for_indexing:
            deadline = time.monotonic() + READY_POLL_TIMEOUT_S
            while True:
                st = run_status(exe, env, workspace)
                indexing = any(
                    s.get("language") == spec.language and s.get("indexing")
                    for s in st.get("servers", [])
                )
                error_res, error_wall = run_diagnostics(
                    exe, env, workspace, file_path, timeout_ms=COLD_TIMEOUT_MS
                )
                if not indexing and error_res.get("status") == "found":
                    break
                if time.monotonic() >= deadline:
                    die(
                        f"{spec.key} did not finish indexing and report error within "
                        f"{READY_POLL_TIMEOUT_S}s (last status={error_res.get('status')!r}, indexing={indexing})"
                    )
                time.sleep(0.25)
        else:
            error_res, error_wall = run_diagnostics(
                exe, env, workspace, file_path, timeout_ms=COLD_TIMEOUT_MS
            )
            if error_res.get("status") != "found":
                die(
                    f"{spec.key} error probe expected status='found', got {error_res.get('status')!r}: "
                    f"{json.dumps(error_res)}"
                )
    finally:
        file_path.write_text(base, encoding="utf-8")

    cold_ready_wall_ms = round(elapsed_ms(cold_start_ns), 1)

    # Restore clean state and settle once before sampling warm unchanged / warm edited.
    restore_res, _ = run_diagnostics(exe, env, workspace, file_path, timeout_ms=COLD_TIMEOUT_MS)
    if restore_res.get("status") != "clean":
        die(
            f"{spec.key} restore expected status='clean', got {restore_res.get('status')!r}: "
            f"{json.dumps(restore_res)}"
        )

    time.sleep(rss_wait_s)
    new_pids = sorted(set(descendant_pids(daemon_pid)) - before_pids)
    child_procs = snapshot_process_rss(new_pids)
    child_rss_total = sum(p["rss_kB"] for p in child_procs)

    unchanged = warm_rows(exe, env, workspace, file_path, diag_runs, edit_template=None)
    edited = warm_rows(
        exe,
        env,
        workspace,
        file_path,
        diag_runs,
        edit_template=spec.edit_template,
        alternate_error_append=spec.error_append if spec.alternate_error_on_edit else None,
    )

    unchanged_statuses = sorted({str(r["status"]) for r in unchanged})
    edited_statuses = sorted({str(r["status"]) for r in edited})
    if "unknown" in unchanged_statuses or "unknown" in edited_statuses:
        die(
            f"{spec.key} produced unknown verdict in warm runs "
            f"(unchanged={unchanged_statuses}, edited={edited_statuses})"
        )

    error_server = (error_res.get("servers") or [{}])[0]
    first_diag = (error_res.get("diagnostics") or [{}])[0]
    entry: dict[str, Any] = {
        "language": spec.language,
        "server": actual_server,
        "version": version,
        "settle_method": first_server.get("settleMethod"),
        "cold_first_request": {
            "status": first.get("status"),
            "settle_ms": first_server.get("durationMs"),
            "total_ms": first.get("durationMs"),
            "wall_ms": round(first_wall, 1),
        },
        "cold_ready_wall_ms": cold_ready_wall_ms,
        "error_probe": {
            "status": error_res.get("status"),
            "settle_ms": error_server.get("durationMs"),
            "total_ms": error_res.get("durationMs"),
            "wall_ms": round(error_wall, 1),
            "diagnostic_count": error_res.get("totalCount"),
            "first_code": first_diag.get("code"),
        },
        "child_rss_kB": child_rss_total,
        "child_processes": child_procs,
        "unchanged_file": {
            "settle_ms": summarize([r["settle_ms"] for r in unchanged]),
            "total_ms": summarize([r["total_ms"] for r in unchanged]),
            "wall_ms": summarize([r["wall_ms"] for r in unchanged]),
            "statuses": unchanged_statuses,
        },
        "after_one_edit": {
            "settle_ms": summarize([r["settle_ms"] for r in edited]),
            "total_ms": summarize([r["total_ms"] for r in edited]),
            "wall_ms": summarize([r["wall_ms"] for r in edited]),
            "statuses": edited_statuses,
        },
    }
    return entry, first, child_procs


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


def build_language_specs(env: dict[str, str]) -> tuple[list[LanguageSpec], dict[str, str]]:
    """Return (available_specs, skipped_reasons) matching Focus's server preference order."""
    skipped: dict[str, str] = {}
    available: list[LanguageSpec] = []

    go_spec = LanguageSpec(
        key="go_gopls",
        language="go",
        server_name="gopls",
        binary="gopls",
        version_argv=["gopls", "version"],
        fixture_dir="go",
        entry_relpath="main.go",
        edit_template="\nvar benchEdit = {i}\n",
        error_append='\nvar benchErr int = "not an int"\n',
    )
    ok, info = probe_server(go_spec, env)
    if ok:
        available.append(go_spec)
    else:
        skipped[go_spec.key] = info

    tsgo_spec = LanguageSpec(
        key="typescript_tsgo",
        language="typescript",
        server_name="tsgo",
        binary="tsgo",
        version_argv=["tsgo", "--version"],
        fixture_dir="ts",
        entry_relpath="src/main.ts",
        edit_template="\nexport const benchEdit: number = {i};\n",
        error_append='\nexport const benchErr: number = "not a number";\n',
    )
    tsls_spec = LanguageSpec(
        key="typescript_tsls",
        language="typescript",
        server_name="typescript-language-server",
        binary="typescript-language-server",
        version_argv=["typescript-language-server", "--version"],
        fixture_dir="ts",
        entry_relpath="src/main.ts",
        edit_template="\nexport const benchEdit: number = {i};\n",
        error_append='\nexport const benchErr: number = "not a number";\n',
        # typescript-language-server suppresses redundant empty publishDiagnostics on
        # clean->clean edits, so alternate error/clean transitions to measure active push settle.
        alternate_error_on_edit=True,
    )
    tsgo_ok, tsgo_info = probe_server(tsgo_spec, env)
    if tsgo_ok:
        available.append(tsgo_spec)
    else:
        tsls_ok, tsls_info = probe_server(tsls_spec, env)
        if tsls_ok:
            available.append(tsls_spec)
        else:
            skipped[tsgo_spec.key] = tsgo_info
            skipped[tsls_spec.key] = tsls_info

    basedpy_spec = LanguageSpec(
        key="python_basedpyright",
        language="python",
        server_name="basedpyright-langserver",
        binary="basedpyright-langserver",
        version_argv=["basedpyright", "--version"],
        fixture_dir="py",
        entry_relpath="main.py",
        edit_template="\nbench_edit: int = {i}\n",
        error_append='\nbench_err: int = "not an int"\n',
    )
    pyright_spec = LanguageSpec(
        key="python_pyright",
        language="python",
        server_name="pyright-langserver",
        binary="pyright-langserver",
        version_argv=["pyright", "--version"],
        fixture_dir="py",
        entry_relpath="main.py",
        edit_template="\nbench_edit: int = {i}\n",
        error_append='\nbench_err: int = "not an int"\n',
    )
    basedpy_ok, basedpy_info = probe_server(basedpy_spec, env)
    if basedpy_ok:
        available.append(basedpy_spec)
    else:
        pyright_ok, pyright_info = probe_server(pyright_spec, env)
        if pyright_ok:
            available.append(pyright_spec)
        else:
            skipped[basedpy_spec.key] = basedpy_info
            skipped[pyright_spec.key] = pyright_info

    rust_spec = LanguageSpec(
        key="rust_analyzer",
        language="rust",
        server_name="rust-analyzer",
        binary="rust-analyzer",
        version_argv=["rust-analyzer", "--version"],
        fixture_dir="rs",
        entry_relpath="src/main.rs",
        edit_template="\n#[allow(dead_code)]\nconst BENCH_EDIT: i32 = {i};\n",
        error_append='\n#[allow(dead_code)]\nfn bench_err() -> i32 { "not an int" }\n',
        wait_for_indexing=True,
    )
    rust_ok, rust_info = probe_server(rust_spec, env)
    if rust_ok:
        available.append(rust_spec)
    else:
        skipped[rust_spec.key] = rust_info

    cpp_spec = LanguageSpec(
        key="cpp_clangd",
        language="c",
        server_name="clangd",
        binary="clangd",
        version_argv=["clangd", "--version"],
        fixture_dir="cpp",
        entry_relpath="main.cpp",
        edit_template="\n[[maybe_unused]] constexpr int bench_edit = {i};\n",
        error_append='\nint bench_err() { return "not an int"; }\n',
    )
    cpp_ok, cpp_info = probe_server(cpp_spec, env)
    if cpp_ok:
        available.append(cpp_spec)
    else:
        skipped[cpp_spec.key] = cpp_info

    return available, skipped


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

    fixtures = prepare_fixtures(work, env)
    specs, skipped = build_language_specs(env)

    versions: dict[str, str] = {}
    for spec in specs:
        _, ver = capture_status(spec.version_argv, env)
        if spec.key == "typescript_tsls":
            rc_tsc, tsc_ver = capture_status(["tsc", "--version"], env)
            if rc_tsc == 0:
                ver = f"{ver} (typescript {tsc_ver})"
        versions[spec.key] = ver

    size = os.path.getsize(exe)
    f2: dict[str, Any] = {}
    f4: dict[str, Any] = {}
    results: dict[str, Any] = {
        "meta": {
            "utc": datetime.datetime.now(datetime.UTC).isoformat(timespec="seconds"),
            "repo": str(repo),
            "git": git_state(repo),
            "os": read_os_release(),
            "kernel": capture(["uname", "-sr"]),
            "cpu_model": read_cpu_model(),
            "cpu_threads": os.cpu_count(),
            "loadavg_start": [round(x, 2) for x in os.getloadavg()],
            "go": capture(["go", "version"]),
            "python": platform.python_version(),
            "servers": versions,
            "build": 'CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" ./cmd/webtile-focus',
            "isolation": "fresh HOME and XDG_CONFIG/CACHE/DATA/STATE/RUNTIME_DIR under --work; "
            "RUSTUP_HOME and CARGO_HOME pass through from the real environment",
        },
        "F1_binary": {"bytes": size, "MiB": round(size / (1 << 20), 2)},
        "F2_daemon_rss": f2,
        "F4_warm_diagnostics": f4,
        "F4_skipped": skipped,
    }

    daemon = start_daemon(exe, env, sock_path, work / "daemon.log")
    try:
        wait_healthy(sock_path)
        time.sleep(args.idle_seconds)
        f2["idle_after_start_kB"] = read_rss_kb(daemon.pid)
        f2["idle_children"] = [command_name(pid) for pid in descendant_pids(daemon.pid)]

        for spec in specs:
            rss_wait = 2.0 if spec.key == "go_gopls" else 1.0
            entry, first, child_procs = measure_language(
                spec=spec,
                version=versions[spec.key],
                exe=exe,
                env=env,
                daemon_pid=daemon.pid,
                workspace=fixtures[spec.fixture_dir],
                diag_runs=args.diag_runs,
                rss_wait_s=rss_wait,
            )
            f4[spec.key] = entry
            if spec.key == "go_gopls":
                f2["after_one_go_diagnostics_kB"] = read_rss_kb(daemon.pid)
                f2["after_one_go_diagnostics_children"] = child_procs
                f2["first_go_request_status"] = first.get("status")
                f2["first_go_request_total_ms"] = first.get("durationMs")
                f2["first_go_request_settle_ms"] = (first.get("servers") or [{}])[0].get("durationMs")
                f2["first_go_request_wall_ms"] = entry["cold_first_request"]["wall_ms"]

        f2["after_all_languages_kB"] = read_rss_kb(daemon.pid)
        f2["after_all_languages_children"] = snapshot_process_rss(descendant_pids(daemon.pid))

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
        exit_code, children_at_stop = stop_daemon_and_descendants(daemon)
        f2["daemon_exit_code"] = exit_code
        f2["children_at_stop"] = children_at_stop

    cold = run_cold_mcp(exe, env, sock_path, stderr_log, args.cold_mcp_runs)
    results["F3_mcp_initialize"]["default_cold_auto_start"] = {
        "spawn_to_response_ms": summarize([s for s, _ in cold]),
        "request_to_response_ms": summarize([r for _, r in cold]),
    }
    results["meta"]["loadavg_end"] = [round(x, 2) for x in os.getloadavg()]

    out_path = work / "results.json"
    out_path.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(results, indent=2))
    print(f"\nwrote {out_path}")


if __name__ == "__main__":
    main()
