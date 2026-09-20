GO      ?= go
BIN     := bin
PKG     := ./...
ENTRY   := ./cmd/gateway
MOCK    := ./cmd/mockupstream

.PHONY: help build test race vet fmt tidy demo discover run mock check-key clean

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  %-12s %s\n", $$1, $$2}'

build: ## Build gateway and mock relay into bin/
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

demo: ## End-to-end M0 demo against the local mock relay
	./scripts/m0-demo.sh

discover: ## Fetch the real catalog and print free models
	$(GO) run $(ENTRY) -discover -top 10

check-key: ## Query upstream quota for the configured API key
	$(GO) run $(ENTRY) -check-key

run: ## Serve locally (needs OPENROUTER_API_KEY for real upstreams)
	$(GO) run $(ENTRY) -only-free -discover-on-start

mock: ## Run the mock relay alone
	$(GO) run $(MOCK) -addr 127.0.0.1:9099

clean: ## Remove build artifacts
	rm -rf $(BIN) tmp