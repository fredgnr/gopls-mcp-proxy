package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/fredgnr/gopls-mcp-proxy/internal/testbackend"
)

// Relative fixture inputs are intentionally read once from the physical
// backend's cwd. A routing failure cannot be hidden by the helper reading the
// same absolute input path for both projects.
func projectRoutingFixture(t *testing.T) (*fixture, string) {
	t.Helper()
	f := newFixture(t)
	f.inputs = []string{"main.go", "extra.go", "renamed.go", "notes.txt"}
	other := filepath.Join(f.root, "other project 中文")
	if err := os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join(other, "main.go"):         "B",
		filepath.Join(other, "go.mod"):          "B",
		filepath.Join(other, "notes.txt"):       "N",
		filepath.Join(f.workspace, "notes.txt"): "N",
	} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return f, other
}

const projectRoutingQuery = "literal $value 中文"

func projectRoutingParams(tool, directory string) string {
	arguments := map[string]any{"query": projectRoutingQuery}
	if directory != "" {
		arguments["project_dir"] = directory
	}
	raw, _ := json.Marshal(map[string]any{"name": tool, "arguments": arguments})
	return string(raw)
}

func projectRoutingSnapshot(t *testing.T, p *rawPeer, id, directory string) testbackend.Snapshot {
	t.Helper()
	raw := p.call(id, "tools/call", projectRoutingParams("future_tool", directory))
	var reply struct {
		Result struct {
			Snapshot testbackend.Snapshot `json:"structuredContent"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Error) != 0 || reply.Result.Snapshot.Boot == "" {
		t.Fatalf("project tool snapshot failed: %s (%v)", raw, err)
	}
	return reply.Result.Snapshot
}

func requireProjectRoutingDirectory(t *testing.T, snapshot testbackend.Snapshot, directory string) {
	t.Helper()
	want, err := filepath.EvalSymlinks(directory)
	if err != nil {
		t.Fatal(err)
	}
	got, err := filepath.EvalSymlinks(snapshot.CWD)
	if err != nil || got != want {
		t.Fatalf("backend cwd=%q, want project %q (%v)", snapshot.CWD, want, err)
	}
}

func projectRoutingURI(t *testing.T, directory string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(directory)
	if err != nil {
		t.Fatal(err)
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(canonical)}).String()
}

func requireProjectRoutingRoots(t *testing.T, raw []byte, uri string) {
	t.Helper()
	var reply struct {
		Result struct {
			Roots []struct {
				URI string `json:"uri"`
			} `json:"roots"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Error) != 0 || len(reply.Result.Roots) != 1 || reply.Result.Roots[0].URI != uri {
		t.Fatalf("project roots=%s, want exactly %q (%v)", raw, uri, err)
	}
}

func requireProjectRoutingSchema(t *testing.T, raw []byte) {
	t.Helper()
	var reply struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Type                 string `json:"type"`
					AdditionalProperties *bool  `json:"additionalProperties"`
					Properties           map[string]struct {
						Type string `json:"type"`
					} `json:"properties"`
					Required []string `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Result.Tools) != 1 {
		t.Fatalf("invalid routed catalogue: %s (%v)", raw, err)
	}
	tool := reply.Result.Tools[0]
	schema := tool.InputSchema
	if tool.Name != "future_tool" || schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties ||
		schema.Properties["query"].Type != "string" || schema.Properties["project_dir"].Type != "string" ||
		!reflect.DeepEqual(schema.Required, []string{"query"}) {
		t.Fatalf("project_dir was not added as an optional property preserving the original schema: %s", raw)
	}
	for _, preserved := range []string{`"annotations":{"opaque":true}`, `900719925474099312345`, `"_meta":{"opaque":null}`} {
		if !bytes.Contains(raw, []byte(preserved)) {
			t.Fatalf("catalogue lost native metadata %s: %s", preserved, raw)
		}
	}
}

func requireProjectRoutingRejected(t *testing.T, raw []byte) {
	t.Helper()
	var reply struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Data struct {
				Dispatched bool `json:"requestDispatched"`
				Replay     bool `json:"automaticReplay"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil || reply.Error == nil || len(reply.Result) != 0 || reply.Error.Data.Dispatched || reply.Error.Data.Replay {
		t.Fatalf("expected an undispatched routing error: %s (%v)", raw, err)
	}
}

func requireProjectRoutingSingleBackend(t *testing.T, p *rawPeer) {
	t.Helper()
	logs, err := os.ReadFile(p.log)
	if err != nil {
		t.Fatal(err)
	}
	active := false
	for _, line := range bytes.Split(logs, []byte{'\n'}) {
		var entry struct {
			Message string `json:"msg"`
		}
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		switch entry.Message {
		case "backend started":
			if active {
				t.Fatalf("new backend started before the previous cleanup completed:\n%s", logs)
			}
			active = true
		case "backend stopped":
			active = false
		}
	}
}

// The false listChanged fixture capability forces native tools/list recovery
// comparison after a restart. Comparing the frontend's augmented schema to an
// unmodified backend catalogue would fail the first cross-project call here.
func TestRawProjectRoutingScopesAndLifecycle(t *testing.T) {
	for _, mode := range []struct {
		name, refresh, lifecycle string
	}{
		{"resident-on-change", "on-change", "resident"},
		{"resident-per-call", "per-call", "resident"},
		{"on-demand-per-call", "per-call", "on-demand"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			f, other := projectRoutingFixture(t)
			// Evidence retention copies the fixture root's regular log files.
			// Keep directory aliases in a separate scratch directory so that
			// the archiver never attempts to read a directory symlink as a log.
			alias := filepath.Join(t.TempDir(), "project-link")
			if err := os.Symlink(other, alias); err != nil {
				// Windows may lack symlink privileges. A dotted absolute path
				// still checks canonical equality without skipping the scenario.
				alias = other + string(filepath.Separator) + "."
			}
			p := f.proxyFlags(t, []string{"--project-routing", "--refresh-mode", mode.refresh, "--backend-lifecycle", mode.lifecycle, "--backend-idle-timeout", "10s"}, "--project-routing-fixture")
			p.roots = []map[string]string{{"uri": projectRoutingURI(t, f.workspace), "name": "unchanged conversation project"}}
			p.initialize("2025-11-25")
			catalogue := p.call(`"catalogue"`, "tools/list", `{}`)
			requireProjectRoutingSchema(t, catalogue)
			requireProjectRoutingRoots(t, p.call(`"default-roots"`, "fixture/reverse", `{}`), p.roots[0]["uri"])
			initial := p.snapshot(`"initial"`, false)
			checkExit := func(snapshot testbackend.Snapshot) {
				if mode.lifecycle == "on-demand" {
					awaitOnDemandExit(t, f, snapshot.PID)
				}
			}

			first := projectRoutingSnapshot(t, p, `"first-default"`, "")
			requireProjectRoutingDirectory(t, first, f.workspace)
			requireInput(t, first, "main.go", "A")
			if mode.refresh == "on-change" {
				if first.Boot != initial.Boot {
					t.Fatal("unchanged default project replaced its resident backend")
				}
			} else {
				requirePerCallBoot(t, initial, first)
				requireBackendExited(t, initial.PID)
			}
			checkExit(first)

			second := projectRoutingSnapshot(t, p, `"other-project"`, other)
			requireProjectRoutingDirectory(t, second, other)
			requireInput(t, second, "main.go", "B")
			requirePerCallBoot(t, first, second)
			requireBackendExited(t, first.PID)
			if !reflect.DeepEqual(first.Environment, second.Environment) {
				t.Fatalf("project switching changed the configured environment: A=%v B=%v", first.Environment, second.Environment)
			}
			checkExit(second)

			third := projectRoutingSnapshot(t, p, `"same-other-project"`, alias)
			requireProjectRoutingDirectory(t, third, other)
			if mode.refresh == "on-change" {
				if third.Boot != second.Boot {
					t.Fatal("unchanged explicit project replaced its resident backend")
				}
			} else {
				requirePerCallBoot(t, second, third)
				requireBackendExited(t, second.PID)
			}
			checkExit(third)

			beforeReverse := len(p.reverseIDs)
			raw := p.call(`"other-roots"`, "tools/call", projectRoutingParams("fixture_reverse", other))
			requireProjectRoutingRoots(t, raw, projectRoutingURI(t, other))
			if len(p.reverseIDs) != beforeReverse {
				t.Fatal("explicit project leaked roots/list to the conversation's roots provider")
			}
			calls := perCallExecutions(t, f)
			if mode.lifecycle == "on-demand" {
				awaitOnDemandExit(t, f, calls[len(calls)-1].PID)
			}

			back := projectRoutingSnapshot(t, p, `"back-to-default"`, "")
			requireProjectRoutingDirectory(t, back, f.workspace)
			requireInput(t, back, "main.go", "A")
			requirePerCallBoot(t, third, back)
			requireBackendExited(t, third.PID)
			checkExit(back)
			if current := p.call(`"catalogue"`, "tools/list", `{}`); !rawJSONEqual(catalogue, current) {
				t.Fatalf("project switching changed the exposed tool catalogue:\nbefore=%s\nafter=%s", catalogue, current)
			}

			calls = perCallExecutions(t, f)
			if len(calls) != 5 {
				t.Fatalf("expected five original tool calls, without replay: %+v", calls)
			}
			for _, call := range calls {
				var executed struct {
					Params struct {
						Arguments map[string]json.RawMessage `json:"arguments"`
					} `json:"params"`
				}
				if err := json.Unmarshal([]byte(call.Raw), &executed); err != nil {
					t.Fatal(err)
				}
				var query string
				if _, leaked := executed.Params.Arguments["project_dir"]; leaked || json.Unmarshal(executed.Params.Arguments["query"], &query) != nil || query != projectRoutingQuery {
					t.Fatalf("proxy-owned parameter leaked or native arguments changed: %s", call.Raw)
				}
			}
			directoryReads := 0
			for _, event := range f.events(t) {
				if event.Kind == "execution" && event.Method == "tools/list" {
					directoryReads++
				}
				if event.Kind == "sent" && bytes.Contains([]byte(event.Raw), []byte(`"inputSchema"`)) && bytes.Contains([]byte(event.Raw), []byte(`"project_dir"`)) {
					t.Fatal("test fixture unexpectedly produced the frontend-only project_dir schema")
				}
			}
			if directoryReads < 4 { // Initial, B recovery, A recovery, final enumeration.
				t.Fatalf("native catalogue recovery was not exercised: reads=%d", directoryReads)
			}
			p.shutdown()
			requireProjectRoutingSingleBackend(t, p)
			for _, boot := range onDemandBoots(t, f) {
				requireBackendExited(t, boot.PID)
			}
		})
	}
}

