// Command openai-compat-proxy is a bounded, loopback-only OpenAI Chat Completions
// compatibility proxy for legacy clients such as Mnemosyne 4.0.0.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"syscall"
	"time"

	"github.com/TakashiSasaki/mnemosyne-mcp-bridge/internal/compatproxy"
)

// The Makefile supplies these when Go's automatic VCS stamping is unavailable
// (for example in some shared-bare worktree layouts).
var sourceRevision, sourceModified string

func buildVersion() string {
	version := "0.1.0"
	revision, dirty := sourceRevision, sourceModified == "true"
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			switch setting.Key {
			case "vcs.revision":
				revision = setting.Value
			case "vcs.modified":
				dirty = setting.Value == "true"
			}
		}
	}
	if revision != "" {
		version += "+local." + revision[:min(12, len(revision))]
		if dirty {
			version += ".dirty"
		}
	}
	return version
}

func main() {
	if err := run(); err != nil {
		slog.Error("openai-compat-proxy stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", compatproxy.DefaultListenAddr, "literal loopback IP:port listen address")
	timeout := flag.Duration("request-timeout", compatproxy.DefaultRequestTimeout, "maximum upstream request duration")
	maxConc := flag.Int("max-concurrency", compatproxy.DefaultMaxConcurrency, "maximum concurrent upstream requests")
	showVersion := flag.Bool("version", false, "print version and Git build identity")
	flag.Parse()

	if *showVersion {
		fmt.Println("openai-compat-proxy " + buildVersion())
		return nil
	}

	if err := validateListenAddr(*listen); err != nil {
		return err
	}
	if *timeout <= 0 {
		return errors.New("request-timeout must be positive")
	}
	if *maxConc <= 0 {
		return errors.New("max-concurrency must be positive")
	}

	p, err := compatproxy.New(compatproxy.Config{
		Version:          buildVersion(),
		UpstreamURL:      compatproxy.DefaultUpstreamURL,
		MaxRequestBytes:  compatproxy.DefaultMaxRequestBytes,
		MaxResponseBytes: compatproxy.DefaultMaxResponseBytes,
		MaxConcurrency:   *maxConc,
		RequestTimeout:   *timeout,
		Logger:           slog.Default(),
	})
	if err != nil {
		return err
	}

	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	slog.Info("openai-compat-proxy ready",
		"version", buildVersion(),
		"listen", listener.Addr().String(),
		"upstream_url", compatproxy.DefaultUpstreamURL,
	)

	return serveAndShutdown(ctx, listener, p.Handler(), *timeout)
}

const shutdownGraceMargin = 20 * time.Second

func validateListenAddr(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || !ip.IsLoopback() {
		return errors.New("listen address must use a literal loopback IP and port")
	}
	portNum, err := strconv.ParseUint(port, 10, 16)
	if err != nil || portNum == 0 {
		return errors.New("listen address must specify an explicit non-zero port (1-65535)")
	}
	return nil
}

func shutdownDeadline(requestTimeout time.Duration) time.Duration {
	return requestTimeout + shutdownGraceMargin
}

func newHTTPServer(handler http.Handler, requestTimeout time.Duration) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		// WriteTimeout covers ReadTimeout (15s) + RequestTimeout + response write margin
		// so the server never drops a paid upstream response before it is flushed.
		WriteTimeout: shutdownDeadline(requestTimeout),
		IdleTimeout:  60 * time.Second,
	}
}

func serveAndShutdown(ctx context.Context, listener net.Listener, handler http.Handler, requestTimeout time.Duration) error {
	server := newHTTPServer(handler, requestTimeout)
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()

	var result error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}

	// Align graceful shutdown deadline with requestTimeout + grace margin so in-flight
	// paid upstream POSTs are drained instead of killed prematurely.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownDeadline(requestTimeout))
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && result == nil {
		result = err
	}
	return result
}
