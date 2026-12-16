package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fredgnr/gopls-mcp-proxy/internal/backend"
	"github.com/fredgnr/gopls-mcp-proxy/internal/protocol"
	"github.com/fredgnr/gopls-mcp-proxy/internal/wire"
)

func projectTestRequest(t *testing.T, id int, dir string) []byte {
	t.Helper()
	arguments := map[string]string{"query": "shared symbol"}
	if dir != "" {
		arguments[projectDirArgument] = dir
	}
	encoded, err := json.Marshal(arguments)
	if err != nil {
		t.Fatal(err)
	}
	return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"native","arguments":%s}}`, id, encoded))
}

func TestProjectWatcherIgnoresRetiredScope(t *testing.T) {
	r, current := testRelay(t, "2025-11-25")
	r.watchSequence = 4
	current.epoch.Store(1)
	r.watched(watchEvent{sequence: 3, reason: "old_project_changed"})
	if r.poll || !r.lastEvent.IsZero() || r.phase != "ready" || !r.dirtyAt.IsZero() {
		t.Fatal("retired watcher invalidated the new project's backend")
	}
	r.watched(watchEvent{sequence: 4, reason: "current_project_changed"})
	if !r.poll || r.lastEvent.IsZero() || r.phase != "draining" || r.dirtyAt.IsZero() {
		t.Fatal("current project event did not trigger the freshness boundary")
	}
}

type projectWatchTracker struct {
	routerTracker
	watch func(context.Context, func(string))
}

func (t *projectWatchTracker) Watch(ctx context.Context, mark func(string)) {
	t.watch(ctx, mark)
}

func projectWatchSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func projectWatchNotStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
		t.Fatal("replacement watcher started before its predecessor released resources")
	default:
	}
}

func TestProjectWatcherHandoffKeepsLatestCancelledSelection(t *testing.T) {
	r, _ := testRelay(t, "2025-11-25")
	r.recovery, _ = recoverySession(t, "2025-11-25", `{"tools":{}}`)
	r.proc, r.phase = nil, "idle"
	oldStarted, oldCancelled := make(chan struct{}), make(chan struct{})
	release, unblock := context.WithCancel(context.Background())
	r.tracker = &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
		close(oldStarted)
		<-ctx.Done()
		close(oldCancelled)
		<-release.Done()
	}}
	r.startWatcher()
	oldDone := r.watchDone
	t.Cleanup(func() {
		unblock()
		r.cancelWatcher()
		projectWatchSignal(t, r.watchDone, "last watcher cleanup")
	})
	projectWatchSignal(t, oldStarted, "original watcher startup")
	bStarted, cStarted := make(chan struct{}), make(chan struct{})
	b := &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
		close(bStarted)
		<-ctx.Done()
	}}
	c := &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
		close(cStarted)
		<-ctx.Done()
	}}
	bInput, cInput := t.TempDir(), t.TempDir()
	// project_dir is canonicalized before Open; macOS temporary directories
	// commonly reach the same directory through /var and /private/var.
	bDir, err := filepath.EvalSymlinks(bInput)
	if err != nil {
		t.Fatal(err)
	}
	cDir, err := filepath.EvalSymlinks(cInput)
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(dir string) (Tracker, *backend.Factory, error) {
		switch dir {
		case bDir:
			return b, &backend.Factory{}, nil
		case cDir:
			return c, &backend.Factory{}, nil
		default:
			t.Fatalf("unexpected project %s", dir)
			return nil, nil, nil
		}
	}}
	r.fromFront(projectTestRequest(t, 1, bInput))
	r.advance()
	if r.tracker != b || r.watchStopAt.IsZero() || r.scanning || r.startFinished != nil {
		t.Fatal("the first project-selection tick crossed watcher retirement")
	}
	projectWatchSignal(t, oldCancelled, "original watcher cancellation")
	deadlineStart := r.watchStopAt
	r.advance()
	if r.scanning || r.startFinished != nil {
		t.Fatal("replacement project started work before watcher cleanup")
	}
	projectWatchNotStarted(t, bStarted)

	// The event loop can accept cancellation and replace the pending target
	// while the first Watch call is still performing its deferred cleanup.
	r.fromFront([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
	r.fromFront(projectTestRequest(t, 2, cInput))
	r.advance()
	if r.tracker != c || r.projectDir != cDir || r.watchDone != oldDone || r.watchStopAt != deadlineStart {
		t.Fatal("cancelled selection lost the original watcher barrier or cleanup deadline")
	}
	if r.scanning || r.startFinished != nil || len(r.queue) != 1 || r.queue[0].records[0].msg.ID.Key != "n:2" {
		t.Fatal("replacement demand was dispatched or lost during watcher cleanup")
	}
	projectWatchNotStarted(t, bStarted)
	projectWatchNotStarted(t, cStarted)
	unblock()
	projectWatchSignal(t, oldDone, "original watcher exit")
	r.advance()
	projectWatchSignal(t, cStarted, "latest watcher startup")
	projectWatchNotStarted(t, bStarted)
}

func TestProjectWatcherCancellationInterruptsCallbackBackpressure(t *testing.T) {
	r, _ := testRelay(t, "2025-11-25")
	for range cap(r.events) {
		r.events <- watchEvent{}
	}
	callbackStarted, callbackReturned := make(chan struct{}), make(chan struct{})
	r.tracker = &projectWatchTracker{watch: func(ctx context.Context, mark func(string)) {
		close(callbackStarted)
		mark("filesystem_event")
		close(callbackReturned)
		<-ctx.Done()
	}}
	r.startWatcher()
	oldDone := r.watchDone
	t.Cleanup(func() {
		r.cancelWatcher()
		projectWatchSignal(t, r.watchDone, "watcher cleanup")
	})
	projectWatchSignal(t, callbackStarted, "blocked callback")
	nextStarted := make(chan struct{})
	r.tracker = &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
		close(nextStarted)
		<-ctx.Done()
	}}
	r.startWatcher()
	projectWatchSignal(t, callbackReturned, "cancelled callback return")
	projectWatchSignal(t, oldDone, "blocked watcher's cleanup")
	if r.ctx.Err() != nil || len(r.events) != cap(r.events) {
		t.Fatal("test did not preserve the live connection and full event queue")
	}
	r.advanceWatcher()
	projectWatchSignal(t, nextStarted, "replacement watcher startup")
}

func TestProjectWatcherCleanupTimeoutPreventsReplacement(t *testing.T) {
	r, _ := testRelay(t, "2025-11-25")
	r.proc, r.phase = nil, "idle"
	r.cfg.CleanupTimeout = 2 * time.Second
	release, unblock := context.WithCancel(context.Background())
	started, cancelled := make(chan struct{}), make(chan struct{})
	r.tracker = &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release.Done()
	}}
	r.startWatcher()
	oldDone := r.watchDone
	t.Cleanup(func() {
		unblock()
		r.cancelWatcher()
		projectWatchSignal(t, oldDone, "timed-out watcher exit")
	})
	projectWatchSignal(t, started, "original watcher startup")
	nextStarted := make(chan struct{})
	r.tracker = &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
		close(nextStarted)
		<-ctx.Done()
	}}
	r.startWatcher()
	projectWatchSignal(t, cancelled, "original watcher cancellation")
	r.watchStopAt = time.Now().Add(-r.cfg.CleanupTimeout)
	r.advance()
	if r.fatal == nil || !strings.Contains(r.fatal.Error(), "watcher cleanup timeout") {
		t.Fatalf("unbounded watcher retirement: %v", r.fatal)
	}
	projectWatchNotStarted(t, nextStarted)
	start := time.Now()
	err := r.finishWatcher()
	if err == nil || !strings.Contains(err.Error(), "watcher cleanup timeout") || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("final cleanup granted another retirement budget: %v", err)
	}
	projectWatchNotStarted(t, nextStarted)
}

func TestProjectWatcherNaturalExitDoesNotRestart(t *testing.T) {
	r, _ := testRelay(t, "2025-11-25")
	var calls atomic.Int32
	r.tracker = &projectWatchTracker{watch: func(context.Context, func(string)) { calls.Add(1) }}
	r.startWatcher()
	projectWatchSignal(t, r.watchDone, "natural watcher exit")
	for range 3 {
		if r.advanceWatcher() {
			t.Fatal("naturally exited watcher is still retiring")
		}
	}
	if calls.Load() != 1 || r.watchDone != nil || r.watchPending {
		t.Fatal("watcher failure unexpectedly restarted instead of retaining polling")
	}
	r.cfg.DisableWatcher = true
	r.startWatcher()
	if calls.Load() != 1 || r.watchDone != nil || r.watchPending {
		t.Fatal("disabled watcher allocated a new watch set")
	}
}

type projectWatchOutput struct{}

func (projectWatchOutput) Write(p []byte) (int, error) { return len(p), nil }
func (projectWatchOutput) Close() error                { return nil }

func TestProjectWatcherConnectionShutdownWaitsForCleanup(t *testing.T) {
	for _, termination := range []string{"cancel", "eof", "timeout"} {
		t.Run(termination, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
			if termination == "timeout" {
				cfg.CleanupTimeout = 40 * time.Millisecond
			}
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			release, unblock := context.WithCancel(context.Background())
			started, cancelled, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			tracker := &projectWatchTracker{watch: func(ctx context.Context, _ func(string)) {
				defer close(exited)
				close(started)
				<-ctx.Done()
				close(cancelled)
				<-release.Done()
			}}
			input, writer := io.Pipe()
			defer input.Close()
			defer writer.Close()
			completed := make(chan error, 1)
			go func() { completed <- Run(parent, cfg, tracker, nil, input, projectWatchOutput{}) }()
			t.Cleanup(func() {
				cancel()
				unblock()
				projectWatchSignal(t, exited, "shutdown test watcher exit")
			})
			projectWatchSignal(t, started, "watcher startup")
			if termination == "eof" {
				if err := writer.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				cancel()
			}
			projectWatchSignal(t, cancelled, "watcher shutdown cancellation")
			if termination != "timeout" {
				select {
				case err := <-completed:
					t.Fatalf("connection returned before watcher cleanup: %v", err)
				case <-time.After(20 * time.Millisecond):
				}
				unblock()
			}
			select {
			case err := <-completed:
				if termination == "timeout" {
					if err == nil || !strings.Contains(err.Error(), "watcher cleanup timeout") {
						t.Fatalf("cleanup timeout was not propagated: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			case <-time.After(time.Second):
				t.Fatal("connection shutdown did not respect the watcher cleanup budget")
			}
		})
	}
}

func TestProjectOpenFailureKeepsHealthyBackend(t *testing.T) {
	r, tracker := testRelay(t, "2025-11-25")
	r.recovery, _ = recoverySession(t, "2025-11-25", `{"tools":{}}`)
	before := r.proc
	opened := 0
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(string) (Tracker, *backend.Factory, error) {
		opened++
		return nil, nil, errors.New("selected project has an unavailable watch root")
	}}
	r.fromFront(projectTestRequest(t, 1, t.TempDir()))
	if !r.advanceProject() || opened != 1 {
		t.Fatal("invalid selection was not resolved at the queue head")
	}
	if r.proc != before || r.tracker != tracker || r.phase != "ready" || !r.dirtyAt.IsZero() || r.projectDir != "" || len(r.queue) != 0 || r.queueCount != 0 || r.queueBytes != 0 {
		t.Fatal("invalid target damaged the healthy default project or leaked its queue entry")
	}
	response := routerRead(t, r.front).raw
	for field, want := range map[string]string{"reason": `"invalid_project_dir"`, "requestDispatched": "false", "backendResponseReceived": "false"} {
		got, _ := wire.Get(response, "error", "data", field)
		if string(got) != want {
			t.Fatalf("error %s=%s, want %s: %s", field, got, want, response)
		}
	}
	routerEmpty(t, r.back)
}

func TestProjectSwitchWaitsForWriterAndBlocksWrongScopeDispatch(t *testing.T) {
	r, tracker := testRelay(t, "2025-11-25")
	r.recovery, _ = recoverySession(t, "2025-11-25", `{"tools":{}}`)
	before := r.proc
	opened := 0
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(string) (Tracker, *backend.Factory, error) {
		opened++
		return &routerTracker{}, &backend.Factory{}, nil
	}}
	// A previously finished request is still awaiting its frontend write ACK.
	r.sendFront([]byte(`{"jsonrpc":"2.0","id":99,"result":{}}`))
	output := routerRead(t, r.front)
	r.fromFront(projectTestRequest(t, 1, t.TempDir()))
	q := r.queue[0]
	if r.canDispatch(q) || r.advanceProject() || opened != 0 || r.proc != before || r.tracker != tracker || r.phase != "ready" {
		t.Fatal("different-project request crossed an unacknowledged output boundary")
	}
	r.written(writeDone{boot: 0, size: len(output.raw)})
	if !r.advanceProject() || opened != 1 || r.phase != "draining" || q.project == nil {
		t.Fatal("acknowledged boundary did not prepare a project switch")
	}
	if r.projectDir != "" || r.tracker != tracker || r.proc != before {
		t.Fatal("new project was installed before old process cleanup")
	}
	routerEmpty(t, r.back)
}

func TestProjectDefaultCallNeverInheritsPreviousSelection(t *testing.T) {
	r, _ := testRelay(t, "2025-11-25")
	r.projectDir = t.TempDir()
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir()}
	r.fromFront(projectTestRequest(t, 1, ""))
	if r.queue[0].projectDir != "" || r.canDispatch(r.queue[0]) {
		t.Fatal("omitted project_dir inherited the preceding explicit project")
	}
	// The same project may still use on-change concurrency, without an
	// unnecessary per-call process restart when there is no project change.
	r.projectDir = ""
	if !r.canDispatch(r.queue[0]) {
		t.Fatal("matching default scope was unexpectedly blocked")
	}
}

func TestProjectCancelledPreparedSelectionCannotStealNextCall(t *testing.T) {
	r, tracker := testRelay(t, "2025-11-25")
	r.recovery, _ = recoverySession(t, "2025-11-25", `{"tools":{}}`)
	opened := 0
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(string) (Tracker, *backend.Factory, error) {
		opened++
		return &routerTracker{}, &backend.Factory{}, nil
	}}
	r.fromFront(projectTestRequest(t, 1, t.TempDir()))
	if !r.advanceProject() || r.queue[0].project == nil {
		t.Fatal("target was not prepared before retiring the current backend")
	}
	r.fromFront([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
	r.fromFront(projectTestRequest(t, 2, ""))
	// Deliver the old process's cleanup boundary without starting a real child.
	r.proc, r.phase = nil, "restarting"
	if r.advanceProject() || opened != 1 || r.tracker != tracker || r.projectDir != "" || len(r.queue) != 1 || r.queue[0].records[0].msg.ID.Key != "n:2" {
		t.Fatal("cancelled project selection changed its successor's workspace")
	}
	routerEmpty(t, r.front)
	routerEmpty(t, r.back)
}

func TestProjectInitialScanCannotStartForReplacementScope(t *testing.T) {
	for _, replacementDefault := range []bool{false, true} {
		t.Run(fmt.Sprint(replacementDefault), func(t *testing.T) {
			r, _ := testRelay(t, "")
			r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir()}
			r.cfg.RefreshMode = RefreshPerCall
			r.proc, r.phase, r.generation = nil, "idle", 0
			r.fromFront(projectTestRequest(t, 1, t.TempDir()))
			r.projectDir = r.queue[0].projectDir
			r.scanning, r.scanSequence = true, 11
			r.fromFront([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
			dir := ""
			if !replacementDefault {
				dir = t.TempDir()
			}
			r.fromFront(projectTestRequest(t, 2, dir))
			r.scanned(scanDone{token: 11, purpose: "initial", snap: r.snapshot})
			if r.phase != "idle" || r.scanning || r.startFinished != nil || r.startingCall != nil || r.proc != nil || r.queue[0].freshBoot != 0 || r.fatal != nil {
				t.Fatal("previous project's scan authorized a backend for the replacement request")
			}
			routerEmpty(t, r.front)
			routerEmpty(t, r.back)
		})
	}
}

func TestProjectSwitchRejectsUnportableSessionState(t *testing.T) {
	for _, state := range []string{"subscription", "task", "incomplete_catalog"} {
		t.Run(state, func(t *testing.T) {
			r, _ := testRelay(t, "2025-11-25")
			r.recovery, _ = recoverySession(t, "2025-11-25", `{"tools":{},"resources":{"subscribe":true}}`)
			before := r.proc
			switch state {
			case "subscription":
				r.recovery.subscribed = map[string][]byte{"file:///old-project/input": []byte(`{"jsonrpc":"2.0","id":99,"method":"resources/subscribe","params":{"uri":"file:///old-project/input"}}`)}
			case "task":
				r.recovery.suspendState = suspendTasks
			case "incomplete_catalog":
				r.recovery.directories = map[string]*directoryView{"tools/list": {hasNext: true}}
			}
			r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(string) (Tracker, *backend.Factory, error) {
				t.Fatal("blocked session tried to prepare another project")
				return nil, nil, nil
			}}
			r.fromFront(projectTestRequest(t, 1, t.TempDir()))
			if !r.advanceProject() || r.proc != before || r.phase != "ready" || len(r.queue) != 0 || r.projectDir != "" || r.fatal != nil {
				t.Fatal("project switch migrated or discarded unportable session state")
			}
			response := routerRead(t, r.front).raw
			reason, _ := wire.Get(response, "error", "data", "reason")
			if string(reason) != `"project_switch_blocked"` {
				t.Fatalf("unexpected blocked-switch response: %s", response)
			}
			routerEmpty(t, r.back)
		})
	}
}

func TestProjectSwitchAfterModernSubscriptionCancellation(t *testing.T) {
	for _, liveSubscription := range []bool{false, true} {
		t.Run(fmt.Sprintf("remaining-live=%t", liveSubscription), func(t *testing.T) {
			r, _ := testRelay(t, protocol.ModernVersion)
			before := r.proc
			subscription := projectTestMessage(t, `{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`)
			rec := &record{msg: subscription, boot: before.ID, long: true}
			r.pending[subscription.ID.Key] = rec
			if liveSubscription {
				other := projectTestMessage(t, `{"jsonrpc":"2.0","id":2,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`)
				r.pending[other.ID.Key] = &record{msg: other, boot: before.ID, long: true}
			}
			opened := 0
			r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(string) (Tracker, *backend.Factory, error) {
				opened++
				return &routerTracker{}, &backend.Factory{}, nil
			}}
			r.fromFront([]byte(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`))
			cancellation := routerRead(t, r.back)
			r.fromFront(projectTestRequest(t, 3, t.TempDir()))
			if r.advanceProject() || opened != 0 || r.phase != "ready" {
				t.Fatal("project switch crossed the cancellation write acknowledgement")
			}
			if !rec.cancelled || r.pending[subscription.ID.Key] != rec {
				t.Fatal("cancelled subscription must remain available to handle late messages")
			}
			r.written(writeDone{boot: before.ID, size: len(cancellation.raw)})
			if !r.advanceProject() || r.proc != before || r.fatal != nil {
				t.Fatal("project selection did not resolve after cancellation was written")
			}
			if liveSubscription {
				response := routerRead(t, r.front).raw
				reason, _ := wire.Get(response, "error", "data", "reason")
				if string(reason) != `"project_switch_blocked"` || opened != 0 || r.phase != "ready" || len(r.queue) != 0 {
					t.Fatalf("remaining live subscription failed to block the switch: %s", response)
				}
			} else {
				if opened != 1 || r.phase != "draining" || len(r.queue) != 1 || r.queue[0].project == nil {
					t.Fatal("cancelled subscription still blocked project selection")
				}
				routerEmpty(t, r.front)
			}
			routerEmpty(t, r.back)
		})
	}
}

