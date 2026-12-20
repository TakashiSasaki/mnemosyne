package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

var errBackendUnavailable = errors.New("backend unavailable; request was not sent")
var errCatalogChanged = errors.New("backend catalog changed; restart required")

type backendOptions struct {
	url, protocol, version          string
	timeout, probeTimeout, interval time.Duration
	http                            *http.Client
	logger                          *slog.Logger
	verify                          func(context.Context, *legacyClient) error
}

type backendLease struct {
	client  *legacyClient
	users   int
	retired bool
}

type backendStatus struct {
	Ready        bool      `json:"ready"`
	Generation   uint64    `json:"generation"`
	LastSuccess  time.Time `json:"last_success"`
	FailureClass string    `json:"failure_class,omitempty"`
}

// managedBackend replaces failed sessions for FUTURE operations. A lease keeps
// an old session alive until all its in-flight calls finish; no tool/prompt call
// is replayed, even if the backend returns a definitive session-expired status.
type managedBackend struct {
	mu      sync.Mutex
	current *backendLease
	status  backendStatus
	closed  bool
	changed chan struct{}
	wake    chan struct{}
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	options backendOptions
}

func newManagedBackend(initial *legacyClient, options backendOptions) *managedBackend {
	ctx, cancel := context.WithCancel(context.Background())
	b := &managedBackend{
		current: &backendLease{client: initial},
		status:  backendStatus{Ready: true, Generation: 1, LastSuccess: time.Now().UTC()},
		changed: make(chan struct{}), wake: make(chan struct{}, 1), done: make(chan struct{}),
		ctx: ctx, cancel: cancel, options: options,
	}
	go b.maintain()
	return b
}

func (b *managedBackend) signalLocked() {
	close(b.changed)
	b.changed = make(chan struct{})
}

func (b *managedBackend) snapshot() backendStatus {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.status
}

func (b *managedBackend) acquire(ctx context.Context) (*backendLease, error) {
	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return nil, errBackendUnavailable
		}
		if b.current != nil {
			lease := b.current
			lease.users++
			b.mu.Unlock()
			return lease, nil
		}
		changed := b.changed
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %v", errBackendUnavailable, ctx.Err())
		case <-changed:
		}
	}
}

func (b *managedBackend) release(lease *backendLease) {
	b.mu.Lock()
	lease.users--
	closeNow := lease.retired && lease.users == 0
	b.mu.Unlock()
	if closeNow {
		_ = lease.client.Close()
	}
}

func (b *managedBackend) invalidate(lease *backendLease, class string) {
	b.mu.Lock()
	if b.current != lease {
		b.mu.Unlock()
		return
	}
	lease.retired = true
	b.current = nil
	b.status.Ready = false
	b.status.FailureClass = class
	b.signalLocked()
	b.mu.Unlock()
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *managedBackend) success(lease *backendLease) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current == lease {
		b.status.Ready = true
		b.status.LastSuccess = time.Now().UTC()
		b.status.FailureClass = ""
	}
}

// Only safe, bounded diagnostics are logged: never URLs, arguments, response
// bodies, credentials, or the raw error (which can contain any of those).
func failureClass(err error) (class string, fatal bool, status int) {
	var httpErr *backendHTTPError
	var rpcErr *jsonrpc.Error
	switch {
	case errors.Is(err, errCatalogChanged):
		return "catalog_changed", false, 0
	case errors.As(err, &httpErr):
		return "http", httpErr.Status == 404 || httpErr.Status == 410, httpErr.Status
	case errors.As(err, &rpcErr):
		return "rpc", false, 0
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled_or_timeout", false, 0
	default:
		return "transport_or_protocol", true, 0
	}
}

