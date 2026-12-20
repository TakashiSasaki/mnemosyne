package bridge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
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
