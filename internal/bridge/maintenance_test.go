package bridge

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestMaintenanceLockBlocksToolCallsButNotCatalog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	f := fixture(t)
	_, front := configuredProxy(t, f, func(cfg *Config) {
		cfg.MaintenanceLock = path
		cfg.RequestTimeout = 200 * time.Millisecond
	})
	_, response, _ := rpc(t, front.URL, "tools/list", nil)
	rpcResult(t, response)
	params := map[string]any{"name": "echo", "arguments": map[string]any{"value": "fixture"}}
	_, response, _ = rpc(t, front.URL, "tools/call", params)
	if response["error"] == nil {
		t.Fatal(response)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	_, response, _ = rpc(t, front.URL, "tools/call", params)
	rpcResult(t, response)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls["echo"] != 1 {
		t.Fatal("backend should receive exactly one call", f.calls)
	}
}
