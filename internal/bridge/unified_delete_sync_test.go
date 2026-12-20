package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type unifiedDeleteFixture struct {
	mu               sync.Mutex
	server           *httptest.Server
	keysDBPath       string
	sharedDBPath     string
	surfaceWorking   map[string]map[string]any
	workingByBank    map[string]map[string]map[string]any
	episodicByBank   map[string]map[string]map[string]any
	envBank          string
	nextSeq          int
	getCalls         int
	writeCalls       int
	forgetCalls      []string
	validateCalls    int
	batchCalls       int
	customByTool     map[string]map[string]any
	customOneShot    map[string]bool
	customGetEnv     map[string]any
	customGetOneShot bool
}

func newUnifiedDeleteFixture(t *testing.T) *unifiedDeleteFixture {
	t.Helper()
	dir := t.TempDir()
	f := &unifiedDeleteFixture{
		keysDBPath:     filepath.Join(dir, "bridge_shared_keys.db"),
		sharedDBPath:   filepath.Join(dir, "shared", "mnemosyne.db"),
		surfaceWorking: map[string]map[string]any{},
		workingByBank: map[string]map[string]map[string]any{
			"default": {},
			"chatgpt": {},
			"staging": {},
		},
		episodicByBank: map[string]map[string]map[string]any{
			"default": {},
			"chatgpt": {},
			"staging": {},
		},
		customByTool:  map[string]map[string]any{},
		customOneShot: map[string]bool{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *unifiedDeleteFixture) resetCounters() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getCalls = 0
	f.writeCalls = 0
	f.forgetCalls = nil
	f.validateCalls = 0
	f.batchCalls = 0
}

func (f *unifiedDeleteFixture) counts() (gets, writes, validates, batches int, forgets []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.getCalls, f.writeCalls, f.validateCalls, f.batchCalls, append([]string(nil), f.forgetCalls...)
}

func (f *unifiedDeleteFixture) setToolResult(tool string, res map[string]any, oneShot bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.customByTool[tool] = map[string]any{"result": res}
	f.customOneShot[tool] = oneShot
}

func (f *unifiedDeleteFixture) setGetRPCError(code int, message string, oneShot bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.customGetEnv = map[string]any{"error": map[string]any{"code": code, "message": message}}
	f.customGetOneShot = oneShot
}

func (f *unifiedDeleteFixture) resolveBankLocked(args map[string]any) string {
	if b, _ := args["bank"].(string); b != "" {
		return b
	}
	if f.envBank != "" {
		return f.envBank
	}
	return "default"
}

func (f *unifiedDeleteFixture) ensureBankLocked(bank string) {
	if f.workingByBank[bank] == nil {
		f.workingByBank[bank] = map[string]map[string]any{}
	}
	if f.episodicByBank[bank] == nil {
		f.episodicByBank[bank] = map[string]map[string]any{}
	}
}

func (f *unifiedDeleteFixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var msg struct {
		ID     any            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&msg)
	w.Header().Set("Content-Type", "application/json")

	switch msg.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "unified-del-session-1")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"protocolVersion": "2025-06-18",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]any{"name": "mnemosyne", "version": "4.0.0"},
			},
		})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "ping":
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{}})
	case "tools/list":
		metaProp := map[string]any{"type": "object"}
		tools := []map[string]any{
			{
				"name": "mnemosyne_remember",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"content": map[string]any{"type": "string"}, "veracity": map[string]any{"type": "string"}, "metadata": metaProp, "bank": map[string]any{"type": "string"}},
					"required":   []string{"content"},
				},
			},
			{
				"name": "mnemosyne_shared_remember",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"content": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"}, "importance": map[string]any{"type": "number"}, "veracity": map[string]any{"type": "string"}, "metadata": metaProp},
					"required":   []string{"content"},
				},
			},
			{
				"name": "mnemosyne_shared_forget",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name": "mnemosyne_forget",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name": "mnemosyne_invalidate",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "replacement_id": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name": "mnemosyne_validate",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "action": map[string]any{"type": "string"}, "store": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}, "new_content": map[string]any{"type": "string"}},
					"required":   []string{"memory_id", "action"},
				},
			},
			{
				"name": "mnemosyne_get",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name": "mnemosyne_batch",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"operations": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string"}, "memory_id": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}, "metadata": metaProp}}},
						"dry_run":    map[string]any{"type": "boolean"},
						"bank":       map[string]any{"type": "string"},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		name, _ := msg.Params["name"].(string)
		args, _ := msg.Params["arguments"].(map[string]any)

		f.mu.Lock()
		if custom := f.customByTool[name]; custom != nil {
			if f.customOneShot[name] {
				delete(f.customByTool, name)
				delete(f.customOneShot, name)
			}
			switch name {
			case "mnemosyne_forget":
				id, _ := args["memory_id"].(string)
				f.forgetCalls = append(f.forgetCalls, id)
			case "mnemosyne_validate":
				f.validateCalls++
			case "mnemosyne_batch":
				f.batchCalls++
			case "mnemosyne_remember":
				f.writeCalls++
			}
			f.mu.Unlock()
			out := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
			for k, v := range custom {
				out[k] = v
			}
			_ = json.NewEncoder(w).Encode(out)
			return
		}
		f.mu.Unlock()

		var payload map[string]any
		isErr := false
		switch name {
		case "mnemosyne_remember":
			content, _ := args["content"].(string)
			metaBytes, _ := json.Marshal(args["metadata"])
			if args["metadata"] == nil {
				metaBytes = []byte("{}")
			}
			f.mu.Lock()
			f.writeCalls++
			bank := f.resolveBankLocked(args)
			f.ensureBankLocked(bank)
			f.nextSeq++
			id := fmt.Sprintf("priv_mem_%03d", f.nextSeq)
			f.workingByBank[bank][id] = map[string]any{
				"id":           id,
				"content":      content,
				"metadata":     string(metaBytes),
				"scope":        "global",
				"memory_store": "working",
			}
			f.mu.Unlock()
			payload = map[string]any{"status": "stored", "memory_id": id, "content_preview": content, "bank": bank}

		case "mnemosyne_get":
			id, _ := args["memory_id"].(string)
			f.mu.Lock()
			f.getCalls++
			getEnv := f.customGetEnv
			if f.customGetOneShot {
				f.customGetEnv = nil
				f.customGetOneShot = false
			}
			bank := f.resolveBankLocked(args)
			f.ensureBankLocked(bank)
			mem, ok := f.workingByBank[bank][id]
			if !ok {
				mem, ok = f.episodicByBank[bank][id]
			}
			f.mu.Unlock()
			if getEnv != nil {
				out := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
				for k, v := range getEnv {
					out[k] = v
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
			if !ok {
				payload = map[string]any{"status": "not_found", "memory_id": id}
			} else {
				payload = map[string]any{"status": "ok", "memory": mem}
			}

		case "mnemosyne_forget":
			memID := strings.TrimSpace(fmt.Sprint(args["memory_id"]))
			if args["memory_id"] == nil {
				memID = ""
			}
			if memID == "" {
				payload = map[string]any{"error": "memory_id is required"}
				break
			}
			f.mu.Lock()
			f.forgetCalls = append(f.forgetCalls, memID)
			bank := f.resolveBankLocked(args)
			f.ensureBankLocked(bank)
			_, inWorking := f.workingByBank[bank][memID]
			if inWorking {
				// Matches Python Memory.forget: deletes working_memory without removing episodic fallback.
				delete(f.workingByBank[bank], memID)
			} else if _, inEpisodic := f.episodicByBank[bank][memID]; inEpisodic {
				delete(f.episodicByBank[bank], memID)
				inWorking = true
			}
			f.mu.Unlock()
			st := "not_found"
			if inWorking {
				st = "deleted"
			}
			payload = map[string]any{"status": st, "memory_id": memID}

		case "mnemosyne_invalidate":
			memID, _ := args["memory_id"].(string)
			f.mu.Lock()
			bank := f.resolveBankLocked(args)
			f.ensureBankLocked(bank)
			_, exists := f.workingByBank[bank][memID]
			f.mu.Unlock()
			if !exists {
				payload = map[string]any{"status": "memory_not_found", "memory_id": memID}
			} else {
				payload = map[string]any{"status": "invalidated", "memory_id": memID}
			}

		case "mnemosyne_validate":
			memID, _ := args["memory_id"].(string)
			action, _ := args["action"].(string)
			store, _ := args["store"].(string)
			rawBank, _ := args["bank"].(string)
			if store == "" && (rawBank == "private" || rawBank == "surface") {
				store = rawBank
				rawBank = ""
			}
			if store == "" {
				store = "private"
			}
			f.mu.Lock()
			f.validateCalls++
			var bank any
			var prev string
			var found bool
			if store == "surface" {
				bank = nil
				if row, ok := f.surfaceWorking[memID]; ok {
					found = true
					prev, _ = row["content"].(string)
					if action == "delete" {
						delete(f.surfaceWorking, memID)
					}
				}
			} else {
				bName := rawBank
				if bName == "" {
					if f.envBank != "" {
						bName = f.envBank
					} else {
						bName = "default"
					}
				}
				bank = bName
				f.ensureBankLocked(bName)
				if row, ok := f.workingByBank[bName][memID]; ok {
					found = true
					prev, _ = row["content"].(string)
					if action == "delete" {
						delete(f.workingByBank[bName], memID)
					}
				}
			}
			f.mu.Unlock()
			if !found {
				payload = map[string]any{"error": "memory_not_found", "memory_id": memID, "store": store, "bank": bank}
			} else {
				payload = map[string]any{
					"status":           "validation_" + action,
					"memory_id":        memID,
					"store":            store,
					"bank":             bank,
					"validator":        "mcp",
					"previous_content": prev,
				}
			}

		case "mnemosyne_batch":
			rawOps, _ := args["operations"].([]any)
			dryRun, _ := args["dry_run"].(bool)
			f.mu.Lock()
			f.batchCalls++
			bank := f.resolveBankLocked(args)
			f.ensureBankLocked(bank)
			if dryRun {
				var res []map[string]any
				for i, ro := range rawOps {
					op, _ := ro.(map[string]any)
					act, _ := op["action"].(string)
					item := map[string]any{"index": i, "action": act}
					switch act {
					case "forget":
						item["status"] = "would_delete"
						item["memory_id"] = op["memory_id"]
					case "invalidate":
						item["status"] = "would_invalidate"
						item["memory_id"] = op["memory_id"]
					case "update":
						item["status"] = "would_update"
						item["memory_id"] = op["memory_id"]
					default:
						item["status"] = "would_store"
					}
					res = append(res, item)
				}
				f.mu.Unlock()
				payload = map[string]any{"status": "dry_run", "operations_count": len(res), "results": res}
				break
			}
			// Simulate transactional batch on workingByBank[bank]
			snapshot := map[string]map[string]any{}
			for k, v := range f.workingByBank[bank] {
				snapshot[k] = v
			}
			var results []map[string]any
			var failIdx int
			var failAct string
			failed := false
			for i, ro := range rawOps {
				op, ok := ro.(map[string]any)
				if !ok {
					f.mu.Unlock()
					payload = map[string]any{"status": "error", "error": "batch_validation_failed", "failed_index": i, "action": nil}
					isErr = true
					goto send
				}
				act, _ := op["action"].(string)
				switch act {
				case "forget":
					id := strings.TrimSpace(fmt.Sprint(op["memory_id"]))
					if _, exists := snapshot[id]; exists {
						delete(snapshot, id)
						results = append(results, map[string]any{"index": i, "action": "forget", "status": "deleted", "memory_id": id})
					} else if _, ep := f.episodicByBank[bank][id]; ep {
						delete(f.episodicByBank[bank], id)
						results = append(results, map[string]any{"index": i, "action": "forget", "status": "deleted", "memory_id": id})
					} else {
						failed, failIdx, failAct = true, i, act
					}
				case "invalidate":
					id := strings.TrimSpace(fmt.Sprint(op["memory_id"]))
					if _, exists := snapshot[id]; !exists {
						failed, failIdx, failAct = true, i, act
					} else {
						results = append(results, map[string]any{"index": i, "action": "invalidate", "status": "invalidated", "memory_id": id})
					}
				case "update":
					id := strings.TrimSpace(fmt.Sprint(op["memory_id"]))
					if _, exists := snapshot[id]; !exists {
						failed, failIdx, failAct = true, i, act
					} else {
						results = append(results, map[string]any{"index": i, "action": "update", "status": "updated", "memory_id": id})
					}
				case "remember":
					f.nextSeq++
					nid := fmt.Sprintf("priv_mem_%03d", f.nextSeq)
					snapshot[nid] = map[string]any{"id": nid, "content": op["content"]}
					results = append(results, map[string]any{"index": i, "action": "remember", "status": "stored", "memory_id": nid})
				default:
					f.mu.Unlock()
					payload = map[string]any{"status": "error", "error": "batch_validation_failed", "failed_index": i, "action": act}
					isErr = true
					goto send
				}
				if failed {
					break
				}
			}
			if failed {
				f.mu.Unlock()
				payload = map[string]any{"status": "error", "error": "batch_failed", "failed_index": failIdx, "action": failAct}
				isErr = true
				break
			}
			f.workingByBank[bank] = snapshot
			f.mu.Unlock()
			payload = map[string]any{"status": "ok", "operations_count": len(results), "results": results, "bank": bank}
		}

	send:
		textBytes, _ := json.Marshal(payload)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"isError": isErr,
				"content": []map[string]any{{"type": "text", "text": string(textBytes)}},
			},
		})
	}
}

