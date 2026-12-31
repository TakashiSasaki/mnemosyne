// Package bridge exposes an unmodified Streamable HTTP Mnemosyne backend through a Go MCP bridge
// that normalizes tool arguments, enriches truncation/length metadata, provides composite full-text
// recall, and re-ranks hybrid recall results without patching upstream code.
package bridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fullGetV1MetaKey = "mnemosyne.local/fullGetV1"

type callRefKey struct{}
type lockWaitMSKey struct{}
type callTrackerKey struct{}

type callTracker struct {
	callRef               string
	lockWaitMS            int64
	outcome               string
	primaryBytes          int
	backendCalls          int
	backendTotalBytes     int
	backendErrors         int
	fallbackCalls         int
	identifierRescueCalls int
	fullRequested         int
	fullFetched           int
	fullNotFound          int
	fullFailed            int
	fullPartials          int
	fullGetV1Hits         int
}

func newCallRef() string {
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	return hex.EncodeToString(nonce[:])
}

func callReference(ctx context.Context) string {
	if t := callTrackerFromContext(ctx); t != nil && t.callRef != "" {
		return t.callRef
	}
	ref, _ := ctx.Value(callRefKey{}).(string)
	return ref
}

func lockWaitMSFromContext(ctx context.Context) int64 {
	v, _ := ctx.Value(lockWaitMSKey{}).(int64)
	return v
}

func callTrackerFromContext(ctx context.Context) *callTracker {
	t, _ := ctx.Value(callTrackerKey{}).(*callTracker)
	return t
}

func (t *callTracker) recordBackendCall(bytes int, err error) {
	if t == nil {
		return
	}
	t.backendCalls++
	if err != nil {
		t.backendErrors++
		return
	}
	t.backendTotalBytes += bytes
}

func (t *callTracker) setPrimaryBytes(bytes int) {
	if t != nil && t.primaryBytes == 0 && bytes > 0 {
		t.primaryBytes = bytes
	}
}

func (b *Bridge) beginToolCall(ctx context.Context, toolName string) (*callTracker, context.Context, func()) {
	ref := callReference(ctx)
	if ref == "" {
		ref = newCallRef()
	}
	tracker := &callTracker{
		callRef:    ref,
		lockWaitMS: lockWaitMSFromContext(ctx),
		outcome:    "rpc_error",
	}
	start := time.Now()
	ctx = context.WithValue(ctx, callRefKey{}, ref)
	ctx = context.WithValue(ctx, callTrackerKey{}, tracker)
	finish := func() {
		attrs := []any{
			"tool", toolName,
			"call_ref", tracker.callRef,
			"duration_ms", time.Since(start).Milliseconds(),
			"lock_wait_ms", tracker.lockWaitMS,
			"outcome", tracker.outcome,
			"backend_result_bytes", tracker.primaryBytes,
			"backend_calls", tracker.backendCalls,
			"backend_total_bytes", tracker.backendTotalBytes,
			"backend_errors", tracker.backendErrors,
		}
		if tracker.fallbackCalls > 0 {
			attrs = append(attrs, "fallback_calls", tracker.fallbackCalls)
		}
		if tracker.identifierRescueCalls > 0 {
			attrs = append(attrs, "identifier_rescue_calls", tracker.identifierRescueCalls)
		}
		if toolName == "mnemosyne_recall_full" || tracker.fullRequested > 0 {
			attrs = append(attrs,
				"full_requested", tracker.fullRequested,
				"full_fetched", tracker.fullFetched,
				"full_not_found", tracker.fullNotFound,
				"full_failed", tracker.fullFailed,
				"full_partials", tracker.fullPartials,
				"full_get_v1_hits", tracker.fullGetV1Hits,
			)
		}
		b.logger.Info("MCP tool call completed", attrs...)
	}
	return tracker, ctx, finish
}

