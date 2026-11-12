GO      ?= go
BIN     := bin
PKG     := ./...
ENTRY   := ./cmd/gateway
MOCK    := ./cmd/mockupstream
CONFIG  ?= config.json

# Stamp the release name into the binary so a deployed copy can be identified
# from the binary alone ("gateway version"), with no git checkout next to it.
# Git also embeds the revision itself, so this only supplies the name.
# Cross-compiles cleanly: VERSION/GOOS/GOARCH are all overridable.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
LDFLAGS := -X llm-api-gateway/internal/buildinfo.Version=$(VERSION)


NPM     ?= npm

.PHONY: help web web-deps web-dev build loadgen check-scripts test-accounts test race vet fmt tidy demo acceptance \
        loadtest docker init check-config discover probe pool check-key keys accounts serve mock run sdk-smoke clean \
        force-web

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  %-12s %s\n", $$1, $$2}'

web-deps: ## Install the console's node dependencies (needs network)
	cd web && $(NPM) ci

web: ## Build the Vue console into internal/web/dist (needs node)
	cd web && $(NPM) run build

web-dev: ## Run the gateway and the console dev server together (Ctrl-C to stop)
	@scripts/web-dev.sh

# The console is compiled into the binary by go:embed, so internal/web/dist has to
# exist before the Go compiler runs. The dependency below rebuilds it when a source
# is newer than the last build, so an ordinary Go-only change does not pay for a Vite
# run while a console change cannot silently ship a stale bundle.
CONSOLE_SOURCES := $(shell find web/src web/index.html web/package.json -newer internal/web/dist/index.html 2>/dev/null)

build: $(BIN)/.console-stamp
	@mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/gateway $(ENTRY)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/mockupstream $(MOCK)

$(BIN)/.console-stamp: $(CONSOLE_SOURCES)
	@mkdir -p $(BIN)
	@if [ -z "$(CONSOLE_SOURCES)" ] && [ -f internal/web/dist/index.html ]; then \
		touch $@; \
	else \
		echo "==> building the console (internal/web/dist)"; \
		$(MAKE) web; \
		touch $@; \
	fi

force-web: ## Rebuild the console unconditionally
	@$(MAKE) web

check-scripts: ## Verify every shell script has a shebang and parses under bash
	@fail=0; for f in deploy/*.sh deploy/nginx/*.sh scripts/*.sh; do \
		if ! head -1 "$$f" | grep -q '^#!'; then \
			echo "missing shebang: $$f (it would run under sh, where bashisms fail)"; fail=1; \
		elif head -1 "$$f" | grep -qv 'bash'; then \
			echo "shebang is not bash: $$f"; fail=1; \
		fi; \
		bash -n "$$f" || fail=1; \
	done; \
	if [ $$fail -ne 0 ]; then echo "check-scripts: FAILED"; exit 1; fi; \
	echo "check-scripts: OK"

test-accounts: ## Test the account checks in deploy/verify.sh (T15)
	@./deploy/test-accounts.sh

loadgen: ## Build the load generator used by scripts/loadtest.sh
	@mkdir -p $(BIN)
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN)/loadgen ./cmd/loadgen

test: check-scripts $(BIN)/.console-stamp ## Run unit tests
	$(GO) test $(PKG)

race: ## Run tests with the race detector
	$(GO) test -race $(PKG)

vet: ## Run go vet
	$(GO) vet $(PKG)

fmt: ## Format all Go sources in place
	gofmt -l -w .

tidy: ## Tidy go.mod
	$(GO) mod tidy

demo: ## End-to-end demo against the local mock relay (spends no upstream quota)
	./scripts/demo.sh

acceptance: ## Run the AT-1..AT-14 acceptance suite against the local mock relay
	./scripts/acceptance.sh

loadtest: ## Measure gateway overhead and concurrency (NFR-1), mock-only
	./scripts/loadtest.sh

docker: ## Build the container image and start the compose stack
	docker build -t llm-api-gateway:dev .
	docker compose up -d

init: ## Write a sample config.json
	$(GO) run $(ENTRY) init -config $(CONFIG)

check-config: ## Validate the configuration and environment without starting
	$(GO) run $(ENTRY) check-config -config $(CONFIG)

discover: ## Fetch catalogs and refresh the pool (no inference quota)
	$(GO) run $(ENTRY) discover -config $(CONFIG)

probe: ## Probe pooled models and update their state (budget-limited)
	$(GO) run $(ENTRY) probe -config $(CONFIG)

pool: ## List the model pool
	$(GO) run $(ENTRY) pool -config $(CONFIG)

keys: ## List client API keys (secrets are never shown)
	$(GO) run $(ENTRY) keys -config $(CONFIG) -action list

accounts: ## Show the account directory: roles, state, issued passwords
	$(GO) run $(ENTRY) accounts -config $(CONFIG)

check-key: ## Report upstream quota per source (no inference quota)
	$(GO) run $(ENTRY) check-key -config $(CONFIG)

serve: ## Run the HTTP gateway
	$(GO) run $(ENTRY) serve -config $(CONFIG)

sdk-smoke: ## Run the official OpenAI + Anthropic SDKs against a running gateway (AT-4/AT-5, FR-6.11)
	./scripts/sdk-smoke.sh

mock: ## Run the mock relay alone
	$(GO) run $(MOCK) -addr 127.0.0.1:9099

run: build ## Build, then serve
	$(BIN)/gateway serve -config $(CONFIG)

clean: ## Remove build artifacts and local state
	rm -rf $(BIN) tmp