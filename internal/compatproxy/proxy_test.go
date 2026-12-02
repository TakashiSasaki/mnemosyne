package compatproxy

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestProxy(t *testing.T, upstreamURL string, opts ...func(*Config)) (*Proxy, *bytes.Buffer) {
	t.Helper()
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	cfg := Config{
		Version:           "0.1.0+local.test",
		UpstreamURL:       upstreamURL,
		AllowTestUpstream: true,
		MaxRequestBytes:   DefaultMaxRequestBytes,
		MaxResponseBytes:  DefaultMaxResponseBytes,
		MaxConcurrency:    DefaultMaxConcurrency,
		RequestTimeout:    5 * time.Second,
		Logger:            logger,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	p, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return p, &logBuf
}

func TestNewRejectsArbitraryUpstreamWithoutTestFlag(t *testing.T) {
	_, err := New(Config{UpstreamURL: "http://127.0.0.1:9999/v1/chat/completions"})
	if err == nil {
		t.Fatal("expected error for arbitrary upstream URL")
	}
}

func TestHealthzAndExactRouting(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", resp.StatusCode)
	}
	var body map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode /healthz: %v", err)
	}
	if body["status"] != "ok" || body["version"] != "0.1.0+local.test" {
		t.Fatalf("unexpected /healthz body: %#v", body)
	}

	for _, tc := range []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed},
		{http.MethodGet, "/v1/chat/completions", http.StatusMethodNotAllowed},
		{http.MethodPost, "/v1/chat/completions/", http.StatusNotFound},
		{http.MethodPost, "/v1/embeddings", http.StatusNotFound},
		{http.MethodGet, "/v1/models", http.StatusNotFound},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, nil)
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		r.Body.Close()
		if r.StatusCode != tc.want {
			t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, r.StatusCode, tc.want)
		}
	}

	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
}

