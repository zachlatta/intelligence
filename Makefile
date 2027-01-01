.PHONY: build test-static test-host test-affected test-unit lint-tests preflight-bundle
.PHONY: test test-suite test-checks test-go test-full test-pkg test-line whatsnew-shot test-docker base-images lint lint-go fmt-vet preflight hooks run docker typecheck typecheck-baseline typecheck-if-available build-web build-generated check-web-dist test-web gen-web-types

# Canonical Go test flags shared across test-suite, test-full, test-pkg, and lint so Go's test
# cache hits consistently across targets and worktrees (-trimpath). go vet runs right before go
# test, so -vet=off avoids repeating it.
#
# Full suites limit concurrency and Go heap growth. Package jobs have a separate budget
# (README, Test capacity).
# The shared warm Postgres container adds about 2.1 GiB of databases on tmpfs for a suite's 72 slots;
# dbtest drops what other migration versions left before it makes more.
# When checks overlap, budget one package per two CPUs, up to twelve. Each package
# can run many database tests at once. Small CI runners keep serial checks
# and one package per CPU. Cap per-package parallelism at sixteen.
#
# On a machine with many CPUs and little memory, TEST_CPUS (scripts/test-cpus) is the GOMAXPROCS that
# scripts/with-test-capacity gives every program of the suite. There the suite runs as many packages
# at once, so on 24 CPUs their Go code has at most 16 threads to run. Tests mostly wait for Postgres,
# so each package runs twice as many. The checks come after the suite, not beside it (TEST_JOBS), and
# internal/web is one program, not two with a heap each (WEB_GROUPS).
NPROC := $(shell nproc 2>/dev/null || sysctl -n hw.ncpu 2>/dev/null || echo 4)
TEST_CPUS := $(shell scripts/test-cpus $(NPROC) $(MEM_KIB))
GO_TEST_P := $(if $(TEST_CPUS),$(TEST_CPUS),$(shell n=$(NPROC); if [ "$$n" -ge 24 ]; then echo 12; elif [ "$$n" -ge 6 ]; then echo $$((n / 2)); else echo "$$n"; fi))
GO_TEST_PARALLEL := $(if $(TEST_CPUS),$(shell echo $$(($(TEST_CPUS) * 2))),$(shell if [ "$(NPROC)" -lt 16 ]; then echo "$(NPROC)"; else echo 16; fi))
GO_TEST_ENV := GOGC=50 GOMEMLIMIT=384MiB
GO_TEST_FLAGS = -trimpath -vet=off -ldflags='-s -w' -p $(GO_TEST_P) -parallel $(GO_TEST_PARALLEL) -timeout=30m
# The heap limits are for the test binaries, but the compiler inherits go test's environment too:
# internal/web needs far more than 384 MiB to compile, and under that limit the compiler mostly
# collected garbage (473 s of CPU instead of 116 s). So -toolexec takes them off the compiler and the
# linker. Not -exec for the test binaries: with it go test never caches a result.
GO_TEST_FLAGS += -toolexec='env -u GOGC -u GOMEMLIMIT'

# -dwarf=false leaves out the debugger's tables, which -ldflags='-s -w' drops from the binary
# anyway. -l turns inlining off, which speeds up test compiles and costs the tests nothing that
# shows. Both are in one -gcflags because Go takes only the last one that matches a package. It
# names this module's packages, so the standard library and the dependencies stay cached.
GO_TEST_FLAGS += -gcflags='github.com/zachlatta/intelligence/...=-dwarf=false -l'

# go vet, golangci-lint and nilaway read compiled packages. Every V2 gate and land checks a new folder,
# and without -trimpath Go keys a package by its folder: each lint there compiled the whole repository
# and ran nilaway on it again. These are GO_TEST_FLAGS' -trimpath and -gcflags, so lint also uses what
# the tests compiled, and the tests what lint did. A caller's own GOFLAGS stay.
LINT_GOFLAGS = GOFLAGS="$$(go env GOFLAGS) -trimpath '-gcflags=github.com/zachlatta/intelligence/...=-dwarf=false -l'"
# Go replays a cached finding as it was first printed, with that folder's path.
VET_FAILED = { echo "A path above may start with another checkout's folder, where Go first found it: the file is the same one here." >&2; exit 1; }

