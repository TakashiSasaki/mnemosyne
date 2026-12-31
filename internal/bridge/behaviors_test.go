package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type mnemosyneFixture struct {
	mu              sync.Mutex
	server          *httptest.Server
	lastArgs        map[string]map[string]any
	recallCalls     []map[string]any
	recallByQ       map[string][]map[string]any
	getByID         map[string]map[string]any
	sharedStored    []map[string]any
	nextRememberSeq int
}

func newMnemosyneFixture(t *testing.T) *mnemosyneFixture {
	t.Helper()
	mf := &mnemosyneFixture{
		lastArgs:  map[string]map[string]any{},
		recallByQ: map[string][]map[string]any{},
		getByID:   map[string]map[string]any{},
	}
	mf.server = httptest.NewServer(http.HandlerFunc(mf.serve))
	t.Cleanup(mf.server.Close)
	return mf
}

func (mf *mnemosyneFixture) serve(w http.ResponseWriter, r *http.Request) {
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
		w.Header().Set("Mcp-Session-Id", "mnemo-session-1")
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
					"type":       "object",
					"properties": map[string]any{"content": map[string]any{"type": "string"}, "metadata": metaProp, "bank": map[string]any{"type": "string"}},
					"required":   []string{"content"},
				},
			},
			{
				"name":        "mnemosyne_shared_remember",
				"description": "Store compact cross-agent surface memory in a dedicated shared Mnemosyne DB.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"content": map[string]any{"type": "string"}, "kind": map[string]any{"type": "string"}, "metadata": metaProp},
					"required":   []string{"content"},
				},
			},
			{
				"name":        "mnemosyne_recall",
				"description": "Search Mnemosyne for relevant memories.",
				"inputSchema": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"query": map[string]any{"type": "string"}, "limit": map[string]any{"type": "integer"}, "bank": map[string]any{"type": "string"},
						"from_date": map[string]any{"type": "string"}, "to_date": map[string]any{"type": "string"}, "source": map[string]any{"type": "string"},
						"veracity": map[string]any{"type": "string"}, "memory_type": map[string]any{"type": "string"},
					},
					"required": []string{"query"},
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
				"name":        "mnemosyne_get",
				"description": "Retrieve a single memory by its primary key.",
				"inputSchema": map[string]any{
					"type":       "object",
					"properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "bank": map[string]any{"type": "string"}},
					"required":   []string{"memory_id"},
				},
			},
			{
				"name":        "mnemosyne_stats",
				"description": "Show memory statistics.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"bank": map[string]any{"type": "string"}}},
			},
			{
				"name":        "mnemosyne_validate",
				"description": "Validate or update a memory.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "action": map[string]any{"type": "string"}, "new_content": map[string]any{"type": "string"}}},
			},
			{
				"name":        "mnemosyne_update",
				"description": "Update an existing memory.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"memory_id": map[string]any{"type": "string"}, "content": map[string]any{"type": "string"}}},
			},
			{
				"name":        "mnemosyne_remember_canonical",
				"description": "Store a canonical memory.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}, "body": map[string]any{"type": "string"}, "source": map[string]any{"type": "string"}}},
			},
			{
				"name":        "mnemosyne_batch",
				"description": "Run batch memory operations.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"operations": map[string]any{"type": "array"}}},
			},
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"tools": tools}})
	case "tools/call":
		name, _ := msg.Params["name"].(string)
		args, _ := msg.Params["arguments"].(map[string]any)
		mf.mu.Lock()
		mf.lastArgs[name] = args
		mf.mu.Unlock()

		var payload any
		switch name {
		case "mnemosyne_remember":
			content, _ := args["content"].(string)
			bank, _ := args["bank"].(string)
			if bank == "" {
				bank = "default"
			}
			scope, _ := args["scope"].(string)
			if scope == "" {
				scope = "global"
			}
			metaBytes, _ := json.Marshal(args["metadata"])
			if args["metadata"] == nil {
				metaBytes = []byte("{}")
			}
			runes := []rune(content)
			preview := content
			if len(runes) > 100 {
				preview = string(runes[:100])
			}
			mf.mu.Lock()
			if mf.nextRememberSeq == 0 {
				mf.nextRememberSeq = 123
			} else {
				mf.nextRememberSeq++
			}
			memID := fmt.Sprintf("mem_%d", mf.nextRememberSeq)
			mf.getByID[memID] = map[string]any{
				"id":           memID,
				"content":      content,
				"metadata":     string(metaBytes),
				"bank":         bank,
				"scope":        scope,
				"memory_store": "working",
			}
			mf.mu.Unlock()
			payload = map[string]any{
				"status":          "stored",
				"memory_id":       memID,
				"content_preview": preview,
				"bank":            bank,
			}
		case "mnemosyne_forget":
			id, _ := args["memory_id"].(string)
			mf.mu.Lock()
			_, existed := mf.getByID[id]
			delete(mf.getByID, id)
			mf.mu.Unlock()
			st := "not_found"
			if existed {
				st = "deleted"
			}
			payload = map[string]any{"status": st, "memory_id": id}
		case "mnemosyne_shared_remember":
			content, _ := args["content"].(string)
			kind, _ := args["kind"].(string)
			if kind == "" {
				kind = "meta"
			}
			surface := computeSurfaceContent(content, kind)
			runes := []rune(surface)
			preview := surface
			if len(runes) > 120 {
				preview = string(runes[:120])
			}
			mf.mu.Lock()
			mf.sharedStored = append(mf.sharedStored, args)
			mf.mu.Unlock()
			payload = map[string]any{
				"status":          "stored_shared",
				"memory_id":       "sf_123",
				"content_preview": preview,
				"shared_db":       "/tmp/shared.db",
				"kind":            kind,
			}
		case "mnemosyne_recall", "mnemosyne_shared_recall":
			q, _ := args["query"].(string)
			mf.mu.Lock()
			mf.recallCalls = append(mf.recallCalls, args)
			hits := mf.recallByQ[q]
			mf.mu.Unlock()
			if hits == nil {
				hits = []map[string]any{}
			}
			payload = map[string]any{
				"status":  "ok",
				"query":   q,
				"count":   len(hits),
				"results": hits,
				"bank":    "default",
			}
		case "mnemosyne_get":
			id, _ := args["memory_id"].(string)
			mf.mu.Lock()
			mem, ok := mf.getByID[id]
			mf.mu.Unlock()
			if !ok {
				payload = map[string]any{"status": "not_found", "memory_id": id}
			} else {
				payload = map[string]any{"status": "ok", "memory": mem}
			}
		case "mnemosyne_stats":
			payload = map[string]any{
				"provider": "mnemosyne",
				"stats": map[string]any{
					"total_memories": 26,
					"mode":           "beam",
					"beam": map[string]any{
						"working_memory":  map[string]any{"total": 294},
						"episodic_memory": map[string]any{"total": 7},
					},
				},
			}
		case "mnemosyne_validate":
			payload = map[string]any{
				"status":           "validation_attest",
				"memory_id":        "sf_123",
				"previous_content": strings.Repeat("あ", 200),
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

func startMnemosyneBridge(t *testing.T, mf *mnemosyneFixture) (*Bridge, *httptest.Server) {
	t.Helper()
	b, err := New(context.Background(), Config{
		BackendURL:     mf.server.URL + "/mcp",
		Version:        "0.1.0+test",
		RequestTimeout: 2 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		DefaultAuthor:  "agy",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)
	return b, s
}

func callToolJSON(t *testing.T, serverURL, toolName string, args map[string]any) map[string]any {
	t.Helper()
	_, resp, _ := rpc(t, serverURL, "tools/call", map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	res := rpcResult(t, resp)
	content := res["content"].([]any)
	text := content[0].(map[string]any)["text"].(string)
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("unmarshal tool JSON: %v (raw=%s)", err, text)
	}
	return out
}

func TestB1SharedRememberLengthEnforcementAndEnrichment(t *testing.T) {
	mf := newMnemosyneFixture(t)
	_, s := startMnemosyneBridge(t, mf)

	// 1) Over 1000 effective characters -> rejected with clear error and no backend write.
	longText := strings.Repeat("あ", 995) // + "Surface meta: " (14 chars) = 1009 > 1000
	rej := callToolJSON(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content": longText,
		"kind":    "meta",
	})
	if rej["status"] != "rejected_too_long" || rej["truncated"] != true || rej["max_write_chars"] != float64(1000) {
		t.Fatalf("expected rejected_too_long response, got: %#v", rej)
	}
	if !strings.Contains(rej["error"].(string), "1000-character") {
		t.Fatalf("expected error message explaining 1000-character limit: %#v", rej)
	}
	mf.mu.Lock()
	if len(mf.sharedStored) != 0 {
		t.Fatalf("expected 0 backend writes on over-length shared_remember, got %d", len(mf.sharedStored))
	}
	mf.mu.Unlock()

	// 2) Over 2000 characters on remember / update / validate / canonical / batch -> rejected without backend call.
	overWrite := strings.Repeat("あ", 2001)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemosyne_remember", map[string]any{"content": overWrite}},
		{"mnemosyne_update", map[string]any{"memory_id": "m1", "content": overWrite}},
		{"mnemosyne_validate", map[string]any{"memory_id": "m1", "action": "update", "new_content": overWrite}},
		{"mnemosyne_remember_canonical", map[string]any{"name": "k", "body": overWrite}},
		{"mnemosyne_batch", map[string]any{"operations": []any{map[string]any{"op": "remember", "content": overWrite}}}},
	} {
		out := callToolJSON(t, s.URL, tc.tool, tc.args)
		if out["status"] != "rejected_too_long" || out["max_write_chars"] != float64(2000) {
			t.Fatalf("%s: expected rejected_too_long, got %#v", tc.tool, out)
		}
		mf.mu.Lock()
		_, called := mf.lastArgs[tc.tool]
		mf.mu.Unlock()
		if called {
			t.Fatalf("%s: backend was called despite exceeding write limit", tc.tool)
		}
	}

	// 2) Within 500 effective characters -> stored with full length & stored_content returned,
	//    plus array metadata normalized (B4) and written_by populated (B5).
	compactText := "Mnemosyne共有メモ改善検証 [written_by: codex @ 2026-11-23]"
	okResp := callToolJSON(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content":  compactText,
		"kind":     "meta",
		"metadata": []any{"Mnemosyne", "test"},
	})
	if okResp["status"] != "stored_shared" || okResp["truncated"] != false {
		t.Fatalf("unexpected stored_shared response: %#v", okResp)
	}
	expectedSurface := "Surface meta: " + compactText
	if okResp["stored_content"] != expectedSurface {
		t.Fatalf("stored_content mismatch: got %v want %v", okResp["stored_content"], expectedSurface)
	}
	if int(okResp["stored_length"].(float64)) != utf8.RuneCountInString(expectedSurface) {
		t.Fatalf("stored_length mismatch: %#v", okResp)
	}
	if okResp["attributed_to"] != "codex" || okResp["content_has_written_by_footer"] != true || okResp["metadata_normalized"] != true {
		t.Fatalf("attribution or metadata normalization missing: %#v", okResp)
	}
	mf.mu.Lock()
	sentMeta := mf.lastArgs["mnemosyne_shared_remember"]["metadata"].(map[string]any)
	mf.mu.Unlock()
	if sentMeta["written_by"] != "codex" {
		t.Fatalf("expected metadata.written_by=codex, got %#v", sentMeta)
	}
}