func startUnifiedDeleteBridge(t *testing.T, f *unifiedDeleteFixture, unify bool) (*Bridge, *httptest.Server, *bytes.Buffer) {
	t.Helper()
	var logBuf bytes.Buffer
	sharedDB := ""
	if !unify {
		sharedDB = f.sharedDBPath
	}
	b, err := New(context.Background(), Config{
		BackendURL:           f.server.URL + "/mcp",
		Version:              "0.2.0+test",
		RequestTimeout:       2 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(&logBuf, nil)),
		DefaultAuthor:        "agy",
		SharedDBPath:         sharedDB,
		SharedKeysDBPath:     f.keysDBPath,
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

func TestUnifiedSharedForgetValidationAndHistoryRedaction(t *testing.T) {
	f := newUnifiedDeleteFixture(t)
	b, s, _ := startUnifiedDeleteBridge(t, f, true)
	ctx := context.Background()

	const key = "policy:shared_forget:sync"
	const secretBody = "CONFIDENTIAL_SECRET_BODY_FORGET_V1"
	r1, err1 := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": secretBody, "kind": "meta"})
	if err1 || r1["stored"] != true {
		t.Fatalf("seed v1 failed: isErr=%v out=%#v", err1, r1)
	}
	id1 := r1["memory_id"].(string)

	// 1. Negative cases on mnemosyne_shared_forget must NOT retire the slot.
	negCases := []struct {
		name   string
		args   map[string]any
		custom map[string]any
	}{
		{name: "empty_memory_id_textual_error", args: map[string]any{"memory_id": ""}},
		{name: "not_found_status", args: map[string]any{"memory_id": "nonexistent_id"}},
		{name: "contradictory_not_found_for_indexed_id", args: map[string]any{"memory_id": id1}, custom: jsonTextToolResult(map[string]any{"status": "not_found", "memory_id": id1}, false)},
		{name: "textual_error_for_indexed_id", args: map[string]any{"memory_id": id1}, custom: jsonTextToolResult(map[string]any{"error": "memory_id is required"}, false)},
		{name: "mismatched_id", args: map[string]any{"memory_id": id1}, custom: jsonTextToolResult(map[string]any{"status": "deleted", "memory_id": "other_id"}, false)},
		{name: "isError_true", args: map[string]any{"memory_id": id1}, custom: jsonTextToolResult(map[string]any{"status": "deleted", "memory_id": id1}, true)},
		{name: "contradictory_structured_content", args: map[string]any{"memory_id": id1}, custom: map[string]any{
			"isError":           false,
			"content":           []any{map[string]any{"type": "text", "text": mustJSON(map[string]any{"status": "deleted", "memory_id": id1})}},
			"structuredContent": map[string]any{"status": "not_found", "memory_id": id1},
		}},
	}
	for _, tc := range negCases {
		f.resetCounters()
		if tc.custom != nil {
			f.setToolResult("mnemosyne_forget", tc.custom, true)
		}
		_, _ = callToolWithStatus(t, s.URL, "mnemosyne_shared_forget", tc.args, "codex")
		slot, err := b.sharedStore.getSlotByKey(ctx, key)
		if err != nil || slot == nil || slot.CurrentMemoryID != id1 {
			t.Fatalf("%s retired slot unexpectedly: slot=%#v err=%v", tc.name, slot, err)
		}
		if gets, _, _, _, _ := f.counts(); gets != 0 {
			t.Fatalf("%s made unexpected get calls: %d", tc.name, gets)
		}
	}

	// 2. Valid mnemosyne_shared_forget confirms post-get absence and retires slot, preserving history.
	f.resetCounters()
	delOut, delErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_forget", map[string]any{"memory_id": id1}, "codex")
	if delErr || delOut["status"] != "deleted" || delOut["memory_id"] != id1 {
		t.Fatalf("shared_forget failed: isErr=%v out=%#v", delErr, delOut)
	}
	if gets, _, _, _, forgets := f.counts(); gets != 1 || len(forgets) != 1 || forgets[0] != id1 {
		t.Fatalf("expected 1 post-get and 1 forget, got gets=%d forgets=%v", gets, forgets)
	}
	if slot, _ := b.sharedStore.getSlotByKey(ctx, key); slot != nil {
		t.Fatalf("expected slot retired, still got %#v", slot)
	}

	// 3. Missing slot get with include_history=true must NOT return forgotten text/body.
	for _, tool := range []string{"mnemosyne_shared_get", "mnemosyne_get"} {
		gOut, gErr := callToolWithStatus(t, s.URL, tool, map[string]any{"key": key, "include_history": true}, "codex")
		if gErr || gOut["found"] != false || gOut["status"] != "not_found" {
			t.Fatalf("%s after forget unexpected: isErr=%v out=%#v", tool, gErr, gOut)
		}
		if _, hasHist := gOut["history"]; hasHist || strings.Contains(mustJSON(gOut), secretBody) {
			t.Fatalf("%s leaked forgotten history/body on missing slot: %#v", tool, gOut)
		}
	}

	// Historical record remains at rest in shared_key_history with superseded_at set.
	histAtRest, hErr := b.sharedStore.loadKeyHistory(ctx, key)
	if hErr != nil || len(histAtRest) != 1 || histAtRest[0]["active"] != false || histAtRest[0]["superseded_at"] == nil {
		t.Fatalf("history not preserved/superseded at rest: hist=%#v err=%v", histAtRest, hErr)
	}

	// 4. Re-creation preserves version continuity (v2) and does not disclose forgotten v1 body.
	r2, err2 := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": "RECREATED_PUBLIC_BODY_V2", "kind": "meta"})
	if err2 || r2["stored"] != true || r2["version"] != float64(2) || r2["revision_status"] != "created" {
		t.Fatalf("re-creation failed: isErr=%v out=%#v", err2, r2)
	}
	g2, g2Err := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key, "include_history": true}, "codex")
	if g2Err || g2["found"] != true || g2["version"] != float64(2) {
		t.Fatalf("re-created get failed: isErr=%v out=%#v", g2Err, g2)
	}
	histView := g2["history"].([]any)
	if len(histView) != 2 || strings.Contains(mustJSON(g2), secretBody) {
		t.Fatalf("re-created get leaked forgotten v1 body or lost version entries: %#v", g2)
	}
	v1Entry := histView[1].(map[string]any)
	if v1Entry["version"] != float64(1) || v1Entry["forgotten"] != true || v1Entry["active"] != false {
		t.Fatalf("expected valid version details with forgotten=true for v1, got %#v", v1Entry)
	}
	if _, hasBody := v1Entry["body"]; hasBody {
		t.Fatalf("forgotten v1 entry still had body field: %#v", v1Entry)
	}
	if _, hasContent := v1Entry["content"]; hasContent {
		t.Fatalf("forgotten v1 entry still had content field: %#v", v1Entry)
	}
}