func rejectContinuations(req *mcp.CallToolRequest) error {
	if req != nil && req.Params != nil && (len(req.Params.InputResponses) != 0 || req.Params.RequestState != "") {
		return &jsonrpc.Error{Code: -32602, Message: "legacy backend does not support multi-round-trip continuations"}
	}
	return nil
}

// Config describes one backend and one shared application session.
type Config struct {
	BackendURL           string
	BackendProtocol      string
	Version              string
	ServerName           string
	ServerTitle          string
	ServerWebsiteURL     string
	ServerIcons          []mcp.Icon
	RequestTimeout       time.Duration
	StartupTimeout       time.Duration
	MaintenanceLock      string
	HTTPClient           *http.Client
	Logger               *slog.Logger
	KeepAliveInterval    time.Duration
	ProbeTimeout         time.Duration
	DefaultAuthor        string
	RecallCap            int
	MaxWriteChars        int
	MaxSharedWriteChars  int
	SharedDBPath         string
	SharedKeysDBPath     string
	ExportDir            string
	UnifySharedToDefault bool
	// The CLI always sets CoreSharedKeys in unified mode. Older embedded
	// callers may still exercise the bridge-managed key store explicitly.
	CoreSharedKeys bool
}

// Bridge owns a backend session and a snapshot of its tools and prompts.
type Bridge struct {
	backend              *managedBackend
	server               *mcp.Server
	sharedStore          *sharedStore
	hasSharedStatsTool   bool
	hasSharedForgetTool  bool
	exportDir            string
	unifySharedToDefault bool
	coreSharedKeys       bool
	logger               *slog.Logger
	timeout              time.Duration
	version              string
	defaultAuthor        string
	recallCap            int
	maxWriteChars        int
	maxSharedWriteChars  int
	catalogFingerprint   string
	tools                int
	prompts              int
}

func (b *Bridge) limits() behaviorLimits {
	rc := b.recallCap
	if rc <= 0 {
		rc = DefaultRecallCap
	}
	return behaviorLimits{
		RecallCap:            rc,
		MaxWriteChars:        b.maxWriteChars,
		MaxSharedWriteChars:  b.maxSharedWriteChars,
		ExportDir:            b.exportDir,
		UnifySharedToDefault: b.unifySharedToDefault,
	}
}