# Repo-wide walk checks live behind the lint build tag so editing a single package does not bust
# unrelated packages in go test ./..., while make lint / make test / CI still run every check
# (TestMakeLintRunsEveryLintTest fails when a lint-tagged test is missing here).
LINT_TESTS := ^(TestLocalGoSuiteStartsSlowPackagesFirst|TestCleanCheckoutMakeTestInstallsBunDepsBeforeGoTestsAndChecks|TestRepositoryIsClean|TestRepositoryTracksNoAgentOutput|TestOutgoingCommitsAddNoAgentOutput|TestDockerTypecheckStageCopiesEveryTSConfig|TestBrowserTestsDoNotShellOutToNode|TestNoRestatingDocComments|TestNoServerFormattedClockTimes|TestNoTestWritesScratchInsideTheRepository|TestMakeLintRunsEveryLintTest|TestWebTestsDoNotListTheirOwnDirectory|TestEveryDatabasePackageClonesATemplate|TestEveryDatabasePackageTestRunsInParallel|TestScriptsUnderTestUseNoGNUOnlyOptions|TestCIRunsTheDockerTestStage|TestDockerTestStagePostgresIsTunedLikeMakeTest|TestDockerTestStagePostgresAllocatesWithJemalloc|TestDockerStagesMountTheSource|TestDockerTestStageRunsTheSlowestPackagesFirst|TestImageBuildRunsNoTests|TestImageBuildCompilesEveryReleaseBinary|TestDockerfilesPinBaseImagesByDigest|TestUnpinnedBaseImages|TestCIChecksBaseImageDriftWeekly|TestNoMintedPrefixIsForgotten|TestPurePackagesDoNotImportDBTest|TestNoBrowserTestsInInternalWeb|TestInternalWebTestLOCCap)$$
LINT_FLAGS = $(GO_TEST_FLAGS)

# Optional full native run. Database tests need TEST_DATABASE_URL (a superuser URL); without it,
# scripts/with-test-postgres reuses a warm tmpfs Postgres 18 on 127.0.0.1:15432 (stable URL so
# Go's test cache hits for unchanged DB packages). It takes the host's full-suite lock itself.
test:
	scripts/with-test-capacity $(MAKE) -j$(TEST_JOBS) test-suite

# Keep both jobs under one host lease. Run checks serially alongside the Go
# suite only on larger hosts. Make waits for both and propagates either failure. With one job the
# checks start once the suite has passed.
TEST_JOBS := $(if $(TEST_CPUS),1,$(shell if [ "$(NPROC)" -ge 6 ]; then echo 2; else echo 1; fi))
# Start long packages first, as in the Dockerfile's test stage. Go deduplicates ./... .
TEST_PACKAGES := ./internal/web ./internal/bot ./internal/web/browsertest ./internal/runner ./internal/db ./internal/dbtest ./internal/devbox ./deploy/devbox ./internal/preflight ./...
# CI uses TEST_SHARD=ubuntu:2/4 for the second host shard, excluding the Alpine cases
# (internal/testshard). Anywhere else the suite is whole.
# There scripts/browser-tests-last runs it, on a machine that also has other work.
TEST_SHARD_CMD = $(if $(TEST_SHARD),$(if $(CI),go run ./cmd/testshard $(TEST_SHARD),$(error TEST_SHARD runs part of the suite: it is for CI)),$(if $(CI),,$(wildcard scripts/browser-tests-last)))
# The pinned Bun (.bun-version), fetched when the machine's own is another version or missing.
BUN := scripts/bun
# Share one frozen, script-free install prerequisite across test-go and test-checks so neither job
# starts before happy-dom and TypeScript are installed, and -j2 never runs duplicate or concurrent
# installs. INTELLIGENCE_NO_BUN=1 leaves out the type check and the tests that run under Bun: a stage
# or machine that cannot have it says so itself.
WEB_DEPS := $(if $(INTELLIGENCE_NO_BUN),,node_modules/.installed)
# internal/web/dist/ is git-ignored and built on demand before Go compiles or tests embed it.
# Guarded on scripts/build-web.mjs so isolated Makefile tests without web sources skip it.
WEB_DIST_SRCS := $(if $(wildcard scripts/build-web.mjs),scripts/build-web.mjs .bun-version $(shell find internal/web/ts -type f 2>/dev/null))
WEB_DIST := $(if $(INTELLIGENCE_NO_BUN),,$(if $(wildcard scripts/build-web.mjs),internal/web/dist/.built))

internal/web/dist/.built: $(WEB_DIST_SRCS) node_modules/.installed
	$(BUN) scripts/build-web.mjs
	@touch $@

# The suite first: with one job, make takes them in this order.
test-suite: test-go test-checks

# Preflight runs lint-go. Keep the same lint-tagged tests as lint.
test-static: $(WEB_DIST) typecheck-if-available fmt-vet lint-tests

