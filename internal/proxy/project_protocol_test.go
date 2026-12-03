package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fredgnr/gopls-mcp-proxy/internal/wire"
)

func projectTestMessage(t *testing.T, raw string) wire.Message {
	t.Helper()
	m, err := wire.ParseMessage([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestProjectCallWithoutSelectionPreservesWire(t *testing.T) {
	for _, raw := range []string{
		`{"jsonrpc":"2.0", "id":1, "method":"tools/call"}`,
		`{"jsonrpc":"2.0", "id":1, "method":"tools/call", "params":{"name":"native"}}`,
		`{"jsonrpc":"2.0", "id":1, "method":"tools/call", "params":{"name":"native", "arguments":{ "n":9007199254740993, "extension":{"project_dir":"uninterpreted"} }}}`,
		`{"jsonrpc":"2.0", "id":1, "method":"tools/list", "params":{"project_dir":"uninterpreted"}}`,
		`{"jsonrpc":"2.0", "method":"tools/call", "params":{"arguments":{"project_dir":"uninterpreted"}}}`,
	} {
		m := projectTestMessage(t, raw)
		got, dir, err := projectCall(m)
		if err != nil || dir != "" || !bytes.Equal(got.Raw, m.Raw) || got.ID.Key != m.ID.Key {
			t.Fatalf("unchanged request: got %s, dir %q, error %v", got.Raw, dir, err)
		}
	}
}

func TestProjectCallConsumesOnlyRoutingArgument(t *testing.T) {
	dir := t.TempDir()
	wantDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	pathJSON, _ := json.Marshal(dir)
	raw := fmt.Sprintf(`{"jsonrpc":"2.0", "id":9007199254740993, "method":"tools/call", "params":{"name":"native","_meta":{"future": 1e100},"arguments":{"project_dir":%s,"n":9007199254740993,"exponent":1e999,"text":"<unchanged>","nested":{"project_dir":"native-data"}}},"extension": {"opaque":true}}`, pathJSON)
	m := projectTestMessage(t, raw)
	got, selected, err := projectCall(m)
	if err != nil || selected != wantDir {
		t.Fatalf("selection %q, error %v", selected, err)
	}
	if _, leaked := wire.Get(got.Raw, "params", "arguments", "project_dir"); leaked {
		t.Fatalf("proxy argument reached backend: %s", got.Raw)
	}
	for _, path := range [][]string{{"id"}, {"params", "name"}, {"params", "_meta"}, {"extension"}, {"params", "arguments", "n"}, {"params", "arguments", "exponent"}, {"params", "arguments", "nested"}} {
		want, _ := wire.Get(m.Raw, path...)
		value, ok := wire.Get(got.Raw, path...)
		if !ok || !bytes.Equal(value, want) {
			t.Fatalf("path %v changed from %s to %s", path, want, value)
		}
	}
	if string(m.Raw) != raw || got.ID.Key != m.ID.Key || got.Method != m.Method {
		t.Fatal("source request or envelope identity changed")
	}
	var text string
	value, _ := wire.Get(got.Raw, "params", "arguments", "text")
	if json.Unmarshal(value, &text) != nil || text != "<unchanged>" {
		t.Fatalf("business string changed: %s", value)
	}
}

func TestProjectCallValidatesDirectoryAndDuplicateKeys(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "source.go")
	if err := os.WriteFile(file, []byte("package example"), 0600); err != nil {
		t.Fatal(err)
	}
	quoted := func(v string) string { raw, _ := json.Marshal(v); return string(raw) }
	for _, value := range []string{`""`, `"relative/path"`, `null`, `123`, `true`, `{}`, `[]`, quoted(file), quoted(filepath.Join(root, "missing")), `"file:///tmp/project"`} {
		t.Run(value, func(t *testing.T) {
			m := projectTestMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"native","arguments":{"project_dir":`+value+`}}}`)
			got, dir, err := projectCall(m)
			if err == nil || dir != "" || !bytes.Equal(got.Raw, m.Raw) {
				t.Fatalf("invalid value accepted: dir %q, error %v", dir, err)
			}
		})
	}
	for _, params := range []string{
		`{"arguments":{},"arguments":{"project_dir":` + quoted(root) + `}}`,
		`{"arguments":{"project_dir":` + quoted(root) + `,"project_dir":` + quoted(root) + `}}`,
		`{"arguments":{"project_dir":` + quoted(root) + `,"\u0070roject_dir":` + quoted(root) + `}}`,
		`{"arguments":{"project_dir":` + quoted(root) + `,"native":1,"native":2}}`,
	} {
		m := projectTestMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}`)
		if _, _, err := projectCall(m); err == nil || !strings.Contains(err.Error(), "duplicate key") {
			t.Fatalf("duplicate association accepted: %s, %v", params, err)
		}
	}
}

func TestProjectCallAcceptsSpacesAndCanonicalizesSymlinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "project with spaces #1")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(target)
	if err != nil {
		t.Fatal(err)
	}
	check := func(t *testing.T, dir string) {
		t.Helper()
		pathJSON, _ := json.Marshal(dir)
		m := projectTestMessage(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"native","arguments":{"project_dir":%s}}}`, pathJSON))
		got, selected, err := projectCall(m)
		if err != nil || selected != want {
			t.Fatalf("path %q selected %q, error %v", dir, selected, err)
		}
		if arguments, _ := wire.Get(got.Raw, "params", "arguments"); string(arguments) != "{}" {
			t.Fatalf("project-only arguments did not become an empty object: %s", arguments)
		}
	}
	check(t, target) // No go.mod is required: workspace roots and subdirectories are valid.
	t.Run("symlink", func(t *testing.T) {
		alias := filepath.Join(root, "alias")
		if err := os.Symlink(target, alias); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		check(t, alias)
	})
}

func TestProjectToolsPreservesNativeContractAndPagination(t *testing.T) {
	raw := []byte(`{"jsonrpc":"2.0", "id":9007199254740993, "result":{"tools":[{"name":"native","description":"Original tool","inputSchema":{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false},"outputSchema":{"type":"object","properties":{"n":{"const":9007199254740993}}},"annotations":{"readOnlyHint":true},"_meta":{"extension":1e999}},{"name":"empty","inputSchema":{"type":"object"}}],"nextCursor": "opaque cursor", "_meta": {"future":9007199254740993}}}`)
	original := bytes.Clone(raw)
	got, err := projectTools(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, original) {
		t.Fatal("frontend transformation mutated the native recovery response")
	}
	for _, path := range [][]string{{"id"}, {"result", "nextCursor"}, {"result", "_meta"}} {
		want, _ := wire.Get(raw, path...)
		value, _ := wire.Get(got, path...)
		if !bytes.Equal(value, want) {
			t.Fatalf("response field %v changed: %s versus %s", path, value, want)
		}
	}
	nativeRaw, _ := wire.Get(raw, "result", "tools")
	toolsRaw, _ := wire.Get(got, "result", "tools")
	var native, augmented []json.RawMessage
	if err := json.Unmarshal(nativeRaw, &native); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(toolsRaw, &augmented); err != nil || len(augmented) != 2 {
		t.Fatalf("augmented tools: %s, %v", toolsRaw, err)
	}
	for i := range native {
		property, ok := wire.Get(augmented[i], "inputSchema", "properties", "project_dir")
		if !ok {
			t.Fatalf("tool %d omitted project_dir", i)
		}
		if kind, _ := wire.Get(property, "type"); string(kind) != `"string"` {
			t.Fatalf("wrong project_dir schema: %s", property)
		}
		for _, path := range [][]string{{"name"}, {"description"}, {"outputSchema"}, {"annotations"}, {"_meta"}, {"inputSchema", "required"}, {"inputSchema", "additionalProperties"}, {"inputSchema", "properties", "query"}} {
			want, exists := wire.Get(native[i], path...)
			value, found := wire.Get(augmented[i], path...)
			if exists != found || !bytes.Equal(value, want) {
				t.Fatalf("tool %d native field %v changed: %s versus %s", i, path, value, want)
			}
		}
	}
}

func TestProjectToolsRejectsCollisionsAndUnsupportedSchemas(t *testing.T) {
	for _, schema := range []string{
		`null`, `false`, `{}`, `{"type":"string"}`,
		`{"type":"object","properties":{"project_dir":{"type":"number"}}}`,
		`{"type":"object","required":["project_dir"]}`,
		`{"type":"object","properties":null}`,
		`{"type":"object","properties":{},"properties":{}}`,
		`{"type":"object","required":null}`,
		`{"type":"object","required":[1]}`,
		`{"type":"object","required":[null]}`,
		`{"type":"object","$ref":"#/definitions/input"}`,
		`{"type":"object","allOf":[{"additionalProperties":false}]}`,
		`{"type":"object","patternProperties":{".*":{"type":"number"}}}`,
		`{"type":"object","propertyNames":{"pattern":"^native"}}`,
		`{"type":"object","unevaluatedProperties":false}`,
		`{"type":"object","maxProperties":0}`,
	} {
		t.Run(schema, func(t *testing.T) {
			raw := []byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"native","inputSchema":` + schema + `}]}}`)
			if got, err := projectTools(raw); err == nil || got != nil {
				t.Fatalf("unsupported schema accepted: %s, %v", got, err)
			}
		})
	}
	for _, result := range []string{`{}`, `{"tools":null}`, `{"tools":{}}`, `{"tools":[null]}`, `{"tools":[{"inputSchema":{"type":"object"}}]}`} {
		if _, err := projectTools([]byte(`{"jsonrpc":"2.0","id":1,"result":` + result + `}`)); err == nil {
			t.Fatalf("invalid tool catalog accepted: %s", result)
		}
	}
	for _, raw := range []string{
		`{"jsonrpc":"2.0", "id":1, "error":{"code":-32000,"message":"native error","data":{"n":9007199254740993}}}`,
		`{"jsonrpc":"2.0", "id":1, "result":{"tools":[]}}`,
	} {
		got, err := projectTools([]byte(raw))
		if err != nil || string(got) != raw {
			t.Fatalf("empty or error catalog changed: %s, %v", got, err)
		}
	}
}

