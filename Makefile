BINARY   := docker-dso
MODULE   := github.com/docker-secret-operator/dso
CMD      := ./cmd/dso
VERSION  := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS  := -X main.version=$(VERSION) -s -w

GOBIN   ?= $(shell go env GOPATH)/bin
PLUGIN_DIR_SYSTEM := /usr/local/lib/docker/cli-plugins
BIN_DIR_SYSTEM    := /usr/local/bin
PLUGIN_DIR_USER   := $(HOME)/.docker/cli-plugins
BIN_DIR_USER      := $(HOME)/.local/bin

.PHONY: all build test lint clean install install-user fmt vet docs webui-build test-audit-privileged

all: build

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) $(CMD)

# Regenerates internal/webui/assets/ from the Next.js source in web/. This is
# the project's single source of truth for that step -- see
# scripts/build-webui.sh for details and scripts/build-release.sh / CI
# (.github/workflows/ci.yml "webui" job), both of which call it.
webui-build:
	./scripts/build-webui.sh

test:
	go test -tags dsotest ./...
	go test -run SecretEnforced ./internal/...

# Wrong-owner audit tests change file ownership, so they need root. Without root they SKIP (reported as
# UNVERIFIED, never as passed). Run this target in a privileged CI job or on a disposable host:
#   make test-audit-privileged
# The tests use private temporary directories only and never touch /var/lib/dso.
test-audit-privileged:
	go test -c -o $(CURDIR)/audit.privileged.test ./internal/audit
	sudo $(CURDIR)/audit.privileged.test -test.run 'WrongOwner' -test.v
	rm -f $(CURDIR)/audit.privileged.test

# Mandatory synthetic security qualification (Linux, unprivileged user namespaces): release-build security
# tests and the real-agent harness in an isolated namespace. Fails if any required test does not run.
test-security-qualification:
	./scripts/qualify-security.sh

vet:
	go vet ./...

fmt:
	gofmt -l -w .

lint:
	@which golangci-lint > /dev/null 2>&1 || (echo "golangci-lint not found — install via: https://golangci-lint.run/usage/install/" && exit 1)
	golangci-lint run ./...

install: build
	@echo "Installing to system paths (requires sudo)..."
	sudo install -Dm755 $(BINARY) $(PLUGIN_DIR_SYSTEM)/$(BINARY)
	sudo install -Dm755 $(BINARY) $(BIN_DIR_SYSTEM)/$(BINARY)
	sudo ln -sf $(BIN_DIR_SYSTEM)/$(BINARY) $(BIN_DIR_SYSTEM)/dso
	@echo "Installed: docker dso (plugin) and dso (symlink)"

install-user: build
	@echo "Installing to user paths..."
	mkdir -p $(PLUGIN_DIR_USER) $(BIN_DIR_USER)
	install -Dm755 $(BINARY) $(PLUGIN_DIR_USER)/$(BINARY)
	install -Dm755 $(BINARY) $(BIN_DIR_USER)/$(BINARY)
	ln -sf $(BIN_DIR_USER)/$(BINARY) $(BIN_DIR_USER)/dso
	@echo "Installed: docker dso (plugin) and dso (symlink) — ensure $(BIN_DIR_USER) is in PATH"

docs:
	go run scripts/generate-docs.go

clean:
	rm -f $(BINARY)
	rm -f docker-compose-dso-*.yaml

