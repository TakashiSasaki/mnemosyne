// Command mnemosyne-mcp-bridge is a Go MCP bridge in front of an unmodified Mnemosyne MCP server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/TakashiSasaki/mnemosyne-mcp-bridge/internal/bridge"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The Makefile supplies these when Go's automatic VCS stamping is unavailable
// (for example in some shared-bare worktree layouts).
var sourceRevision, sourceModified string

func buildVersion() string {
	version := "0.2.0"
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
		slog.Error("mnemosyne-mcp-bridge stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:8787", "loopback HTTP listen address")
	backend := flag.String("backend-url", "http://127.0.0.1:8797/mcp", "upstream Streamable HTTP Mnemosyne MCP endpoint")
	protocol := flag.String("backend-protocol", "2025-06-18", "initialization-based backend protocol revision")
	timeout := flag.Duration("request-timeout", 90*time.Second, "maximum backend request duration")
	startupTimeout := flag.Duration("backend-startup-timeout", 20*time.Second, "deadline for backend initialization and catalog discovery (0 disables retries)")
	maintenanceLock := flag.String("maintenance-lock", "", "optional flock path shared with the database snapshot command")
	keepalive := flag.Duration("keepalive-interval", 30*time.Second, "interval between backend pings")
	probeTimeout := flag.Duration("backend-probe-timeout", 5*time.Second, "deadline for a backend ping")
	serverName := flag.String("server-name", "mnemosyne-mcp-bridge", "MCP server identity advertised to clients")
	serverTitle := flag.String("server-title", "Mnemosyne Memory Bridge", "human-readable MCP server display title")
	serverIconsFile := flag.String("server-icons-file", "", "JSON array of public MCP server icons")
	serverWebsite := flag.String("server-website-url", "", "public website advertised in MCP server metadata")
	defaultAuthor := flag.String("default-author", "", "optional fallback author attribution for memory writes")
	recallCap := flag.Int("recall-cap", bridge.DefaultRecallCap, "upstream recall content cap in characters (should match MNEMOSYNE_RECALL_CONTENT_CAP)")
	maxWriteChars := flag.Int("max-write-chars", bridge.DefaultMaxWriteChars, "maximum characters accepted for new/updated memories (<0 disables)")
	maxSharedWriteChars := flag.Int("max-shared-write-chars", bridge.DefaultMaxSharedWriteChars, "maximum effective characters accepted for shared surface memories (<0 disables)")
	sharedDBPath := flag.String("shared-db-path", os.Getenv("MNEMOSYNE_SHARED_DB_PATH"), "separate shared surface SQLite DB (auto-discovered when empty, ignored in unified mode)")
	sharedKeysDBPath := flag.String("shared-keys-db-path", "", "separate shared key SQLite DB (defaults beside shared-db-path, ignored in unified mode)")
	exportDir := flag.String("export-dir", "", "optional directory to confine mnemosyne_export/mnemosyne_import file paths")
	unifySharedToDefault := flag.Bool("unify-shared-to-default", false, "use the default bank for shared tools and aliases, including Core-managed keys (requires the matching Core fork)")
	showVersion := flag.Bool("version", false, "print version and Git build identity")
	flag.Parse()
	if *showVersion {
		fmt.Println("mnemosyne-mcp-bridge " + buildVersion())
		return nil
	}
	if *keepalive <= 0 || *probeTimeout <= 0 {
		return errors.New("keepalive interval and probe timeout must be positive")
	}
	host, _, err := net.SplitHostPort(*listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("listen address must use a loopback IP and port")
	}
	var serverIcons []mcp.Icon
	if *serverIconsFile != "" {
		data, err := os.ReadFile(*serverIconsFile)
		if err != nil {
			return fmt.Errorf("read server icons: %w", err)
		}
		if err := json.Unmarshal(data, &serverIcons); err != nil {
			return fmt.Errorf("parse server icons: %w", err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	b, err := bridge.New(ctx, bridge.Config{
		BackendURL:           *backend,
		BackendProtocol:      *protocol,
		Version:              buildVersion(),
		RequestTimeout:       *timeout,
		StartupTimeout:       *startupTimeout,
		MaintenanceLock:      *maintenanceLock,
		KeepAliveInterval:    *keepalive,
		ProbeTimeout:         *probeTimeout,
		ServerName:           *serverName,
		ServerTitle:          *serverTitle,
		ServerIcons:          serverIcons,
		ServerWebsiteURL:     *serverWebsite,
		DefaultAuthor:        *defaultAuthor,
		RecallCap:            *recallCap,
		MaxWriteChars:        *maxWriteChars,
		MaxSharedWriteChars:  *maxSharedWriteChars,
		SharedDBPath:         *sharedDBPath,
		SharedKeysDBPath:     *sharedKeysDBPath,
		ExportDir:            *exportDir,
		UnifySharedToDefault: *unifySharedToDefault,
		CoreSharedKeys:       *unifySharedToDefault,
	})
	if err != nil {
		return err
	}
	defer b.Close()
	listener, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	server := &http.Server{Handler: b.Handler(), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.Serve(listener) }()
	slog.Info("mnemosyne-mcp-bridge ready", "version", buildVersion(), "listen", listener.Addr().String(), "backend_url", *backend)
	var result error
	select {
	case <-ctx.Done():
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			result = err
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		_ = server.Close()
	}
	return result
}
