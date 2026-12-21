package bridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type fullGetMockBackend struct {
	mu           sync.Mutex
	server       *httptest.Server
	callRefs     []string
	reqMetas     []map[string]any
	getCalls     []string
	recallCalls  int
	delayGet     time.Duration
	handleGet    func(id string, extraIDs []string, callNum int) (payload map[string]any, meta map[string]any, isErr bool, httpStatus int)
	recallItems  []map[string]any
	recallBank   string
	includeDrift bool
}

func newFullGetMockBackend(t *testing.T) *fullGetMockBackend {
	t.Helper()
	m := &fullGetMockBackend{recallBank: "default"}
	m.server = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.server.Close)
	return m
}

func (m *fullGetMockBackend) serve(w http.ResponseWriter, r *http.Request) {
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

	if ref := r.Header.Get(callRefHeader); ref != "" && msg.Method == "tools/call" {
		m.mu.Lock()
		m.callRefs = append(m.callRefs, ref)
		m.mu.Unlock()
	}

	w.Header().Set("Content-Type", "application/json")
	switch msg.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "mock-sess-1")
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
		tools := []map[string]any{
			{
				"name":        "mnemosyne_recall",
				"description": "Recall",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string"},
						"bank":  map[string]any{"type": "string"},
						"limit": map[string]any{"type": "integer"},
					},
					"required": []string{"query"},
				},
			},
			{
				"name":        "mnemosyne_get",
				"description": "Get",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"memory_id": map[string]any{"type": "string"},
						"bank":      map[string]any{"type": "string"},
					},
					"required": []string{"memory_id"},
				},
			},
			{
				"name":        "mnemosyne_shared_remember",
				"description": "Shared remember",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"content": map[string]any{"type": "string"}},
					"required":   []string{"content"},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		name, _ := msg.Params["name"].(string)
		args, _ := msg.Params["arguments"].(map[string]any)
		meta, _ := msg.Params["_meta"].(map[string]any)
		m.mu.Lock()
		m.reqMetas = append(m.reqMetas, meta)
		m.mu.Unlock()

		switch name {
		case "mnemosyne_recall":
			m.mu.Lock()
			m.recallCalls++
			callN := m.recallCalls
			items := make([]map[string]any, len(m.recallItems))
			for i, it := range m.recallItems {
				cp := make(map[string]any, len(it))
				for k, v := range it {
					cp[k] = v
				}
				items[i] = cp
			}
			bank := m.recallBank
			m.mu.Unlock()
			var resItems []map[string]any
			if q, _ := args["query"].(string); callN == 1 || !strings.Contains(q, "empty") {
				resItems = items
			}
			out := map[string]any{"status": "ok", "bank": bank, "count": len(resItems), "results": resItems}
			b, _ := json.Marshal(out)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": string(b)}}},
			})
		case "mnemosyne_get":
			id, _ := args["memory_id"].(string)
			var extraIDs []string
			if rawExtras, ok := meta[fullGetV1MetaKey].([]any); ok {
				for _, e := range rawExtras {
					if s, ok := e.(string); ok {
						extraIDs = append(extraIDs, s)
					}
				}
			}
			m.mu.Lock()
			m.getCalls = append(m.getCalls, id)
			callNum := len(m.getCalls)
			delay := m.delayGet
			fn := m.handleGet
			m.mu.Unlock()
			if delay > 0 {
				time.Sleep(delay)
			}
			var payload, respMeta map[string]any
			var isErr bool
			var status int
			if fn != nil {
				payload, respMeta, isErr, status = fn(id, extraIDs, callNum)
			} else {
				payload = map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}}
			}
			if status >= 400 {
				w.WriteHeader(status)
				return
			}
			b, _ := json.Marshal(payload)
			resObj := map[string]any{
				"content": []map[string]any{{"type": "text", "text": string(b)}},
				"isError": isErr,
			}
			if respMeta != nil {
				resObj["_meta"] = respMeta
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": resObj})
		}
	}
}

func startMockBridge(t *testing.T, m *fullGetMockBackend, configure func(*Config)) (*Bridge, *httptest.Server, *bytes.Buffer) {
	t.Helper()
	var logs bytes.Buffer
	cfg := Config{
		BackendURL:     m.server.URL + "/mcp",
		Version:        "test",
		RequestTimeout: 2 * time.Second,
		Logger:         slog.New(slog.NewJSONHandler(&logs, nil)),
	}
	if configure != nil {
		configure(&cfg)
	}
	b, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)
	return b, s, &logs
}

