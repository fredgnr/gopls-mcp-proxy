package proxy

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fredgnr/gopls-mcp-proxy/internal/wire"
)

func TestRecoveryUnchangedDirectoryDoesNotNotify(t *testing.T) {
	for _, revision := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		t.Run(revision, func(t *testing.T) {
			r, initial := recoverySession(t, revision, `{"tools":{"listChanged":true}}`)
			request := recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
			response := recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"go_diagnostics","inputSchema":{"type":"object","properties":{"files":{"type":"array","items":{"type":"string"}}}}}]}}`)
			r.ObserveResponse(request, response)
			checks, notifications := 0, 0
			err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
				switch recoveryMessage(t, string(raw)).Method {
				case "initialize":
					return initial, nil
				case "tools/list":
					checks++
					return response.Raw, nil
				default:
					t.Fatalf("unexpected recovery request: %s", raw)
					return nil, nil
				}
			}, recoveryNoSend, func([]byte) error { notifications++; return nil })
			if err != nil || checks != 1 || notifications != 0 {
				t.Fatalf("unchanged catalog: checks=%d notifications=%d error=%v; want one comparison and no invalidation", checks, notifications, err)
			}
		})
	}
}

func TestRecoveryDirectoryNotificationComparesFullContract(t *testing.T) {
	original := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"go_diagnostics","description":"original description","inputSchema":{"type":"object","properties":{"file":{"type":"string"}}},"outputSchema":{"type":"object","properties":{"ok":{"type":"boolean"}}},"annotations":{"readOnlyHint":true},"execution":{"taskSupport":"forbidden"},"future":{"sequence":9007199254740993}}],"extension":null},"opaqueEnvelope":false}`
	for _, tc := range []struct {
		name, old, replacement string
		changed                bool
	}{
		{"json-object-order", `"inputSchema":{"type":"object","properties":{"file":{"type":"string"}}}`, `"inputSchema" : { "properties" : { "file" : { "type" : "string" } }, "type" : "object" }`, false},
		{"description", "original description", "updated description", true},
		{"input-schema", `"file":{"type":"string"}`, `"file":{"type":"integer"}`, true},
		{"output-schema", `"ok":{"type":"boolean"}`, `"ok":{"type":"string"}`, true},
		{"annotation", `"readOnlyHint":true`, `"readOnlyHint":false`, true},
		{"execution", `"taskSupport":"forbidden"`, `"taskSupport":"optional"`, true},
		{"unknown-tool-field-large-number", "9007199254740993", "9007199254740992", true},
		{"unknown-result-field", `"extension":null`, `"extension":false`, true},
		{"unknown-envelope-field", `"opaqueEnvelope":false`, `"opaqueEnvelope":true`, true},
		{"tool-removal", original, `{"jsonrpc":"2.0","id":1,"result":{"tools":[],"extension":null},"opaqueEnvelope":false}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, initial := recoverySession(t, "2025-11-25", `{"tools":{"listChanged":true}}`)
			r.ObserveResponse(recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), recoveryMessage(t, original))
			candidate := strings.Replace(original, tc.old, tc.replacement, 1)
			checks, notifications := 0, 0
			err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
				if recoveryMessage(t, string(raw)).Method == "initialize" {
					return initial, nil
				}
				checks++
				return []byte(candidate), nil
			}, recoveryNoSend, func(raw []byte) error {
				if recoveryMessage(t, string(raw)).Method != "notifications/tools/list_changed" {
					t.Fatalf("unexpected notification: %s", raw)
				}
				notifications++
				return nil
			})
			wantNotifications := 0
			if tc.changed {
				wantNotifications = 1
			}
			if err != nil || checks != 1 || notifications != wantNotifications {
				t.Fatalf("checks=%d notifications=%d want=%d error=%v", checks, notifications, wantNotifications, err)
			}
		})
	}
}

func TestRecoveryNotificationBaselineRequiresClientDelivery(t *testing.T) {
	r, initial := recoverySession(t, "2025-11-25", `{"tools":{"listChanged":true}}`)
	request := recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	original := recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"old"}]}}`)
	changed := recoveryMessage(t, `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"new"}]}}`)
	r.ObserveResponse(request, original)
	for generation, wantNotices := range []int{1, 1, 0} {
		if generation == 2 {
			// A hidden recovery comparison cannot stand in for this actual
			// frontend enumeration, even when notification delivery succeeded.
			r.ObserveResponse(request, changed)
		}
		notices := 0
		err := r.Clone().Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
			if recoveryMessage(t, string(raw)).Method == "initialize" {
				return initial, nil
			}
			return changed.Raw, nil
		}, recoveryNoSend, func([]byte) error { notices++; return nil })
		if err != nil || notices != wantNotices {
			t.Fatalf("generation=%d notices=%d want=%d error=%v", generation, notices, wantNotices, err)
		}
	}
}

