# Development, Bundling, Preflight, and Test Capacity

> Split from the root `README.md`. Update this file (not `README.md`) when changing
> local development workflows, web bundling, public-repo hygiene, preflight checks, or test capacity.

## Develop

Before a push, test the diff on the newest `main`, even when `main` moved.
GitHub runs the only routine full suite after the push. Keep the reviews, verify the deploy
and be ready to revert immediately. Before each V2 push the runner runs
`scripts/preflight -fetch=false` against the base the runner fetched. A private string anywhere in
the outgoing commits stops the push. The gate also requires `make lint-go`. A normal V2 land reuses
that pass on the same tree and reruns lint if the rebase changes the tree. The land service
decides whether overlap requires [another review](workflows.md#approved-changes-and-holds)
before starting checks, including checks in a separate environment.

1. `make preflight` checks outgoing changes and gofmt, and runs `lint-tests` (the checks of the whole repository,
   which the tests of the changed packages leave out) and `lint-go` (golangci-lint and nilaway). Run it
   before every commit.
2. `make test-static` runs the TypeScript check when available, gofmt, go vet and `lint-tests` too. It
   leaves `lint-go` to preflight.
3. `make test-host` selects tests that need a browser or a Docker daemon. It uses the landing
   range if supplied. Otherwise it compares the commit with the supplied base or the merge base
   with `origin/main` or `main`. Local runs include staged, unstaged and untracked non-ignored
   files. Both sides of moves count.
   - Changes under `internal/web` or `internal/bot` require uv, offline Playwright and Chromium.
     The check runs all of the dedicated `internal/web/browsertest` package and verifies that real
     drivers passed there.
   - Changes under `internal/runner` run its real Docker tests (`dockerTests` in
     `internal/testgate/gate.go`) and `webDockerTests` in `internal/web`. Those also run
     when the other code of a container bot's gate or of `intelligence shell` changes (`botGateCode`, same file). The check requires
     a working daemon and reports optional registry, bridge, nftables and private-image skips. A V2
     container without one refuses these changes or an unknown diff: make those with a V1 run.
   - Other changes need no host tests. If Git cannot determine the changes, both groups run.
   - When adding a driver to either mixed package, update the list in `internal/testgate/gate.go`.
     `TestHostSelectorsMatchDrivers` checks those lists against the test sources.
4. Run `make test-affected` on the integrated change. In a V2 container without Docker
   the tests use local Postgres 18.

### Testing the integrated change

Fetch `origin` and integrate the newest `origin/main` before running the diff checks.
Record the base SHA, resulting tree (`git rev-parse HEAD^{tree}`), commands and results in
`.factory-scratch/test-runs.md`. Reuse a pass only for that base, tree and command. Run
`make test-static`, `make test-host` and `make test-affected` where evidence is missing.
For a detached checkout, set `INTELLIGENCE_LAND_RANGE=<base>..<integrated-head>` to the
two commit IDs for these commands. Stop on failure or conflict and send fixes through review.

The mechanical checks declared in `.intelligence/gates.yaml` are `scripts/preflight -fetch=false`
and `make lint-go`. The land service verifies those checks. Workers must verify the three
additional commands separately, including when the base advances after review.

- **V1** — Verify the integrated change before `intelligence workflow land` because it can
  hand the change to the merge queue. If the base advanced, test a detached copy as in V2.
  If the queue takes the change, do not push. When land authorizes a direct push,
  check the evidence on the rebased HEAD. Record affected tests with
  `intelligence workflow checks --test 'make test-affected'`. This repository declares a
  required non-public check, so `land` ignores a supplementary `--test` passed to it.
  Fetch again just before pushing. If the base changed or the push is rejected as stale,
  repeat land and verify the new result. Never force a push.
- **V2** — Keep the reviewed HEAD clean and unchanged. Before submitting to the service,
  fetch and check the base. If it advanced, create a separate detached worktree at the
  reviewed commit under `.factory-scratch/`, rebase that copy onto the fetched base and
  test the integrated result there. Fetch again and repeat if the base moved. Submit only
  from the original reviewed checkout. The service can rebase again between submission and
  push without returning control to the worker. Compare the actual landed base and tree
  with the record. If they differ, report the missing pre-push evidence and immediately
  test the exact landed range on its head tree. Verify the deploy and be ready to revert.

### Diff tests

`make test-affected` uses the same diff as `make test-host`. Preview it with
`go run ./cmd/testgate -list-affected`. Standard output lists packages and standard error
explains each decision. A failed comparison, empty diff, unowned input, missing package
or empty plan stops the command. A removed package is no missing one when nothing imports it and
no file but a document names its directory. For a clean checkout, supply the intended range with
`INTELLIGENCE_LAND_RANGE=<base>..<head>` and run on the head tree.

- Go files and assets select their owning package and production importers recursively.
  Internal and external test imports also select their test binary. The path stops there.
  A changed `_test.go` file belongs only to its own test binary. Keep genuine dependents
  whole, including web, bot and workflow. A test can reach a change through package
  initialization, a shared server, a callback or a shared database template.
- Migration SQL selects database users. `go list -test` supplies each test binary's dependencies,
  including helpers and external tests. Look for `internal/db`, `internal/dbtest`, `testdb`,
  pgx and `database/sql`, and scan source for database environment and psql use.
  Errors in a package, test variant, binary or its dependencies select the owning package,
  as do incomplete loads and unreadable or invalid source. A failed inventory stops selection.
- Even docs run `make lint-tests` and the repository checks in `internal/testgate/affected.go`.
  These cover the agent text, hygiene, preflight, database harness, test tools, redaction,
  release notes and deployment fixtures. In mixed packages `readers.go` finds tests that
  inspect source, migration files, the database contract or other directories and follows
  their helpers. File reads count even with computed or unknown paths. Local method types
  distinguish unrelated helpers with the same name where possible. The printed `-run`
  includes their subtests. Add a regression test for
  any new way of reading repository inputs that import analysis cannot see.
- Dockerfiles and CI definitions select their configuration checks. Runtime image and
  workflow configuration also select their consumers. Bun inputs select the web packages,
  preflight and hygiene. Browser script, review template, fixture and Bun inputs also run `make test-web`.
  Lint tools, hooks and preflight scripts select their checks. Run preflight and static
  checks separately as above.
- Only `go.mod`, `go.sum`, `go.work` and `go.work.sum` (Go dependencies and toolchain),
  `Makefile` (commands and compiler flags), `scripts/with-test-capacity` and
  `scripts/test-cpus` (isolation and parallelism), `scripts/with-test-postgres` (test launcher
  and database) and `scripts/browser-tests-last` (suite enumeration and scheduling)
  select `./...`. Moving the base alone never expands a run.

### Optional local commands

```sh
make test-unit  # pure-Go unit tier (go test -short -vet=off ./..., zero Postgres/Docker/Chromium)
make test       # typecheck, gofmt, go vet, make lint, cached go test against warm Postgres
make test-full  # same as make test with -count=1 (uncached full run)
make lint       # repo-wide walk checks (hygiene, doc comments, clock formatting, dbtest rules), then lint-go
make lint-go    # the Go strictness wall: golangci-lint (.golangci.yml) and nilaway
make test-docker # optional: docker build --target test ., the suite on Alpine with BusyBox tools
make base-images # pinned and upstream base image digests, and BusyBox in postgres:18-alpine
make run        # http://localhost:8080 (needs DATABASE_URL and READONLY_DATABASE_URL)
```

With at least six CPUs available, `make test` starts the native Go suite alongside the serial checks
under one capacity lease, with one package per two CPUs up to twelve packages (fewer on a machine with
many CPUs and little memory, where the checks start after the suite: Test capacity). Both must pass.
Use `TEST_JOBS=1` to run them sequentially.
Both jobs share one `node_modules/.installed` prerequisite
(`scripts/bun install --frozen-lockfile --ignore-scripts`), so `happy-dom` and TypeScript are installed once
before either starts and a failed install stops the suite before either runs. `INTELLIGENCE_NO_BUN=1`
leaves out type-checking and the browser script tests on a machine that cannot have Bun; the image
build requires the type check.
The `test-go` target starts long packages first and includes every package matched by `./...`.
`make test-unit` runs `go test -short` over `./...` with `TEST_DATABASE_URL` unset: `internal/dbtest`,
Playwright browser helpers (`internal/web/webtest`), Bun helpers, real Docker helpers, and heavy
subprocess/stress integration tests (`internal/runner`, `internal/hostclient`, `internal/secretbroker`,
`internal/redact`, `deploy/devbox`) skip cleanly under `-short`, while pure-Go unit tests run with zero Postgres, Docker,
or Chromium. `make lint`'s `TestPurePackagesDoNotImportDBTest` enforces that pure packages do not
import `internal/dbtest` (only the DB-backed packages listed in `allowedDBTestPackages` may import it).

CI divides the Go tests between four Ubuntu shards and one Alpine job. The Ubuntu jobs run
`make test-go` with `TEST_SHARD=ubuntu:1/4` through `ubuntu:4/4`. They have the checkout, Bun, Docker,
host tools and a non-root user. New packages and tests run here by default. The two largest packages,
`internal/web` and `internal/bot`, split across the four jobs by the names their test binaries list.
Each other package goes to one Ubuntu shard by weight. Subtests stay with their parent.

`alpineTests` in `internal/testshard` names the exceptions by package and test. The Alpine job runs
those tests and the Ubuntu shards leave them out. They cover BusyBox options, deployment scripts,
formatting and cache keys, CPU limits, Postgres address discovery with a fake Docker CLI, and
switching user IDs as root. They also exercise shell code embedded in Go that the static BusyBox
check cannot read, including runner process groups, rebuilds and the SSH supervisor. When adding
a shell path, include a representative test here if it can run in the test stage with Bash and Git
but without a checkout's Git metadata, Docker daemon, browser or Bun. A stale name fails the shard.
The Alpine job prints each test result so skips are visible in the Docker build log.
The separate `lint` job runs the lint-tagged checks in `LINT_TESTS` once. The Docker test
stage compiles with that tag too, but its CI selection contains only ordinary tests.

Use `go run ./cmd/testshard ubuntu:2/4 go test -list=. ./...` or
`go run ./cmd/testshard alpine go test -tags=lint -list=. ./...` to inspect a selection.
A plain numeric shard such as `2/4` still partitions the whole suite. The Makefile refuses
`TEST_SHARD` outside CI. `TestCIRunsEveryShard`, `TestTheTestStageRunsEveryTestOrItsShard` and
`TestShardsRunAModulesTestsOnce` check the workflow, the stage command and the combined selections.

The tests that drive pages in headless Chromium through uv and Playwright and live in a
`*_browser_test.go` file are a package of their own, `internal/web/browsertest`, with their drivers in
its `testdata`: after a change to one, `make test` runs that package again and takes `internal/web`'s
result from Go's test cache. Domain HTTP/DB and V2 container integration suites also split out into
`internal/web/{mcpweb,hostsweb,botsweb,workflowsweb,v2web}` so they compile and cache independently in
parallel. Shared test helpers, signed-in server fixtures, and the V2 container rig live in
`internal/web/webtest`, `internal/web/webtest/app`, and `internal/web/webtest/v2rig`; `make lint`
enforces `TestNoBrowserTestsInInternalWeb` and `TestInternalWebTestLOCCap` so browser automation stays
in `browsertest` and `internal/web` does not regrow into a single-threaded compile bottleneck.

The headless Chromium tests of the Bots pages (`TestBotsNextBrowser`, `TestChannelsBrowser`,
`TestBotChatApprovalCardsBrowser`, `TestBotChatSecretSignoffBrowser`) must not depend on machine load. In
their Python drivers, use assertions for visible text, focus or completed requests (`expect`,
`eventually`, `App.until`), then let the layout settle (`drawn`, `still` and `frame_fits` in
`internal/web/browsertest/testdata/browser_help.py`). Reserve `wait_for_timeout` for proving an absence or for an
interval that is being measured, and say which in a comment. When a part fails, its output has the
server's last requests and log lines, and the path of a screenshot of each open page (`PICTURE`), kept in
`.factory-scratch/browser-failures/` with up to 50 earlier ones, or in the directory in
`BROWSER_FAILURES`; if that cannot be written, in a temporary one. A page that never settles fails its part
after 30 s, with what still moved. Two effects of the machine are recognized and printed, which
shows with `-v` or when the part fails. `NETWORK CHANGED`: Chromium dropped a load that the test started
because a network interface came or went, as with every container that starts or ends, and it is done
once more. Every driver in `browsertest` gets that retry from `internal/web/browsertest/testdata/sitecustomize.py`,
without an import, if its file is named `*_browser.py`. For a load that the page itself starts, wrap the
action in `page_navigation(page, target)` from `browser_help.py`: it waits for `target` and reloads once
after that error, without repeating the action. The same hooks print each failed request (`requestfailed`)
and, when a driver fails, the address of each open page (`Page URL`), for contexts made with
`browser.new_context()`. A request that the page starts can be dropped the same way. So a part of
`TestBotsNextBrowser` or `TestChannelsBrowser` that fails after such a change during it runs once more
from the start, on a new server and in new contexts, and its log has the first failure. A part that fails
without a change is not repeated, a second failure stands, and what a context drops while the test has it
offline does not count. The other drivers get no such repeat. `BUSY COMPUTER`: a saved chat took over
500 ms by the clock, and counts only if the page's own processor time, and everything else in `at_once`,
says that the machine was slow and not the page.

The V2 rehearsal (`TestV2Rehearsal` in `internal/web`) is skipped unless
`INTELLIGENCE_V2_REHEARSAL_IMAGE` names a runtime image. With it set, the test runs V2 runs end to
end on this host's Docker: the real image with this checkout's runner, a throwaway bare repository
as origin, a test database and a sidecar gateway. It covers scoped access, a fresh clone, gateway
token renewal, restore, model quota, the gate, the land and every way a run ends, and checks that
this host's own containers, networks, runner configuration and run fence are unchanged.
`INTELLIGENCE_V2_REHEARSAL_BINARY` runs an older runner binary in the containers instead.

The production image build runs no tests. Its `typecheck` stage type-checks the browser scripts and
checks that `internal/web/dist` is what they build; its `build` stage compiles every release binary (the
hosts' four, and the image's own, a copy of one of them). Any of them that fails leaves no image, so
nothing deploys (`TestImageBuildRunsNoTests`, `TestImageBuildCompilesEveryReleaseBinary`). The Go build
cache outlives the build (a BuildKit cache mount, `intelligence-gocache`), so a build recompiles only
what changed.

`make test-docker` is optional. It builds the Dockerfile's `test` stage, which no image is made from:
the whole Go suite on Alpine, where `sha256sum`, `sed`, `grep`, `tar`, `find` and the other tools are
BusyBox's, not GNU's, with the browser script tests (stage `web-test`) and the image build's own two
stages beside it. A test that runs a shell script can pass on a GNU host and fail there. CI runs this
stage once with `--build-arg TEST_SHARD=alpine` and no image to export. The stages
bind-mount the Go toolchain, the module cache and the source, each from a stage of its own (`go`,
`modules`, `source`), rather than copying them. Its throwaway Postgres is tuned like
`scripts/with-test-postgres`'s (data on a tmpfs mount, durability off;
`TestDockerTestStagePostgresIsTunedLikeMakeTest` keeps the two in step) and allocates with jemalloc
(musl's malloc cost it about a third more CPU). `go test` lists the slowest packages before `./...`,
since it starts a package's tests only once every package before it on its command line is built. The
stage prints how much of its tmpfs Postgres used. `make lint`'s
`TestScriptsUnderTestUseNoGNUOnlyOptions` reads every shell script a Go test names (a string
literal that is its path from the test's directory or the repository's top level) and fails on an
option BusyBox rejects; `make preflight`'s `busybox` check flags the same on the lines a branch adds,
with the portable form. A line that only ever runs on a GNU host (a remote installer, a VM) ends
with `# gnu-only: <where it runs>`. The option table (`internal/preflight/busybox_table.go`) lists
the GNU options BusyBox 1.38 rejects, measured against both; `TestBusyBoxRejectsEveryOptionPreflightFlags`
re-checks it wherever the tools are BusyBox, which includes the test stage.

**Base images.** Every `FROM` in a Dockerfile names its image by tag and index digest
(`postgres:18-alpine@sha256:…`), and `TestDockerfilesPinBaseImagesByDigest` fails on one that does
not (a stage name, `scratch`, or a build argument pinned in `deploy/devbox/versions.env` is fine).
A floating tag let upstream change the build with no commit: on 2026-12-08 `postgres:18-alpine`
moved to BusyBox 1.38, which accepts `ls -q` and `cut --output-delimiter`, and the test stage, which
every deploy then ran, failed until the option table was fixed. To bump, run `make base-images`
(`scripts/base-images`): it prints each image's pinned and current upstream digest (the
multi-arch index, so amd64 and arm64 builds both resolve) and the BusyBox version in the pinned and
upstream `postgres:18-alpine`. Put the new digests in the Dockerfile, run
`scripts/base-images drift --pinned` and `make test-docker`, and re-measure the BusyBox option table
in the same commit: drop every option the new BusyBox accepts and update the version its header and
this section name. A digest bump never lands without that table matching. The weekly
`Base image drift` workflow (`.github/workflows/base-image-drift.yml`, also run on demand) runs
`scripts/base-images drift` against the latest upstream images and fails when the table no longer
holds there; it gates no push and no deploy, so a red run is the signal to bump.

