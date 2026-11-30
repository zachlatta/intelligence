.PHONY: test test-suite test-pkg preflight hooks run docker typecheck typecheck-baseline typecheck-if-available build-web check-web-dist test-web gen-web-types

# What every commit must pass. Database tests need TEST_DATABASE_URL (a superuser URL); without it,
# a throwaway Postgres runs in Docker for the length of the tests.
test:
	scripts/with-test-capacity $(MAKE) test-suite

# Internal target: the supervising test target holds capacity across formatting, vet and Postgres.
# go vet runs before go test so their memory peaks do not overlap, and test concurrency/heap are
# bounded to keep -race TSan shadow memory from ballooning on high-core hosts.
test-suite: typecheck-if-available
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "gofmt needed"; exit 1; }
	go vet ./...
	@if [ -n "$$TEST_DATABASE_URL" ]; then \
		GOGC=50 GOMEMLIMIT=384MiB go test -race -p 4 -parallel 6 -timeout=30m ./...; \
	else \
		scripts/with-test-postgres env GOGC=50 GOMEMLIMIT=384MiB go test -race -p 4 -parallel 6 -timeout=30m ./...; \
	fi

# Run one package's tests against their own throwaway Postgres, with the same capacity lease.
test-pkg:
	@test -n "$(PKG)" || { echo "usage: make test-pkg PKG=./internal/whatsnew"; exit 1; }
	scripts/with-test-postgres env GOGC=50 GOMEMLIMIT=384MiB go test -race -parallel 6 -timeout=30m "$(PKG)"

# The mechanical checks gates send work back for, in seconds, on the branch's outgoing commits
# (origin/main..HEAD) and working tree: private strings, a missing What's New entry, migration
# order and bundle drift (internal/preflight). Run it before handing off.
preflight:
	@scripts/preflight

# Install the commit hooks (.githooks: preflight's private check) in this worktree only. Workflow
# worktrees get them from the host when they are made.
hooks:
	git config extensions.worktreeConfig true
	git config --worktree core.hooksPath .githooks

# Type-check internal/web's browser scripts with TypeScript 7 (package.json pins it, bun.lock pins
# its hashes). Errors not in internal/web/typecheck-baseline.json fail; so do fixed ones, until the
# baseline shrinks with them (make typecheck-baseline). Runs under Bun, or Node once installed.
JS_RUNTIME := $(shell command -v bun || command -v node)

typecheck: node_modules/.installed
	@test -n "$(JS_RUNTIME)" || { echo "typecheck needs Bun (or Node): https://bun.sh"; exit 1; }
	$(JS_RUNTIME) scripts/typecheck.mjs

typecheck-baseline: node_modules/.installed
	$(JS_RUNTIME) scripts/typecheck.mjs --update

build-web:
	@command -v bun >/dev/null || { echo "build-web needs Bun: https://bun.sh"; exit 1; }
	bun scripts/build-web.mjs

check-web-dist:
	@command -v bun >/dev/null || { echo "check-web-dist needs Bun: https://bun.sh"; exit 1; }
	bun scripts/build-web.mjs --check

gen-web-types:
	go test ./internal/web -run '^TestAPITypesGen$$' -update-api-types

test-web: node_modules/.installed
	@command -v bun >/dev/null || { echo "test-web needs Bun: https://bun.sh"; exit 1; }
	bun test internal/web/ts

# --frozen-lockfile: install exactly bun.lock, failing if package.json and it disagree;
# --ignore-scripts: no package's install scripts run.
node_modules/.installed: package.json bun.lock
	@command -v bun >/dev/null || { echo "typecheck needs Bun to install its pinned toolchain: https://bun.sh"; exit 1; }
	bun install --frozen-lockfile --ignore-scripts
	@touch $@

# make test type-checks too where Bun is installed or the toolchain already is; CI and the image
# build always do (they run make typecheck themselves).
typecheck-if-available:
	@if command -v bun >/dev/null || [ -f node_modules/.installed ]; then \
		$(MAKE) --no-print-directory typecheck; \
	else \
		echo "typecheck skipped: no Bun on this host (CI and the image build run it)"; \
	fi

run:
	go run ./cmd/intelligence

docker:
	docker build -t intelligence .
