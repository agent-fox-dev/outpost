# Outpost's checks. The Go code builds and tests without Node: the UI is
# built from web/ into internal/web/dist, which is committed.

.PHONY: test lint ui ui-check web-deps

test: web-deps
	go test ./... -count=1
	npm --prefix web test

lint: web-deps
	go vet -tags gitlab_live ./...
	npm --prefix web run lint
	$(MAKE) ui-check

# ui builds the UI into internal/web/dist.
ui: web-deps
	npm --prefix web run build

# ui-check fails when internal/web/dist is not the build of web/ as it
# stands; DIST names another directory to compare.
ui-check: web-deps
	node web/scripts/ui-check.mjs $(if $(DIST),--dist $(DIST))

# web-deps installs the UI's packages when they are missing.
web-deps:
	@test -d web/node_modules || npm --prefix web ci
