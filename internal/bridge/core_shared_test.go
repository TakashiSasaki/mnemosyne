package bridge

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCoreSharedHistoryBudget(t *testing.T) {
	for _, name := range []string{coreSharedGet, coreSharedRemember, "mnemosyne_get", "mnemosyne_shared_get"} {
		limit := 10 << 20
		if name == coreSharedGet {
			limit = 64 << 20
		}
		if got := backendResponseLimit("tools/call", &mcp.CallToolParams{Name: name}); got != limit {
			t.Fatalf("%s: response budget %d, want %d", name, got, limit)
		}
	}
}

type coreRequest struct {
	Name      string
	Arguments map[string]any
}

type coreFixture struct {
	calls   chan coreRequest
	results chan map[string]any
	config  Config
}

func newCoreFixture(t *testing.T, omit string) *coreFixture {
	t.Helper()
	f := &coreFixture{calls: make(chan coreRequest, 32), results: make(chan map[string]any, 1)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		var msg struct {
			ID     any
			Method string
			Params coreRequest
		}
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			http.Error(w, "invalid request", 400)
			return
		}
		var result map[string]any
		switch msg.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "core-keys")
			result = map[string]any{
				"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "mnemosyne", "version": "test"},
			}
		case "notifications/initialized":
			w.WriteHeader(202)
			return
		case "tools/list":
			var tools []map[string]any
			for _, name := range []string{coreSharedGet, coreSharedRemember, "mnemosyne_get", "mnemosyne_remember",
				"mnemosyne_shared_remember", "mnemosyne_shared_forget", "mnemosyne_forget", "mnemosyne_validate", "mnemosyne_batch"} {
				if name != omit {
					tools = append(tools, map[string]any{"name": name, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}})
				}
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			f.calls <- msg.Params
			select {
			case result = <-f.results:
			default:
				t.Errorf("unexpected backend call %s", msg.Params.Name)
				result = rawTextToolResult("unexpected backend call", true)
			}
		default:
			t.Errorf("unexpected method %s", msg.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result})
	}))
	t.Cleanup(server.Close)
	dbDir := filepath.Join(t.TempDir(), "unused")
	f.config = Config{
		BackendURL: server.URL + "/mcp", Version: "test", RequestTimeout: 2 * time.Second,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		UnifySharedToDefault: true, CoreSharedKeys: true,
		SharedDBPath: filepath.Join(dbDir, "mnemosyne.db"), SharedKeysDBPath: filepath.Join(dbDir, "bridge_shared_keys.db"),
	}
	t.Cleanup(func() {
		if _, err := os.Stat(dbDir); !os.IsNotExist(err) {
			t.Errorf("unified mode touched shared DB directory: %v", err)
		}
		if len(f.calls) != 0 || len(f.results) != 0 {
			t.Errorf("unmatched requests=%d, responses=%d", len(f.calls), len(f.results))
		}
	})
	return f
}

