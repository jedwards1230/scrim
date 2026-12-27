.PHONY: run build views test test-fast test-race test-stress test-e2e test-browser bench qa vet lint clean install

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS  = -X github.com/jedwards1230/scrim/internal/version.Version=$(VERSION) \
           -X github.com/jedwards1230/scrim/internal/version.Commit=$(COMMIT) \
           -X github.com/jedwards1230/scrim/internal/version.Date=$(DATE)

run:
	go run .

build:
	go build -ldflags "$(LDFLAGS)" -o scrim .

# Rebuild the MCP Apps that the binary embeds (views/README.md).
views:
	cd views && npm ci && npm run build && npm test

install:
	go install -ldflags "$(LDFLAGS)" .

test:
	go test ./... -count=1

test-fast:
	go test -short ./...

test-race:
	go test -race -count=1 ./...

test-stress:
	SCRIM_TEST_STRESS=1 go test -race -count=1 -run '^TestFrameStore' ./internal/server

test-e2e:
	./scripts/e2e.sh

test-browser:
	npm --prefix test/browser test

bench:
	go test -run '^$$' -bench '^BenchmarkFrameStore' -benchmem ./internal/server

# Build once per invocation, never pick up a stale binary in the checkout.
# Both suites keep their own data, ports and process lifetimes.
qa:
	@set -eu; bin=$$(mktemp -d); trap 'rm -rf "$$bin"' EXIT; \
	go build -o "$$bin/scrim" .; \
	go build -o "$$bin/fakeidp" ./internal/oidc/oidctest/fakeidp; \
	export SCRIM_BROWSER_BIN_DIR="$$bin" SCRIM_E2E_BIN="$$bin/scrim" SCRIM_E2E_FAKEIDP="$$bin/fakeidp"; \
	$(MAKE) -j4 vet lint test-race test-e2e test-browser

vet:
	go vet ./...

lint:
	golangci-lint run ./...

clean:
	rm -f scrim
