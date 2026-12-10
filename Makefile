SHELL := /bin/bash
BINARY  := bin/compliance-engine
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
TEST_DB_CONTAINER := compliance-engine-test-db
TEST_DB_URL := postgres://postgres:test@localhost:55432/compliance_test?sslmode=disable

.PHONY: help build run test test-integration lint fmt tidy docker clean

help: ## List targets
	@grep -E '^[a-z-]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-18s %s\n", $$1, $$2}'

build: ## Build the binary into bin/
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o $(BINARY) ./cmd/compliance-engine

run: ## Run locally with the settings in .env
	set -a; source .env; set +a; go run ./cmd/compliance-engine

test: ## Unit tests (no database needed)
	go test -race -count=1 ./...

test-integration: ## All tests against a throwaway PostgreSQL in Docker
	docker rm -f $(TEST_DB_CONTAINER) >/dev/null 2>&1 || true
	docker run -d --rm --name $(TEST_DB_CONTAINER) -e POSTGRES_PASSWORD=test -e POSTGRES_DB=compliance_test \
		-p 55432:5432 postgres:17-alpine >/dev/null
	@# Over TCP: the image's first, init-only server listens on the Unix socket only.
	until docker exec $(TEST_DB_CONTAINER) pg_isready -h 127.0.0.1 -U postgres -d compliance_test >/dev/null 2>&1; do sleep 0.5; done
	COMPLIANCE_TEST_DATABASE_URL='$(TEST_DB_URL)' go test -race -count=1 -coverprofile=coverage.out ./...; \
		status=$$?; docker rm -f $(TEST_DB_CONTAINER) >/dev/null; exit $$status

lint: ## golangci-lint (install: https://golangci-lint.run)
	golangci-lint run ./...

fmt: ## Format the code
	gofmt -w .

tidy: ## Tidy go.mod/go.sum
	go mod tidy

docker: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) -t compliance-engine:$(VERSION) .

clean: ## Remove build output
	rm -rf bin coverage.out