func TestBatchRememberCarriesWriteAttribution(t *testing.T) {
	mf := newMnemosyneFixture(t)
	_, s := startMnemosyneBridge(t, mf)

	for _, tc := range []struct {
		name  string
		actor string
		want  string
	}{
		{name: "client name", want: "copilot"},
		{name: "batch author", actor: "agent-zero", want: "agent-zero"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{
				"operations": []any{
					map[string]any{"action": "remember", "content": "A synthetic memory."},
					map[string]any{"action": "remember", "content": "A second memory. [written_by: gemini]", "metadata": []any{"example"}},
					map[string]any{"action": "remember", "content": "A third memory.", "metadata": map[string]any{"written_by": "explicit"}},
					map[string]any{"action": "update", "memory_id": "m1", "content": "Edited text."},
				},
			}
			if tc.actor != "" {
				args["author_id"] = tc.actor
			}
			_, resp, _ := rpc(t, s.URL, "tools/call", map[string]any{
				"name":      "mnemosyne_batch",
				"arguments": args,
				"_meta": map[string]any{
					"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
					"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "Microsoft Copilot Studio", "version": "1"},
					"io.modelcontextprotocol/clientCapabilities": map[string]any{},
				},
			})
			rpcResult(t, resp)

			mf.mu.Lock()
			forwarded := mf.lastArgs["mnemosyne_batch"]["operations"]
			mf.mu.Unlock()
			ops, ok := forwarded.([]any)
			if !ok || len(ops) != 4 {
				t.Fatalf("expected four forwarded operations, got %#v", forwarded)
			}
			for i, want := range []string{tc.want, "gemini", "explicit"} {
				op := ops[i].(map[string]any)
				meta, _ := op["metadata"].(map[string]any)
				if meta["written_by"] != want {
					t.Errorf("operation %d metadata = %#v, want written_by=%q", i, meta, want)
				}
			}
			if tags := ops[1].(map[string]any)["metadata"].(map[string]any)["tags"]; tags == nil {
				t.Error("tag array was lost during attribution")
			}
			if _, ok := ops[3].(map[string]any)["metadata"]; ok {
				t.Error("attribution was added to an update")
			}
		})
	}
}