func TestAuthValidation(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	badHeaders := []http.Header{
		{},
		{"Authorization": {"Basic dXNlcjpwYXNz"}},
		{"Authorization": {"Bearer "}},
		{"Authorization": {"Bearer bad token"}},
		{"Authorization": {"Bearer a", "Bearer b"}},
	}
	for i, h := range badHeaders {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`))
		req.Header = h.Clone()
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("case %d: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("case %d status = %d, want 401", i, resp.StatusCode)
		}
	}
	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
}

func TestTransformAndHeaderHygiene(t *testing.T) {
	var upstreamCalls atomic.Int32
	var gotBody map[string]any
	var gotHeaders http.Header

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		gotHeaders = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "req_123")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`))
	}))
	defer upstream.Close()

	p, logBuf := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	payload := `{
		"model": "gpt-6-luna",
		"messages": [{"role": "user", "content": "SECRET_PROMPT_CONTENT"}],
		"max_tokens": 2048,
		"temperature": 0,
		"stop": ["</s>", "<|user|>"],
		"stream": false,
		"user": "isolated-user",
		"arbitrary_custom_key": "keep-me"
	}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer sk-secret-sentinel-key")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "198.51.100.1")
	req.Header.Set("Forwarded", "for=198.51.100.1")
	req.Header.Set("X-Real-IP", "198.51.100.1")
	req.Header.Set("Via", "1.1 spoof")
	req.Header.Set("Connection", "X-Hop-Secret")
	req.Header.Set("X-Hop-Secret", "drop-me")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if resp.Header.Get("X-Request-Id") != "req_123" {
		t.Fatalf("X-Request-Id = %q, want req_123", resp.Header.Get("X-Request-Id"))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", upstreamCalls.Load())
	}

	// Verify transformation.
	if _, exists := gotBody["max_tokens"]; exists {
		t.Fatal("max_tokens was not removed")
	}
	if gotBody["max_completion_tokens"] != float64(2048) {
		t.Fatalf("max_completion_tokens = %v, want 2048", gotBody["max_completion_tokens"])
	}
	if _, exists := gotBody["temperature"]; exists {
		t.Fatal("temperature was not dropped")
	}
	if _, exists := gotBody["stop"]; exists {
		t.Fatal("stop was not dropped")
	}
	if _, exists := gotBody["response_format"]; exists {
		t.Fatal("response_format must not be injected")
	}
	if gotBody["arbitrary_custom_key"] != "keep-me" {
		t.Fatalf("unrelated field altered: %v", gotBody["arbitrary_custom_key"])
	}

	// Verify header hygiene.
	if gotHeaders.Get("Authorization") != "Bearer sk-secret-sentinel-key" {
		t.Fatalf("Authorization not forwarded")
	}
	for _, forbidden := range []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "Via", "X-Hop-Secret"} {
		if gotHeaders.Get(forbidden) != "" {
			t.Fatalf("forbidden header %s was forwarded", forbidden)
		}
	}

	// Verify log hygiene.
	logs := logBuf.String()
	for _, secret := range []string{"SECRET_PROMPT_CONTENT", "sk-secret-sentinel-key", "arbitrary_custom_key", "keep-me"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log leaked sensitive value %q: %s", secret, logs)
		}
	}
	for _, want := range []string{`"status":200`, `"model":"gpt-6-luna"`, `"max_tokens->max_completion_tokens,drop_temperature,drop_stop"`, `"prompt_tokens":10`, `"completion_tokens":2`, `"total_tokens":12`, `"finish_reason":"stop"`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("log missing expected metadata %s: %s", want, logs)
		}
	}
}

func TestValidationRejections(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	cases := []struct {
		name string
		body string
	}{
		{"empty", ``},
		{"malformed", `{"model":"gpt-6-luna"`},
		{"trailing", `{"model":"gpt-6-luna"}{}`},
		{"non_object", `["gpt-6-luna"]`},
		{"duplicate_top_key", `{"model":"gpt-6-luna","model":"gpt-6-luna"}`},
		{"duplicate_nested_key", `{"model":"gpt-6-luna","messages":[{"role":"user","role":"assistant","content":"hi"}]}`},
		{"model_not_allowed", `{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`},
		{"model_non_string", `{"model":123,"messages":[]}`},
		{"both_max_keys", `{"model":"gpt-6-luna","max_tokens":10,"max_completion_tokens":10}`},
		{"max_tokens_zero", `{"model":"gpt-6-luna","max_tokens":0}`},
		{"max_tokens_negative", `{"model":"gpt-6-luna","max_tokens":-5}`},
		{"max_tokens_float", `{"model":"gpt-6-luna","max_tokens":10.5}`},
		{"max_tokens_string", `{"model":"gpt-6-luna","max_tokens":"10"}`},
		{"max_tokens_null", `{"model":"gpt-6-luna","max_tokens":null}`},
		{"max_completion_invalid", `{"model":"gpt-6-luna","max_completion_tokens":0}`},
		{"max_completion_null", `{"model":"gpt-6-luna","max_completion_tokens":null}`},
		{"stream_true", `{"model":"gpt-6-luna","stream":true}`},
		{"stream_string", `{"model":"gpt-6-luna","stream":"false"}`},
		{"stream_null", `{"model":"gpt-6-luna","stream":null}`},
	}

	for _, tc := range cases {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer test-key")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400", tc.name, resp.StatusCode)
		}
	}

	if got := upstreamCalls.Load(); got != 0 {
		t.Fatalf("upstream calls = %d, want 0", got)
	}
}

func TestBodySizeBounds(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("a", 2048) + `"}`))
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL, func(c *Config) {
		c.MaxRequestBytes = 256
		c.MaxResponseBytes = 512
	})
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	// Oversized request -> 413
	bigReq := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"` + strings.Repeat("x", 512) + `"}]}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(bigReq))
	req.Header.Set("Authorization", "Bearer test-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("oversized req: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized req status = %d, want 413", resp.StatusCode)
	}

	// Oversized response -> 502
	smallReq := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(smallReq))
	req2.Header.Set("Authorization", "Bearer test-key")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("oversized resp: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("oversized resp status = %d, want 502", resp2.StatusCode)
	}
}

