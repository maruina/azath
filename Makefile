VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "none")
LDFLAGS  = -ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT)"

BIN_DIR          ?= $(CURDIR)/bin
GREMLINS_VERSION := v0.10.2
GREMLINS         ?= $(BIN_DIR)/gremlins

MUTATION_TARGETS ?= ./internal/gate ./internal/server ./internal/crypto ./internal/config ./internal/keymanager
MUTATION_DIFF    ?= origin/main
MUTATION_PKG     ?= ./internal/gate

.PHONY: build test lint lint-install vet mutation-test mutation-test-pkg clean

$(GREMLINS): Makefile
	mkdir -p $(dir $(GREMLINS))
	GOBIN=$(dir $(GREMLINS)) go install github.com/go-gremlins/gremlins/cmd/gremlins@$(GREMLINS_VERSION)

build:
	mkdir -p $(BIN_DIR)
	go build $(LDFLAGS) -o $(BIN_DIR)/azath ./cmd/azath

test:
	go test ./... -v -race -count=1

lint: lint-install
	go vet ./...
	golangci-lint run ./...

lint-install:
	@which golangci-lint > /dev/null 2>&1 || \
		(echo "golangci-lint not found. Install with: brew install golangci-lint" && exit 1)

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
