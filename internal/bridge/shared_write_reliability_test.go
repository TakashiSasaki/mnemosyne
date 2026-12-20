package bridge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func startReliabilityBridge(t *testing.T, sf *sqliteSharedFixture, unify bool) (*Bridge, *httptest.Server, *bytes.Buffer) {
	t.Helper()
	var logBuf bytes.Buffer
	sharedDB := sf.sharedDBPath
	if unify {
		sharedDB = ""
	}
	b, err := New(context.Background(), Config{
		BackendURL:           sf.server.URL + "/mcp",
		Version:              "0.2.0+test",
		RequestTimeout:       2 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(&logBuf, nil)),
		DefaultAuthor:        "agy",
		SharedDBPath:         sharedDB,
		SharedKeysDBPath:     sf.keysDBPath,
		UnifySharedToDefault: unify,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)
	return b, s, &logBuf
}

func rawTextToolResult(text string, isErr bool) map[string]any {
	return map[string]any{
		"isError": isErr,
		"content": []any{map[string]any{"type": "text", "text": text}},
	}
}

func jsonTextToolResult(payload map[string]any, isErr bool) map[string]any {
	return rawTextToolResult(mustJSON(payload), isErr)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func callSharedRemember(t *testing.T, url string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	return callToolWithStatus(t, url, "mnemosyne_shared_remember", args, "codex")
}

func fixtureCounts(sf *sqliteSharedFixture) (writes int, forgets []string) {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return sf.writeCalls, append([]string(nil), sf.forgetCalls...)
}

func TestSharedRememberValidationBothModesKeyedAndKeyless(t *testing.T) {
	for _, unify := range []bool{false, true} {
		modeName, validStatus, wrongModeStatus, filteredStatus := "non_unified", "stored_shared", "stored", "filtered_shared"
		if unify {
			modeName, validStatus, wrongModeStatus, filteredStatus = "unified", "stored", "stored_shared", "filtered"
		}

		t.Run(modeName, func(t *testing.T) {
			sf := newSQLiteSharedFixture(t)
			_, s, logBuf := startReliabilityBridge(t, sf, unify)

			unrelatedOut, unrelatedErr := callSharedRemember(t, s.URL, map[string]any{
				"key":     "unrelated:slot",
				"content": "Unrelated rule stays untouched",
			})
			if unrelatedErr || unrelatedOut["stored"] != true {
				t.Fatalf("seed unrelated slot failed: isErr=%v out=%#v", unrelatedErr, unrelatedOut)
			}
			unrelatedID := unrelatedOut["memory_id"].(string)

			// Valid non-sf_ ID and valid consistent structuredContent must be accepted.
			for _, okCase := range []struct {
				name   string
				result map[string]any
				wantID string
			}{
				{
					name:   "arbitrary_id_shape",
					result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "custom-uuid-shape-999"}, false),
					wantID: "custom-uuid-shape-999",
				},
				{
					name: "consistent_structured_content",
					result: map[string]any{
						"isError":           false,
						"content":           []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "consistent-struct-1"})}},
						"structuredContent": map[string]any{"status": validStatus, "memory_id": "consistent-struct-1"},
					},
					wantID: "consistent-struct-1",
				},
			} {
				sf.setCustomResult(okCase.result, true)
				out, isErr := callSharedRemember(t, s.URL, map[string]any{"content": "Positive " + okCase.name})
				if isErr || out["stored"] != true || out["memory_id"] != okCase.wantID {
					t.Fatalf("%s rejected: isErr=%v out=%#v", okCase.name, isErr, out)
				}
			}

			type negCase struct {
				name       string
				result     map[string]any
				wantCode   string // default: BACKEND_OUTCOME_UNKNOWN
				wantStatus string // default: error
				secretLeak string
			}

			cases := []negCase{
				{name: "filtered_mode_status", result: jsonTextToolResult(map[string]any{"status": filteredStatus, "kind": "meta"}, false), wantCode: "WRITE_POLICY_FILTERED", wantStatus: "filtered_shared"},
				{name: "filtered_other_status", result: jsonTextToolResult(map[string]any{"status": "filtered_shared"}, false), wantCode: "WRITE_POLICY_FILTERED", wantStatus: "filtered_shared"},
				{name: "filtered_override_attempt", result: jsonTextToolResult(map[string]any{"status": filteredStatus, "ok": true, "stored": true, "error_code": "OVERRIDE", "secret_debug": "SECRET_DEBUG_XYZ"}, false), secretLeak: "SECRET_DEBUG_XYZ"},
				{name: "mcp_exception_isError_true", result: jsonTextToolResult(map[string]any{"status": "error", "message": "PRIVATE_BACKEND_EXCEPTION_123"}, true), secretLeak: "PRIVATE_BACKEND_EXCEPTION_123"},
				{name: "isError_true_plain_text", result: rawTextToolResult("PRIVATE_TRACEBACK_PLAIN_456", true), secretLeak: "PRIVATE_TRACEBACK_PLAIN_456"},
				{name: "isError_true_with_stored_payload", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "fake_id"}, true)},
				{name: "legitimate_validation_error", result: jsonTextToolResult(map[string]any{"error": "raw conversation content is not allowed in shared memory"}, false), wantCode: "RAW_CONVERSATION_NOT_ALLOWED"},
				{name: "legitimate_error_override_attempt", result: jsonTextToolResult(map[string]any{"error": "raw conversation content is not allowed in shared memory", "ok": true, "stored": true, "status": validStatus, "error_code": "OVERRIDE"}, false)},
				{name: "unknown_backend_error_not_leaked", result: jsonTextToolResult(map[string]any{"error": "sqlite3.OperationalError: /secret/db/path"}, false), secretLeak: "/secret/db/path"},
				{name: "empty_memory_id", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": ""}, false)},
				{name: "whitespace_memory_id", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "   \t"}, false)},
				{name: "space_padded_memory_id", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": " m1 "}, false)},
				{name: "missing_memory_id", result: jsonTextToolResult(map[string]any{"status": validStatus}, false)},
				{name: "null_memory_id", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": nil}, false)},
				{name: "non_string_memory_id", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": 12345}, false)},
				{name: "wrong_mode_status", result: jsonTextToolResult(map[string]any{"status": wrongModeStatus, "memory_id": "m1"}, false)},
				{name: "unexpected_status_type", result: jsonTextToolResult(map[string]any{"status": 42, "memory_id": "m1"}, false)},
				{name: "null_status", result: jsonTextToolResult(map[string]any{"status": nil, "memory_id": "m1"}, false)},
				{name: "trailing_junk_after_json", result: rawTextToolResult(mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})+" trailing", false)},
				{name: "trailing_second_json_object", result: rawTextToolResult(mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})+`{"extra":1}`, false)},
				{name: "non_json_isError_false", result: rawTextToolResult("not json", false)},
				{name: "json_array_isError_false", result: rawTextToolResult(`["stored"]`, false)},
				{name: "empty_content_list", result: map[string]any{"isError": false, "content": []any{}}},
				{name: "multi_content_list", result: map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})}, map[string]any{"type": "text", "text": "extra"}}}},
				{name: "contradictory_ok_false", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "ok": false}, false)},
				{name: "contradictory_stored_false", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "stored": false}, false)},
				{name: "contradictory_ok_wrong_type", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "ok": "true"}, false)},
				{name: "null_ok", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "ok": nil}, false)},
				{name: "null_stored", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "stored": nil}, false)},
				{name: "contradictory_error_non_string", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "error": true}, false)},
				{name: "null_error", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "error": nil}, false)},
				{name: "non_string_error_code", result: jsonTextToolResult(map[string]any{"status": validStatus, "memory_id": "m1", "error_code": 500}, false)},
				{name: "invalid_structured_content_array", result: map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})}}, "structuredContent": []any{"bad"}}},
				{name: "invalid_structured_content_null", result: map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})}}, "structuredContent": nil}},
				{name: "invalid_structured_content_string", result: map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})}}, "structuredContent": "bad"}},
				{name: "inconsistent_structured_content_memory_id", result: map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})}}, "structuredContent": map[string]any{"status": validStatus, "memory_id": "m2"}}},
				{name: "inconsistent_structured_content_status", result: map[string]any{"isError": false, "content": []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": validStatus, "memory_id": "m1"})}}, "structuredContent": map[string]any{"status": filteredStatus, "memory_id": "m1"}}},
			}

			const keyName = "policy:reliability:test"
			v1Out, v1Err := callSharedRemember(t, s.URL, map[string]any{"key": keyName, "content": "Initial valid v1 body", "kind": "meta"})
			if v1Err || v1Out["stored"] != true || v1Out["version"] != float64(1) {
				t.Fatalf("seed keyed v1 failed: isErr=%v out=%#v", v1Err, v1Out)
			}
			v1ID := v1Out["memory_id"].(string)

			for _, pathMode := range []string{"keyless", "keyed"} {
				for _, tc := range cases {
					t.Run(pathMode+"/"+tc.name, func(t *testing.T) {
						wantCode, wantStatus := tc.wantCode, tc.wantStatus
						if wantCode == "" {
							wantCode = "BACKEND_OUTCOME_UNKNOWN"
						}
						if wantStatus == "" {
							wantStatus = "error"
						}
						sf.resetCounters()
						logBuf.Reset()
						sf.setCustomResult(tc.result, true)

						args := map[string]any{"content": "Updated v2 attempt " + tc.name, "kind": "meta"}
						if pathMode == "keyed" {
							args["key"] = keyName
						}
						out, isErr := callSharedRemember(t, s.URL, args)
						if !isErr || out["ok"] != false || out["stored"] != false || out["error_code"] != wantCode || out["status"] != wantStatus {
							t.Fatalf("unexpected rejection: isErr=%v out=%#v (want code=%s status=%s)", isErr, out, wantCode, wantStatus)
						}
						if tc.secretLeak != "" && (strings.Contains(mustJSON(out), tc.secretLeak) || strings.Contains(logBuf.String(), tc.secretLeak)) {
							t.Fatalf("private backend payload leaked")
						}
						writes, forgets := fixtureCounts(sf)
						if writes != 1 || len(forgets) != 0 {
							t.Fatalf("expected writes=1 forgets=0, got writes=%d forgets=%v", writes, forgets)
						}
						getOut, getErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": keyName, "include_history": true}, "codex")
						if getErr || getOut["memory_id"] != v1ID || getOut["version"] != float64(1) || len(getOut["history"].([]any)) != 1 {
							t.Fatalf("keyed v1 corrupted: isErr=%v out=%#v", getErr, getOut)
						}
					})
				}
			}

			unrel, unrelErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": "unrelated:slot"}, "codex")
			if unrelErr || unrel["memory_id"] != unrelatedID || unrel["version"] != float64(1) {
				t.Fatalf("unrelated slot mutated: isErr=%v out=%#v", unrelErr, unrel)
			}
		})
	}
}

