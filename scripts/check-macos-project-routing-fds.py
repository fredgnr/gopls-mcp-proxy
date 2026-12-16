#!/usr/bin/env python3
"""Fail if macOS project routing leaks watcher FDs or falls back to polling.

Uses only disposable Go modules. Requires a built proxy, Go and gopls; emits
diagnostic JSON even on failure. The proxy's default refresh timeout is unchanged.
"""
import argparse
from collections import deque
import ctypes
import json
import os
from pathlib import Path
import platform
import queue
import resource
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time


DATA_FILES = 640
FD_CAP = 1024
FD_TOLERANCE = 8


def cap_child():
    # Set both limits: Go may raise a child's soft limit to its hard limit.
    resource.setrlimit(resource.RLIMIT_NOFILE, (FD_CAP, FD_CAP))


def fd_counter():
    libproc = ctypes.CDLL("/usr/lib/libproc.dylib", use_errno=True)
    proc_pidinfo = libproc.proc_pidinfo
    proc_pidinfo.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_uint64,
                            ctypes.c_void_p, ctypes.c_int]
    proc_pidinfo.restype = ctypes.c_int

    class FDInfo(ctypes.Structure):
        _fields_ = [("fd", ctypes.c_int32), ("kind", ctypes.c_uint32)]

    def count(pid):
        # PROC_PIDLISTFDS = 1; reject truncation instead of undercounting a leak.
        buf = (FDInfo * 16384)()
        ctypes.set_errno(0)
        size = proc_pidinfo(pid, 1, 0, buf, ctypes.sizeof(buf))
        if size <= 0 or size >= ctypes.sizeof(buf) or size % ctypes.sizeof(FDInfo):
            raise RuntimeError(f"cannot count PID {pid} FDs: bytes={size}, errno={ctypes.get_errno()}")
        return size // ctypes.sizeof(FDInfo)

    return count


