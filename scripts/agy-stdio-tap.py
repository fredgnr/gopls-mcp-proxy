#!/usr/bin/env python3
"""Record a child stdio session without parsing or changing protocol bytes.

All evidence goes into a new private subdirectory. stdout is exclusively the
child's stdout. Raw streams are authoritative; frame JSONL records their byte
offsets and base64 payloads (payloads over 64 MiB remain in the raw stream only).
This wrapper reads no credential/configuration files and dumps no environment.
"""

import argparse
import atexit
import base64
from datetime import datetime, timezone
import errno
import json
import os
from pathlib import Path
import queue
import signal
import subprocess
import sys
import threading
import time


MAX_FRAME_RECORD = 64 << 20


def write_all(fd, data):
    data = memoryview(data)
    while data:
        try:
            count = os.write(fd, data)
        except InterruptedError:
            continue
        if not count:
            raise OSError("zero-length write")
        data = data[count:]


def open_private(path):
    return os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)


def timestamp():
    return {
        "at": datetime.now(timezone.utc).isoformat(),
        "time_ns": time.time_ns(),
        "monotonic_ns": time.monotonic_ns(),
    }


class Evidence:
    def __init__(self, root):
        root.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.path = root / f"{time.time_ns()}-wrapper-{os.getpid()}"
        self.path.mkdir(mode=0o700)
        self.events_fd = open_private(self.path / "events.jsonl")
        self.frames_fd = open_private(self.path / "frames.jsonl")
        self.lock = threading.Lock()

    def append(self, fd, entry):
        raw = (json.dumps({**timestamp(), **entry}, ensure_ascii=True) + "\n").encode()
        with self.lock:
            write_all(fd, raw)

    def event(self, kind, **fields):
        self.append(self.events_fd, {"kind": kind, **fields})

    def json_file(self, name, entry):
        fd = open_private(self.path / name)
        try:
            write_all(fd, (json.dumps(entry, indent=2) + "\n").encode())
        finally:
            os.close(fd)


class WireRecord:
    def __init__(self, evidence, direction):
        self.evidence = evidence
        self.direction = direction
        self.filename = direction + ".bin"
        self.fd = open_private(evidence.path / self.filename)
        self.offset = 0
        self.length = 0
        self.pending = bytearray()

    def emit(self, terminated):
        entry = {
            "direction": self.direction,
            "boundary": "read",
            "raw_file": self.filename,
            "offset": self.offset,
            "length": self.length,
            "newline_terminated": terminated,
        }
        if self.pending is not None:
            entry["raw_base64"] = base64.b64encode(self.pending).decode("ascii")
            try:
                entry["raw_utf8"] = self.pending.decode("utf-8")
            except UnicodeDecodeError:
                pass
        self.evidence.append(self.evidence.frames_fd, entry)
        self.offset += self.length
        self.length = 0
        self.pending = bytearray()

    def feed(self, chunk):
        write_all(self.fd, chunk)
        start = 0
        while start < len(chunk):
            newline = chunk.find(b"\n", start)
            end = len(chunk) if newline < 0 else newline + 1
            piece = chunk[start:end]
            self.length += len(piece)
            if self.pending is not None:
                if self.length <= MAX_FRAME_RECORD:
                    self.pending.extend(piece)
                else:
                    self.pending = None
            if newline >= 0:
                self.emit(True)
            start = end

    def close(self):
        try:
            if self.length:
                self.emit(False)
        finally:
            os.close(self.fd)


