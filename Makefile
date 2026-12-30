GO ?= go
GOLANGCI_LINT ?= golangci-lint
BUF ?= buf
BUILD_DIR ?= build

.PHONY: test lint build proto proto-check integration clean

test:
	$(GO) test ./...

lint:
	$(GOLANGCI_LINT) run ./...

build:
	mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BUILD_DIR)/swarm-backup ./cmd/swarm-backup

proto:
	$(BUF) lint
	$(BUF) generate

proto-check: proto
	git diff --exit-code -- internal/gen

integration:
	$(GO) test -count=1 -timeout=60m -tags=integration ./...

clean:
	rm -rf $(BUILD_DIR)
