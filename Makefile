export PATH := /usr/local/go/bin:$(PATH)
GO ?= $(shell PATH="/usr/local/go/bin:$$PATH" command -v go 2>/dev/null || echo /usr/local/go/bin/go)

.PHONY: build-web build-go build test test-unit test-integration dev vet clean

build-web:
	cd web && (test -d node_modules || npm ci || npm install) && npm run build

build-go:
	$(GO) build -trimpath -ldflags="-s -w" -o relay ./cmd/relay

build: build-web build-go

test:
	$(GO) test -race -count=1 ./...

test-unit:
	$(GO) test -race -count=1 ./internal/...

test-integration:
	$(GO) test -race -v -count=1 ./tests/...

dev:
	@if [ ! -f web/build/index.html ]; then $(MAKE) build-web; fi
	$(GO) run ./cmd/relay -config configs/relay.example.yaml

vet:
	$(GO) vet ./...

clean:
	rm -f relay
