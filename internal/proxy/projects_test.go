package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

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