func TestSharedRememberRPCErrorOutcomeAndPreservedV1(t *testing.T) {
	for _, unify := range []bool{false, true} {
		mode := map[bool]string{false: "non_unified", true: "unified"}[unify]
		t.Run(mode, func(t *testing.T) {
			sf := newSQLiteSharedFixture(t)
			_, s, logBuf := startReliabilityBridge(t, sf, unify)

			v1Out, v1Err := callSharedRemember(t, s.URL, map[string]any{"key": "rpc:key", "content": "Initial v1 before rpc error"})
			if v1Err || v1Out["stored"] != true {
				t.Fatalf("seed v1 failed: %#v", v1Out)
			}
			v1ID := v1Out["memory_id"].(string)

			for _, pathMode := range []string{"keyless", "keyed"} {
				sf.resetCounters()
				logBuf.Reset()
				sf.setCustomRPCError(-32001, "rpc backend error", true)
				args := map[string]any{"content": "Attempt during rpc error"}
				if pathMode == "keyed" {
					args["key"] = "rpc:key"
				}
				_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "mnemosyne_shared_remember", "arguments": args})
				if rpcErr, ok := resp["error"].(map[string]any); !ok || rpcErr["code"] != float64(-32001) {
					t.Fatalf("%s: expected JSON-RPC -32001, got %#v", pathMode, resp)
				}
				if !strings.Contains(logBuf.String(), "outcome=rpc_error") {
					t.Fatalf("%s: expected outcome=rpc_error in logs, got %s", pathMode, logBuf.String())
				}
				writes, forgets := fixtureCounts(sf)
				if writes != 1 || len(forgets) != 0 {
					t.Fatalf("%s: expected writes=1 forgets=0, got writes=%d forgets=%v", pathMode, writes, forgets)
				}
			}

			getOut, getErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": "rpc:key"}, "codex")
			if getErr || getOut["memory_id"] != v1ID || getOut["version"] != float64(1) {
				t.Fatalf("keyed v1 not preserved on rpc_error: %#v", getOut)
			}
		})
	}
}

