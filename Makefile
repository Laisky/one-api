.PHONY: install
install:
	# https://golangci-lint.run/docs/welcome/install/local/
	curl -sSfL https://golangci-lint.run/install.sh | sh -s -- -b $(go env GOPATH)/bin v2.13.2

	go install golang.org/x/tools/cmd/goimports@latest
	go install golang.org/x/vuln/cmd/govulncheck@latest
	# go install go.uber.org/nilaway/cmd/nilaway@latest
	# go install github.com/mitranim/gow@latest
	# go install google.golang.org/protobuf/cmd/protoc-gen-go@v1.28
	# go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@v1.2

.PHONY: lint
GO_FILE_FIND = find . \
	-path './.git' -prune -o \
	-path './node_modules' -prune -o \
	-path './web/*/node_modules' -prune -o \
	-path './web/build' -prune -o \
	-path './.mypy_cache' -prune -o \
	-name '*.go' -print0

lint:
	$(GO_FILE_FIND) | xargs -0 -n 50 goimports -local module,github.com/Laisky/one-api -w
	go mod tidy
	$(GO_FILE_FIND) | xargs -0 -n 50 gofmt -s -w
	go vet ./...
	# nilaway ./...
	golangci-lint run -c .golangci.yml
	govulncheck ./...
	$(MAKE) lint-goroutine-guard
	$(MAKE) lint-entity-response

# lint-goroutine-guard enforces the structural rule that no background goroutine may
# reference the request *gin.Context (gin recycles it via sync.Pool after the handler
# returns). See .ast-grep/rules/no-gin-context-in-goroutine.yml and
# docs/proposals/archive/20260608_relay-billing-async-sync-race-fixes.md.
# Requires ast-grep (install: `pipx install ast-grep-cli`, `cargo install ast-grep --locked`,
# or a prebuilt binary from https://github.com/ast-grep/ast-grep/releases); skips gracefully
# when not installed.
.PHONY: lint-goroutine-guard
lint-goroutine-guard:
	@command -v ast-grep >/dev/null 2>&1 || { echo "ast-grep not installed; skipping goroutine *gin.Context guardrail (install: pipx install ast-grep-cli, or a prebuilt binary from https://github.com/ast-grep/ast-grep/releases)"; exit 0; }
	ast-grep test --skip-snapshot-tests
	ast-grep scan

# lint-entity-response enforces the boundary rule that no management-API entity
# (model.User/Token/Channel/Redemption/Log) is serialized raw at the HTTP
# boundary. It is a type-aware go/analysis analyzer (ast-grep is syntactic and
# cannot see that gin.H{"data": users} carries []*model.User). See
# tools/analyzers/noentityresponse and docs/proposals/archive/20260714_boundary-response-dtos.md.
.PHONY: lint-entity-response
lint-entity-response:
	go run ./tools/analyzers/noentityresponse/cmd/noentityresponse ./...

# Test targets. Application logging is silent under `go test` so results are not
# buried in relay/billing log output (see common/logger.defaultLevel); set
# LOG_LEVEL=debug|info|warn|error for a run that needs it, e.g.
# `LOG_LEVEL=info make test-race`.
.PHONY: test test-race test-quick test-qualification test-billing
GOTEST_FLAGS ?= -count=1 -timeout 20m

# Automatic pre-merge selection. Full race/database qualification remains explicit.
test-quick:
	python3 .github/scripts/format_check.py
	python3 .github/scripts/quick_tests.py --output .test-results/quick

# Bounded loopback WebSocket + SQLite smoke gate, separate from quick unit tests.
BILLING_TEST_OUTPUT ?= .test-results/billing-smoke
test-billing:
	python3 .github/scripts/quick_tests.py --suite billing-smoke --output "$(BILLING_TEST_OUTPUT)"

# Run on local development/staging with the documented isolated DB prerequisites.
test-qualification:
	ONEAPI_REQUIRE_DB_BACKENDS=1 $(MAKE) test-race GOTEST_FLAGS="-count=1 -timeout 45m"
	$(MAKE) build-all-templates

test:
	go test $(GOTEST_FLAGS) ./...

test-race:
	ONEAPI_REQUIRE_COMPACT_UUID_SUITE=1 go test -race $(GOTEST_FLAGS) ./...

# Development targets - Template specific
.PHONY: dev-air dev-berry dev-modern
dev-air:
	@./web/air/dev.sh dev

dev-berry:
	@./web/berry/dev.sh dev

dev-modern:
	@cd web/modern && CHOKIDAR_USEPOLLING=$${CHOKIDAR_USEPOLLING:-1} CHOKIDAR_INTERVAL=$${CHOKIDAR_INTERVAL:-1000} yarn dev

# Default dev target
.PHONY: dev
dev: dev-modern

# Build targets - Template specific
.PHONY: build-frontend-air build-frontend-berry build-frontend-modern
build-frontend-air:
	@./web/air/dev.sh build

build-frontend-berry:
	@./web/berry/dev.sh build

build-frontend-modern:
	@cd web/modern && yarn && yarn build

# Default build target
.PHONY: build-frontend
build-frontend: build-frontend-modern

# Build development versions - Template specific
.PHONY: build-frontend-dev-air build-frontend-dev-berry build-frontend-dev-modern
build-frontend-dev-air:
	@./web/air/dev.sh build-dev

build-frontend-dev-berry:
	@./web/berry/dev.sh build-dev

build-frontend-dev-modern:
	@cd web/modern && yarn run build

# Default dev build target
.PHONY: build-frontend-dev
build-frontend-dev: build-frontend-dev-modern

# Build all templates
.PHONY: build-all-templates
build-all-templates: build-frontend-air build-frontend-berry build-frontend-modern

# Help target
.PHONY: help-dev
help-dev:
	@echo "Development targets:"
	@echo "  dev-air           Start air template development server (port 3002)"
	@echo "  dev-berry         Start berry template development server (port 3003)"
	@echo "  dev-modern        Start modern template development server (port 3001)"
	@echo "  dev               Start modern template development server (default)"
	@echo ""
	@echo "Build targets:"
	@echo "  build-frontend-air         Build air template for production"
	@echo "  build-frontend-berry       Build berry template for production"
	@echo "  build-frontend-modern      Build modern template for production"
	@echo "  build-all-templates        Build all templates for production"
	@echo ""
	@echo "Development build targets:"
	@echo "  build-frontend-dev-air     Build air template for development"
	@echo "  build-frontend-dev-berry   Build berry template for development"
	@echo "  build-frontend-dev-modern  Build modern template for development"
