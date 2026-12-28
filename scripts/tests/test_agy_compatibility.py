"""Validate the local AGY harness without a model, account, or network access."""

import base64
from contextlib import redirect_stdout
import importlib.util
import io
import json
import os
from pathlib import Path
import signal
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


ROOT = Path(__file__).resolve().parents[2]


def load_script(name, filename):
    spec = importlib.util.spec_from_file_location(name, ROOT / "scripts" / filename)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


DRIVER = load_script("check_agy_compatibility", "check-agy-compatibility.py")
TAP = load_script("agy_stdio_tap", "agy-stdio-tap.py")


def entries(*messages):
    return [{"frame": frame, "direction": direction, "index": index,
             "time_ns": index * 1_000_000_000}
            for index, (direction, frame) in enumerate(messages)]


CLIENT = "client-to-proxy"
SERVER = "proxy-to-client"


class ResponseMatchingTests(unittest.TestCase):
    def test_reused_ids_do_not_consume_a_later_response_or_reverse_request(self):
        frames = entries(
            (CLIENT, {"id": 7, "method": "tools/call"}),
            (SERVER, {"id": 7, "method": "roots/list"}),
            (CLIENT, {"id": 7, "result": {"roots": []}}),
            (SERVER, {"id": 7, "result": {"content": [{"type": "text", "text": "first"}]}}),
            (CLIENT, {"id": 7, "method": "tools/call"}),
            (SERVER, {"id": 7, "result": {"content": [{"type": "text", "text": "second"}]}}),
        )
        self.assertEqual(DRIVER.text_content(DRIVER.response_for(frames, frames[0])), "first")
        self.assertEqual(DRIVER.text_content(DRIVER.response_for(frames, frames[4])), "second")

    def test_numeric_and_string_ids_are_distinct(self):
        frames = entries(
            (CLIENT, {"id": 1, "method": "tools/call"}),
            (CLIENT, {"id": "1", "method": "tools/call"}),
            (SERVER, {"id": "1", "result": {}}),
            (SERVER, {"id": 1, "result": {}}),
        )
        self.assertIs(DRIVER.response_for(frames, frames[0]), frames[3])
        self.assertIs(DRIVER.response_for(frames, frames[1]), frames[2])

    def test_missing_duplicate_protocol_error_and_tool_error_cannot_pass(self):
        request = {"id": 1, "method": "tools/call"}
        good = {"id": 1, "result": {}}
        for responses in ([], [good, good], [{"id": 1, "error": {"code": -32601}}],
                          [{"id": 1, "result": {"isError": True}}],
                          [{"id": 1, "result": "The model says it succeeded"}]):
            with self.subTest(responses=responses):
                frames = entries((CLIENT, request), *((SERVER, response) for response in responses))
                with self.assertRaises(DRIVER.CheckError):
                    DRIVER.response_for(frames, frames[0])