func TestUnifiedOrdinaryForgetBanksEpisodicAndCost(t *testing.T) {
	t.Run("explicit_default_and_omitted_bank_with_env_override", func(t *testing.T) {
		f := newUnifiedDeleteFixture(t)
		b, s, _ := startUnifiedDeleteBridge(t, f, true)
		ctx := context.Background()

		// Seed unindexed row in default.
		rUnidx, _ := callToolWithStatus(t, s.URL, "mnemosyne_remember", map[string]any{"content": "Unindexed memory", "bank": "default"}, "codex")
		unidxID := rUnidx["memory_id"].(string)

		// Unindexed forget makes 0 extra get calls.
		f.resetCounters()
		uOut, uErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": unidxID}, "codex")
		if uErr || uOut["status"] != "deleted" {
			t.Fatalf("unindexed forget failed: %#v", uOut)
		}
		if gets, _, _, _, _ := f.counts(); gets != 0 {
			t.Fatalf("expected 0 gets for unindexed forget, got %d", gets)
		}

		// Seed keyed k1 in default.
		r1, _ := callSharedRemember(t, s.URL, map[string]any{"key": "ord:k1", "content": "Default k1"})
		id1 := r1["memory_id"].(string)

		// Named bank forget makes 0 extra gets and never retires default slot.
		f.mu.Lock()
		f.workingByBank["chatgpt"][id1] = map[string]any{"id": id1, "content": "chatgpt copy"}
		f.mu.Unlock()
		f.resetCounters()
		nbOut, nbErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1, "bank": "chatgpt"}, "codex")
		if nbErr || nbOut["status"] != "deleted" {
			t.Fatalf("named bank forget failed: %#v", nbOut)
		}
		if gets, _, _, _, _ := f.counts(); gets != 0 {
			t.Fatalf("expected 0 gets for named bank forget, got %d", gets)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "ord:k1"); slot == nil {
			t.Fatalf("named bank forget retired default slot")
		}

		// Omitted bank when MNEMOSYNE_MCP_BANK=staging and staging holds same ID:
		// pre-get(default) sees present, forget deletes staging, post-get(default) sees STILL present -> NO retire!
		f.mu.Lock()
		f.envBank = "staging"
		f.workingByBank["staging"][id1] = map[string]any{"id": id1, "content": "staging copy"}
		f.mu.Unlock()
		f.resetCounters()
		envOut, envErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1}, "codex")
		if envErr || envOut["status"] != "deleted" {
			t.Fatalf("omitted bank staging forget failed: %#v", envOut)
		}
		if gets, _, _, _, _ := f.counts(); gets != 2 {
			t.Fatalf("expected pre-get + post-get (2 gets), got %d", gets)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "ord:k1"); slot == nil {
			t.Fatalf("omitted bank staging forget retired default slot while default row still existed")
		}

		// Omitted bank when default was already missing (dangling) and staging holds idDangling:
		// pre-get(default) sees not_found -> NO retire!
		f.mu.Lock()
		f.workingByBank["staging"]["dangling_id"] = map[string]any{"id": "dangling_id", "content": "staging copy"}
		f.mu.Unlock()
		if err := b.sharedStore.recordKeyUpsert(ctx, nil, sharedKeySlot{
			Key: "ord:dangling", CurrentMemoryID: "dangling_id", Version: 1, Kind: "meta",
			Content: "Surface meta: dangling", Body: "dangling", Importance: 0.8, Veracity: "unknown",
			MetadataJSON: "{}", OwnedMemoryID: true, CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		f.resetCounters()
		dOut, dErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": "dangling_id"}, "codex")
		if dErr || dOut["status"] != "deleted" {
			t.Fatalf("dangling staging forget failed: %#v", dOut)
		}
		if gets, _, _, _, _ := f.counts(); gets != 1 {
			t.Fatalf("expected only pre-get (1 get) when pre-get was not_found, got %d", gets)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "ord:dangling"); slot == nil {
			t.Fatalf("dangling slot retired when default was already absent")
		}

		// Omitted bank when MNEMOSYNE_MCP_BANK=default -> pre-get present + forget + post-get absent -> retires!
		f.mu.Lock()
		f.envBank = ""
		f.mu.Unlock()
		f.resetCounters()
		okOut, okErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1}, "codex")
		if okErr || okOut["status"] != "deleted" {
			t.Fatalf("omitted bank default forget failed: %#v", okOut)
		}
		if gets, _, _, _, _ := f.counts(); gets != 2 {
			t.Fatalf("expected 2 gets for omitted bank default forget, got %d", gets)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "ord:k1"); slot != nil {
			t.Fatalf("expected ord:k1 retired, got %#v", slot)
		}
	})

	t.Run("episodic_fallback_prevents_retirement_and_no_extra_forget", func(t *testing.T) {
		f := newUnifiedDeleteFixture(t)
		b, s, _ := startUnifiedDeleteBridge(t, f, true)
		ctx := context.Background()

		r1, _ := callSharedRemember(t, s.URL, map[string]any{"key": "ep:k1", "content": "Working + Episodic"})
		id1 := r1["memory_id"].(string)
		f.mu.Lock()
		f.episodicByBank["default"][id1] = map[string]any{"id": id1, "content": "Surface meta: Working + Episodic", "memory_store": "episodic"}
		f.mu.Unlock()

		// Explicit bank="default" forget deletes working row, post-get sees episodic fallback -> NO retire, NO extra forget!
		f.resetCounters()
		out, isErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1, "bank": "default"}, "codex")
		if isErr || out["status"] != "deleted" {
			t.Fatalf("forget failed: %#v", out)
		}
		gets, _, _, _, forgets := f.counts()
		if gets != 1 || len(forgets) != 1 {
			t.Fatalf("expected 1 post-get and 1 forget (no extra forget), got gets=%d forgets=%v", gets, forgets)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "ep:k1"); slot == nil {
			t.Fatalf("retired slot even though episodic fallback copy survived")
		}
	})
}

