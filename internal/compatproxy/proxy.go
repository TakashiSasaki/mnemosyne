package compatproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	// DefaultListenAddr is the default literal loopback listen address.
	DefaultListenAddr = "127.0.0.1:8798"
	// DefaultUpstreamURL is the fixed OpenAI Chat Completions endpoint.
	DefaultUpstreamURL = "https://api.openai.com/v1/chat/completions"
	// DefaultMaxRequestBytes bounds inbound request bodies to 2 MiB.
	DefaultMaxRequestBytes int64 = 2 << 20
	// DefaultMaxResponseBytes bounds upstream response bodies to 4 MiB.
	DefaultMaxResponseBytes int64 = 4 << 20
	// DefaultMaxConcurrency bounds concurrent upstream requests to 4.
	DefaultMaxConcurrency = 4
	// DefaultMaxQueue bounds requests waiting for a concurrency slot to 4 (8 total in-flight + queued).
	DefaultMaxQueue = 4
	// DefaultRequestTimeout matches Mnemosyne's 60s client timeout.
	DefaultRequestTimeout = 60 * time.Second
)

// Config configures the OpenAI API compatibility proxy.
type Config struct {
	Version           string
	UpstreamURL       string
	AllowTestUpstream bool
	Profiles          map[string]ModelProfile
	MaxRequestBytes   int64
	MaxResponseBytes  int64
	MaxConcurrency    int
	MaxQueue          int // 0 uses DefaultMaxQueue; negative disables queueing (fail-fast 503).
	RequestTimeout    time.Duration
	Logger            *slog.Logger
}

// Proxy is a bounded, non-retrying OpenAI Chat Completions compatibility proxy.
type Proxy struct {
	version      string
	upstreamURL  string
	profiles     map[string]ModelProfile
	maxReqBytes  int64
	maxRespBytes int64
	timeout      time.Duration
	queueSem     chan struct{}
	sem          chan struct{}
	client       *http.Client
	logger       *slog.Logger
}

// New constructs a validated Proxy instance.
func New(cfg Config) (*Proxy, error) {
	upstreamURL := cfg.UpstreamURL
	if upstreamURL == "" {
		upstreamURL = DefaultUpstreamURL
	}
	if !cfg.AllowTestUpstream && upstreamURL != DefaultUpstreamURL {
		return nil, errors.New("arbitrary upstream URL is prohibited")
	}

	profiles := cfg.Profiles
	if profiles == nil {
		profiles = DefaultProfiles()
	}

	maxReq := cfg.MaxRequestBytes
	if maxReq <= 0 {
		maxReq = DefaultMaxRequestBytes
	}
	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = DefaultMaxResponseBytes
	}
	maxConc := cfg.MaxConcurrency
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrency
	}
	maxQueue := DefaultMaxQueue
	if cfg.MaxQueue < 0 {
		maxQueue = 0
	} else if cfg.MaxQueue > 0 {
		maxQueue = cfg.MaxQueue
	}
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	version := cfg.Version
	if version == "" {
		version = "0.1.0"
	}

	transport := &http.Transport{
		Proxy: nil, // Explicitly disable ambient HTTP_PROXY/HTTPS_PROXY.
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	return &Proxy{
		version:      version,
		upstreamURL:  upstreamURL,
		profiles:     profiles,
		maxReqBytes:  maxReq,
		maxRespBytes: maxResp,
		timeout:      timeout,
		sem:          make(chan struct{}, maxConc),
		queueSem:     make(chan struct{}, maxConc+maxQueue),
		client:       client,
		logger:       logger,
	}, nil
}

// Handler returns the HTTP handler enforcing exact path routing.
func (p *Proxy) Handler() http.Handler {
	return http.HandlerFunc(p.serveHTTP)
}

func (p *Proxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		p.handleHealthz(w, r)
	case "/v1/chat/completions":
		p.handleChatCompletions(w, r)
	default:
		writeJSONError(w, http.StatusNotFound, "invalid_request_error", "not_found", "", "endpoint not found")
	}
}

func (p *Proxy) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "", "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": "openai-compat-proxy",
		"version": p.version,
	})
}