func TestRawProjectRoutingMonitoring(t *testing.T) {
	for _, watcher := range []bool{false, true} {
		t.Run(fmt.Sprintf("watcher=%t", watcher), func(t *testing.T) {
			f, other := projectRoutingFixture(t)
			shared := filepath.Join(f.workspace, "shared")
			if err := os.Mkdir(shared, 0700); err != nil {
				t.Fatal(err)
			}
			dependency := filepath.Join(shared, "dependency.go")
			if err := os.WriteFile(dependency, []byte("S"), 0600); err != nil {
				t.Fatal(err)
			}
			f.inputs = append(f.inputs, dependency)
			// There is no other/shared directory. Re-resolving this CLI root
			// against the selected project would either fail or miss the input.
			p := f.proxyFlags(t, []string{"--project-routing", "--watch-root", "shared", "--include", "**/*.go", "--exclude", "excluded/**", fmt.Sprintf("--disable-watcher=%t", !watcher)}, "--project-routing-fixture")
			p.initialize("2025-11-25")
			p.call(`"catalogue"`, "tools/list", `{}`)
			previous := projectRoutingSnapshot(t, p, `"other"`, other)
			requireInput(t, previous, "main.go", "B")
			writeInput(t, filepath.Join(f.workspace, "main.go"), "C", true)
			writeInput(t, filepath.Join(other, "notes.txt"), "Z", true)
			if err := os.Mkdir(filepath.Join(other, "excluded"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(other, "excluded", "hidden.go"), []byte("ignored"), 0600); err != nil {
				t.Fatal(err)
			}
			// Allow old watcher callbacks and excluded-directory events to arrive.
			// They must not invalidate the explicit project's matching inputs.
			if watcher {
				time.Sleep(75 * time.Millisecond)
			}
			unchanged := projectRoutingSnapshot(t, p, `"unrelated-changes"`, other)
			if unchanged.Boot != previous.Boot {
				t.Fatal("default-project or excluded input changed the selected project's backend")
			}

			checks := []struct {
				name   string
				change func() error
				check  func(testbackend.Snapshot)
			}{
				{"edit", func() error { writeInput(t, filepath.Join(other, "main.go"), "D", true); return nil }, func(s testbackend.Snapshot) { requireInput(t, s, "main.go", "D") }},
				{"create", func() error { return os.WriteFile(filepath.Join(other, "extra.go"), []byte("new"), 0600) }, func(s testbackend.Snapshot) { requireInput(t, s, "extra.go", "new") }},
				{"rename", func() error { return os.Rename(filepath.Join(other, "extra.go"), filepath.Join(other, "renamed.go")) }, func(s testbackend.Snapshot) {
					if s.Inputs["extra.go"] != nil {
						t.Fatal("renamed source remained in the new backend snapshot")
					}
					requireInput(t, s, "renamed.go", "new")
				}},
				{"delete", func() error { return os.Remove(filepath.Join(other, "renamed.go")) }, func(s testbackend.Snapshot) {
					if s.Inputs["renamed.go"] != nil {
						t.Fatal("deleted source remained in the new backend snapshot")
					}
				}},
				{"anchored-watch-root", func() error { writeInput(t, dependency, "T", true); return nil }, func(s testbackend.Snapshot) { requireInput(t, s, "dependency.go", "T") }},
			}
			for _, check := range checks {
				if err := check.change(); err != nil {
					t.Fatal(err)
				}
				id, _ := json.Marshal(check.name)
				current := projectRoutingSnapshot(t, p, string(id), other)
				requirePerCallBoot(t, previous, current)
				requireBackendExited(t, previous.PID)
				requireProjectRoutingDirectory(t, current, other)
				check.check(current)
				previous = current
			}
			back := projectRoutingSnapshot(t, p, `"default-after-edit"`, "")
			requireInput(t, back, "main.go", "C")
			requireProjectRoutingDirectory(t, back, f.workspace)
			p.shutdown()
			requireProjectRoutingSingleBackend(t, p)
		})
	}
}

func TestRawProjectRoutingAdmission(t *testing.T) {
	for _, scenario := range []string{"invalid-paths", "tool-batch", "cancelled-queued-project", "resource-subscription"} {
		t.Run(scenario, func(t *testing.T) {
			f, other := projectRoutingFixture(t)
			p := f.proxyFlags(t, []string{"--project-routing"}, "--project-routing-fixture")
			// This historical MCP revision permits JSON-RPC batches; rejection
			// must come from the project routing contract, not the base profile.
			p.initialize("2025-03-26")
			p.call(`"catalogue"`, "tools/list", `{}`)
			initial := projectRoutingSnapshot(t, p, `"initial-default"`, "")
			callsBefore := len(perCallExecutions(t, f))
			bootsBefore := len(onDemandBoots(t, f))

			switch scenario {
			case "invalid-paths":
				for index, value := range []any{"", "relative/project", filepath.Join(f.root, "missing"), filepath.Join(other, "main.go"), nil, 123} {
					params, _ := json.Marshal(map[string]any{"name": "future_tool", "arguments": map[string]any{"query": projectRoutingQuery, "project_dir": value}})
					raw := p.call(fmt.Sprintf("%d", index+1), "tools/call", string(params))
					requireProjectRoutingRejected(t, raw)
				}
			case "tool-batch":
				p.send(`[{"jsonrpc":"2.0","id":"batch-default","method":"tools/call","params":` + projectRoutingParams("future_tool", "") + `},{"jsonrpc":"2.0","id":"batch-other","method":"tools/call","params":` + projectRoutingParams("future_tool", other) + `}]`)
				var replies []json.RawMessage
				raw := p.next()
				if err := json.Unmarshal(raw, &replies); err != nil || len(replies) != 2 {
					t.Fatalf("routing batch rejection did not preserve both request responses: %s (%v)", raw, err)
				}
				for _, reply := range replies {
					requireProjectRoutingRejected(t, reply)
				}
			case "cancelled-queued-project":
				p.send(`{"jsonrpc":"2.0","id":"holding-default","method":"tools/call","params":` + projectRoutingParams("fixture_reverse", "") + `}`)
				var reverse struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				raw := p.next()
				if json.Unmarshal(raw, &reverse) != nil || reverse.Method != "roots/list" {
					t.Fatalf("expected an unfinished reverse request: %s", raw)
				}
				p.send(`{"jsonrpc":"2.0","id":"cancelled-other","method":"tools/call","params":` + projectRoutingParams("future_tool", other) + `}`)
				p.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"cancelled-other"}}`)
				p.send(fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"roots":[]}}`, reverse.ID))
				p.response(`"holding-default"`)
				callsBefore++ // The original A call ran; the cancelled B call must not.
			case "resource-subscription":
				p.call(`"subscribe"`, "resources/subscribe", `{"uri":"fixture:///default-resource"}`)
				raw := p.call(`"blocked-other"`, "tools/call", projectRoutingParams("future_tool", other))
				requireProjectRoutingRejected(t, raw)
			}

			if got := len(perCallExecutions(t, f)); got != callsBefore {
				t.Fatalf("a rejected/cancelled project call reached a backend: calls=%d want=%d", got, callsBefore)
			}
			if got := len(onDemandBoots(t, f)); got != bootsBefore {
				t.Fatalf("a rejected/cancelled project call replaced the active backend: boots=%d want=%d", got, bootsBefore)
			}
			unchanged := projectRoutingSnapshot(t, p, `"still-default"`, "")
			if unchanged.Boot != initial.Boot {
				t.Fatal("unsent project selection leaked into the next default call")
			}
			if scenario == "resource-subscription" {
				p.call(`"unsubscribe"`, "resources/unsubscribe", `{"uri":"fixture:///default-resource"}`)
			}
			after := projectRoutingSnapshot(t, p, `"valid-other"`, other)
			requireProjectRoutingDirectory(t, after, other)
			requireInput(t, after, "main.go", "B")
			requireBackendExited(t, initial.PID)
			p.shutdown()
			requireProjectRoutingSingleBackend(t, p)
		})
	}
}

