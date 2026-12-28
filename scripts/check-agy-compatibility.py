#!/usr/bin/env python3
"""Verify a real, signed-in Antigravity CLI against a locally built proxy.

This uses the official CLI's persistent stream-json interface. It never creates
MCP requests itself: assertions read the byte-preserving stdio recorder. A model
answer or exit code alone cannot pass this check. Requires Python 3.10+, macOS or
Linux, Go, agy, and gopls. The harness does not read credential files. Raw
evidence stays in a private local directory; share the summary first.
"""

import argparse
import base64
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path
import platform
import queue
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import uuid


TOOLS = ("go_workspace", "go_search", "go_diagnostics")
MODULE = "example.com/agy-compatibility"
REPO = Path(__file__).resolve().parent.parent


class CheckError(Exception):
    def __init__(self, message, status="failed"):
        super().__init__(message)
        self.status = status


def require(condition, message, status="failed"):
    if not condition:
        raise CheckError(message, status)


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2, ensure_ascii=False) + "\n")


def executable(value):
    found = shutil.which(value)
    if found is None and Path(value).is_file():
        found = str(Path(value).resolve())
    require(found is not None and os.access(found, os.X_OK),
            f"Executable not found: {value}", "blocked")
    return str(Path(found).resolve())


def capture(argv, cwd=None, env=None, timeout=30):
    try:
        return subprocess.run(argv, cwd=cwd, env=env, capture_output=True,
                              text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired) as exc:
        raise CheckError(f"Cannot run {Path(argv[0]).name}: {exc}", "blocked") from exc


def version(argv):
    result = capture(argv)
    require(result.returncode == 0, f"Version command failed: {argv}", "blocked")
    return (result.stdout + result.stderr).strip()


def process_alive(pid):
    """Conservatively treat PID reuse as alive; never signal an observed PID."""
    result = capture(["ps", "-p", str(pid), "-o", "stat="], timeout=5)
    state = result.stdout.strip()
    return result.returncode == 0 and bool(state) and not state.startswith("Z")


def json_lines(path):
    if not path.exists():
        return []
    data = path.read_bytes()
    # A producer can be midway through its last write. Retry it next snapshot.
    complete = data[:data.rfind(b"\n") + 1]
    result = []
    for line in complete.splitlines():
        try:
            value = json.loads(line)
        except (UnicodeDecodeError, ValueError):
            continue  # gopls also writes ordinary text to proxy stderr.
        if isinstance(value, dict):
            result.append(value)
    return result


def transcript(tap):
    result = []
    for record in json_lines(tap / "frames.jsonl"):
        raw = record.get("raw_base64")
        if raw is not None:
            data = base64.b64decode(raw, validate=True)
        else:
            with (tap / record["raw_file"]).open("rb") as stream:
                stream.seek(record["offset"])
                data = stream.read(record["length"])
        try:
            value = json.loads(data)
        except (UnicodeDecodeError, ValueError) as exc:
            raise CheckError("MCP stream contains a non-JSON frame; inspect local evidence") from exc
        for frame in value if isinstance(value, list) else [value]:
            require(isinstance(frame, dict), "MCP frame must be an object")
            result.append({"frame": frame, "direction": record["direction"],
                           "time_ns": record["time_ns"], "index": len(result)})
    return result


def requests(frames, method):
    return [entry for entry in frames if entry["direction"] == "client-to-proxy"
            and entry["frame"].get("method") == method and "id" in entry["frame"]]


def response_for(frames, request):
    identifier = request["frame"]["id"]
    key = json.dumps(identifier, sort_keys=True)
    matches = []
    for entry in frames[request["index"] + 1:]:
        frame = entry["frame"]
        if "id" not in frame or json.dumps(frame["id"], sort_keys=True) != key:
            continue
        if entry["direction"] == "client-to-proxy" and "method" in frame:
            break  # A completed ID may legitimately be reused.
        if entry["direction"] == "proxy-to-client" and "method" not in frame:
            matches.append(entry)
    require(len(matches) == 1, "Expected exactly one matching MCP response")
    result = matches[0]["frame"]
    require("error" not in result, "MCP returned a JSON-RPC error; inspect target transcript")
    require(isinstance(result.get("result"), dict), "MCP response has no result object")
    require(not result["result"].get("isError", False), "MCP tool returned isError=true")
    return matches[0]