type completionEntry struct {
	Msg                   string `json:"msg"`
	Tool                  string `json:"tool"`
	CallRef               string `json:"call_ref"`
	DurationMS            int64  `json:"duration_ms"`
	LockWaitMS            int64  `json:"lock_wait_ms"`
	Outcome               string `json:"outcome"`
	BackendResultBytes    int    `json:"backend_result_bytes"`
	BackendCalls          int    `json:"backend_calls"`
	BackendTotalBytes     int    `json:"backend_total_bytes"`
	BackendErrors         int    `json:"backend_errors"`
	FallbackCalls         int    `json:"fallback_calls"`
	IdentifierRescueCalls int    `json:"identifier_rescue_calls"`
	FullRequested         int    `json:"full_requested"`
	FullFetched           int    `json:"full_fetched"`
	FullNotFound          int    `json:"full_not_found"`
	FullFailed            int    `json:"full_failed"`
	FullPartials          int    `json:"full_partials"`
	FullGetV1Hits         int    `json:"full_get_v1_hits"`
}

func parseCompletions(t *testing.T, logs *bytes.Buffer) []completionEntry {
	t.Helper()
	var out []completionEntry
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var e completionEntry
		if err := json.Unmarshal(line, &e); err != nil {
			t.Fatalf("bad log line %s: %v", line, err)
		}
		if e.Msg == "MCP tool call completed" {
			out = append(out, e)
		}
	}
	return out
}

func TestRecallFullSingleCompletionSharedRefAndCounters(t *testing.T) {
	m := newFullGetMockBackend(t)
	m.recallBank = "custom_bank"
	m.recallItems = []map[string]any{
		{"id": "secret-id-1", "content": "secret-preview-1"},
		{"id": "secret-id-2", "content": "secret-preview-2"},
		{"id": "secret-id-3", "content": "secret-preview-3"},
	}
	m.handleGet = func(id string, extraIDs []string, callNum int) (map[string]any, map[string]any, bool, int) {
		return map[string]any{
				"status": "ok",
				"memory": map[string]any{"id": id, "content": "secret-full-" + id, "metadata": map[string]any{"n": 42}},
			}, map[string]any{
				fullGetV1MetaKey: []any{
					map[string]any{"id": "secret-id-2", "status": "ok", "content": "secret-full-2", "metadata": map[string]any{"tag": "x"}},
					map[string]any{"id": "secret-id-3", "status": "not_found"},
				},
			}, false, 200
	}

	b, s, logs := startMockBridge(t, m, nil)
	_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{
		"name":      "mnemosyne_recall_full",
		"arguments": map[string]any{"query": "secret-query-token", "bank": "custom_bank"},
	})
	res := rpcResult(t, resp)
	if res["isError"] == true {
		t.Fatalf("unexpected error: %v", res)
	}
	s.Close()
	_ = b.Close()

	logText := logs.String()
	for _, forbidden := range []string{"secret-query-token", "secret-id-", "secret-preview-", "secret-full-", "custom_bank", "fixture-client"} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("log leaked %q: %s", forbidden, logText)
		}
	}

	comps := parseCompletions(t, logs)
	if len(comps) != 1 {
		t.Fatalf("expected exactly 1 completion, got %d: %s", len(comps), logText)
	}
	c := comps[0]
	if c.Tool != "mnemosyne_recall_full" || c.Outcome != "ok" {
		t.Fatalf("unexpected completion tool/outcome: %+v", c)
	}
	if nonce, err := hex.DecodeString(c.CallRef); err != nil || len(nonce) != 16 {
		t.Fatalf("invalid call_ref: %q", c.CallRef)
	}
	if c.BackendCalls != 2 || c.BackendTotalBytes <= c.BackendResultBytes || c.BackendErrors != 0 {
		t.Fatalf("unexpected backend metrics: %+v", c)
	}
	if c.FullRequested != 3 || c.FullFetched != 2 || c.FullNotFound != 1 || c.FullFailed != 0 || c.FullPartials != 1 || c.FullGetV1Hits != 2 {
		t.Fatalf("unexpected full counters: %+v", c)
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.callRefs) != 2 || m.callRefs[0] != c.CallRef || m.callRefs[1] != c.CallRef {
		t.Fatalf("expected shared call_ref %q across backend calls, got %v", c.CallRef, m.callRefs)
	}
	if !strings.Contains(logText, `"msg":"non-default memory bank requested"`) || !strings.Contains(logText, c.CallRef) {
		t.Fatalf("expected non-default bank warning with shared call_ref: %s", logText)
	}
}

