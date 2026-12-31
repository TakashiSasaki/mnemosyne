package bridge

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const maxResponseBytes = 10 << 20
const callRefHeader = "X-Mcp-Call-Ref"

func backendResponseLimit(method string, params any) int {
	// A complete key history may include both the body and its prefixed
	// content, escaped again inside the MCP text result.
	if p, ok := params.(*mcp.CallToolParams); method == "tools/call" && ok && p != nil && p.Name == coreSharedGet {
		return 64 << 20
	}
	return maxResponseBytes
}

// HTTP errors are separate from broken protocol sessions. In particular, a
// rate-limited request must not tear down every caller's backend connection.
type backendHTTPError struct{ Status int }

func (e *backendHTTPError) Error() string { return fmt.Sprintf("backend HTTP status %d", e.Status) }

// This small legacy client keeps raw JSON results. Decoding arbitrary JSON into
// SDK interface{} fields would round integers larger than 2^53 before forwarding.
type legacyClient struct {
	url       string
	http      *http.Client
	protocol  string
	sessionID string
	sequence  atomic.Uint64
	info      mcp.InitializeResult
	done      chan struct{}
	closed    sync.Once
	cleanup   sync.Once
}

func connectLegacy(ctx context.Context, url, protocol, version string, client *http.Client) (*legacyClient, error) {
	c := &legacyClient{url: url, http: client, protocol: protocol, done: make(chan struct{})}
	raw, err := c.call(ctx, "initialize", map[string]any{"protocolVersion": protocol, "capabilities": map[string]any{}, "clientInfo": map[string]any{"name": "mcp-compat-proxy", "version": version}})
	if err == nil {
		err = json.Unmarshal(raw, &c.info)
	}
	if err == nil {
		switch c.info.ProtocolVersion {
		case "2025-03-26", "2025-06-18", "2025-11-25":
			c.protocol = c.info.ProtocolVersion
		default:
			err = errors.New("backend negotiated an unsupported protocol")
		}
	}
	if err == nil {
		_, err = c.send(ctx, "notifications/initialized", map[string]any{}, false)
	}
	if err != nil {
		_ = c.closeWithin(ctx)
		return nil, err
	}
	return c, nil
}

func (c *legacyClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.send(ctx, method, params, true)
}

func (c *legacyClient) send(ctx context.Context, method string, params any, isCall bool) (json.RawMessage, error) {
	select {
	case <-c.done:
		return nil, errors.New("backend session is closed")
	default:
	}
	id := c.sequence.Add(1)
	message := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if isCall {
		message["id"] = id
	}
	body, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, "POST", c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.headers(request)
	if ref := callReference(ctx); ref != "" && net.ParseIP(request.URL.Hostname()).IsLoopback() {
		request.Header.Set(callRefHeader, ref)
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if method == "initialize" && response.StatusCode == http.StatusOK {
		c.sessionID = response.Header.Get("Mcp-Session-Id")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, &backendHTTPError{Status: response.StatusCode}
	}
	if !isCall {
		if response.StatusCode != 202 && response.StatusCode != 204 {
			return nil, errors.New("invalid backend notification response")
		}
		return nil, nil
	}
	expected, _ := json.Marshal(id)
	contentType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	limit := backendResponseLimit(method, params)
	reader := io.LimitReader(response.Body, int64(limit)+1)
	if contentType == "application/json" {
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, err
		}
		if len(data) > limit {
			return nil, errors.New("backend response exceeds size limit")
		}
		result, matched, err := decodeRPCResponse(data, expected)
		if err == nil && !matched {
			err = errors.New("backend returned an unrelated response")
		}
		return result, err
	}
	if contentType != "text/event-stream" {
		return nil, errors.New("unsupported backend response content type")
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), limit)
	var data []string
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
			continue
		}
		if line != "" || len(data) == 0 {
			continue
		}
		payload := strings.Join(data, "\n")
		data = nil
		if strings.TrimSpace(payload) == "" {
			continue
		}
		result, matched, err := decodeRPCResponse([]byte(payload), expected)
		if err != nil || matched {
			return result, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("backend stream ended without a matching result")
}

func decodeRPCResponse(data, expected json.RawMessage) (json.RawMessage, bool, error) {
	var envelope struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *jsonrpc.Error  `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, false, err
	}
	if envelope.Version != "2.0" {
		return nil, false, errors.New("invalid backend JSON-RPC version")
	}
	if !bytes.Equal(bytes.TrimSpace(envelope.ID), expected) {
		return nil, false, nil
	}
	if envelope.Error != nil && envelope.Result != nil {
		return nil, true, errors.New("backend returned both error and result")
	}
	if envelope.Error != nil {
		return nil, true, envelope.Error
	}
	if len(envelope.Result) == 0 || bytes.Equal(bytes.TrimSpace(envelope.Result), []byte("null")) {
		return nil, true, errors.New("backend result is missing")
	}
	return envelope.Result, true, nil
}

func (c *legacyClient) catalog(ctx context.Context, method, field string) ([]json.RawMessage, error) {
	var all []json.RawMessage
	cursor := ""
	seen := map[string]bool{}
	for {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := c.call(ctx, method, params)
		if err != nil {
			return nil, err
		}
		var page map[string]json.RawMessage
		if err = json.Unmarshal(raw, &page); err != nil {
			return nil, err
		}
		var items []json.RawMessage
		if err = json.Unmarshal(page[field], &items); err != nil || items == nil {
			return nil, errors.New("invalid backend catalog page")
		}
		all = append(all, items...)
		if len(all) > 10000 {
			return nil, errors.New("backend catalog exceeds 10000 entries")
		}
		cursor = ""
		if next := page["nextCursor"]; len(next) != 0 {
			if err = json.Unmarshal(next, &cursor); err != nil {
				return nil, err
			}
		}
		if cursor == "" {
			return all, nil
		}
		if seen[cursor] {
			return nil, errors.New("backend catalog cursor repeated")
		}
		seen[cursor] = true
	}
}

func decodeNumbers(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	return decoder.Decode(target)
}

func (c *legacyClient) headers(r *http.Request) {
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("MCP-Protocol-Version", c.protocol)
	if c.sessionID != "" {
		r.Header.Set("Mcp-Session-Id", c.sessionID)
	}
}

func (c *legacyClient) markClosed() { c.closed.Do(func() { close(c.done) }) }
func (c *legacyClient) Wait() error { <-c.done; return nil }
func (c *legacyClient) Close() error {
	return c.closeWithin(context.Background())
}

func (c *legacyClient) closeWithin(parent context.Context) error {
	c.markClosed()
	c.cleanup.Do(func() {
		if c.sessionID == "" {
			return
		}
		ctx, cancel := context.WithTimeout(parent, 2*time.Second)
		defer cancel()
		request, _ := http.NewRequestWithContext(ctx, "DELETE", c.url, nil)
		c.headers(request)
		if response, err := c.http.Do(request); err == nil {
			_ = response.Body.Close()
		}
	})
	return nil
}