test-host: override GO_TEST_P := 1
test-host: $(WEB_DIST)
	@$(GO_TEST_ENV) go run ./cmd/testgate $(GO_TEST_FLAGS)

test-affected: $(WEB_DIST)
	@$(GO_TEST_ENV) go run ./cmd/testgate -affected $(GO_TEST_FLAGS)

# Pure-Go unit tier: runs with zero Postgres, Docker, or Chromium (dbtest, browser, and Docker
# tests skip cleanly under -short). Reuses GO_TEST_FLAGS so Go's build and test caches match the
# rest of the suite.
test-unit: $(WEB_DIST)
	TEST_DATABASE_URL= $(GO_TEST_ENV) go test -short $(GO_TEST_FLAGS) ./...

test-checks: typecheck-if-available
	scripts/skip-unchanged fmt-vet ':(glob)**/*.go' go.mod go.sum Makefile scripts/gofmt-check -- $(MAKE) --no-print-directory fmt-vet
	$(MAKE) --no-print-directory lint

# Split the web test binary into balanced parallel groups on larger hosts (internal/web/testdb_test.go
# merges per-group -test.testlogfile outputs so Go's test cache hits cleanly on repeated make test).
WEB_GROUPS := $(if $(TEST_CPUS),1,$(shell if [ "$(GO_TEST_PARALLEL)" -ge 8 ] 2>/dev/null; then echo 2; else echo 1; fi))

test-go: $(WEB_DEPS) $(WEB_DIST)
	@if [ -n "$$TEST_DATABASE_URL" ]; then \
		INTELLIGENCE_WEB_GROUPS=$${INTELLIGENCE_WEB_GROUPS:-$(WEB_GROUPS)} $(GO_TEST_ENV) $(TEST_SHARD_CMD) go test $(GO_TEST_FLAGS) $(TEST_PACKAGES); \
	else \
		scripts/with-test-postgres env INTELLIGENCE_WEB_GROUPS=$${INTELLIGENCE_WEB_GROUPS:-$(WEB_GROUPS)} $(GO_TEST_ENV) $(TEST_SHARD_CMD) go test $(GO_TEST_FLAGS) $(TEST_PACKAGES); \
	fi

# gofmt and go vet over every package. make test skips them when no Go file, go.mod, go.sum, this
# Makefile or scripts/gofmt-check changed since they last passed (scripts/skip-unchanged): their
# 0.7 s is mostly loading packages, even when go vet's own cache hits. gofmt reads the Go files Git
# tracks or would add, the ones that key the skip, so a file in an ignored folder fails nothing.
fmt-vet: $(WEB_DIST)
	@scripts/gofmt-check
	$(LINT_GOFLAGS) go vet ./... || $(VET_FAILED)

# Forced uncached full run (pre-land / CI): identical flags plus -count=1, and every check runs
# (INTELLIGENCE_NO_SKIP: scripts/skip-unchanged never skips; CI never skips either).
test-full:
	scripts/with-test-capacity env INTELLIGENCE_NO_SKIP=1 INTELLIGENCE_WEB_GROUPS=$${INTELLIGENCE_WEB_GROUPS:-$(WEB_GROUPS)} $(MAKE) -j$(TEST_JOBS) test-suite GO_TEST_FLAGS="$(GO_TEST_FLAGS) -count=1"

# Repo-wide lint checks (hygiene scan, tracked/outgoing agent output, doc comments, server clock
# formatting, dbtest template/parallel checks, GNU-only options in scripts tests run, CI running the
# Docker test stage), then the Go strictness wall (lint-go). The repo-wide
# checks are skipped when the tree's bytes, HEAD, origin/main and the index match a passing run
# (scripts/skip-unchanged), not only when Go's mtime-keyed test cache says so.
lint: $(WEB_DIST) lint-tests
	@$(MAKE) --no-print-directory lint-go

lint-tests: $(WEB_DIST)

lint-tests:
	scripts/skip-unchanged lint --tree -- env $(GO_TEST_ENV) go test -tags=lint $(LINT_FLAGS) -count=1 -skip= -list= -run '$(LINT_TESTS)' ./internal/hygiene ./internal/dbtest ./internal/preflight ./internal/agenttext

