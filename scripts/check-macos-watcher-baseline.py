#!/usr/bin/env python3
"""Require the original watcher failures as macOS negative controls.

The production watcher is an internal, patched copy. A temporary Go source
overlay redirects workspace imports to published v1.9.0, then a separate
overlay restores the original v1.10.1 Close implementation. Neither repository
sources nor the production module files are changed.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import subprocess
import tempfile


LOCAL = "github.com/fredgnr/gopls-mcp-proxy/internal/fsnotify"
UPSTREAM = "github.com/fsnotify/fsnotify"
VERSION = "v1.9.0"
TEST = "TestWatcherCloseReleasesFileDescriptors"


def expect_assertion(root, output, flags, package, test, assertion):
    with output.open("w") as log:
        result = subprocess.run(
            ["go", "test", *flags, "-json", package, "-run", f"^{test}$", "-count=1"],
            cwd=root, stdout=log, stderr=subprocess.STDOUT, timeout=120,
        )
    events = [json.loads(line) for line in output.read_text().splitlines()]
    selected = [event for event in events if event.get("Test") == test]
    actions = {event["Action"] for event in selected}
    text = "".join(event.get("Output", "") for event in selected)
    print(text, end="")
    confirmed = (result.returncode == 1 and {"run", "fail"} <= actions and "skip" not in actions
                 and assertion in text)
    if not confirmed:
        raise SystemExit(f"negative control {test} did not fail its expected assertion")
    return {"test": test, "exit_code": result.returncode, "confirmed": confirmed}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", default="test-results/watcher-fd-baseline.json")
    opts = parser.parse_args()
    if platform.system() != "Darwin":
        raise SystemExit("the old-dependency FD regression requires macOS")
    root = Path(__file__).resolve().parent.parent
    output = Path(opts.output).resolve()
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="watcher-baseline-", dir=os.environ.get("RUNNER_TEMP")) as tmp:
        tmp = Path(tmp)
        modfile = tmp / "baseline.mod"
        modfile.write_bytes((root / "go.mod").read_bytes())
        (tmp / "baseline.sum").write_bytes((root / "go.sum").read_bytes())

        def command(*args):
            return subprocess.check_output(args, cwd=root, text=True, timeout=120).strip()

        command("go", "mod", "edit", "-modfile", str(modfile), "-require", f"{UPSTREAM}@{VERSION}")
        command("go", "mod", "download", "-modfile", str(modfile), UPSTREAM)
        module = json.loads(command("go", "list", "-modfile", str(modfile), "-m", "-json", UPSTREAM))
        if module.get("Version") != VERSION or module.get("Replace"):
            raise SystemExit("negative control did not select the published fsnotify v1.9.0")

        replacements = {}
        for source in sorted((root / "internal/workspace").glob("*.go")):
            text = source.read_text()
            if f'"{LOCAL}"' not in text:
                continue
            replacement = tmp / source.name
            replacement.write_text(text.replace(f'"{LOCAL}"', f'"{UPSTREAM}"'))
            replacements[str(source)] = str(replacement)
        if str(root / "internal/workspace/tracker.go") not in replacements:
            raise SystemExit("workspace Tracker import was not redirected to the old dependency")
        overlay = tmp / "overlay.json"
        overlay.write_text(json.dumps({"Replace": replacements}))
        flags = ["-modfile", str(modfile), "-overlay", str(overlay)]
        imports = json.loads(command("go", "list", *flags, "-json", "./internal/workspace")).get("Imports", [])
        if UPSTREAM not in imports or LOCAL in imports:
            raise SystemExit("negative-control source still imports the patched watcher")

        result = expect_assertion(root, output, flags, "./internal/workspace", TEST,
                                  "watcher leaked file descriptors after close")
        output.with_suffix(".source.json").write_text(json.dumps({
            "module": UPSTREAM, "version": module["Version"],
            "overlaid_sources": [str(Path(path).relative_to(root)) for path in replacements],
            **result,
        }, indent=2) + "\n")
        print("Confirmed: published fsnotify v1.9.0 leaks descriptors in the Tracker.Watch regression.")

        # Restore precisely the reviewed v1.10.1 Close implementation while
        # retaining the deterministic operation barrier and tests. This is a
        # Close-implementation control, not an unmodified-v1.10.1 stress run.
        original = json.loads(command("go", "mod", "download", "-modfile", str(modfile),
                                      "-json", f"{UPSTREAM}@v1.10.1"))
        if original.get("Version") != "v1.10.1":
            raise SystemExit("cannot load the reviewed v1.10.1 Close implementation")
        upstream_bytes = (Path(original["Dir"]) / "backend_kqueue.go").read_bytes()
        blob = hashlib.sha1(b"blob " + str(len(upstream_bytes)).encode() + b"\0" + upstream_bytes).hexdigest()
        if blob != "d2c8cfb6c6a95ef9150fb1fe5bffdf2a11962c81":
            raise SystemExit("v1.10.1 kqueue source does not match the reviewed upstream blob")
        upstream_source = upstream_bytes.decode()
        declaration = re.compile(r"^func \(w \*kqueue\) Close\(\) error \{\n.*?^\}", re.M | re.S)
        original_close = declaration.findall(upstream_source)
        source = root / "internal/fsnotify/backend_kqueue.go"
        patched_source = source.read_text()
        if len(original_close) != 1 or len(declaration.findall(patched_source)) != 1:
            raise SystemExit("cannot identify exactly one kqueue Close implementation")
        replacement = tmp / "backend_kqueue.go"
        replacement.write_text(declaration.sub(lambda _: original_close[0], patched_source))
        overlay = tmp / "close-overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(source): str(replacement)}}))
        result_path = output.with_name("watcher-close-baseline.json")
        result = expect_assertion(root, result_path, ["-modfile", str(modfile), "-overlay", str(overlay)],
                                  "./internal/fsnotify", "TestKqueueCloseWaitsForOperations",
                                  "Close returned before the in-flight operation was released")
        result_path.with_suffix(".source.json").write_text(json.dumps({
            "control": "original Close implementation with patched test infrastructure",
            "module": UPSTREAM, "version": original["Version"], "sum": original["Sum"],
            "upstream_blob": blob,
            **result,
        }, indent=2) + "\n")
        print("Confirmed: the original v1.10.1 Close fails the operation-completion boundary.")


if __name__ == "__main__":
    main()