class TranscriptTests(unittest.TestCase):
    def test_fragmented_utf8_batches_and_final_bytes_are_preserved(self):
        messages = [
            {"jsonrpc": "2.0", "id": "x", "method": "initialize",
             "params": {"unknown": "中文"}},
            [{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
             {"jsonrpc": "2.0", "method": "notifications/initialized"}],
            {"jsonrpc": "2.0", "id": 3, "method": "ping"},
        ]
        lines = [json.dumps(message, ensure_ascii=False).encode() for message in messages]
        raw = b"\n".join(lines)
        for limit in (TAP.MAX_FRAME_RECORD, 5):
            with self.subTest(frame_limit=limit), tempfile.TemporaryDirectory() as directory:
                evidence = TAP.Evidence(Path(directory))
                try:
                    with patch.object(TAP, "MAX_FRAME_RECORD", limit):
                        recorder = TAP.WireRecord(evidence, CLIENT)
                        for offset in range(0, len(raw), 7):
                            recorder.feed(raw[offset:offset + 7])
                        recorder.close()
                    self.assertEqual((evidence.path / f"{CLIENT}.bin").read_bytes(), raw)
                    records = DRIVER.json_lines(evidence.path / "frames.jsonl")
                    self.assertEqual(len(records), 3)
                    for record in records:
                        observed = raw[record["offset"]:record["offset"] + record["length"]]
                        if "raw_base64" in record:
                            self.assertEqual(base64.b64decode(record["raw_base64"]), observed)
                        else:
                            self.assertGreater(len(observed), limit)
                    self.assertFalse(records[-1]["newline_terminated"])
                    frames = DRIVER.transcript(evidence.path)
                    self.assertEqual([entry["frame"] for entry in frames],
                                     [messages[0], *messages[1], messages[2]])
                    self.assertEqual([entry["index"] for entry in frames], list(range(4)))
                finally:
                    os.close(evidence.events_fd)
                    os.close(evidence.frames_fd)

    def test_restarted_connection_is_not_a_continuous_session(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for name in ("first", "second"):
                (root / name).mkdir()
                (root / name / "process.json").write_text("{}")
            with self.assertRaises(DRIVER.CheckError):
                DRIVER.only_tap(root)


class ToolEventTests(unittest.TestCase):
    def test_only_test_server_tools_are_accepted(self):
        direct = {"step_update": {"step_type": "tool", "state": "DONE",
                                  "tool_name": "mcp_test_server_go_search"}}
        lazy = {"step_update": {"step_type": "tool", "state": "DONE",
                                "tool_name": "call_mcp_tool", "tool_info": {"parameters": {
                                    "ServerName": "test_server", "ToolName": "go_search"}}}}
        self.assertEqual(DRIVER.validate_tool_events([direct, lazy], "test_server"),
                         ["call_mcp_tool", "mcp_test_server_go_search"])
        for step in (
            {"step_type": "tool", "tool_name": "run_command"},
            {"step_type": "tool", "tool_name": "mcp_other_server_go_search"},
            {"subagent_info": {"subagents": [{"type_name": "worker"}]}},
            {"step_type": "tool", "state": "DONE", "tool_name": "call_mcp_tool",
             "tool_info": {"parameters": {"ServerName": "other_server", "ToolName": "go_search"}}},
        ):
            with self.subTest(step=step), self.assertRaises(DRIVER.CheckError):
                DRIVER.validate_tool_events([{"step_update": step}], "test_server")


class CleanupTests(unittest.TestCase):
    def clean(self, **changes):
        return {"child_returncode": 0, "wrapper_exit_code": 0,
                "forced_cleanup": False, "io_errors": [], "received_signal": None,
                "shutdown_reason": "stdin_eof", **changes}

    def test_clean_exit_and_explicit_graceful_cli_signal_are_accepted(self):
        DRIVER.validate_recorder_outcome(self.clean())
        for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
            with self.subTest(signum=signum):
                DRIVER.validate_recorder_outcome(self.clean(
                    received_signal=int(signum), shutdown_reason="signal",
                    wrapper_exit_code=128 + int(signum)))

    def test_failed_child_forcing_io_error_and_timeout_cannot_pass(self):
        for changes in (
            {"child_returncode": 1}, {"wrapper_exit_code": 1},
            {"forced_cleanup": True}, {"io_errors": [["stdout", "broken pipe"]]},
            {"shutdown_reason": "eof_timeout"},
            {"wrapper_exit_code": 128 + int(signal.SIGTERM)},
            {"received_signal": int(signal.SIGTERM), "wrapper_exit_code": 143},
            {"received_signal": int(signal.SIGKILL), "shutdown_reason": "signal",
             "wrapper_exit_code": 137},
        ):
            with self.subTest(changes=changes), self.assertRaises(DRIVER.CheckError):
                DRIVER.validate_recorder_outcome(self.clean(**changes))
        with self.assertRaises(DRIVER.CheckError):
            DRIVER.validate_recorder_outcome({})

    def test_process_exit_during_signal_attempt_does_not_escape_cleanup(self):
        session = DRIVER.Session.__new__(DRIVER.Session)
        session.process = Mock(pid=42, returncode=0, stdin=io.BytesIO())
        session.process.wait.side_effect = [subprocess.TimeoutExpired("agy", 15), 0]
        session.reader = Mock()
        session.reader.is_alive.return_value = False
        session.stderr, session.stdout, session.prompts = io.BytesIO(), io.BytesIO(), io.StringIO()
        with patch.object(DRIVER.os, "killpg", side_effect=ProcessLookupError):
            outcome = session.close()
        self.assertEqual(outcome["exit_code"], 0)
        self.assertTrue(outcome["forced_cleanup"])


class RealCallRequirementTests(unittest.TestCase):
    def test_successful_model_turn_without_tools_call_cannot_pass(self):
        frames = entries(
            (CLIENT, {"id": 1, "method": "initialize", "params": {
                "protocolVersion": "2025-06-18", "capabilities": {}}}),
            (SERVER, {"id": 1, "result": {"protocolVersion": "2025-06-18", "capabilities": {}}}),
            (CLIENT, {"id": 2, "method": "tools/list"}),
            (SERVER, {"id": 2, "result": {"tools": [{"name": name} for name in DRIVER.TOOLS]}}),
        )
        class SuccessfulModel:
            def __init__(self, *_args):
                self.process = Mock(pid=10)
                self.results = []

            def ask(self, _prompt):
                self.results.append({"status": "SUCCESS"})

            def close(self):
                return {"exit_code": 0, "forced_cleanup": False}

        with tempfile.TemporaryDirectory() as directory:
            output = Path(directory)
            tap = output / "captured"
            tap.mkdir()
            (tap / "process.json").write_text(json.dumps({"proxy_pid": 20}))
            (tap / "proxy.stderr.log").write_text(json.dumps({
                "msg": "backend stopped", "boot_id": 1, "reason": "idle_timeout"}) + "\n")
            (tap / "outcome.json").write_text(json.dumps(CleanupTests().clean()))
            args = SimpleNamespace(proxy="unused-proxy", turn_timeout=1)
            with patch.object(DRIVER, "Session", SuccessfulModel), \
                    patch.object(DRIVER, "version", return_value="gopls v0.23.0"), \
                    patch.object(DRIVER, "only_tap", return_value=tap), \
                    patch.object(DRIVER, "transcript", return_value=frames), \
                    patch.object(DRIVER, "check_stopped", return_value={"boot_id": 1}), \
                    patch.object(DRIVER, "check_connection"), redirect_stdout(io.StringIO()):
                result = DRIVER.run_backend(args, "unused-gopls", 1, output, {"PATH": ""})
            self.assertEqual(result["status"], "blocked")
            self.assertIn("actual tools/call", result["reason"])
            self.assertEqual(len(result["turns"]), 2)


if __name__ == "__main__":
    unittest.main()
