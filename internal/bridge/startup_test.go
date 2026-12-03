package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestStartupWaitsForBackendCatalog(t *testing.T) {
	f := fixture(t)
	var attempts atomic.Int32
	delayed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		f.serve(w, r)
	}))
	defer delayed.Close()
	b, err := New(context.Background(), Config{
		BackendURL: delayed.URL, RequestTimeout: time.Second, StartupTimeout: 2 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	front := httptest.NewServer(b.Handler())
	defer front.Close()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	req, err := http.NewRequest(http.MethodPost, front.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	reply, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer reply.Body.Close()
	var response map[string]any
	if err := json.NewDecoder(reply.Body).Decode(&response); err != nil {
		t.Fatal(err)
	}
	if rpcResult(t, response)["protocolVersion"] == nil {
		t.Fatal(response)
	}
	_, response, _ = rpc(t, front.URL, "tools/list", nil)
	if len(rpcResult(t, response)["tools"].([]any)) != 5 {
		t.Fatal(response)
	}
}

func TestStartupDeadlineAndPermanentError(t *testing.T) {
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var attempts atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(status)
			}))
			defer backend.Close()
			b, err := New(context.Background(), Config{
				BackendURL: backend.URL, RequestTimeout: time.Second, StartupTimeout: 500 * time.Millisecond,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			if b != nil {
				b.Close()
				t.Fatal("bridge started with an unavailable backend")
			}
			if status == http.StatusServiceUnavailable {
				if !errors.Is(err, context.DeadlineExceeded) || attempts.Load() < 2 {
					t.Fatal(err, attempts.Load())
				}
			} else if errors.Is(err, context.DeadlineExceeded) || err == nil || attempts.Load() != 1 {
				t.Fatal(err, attempts.Load())
			}
		})
	}
}