**CI** (`.github/workflows/ci.yml`) runs eight jobs in parallel. The four `test` shards and
`docker-test` share the Go suite, including the formal state-machine models on Ubuntu.
`lint` runs gofmt, `go vet`, the repo-wide checks and the strictness wall. `web` runs the type check,
bundle check and browser script tests. `secrets` runs gitleaks. `TestCIRunsEachCheckOnce` checks the
workflow. No ordinary land, push or deploy waits for these jobs. The merge queue's release rules
read only `secrets` (`.intelligence/release.json`).

Tests talk to a fake Paseo daemon (`internal/paseo/paseotest`). Database tests get an isolated
migrated database and read-only role (`internal/dbtest`) on the server in `TEST_DATABASE_URL`,
which `scripts/with-test-postgres` sets when it is empty. By default, `scripts/with-test-postgres`
reuses a warm tmpfs-backed Postgres 18 container based on Debian Bookworm for glibc.
Docker publishes the container (`intelligence-test-pg-warm`) on
`127.0.0.1:15432` so repeated runs skip container startup and keep `TEST_DATABASE_URL` stable for
Go's test cache. Tests connect to the container's address on Docker's bridge network when the host
can reach it, because the published port goes through `docker-proxy`, which makes every query's
round trip 2-3x slower; `INTELLIGENCE_TEST_PG_VIA_PORT=1` uses the published port instead. Set `INTELLIGENCE_TEST_PG_EPHEMERAL=1` for a one-shot throwaway container removed on exit (or
`INTELLIGENCE_TEST_PG_RESET=1` to recreate the warm container when idle, including to switch
from Alpine to Bookworm). Both kinds ask for a fixed address on a Docker network of their own
(`intelligence-test-pg`), so a recreated warm container and the next one-shot container have the
`TEST_DATABASE_URL` of the one before and unchanged database packages stay `(cached)`. When the
address is taken, as by another one-shot container running at the same time, or the network cannot
be made, the container gets an address of its own on Docker's default network.

