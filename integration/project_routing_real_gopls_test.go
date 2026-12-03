package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The raw fixture proves routing and refresh causation. Real gopls additionally
// proves that identical symbol names and workspace diagnostics use the selected
// module, even though the actual client's roots remain on the default project.
func TestRealGoplsProjectRouting(t *testing.T) {
	if os.Getenv("GOPLS_INTEGRATION") != "1" {
		t.Skip("set GOPLS_INTEGRATION=1; dedicated interoperability CI must enable this test")
	}
	for _, mode := range []struct{ refresh, lifecycle string }{
		{"on-change", "resident"},
		{"per-call", "resident"},
		{"per-call", "on-demand"},
	} {
		t.Run(mode.refresh+"-"+mode.lifecycle, func(t *testing.T) {
			root := projectRoutingRealRoot(t)
			projectA, projectB := filepath.Join(root, "project-a"), filepath.Join(root, "project b with spaces")
			fileA, fileB := filepath.Join(projectA, "source.go"), filepath.Join(projectB, "source.go")
			writeProjectRoutingRealFile(t, filepath.Join(projectA, "go.mod"), "module example.com/project-a\n\ngo 1.25.0\n")
			writeProjectRoutingRealFile(t, filepath.Join(projectB, "go.mod"), "module example.com/project-b\n\ngo 1.25.0\n")
			writeProjectRoutingRealFile(t, fileA, "package fixture\nvar SharedProjectSymbol = 1\n")
			writeProjectRoutingRealFile(t, fileB, "package fixture\nvar SharedProjectSymbol = MissingFromProjectB\n")
			tagged := filepath.Join(projectB, "tagged.go")
			writeProjectRoutingRealFile(t, tagged, "//go:build projectrouting\n\npackage fixture\nvar ProjectEnvironmentSymbol = 3\n")
			client := startProjectRoutingRealGopls(t, root, projectA, mode.refresh, mode.lifecycle, "off")
			catalogue := client.catalogue()
			search := func(project, query, present, absent string) {
				t.Helper()
				args := map[string]any{"query": query}
				if project != "" {
					args["project_dir"] = project
				}
				assertProjectRoutingRealText(t, client.tool("go_search", args), present, absent)
			}
			diagnostics := func(project, present, absent string) {
				t.Helper()
				args := map[string]any{}
				if project != "" {
					args["project_dir"] = project
				}
				// No files argument: this must select the backend's default view,
				// rather than deriving a view from a caller-provided file path.
				assertProjectRoutingRealText(t, client.tool("go_diagnostics", args), present, absent)
			}
			search(projectA, "SharedProjectSymbol", fileA, fileB)
			search(projectB, "SharedProjectSymbol", fileB, fileA)
			diagnostics(projectB, "undefined: MissingFromProjectB", fileA)
			search("", "SharedProjectSymbol", fileA, fileB)
			diagnostics("", "No diagnostics.", "MissingFromProjectB")
			search(projectB, "ProjectEnvironmentSymbol", tagged, fileA)
			assertProjectRoutingRealText(t, client.tool("go_workspace", map[string]any{"project_dir": projectB}), "example.com/project-b", "example.com/project-a")

			// Modify an existing input, add its missing declaration, and remove
			// it again. Both package membership and existing-file contents must
			// refresh while the frontend continues to advertise only project A.
			writeProjectRoutingRealFile(t, fileB, "package fixture\nvar SharedProjectSymbol = AddedProjectBValue\n")
			diagnostics(projectB, "undefined: AddedProjectBValue", "MissingFromProjectB")
			added := filepath.Join(projectB, "added.go")
			writeProjectRoutingRealFile(t, added, "package fixture\nconst AddedProjectBValue = 2\n")
			diagnostics(projectB, "No diagnostics.", "undefined: AddedProjectBValue")
			search(projectB, "AddedProjectBValue", added, fileA)
			if err := os.Remove(added); err != nil {
				t.Fatal(err)
			}
			diagnostics(projectB, "undefined: AddedProjectBValue", "No diagnostics.")
			search(projectB, "AddedProjectBValue", "No symbols found.", added)
			search("", "SharedProjectSymbol", fileA, fileB)
			if after := client.catalogue(); !rawJSONEqual(catalogue, after) {
				t.Fatalf("tool schemas changed across routed recovery:\nbefore=%s\nafter=%s", catalogue, after)
			}
			client.peer.shutdown()
			requireRecoverableInitialization(t, client.peer.log)
		})
	}
}

