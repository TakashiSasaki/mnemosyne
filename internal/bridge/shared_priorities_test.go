package bridge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

type sqliteSharedFixture struct {
	mu               sync.Mutex
	server           *httptest.Server
	sharedDBPath     string
	keysDBPath       string
	db               *sql.DB
	privateByBank    map[string]map[string]map[string]any
	getCalls         int
	writeCalls       int
	forgetCalls      []string
	nextDefaultSeq   int
	customEnvelope   map[string]any
	customOneShot    bool
	customGetEnv     map[string]any
	customGetOneShot bool
}

func newSQLiteSharedFixture(t *testing.T) *sqliteSharedFixture {
	t.Helper()
	dir := t.TempDir()
	sharedDBPath := filepath.Join(dir, "shared", "mnemosyne.db")
	keysDBPath := filepath.Join(dir, "shared", "bridge_shared_keys.db")

	st, err := newSharedStore("", sharedDBPath)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()

	db, err := sql.Open("sqlite", sharedDBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	ddl := `
CREATE TABLE IF NOT EXISTS working_memory (
	id TEXT PRIMARY KEY,
	content TEXT NOT NULL,
	source TEXT DEFAULT 'surface_manual',
	timestamp TEXT,
	session_id TEXT DEFAULT 'mcp_shared_surface',
	importance REAL DEFAULT 0.8,
	metadata_json TEXT DEFAULT '{}',
	veracity TEXT DEFAULT 'unknown',
	created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	author_id TEXT,
	author_type TEXT,
	scope TEXT DEFAULT 'global',
	valid_until TEXT,
	superseded_by TEXT
);
CREATE TABLE IF NOT EXISTS episodic_memory (
	id TEXT PRIMARY KEY,
	content TEXT NOT NULL,
	source TEXT DEFAULT 'surface_manual',
	timestamp TEXT,
	session_id TEXT DEFAULT 'mcp_shared_surface',
	importance REAL DEFAULT 0.8,
	metadata_json TEXT DEFAULT '{}',
	veracity TEXT DEFAULT 'unknown',
	created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
	author_id TEXT,
	author_type TEXT,
	scope TEXT DEFAULT 'global',
	valid_until TEXT,
	superseded_by TEXT,
	event_date TEXT,
	event_date_precision TEXT
);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}

	sf := &sqliteSharedFixture{
		sharedDBPath: sharedDBPath,
		keysDBPath:   keysDBPath,
		db:           db,
		privateByBank: map[string]map[string]map[string]any{
			"default": {},
			"chatgpt": {},
		},
	}
	sf.server = httptest.NewServer(http.HandlerFunc(sf.serve))
	t.Cleanup(sf.server.Close)
	return sf
}

func (sf *sqliteSharedFixture) activeSharedCount(t *testing.T) int {
	t.Helper()
	var cnt int
	err := sf.db.QueryRow(`SELECT COUNT(*) FROM working_memory WHERE superseded_by IS NULL AND valid_until IS NULL`).Scan(&cnt)
	if err != nil {
		t.Fatal(err)
	}
	return cnt
}

func (sf *sqliteSharedFixture) setCustomResult(res map[string]any, oneShot bool) {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	sf.customEnvelope = map[string]any{"result": res}
	sf.customOneShot = oneShot
}

func (sf *sqliteSharedFixture) setCustomRPCError(code int, message string, oneShot bool) {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	sf.customEnvelope = map[string]any{
		"error": map[string]any{"code": code, "message": message},
	}
	sf.customOneShot = oneShot
}

func (sf *sqliteSharedFixture) setCustomGetResult(res map[string]any, oneShot bool) {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	sf.customGetEnv = map[string]any{"result": res}
	sf.customGetOneShot = oneShot
}

func (sf *sqliteSharedFixture) setCustomGetRPCError(code int, message string, oneShot bool) {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	sf.customGetEnv = map[string]any{
		"error": map[string]any{"code": code, "message": message},
	}
	sf.customGetOneShot = oneShot
}

func (sf *sqliteSharedFixture) resetCounters() {
	sf.mu.Lock()
	defer sf.mu.Unlock()
	sf.getCalls = 0
	sf.writeCalls = 0
	sf.forgetCalls = nil
}

func (sf *sqliteSharedFixture) serve(w http.ResponseWriter, r *http.Request) {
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
		w.Header().Set("Mcp-Session-Id", "sqlite-shared-session-1")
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
		metaProp := map[string]any{"type": "object", "description": "Optional metadata"}
		tools := []map[string]any{
			{
				"name":        "mnemosyne_remember",
				"description": "Store a durable memory in Mnemosyne.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"content":  map[string]any{"type": "string"},
						"veracity": map[string]any{"type": "string", "default": "unknown"},
						"metadata": metaProp,
						"bank":     map[string]any{"type": "string"},
					},
					"required": []string{"content"},
				},
			},
			{
				"name":        "mnemosyne_shared_remember",
				"description": "Store compact cross-agent surface memory in a dedicated shared Mnemosyne DB.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"content":    map[string]any{"type": "string"},
						"kind":       map[string]any{"type": "string", "default": "meta"},
						"importance": map[string]any{"type": "number", "default": 0.8},
						"veracity":   map[string]any{"type": "string", "default": "unknown"},
						"metadata":   metaProp,
					},
					"required": []string{"content"},
				},
			},
			{
				"name":        "mnemosyne_shared_recall",
				"description": "Search only the shared Mnemosyne surface DB.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"query": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}},
					"required":   []string{"query"},
				},
			},
			{
				"name":        "mnemosyne_shared_forget",
				"description": "Delete one working shared-surface memory by exact ID.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name":        "mnemosyne_forget",
				"description": "Delete one private memory by exact ID.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name":        "mnemosyne_shared_stats",
				"description": "Return shared surface DB path and counts.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
			},
			{
				"name":        "mnemosyne_get",
				"description": "Retrieve a single memory by its primary key.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name":        "mnemosyne_recall",
				"description": "Search Mnemosyne for relevant memories.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"query": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"query"},
				},
			},
			{
				"name":        "mnemosyne_batch",
				"description": "Apply multiple Mnemosyne memory mutations atomically.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"operations": map[string]any{
							"type": "array",
							"items": map[string]any{
								"type": "object",
								"properties": map[string]any{
									"action":   map[string]any{"type": "string"},
									"content":  map[string]any{"type": "string"},
									"veracity": map[string]any{"type": "string"},
									"metadata": map[string]any{"type": "object"},
								},
							},
						},
					},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		name, _ := msg.Params["name"].(string)
		args, _ := msg.Params["arguments"].(map[string]any)
		if name == "mnemosyne_remember" || name == "mnemosyne_shared_remember" {
			sf.mu.Lock()
			sf.writeCalls++
			env := sf.customEnvelope
			if sf.customOneShot {
				sf.customEnvelope = nil
				sf.customOneShot = false
			}
			sf.mu.Unlock()
			if env != nil {
				out := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
				for k, v := range env {
					out[k] = v
				}
				_ = json.NewEncoder(w).Encode(out)
				return
			}
		}
		var payload any

		switch name {
		case "mnemosyne_shared_stats":
			var cnt int
			_ = sf.db.QueryRow(`SELECT COUNT(*) FROM working_memory`).Scan(&cnt)
			payload = map[string]any{
				"provider":  "mnemosyne_shared",
				"shared_db": sf.sharedDBPath,
				"working":   map[string]any{"total": cnt},
				"episodic":  map[string]any{"total": 0},
			}
		case "mnemosyne_shared_remember":
			content, _ := args["content"].(string)
			trimmed := strings.TrimSpace(content)
			kind, _ := args["kind"].(string)
			if kind == "" {
				kind = "meta"
			}
			surfaceContent := computeSurfaceContent(trimmed, kind)
			stableID := computeUpstreamSurfaceID(trimmed)
			metaMap, _ := args["metadata"].(map[string]any)
			if metaMap == nil {
				metaMap = map[string]any{}
			}
			metaMap["shared_memory"] = true
			metaMap["surface_kind"] = kind
			metaMap["write_path"] = "mcp_tool"
			metaBytes, _ := json.Marshal(metaMap)
			now := time.Now().UTC().Format(time.RFC3339)

			// Match upstream BeamMemory.remember dedupe + insert behavior.
			var existingID string
			err := sf.db.QueryRow(`SELECT id FROM working_memory WHERE session_id = 'mcp_shared_surface' AND content = ? LIMIT 1`, surfaceContent).Scan(&existingID)
			if err == nil && existingID != "" {
				_, _ = sf.db.Exec(`UPDATE working_memory SET timestamp = ?, metadata_json = ? WHERE id = ?`, now, string(metaBytes), existingID)
				stableID = existingID
			} else {
				_, insErr := sf.db.Exec(`
					INSERT INTO working_memory (id, content, source, timestamp, session_id, importance, metadata_json, veracity, scope)
					VALUES (?, ?, 'surface_manual', ?, 'mcp_shared_surface', 0.8, ?, 'unknown', 'global')
				`, stableID, surfaceContent, now, string(metaBytes))
				if insErr != nil {
					payload = map[string]any{"error": insErr.Error()}
					break
				}
			}
			runes := []rune(surfaceContent)
			preview := surfaceContent
			if len(runes) > 120 {
				preview = string(runes[:120])
			}
			payload = map[string]any{
				"status":          "stored_shared",
				"memory_id":       stableID,
				"content_preview": preview,
				"shared_db":       sf.sharedDBPath,
				"kind":            kind,
			}
		case "mnemosyne_shared_forget":
			memID, _ := args["memory_id"].(string)
			sf.mu.Lock()
			sf.forgetCalls = append(sf.forgetCalls, memID)
			sf.mu.Unlock()
			res, _ := sf.db.Exec(`DELETE FROM working_memory WHERE id = ?`, memID)
			n, _ := res.RowsAffected()
			st := "not_found"
			if n > 0 {
				st = "deleted"
			}
			payload = map[string]any{"status": st, "memory_id": memID, "shared_db": sf.sharedDBPath}
		case "mnemosyne_shared_recall":
			q, _ := args["query"].(string)
			rows, _ := sf.db.Query(`SELECT id, content, importance FROM working_memory WHERE LOWER(content) LIKE '%' || LOWER(?) || '%' AND superseded_by IS NULL AND valid_until IS NULL`, q)
			var hits []map[string]any
			if rows != nil {
				for rows.Next() {
					var id, c string
					var imp float64
					_ = rows.Scan(&id, &c, &imp)
					hits = append(hits, map[string]any{
						"id":             id,
						"content":        c,
						"importance":     imp,
						"score":          0.75,
						"dense_score":    0.75,
						"fts_score":      0.75,
						"shared_surface": true,
					})
				}
				rows.Close()
			}
			if hits == nil {
				hits = []map[string]any{}
			}
			payload = map[string]any{
				"query":     q,
				"count":     len(hits),
				"shared_db": sf.sharedDBPath,
				"results":   hits,
			}
		case "mnemosyne_remember":
			c, _ := args["content"].(string)
			bank, _ := args["bank"].(string)
			if bank == "" {
				bank = "default"
			}
			metaBytes, _ := json.Marshal(args["metadata"])
			if args["metadata"] == nil {
				metaBytes = []byte("{}")
			}
			sf.mu.Lock()
			sf.nextDefaultSeq++
			id := fmt.Sprintf("priv_mem_%03d", sf.nextDefaultSeq)
			if sf.privateByBank[bank] == nil {
				sf.privateByBank[bank] = map[string]map[string]any{}
			}
			sf.privateByBank[bank][id] = map[string]any{
				"id":           id,
				"content":      c,
				"metadata":     string(metaBytes),
				"scope":        "global",
				"memory_store": "working",
			}
			sf.mu.Unlock()
			payload = map[string]any{"status": "stored", "memory_id": id, "content_preview": c, "bank": bank}
		case "mnemosyne_forget":
			memID, _ := args["memory_id"].(string)
			bank, _ := args["bank"].(string)
			if bank == "" {
				bank = "default"
			}
			sf.mu.Lock()
			sf.forgetCalls = append(sf.forgetCalls, memID)
			_, existed := sf.privateByBank[bank][memID]
			delete(sf.privateByBank[bank], memID)
			sf.mu.Unlock()
			st := "not_found"
			if existed {
				st = "deleted"
			}
			payload = map[string]any{"status": st, "memory_id": memID}
		case "mnemosyne_get":
			sf.mu.Lock()
			sf.getCalls++
			getEnv := sf.customGetEnv
			if sf.customGetOneShot {
				sf.customGetEnv = nil
				sf.customGetOneShot = false
			}
			id, _ := args["memory_id"].(string)
			bank, _ := args["bank"].(string)
			if bank == "" {
				bank = "default"
			}
			mem, ok := sf.privateByBank[bank][id]
			sf.mu.Unlock()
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
		}

		textBytes, _ := json.Marshal(payload)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      msg.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(textBytes)}},
			},
		})
	}
}

func startSQLiteSharedBridge(t *testing.T, sf *sqliteSharedFixture, author string) (*Bridge, *httptest.Server) {
	t.Helper()
	b, err := New(context.Background(), Config{
		BackendURL:       sf.server.URL + "/mcp",
		Version:          "0.2.0+test",
		RequestTimeout:   2 * time.Second,
		Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		DefaultAuthor:    author,
		SharedKeysDBPath: sf.keysDBPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)
	return b, s
}

func callToolWithStatus(t *testing.T, serverURL, toolName string, args map[string]any, clientName string) (map[string]any, bool) {
	t.Helper()
	params := map[string]any{
		"name":      toolName,
		"arguments": args,
	}
	if clientName != "" {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": clientName, "version": "1.0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
	}
	_, resp, _ := rpc(t, serverURL, "tools/call", params)
	res := rpcResult(t, resp)
	isErr, _ := res["isError"].(bool)
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal tool JSON: %v (raw=%s)", err, text)
	}
	return out, isErr
}

func TestPriority1SharedGetAndStoreIsolation(t *testing.T) {
	sf := newSQLiteSharedFixture(t)

	// Seed a pre-existing legacy sf_ row directly into working_memory before starting bridge.
	legacyID := "sf_01c01014573cd7f33e7c709b"
	legacyBody := "Legacy shared operational note [written_by: codex @ 2026-11-20]"
	_, err := sf.db.Exec(`
		INSERT INTO working_memory (id, content, source, timestamp, session_id, importance, metadata_json, veracity, scope)
		VALUES (?, ?, 'surface_manual', '2026-11-20T00:00:00', 'mcp_shared_surface', 0.8, '{"shared_memory":true,"surface_kind":"preference"}', 'unknown', 'global')
	`, legacyID, "Surface preference: "+legacyBody)
	if err != nil {
		t.Fatal(err)
	}

	_, s := startSQLiteSharedBridge(t, sf, "agy")

	// 1. Legacy sf_ ID works in 1 call across mnemosyne_shared_get, mnemosyne_get(id),
	//    mnemosyne_get(id, bank='surface'), and mnemosyne_get(id, store='surface').
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemosyne_shared_get", map[string]any{"memory_id": legacyID}},
		{"mnemosyne_get", map[string]any{"memory_id": legacyID}},
		{"mnemosyne_get", map[string]any{"memory_id": legacyID, "bank": "surface"}},
		{"mnemosyne_get", map[string]any{"memory_id": legacyID, "store": "surface"}},
	} {
		out, isErr := callToolWithStatus(t, s.URL, tc.tool, tc.args, "codex")
		if isErr || out["status"] != "ok" || out["found"] != true || out["store"] != "surface" {
			t.Fatalf("%s(%#v): expected ok surface hit, got isErr=%v out=%#v", tc.tool, tc.args, isErr, out)
		}
		mem := out["memory"].(map[string]any)
		if mem["id"] != legacyID || mem["body"] != legacyBody || mem["kind"] != "preference" {
			t.Fatalf("%s(%#v): unexpected memory body/kind: %#v", tc.tool, tc.args, mem)
		}
	}

	// Verify none of the shared surface get calls leaked to upstream private mnemosyne_get!
	sf.mu.Lock()
	if sf.getCalls != 0 {
		t.Fatalf("expected 0 upstream private get calls for shared IDs, got %d", sf.getCalls)
	}
	sf.mu.Unlock()

	// 2. Agent A (agy) stores a shared memory; Agent B (codex) reads it in 1 call by returned ID alone,
	//    and both store and recall responses clearly advertise mnemosyne_shared_get.
	saveOut, saveErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content": "Cross-agent handoff note [written_by: agy @ 2026-11-29]",
		"kind":    "meta",
	}, "antigravity")
	if saveErr || saveOut["stored"] != true || saveOut["get_tool"] != "mnemosyne_shared_get" {
		t.Fatalf("expected stored=true and get_tool=mnemosyne_shared_get, got isErr=%v out=%#v", saveErr, saveOut)
	}
	returnedID := saveOut["memory_id"].(string)
	if !strings.HasPrefix(returnedID, "sf_") {
		t.Fatalf("expected sf_ ID, got %q", returnedID)
	}

	readB1, errB1 := callToolWithStatus(t, s.URL, "mnemosyne_shared_get", map[string]any{"memory_id": returnedID}, "codex")
	if errB1 || readB1["status"] != "ok" || readB1["memory"].(map[string]any)["body"] != "Cross-agent handoff note [written_by: agy @ 2026-11-29]" {
		t.Fatalf("Agent B mnemosyne_shared_get failed: isErr=%v out=%#v", errB1, readB1)
	}

	readB2, errB2 := callToolWithStatus(t, s.URL, "mnemosyne_get", map[string]any{"memory_id": returnedID}, "hermes")
	if errB2 || readB2["status"] != "ok" || readB2["memory"].(map[string]any)["id"] != returnedID {
		t.Fatalf("Agent B mnemosyne_get(sf_...) failed: isErr=%v out=%#v", errB2, readB2)
	}

	recOut, recErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_recall", map[string]any{"query": "handoff"}, "codex")
	if recErr || recOut["get_tool"] != "mnemosyne_shared_get" {
		t.Fatalf("expected shared_recall to advertise get_tool=mnemosyne_shared_get: %#v", recOut)
	}
	hit0 := recOut["results"].([]any)[0].(map[string]any)
	if hit0["get_tool"] != "mnemosyne_shared_get" {
		t.Fatalf("expected shared_recall item to advertise get_tool=mnemosyne_shared_get: %#v", hit0)
	}

	// 3. Store Isolation: personal/private memories CANNOT be read via shared surface tools/options,
	//    and shared memories are not returned when private bank/store is explicitly requested.
	privSave, privErr := callToolWithStatus(t, s.URL, "mnemosyne_remember", map[string]any{
		"content": "Private personal token note [written_by: agy @ 2026-11-29]",
		"bank":    "default",
	}, "antigravity")
	if privErr {
		t.Fatal(privSave)
	}
	privID := privSave["memory_id"].(string)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemosyne_shared_get", map[string]any{"memory_id": privID}},
		{"mnemosyne_get", map[string]any{"memory_id": privID, "store": "surface"}},
		{"mnemosyne_get", map[string]any{"memory_id": privID, "bank": "surface"}},
		{"mnemosyne_get", map[string]any{"memory_id": privID, "bank": "shared"}},
		{"mnemosyne_get", map[string]any{"memory_id": returnedID, "store": "private"}},
		{"mnemosyne_get", map[string]any{"memory_id": returnedID, "bank": "chatgpt"}},
	} {
		isoOut, isoErr := callToolWithStatus(t, s.URL, tc.tool, tc.args, "codex")
		if isoErr || isoOut["status"] != "not_found" || isoOut["found"] != false {
			t.Fatalf("isolation violation on %s(%#v): got isErr=%v out=%#v", tc.tool, tc.args, isoErr, isoOut)
		}
		if isoOut["memory"] != nil {
			t.Fatalf("isolation violation leaked memory on %s(%#v): %#v", tc.tool, tc.args, isoOut)
		}
	}

	// Normal private get still works.
	privGet, privGetErr := callToolWithStatus(t, s.URL, "mnemosyne_get", map[string]any{"memory_id": privID, "bank": "default"}, "antigravity")
	if privGetErr || privGet["status"] != "ok" || privGet["store"] != "private" {
		t.Fatalf("expected private get to succeed, got isErr=%v out=%#v", privGetErr, privGet)
	}
}

func TestPriority2MachineReadableErrorsAndPublicSchemaEnums(t *testing.T) {
	sf := newSQLiteSharedFixture(t)
	_, s := startSQLiteSharedBridge(t, sf, "agy")

	// 1. Verify public tools/list schema exposes exact enum lists for kind and veracity.
	_, listResp, _ := rpc(t, s.URL, "tools/list", map[string]any{})
	tools := rpcResult(t, listResp)["tools"].([]any)
	toolMap := map[string]map[string]any{}
	for _, raw := range tools {
		tm := raw.(map[string]any)
		toolMap[tm["name"].(string)] = tm
	}
	if toolMap["mnemosyne_shared_get"] == nil {
		t.Fatal("expected mnemosyne_shared_get in tools/list")
	}
	srProps := toolMap["mnemosyne_shared_remember"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	gotKinds := srProps["kind"].(map[string]any)["enum"]
	wantKinds := []any{"meta", "preference", "correction", "identity"}
	if !reflect.DeepEqual(gotKinds, wantKinds) {
		t.Fatalf("kind enum mismatch: got %#v want %#v", gotKinds, wantKinds)
	}
	gotVer := srProps["veracity"].(map[string]any)["enum"]
	wantVer := []any{"stated", "inferred", "tool", "imported", "unknown"}
	if !reflect.DeepEqual(gotVer, wantVer) {
		t.Fatalf("veracity enum mismatch: got %#v want %#v", gotVer, wantVer)
	}
	remProps := toolMap["mnemosyne_remember"]["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if !reflect.DeepEqual(remProps["veracity"].(map[string]any)["enum"], wantVer) {
		t.Fatalf("mnemosyne_remember veracity enum mismatch: %#v", remProps["veracity"])
	}

	initialCount := sf.activeSharedCount(t)

	// 2. Rejections must set MCP isError=true, stored=false, ok=false, stable error_code, and add 0 DB rows.
	// 2a) kind='tool'
	badKind, badKindErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content": "Valid note body",
		"kind":    "tool",
	}, "codex")
	if !badKindErr || badKind["stored"] != false || badKind["ok"] != false || badKind["error_code"] != "INVALID_KIND" || badKind["field"] != "kind" || badKind["received"] != "tool" {
		t.Fatalf("expected INVALID_KIND with isError=true, got isErr=%v out=%#v", badKindErr, badKind)
	}
	if !reflect.DeepEqual(badKind["allowed_values"], wantKinds) {
		t.Fatalf("expected allowed_values=%#v, got %#v", wantKinds, badKind["allowed_values"])
	}
	if !strings.Contains(badKind["hint"].(string), "veracity") {
		t.Fatalf("expected helpful veracity hint when kind='tool', got %#v", badKind)
	}

	// 2b) veracity='verified'
	badVer, badVerErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content":  "Valid note body",
		"veracity": "verified",
	}, "codex")
	if !badVerErr || badVer["stored"] != false || badVer["error_code"] != "INVALID_VERACITY" || !reflect.DeepEqual(badVer["allowed_values"], wantVer) {
		t.Fatalf("expected INVALID_VERACITY with isError=true, got isErr=%v out=%#v", badVerErr, badVer)
	}

	// 2c) Over-length content
	tooLong, tooLongErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content": strings.Repeat("あ", 995),
		"kind":    "meta",
	}, "codex")
	if !tooLongErr || tooLong["stored"] != false || tooLong["status"] != "rejected_too_long" || tooLong["error_code"] != "CONTENT_TOO_LONG" {
		t.Fatalf("expected CONTENT_TOO_LONG with isError=true, got isErr=%v out=%#v", tooLongErr, tooLong)
	}

	// 2d) Empty content & raw transcript
	emptyOut, emptyErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{"content": "   "}, "codex")
	if !emptyErr || emptyOut["stored"] != false || emptyOut["error_code"] != "CONTENT_REQUIRED" {
		t.Fatalf("expected CONTENT_REQUIRED, got isErr=%v out=%#v", emptyErr, emptyOut)
	}
	rawConvOut, rawConvErr := callToolWithStatus(t, s.URL, "mnemosyne_shared_remember", map[string]any{"content": "[USER] hello"}, "codex")
	if !rawConvErr || rawConvOut["stored"] != false || rawConvOut["error_code"] != "RAW_CONVERSATION_NOT_ALLOWED" {
		t.Fatalf("expected RAW_CONVERSATION_NOT_ALLOWED, got isErr=%v out=%#v", rawConvErr, rawConvOut)
	}

	if got := sf.activeSharedCount(t); got != initialCount {
		t.Fatalf("expected 0 records added after rejected calls: got %d want %d", got, initialCount)
	}
}

func TestPriority3KeyedUpsertRevisionsAndConflictDetection(t *testing.T) {
	sf := newSQLiteSharedFixture(t)
	b1, s1 := startSQLiteSharedBridge(t, sf, "agy")

	ruleKey := "skill:mnemosyne-mcp:shared-rule"
	bodyA := "Always pass a stable key when revising shared operational rules. [written_by: agy @ 2026-11-29]"
	bodyB := "Always pass a stable key and expected_version when revising shared operational rules. [written_by: agy @ 2026-11-29] [updated_by: codex @ 2026-11-29]"

	// 1. Save body A (1st time) -> revision_status='created', version=1, active count=1.
	r1, err1 := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":      ruleKey,
		"content":  bodyA,
		"kind":     "meta",
		"veracity": "stated",
	}, "antigravity")
	if err1 || r1["stored"] != true || r1["revision_status"] != "created" || r1["version"] != float64(1) {
		t.Fatalf("step 1 (create A) failed: isErr=%v out=%#v", err1, r1)
	}
	idA := r1["memory_id"].(string)
	if sf.activeSharedCount(t) != 1 {
		t.Fatalf("expected 1 active shared memory after create, got %d", sf.activeSharedCount(t))
	}

	// 2. Re-send same key + body A (2nd time) -> revision_status='unchanged', version=1, active count still 1.
	r2, err2 := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":      ruleKey,
		"content":  bodyA,
		"kind":     "meta",
		"veracity": "stated",
	}, "antigravity")
	if err2 || r2["stored"] != true || r2["revision_status"] != "unchanged" || r2["version"] != float64(1) || r2["memory_id"] != idA {
		t.Fatalf("step 2 (idempotent resend A) failed: isErr=%v out=%#v", err2, r2)
	}
	if sf.activeSharedCount(t) != 1 {
		t.Fatalf("expected 1 active shared memory after resend, got %d", sf.activeSharedCount(t))
	}

	// 3. Revise to body B -> revision_status='updated', version=2, active count still 1!
	r3, err3 := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":              ruleKey,
		"content":          bodyB,
		"kind":             "meta",
		"veracity":         "stated",
		"expected_version": 1,
	}, "codex")
	if err3 || r3["stored"] != true || r3["revision_status"] != "updated" || r3["version"] != float64(2) || r3["previous_memory_id"] != idA {
		t.Fatalf("step 3 (update A->B) failed: isErr=%v out=%#v", err3, r3)
	}
	idB := r3["memory_id"].(string)
	if idB == idA {
		t.Fatalf("expected distinct content-addressed ID for B, got %q", idB)
	}
	if sf.activeSharedCount(t) != 1 {
		t.Fatalf("expected strictly 1 active shared memory after A->B revision, got %d", sf.activeSharedCount(t))
	}

	// 4. Another agent retrieves B by the same key in 1 call!
	getB, getBErr := callToolWithStatus(t, s1.URL, "mnemosyne_shared_get", map[string]any{
		"key":             ruleKey,
		"include_history": true,
	}, "hermes")
	if getBErr || getB["status"] != "ok" || getB["version"] != float64(2) || getB["memory_id"] != idB {
		t.Fatalf("step 4 (Agent B get by key) failed: isErr=%v out=%#v", getBErr, getB)
	}
	if getB["memory"].(map[string]any)["body"] != bodyB {
		t.Fatalf("expected bodyB, got %#v", getB["memory"])
	}
	if len(getB["history"].([]any)) != 2 {
		t.Fatalf("expected 2 history entries (v2 active, v1 superseded), got %#v", getB["history"])
	}

	// Old ID idA reports status='superseded', active=false, superseded_by=idB.
	oldLookup, oldErr := callToolWithStatus(t, s1.URL, "mnemosyne_shared_get", map[string]any{"memory_id": idA}, "hermes")
	if oldErr || oldLookup["status"] != "superseded" || oldLookup["active"] != false || oldLookup["superseded_by"] != idB {
		t.Fatalf("expected superseded status for retired idA, got isErr=%v out=%#v", oldErr, oldLookup)
	}

	// 5. Stale-version conflict detection (both expected_version=1 and expected_memory_id=idA, plus expected_version=0).
	conflictVer, conflictVerErr := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":              ruleKey,
		"content":          "Stale overwrite attempt from outdated agent",
		"expected_version": 1,
	}, "agent-zero")
	if !conflictVerErr || conflictVer["stored"] != false || conflictVer["status"] != "conflict" || conflictVer["error_code"] != "VERSION_CONFLICT" {
		t.Fatalf("expected VERSION_CONFLICT on stale expected_version=1, got isErr=%v out=%#v", conflictVerErr, conflictVer)
	}
	if conflictVer["current_version"] != float64(2) || conflictVer["current_memory_id"] != idB || conflictVer["current_body"] != bodyB {
		t.Fatalf("expected conflict payload to report current v2 state, got %#v", conflictVer)
	}

	conflictID, conflictIDErr := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":                ruleKey,
		"content":            "Stale overwrite attempt by old ID",
		"expected_memory_id": idA,
	}, "agent-zero")
	if !conflictIDErr || conflictID["error_code"] != "VERSION_CONFLICT" {
		t.Fatalf("expected VERSION_CONFLICT on stale expected_memory_id, got isErr=%v out=%#v", conflictIDErr, conflictID)
	}

	conflictCreate, conflictCreateErr := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":              ruleKey,
		"content":          "Create-only guard on existing key",
		"expected_version": 0,
	}, "agent-zero")
	if !conflictCreateErr || conflictCreate["error_code"] != "VERSION_CONFLICT" {
		t.Fatalf("expected VERSION_CONFLICT on expected_version=0 for existing key, got isErr=%v out=%#v", conflictCreateErr, conflictCreate)
	}

	// 6. Revert B -> A works cleanly (version=3) without hitting stale/duplicate traps, and survives bridge restart!
	rRevert, revErr := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"key":              ruleKey,
		"content":          bodyA,
		"expected_version": 2,
	}, "antigravity")
	if revErr || rRevert["revision_status"] != "updated" || rRevert["version"] != float64(3) || sf.activeSharedCount(t) != 1 {
		t.Fatalf("revert B->A failed: isErr=%v out=%#v count=%d", revErr, rRevert, sf.activeSharedCount(t))
	}

	// Keyless shared_remember still works alongside keyed rules.
	kl1, kl1Err := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"content": "Ad-hoc keyless shared note [written_by: codex @ 2026-11-29]",
	}, "codex")
	if kl1Err || kl1["stored"] != true || kl1["revision_status"] != "created" {
		t.Fatalf("keyless shared_remember create failed: %#v", kl1)
	}
	kl2, kl2Err := callToolWithStatus(t, s1.URL, "mnemosyne_shared_remember", map[string]any{
		"content": "Ad-hoc keyless shared note [written_by: codex @ 2026-11-29]",
	}, "codex")
	if kl2Err || kl2["stored"] != true || kl2["revision_status"] != "unchanged" {
		t.Fatalf("keyless shared_remember resend failed: %#v", kl2)
	}

	// Close s1/b1 and reopen Bridge 2 against the same disk DBs to confirm persistence across restarts.
	s1.Close()
	_ = b1.Close()

	_, s2 := startSQLiteSharedBridge(t, sf, "agy")
	afterRestart, restartErr := callToolWithStatus(t, s2.URL, "mnemosyne_shared_get", map[string]any{"key": ruleKey}, "codex")
	if restartErr || afterRestart["status"] != "ok" || afterRestart["version"] != float64(3) || afterRestart["memory"].(map[string]any)["body"] != bodyA {
		t.Fatalf("keyed state did not persist across bridge restart: isErr=%v out=%#v", restartErr, afterRestart)
	}
}
