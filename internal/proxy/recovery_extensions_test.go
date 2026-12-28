package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/fredgnr/gopls-mcp-proxy/internal/wire"
)

func TestRecoveryExtensionsPreserveReportedCapabilities(t *testing.T) {
	for _, versions := range []struct{ requested, negotiated string }{
		{"2024-11-05", "2024-11-05"},
		{"2025-03-26", "2025-03-26"},
		{"2025-06-18", "2025-06-18"},
		{"2025-11-25", "2025-06-18"},
		{"2025-11-25", "2025-11-25"},
	} {
		for _, extensions := range []struct{ name, client, server string }{
			{"omitted", "", ""},
			{"empty-client", `, "extensions" : { }`, ""},
			{"empty-server", "", `, "extensions" : { }`},
			{"empty-both", `, "extensions" : { }`, `, "extensions" : { }`},
			{"lease", `, "extensions" : { "codex/connection-lease" : { } }`, ""},
			{"unknown-client", `, "extensions" : { "vendor/future" : { } }`, ""},
			{"unknown-server", "", `, "extensions" : { "vendor/future" : { } }`},
			{"client-settings", `, "extensions" : { "vendor/future" : { "version" : 2, "threshold" : 1.00, "options" : { "enabled" : true, "values" : [null, "opaque"] } } }`, ""},
			{"server-settings", "", `, "extensions" : { "vendor/future" : { "version" : 2, "options" : { "enabled" : true } } }`},
			{"mixed-client", `, "extensions" : { "codex/connection-lease" : { }, "vendor/future" : { "version" : 2 }, "codex/auth-change" : { "mode" : "static" } }`, ""},
			{"disjoint", `, "extensions" : { "vendor/client" : { "version" : 2 }, "codex/connection-lease" : { } }`, `, "extensions" : { "vendor/server" : { "version" : 3 } }`},
		} {
			t.Run(versions.requested+"/"+versions.negotiated+"/"+extensions.name, func(t *testing.T) {
				// The extension names and nested settings remain opaque. Only
				// the absence of peer support makes these declarations eligible.
				request := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"clientInfo":{"name":"gopls-readonly-verification","version":"1.0"},"capabilities":{"experimental":{"codex/auth-change":{}}%s}}}`, versions.requested, extensions.client))
				response := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":%q,"serverInfo":{"name":"gopls","version":"v0.24.0"},"capabilities":{"tools":{}%s}}}`, versions.negotiated, extensions.server))
				initialized := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
				r := &Recovery{}
				r.ObserveResponse(recoveryMessage(t, string(request)), recoveryMessage(t, string(response)))
				if d, exists := r.InitializationDiagnostic(); !exists || d.Reason != "" || d.RequestedVersion != versions.requested || d.NegotiatedVersion != versions.negotiated {
					t.Fatalf("reported initialization is not recoverable: %+v, exists=%v", d, exists)
				}
				r.ObserveRequest(recoveryMessage(t, string(initialized)))
				expected, err := wire.Replace(request, mustRecoveryJSON(versions.negotiated), "params", "protocolVersion")
				if err != nil {
					t.Fatal(err)
				}
				expectedParams, _ := wire.Get(expected, "params")
				for generation := 2; generation <= 4; generation++ {
					// Replacements use a clone of the confirmed session ledger.
					candidate := r.Clone()
					exchanges, sends := 0, 0
					err := candidate.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
						exchanges++
						params, _ := wire.Get(raw, "params")
						if recoveryMessage(t, string(raw)).Method != "initialize" || !bytes.Equal(params, expectedParams) {
							t.Fatalf("generation %d changed initialization bytes: %s", generation, raw)
						}
						return response, nil
					}, func(_ context.Context, raw []byte) error {
						sends++
						if !bytes.Equal(raw, initialized) {
							t.Fatalf("generation %d changed initialized notification: %s", generation, raw)
						}
						return nil
					}, func([]byte) error {
						t.Fatal("initialization recovery leaked a frontend notification")
						return nil
					})
					if err != nil || exchanges != 1 || sends != 1 {
						t.Fatalf("generation %d: exchanges=%d sends=%d error=%v", generation, exchanges, sends, err)
					}
					if !bytes.Equal(r.initRequest, request) || !bytes.Equal(candidate.initRequest, request) {
						t.Fatal("recovery rewrote the saved original initialization")
					}
				}
			})
		}
	}
}

