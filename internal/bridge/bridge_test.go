package bridge

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// A deliberately old HTTP peer: modern discovery is rejected before initialize.
// It does not share the modern SDK's transport implementation with the proxy.
type legacyFixture struct {
	mu              sync.Mutex
	methods         []string
	calls           map[string]int
	callRefs        []string
	lastMeta        map[string]any
	initialized     bool
	badSecondPage   bool
	sse             bool
	largeSchema     bool
	repeatCursor    bool
	brokenResult    string
	initializations int
	liveSession     string
	expired         bool
	rejectStatus    int
	pings           int
	idleTTL         time.Duration
	lastSeen        time.Time
	textResult      *string
	resultIsError   bool
	outputSchema    bool
	catalogSuffix   string
	entered         chan struct{}
	release         <-chan struct{}
	deleted         []string

	server *httptest.Server
}

func fixture(t *testing.T) *legacyFixture {
	t.Helper()
	f := &legacyFixture{calls: map[string]int{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

var fixtureSchema = map[string]any{
	"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}},
	"required": []any{"value"}, "additionalProperties": false,
}

func tool(name string) map[string]any {
	return map[string]any{"name": name, "description": "Fixture " + name, "inputSchema": fixtureSchema,
		"annotations": map[string]any{"readOnlyHint": true, "openWorldHint": false}}
}

func (f *legacyFixture) tool(name string) map[string]any {
	t := tool(name)
	f.mu.Lock()
	t["description"] = t["description"].(string) + f.catalogSuffix
	if f.outputSchema {
		t["outputSchema"] = map[string]any{"type": "object"}
	}
	f.mu.Unlock()
	if f.largeSchema {
		t["inputSchema"] = map[string]any{"type": "object", "properties": map[string]any{
			"value": map[string]any{"type": "string"}, "counter": map[string]any{"type": "integer", "minimum": int64(9007199254740993)},
		}}
	}
	return t
}

func (f *legacyFixture) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == "DELETE" {
		f.mu.Lock()
		f.deleted = append(f.deleted, r.Header.Get("Mcp-Session-Id"))
		f.mu.Unlock()
		w.WriteHeader(202)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var req struct {
		ID     any                        `json:"id"`
		Method string                     `json:"method"`
		Params map[string]json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "bad JSON", 400)
		return
	}
	f.mu.Lock()
	f.methods = append(f.methods, req.Method)
	f.mu.Unlock()
	if req.Method == "server/discover" {
		http.Error(w, "Unexpected message, expect initialize request", 422)
		return
	}
	result := func(value any) {
		if f.sse {
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": value})
			_, _ = fmt.Fprintf(w, ": heartbeat\ndata: \n\nevent: message\ndata: %s\n\n", payload)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": value})
	}
	rpcError := func(code int, message string) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": message}})
	}
	if req.Method == "initialize" {
		var protocol string
		_ = json.Unmarshal(req.Params["protocolVersion"], &protocol)
		if protocol != "2025-06-18" {
			http.Error(w, "legacy revision required", 400)
			return
		}
		f.mu.Lock()
		f.initializations++
		f.liveSession = fmt.Sprintf("legacy-fixture-session-%d", f.initializations)
		f.expired = false
		f.lastSeen = time.Now()
		w.Header().Set("Mcp-Session-Id", f.liveSession)
		f.mu.Unlock()
		result(map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]any{"name": "legacy-fixture", "version": "1.0.0"}, "capabilities": map[string]any{"tools": map[string]any{}, "prompts": map[string]any{}}, "instructions": "Preserve the backend tool surface."})
		return
	}
	f.mu.Lock()
	expired := f.expired || (f.idleTTL > 0 && time.Since(f.lastSeen) > f.idleTTL)
	validSession := r.Header.Get("Mcp-Session-Id") == f.liveSession
	f.lastSeen = time.Now()
	f.mu.Unlock()
	if expired || !validSession || r.Header.Get("MCP-Protocol-Version") != "2025-06-18" {
		http.Error(w, "expired legacy session", 404)
		return
	}
	if req.ID == nil {
		if req.Method == "notifications/initialized" {
			f.mu.Lock()
			f.initialized = true
			f.mu.Unlock()
		}
		w.WriteHeader(202)
		return
	}
	f.mu.Lock()
	initialized := f.initialized
	f.mu.Unlock()
	if !initialized {
		http.Error(w, "not initialized", 422)
		return
	}
	switch req.Method {
	case "ping":
		f.mu.Lock()
		f.pings++
		f.mu.Unlock()
		result(map[string]any{})
	case "tools/list":
		var cursor string
		_ = json.Unmarshal(req.Params["cursor"], &cursor)
		if cursor == "" {
			result(map[string]any{"tools": []any{f.tool("echo"), f.tool("tool_error")}, "nextCursor": "second"})
			return
		}
		if f.badSecondPage {
			http.Error(w, "catalog unavailable", 503)
			return
		}
		page := map[string]any{"tools": []any{f.tool("rpc_error"), f.tool("lose_reply"), f.tool("slow")}}
		if f.repeatCursor {
			page["nextCursor"] = "second"
		}
		result(page)
	case "prompts/list":
		result(map[string]any{"prompts": []any{map[string]any{"name": "greet", "description": "Fixture greeting", "arguments": []any{map[string]any{"name": "name", "required": true}}}}})
	case "prompts/get":
		result(map[string]any{"description": "Greeting", "messages": []any{map[string]any{"role": "user", "content": map[string]any{"type": "text", "text": "Hello from the backend"}}}})
	case "tools/call":
		var name string
		_ = json.Unmarshal(req.Params["name"], &name)
		var args map[string]any
		_ = json.Unmarshal(req.Params["arguments"], &args)
		var meta map[string]any
		_ = json.Unmarshal(req.Params["_meta"], &meta)
		f.mu.Lock()
		f.calls[name]++
		f.callRefs = append(f.callRefs, r.Header.Get(callRefHeader))
		f.lastMeta = meta
		rejectStatus, textResult, isError := f.rejectStatus, f.textResult, f.resultIsError
		entered, release := f.entered, f.release
		f.mu.Unlock()
		if rejectStatus != 0 {
			http.Error(w, "backend-error-body-must-stay-private", rejectStatus)
			return
		}
		if entered != nil && name == "echo" {
			entered <- struct{}{}
			<-release
		}
		if textResult != nil {
			result(map[string]any{"content": []any{map[string]any{"type": "text", "text": *textResult}}, "isError": isError})
			return
		}
		if f.brokenResult != "" {
			w.Header().Set("Content-Type", "application/json")
			envelope := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			switch f.brokenResult {
			case "wrong_id":
				envelope["id"] = 9999
				envelope["result"] = map[string]any{}
			case "both":
				envelope["result"] = map[string]any{}
				envelope["error"] = map[string]any{"code": -32603, "message": "broken"}
			}
			_ = json.NewEncoder(w).Encode(envelope)
			return
		}
		switch name {
		case "tool_error":
			result(map[string]any{"isError": true, "content": []any{map[string]any{"type": "text", "text": "A real backend tool failure"}}})
			return
		case "rpc_error":
			rpcError(-32602, "Backend rejected the parameters")
			return
		case "lose_reply":
			connection, _, _ := w.(http.Hijacker).Hijack()
			_ = connection.Close()
			return
		case "slow":
			select {
			case <-r.Context().Done():
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
		result(map[string]any{"content": []any{map[string]any{"type": "text", "text": args["value"]}}, "structuredContent": map[string]any{"value": args["value"], "exactInteger": 9007199254740993}, "isError": false})
	default:
		rpcError(-32601, req.Method)
	}
}

func proxy(t *testing.T, f *legacyFixture, timeout time.Duration) (*Bridge, *httptest.Server) {
	t.Helper()
	b, err := New(context.Background(), Config{BackendURL: f.server.URL + "/mcp", Version: "test-version", RequestTimeout: timeout, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)
	return b, s
}

func rpc(t *testing.T, url, method string, params map[string]any) (int, map[string]any, []byte) {
	return rpcAt(t, url+"/mcp", method, params)
}

func rpcAt(t *testing.T, endpoint, method string, params map[string]any) (int, map[string]any, []byte) {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	if params["_meta"] == nil {
		params["_meta"] = map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "fixture-client", "version": "1.0"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	r, _ := http.NewRequest("POST", endpoint, strings.NewReader(string(body)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", "2026-07-28")
	r.Header.Set("Mcp-Method", method)
	if name, ok := params["name"].(string); ok {
		r.Header.Set("Mcp-Name", name)
	}
	response, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	var value map[string]any
	if err := json.Unmarshal(data, &value); err != nil {
		t.Fatalf("HTTP %d: %s", response.StatusCode, data)
	}
	return response.StatusCode, value, data
}

func rpcResult(t *testing.T, response map[string]any) map[string]any {
	t.Helper()
	result, ok := response["result"].(map[string]any)
	if !ok {
		t.Fatalf("not a result: %#v", response)
	}
	return result
}

func TestModernDiscoveryAndCatalog(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, 2*time.Second)
	status, response, _ := rpc(t, s.URL, "server/discover", nil)
	r := rpcResult(t, response)
	if r["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any)["name"] != "mnemosyne-mcp-bridge" {
		t.Fatal("default server identity changed", r)
	}
	if status != 200 || r["resultType"] != "complete" {
		t.Fatal(status, r)
	}
	versions := r["supportedVersions"].([]any)
	found := false
	for _, v := range versions {
		if v == "2026-07-28" {
			found = true
		}
	}
	if !found {
		t.Fatal(versions)
	}
	_, response, _ = rpc(t, s.URL, "tools/list", nil)
	r = rpcResult(t, response)
	tools := r["tools"].([]any)
	if len(tools) != 5 {
		t.Fatalf("partial catalog: %#v", tools)
	}
	for _, v := range tools {
		item := v.(map[string]any)
		if !reflect.DeepEqual(item["inputSchema"], fixtureSchema) {
			t.Fatal("schema changed", item)
		}
		annotations := item["annotations"].(map[string]any)
		if annotations["readOnlyHint"] != true || annotations["openWorldHint"] != false {
			t.Fatal("annotations changed", item)
		}
	}
	if r["resultType"] != "complete" || r["cacheScope"] != "public" || r["ttlMs"] == nil {
		t.Fatal("missing modern result fields", r)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.methods[0] != "initialize" {
		t.Fatal("backend received modern discovery", f.methods)
	}
	for _, m := range f.methods {
		if m == "server/discover" {
			t.Fatal(f.methods)
		}
	}
}

func TestResultsMetadataAndErrors(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, 2*time.Second)
	meta := map[string]any{"io.modelcontextprotocol/protocolVersion": "2026-07-28", "io.modelcontextprotocol/clientInfo": map[string]any{"name": "test", "version": "1"}, "io.modelcontextprotocol/clientCapabilities": map[string]any{}, "traceparent": "opaque-trace"}
	_, response, raw := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "unchanged"}, "_meta": meta})
	r := rpcResult(t, response)
	if r["resultType"] != "complete" || !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("result changed: %s", raw)
	}
	f.mu.Lock()
	seen := f.lastMeta
	f.mu.Unlock()
	if !reflect.DeepEqual(seen, map[string]any{"traceparent": "opaque-trace"}) {
		t.Fatal("metadata not translated", seen)
	}
	_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "tool_error", "arguments": map[string]any{"value": "x"}})
	if rpcResult(t, response)["isError"] != true {
		t.Fatal("tool error became success", response)
	}
	_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "rpc_error", "arguments": map[string]any{"value": "x"}})
	if response["error"].(map[string]any)["code"] != float64(-32602) {
		t.Fatal("RPC error changed", response)
	}
	_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "x"}})
	if _, ok := response["result"]; !ok {
		t.Fatal("session did not recover after tool error", response)
	}
	_, response, _ = rpc(t, s.URL, "prompts/get", map[string]any{"name": "greet", "arguments": map[string]string{"name": "test"}})
	if rpcResult(t, response)["resultType"] != "complete" {
		t.Fatal(response)
	}
}