func TestNoRetriesNoRedirectsAndStatusForwarding(t *testing.T) {
	var upstreamCalls atomic.Int32
	var mode atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		if mode.Load() == 1 {
			w.Header().Set("Location", "https://evil.example/steal")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","code":"rate_limit_exceeded","message":"slow down"}}`))
	}))
	defer upstream.Close()

	p, logBuf := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`

	// 429 forwarded once, zero retries
	req1, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req1.Header.Set("Authorization", "Bearer test-key")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("429 req: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", resp1.StatusCode)
	}
	if resp1.Header.Get("Retry-After") != "7" {
		t.Fatalf("Retry-After = %q, want 7", resp1.Header.Get("Retry-After"))
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (no retries)", upstreamCalls.Load())
	}

	// 302 converted to explicit 502 upstream_redirect_forbidden, Location stripped
	mode.Store(1)
	clientNoRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("Authorization", "Bearer test-key")
	resp2, err := clientNoRedirect.Do(req2)
	if err != nil {
		t.Fatalf("302 req: %v", err)
	}
	resp2Body, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp2.StatusCode)
	}
	if resp2.Header.Get("Location") != "" {
		t.Fatalf("Location header leaked: %q", resp2.Header.Get("Location"))
	}
	if !strings.Contains(string(resp2Body), `"upstream_redirect_forbidden"`) {
		t.Fatalf("expected upstream_redirect_forbidden in body, got %s", string(resp2Body))
	}
	if !strings.Contains(logBuf.String(), `"outcome":"upstream_redirect_forbidden"`) {
		t.Fatalf("expected outcome=upstream_redirect_forbidden in log, got %s", logBuf.String())
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", upstreamCalls.Load())
	}
}

func TestTimeoutCancellationAndConcurrencyBound(t *testing.T) {
	var inFlight atomic.Int32
	var maxSeen atomic.Int32
	var upstreamCanceled atomic.Int32
	var notifyStarted atomic.Bool
	upstreamStarted := make(chan struct{}, 1)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if notifyStarted.Load() {
			select {
			case upstreamStarted <- struct{}{}:
			default:
			}
		}
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer inFlight.Add(-1)

		select {
		case <-time.After(120 * time.Millisecond):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`))
		case <-r.Context().Done():
			upstreamCanceled.Add(1)
		}
	}))
	defer upstream.Close()

	// Concurrency bound = 4 with 6 concurrent requests
	p, _ := newTestProxy(t, upstream.URL, func(c *Config) {
		c.MaxConcurrency = 4
		c.RequestTimeout = 2 * time.Second
	})
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`
	errCh := make(chan int, 6)
	for i := 0; i < 6; i++ {
		go func() {
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer test-key")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				errCh <- 0
				return
			}
			resp.Body.Close()
			errCh <- resp.StatusCode
		}()
	}
	for i := 0; i < 6; i++ {
		if code := <-errCh; code != http.StatusOK {
			t.Fatalf("concurrent status = %d, want 200", code)
		}
	}
	if maxSeen.Load() > 4 {
		t.Fatalf("max concurrent upstream requests = %d, want <= 4", maxSeen.Load())
	}

	// Timeout -> 504
	pTimeout, _ := newTestProxy(t, upstream.URL, func(c *Config) {
		c.RequestTimeout = 30 * time.Millisecond
	})
	srvTimeout := httptest.NewServer(pTimeout.Handler())
	defer srvTimeout.Close()

	reqT, _ := http.NewRequest(http.MethodPost, srvTimeout.URL+"/v1/chat/completions", strings.NewReader(body))
	reqT.Header.Set("Authorization", "Bearer test-key")
	respT, err := http.DefaultClient.Do(reqT)
	if err != nil {
		t.Fatalf("timeout req: %v", err)
	}
	respT.Body.Close()
	if respT.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d, want 504", respT.StatusCode)
	}

	// Client cancellation propagates to upstream
	upstreamCanceled.Store(0)
	notifyStarted.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqC := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	reqC.Header.Set("Authorization", "Bearer test-key")
	reqC.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Handler().ServeHTTP(rec, reqC)
	}()
	select {
	case <-upstreamStarted:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request in time")
	}
	<-done
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && upstreamCanceled.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if upstreamCanceled.Load() == 0 {
		t.Fatal("expected upstream request context to be canceled")
	}
}

func makeNestedArrayPayload(totalDepth int) string {
	// Top-level object is depth 1, inner arrays add (totalDepth - 1) levels.
	inner := totalDepth - 1
	return `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}],"extra":` +
		strings.Repeat("[", inner) + `1` + strings.Repeat("]", inner) + `}`
}

func TestJSONDepthBoundsAndMalformed2MiB(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`))
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	// Depth 63 -> 200
	// Depth 64 -> 200
	// Depth 65 -> 400
	for _, tc := range []struct {
		depth int
		want  int
	}{
		{63, http.StatusOK},
		{64, http.StatusOK},
		{65, http.StatusBadRequest},
	} {
		payload := makeNestedArrayPayload(tc.depth)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer test-key")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("depth %d: %v", tc.depth, err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("depth %d status = %d, want %d", tc.depth, resp.StatusCode, tc.want)
		}
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", upstreamCalls.Load())
	}

	// Malformed 2MiB deeply nested JSON -> 400 without upstream call or OOM/stack overflow.
	prefix := `{"model":"gpt-6-luna","extra":`
	malformed2MiB := prefix + strings.Repeat("[", int(DefaultMaxRequestBytes)-len(prefix)-10)
	var wg sync.WaitGroup
	statuses := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(malformed2MiB))
			req.Header.Set("Authorization", "Bearer test-key")
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				statuses[idx] = 0
				return
			}
			resp.Body.Close()
			statuses[idx] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	for i, code := range statuses {
		if code != http.StatusBadRequest {
			t.Fatalf("concurrent malformed 2MiB[%d] status = %d, want 400", i, code)
		}
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstream calls after malformed 2MiB = %d, want 2", upstreamCalls.Load())
	}
}

