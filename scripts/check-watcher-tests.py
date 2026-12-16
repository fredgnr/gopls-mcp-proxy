#!/usr/bin/env python3
"""Require successful native macOS watcher lifecycle regressions in Go JSON."""
import json
from pathlib import Path
import sys


ROOT = "github.com/fredgnr/gopls-mcp-proxy/internal/"
REQUIRED = {
    ROOT + "fsnotify": {
        "TestKqueueCloseWaitsForOperations",
        "TestKqueueCloseWaitsForSignalCompletion",
        "TestKqueueRemoveDirectoryDoesNotDeadlock",
        "TestKqueueFailedRegistrationRetainsExistingDescriptor",
        "TestKqueueCloseDuringFileChurn",
    },
    ROOT + "workspace": {
        "TestWatcherCloseReleasesFileDescriptors",
        "TestWatcherCloseDuringFileChurnPreservesDescriptors",
    },
}


def main():
    if len(sys.argv) != 2:
        raise SystemExit("usage: check-watcher-tests.py GO_TEST_JSON")
    actions = {}
    rejected = set()
    for line in Path(sys.argv[1]).read_text().splitlines():
        event = json.loads(line)
        package, name = event.get("Package", ""), event.get("Test", "")
        parent = name.split("/")[0]
        if parent not in REQUIRED.get(package, set()):
            continue
        action = event.get("Action")
        if name == parent:
            actions.setdefault((package, name), set()).add(action)
        if action in {"fail", "skip"}:
            rejected.add(f"{package}.{name}")
    missing = sorted(f"{package}.{name}" for package, names in REQUIRED.items() for name in names
                     if not {"run", "pass"} <= actions.get((package, name), set()))
    report = {"status": "fail" if missing or rejected else "pass",
              "required_tests": sum(map(len, REQUIRED.values())),
              "missing": missing, "failed_or_skipped": sorted(rejected)}
    print(json.dumps(report, indent=2))
    return 1 if missing or rejected else 0


if __name__ == "__main__":
    sys.exit(main())
