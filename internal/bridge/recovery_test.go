package bridge

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func configuredProxy(t *testing.T, f *legacyFixture, configure func(*Config)) (*Bridge, *httptest.Server) {
	t.Helper()
	cfg := Config{BackendURL: f.server.URL + "/mcp", Version: "test", RequestTimeout: time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	configure(&cfg)
	b, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	s := httptest.NewServer(b.Handler())
	t.Cleanup(s.Close)
	return b, s
}

func eventually(t *testing.T, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatal("condition did not become true")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestKeepalivePreventsBackendIdleExpiry(t *testing.T) {
	f := fixture(t)
	f.idleTTL = 250 * time.Millisecond
	b, s := configuredProxy(t, f, func(c *Config) { c.KeepAliveInterval = 20 * time.Millisecond })
	// Longer than two complete backend expiry windows, with no frontend calls.
	time.Sleep(600 * time.Millisecond)
	_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "still alive"}})
	if rpcResult(t, response)["isError"] == true {
		t.Fatal(response)
	}
	f.mu.Lock()
	pings, initializations := f.pings, f.initializations
	f.mu.Unlock()
	if pings < 2 || initializations != 1 || !b.backend.snapshot().Ready {
		t.Fatal("idle connection was not maintained", pings, initializations, b.backend.snapshot())
	}
}

func TestExpiredSessionRecoversForFutureCallsOnly(t *testing.T) {
	f := fixture(t)
	b, s := proxy(t, f, time.Second)
	f.mu.Lock()
	f.expired = true
	f.mu.Unlock()
	_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "must not be replayed"}})
	if rpcResult(t, response)["isError"] != true {
		t.Fatal(response)
	}
	eventually(t, func() bool { return b.backend.snapshot().Generation == 2 })
	f.mu.Lock()
	before := f.calls["echo"]
	f.mu.Unlock()
	if before != 0 {
		t.Fatal("expired-session operation was replayed", before)
	}
	_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "new operation"}})
	if rpcResult(t, response)["isError"] == true {
		t.Fatal(response)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["echo"] != 1 || f.initializations != 2 {
		t.Fatal("operation duplicated or reconnect storm", f.calls, f.initializations)
	}
}

func TestRequestScopedHTTPFailuresKeepSession(t *testing.T) {
	for _, status := range []int{400, 401, 403, 429, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := fixture(t)
			b, s := proxy(t, f, time.Second)
			f.mu.Lock()
			f.rejectStatus = status
			f.mu.Unlock()
			_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "one attempt"}})
			if rpcResult(t, response)["isError"] != true {
				t.Fatal(response)
			}
			f.mu.Lock()
			f.rejectStatus = 0
			f.mu.Unlock()
			_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "next call"}})
			if rpcResult(t, response)["isError"] == true || b.backend.snapshot().Generation != 1 {
				t.Fatal("request error reset session", response)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.calls["echo"] != 2 || f.initializations != 1 {
				t.Fatal(f.calls, f.initializations)
			}
		})
	}
}

func TestLostReplyRecoversWithoutReplayingMutation(t *testing.T) {
	f := fixture(t)
	b, s := proxy(t, f, time.Second)
	_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "lose_reply", "arguments": map[string]any{"value": "mutation"}})
	if rpcResult(t, response)["isError"] != true {
		t.Fatal(response)
	}
	eventually(t, func() bool { return b.backend.snapshot().Generation == 2 })
	_, response, _ = rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "after recovery"}})
	if rpcResult(t, response)["isError"] == true {
		t.Fatal(response)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["lose_reply"] != 1 {
		t.Fatal("ambiguous mutation replayed", f.calls)
	}
}

func TestRecoveryDoesNotDeleteSessionWithInFlightCall(t *testing.T) {
	f := fixture(t)
	b, s := proxy(t, f, 2*time.Second)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	f.mu.Lock()
	f.entered = make(chan struct{}, 1)
	f.release = release
	entered, old := f.entered, f.liveSession
	f.mu.Unlock()
	finished := make(chan map[string]any, 1)
	go func() {
		_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "in flight"}})
		finished <- response
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("tool did not start")
	}
	f.mu.Lock()
	f.expired = true
	f.mu.Unlock()
	b.backend.probe()
	eventually(t, func() bool { return b.backend.snapshot().Generation == 2 })
	f.mu.Lock()
	for _, deleted := range f.deleted {
		if deleted == old {
			f.mu.Unlock()
			t.Fatal("in-flight backend session was deleted")
		}
	}
	f.mu.Unlock()
	close(release)
	select {
	case response := <-finished:
		if rpcResult(t, response)["isError"] == true {
			t.Fatal("unrelated in-flight call lost its result", response)
		}
	case <-time.After(time.Second):
		t.Fatal("in-flight call did not finish")
	}
	eventually(t, func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, deleted := range f.deleted {
			if deleted == old {
				return true
			}
		}
		return false
	})
}

