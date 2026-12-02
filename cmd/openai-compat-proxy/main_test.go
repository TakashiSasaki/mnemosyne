package main

import (
	"flag"
	"os"
	"strings"
	"testing"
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
