GO ?= go
BIN := bin/mcr
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test test-root lint smoke

build:
	CGO_ENABLED=0 $(GO) build -ldflags "-s -w -X github.com/mananbatraa/mini-container-runtime/internal/cli.Version=$(VERSION)" -o $(BIN) ./cmd/mcr

# Unit tests; privileged cases skip when not root.
test:
	$(GO) test -race ./internal/...

# Everything, including the integration suite (needs root and cgroup v2).
test-root:
	sudo env "PATH=$$PATH" "HOME=$$HOME" "GOCACHE=$$($(GO) env GOCACHE)" "GOMODCACHE=$$($(GO) env GOMODCACHE)" \
		$(GO) test -race -count=1 ./...

lint:
	golangci-lint run ./...

smoke: build
	sudo scripts/smoke.sh ./$(BIN)