def text_content(response):
    return "\n".join(item.get("text", "")
                     for item in response["frame"]["result"].get("content", [])
                     if item.get("type") == "text")


def log_time_ns(entry):
    return int(datetime.fromisoformat(entry["time"].replace("Z", "+00:00")).timestamp() * 1e9)


def validate_recorder_outcome(outcome):
    require(outcome.get("child_returncode") == 0, "Proxy exited with a nonzero status")
    require(not outcome.get("forced_cleanup") and not outcome.get("io_errors"),
            "Recorder required forced cleanup or reported I/O errors")
    received = outcome.get("received_signal")
    normal_signal = (received in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP)
                     and outcome.get("shutdown_reason") == "signal"
                     and outcome.get("wrapper_exit_code") == 128 + received)
    require((outcome.get("wrapper_exit_code") == 0
             and outcome.get("shutdown_reason") != "eof_timeout") or normal_signal,
            "Recorder did not close normally")


def validate_tool_events(events, server):
    allowed = {f"mcp_{server}_{tool}" for tool in TOOLS}
    observed = set()
    for event in events:
        step = event.get("step_update", {})
        require(not step.get("subagent_info"), "AGY started an unexpected subagent", "blocked")
        if step.get("step_type") != "tool":
            continue
        name = step.get("tool_name", "")
        if not name and step.get("state") != "DONE":
            continue  # Streaming updates can precede the complete invocation.
        if name == "call_mcp_tool":
            params = step.get("tool_info", {}).get("parameters", {})
            if not params and step.get("state") != "DONE":
                continue
            require(params.get("ServerName") == server and params.get("ToolName") in TOOLS,
                    "AGY attempted a tool outside the test server", "blocked")
        else:
            require(name in allowed, "AGY attempted an unexpected tool; inspect its local stream", "blocked")
        observed.add(name)
    return sorted(observed)


