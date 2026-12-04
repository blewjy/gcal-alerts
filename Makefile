SHELL := /bin/bash

BINARY      := gcal-alerts
BIN_DIR     := bin
BIN         := $(BIN_DIR)/$(BINARY)
MODULE      := github.com/blewjy/gcal-alerts
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0)
LDFLAGS     := -s -w -X main.version=$(VERSION)
GOFLAGS     ?=
PREFIX      ?= $(HOME)/.local

.PHONY: all build install uninstall test test-verbose lint fmt vet sh-check clean tidy notice run help

all: build

## build: compile the binary into ./bin
build:
	@mkdir -p $(BIN_DIR)
	go build $(GOFLAGS) -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/gcal-alerts
	@echo "built $(BIN) ($(VERSION))"

## install: install the binary to $(PREFIX)/bin
install: build
	@mkdir -p $(PREFIX)/bin
	install -m 0755 $(BIN) $(PREFIX)/bin/$(BINARY)
	@echo "installed $(PREFIX)/bin/$(BINARY)"
	@echo "next: $(BINARY) auth login --credentials /path/to/credentials.json"

## uninstall: remove the installed binary
uninstall:
	rm -f $(PREFIX)/bin/$(BINARY)

## test: run the unit tests with the race detector
test:
	go test -race ./...

## test-verbose: run the unit tests verbosely with the race detector
test-verbose:
	go test -v -race ./...

## lint: vet + gofmt + shell syntax check (and golangci-lint when installed)
lint: vet sh-check
	@files="$$(gofmt -l . | grep -v '^vendor/' || true)"; \
	if [ -n "$$files" ]; then \
		echo "gofmt needs to run on:"; echo "$$files"; exit 1; \
	fi; \
	echo "gofmt: clean"
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./...; \
	else \
		echo "golangci-lint not installed; skipping (go vet passed)"; \
	fi

## vet: run go vet
vet:
	go vet ./...

## sh-check: syntax-check install.sh
sh-check:
	@bash -n install.sh && echo "install.sh: syntax ok"

## fmt: format the tree
fmt:
	gofmt -w $$(find . -name '*.go' -not -path './vendor/*')

## tidy: sync go.mod/go.sum
tidy:
	go mod tidy

## run: run the scheduler in the foreground
run: build
	./$(BIN) run

## clean: remove build artifacts
clean:
	rm -rf $(BIN_DIR)
	go clean -testcache

## notice: check that terminal-notifier is installed
notice:
	@if command -v terminal-notifier >/dev/null 2>&1; then \
		echo "terminal-notifier: $$(command -v terminal-notifier)"; \
	else \
		echo "terminal-notifier NOT found. Install it with: brew install terminal-notifier"; \
	fi

## help: list the available targets
help:
	@echo "gcal-alerts make targets:"
	@grep -E '^## ' $(MAKEFILE_LIST) | sed 's/^## /  /'
