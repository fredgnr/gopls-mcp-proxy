package integration

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"os"
	"strings"
	"syscall"
	"testing"
)

// Reconstructed from Codex rust-v0.163.0 (83086188ae0614bd882818ff1aa23f3194962012),
// codex-rs/codex-mcp/src/rmcp_client.rs:mcp_initialize_request_params with
// AuthElicitation enabled. The experimental map is nonempty; codex/auth-change
// itself is the empty capability marker emitted by Codex. This is not a capture
// of the original failing connection or a live Codex test.
//
//go:embed testdata/codex-0.163.0-initialize.json
var codexInitializeFixture string

var codexInitializeParams = strings.TrimSpace(codexInitializeFixture)

// Taken from the independent stdio reproduction in the 2026-10-21 incident
// report, not a capture of the user's live Codex initialize request. Keep the
// earlier source-reconstructed Codex fixture unchanged as a separate control.
//
//go:embed testdata/empty-extensions-20261021-initialize.json
var emptyExtensionsInitializeFixture string

var emptyExtensionsInitializeParams = strings.TrimSpace(emptyExtensionsInitializeFixture)

// The report's control differs only by omission of the empty extensions map.
var omittedExtensionsInitializeParams = strings.Replace(emptyExtensionsInitializeParams, `,"extensions":{}`, "", 1)

// Captured from Codex CLI 0.180.0 on a local test module after server/discover
// fell back to initialize. The marker advertises support, with no lease ID.
//
//go:embed testdata/codex-0.180.0-initialize.json
var codexLeaseInitializeFixture string

var codexLeaseInitializeParams = strings.TrimSpace(codexLeaseInitializeFixture)

// Synthetic client declarations exercise unknown names and nonempty settings,
// including a large integer. This is not a capture from a particular agent.
//
//go:embed testdata/unnegotiated-extensions-initialize.json
var unnegotiatedExtensionsInitializeFixture string

var unnegotiatedExtensionsInitializeParams = strings.TrimSpace(unnegotiatedExtensionsInitializeFixture)

func expectedGoplsVersion(t *testing.T) string {
	t.Helper()
	version := os.Getenv("GOPLS_EXPECTED_VERSION")
	if version == "" {
		version = "v0.24.0"
	}
	if version != "v0.23.0" && version != "v0.24.0" {
		t.Fatalf("unsupported GOPLS_EXPECTED_VERSION %q; use a pinned v0.23.0 or v0.24.0", version)
	}
	return "golang.org/x/tools/gopls " + version
}

func requireGoplsVersion(t *testing.T, output []byte) {
	t.Helper()
	if got, want := strings.TrimSpace(string(output)), expectedGoplsVersion(t); got != want {
		t.Fatalf("real gopls acceptance requires %s, got %s", want, got)
	}
}

func requireBackendExited(t *testing.T, pid int) {
	t.Helper()
	process, err := os.FindProcess(pid)
	if err == nil && process.Signal(syscall.Signal(0)) == nil {
		t.Errorf("backend survived replacement or cleanup: pid=%d", pid)
	}
}

func requireRecoverableInitialization(t *testing.T, logPath string) {
	t.Helper()
	logs, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(logs, []byte("RECOVERY_TOKEN_MUST_NOT_LEAK")) {
		t.Fatal("initialization eligibility log leaked an extension setting")
	}
	found := false
	for _, line := range bytes.Split(logs, []byte{'\n'}) {
		var event struct {
			Message     string `json:"msg"`
			Recoverable *bool  `json:"recoverable"`
		}
		if json.Unmarshal(line, &event) == nil && event.Message == "initialization recovery eligibility" {
			if event.Recoverable == nil || !*event.Recoverable {
				t.Fatalf("recoverable initialization rejected: %s", line)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("missing initialization recovery eligibility evidence: %s", logs)
	}
}
