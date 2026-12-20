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

func lockFailureClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "lock_error"
	}
}

// Each tool holds one shared lock even if it works across both SQLite stores.
// The snapshot command takes an exclusive lock before acquiring SQLite locks.
func maintenanceGate(path string, timeout time.Duration, logger *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method != "tools/call" {
				return next(ctx, method, req)
			}
			ref := callReference(ctx)
			if ref == "" {
				ref = newCallRef()
				ctx = context.WithValue(ctx, callRefKey{}, ref)
			}
			lockStart := time.Now()
			wait, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			lock, err := lockForTool(wait, path)
			lockWaitMS := time.Since(lockStart).Milliseconds()
			if err != nil {
				class := lockFailureClass(err)
				logger.Error("tool maintenance lock failed",
					"call_ref", ref,
					"lock_wait_ms", lockWaitMS,
					"class", class)
				return nil, fmt.Errorf("acquire database maintenance lock: %s", class)
			}
			defer lock.Close()
			ctx = context.WithValue(ctx, lockWaitMSKey{}, lockWaitMS)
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
