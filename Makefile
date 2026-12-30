VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
LDFLAGS  = -ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT)"

BIN_DIR ?= $(CURDIR)/bin

# renovate: datasource=github-releases depName=golangci/golangci-lint
GOLANGCI_LINT_VERSION := v2.16.0
GOLANGCI_LINT         ?= $(BIN_DIR)/golangci-lint

# renovate: datasource=github-releases depName=go-gremlins/gremlins
GREMLINS_VERSION := v0.10.2
GREMLINS         ?= $(BIN_DIR)/gremlins

MUTATION_TARGETS ?= ./internal/gate ./internal/server ./internal/crypto ./internal/config ./internal/keymanager
MUTATION_DIFF    ?= origin/main
MUTATION_PKG     ?= ./internal/gate

.PHONY: build test lint vet mutation-test mutation-test-pkg clean

$(GOLANGCI_LINT): Makefile
	mkdir -p $(dir $(GOLANGCI_LINT))
	GOBIN=$(dir $(GOLANGCI_LINT)) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

$(GREMLINS): Makefile
	mkdir -p $(dir $(GREMLINS))
	GOBIN=$(dir $(GREMLINS)) go install github.com/go-gremlins/gremlins/cmd/gremlins@$(GREMLINS_VERSION)

build:
	mkdir -p $(BIN_DIR)
	go build $(LDFLAGS) -o $(BIN_DIR)/azath ./cmd/azath

test:
	go test ./... -v -race -count=1

lint: $(GOLANGCI_LINT)
	go vet ./...
	$(GOLANGCI_LINT) run ./...

vet:
	go vet ./...

# Gremlins exits 20 when changed Go files do not overlap MUTATION_TARGETS; treat that as a skip.
mutation-test: $(GREMLINS)
	$(GREMLINS) unleash --diff $(MUTATION_DIFF) $(MUTATION_TARGETS) || { \
		status=$$?; \
		[ "$$status" -eq 20 ] || exit "$$status"; \
		printf '%s\n' 'No changed Go files in the mutation targets. Skipping mutation testing.'; \
	}

mutation-test-pkg: $(GREMLINS)
	$(GREMLINS) unleash --test-selection $(MUTATION_PKG)

clean:
	rm -rf bin/
