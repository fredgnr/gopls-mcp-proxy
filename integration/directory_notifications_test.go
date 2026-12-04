package integration

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/fredgnr/gopls-mcp-proxy/internal/testbackend"
)

func toolDirectoryNotifications(t *testing.T, p *rawPeer) int {
	t.Helper()
	count := 0
	for _, raw := range p.notifications {
		var notification struct {
			Method string `json:"method"`
		}
		if err := json.Unmarshal(raw, &notification); err != nil {
			t.Fatalf("invalid notification: %s (%v)", raw, err)
		}
		if notification.Method == "notifications/tools/list_changed" {
			count++
		}
	}
	return count
}

// A physical backend replacement does not change the logical tool catalogue.
// Unnecessary invalidations make clients that re-register on every refresh
// discard tool definitions already captured by an in-flight model step.
func TestRawRecoveryUnchangedToolsDoesNotNotify(t *testing.T) {
	for _, lifecycle := range []string{"resident", "on-demand"} {
		for _, routing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/project-routing=%t", lifecycle, routing), func(t *testing.T) {
				f, other := projectRoutingFixture(t)
				flags := []string{"--refresh-mode", "per-call", "--backend-lifecycle", lifecycle, "--backend-idle-timeout", "10s"}
				var backendArgs []string
				if routing {
					flags = append(flags, "--project-routing")
					backendArgs = append(backendArgs, "--project-routing-fixture", "--directory-list-changed")
				}
				p := f.proxyFlags(t, flags, backendArgs...)
				raw := p.call("100", "initialize", `{"protocolVersion":"2025-11-25","clientInfo":{"name":"directory-regression","version":"1"},"capabilities":{}}`)
				if !bytes.Contains(raw, []byte(`"tools":{"listChanged":true}`)) {
					t.Fatalf("fixture must exercise the advertised listChanged branch: %s", raw)
				}
				p.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
				initial := p.snapshot(`"initial"`, false)
				catalogue := p.call(`"catalogue"`, "tools/list", `{}`)
				if routing {
					requireProjectRoutingSchema(t, catalogue)
				}
				previous := initial
				for i, project := range []string{f.workspace, other, f.workspace} {
					var current testbackend.Snapshot
					id := fmt.Sprintf(`"tool-%d"`, i)
					if routing {
						current = projectRoutingSnapshot(t, p, id, project)
						requireProjectRoutingDirectory(t, current, project)
						want := "A"
						if project == other {
							want = "B"
						}
						requireInput(t, current, "main.go", want)
					} else {
						current = perCallSnapshot(t, p, id, false)
						requireInput(t, current, "main.go", "A")
					}
					requirePerCallBoot(t, previous, current)
					requireBackendExited(t, previous.PID)
					if lifecycle == "on-demand" {
						awaitOnDemandExit(t, f, current.PID)
					}
					// This extra read also exercises waking for tools/list itself.
					// It must not cause a recursive refresh loop in the client.
					if after := p.call(`"catalogue"`, "tools/list", `{}`); !rawJSONEqual(catalogue, after) {
						t.Fatalf("catalogue changed after call %d:\nbefore=%s\nafter=%s", i, catalogue, after)
					}
					previous = current
				}
				if got := toolDirectoryNotifications(t, p); got != 0 {
					t.Errorf("unchanged catalogue caused %d tools/list_changed notifications for three calls and their catalogue reads; want none", got)
				}
				if calls := perCallExecutions(t, f); len(calls) != 3 {
					t.Fatalf("expected three original business calls without replay: %+v", calls)
				}
				p.shutdown()
				for _, boot := range onDemandBoots(t, f) {
					requireBackendExited(t, boot.PID)
				}
			})
		}
	}
}