class Session:
    def __init__(self, args, cwd, settings, evidence, env, server):
        self.evidence = evidence
        self.events = queue.Queue()
        self.conversation_id = None
        self.results = []
        self.timeout = args.turn_timeout
        self.server = server
        argv = [args.agy, "--no-server", "--settings", str(settings),
                "--log-file", str(evidence / "agy.log"),
                "--print-timeout", f"{args.turn_timeout}s",
                "--input-format", "stream-json", "--output-format", "stream-json"]
        if args.model:
            argv += ["--model", args.model]
        self.stderr = (evidence / "agy.stderr.log").open("wb")
        self.stdout = (evidence / "agy.stdout.jsonl").open("wb")
        self.prompts = (evidence / "prompts.jsonl").open("w")
        self.process = subprocess.Popen(argv, cwd=cwd, env=env, stdin=subprocess.PIPE,
                                        stdout=subprocess.PIPE, stderr=self.stderr,
                                        start_new_session=True)
        self.reader = threading.Thread(target=self.read, daemon=True)
        self.reader.start()

    def read(self):
        try:
            for line in self.process.stdout:
                self.stdout.write(line)
                self.stdout.flush()
                try:
                    self.events.put(json.loads(line))
                except ValueError:
                    self.events.put({"invalid_json": True})
        finally:
            self.events.put({"eof": True})

    def ask(self, prompt):
        request = {"event": "user", "message": {"content": prompt}}
        wire = json.dumps(request) + "\n"
        self.prompts.write(wire)
        self.prompts.flush()
        try:
            self.process.stdin.write(wire.encode())
            self.process.stdin.flush()
        except (OSError, ValueError) as exc:
            raise CheckError("AGY exited before accepting the next prompt", "blocked") from exc
        deadline = time.monotonic() + self.timeout + 10
        while time.monotonic() < deadline:
            try:
                event = self.events.get(timeout=max(0.01, deadline - time.monotonic()))
            except queue.Empty:
                break
            require(not event.get("invalid_json"), "AGY emitted non-JSON stdout", "blocked")
            require(not event.get("eof"), "AGY exited before completing the turn", "blocked")
            validate_tool_events([event], self.server)
            if event.get("event") != "result":
                continue
            result = event.get("result", {})
            self.results.append({key: result.get(key) for key in
                                 ("status", "num_turns", "duration_seconds", "usage")})
            # Do not copy model responses, account information, or raw errors to summary.
            require(result.get("status") == "SUCCESS" and not result.get("error"),
                    "AGY turn did not succeed; inspect agy.stdout.jsonl and agy.stderr.log",
                    "blocked")
            conversation = result.get("conversation_id")
            require(bool(conversation), "AGY result is missing its conversation ID", "blocked")
            if self.conversation_id is None:
                self.conversation_id = conversation
            require(self.conversation_id == conversation, "AGY changed conversations during the test")
            return
        raise CheckError("AGY turn exceeded the configured deadline", "blocked")

    def close(self):
        forced = False
        try:
            self.process.stdin.close()
        except (OSError, ValueError):
            pass
        try:
            self.process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            forced = True
            try:
                os.killpg(self.process.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
            try:
                self.process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                try:
                    os.killpg(self.process.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                self.process.wait(timeout=5)
        self.reader.join(timeout=5)
        if self.reader.is_alive():
            forced = True
        self.stderr.close()
        if not self.reader.is_alive():
            self.stdout.close()
        self.prompts.close()
        return {"exit_code": self.process.returncode, "forced_cleanup": forced}


def wait_for(check, timeout, description, status="failed"):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        result = check()
        if result:
            return result
        time.sleep(0.2)
    raise CheckError(description, status)


def only_tap(root):
    paths = list(root.glob("*/process.json"))
    require(len(paths) <= 1, "AGY restarted the MCP connection; same-connection test cannot pass")
    return paths[0].parent if paths else None


def check_connection(session, tap_root, tap, proxy_pid):
    require(session.process.poll() is None, "AGY session exited during the test")
    require(only_tap(tap_root) == tap, "MCP connection changed during the test")
    require(process_alive(proxy_pid), "The original proxy process is no longer alive")


def check_stopped(tap, boot_id, reason, timeout=15):
    def stopped():
        logs = json_lines(tap / "proxy.stderr.log")
        start = next((e for e in logs if e.get("msg") == "backend started"
                      and e.get("boot_id") == boot_id), None)
        stop = next((e for e in logs if e.get("msg") == "backend stopped"
                     and e.get("boot_id") == boot_id and e.get("reason") == reason), None)
        cleanup = next((e for e in logs if e.get("msg") == "backend cleanup"
                        and e.get("boot_id") == boot_id and e.get("error") is None), None)
        if start and stop and cleanup and not process_alive(start["pid"]):
            return {"boot_id": boot_id, "pid": start["pid"], "reason": reason,
                    "cleanup_confirmed": True, "process_exited": True}
        return None
    return wait_for(stopped, timeout, f"Backend {boot_id} did not cleanly stop with {reason}")


def run_backend(args, gopls, index, output, env):
    evidence = output / f"backend-{index}"
    evidence.mkdir()
    workspace = evidence / "workspace"
    (workspace / ".agents").mkdir(parents=True)
    (workspace / "go.mod").write_text(f"module {MODULE}\n\ngo 1.25.0\n")
    source = workspace / "main.go"
    source.write_text('package main\n\nfunc AgyRoundOneSymbol() string { return "one" }\n'
                      'func main() { _ = AgyRoundOneSymbol() }\n')
    server = "pr19_gopls_" + uuid.uuid4().hex[:8]
    tap_root = evidence / "mcp"
    proxy_args = [args.proxy, "--refresh-mode", "per-call", "--backend-lifecycle", "on-demand",
                  "--backend-idle-timeout", "20s", "--", gopls, "mcp"]
    config = {"mcpServers": {server: {
        "command": sys.executable,
        "args": [str(REPO / "scripts" / "agy-stdio-tap.py"), "--evidence-dir", str(tap_root),
                 "--", *proxy_args],
        "cwd": str(workspace), "env": {"PATH": env["PATH"]}, "timeoutSeconds": args.turn_timeout,
        "enabledTools": list(TOOLS), "tools": {tool: {"eager": True} for tool in TOOLS},
    }}}
    write_json(workspace / ".agents" / "mcp_config.json", config)
    settings = evidence / "session-settings.json"
    write_json(settings, {
        "trustedWorkspaces": [str(workspace)], "showThinking": False,
        "agentMode": "", "toolPermission": "request-review",
        "permissions": {
            "allow": [f"mcp({server}/{tool})" for tool in TOOLS],
            "deny": ["command(*)", "read_file(*)", "write_file(*)", "read_url(*)"],
        },
    })
    row = {"gopls_version": version([gopls, "version"]), "status": "running",
           "server": server, "evidence_directory": str(evidence), "checks": [],
           "mode": "per-call + on-demand (20s), eager tool loading"}
    session = None
    tap = None
    print(f"[{index}] {row['gopls_version']}: starting real AGY session", flush=True)
    try:
        session = Session(args, workspace, settings, evidence, env, server)
        session.ask(
            f"This is a controlled MCP compatibility check. The only server for this test is {server}. "
            "In this turn, do not execute any MCP business tools, shell commands, file tools, or subagents. "
            "Inspect the tools already provided in your context and list the three Go tool names from "
            f"{server}. If they are absent, report that fact. Do not invent results. End this turn now.")
        tap = wait_for(lambda: only_tap(tap_root), 15,
                       "AGY did not start the configured MCP server", "blocked")
        process = json.loads((tap / "process.json").read_text())
        proxy_pid = process["proxy_pid"]
        row["agy_pid"], row["proxy_pid"] = session.process.pid, proxy_pid
        frames = transcript(tap)
        initialize = requests(frames, "initialize")
        require(len(initialize) == 1,
                "Expected one real MCP initialize; inspect the captured protocol", "blocked")
        initialized = response_for(frames, initialize[0])
        client_caps = initialize[0]["frame"]["params"].get("capabilities", {})
        server_result = initialized["frame"]["result"]
        client_extensions = client_caps.get("extensions", {})
        server_extensions = server_result.get("capabilities", {}).get("extensions", {})
        require(isinstance(client_extensions, dict) and isinstance(server_extensions, dict),
                "Observed malformed extensions declaration")
        row["protocol"] = {
            "requested": initialize[0]["frame"]["params"].get("protocolVersion"),
            "negotiated": server_result.get("protocolVersion"),
            "client_extension_names": sorted(client_extensions),
            "server_extension_names": sorted(server_extensions),
            "client_extension_value_types": {k: type(v).__name__ for k, v in client_extensions.items()},
            "server_extension_value_types": {k: type(v).__name__ for k, v in server_extensions.items()},
            "shared_extension_names": sorted(set(client_extensions) & set(server_extensions)),
            "unnegotiated_extensions_present": bool(set(client_extensions) ^ set(server_extensions)),
        }
        catalogues = requests(frames, "tools/list")
        require(bool(catalogues), "No real tools/list request was observed", "blocked")
        catalogue = response_for(frames, catalogues[-1])["frame"]["result"]
        names = {tool["name"] for tool in catalogue.get("tools", [])}
        require(set(TOOLS) <= names, "AGY did not receive all three required Go tools")
        require(not requests(frames, "tools/call"),
                "AGY called a business tool before the idle check", "blocked")
        row["checks"].append({"name": "real_mcp_initialization_and_catalogue", "status": "passed",
                              "tool_names": sorted(names)})
        print(f"[{index}] tools discovered; waiting for actual idle_timeout cleanup", flush=True)
        idle = wait_for(lambda: next((e for e in json_lines(tap / "proxy.stderr.log")
                                     if e.get("msg") == "backend stopped"
                                     and e.get("reason") == "idle_timeout"), None),
                        45, "No idle_timeout observed; check background activity or suspension blockers",
                        "blocked")
        idle_check = check_stopped(tap, idle["boot_id"], "idle_timeout")
        check_connection(session, tap_root, tap, proxy_pid)
        row["checks"].append({"name": "idle_recovery_boundary", "status": "passed", **idle_check})
        boots = set()
        expected_calls = 0
        for round_number in (1, 2):
            symbol = "AgyRoundOneSymbol" if round_number == 1 else "AgyRoundTwoSymbol"
            if round_number == 2:
                source.write_text('package main\n\nfunc AgyRoundTwoSymbol() string { return "two" }\n'
                                  'func main() { _ = AgyRoundTwoSymbol(); _ = AgyExpectedMissing }\n')
            arguments = ({}, {"query": symbol}, {"files": [str(source)]})
            for tool, params in zip(TOOLS, arguments):
                expected_calls += 1
                print(f"[{index}] round {round_number}: {tool}", flush=True)
                session.ask(
                    f"Call exactly once mcp_{server}_{tool} from MCP server {server} with arguments "
                    f"{json.dumps(params)}. Use the actual MCP tool, then briefly report its result. "
                    "Do not call other tools, read files, run commands, edit files, start subagents, "
                    "or retry this call. A source diagnostic is expected in round two; do not fix it.")
                check_connection(session, tap_root, tap, proxy_pid)
                frames = transcript(tap)
                calls = requests(frames, "tools/call")
                require(len(calls) == expected_calls,
                        f"Expected {expected_calls} actual tools/call requests; saw {len(calls)}",
                        "blocked")
                call = calls[-1]
                require(call["frame"].get("params", {}).get("name") == tool,
                        "AGY invoked the wrong tool", "blocked")
                require(call["frame"]["params"].get("arguments", {}) == params,
                        "AGY changed the requested tool arguments", "blocked")
                response = response_for(frames, call)
                content = text_content(response)
                if tool == "go_workspace":
                    require(MODULE in content and str(workspace) in content,
                            "go_workspace returned the wrong module or directory")
                elif tool == "go_search":
                    require(symbol in content and str(source) in content,
                            "go_search did not find the current on-disk symbol")
                elif round_number == 1:
                    require("No diagnostics" in content, "Clean fixture unexpectedly has diagnostics")
                else:
                    require("AgyExpectedMissing" in content and "undefined" in content,
                            "go_diagnostics did not observe the new on-disk error")
                ready = [e for e in json_lines(tap / "proxy.stderr.log")
                         if e.get("msg") == "backend ready"
                         and call["time_ns"] <= log_time_ns(e) <= response["time_ns"]]
                require(len(ready) == 1, "Tool call did not publish exactly one fresh backend")
                boot = ready[0]
                require(boot["boot_id"] not in boots and boot["boot_id"] != idle["boot_id"],
                        "Tool call reused a previous backend")
                boots.add(boot["boot_id"])
                cleanup = check_stopped(tap, boot["boot_id"], "call_complete")
                row["checks"].append({"name": f"round_{round_number}_{tool}", "status": "passed",
                                      "generation": boot["generation"], **cleanup})
        check_connection(session, tap_root, tap, proxy_pid)
        row["same_conversation"] = True
        row["same_proxy_connection"] = True
        row["actual_tool_calls"] = expected_calls
        row["status"] = "passed"
    except CheckError as exc:
        row["status"], row["reason"] = exc.status, str(exc)
    except Exception as exc:
        row["status"], row["reason"] = "blocked", f"Harness error: {type(exc).__name__}: {exc}"
    finally:
        if session:
            row["turns"] = session.results
            try:
                row["session_cleanup"] = session.close()
            except Exception as exc:
                row["session_cleanup"] = {"exit_code": session.process.poll(),
                                          "forced_cleanup": True, "error_type": type(exc).__name__}
            if row["status"] == "passed" and (row["session_cleanup"]["exit_code"] != 0
                                                or row["session_cleanup"]["forced_cleanup"]):
                row["status"], row["reason"] = "failed", "AGY did not close cleanly"
            try:
                row["observed_cli_tool_names"] = validate_tool_events(
                    json_lines(evidence / "agy.stdout.jsonl"), server)
            except CheckError as exc:
                if row["status"] == "passed":
                    row["status"], row["reason"] = exc.status, str(exc)
        if tap:
            try:
                def read_outcome():
                    try:
                        return json.loads((tap / "outcome.json").read_text())
                    except (OSError, ValueError):
                        return None
                outcome = wait_for(read_outcome, 15, "MCP recorder did not close")
                row["recorder_cleanup"] = {key: outcome.get(key) for key in
                                            ("child_returncode", "wrapper_exit_code", "received_signal",
                                             "shutdown_reason", "forced_cleanup", "io_errors")}
                if row["status"] == "passed":
                    validate_recorder_outcome(outcome)
                    require(only_tap(tap_root) == tap, "AGY reconnected during shutdown")
                    final_frames = transcript(tap)
                    require(len(requests(final_frames, "initialize")) == 1,
                            "MCP was initialized again during shutdown")
                    require(len(requests(final_frames, "tools/call")) == 6,
                            "Unexpected extra business calls appeared during shutdown")
                    require(not process_alive(proxy_pid), "Original proxy process survived shutdown")
            except (CheckError, OSError, ValueError) as exc:
                if row["status"] == "passed":
                    row["status"], row["reason"] = "failed", str(exc)
        write_json(evidence / "summary.json", row)
    print(f"[{index}] {row['status']}: {row.get('reason', 'all required observations verified')}", flush=True)
    return row


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--agy", default="agy", help="Signed-in official AGY CLI executable")
    parser.add_argument("--go", default="go", help="Go executable used to build and run gopls")
    parser.add_argument("--gopls", action="append", help="gopls executable; repeat for a version matrix")
    parser.add_argument("--proxy", help="Proxy executable; omitted: build this checkout into evidence/bin")
    parser.add_argument("--model", help="Optional AGY model slug; otherwise keep the user's default")
    parser.add_argument("--output", type=Path, help="New evidence directory; default: private temporary directory")
    parser.add_argument("--turn-timeout", type=int, default=180, help="Seconds per model turn (default: 180)")
    args = parser.parse_args()
    if args.turn_timeout <= 0:
        parser.error("--turn-timeout must be positive")
    os.umask(0o077)
    if args.output:
        output = args.output.expanduser().resolve()
        try:
            output.mkdir(parents=True, exist_ok=False)
        except FileExistsError:
            parser.error("--output must be a new directory; existing evidence is never overwritten")
    else:
        output = Path(tempfile.mkdtemp(prefix="gopls-agy-compatibility-")).resolve()
    summary = {"schema_version": 1, "status": "blocked", "backends": [],
               "started_at": datetime.now(timezone.utc).isoformat(),
               "platform": platform.platform(), "python_version": platform.python_version(),
               "evidence_directory": str(output),
               "scope": "Real AGY CLI; per-call + on-demand; six calls in one session per backend"}
    print(f"Evidence: {output}", flush=True)
    try:
        require(os.name == "posix", "This harness currently supports macOS and Linux", "blocked")
        args.agy, args.go = executable(args.agy), executable(args.go)
        backends = [executable(value) for value in (args.gopls or ["gopls"])]
        summary["agy_version"] = version([args.agy, "--version"])
        summary["go_version"] = version([args.go, "version"])
        auth = capture([args.agy, "login", "--status"])
        summary["authentication_status_exit_code"] = auth.returncode
        require(auth.returncode == 0,
                "AGY is not signed in. Run 'agy login' locally, then rerun this check.", "blocked")
        env = os.environ.copy()
        env["PATH"] = str(Path(args.go).parent) + os.pathsep + env.get("PATH", "")
        revision = capture(["git", "rev-parse", "HEAD"], cwd=REPO)
        summary["checkout_commit"] = revision.stdout.strip() if revision.returncode == 0 else "unknown"
        dirty = capture(["git", "status", "--porcelain"], cwd=REPO)
        summary["checkout_dirty"] = bool(dirty.stdout.strip()) if dirty.returncode == 0 else None
        if args.proxy:
            args.proxy = executable(args.proxy)
            summary["proxy_source"] = "provided executable; source identity is not assumed"
        else:
            (output / "bin").mkdir()
            args.proxy = str(output / "bin" / "gopls-mcp-proxy")
            build = capture([args.go, "build", "-o", args.proxy, "./cmd/gopls-mcp-proxy"],
                            cwd=REPO, env=env, timeout=300)
            (output / "build.log").write_text(build.stdout + build.stderr)
            require(build.returncode == 0, "Proxy build failed; inspect build.log", "blocked")
            summary["proxy_source"] = "built from this checkout"
        summary["proxy_sha256"] = hashlib.sha256(Path(args.proxy).read_bytes()).hexdigest()
        summary["proxy_version"] = version([args.proxy, "--version"])
        for index, gopls in enumerate(backends, 1):
            summary["backends"].append(run_backend(args, gopls, index, output, env))
            write_json(output / "summary.json", summary)
        states = {row["status"] for row in summary["backends"]}
        summary["status"] = "failed" if "failed" in states else "blocked" if "blocked" in states else "passed"
    except (CheckError, KeyboardInterrupt) as exc:
        summary["status"] = exc.status if isinstance(exc, CheckError) else "blocked"
        summary["reason"] = str(exc) or "Interrupted by user"
    except Exception as exc:
        summary["status"] = "blocked"
        summary["reason"] = f"Harness error: {type(exc).__name__}: {exc}"
    finally:
        summary["finished_at"] = datetime.now(timezone.utc).isoformat()
        write_json(output / "summary.json", summary)
    print(f"Result: {summary['status']}; share {output / 'summary.json'}", flush=True)
    if summary.get("reason"):
        print(summary["reason"], flush=True)
    return {"passed": 0, "failed": 1, "blocked": 2}[summary["status"]]


if __name__ == "__main__":
    sys.exit(main())