// A cancelled modern subscription need not return a terminal response. Its
// retained request record must not pin the otherwise idle project forever.
func TestRawProjectRoutingCancelledModernSubscription(t *testing.T) {
	f, other := projectRoutingFixture(t)
	p := f.proxyFlags(t, []string{"--project-routing"}, "--project-routing-fixture")
	call := func(id, directory string) []byte {
		t.Helper()
		plain := projectRoutingParams("future_tool", directory)
		return p.call(id, "tools/call", modernParams(plain[1:len(plain)-1]))
	}
	snapshot := func(id, directory string) testbackend.Snapshot {
		t.Helper()
		raw := call(id, directory)
		var reply struct {
			Result struct {
				Snapshot testbackend.Snapshot `json:"structuredContent"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil || len(reply.Error) != 0 || reply.Result.Snapshot.Boot == "" {
			t.Fatalf("project tool snapshot failed: %s (%v)", raw, err)
		}
		return reply.Result.Snapshot
	}
	before := snapshot("1", other)
	requireProjectRoutingDirectory(t, before, other)
	p.send(`{"jsonrpc":"2.0","id":"sub","method":"subscriptions/listen","params":` + modernParams(`"notifications":{"toolsListChanged":true}`) + `}`)
	if raw := p.next(); !bytes.Contains(raw, []byte(`"notifications/subscriptions/acknowledged"`)) {
		t.Fatalf("missing subscription acknowledgement: %s", raw)
	}
	blocked := call("2", "")
	requireProjectRoutingRejected(t, blocked)
	if !bytes.Contains(blocked, []byte(`"reason":"project_switch_blocked"`)) {
		t.Fatalf("unexpected active subscription rejection: %s", blocked)
	}
	if same := snapshot("3", other); same.Boot != before.Boot {
		t.Fatal("rejected project switch replaced the subscribed backend")
	}
	p.send(`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":"sub"}}`)
	// This same-project round trip proves the backend consumed cancellation;
	// the final switch cannot pass merely by racing an unrelated restart.
	if same := snapshot("4", other); same.Boot != before.Boot {
		t.Fatal("cancelling a subscription unexpectedly replaced the backend")
	}
	after := snapshot("5", "")
	requireProjectRoutingDirectory(t, after, f.workspace)
	requireInput(t, after, "main.go", "A")
	requireBackendExited(t, before.PID)
	if calls := perCallExecutions(t, f); len(calls) != 4 {
		t.Fatalf("rejected call was dispatched or a tool was replayed: %+v", calls)
	}
	p.shutdown()
	requireProjectRoutingSingleBackend(t, p)
	for _, boot := range onDemandBoots(t, f) {
		requireBackendExited(t, boot.PID)
	}
}