func TestRealGoplsProjectRoutingFromNonGoDirectory(t *testing.T) {
	if os.Getenv("GOPLS_INTEGRATION") != "1" {
		t.Skip("set GOPLS_INTEGRATION=1; dedicated interoperability CI must enable this test")
	}
	root := projectRoutingRealRoot(t)
	conversation := filepath.Join(root, "ordinary conversation directory")
	if err := os.Mkdir(conversation, 0700); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(root, "target Go project")
	file := filepath.Join(project, "source.go")
	writeProjectRoutingRealFile(t, filepath.Join(project, "go.mod"), "module example.com/outside-conversation\n\ngo 1.25.0\n")
	writeProjectRoutingRealFile(t, file, "package fixture\nvar ProjectOutsideConversationSymbol = 1\n")
	client := startProjectRoutingRealGopls(t, root, conversation, "on-change", "resident", "off")
	client.catalogue()
	result := client.tool("go_search", map[string]any{"project_dir": project, "query": "ProjectOutsideConversationSymbol"})
	assertProjectRoutingRealText(t, result, file, conversation)
	client.peer.shutdown()
	requireRecoverableInitialization(t, client.peer.log)
}

// project_dir selects the child cwd without silently overriding Go's workspace
// environment. Exercise ancestor go.work discovery and an explicit GOWORK that
// intentionally includes modules outside the selected cwd.
func TestRealGoplsProjectRoutingGoWork(t *testing.T) {
	if os.Getenv("GOPLS_INTEGRATION") != "1" {
		t.Skip("set GOPLS_INTEGRATION=1; dedicated interoperability CI must enable this test")
	}
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprintf("explicit-GOWORK-%t", explicit), func(t *testing.T) {
			root := projectRoutingRealRoot(t)
			work := filepath.Join(root, "go work root")
			first, second := filepath.Join(work, "first"), filepath.Join(work, "second")
			firstFile, secondFile := filepath.Join(first, "first.go"), filepath.Join(second, "second.go")
			subdir := filepath.Join(second, "subdir")
			subFile := filepath.Join(subdir, "sub.go")
			writeProjectRoutingRealFile(t, filepath.Join(first, "go.mod"), "module example.com/work-first\n\ngo 1.25.0\n")
			writeProjectRoutingRealFile(t, filepath.Join(second, "go.mod"), "module example.com/work-second\n\ngo 1.25.0\n")
			writeProjectRoutingRealFile(t, firstFile, "package first\nvar WorkFirstSymbol = 1\n")
			writeProjectRoutingRealFile(t, secondFile, "package second\nvar WorkSecondSymbol = 2\n")
			writeProjectRoutingRealFile(t, subFile, "package sub\nvar ModuleSubdirectorySymbol = 3\n")
			workFile := filepath.Join(work, "go.work")
			writeProjectRoutingRealFile(t, workFile, "go 1.25.0\n\nuse (\n ./first\n ./second\n)\n")
			goWork := ""
			if explicit {
				goWork = workFile
			}
			client := startProjectRoutingRealGopls(t, root, first, "on-change", "resident", goWork)
			client.catalogue()
			workspace := client.tool("go_workspace", map[string]any{"project_dir": work})
			assertProjectRoutingRealText(t, workspace, workFile, "")
			assertProjectRoutingRealText(t, workspace, "example.com/work-first", "")
			assertProjectRoutingRealText(t, workspace, "example.com/work-second", "")
			assertProjectRoutingRealText(t, client.tool("go_search", map[string]any{"project_dir": work, "query": "WorkSecondSymbol"}), secondFile, firstFile)
			assertProjectRoutingRealText(t, client.tool("go_search", map[string]any{"project_dir": subdir, "query": "ModuleSubdirectorySymbol"}), subFile, "")
			assertProjectRoutingRealText(t, client.tool("go_workspace", map[string]any{"project_dir": subdir}), workFile, "")
			if explicit {
				outside := filepath.Join(root, "independent-module")
				writeProjectRoutingRealFile(t, filepath.Join(outside, "go.mod"), "module example.com/independent\n\ngo 1.25.0\n")
				writeProjectRoutingRealFile(t, filepath.Join(outside, "independent.go"), "package independent\nvar IndependentSymbol = 4\n")
				// An absolute GOWORK remains authoritative, as with manually
				// changing directories before running gopls in the same shell.
				workspace = client.tool("go_workspace", map[string]any{"project_dir": outside})
				assertProjectRoutingRealText(t, workspace, workFile, "example.com/independent")
				assertProjectRoutingRealText(t, workspace, "example.com/work-first", "")
			}
			client.peer.shutdown()
		})
	}
}

type projectRoutingRealClient struct {
	t    *testing.T
	peer *rawPeer
	root string
	id   int
}

func projectRoutingRealRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	archiveEvidence(t, root)
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func writeProjectRoutingRealFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func startProjectRoutingRealGopls(t *testing.T, root, cwd, refresh, lifecycle, goWork string) *projectRoutingRealClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	gopls := os.Getenv("GOPLS_BIN")
	if gopls == "" {
		gopls = "gopls"
	}
	gopls, err := exec.LookPath(gopls)
	if err != nil {
		t.Fatal(err)
	}
	version, err := exec.CommandContext(ctx, gopls, "version").CombinedOutput()
	if err != nil {
		t.Fatalf("gopls version: %v: %s", err, version)
	}
	requireGoplsVersion(t, version)
	t.Logf("%s; refresh=%s lifecycle=%s GOWORK=%q", bytes.TrimSpace(version), refresh, lifecycle, goWork)
	cmd := exec.CommandContext(ctx, proxyBinary(t), "--project-routing", "--refresh-mode", refresh, "--backend-lifecycle", lifecycle, "--disable-watcher", "--poll-interval", "1h", "--debounce", "1ms", "--", gopls, "mcp")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "GOWORK="+goWork, "GOENV=off", "GOFLAGS=-tags=projectrouting")
	peer := startPeer(t, cmd, filepath.Join(root, "project-routing-gopls.log"))
	peer.timeout = 95 * time.Second
	peer.roots = []map[string]string{{"uri": (&url.URL{Scheme: "file", Path: filepath.ToSlash(cwd)}).String(), "name": "unchanged client default project"}}
	client := &projectRoutingRealClient{t: t, peer: peer, root: root}
	client.call(`"initialize"`, "initialize", map[string]any{
		"protocolVersion": "2025-11-25",
		"clientInfo":      map[string]any{"name": "project-routing-acceptance", "version": "1"},
		"capabilities":    map[string]any{"roots": map[string]any{"listChanged": true}},
	})
	peer.send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	return client
}

func (c *projectRoutingRealClient) call(id, method string, params any) []byte {
	c.t.Helper()
	encoded, err := json.Marshal(params)
	if err != nil {
		c.t.Fatal(err)
	}
	raw := c.peer.call(id, method, string(encoded))
	entry, err := json.Marshal(map[string]any{"id": json.RawMessage(id), "method": method, "params": params, "response": json.RawMessage(raw)})
	if err != nil {
		c.t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(c.root, "project-routing-exchanges.jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		c.t.Fatal(err)
	}
	_, writeErr := file.Write(append(entry, '\n'))
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		c.t.Fatalf("record exchange: %v / %v", writeErr, closeErr)
	}
	var response struct {
		Error json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || len(response.Error) != 0 {
		c.t.Fatalf("%s failed: %v: %s", method, err, raw)
	}
	return raw
}

func (c *projectRoutingRealClient) tool(name string, args map[string]any) string {
	c.t.Helper()
	c.id++
	raw := c.call(fmt.Sprint(c.id), "tools/call", map[string]any{"name": name, "arguments": args})
	var response struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.Result.IsError {
		c.t.Fatalf("%s failed: %v: %s", name, err, raw)
	}
	var text strings.Builder
	for _, content := range response.Result.Content {
		text.WriteString(content.Text)
	}
	return text.String()
}

func (c *projectRoutingRealClient) catalogue() []byte {
	c.t.Helper()
	raw := c.call(`"catalogue"`, "tools/list", map[string]any{})
	var response struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]json.RawMessage `json:"properties"`
					Required   []string                   `json:"required"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || len(response.Result.Tools) == 0 {
		c.t.Fatalf("invalid tool catalogue: %v: %s", err, raw)
	}
	for _, tool := range response.Result.Tools {
		var project struct{ Type string }
		if err := json.Unmarshal(tool.InputSchema.Properties["project_dir"], &project); err != nil || project.Type != "string" {
			c.t.Fatalf("%s has no project_dir string parameter: %s", tool.Name, raw)
		}
		for _, required := range tool.InputSchema.Required {
			if required == "project_dir" {
				c.t.Fatalf("%s requires project_dir: %s", tool.Name, raw)
			}
		}
	}
	return raw
}

func assertProjectRoutingRealText(t *testing.T, text, present, absent string) {
	t.Helper()
	if present != "" && !strings.Contains(text, present) {
		t.Fatalf("missing %q in native tool result:\n%s", present, text)
	}
	if absent != "" && strings.Contains(text, absent) {
		t.Fatalf("unexpected %q in native tool result:\n%s", absent, text)
	}
}