class Peer:
    def __init__(self, args, cwd, capped, deadline):
        self.deadline = deadline
        self.events = queue.Queue()
        self.stderr_tail = deque(maxlen=60)
        self.reader_errors = []
        self.emfile_count = self.watch_failure_count = self.stopped = 0
        self.stdout_closed = False
        self.response = None
        self.request_id = None
        env = dict(os.environ, GOWORK="off", GOENV="off", GOPROXY="off", GOTOOLCHAIN="local")
        self.proc = subprocess.Popen(args, cwd=cwd, env=env, stdin=subprocess.PIPE,
                                     stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                     start_new_session=True,
                                     preexec_fn=cap_child if capped else None)
        self.readers = [threading.Thread(target=self.read, args=(name, pipe), daemon=True)
                        for name, pipe in (("stdout", self.proc.stdout), ("stderr", self.proc.stderr))]
        for reader in self.readers:
            reader.start()

    def read(self, name, pipe):
        try:
            while line := pipe.readline(1024 * 1024 + 1):
                if len(line) > 1024 * 1024:
                    raise RuntimeError(f"{name} line exceeds 1 MiB")
                text = line.decode("utf-8")
                if name == "stderr":
                    self.stderr_tail.append(text.rstrip()[-2000:])
                    if "too many open files" in text.lower():
                        self.events.put(("emfile", None))
                    if "watch registration failed" in text or "watcher unavailable" in text:
                        self.events.put(("watch_failure", None))
                    try:
                        event = json.loads(text)
                    except ValueError:
                        continue
                    if isinstance(event, dict) and event.get("msg") == "backend stopped" and event.get("reason") == "call_complete":
                        self.events.put(("stopped", None))
                else:
                    event = json.loads(text)
                    if not isinstance(event, dict):
                        raise RuntimeError("stdout message is not a JSON object")
                    self.events.put(("message", event))
        except Exception as exc:
            self.events.put(("reader_error", f"{name}: {exc}"))
        finally:
            self.events.put(("closed", name))

    def send(self, message):
        self.proc.stdin.write((json.dumps(message) + "\n").encode())
        self.proc.stdin.flush()

    def pump(self, timeout=0):
        try:
            kind, value = self.events.get(timeout=max(0, timeout))
        except queue.Empty:
            return
        if kind == "message":
            if "method" in value:
                if "id" in value:
                    # No client capabilities are advertised during initialize.
                    self.send({"jsonrpc": "2.0", "id": value["id"],
                               "error": {"code": -32601, "message": "Unsupported client method"}})
            elif self.request_id is not None and value.get("id") == self.request_id:
                self.response = value
            else:
                self.reader_errors.append(f"unexpected RPC response: {value}")
        elif kind == "stopped":
            self.stopped += 1
        elif kind == "emfile":
            self.emfile_count += 1
        elif kind == "watch_failure":
            self.watch_failure_count += 1
        elif kind == "reader_error":
            self.reader_errors.append(value)
        elif kind == "closed" and value == "stdout":
            self.stdout_closed = True

    def check_live(self):
        while not self.events.empty():
            self.pump()
        if self.reader_errors:
            raise RuntimeError("; ".join(self.reader_errors))
        if self.stdout_closed or self.proc.poll() is not None:
            raise RuntimeError(f"premature proxy EOF/exit (exit={self.proc.poll()})")
        if time.monotonic() >= self.deadline:
            raise TimeoutError("parent time budget exhausted")

    def rpc(self, request_id, method, params):
        self.check_live()
        self.request_id, self.response = request_id, None
        self.send({"jsonrpc": "2.0", "id": request_id, "method": method, "params": params})
        deadline = min(self.deadline, time.monotonic() + 90)
        while self.response is None:
            self.check_live()
            if time.monotonic() >= deadline:
                raise TimeoutError(f"{method} response timed out")
            self.pump(min(0.1, deadline - time.monotonic()))
        response = self.response
        self.request_id = None
        result = response.get("result")
        if "error" in response or not isinstance(result, dict) or result.get("isError"):
            raise RuntimeError(f"{method} failed: {response}")
        return result

    def wait_stopped(self, expected):
        deadline = min(self.deadline, time.monotonic() + 10)
        while self.stopped < expected:
            self.check_live()
            if time.monotonic() >= deadline:
                raise TimeoutError("backend did not stop with reason=call_complete")
            self.pump(0.05)

    def stable_fds(self, count_fds, sample, minimum, maximum=None):
        deadline = min(self.deadline, time.monotonic() + 5)
        recent = deque(maxlen=6)
        observations = sample["fd_observations"] = []
        while time.monotonic() < deadline:
            self.check_live()
            count = count_fds(self.proc.pid)
            if not observations or observations[-1] != count:
                observations.append(count)
            now = time.monotonic()
            recent.append((now, count))
            values = [value for _, value in recent]
            if (len(recent) == 6 and now - recent[0][0] >= 0.2
                    and max(values) - min(values) <= 2 and min(values) >= minimum
                    and (maximum is None or max(values) <= maximum)):
                sample["fd"] = min(values)
                return sample["fd"]
            self.pump(0.05)
        raise RuntimeError(f"FDs did not settle in [{minimum}, {maximum}]: {observations[-20:]}")

    def close(self):
        errors = []
        try:
            self.proc.stdin.close()
        except (OSError, ValueError) as exc:
            errors.append(f"stdin close: {exc}")
        try:
            self.proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            errors.append("proxy did not exit after stdin EOF; forced process-group cleanup")
            self.kill_group(signal.SIGTERM)
            try:
                # Give the proxy its default six-second backend cleanup budget.
                self.proc.wait(timeout=8)
            except subprocess.TimeoutExpired:
                self.kill_group(signal.SIGKILL)
                self.proc.wait(timeout=3)
        for reader in self.readers:
            reader.join(timeout=2)
        if any(reader.is_alive() for reader in self.readers):
            errors.append("reader did not reach EOF after proxy exit")
            self.kill_group(signal.SIGKILL)
            for reader in self.readers:
                reader.join(timeout=2)
        for reader, pipe in zip(self.readers, (self.proc.stdout, self.proc.stderr)):
            if not reader.is_alive():
                pipe.close()
        while not self.events.empty():
            self.pump()
        errors.extend(self.reader_errors)
        if self.proc.returncode != 0:
            errors.append(f"proxy exit code {self.proc.returncode}")
        if self.emfile_count or self.watch_failure_count:
            errors.append("EMFILE or watcher registration failure occurred")
        return errors

    def kill_group(self, sig):
        try:
            os.killpg(self.proc.pid, sig)
        except ProcessLookupError:
            pass