func TestAmbiguousCallIsNotRetried(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, 2*time.Second)
	_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "lose_reply", "arguments": map[string]any{"value": "x"}})
	if rpcResult(t, response)["isError"] != true {
		t.Fatal(response)
	}
	f.mu.Lock()
	calls := f.calls["lose_reply"]
	f.mu.Unlock()
	if calls != 1 {
		t.Fatalf("ambiguous operation executed %d times", calls)
	}
}

func TestTimeoutAndContinuationRejection(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, 80*time.Millisecond)
	start := time.Now()
	_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "slow", "arguments": map[string]any{"value": "x"}})
	if rpcResult(t, response)["isError"] != true || time.Since(start) > 2*time.Second {
		t.Fatal("unbounded backend request", response)
	}
	_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "x"}, "requestState": "unsupported-continuation"})
	if response["error"].(map[string]any)["code"] != float64(-32602) {
		t.Fatal(response)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["slow"] != 1 || f.calls["echo"] != 0 {
		t.Fatal(f.calls)
	}
}

func TestCatalogFailureDoesNotPublishPartialSurface(t *testing.T) {
	f := fixture(t)
	f.badSecondPage = true
	b, err := New(context.Background(), Config{BackendURL: f.server.URL + "/mcp", Version: "test", RequestTimeout: time.Second})
	if err == nil || b != nil {
		t.Fatal("partial catalog was accepted")
	}
}