func TestRecoveryDirectoryNotificationChecksEveryPageWithNewCursors(t *testing.T) {
	first := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"first","description":"unchanged"}],"nextCursor":"OLD"}}`
	last := `{"jsonrpc":"2.0","id":2,"result":{"tools":[{"name":"second","description":"unchanged"}]}}`
	for _, tc := range []struct {
		name, first, last string
		checks, notices   int
	}{
		{"same", strings.Replace(first, "OLD", "NEW", 1), last, 2, 0},
		{"last-page-changed", strings.Replace(first, "OLD", "NEW", 1), strings.Replace(last, "unchanged", "changed", 1), 2, 1},
		{"lost-page", strings.Replace(first, `,"nextCursor":"OLD"`, "", 1), "", 1, 1},
		{"invalid-cursor", strings.Replace(first, `"OLD"`, "null", 1), "", 1, 1},
		{"repeated-cursor", strings.Replace(first, "OLD", "NEW", 1), strings.Replace(last, `}]}}`, `}],"nextCursor":"NEW"}}`, 1), 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, initial := recoverySession(t, "2025-11-25", `{"tools":{"listChanged":true}}`)
			// Keep request extensions across pagination. Only cursor and private
			// request IDs may change during the hidden comparison.
			r.ObserveResponse(recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"filter":"observed"}}`), recoveryMessage(t, first))
			r.ObserveResponse(recoveryMessage(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"cursor":"OLD","filter":"observed"}}`), recoveryMessage(t, last))
			checks, notices := 0, 0
			err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
				if recoveryMessage(t, string(raw)).Method == "initialize" {
					return initial, nil
				}
				checks++
				if filter, _ := recoveryString(raw, "params", "filter"); filter != "observed" {
					t.Fatalf("lost original directory context: %s", raw)
				}
				if checks == 1 {
					if _, exists := wire.Get(raw, "params", "cursor"); exists {
						t.Fatalf("first page retained an old cursor: %s", raw)
					}
					return []byte(tc.first), nil
				}
				if checks != 2 {
					t.Fatalf("unexpected extra directory page: %s", raw)
				}
				if cursor, _ := recoveryString(raw, "params", "cursor"); cursor != "NEW" {
					t.Fatalf("continuation did not use candidate cursor: %s", raw)
				}
				return []byte(tc.last), nil
			}, recoveryNoSend, func([]byte) error { notices++; return nil })
			if err != nil || checks != tc.checks || notices != tc.notices {
				t.Fatalf("checks=%d want=%d notices=%d want=%d error=%v", checks, tc.checks, notices, tc.notices, err)
			}
		})
	}
}

func TestRecoveryUncomparableObservedDirectoryStillNotifies(t *testing.T) {
	for _, invalid := range []bool{false, true} {
		t.Run(fmt.Sprintf("invalid=%t", invalid), func(t *testing.T) {
			r, initial := recoverySession(t, "2025-11-25", `{"tools":{"listChanged":true}}`)
			r.ObserveResponse(recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"result":{"tools":[],"nextCursor":"A"}}`))
			if invalid {
				r.ObserveResponse(recoveryMessage(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"cursor":"unobserved"}}`), recoveryMessage(t, `{"jsonrpc":"2.0","id":2,"result":{"tools":[]}}`))
			}
			notices := 0
			err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
				if recoveryMessage(t, string(raw)).Method != "initialize" {
					t.Fatalf("partial or invalid historical view was replaced by a new enumeration: %s", raw)
				}
				return initial, nil
			}, recoveryNoSend, func([]byte) error { notices++; return nil })
			if err != nil || notices != 1 {
				t.Fatalf("notices=%d error=%v", notices, err)
			}
		})
	}
}

func TestRecoveryDirectoryComparisonFailureDoesNotNotify(t *testing.T) {
	for _, failure := range []string{"transport", "cancelled", "rpc-error", "invalid-response"} {
		t.Run(failure, func(t *testing.T) {
			r, initial := recoverySession(t, "2025-11-25", `{"tools":{"listChanged":true}}`)
			r.ObserveResponse(recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`), recoveryMessage(t, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`))
			checks, notices := 0, 0
			err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
				if recoveryMessage(t, string(raw)).Method == "initialize" {
					return initial, nil
				}
				checks++
				switch failure {
				case "transport":
					return nil, errors.New("candidate exited")
				case "cancelled":
					return nil, context.Canceled
				case "rpc-error":
					return []byte(`{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"enumeration failed"}}`), nil
				default:
					return []byte(`{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`), nil
				}
			}, recoveryNoSend, func([]byte) error { notices++; return nil })
			if err == nil || checks != 1 || notices != 0 {
				t.Fatalf("failed candidate accepted or invalidated client: checks=%d notices=%d error=%v", checks, notices, err)
			}
		})
	}
}

func TestRecoveryDirectoryNotificationsAreSelectiveAndCoalesced(t *testing.T) {
	r, initial := recoverySession(t, "2025-11-25", `{"tools":{"listChanged":true},"prompts":{"listChanged":true},"resources":{"listChanged":true}}`)
	originals := map[string]string{
		"tools/list":               `{"tools":[{"name":"same"}]}`,
		"prompts/list":             `{"prompts":[{"name":"same"}]}`,
		"resources/list":           `{"resources":[{"uri":"file:///old"}]}`,
		"resources/templates/list": `{"resourceTemplates":[{"uriTemplate":"file:///old/{name}"}]}`,
	}
	for method, result := range originals {
		r.ObserveResponse(recoveryMessage(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q}`, method)), recoveryMessage(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, result)))
	}
	var notices []string
	checks := 0
	err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
		method := recoveryMessage(t, string(raw)).Method
		if method == "initialize" {
			return initial, nil
		}
		checks++
		result, exists := originals[method]
		if !exists {
			t.Fatalf("unexpected enumeration: %s", raw)
		}
		result = strings.ReplaceAll(result, "file:///old", "file:///new")
		return []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":%s}`, result)), nil
	}, recoveryNoSend, func(raw []byte) error {
		notices = append(notices, recoveryMessage(t, string(raw)).Method)
		return nil
	})
	if err != nil || checks != 4 || !reflect.DeepEqual(notices, []string{"notifications/resources/list_changed"}) {
		t.Fatalf("checks=%d notices=%v error=%v", checks, notices, err)
	}
}