def run(args):
    evidence = Evidence(args.evidence_dir)
    errors = queue.Queue()
    stdin_eof = threading.Event()
    first_signal = []
    shutdown_reason = None
    deadline = None
    forced = False

    def on_signal(signum, _frame):
        if not first_signal:
            first_signal.append(signum)

    for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(signum, on_signal)

    try:
        child = subprocess.Popen(
            args.command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, bufsize=0, start_new_session=True,
        )
    except OSError as exc:
        evidence.event("exec_error", error=str(exc))
        print(f"stdio recorder: child exec failed: {exc}", file=sys.stderr)
        return 127

    def emergency_cleanup():
        if child.poll() is None:
            try:
                os.killpg(child.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            try:
                child.wait(timeout=args.grace_seconds)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(child.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                child.wait(timeout=2)

    atexit.register(emergency_cleanup)

    evidence.json_file("process.json", {
        **timestamp(), "wrapper_pid": os.getpid(), "proxy_pid": child.pid,
        "proxy_pgid": child.pid, "command": args.command,
        "evidence_dir": str(evidence.path),
        "frame_boundary": "observed at wrapper reads, not delivery acknowledgement",
    })
    evidence.event("started", wrapper_pid=os.getpid(), proxy_pid=child.pid)

    def fail(direction, exc):
        errors.put((direction, str(exc)))
        try:
            evidence.event("io_error", direction=direction, error=str(exc))
        except OSError:
            pass
        try:
            write_all(2, f"stdio recorder: {direction}: {exc}\n".encode())
        except OSError:
            pass

    def pump_input():
        record = None
        try:
            record = WireRecord(evidence, "client-to-proxy")
            while chunk := os.read(0, 65536):
                record.feed(chunk)
                try:
                    write_all(child.stdin.fileno(), chunk)
                except OSError as exc:
                    if exc.errno == errno.EPIPE:
                        evidence.event("child_stdin_closed")
                        fail("client-to-proxy", exc)
                        return
                    raise
            child.stdin.close()
            evidence.event("stdin_eof")
            stdin_eof.set()
        except (OSError, ValueError) as exc:
            fail("client-to-proxy", exc)
        finally:
            if record is not None:
                try:
                    record.close()
                except OSError as exc:
                    fail("client-to-proxy-record", exc)

    def pump_output():
        record = None
        try:
            record = WireRecord(evidence, "proxy-to-client")
            while chunk := os.read(child.stdout.fileno(), 65536):
                record.feed(chunk)
                write_all(1, chunk)
            evidence.event("stdout_eof")
        except (OSError, ValueError) as exc:
            fail("proxy-to-client", exc)
        finally:
            if record is not None:
                try:
                    record.close()
                except OSError as exc:
                    fail("proxy-to-client-record", exc)

    def pump_stderr():
        fd = None
        try:
            fd = open_private(evidence.path / "proxy.stderr.log")
            while chunk := os.read(child.stderr.fileno(), 65536):
                write_all(fd, chunk)
                write_all(2, chunk)
            evidence.event("stderr_eof")
        except (OSError, ValueError) as exc:
            fail("proxy-stderr", exc)
        finally:
            if fd is not None:
                os.close(fd)

    threads = [threading.Thread(target=target, daemon=True) for target in
               (pump_input, pump_output, pump_stderr)]
    for thread in threads:
        thread.start()

    def forward(signum, reason):
        evidence.event("signal_forwarded", signal=signum, reason=reason)
        try:
            os.killpg(child.pid, signum)
        except ProcessLookupError:
            pass

    while child.poll() is None:
        now = time.monotonic()
        if first_signal and shutdown_reason != "signal":
            shutdown_reason = "signal"
            forward(first_signal[0], shutdown_reason)
            deadline = now + args.grace_seconds
        elif not errors.empty() and shutdown_reason is None:
            shutdown_reason = "io_error"
            forward(signal.SIGTERM, shutdown_reason)
            deadline = now + args.grace_seconds
        elif stdin_eof.is_set() and shutdown_reason is None:
            shutdown_reason = "stdin_eof"
            deadline = now + args.grace_seconds
        if deadline is not None and now >= deadline:
            if shutdown_reason == "stdin_eof":
                shutdown_reason = "eof_timeout"
                forward(signal.SIGTERM, shutdown_reason)
                deadline = now + args.grace_seconds
            else:
                forced = True
                forward(signal.SIGKILL, "cleanup_timeout")
                deadline = None
        time.sleep(0.02)

    child_code = child.wait()
    # Output pipes may still carry buffered data when wait() observes exit.
    for thread in threads[1:]:
        thread.join(args.grace_seconds)
    if any(thread.is_alive() for thread in threads[1:]):
        forced = True
        forward(signal.SIGKILL, "output_pipe_held_after_child_exit")
        for thread in threads[1:]:
            thread.join(1)
        if any(thread.is_alive() for thread in threads[1:]):
            fail("drain", OSError("output pipe remained open after child-group cleanup"))
    # Never wait for the parent's stdin after a child has independently exited.
    # A daemon input pump cannot prevent wrapper exit while the parent stays open.
    observed_errors = []
    while not errors.empty():
        observed_errors.append(errors.get_nowait())
    code = child_code if child_code >= 0 else 128 - child_code
    if first_signal:
        code = 128 + first_signal[0]
    elif code == 0 and (observed_errors or forced or shutdown_reason == "eof_timeout"):
        code = 1
    evidence.json_file("outcome.json", {
        **timestamp(), "wrapper_pid": os.getpid(), "proxy_pid": child.pid,
        "child_returncode": child_code, "wrapper_exit_code": code,
        "received_signal": first_signal[0] if first_signal else None,
        "shutdown_reason": shutdown_reason, "forced_cleanup": forced,
        "io_errors": observed_errors,
    })
    evidence.event("finished", child_returncode=child_code, wrapper_exit_code=code)
    return code


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--evidence-dir", type=Path, required=True)
    parser.add_argument("--grace-seconds", type=float, default=10.0)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args()
    if args.command and args.command[0] == "--":
        args.command = args.command[1:]
    if not args.command:
        parser.error("provide the child command after --")
    if not 0 < args.grace_seconds <= 60:
        parser.error("--grace-seconds must be between 0 and 60")
    if os.name != "posix":
        parser.error("this recorder requires POSIX process groups (Linux or macOS)")
    try:
        return run(args)
    except Exception as exc:
        print(f"stdio recorder: fatal: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