func (p *Proxy) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		p.logOutcome(r.Method, r.URL.Path, http.StatusMethodNotAllowed, start, "method_not_allowed", RequestMeta{}, responseMeta{})
		writeJSONError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "", "method not allowed")
		return
	}

	token, ok := extractBearerToken(r.Header)
	if !ok {
		p.logOutcome(r.Method, r.URL.Path, http.StatusUnauthorized, start, "unauthorized", RequestMeta{}, responseMeta{})
		writeJSONError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "", "valid Bearer authorization is required")
		return
	}

	ctVals := r.Header.Values("Content-Type")
	if len(ctVals) > 1 {
		p.logOutcome(r.Method, r.URL.Path, http.StatusUnsupportedMediaType, start, "unsupported_media_type", RequestMeta{}, responseMeta{})
		writeJSONError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported_media_type", "", "multiple Content-Type headers are not allowed")
		return
	}
	if len(ctVals) == 1 {
		mediaType, _, err := mime.ParseMediaType(ctVals[0])
		if err != nil || mediaType != "application/json" {
			p.logOutcome(r.Method, r.URL.Path, http.StatusUnsupportedMediaType, start, "unsupported_media_type", RequestMeta{}, responseMeta{})
			writeJSONError(w, http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported_media_type", "", "Content-Type must be application/json")
			return
		}
	}

	r.Body = http.MaxBytesReader(w, r.Body, p.maxReqBytes)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			p.logOutcome(r.Method, r.URL.Path, http.StatusRequestEntityTooLarge, start, "request_too_large", RequestMeta{}, responseMeta{})
			writeJSONError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "", "request body exceeds maximum size")
			return
		}
		p.logOutcome(r.Method, r.URL.Path, http.StatusBadRequest, start, "read_error", RequestMeta{}, responseMeta{})
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "", "failed to read request body")
		return
	}

	transformedBody, reqMeta, err := TransformRequest(rawBody, p.profiles)
	if err != nil {
		var valErr *ValidationError
		if errors.As(err, &valErr) {
			p.logOutcome(r.Method, r.URL.Path, valErr.Status, start, "validation_rejected", RequestMeta{}, responseMeta{})
			writeJSONError(w, valErr.Status, "invalid_request_error", valErr.Code, valErr.Param, valErr.Message)
			return
		}
		p.logOutcome(r.Method, r.URL.Path, http.StatusBadRequest, start, "validation_rejected", RequestMeta{}, responseMeta{})
		writeJSONError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "", "invalid request")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), p.timeout)
	defer cancel()

	select {
	case p.queueSem <- struct{}{}:
		defer func() { <-p.queueSem }()
	default:
		p.logOutcome(r.Method, r.URL.Path, http.StatusServiceUnavailable, start, "overloaded", reqMeta, responseMeta{})
		writeJSONError(w, http.StatusServiceUnavailable, "server_error", "server_busy", "", "proxy concurrency capacity exceeded")
		return
	}

	select {
	case p.sem <- struct{}{}:
		defer func() { <-p.sem }()
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.logOutcome(r.Method, r.URL.Path, http.StatusServiceUnavailable, start, "queue_timeout", reqMeta, responseMeta{})
			writeJSONError(w, http.StatusServiceUnavailable, "server_error", "server_busy", "", "proxy concurrency wait timed out")
			return
		}
		p.logOutcome(r.Method, r.URL.Path, 499, start, "canceled", reqMeta, responseMeta{})
		return
	}

	upReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.upstreamURL, bytes.NewReader(transformedBody))
	if err != nil {
		p.logOutcome(r.Method, r.URL.Path, http.StatusInternalServerError, start, "internal_error", reqMeta, responseMeta{})
		writeJSONError(w, http.StatusInternalServerError, "server_error", "internal_error", "", "failed to build upstream request")
		return
	}
	// Clear GetBody so net/http (including HTTP/2 Transport) cannot automatically replay a chargeable POST.
	upReq.GetBody = nil
	// Set strictly allowlisted outbound headers; omit hop-by-hop and forwarding headers.
	upReq.Header.Set("Authorization", "Bearer "+token)
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("Accept", "application/json")
	upReq.Header.Set("User-Agent", "openai-compat-proxy/"+p.version)

	resp, err := p.client.Do(upReq)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.logOutcome(r.Method, r.URL.Path, http.StatusGatewayTimeout, start, "timeout", reqMeta, responseMeta{})
			writeJSONError(w, http.StatusGatewayTimeout, "server_error", "upstream_timeout", "", "upstream request timed out")
			return
		}
		if errors.Is(r.Context().Err(), context.Canceled) {
			p.logOutcome(r.Method, r.URL.Path, 499, start, "canceled", reqMeta, responseMeta{})
			return
		}
		p.logOutcome(r.Method, r.URL.Path, http.StatusBadGateway, start, "upstream_error", reqMeta, responseMeta{})
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_error", "", "upstream request failed")
		return
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, p.maxRespBytes+1))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			p.logOutcome(r.Method, r.URL.Path, http.StatusGatewayTimeout, start, "timeout", reqMeta, responseMeta{})
			writeJSONError(w, http.StatusGatewayTimeout, "server_error", "upstream_timeout", "", "upstream response timed out")
			return
		}
		if errors.Is(r.Context().Err(), context.Canceled) {
			p.logOutcome(r.Method, r.URL.Path, 499, start, "canceled", reqMeta, responseMeta{})
			return
		}
		p.logOutcome(r.Method, r.URL.Path, http.StatusBadGateway, start, "upstream_read_error", reqMeta, responseMeta{})
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_error", "", "failed to read upstream response")
		return
	}
	if int64(len(respBody)) > p.maxRespBytes {
		p.logOutcome(r.Method, r.URL.Path, http.StatusBadGateway, start, "upstream_response_too_large", reqMeta, responseMeta{})
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_response_too_large", "", "upstream response exceeds maximum size")
		return
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		p.logOutcome(r.Method, r.URL.Path, http.StatusBadGateway, start, "upstream_redirect_forbidden", reqMeta, responseMeta{})
		writeJSONError(w, http.StatusBadGateway, "server_error", "upstream_redirect_forbidden", "", "upstream redirect is forbidden")
		return
	}

	rMeta := extractResponseMeta(respBody)
	outcome := "ok"
	if resp.StatusCode >= 400 {
		outcome = "upstream_http_error"
	}
	p.logOutcome(r.Method, r.URL.Path, resp.StatusCode, start, outcome, reqMeta, rMeta)

	copySafeResponseHeaders(w.Header(), resp.Header)
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(respBody)
}