func TestCatalogDriftKeepsReadinessFalseAndDoesNotDispatch(t *testing.T) {
	f := fixture(t)
	b, s := proxy(t, f, 80*time.Millisecond)
	f.mu.Lock()
	f.expired, f.catalogSuffix = true, " CHANGED CONTRACT"
	f.mu.Unlock()
	b.backend.probe()
	eventually(t, func() bool { return b.backend.snapshot().FailureClass == "catalog_changed" })
	response, err := http.Get(s.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var health map[string]any
	_ = json.NewDecoder(response.Body).Decode(&health)
	if response.StatusCode != 503 || health["ready"] != false {
		t.Fatal("stale catalog claimed readiness", response.StatusCode, health)
	}
	_, call, _ := rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "not sent"}})
	if rpcResult(t, call)["isError"] != true || !strings.Contains(call["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string), "not sent") {
		t.Fatal(call)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["echo"] != 0 {
		t.Fatal("tool executed against a changed contract")
	}
}

func TestFailureDiagnosticsDoNotExposeArgumentsOrBodies(t *testing.T) {
	f := fixture(t)
	var logs bytes.Buffer
	b, s := configuredProxy(t, f, func(c *Config) { c.Logger = slog.New(slog.NewJSONHandler(&logs, nil)) })
	f.mu.Lock()
	f.rejectStatus = 429
	f.mu.Unlock()
	rpc(t, s.URL, "tools/call", map[string]any{"name": "echo", "arguments": map[string]any{"value": "private-argument-value"}})
	s.Close()
	_ = b.Close()
	text := logs.String()
	for _, private := range []string{"private-argument-value", "backend-error-body-must-stay-private", f.server.URL} {
		if strings.Contains(text, private) {
			t.Fatal("private data in diagnostics")
		}
	}
	if !strings.Contains(text, `"http_status":429`) || !strings.Contains(text, `"class":"http"`) {
		t.Fatal("failure classification missing", text)
	}
	if !strings.Contains(text, `"outcome":"http"`) || !strings.Contains(text, `"backend_result_bytes":0`) {
		t.Fatal("completion did not distinguish a lost tool result", text)
	}
}

func TestConcurrentToolCompletionsMatchBackendCallReferences(t *testing.T) {
	f := fixture(t)
	var logs bytes.Buffer
	b, s := configuredProxy(t, f, func(c *Config) { c.Logger = slog.New(slog.NewJSONHandler(&logs, nil)) })
	const calls = 8
	t.Run("concurrent", func(t *testing.T) {
		for i := range calls {
			t.Run(strconv.Itoa(i), func(t *testing.T) {
				t.Parallel()
				_, response, _ := rpc(t, s.URL, "tools/call", map[string]any{
					"name": "echo", "arguments": map[string]any{"value": "private-call-content"},
				})
				if rpcResult(t, response)["isError"] == true {
					t.Fatal(response)
				}
			})
		}
	})
	s.Close()
	_ = b.Close()
	if strings.Contains(logs.String(), "private-call-content") {
		t.Fatal("argument or result text in completion logs")
	}
	refs := make(map[string]bool, calls)
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var entry struct {
			Message       string `json:"msg"`
			Tool          string `json:"tool"`
			Ref           string `json:"call_ref"`
			Outcome       string `json:"outcome"`
			ResponseBytes int    `json:"backend_result_bytes"`
		}
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Message != "MCP tool call completed" {
			continue
		}
		nonce, err := hex.DecodeString(entry.Ref)
		if entry.Tool != "echo" || entry.Outcome != "ok" || entry.ResponseBytes == 0 ||
			err != nil || len(nonce) != 16 || refs[entry.Ref] {
			t.Fatalf("invalid or duplicate completion: %s", line)
		}
		refs[entry.Ref] = true
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(refs) != calls || len(f.callRefs) != calls {
		t.Fatal("completion count does not match dispatched calls", len(refs), len(f.callRefs))
	}
	for _, ref := range f.callRefs {
		if !refs[ref] {
			t.Fatal("backend call reference has no completion", ref)
		}
		delete(refs, ref)
	}
}
