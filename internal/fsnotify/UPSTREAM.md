# fsnotify source and local kqueue patch

This directory contains the fsnotify library and its upstream tests from **v1.10.1**, commit [`76b01a6e8f502187fecedea8b025e79e5a86085c`](https://github.com/fsnotify/fsnotify/tree/76b01a6e8f502187fecedea8b025e79e5a86085c). The original BSD 3-Clause license is preserved in `LICENSE`. `UPSTREAM.json` records the Git blob SHA-1 and size of every imported upstream file before import relocation and the functional patch.

## Packaging

The source is an internal package of gopls-mcp-proxy, not a separate Go module. Internal imports are relocated from `github.com/fsnotify/fsnotify/internal` to `github.com/fredgnr/gopls-mcp-proxy/internal/fsnotify/internal`. This preserves `go install github.com/fredgnr/gopls-mcp-proxy/cmd/gopls-mcp-proxy@main` and does not require a filesystem `replace` directive.

The upstream `go.mod` and `go.sum` are omitted; their exact blob IDs are recorded in `UPSTREAM.json`. Upstream requires Go 1.23 and x/sys v0.13.0; this package uses the enclosing project's existing Go and x/sys requirements. No new test dependency was added: upstream's `internal/ztest` is included. All library platform backends, upstream Go tests, and test fixtures are retained. Upstream repository/CI configuration, the example CLI, and the standalone C demonstration are omitted; the manifest enumerates those paths.

## Functional patch

Only `backend_kqueue.go` has functional production changes. The patch addresses [fsnotify issue #788](https://github.com/fsnotify/fsnotify/issues/788), informed by [PR #789](https://github.com/fsnotify/fsnotify/pull/789) at head `7d79a83e4b6a72c45bfdabc56218d4a0a6dcbe34`. That PR was still unmerged and the newest official release remained v1.10.1 when this copy was prepared on 2026-12-16. This is a local adaptation, not a claim that upstream has released or approved it.

- An operation mutex serializes public Add/Remove, the reader's internal registrations/removals, and final descriptor release. Sending on Events or Errors always happens outside that mutex.
- Close marks the watcher closed and closes the wake-pipe write end in one `sync.Once` operation. Every caller waits for that signalling operation to finish, including when the reader observes the closed state and exits before the first caller reaches the pipe close. The reader drains descriptors by FD, clears all watch maps, closes its queue and wake-pipe read end, then acknowledges completion. Every Close caller also waits for that acknowledgment.
- The v1.10.1 recursive removal stays in the internal helper while the operation mutex is held; it does not recursively call public Remove. Entries are retired from the watch maps before their descriptors are closed.
- A failed EV_ADD closes only a descriptor opened by that call. An existing descriptor remains owned by its watch until removal or final release.
- The reader updates its seen-path bookkeeping inside the same operation lock as the corresponding watch change.

Compared with PR #789, the adaptation retains the v1.10.1 helper structure, makes repeated Close wait for both the initial signal and reader cleanup, and keeps the seen-path updates in the operation critical section. It does not import unrelated main-branch changes or alter the other platform backends.

## Tests

The imported `TestWatchMultipleWrite` in `fsnotify_test.go` waits until the
collector has actually observed each write. The upstream test used a fixed
50 ms delay between writes, which allowed inotify to coalesce unread events
when a busy runner had not scheduled the reader. The exact assertion of two
write events is retained, and each observation has a five-second deadline.
This is the only locally modified upstream test file; its original blob hash
remains in `UPSTREAM.json` alongside the declared local delta.

The added lifecycle tests are:

- `TestKqueueCloseWaitsForOperations`: pauses a watch operation and verifies that both initial and concurrent Close wait; after release, reader exit, channel closure and descriptor closure are checked.
- `TestKqueueCloseWaitsForSignalCompletion`: models a completed reader and a first Close paused before closing the wake-pipe write end; another Close must wait until that signal operation finishes and the write end is closed.
- `TestKqueueRemoveDirectoryDoesNotDeadlock`: directory removal must clean up internal children without recursively acquiring the operation mutex.
- `TestKqueueFailedRegistrationRetainsExistingDescriptor`: a real failing kevent registration must leave an already-owned descriptor open for final cleanup.
- `TestKqueueCloseDuringFileChurn` (macOS): 50 watcher lifetimes overlap observed file creation, rename and deletion; unexpected watcher errors, channel shutdown failures and remaining descriptors fail the test. Registration and shutdown waits are bounded.

The enclosing project also tests Tracker shutdown and real gopls project routing. Run the full imported suite with `go test -race ./internal/fsnotify/... -count=1`. On macOS, run the focused lifecycle gate with `go test -race ./internal/fsnotify -run '^TestKqueue' -count=1 -v`.

The operation-wait and registration-failure tests exercise deterministic lifecycle boundaries. File-churn tests add stress coverage; they do not claim to force the unsafe historical scheduling on every run.

## Returning to upstream

When an official fsnotify release contains an equivalent complete fix, compare its ownership and shutdown behavior with this patch, run the same macOS gates, restore the upstream package imports, and remove this internal copy. Keep the project-level lifecycle regressions so the original leak and concurrent-close fault remain covered.