func TestB3RecallFullAndB1TruncationAnnotations(t *testing.T) {
	mf := newMnemosyneFixture(t)
	full7141 := strings.Repeat("X", 7141)
	mf.recallByQ["long doc"] = []map[string]any{
		{
			"id":            "mem_long",
			"content":       full7141,
			"score":         0.42,
			"dense_score":   0.60,
			"fts_score":     0.40,
			"importance":    0.80,
			"recency_decay": 0.90,
		},
	}
	mf.getByID["mem_long"] = map[string]any{
		"id":       "mem_long",
		"content":  full7141,
		"metadata": `{"written_by":"agy"}`,
	}

	_, s := startMnemosyneBridge(t, mf)

	// 1) Normal mnemosyne_recall and mnemosyne_shared_recall return full 7141-char content untruncated.
	for _, tool := range []string{"mnemosyne_recall", "mnemosyne_shared_recall"} {
		rec := callToolJSON(t, s.URL, tool, map[string]any{"query": "long doc"})
		if rec["any_truncated"] != false || rec["recall_content_cap"] != float64(DefaultRecallCap) {
			t.Fatalf("%s: expected any_truncated=false, got: %#v", tool, rec)
		}
		hit0 := rec["results"].([]any)[0].(map[string]any)
		if hit0["truncated"] != false || hit0["content_length"] != float64(7141) || hit0["content"] != full7141 {
			t.Fatalf("%s: unexpected hit truncation metadata: len=%v truncated=%v", tool, hit0["content_length"], hit0["truncated"])
		}
	}

	// 2) mnemosyne_recall_full also returns full content via mnemosyne_get.
	fullRec := callToolJSON(t, s.URL, "mnemosyne_recall_full", map[string]any{"query": "long doc"})
	if fullRec["full_fetch"] != true || fullRec["any_truncated"] != false {
		t.Fatalf("expected full_fetch=true and any_truncated=false, got: %#v", fullRec)
	}
	fullHit := fullRec["results"].([]any)[0].(map[string]any)
	if fullHit["content"] != full7141 || fullHit["content_length"] != float64(7141) || fullHit["truncated"] != false || fullHit["full_content_fetched"] != true {
		t.Fatalf("expected full 7141-char content from mnemosyne_recall_full, got: %#v", fullHit)
	}
}