func TestUnifiedAliasesLegacyHistoryAndRollback(t *testing.T) {
	f := newUnifiedDeleteFixture(t)
	b, s, logBuf := startUnifiedDeleteBridge(t, f, true)
	ctx := context.Background()

	// Two keys aliased to the same default memory ID, plus an unrelated key, plus legacy sf_ history memory_id on k1 v2.
	const sharedID = "priv_mem_alias_1"
	f.mu.Lock()
	f.workingByBank["default"][sharedID] = map[string]any{"id": sharedID, "content": "Surface meta: Aliased"}
	f.mu.Unlock()

	for _, slot := range []sharedKeySlot{
		{
			Key: "alias:k1", CurrentMemoryID: sharedID, Version: 2, Kind: "meta",
			Content: "Surface meta: Aliased", Body: "Aliased", Importance: 0.8, Veracity: "unknown",
			MetadataJSON: "{}", OwnedMemoryID: true, CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-02T00:00:00Z",
		},
		{
			Key: "alias:k2", CurrentMemoryID: sharedID, Version: 1, Kind: "meta",
			Content: "Surface meta: Aliased", Body: "Aliased", Importance: 0.8, Veracity: "unknown",
			MetadataJSON: "{}", OwnedMemoryID: false, CreatedAt: "2026-12-02T00:00:00Z", UpdatedAt: "2026-12-02T00:00:00Z",
		},
	} {
		if err := b.sharedStore.recordKeyUpsert(ctx, nil, slot); err != nil {
			t.Fatal(err)
		}
	}
	// Overwrite alias:k1 v2 history memory_id with a legacy sf_ reference and add an unrelated active key k3.
	if _, err := b.sharedStore.keysDB.ExecContext(ctx, `UPDATE shared_key_history SET memory_id = 'sf_legacy_ref_999' WHERE key = 'alias:k1' AND version = 2`); err != nil {
		t.Fatal(err)
	}
	r3, _ := callSharedRemember(t, s.URL, map[string]any{"key": "unrelated:k3", "content": "Keep me"})
	id3 := r3["memory_id"].(string)

	// Inject atomic index rollback trigger on shared_key_slots DELETE for alias:k2.
	if _, err := b.sharedStore.keysDB.ExecContext(ctx, `
		CREATE TRIGGER fail_alias_k2_delete BEFORE DELETE ON shared_key_slots
		WHEN OLD.key = 'alias:k2'
		BEGIN SELECT RAISE(ABORT, 'PRIVATE_TRIGGER_SECRET_ERR'); END;
	`); err != nil {
		t.Fatal(err)
	}

	// Primary forget succeeds and preserves primary result even when index cleanup fails and rolls back!
	logBuf.Reset()
	delOut, delErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": sharedID, "bank": "default"}, "codex")
	if delErr || delOut["status"] != "deleted" || delOut["memory_id"] != sharedID {
		t.Fatalf("expected primary forget result preserved on index rollback, got isErr=%v out=%#v", delErr, delOut)
	}
	if strings.Contains(logBuf.String(), "PRIVATE_TRIGGER_SECRET_ERR") || strings.Contains(logBuf.String(), sharedID) {
		t.Fatalf("logs leaked private SQLite error or memory ID: %s", logBuf.String())
	}
	// Both alias:k1 and alias:k2 must still exist and neither history row may be marked superseded (atomic rollback!).
	s1, _ := b.sharedStore.getSlotByKey(ctx, "alias:k1")
	s2, _ := b.sharedStore.getSlotByKey(ctx, "alias:k2")
	h1, _ := b.sharedStore.loadKeyHistory(ctx, "alias:k1")
	if s1 == nil || s2 == nil || h1[0]["active"] != true {
		t.Fatalf("rollback failed: s1=%#v s2=%#v h1=%#v", s1, s2, h1)
	}

	// Drop trigger and retire directly -> both alias:k1 (with legacy sf_ history memory_id!) and alias:k2 retire cleanly, k3 untouched.
	if _, err := b.sharedStore.keysDB.ExecContext(ctx, `DROP TRIGGER fail_alias_k2_delete`); err != nil {
		t.Fatal(err)
	}
	retired, rErr := b.sharedStore.retireSlotsByMemoryID(ctx, sharedID)
	if rErr != nil || retired != 2 {
		t.Fatalf("expected 2 retired slots, got retired=%d err=%v", retired, rErr)
	}
	s1After, _ := b.sharedStore.getSlotByKey(ctx, "alias:k1")
	s2After, _ := b.sharedStore.getSlotByKey(ctx, "alias:k2")
	s3After, _ := b.sharedStore.getSlotByKey(ctx, "unrelated:k3")
	h1After, _ := b.sharedStore.loadKeyHistory(ctx, "alias:k1")
	h2After, _ := b.sharedStore.loadKeyHistory(ctx, "alias:k2")
	if s1After != nil || s2After != nil || s3After == nil || s3After.CurrentMemoryID != id3 {
		t.Fatalf("post-retire slot state wrong: s1=%#v s2=%#v s3=%#v", s1After, s2After, s3After)
	}
	if h1After[0]["active"] != false || h1After[0]["memory_id"] != "sf_legacy_ref_999" || h2After[0]["active"] != false {
		t.Fatalf("legacy sf_ history or alias history not marked superseded: h1=%#v h2=%#v", h1After, h2After)
	}
}