func extractBearerToken(h http.Header) (string, bool) {
	vals := h.Values("Authorization")
	if len(vals) != 1 {
		return "", false
	}
	parts := strings.SplitN(vals[0], " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", false
	}
	token := parts[1]
	if token == "" {
		return "", false
	}
	for i := 0; i < len(token); i++ {
		b := token[i]
		if b <= 0x20 || b >= 0x7f {
			return "", false
		}
	}
	return token, true
}

func copySafeResponseHeaders(dst, src http.Header) {
	for _, name := range []string{"Content-Type", "Retry-After", "X-Request-Id", "Openai-Processing-Ms"} {
		if val := src.Get(name); val != "" {
			dst.Set(name, val)
		}
	}
}

type responseMeta struct {
	HasUsage         bool
	PromptTokens     int64
	CompletionTokens int64
	TotalTokens      int64
	FinishReason     string
}

func extractResponseMeta(body []byte) responseMeta {
	var parsed struct {
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			TotalTokens      int64 `json:"total_tokens"`
		} `json:"usage"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return responseMeta{}
	}
	var out responseMeta
	if parsed.Usage != nil {
		out.HasUsage = true
		out.PromptTokens = parsed.Usage.PromptTokens
		out.CompletionTokens = parsed.Usage.CompletionTokens
		out.TotalTokens = parsed.Usage.TotalTokens
	}
	if len(parsed.Choices) > 0 {
		out.FinishReason = sanitizeFinishReason(parsed.Choices[0].FinishReason)
	}
	return out
}

func sanitizeFinishReason(s string) string {
	switch s {
	case "stop", "length", "content_filter", "tool_calls", "function_call":
		return s
	default:
		return ""
	}
}

func (p *Proxy) logOutcome(method, path string, status int, start time.Time, outcome string, reqMeta RequestMeta, respMeta responseMeta) {
	attrs := []any{
		"method", method,
		"path", path,
		"status", status,
		"duration_ms", time.Since(start).Milliseconds(),
		"outcome", outcome,
	}
	if reqMeta.Model != "" {
		attrs = append(attrs, "model", reqMeta.Model)
	}
	if len(reqMeta.Transforms) > 0 {
		attrs = append(attrs, "transforms", strings.Join(reqMeta.Transforms, ","))
	}
	if respMeta.HasUsage {
		attrs = append(attrs,
			"prompt_tokens", respMeta.PromptTokens,
			"completion_tokens", respMeta.CompletionTokens,
			"total_tokens", respMeta.TotalTokens,
		)
	}
	if respMeta.FinishReason != "" {
		attrs = append(attrs, "finish_reason", respMeta.FinishReason)
	}
	p.logger.Info("compatproxy request", attrs...)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, errType, code, param, message string) {
	errObj := map[string]any{
		"type":    errType,
		"code":    code,
		"message": message,
	}
	if param != "" {
		errObj["param"] = param
	}
	writeJSON(w, status, map[string]any{
		"error": errObj,
	})
}