func TestConcurrentCallsAndUnknownTool(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, 2*time.Second)
	var group sync.WaitGroup
	for i := range 12 {
		group.Add(1)
		go func(i int) {
			defer group.Done()
			_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": fmt.Sprint(i)}})
			_ = rpcResult(t, response)
		}(i)
	}
	group.Wait()
	_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "unknown", "arguments": map[string]any{}})
	if response["error"] == nil {
		t.Fatal(response)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["echo"] != 12 || f.calls["unknown"] != 0 {
		t.Fatal(f.calls)
	}
}

func TestHostAndOriginProtection(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, 2*time.Second)
	for _, kind := range []string{"host", "origin"} {
		r, _ := http.NewRequest("POST", s.URL+"/mcp", strings.NewReader(`{}`))
		r.Header.Set("Content-Type", "application/json")
		if kind == "host" {
			r.Host = "untrusted.example"
		} else {
			r.Header.Set("Origin", "https://untrusted.example")
		}
		response, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != 403 {
			t.Fatal(kind, response.StatusCode)
		}
	}
}

func TestLegacySSEAndSchemaPrecision(t *testing.T) {
	f := fixture(t)
	f.sse = true
	f.largeSchema = true
	_, s := proxy(t, f, 2*time.Second)
	_, response, raw := rpc(t, s.URL, "tools/list", nil)
	_ = rpcResult(t, response)
	if !strings.Contains(string(raw), "9007199254740993") {
		t.Fatalf("schema precision lost: %s", raw)
	}
	_, response, raw = rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "SSE works"}})
	if rpcResult(t, response)["resultType"] != "complete" || !strings.Contains(string(raw), "9007199254740993") {
		t.Fatal(string(raw))
	}
}

