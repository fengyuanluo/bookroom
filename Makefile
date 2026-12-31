# BookRoom build entry points. `make help` lists the targets.
GO         ?= go
SQLC       ?= sqlc
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS    := -s -w -X main.version=$(VERSION)
BIN        := bin/bookroom
PKG          ?= ./...
RUN          ?=
TEST_TIMEOUT ?= 120s
TEST_FLAGS   ?=

.PHONY: help generate build run test test-fast test-full race bench lint check check-generated check-drift docker clean

help: ## list targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-16s %s\n", $$1, $$2}'

generate: ## regenerate internal/api (oapi-codegen) and internal/store/db (sqlc)
	$(GO) generate ./internal/api
	$(SQLC) generate

build: ## build a static binary into bin/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/bookroom

run: build ## run the server with ./data as the data directory
	BOOKROOM_DATA_DIR=./data $(BIN) serve

test: test-fast ## alias of test-fast

test-fast: ## tier 1 (<10s): cached tests without -race; narrow with PKG=./internal/library RUN=TestX
	CGO_ENABLED=0 $(GO) test -short -timeout $(TEST_TIMEOUT) $(if $(RUN),-run '$(RUN)') $(TEST_FLAGS) $(PKG)

race: ## run all tests with the race detector
	CGO_ENABLED=1 $(GO) test -race -timeout 5m -count=1 ./...

test-full: race build ## tier 3: one -race pass over all packages, then static build

bench: ## 20k-book listing and sync benchmarks
	$(GO) test ./internal/library ./internal/readest -run '^$$' -bench . -benchtime 50x -benchmem

lint: ## vet and formatting
	CGO_ENABLED=0 $(GO) vet ./...
	@test -z "$$(gofmt -l ./cmd ./internal)" || { gofmt -l ./cmd ./internal; echo 'run gofmt -w'; exit 1; }

check-generated: ## read-only check that generated code matches the spec and SQL
	@tmp="$$(mktemp -d)"; \
	cp -a internal/api "$$tmp/api"; \
	cp -a internal/store/db "$$tmp/db"; \
	restore() { rm -rf internal/api internal/store/db; cp -a "$$tmp/api" internal/api; cp -a "$$tmp/db" internal/store/db; rm -rf "$$tmp"; }; \
	trap restore EXIT; \
	$(GO) generate ./internal/api >/dev/null; \
	$(SQLC) generate >/dev/null; \
	status=0; \
	git diff --exit-code -- internal/api internal/store/db || status=1; \
	if [ $$status -ne 0 ]; then echo 'generated code is stale: run make generate and commit'; exit 1; fi

check-drift: ## fail on retired dependencies (ADR 0021) or stale active docs/skills
	@! grep -qE 'bookroom-sdk|code\.dny\.dev/ssrf' go.mod || { echo 'go.mod contains a retired dependency: run make check-drift'; exit 1; }
	@test ! -d internal/proxy || { echo 'internal/proxy must not exist (ADR 0021)'; exit 1; }
	@if grep -rnE 'bookroom-sdk|internal/proxy|BOOKROOM_WEB_DIR|code\.dny\.dev/ssrf|make check-contract|\.\./go\.work|DELEGATED_SEARCH_SECRET|PAIR_SEARCH_|RECOMMENDED_SEARCH_SOURCES|PROXY_ALLOW_|PROXY_TRUSTED_|search-sources/recommendations' AGENTS.md README.md CHANGELOG.md GLOSSARY.md docs/architecture.md docs/development.md docs/operations.md docs/agent-skills.md .agents/skills; then echo 'active docs/skills reference retired architecture (ADR 0021)'; exit 1; fi

check: lint check-drift check-generated test-fast ## tier 2 (<60s): static gates + test-fast, no -race

docker: ## build the container image
	docker build --build-arg VERSION=$(VERSION) -t bookroom:$(VERSION) .

clean:
	rm -rf bin
