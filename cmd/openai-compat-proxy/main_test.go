package main

import (
	"context"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRunValidation(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "version flag",
			args:    []string{"openai-compat-proxy", "-version"},
			wantErr: "",
		},
		{
			name:    "non-loopback listen rejected",
			args:    []string{"openai-compat-proxy", "-listen=0.0.0.0:8798"},
			wantErr: "listen address must use a literal loopback IP and port",
		},
		{
			name:    "hostname listen rejected",
			args:    []string{"openai-compat-proxy", "-listen=localhost:8798"},
			wantErr: "listen address must use a literal loopback IP and port",
		},
		{
			name:    "missing port rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1"},
			wantErr: "listen address must use a literal loopback IP and port",
		},
		{
			name:    "empty port rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1:"},
			wantErr: "listen address must specify an explicit non-zero port",
		},
		{
			name:    "zero port rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1:0"},
			wantErr: "listen address must specify an explicit non-zero port",
		},
		{
			name:    "ipv6 empty port rejected",
			args:    []string{"openai-compat-proxy", "-listen=[::1]:"},
			wantErr: "listen address must specify an explicit non-zero port",
		},
		{
			name:    "ipv6 zero port rejected",
			args:    []string{"openai-compat-proxy", "-listen=[::1]:0"},
			wantErr: "listen address must specify an explicit non-zero port",
		},
		{
			name:    "out of range port rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1:65536"},
			wantErr: "listen address must specify an explicit non-zero port",
		},
		{
			name:    "non-numeric port rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1:abc"},
			wantErr: "listen address must specify an explicit non-zero port",
		},
		{
			name:    "non-positive request timeout rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1:8798", "-request-timeout=0s"},
			wantErr: "request-timeout must be positive",
		},
		{
			name:    "non-positive max concurrency rejected",
			args:    []string{"openai-compat-proxy", "-listen=127.0.0.1:8798", "-max-concurrency=0"},
			wantErr: "max-concurrency must be positive",
		},
	}

	origArgs := os.Args
	origCommandLine := flag.CommandLine
	t.Cleanup(func() {
		os.Args = origArgs
		flag.CommandLine = origCommandLine
	})

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			os.Args = tc.args
			flag.CommandLine = flag.NewFlagSet(tc.args[0], flag.ContinueOnError)

			err := run()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("run() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("run() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("run() error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestValidateListenAddr(t *testing.T) {
	valid := []string{
		"127.0.0.1:8798",
		"[::1]:8798",
		"127.0.0.2:1",
		"127.0.0.1:65535",
	}
	for _, addr := range valid {
		if err := validateListenAddr(addr); err != nil {
			t.Fatalf("validateListenAddr(%q) unexpected error: %v", addr, err)
		}
	}

	invalid := []string{
		"",
		"127.0.0.1",
		"127.0.0.1:",
		"127.0.0.1:0",
		"[::1]:",
		"[::1]:0",
		"127.0.0.1:65536",
		"127.0.0.1:-1",
		"127.0.0.1:http",
		"0.0.0.0:8798",
		"localhost:8798",
	}
	for _, addr := range invalid {
		if err := validateListenAddr(addr); err == nil {
			t.Fatalf("validateListenAddr(%q) = nil, want error", addr)
		}
	}
}

func TestShutdownDeadlineAndWaitDrain(t *testing.T) {
	const reqTimeout = 60 * time.Second
	wantDeadline := 80 * time.Second
	if got := shutdownDeadline(reqTimeout); got != wantDeadline {
		t.Fatalf("shutdownDeadline(%v) = %v, want %v", reqTimeout, got, wantDeadline)
	}
	srv := newHTTPServer(http.NewServeMux(), reqTimeout)
	if srv.WriteTimeout != wantDeadline {
		t.Fatalf("WriteTimeout = %v, want %v", srv.WriteTimeout, wantDeadline)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := listener.Addr().String()

	inFlightStarted := make(chan struct{})
	releaseHandler := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(inFlightStarted)
		<-releaseHandler
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"drained"}`))
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- serveAndShutdown(ctx, listener, handler, 200*time.Millisecond)
	}()

	type respResult struct {
		status int
		body   string
		err    error
	}
	clientDone := make(chan respResult, 1)
	go func() {
		resp, err := http.Post("http://"+addr+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
		if err != nil {
			clientDone <- respResult{err: err}
			return
		}
		defer resp.Body.Close()
		b, readErr := io.ReadAll(resp.Body)
		clientDone <- respResult{status: resp.StatusCode, body: string(b), err: readErr}
	}()

	select {
	case <-inFlightStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for in-flight request to reach handler")
	}

	// Trigger graceful shutdown while the in-flight POST is still blocked.
	cancel()

	// Shutdown must wait for the in-flight handler instead of returning immediately.
	select {
	case err := <-serveDone:
		t.Fatalf("serveAndShutdown returned early during in-flight request: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	// New connections after shutdown begins must be rejected.
	postShutdownClient := &http.Client{Timeout: 500 * time.Millisecond}
	if resp, err := postShutdownClient.Get("http://" + addr + "/healthz"); err == nil {
		resp.Body.Close()
		t.Fatal("expected new connection after shutdown start to fail")
	}

	// Release the in-flight handler and verify clean drain and response delivery.
	close(releaseHandler)

	select {
	case res := <-clientDone:
		if res.err != nil {
			t.Fatalf("in-flight client request failed during shutdown drain: %v", res.err)
		}
		if res.status != http.StatusOK || res.body != `{"status":"drained"}` {
			t.Fatalf("in-flight response = (%d, %q), want (200, %q)", res.status, res.body, `{"status":"drained"}`)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for drained client response")
	}

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("serveAndShutdown returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serveAndShutdown to exit after drain")
	}
}
