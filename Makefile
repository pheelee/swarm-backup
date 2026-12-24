GO ?= go
GOLANGCI_LINT ?= golangci-lint
BUILD_DIR ?= build

.PHONY: test lint build integration clean

test:
	$(GO) test ./...

lint:
	$(GOLANGCI_LINT) run ./...

build:
	mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BUILD_DIR)/sb ./cmd/sb
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BUILD_DIR)/sb-manager ./cmd/sb-manager
	CGO_ENABLED=0 $(GO) build -trimpath -o $(BUILD_DIR)/sb-ui ./cmd/sb-ui

integration:
	$(GO) test -count=1 -timeout=60m -tags=integration ./...

clean:
	rm -rf $(BUILD_DIR)

ui-stack-check:
	go run ./internal/ui/stackcheck