func TestB6ZeroResultTokenFallbackAndB9CJKHybridReranking(t *testing.T) {
	mf := newMnemosyneFixture(t)
	// Full 3-word query returns 0 hits from upstream (simulating strict lexical gate),
	// while token "mnemosyne" returns 2 hits: one unrelated CJK char-scatter hit with fts=1.0,
	// and one true semantic + token match hit with higher vec score.
	mf.recallByQ["mnemosyne"] = []map[string]any{
		{
			"id":            "unrelated_cjk_scatter",
			"content":       "# Gemma 4 第25層の拒否介入実験計画 改善と課題の検討",
			"score":         0.489,
			"dense_score":   0.2917,
			"fts_score":     1.0,
			"keyword_score": 1.0,
			"importance":    0.94,
			"recency_decay": 0.898,
		},
		{
			"id":            "true_mnemosyne_note",
			"content":       "Mnemosyne 共有メモの改善要望と課題一覧",
			"score":         0.382,
			"dense_score":   0.46,
			"fts_score":     0.56,
			"keyword_score": 0.56,
			"importance":    0.90,
			"recency_decay": 0.75,
		},
	}

	_, s := startMnemosyneBridge(t, mf)

	out := callToolJSON(t, s.URL, "mnemosyne_recall", map[string]any{
		"query": "Mnemosyne の 改善 要望",
		"limit": 5,
	})
	if out["fallback_used"] != true || out["fallback_strategy"] != "token_decomposition" {
		t.Fatalf("expected B6 token_decomposition fallback, got: %#v", out)
	}
	results := out["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("expected 2 results after fallback, got %d", len(results))
	}
	first := results[0].(map[string]any)
	second := results[1].(map[string]any)
	if first["id"] != "true_mnemosyne_note" {
		t.Fatalf("expected true_mnemosyne_note to rank #1 after B9 hybrid CJK re-ranking, got first=%#v second=%#v", first, second)
	}
	if first["reranked"] != true || first["upstream_score"] != float64(0.382) {
		t.Fatalf("expected reranked=true and preserved upstream_score, got: %#v", first)
	}
}

func TestStartupReportsCatalogDrift(t *testing.T) {
	mf := newMnemosyneFixture(t)
	var logs bytes.Buffer
	b, err := New(context.Background(), Config{
		BackendURL:     mf.server.URL + "/mcp",
		Version:        "0.2.0+test",
		RequestTimeout: 2 * time.Second,
		Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	for _, want := range []string{"level=WARN", "backend catalog differs from release at startup", expectedCatalogFingerprint, b.catalogFingerprint} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("startup log is missing %q", want)
		}
	}
}

func TestRecallFiltersSurviveFallbackAndIdentifierRescue(t *testing.T) {
	for _, name := range []string{"mnemosyne_recall", "mnemosyne_recall_full"} {
		t.Run(name, func(t *testing.T) {
			mf := newMnemosyneFixture(t)
			_, s := startMnemosyneBridge(t, mf)
			args := map[string]any{
				"query": "release_425 smoke", "bank": "default",
				"from_date": "2026-12-01", "to_date": "2026-12-06", "source": " exact ",
				"veracity": "stated", "memory_type": "decision",
			}
			out := callToolJSON(t, s.URL, name, args)
			if out["count"] != float64(0) {
				t.Fatalf("expected no matches, got %v", out)
			}
			mf.mu.Lock()
			defer mf.mu.Unlock()
			var fallback, rescue bool
			for _, sent := range mf.recallCalls {
				for _, field := range []string{"bank", "from_date", "to_date", "source", "veracity", "memory_type"} {
					if sent[field] != args[field] {
						t.Errorf("lost %s in backend call %v", field, sent)
					}
				}
				fallback = fallback || sent["query"] != args["query"]
				rescue = rescue || (sent["query"] == args["query"] && sent["importance_weight"] == float64(0))
			}
			if !fallback || !rescue {
				t.Fatalf("expected token fallback and identifier rescue, got %v", mf.recallCalls)
			}
		})
	}
}