func TestRepeatedCatalogCursorIsRejected(t *testing.T) {
	f := fixture(t)
	f.repeatCursor = true
	b, err := New(context.Background(), Config{BackendURL: f.server.URL + "/mcp", RequestTimeout: time.Second})
	if err == nil || b != nil {
		t.Fatal("repeated cursor was accepted")
	}
}

func TestMalformedBackendResultFailsWithoutRetry(t *testing.T) {
	for _, mode := range []string{"wrong_id", "missing_result", "both"} {
		t.Run(mode, func(t *testing.T) {
			f := fixture(t)
			f.brokenResult = mode
			_, s := proxy(t, f, time.Second)
			_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "x"}})
			if rpcResult(t, response)["isError"] != true {
				t.Fatal(response)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls["echo"] != 1 {
				t.Fatal(f.calls)
			}
		})
	}
}

func TestModernVersionMismatchDoesNotReachBackend(t *testing.T) {
	f := fixture(t)
	_, s := proxy(t, f, time.Second)
	f.mu.Lock()
	before := len(f.methods)
	f.mu.Unlock()
	for _, header := range []string{"2025-11-25", "2099-01-01"} {
		version := "2026-07-28"
		if header == "2099-01-01" {
			version = header
		}
		payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":%q,"io.modelcontextprotocol/clientCapabilities":{}}}}`, version)
		request, _ := http.NewRequest("POST", s.URL+"/mcp", strings.NewReader(payload))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Accept", "application/json, text/event-stream")
		request.Header.Set("MCP-Protocol-Version", header)
		request.Header.Set("Mcp-Method", "server/discover")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != 400 {
			t.Fatal(header, response.StatusCode)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.methods) != before {
		t.Fatal("invalid modern request reached backend", f.methods)
	}
}

func TestConfiguredServerIdentityAcrossProtocols(t *testing.T) {
	f := fixture(t)
	b, err := New(context.Background(), Config{BackendURL: f.server.URL + "/mcp", Version: "proxy-test", RequestTimeout: time.Second, ServerName: "open-ontologies", ServerTitle: "Open Ontologies", ServerWebsiteURL: "https://open-ontologies.example/", ServerIcons: []mcp.Icon{{Source: "https://open-ontologies.example/icons/icon-512.png", MIMEType: "image/png", Sizes: []string{"512x512"}}}})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	s := httptest.NewServer(b.Handler())
	defer s.Close()
	_, response, _ := rpc(t, s.URL, "server/discover", nil)
	modern := rpcResult(t, response)["_meta"].(map[string]any)["io.modelcontextprotocol/serverInfo"].(map[string]any)
	body := `{"jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"legacy-client","version":"1"}}}`
	request, _ := http.NewRequest("POST", s.URL+"/mcp", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("MCP-Protocol-Version", "2025-06-18")
	reply, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	var legacy map[string]any
	if err := json.NewDecoder(reply.Body).Decode(&legacy); err != nil {
		t.Fatal(err)
	}
	info := rpcResult(t, legacy)["serverInfo"].(map[string]any)
	for _, identity := range []map[string]any{modern, info} {
		icons, ok := identity["icons"].([]any)
		if !ok || len(icons) != 1 || icons[0].(map[string]any)["src"] != "https://open-ontologies.example/icons/icon-512.png" {
			t.Fatal("service icon not preserved", identity)
		}
		if identity["name"] != "open-ontologies" || identity["title"] != "Open Ontologies" || identity["websiteUrl"] != "https://open-ontologies.example/" || identity["version"] != "proxy-test" {
			t.Fatal(identity)
		}
	}
	_, response, _ = rpc(t, s.URL, "tools/list", nil)
	metadata := rpcResult(t, response)["_meta"].(map[string]any)
	if metadata["io.modelcontextprotocol/serverInfo"].(map[string]any)["name"] != "open-ontologies" {
		t.Fatal(metadata)
	}
}
