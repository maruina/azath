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

.PHONY: build test lint vet mutation-test mutation-test-pkg release-check clean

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
# Clear global git config so user diff.external tools (e.g. difft) do not break gremlins --diff parsing.
mutation-test: $(GREMLINS)
	GIT_CONFIG_GLOBAL=/dev/null $(GREMLINS) unleash --diff $(MUTATION_DIFF) $(MUTATION_TARGETS) || { \
		status=$$?; \
		[ "$$status" -eq 20 ] || exit "$$status"; \
		printf '%s\n' 'No changed Go files in the mutation targets. Skipping mutation testing.'; \
	}

mutation-test-pkg: $(GREMLINS)
	$(GREMLINS) unleash --test-selection $(MUTATION_PKG)

# Validate GoReleaser snapshot archives in a disposable temp copy so the
# selected worktree is never modified by dist/ or before.hooks (go mod tidy).
release-check:
	@tmp=$$(mktemp -d); \
	origin_url=$$(git remote get-url origin 2>/dev/null || printf '%s' 'https://github.com/maruina/azath.git'); \
	trap 'rm -rf "$$tmp"' EXIT; \
	git archive HEAD | tar -x -C "$$tmp"; \
	( \
		cd "$$tmp" && \
		git init -q && \
		git remote add origin "$$origin_url" && \
		git config user.email "release-check@local" && \
		git config user.name "release-check" && \
		git add -A && \
		git commit -q -m "snapshot" && \
		goreleaser check && \
		goreleaser release --snapshot --clean && \
		expected=$$(printf '%s\n' azath deploy/systemd/azath.service) && \
		for archive in dist/azath_linux_amd64.tar.gz dist/azath_linux_arm64.tar.gz; do \
			test -f "$$archive" && \
			test "$$(tar -tzf "$$archive" | sort)" = "$$expected"; \
		done && \
		test "$$(awk '{print $$2}' dist/checksums.txt | sort)" = "$$(printf '%s\n' azath_linux_amd64.tar.gz azath_linux_arm64.tar.gz)" \
	)

clean:
	rm -rf bin/