func TestUnifiedValidateInvalidateAndBatchSync(t *testing.T) {
	f := newUnifiedDeleteFixture(t)
	b, s, _ := startUnifiedDeleteBridge(t, f, true)
	ctx := context.Background()

	seedKey := func(k string) string {
		out, isErr := callSharedRemember(t, s.URL, map[string]any{"key": k, "content": "Body for " + k})
		if isErr || out["stored"] != true {
			t.Fatalf("seed %s failed: %#v", k, out)
		}
		return out["memory_id"].(string)
	}

	idInv := seedKey("val:inv")
	idSurf := seedKey("val:surf")
	idValDel := seedKey("val:del")
	idBatchDel := seedKey("batch:del")
	idBatchInv := seedKey("batch:inv")

	// Seed surfaceWorking with idSurf so mnemosyne_validate(store="surface") succeeds upstream in unified mode.
	f.mu.Lock()
	f.surfaceWorking[idSurf] = map[string]any{"id": idSurf, "content": "surface copy"}
	f.mu.Unlock()

	// 1. mnemosyne_invalidate and mnemosyne_validate(invalidate/update/store=surface/named-bank) never retire!
	f.resetCounters()
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_invalidate", map[string]any{"memory_id": idInv, "bank": "default"}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": idInv, "action": "invalidate", "bank": "default"}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": idInv, "action": "update", "new_content": "Updated", "bank": "default"}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": idSurf, "action": "delete", "store": "surface"}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": idValDel, "action": "delete", "bank": "chatgpt"}, "codex")
	if gets, _, _, _, _ := f.counts(); gets != 0 {
		t.Fatalf("non-default/non-delete validate/invalidate made extra get calls: %d", gets)
	}
	for _, k := range []string{"val:inv", "val:surf", "val:del"} {
		if slot, _ := b.sharedStore.getSlotByKey(ctx, k); slot == nil {
			t.Fatalf("key %s retired unexpectedly", k)
		}
	}

	// 2. mnemosyne_validate(action="delete", store="private", bank="default") retires after post-get absence.
	f.resetCounters()
	vOut, vErr := callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": idValDel, "action": "delete", "store": "private", "bank": "default"}, "codex")
	if vErr || vOut["status"] != "validation_delete" {
		t.Fatalf("validate delete failed: isErr=%v out=%#v", vErr, vOut)
	}
	if gets, _, _, _, _ := f.counts(); gets != 1 {
		t.Fatalf("expected 1 post-get for validate delete, got %d", gets)
	}
	if slot, _ := b.sharedStore.getSlotByKey(ctx, "val:del"); slot != nil {
		t.Fatalf("val:del not retired after validation_delete: %#v", slot)
	}

	// 2b. mnemosyne_validate(action="delete") with omitted bank relies on explicit bank="default" in response + 1 post-get.
	idValOmit := seedKey("val:del:omitted")
	f.resetCounters()
	voOut, voErr := callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": idValOmit, "action": "delete"}, "codex")
	if voErr || voOut["status"] != "validation_delete" {
		t.Fatalf("validate omitted-bank delete failed: isErr=%v out=%#v", voErr, voOut)
	}
	if gets, _, _, _, _ := f.counts(); gets != 1 {
		t.Fatalf("expected 1 post-get for omitted-bank validate delete, got %d", gets)
	}
	if slot, _ := b.sharedStore.getSlotByKey(ctx, "val:del:omitted"); slot != nil {
		t.Fatalf("val:del:omitted not retired: %#v", slot)
	}

	// 3. Batch dry_run, validation failure, runtime failure, named bank, malformed index/results never retire!
	f.resetCounters()
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"dry_run": true,
		"bank":    "default",
		"operations": []any{
			map[string]any{"action": "forget", "memory_id": idBatchDel},
		},
	}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"bank": "default",
		"operations": []any{
			map[string]any{"action": "forget", "memory_id": idBatchDel},
			map[string]any{"action": "forget", "memory_id": "missing_in_batch"},
		},
	}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"bank": "default",
		"operations": []any{
			map[string]any{"action": "unknown_bad_op", "memory_id": idBatchDel},
		},
	}, "codex")
	_, _ = callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"bank": "chatgpt",
		"operations": []any{
			map[string]any{"action": "forget", "memory_id": idBatchDel},
		},
	}, "codex")
	if gets, _, _, _, _ := f.counts(); gets != 0 {
		t.Fatalf("batch dry_run/failure/named-bank made extra get calls: %d", gets)
	}

	// Malformed batch result (wrong index, dry_run item status, mismatched ID, missing bank, missing operations_count) must not retire or call post-get.
	for _, badBatch := range []map[string]any{
		jsonTextToolResult(map[string]any{"status": "ok", "operations_count": 1, "bank": "default", "results": []any{
			map[string]any{"index": 1, "action": "forget", "status": "deleted", "memory_id": idBatchDel},
		}}, false),
		jsonTextToolResult(map[string]any{"status": "ok", "operations_count": 1, "bank": "default", "results": []any{
			map[string]any{"index": 0, "action": "forget", "status": "would_delete", "memory_id": idBatchDel},
		}}, false),
		jsonTextToolResult(map[string]any{"status": "ok", "operations_count": 1, "bank": "default", "results": []any{
			map[string]any{"index": 0, "action": "forget", "status": "deleted", "memory_id": "wrong_id"},
		}}, false),
		jsonTextToolResult(map[string]any{"status": "ok", "operations_count": 1, "results": []any{
			map[string]any{"index": 0, "action": "forget", "status": "deleted", "memory_id": idBatchDel},
		}}, false),
		jsonTextToolResult(map[string]any{"status": "ok", "bank": "default", "results": []any{
			map[string]any{"index": 0, "action": "forget", "status": "deleted", "memory_id": idBatchDel},
		}}, false),
	} {
		f.resetCounters()
		f.setToolResult("mnemosyne_batch", badBatch, true)
		_, _ = callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
			"bank":       "default",
			"operations": []any{map[string]any{"action": "forget", "memory_id": idBatchDel}},
		}, "codex")
		if gets, _, _, _, _ := f.counts(); gets != 0 {
			t.Fatalf("malformed batch triggered post-get: %d", gets)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "batch:del"); slot == nil {
			t.Fatalf("malformed batch retired slot")
		}
	}

	// 4. Successful default batch with indexed forget + unindexed forget + indexed invalidate:
	// only indexed forget gets post-get (1 get total) and retires; invalidate stays indexed.
	rUnidx, _ := callToolWithStatus(t, s.URL, "mnemosyne_remember", map[string]any{"content": "Unindexed in batch", "bank": "default"}, "codex")
	unidxID := rUnidx["memory_id"].(string)

	f.resetCounters()
	bOut, bErr := callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"bank": "default",
		"operations": []any{
			map[string]any{"action": "forget", "memory_id": unidxID},
			map[string]any{"action": "invalidate", "memory_id": idBatchInv},
			map[string]any{"action": "forget", "memory_id": idBatchDel},
		},
	}, "codex")
	if bErr || bOut["status"] != "ok" {
		t.Fatalf("valid batch failed: isErr=%v out=%#v", bErr, bOut)
	}
	if gets, _, _, _, _ := f.counts(); gets != 1 {
		t.Fatalf("expected exactly 1 post-get for single indexed forget in batch, got %d", gets)
	}
	if sDel, _ := b.sharedStore.getSlotByKey(ctx, "batch:del"); sDel != nil {
		t.Fatalf("batch:del not retired: %#v", sDel)
	}
	if sInv, _ := b.sharedStore.getSlotByKey(ctx, "batch:inv"); sInv == nil {
		t.Fatalf("batch:inv retired by invalidate inside batch")
	}

	// 5. Omitted-bank batch relies on explicit bank returned by backend: staging delete makes 0 gets and does not retire; default delete retires after 1 post-get.
	idBatchOmit := seedKey("batch:omit")
	f.mu.Lock()
	f.envBank = "staging"
	f.workingByBank["staging"][idBatchOmit] = map[string]any{"id": idBatchOmit, "content": "staging copy"}
	f.mu.Unlock()
	f.resetCounters()
	bsOut, bsErr := callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"operations": []any{map[string]any{"action": "forget", "memory_id": idBatchOmit}},
	}, "codex")
	if bsErr || bsOut["status"] != "ok" {
		t.Fatalf("omitted-bank staging batch failed: %#v", bsOut)
	}
	if gets, _, _, _, _ := f.counts(); gets != 0 {
		t.Fatalf("expected 0 gets when batch returned bank=staging, got %d", gets)
	}
	if slot, _ := b.sharedStore.getSlotByKey(ctx, "batch:omit"); slot == nil {
		t.Fatalf("staging batch retired default slot")
	}

	f.mu.Lock()
	f.envBank = ""
	f.mu.Unlock()
	f.resetCounters()
	bdOut, bdErr := callToolWithStatus(t, s.URL, "mnemosyne_batch", map[string]any{
		"operations": []any{map[string]any{"action": "forget", "memory_id": idBatchOmit}},
	}, "codex")
	if bdErr || bdOut["status"] != "ok" {
		t.Fatalf("omitted-bank default batch failed: %#v", bdOut)
	}
	if gets, _, _, _, _ := f.counts(); gets != 1 {
		t.Fatalf("expected 1 post-get for omitted-bank default batch, got %d", gets)
	}
	if slot, _ := b.sharedStore.getSlotByKey(ctx, "batch:omit"); slot != nil {
		t.Fatalf("batch:omit not retired: %#v", slot)
	}
}