func TestB8StatsActiveBeamTotalAndDeleteHeadHandlers(t *testing.T) {
	mf := newMnemosyneFixture(t)
	_, s := startMnemosyneBridge(t, mf)

	statsResp := callToolJSON(t, s.URL, "mnemosyne_stats", map[string]any{})
	stats := statsResp["stats"].(map[string]any)
	if stats["legacy_total_memories"] != float64(26) || stats["active_beam_total_memories"] != float64(301) {
		t.Fatalf("expected legacy=26 and active_beam=301, got: %#v", stats)
	}

	valResp := callToolJSON(t, s.URL, "mnemosyne_validate", map[string]any{"memory_id": "sf_123", "action": "attest"})
	if valResp["previous_content_truncated"] != true || valResp["previous_content_length"] != float64(200) {
		t.Fatalf("expected validate previous_content truncation metadata, got: %#v", valResp)
	}

	// Verify HEAD /mcp -> 200 and DELETE /mcp with Mcp-Session-Id -> 204
	headReq, _ := http.NewRequest(http.MethodHead, s.URL+"/mcp", nil)
	headRes, err := http.DefaultClient.Do(headReq)
	if err != nil || headRes.StatusCode != http.StatusOK {
		t.Fatalf("HEAD /mcp failed: %v %v", err, headRes)
	}
	_ = headRes.Body.Close()

	delReq, _ := http.NewRequest(http.MethodDelete, s.URL+"/mcp", nil)
	delReq.Header.Set("Mcp-Session-Id", "old-session-id")
	delRes, err := http.DefaultClient.Do(delReq)
	if err != nil || delRes.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /mcp with session ID failed: %v %v", err, delRes)
	}
	_ = delRes.Body.Close()
}

func TestMetadataPayloadOnlyAndRecallDescriptions(t *testing.T) {
	mf := newMnemosyneFixture(t)
	_, s := startMnemosyneBridge(t, mf)

	_, listResp, _ := rpc(t, s.URL, "tools/list", map[string]any{})
	tools := rpcResult(t, listResp)["tools"].([]any)
	toolMap := map[string]map[string]any{}
	for _, raw := range tools {
		tm := raw.(map[string]any)
		toolMap[tm["name"].(string)] = tm
	}

	for _, name := range []string{"mnemosyne_remember", "mnemosyne_shared_remember"} {
		tm := toolMap[name]
		if tm == nil {
			t.Fatalf("missing tool %s in tools/list", name)
		}
		props := tm["inputSchema"].(map[string]any)["properties"].(map[string]any)
		metaDesc, _ := props["metadata"].(map[string]any)["description"].(string)
		if !strings.Contains(metaDesc, metadataPayloadOnlyNote) {
			t.Fatalf("%s metadata description missing payload-only note: %q", name, metaDesc)
		}
	}

	for _, name := range []string{"mnemosyne_recall", "mnemosyne_recall_full", "mnemosyne_shared_recall"} {
		tm := toolMap[name]
		if tm == nil {
			t.Fatalf("missing tool %s in tools/list", name)
		}
		desc, _ := tm["description"].(string)
		if !strings.Contains(desc, recallMetadataNote) {
			t.Fatalf("%s description missing recall metadata note: %q", name, desc)
		}
	}
}