class FileChurn:
    """Keep excluded files changing while their project's watcher is closed.

    The first file remains on disk until the caller observes its new watch FD.
    That handshake prevents an inactive watcher from passing this regression.
    """

    def __init__(self, root, deadline):
        self.source = root / "fd-churn-source.dat"
        self.renamed = root / "fd-churn-renamed.dat"
        self.deadline = deadline
        self.created = threading.Event()
        self.release = threading.Event()
        self.cycled = threading.Event()
        self.stop = threading.Event()
        self.lock = threading.Lock()
        self.cycles = 0
        self.errors = []
        self.thread = threading.Thread(target=self.run, daemon=True)
        self.thread.start()

    def run(self):
        try:
            self.source.write_bytes(b"excluded watcher regression\n")
            self.created.set()
            while not self.release.wait(0.01):
                if self.stop.is_set():
                    return
                if time.monotonic() >= self.deadline:
                    raise TimeoutError("churn registration handshake timed out")
            while not self.stop.is_set():
                if time.monotonic() >= self.deadline:
                    raise TimeoutError("file churn exhausted its parent budget")
                self.source.replace(self.renamed)
                self.renamed.unlink()
                with self.lock:
                    self.cycles += 1
                self.cycled.set()
                if self.stop.wait(0.002):
                    return
                self.source.write_bytes(b"excluded watcher regression\n")
        except Exception as exc:
            self.errors.append(f"{type(exc).__name__}: {exc}")
        finally:
            for path in (self.source, self.renamed):
                try:
                    path.unlink(missing_ok=True)
                except OSError as exc:
                    self.errors.append(f"churn cleanup: {exc}")

    def wait(self, event, stage):
        deadline = min(self.deadline, time.monotonic() + 5)
        while not event.wait(0.01):
            if not self.thread.is_alive():
                raise RuntimeError(f"file churn stopped during {stage}: {self.errors}")
            if time.monotonic() >= deadline:
                raise TimeoutError(f"file churn timed out during {stage}")

    def count(self):
        with self.lock:
            return self.cycles

    def close(self):
        self.stop.set()
        self.release.set()
        self.thread.join(timeout=3)
        errors = list(self.errors)
        if self.thread.is_alive():
            errors.append("file churn did not stop within three seconds")
        return {"cycles": self.count(), "errors": errors}


