package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Each tool holds one shared lock even if it works across both SQLite stores.
// The snapshot command takes an exclusive lock before acquiring SQLite locks.
func maintenanceGate(path string, timeout time.Duration, logger *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, req)
			}
			wait, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			lock, err := lockForTool(wait, path)
			if err != nil {
				logger.Error("tool maintenance lock failed", "error", err)
				return nil, fmt.Errorf("acquire database maintenance lock: %w", err)
			}
			defer lock.Close()
			return next(ctx, method, req)
		}
	}
}

func lockForTool(ctx context.Context, path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	file.Close()
	return nil, ctx.Err()
}