func TestProjectRootsUsesFileURIsAndPreservesTypedID(t *testing.T) {
	id, err := wire.ParseID([]byte("9007199254740993"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ dir, uri string }{
		{"/projects/my project #1%", "file:///projects/my%20project%20%231%25"},
		{"C:/Users/name/my project", "file:///C:/Users/name/my%20project"},
		{"//server/shared project/subdir", "file://server/shared%20project/subdir"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			raw := projectRoots(id, tc.dir)
			m, err := wire.ParseMessage(raw)
			if err != nil || m.ID.Key != id.Key || !bytes.Equal(m.ID.Raw, id.Raw) {
				t.Fatalf("roots response identity: %s, %v", raw, err)
			}
			var roots []struct{ URI, Name string }
			value, ok := wire.Get(raw, "result", "roots")
			if !ok || json.Unmarshal(value, &roots) != nil || len(roots) != 1 || roots[0].URI != tc.uri || roots[0].Name != filepath.Base(tc.dir) {
				t.Fatalf("roots response: %s, want URI %s", raw, tc.uri)
			}
			parsed, err := url.Parse(roots[0].URI)
			if err != nil || parsed.Scheme != "file" {
				t.Fatalf("invalid file URI: %s, %v", roots[0].URI, err)
			}
		})
	}
}