def run_case(proxy, gopls, mode, root, deadline, count_fds, check_shrink, check_churn=False):
    report = {"mode": mode, "child_fd_cap": FD_CAP if mode == "capped" else None,
              "status": "fail", "samples": [], "errors": []}
    peer = None
    try:
        projects = {}
        for name in ("a", "b", "small") if check_shrink else ("a", "b"):
            path = root / name
            (path / "local").mkdir(parents=True)
            (path / "go.mod").write_text(f"module example.org/{name}\n\ngo 1.25.0\n")
            (path / "doc.go").write_text("package sample\n")
            for i in range(DATA_FILES if name != "small" else 0):
                (path / "local" / f"{i}.dat").touch()
            projects[name] = path
        args = [proxy, "--project-routing", "--refresh-mode", "per-call",
                "--backend-lifecycle", "on-demand", "--backend-idle-timeout", "20s",
                "--include", "*.go", "--include", "go.mod", "--", gopls, "mcp"]
        peer = Peer(args, projects["a"], mode == "capped", deadline)
        report["pid"] = peer.proc.pid
        peer.rpc(1, "initialize", {"protocolVersion": "2025-11-25", "capabilities": {},
                                   "clientInfo": {"name": "project-routing-fd-gate", "version": "1"}})
        peer.send({"jsonrpc": "2.0", "method": "notifications/initialized", "params": {}})
        catalog = peer.rpc(2, "tools/list", {})
        if not any(tool.get("name") == "go_workspace" for tool in catalog.get("tools", [])):
            raise RuntimeError("go_workspace is unavailable")
        initial = {"project": "a", "stage": "tools/list"}
        report["samples"].append(initial)
        baseline = peer.stable_fds(count_fds, initial, DATA_FILES)
        current, current_fd = "a", baseline
        destinations = ["b", "a", "b", "a"] + (["small", "a"] if check_shrink else [])
        for index, name in enumerate(destinations, start=1):
            sample = {"project": name, "source_project": current, "stage": "tools/call"}
            report["samples"].append(sample)
            churn = None
            try:
                if check_churn:
                    churn = FileChurn(projects[current] / "local", deadline)
                    sample["churn"] = {"fd_before_create": current_fd, "registration": {}}
                    churn.wait(churn.created, "initial file creation")
                    peer.stable_fds(count_fds, sample["churn"]["registration"],
                                    current_fd + 1, current_fd + FD_TOLERANCE)
                    churn.release.set()
                    churn.wait(churn.cycled, "first create/rename/remove cycle")
                    sample["churn"]["cycles_before_rpc"] = churn.count()
                start = time.monotonic()
                try:
                    result = peer.rpc(index + 2, "tools/call", {
                        "name": "go_workspace", "arguments": {"project_dir": str(projects[name])}})
                finally:
                    sample["seconds"] = round(time.monotonic() - start, 3)
                    if churn is not None:
                        sample["churn"]["cycles_after_rpc"] = churn.count()
            finally:
                if churn is not None:
                    summary = churn.close()
                    sample["churn"].update(summary)
                    report["errors"].extend(f"file churn: {error}" for error in summary["errors"])
            if churn is not None:
                if sample["churn"]["errors"]:
                    raise RuntimeError("file churn failed during the project switch")
                if sample["churn"]["cycles_after_rpc"] <= sample["churn"]["cycles_before_rpc"]:
                    raise RuntimeError("no create/rename/remove cycle overlapped the project switch")
            serialized = json.dumps(result)
            modules = {project for project in projects if f"example.org/{project}" in serialized}
            sample["modules"] = sorted(modules)
            if modules != {name}:
                raise RuntimeError(f"go_workspace selected modules {sorted(modules)}, expected only {name}")
            peer.wait_stopped(index)
            sample["stage"] = "call_complete"
            minimum = DATA_FILES if name != "small" else 1
            maximum = baseline + FD_TOLERANCE - (DATA_FILES if name == "small" else 0)
            current_fd = peer.stable_fds(count_fds, sample, minimum, maximum)
            current = name
        # Compare like-for-like dormant samples as well as the initial live backend.
        large = [sample["fd"] for sample in report["samples"][1:] if sample["project"] != "small"]
        if max(large) - min(large) > FD_TOLERANCE:
            raise RuntimeError(f"FDs grew between equal-sized projects: {large}")
    except (Exception, KeyboardInterrupt) as exc:
        report["errors"].append(f"{type(exc).__name__}: {exc}")
    finally:
        if peer is not None:
            try:
                report["errors"].extend(peer.close())
            except Exception as exc:
                report["errors"].append(f"cleanup failed: {exc}")
                peer.kill_group(signal.SIGKILL)
                try:
                    peer.proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    report["errors"].append("proxy did not reap after SIGKILL")
            report.update(proxy_exit=peer.proc.poll(), emfile_count=peer.emfile_count,
                          watch_failure_count=peer.watch_failure_count,
                          stderr_tail=list(peer.stderr_tail))
    if not report["errors"]:
        report["status"] = "pass"
    return report


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--proxy", default="gopls-mcp-proxy", help="built proxy executable")
    parser.add_argument("--gopls", default=os.environ.get("GOPLS_BIN", "gopls"))
    parser.add_argument("--mode", choices=("both", "uncapped", "capped"), default="both")
    parser.add_argument("--timeout", type=float, default=240, help="total work budget in seconds, plus bounded cleanup")
    parser.add_argument("--check-shrink", action="store_true", help="also switch to a small project and back")
    parser.add_argument("--check-churn", action="store_true", help="change excluded files while switching projects")
    opts = parser.parse_args()
    report = {"status": "fail", "platform": platform.system(), "architecture": platform.machine(),
              "data_files_per_project": DATA_FILES, "fd_tolerance": FD_TOLERANCE,
              "check_churn": opts.check_churn, "cases": []}
    deadline = time.monotonic() + opts.timeout
    try:
        if platform.system() != "Darwin":
            raise RuntimeError("this gate requires macOS; it must not silently skip on another platform")
        if not 1 <= opts.timeout <= 1800:
            raise ValueError("--timeout must be between 1 and 1800 seconds")
        executables = [shutil.which(value) for value in (opts.proxy, opts.gopls, "go")]
        if not all(executables):
            raise RuntimeError("proxy, gopls and go must be available")
        proxy, gopls, go = [str(Path(value).resolve()) for value in executables]
        hard_limit = resource.getrlimit(resource.RLIMIT_NOFILE)[1]
        if opts.mode != "uncapped" and hard_limit != resource.RLIM_INFINITY and hard_limit < FD_CAP:
            raise RuntimeError("parent hard descriptor limit is below 1024")
        for name, command in (("proxy_build", [go, "version", "-m", proxy]),
                              ("gopls_version", [gopls, "version"])):
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise TimeoutError("parent time budget exhausted during version checks")
            report[name] = subprocess.check_output(command, text=True, timeout=min(10, remaining)).strip()
        count_fds = fd_counter()
        modes = ("uncapped", "capped") if opts.mode == "both" else (opts.mode,)
        with tempfile.TemporaryDirectory(prefix="gopls-routing-fds-") as directory:
            root = Path(directory).resolve()
            for mode in modes:
                if time.monotonic() >= deadline:
                    raise TimeoutError("parent time budget exhausted before all cases ran")
                report["cases"].append(run_case(proxy, gopls, mode, root / mode, deadline,
                                                count_fds, opts.check_shrink, opts.check_churn))
        if all(case["status"] == "pass" for case in report["cases"]):
            report["status"] = "pass"
    except (Exception, KeyboardInterrupt) as exc:
        report["error"] = f"{type(exc).__name__}: {exc}"
    print(json.dumps(report, indent=2))
    return 0 if report["status"] == "pass" else 1


if __name__ == "__main__":
    sys.exit(main())
