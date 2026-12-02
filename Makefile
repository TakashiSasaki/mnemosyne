.PHONY: build build-openai-compat-proxy check

REVISION := $(shell git rev-parse HEAD)
MODIFIED := $(if $(shell git status --porcelain),true,false)

build:
	CGO_ENABLED=0 go build -trimpath -buildvcs=true -ldflags '-X main.sourceRevision=$(REVISION) -X main.sourceModified=$(MODIFIED)' -o bin/mnemosyne-mcp-bridge ./cmd/mnemosyne-mcp-bridge

build-openai-compat-proxy:
	CGO_ENABLED=0 go build -trimpath -buildvcs=true -ldflags '-X main.sourceRevision=$(REVISION) -X main.sourceModified=$(MODIFIED)' -o bin/openai-compat-proxy ./cmd/openai-compat-proxy

check:
	test -z "$$(gofmt -l cmd internal)"
	go test -race ./...
	go vet ./...