func TestRecoveryExtensionsRejectSharedDeclarations(t *testing.T) {
	for _, revision := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		for _, tc := range []struct{ name, client, server, key string }{
			{"empty-settings", `{"vendor/shared":{}}`, `{"vendor/shared":{}}`, "vendor/shared"},
			{"different-settings", `{"vendor/shared":{"version":1}}`, `{"vendor/shared":{"version":2}}`, "vendor/shared"},
			{"mixed-declarations", `{"z/shared":{},"vendor/client":{},"a/shared":{}}`, `{"vendor/server":{},"z/shared":{},"a/shared":{}}`, "a/shared"},
			{"codex-lease", `{"codex/connection-lease":{}}`, `{"codex/connection-lease":{}}`, "codex/connection-lease"},
		} {
			t.Run(revision+"/"+tc.name, func(t *testing.T) {
				// Matching declarations are not proof of activation or compatible
				// settings, but the proxy cannot assume their recovery is safe.
				request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q,"capabilities":{"extensions":%s}}}`, revision, tc.client)
				response := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":%q,"capabilities":{"extensions":%s}}}`, revision, tc.server)
				r := &Recovery{}
				r.ObserveResponse(recoveryMessage(t, request), recoveryMessage(t, response))
				r.ObserveRequest(recoveryMessage(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`))
				d, exists := r.InitializationDiagnostic()
				path := fmt.Sprintf("result.capabilities.extensions[%q]", tc.key)
				if !exists || d.Side != "server" || d.Path != path || d.Reason != "unsupported_extension_recovery" || d.ActualType != "object" || d.NegotiatedVersion != revision {
					t.Fatalf("unexpected shared-extension diagnostic: %+v, exists=%v", d, exists)
				}
				// A failed preflight must not attempt initialization or replay a
				// vendor method to recreate state it does not understand.
				if err := r.Recover(context.Background(), nil, nil, nil); !errors.Is(err, ErrReconnectRequired) {
					t.Fatalf("shared unknown extension recovered: %v", err)
				}
			})
		}
	}
}

func TestRecoveryExtensionsRejectInvalidShapes(t *testing.T) {
	for _, side := range []struct{ name, field string }{{"client", "params"}, {"server", "result"}} {
		for _, tc := range []struct{ name, value, path, reason, actualType string }{
			{"null-map", `null`, ".capabilities.extensions", "invalid_type", "null"},
			{"array-map", `[]`, ".capabilities.extensions", "invalid_type", "array"},
			{"boolean-map", `false`, ".capabilities.extensions", "invalid_type", "boolean"},
			{"string-map", `"opaque"`, ".capabilities.extensions", "invalid_type", "string"},
			{"number-map", `0`, ".capabilities.extensions", "invalid_type", "number"},
			{"null-settings", `{"vendor/future":null}`, `.capabilities.extensions["vendor/future"]`, "invalid_type", "null"},
			{"array-settings", `{"vendor/future":[]}`, `.capabilities.extensions["vendor/future"]`, "invalid_type", "array"},
			{"boolean-settings", `{"vendor/future":false}`, `.capabilities.extensions["vendor/future"]`, "invalid_type", "boolean"},
			{"string-settings", `{"vendor/future":"opaque"}`, `.capabilities.extensions["vendor/future"]`, "invalid_type", "string"},
			{"number-settings", `{"vendor/future":0}`, `.capabilities.extensions["vendor/future"]`, "invalid_type", "number"},
			{"duplicate-lease", `{"codex/connection-lease":{"leaseId":"opaque"},"codex/connection-lease":{}}`, "", "duplicate_key", "object"},
			{"duplicate-unknown", `{"vendor/future":{"version":1},"vendor/future":{}}`, "", "duplicate_key", "object"},
			{"duplicate-nested-setting", `{"vendor/future":{"options":{"version":1,"version":2}}}`, "", "duplicate_key", "object"},
		} {
			t.Run(side.name+"/"+tc.name, func(t *testing.T) {
				clientCaps, serverCaps := `{}`, `{}`
				if side.name == "client" {
					clientCaps = `{"extensions":` + tc.value + `}`
				} else {
					serverCaps = `{"extensions":` + tc.value + `}`
				}
				request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":%s}}`, clientCaps)
				response := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":%s}}`, serverCaps)
				r := &Recovery{}
				r.ObserveResponse(recoveryMessage(t, request), recoveryMessage(t, response))
				r.ObserveRequest(recoveryMessage(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`))
				d, exists := r.InitializationDiagnostic()
				if !exists || d.Side != side.name || d.Path != side.field+tc.path || d.Reason != tc.reason || d.ActualType != tc.actualType {
					t.Fatalf("unexpected invalid-extension diagnostic: %+v, exists=%v", d, exists)
				}
				if err := r.Recover(context.Background(), nil, nil, nil); !errors.Is(err, ErrReconnectRequired) {
					t.Fatalf("invalid extension recovered: %v", err)
				}
			})
		}
	}
}

func TestRecoveryExtensionsRejectReplacementChanges(t *testing.T) {
	for _, tc := range []struct{ name, client, initial, replacement string }{
		{"lease-support-added", `{"extensions":{"codex/connection-lease":{}}}`, `{}`, `{"extensions":{"codex/connection-lease":{}}}`},
		{"unknown-support-added", `{"extensions":{"vendor/future":{"version":1}}}`, `{}`, `{"extensions":{"vendor/future":{"version":1}}}`},
		{"disjoint-support-added", `{"extensions":{"vendor/client":{}}}`, `{}`, `{"extensions":{"vendor/server":{}}}`},
		{"server-settings-changed", `{"extensions":{"vendor/client":{}}}`, `{"extensions":{"vendor/server":{"version":1}}}`, `{"extensions":{"vendor/server":{"version":2}}}`},
		{"server-extension-removed", `{}`, `{"extensions":{"vendor/server":{}}}`, `{}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":%s}}`, tc.client)
			initial := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":%s}}`, tc.initial)
			replacement := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18","capabilities":%s}}`, tc.replacement)
			r := &Recovery{}
			r.ObserveResponse(recoveryMessage(t, request), recoveryMessage(t, initial))
			r.ObserveRequest(recoveryMessage(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`))
			if err := r.Preflight(); err != nil {
				t.Fatal(err)
			}
			exchanges := 0
			err := r.Recover(context.Background(), func(context.Context, []byte) ([]byte, error) {
				exchanges++
				return []byte(replacement), nil
			}, func(context.Context, []byte) error {
				t.Fatal("initialized sent after replacement changed extension declarations")
				return nil
			}, recoveryNoNotify)
			if !errors.Is(err, ErrReconnectRequired) || exchanges != 1 {
				t.Fatalf("replacement changed extensions: exchanges=%d error=%v", exchanges, err)
			}
		})
	}
}