func TestRecoveryDirectoryDuplicateKeysCannotProveEquality(t *testing.T) {
	original := `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"go_diagnostics","inputSchema":{"type":"object"},"future":{"flag":true}}],"extension":true}}`
	for _, duplicate := range []struct{ name, old, replacement string }{
		{"tool-input-schema", `"inputSchema":{"type":"object"}`, `"inputSchema":{"type":"array"},"inputSchema":{"type":"object"}`},
		{"nested-extension", `"future":{"flag":true}`, `"future":{"flag":false,"flag":true}`},
		{"result-extension", `"extension":true`, `"extension":false,"extension":true`},
	} {
		for _, profile := range []string{"list-changed", "no-notification", "modern"} {
			for _, side := range []string{"candidate", "observed"} {
				t.Run(duplicate.name+"/"+profile+"/"+side, func(t *testing.T) {
					var r *Recovery
					var initial []byte
					request := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
					if profile == "modern" {
						r = &Recovery{}
						request = `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`
						r.ObserveRequest(recoveryMessage(t, request))
					} else {
						capabilities := `{"tools":{}}`
						if profile == "list-changed" {
							capabilities = `{"tools":{"listChanged":true}}`
						}
						r, initial = recoverySession(t, "2025-11-25", capabilities)
					}
					ambiguous := strings.Replace(original, duplicate.old, duplicate.replacement, 1)
					observed, candidate := original, ambiguous
					if side == "observed" {
						observed, candidate = ambiguous, original
					}
					r.ObserveResponse(recoveryMessage(t, request), recoveryMessage(t, observed))
					checks, notices := 0, 0
					err := r.Recover(context.Background(), func(_ context.Context, raw []byte) ([]byte, error) {
						if recoveryMessage(t, string(raw)).Method == "initialize" {
							if profile == "modern" {
								t.Fatal("modern recovery synthesized initialization")
							}
							return initial, nil
						}
						checks++
						return []byte(candidate), nil
					}, recoveryNoSend, func([]byte) error { notices++; return nil })
					wantChecks := 1
					if side == "observed" {
						wantChecks = 0
					}
					if checks != wantChecks {
						t.Fatalf("checks=%d want=%d", checks, wantChecks)
					}
					if profile == "list-changed" {
						if err != nil || notices != 1 {
							t.Fatalf("ambiguous directory did not invalidate: notices=%d error=%v", notices, err)
						}
					} else if !errors.Is(err, ErrReconnectRequired) || notices != 0 {
						t.Fatalf("ambiguous directory was accepted without a legal notification: notices=%d error=%v", notices, err)
					}
				})
			}
		}
	}
}