func TestProjectCatalogKeepsRecoveryNative(t *testing.T) {
	r, _ := testRelay(t, "2025-03-26")
	var initial []byte
	r.recovery, initial = recoverySession(t, "2025-03-26", `{"tools":{}}`)
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir()}
	r.fromFront([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`))
	r.dispatch()
	routerRead(t, r.back)
	native := []byte(`{"jsonrpc":"2.0","id":5,"result":{"tools":[{"name":"native","inputSchema":{"type":"object","additionalProperties":false}}]}}`)
	r.fromBack(native)
	routerDeliverFresh(r)
	frontend := routerRead(t, r.front).raw
	if !bytes.Contains(frontend, []byte(`"project_dir"`)) {
		t.Fatalf("frontend catalog did not advertise project_dir: %s", frontend)
	}
	view := r.recovery.directories["tools/list"]
	if view == nil || !view.complete || len(view.pages) != 1 || bytes.Contains(view.pages[0], []byte(`"project_dir"`)) {
		t.Fatal("frontend schema extension contaminated the recovery ledger")
	}
	catalogChecks := 0
	err := r.recovery.Clone().Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
		request := projectTestMessage(t, string(raw))
		switch request.Method {
		case "initialize":
			return initial, nil
		case "tools/list":
			catalogChecks++
			return native, nil
		default:
			t.Fatalf("unexpected recovery request %s", request.Method)
			return nil, nil
		}
	}, recoveryNoSend, func([]byte) error { t.Fatal("unexpected directory notification"); return nil })
	if err != nil || catalogChecks != 1 {
		t.Fatalf("native catalog failed recovery after frontend enrichment: checks=%d, error=%v", catalogChecks, err)
	}
}

func TestProjectUnsupportedCatalogDoesNotEnterRecovery(t *testing.T) {
	r, _ := testRelay(t, "2025-11-25")
	r.recovery, _ = recoverySession(t, "2025-11-25", `{"tools":{}}`)
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir()}
	r.fromFront([]byte(`{"jsonrpc":"2.0","id":5,"method":"tools/list"}`))
	r.dispatch()
	routerRead(t, r.back)
	r.fromBack([]byte(`{"jsonrpc":"2.0","id":5,"result":{"tools":[{"name":"native","inputSchema":{"type":"object","properties":{"project_dir":{"type":"string"}}}}]}}`))
	routerDeliverFresh(r)
	frontend := routerRead(t, r.front).raw
	reason, _ := wire.Get(frontend, "error", "data", "reason")
	if string(reason) != `"project_schema_unsupported"` || r.recovery.directories["tools/list"] != nil || r.fatal != nil {
		t.Fatalf("unsupported schema was published, recorded, or fatal: %s, %v", frontend, r.fatal)
	}
}

func TestProjectRootsMixedReverseBatchKeepsAccounting(t *testing.T) {
	for _, rootsFirst := range []bool{true, false} {
		t.Run(fmt.Sprint(rootsFirst), func(t *testing.T) {
			r, _ := testRelay(t, "2025-03-26")
			r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir()}
			r.projectDir = t.TempDir()
			roots := `{"jsonrpc":"2.0","id":1,"method":"roots/list"}`
			sampling := `{"jsonrpc":"2.0","id":"1","method":"sampling/createMessage","params":{}}`
			batch := "[" + roots + "," + sampling + "]"
			if !rootsFirst {
				batch = "[" + sampling + "," + roots + "]"
			}
			r.fromBack([]byte(batch))
			forward := routerFrame(t, routerRead(t, r.front).raw)
			if len(forward.Messages) != 1 || forward.Messages[0].Method != "sampling/createMessage" || len(r.reverse) != 1 || r.reverseBytes == 0 {
				t.Fatal("local roots escaped to the client or disappeared from batch accounting")
			}
			routerEmpty(t, r.back)
			reply := append([]byte(`{"jsonrpc":"2.0","id":`), forward.Messages[0].ID.Raw...)
			reply = append(reply, []byte(`,"result":{"model":"fixture","content":{"type":"text","text":"ok"}}}`)...)
			r.fromFront(reply)
			response := routerFrame(t, routerRead(t, r.back).raw)
			if !response.Batch || len(response.Messages) != 2 || len(r.reverse) != 0 || r.reverseBytes != 0 || r.fatal != nil {
				t.Fatalf("mixed reverse batch did not drain: %s, error %v", response.Raw, r.fatal)
			}
			ids := map[string]bool{}
			for _, message := range response.Messages {
				ids[message.ID.Key] = true
				if message.ID.Key == "n:1" {
					if !bytes.Equal(message.Raw, projectRoots(message.ID, r.projectDir)) {
						t.Fatalf("local roots response changed or used the wrong project: %s", message.Raw)
					}
				}
			}
			if !ids["n:1"] || !ids["s:1"] {
				t.Fatal("reverse batch lost the original typed IDs")
			}
			routerEmpty(t, r.front)
		})
	}
}

func TestProjectRootsBatchRejectsDuplicateIDsBeforeReply(t *testing.T) {
	r, _ := testRelay(t, "2025-03-26")
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir()}
	r.projectDir = t.TempDir()
	r.fromBack([]byte(`[{"jsonrpc":"2.0","id":1,"method":"roots/list"},{"jsonrpc":"2.0","id":1e0,"method":"roots/list"}]`))
	if r.fatal == nil || !strings.Contains(r.fatal.Error(), "duplicate") || r.reverseBytes != 0 || len(r.reverse) != 0 {
		t.Fatal("duplicate locally answered reverse requests were accepted")
	}
	routerEmpty(t, r.front)
	routerEmpty(t, r.back)
}

func TestProjectPristineModernRequestSelectsBeforeFirstBoot(t *testing.T) {
	r, _ := testRelay(t, "")
	r.proc, r.phase, r.generation = nil, "idle", 0
	r.cfg.DisableWatcher = true
	selected := &routerTracker{}
	opened := ""
	r.cfg.Projects = &ProjectConfig{DefaultDir: t.TempDir(), Open: func(dir string) (Tracker, *backend.Factory, error) {
		opened = dir
		return selected, &backend.Factory{}, nil
	}}
	raw := projectTestRequest(t, 1, t.TempDir())
	meta := []byte(`"_meta":{"io.modelcontextprotocol/protocolVersion":"` + protocol.ModernVersion + `"},`)
	raw = bytes.Replace(raw, []byte(`"params":{`), append([]byte(`"params":{`), meta...), 1)
	r.fromFront(raw)
	if r.advanceProject() || r.projectDir == "" || opened != r.projectDir || r.tracker != selected || !r.recovery.IsPristine() || r.fatal != nil {
		t.Fatalf("pristine modern selection was falsely blocked: project=%q opened=%q error=%v", r.projectDir, opened, r.fatal)
	}
	if len(r.queue) != 1 || r.queue[0].freshBoot != 0 || r.proc != nil {
		t.Fatal("first selection dispatched or reused a nonexistent backend")
	}
	routerEmpty(t, r.front)
	routerEmpty(t, r.back)
}