func TestSharedGetCompletionContinuationAndErrorRedaction(t *testing.T) {
	m := newFullGetMockBackend(t)
	_, s, logs := startMockBridge(t, m, func(cfg *Config) {
		cfg.UnifySharedToDefault = true
	})

	_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{
		"name":      "mnemosyne_shared_get",
		"arguments": map[string]any{"memory_id": "id-secret-1"},
	})
	res := rpcResult(t, resp)
	if res["isError"] == true {
		t.Fatalf("unexpected error: %v", res)
	}

	// Continuation guard on mnemosyne_shared_get.
	_, contResp, _ := rpc(t, s.URL, "tools/call", map[string]any{
		"name":         "mnemosyne_shared_get",
		"arguments":    map[string]any{"memory_id": "id-1"},
		"requestState": "bad-continuation",
	})
	if contResp["error"] == nil {
		t.Fatalf("expected JSON-RPC error for continuation input: %v", contResp)
	}

	comps := parseCompletions(t, logs)
	if len(comps) != 2 {
		t.Fatalf("expected 2 completions, got %d", len(comps))
	}
	if comps[0].Tool != "mnemosyne_shared_get" || comps[0].BackendCalls != 1 || comps[0].BackendResultBytes == 0 || comps[0].BackendTotalBytes == 0 {
		t.Fatalf("unexpected shared_get completion: %+v", comps[0])
	}
	if comps[1].Tool != "mnemosyne_shared_get" || comps[1].Outcome != "rpc_error" {
		t.Fatalf("unexpected continuation completion: %+v", comps[1])
	}
	if strings.Contains(logs.String(), "id-secret-1") {
		t.Fatalf("shared_get completion leaked ID: %s", logs.String())
	}
}

func TestMaintenanceLockFailureRedactsPathAndLogsRef(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "secret-maint-lock-name")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}

	m := newFullGetMockBackend(t)
	_, s, logs := startMockBridge(t, m, func(cfg *Config) {
		cfg.MaintenanceLock = lockPath
		cfg.RequestTimeout = 100 * time.Millisecond
	})
	_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{
		"name":      "mnemosyne_get",
		"arguments": map[string]any{"memory_id": "m1"},
	})
	if resp["error"] == nil {
		t.Fatalf("expected lock timeout error, got %v", resp)
	}
	errJSON, _ := json.Marshal(resp["error"])
	if strings.Contains(string(errJSON), "secret-maint-lock-name") {
		t.Fatalf("error leaked lock path: %s", errJSON)
	}
	logText := logs.String()
	if strings.Contains(logText, "secret-maint-lock-name") {
		t.Fatalf("log leaked lock path: %s", logText)
	}
	if !strings.Contains(logText, `"msg":"tool maintenance lock failed"`) ||
		!strings.Contains(logText, `"class":"timeout"`) ||
		!strings.Contains(logText, `"call_ref":"`) ||
		!strings.Contains(logText, `"lock_wait_ms":`) {
		t.Fatalf("missing expected maintenance lock failure fields: %s", logText)
	}
}

