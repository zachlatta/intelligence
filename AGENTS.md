# Agent instructions

Read `README.md` first (it links to the per-subsystem docs under `docs/`).

## Documentation (anti-magnet rule)

- **Do NOT edit `README.md` or `AGENTS.md` on routine changes.** Both are shared-file magnets that
  create merge conflicts across parallel runs. Update the relevant per-subsystem file under
  `docs/<topic>.md` instead (see the table of contents in `README.md`).
- Only edit `README.md` when adding a new top-level subsystem doc or changing the overview, and
  only edit `AGENTS.md` when repo-wide agent rules themselves change.

## Code

- Go, test-first: write the failing test, watch it fail, then make the change.
- Before every commit, pass `make preflight` and the tests of what you changed. Changes under
  `internal/web` or `internal/bot` need the browser tests in `internal/web` and all of
  `internal/web/browsertest`; changes under `internal/runner` need its real Docker tests. `make
  test-host` picks those by your diff, and `make test-static` type-checks, vets and runs the repo-wide
  checks.
- Before a push, test the diff on the newest `main`. Fetch and integrate it, then record the
  base, resulting tree and passing `make test-affected`, `make test-host` and `make test-static`.
  Fetch again before push or handoff. If `main` advanced after review, repeat on the new base.
  Stop on failure. The declared land checks are `scripts/preflight -fetch=false` and `make lint-go`.
  Their pass alone says nothing about these additional tests.