# The Go strictness wall: golangci-lint (.golangci.yml: errcheck, exhaustive, govet, ineffassign,
# staticcheck, unused) and nilaway (nil dereferences, through go vet -vettool). Both are pinned in
# tools/go.mod. When a prebuilt binary on PATH matches tools/go.mod and the active Go toolchain
# (scripts/lint-tool, e.g. baked into Dockerfile.runner), lint-go runs it directly; otherwise it
# falls back to `go tool -modfile=tools/go.mod` into Go's build cache.
# nilaway checks this module's non-test code only (-include-pkgs, -exclude-test-files): a nil
# panic in a test fails that test.
# Measured on a 24-core host: warm ~1.5s + ~0.7s; after an exported edit in internal/workflow ~14s
# + ~4s; cold (empty GOCACHE and lint cache, tools built too) ~29s + ~8s.
GO_TOOL := go tool -modfile=tools/go.mod
NILAWAY_FLAGS = -include-pkgs=$(shell go list -m) -exclude-test-files

lint-go: $(WEB_DIST)
	@golangci=$$([ -x scripts/lint-tool ] && scripts/lint-tool golangci-lint || true); \
	if [ -n "$$golangci" ]; then \
		$(LINT_GOFLAGS) "$$golangci" run ./...; \
	else \
		$(LINT_GOFLAGS) $(GO_TOOL) golangci-lint run ./...; \
	fi
	@nilaway=$$([ -x scripts/lint-tool ] && scripts/lint-tool nilaway || true); \
	if [ -z "$$nilaway" ]; then \
		nilaway=$$($(LINT_GOFLAGS) $(GO_TOOL) -n nilaway) || exit $$?; \
	fi; \
	$(LINT_GOFLAGS) go vet -vettool="$$nilaway" $(NILAWAY_FLAGS) ./... || $(VET_FAILED)

# Share the suite's cacheable flags and warm Postgres. Set package concurrency separately.
# It needs one of the host's two slots, not the full-suite lock, unless PKG names every package.
# Explicit flags take precedence over the package wrapper's GOFLAGS.
test-pkg: override GO_TEST_P := 2
test-pkg: $(WEB_DIST) $(if $(filter ./internal/web ./internal/web/ ./internal/web/...,$(PKG)),$(WEB_DEPS))
	@test -n "$(PKG)" || { echo "usage: make test-pkg PKG=./internal/whatsnew"; exit 1; }
	scripts/with-test-postgres --package env $(GO_TEST_ENV) go test $(GO_TEST_FLAGS) "$(PKG)"

# Who runs a full suite on this host, who waits, in what order and why.
test-line:
	@scripts/with-test-capacity --status

# Capture a What's New demo from a local instance with throwaway data (TestWhatsNewShot): the server
# on its own test database, signed in, host-1 reporting, plus the rows in SEED (a SQL file), with
# PAGE loaded in headless Chromium (uv + Playwright, as the browser tests use) and saved as a PNG
# under 1.5 MiB. SELECTOR crops to one element; WIDTH and HEIGHT size the viewport (1000x760).
whatsnew-shot: $(WEB_DIST)
	@test -n "$(PAGE)" && test -n "$(OUT)" || { echo "usage: make whatsnew-shot PAGE=/whats-new OUT=internal/whatsnew/media/<id>.png [SELECTOR='#id'] [FILL='words'] [CLICK='#id'] [SEED=rows.sql] [WIDTH=1000] [HEIGHT=760] [SCHEME=light|dark] [TOUCH=1]"; exit 1; }
	scripts/with-test-postgres --package env WHATSNEW_SHOT_PAGE='$(PAGE)' WHATSNEW_SHOT_OUT='$(abspath $(OUT))' \
		WHATSNEW_SHOT_SELECTOR='$(SELECTOR)' WHATSNEW_SHOT_FILL='$(FILL)' WHATSNEW_SHOT_CLICK='$(CLICK)' WHATSNEW_SHOT_SEED='$(if $(SEED),$(abspath $(SEED)))' \
		WHATSNEW_SHOT_SCHEME='$(SCHEME)' WHATSNEW_SHOT_TOUCH='$(TOUCH)' \
		WHATSNEW_SHOT_WIDTH='$(WIDTH)' WHATSNEW_SHOT_HEIGHT='$(HEIGHT)' \
		go test -count=1 -run '^TestWhatsNewShot$$' -v ./internal/web/browsertest

# The mechanical checks gates send work back for, in seconds, on the branch's outgoing commits
# (origin/main..HEAD) and working tree: private strings, a missing What's New entry, migration
# order and bundle drift (internal/preflight), gofmt, then the checks of the whole repository (lint-tests: about
# 12s), which the tests of the changed packages leave out, and the Go strictness wall (lint-go: about 2s
# warm). Run it before handing off. Gates run scripts/preflight and lint-go separately.
preflight: $(WEB_DIST)
	@scripts/gofmt-check
	@scripts/preflight
	@$(MAKE) --no-print-directory lint-tests
	@$(MAKE) --no-print-directory lint-go