func TestFullGetV1Outcomes(t *testing.T) {
	makeItems := func(n, recallCap int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range n {
			out[i] = map[string]any{
				"id":        strings.Join([]string{"id", string(rune('a' + i))}, "-"),
				"content":   strings.Repeat("x", recallCap),
				"truncated": true,
			}
		}
		return out
	}

	t.Run("one_result_no_extension", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		m.recallItems = makeItems(1, DefaultRecallCap)
		_, s, logs := startMockBridge(t, m, nil)
		res := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "q", "limit": 12})
		if res["full_fetch"] != true || res["any_truncated"] != false {
			t.Fatalf("unexpected result: %v", res)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.getCalls) != 1 || m.reqMetas[1][fullGetV1MetaKey] != nil {
			t.Fatalf("expected 1 plain get call, got calls=%v meta=%v", m.getCalls, m.reqMetas)
		}
		comps := parseCompletions(t, logs)
		if len(comps) != 1 || comps[0].FullRequested != 1 || comps[0].FullFetched != 1 || comps[0].FullGetV1Hits != 0 {
			t.Fatalf("unexpected completion: %+v", comps)
		}
	})

	t.Run("over_10_results_batches", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		// Exercise the truncation boundary for all twelve hits without
		// spending the mock's request deadline decoding 1.2 MB under -race.
		const batchCap = 128
		m.recallItems = makeItems(12, batchCap)
		m.handleGet = func(id string, extraIDs []string, callNum int) (map[string]any, map[string]any, bool, int) {
			entries := make([]any, 0, len(extraIDs))
			for _, eid := range extraIDs {
				entries = append(entries, map[string]any{
					"id":       eid,
					"status":   "ok",
					"content":  "full-" + eid,
					"metadata": map[string]any{"count": 9007199254740993, "empty": nil},
				})
			}
			return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}},
				map[string]any{fullGetV1MetaKey: entries}, false, 200
		}
		_, s, logs := startMockBridge(t, m, func(cfg *Config) {
			cfg.RecallCap = batchCap
		})
		res := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "q", "limit": 12})
		results := res["results"].([]any)
		if len(results) != 12 {
			t.Fatalf("expected 12 results, got %d", len(results))
		}
		m.mu.Lock()
		getCount := len(m.getCalls)
		m.mu.Unlock()
		if getCount != 2 {
			t.Fatalf("expected 2 batched get calls for 12 items, got %d", getCount)
		}
		comps := parseCompletions(t, logs)
		if comps[0].FullRequested != 12 || comps[0].FullFetched != 12 || comps[0].FullGetV1Hits != 10 {
			t.Fatalf("unexpected counters: %+v", comps[0])
		}
	})

	t.Run("legacy_core_no_extension_and_invalid_prefix_fallback", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		m.recallItems = makeItems(4, DefaultRecallCap)
		m.handleGet = func(id string, extraIDs []string, callNum int) (map[string]any, map[string]any, bool, int) {
			if callNum == 1 {
				return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}},
					map[string]any{fullGetV1MetaKey: []any{
						map[string]any{"id": "id-b", "status": "ok", "content": "full-id-b"},
						map[string]any{"id": "wrong-id", "status": "ok", "content": "bad"},
					}}, false, 200
			}
			return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}}, nil, false, 200
		}
		_, s, logs := startMockBridge(t, m, nil)
		res := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "q", "limit": 12})
		if res["any_truncated"] != false {
			t.Fatalf("expected all 4 fetched via fallback, got %v", res)
		}
		m.mu.Lock()
		getCalls := append([]string(nil), m.getCalls...)
		m.mu.Unlock()
		if len(getCalls) != 3 || getCalls[0] != "id-a" || getCalls[1] != "id-c" || getCalls[2] != "id-d" {
			t.Fatalf("expected fallback gets for id-c, id-d only, got %v", getCalls)
		}
		comps := parseCompletions(t, logs)
		if comps[0].FullGetV1Hits != 1 || comps[0].FullFetched != 4 {
			t.Fatalf("unexpected counters: %+v", comps[0])
		}
	})

	t.Run("primary_contradiction_ignores_meta_and_no_retry", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		m.recallItems = makeItems(3, DefaultRecallCap)
		m.handleGet = func(id string, extraIDs []string, callNum int) (map[string]any, map[string]any, bool, int) {
			if callNum == 1 {
				return map[string]any{"status": "ok", "memory": map[string]any{"id": "mismatched-primary", "content": "bad"}},
					map[string]any{fullGetV1MetaKey: []any{
						map[string]any{"id": "id-b", "status": "ok", "content": "should-be-ignored"},
					}}, false, 200
			}
			return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}}, nil, false, 200
		}
		_, s, logs := startMockBridge(t, m, nil)
		res := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "q", "limit": 12})
		if res["any_truncated"] != true {
			t.Fatalf("expected any_truncated=true due to primary failure, got %v", res)
		}
		m.mu.Lock()
		getCalls := append([]string(nil), m.getCalls...)
		m.mu.Unlock()
		if len(getCalls) != 3 || getCalls[0] != "id-a" || getCalls[1] != "id-b" || getCalls[2] != "id-c" {
			t.Fatalf("expected no retry of id-a and fallback for id-b, id-c, got %v", getCalls)
		}
		comps := parseCompletions(t, logs)
		if comps[0].FullFailed != 1 || comps[0].FullFetched != 2 || comps[0].FullGetV1Hits != 0 || comps[0].FullPartials != 1 {
			t.Fatalf("unexpected counters: %+v", comps[0])
		}
	})

	t.Run("caller_spoofing_stripped_on_request_and_response", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		m.handleGet = func(id string, extraIDs []string, callNum int) (map[string]any, map[string]any, bool, int) {
			return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "ok"}},
				map[string]any{fullGetV1MetaKey: []any{map[string]any{"id": "leak", "status": "ok", "content": "secret"}}}, false, 200
		}
		_, s, _ := startMockBridge(t, m, nil)
		_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{
			"name":      "mnemosyne_get",
			"arguments": map[string]any{"memory_id": "id-a", "bank": "default"},
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
				"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "fixture-client", "version": "1.0"},
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
				fullGetV1MetaKey: []string{"spoofed-id"},
			},
		})
		res := rpcResult(t, resp)
		if meta, ok := res["_meta"].(map[string]any); ok && meta[fullGetV1MetaKey] != nil {
			t.Fatalf("response leaked reserved _meta key: %v", meta)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		if len(m.reqMetas) != 1 || m.reqMetas[0][fullGetV1MetaKey] != nil {
			t.Fatalf("request forwarded spoofed _meta key: %v", m.reqMetas)
		}
	})

	t.Run("timeout_preserves_partial_public_result", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		m.recallItems = []map[string]any{
			{"id": "id-a", "content": strings.Repeat("x", 10), "truncated": true},
			{"id": "id-b", "content": strings.Repeat("x", 10), "truncated": true},
		}
		m.delayGet = 300 * time.Millisecond
		_, s, logs := startMockBridge(t, m, func(cfg *Config) {
			cfg.RequestTimeout = 150 * time.Millisecond
			cfg.RecallCap = 10
		})
		res := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "q"})
		if res["full_fetch"] != true || res["any_truncated"] != true {
			t.Fatalf("expected partial public result on timeout, got %v", res)
		}
		comps := parseCompletions(t, logs)
		if len(comps) != 1 || comps[0].Outcome != "ok" || comps[0].FullFailed != 2 || comps[0].FullPartials != 1 || comps[0].BackendCalls != 2 || comps[0].BackendErrors != 1 {
			t.Fatalf("unexpected timeout partial completion: %+v", comps)
		}
	})
}