func TestSharedRememberIndexWriteFailureProtectsExistingMemory(t *testing.T) {
	for _, unify := range []bool{false, true} {
		mode := map[bool]string{false: "non_unified", true: "unified"}[unify]
		t.Run(mode, func(t *testing.T) {
			sf := newSQLiteSharedFixture(t)
			_, s, _ := startReliabilityBridge(t, sf, unify)

			k1Out, k1Err := callSharedRemember(t, s.URL, map[string]any{"key": "idx:fail:key1", "content": "Key1 original v1 content"})
			k2Out, k2Err := callSharedRemember(t, s.URL, map[string]any{"key": "idx:unrelated:key2", "content": "Key2 unrelated content"})
			if k1Err || k2Err || k1Out["stored"] != true || k2Out["stored"] != true {
				t.Fatalf("seed failed: k1=%#v k2=%#v", k1Out, k2Out)
			}
			v1ID, k2ID := k1Out["memory_id"].(string), k2Out["memory_id"].(string)

			keysDB, err := sql.Open("sqlite", sf.keysDBPath)
			if err != nil {
				t.Fatal(err)
			}
			defer keysDB.Close()
			if _, err := keysDB.Exec(`CREATE TRIGGER fail_key1_history_insert BEFORE INSERT ON shared_key_history WHEN NEW.key = 'idx:fail:key1' AND NEW.version > 1 BEGIN SELECT RAISE(ABORT, 'injected_index_failure'); END;`); err != nil {
				t.Fatal(err)
			}

			sf.resetCounters()
			updOut, updErr := callSharedRemember(t, s.URL, map[string]any{"key": "idx:fail:key1", "content": "Key1 updated v2 content"})
			if !updErr || updOut["ok"] != false || updOut["stored"] != false || updOut["error_code"] != "SHARED_STORE_ERROR" {
				t.Fatalf("expected SHARED_STORE_ERROR, got isErr=%v out=%#v", updErr, updOut)
			}
			writes, forgets := fixtureCounts(sf)
			if writes != 1 || len(forgets) != 0 {
				t.Fatalf("expected writes=1 forgets=0 on index failure, got writes=%d forgets=%v", writes, forgets)
			}

			get1, g1Err := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": "idx:fail:key1", "include_history": true}, "codex")
			get2, g2Err := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": "idx:unrelated:key2"}, "codex")
			if g1Err || get1["memory_id"] != v1ID || get1["version"] != float64(1) || len(get1["history"].([]any)) != 1 ||
				g2Err || get2["memory_id"] != k2ID || get2["version"] != float64(1) {
				t.Fatalf("slot state corrupted: get1=%#v get2=%#v", get1, get2)
			}

			if _, err := keysDB.Exec(`DROP TRIGGER fail_key1_history_insert`); err != nil {
				t.Fatal(err)
			}
			sf.resetCounters()
			okOut, okErr := callSharedRemember(t, s.URL, map[string]any{"key": "idx:fail:key1", "content": "Key1 final v2 content"})
			if okErr || okOut["stored"] != true || okOut["version"] != float64(2) {
				t.Fatalf("recovery update failed: isErr=%v out=%#v", okErr, okOut)
			}
			if _, forgetsAfter := fixtureCounts(sf); len(forgetsAfter) != 1 || forgetsAfter[0] != v1ID {
				t.Fatalf("expected prior v1 %q retired after v2 publish, got %v", v1ID, forgetsAfter)
			}
		})
	}
}