// Suppressing redundant notifications must preserve real tool removal. The
// queued call is still dispatched exactly once, and its native error survives.
func TestRawRecoveryChangedToolsStillNotifies(t *testing.T) {
	for _, lifecycle := range []string{"resident", "on-demand"} {
		t.Run(lifecycle, func(t *testing.T) {
			f := newFixture(t)
			p := f.proxyFlags(t, []string{"--refresh-mode", "per-call", "--backend-lifecycle", lifecycle, "--backend-idle-timeout", "10s"}, "--lifecycle-directory")
			p.initialize("2025-11-25")
			before := p.call(`"catalogue"`, "tools/list", `{}`)
			if !bytes.Contains(before, []byte(`"name":"future_tool"`)) {
				t.Fatalf("initial catalogue: %s", before)
			}
			writeInput(t, f.inputs[0], "B", true)
			raw := p.call(`"removed-tool"`, "tools/call", `{"name":"future_tool","arguments":null}`)
			if !bytes.Contains(raw, []byte(`"code":-32602`)) || !bytes.Contains(raw, []byte(`tool removed from catalogue`)) {
				t.Fatalf("queued request was rewritten or native rejection lost: %s", raw)
			}
			if got := toolDirectoryNotifications(t, p); got != 1 {
				t.Fatalf("changed catalogue caused %d notifications before the queued response; want one", got)
			}
			after := p.call(`"catalogue"`, "tools/list", `{}`)
			if !bytes.Contains(after, []byte(`"name":"changed_tool"`)) {
				t.Fatalf("changed catalogue was not available: %s", after)
			}
			if calls := perCallExecutions(t, f); len(calls) != 1 || !bytes.Contains([]byte(calls[0].Raw), []byte(`"name":"future_tool"`)) {
				t.Fatalf("old request was replayed or rewritten: %+v", calls)
			}
			p.shutdown()
			for _, boot := range onDemandBoots(t, f) {
				requireBackendExited(t, boot.PID)
			}
		})
	}
}

// Keep the report's real per-call/on-demand configuration in the pinned gopls
// matrix. A raw client observes every notification before each response, so no
// timing delay or client retry can conceal an unnecessary invalidation.
func TestRealGoplsRecoveryUnchangedToolsDoesNotNotify(t *testing.T) {
	if os.Getenv("GOPLS_INTEGRATION") != "1" {
		t.Skip("set GOPLS_INTEGRATION=1; dedicated interoperability CI must enable this test")
	}
	root := projectRoutingRealRoot(t)
	projectA, projectB := filepath.Join(root, "project-a"), filepath.Join(root, "project-b")
	fileA, fileB := filepath.Join(projectA, "source.go"), filepath.Join(projectB, "source.go")
	writeProjectRoutingRealFile(t, filepath.Join(projectA, "go.mod"), "module example.com/directory-a\n\ngo 1.25.0\n")
	writeProjectRoutingRealFile(t, filepath.Join(projectB, "go.mod"), "module example.com/directory-b\n\ngo 1.25.0\n")
	writeProjectRoutingRealFile(t, fileA, "package fixture\nvar DirectoryProjectA = 1\n")
	writeProjectRoutingRealFile(t, fileB, "package fixture\nvar DirectoryProjectB = 2\n")
	client := startProjectRoutingRealGopls(t, root, projectA, "per-call", "on-demand", "off")
	catalogue := client.catalogue()
	for _, operation := range []struct {
		name            string
		arguments       map[string]any
		present, absent string
	}{
		{"go_workspace", map[string]any{"project_dir": projectA}, "example.com/directory-a", "example.com/directory-b"},
		{"go_search", map[string]any{"project_dir": projectB, "query": "DirectoryProjectB"}, fileB, fileA},
		{"go_diagnostics", map[string]any{"project_dir": projectA, "files": []string{fileA}}, "No diagnostics.", fileB},
	} {
		assertProjectRoutingRealText(t, client.tool(operation.name, operation.arguments), operation.present, operation.absent)
		if after := client.catalogue(); !rawJSONEqual(catalogue, after) {
			t.Fatalf("tool catalogue changed after %s:\nbefore=%s\nafter=%s", operation.name, catalogue, after)
		}
	}
	if got := toolDirectoryNotifications(t, client.peer); got != 0 {
		t.Fatalf("unchanged real gopls catalogue caused %d tools/list_changed notifications; want none", got)
	}
	client.peer.shutdown()
	requireRecoverableInitialization(t, client.peer.log)
}