func TestUnifiedPostGetFailureAndNonUnifiedPreserved(t *testing.T) {
	t.Run("post_get_rpc_error_skips_retirement_and_preserves_primary_result", func(t *testing.T) {
		f := newUnifiedDeleteFixture(t)
		b, s, _ := startUnifiedDeleteBridge(t, f, true)
		ctx := context.Background()

		r1, _ := callSharedRemember(t, s.URL, map[string]any{"key": "posterr:k1", "content": "Body"})
		id1 := r1["memory_id"].(string)

		f.setGetRPCError(-32005, "get rpc timeout", true)
		out, isErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1, "bank": "default"}, "codex")
		if isErr || out["status"] != "deleted" || out["memory_id"] != id1 {
			t.Fatalf("expected primary forget result preserved on post-get failure, got isErr=%v out=%#v", isErr, out)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "posterr:k1"); slot == nil {
			t.Fatalf("slot retired despite post-get RPC error")
		}
	})

	t.Run("non_unified_validate_surface_preserved", func(t *testing.T) {
		f := newUnifiedDeleteFixture(t)
		b, s, _ := startUnifiedDeleteBridge(t, f, false)
		ctx := context.Background()

		if err := b.sharedStore.recordKeyUpsert(ctx, nil, sharedKeySlot{
			Key: "nonunify:surf", CurrentMemoryID: "sf_abc123", Version: 1, Kind: "meta",
			Content: "Surface meta: x", Body: "x", Importance: 0.8, Veracity: "unknown",
			MetadataJSON: "{}", OwnedMemoryID: true, CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z",
		}); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		f.surfaceWorking["sf_abc123"] = map[string]any{"id": "sf_abc123", "content": "Surface meta: x"}
		f.mu.Unlock()

		vOut, vErr := callToolWithStatus(t, s.URL, "mnemosyne_validate", map[string]any{
			"memory_id": "sf_abc123",
			"action":    "invalidate",
			"store":     "surface",
		}, "codex")
		if vErr || vOut["status"] != "validation_invalidate" {
			t.Fatalf("non-unified validate failed: isErr=%v out=%#v", vErr, vOut)
		}
		if slot, _ := b.sharedStore.getSlotByKey(ctx, "nonunify:surf"); slot != nil {
			t.Fatalf("non-unified surface validate invalidate regression: slot=%#v", slot)
		}
	})
}