func TestSharedRememberOwnershipAndPreForgetFailSafe(t *testing.T) {
	t.Run("unified_forbids_pre_forget", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		b, s, _ := startReliabilityBridge(t, sf, true)
		body := "Legacy normalized body"
		legacyID := computeUpstreamSurfaceID(body)
		if err := b.sharedStore.recordKeyUpsert(context.Background(), nil, sharedKeySlot{
			Key: "legacy:migrated:key", CurrentMemoryID: legacyID, Version: 1, Kind: "meta",
			Content: computeSurfaceContent(body, "meta"), Body: body, Importance: 0.8, Veracity: "unknown",
			MetadataJSON: "{}", OwnedMemoryID: true, CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		sf.mu.Lock()
		sf.privateByBank["default"][legacyID] = map[string]any{"id": legacyID, "content": computeSurfaceContent(body, "meta")}
		sf.mu.Unlock()

		sf.resetCounters()
		sf.setCustomResult(jsonTextToolResult(map[string]any{"status": "error", "message": "PRIVATE_ERR"}, true), true)
		out, isErr := callSharedRemember(t, s.URL, map[string]any{"key": "legacy:migrated:key", "content": body, "kind": "preference"})
		if !isErr || out["stored"] != false {
			t.Fatalf("expected failure, got isErr=%v out=%#v", isErr, out)
		}
		writes, forgets := fixtureCounts(sf)
		sf.mu.Lock()
		_, stillInBank := sf.privateByBank["default"][legacyID]
		sf.mu.Unlock()
		if writes != 1 || len(forgets) != 0 || !stillInBank {
			t.Fatalf("pre-forget occurred in unified mode: writes=%d forgets=%v stillInBank=%v", writes, forgets, stillInBank)
		}
	})

	t.Run("non_unified_same_normalized_id_non_destructive", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		_, s, _ := startReliabilityBridge(t, sf, false)
		v1Out, v1Err := callSharedRemember(t, s.URL, map[string]any{"key": "sameid:key", "content": "Same Normalized Body Text", "kind": "meta"})
		if v1Err || v1Out["stored"] != true {
			t.Fatalf("seed v1 failed: %#v", v1Out)
		}
		v1ID := v1Out["memory_id"].(string)

		sf.resetCounters()
		updOut, updErr := callSharedRemember(t, s.URL, map[string]any{"key": "sameid:key", "content": "same   normalized body text", "kind": "preference"})
		if !updErr || updOut["ok"] != false || updOut["stored"] != false || updOut["error_code"] != "SAME_ID_REPLACEMENT_UNSUPPORTED" {
			t.Fatalf("expected SAME_ID_REPLACEMENT_UNSUPPORTED, got isErr=%v out=%#v", updErr, updOut)
		}
		if writes, forgets := fixtureCounts(sf); writes != 0 || len(forgets) != 0 {
			t.Fatalf("expected writes=0 forgets=0, got writes=%d forgets=%v", writes, forgets)
		}
		var cnt int
		if err := sf.db.QueryRow(`SELECT COUNT(*) FROM working_memory WHERE id = ?`, v1ID).Scan(&cnt); err != nil || cnt != 1 {
			t.Fatalf("v1 missing from working_memory: cnt=%d err=%v", cnt, err)
		}
	})

	t.Run("never_forgets_unowned_or_shared_id", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		_, s, _ := startReliabilityBridge(t, sf, false)
		sharedBody := "Shared unowned content"
		if out, isErr := callSharedRemember(t, s.URL, map[string]any{"content": sharedBody, "kind": "meta"}); isErr || out["stored"] != true {
			t.Fatalf("keyless seed failed: %#v", out)
		}
		if out, isErr := callSharedRemember(t, s.URL, map[string]any{"key": "unowned:key", "content": sharedBody, "kind": "meta"}); isErr || out["stored"] != true {
			t.Fatalf("key bind failed: %#v", out)
		}
		sf.resetCounters()
		if out, isErr := callSharedRemember(t, s.URL, map[string]any{"key": "unowned:key", "content": "Brand new owned content", "kind": "meta"}); isErr || out["stored"] != true {
			t.Fatalf("key update failed: %#v", out)
		}
		if _, forgets := fixtureCounts(sf); len(forgets) != 0 {
			t.Fatalf("unowned ID was forgotten: %v", forgets)
		}
	})

	t.Run("query_errors_never_grant_ownership_or_forget", func(t *testing.T) {
		ctx := context.Background()
		st, err := newSharedStore("", "")
		if err != nil {
			t.Fatal(err)
		}
		_ = st.Close()
		if used, qErr := st.otherKeyUsesMemoryID(ctx, "k1", "sf_abc"); qErr == nil || used {
			t.Fatalf("expected error on closed keysDB, got used=%v err=%v", used, qErr)
		}

		badDBPath := filepath.Join(t.TempDir(), "corrupt.db")
		if err := os.WriteFile(badDBPath, []byte("not-a-sqlite-file"), 0o600); err != nil {
			t.Fatal(err)
		}
		stBad, err := newSharedStore(badDBPath, "")
		if err != nil {
			t.Fatal(err)
		}
		defer stBad.Close()
		if exists, hasDB, qErr := stBad.hasActiveMemoryID(ctx, "sf_abc"); qErr == nil || exists || hasDB {
			t.Fatalf("expected error on corrupt sharedDB, got exists=%v hasDB=%v err=%v", exists, hasDB, qErr)
		}

		// End-to-end: corrupt sharedDBPath causes hasActiveMemoryID error; bridge must NOT mark OwnedMemoryID=true or forget v1 on update.
		sf := newSQLiteSharedFixture(t)
		sf.sharedDBPath = badDBPath
		b, s, _ := startReliabilityBridge(t, sf, false)
		v1Out, v1Err := callSharedRemember(t, s.URL, map[string]any{"key": "errsafe:key", "content": "Initial content under broken shared_db"})
		if v1Err || v1Out["stored"] != true {
			t.Fatalf("seed v1 failed: isErr=%v out=%#v", v1Err, v1Out)
		}
		slot, sErr := b.sharedStore.getSlotByKey(ctx, "errsafe:key")
		if sErr != nil || slot == nil || slot.OwnedMemoryID {
			t.Fatalf("hasActiveMemoryID query error granted OwnedMemoryID=true! slot=%#v err=%v", slot, sErr)
		}
		sf.resetCounters()
		v2Out, v2Err := callSharedRemember(t, s.URL, map[string]any{"key": "errsafe:key", "content": "Updated content under broken shared_db"})
		if v2Err || v2Out["stored"] != true {
			t.Fatalf("update v2 failed: isErr=%v out=%#v", v2Err, v2Out)
		}
		if _, forgets := fixtureCounts(sf); len(forgets) != 0 {
			t.Fatalf("query error permitted forget: %v", forgets)
		}
	})
}

func fixtureGetCount(sf *sqliteSharedFixture) int {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	return sf.getCalls
}