- In V1 verify before `intelligence workflow land` can hand the change to the merge queue.
  If it permits a direct push, verify the rebased HEAD before pushing.
  Use `intelligence workflow checks --test 'make test-affected'` for the affected run.
  In V2 leave the reviewed HEAD untouched and test a changed base in a detached worktree
  before submitting. The service can rebase again after submission. Compare the landed
  base and tree with the record and report and test any mismatch immediately
  ([landing procedure](docs/development.md#testing-the-integrated-change)).
  GitHub runs the only routine full suite after the push. Keep the reviews, verify the deploy
  and be ready to revert immediately. A V2 container without Docker uses
  local Postgres and cannot run the runner's Docker tests: use V1 for runner changes.
- `intelligence workflow land` runs the public preflight script on the outgoing range. A private string there
  stops the push.
- For an optional full native run, use `make test` (typecheck, gofmt, `go vet ./...`, `make lint` with its golangci-lint and nilaway
  wall `make lint-go`, and `go test ./...` against the warm tmpfs Postgres container, or a
  one-shot container with `INTELLIGENCE_TEST_PG_EPHEMERAL=1`). Use `make test-full` for an uncached `-count=1` run.
  A full suite's one-shot container sizes its disk and memory by the host. One package's is capped at
  `INTELLIGENCE_TEST_PG_MEMORY` (default `6g`) and `INTELLIGENCE_TEST_PG_MEMORY_SWAP` (memory plus swap,
  default `10g`). The warm container has no cap.
- One full suite runs at a time on a host. `make test`, `make test-full` and `make test-docker` take
  the host's full-suite lock themselves, with or without `TEST_DATABASE_URL`: never wrap them in a
  `flock`, and never set `INTELLIGENCE_TEST_CAPACITY_HELD`. For a custom full suite, use
  `scripts/with-test-capacity go test -timeout=30m ./...`. Do not run an unwrapped full
  `go test ./...`.
- The run that Intelligence says is next to land goes first; everyone else keeps the order they came
  in. The waiting command prints who runs, who is ahead and why: report that, not a guess, and do not
  stop and start it again, which loses your place. `make test-line` prints the line at any time.
- Keep package tests at `-p 2` or lower. On Linux with delegated systemd user scopes, the
  package command and its children share 7 GiB with swap disabled. If it hits the limit, narrow
  the run or, after checking available memory, set `INTELLIGENCE_TEST_PACKAGE_MIB` for that
  command (README, Test capacity).
- One package's tests need only one of the host's two lighter slots: `make test-pkg
  PKG=./internal/whatsnew` (the shared warm Postgres, or ephemeral with
  `INTELLIGENCE_TEST_PG_EPHEMERAL=1`), or `scripts/with-test-capacity --package go test ...`. The whole
  web package and `internal/web/browsertest` are heavy: run them that way. Narrow package tests with
  `-run` can run directly while iterating. Do not run 10–20x repeat loops over a whole package to
  check for flakes: run `-run='^TestName$' -count=3` on the changed test instead.
- Run `make preflight` before you hand off (end a step, ask for review, push), and fix everything it
  reports: private strings in any outgoing commit, a missing What's New entry (or any edit to the
  frozen legacy `internal/whatsnew/entries.json`), a migration ordered before ones on
  `origin/main`, a tracked generated file under `internal/web/dist/` or a broken browser bundle
  build, a GNU-only option added to a shell script a test runs, then any `make lint-go` finding. It
  takes seconds. Each problem names the file, the reason and the fix. A run's first gate runs its
  mechanical checks too (`intelligence workflow next`) and sends back what fails before any model
  review. Workflow worktrees run its private check as a commit hook (`.githooks`); elsewhere,
  `make hooks` installs it.
- `internal/web/dist/` is **not committed** (git-ignored except `.gitignore`) and is built on demand
  from `internal/web/ts/` by `make build-web` (`scripts/bun scripts/build-web.mjs`). The `Makefile`
  Go targets (`build`, `test`, `test-static`, `test-host`, `test-affected`, `test-pkg`, `lint`,
  `preflight`, `run`) automatically ensure `internal/web/dist/` is built before invoking Go.
- `make test-affected` includes repository checks, changed packages and affected importers.
  Migrations select database users. Only shared Go module, workspace and test harness inputs
  select `./...`. A broken or empty selection stops the run. See [selection rules](docs/development.md#diff-tests).
- Keep `main` deployable: every push to `main` deploys to production.
- The production image build runs no tests. It type-checks, checks `internal/web/dist` and compiles
  every release binary; any of those failing means nothing deploys. CI is for information: no push,
  land or deploy waits for it.
- `make test-docker` (optional) runs the suite on Alpine, where `sha256sum`, `sed`, `grep`, `tar`,
  `find` and the rest are BusyBox's, not GNU's. In a script a test runs, use only options GNU and
  BusyBox both take (`make preflight` and `make lint` flag the others, with the portable form); end a
  line that only ever runs on a GNU host with `# gnu-only: <where it runs>`.
- Run Bun as `scripts/bun`, never `bun`: it is the version `.bun-version` names, fetched when the
  machine's own is another. The `make` targets do.
- Prefer the standard library. Add a dependency only when it clearly earns its place.
- Do all work in the repo, never in `/tmp`. Transient scratch goes in `.factory-scratch/` (git-ignored).

## API first

Build the app API-first, as it is built test-first:

- **Reads are SQL.** Anything a page or a client needs to know is readable with read-only SQL
  (`/api/sql`). A new thing to read is a table, view or column, not a new read endpoint.
- **Writes are API calls.** Every change goes through a JSON route under `/api/`, written and tested
  before any page uses it. The web interface makes its changes by calling those routes from the
  browser, and has no write path of its own (no form posts to page routes).

## The read-only SQL contract

All app state is readable with a read-only SQL query (`/api/sql`). So:

- State lives in Postgres, in tables or views in the `public` schema, created by a migration in
  `internal/db/migrations/`. Never keep state only in memory, in files or in another schema.
- Name a new migration `YYYYMMDDTHHMM_lower_snake_description.sql` with the current UTC time
  (`date -u +%Y%m%dT%H%M`), never a four-digit number: `0001` to `0050` are legacy and closed. Never
  rename a migration that has landed on `main`; its name is its record in `schema_migrations`.
  When merging `main`, keep both sides' migrations as they are. README's State section has the rules.
- The old server still answers while a new one migrates, so a migration must leave it working: only
  add, and hold no lock for long; otherwise mark it `-- deploy: restart (why)`. `make preflight` checks it
  (`docs/architecture.md`, State).
- A migration that adds or drops a table, view, column, function or trigger says so on a line of its own,
  `-- schema-growth: tables +1, columns +9 (why nothing that exists fits)`. Try a table that exists first, or a
  column on one. `make preflight` checks for the line; `TestSchemaGrowth` in `internal/db` prints the exact one
  (`docs/architecture.md`, State).
- `db.CheckContract` checks it: every relation in the database is in `public` and readable by the
  read-only role, and that role cannot write. It runs in the tests and when the server starts (a failure
  stops the new server, and the old one goes on).
- A change that weakens the check or the read-only role is a blocking finding.

## What's New

Every change that ships a feature people can see in Intelligence adds an entry in the same change,
as a file of its own, `internal/whatsnew/entries/<id>.json`: a new page, tab, button, workflow
ability, integration or visible behaviour. Fixes, refactors and internal changes do not.
`internal/whatsnew/entries.json` holds the older entries and is **frozen** by preflight: do not add,
edit or remove anything in it; put every new entry in `internal/whatsnew/entries/<id>.json`.
Give it a short plain summary of what the feature is and where to find it, no date (the server
records when it first publishes each note, and the page goes by that), and a demo in
`internal/whatsnew/media/`: every entry has one (the tests fail without it). Make it a GIF of the
feature in use, or a screenshot of where it shows if nothing moves, captured from a local instance
with throwaway data, under 1.5 MiB. Never change a released entry's `id`.
`internal/whatsnew/entries/README.md` has the format.

- `make preflight` checks it: when the branch changes a page template, style sheet, browser
  script or image under `internal/web` and adds no entry, it fails, and a malformed entry file or a
  new entry without its demo (or one over 1.5 MiB) fails too. For a fix, refactor
  or internal change, add a `What's-New: none (<why>)` line to a commit message: that is all it
  needs.
- Capture a real screenshot, never a mock-up, with
  `make whatsnew-shot PAGE=/whats-new OUT=internal/whatsnew/media/<id>.png`. It starts a local
  instance on a throwaway database (signed in, `host-1` reporting a few agents), loads the page in
  headless Chromium (uv and Playwright, like the browser tests) and saves a PNG under 1.5 MiB.
  `SEED=rows.sql` adds throwaway rows first (keep the file in `.factory-scratch/`),
  `SELECTOR='#id'` crops to one element, `WIDTH` and `HEIGHT` size the viewport (1000 by 760), and
  `SCHEME=dark` captures the dark theme (`TOUCH=1`, as a touch phone).

## Repo hygiene

The repository is public. Never commit secrets, hostnames, tailnet names, IP addresses or
home-directory paths; `internal/hygiene` and the CI gitleaks job check for them.
Configuration comes from environment variables set in Coolify.

Never commit agent output here: reports, audits, metrics, data exports or `work/` folders. Shared
skills that say to keep outputs in `work/YYYY-MM-DD-.../` mean a private repository; in this one,
keep them in `.factory-scratch/` and deliver them privately. `internal/hygiene` fails when Git tracks
`work/`, `scratch/`, `.factory-scratch/`, `.factory-evidence/` or a data file (CSV, spreadsheet,
Parquet and similar), or when a commit not yet on `origin/main` (a merge included) adds one, even if a later commit
deletes it: rewrite that commit before pushing.
