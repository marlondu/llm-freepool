GO      ?= go
BIN     := bin
PKG     := ./...
ENTRY   := ./cmd/gateway
MOCK    := ./cmd/mockupstream
CONFIG  ?= config.json

.PHONY: help build test race vet fmt tidy demo acceptance loadtest docker \
        init check-config discover probe pool check-key keys serve mock run sdk-smoke clean

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  %-12s %s\n", $$1, $$2}'

build: ## Build the gateway and the mock relay into bin/
	@mkdir -p $(BIN)
	$(GO) build -o $(BIN)/gateway $(ENTRY)
	$(GO) build -o $(BIN)/mockupstream $(MOCK)

test: ## Run unit tests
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

check-key: ## Report upstream quota per source (no inference quota)
	$(GO) run $(ENTRY) check-key -config $(CONFIG)

serve: ## Run the HTTP gateway
	$(GO) run $(ENTRY) serve -config $(CONFIG)

sdk-smoke: ## Run the official OpenAI + Anthropic SDKs against a running gateway (AT-4/AT-5)
	./scripts/sdk-smoke.sh

mock: ## Run the mock relay alone
	$(GO) run $(MOCK) -addr 127.0.0.1:9099

run: build ## Build, then serve
	$(BIN)/gateway serve -config $(CONFIG)

clean: ## Remove build artifacts and local state
	rm -rf $(BIN) tmp