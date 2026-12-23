APP_NAME ?= xiaozhi-go
CMD_PKG ?= ./cmd/xiaozhi-go
BIN_DIR ?= dist
BIN ?= $(BIN_DIR)/$(APP_NAME)
CONFIG ?= ./configs/config.yaml
DOCKER_IMAGE ?= xiaozhi-go:latest
DOCKER_COMPOSE ?= docker compose
GOLANGCI_LINT ?= golangci-lint

.DEFAULT_GOAL := help

.PHONY: help init-config build build-arm64 build-armv7 run \
	test test-cover bench test-load \
	fmt fmt-check vet lint tidy check clean \
	docker-build docker-up docker-down docker-restart docker-logs docker-ps

help: ## Show available targets
	@awk 'BEGIN {FS = ":[^#]*## "} /^[a-zA-Z0-9_.-]+:.*## / {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

init-config: ## Ensure CONFIG exists (copies config.example.yaml for default path)
	@if [ ! -f "$(CONFIG)" ]; then \
		if [ "$(CONFIG)" = "configs/config.yaml" ] || [ "$(CONFIG)" = "./configs/config.yaml" ]; then \
			cp configs/config.example.yaml "$(CONFIG)"; \
			echo "Created $(CONFIG) from configs/config.example.yaml (do not commit it)"; \
		else \
			echo "Config file not found: $(CONFIG)" >&2; \
			exit 1; \
		fi; \
	fi

build: ## Build binary for current platform (CGO_ENABLED=0)
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 go build ./...
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BIN) $(CMD_PKG)

build-arm64: ## Cross-compile Linux arm64 binary (CGO_ENABLED=0)
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/$(APP_NAME)-linux-arm64 $(CMD_PKG)

build-armv7: ## Cross-compile Linux armv7 binary (CGO_ENABLED=0)
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="-s -w" -o $(BIN_DIR)/$(APP_NAME)-linux-armv7 $(CMD_PKG)

run: init-config ## Run the application locally
	go run $(CMD_PKG) -config $(CONFIG)

test: ## Run tests with race detector
	go test -race ./...

test-cover: ## Run tests with race detector and coverage summary
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -n 1

bench: ## Run benchmarks
	go test ./... -bench=. -benchmem -run=^$$

test-load: ## Run load test (Q9 methodology)
	XIAOZHI_LOAD_TEST=1 go test ./tests/load -run TestLoad -v -timeout 300s

fmt: ## Format Go source files with gofmt
	gofmt -s -w .

fmt-check: ## Check Go source formatting without modifying files
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet: ## Run go vet
	go vet ./...

lint: ## Run golangci-lint
	@if ! command -v $(GOLANGCI_LINT) >/dev/null 2>&1; then \
		echo "$(GOLANGCI_LINT) not found. Install from https://golangci-lint.run/docs/welcome/install/" >&2; \
		exit 1; \
	fi
	$(GOLANGCI_LINT) run ./...

tidy: ## Tidy go.mod and go.sum
	go mod tidy

check: fmt-check vet lint test build ## Run formatting check, vet, lint, tests, and build

clean: ## Remove build artifacts and coverage files
	rm -rf $(BIN_DIR) coverage.out

docker-build: ## Build Docker image
	docker build -t $(DOCKER_IMAGE) .

docker-up: init-config ## Start container via Docker Compose (builds image)
	XIAOZHI_CONFIG=$(CONFIG) $(DOCKER_COMPOSE) up -d --build

docker-down: ## Stop and remove Docker Compose container
	$(DOCKER_COMPOSE) down

docker-restart: ## Restart Docker Compose container
	$(DOCKER_COMPOSE) restart

docker-logs: ## Follow Docker Compose logs
	$(DOCKER_COMPOSE) logs -f

docker-ps: ## Show Docker Compose container status
	$(DOCKER_COMPOSE) ps