func (b *managedBackend) call(ctx context.Context, method, name string, params any) (json.RawMessage, error) {
	lease, err := b.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer b.release(lease)
	start := time.Now()
	raw, err := lease.client.call(ctx, method, params)
	if tracker := callTrackerFromContext(ctx); tracker != nil {
		tracker.recordBackendCall(len(raw), err)
	}
	if err == nil {
		b.success(lease)
		return raw, nil
	}
	class, fatal, status := failureClass(err)
	// A caller's cancellation or deadline must not invalidate other callers.
	if ctx.Err() != nil {
		class, fatal = "canceled_or_timeout", false
	}
	b.options.logger.Warn("backend request failed", "method", method, "name", name, "call_ref", callReference(ctx),
		"class", class, "http_status", status, "duration", time.Since(start), "invalidate", fatal)
	if fatal {
		b.invalidate(lease, class)
	}
	return nil, err
}

func (b *managedBackend) probe() bool {
	ctx, cancel := context.WithTimeout(b.ctx, b.options.probeTimeout)
	defer cancel()
	b.mu.Lock()
	lease := b.current
	if lease == nil || b.closed {
		b.mu.Unlock()
		return false
	}
	lease.users++
	b.mu.Unlock()
	defer b.release(lease)
	_, err := lease.client.call(ctx, "ping", map[string]any{})
	if err == nil {
		b.success(lease)
		return true
	}
	class, fatal, status := failureClass(err)
	// A probe timeout, unlike a tool timeout, may retire an unhealthy session.
	if class == "canceled_or_timeout" && b.ctx.Err() == nil {
		fatal = true
	}
	b.options.logger.Warn("backend probe failed", "class", class, "http_status", status, "invalidate", fatal)
	if fatal {
		b.invalidate(lease, class)
	} else {
		b.mu.Lock()
		if b.current == lease {
			b.status.Ready = false
			b.status.FailureClass = class
		}
		b.mu.Unlock()
	}
	return false
}

func (b *managedBackend) reconnect() bool {
	ctx, cancel := context.WithTimeout(b.ctx, b.options.timeout)
	defer cancel()
	session, err := connectLegacy(ctx, b.options.url, b.options.protocol, b.options.version, b.options.http)
	if err == nil {
		err = b.options.verify(ctx, session)
		if err != nil {
			_ = session.Close()
		}
	}
	if err != nil {
		class, _, status := failureClass(err)
		b.mu.Lock()
		b.status.FailureClass = class
		b.mu.Unlock()
		b.options.logger.Warn("backend reconnect failed", "class", class, "http_status", status)
		return false
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		_ = session.Close()
		return false
	}
	b.current = &backendLease{client: session}
	b.status = backendStatus{Ready: true, Generation: b.status.Generation + 1, LastSuccess: time.Now().UTC()}
	b.signalLocked()
	generation := b.status.Generation
	b.mu.Unlock()
	b.options.logger.Info("backend reconnected", "generation", generation)
	return true
}

func (b *managedBackend) maintain() {
	defer close(b.done)
	delay, retry := b.options.interval, time.Second
	for {
		timer := time.NewTimer(delay)
		select {
		case <-b.ctx.Done():
			timer.Stop()
			return
		case <-b.wake:
			timer.Stop()
		case <-timer.C:
		}
		b.mu.Lock()
		recovering := b.current == nil
		b.mu.Unlock()
		ok := false
		if recovering {
			ok = b.reconnect()
		} else {
			ok = b.probe()
		}
		if ok {
			delay, retry = b.options.interval, time.Second
		} else {
			delay = retry
			retry = min(retry*2, 30*time.Second)
		}
	}
}

func (b *managedBackend) Close() error {
	b.cancel()
	b.mu.Lock()
	b.closed = true
	b.status.Ready = false
	lease := b.current
	b.current = nil
	if lease != nil {
		lease.retired = true
	}
	closeNow := lease != nil && lease.users == 0
	b.signalLocked()
	b.mu.Unlock()
	if closeNow {
		_ = lease.client.Close()
	}
	<-b.done
	return nil
}