func TestUnifiedKeyedVerificationAndDanglingSlotSafety(t *testing.T) {
	t.Run("happy_path_object_metadata_and_owned_retire", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		_, s, _ := startReliabilityBridge(t, sf, true)

		const key = "policy:unify:happy"
		body1 := "Happy path body v1"
		r1, err1 := callSharedRemember(t, s.URL, map[string]any{
			"key":        key,
			"content":    body1,
			"kind":       "meta",
			"veracity":   "stated",
			"importance": 0.9,
		})
		if err1 || r1["stored"] != true || r1["revision_status"] != "created" {
			t.Fatalf("create v1 failed: isErr=%v out=%#v", err1, r1)
		}
		id1 := r1["memory_id"].(string)

		// Verify string-typed metadata from backend preserves user-visible unified get fields.
		sf.resetCounters()
		strGet, strGetErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key}, "codex")
		if strGetErr || strGet["found"] != true || strGet["status"] != "ok" || strGet["ok"] != true ||
			strGet["store"] != "default" || strGet["bank"] != "default" || strGet["unified_to_default"] != true ||
			strGet["key"] != key || strGet["version"] != float64(1) || strGet["memory_id"] != id1 {
			t.Fatalf("string-metadata get unexpected: isErr=%v out=%#v", strGetErr, strGet)
		}
		strMem, _ := strGet["memory"].(map[string]any)
		if _, isStr := strMem["metadata"].(string); !isStr || strMem["metadata_parsed"] == nil ||
			strMem["written_by"] != "codex" || strMem["veracity"] != "stated" || strMem["version"] != float64(1) ||
			strMem["body"] != body1 || strMem["kind"] != "meta" {
			t.Fatalf("string-metadata memory shape unexpected: %#v", strMem)
		}

		// Also verify object-typed memory.metadata (not just JSON string) normalizes metadata to JSON string + metadata_parsed.
		sf.mu.Lock()
		sf.privateByBank["default"][id1]["metadata"] = map[string]any{"shared_key": key, "shared_version": 1, "surface_veracity": "stated"}
		sf.mu.Unlock()

		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"mnemosyne_shared_get", map[string]any{"key": key}},
			{"mnemosyne_get", map[string]any{"key": key}},
			{"mnemosyne_get", map[string]any{"key": key, "store": "surface"}},
		} {
			sf.resetCounters()
			out, isErr := callToolWithStatus(t, s.URL, tc.tool, tc.args, "codex")
			if isErr || out["found"] != true || out["status"] != "ok" || out["memory_id"] != id1 ||
				out["store"] != "default" || out["bank"] != "default" || out["unified_to_default"] != true {
				t.Fatalf("%s(%v) failed: isErr=%v out=%#v", tc.tool, tc.args, isErr, out)
			}
			mem, _ := out["memory"].(map[string]any)
			metaStr, isStr := mem["metadata"].(string)
			metaParsed, isMap := mem["metadata_parsed"].(map[string]any)
			if !isStr || !isMap || !strings.Contains(metaStr, key) || metaParsed["shared_key"] != key ||
				mem["written_by"] != "codex" || mem["veracity"] != "stated" || mem["version"] != float64(1) {
				t.Fatalf("%s(%v) unified memory shape mismatch: %#v", tc.tool, tc.args, mem)
			}
			if fixtureGetCount(sf) != 1 {
				t.Fatalf("%s(%v): expected 1 backend get, got %d", tc.tool, tc.args, fixtureGetCount(sf))
			}
		}

		// Resend identical content -> verified unchanged with 0 writes, 0 forgets, 1 get.
		sf.resetCounters()
		sameOut, sameErr := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": body1, "kind": "meta"})
		if sameErr || sameOut["revision_status"] != "unchanged" || sameOut["memory_id"] != id1 {
			t.Fatalf("expected verified unchanged, got isErr=%v out=%#v", sameErr, sameOut)
		}
		if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
			t.Fatalf("unexpected backend calls on unchanged: writes=%d forgets=%v gets=%d", w, f, fixtureGetCount(sf))
		}

		// Update to v2 with expected_version=1 by another agent -> retires owned v1 and preserves written_by/updated_by.
		sf.resetCounters()
		r2, err2 := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
			"key":              key,
			"content":          "Happy path body v2",
			"expected_version": 1,
		}, "hermes")
		if err2 || r2["revision_status"] != "updated" || r2["version"] != float64(2) {
			t.Fatalf("update v2 failed: isErr=%v out=%#v", err2, r2)
		}
		if w, f := fixtureCounts(sf); w != 1 || len(f) != 1 || f[0] != id1 || fixtureGetCount(sf) != 1 {
			t.Fatalf("expected writes=1 forgets=[%s] gets=1, got writes=%d forgets=%v gets=%d", id1, w, f, fixtureGetCount(sf))
		}
		v2Get, v2Err := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_history": true}, "codex")
		if v2Err || v2Get["version"] != float64(2) || len(v2Get["history"].([]any)) != 2 {
			t.Fatalf("v2 unified get unexpected: isErr=%v out=%#v", v2Err, v2Get)
		}
		v2Mem, _ := v2Get["memory"].(map[string]any)
		if v2Mem["written_by"] != "codex" || v2Mem["updated_by"] != "hermes" || v2Mem["version"] != float64(2) {
			t.Fatalf("v2 attribution/version unexpected: %#v", v2Mem)
		}
	})

	t.Run("missing_row_read_and_write_protect_slot_without_revival", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		b, s, _ := startReliabilityBridge(t, sf, true)
		ctx := context.Background()

		const key = "policy:unify:oob-forget"
		secretBody := "SECRET_BODY_MISSING_ROW_ALPHA"
		r1, err1 := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": secretBody, "kind": "meta"})
		if err1 || r1["stored"] != true {
			t.Fatalf("seed v1 failed: %#v", r1)
		}
		id1 := r1["memory_id"].(string)

		// Out-of-band delete directly in backend default bank.
		sf.mu.Lock()
		delete(sf.privateByBank["default"], id1)
		sf.mu.Unlock()

		// Both shared_get and intercepted mnemosyne_get must return found=false + reason, no cached content/history, and reserve the slot.
		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{"mnemosyne_shared_get", map[string]any{"key": key, "include_history": true}},
			{"mnemosyne_get", map[string]any{"key": key, "include_history": true}},
		} {
			sf.resetCounters()
			out, isErr := callToolWithStatus(t, s.URL, tc.tool, tc.args, "codex")
			if isErr || out["found"] != false || out["status"] != "not_found" || out["reason"] != "upstream_not_found" ||
				out["current_version"] != float64(1) || out["current_memory_id"] != id1 {
				t.Fatalf("%s missing-row read unexpected: isErr=%v out=%#v", tc.tool, isErr, out)
			}
			if _, hasMem := out["memory"]; hasMem {
				t.Fatalf("%s leaked memory field on missing row: %#v", tc.tool, out)
			}
			if _, hasHist := out["history"]; hasHist {
				t.Fatalf("%s leaked history field on missing row: %#v", tc.tool, out)
			}
			if strings.Contains(mustJSON(out), secretBody) {
				t.Fatalf("%s leaked cached body on missing row", tc.tool)
			}
			if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
				t.Fatalf("%s unexpected backend activity: w=%d f=%v g=%d", tc.tool, w, f, fixtureGetCount(sf))
			}
		}

		// Stale conflict on missing row: expected_version=0 and wrong expected_memory_id must preserve VERSION_CONFLICT precedence AND redact cached content.
		for _, badArgs := range []map[string]any{
			{"key": key, "content": "Create attempt", "expected_version": 0},
			{"key": key, "content": "Wrong id attempt", "expected_memory_id": "wrong_id_999"},
		} {
			sf.resetCounters()
			cOut, cErr := callSharedRemember(t, s.URL, badArgs)
			if !cErr || cOut["stored"] != false || cOut["status"] != "conflict" || cOut["error_code"] != "VERSION_CONFLICT" ||
				cOut["current_version"] != float64(1) || cOut["current_memory_id"] != id1 || cOut["reason"] != "upstream_not_found" {
				t.Fatalf("expected redacted VERSION_CONFLICT for %v, got isErr=%v out=%#v", badArgs, cErr, cOut)
			}
			for _, redactedKey := range []string{"current_content", "current_body", "current_kind", "current_updated_by", "history", "memory"} {
				if _, exists := cOut[redactedKey]; exists {
					t.Fatalf("conflict leaked %s on missing row: %#v", redactedKey, cOut)
				}
			}
			if strings.Contains(mustJSON(cOut), secretBody) {
				t.Fatalf("conflict leaked cached secretBody on missing row")
			}
			if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
				t.Fatalf("conflict caused unexpected writes/retries: w=%d f=%v g=%d", w, f, fixtureGetCount(sf))
			}
		}

		// Keyed writes against missing backing row (no CAS, matching expected_version, matching expected_memory_id, same or new content)
		// must protect the slot with STALE_SLOT_CONFLICT (reason=upstream_not_found, found=false), zero backend writes/forgets, and no revival.
		for _, writeArgs := range []map[string]any{
			{"key": key, "content": secretBody, "kind": "meta"},
			{"key": key, "content": secretBody, "kind": "meta", "expected_version": 1},
			{"key": key, "content": secretBody, "kind": "meta", "expected_memory_id": id1},
			{"key": key, "content": "New replacement body without CAS"},
			{"key": key, "content": "New replacement body with CAS", "expected_version": 1, "expected_memory_id": id1},
		} {
			sf.resetCounters()
			sOut, sErr := callSharedRemember(t, s.URL, writeArgs)
			if !sErr || sOut["ok"] != false || sOut["stored"] != false || sOut["found"] != false ||
				sOut["status"] != "conflict" || sOut["error_code"] != "STALE_SLOT_CONFLICT" ||
				sOut["reason"] != "upstream_not_found" || sOut["current_version"] != float64(1) || sOut["current_memory_id"] != id1 {
				t.Fatalf("expected STALE_SLOT_CONFLICT for %v, got isErr=%v out=%#v", writeArgs, sErr, sOut)
			}
			for _, redactedKey := range []string{"current_content", "current_body", "current_kind", "current_updated_by", "history", "memory"} {
				if _, exists := sOut[redactedKey]; exists {
					t.Fatalf("STALE_SLOT_CONFLICT leaked %s on missing row: %#v", redactedKey, sOut)
				}
			}
			if strings.Contains(mustJSON(sOut), secretBody) {
				t.Fatalf("STALE_SLOT_CONFLICT leaked cached secretBody on missing row")
			}
			if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
				t.Fatalf("missing-row write (%v) mutated backend: w=%d f=%v g=%d", writeArgs, w, f, fixtureGetCount(sf))
			}
		}

		// Slot and history remain completely reserved and intact (no revival, no deletion).
		slotAfter, sErr := b.sharedStore.getSlotByKey(ctx, key)
		histAfter, hErr := b.sharedStore.loadKeyHistory(ctx, key)
		if sErr != nil || hErr != nil || slotAfter == nil || slotAfter.Version != 1 || slotAfter.CurrentMemoryID != id1 ||
			len(histAfter) != 1 || histAfter[0]["active"] != true || histAfter[0]["memory_id"] != id1 {
			t.Fatalf("slot/history mutated on missing-row writes: slot=%#v hist=%#v err=%v/%v", slotAfter, histAfter, sErr, hErr)
		}
	})

	t.Run("default_row_updated_externally_and_id_mismatch_conflict", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		b, s, _ := startReliabilityBridge(t, sf, true)
		ctx := context.Background()

		const key = "policy:unify:external-edit"
		origBody := "SECRET_ORIGINAL_CACHED_BODY"
		extContent := "SECRET_EXTERNALLY_EDITED_CONTENT"
		r1, err1 := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": origBody, "kind": "meta"})
		if err1 || r1["stored"] != true {
			t.Fatalf("seed failed: %#v", r1)
		}
		id1 := r1["memory_id"].(string)

		// External out-of-band edit to default-bank row content.
		sf.mu.Lock()
		sf.privateByBank["default"][id1]["content"] = extContent
		sf.mu.Unlock()

		// Reads fail as STALE_SLOT_CONFLICT with no cached/external text and no index mutation.
		for _, tool := range []string{"mnemosyne_shared_get", "mnemosyne_get"} {
			sf.resetCounters()
			out, isErr := callToolWithStatus(t, s.URL, tool, map[string]any{"key": key, "include_history": true}, "codex")
			if !isErr || out["found"] != false || out["status"] != "conflict" || out["error_code"] != "STALE_SLOT_CONFLICT" ||
				out["reason"] != "content_mismatch" || out["current_version"] != float64(1) || out["current_memory_id"] != id1 {
				t.Fatalf("%s mismatch read unexpected: isErr=%v out=%#v", tool, isErr, out)
			}
			raw := mustJSON(out)
			if strings.Contains(raw, origBody) || strings.Contains(raw, extContent) {
				t.Fatalf("%s leaked content on mismatch read", tool)
			}
			if _, hasHist := out["history"]; hasHist {
				t.Fatalf("%s leaked history on mismatch read", tool)
			}
			if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
				t.Fatalf("%s mismatch read mutated backend: w=%d f=%v g=%d", tool, w, f, fixtureGetCount(sf))
			}
		}

		// Writes (both identical old body and replacement body) return conflict with safe fields and no content, no write, no retire.
		for _, wArgs := range []map[string]any{
			{"key": key, "content": origBody, "kind": "meta"},
			{"key": key, "content": "New replacement v2", "expected_version": 1},
		} {
			sf.resetCounters()
			out, isErr := callSharedRemember(t, s.URL, wArgs)
			if !isErr || out["stored"] != false || out["found"] != false || out["status"] != "conflict" || out["error_code"] != "STALE_SLOT_CONFLICT" ||
				out["reason"] != "content_mismatch" || out["current_version"] != float64(1) || out["current_memory_id"] != id1 {
				t.Fatalf("mismatch write (%v) unexpected: isErr=%v out=%#v", wArgs, isErr, out)
			}
			raw := mustJSON(out)
			if strings.Contains(raw, origBody) || strings.Contains(raw, extContent) {
				t.Fatalf("mismatch write leaked content")
			}
			if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
				t.Fatalf("mismatch write performed backend write/forget: w=%d f=%v g=%d", w, f, fixtureGetCount(sf))
			}
		}

		// Slot and externally edited row remain untouched.
		slot, _ := b.sharedStore.getSlotByKey(ctx, key)
		if slot == nil || slot.Version != 1 || slot.CurrentMemoryID != id1 {
			t.Fatalf("slot mutated on mismatch: %#v", slot)
		}
		sf.mu.Lock()
		gotExt := sf.privateByBank["default"][id1]["content"]
		sf.mu.Unlock()
		if gotExt != extContent {
			t.Fatalf("external default row clobbered: got=%v", gotExt)
		}

		// ID mismatch from backend mnemosyne_get also conflicts cleanly without writes/retires.
		sf.resetCounters()
		sf.setCustomGetResult(jsonTextToolResult(map[string]any{
			"status": "ok",
			"memory": map[string]any{"id": "unexpected_other_id", "content": computeSurfaceContent(origBody, "meta")},
		}, false), true)
		idMisOut, idMisErr := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": "Attempt"})
		if !idMisErr || idMisOut["error_code"] != "STALE_SLOT_CONFLICT" || idMisOut["reason"] != "id_mismatch" {
			t.Fatalf("expected id_mismatch conflict, got isErr=%v out=%#v", idMisErr, idMisOut)
		}
		if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
			t.Fatalf("id_mismatch caused unexpected backend calls: w=%d f=%v g=%d", w, f, fixtureGetCount(sf))
		}
	})

	t.Run("unrelated_id_ownership_and_dedup_skip_retirement", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		b, s, _ := startReliabilityBridge(t, sf, true)
		ctx := context.Background()

		// 1. Existing default row matches ID/content, but ownership metadata is missing or belongs to another key,
		//    even if local slot erroneously had OwnedMemoryID=true: read succeeds, update skips retirement!
		for _, tc := range []struct {
			name     string
			key      string
			metadata string
		}{
			{"missing_shared_key_metadata", "unowned:meta:missing", "{}"},
			{"different_shared_key_metadata", "unowned:meta:other", `{"shared_key":"true:owner:key"}`},
		} {
			body := "Shared-looking private row " + tc.name
			surf := computeSurfaceContent(body, "meta")
			sf.mu.Lock()
			sf.nextDefaultSeq++
			foreignID := fmt.Sprintf("priv_foreign_%03d", sf.nextDefaultSeq)
			sf.privateByBank["default"][foreignID] = map[string]any{
				"id":       foreignID,
				"content":  surf,
				"metadata": tc.metadata,
			}
			sf.mu.Unlock()

			if err := b.sharedStore.recordKeyUpsert(ctx, nil, sharedKeySlot{
				Key: tc.key, CurrentMemoryID: foreignID, Version: 1, Kind: "meta",
				Content: surf, Body: body, Importance: 0.8, Veracity: "unknown",
				MetadataJSON: "{}", OwnedMemoryID: true, CreatedAt: "2026-12-20T00:00:00Z", UpdatedAt: "2026-12-20T00:00:00Z",
			}); err != nil {
				t.Fatal(err)
			}

			// Read preserves valid behavior.
			gOut, gErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": tc.key}, "codex")
			if gErr || gOut["found"] != true || gOut["status"] != "ok" || gOut["memory_id"] != foreignID {
				t.Fatalf("%s read failed: isErr=%v out=%#v", tc.name, gErr, gOut)
			}

			// Update succeeds and non-destructively skips retiring foreignID.
			sf.resetCounters()
			uOut, uErr := callSharedRemember(t, s.URL, map[string]any{"key": tc.key, "content": "New owned v2 for " + tc.name})
			if uErr || uOut["stored"] != true || uOut["version"] != float64(2) {
				t.Fatalf("%s update failed: isErr=%v out=%#v", tc.name, uErr, uOut)
			}
			if w, f := fixtureCounts(sf); w != 1 || len(f) != 0 {
				t.Fatalf("%s retired unowned row! writes=%d forgets=%v", tc.name, w, f)
			}
			sf.mu.Lock()
			_, stillExists := sf.privateByBank["default"][foreignID]
			sf.mu.Unlock()
			if !stillExists {
				t.Fatalf("%s deleted foreignID %q from default bank", tc.name, foreignID)
			}
		}

		// 2. Upstream deduplication returns another key's active ID -> neither key deletes it while shared, and second key never owns it.
		dedupBody := "Identical content deduplicated by upstream"
		k1Out, k1Err := callSharedRemember(t, s.URL, map[string]any{"key": "dedup:key1", "content": dedupBody})
		if k1Err || k1Out["stored"] != true {
			t.Fatalf("dedup k1 seed failed: %#v", k1Out)
		}
		sharedID := k1Out["memory_id"].(string)

		sf.setCustomResult(jsonTextToolResult(map[string]any{"status": "stored", "memory_id": sharedID}, false), true)
		k2Out, k2Err := callSharedRemember(t, s.URL, map[string]any{"key": "dedup:key2", "content": dedupBody})
		if k2Err || k2Out["stored"] != true || k2Out["memory_id"] != sharedID {
			t.Fatalf("dedup k2 seed failed: isErr=%v out=%#v", k2Err, k2Out)
		}

		// Update k1 -> skipped retiring sharedID because k2 still uses it.
		sf.resetCounters()
		if out, isErr := callSharedRemember(t, s.URL, map[string]any{"key": "dedup:key1", "content": "dedup k1 moved on"}); isErr || out["stored"] != true {
			t.Fatalf("dedup k1 update failed: %#v", out)
		}
		if _, f := fixtureCounts(sf); len(f) != 0 {
			t.Fatalf("k1 retired sharedID still used by k2: %v", f)
		}

		// Update k2 -> still skips retiring sharedID because k2 does not own it (OwnedMemoryID=false and metadata.shared_key=dedup:key1).
		sf.resetCounters()
		if out, isErr := callSharedRemember(t, s.URL, map[string]any{"key": "dedup:key2", "content": "dedup k2 moved on"}); isErr || out["stored"] != true {
			t.Fatalf("dedup k2 update failed: %#v", out)
		}
		if _, f := fixtureCounts(sf); len(f) != 0 {
			t.Fatalf("k2 retired sharedID it never owned: %v", f)
		}
	})

	t.Run("backend_errors_and_unknown_get_responses_never_miss_or_retry", func(t *testing.T) {
		sf := newSQLiteSharedFixture(t)
		b, s, logBuf := startReliabilityBridge(t, sf, true)
		ctx := context.Background()

		const key = "policy:unify:get-errors"
		secretBody := "SECRET_BODY_UNDER_BACKEND_ERR"
		r1, err1 := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": secretBody})
		if err1 || r1["stored"] != true {
			t.Fatalf("seed failed: %#v", r1)
		}
		id1 := r1["memory_id"].(string)

		badGetResults := []struct {
			name   string
			res    map[string]any
			secret string
		}{
			{"isError_true", jsonTextToolResult(map[string]any{"status": "error", "message": "SECRET_GET_EXC_999"}, true), "SECRET_GET_EXC_999"},
			{"malformed_json", rawTextToolResult("{bad json", false), ""},
			{"status_ok_missing_memory", jsonTextToolResult(map[string]any{"status": "ok"}, false), ""},
			{"status_not_found_missing_memory_id", jsonTextToolResult(map[string]any{"status": "not_found"}, false), ""},
			{"status_not_found_empty_memory_id", jsonTextToolResult(map[string]any{"status": "not_found", "memory_id": ""}, false), ""},
			{"status_not_found_null_memory_id", jsonTextToolResult(map[string]any{"status": "not_found", "memory_id": nil}, false), ""},
			{"status_not_found_contradictory_memory_id", jsonTextToolResult(map[string]any{"status": "not_found", "memory_id": "other_id_999"}, false), ""},
			{"status_not_found_found_true", jsonTextToolResult(map[string]any{"status": "not_found", "memory_id": id1, "found": true}, false), ""},
			{"status_not_found_with_memory", jsonTextToolResult(map[string]any{"status": "not_found", "memory_id": id1, "memory": map[string]any{"id": id1}}, false), ""},
			{"unknown_status", jsonTextToolResult(map[string]any{"status": "error", "error": "SECRET_ERR_ABC"}, false), "SECRET_ERR_ABC"},
		}

		for _, bg := range badGetResults {
			for _, op := range []struct {
				tool string
				args map[string]any
			}{
				{"mnemosyne_shared_get", map[string]any{"key": key}},
				{"mnemosyne_get", map[string]any{"key": key}},
				{"mnemosyne_shared_remember", map[string]any{"key": key, "content": "Attempt update"}},
			} {
				sf.resetCounters()
				logBuf.Reset()
				sf.setCustomGetResult(bg.res, true)
				out, isErr := callToolWithStatus(t, s.URL, op.tool, op.args, "codex")
				if !isErr || out["error_code"] != "BACKEND_OUTCOME_UNKNOWN" || out["found"] == true {
					t.Fatalf("%s/%s expected BACKEND_OUTCOME_UNKNOWN isErr=true, got isErr=%v out=%#v", bg.name, op.tool, isErr, out)
				}
				raw := mustJSON(out)
				if strings.Contains(raw, secretBody) || (bg.secret != "" && (strings.Contains(raw, bg.secret) || strings.Contains(logBuf.String(), bg.secret))) {
					t.Fatalf("%s/%s leaked secret or cached body", bg.name, op.tool)
				}
				if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
					t.Fatalf("%s/%s retried or wrote unexpectedly: w=%d f=%v g=%d", bg.name, op.tool, w, f, fixtureGetCount(sf))
				}
			}
		}

		// JSON-RPC error on mnemosyne_get verification propagates as RPC error across read & write with no retries.
		for _, op := range []struct {
			tool string
			args map[string]any
		}{
			{"mnemosyne_shared_get", map[string]any{"key": key}},
			{"mnemosyne_get", map[string]any{"key": key}},
			{"mnemosyne_shared_remember", map[string]any{"key": key, "content": "Attempt rpc fail"}},
		} {
			sf.resetCounters()
			logBuf.Reset()
			sf.setCustomGetRPCError(-32002, "get rpc failure", true)
			_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": op.tool, "arguments": op.args})
			if rpcErr, ok := resp["error"].(map[string]any); !ok || rpcErr["code"] != float64(-32002) {
				t.Fatalf("%s expected JSON-RPC -32002, got %#v", op.tool, resp)
			}
			if !strings.Contains(logBuf.String(), "outcome=rpc_error") {
				t.Fatalf("%s expected outcome=rpc_error in logs, got %s", op.tool, logBuf.String())
			}
			if w, f := fixtureCounts(sf); w != 0 || len(f) != 0 || fixtureGetCount(sf) != 1 {
				t.Fatalf("%s rpc error caused extra calls: w=%d f=%v g=%d", op.tool, w, f, fixtureGetCount(sf))
			}
		}

		slot, sErr := b.sharedStore.getSlotByKey(ctx, key)
		if sErr != nil || slot == nil || slot.Version != 1 || slot.CurrentMemoryID != id1 {
			t.Fatalf("slot corrupted after backend errors: slot=%#v err=%v", slot, sErr)
		}
	})
}