func TestDuplicateContentTypeRejected(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Add("Content-Type", "application/json")
	req.Header.Add("Content-Type", "text/plain")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("req: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", resp.StatusCode)
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0", upstreamCalls.Load())
	}
}

func TestSemaphoreSaturationWaitDeadlineAndCancel(t *testing.T) {
	var upstreamCalls atomic.Int32
	inFlightStarted := make(chan struct{}, 2)
	releaseUpstream := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseUpstream) }) }

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		inFlightStarted <- struct{}{}
		select {
		case <-releaseUpstream:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"ok"}}]}`))
		case <-r.Context().Done():
		}
	}))
	defer upstream.Close()
	defer release()

	// MaxConcurrency=1, MaxQueue=1 -> total capacity 2; 3rd request fails fast with 503.
	p, logBuf := newTestProxy(t, upstream.URL, func(c *Config) {
		c.MaxConcurrency = 1
		c.MaxQueue = 1
		c.RequestTimeout = 200 * time.Millisecond
	})
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`

	// Request 1: occupies the single concurrency slot.
	done1 := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done1 <- 0
			return
		}
		resp.Body.Close()
		done1 <- resp.StatusCode
	}()
	<-inFlightStarted

	// Request 2: occupies the single queue slot with a shorter deadline (80ms) than req1 (200ms) -> 503 without calling upstream.
	done2 := make(chan int, 1)
	go func() {
		ctx2, cancel2 := context.WithTimeout(context.Background(), 80*time.Millisecond)
		defer cancel2()
		req, _ := http.NewRequestWithContext(ctx2, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			// If client transport timed out simultaneously, wait is still bounded and zero upstream calls occur.
			done2 <- -1
			return
		}
		resp.Body.Close()
		done2 <- resp.StatusCode
	}()

	// Give Request 2 a moment to enter the queue before sending Request 3.
	time.Sleep(25 * time.Millisecond)

	// Request 3: queue is saturated -> immediate 503 without calling upstream.
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req3.Header.Set("Authorization", "Bearer test-key")
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("req3: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("saturated req3 status = %d, want 503", resp3.StatusCode)
	}

	// Wait for Request 1 and Request 2 to finish via timeout.
	if code2 := <-done2; code2 != http.StatusServiceUnavailable && code2 != -1 {
		t.Fatalf("queued req2 wait-deadline status = %d, want 503 (or client deadline -1)", code2)
	}
	if code1 := <-done1; code1 != http.StatusGatewayTimeout {
		t.Fatalf("in-flight req1 timeout status = %d, want 504", code1)
	}
	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (rejected/timed-out waiters must not call upstream)", upstreamCalls.Load())
	}

	// Now test client cancellation while waiting for semaphore -> 499 canceled, 0 upstream calls for waiter.
	pCancel, logCancel := newTestProxy(t, upstream.URL, func(c *Config) {
		c.MaxConcurrency = 1
		c.MaxQueue = 1
		c.RequestTimeout = 2 * time.Second
	})
	srvCancel := httptest.NewServer(pCancel.Handler())
	defer srvCancel.Close()

	upstreamCalls.Store(0)
	doneHold := make(chan int, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, srvCancel.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer test-key")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			doneHold <- 0
			return
		}
		resp.Body.Close()
		doneHold <- resp.StatusCode
	}()
	<-inFlightStarted

	ctxWait, cancelWait := context.WithCancel(context.Background())
	reqWait := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctxWait)
	reqWait.Header.Set("Authorization", "Bearer test-key")
	recWait := httptest.NewRecorder()
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		pCancel.Handler().ServeHTTP(recWait, reqWait)
	}()
	time.Sleep(25 * time.Millisecond)
	cancelWait()
	<-waitDone
	release()
	<-doneHold

	if upstreamCalls.Load() != 1 {
		t.Fatalf("upstream calls = %d, want 1", upstreamCalls.Load())
	}
	if !strings.Contains(logCancel.String(), `"outcome":"canceled"`) {
		t.Fatalf("expected outcome=canceled in log, got %s", logCancel.String())
	}
	_ = logBuf
}