# Standalone scripts/preflight needs dependencies only when it checks browser inputs.
preflight-bundle: node_modules/.installed
	$(BUN) scripts/build-web.mjs --dry-run

# Install the commit hooks (.githooks: preflight's private check) in this worktree only. Workflow
# worktrees get them from the host when they are made.
hooks:
	git config extensions.worktreeConfig true
	git config --worktree core.hooksPath .githooks

# Type-check internal/web's browser scripts with TypeScript 7 (package.json pins it, bun.lock pins
# its hashes). Errors not in internal/web/typecheck-baseline.json fail; so do fixed ones, until the
# baseline shrinks with them (make typecheck-baseline).
#
# Skipped when no TypeScript/JavaScript input changed since a passing run (scripts/skip-unchanged);
# CI and make test-full always run it.
TYPECHECK_INPUTS := ':(glob)internal/web/**/*.js' ':(glob)internal/web/**/*.ts' ':(glob)internal/web/**/*.tsx' ':(glob)internal/web/**/*.mjs' \
	':(glob)tsconfig*.json' internal/web/typecheck-baseline.json scripts/typecheck.mjs package.json bun.lock .bun-version
TYPECHECK_CMD := scripts/skip-unchanged typecheck $(TYPECHECK_INPUTS) --file node_modules/typescript/package.json -- $(BUN) scripts/typecheck.mjs

typecheck: node_modules/.installed
	$(TYPECHECK_CMD)

typecheck-baseline: node_modules/.installed
	$(BUN) scripts/typecheck.mjs --update

# Every file made from others: the API types, made of Go structs, then the bundles, made of the types.
# A land runs it in a scratch checkout with nothing installed (.intelligence/landing.txt).
build-generated: gen-web-types
	@$(MAKE) --no-print-directory build-web

build-web: node_modules/.installed
	$(BUN) scripts/build-web.mjs
	@touch internal/web/dist/.built

check-web-dist: node_modules/.installed
	$(BUN) scripts/build-web.mjs --check

# internal/web embeds the bundles, so it does not compile before they are there. The suite's
# flags, so a land's new checkout uses what another compiled.
gen-web-types: $(WEB_DIST)
	go test $(GO_TEST_FLAGS) ./internal/web -run '^TestAPITypesGen$$' -update-api-types

TEST_WEB_WORKERS := $(shell if [ "$(NPROC)" -lt 4 ]; then echo "$(NPROC)"; else echo 4; fi)
test-web: node_modules/.installed
	$(BUN) test internal/web/ts --parallel=$(TEST_WEB_WORKERS)

# --frozen-lockfile: install exactly bun.lock, failing if package.json and it disagree;
# --ignore-scripts: no package's install scripts run.
node_modules/.installed: package.json bun.lock
	$(BUN) install --frozen-lockfile --ignore-scripts
	@touch $@

# make test type-checks too, unless INTELLIGENCE_NO_BUN says not to; CI and the image build always do
# (they run it themselves).
typecheck-if-available: $(WEB_DEPS)
	@if [ -z "$(INTELLIGENCE_NO_BUN)" ]; then \
		$(TYPECHECK_CMD); \
	else \
		echo "typecheck skipped: INTELLIGENCE_NO_BUN is set (CI and the image build run it)"; \
	fi

build: $(WEB_DIST)
	go build ./cmd/intelligence

run: $(WEB_DIST)
	go run ./cmd/intelligence

docker:
	docker build -t intelligence .

# Optional: the Dockerfile's test stage, which no image is made from. It runs the whole Go suite on
# Alpine, with BusyBox's sha256sum, sed, grep, tar and find, against a throwaway Postgres. CI runs the
# same docker build, for information; here it takes the host's full-suite lock like make test.
# The build does not get this shell's environment, so the CPU limit, if any, is a build argument.
TEST_BUILD_ARG := $(if $(TEST_CPUS),--build-arg GOMAXPROCS=$(TEST_CPUS))
test-docker:
	scripts/with-test-capacity docker build --target test $(TEST_BUILD_ARG) .

# The Dockerfile's base images are pinned by digest. This prints each one's pinned and current
# upstream index digest and the BusyBox version in the pinned and upstream postgres test stage
# image; `scripts/base-images drift` runs the BusyBox option table check in the upstream one.
# README's "Base images" has the bump procedure.
base-images:
	scripts/base-images