// New connects, initializes the legacy backend, and imports its catalog.
// Catalog discovery is read-only. A partially retrieved catalog is never served.
func New(ctx context.Context, cfg Config) (_ *Bridge, err error) {
	if cfg.CoreSharedKeys && !cfg.UnifySharedToDefault {
		return nil, errors.New("Core-managed shared keys require the unified default bank")
	}
	u, err := url.Parse(cfg.BackendURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Fragment != "" || u.RawQuery != "" {
		return nil, errors.New("backend must be an http(s) URL without userinfo, query, or fragment")
	}
	if cfg.BackendProtocol == "" {
		cfg.BackendProtocol = "2025-06-18"
	}
	switch cfg.BackendProtocol {
	case "2025-03-26", "2025-06-18", "2025-11-25":
	default:
		return nil, errors.New("backend protocol must be an initialization-based MCP revision")
	}
	if cfg.RequestTimeout <= 0 {
		return nil, errors.New("request timeout must be positive")
	}
	if cfg.StartupTimeout < 0 {
		return nil, errors.New("startup timeout cannot be negative")
	}
	if cfg.KeepAliveInterval == 0 {
		cfg.KeepAliveInterval = 30 * time.Second
	}
	if cfg.ProbeTimeout == 0 {
		cfg.ProbeTimeout = 5 * time.Second
	}
	if cfg.KeepAliveInterval < 0 || cfg.ProbeTimeout < 0 {
		return nil, errors.New("keepalive interval and probe timeout must be positive")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.ServerName = strings.TrimSpace(cfg.ServerName); cfg.ServerName == "" {
		cfg.ServerName = "mnemosyne-mcp-bridge"
	}
	if cfg.ServerWebsiteURL != "" {
		website, parseErr := url.Parse(cfg.ServerWebsiteURL)
		if parseErr != nil || website.Host == "" || (website.Scheme != "https" && website.Scheme != "http") || website.User != nil {
			return nil, errors.New("server website must be an http(s) URL without userinfo")
		}
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	// Do not follow a backend redirect into another trust boundary.
	copyClient := *client
	copyClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	budget := cfg.StartupTimeout
	if budget == 0 {
		budget = cfg.RequestTimeout
	}
	startup, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	session, catalog, err := startBackend(startup, cfg, &copyClient)
	if err != nil {
		return nil, err
	}
	if cfg.RecallCap <= 0 {
		cfg.RecallCap = DefaultRecallCap
	}
	if cfg.MaxWriteChars == 0 {
		cfg.MaxWriteChars = DefaultMaxWriteChars
	}
	if cfg.MaxSharedWriteChars == 0 {
		cfg.MaxSharedWriteChars = DefaultMaxSharedWriteChars
	}
	b := &Bridge{
		timeout:              cfg.RequestTimeout,
		logger:               cfg.Logger,
		version:              cfg.Version,
		defaultAuthor:        strings.TrimSpace(cfg.DefaultAuthor),
		recallCap:            cfg.RecallCap,
		maxWriteChars:        cfg.MaxWriteChars,
		maxSharedWriteChars:  cfg.MaxSharedWriteChars,
		exportDir:            strings.TrimSpace(cfg.ExportDir),
		unifySharedToDefault: cfg.UnifySharedToDefault,
		coreSharedKeys:       cfg.CoreSharedKeys,
	}
	defer func() {
		// SDK registration rejects malformed schemas with a panic. Surface that as
		// a startup error, rather than publishing a partially registered catalog.
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("invalid backend catalog: %v", recovered)
		}
		if err != nil {
			_ = session.closeWithin(startup)
			if b.sharedStore != nil {
				_ = b.sharedStore.Close()
			}
		}
	}()
	b.catalogFingerprint = hex.EncodeToString(catalog.fingerprint[:])
	expected := expectedCatalogFingerprint
	if cfg.CoreSharedKeys {
		expected = expectedCoreKeysFingerprint
	}
	if b.catalogFingerprint != expected {
		b.logger.Warn("backend catalog differs from release at startup",
			"expected_fingerprint", expected,
			"current_fingerprint", b.catalogFingerprint)
	}
	info := catalog.info
	caps := &mcp.ServerCapabilities{}
	if info.Capabilities.Tools != nil {
		caps.Tools = &mcp.ToolCapabilities{}
	}
	if info.Capabilities.Prompts != nil {
		caps.Prompts = &mcp.PromptCapabilities{}
	}
	caps.Resources = &mcp.ResourceCapabilities{}
	serverInstructions := info.Instructions
	if cfg.UnifySharedToDefault {
		serverInstructions = unifiedDefaultInstructions
	}
	b.server = mcp.NewServer(&mcp.Implementation{
		Name:       cfg.ServerName,
		Title:      cfg.ServerTitle,
		WebsiteURL: cfg.ServerWebsiteURL,
		Icons:      cfg.ServerIcons,
		Version:    cfg.Version,
	}, &mcp.ServerOptions{
		Instructions: serverInstructions,
		Capabilities: caps,
		Logger:       sdkWarnLogger(cfg.Logger),
	})
	if cfg.MaintenanceLock != "" {
		b.server.AddReceivingMiddleware(maintenanceGate(cfg.MaintenanceLock, cfg.RequestTimeout, cfg.Logger))
	}
	b.registerGuideResource()
	var recallSchema json.RawMessage
	seen := map[string]bool{}
	if caps.Tools != nil {
		for _, raw := range catalog.tools {
			var tool mcp.Tool
			if err := json.Unmarshal(raw, &tool); err != nil {
				return nil, err
			}
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(raw, &fields)
			// Keep schema numbers and arbitrary nested JSON exact across the SDK boundary.
			tool.InputSchema = fields["inputSchema"]
			if schema := fields["outputSchema"]; len(schema) != 0 && string(schema) != "null" {
				tool.OutputSchema = schema
			}
			if tool.Name == "" || seen[tool.Name] {
				return nil, errors.New("backend tools have missing or duplicate names")
			}
			seen[tool.Name] = true
			if tool.Name == coreSharedGet || tool.Name == coreSharedRemember {
				// Private Core operations bypass the public tool prechecks.
				// Never register either tool on the bridge, even in legacy mode.
				continue
			}
			if tool.Name == "mnemosyne_recall" {
				recallSchema = fields["inputSchema"]
			}
			adjustToolDefinition(&tool, b.limits())
			b.server.AddTool(&tool, b.callTool)
			b.tools++
		}
		b.hasSharedStatsTool = seen["mnemosyne_shared_stats"]
		b.hasSharedForgetTool = seen["mnemosyne_shared_forget"]
		if seen["mnemosyne_recall"] && !seen["mnemosyne_recall_full"] {
			fullTool := buildRecallFullTool(recallSchema, b.limits())
			b.server.AddTool(fullTool, b.callRecallFull)
			b.tools++
		}
		if seen["mnemosyne_shared_remember"] && !seen["mnemosyne_shared_get"] {
			sharedGetTool := buildSharedGetTool(b.limits())
			b.server.AddTool(sharedGetTool, b.callSharedGet)
			b.tools++
		}
	}
	if cfg.CoreSharedKeys && (!seen[coreSharedGet] || !seen[coreSharedRemember] ||
		!seen["mnemosyne_shared_remember"] || !seen["mnemosyne_get"] || seen["mnemosyne_shared_get"]) {
		return nil, errors.New("unified shared keys require the matching Core catalog with private shared get and remember tools")
	}
	if !cfg.CoreSharedKeys {
		// A legacy bridge key DB in a migrated directory would make the
		// backup layout ambiguous. Check the catalog before creating files.
		if seen[coreSharedGet] || seen[coreSharedRemember] {
			return nil, errors.New("Core-managed shared keys require --unify-shared-to-default")
		}
		b.sharedStore, err = newSharedStore(cfg.SharedDBPath, cfg.SharedKeysDBPath)
		if err != nil {
			return nil, fmt.Errorf("initialize shared store: %w", err)
		}
		if cfg.UnifySharedToDefault {
			b.sharedStore.sharedDBPath = ""
		}
	}
	if caps.Prompts != nil {
		seen := map[string]bool{}
		for _, raw := range catalog.prompts {
			var prompt mcp.Prompt
			if err := json.Unmarshal(raw, &prompt); err != nil {
				return nil, err
			}
			if prompt.Name == "" || seen[prompt.Name] {
				return nil, errors.New("backend prompts have missing or duplicate names")
			}
			seen[prompt.Name] = true
			b.server.AddPrompt(&prompt, b.getPrompt)
			b.prompts++
		}
	}
	b.backend = newManagedBackend(session, backendOptions{
		url: cfg.BackendURL, protocol: cfg.BackendProtocol, version: cfg.Version,
		timeout: cfg.RequestTimeout, probeTimeout: cfg.ProbeTimeout, interval: cfg.KeepAliveInterval,
		http: &copyClient, logger: cfg.Logger,
		verify: func(ctx context.Context, candidate *legacyClient) error {
			current, err := readCatalog(ctx, candidate)
			if err != nil {
				return err
			}
			if current.fingerprint != catalog.fingerprint {
				b.logger.Warn("backend catalog schema drift detected",
					"expected_fingerprint", b.catalogFingerprint,
					"current_fingerprint", hex.EncodeToString(current.fingerprint[:]))
				return errCatalogChanged
			}
			return nil
		},
	})
	if !cfg.UnifySharedToDefault && b.hasSharedStatsTool && cfg.SharedDBPath == "" {
		b.ensureSharedDBDiscovered(startup)
	}
	return b, nil
}

// minLevelHandler wraps an slog.Handler to suppress noisy below-threshold SDK logs.
type minLevelHandler struct {
	min  slog.Level
	next slog.Handler
}

func (h minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= h.min && h.next.Enabled(ctx, level)
}

func (h minLevelHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < h.min {
		return nil
	}
	return h.next.Handle(ctx, r)
}

func (h minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return minLevelHandler{min: h.min, next: h.next.WithAttrs(attrs)}
}

func (h minLevelHandler) WithGroup(name string) slog.Handler {
	return minLevelHandler{min: h.min, next: h.next.WithGroup(name)}
}

func sdkWarnLogger(base *slog.Logger) *slog.Logger {
	if base == nil {
		return nil
	}
	return slog.New(minLevelHandler{min: slog.LevelWarn, next: base.Handler()})
}

// legacyMeta retains application metadata without claiming modern wire semantics.
func legacyMeta(meta mcp.Meta) mcp.Meta {
	out := mcp.Meta{}
	for key, value := range meta {
		if !strings.HasPrefix(key, "io.modelcontextprotocol/") && key != "progressToken" && key != fullGetV1MetaKey {
			out[key] = value
		}
	}
	return out
}

func clientAgentFromMeta(meta mcp.Meta, fallback string) string {
	if raw, ok := meta["io.modelcontextprotocol/clientInfo"].(map[string]any); ok {
		if name, _ := raw["name"].(string); name != "" {
			if mapped := normalizeAgentName(name); mapped != "" {
				return mapped
			}
		}
	}
	return fallback
}

func (b *Bridge) warnIfNonDefaultBank(toolName string, rawArgs json.RawMessage, callRef string) {
	if len(rawArgs) == 0 {
		return
	}
	var args map[string]any
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return
	}
	rawBank, ok := args["bank"].(string)
	if !ok {
		return
	}
	bank := strings.TrimSpace(rawBank)
	switch strings.ToLower(bank) {
	case "", "default", "surface", "shared":
		return
	}
	b.logger.Warn("non-default memory bank requested",
		"tool", toolName,
		"bank_scope", "non_default",
		"call_ref", callRef)
}

func (b *Bridge) callTool(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	tracker, ctx, finish := b.beginToolCall(ctx, req.Params.Name)
	defer finish()
	if err := rejectContinuations(req); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.executeToolCall(ctx, req, tracker)
}

func (b *Bridge) executeToolCall(ctx context.Context, req *mcp.CallToolRequest, tracker *callTracker) (*mcp.CallToolResult, error) {
	callerAgent := clientAgentFromMeta(req.Params.Meta, b.defaultAuthor)
	b.warnIfNonDefaultBank(req.Params.Name, req.Params.Arguments, tracker.callRef)
	if req.Params.Name == "mnemosyne_shared_remember" {
		res, oc, shErr := b.executeSharedRemember(ctx, req, callerAgent, &tracker.primaryBytes)
		if oc != "" {
			tracker.outcome = oc
		}
		return res, shErr
	}
	if b.unifySharedToDefault {
		switch req.Params.Name {
		case "mnemosyne_shared_recall":
			return b.callUnifiedSharedForward(ctx, req, "mnemosyne_recall", callerAgent, &tracker.outcome, &tracker.primaryBytes)
		case "mnemosyne_shared_forget":
			return b.callUnifiedSharedForget(ctx, req, callerAgent, &tracker.outcome, &tracker.primaryBytes)
		case "mnemosyne_shared_stats":
			return b.callUnifiedSharedForward(ctx, req, "mnemosyne_stats", callerAgent, &tracker.outcome, &tracker.primaryBytes)
		case "mnemosyne_forget", "mnemosyne_validate", "mnemosyne_batch":
			if handledRes, handled, hErr := b.interceptUnifiedDeleteSync(ctx, req, callerAgent, &tracker.outcome, &tracker.primaryBytes); handled {
				return handledRes, hErr
			}
		}
	}
	if req.Params.Name == "mnemosyne_get" {
		if intercepted, oc, handled, intErr := b.interceptGetIfShared(ctx, req); handled {
			switch {
			case oc != "":
				tracker.outcome = oc
			case intErr != nil:
				tracker.outcome = "rpc_error"
			case intercepted != nil && intercepted.IsError:
				tracker.outcome = "tool_error"
			default:
				tracker.outcome = "ok"
			}
			return intercepted, intErr
		}
	}

	processedArgs, preState, shortCircuitResult := preprocessToolCall(req.Params.Name, req.Params.Arguments, callerAgent, b.limits())
	if shortCircuitResult != nil {
		tracker.outcome = "rejected_precheck"
		return shortCircuitResult, nil
	}

	raw, err := b.backend.call(ctx, "tools/call", req.Params.Name, &mcp.CallToolParams{
		Name: req.Params.Name, Arguments: processedArgs, Meta: legacyMeta(req.Params.Meta),
	})
	tracker.primaryBytes = len(raw)
	if err != nil {
		return b.handleBackendCallError(ctx, err, &tracker.outcome)
	}
	result, err := b.decodeToolResult(req.Params.Name, raw)
	if err != nil {
		return nil, err
	}

	postprocessToolCall(ctx, b, req.Params.Name, processedArgs, preState, result)

	tracker.outcome = "ok"
	if result.IsError {
		tracker.outcome = "tool_error"
	}
	return result, nil
}

func (b *Bridge) handleBackendCallError(ctx context.Context, err error, outcome *string) (*mcp.CallToolResult, error) {
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		if outcome != nil {
			*outcome = "rpc_error"
		}
		return nil, rpcErr
	}
	class, _, _ := failureClass(err)
	text := "Backend request failed or timed out. Its outcome may be unknown; the proxy did not retry the call."
	switch {
	case errors.Is(err, errBackendUnavailable):
		class = "backend_unavailable"
		text = "Backend is unavailable. This tool call was not sent. Try again after recovery."
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		class = "deadline_exceeded"
	case errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled):
		class = "canceled"
	}
	if outcome != nil {
		*outcome = class
	}
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{
		Text: text,
	}}}, nil
}