func TestResponseReadCancellationClassifiedAsCanceled(t *testing.T) {
	headersSent := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop"`))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case headersSent <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer upstream.Close()

	p, logBuf := newTestProxy(t, upstream.URL, func(c *Config) {
		c.RequestTimeout = 2 * time.Second
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer test-key")
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Handler().ServeHTTP(rec, req)
	}()

	select {
	case <-headersSent:
		cancel()
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not flush partial response in time")
	}
	<-done

	logs := logBuf.String()
	if !strings.Contains(logs, `"outcome":"canceled"`) {
		t.Fatalf("expected outcome=canceled during response read cancel, got %s", logs)
	}
	if strings.Contains(logs, `"outcome":"upstream_read_error"`) {
		t.Fatalf("misclassified response read cancel as upstream_read_error: %s", logs)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNoRetryOnHTTP2OrDroppedIdleConnection(t *testing.T) {
	// 1. Verify upReq.GetBody == nil when sent over HTTP/2 Transport.
	var h2Calls atomic.Int32
	h2Upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h2Calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"h2"}}]}`))
	}))
	h2Upstream.EnableHTTP2 = true
	h2Upstream.StartTLS()
	defer h2Upstream.Close()

	pH2, _ := newTestProxy(t, h2Upstream.URL)
	baseH2Transport := pH2.client.Transport.(*http.Transport)
	baseH2Transport.TLSClientConfig = h2Upstream.Client().Transport.(*http.Transport).TLSClientConfig
	var sawNonNilGetBody atomic.Bool
	pH2.client.Transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if r.GetBody != nil {
			sawNonNilGetBody.Store(true)
		}
		return baseH2Transport.RoundTrip(r)
	})
	srvH2 := httptest.NewServer(pH2.Handler())
	defer srvH2.Close()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`
	reqH2, _ := http.NewRequest(http.MethodPost, srvH2.URL+"/v1/chat/completions", strings.NewReader(body))
	reqH2.Header.Set("Authorization", "Bearer test-key")
	respH2, err := http.DefaultClient.Do(reqH2)
	if err != nil {
		t.Fatalf("h2 req: %v", err)
	}
	respH2.Body.Close()
	if respH2.StatusCode != http.StatusOK {
		t.Fatalf("h2 status = %d, want 200", respH2.StatusCode)
	}
	if sawNonNilGetBody.Load() {
		t.Fatal("upReq.GetBody must be nil to prevent HTTP/2 automatic POST retries")
	}
	if h2Calls.Load() != 1 {
		t.Fatalf("h2 upstream calls = %d, want 1", h2Calls.Load())
	}

	// 2. Verify dropped connection on 2nd POST returns 502 with zero automatic retries.
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := upstreamCalls.Add(1)
		if call == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"first"}}]}`))
			return
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
				return
			}
		}
		t.Error("expected http.Hijacker to be supported")
	}))
	defer upstream.Close()

	p, _ := newTestProxy(t, upstream.URL)
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	req1, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req1.Header.Set("Authorization", "Bearer test-key")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("req1: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("req1 status = %d, want 200", resp1.StatusCode)
	}

	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req2.Header.Set("Authorization", "Bearer test-key")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("req2: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Fatalf("req2 status = %d, want 502", resp2.StatusCode)
	}
	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2 (must not retry dropped POST)", upstreamCalls.Load())
	}
}

func TestSemaphoreQueueTimeout(t *testing.T) {
	var upstreamCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	p, logBuf := newTestProxy(t, upstream.URL, func(c *Config) {
		c.MaxConcurrency = 1
		c.MaxQueue = 1
		c.RequestTimeout = 60 * time.Millisecond
	})
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	// Occupy the single concurrency slot beyond RequestTimeout so the queued
	// request hits context.DeadlineExceeded on p.sem rather than client cancel.
	p.sem <- struct{}{}
	defer func() { <-p.sem }()

	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-key")

	resp, err := (&http.Client{Timeout: 2 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("req2 failed: %v", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read resp2 body: %v", err)
	}

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 (body: %s)", resp.StatusCode, respBody)
	}

	var errResp struct {
		Error struct {
			Type    string `json:"type"`
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBody, &errResp); err != nil {
		t.Fatalf("unmarshal error body %q: %v", respBody, err)
	}
	if errResp.Error.Type != "server_error" || errResp.Error.Code != "server_busy" || errResp.Error.Message != "proxy concurrency wait timed out" {
		t.Fatalf("unexpected error payload: %+v", errResp.Error)
	}
	if !strings.Contains(logBuf.String(), `"outcome":"queue_timeout"`) {
		t.Fatalf("expected outcome=queue_timeout in log, got %s", logBuf.String())
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("upstream calls = %d, want 0 (timed-out queued request must not POST upstream)", upstreamCalls.Load())
	}
}

func TestNoRetryOnHTTP2MidStreamResetAndRefusedStream(t *testing.T) {
	body := `{"model":"gpt-6-luna","messages":[{"role":"user","content":"hi"}]}`

	// 1. Actual httptest TLS HTTP/2 server inducing mid-stream RST_STREAM via http.ErrAbortHandler.
	var midStreamCalls atomic.Int32
	var sawHTTP2 atomic.Bool
	h2Upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		midStreamCalls.Add(1)
		if r.ProtoMajor == 2 {
			sawHTTP2.Store(true)
		}
		_, _ = io.ReadAll(r.Body)
		panic(http.ErrAbortHandler)
	}))
	h2Upstream.EnableHTTP2 = true
	h2Upstream.StartTLS()
	defer h2Upstream.Close()

	pMid, _ := newTestProxy(t, h2Upstream.URL)
	pMid.client.Transport.(*http.Transport).TLSClientConfig = h2Upstream.Client().Transport.(*http.Transport).TLSClientConfig
	srvMid := httptest.NewServer(pMid.Handler())
	defer srvMid.Close()

	reqMid, _ := http.NewRequest(http.MethodPost, srvMid.URL+"/v1/chat/completions", strings.NewReader(body))
	reqMid.Header.Set("Authorization", "Bearer test-key")
	respMid, err := http.DefaultClient.Do(reqMid)
	if err != nil {
		t.Fatalf("mid-stream h2 req: %v", err)
	}
	respMid.Body.Close()
	if respMid.StatusCode != http.StatusBadGateway {
		t.Fatalf("mid-stream h2 status = %d, want 502", respMid.StatusCode)
	}
	if !sawHTTP2.Load() {
		t.Fatal("expected upstream request to negotiate HTTP/2")
	}
	if got := midStreamCalls.Load(); got != 1 {
		t.Fatalf("mid-stream h2 upstream calls = %d, want 1 (must not retry)", got)
	}

	// 2. Raw TLS ALPN h2 listener sending an explicit HTTP/2 RST_STREAM (REFUSED_STREAM = 0x7).
	tlsCert := h2Upstream.TLS.Certificates[0]
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{tlsCert},
		NextProtos:   []string{"h2"},
	})
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	defer ln.Close()

	var headersFrames atomic.Int32
	var wg sync.WaitGroup
	var (
		mu       sync.Mutex
		conns    []netConnWithTimeout
		lnClosed bool
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if lnClosed {
				mu.Unlock()
				_ = conn.Close()
				return
			}
			conns = append(conns, conn)
			mu.Unlock()
			wg.Add(1)
			go func(c netConnWithTimeout) {
				defer wg.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))

				preface := make([]byte, 24)
				if _, err := io.ReadFull(c, preface); err != nil {
					return
				}
				// Send empty server SETTINGS frame.
				if _, err := c.Write([]byte{0, 0, 0, 0x4, 0, 0, 0, 0, 0}); err != nil {
					return
				}

				var hdr [9]byte
				for {
					if _, err := io.ReadFull(c, hdr[:]); err != nil {
						return
					}
					length := int(hdr[0])<<16 | int(hdr[1])<<8 | int(hdr[2])
					frameType := hdr[3]
					flags := hdr[4]
					streamID := binary.BigEndian.Uint32(hdr[5:9]) & 0x7fffffff

					if length > 0 {
						payload := make([]byte, length)
						if _, err := io.ReadFull(c, payload); err != nil {
							return
						}
					}

					switch frameType {
					case 0x4: // SETTINGS
						if flags&0x1 == 0 {
							_, _ = c.Write([]byte{0, 0, 0, 0x4, 0x1, 0, 0, 0, 0})
						}
					case 0x1: // HEADERS
						headersFrames.Add(1)
						// Send RST_STREAM (0x3) with ErrCodeRefusedStream (0x7) on streamID.
						var rst [13]byte
						rst[2] = 4   // length = 4
						rst[3] = 0x3 // type = RST_STREAM
						binary.BigEndian.PutUint32(rst[5:9], streamID)
						binary.BigEndian.PutUint32(rst[9:13], 0x7) // REFUSED_STREAM
						_, _ = c.Write(rst[:])
					}
				}
			}(conn)
		}
	}()

	pRefused, _ := newTestProxy(t, "https://"+ln.Addr().String()+"/v1/chat/completions")
	pRefusedTransport := pRefused.client.Transport.(*http.Transport)
	pRefusedTransport.TLSClientConfig = h2Upstream.Client().Transport.(*http.Transport).TLSClientConfig
	defer pRefusedTransport.CloseIdleConnections()
	srvRefused := httptest.NewServer(pRefused.Handler())
	defer srvRefused.Close()

	reqRefused, _ := http.NewRequest(http.MethodPost, srvRefused.URL+"/v1/chat/completions", strings.NewReader(body))
	reqRefused.Header.Set("Authorization", "Bearer test-key")
	respRefused, err := http.DefaultClient.Do(reqRefused)
	if err != nil {
		t.Fatalf("refused-stream h2 req: %v", err)
	}
	respRefused.Body.Close()
	pRefusedTransport.CloseIdleConnections()
	ln.Close()
	mu.Lock()
	lnClosed = true
	for _, c := range conns {
		_ = c.Close()
	}
	mu.Unlock()
	wg.Wait()

	if respRefused.StatusCode != http.StatusBadGateway {
		t.Fatalf("refused-stream h2 status = %d, want 502", respRefused.StatusCode)
	}
	if got := headersFrames.Load(); got != 1 {
		t.Fatalf("refused-stream h2 HEADERS frames = %d, want 1 (must not replay POST on REFUSED_STREAM)", got)
	}
}

type netConnWithTimeout interface {
	io.ReadWriteCloser
	SetDeadline(time.Time) error
}