To limit how much of the host's memory the one-shot Postgres can use,
`INTELLIGENCE_TEST_PG_MEMORY` sets Docker's `--memory` (default `6g`) and
`INTELLIGENCE_TEST_PG_MEMORY_SWAP` sets `--memory-swap` (memory plus swap, default `10g`).
The warm container has no cap. A full suite's own one-shot container (`INTELLIGENCE_TEST_SUITE=1`,
which `scripts/with-test-capacity` sets) has the warm container's disk size, 4, 8 or 12 GB by the host's memory
(`INTELLIGENCE_TEST_PG_TMPFS_SIZE` sets it), 6 GB of memory more than that, and eight times a
container's usual CPU share. On Linux with a user manager the suite itself runs in a scope with ten times
the CPU weight of the user's other work, so that its browser tests, which wait on a clock, pass on a busy host.
For the same reason a local suite runs `internal/web/browsertest` by itself, after every other package
(`scripts/browser-tests-last`). CI spreads its packages over jobs instead.

Without Docker (a V2 run
container, which is never given the host's socket), or with `INTELLIGENCE_TEST_PG_LOCAL=1`, it runs a
private Postgres from the server binaries instead (`initdb` on `PATH`, else
`/usr/lib/postgresql/<major>/bin`, which the runtime image has): its data in its own directory under
`TMPDIR`, TCP on `127.0.0.1` only (port 15432 when free, else another), no Unix socket, the same
settings and password, as a child of the script, and removed with its data when the command ends.
If you point `TEST_DATABASE_URL`
at your own Postgres, give that server `max_connections=2000` as `scripts/with-test-postgres` does
so parallel test binaries and pooled connections never run out ("too many clients").

Every package whose tests use `dbtest` has a `TestMain` that calls `dbtest.RunWithTemplate` (checked
by `make lint`): `dbtest` migrates one shared template database per migration hash (`tmpl_<hash>`)
and reuses a pool of per-hash slot databases (`s_<hash>_<id>`) across tests. Between tests, `dbtest`
closes the ended test's connections (each costs Postgres tens of megabytes) but one in at most four
slots of a test process (made like new, it spares the next test reading the catalog and planning its
queries again; without any, the big packages take twice as long), verifies a
schema/trigger/function/index/role fingerprint, and clears touched tables with
`DELETE` + `setval` on each slot's own reset connection, where `session_replication_role = replica`
skips the FK cascade triggers (dropping and recreating any slot whose DDL, role, or seeded rows
changed; a row that a test adds to a seeded table, such as `settings`, is cleared like any other).
Nothing in a reset is DDL, so the reset connection keeps its cached plans. Before it
makes a database, `dbtest` drops what other migration versions no longer use: each slot no process
holds (under the slot's own lock, so nobody claims it meanwhile), and a version's template and roles
once none of its slots is held. So the warm container never fills up with what other runs left.
The slots in use can still want more than its 4 GB: a full suite holds up to 72 (about 28 MB each),
and each test run beside it one per test at once, on whatever migrations its branch has. So `dbtest`
asks the server how much of its disk is free, and makes a database only while a reserve stays free:
512 MB (an eighth of a smaller disk) for the write-ahead log and temporary files, and 10 MB for each
slot there is, since they grow while tests use them. It looks and takes the room in one step, one
process at a time on the server: it leaves a promise there (an advisory lock) that counts as a whole
database for the others until its own is on the disk. Without that room, or when Postgres says its
disk is full (SQLSTATE 53100), it drops every slot nobody holds, of its own version too, and
otherwise the test waits: for a slot another test of its process gives back, or for another run to
end. A process's waiting tests take turns to look for room. A process without any slot needs only
half the reserve, as does a test that has waited a minute, so each one gets on. After five minutes
the test fails and says how much was free. Checkouts older than this do not wait, and can still fill
the disk.

Repo-wide file walks (hygiene scans, tracked/outgoing agent-output checks, doc-comment checks,
server clock-formatting checks, and `dbtest`'s template/parallel checks) live behind the `lint`
build tag so editing one package does not bust unrelated packages in `go test ./...`. `make test`
and CI run them via `make lint` (`LINT_TESTS`), and the Dockerfile's test stage runs
`go test -tags=lint -count=1 ./...`. `make test` skips `make lint`, the
type check and gofmt + `go vet` when their inputs' bytes match a run that passed
(`scripts/skip-unchanged`, keyed in the Git directory); `make test-full` and CI always run them.
gofmt reads the Go files that key that skip, the ones Git tracks or would add
(`scripts/gofmt-check`), so a leftover file in an ignored folder such as `.factory-scratch/` fails
nothing; where the source has no `.git`, it reads the whole folder.
On hosts with at least eight CPUs, but for those with little memory for them (Test capacity),
`make test-full` splits the web package into two
processes under the same lease. They share the original parallel-test budget.
Use `make test-full WEB_GROUPS=1` for a single process. For one group, use
`make test-pkg PKG=./internal/web` with `GOFLAGS='-run=^Test[A-L]'` or
`GOFLAGS='-skip=^Test[A-L]'`. The ordinary cached run stays in one process.
Tests keep their scratch in `t.TempDir()`: one that writes under the repository's `.factory-scratch/`
changes a directory other tests' cache entries recorded, so they would re-run every time.

`make lint-go` is the Go strictness wall, which `make lint`, `make preflight` and CI run. It runs
golangci-lint v2 with `errcheck`, `exhaustive`, `govet`, `ineffassign`, `staticcheck` (every check
but the quick fixes) and `unused` (`.golangci.yml`), then nilaway, Uber's nil-dereference checker,
through `go vet -vettool` on this module's non-test code. Both are pinned in `tools/go.mod`.
`Dockerfile.runner` bakes both binaries from `tools/go.mod` and `tools/go.sum`, and `scripts/lint-tool`
uses a prebuilt binary on `PATH` whenever its embedded Go toolchain, module version and dependencies
match `tools/go.mod` (tested by `TestLintGoUsesVersionMatchedPrebuiltBinaries` in `internal/testcapacity`);
otherwise `make lint-go` falls back to `go tool -modfile=tools/go.mod`, so no host needs them
installed. A finding fails the build. Fix it; where the code is right and the analyzer cannot see
why, say so on the line (`//nolint:staticcheck // ST1005: Gmail is a name`, `//exhaustive:ignore`
under a comment giving the reason). nilaway has no line-level ignore: restate the code so the guard
is explicit. Bump a tool with `go get -modfile=tools/go.mod -tool <module>@<version>`. Warm, the
wall takes about 2 seconds on a 24-core host; after an exported change in a central package,
about 15; cold (empty caches, as on a fresh runner), about 35.

`make lint-go` and `go vet` run with `-trimpath` and the tests' compiler flags (`LINT_GOFLAGS` in the
`Makefile`). Every V2 gate and land checks out a new folder, and without `-trimpath` Go's build cache
keys a package by its folder, so each lint there compiled the whole repository and ran nilaway on it again.
`.intelligence/environment.yaml` tracks `go.mod`, `go.sum`, `bun.lock`, `tools/go.mod`,
`tools/go.sum` and `.golangci.yml` as setup `inputs`, and warms `GOCACHE` (`$HOME/.cache/go-build`)
and `GOLANGCI_LINT_CACHE` (`$HOME/.cache/golangci-lint`) with `make lint-go` during setup so saved
setups carry them into new runs. In a V2 container (4 CPUs, 8 GiB RAM), a completely cold setup
takes about 6 to 7 minutes once to populate the saved setup, and a new run restored from it (or a
gate/land in a new folder) runs `make lint-go` in about 10 seconds instead of 8 to 11 minutes.
After a change, only the changed packages and those that depend on them are checked again, wherever the
first lint of it runs: an exported change in `internal/workflow` took about 4 minutes there. Run lint
through `make`: a bare `go vet` or `golangci-lint` has other flags and fills the cache a second time.
Go replays a cached `go vet` or nilaway finding with the path of the folder it was first found in, which
may be a gate's that is gone: the file is the same one in yours.
`TestLintReusesTheBuildCacheInANewFolder` (`internal/testcapacity`) keeps this.

CI's `test` and `lint` jobs each keep Go's build cache, golangci-lint's and the modules between runs.
Every two days the first green run on `main` saves a new entry from the newest before it, without what
that one's run no longer used; every other run, a pull request's too, only reads. An entry is about
0.25 GB for `test` and 0.55 GB for `lint`, and GitHub drops one 7 days after its last use, so the at
most 5 of each take about 4 GB of the repository's 10. Test results never come from the cache
(`-count=1`). `TestCICachesFollowMainAndStaySmall` keeps the rules.

Every test in database packages starts with `t.Parallel()`, since each has its own database slot;
`TestEveryDatabasePackageTestRunsInParallel` (in `internal/dbtest`, run by `make lint`) fails on one
that does not, unless a line of its doc comment starts with "Not parallel:" and says why. Parallel
tests must not write into shared fixtures such as `sampleReport` or `workflow.Starting`: copy them,
and decode JSON into a new value, not a copy that shares their slices.

### Type-checking and bundling the browser scripts

```sh
make typecheck            # TypeScript 7 checks internal/web/ts/*.ts (strict) and remaining internal/web/*.js
make typecheck-baseline   # shrink the baseline after fixing baselined errors
make build-web            # bundle internal/web/ts/*.ts -> internal/web/dist/*.js (unminified IIFE),
                          # after installing node_modules when it is missing or old,
                          # and the React app ts/bots_next.tsx and .css -> dist/bots_next.js, .css (minified)
make check-web-dist       # fail if committed internal/web/dist/ differs from a fresh build
make test-web             # run browser script behaviour tests under Bun + happy-dom
```

The migrated browser scripts (`attachments`, `hostalerts`, `localtime`, `logins`, `nav`,
`pageload`, `pwa`, `submitkeys`, `whatsnew`, `workflow_dag`, plus shared modules under
`internal/web/ts/lib/` and `internal/web/ts/workflow_dag/`) live in `internal/web/ts/` and are bundled with Bun
(`scripts/build-web.mjs`, `--target=browser --format=iife`, minification off so source-text tests
keep passing) into committed `internal/web/dist/*.js` files with the same served names. The
remaining scripts in `internal/web/*.js` are still plain JavaScript served as written. A `ts/<app>.tsx`
is a React app (today `bots_next`): it is bundled with React's production build and minified, and its
`ts/<app>.css` is compiled by Tailwind (its JavaScript `compile()`, no second build tool) with the
class names its `.tsx` files use. Tailwind's reset is left out and every utility is nested under the
app's own root element, so its styles reach nothing else. Committed
`dist/` bundles keep `go build`, `go run` and the Docker `build` stage working with no Bun;
`TestWebDistMatchesTS`, CI (`make check-web-dist`) and the Docker `typecheck` stage fail if `dist/`
drifts from `ts/`.

**One Bun.** Another version's bundler names variables differently, so every build, type check and
browser script test runs `scripts/bun`, which is the version `.bun-version` names and no other. When
the machine's own Bun is that version, it is used. When it is not, or there is none, `scripts/bun`
fetches the release once into the user's cache folder (`$XDG_CACHE_HOME` or `~/.cache`,
`intelligence/bun/<version>-<platform>/`), checks it against `scripts/bun.sha256` and uses it from
there; the machine's own is never changed. With no network, a wrong checksum or no release for the
platform it stops (exit 4) and says why. CI's `setup-bun` reads `.bun-version` too, and
`TestBunPinIsTheSameEverywhere` fails when the Dockerfile's `oven/bun` image or the checksums are of
another version. `build-web.mjs` run under another Bun by hand refuses (exit 3).

TypeScript 7 (`tsc`, the native Go compiler) checks `internal/web/ts/**/*.ts` and `.tsx` under
`tsconfig.strict.json` (`strict`, `noUncheckedIndexedAccess`, `noImplicitOverride`,
`moduleDetection: "force"`, no baseline: any error fails `make typecheck`). For the remaining plain
JS files, `tsconfig.json` covers the page scripts with the DOM library and `tsconfig.sw.json`
covers the service worker (`sw.js`) with the web worker library. `internal/web/types/globals.d.ts`
declares the globals the scripts share through `window` (`dictation`, `modelGroups`,
`localTime`, `imageAttachments`).

The errors that remain in the unmigrated `.js` files are listed in `internal/web/typecheck-baseline.json`, keyed by file, code
and message without line numbers. `make typecheck` (`scripts/typecheck.mjs`) fails on an error
that is not in the baseline. It also fails when a baselined error is gone, until
`make typecheck-baseline` removes it, so the count only shrinks; `--update` refuses to add
errors. Fix new errors with types, not by growing the baseline.

Browser script behaviour tests are `internal/web/ts/*.test.ts`, run by `bun test` against
[happy-dom](https://github.com/capricorn86/happy-dom) pages (`internal/web/ts/testutil/`). They
load the committed `dist/` bundles, the `.ts` sources or the remaining `.js` files. The page
templates hold no inline scripts, so no test reads a script out of a template.
Run it from the repo root: `bunfig.toml` there loads React DOM with a page present before any test file,
so the tests pass in whatever order the files run.
The Go tests that cover the same behaviour call them with `runBunTest`, which skips only when
`INTELLIGENCE_NO_BUN` is set. The Dockerfile's test stage sets it, needs no Bun or Node, and takes
them from its `web-test` stage. The image build does not run them. No Go test evaluates a browser
script under Node; `internal/hygiene` fails if one does. (The opt-in Playwright checks, run only
when a script such as `WORKFLOW_MAP_SCRIPT` is set, still drive a real browser through Node.)

`make typecheck`, `make build-web`, `make check-web-dist` and `make test-web` install the toolchain first
(`scripts/bun install --frozen-lockfile --ignore-scripts` into the git-ignored `node_modules/`) when it
is missing or old. `make test` and `make test-full` install it once before either `test-go` or
`test-checks` starts. CI and the image build always type-check: CI in its `web` job, and the image
build in a `typecheck` stage that the image needs, so a type error fails the build and nothing
deploys.

**Supply chain.** The repository is public, so the toolchain is pinned end to end:

- `package.json` has exact dependencies: `typescript`, `happy-dom`, `tailwindcss` and the React
  types to build and test with, and `react` and `react-dom`, the only npm code served to browsers
  (inside `dist/bots_next.js`, on the Bots pages alone).
- `bun.lock` pins them, and TypeScript's platform binary packages, by version and sha512
  integrity hash. `--frozen-lockfile` fails instead of resolving anything new, and
  `--ignore-scripts` runs no package install scripts.
- The image build uses the `oven/bun` Alpine image pinned by digest. CI installs `.bun-version`'s Bun with
  `oven-sh/setup-bun`, a third-party action pinned by commit SHA (v2.2.0), not by tag. A Bun that
  `scripts/bun` fetches must have the SHA-256 in `scripts/bun.sha256`.
- To upgrade a package, change the exact version, run `scripts/bun install`, and review the `bun.lock`
  diff (new packages and hashes). To upgrade Bun, change `.bun-version`, the checksums (from the
  release's `SHASUMS256.txt`) and the Dockerfile's image and digest, then run `make build-web`. Bump a
  digest or SHA only to a release you have looked up.

### Public repository

This repository is public. Three gates keep private details out of it:

- `internal/hygiene` (in `make test-static`, `make test` and CI) fails on any file that holds a
  private or tailnet address, a tailnet name, a home-directory path, an email outside `example.com`,
  a private key or a token. Tests use `192.0.2.0/24`, `/home/someone` and `someone@example.com`.
- `internal/hygiene` also fails when Git tracks agent output or data: anything under `work/`,
  `scratch/`, `.factory-scratch/` or `.factory-evidence/`, or a CSV, TSV, spreadsheet, Parquet,
  DuckDB, SQLite or JSON Lines file. Reports and their data are delivered privately, never committed
  here. It also fails when a commit not yet on `origin/main`, a merge included, adds such a file, even if a later
  commit deletes it, since the push would publish it. It needs `.git`, so it runs in `make test-static`,
  `make test` and CI. The Dockerfile's test stage has no `.git`. The outgoing check needs an
  `origin/main` ref.
- CI runs gitleaks over every commit on every push and pull request.

On GitHub, `main` cannot be force-pushed or deleted, secret scanning with push protection is on,
workflows get a read-only token and no secrets, and pull requests from outside contributors need
approval before CI runs.

### Preflight

```sh
make preflight   # the mechanical checks, on origin/main..HEAD and the working tree, then make lint
make hooks       # run its private check as this worktree's commit hooks
```

`make preflight` (`scripts/preflight`, `cmd/preflight`, `internal/preflight`) finds the problems a
review gate would otherwise send back. Each one prints the file (and line, and commit), the reason
and the fix. It exits 1 when any check fails, and 2 when it cannot run, for example with no
`origin/main` (run `git fetch origin main`).

It first fetches `origin main` (15 seconds at most, never prompting; `-fetch=false` skips it), since
a migration goes out of order only against one that landed after the branch last fetched. When the
fetch fails, it says why and how old the local `origin/main` is (`WARN base`), and compares with
that ref. The commit hooks never fetch.

- **private**: every line an outgoing commit adds, every outgoing commit message, and every
  uncommitted or untracked file, against `internal/hygiene`'s rules, plus private strings: this
  host's own name; every host in its account, by fleet name and machine hostname (and that
  hostname's first label), which the server sends in each stream's hello and the host client
  writes to `~/.config/intelligence/fleet-hosts`, so a host that has connected needs no setup
  (a host name under four characters, or a machine's default such as `localhost` or `ubuntu`,
  would flag ordinary words, so it is skipped); the account's recent run, proposal and session
  ids and its private repositories, from `recent-ids` and `private-repos` beside it (below); a
  date and time from the last 30 days in a message or comment; and each line of
  `~/.config/intelligence/private-strings` (or the file `PREFLIGHT_PRIVATE_STRINGS` names), a
  person's own, which nothing writes. These files stay outside the repository. A merge counts only lines neither parent had, so lines merged from `main` are not
  flagged again. It also flags agent output or data files that an outgoing commit adds.
  A line that a later commit removes is still published by the push, so the fix is to rewrite the
  commit.
- **whats-new**: a change to a page template, style sheet, browser script or the manifest under
  `internal/web/` (not tests, fixtures, type declarations or `dist/`) adds a new entry,
  `internal/whatsnew/entries/<id>.json` (one added to the older `entries.json` counts too), and
  every file in that folder is a good entry (What's New, above). A fix, refactor or internal
  change says so with a `What's-New: none` line in a commit message.
- **migrations**: each new migration in `internal/db/migrations/` has a well-formed timestamped
  name and sorts after the newest one on `origin/main`, which production has already applied. The
  branch renames or deletes no migration that is on `origin/main` (one main added since the branch
  began is not missing, only not merged yet). The fix for one ordered too early is a
  `git mv` to the current UTC time, which is safe because it has not landed.
  The version before it must also be able to serve while it runs (see [State](architecture.md#state-and-the-read-only-sql-contract)): one that breaks
  that version, or locks a large table for long, needs a `-- deploy: restart (why)` or
  `-- deploy: overlap (why)` line. One that makes or drops a table, a view, a column, a function or a trigger
  needs a `-- schema-growth:` line (the same section).
- **bundle** rejects tracked generated files in `internal/web/dist/`. When `internal/web/ts/`,
  `scripts/build-web.mjs`, `.bun-version`, `package.json` or `bun.lock` changes, `make preflight-bundle`
  installs the pinned dependencies if needed and runs `scripts/bun scripts/build-web.mjs --dry-run`.
  This works in a fresh checkout without writing the bundles. A missing Bun or failed build blocks the check.
- **busybox**: the lines the branch adds (committed, uncommitted or in a new file) to a shell
  script that a Go test names use no GNU-only option that BusyBox, the Dockerfile's test stage's
  toolset, rejects: `sha256sum -c --quiet`, `grep -P`, `sed -z`, `xargs -d`, `find -printf`,
  `tar --sort` and the rest of `internal/preflight/busybox_table.go`, and `date -d` with a relative
  time. Each problem names the test that runs the script and the portable form (for `--quiet`,
  `sha256sum -c FILE >/dev/null`). A line that only ever runs on a GNU host ends with
  `# gnu-only: <where it runs>`. `docker build --target test .` (`make test-docker`) runs the stage.

`.githooks/pre-commit` and `.githooks/commit-msg` run the private check on the staged changes and
on the message, so a private string never enters history. Concluding a merge checks only the
lines that neither side had. When a host makes a workflow run's worktree of a repository that
ships `.githooks`, it sets that worktree's own `core.hooksPath` to it (`extensions.worktreeConfig`,
`git config --worktree`), so the main checkout and other worktrees keep their own hooks.

Every public repository a workflow worktree is made for gets the host's own commit hooks too, so
what the Public repo check gate would send back is refused at commit time, in repositories that
ship no hooks of their own as well:

- **Which repositories.** The host asks GitHub, signed out, whether a worktree's origin is public
  (a private repository is not found). A private repository, one not on GitHub, or one GitHub did
  not answer for keeps its own hooks as before. The host keeps each answer for 12 hours and
  reports it with its projects, so `host_repositories.visibility` says which are private.
- **What they refuse.** `intelligence commit-check` checks the staged lines and the message for the
  account's own data, never a committed list: the ids of its runs and proposals of the last 30 days
  (any prefix of 8 hex digits or more, dashed or not, in a branch name too),
  and the worktree's own run (`intelligence.run` in its config); the names of the private
  repositories its hosts report (owner/name, or the name alone unless the repository as published
  already holds it as a word in a text file: the base for preflight, HEAD for a hook); its hosts'
  names, and a hyphenated host's first label of 3 characters or more (for `quokka-dev`, `quokka` as
  a word and `quokka-` prefixes such as `quokka-hash`) unless the repository as published already
  holds that word; the names in its secret catalog, never their values: each `--secret` ask's and
  launch secret's name, each proposal's secret slot's and each secret broker entry's
  (`audit` rows of `object_kind` `secret`), a `<group>/<NAME>` pair always and a bare name (one word, 4
  characters or more) unless the repository as published already holds it; and, in a message or
  comment, a date and time from the last 30 days, a production timestamp. A private repository's name the published repository holds as a word is
  still refused where it is used as a reference: in backticks, joined to a path (`<repo>/docs`), or
  followed by a path (`<repo> work/`), a section mark (`<repo> §2`) or a number (`<repo> 03`). The
  branch names in git's own merge subject (`Merge branch 'main' into wf-…`) are not checked, since
  a workflow branch's name holds its run's id; the rest of a merge message is. The server sends the
  ids, repositories and secret names in each stream's hello, and again within a minute when they
  change; the host client writes them to `~/.config/intelligence/recent-ids`, `private-repos` and
  `secret-names`, beside `fleet-hosts`. Preflight reads the same files, so `make preflight` checks
  them too.
- **What to write instead.** Each refusal names the line and the placeholder: "a run", "a
  proposal", "a session", "a private repo", "a host", "a secret" (or a placeholder such as
  `example/API_KEY`), or a made-up time such as 2024-01-02T03:04:05Z in a test.
- **How.** The hooks are scripts in `~/.config/intelligence/commit-hooks`, the worktree's
  `core.hooksPath`. Each runs the check, then the repository's own hook of the same name, from its
  `.githooks` if it ships them, else from its hooks directory. They do not apply this repository's
  hygiene rules to other repositories; `.githooks` still does here.

The hooks are a first layer: the workflow's Public repo check gate still reviews every outgoing
commit before it lands.

`intelligence workflow next` and `skip` run the worktree's `scripts/preflight`, if its repository
has one, and send the result with the move. A run whose preflight failed does not enter its
first gate: the move is refused (409) with the output, so the problems go back to the step that
made the change before any model review starts. Moves into later steps carry the result but do
not wait on it, and a move without one, from an older CLI or a repository with no preflight,
goes ahead as before.


## Test capacity

One full test suite runs at a time on a host, and the run that is next to land goes first.
`make test`, `make test-full` and `make test-docker` take the lock themselves
(`scripts/with-test-capacity`, `internal/testcapacity`), for the whole suite, `go vet`, `make lint`
and Postgres included, so nobody has to remember a `flock` and nobody should add one.

- **What takes the full-suite lock.** Everything run through `scripts/with-test-capacity <command>`
  or `scripts/with-test-postgres <command>`, unless it says `--package`. A suite run against an
  existing database (`TEST_DATABASE_URL`) and a custom one
  (`scripts/with-test-capacity go test -timeout=30m ./...`) take it the same way.
- **What shares the two lighter slots.** `make test-host` runs selected packages one at a time
  in one slot, even when the diff is unknown. Other commands that take one slot include
  `make test-pkg PKG=./internal/web`
  (against the shared warm Postgres, or a one-shot container with `INTELLIGENCE_TEST_PG_EPHEMERAL=1`),
  `make whatsnew-shot` and `scripts/with-test-capacity --package <command>`.
  A command that names every package (`./...`) is a full suite whatever it says. A running
  suite takes one of the two slots, so a host runs one suite and one package, or two packages, never
  three heavy commands: `make test` bounds its concurrency and Go heap (`GOGC=50 GOMEMLIMIT=384MiB`,
  up to `-p 12 -parallel 16`, or less, below) for two at once. The heap limits are for the test programs: `-toolexec='env -u GOGC
  -u GOMEMLIMIT'` takes them off the compiler, which would spend four times the CPU on `internal/web`.
  A suite that has the lock and lacks a slot gets the next one,
  ahead of the packages in line. Narrow tests with `-run` can run directly.
- **Many CPUs, little memory.** On a machine with at least 24 CPUs and less than 1.5 GiB of RAM for
  each (24 CPUs and 23 GiB, say), a suite leaves CPU for everything else. Every Go program that
  `scripts/with-test-capacity` starts, the compiler, linters and test programs included, gets
  `GOMAXPROCS=4`. The Makefile runs `-p 4 -parallel 8`; a custom `go test ./...` gets 4 of each, Go's
  defaults for that `GOMAXPROCS`. `make test-docker` passes the limit into the build. `-p` alone is
  not enough: each test program and compiler otherwise starts a thread for every CPU. Pinning the
  suite to fewer CPUs is no substitute: as many threads then wait for those CPUs, and waiting
  threads are what CPU pressure measures. Postgres and Chromium have no limit of their own;
  they get less to do, because fewer tests run at once. `scripts/test-cpus` holds the rule and prints
  the limit, or nothing where there is none: every other machine, and CI, keeps its full speed.
  Your own `GOMAXPROCS`, or `make test GO_TEST_P=6 GO_TEST_PARALLEL=12`, wins. A direct `go test` or
  `docker build` does not get the limit.
  Memory is short there too. The checks (type check, `gofmt`, `go vet`, `make lint`) start once the
  suite has passed, not beside it, and `internal/web` runs as one process, not two with a heap each
  (`TEST_JOBS=2` and `WEB_GROUPS=2` on make's command line bring both back). When the system's temporary
  directory is in memory (tmpfs or ramfs) and `GOTMPDIR` is not set, Go's temporary files, gigabytes
  for a suite, go to a private `igt-*` directory on disk. The wrapper prefers `/var/tmp` and tries
  `$XDG_CACHE_HOME` or `~/.cache` if `/var/tmp` is in memory, mounted `noexec` or unwritable.
  Go runs test binaries under `GOTMPDIR`, and `t.TempDir()` also uses it.
  Keeping the path short leaves room for the test name and socket filename
  within Linux's 107-byte Unix socket path limit. If the fallback is too long, set `GOTMPDIR`
  to a short, writable directory on a disk that allows execution.
  The wrapper prints the directory it creates and removes it on exit, SIGINT or SIGTERM before
  the next suite starts. After a SIGKILL, the next run that needs a directory checks both locations
  for the current user's private directories over a day old. It removes `igt-*` directories only
  when they contain the wrapper's `.intelligence-gotmp` marker. In the cache it also removes
  legacy directories named `intelligence-gotmp-` followed by the digits Go generated.
- **One area's usual loop.** For a change in `internal/web` or `internal/bot`, run one pattern with
  `GOFLAGS='-run=^TestSchedule' make test-pkg PKG=./internal/web`,
  or give a direct `go test` the same `-gcflags` (`GO_TEST_FLAGS` in the Makefile).
- **One package's budget.** `make test-pkg` sets `-p 2`. The package wrapper appends `-p=2`
  to `GOFLAGS` so each `go test` runs at most two test programs at once by default, even
  inside a script. Keep any explicit `-p` at two or less, since command-line flags override
  `GOFLAGS`. This leaves `-parallel` (tests within one program) alone.

  On Linux with a systemd user manager, `busctl` and delegated cgroup v2 memory control,
  the command and all its children share **7 GiB of RAM and no swap**. A Go heap target alone
  misses child processes such as browsers. A package that exceeds the limit stops as
  a group and the wrapper reports why. When a larger test needs room and the host has it,
  set a positive whole number of MiB, for example
  `INTELLIGENCE_TEST_PACKAGE_MIB=8192 make test-pkg PKG=./internal/web`.

  The scripts use `go run` to start the wrapper. Go needs a writable temporary
  directory (`GOTMPDIR` if set, otherwise `TMPDIR` or the system default).
  Tests may need their own temporary space too.

  The shared warm Postgres and one-shot Docker containers run outside this process tree.
  For a capped job a separate shell owns the one-shot container from creation through
  `docker stop`. A local Postgres shares the limit, and the supervisor owns its private
  data directory under `TMPDIR`. If the wrapper cannot create that directory,
  it keeps the memory limit and refuses local Postgres setup. Docker needs no
  such directory.
  Cleanup finishes before the slot is released, even if the job is
  killed at the limit or interrupted. Nested scripts share the outer
  lease and budget. Without a usable user scope and kernel support (including Macs and
  ordinary containers), the command still runs under the slot lease without a memory cap.
- **The line.** Suites go in the order they came. While one waits it prints who runs now, who is ahead
  and why, again whenever that changes; `make test-line` (`scripts/with-test-capacity --status`)
  prints the line at any time. Each command keeps a ticket in the lock directory, locked for as long
  as it lives, so a dead one's counts for nothing. It never stops a suite that runs.
- **The landing run goes first.** Its suite runs before every waiting one, and again when it failed
  and runs again: it keeps its place, not the lock, so an idle host never waits for it. Which run is
  landing comes from the server, not from the command: the server gives each repository's landing
  place to one run (`landing_places`; `internal/workflow/landing_place.go`), one at its land step,
  whose sign-off stands and is not held for another run, that runs and waits for nothing. A run
  without a standing approval never gets it, also one whose workflow has no sign-off or skipped it. Of
  several, it is the one that most of the others say they wait on, then the one approved first. The
  place is over when the run reports its push (`landed`) or an automatic release has pushed its
  change (`land_landed`), when the run leaves the land step, is held, has no
  standing approval any more, says it waits on another run (`status --waiting-on <run id>`), fails,
  is canceled or finishes, or stalls; and it runs out by itself 45 minutes after the run's last move
  or status report, so a landing run that dies holds nobody up. The command reads
  `landing_place_directories` with `intelligence sql` and puts first the suite that runs in the
  landing run's own checkout, which no other run's does.
  It asks when several suites wait, every 10 seconds, and adds what the server said to its ticket.
  Every waiting command orders the line by the newest answer in any ticket, not by its own, so they
  agree on who is next even when only some of them can ask.
- **Without the server** (no answer in 5 seconds, no `intelligence` command, an older server, CI)
  for every command in the line, suites run in the plain order they came, and the line says why. The
  last answer stands for 5 minutes while a command that has it is in the line, since a deploy
  restarts the server.
- **The changeover.** Agents used to wrap suites by hand in `flock /tmp/<host>-full-suite.lock`. A
  suite takes that lock too (`INTELLIGENCE_TEST_LEGACY_LOCK` names another, `off` none), so a
  checkout without this command and one with it exclude each other. Inside such a wrapper the
  command sees that the wrapper around it holds the old lock, by the descriptor it inherited or, on Linux,
  by the lock's holder being its ancestor, and does not wait for itself; it says to leave the
  wrapper out. A suite still wrapped by hand has its turn from the old lock, in that lock's order:
  the landing run cannot pass it. An old checkout's `make test` with no wrapper takes only a slot, as before.

The locks are standard-library Go advisory file locks (`flock`) in `/var/lock`, shared across users
and worktrees: `intelligence-full-suite.lock` and the slots `intelligence-heavy-test-0.lock` and
`-1.lock`. Existing files open without `O_CREATE`, so Linux `protected_regular` does not reject
another user's lease in the shared sticky directory. Missing files use exclusive creation and
readable permissions. The command prints **test capacity acquired** when it starts and, when it ends,
how long it waited apart from how long it ran (`waited 3m20s for test capacity, then ran for 1m5.2s`);
the run includes starting Postgres and compiling. The wrapper and
its suite inherit the lock descriptors, so a killed wrapper frees the lock only when its test
processes are gone. Lock files must not be deleted while suites run. These local process leases are
independent of workflow admission and application state. They supplement the existing CPU, memory
and load admission limits; they do not alter those thresholds, FIFO reservations or startup retry
limits, and do not start an admission-waiting run. The queue does read who waits in the line: those
runs keep room for one peak between them (The run queue, above). Test subprocesses inherit the agent environment,
so normal host resource reports still charge their work to that agent and admission continues to
observe that load.

Every checkout must use this entry point to participate. Direct unwrapped `go test` calls and
container builds with separate filesystems cannot share a host-local lock. For another operating
system or container, provision one shared, readable lock directory and set
`INTELLIGENCE_TEST_CAPACITY_DIR` consistently for every runner, mounting it into containers if
needed. The directory must already exist. Inside a V2 run container (`INTELLIGENCE_RUNNER_IO` set),
whose root is read-only and whose own CPU and memory limits bound its suites, the leases default to
the container's temp directory, and there is no old lock. `INTELLIGENCE_TEST_CAPACITY_HELD` is an
internal marker for nested entry points, which share the lease around them; do not set it yourself.