func TestDefaultBankSchemaGuidanceAndWarningLog(t *testing.T) {
	mf := newMnemosyneFixture(t)
	var logBuf bytes.Buffer
	b, err := New(context.Background(), Config{
		BackendURL:          mf.server.URL + "/mcp",
		ServerName:          "mnemosyne",
		Version:             "0.1.0+test",
		RequestTimeout:      5 * time.Second,
		ProbeTimeout:        2 * time.Second,
		KeepAliveInterval:   time.Hour,
		MaxWriteChars:       2000,
		MaxSharedWriteChars: 1000,
		DefaultAuthor:       "agy",
		Logger:              slog.New(slog.NewTextHandler(&logBuf, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)

	_, listResp, _ := rpc(t, s.URL, "tools/list", map[string]any{})
	tools := rpcResult(t, listResp)["tools"].([]any)
	toolMap := map[string]map[string]any{}
	for _, raw := range tools {
		tm := raw.(map[string]any)
		toolMap[tm["name"].(string)] = tm
	}

	for _, name := range []string{"mnemosyne_remember", "mnemosyne_recall", "mnemosyne_recall_full", "mnemosyne_get", "mnemosyne_stats"} {
		tm := toolMap[name]
		if tm == nil {
			t.Fatalf("missing tool %s", name)
		}
		props := tm["inputSchema"].(map[string]any)["properties"].(map[string]any)
		bankDesc, _ := props["bank"].(map[string]any)["description"].(string)
		if !strings.Contains(bankDesc, defaultBankGuidance) {
			t.Fatalf("%s bank description missing defaultBankGuidance: %q", name, bankDesc)
		}
		if name == "mnemosyne_get" && !strings.Contains(bankDesc, "bank='surface'") {
			t.Fatalf("mnemosyne_get bank description lost surface routing note: %q", bankDesc)
		}
	}

	// Non-default bank should still succeed (not blocked) while logging a warning.
	out := callToolJSON(t, s.URL, "mnemosyne_remember", map[string]any{
		"content": "isolated bank test [written_by: agy @ 2026-12-14]",
		"bank":    "custom_isolated",
	})
	if out["status"] != "stored" {
		t.Fatalf("expected non-default bank call to succeed, got %#v", out)
	}
	if !strings.Contains(logBuf.String(), "non-default memory bank requested") || !strings.Contains(logBuf.String(), "bank_scope=non_default") || !strings.Contains(logBuf.String(), "call_ref=") {
		t.Fatalf("expected redacted warning log for non-default bank, got: %s", logBuf.String())
	}
	if strings.Contains(logBuf.String(), "custom_isolated") {
		t.Fatalf("warning log leaked raw non-default bank name: %s", logBuf.String())
	}
}

func TestUnifySharedToDefaultBank(t *testing.T) {
	mf := newMnemosyneFixture(t)
	tmpDir := t.TempDir()
	b, err := New(context.Background(), Config{
		BackendURL:           mf.server.URL + "/mcp",
		ServerName:           "mnemosyne",
		Version:              "0.1.0+test",
		RequestTimeout:       5 * time.Second,
		ProbeTimeout:         2 * time.Second,
		KeepAliveInterval:    time.Hour,
		MaxWriteChars:        2000,
		MaxSharedWriteChars:  1000,
		DefaultAuthor:        "agy",
		SharedDBPath:         tmpDir + "/shared.db",
		UnifySharedToDefault: true,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)

	// 0. initialize returns unifiedDefaultInstructions and cleaned descriptions.
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0"}, nil)
	cs, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: s.URL + "/mcp"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if instr := cs.InitializeResult().Instructions; !strings.Contains(instr, "Single shared bank:") || !strings.Contains(instr, "Inflow routes & extraction guidance:") || !strings.Contains(instr, "Identifiers & metadata:") || !strings.Contains(instr, "guide:mnemosyne:usage") || !strings.Contains(instr, "policy:canonical:registry") {
		t.Fatalf("expected unifiedDefaultInstructions with entry-point pointers in initialize, got: %q", instr)
	}
	resList, err := cs.ListResources(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListResources failed: %v", err)
	}
	foundGuide := false
	for _, r := range resList.Resources {
		if r.URI == mnemosyneUsageGuideURI {
			foundGuide = true
		}
	}
	if !foundGuide {
		t.Fatalf("expected %s in ListResources, got %#v", mnemosyneUsageGuideURI, resList.Resources)
	}
	guideRes, err := cs.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: mnemosyneUsageGuideURI})
	if err != nil {
		t.Fatalf("ReadResource failed: %v", err)
	}
	if len(guideRes.Contents) != 1 || !strings.Contains(guideRes.Contents[0].Text, "Single Shared Bank Policy") || !strings.Contains(guideRes.Contents[0].Text, "guide:mnemosyne:usage") || !strings.Contains(guideRes.Contents[0].Text, "policy:canonical:registry") {
		t.Fatalf("unexpected ReadResource contents: %#v", guideRes.Contents)
	}
	_, listResp, _ := rpc(t, s.URL, "tools/list", map[string]any{})
	seenPointers := map[string]bool{}
	for _, raw := range rpcResult(t, listResp)["tools"].([]any) {
		tm := raw.(map[string]any)
		name, _ := tm["name"].(string)
		desc, _ := tm["description"].(string)
		switch name {
		case "mnemosyne_remember":
			if !strings.Contains(desc, `mnemosyne_shared_get(key="guide:mnemosyne:usage")`) {
				t.Fatalf("expected guide:mnemosyne:usage pointer in mnemosyne_remember description: %q", desc)
			}
			seenPointers[name] = true
		case "mnemosyne_shared_remember":
			if strings.Contains(desc, "stay private") || !strings.Contains(desc, "unified 'default' bank") || !strings.Contains(desc, `mnemosyne_shared_get(key="guide:mnemosyne:usage")`) {
				t.Fatalf("unexpected mnemosyne_shared_remember description: %q", desc)
			}
			seenPointers[name] = true
		case "mnemosyne_shared_get":
			if strings.Contains(desc, "shared surface DB") || !strings.Contains(desc, "unified 'default' bank") || !strings.Contains(desc, "guide:mnemosyne:usage") || !strings.Contains(desc, "policy:canonical:registry") {
				t.Fatalf("unexpected mnemosyne_shared_get description: %q", desc)
			}
			seenPointers[name] = true
		case "mnemosyne_remember_canonical":
			if !strings.Contains(desc, `mnemosyne_shared_get(key="policy:canonical:registry")`) {
				t.Fatalf("expected policy:canonical:registry pointer in mnemosyne_remember_canonical description: %q", desc)
			}
			seenPointers[name] = true
		case "mnemosyne_recall_full":
			if strings.Contains(desc, "500-character") {
				t.Fatalf("stale 500-character note in mnemosyne_recall_full: %q", desc)
			}
		}
	}
	for _, reqName := range []string{"mnemosyne_remember", "mnemosyne_shared_remember", "mnemosyne_shared_get", "mnemosyne_remember_canonical"} {
		if !seenPointers[reqName] {
			t.Fatalf("expected %s in tools/list", reqName)
		}
	}

	// 1. Keyed mnemosyne_shared_remember writes into default bank via mnemosyne_remember.
	res1 := callToolJSON(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content":    "Unified default rule v1",
		"kind":       "meta",
		"key":        "policy:test:unify",
		"importance": 0.9,
		"veracity":   "stated",
	})
	if res1["status"] != "stored_shared" || res1["store"] != "default" || res1["revision_status"] != "created" {
		t.Fatalf("unexpected keyed shared_remember result: %#v", res1)
	}
	id1, _ := res1["memory_id"].(string)
	mf.mu.Lock()
	if len(mf.sharedStored) != 0 {
		t.Fatalf("expected 0 writes to upstream shared surface, got %d", len(mf.sharedStored))
	}
	if mf.lastArgs["mnemosyne_remember"]["bank"] != "default" {
		t.Fatalf("expected mnemosyne_remember bank='default', got %#v", mf.lastArgs["mnemosyne_remember"])
	}
	mf.mu.Unlock()

	// 2. Updating same key supersedes old default-bank memory and keeps version=2.
	res2 := callToolJSON(t, s.URL, "mnemosyne_shared_remember", map[string]any{
		"content": "Unified default rule v2",
		"kind":    "meta",
		"key":     "policy:test:unify",
	})
	if res2["revision_status"] != "updated" || res2["version"] != float64(2) {
		t.Fatalf("expected updated v2, got %#v", res2)
	}
	id2, _ := res2["memory_id"].(string)

	// 3. mnemosyne_shared_get by key and by memory_id both succeed.
	byKey := callToolJSON(t, s.URL, "mnemosyne_shared_get", map[string]any{"key": "policy:test:unify"})
	if byKey["memory_id"] != id2 || byKey["version"] != float64(2) {
		t.Fatalf("unexpected shared_get by key: %#v", byKey)
	}
	_ = callToolJSON(t, s.URL, "mnemosyne_shared_get", map[string]any{"memory_id": id1})
	mf.mu.Lock()
	if mf.lastArgs["mnemosyne_get"]["bank"] != "default" || mf.lastArgs["mnemosyne_get"]["memory_id"] != id1 {
		t.Fatalf("expected mnemosyne_shared_get by ID to route to mnemosyne_get(default), got %#v", mf.lastArgs["mnemosyne_get"])
	}
	mf.mu.Unlock()

	// 4. mnemosyne_shared_recall searches default bank with widened upstreamLimit >= 50.
	mf.mu.Lock()
	mf.recallByQ["Unified default rule v2"] = []map[string]any{
		{"id": id2, "content": "Unified default rule v2", "fts_score": 1.0, "dense_score": 0.9, "importance": 0.8},
	}
	mf.mu.Unlock()
	rec := callToolJSON(t, s.URL, "mnemosyne_shared_recall", map[string]any{"query": "Unified default rule v2", "limit": 3})
	if rec["bank"] != "default" {
		t.Fatalf("expected shared_recall to route to default bank, got %#v", rec)
	}
	mf.mu.Lock()
	if mf.lastArgs["mnemosyne_recall"]["bank"] != "default" {
		t.Fatalf("expected mnemosyne_recall bank='default', got %#v", mf.lastArgs["mnemosyne_recall"])
	}
	if toFloat64(mf.lastArgs["mnemosyne_recall"]["limit"]) < 50 {
		t.Fatalf("expected widened upstream limit >= 50, got %#v", mf.lastArgs["mnemosyne_recall"]["limit"])
	}
	mf.mu.Unlock()

	// 5. mnemosyne_get(store='surface') routes to default bank.
	_ = callToolJSON(t, s.URL, "mnemosyne_get", map[string]any{"memory_id": id1, "store": "surface"})
	mf.mu.Lock()
	if mf.lastArgs["mnemosyne_get"]["bank"] != "default" || mf.lastArgs["mnemosyne_get"]["memory_id"] != id1 {
		t.Fatalf("expected mnemosyne_get(store='surface') to route to default bank, got %#v", mf.lastArgs["mnemosyne_get"])
	}
	mf.mu.Unlock()
}

func TestResolveConfinedExportPath(t *testing.T) {
	dir := t.TempDir()
	// Bare filename resolves inside exportDir
	p, errMsg := resolveConfinedExportPath(dir, "backup.json")
	if errMsg != "" || !strings.HasPrefix(p, dir) || !strings.HasSuffix(p, "backup.json") {
		t.Fatalf("expected valid bare filename, got p=%q err=%q", p, errMsg)
	}
	// Traversal rejected
	if _, errMsg := resolveConfinedExportPath(dir, "../escape.json"); errMsg == "" {
		t.Fatal("expected traversal path to be rejected")
	}
	if _, errMsg := resolveConfinedExportPath(dir, "/etc/passwd.json"); errMsg == "" {
		t.Fatal("expected absolute path outside exportDir to be rejected")
	}
	// Non-.json rejected
	if _, errMsg := resolveConfinedExportPath(dir, "backup.txt"); errMsg == "" {
		t.Fatal("expected non-.json path to be rejected")
	}
}

func TestCanonicalOpsBridge(t *testing.T) {
	if !isMutationTool("mnemosyne_move_canonical") {
		t.Fatal("expected mnemosyne_move_canonical to be classified as a mutation tool")
	}
	if !isMutationTool("mnemosyne_forget_canonical") {
		t.Fatal("expected mnemosyne_forget_canonical to be classified as a mutation tool")
	}

	lim := behaviorLimits{UnifySharedToDefault: true, MaxWriteChars: 65000}
	remCanon := &mcp.Tool{Name: "mnemosyne_remember_canonical", Description: "Store canonical fact. Scoped privately to this profile."}
	adjustToolDefinition(remCanon, lim)
	if !strings.Contains(remCanon.Description, "default' bank") || !strings.Contains(remCanon.Description, `mnemosyne_shared_get(key="policy:canonical:registry")`) {
		t.Fatalf("unexpected mnemosyne_remember_canonical description: %q", remCanon.Description)
	}
	for _, name := range []string{"mnemosyne_recall_canonical", "mnemosyne_forget_canonical", "mnemosyne_move_canonical"} {
		tool := &mcp.Tool{Name: name, Description: "This operation is private to that owner."}
		adjustToolDefinition(tool, lim)
		if !strings.Contains(tool.Description, "default' bank") {
			t.Fatalf("expected unified default bank description for %s, got %q", name, tool.Description)
		}
		if name == "mnemosyne_recall_canonical" && !strings.Contains(tool.Description, `mnemosyne_shared_get(key="policy:canonical:registry")`) {
			t.Fatalf("expected policy:canonical:registry pointer for %s, got %q", name, tool.Description)
		}
	}

	// Success normalization for move_canonical
	resMoved := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"moved","owner_id":"default","bank":"default","version":2,"moved_rows":2,"store":"canonical"}`}},
	}
	postprocessToolCall(context.Background(), nil, "mnemosyne_move_canonical", nil, preprocessState{}, resMoved)
	var moved map[string]any
	if err := json.Unmarshal([]byte(resMoved.Content[0].(*mcp.TextContent).Text), &moved); err != nil {
		t.Fatalf("unmarshal moved result: %v", err)
	}
	if resMoved.IsError || moved["ok"] != true || moved["stored"] != true {
		t.Fatalf("unexpected moved normalization: isError=%v payload=%#v", resMoved.IsError, moved)
	}

	// Unchanged normalization for move_canonical
	resUnchanged := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: `{"status":"unchanged","owner_id":"default","bank":"default","version":1,"moved_rows":0,"store":"canonical"}`}},
	}
	postprocessToolCall(context.Background(), nil, "mnemosyne_move_canonical", nil, preprocessState{}, resUnchanged)
	var unchanged map[string]any
	if err := json.Unmarshal([]byte(resUnchanged.Content[0].(*mcp.TextContent).Text), &unchanged); err != nil {
		t.Fatalf("unmarshal unchanged result: %v", err)
	}
	if resUnchanged.IsError || unchanged["ok"] != true || unchanged["stored"] != false {
		t.Fatalf("unexpected unchanged normalization: isError=%v payload=%#v", resUnchanged.IsError, unchanged)
	}

	// Conflict error preserves SLOT_CONFLICT and sets isError=true, stored=false
	resConflict := &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: `{"error":"target canonical slot already exists: (dst, k)","error_code":"SLOT_CONFLICT","owner_id":"default","bank":"default","store":"canonical"}`}},
	}
	postprocessToolCall(context.Background(), nil, "mnemosyne_move_canonical", nil, preprocessState{}, resConflict)
	var conflict map[string]any
	if err := json.Unmarshal([]byte(resConflict.Content[0].(*mcp.TextContent).Text), &conflict); err != nil {
		t.Fatalf("unmarshal conflict result: %v", err)
	}
	if !resConflict.IsError || conflict["ok"] != false || conflict["stored"] != false || conflict["error_code"] != "SLOT_CONFLICT" {
		t.Fatalf("unexpected conflict normalization: isError=%v payload=%#v", resConflict.IsError, conflict)
	}
}