func TestStrictFullGetAndUnifiedValidation(t *testing.T) {
	t.Run("primary_missing_id_and_contradictions_rejected", func(t *testing.T) {
		cases := []struct {
			name    string
			res     *mcp.CallToolResult
			expBank string
			want    string
		}{
			{
				name:    "missing_memory_id_on_ok",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","memory":{"content":"x"}}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "missing_memory_id_on_not_found",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"not_found"}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "wrong_explicit_bank",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","bank":"other","memory":{"id":"id-a","content":"x"}}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "named_bank_matches",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","bank":"named_bank","memory":{"id":"id-a","content":"x"}}`}}},
				expBank: "named_bank",
				want:    "fetched",
			},
			{
				name:    "found_false_contradiction_on_ok",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","found":false,"memory":{"id":"id-a","content":"x"}}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "error_field_contradiction_on_ok",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","error":"boom","memory":{"id":"id-a","content":"x"}}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "not_found_with_non_null_memory_rejected",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"not_found","memory_id":"id-a","memory":{"id":"id-a"}}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "ok_with_mismatched_top_memory_id_rejected",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","memory_id":"other-id","memory":{"id":"id-a","content":"x"}}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name:    "multi_json_rejected",
				res:     &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","memory":{"id":"id-a","content":"x"}}{"extra":1}`}}},
				expBank: "default",
				want:    "failed",
			},
			{
				name: "contradictory_structured_content",
				res: &mcp.CallToolResult{
					Content:           []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","memory":{"id":"id-a","content":"x"}}`}},
					StructuredContent: json.RawMessage(`{"status":"not_found","memory_id":"id-a"}`),
				},
				expBank: "default",
				want:    "failed",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, _ := json.Marshal(tc.res)
				// Ensure Content text and StructuredContent are serialized in standard MCP wire shape.
				wire := map[string]any{"content": []map[string]any{{"type": "text", "text": tc.res.Content[0].(*mcp.TextContent).Text}}}
				if tc.res.StructuredContent != nil {
					wire["structuredContent"] = tc.res.StructuredContent
				}
				raw, _ = json.Marshal(wire)
				item := map[string]any{"id": "id-a", "truncated": true}
				anyTrunc := false
				b := &Bridge{}
				got, _ := applyPrimaryGetResult(b, item, "id-a", tc.expBank, raw, nil, &anyTrunc)
				if got != tc.want {
					t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
				}
			})
		}
	})

	t.Run("extra_entry_strict_fields_and_unicode_ids", func(t *testing.T) {
		jpID1 := strings.Repeat("あ", 100) // 100 runes <= 256, 300 UTF-8 bytes > 256
		jpID2 := strings.Repeat("い", 100)
		jpID3 := strings.Repeat("う", 100)
		m := newFullGetMockBackend(t)
		m.recallItems = []map[string]any{
			{"id": jpID1, "content": "p1", "truncated": true},
			{"id": jpID2, "content": "p2", "truncated": true},
			{"id": jpID3, "content": "p3", "truncated": true},
		}
		m.handleGet = func(id string, extraIDs []string, callNum int) (map[string]any, map[string]any, bool, int) {
			if callNum == 1 {
				return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}},
					map[string]any{fullGetV1MetaKey: []any{
						map[string]any{"id": jpID2, "status": "ok", "content": "full-" + jpID2},
						map[string]any{"id": jpID3, "status": "not_found", "content": "unexpected-field"},
					}}, false, 200
			}
			return map[string]any{"status": "ok", "memory": map[string]any{"id": id, "content": "full-" + id}}, nil, false, 200
		}
		_, s, logs := startMockBridge(t, m, nil)
		res := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "q"})
		if res["any_truncated"] != false {
			t.Fatalf("expected all unicode IDs fetched, got %v", res)
		}
		comps := parseCompletions(t, logs)
		if comps[0].FullGetV1Hits != 1 || comps[0].FullFetched != 3 {
			t.Fatalf("expected jpID2 via extension and jpID3 via fallback, got %+v", comps[0])
		}
	})

	t.Run("intercept_get_if_shared_unified_records_primary_bytes", func(t *testing.T) {
		m := newFullGetMockBackend(t)
		_, s, logs := startMockBridge(t, m, func(cfg *Config) {
			cfg.UnifySharedToDefault = true
		})
		res := callToolJSON(t, s.URL, "mnemosyne_get", map[string]any{"memory_id": "id-a", "store": "surface"})
		if res["status"] != "ok" {
			t.Fatalf("unexpected response: %v", res)
		}
		comps := parseCompletions(t, logs)
		if len(comps) != 1 || comps[0].BackendResultBytes == 0 || comps[0].BackendCalls != 1 {
			t.Fatalf("expected backend_result_bytes > 0 on unified mnemosyne_get, got %+v", comps[0])
		}
	})

	t.Run("validate_shared_write_result_unified_bank_check", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			text string
			want sharedWriteVerdict
		}{
			{"default_bank_ok", `{"status":"stored","memory_id":"m1","bank":"default"}`, sharedWriteVerdictStored},
			{"omitted_bank_ok", `{"status":"stored","memory_id":"m1"}`, sharedWriteVerdictStored},
			{"non_default_bank_rejected", `{"status":"stored","memory_id":"m1","bank":"other"}`, sharedWriteVerdictUnknown},
			{"non_string_bank_rejected", `{"status":"stored","memory_id":"m1","bank":123}`, sharedWriteVerdictUnknown},
		} {
			res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: tc.text}}}
			v := validateSharedWriteResult(res, true)
			if v.verdict != tc.want {
				t.Fatalf("%s: got %v, want %v", tc.name, v.verdict, tc.want)
			}
		}
		// Conflicting bank only in structuredContent must be rejected.
		res := &mcp.CallToolResult{
			Content:           []mcp.Content{&mcp.TextContent{Text: `{"status":"stored","memory_id":"m1"}`}},
			StructuredContent: map[string]any{"status": "stored", "memory_id": "m1", "bank": "other"},
		}
		if v := validateSharedWriteResult(res, true); v.verdict != sharedWriteVerdictUnknown {
			t.Fatalf("expected structuredContent bank conflict to be rejected, got %v", v.verdict)
		}
		// parseBackendGetResult must reject non-default bank.
		getRes := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"ok","bank":"other","memory":{"id":"m1","content":"c"}}`}}}
		if st, _, _, _, _, _ := parseBackendGetResult(getRes, &sharedKeySlot{CurrentMemoryID: "m1", Content: "c"}); st != unifiedSlotBackendError {
			t.Fatalf("expected unifiedSlotBackendError for non-default bank, got %v", st)
		}
	})
}

var _ = mcp.CallToolResult{}