func TestUnifiedConcurrentSharedWriteAndForget(t *testing.T) {
	f := newUnifiedDeleteFixture(t)
	b, s, _ := startUnifiedDeleteBridge(t, f, true)
	ctx := context.Background()

	const key = "conc:key:1"
	r1, err1 := callSharedRemember(t, s.URL, map[string]any{"key": key, "content": "Initial concurrent v1"})
	if err1 || r1["stored"] != true {
		t.Fatalf("seed failed: %#v", r1)
	}
	id1 := r1["memory_id"].(string)

	startCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)

	var writeOut, forgetOut map[string]any
	var writeErr, forgetErr bool
	go func() {
		defer wg.Done()
		<-startCh
		writeOut, writeErr = callSharedRemember(t, s.URL, map[string]any{"key": key, "content": "Concurrent v2 update"})
	}()
	go func() {
		defer wg.Done()
		<-startCh
		forgetOut, forgetErr = callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1, "bank": "default"}, "codex")
	}()
	close(startCh)
	wg.Wait()

	if forgetErr {
		t.Fatalf("forget returned unexpected tool error: %#v", forgetOut)
	}
	slot, sErr := b.sharedStore.getSlotByKey(ctx, key)
	if sErr != nil {
		t.Fatal(sErr)
	}
	// Either forget ran first (retiring v1 before write created v2), or write ran first
	// (moving the key to v2 before forget saw id1 unindexed/absent).
	if writeErr || writeOut["stored"] != true || slot == nil || slot.Version != 2 || slot.CurrentMemoryID != writeOut["memory_id"] {
		t.Fatalf("inconsistent concurrent outcome: writeErr=%v writeOut=%#v forgetOut=%#v slot=%#v", writeErr, writeOut, forgetOut, slot)
	}
	gOut, gErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": key}, "codex")
	if gErr || gOut["found"] != true || gOut["memory_id"] != slot.CurrentMemoryID {
		t.Fatalf("live get after concurrent write+forget failed: isErr=%v out=%#v", gErr, gOut)
	}
}

