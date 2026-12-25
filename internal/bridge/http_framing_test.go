package bridge

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestBufferedJSONResponseWriter(t *testing.T) {
	t.Run("large json sets Content-Length and suppresses chunked", func(t *testing.T) {
		payload := strings.Repeat("桜", 30000) // ~90 KiB UTF-8
		body, _ := json.Marshal(map[string]string{"text": payload})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			bw := &bufferedJSONResponseWriter{ResponseWriter: w, maxBytes: maxBufferedJSONResponseBytes}
			defer bw.finish()
			bw.Header().Set("Content-Type", "application/json; charset=utf-8")
			bw.WriteHeader(http.StatusOK)
			_, _ = bw.Write(body[:16384])
			bw.Flush()
			_, _ = bw.Write(body[16384:])
			bw.Flush()
		}))
		defer srv.Close()

		req, _ := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader([]byte("{}")))
		req.Header.Set("Connection", "close")
		req.Close = true
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if len(resp.TransferEncoding) != 0 {
			t.Fatalf("unexpected Transfer-Encoding: %v", resp.TransferEncoding)
		}
		wantCL := strconv.Itoa(len(body))
		if gotCL := resp.Header.Get("Content-Length"); gotCL != wantCL {
			t.Fatalf("Content-Length = %q, want %q", gotCL, wantCL)
		}
		if !bytes.Equal(got, body) {
			t.Fatalf("body length = %d, want %d", len(got), len(body))
		}
	})

	t.Run("sse passes through unbuffered", func(t *testing.T) {
		rec := httptest.NewRecorder()
		bw := &bufferedJSONResponseWriter{ResponseWriter: rec, maxBytes: 1024}
		defer bw.finish()
		bw.Header().Set("Content-Type", "text/event-stream")
		bw.WriteHeader(http.StatusOK)
		_, _ = bw.Write([]byte("data: hi\n\n"))
		bw.Flush()
		if !bw.passthrough {
			t.Fatal("expected SSE response to pass through")
		}
		if rec.Header().Get("Content-Length") != "" {
			t.Fatalf("unexpected Content-Length for SSE: %q", rec.Header().Get("Content-Length"))
		}
		if !strings.Contains(rec.Body.String(), "data: hi") {
			t.Fatalf("unexpected SSE body: %q", rec.Body.String())
		}
	})

	t.Run("accepted 202 passes through", func(t *testing.T) {
		rec := httptest.NewRecorder()
		bw := &bufferedJSONResponseWriter{ResponseWriter: rec, maxBytes: 1024}
		defer bw.finish()
		bw.WriteHeader(http.StatusAccepted)
		if !bw.passthrough || rec.Code != http.StatusAccepted {
			t.Fatalf("passthrough=%v code=%d", bw.passthrough, rec.Code)
		}
	})

	t.Run("oversized json falls back to passthrough", func(t *testing.T) {
		rec := httptest.NewRecorder()
		bw := &bufferedJSONResponseWriter{ResponseWriter: rec, maxBytes: 8}
		defer bw.finish()
		bw.Header().Set("Content-Type", "application/json")
		bw.WriteHeader(http.StatusOK)
		_, _ = bw.Write([]byte(`{"hello":`))
		_, _ = bw.Write([]byte(`"world"}`))
		if !bw.passthrough {
			t.Fatal("expected oversized response to fall back to passthrough")
		}
		if got := rec.Body.String(); got != `{"hello":"world"}` {
			t.Fatalf("body = %q", got)
		}
	})
}

func TestBridgePostMCPUsesContentLength(t *testing.T) {
	fake := fixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	b, err := New(ctx, Config{
		BackendURL:     fake.server.URL,
		ServerName:     "mnemosyne",
		ServerTitle:    "Mnemosyne Memory",
		Version:        "0.0.0-test",
		RequestTimeout: 5 * time.Second,
		StartupTimeout: 5 * time.Second,
		ProbeTimeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer b.Close()

	srv := httptest.NewServer(b.Handler())
	defer srv.Close()

	reqBody := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Close = true
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp failed: %v", err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", resp.StatusCode, string(got))
	}
	if len(resp.TransferEncoding) != 0 {
		t.Fatalf("POST /mcp used Transfer-Encoding: %v", resp.TransferEncoding)
	}
	wantCL := strconv.Itoa(len(got))
	if gotCL := resp.Header.Get("Content-Length"); gotCL != wantCL {
		t.Fatalf("Content-Length = %q, want %q", gotCL, wantCL)
	}
}