func (b *Bridge) decodeToolResult(toolName string, raw json.RawMessage) (*mcp.CallToolResult, error) {
	result := new(mcp.CallToolResult)
	if err := json.Unmarshal(raw, result); err != nil {
		b.logger.Warn("invalid backend tool result", "name", toolName)
		return nil, &jsonrpc.Error{Code: -32603, Message: "invalid backend tool result"}
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if structured := fields["structuredContent"]; len(structured) != 0 {
		result.StructuredContent = structured
	}
	if err := decodeNumbers(fields["_meta"], &result.Meta); err != nil {
		return nil, err
	}
	result.Meta = legacyMeta(result.Meta)
	return result, nil
}

func (b *Bridge) getPrompt(ctx context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
	if len(req.Params.InputResponses) != 0 || req.Params.RequestState != "" {
		return nil, &jsonrpc.Error{Code: -32602, Message: "legacy backend does not support multi-round-trip continuations"}
	}
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	params := *req.Params
	params.Meta = legacyMeta(params.Meta)
	raw, err := b.backend.call(ctx, "prompts/get", req.Params.Name, &params)
	if err != nil {
		var rpcErr *jsonrpc.Error
		if errors.As(err, &rpcErr) {
			return nil, rpcErr
		}
		return nil, &jsonrpc.Error{Code: -32603, Message: "backend prompt request failed"}
	}
	result := new(mcp.GetPromptResult)
	if err := json.Unmarshal(raw, result); err != nil {
		b.logger.Warn("invalid backend prompt result", "name", req.Params.Name)
		return nil, &jsonrpc.Error{Code: -32603, Message: "invalid backend prompt result"}
	}
	result.Meta = legacyMeta(result.Meta)
	return result, nil
}

const maxBufferedJSONResponseBytes = 16 << 20

// bufferedJSONResponseWriter buffers finite application/json POST /mcp responses
// so Go's net/http emits an explicit Content-Length header instead of
// Transfer-Encoding: chunked (which can trigger IncompleteRead on some clients
// and egress proxies). Non-JSON responses (such as legacy SSE streams) and
// responses exceeding maxBufferedJSONResponseBytes pass through unbuffered.
type bufferedJSONResponseWriter struct {
	http.ResponseWriter
	buf         bytes.Buffer
	maxBytes    int
	wroteHeader bool
	passthrough bool
	statusCode  int
}

func (w *bufferedJSONResponseWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.statusCode = code
	ct := strings.ToLower(strings.TrimSpace(w.Header().Get("Content-Type")))
	mediaType := ct
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		mediaType = strings.TrimSpace(ct[:idx])
	}
	if code == http.StatusNoContent || code == http.StatusNotModified || code == http.StatusAccepted || (code >= 100 && code < 200) || mediaType != "application/json" {
		w.passthrough = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *bufferedJSONResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.passthrough {
		return w.ResponseWriter.Write(p)
	}
	if w.buf.Len()+len(p) > w.maxBytes {
		w.passthrough = true
		w.ResponseWriter.WriteHeader(w.statusCode)
		if w.buf.Len() > 0 {
			if _, err := w.ResponseWriter.Write(w.buf.Bytes()); err != nil {
				w.buf.Reset()
				return 0, err
			}
			w.buf.Reset()
		}
		return w.ResponseWriter.Write(p)
	}
	return w.buf.Write(p)
}

func (w *bufferedJSONResponseWriter) Flush() {
	if w.passthrough {
		if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

func (w *bufferedJSONResponseWriter) finish() {
	if !w.wroteHeader || w.passthrough {
		return
	}
	w.Header().Del("Transfer-Encoding")
	w.Header().Set("Content-Length", strconv.Itoa(w.buf.Len()))
	w.ResponseWriter.WriteHeader(w.statusCode)
	if w.buf.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
	}
}

// Handler serves stateless modern MCP, plus the SDK's legacy compatibility path.
func (b *Bridge) Handler() http.Handler {
	mux := http.NewServeMux()
	streamable := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return b.server }, &mcp.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: 10 << 20,
	})
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodDelete:
			// Stateless frontend sessions never expire; accept legacy DELETE cleanup gracefully.
			if strings.TrimSpace(r.Header.Get("Mcp-Session-Id")) == "" {
				http.Error(w, "Bad Request: DELETE requires an Mcp-Session-Id header", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodPost:
			bw := &bufferedJSONResponseWriter{
				ResponseWriter: w,
				maxBytes:       maxBufferedJSONResponseBytes,
			}
			defer bw.finish()
			streamable.ServeHTTP(bw, r)
			return
		}
		streamable.ServeHTTP(w, r)
	})
	mux.Handle("/mcp", mcpHandler)
	mux.Handle("/mcp/", mcpHandler)
	healthHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		status := b.backend.snapshot()
		statusStr := "ok"
		if !status.Ready {
			statusStr = "unavailable"
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":              statusStr,
			"ready":               status.Ready,
			"version":             b.version,
			"tools":               b.tools,
			"prompts":             b.prompts,
			"catalog_fingerprint": b.catalogFingerprint,
			"core_shared_keys":    b.coreSharedKeys,
			"backend":             status,
		})
	}
	mux.HandleFunc("GET /healthz", healthHandler)
	// Keep the SDK's Host protection and also enforce same-origin browser access.
	return http.NewCrossOriginProtection().Handler(mux)
}

func (b *Bridge) Close() error {
	err1 := b.backend.Close()
	var err2 error
	if b.sharedStore != nil {
		err2 = b.sharedStore.Close()
	}
	return errors.Join(err1, err2)
}
func (b *Bridge) Wait() error { <-b.backend.done; return nil }