func TestUnifiedIndexReadErrorFailsSafe(t *testing.T) {
	f := newUnifiedDeleteFixture(t)
	b, s, logBuf := startUnifiedDeleteBridge(t, f, true)
	ctx := context.Background()

	r1, err1 := callSharedRemember(t, s.URL, map[string]any{"key": "idxerr:k1", "content": "Index error test body"})
	if err1 || r1["stored"] != true {
		t.Fatalf("seed failed: %#v", r1)
	}
	id1 := r1["memory_id"].(string)

	// Drop shared_key_slots in a separate connection to trigger an index read error on forget.
	if _, err := b.sharedStore.keysDB.ExecContext(ctx, `DROP TABLE shared_key_slots`); err != nil {
		t.Fatal(err)
	}
	f.resetCounters()
	logBuf.Reset()
	out, isErr := callToolWithStatus(t, s.URL, "mnemosyne_forget", map[string]any{"memory_id": id1, "bank": "default"}, "codex")
	if isErr || out["status"] != "deleted" || out["memory_id"] != id1 {
		t.Fatalf("expected primary forget result preserved on index read error, got isErr=%v out=%#v", isErr, out)
	}
	if gets, _, _, _, _ := f.counts(); gets != 0 {
		t.Fatalf("expected 0 gets when index read failed, got %d", gets)
	}
	if !strings.Contains(logBuf.String(), "index_read_errors=1") || strings.Contains(logBuf.String(), id1) {
		t.Fatalf("expected sanitized index_read_errors=1 log without raw ID, got: %s", logBuf.String())
	}
}