func (f *coreFixture) start(t *testing.T) string {
	t.Helper()
	b, err := New(context.Background(), f.config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if b.sharedStore != nil {
		t.Fatal("Core-managed keys must not allocate a bridge SQLite store")
	}
	server := httptest.NewServer(b.Handler())
	t.Cleanup(server.Close)
	return server.URL
}

func (f *coreFixture) request(t *testing.T, name string) map[string]any {
	t.Helper()
	if len(f.calls) != 1 {
		t.Fatalf("expected exactly one call to %s, got %d calls", name, len(f.calls))
	}
	got := <-f.calls
	if got.Name != name {
		t.Fatalf("called %s, expected %s", got.Name, name)
	}
	return got.Arguments
}

func TestCoreSharedCatalog(t *testing.T) {
	for _, missing := range []string{coreSharedGet, coreSharedRemember} {
		f := newCoreFixture(t, missing)
		if b, err := New(context.Background(), f.config); err == nil {
			_ = b.Close()
			t.Fatalf("startup accepted missing %s", missing)
		}
	}
	f := newCoreFixture(t, "")
	legacy := f.config
	legacy.CoreSharedKeys, legacy.UnifySharedToDefault = false, false
	if b, err := New(context.Background(), legacy); err == nil {
		_ = b.Close()
		t.Fatal("legacy bridge must not create a key DB alongside Core-managed revisions")
	}
	url := f.start(t)
	_, envelope, _ := rpc(t, url, "tools/list", nil)
	names := map[string]bool{}
	for _, raw := range rpcResult(t, envelope)["tools"].([]any) {
		names[raw.(map[string]any)["name"].(string)] = true
	}
	if !names["mnemosyne_shared_get"] || !names["mnemosyne_shared_remember"] {
		t.Fatalf("missing public key tools: %v", names)
	}
	for _, private := range []string{coreSharedGet, coreSharedRemember} {
		_, resp, _ := rpc(t, url, "tools/call", map[string]any{"name": private, "arguments": map[string]any{"key": "test"}})
		if names[private] || (resp["error"] == nil && rpcResult(t, resp)["isError"] != true) {
			t.Fatalf("private tool exposed: %v", resp)
		}
	}
}

func TestCoreSharedRemember(t *testing.T) {
	f := newCoreFixture(t, "")
	url := f.start(t)
	bad, rejected := callSharedRemember(t, url, map[string]any{"key": "k", "content": "note", "expected_version": -1})
	if !rejected || bad["error_code"] != "INVALID_EXPECTED_VERSION" || len(f.calls) != 0 {
		t.Fatalf("missing precheck: %v", bad)
	}
	for _, revision := range []string{"created", "unchanged", "updated"} {
		body := "note [updated_by: agy]"
		input := map[string]any{"key": " k ", "content": " " + body + " ", "kind": "meta", "metadata": map[string]any{
			"shared_key": "forged", "shared_version": 9, "tag": "keep",
		}}
		reply := map[string]any{"status": "stored", "bank": "default", "memory_id": "id", "key": "k", "version": 1, "revision_status": revision}
		if revision == "created" {
			input["expected_version"] = 0
		}
		if revision == "updated" {
			input["expected_version"], input["expected_memory_id"] = 1, " id "
			reply["version"], reply["memory_id"], reply["previous_version"], reply["previous_memory_id"] = 2, "new", 1, "id"
		}
		f.results <- jsonTextToolResult(reply, false)
		out, failed := callSharedRemember(t, url, input)
		if failed || out["revision_status"] != revision || out["status"] != "stored_shared" || out["stored"] != true ||
			out["stored_content"] != "Surface meta: "+body || out["get_by_key_arguments"].(map[string]any)["key"] != "k" ||
			out["previous_memory_id"] != reply["previous_memory_id"] || out["memory_id"] != reply["memory_id"] {
			t.Fatalf("incorrect response: %v", out)
		}
		args := f.request(t, coreSharedRemember)
		expected := map[string]any{
			"key": "k", "content": "Surface meta: " + body, "body": body, "kind": "meta", "importance": 0.8,
			"veracity": "unknown", "author": "codex", "updated_by": "agy", "metadata": map[string]any{"written_by": "codex", "tag": "keep"},
		}
		if revision == "created" {
			expected["expected_version"] = float64(0)
		}
		if revision == "updated" {
			expected["expected_version"], expected["expected_memory_id"] = float64(1), "id"
		}
		if !reflect.DeepEqual(args, expected) {
			t.Fatalf("wrong Core arguments: %v, want %v", args, expected)
		}
	}
}

func TestCoreSharedGet(t *testing.T) {
	f := newCoreFixture(t, "")
	url := f.start(t)
	for _, tool := range []string{"mnemosyne_shared_get", "mnemosyne_get"} {
		content := tool == "mnemosyne_get"
		mem := map[string]any{"key": "k", "id": "id", "version": 2, "prefix": "Surface meta: ", "body": "note"}
		if content {
			mem["content"] = "Surface meta: note"
		}
		f.results <- jsonTextToolResult(map[string]any{
			"status": "ok", "ok": true, "bank": "default", "found": true, "key": "k", "memory_id": "id", "version": 2,
			"memory": mem, "history": []any{mem, map[string]any{"key": "k", "version": 1, "forgotten": true}},
		}, false)
		out, failed := callToolWithStatus(t, url, tool, map[string]any{"key": "k", "include_history": true}, "codex")
		if failed || out["found"] != true || out["memory"].(map[string]any)["content"] != mem["content"] || len(out["history"].([]any)) != 2 {
			t.Fatalf("unexpected get: %v", out)
		}
		args := f.request(t, coreSharedGet)
		if !reflect.DeepEqual(args, map[string]any{"key": "k", "include_content": content, "include_history": true}) {
			t.Fatalf("wrong read args: %v", args)
		}
	}
	f.results <- jsonTextToolResult(map[string]any{"status": "not_found", "ok": true, "bank": "default", "key": "k", "found": false, "reason": "key_not_registered"}, false)
	out, failed := callToolWithStatus(t, url, "mnemosyne_shared_get", map[string]any{"key": "k"}, "codex")
	if failed || out["found"] != false || out["reason"] != "key_not_registered" {
		t.Fatalf("bad miss: %v", out)
	}
	f.request(t, coreSharedGet)
}

func TestCoreSharedErrors(t *testing.T) {
	f := newCoreFixture(t, "")
	url := f.start(t)
	for _, tc := range []struct {
		write    bool
		payload  string
		mcpError bool
		code     string
	}{
		{true, `{"status":"filtered","bank":"default"}`, false, "WRITE_POLICY_FILTERED"},
		{true, `{"status":"conflict","error_code":"VERSION_CONFLICT","key":"k","current_version":2,"current_memory_id":"id","error":"SECRET"}`, true, "VERSION_CONFLICT"},
		{false, `{"status":"conflict","error_code":"STALE_SLOT_CONFLICT","key":"k","current_version":2,"current_memory_id":"id","reason":"content_mismatch","current_content":"SECRET"}`, false, "STALE_SLOT_CONFLICT"},
		{true, `{"status":"error","error_code":"SHARED_STORE_ERROR","error":"SECRET"}`, true, "SHARED_STORE_ERROR"},
		{false, `{"status":"error","error_code":"SHARED_READ_FAILED","error":"SECRET"}`, true, "SHARED_READ_FAILED"},
		{true, `{"status":"stored","bank":"default","memory_id":"id","key":"k","version":3}`, false, "BACKEND_OUTCOME_UNKNOWN"},
		{true, `{"status":"stored","bank":"default","memory_id":"id","key":"other","version":2,"revision_status":"updated"}`, false, "BACKEND_OUTCOME_UNKNOWN"},
		{false, `{"status":"not_found","found":false,"bank":"default","ok":true,"key":"k","reason":"upstream_not_found","history":[{"body":"SECRET"}]}`, false, "BACKEND_OUTCOME_UNKNOWN"},
		{false, `{"status":"ok","found":true,"bank":"default","ok":true,"key":"k","memory_id":"id","version":1,"memory":{"body":"SECRET","id":"other"}}`, false, "BACKEND_OUTCOME_UNKNOWN"},
		{false, `{"status":"error","message":"SECRET"}`, true, "BACKEND_OUTCOME_UNKNOWN"},
	} {
		tool, target := "mnemosyne_shared_get", coreSharedGet
		args := map[string]any{"key": "k"}
		if tc.write {
			tool, target = "mnemosyne_shared_remember", coreSharedRemember
			args["content"] = "note"
		}
		f.results <- rawTextToolResult(tc.payload, tc.mcpError)
		out, failed := callToolWithStatus(t, url, tool, args, "codex")
		if !failed || out["error_code"] != tc.code || out["ok"] != false || strings.Contains(mustJSON(out), "SECRET") {
			t.Fatalf("unexpected failure for %s: %v", tc.payload, out)
		}
		f.request(t, target)
	}
}

func TestCoreSharedDelegatesNonKeyedCalls(t *testing.T) {
	f := newCoreFixture(t, "")
	url := f.start(t)
	for _, tc := range []struct {
		tool, target string
		args         map[string]any
		status       string
	}{
		{"mnemosyne_shared_remember", "mnemosyne_remember", map[string]any{"content": "keyless"}, "stored"},
		{"mnemosyne_shared_get", "mnemosyne_get", map[string]any{"memory_id": "id"}, "ok"},
		{"mnemosyne_shared_forget", "mnemosyne_forget", map[string]any{"memory_id": "id"}, "deleted"},
		{"mnemosyne_forget", "mnemosyne_forget", map[string]any{"bank": "default", "memory_id": "id"}, "deleted"},
		{"mnemosyne_validate", "mnemosyne_validate", map[string]any{"bank": "default", "memory_id": "id", "action": "delete"}, "deleted"},
		{"mnemosyne_batch", "mnemosyne_batch", map[string]any{"bank": "default", "operations": []any{map[string]any{"action": "forget", "memory_id": "id"}}}, "ok"},
	} {
		f.results <- jsonTextToolResult(map[string]any{"status": tc.status, "bank": "default", "memory_id": "id"}, false)
		out, failed := callToolWithStatus(t, url, tc.tool, tc.args, "codex")
		if failed {
			t.Fatalf("%s: %v", tc.tool, out)
		}
		if args := f.request(t, tc.target); args["bank"] != "default" {
			t.Fatalf("wrong bank: %v", args)
		}
	}
}
