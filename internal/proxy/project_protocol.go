package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/fredgnr/gopls-mcp-proxy/internal/wire"
)

const projectDirArgument = "project_dir"

// projectCall consumes only the proxy-owned argument. Requests without it stay
// byte-for-byte intact; other arguments remain raw JSON rather than float64s.
func projectCall(m wire.Message) (wire.Message, string, error) {
	if m.Kind != wire.Request || m.Method != "tools/call" {
		return m, "", nil
	}
	paramsRaw, present := wire.Get(m.Raw, "params")
	if !present {
		return m, "", nil
	}
	params, err := projectObject(paramsRaw)
	if err != nil {
		return m, "", fmt.Errorf("tools/call params: %w", err)
	}
	argumentsRaw, present := params["arguments"]
	if !present {
		return m, "", nil
	}
	arguments, err := projectObject(argumentsRaw)
	if err != nil {
		return m, "", fmt.Errorf("tools/call arguments: %w", err)
	}
	value, present := arguments[projectDirArgument]
	if !present {
		return m, "", nil
	}
	var dir string
	if json.Unmarshal(value, &dir) != nil || dir == "" || !filepath.IsAbs(dir) {
		return m, "", fmt.Errorf("project_dir must be a non-empty absolute filesystem directory path")
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return m, "", fmt.Errorf("resolve project_dir: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return m, "", fmt.Errorf("inspect project_dir: %w", err)
	}
	if !info.IsDir() {
		return m, "", fmt.Errorf("project_dir must be a directory: %s", dir)
	}
	delete(arguments, projectDirArgument)
	encoded, err := json.Marshal(arguments)
	if err != nil {
		return m, "", err
	}
	raw, err := wire.Replace(m.Raw, encoded, "params", "arguments")
	if err != nil {
		return m, "", err
	}
	m.Raw = raw
	return m, filepath.Clean(dir), nil
}

// projectTools is a frontend-only view of the tool catalog. Recovery must keep
// observing the original response, so internal catalog checks compare native
// schemas with native schemas after a backend restart.
func projectTools(raw []byte) ([]byte, error) {
	m, err := wire.ParseMessage(raw)
	if err != nil || m.Kind != wire.Response {
		return nil, fmt.Errorf("project routing requires a tools/list response")
	}
	if _, failed := wire.Get(raw, "error"); failed {
		return raw, nil
	}
	resultRaw, present := wire.Get(raw, "result")
	if !present {
		return nil, fmt.Errorf("tools/list response omitted result")
	}
	result, err := projectObject(resultRaw)
	if err != nil {
		return nil, fmt.Errorf("tools/list result: %w", err)
	}
	toolsRaw, present := result["tools"]
	if !present || !bytes.HasPrefix(bytes.TrimSpace(toolsRaw), []byte("[")) {
		return nil, fmt.Errorf("tools/list result.tools must be an array")
	}
	var nativeTools []json.RawMessage
	if err := json.Unmarshal(toolsRaw, &nativeTools); err != nil {
		return nil, fmt.Errorf("tools/list result.tools: %w", err)
	}
	for i, native := range nativeTools {
		tool, err := projectObject(native)
		if err != nil {
			return nil, fmt.Errorf("tools/list tool %d: %w", i, err)
		}
		var name string
		if json.Unmarshal(tool["name"], &name) != nil || name == "" {
			return nil, fmt.Errorf("tools/list tool %d omitted its name", i)
		}
		schema, err := projectObject(tool["inputSchema"])
		if err != nil {
			return nil, fmt.Errorf("tool %q inputSchema: %w", name, err)
		}
		var schemaType string
		if json.Unmarshal(schema["type"], &schemaType) != nil || schemaType != "object" {
			return nil, fmt.Errorf("tool %q inputSchema must have type object for project routing", name)
		}
		// These keywords can constrain project_dir despite a new top-level
		// property, or change the meaning of native arguments after stripping
		// it. Gopls emits simple object schemas; reject unsupported shapes
		// instead of publishing a parameter the client cannot safely supply.
		for _, keyword := range []string{"$ref", "$dynamicRef", "allOf", "anyOf", "oneOf", "not", "if", "then", "else", "dependentSchemas", "dependencies", "dependentRequired", "patternProperties", "propertyNames", "unevaluatedProperties", "minProperties", "maxProperties", "const", "enum"} {
			if _, found := schema[keyword]; found {
				return nil, fmt.Errorf("tool %q inputSchema keyword %q is unsupported by project routing", name, keyword)
			}
		}
		properties := make(map[string]json.RawMessage)
		if nativeProperties, found := schema["properties"]; found {
			properties, err = projectObject(nativeProperties)
			if err != nil {
				return nil, fmt.Errorf("tool %q inputSchema.properties: %w", name, err)
			}
		}
		if _, collision := properties[projectDirArgument]; collision {
			return nil, fmt.Errorf("tool %q already defines the reserved project_dir argument", name)
		}
		if requiredRaw, found := schema["required"]; found {
			var required []json.RawMessage
			if !bytes.HasPrefix(bytes.TrimSpace(requiredRaw), []byte("[")) || json.Unmarshal(requiredRaw, &required) != nil {
				return nil, fmt.Errorf("tool %q inputSchema.required must be an array of strings", name)
			}
			for _, value := range required {
				var key string
				if !bytes.HasPrefix(bytes.TrimSpace(value), []byte(`"`)) || json.Unmarshal(value, &key) != nil {
					return nil, fmt.Errorf("tool %q inputSchema.required must be an array of strings", name)
				}
				if key == projectDirArgument {
					return nil, fmt.Errorf("tool %q already requires the reserved project_dir argument", name)
				}
			}
		}
		properties[projectDirArgument] = json.RawMessage(`{"type":"string","minLength":1,"description":"Optional absolute local filesystem directory for this tool call. The proxy consumes this argument and starts the backend in that project. Omit it to use the original proxy startup project; it never inherits a preceding call's project."}`)
		schema["properties"], err = json.Marshal(properties)
		if err != nil {
			return nil, err
		}
		tool["inputSchema"], err = json.Marshal(schema)
		if err != nil {
			return nil, err
		}
		nativeTools[i], err = json.Marshal(tool)
		if err != nil {
			return nil, err
		}
	}
	encoded, err := json.Marshal(nativeTools)
	if err != nil {
		return nil, err
	}
	return wire.Replace(raw, encoded, "result", "tools")
}

func projectRoots(id wire.ID, dir string) []byte {
	path := filepath.ToSlash(dir)
	// Windows extended paths and UNC shares need a URI authority, while a
	// drive letter belongs in a path beginning with slash (file:///C:/...).
	if strings.HasPrefix(path, "//?/UNC/") {
		path = "//" + strings.TrimPrefix(path, "//?/UNC/")
	} else {
		path = strings.TrimPrefix(path, "//?/")
	}
	u := url.URL{Scheme: "file", Path: path}
	if strings.HasPrefix(path, "//") {
		host, rest, _ := strings.Cut(path[2:], "/")
		u.Host, u.Path = host, "/"+rest
	} else if len(path) >= 3 && path[1] == ':' && path[2] == '/' {
		u.Path = "/" + path
	}
	response := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  struct {
			Roots []map[string]string `json:"roots"`
		} `json:"result"`
	}{JSONRPC: "2.0", ID: id.Raw}
	response.Result.Roots = []map[string]string{{"uri": u.String(), "name": filepath.Base(dir)}}
	raw, _ := json.Marshal(response)
	return raw
}

// projectObject rejects duplicate association keys before a map can silently
// replace one. Nested business payloads remain uninterpreted RawMessages.
func projectObject(raw []byte) (map[string]json.RawMessage, error) {
	if !json.Valid(raw) {
		return nil, fmt.Errorf("must be a JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, fmt.Errorf("must be a JSON object")
	}
	object := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		key := token.(string)
		if _, duplicate := object[key]; duplicate {
			return nil, fmt.Errorf("contains duplicate key %q", key)
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		object[key] = value
	}
	return object, nil
}
