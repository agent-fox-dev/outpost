# Outpost's checks. The Go code builds and tests without Node: the UI is
# built from web/ into internal/web/dist, which is committed.

.DEFAULT_GOAL := help

DOC_DIR ?= docs/generated

# The build values apikit reports: the server's from GET /version, the
# command line's from `outpost version` (its own variables, in apikit's
# internal/cli). A value git cannot give is left out, and apikit keeps its
# default (dev, unknown).
VERSION    := $(shell git describe --tags 2>/dev/null)
COMMIT     := $(shell git rev-parse --short HEAD 2>/dev/null)
BUILD_TIME := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

APIKIT := github.com/txsvc/apikit
LDFLAGS := -ldflags "$(strip \
  $(if $(VERSION),-X $(APIKIT).Version=$(VERSION) -X $(APIKIT)/internal/cli.Version=$(VERSION)) \
  $(if $(COMMIT),-X $(APIKIT).Commit=$(COMMIT) -X $(APIKIT)/internal/cli.Build=$(COMMIT)) \
  -X $(APIKIT).BuildTime=$(BUILD_TIME))"

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z_-]+:.*##' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*##"}; {printf "  %-16s %s\n", $$1, $$2}'

# The database is pure Go (modernc.org/sqlite), so the binary needs no cgo,
# as in the Containerfile.
.PHONY: build
build: ## Build the outpost binary into bin/outpost
	CGO_ENABLED=0 go build -trimpath $(LDFLAGS) -o ./bin/outpost ./cmd/outpost

.PHONY: install
install: ## Install the outpost binary with go install
	CGO_ENABLED=0 go install -trimpath $(LDFLAGS) ./cmd/outpost

.PHONY: test
test: web-deps ## Run the Go tests and the UI's vitest checks
	go test ./... -count=1
	npm --prefix web test

.PHONY: coverage
coverage: ## Run the Go tests with a coverage report
	go test ./... -coverprofile=coverage.txt -covermode=atomic
	go tool cover -func=coverage.txt

# Only the files git tracks: gofmt, unlike the go command, walks into
# directories whose name starts with a dot, such as agent worktrees.
.PHONY: fmt
fmt: ## gofmt all source files in place
	gofmt -l -w $$(git ls-files '*.go')

.PHONY: vet
vet: ## go vet ./..., the live GitLab tests included
	go vet -tags gitlab_live ./...

.PHONY: lint
lint: web-deps vet ## Vet the Go code, lint the UI and check its build is current
	npm --prefix web run lint
	$(MAKE) ui-check

# The build tags take in the Podman and live GitLab tests; .golangci.yml
# holds the rules.
.PHONY: golangci-lint
golangci-lint: ## Run golangci-lint if installed, otherwise skip
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run --build-tags podman,gitlab_live ./...; \
	else \
		echo "golangci-lint not installed; skipping (see https://golangci-lint.run)"; \
	fi

.PHONY: check
check: fmt lint golangci-lint test build ## Run fmt, lint, golangci-lint, test and build - use before committing

# Only cmd/ and api/ are public: everything under internal/ is left out.
.PHONY: doc
doc: ## Generate the Go package reference (go doc -all) under docs/generated
	@rm -rf $(DOC_DIR)
	@mkdir -p $(DOC_DIR)
	@mod=$$(go list -m); \
	for p in $$(go list -f '{{if .GoFiles}}{{.ImportPath}}{{end}}' ./... | grep -v -e /internal/ -e /examples/ -e /test/); do \
		rel=$${p#$$mod}; rel=$${rel#/}; out="$(CURDIR)/$(DOC_DIR)/$${rel:-$$(basename $$mod)}.txt"; \
		mkdir -p "$$(dirname "$$out")" && go doc -all "$$p" > "$$out" || exit 1; \
	done
	@echo "package docs written to $(DOC_DIR)"

.PHONY: tidy
tidy: ## go mod tidy
	go mod tidy

.PHONY: clean
clean: ## Remove build output and the coverage profile
	rm -rf bin coverage.txt

.PHONY: ui
ui: web-deps ## Build the UI into internal/web/dist
	npm --prefix web run build

# ui-check fails when internal/web/dist is not the build of web/ as it
# stands; DIST names another directory to compare.
.PHONY: ui-check
ui-check: web-deps ## Fail when internal/web/dist is not the build of web/
	node web/scripts/ui-check.mjs $(if $(DIST),--dist $(DIST))

.PHONY: web-deps
web-deps: ## Install the UI's packages when they are missing
	@test -d web/node_modules || npm --prefix web ci
