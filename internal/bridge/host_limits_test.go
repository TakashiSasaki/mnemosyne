package bridge

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestHostUnitAcceptsLongUnicodeBodiesForEverySharedKind(t *testing.T) {
	unit, err := os.ReadFile("../../deploy/mnemosyne-mcp-bridge.service")
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(unit))
	limit := func(flag string) int {
		t.Helper()
		for i, field := range fields {
			if field == flag && i+1 < len(fields) {
				n, err := strconv.Atoi(fields[i+1])
				if err != nil {
					t.Fatal(err)
				}
				return n
			}
		}
		t.Fatalf("missing %s in host unit", flag)
		return 0
	}
	mf := newMnemosyneFixture(t)
	cfg := Config{
		RequestTimeout:       10 * time.Second,
		BackendURL:           mf.server.URL + "/mcp",
		Version:              "0.1.0+test",
		MaxWriteChars:        limit("--max-write-chars"),
		MaxSharedWriteChars:  limit("--max-shared-write-chars"),
		SharedDBPath:         t.TempDir() + "/shared.db",
		UnifySharedToDefault: true,
		Logger:               slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	b, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	server := httptest.NewServer(b.Handler())
	defer server.Close()
	body := strings.Repeat("長文📘東", 16250)
	if cfg.MaxWriteChars != utf8.RuneCountInString(body) {
		t.Fatalf("unexpected host write limit %d", cfg.MaxWriteChars)
	}
	out := callToolJSON(t, server.URL, "mnemosyne_remember", map[string]any{"content": body})
	if out["truncated"] != false || out["stored_length"] != float64(cfg.MaxWriteChars) {
		t.Fatalf("regular long write failed with status %v", out["status"])
	}
	for _, kind := range AllowedSharedKinds {
		t.Run(kind, func(t *testing.T) {
			write := func(text string) map[string]any {
				return callToolJSON(t, server.URL, "mnemosyne_shared_remember", map[string]any{"kind": kind, "content": text})
			}
			prefix := "Surface " + kind + ": "
			stored := write(body)
			if stored["status"] != "stored_shared" || stored["truncated"] != false || stored["stored_content"] != prefix+body {
				t.Fatalf("long write failed with status %v and error %v", stored["status"], stored["error_code"])
			}
			maxBody := cfg.MaxSharedWriteChars - utf8.RuneCountInString(prefix)
			rejected := write(strings.Repeat("界", maxBody+1))
			if rejected["error_code"] != "CONTENT_TOO_LONG" || rejected["max_body_length"] != float64(maxBody) {
				t.Fatalf("expected rejection above %d body characters", maxBody)
			}
		})
	}
}
