# Architecture, State, and Core Subsystems

> Split from the root `README.md`. Update this file (not `README.md`) when changing
> architecture, database schema, audit logging, MCP reads, commands, diffs, plan usage,
> attachments, What's New, settings, or transcripts.

## How it fits together

One binary, with these commands:

- `intelligence` (or `intelligence server`): the web app. It runs in Coolify with a Postgres
  database, reachable only on the tailnet.
- `intelligence host`: runs on each host as a systemd user service (Linux) or a launchd user agent
  (macOS). It keeps one connection to the local Paseo daemon over the daemon's own WebSocket
  protocol (`internal/paseo`), reads its status, workspaces and agents, then follows the updates
  the daemon pushes. It holds one
  WebSocket stream to the server (below) for its reports, its agents' transcripts, its plans' usage
  and the server's commands, each handled on its own (`hostclient.Client`), so a slow transcript upload
  holds up no report. The host dials out, so it needs no inbound port, and the server never dials a host.
  Both connections are shared, so a caller giving up never drops one: each waits its turn to write
  under its own context, but the write itself runs under a fixed timeout of its own (the websocket
  library closes the whole connection when a write's context ends mid-write), a sync pass out of
  time stops instead of sending more, and the timeline subscription is renewed off the loop that
  reads the daemon's pushed updates, so a burst of them is never left unread.
- `intelligence probe`: runs as root on each Linux host (a systemd system service): the eBPF
  probe (`internal/probe`) that charges every process's CPU to its Paseo agent and records OOM kills.
  The host client reads it over a Unix socket.
- `intelligence gateway [-http-addr :8443] [-proxy-addr :3128] [-drain-timeout 45m]
  [-broker-socket path]`: the agent API gateway, its own Coolify resource from the same image
  (Deploy, below): `/healthz`, the Anthropic and OpenAI (Codex) reverse proxies at `/anthropic/*`
  and `/openai/*`, the secret-injection routes `/pdw/`, `/git/` and `/secrets/`, the SSH route
  `/ssh/` (SSH access (V2), below), and the CONNECT egress proxy on `:3128` (Agent API gateway,
  below), and a drain on SIGTERM.
- `intelligence secret-broker [-socket path]` and `intelligence secret-broker put-root -account N
  -name NAME`: the secret broker (V2), its own process and container beside the server (Secret
  broker (V2), below; deploy/secret-broker). It reads the Vaultwarden broker account and hands
  catalog secrets to runs by policy, over a local Unix socket only.
- `intelligence git-credential get|store|erase`: git's credential helper inside a V2 run's
  container. It asks the container's agent socket for a repository-scoped GitHub read token on every
  request without caching it on disk, so every Git read uses current run authorization while the
  broker reuses a valid scoped credential after rechecking the root and repository (GitHub App
  engine, below).
- `intelligence ssh <target> -- <command>`: inside a V2 run's container, one command on an SSH
  target the run's owner granted the run, through the gateway (SSH access (V2), below).
- `intelligence runner [checkpoint [--out DIR]]`: a V2 run container's command: it clones the run's
  repository, restores its checkpoint, serves its own Paseo daemon to the host on a socket, and
  writes checkpoints (Run containers (V2), below).
- `intelligence shell [--repo <owner>/<repo>] [--branch <name>]`: opens a persistent personal box on an available host and
  attaches to it. `list`, `status`, `attach`, `exec`, `stop`, `resume` and `remove` act on one from any connected host
  (Personal boxes in `docs/runtime-and-security.md`).
- `intelligence shell --local [--repo <owner>/<repo>] [--secret <name>]...`: a person's shell in an idle V2 container on their host,
  with the agents ready in it, removed when the shell ends (Shell sessions (V2) in `docs/runtime-and-security.md`).
- `intelligence workflow`: what a workflow run's agents run on their host to move the run
  (Workflows, below). It reaches the server with the host's key. `intelligence workflow input
  --run <id> --text <text>|@<file>|-` sends any live run of the account more input as an agent on
  this host (Input from agents, below).
- `intelligence sql [--limit <n>] [--json|--table] <query>|@<file>|-`: one read-only SQL query
  through `/api/sql` with the host's key, so an agent on any enrolled host monitors runs, reads
  their events, checks proposals and queries any table unattended. It prints CSV with a header
  row by default (NULL is an empty field, JSON values are JSON), `--table` aligned columns, `--json`
  the server's answer. A wrong column or table name is answered with the ones there are.
  `intelligence schema [<filter>]` lists the public tables and views with
  their descriptions, `intelligence describe <name>` one relation's columns, and `intelligence
  readme` prints the SQL guide (the MCP readme, with these commands for its tools). V2 bot turns
  send queries through their agent socket to `POST /api/bot-turns/{id}/sql`, and their routines'
  gates to `POST /api/bot-gates/{id}/sql`. V2 workflow run
  containers cannot use SQL.
- `intelligence bot ls|show|create|reflect|message|profile|file|routine|reply|advise|quiet|notify|done|fail|session|runs`: bots
  (Bots, below). `ls` and `show <slug|id>` read the same way as `intelligence sql`. `create`,
  `reflect`, `message`, `file put|rm` and `routine create|update|run|test-gate` act with an agent approval token; `reply`,
  `advise`, `quiet`, `check`, `notify`, `file ls|read|write|rm|search`, `routine ls|create|update|pause|resume|rm`,
  `done`, `fail`, `session request|status|revoke`,
  `runs approve|deny|reply|input|escalate|cancel|launch` and `proposals approve|reject|pass|edit|withdraw` take `--turn <id>` and act, with the host's key, only
  for the bot turn this host runs (`session`, `runs` and `proposals` with the bot's agent session: Bots, Agent
  sessions, below).
- `intelligence hosts intermittent <host> on|off`: marks one of the account's hosts as one that
  comes and goes, or not (Hosts that come and go, below). `intelligence hosts archive <host>` and
  `unarchive <host>` put an old host away and bring it back (Archived hosts, below), and
  `intelligence hosts bot-turns <host> on|off` says whether bots may run on it (Bots, Which host). It reaches the server with the host's
  key, so an agent on any enrolled host runs it unattended; only `bot-turns <host> on` needs an agent approval token with `bot_edit`
  too (`--token <id>`, `--token-file <path>`, `INTELLIGENCE_AGENT_TOKEN` or the only one saved).
- `intelligence schedule ls|show|create|update|pause|resume|run|delete|end`: workflow schedules
  (Workflow schedules, below). `create --workflow <id or name> --name <name> --input <text>|@<file>|-`
  with `--cron '<expr>' [--tz <zone>]`, `--every <duration>` or `--at <RFC 3339>`, and optionally
  `--host`, `--repo`, `--model-group <token>` or `--provider/--model/--thinking`, `--overlap`, `--queue-priority`, `--catch-up`,
  `--max-runs`, `--expires-at` or `--expires-in`, and `--runs-may-end`. It reaches the server with the host's key:
  what it makes or changes waits for approval in a browser (an approved schedule whose model alone
  changes keeps firing meanwhile); pause and delete take effect at once.
  `end <id> [--why <text>]` works only inside a V2 run, for the schedule that started it (Ending
  from a run, below).
- `intelligence sandbox exec -- <cli> [args]`: the Paseo provider-command wrapper hosts set up for the
  retired per-session Docker sandboxes still name; it readies the agent's broker login
  (`INTELLIGENCE_CREDENTIALS_DIR`), renews a leased Antigravity login for its agent (Subscription broker), in gateway mode points an agent in a workflow run's workspace at
  the gateway relay (`HOST_GATEWAY_URL`, Configuration), and runs the provider CLI on the host. `intelligence sandbox
  cleanup` removes the sandbox containers (label `intelligence.sandbox`) and state
  (`~/.intelligence/sandboxes`) old sessions left; the host client runs it at every start.
- `intelligence bot-guard check|review|hook`: the reminder that a bot's own turn changes no outside system by hand ([Bots](bots.md)): `check` says what
  a turn would be told about one command, `review` puts past turns' commands through the rule with read-only SQL, and `hook` is what a turn's agent program asks.
- `intelligence client install|exec|shim|on|off|status`: points the host's interactive Claude Code,
  Codex and Antigravity (`agy`), and T3 Code's instances, at the gateway with a client gateway token, without touching
  their own logins (Direct clients through the gateway, below). It needs no host key.
- `intelligence secret`: what agents on a workflow run's host run to fetch a secret Zach
  stored for the run (Temporary secrets, below). It reaches the server with the host's key (in a
  V2 run container, through its agent socket). `intelligence secret dir` prints a V2 run
  container's private secret directory, the only place `get --to-file` writes there.
- `intelligence agent-token request|claim|status|approve|deny|reply|input|cancel|launch|create|proposal|revoke`: an
  agent asks Zach for a temporary agent approval token (with the host's key), claims it once he
  approves, and approves sign-offs, denies asks, answers runs, or approves, rejects, edits or
  withdraws proposals with it on his behalf, and, only when he grants it, launches runs of the
  workflows he selected or creates new workflows, within the scope, actions and time he allows
  (Agent approval tokens, below).
- `intelligence broker enroll|wipe`: enrolls a dedicated subscription login with the server's
  subscription broker, for devboxes to lease, and wipes a devbox's leased credentials at teardown
  (Subscription broker, below). It reaches the server with the host's key.
- `intelligence commit-check pre-commit|commit-msg`: what the commit hooks a host installs in a
  public repository's workflow worktree run (Preflight, below). It refuses a commit that names one
  of the account's runs, private repositories or hosts, and says what to write instead.
- `intelligence environment check [file]`: checks a repository's `.intelligence/environment.yaml`
  offline and prints what a V2 run would start with (Repository environments (V2), below).
- `intelligence clean-transcripts`: run where the server runs, finds the secrets in transcript entries stored
  before new ones were hidden, and hides them with `--apply` (Secrets in transcripts, below).
- `intelligence environment try [commit]`: from inside a V2 run, starts a commit of its checkout for
  real in an empty container beside the run, as a run of it would start (Trying a file, below).
- `intelligence vapid-keys`: generates a P-256 VAPID key pair and prints `VAPID_PUBLIC_KEY`,
  `VAPID_PRIVATE_KEY` and `VAPID_SUBJECT` for Web Push notifications (`-subject mailto:you@example.com`).
- `intelligence version`: prints the commit the binary was built from.

### State and the read-only SQL contract

All app state is in Postgres (`internal/db/migrations/`), in the `public` schema. `POST /api/sql`
runs a query as the signed-in account's own login role, which can only SELECT, so every piece of
the account's state can be read and none written. A host's key reads it the same way, as the key's
account through that same role (`intelligence sql`, above): a key never widens what is read.

One column is hidden from that role, `accounts.password_hash` (`hiddenColumns` in `internal/db/db.go`): a password can
be guessed from it, and every agent that may send SQL would have it. So `SELECT * FROM accounts` is refused, and the hint
lists the columns that can be read.

Migrations are `.sql` files in `internal/db/migrations/`, applied once each in a transaction when
the server starts and recorded by name (without `.sql`) in `schema_migrations`. Name a new one
`YYYYMMDDTHHMM_lower_snake_description.sql`, the UTC time you write it (for example
`20261113T0930_add_widgets.sql`; `date -u +%Y%m%dT%H%M`). Different descriptions distinguish
migrations written in the same minute: equal timestamps are allowed and order by full file name,
so they need no renaming on merge. The legacy files `0001_` to `0050_` keep their names and apply
first, in number order, then the timestamped ones in time order. A file with an older timestamp
than ones already applied, as a merge of parallel branches gives, is applied on the next start, so write
each migration to stand on its own. A new four-digit name (`0051_` and up), a timestamp before 2026,
a malformed name or any other file in the directory (`x.SQL`, `x.sql.orig`, notes) fails the tests
and stops the server. Files and directories whose names start with `.` or `_` are ignored by Go
embed and are not checked or applied.

A deploy starts the new server, which migrates, while the old one still answers. So a migration must
leave the running server working: only add, and hold no lock for long; otherwise mark it. Adding a
table, a column (nullable or with a constant default) or an index on a small table is fine. Dropping or
renaming what the old version uses, adding or dropping a constraint (an old upsert may name it), making
a new column with a default unique, or rewriting or indexing one of the
largest tables is not, nor is anything the check cannot judge. Add a mark, on a line of its own:

- `-- deploy: restart (why)`: the old server stops answering before the migration runs, and callers
  get a "restarting" answer until the new one is up (`deploy/proxy/README.md`). A new server has the old
  one step aside once: `deploy_restarts` records it, and a container started again after a failure leaves
  the old server alone. Deploy again to try again.
  Everything pending then goes in as one transaction (`db.MigrateTogether`): when one migration fails, or a
  dump holds one up, none stays, and the old server goes on with its tables as they were. So several that each
  copy a table can be one release, and the next try copies what the old server wrote meanwhile.
  The gateway and the secret broker go on beside it. So the first migration of a release takes every table that any of them
  locks and those two programs use, all at once (`NOWAIT`) or none. Taken one by one, they let a statement of the gateway that
  has one table and waits for another keep a later migration from its locks, for minutes.
- `-- deploy: overlap (why)`: the check is wrong about this one, and the old server can live with it.

`make preflight` refuses a new migration that breaks the rule and has no mark
(`runner.OverlapProblems`, rules in `internal/runner/overlap.go`). It judges only the migrations a
branch adds. The tables it takes for large are a list of seven in that file (`largeTables`): add one
when another table grows to where work on every row takes seconds.

A release that moves a table's rows to another leaves the old table for a release or more, frozen, to look back
at. It renames it to `old_<name>` and says in a comment on it where the rows are. So a query by the old name fails,
and `/api/sql` answers it with that comment as the hint. No hint names an `old_` table: its rows grow old. Nothing
reads or writes one: `TestNothingUsesAFrozenTable` has the list. (The tables that settings, audit and notices
replaced kept their names.)

A migration that makes or drops a table, a view, a table's column, a function or a trigger also says by how
much it changes the number of each, on a line of its own: `-- schema-growth: tables +1, columns +9, views -2
(why nothing that exists fits)`, all on one line. Leave out what does not change. The reason is needed when
anything goes up; a table that exists, or a column on one, is often enough. `-- schema-growth: none` says that
in the end it changes none, as when it drops a view and makes it again. `make preflight` refuses a new migration
that needs the line and has none (`runner.SchemaChange`). `TestSchemaGrowth` in `internal/db` adds all the
lines up and counts what the migrations leave. The two must be equal, so a drop is written down too, and when they
are not it prints the line that each wrong migration should have. It starts from the totals in
`internal/db/testdata/schema_growth_baseline.txt` and the migrations named there. A migration it does not name
needs a line, whatever its timestamp, and no change edits that file to land. Only when one landed with a wrong
line or none is it taken in there: its name, and what it changes on the first line, since the merge queue refuses
an edit of a migration that ran. Land that by itself, with no migration beside it: the queue's compatibility check runs
this test on a change's migrations with the copy of the file that `main` has. An ordinary land runs only
preflight, which does not count, and does not see what a `DO` block makes, or a new overload of a function by
`CREATE OR REPLACE`.

When the server migrates beside another, each migration also waits at most a second at a time for a
lock and is undone if it takes over ten seconds (`db.MigrateBeside`); the new server then stops, and
the old one goes on.

**Database dumps.** `pg_dump`, as the nightly backup runs it, holds every table until it ends, which can
take many minutes, and an `ALTER TABLE` cannot run beside it. A migration that finds a table held while
a dump runs is undone, and the new server waits for the dump to end, holding nothing, then goes on with
its migrations (`internal/deploy`, `internal/db/dump.go`). The old server answers meanwhile.

- Every deploy is held here, whoever asked for it, and a dump that began after the build or between two
  migrations is waited for too. Before the push there is no such wait: a dump can start after it.
- With nothing to migrate, or only what a dump does not hold up (a new table, say), there is no wait.
- For a `-- deploy: restart` migration the old server steps aside only once no dump runs. If one starts
  in the seconds that takes, the new server lets the old one answer again, and waits.
- The wait is 20 minutes at most in all, counted from the container's first one. Then the new server
  stops with an error that names the dump, and the old one goes on. The dump is never touched.
- `deploy_waits` has each wait: which version, since and until when, and how it ended. `/queue` shows it
  while it lasts, and why the last deploy failed when it was for that. So do `intelligence workflow land` and
  the outcome of a V2 run's deploy verification.
- **The deploy tool must wait longer than that for the new server's health**, or it ends the deploy
  first (`deploy/proxy/README.md`, Setting it up).
- A dump is a session whose `application_name` is `pg_dump`, the name `pg_dump` gives itself. One that
  `PGAPPNAME` renames is not seen, and then a migration gives up after its 30 tries.

Each account reads only its own rows, and Postgres enforces it, not the app: every table has
row-level security, and every view is `security_invoker`, so it reads as whoever queries it. A
policy or view reads the account as `(SELECT current_account_id())`, never a bare
`current_account_id()`: the function is `SECURITY DEFINER`, so Postgres calls it for every row a
bare call filters, and the scalar subquery runs once per query (`internal/db`
`TestPoliciesReadTheAccountOncePerQuery` fails on a bare call). The server's pools run with JIT
compilation off (`db.OpenPool`): on these small tables Postgres spent far longer compiling queries
than running them.
Account *n*'s role is `<read-only role>_a<n>` (`db.AccountRoles`): a member of the read-only role
(so it can SELECT what that role can), read-only by default, and the only role whose rows
`current_account_id()` finds. That function reads `session_user`, which a query cannot change, so
`SET ROLE`, `RESET ROLE` or a setting cannot read another account's rows. Its password is derived
from the read-only role's, which only the server knows; the server sets it again on start. The
shared read-only role itself reads as no account, so it sees no account's rows. An account owns
the hosts it holds keys for (`host_keys`), and with them their workspaces, agents,
transcripts, commands, resources, and the plan logins its hosts read. The page routes read through
the same role, so a page shows an account only what its SQL would.

Each account reads through two connection pools, both as its one role, so slow SQL never keeps a page
waiting for a connection. The page pool (4 connections, `application_name` `intelligence-page`) serves
pages, the API routes and what a page itself asks `/api/sql` from a signed-in browser. The SQL pool
(3 connections, `intelligence-sql`) serves the queries callers write: `/api/sql` with a host key or a
read-only SQL token, container bot turn SQL, the MCP read tools and a bot card's `query`. Heavy queries there still wait for
each other. A request that waits over 250 ms for a connection is logged with the pool's name.

Before each deploy the contract is checked (`db.CheckContract`): every relation is in `public` and
readable by the read-only role, without its hidden column, and that role cannot write or bypass row-level security; every table but
`schema_migrations` has a row-level security policy; every view is `security_invoker`; and every
account's role is read-only and bound by row-level security. The tests check it on a throwaway
Postgres, and the server checks it against production when it starts: a server that finds it broken
stops, and the old one goes on.

The hierarchy is hosts > workspaces > agents:

- `hosts`: each host's latest report: whether it is connected to its daemon (`connected`, else
  why in `paseo_error`), the daemon's version, listen address, pid, start and providers. Each
  provider carries its catalog, the models (with the thinking levels each takes) and permission
  modes the daemon lists for it (`get_providers_snapshot`, re-read with the status; a provider still
  loading keeps the last). The view `provider_models` has one row a model.
- `workspaces`: each host's Paseo workspaces: a directory, local checkout or git worktree that agents
  run in (`kind`), with its status, project and its repository's main checkout (`project_root`),
  branch, diff, directory and `tags`. `listed = false` is a
  workspace Paseo no longer lists (archived or background) that still has an agent in it. Tags say
  where a workspace came from: `Paseo GUI` is one made in the Paseo app (desktop, web or mobile).
  The host reads it from the daemon's creation receipt (`~/.paseo/creations`, or
  `~/.paseo/paseo.db` since Paseo 0.23): the app keys each
  creation `draft_…`, the CLI, MCP tools and Intelligence's commands do not. A workspace with no
  receipt (made before the daemon kept them, opened rather than created, or its receipt since dropped
  by the daemon) has no tag.
- `agents`: every unarchived agent, in its workspace (`host`, `workspace_id`), with its model,
  thinking level, status, attention, parent (for sub-agents), times and how full its context is
  (`context_tokens`, of at most `context_window`).
- `bot_turn_agents`: the last a host reported of each agent that ran a bot's turn and has since left
  `agents` (Transcripts, below). `recorded_agents` shows live agents, these and those of runs.
- `transcripts` and `transcript_entries`: each agent's transcript, its projected Paseo timeline.
  An entry keeps the daemon's item whole (`item`, jsonb); `kind` (user_message, assistant_message,
  reasoning, tool_call, ...), `tool`, `status` and `text` are generated from it. `text` is empty for a
  tool call: its command is `item->'detail'->>'command'` and its output `item->'detail'->>'output'`
  (`intelligence describe transcript_entries` says where the rest is). NUL characters,
  which Postgres cannot store, become U+FFFD.
- `workspace_diffs`: each git workspace's diff (below): its files, each with its hunks of lines, as
  `files` (a jsonb array), its totals, and why the daemon could not read it (`error`).
- `commands`: what the server asked a host to do (below): its kind, args, the run they name (`run_id`), status, result or error,
  and when it was created, sent, started, finished and when it expires.
- `hosts.engine_schedules`: the schedules each host's own Paseo daemon has
  ([Schedules on a host](workflows.md#schedules-on-a-host)). `hosts.schedules_at` and `schedules_error` say
  when the host last listed them, and why it could not.
- `host_minutes`, `agent_minutes` and `oom_kills`: each host's resources over time (below), with the
  view `host_current`. `hosts.filesystems` is its filesystems now, and `probe` in `hosts.state` its eBPF
  probe.
- `hosts.limits`: optional per-host workflow queue admission limits and reserved memory/CPU floors, `{}`
  for none (Per-host admission overrides, `docs/workflows.md`).
- `hosts.features`: what the host's client can do, as it last reported, such as `bot_lanes`.
- The capacity columns of `hosts` (`runtime`, `lifecycle`, `pool`, `labels`, `arch`,
  `cpus`, `mem_total`, `disk_*`, `docker_version`, `runtimes`, `gpus`, `gpu_error`, `run_slots`,
  `system_reserved`, `capacity_at`): what each host has to give, from its `capacity` frame, with the
  view `host_capacity` (what of it is free now). Host capacity, below.
- `usage_accounts`, `usage_readings`, `usage_active` and `usage_sources`: subscription plans' usage
  over time (below), with the views `usage_current`, `usage_pace` and `usage_cycles`.
- `plan_fees` (what the owner says each subscription costs a month, its currency and renewal date),
  with the views `plan_subscriptions` (the logins the Plans summary counts) and `plan_hour_value`
  (each login's gateway use in the last full hour at API prices): Plans summary, below.
- `accounts` (username, argon2id password hash, which no query reads, its role) and `host_keys` (each host's account and a hash of
  its key). An account reads only its own.
- `credentials`: what people, programs, bots and hosts sign in with, one row each. `kind` says which: every
  check of a token names it, since the hash of any kind of token is in the same `token_hash`
  (`TestEachKindOfTokenOpensOnlyItsOwnDoor`). `name`, `prefix` (the token's start), `created_at`, `expires_at`,
  `last_used_at`, `revoked_at` and `revoke_reason` mean the same for all; `state` keeps what one kind alone has. A
  trigger refuses to bring back one that ended, to move its end later and to give it to another account, owner
  or host. An owner that is deleted ends its keys.
  - `session`: a signed-in browser. `state` has its `user_agent`, `path` (where it signed in) and `ip`. Signing
    out deletes it, `DELETE /api/sessions/{id}` another.
  - `mcp`: an MCP token (MCP server, below).
  - `sql`: a narrow read-only SQL token `isql_`, accepted only on `/api/sql`, which runs the query through the
    account's own read-only role. Managed on **Account -> Read-only SQL tokens** via `POST /api/sql-tokens` and
    `POST /api/sql-tokens/{id}/revoke`. A password change revokes them all.
  - `workflow`: an API key `iwfk_` of the workflow `owner_id`. `bot_alert`: a device's alert key `ibak_` of the bot
    `owner_id`, named after the device. Each alert accepted with one is a row of `notices` whose `dedupe_key` is
    `device:<key id>:<the device's id>`, which makes a repeat safe and counts for the key's rate limit.
  - `enrollment`: a host waiting for its code to be entered. It has no account until then.
  - `host_pdw`: a PDW token minted for a host (Subscription broker, below). `token_hash` is of the key that the host
    holds, `sealed` the token itself, as ciphertext under `INTELLIGENCE_SECRETS_KEY`. `state` has PDW's `token_id`,
    `syncs`, `synced_at`, and when and why not it was revoked in PDW (`remote_revoked_at`, `remote_error`).
- `sign_in_backoffs`: failed sign-ins per client address, per account and per address on one account
  (`failures`, `last_failed_at`), until when the next attempt is refused (`retry_at`), the turns of
  addresses waiting for an account (`turn_at`, `next_turn_at`) and when it last signed in from each
  address (`signed_in_at`). An account reads its own rows; no account reads those of
  addresses alone and of usernames nobody has. Accounts and host keys, below.
- `audit` and the unified view `audit_log`: append-only audit trail answering "who did this,
  when, and from where?" across the whole account without touching secrets, tokens, passwords, key
  hashes, message text or file contents. `audit` records every state change that no other trail covers
  (hosts, host keys, browser sign-in/sign-out/failed sign-in/session revocation, agent
  tokens, connected devices, account and settings changes, bots and routines, Channels'
  settings and new channels, workflows and schedules, broker lease hosts, spending limits,
  devbox images registered and activated, runtime images published, and server cleanups) in the **same transaction** as
  the change, so a change that cannot be recorded does not happen: who (`actor_kind`, `actor_id`; `client` has a
  browser's session, device and address), under which token or grant (`grant_id`, and for what, `permission`),
  what (`action`, `object_kind`, `object_id`, and the run, bot, turn or proposal it touched), and in `data` names and
  metadata before and after (a field that can hold a secret or text is only named, in
  `changed_fields`) and how much was deleted (`deleted_counts`). It is also the record of:
  - `grant.use`: each use of an agent approval token or a bot's session, allowed or `refused` (why: `data.refusal`).
    `permission` is always one of Intelligence's own names (`propose` for a change filed with a token alone that no token
    makes). An allowed launch or create with an `Idempotency-Key` takes it once (`dedupe_key`, with the key's SHA-256), so
    a retry finds the first result.
  - `request.decided` (`data.decision` `approved`, `rejected` or `withdrawn`), `request.edited`, `request.undone` and
    `request.reopened`: what became of a proposal (`request_id`). Why is on the proposal (`reject_reason`, `withdraw_reason`;
    `workflow_proposal_reopens.reject_reason` once it was reopened).
  - `request.password_try`: each decision tried on a card in a chat or another app, with its `data.outcome`.
  - `secret.mint`, `secret.fetch`, `secret.revoke`, `secret.expose`, `secret.deny`: credentials, by name and id.
  - `grant.standing_read_enabled` and the like, `grant.superseded`, `grant.restored`: standing PDW access.
  - `settings.changed`: a spending limit in dollars. `run.secret_fetched`: an agent fetched a run's secret.

  Nothing can be taken out of `audit`, so no text that a person or agent wrote goes in, but for the names they gave
  things and themselves, and the path of a request that was refused (`request.refused`). Why something was refused
  (`data.refusal`, `data.detail`) is the refusal's own sentence with `…` in the place of each value that may quote the
  request; the answer had it in full. `audit.Reason` makes it: it keeps numbers, times and what the code marks as
  `audit.Words`. A refusal that has no such sentence says only that the answer said why. An owner's note is on the token,
  and why they settled a held push is in `repo_queue_events`.

  Go writes it through `internal/audit` alone (`RecordTx`; `RecordUse`, `RecordRequest`, `RecordTry` and `RecordSecret` for
  those above). A refused attempt (401, 403, 404, 409,
  410, 412 or 423, or a sign-in that has to wait, 429) is recorded too, up to 10 at once
  and 6 a minute per caller, and 100 at once and one
  a minute per account, with as much again for callers who are not signed in, so failed sign-ins never
  hide what an account's own callers were refused; the next row says how many were left out
  (`left_out_before`). A refusal of a caller nobody could name is on no account's log, except a failed
  sign-in to an existing account. Some refusals are not recorded: a bad key on the host stream, a
  wrong secret when a joining host collects its key, a credential that a bot's, the owner rules' or an
  approval link's route does not take, a sign-out from another site, and what a host with a good key
  is refused on a run's moves, answers and secrets. A command sent to a host is recorded with who sent
  it, its kind and the ids it acts on (`host.command`), never what it says.
  What the server does by itself is recorded as `server`: a routine it pauses, lets go on or ends
  (`bot_routine.auto_*`; not a one-time routine's own single run), a schedule that ends
  (`workflow_schedule.auto_end`), a devbox's host key and archiving, and its cleanups.
  Rows are kept for good: a trigger refuses every `UPDATE`, `DELETE` and `TRUNCATE`, and deleting a
  host or bot leaves its rows. The address is the last `X-Forwarded-For` entry, the one the reverse
  proxy adds. A new `POST`, `PUT`, `PATCH` or `DELETE` route needs an entry in `routeAuditPolicy`
  (`internal/web/audit_coverage_test.go`): its trail, or why it needs none. The `security_invoker`
  view `audit_log` unions `audit` (but for `request.password_try` and `run.secret_fetched`) with `workflow_run_events`,
  `bot_file_revisions`, `bot_owner_rule_revisions`, `bot_goal_events`, `devbox_instance_events` and
  `gateway_budget_events`, which are not copied: those a request writes keep who made it in `caller`
  (some rows from before that column have `actor_kind` `unknown`). It has names of its own for some actions
  (`agent_token.use.launch`, `workflow_proposal.approved`), and `source` is which trail a row is of. Browse it on `/audit` (linked from
  **Account**), or query `audit_log` with `intelligence sql`:

  What happened to a host (including who removed it, which browser session/device, and how many saved
  chats were deleted with it):

  ```sql
  SELECT created_at, actor_kind, actor_id, action, object_id, result, session_id, device,
         client_addr, deleted_counts, summary
  FROM audit_log
  WHERE object_type IN ('host', 'host_key', 'broker_lease_host') AND object_id = 'example-host'
  ORDER BY created_at DESC LIMIT 50
  ```

  Everything one actor did in a time window:

  ```sql
  SELECT created_at, source, action, object_type, object_id, result, device, summary
  FROM audit_log
  WHERE actor_kind = 'browser' AND actor_id = 'example-user'
    AND created_at >= '2024-01-02T03:04:05Z' AND created_at < '2024-01-03T03:04:05Z'
  ORDER BY created_at DESC LIMIT 100
  ```

  Recent refused attempts and deletions across the account:

  ```sql
  SELECT created_at, source, actor_kind, actor_id, action, object_type, object_id, result,
         device, client_addr, deleted_counts, summary
  FROM audit_log
  WHERE result = 'refused' OR deleted_counts <> '{}'::jsonb
  ORDER BY created_at DESC LIMIT 50
  ```
- `workflow_schedules` (a workflow, its input, where it runs, its cadence, overlap and catch-up
  policy, limits, status and next slot), `workflow_schedule_firings` (each slot it fired, skipped,
  missed or was refused, and the run it started; manual runs too) and the view
  `workflow_schedule_status` (each schedule with its workflow, newest firing, newest run and
  counts, the model its runs use, and `pending_model` and `pending_host`, a new model or host
  waiting for approval).
  `workflow_runs.schedule_id` names the schedule that started a run.
  `workflow_schedules.revision` is the schedule's version and
  `workflow_schedule_firings.schedule_revision` the one a slot fired;
  `workflow_schedule_end_requests` has every V2 run's request to end its schedule, granted or
  refused. `workflow_schedule_periods` has each stretch a schedule spent paused, waiting for approval,
  active or ended, and the view `workflow_schedule_slots` every slot of the last 30 days with what
  came of it and why it did not run. Workflow schedules, below.
- `workflows` (`variant_of`: the workflow a model variant follows, Model variants below; `builtin`: `repository_setup` for the built-in Set up a repository workflow, else empty), `workflow_versions` (every saved definition, including `apiTrigger`), `workflow_runs` (including `api_key_id`, `idempotency_key` and
  `idempotency_hash` for API-triggered runs) and
  `workflow_run_events` (what happened in each run, in order, including `api_key_id` when an API key
  acted and `standing_input_id` when a standing input produced an `input` event), `workflow_standing_inputs`
  (account-level standing instructions with an expiry, optional workflow/repository `scope`, `created_by`
  and `approved`; never deleted when expired or withdrawn, with the view `workflow_standing_input_status`
  adding `workflow_name`, `effective_status` and `active`), `workflow_proposals` (including `secret_slots`: metadata-only optional secret slot
  declarations on run proposals, never values; exposed by `workflow_proposal_status`), `workflow_run_reply_threads` (the email thread a run started from
  another run's proposal replies in), `run_handovers` and `run_handover_chunks` (the work of a run on its way off a burst devbox, as a
  sealed git bundle), `run_secrets` (temporary secrets for a run, either requested
  on the ask `ask_event_id` or, with none, attached at launch or sent as more input: name, `note` (what it is for), username,
  status, who stored each (`created_by`) and when, when it expires or was wiped and why, and its value only as AES-256-GCM
  ciphertext (`sealed`) under `INTELLIGENCE_SECRETS_KEY` and bound to its row, so reading it gives nothing; each time an agent
  fetched one is in `audit`, `run.secret_fetched`: which, from which host, when; Temporary secrets, below), with the view
  `workflow_run_step_visits` (each time a run was on a step, from its moves): Workflows, below.
- `workflow_fixed_actions` (each CI retry that a bot had made by a run with no agent: the request, who
  asked and by what authority, its times, receipt and outcome): [Fixed actions](workflows.md#fixed-actions). `workflow_runs.fixed_action` names the kind.
- `agent_approval_tokens` (each agent's request for a temporary approval token: the host and
  agent that asked, why, the scope, actions and lifetime asked for and granted, the decision, when
  it expires, was claimed or revoked, its use count; only SHA-256 hashes of the claim secret and the
  token), every use of it in `audit` (`grant.use`, allowed or refused and why) and the view
  `agent_approval_token_status` (the same without hashes, with `effective_status` and `active`, and
  a bot agent session's `bot_id`, `bot_slug` and `bot_name`); `agent_approval_tokens.bot_id` and
  `audit.turn_id` name a bot's session and the turn that used it (Bots,
  Agent sessions, below); `workflow_run_events.agent_token_id` names the token an event came from:
  Agent approval tokens, below.
- `bots` (each bot: slug, name, role, primary, template, status, foreground and background
  models, each a fixed provider/model or a model group (`model_group_id`, `bg_model_group_id`), which goes first when both are set (`prefer_model`, `bg_prefer_model`), whether and how often it reflects by itself (`reflect_enabled`, `reflect_every_hours`, `last_reflected_at`: Bots, Reflection, below), how long its turns may run (`turn_limit_minutes`), runtime `paseo` or `container`, host, repository, notify policy,
  quiet hours, who made it), `bot_files` (each bot's own files, siloed per bot, with SHA-256 and
  provenance `origin_class`) and `bot_file_revisions` (append-only history of every write and
  delete), `bot_owner_rules` (About you: what every bot of the account knows about its owner),
  `bot_owner_rule_revisions` (each version of it: who wrote it, why, in which turn and on which of the
  owner's messages) and `bot_owner_profile_notes` (what other bots passed on for the primary bot to add): Bots, About
  you, below; `bot_threads`, `bot_messages` (`client_message_id`: the sending page's own id for a message, once per bot, or `whole-` and its id on a bot's answer that was put right; `goal_id`: the goal whose question it answers; `ack`: a bot's short word, before its answer, of what it is checking), `bot_mcp_app_invocations` (standard MCP App tool
  invocations captured from bot turns; never holds presigned `embedURL`s; of an Outliner proposal only its id), `bot_turns` (execution turns, one at a time per lane),
  `bot_file_conflicts` (a turn's file edits that could not be merged),
  `bot_unsaved_files` (files a turn left that could not be saved, why and where each is kept, and files near the size limit: Bots, Files that were not saved, below),
  `bot_archives` (each time a bot was archived, and what it was then: Bots, Archive and Unarchive, below),
  `bot_owner_posts` (what a bot's background work brought to the owner in its main chat, why, and their answer), `bot_owner_post_joins` (the bots that wait for the same answer) and `bot_run_outcomes` (the ended runs a bot was told of, that it started for something the owner asked): Bots, The main chat, below;
  `bot_run_wakes` (each ask, stall, used-up token cap and end that the runs a bot owns woke it for, once): Bots, Runs wake their bot, below;
  `bot_turn_replaced_starts` and `bot_start_outages` (starts a retry replaced, and which bots cannot
  start now), `bot_routines` and `bot_routine_firings`, `bot_reads` (each bot's read cursor: the newest
  `bot_messages.id` the account has read), with the views `bot_status` (its `unread_count`: the
  bot's replies for the owner past that cursor — turns with an owner message, posted routine
  replies, or an explicit owner ask via `intelligence bot notify` or a goal needing owner
  attention; its `waiting_goal*` columns: the goal that waits for the owner's answer, also while
  another runs), `needs_you` (one row for each thing that waits on the owner: Needs you, below),
  `workflow_proposals_pending` (each workflow proposal that waits, with who asks and the group it is in;
  `needs_you` and the next both read it), `bot_update_proposal_groups` (each pending change to a bot, with
  who asks, what changes in plain words and the group of equal changes it is in: Needs you, below),
  `bot_unread_messages` (those unread replies, one by one), `bot_message_senders` (who
  wrote each message: the owner, or a bot's or agent's name), `bot_message_search` (every message, with
  whether it is talk `between_bots`; the function `search_bot_messages` searches it) and `bot_routine_status`;
  `bot_requests` (the state and carrier of each owner message) and `bot_request_removed_routines` (one-time routines
  that were removed while they were for one), with the views `bot_request_facts` (linked work and endings),
  `bot_pending_requests` (all that are open), `bot_open_requests` (those of them not set for later, by `set_for_later_at`),
  `bot_unseen_request_drops` (drops the owner has not seen) and `bot_request_run_stops` (stopped runs and quiet
  reasons): Bots, Still open, below;
  `bot_request_steps` (what the owner was told of the parts of a request) and `bot_run_restarts` (new runs that do
  a failed run's work again), with the view `bot_request_parts` (the runs that are its parts, and how each stands):
  Bots, Steps of a request, below;
  `bot_followups` (each bot's promises to come back to the owner: Bots, Kept promises, below); `comms_channels`, `comms_topics`, `comms_messages`, `comms_reactions` and `comms_reads`,
  with the views `comms_topic_status`, `comms_channel_status` and
  `comms_message_refs` (Bots, Channels, below); `audit.bot_id` names the bot an agent token touched: Bots, below.
- `gmail_connections` (the account's Gmail mailbox: its address, the account holder's own
  addresses, how far it is read, and its Google token, sealed with `CONNECTIONS_KEY`, so reading it
  gives nothing) and `emails` (every email it received, and what it did and why): Email triggers,
  below.
- `http_requests` and `page_loads`: how long the server took to answer each request, and each
  signed-in page took to load in the browser (`internal/timing`). A request row has the mux route
  pattern that served it (`/workflows/{id}`, `(no route)` for none), method, status, `duration_ms`,
  start time `at`, and the signed-in account (session, host key, workflow API key or MCP token;
  NULL for none: sign-in, static files, enrollment, host streams). A page's probes
  (`GET /api/page-probe`) are not recorded: five a second would swamp the rest.
  No path, query, header, cookie, token, body, IP or user agent is kept. Requests are queued without
  blocking and written in batches every second; past 10,000 queued between writes they are dropped
  (and logged), and on shutdown the queue is written after open requests finish. A page load row
  (`pageload.js`, `POST /api/page-loads`, below) has the page's route pattern, navigation type,
  `ttfb_ms`, `dom_content_loaded_ms`, `load_ms` and `duration_ms`, plus optional nullable TTFB
  breakdown columns `worker_start_ms` (service worker boot/dispatch before `fetchStart`),
  `connect_ms` (`requestStart - fetchStart`) and `server_wait_ms` (`responseStart - requestStart`);
  the last two are also NULL when the browser reports no `requestStart` (0).
  Six more nullable columns say where a slow load waited. `response_id` is the random id the page's
  response carried (`Server-Timing: response;desc="…"`), also in `http_requests.response_id`, so a
  load joins the request that served it exactly; an id counts once, within ten minutes, and only from
  the browser session it was sent to, else it is NULL. `protocol` is the browser connection's (`h2`), and
  `device` the server's own name for the browser and device (`Chrome on Mac`). `stream_bytes` is what the
  server wrote to that browser's live event streams from the page's request to its first byte.
  `probes` is what the page before measured meanwhile, NULL when none did (a typed address, a new tab):
  `[{"sentMs", "backMs", "serverAtMs"}]`, the first two in ms from the new page's start on the
  browser's clock, the last in Unix ms on the server's, `backMs` null when no answer came. `host_pings` is a
  control: when a page someone opened has been handled, the server pings each connected host of the
  account once through its stream, which takes the same proxy to another computer. It has each round
  trip in ms by host, null for one not back when the browser reported, and leaves out a host pinged less
  than two seconds before or still being pinged. Probes that come back quickly rule out the network;
  probes that stall with many `stream_bytes` point to our own streams, and with slow `host_pings`
  too to the proxy or the server's network. For example, the slow loads of a day:
  `SELECT p.at, p.route, p.device, p.ttfb_ms, r.duration_ms AS handler_ms, p.stream_bytes, p.probes, p.host_pings
  FROM page_loads p JOIN http_requests r USING (response_id)
  WHERE p.at > now() - interval '24 hours' AND p.ttfb_ms >= 500 ORDER BY p.at`.
  An account reads its own rows,
  and the requests no one was signed in for. Rows older than 30 days are pruned when the server
  starts and daily. For example, p50 and p95 per route over the last day:
  `SELECT route, count(*), percentile_cont(0.5) WITHIN GROUP (ORDER BY duration_ms) AS p50,
  percentile_cont(0.95) WITHIN GROUP (ORDER BY duration_ms) AS p95 FROM http_requests
  WHERE at > now() - interval '24 hours' GROUP BY route ORDER BY p95 DESC`.
  Pages, styles, scripts and JSON of 1 KiB or more are gzipped for a client that sends
  `Accept-Encoding: gzip` (`internal/web/compress.go`). A bot chat's live stream is gzipped when
  its opening through `ready` reaches 16 KiB, with each later event flushed as it happens.
  Other event streams, host binaries, images, ranges and responses flushed before the size
  threshold go out as they are written.
  `duration_ms` runs from when the server got the request until its handler returned, so for a
  long-lived stream (`…/stream`) it is how long the stream stayed open, and for a download how long
  sending it took; a page's own time to first byte in the browser is `page_loads.ttfb_ms`, which
  also counts the network and any service worker overhead. The service worker uses static routing
  (`addRoutes`) so non-`/bots` navigations go straight to the network (1 request, bypassing the
  worker), while `/bots` navigations turn on navigation preload (and browsers without static routing
  consume `preloadResponse` rather than issuing a second request).
- `bot_chat_openings`: how long each opening of a bot's chat took in the browser, from the reader's
  tap until its messages were on screen (`shown_ms`) and until the live chat was (`ready_ms`), which
  `page_loads` cannot say of a switch inside the app. The view `bot_chat_opening_times` has the
  count, median and p95 of both by client, how the chat was opened and what it showed first.
  Both `bot_chat_openings` and `page_loads` record `client` as `app` for the Android app and
  `browser` otherwise. Older rows have NULL. Neither table stores the user agent. Rows are read,
  and pruned after 30 days, as page loads are. `report_id` is a random id of the browser's report: one
  sent again, since its answer was lost, is stored once. What is timed, and what is left out: Bots, How long
  chats take to open, below.
- `push_subscriptions`: the account's devices that turned on Web Push notifications (`/account`),
  with each one's push service host, browser, and when it was last sent to or failed. Its endpoint
  and keys are sealed with a key derived from `VAPID_PRIVATE_KEY`, so reading it gives nothing to
  push with (`VAPID_PUBLIC_KEY`, below).
- `notices`: everything told to the owner, or held back and why, in one table (Notices, below).
- `notices` with a `stream_id`, and `notification_stream_clients`: the account's notification feed, streamed
  over Server-Sent Events (`GET /api/notifications/stream`) to native clients such as the minimal
  Kotlin Android app in `android/` (v14 / 1.13), which shows bot notices as Android conversation
  bubbles (one per bot, with the bot's name and character hydrated from `bots` as optional
  `avatarShape` and `avatarColor` JSON fields, always filled in, that older clients ignore: those draw
  `botEmoji` on `avatarTone`) and standard Android
  notifications for workflow asks and other non-bot notices. `read_at` is set on a bot's notice that the
  account has read on any device: the notice's own message (`message_id`, or
  what the turn `turn_id` posts after it) is read, not just another chat of the bot
  (`webpush.SettleReads`, as the owner reads and as the stream sends). A stream waits for a read that another
  is storing, so every connected device hears of it. The stream
  tells phones of them (`conversation_read` with `eventIds`), so a notice read elsewhere does not
  sound there and clears its bubble/notice. A settled owner question also closes
  its exact notices, including emergencies. The server records `cleared_at`, excludes closed
  events from both replay paths and sends `card_closed` with the event IDs on the stream. Only
  subscriptions whose active worker confirmed support receive Web Push close commands.
  An event's `actions` are its
  buttons (`{action, title, url}`, `url` a same-origin `/api/` route): a run that failed before any
  agent started carries Retry, which the app POSTs, then opens the new run. While an Android
  SSE client is connected with `suppress_phone_web_push = true` and a fresh heartbeat, Android
  browser Web Push subscriptions for the same account are automatically skipped to prevent duplicate
  notifications while desktop and iPhone Web Push keep working. A `workflow_ask` event names the ask it
  is about (`data.ask`, a `workflow_run_events.id`): one ask alerts once (`dedupe_key` `ask:<id>`), however often its run comes
  back to wait on it, and again only as an escalation (`data.escalated`), each in new words, or when its notice was
  closed with the ask still open (a sign-off approved after an ask ahead closes it).
- `notices` of kind `release_note`: the release notes, synced for each account from `internal/whatsnew/entries/` and
  `internal/whatsnew/entries.json` when the server starts, with when the account saw each (`read_at`): What's New, below.
- `workflow_prefill_entries` (MCP clients' suggested edits to pending run proposals and drafted
  replies to waiting asks, plus the primary bot's one-line advice on open proposals and permission
  requests via `intelligence bot advise` / `POST /api/bot-turns/{id}/advise`, pinned to revision;
  the view `workflow_prefills` reads them with `source` (`primary_bot`, `mcp` or `account`),
  `active`, `bot_name` and `about_self`): MCP reads and reviewed proposals, below.
- `broker_provider_logins` (the subscription broker's own logins: provider, login, status, when
  the held access token and the sign-in end, refresh schedule and last error, and the grant only as
  AES-256-GCM ciphertext sealed with `INTELLIGENCE_SECRETS_KEY` and bound to its row),
  `broker_refreshes` (each refresh it made, never a token; every change to a login sends
  `NOTIFY broker_login_refreshed` with its id, so the gateway drops its cached access token) and
  `devbox_credential_leases` (each
  host's lease of a broker login: slot, the Claude and Codex login it starts on, end, syncs,
  revocation) and
  `broker_lease_hosts` (the hosts the broker leases to on its own; `pdw` marks those that also get
  read-only PDW access, each with a `credentials` row of kind `host_pdw`): Subscription broker, below.
- Boxes (`internal/box`; Box ownership in `docs/runtime-and-security.md`): `boxes` (each durable workspace: its owner, a
  person or a workflow run, repository, image, desired state, phase, generation, last activity, and its idle warning,
  stop and 30-day reminder), `box_placements` (its host, resources and why it waits), `box_containers` (its current
  generation's container) and `box_terminals` (each terminal or command: who attached from where, state and exit code,
  never what it showed). The view `box_bookings` is the room that runs and boxes hold on each host, which the scheduler
  counts. `hosts.box_ready_at` is when a host last said it can run one. Each change of a box is in `audit`, `box.*`,
  with the calling and the target host and the generation.
- Run credentials and the agent API gateway (V2; only the run-credential routes below write
  them, and nothing in V1 calls those):
  `shell_sessions` (each `intelligence shell --local`, and each generation of a personal box (`box_id`, `generation`):
  its host, repository, image, start and end; ending one revokes its credential), with the view `shell_approval_status` (what each asked its owner for),
  `run_credentials` (each run container's root credential: its run, host, container id, generation, scopes, the token's SHA-256
  only, last heartbeat, idle timeout, hard expiry, suspension, and revocation in `revoked_at` with
  `revoke_reason`; at most one live credential per run; revoking one revokes everything
  derived from it, a run that ends revokes its own, and every
  revocation, suspension or deletion sends `NOTIFY run_credential_revoked`),
  `derived_credentials` (every credential minted from one, `kind` `gateway`, `pdw_token`,
  `github_installation`, `vault_secret`, `human_secret`, `provider_access`, `pg_role` or
  `ssh_cert`, with its delivery, upstream reference, a gateway token's hash, providers, routes and
  budget, expiry, and `revoked_at` with `revoke_result` (`ok`, `already_expired`, `exposed` for a
  secret that cannot be recalled, or `failed:<why>`); a `gateway` row with no run credential is a
  host-scoped token or, when `bot_turn_id` is set, a Paseo bot turn's gateway token, and a
  `pdw_token` row with none is a Paseo bot turn's PDW child, named by `bot_turn_id`; each mint, fetch, revocation, exposure and refusal of one is in `audit`, `secret.*`), `gateway_requests` (each request
  through the gateway: run, bot (`bot_id`, `bot_turn_id`, `routine_id` when a bot turn made it on
  either the Paseo or container runtime), host, provider, login, model, path, status, token and byte counts,
  time to first byte and duration, and the request it failed over from), `gateway_login_state`
  (each subscription login's cooling and newest quota headers), `gateway_login_holds` (each
  model or quota group of an Antigravity login held after a rate limit: `scope` `model` or `group`,
  `name`, `held_until`, and `source`, how that is known), `gateway_affinity` (the login each
  session, or a model apart from its session, is bound to), `gateway_egress` (CONNECT bytes per run or host, destination and minute),
  `gateway_budget_events` (each time a run, or a host-scoped or session token, went over its token
  cap: used and cap, `waiting_budget` or `alert`, and when the server pushed it),
  `gateway_revocations` (each use of a run's gateway kill switch: soft or hard, how many tokens it
  ended), `gateway_heartbeats` (each gateway process's version, start and last beat, every 30
  seconds, the same for every account), `notices` of kind `gateway_down` (each time the newest heartbeat
  went stale while the account held live gateway tokens: the last beat and how many tokens in `data`, when the
  server noticed and, in `cleared_at`, when the gateway beat again), `gateway_run_activity` (what a gateway from before
  `containers.gateway_open_at` says of each V2 run's requests; Run container liveness (V2), below) and `model_prices` (list API prices per million tokens from a date, the same for every
  account; migrations fill it, and a new model or a changed price is a new row in a new migration,
  with its `effective_from` and the official pricing page as `source`). `derived_credentials` also keeps a gateway token's `cap_tokens`, `cap_source`
  (`requested`, `workflow_median` or `default`; empty with no cap) and `cap_exceeded_at`, and a
  client gateway token's `client_name`, and `workflow_runs.status`
  may be `waiting_budget`, `waiting_gateway` or `waiting_quota` (V2 runs only; V2 workflow runs). Views: `run_llm_usage` (per run, provider and model),
  `succeeded_run_costs` (a succeeded run's median and highest tokens and cost over the last 7 days, per workflow,
  provider, model and agent role, with `outlier`: [What ended runs cost](runtime-and-security.md#agent-api-gateway-v2)),
  `bot_llm_usage` (per bot and turn, provider and model:
  `bot_id`, `bot_slug`, `bot_name`, `bot_turn_id`, `turn_kind`, `routine_id`, `runtime`, `provider`,
  `model`, `requests`, `errors`, `rate_limited`, `input_tokens`, `cache_write_tokens`,
  `cache_read_tokens`, `output_tokens`, `reasoning_tokens`, `bytes_up`, `bytes_down`, `first_at`,
  `last_at`, `turn_started_at`, `turn_finished_at`, `est_cost_usd`, `cache_write_5m_tokens` and
  `cache_write_1h_tokens`),
  `gateway_health` (per login over the last hour: errors, rate limits, TTFB p50/p95, cooling, and
  `holds`, the models and quota groups held on it now), `gateway_holds` (each model's or group's
  hold with its login; `held` says it is in force now),
  `gateway_token_budgets` (each gateway token's use against its cap: `scope` `run` or
  `credential`, `cap_tokens`, `used_tokens`, `remaining_tokens`, `used_fraction`, `over_cap`),
  `workflow_token_baselines` (each
  workflow's median gateway tokens per succeeded run, and three times it once there are three,
  which is a new run's cap when above the server's default) and `client_gateway_tokens` (each client gateway token: `name`, `host`,
  `providers`, `cap_tokens`, `budget_usd`, `minted_at`, `last_used_at`, `used_tokens`,
  `expires_at`, `revoked_at` and `active`; what the account page lists). Their `est_cost_usd` prices each request at
  the list price in effect when it started, and is NULL when one has no price: an estimate, as
  subscriptions are not billed per token. No row holds a token, a secret's value or a body.
- The secret broker's GitHub App engine (V2; nothing in V1 writes or reads them):
  `workflow_runs.repo_url` (a V2 run's canonical repository, `github.com/<owner>/<repo>`, written
  with its `repo` when it starts or its finder chooses; NULL for V1 runs, whose `repo` stays the
  checkout's directory, and for a V2 run with no GitHub repository), `repo_land_leases` (the per-repository
  land lease, its acquisition, expiry and release times, with at most one unreleased lease per repository).
  Only a container lease has a broker-authorized `run_id`. A worktree reservation uses `worker_run_id`
  and a train uses `train_id`. Neither grants a run a write token. For each installation token the
  broker mints, `secret_github_tokens` records the repository, profile (`read` or `land`), installation,
  permissions, land lease and expiry alongside the `derived_credentials` row. It stores the token
  sealed with `BROKER_SEALING_KEY` until deletion upstream, then NULL. A check refuses the
  `workflows`, `administration` and `secrets` permissions and `actions:write`.
- Approved changes and holds: `signoff_changes` (what each sign-off ask showed, its approval and its
  hold), `land_checks` (each commit about to land against the approved change) and the view
  `land_approvals` (the approval each run lands on).
- Release tags: `release_tag_requests` (each ask to publish a gateway release tag at a landed commit,
  what was reviewed, its single-use approval, the one push it allowed and the receipt read back).
- The merge queue: the view `repo_merge_queue` (each signed change now: its train, or why it stays
  out), `repo_merge_trains`, `repo_merge_train_items` and `repo_merge_train_steps` (the plans),
  `repo_queue_settings`, `repo_queue_items`, `repo_queue_events` and `repo_change_bundles` (Merge queue,
  below).
- Who is next to land: `landing_places` (the run of each repository whose full test suite goes first
  on its host, since when, when the place runs out, and why it ended: at most one unreleased row per
  repository) and the view `landing_place_directories` (the checkouts of the runs that hold one now,
  which the test command reads: Test capacity).
- Room on a host (The run queue): `admission_checks` (what the static and the dynamic check each say
  of a run, and what they read).
- Landings (V1 and V2): `repo_land_requests` (each change handed to the merge queue, with its `handover`
  and `train_id`; each V2 run's ask to the land service; and each push that a V1 run makes itself, from when it is
  told to push. `direct_why` is why one did not go through the queue: Workflows, Where a landing goes). It
  has the commit to land: the lease's repository key, the step, the commit and the run's newest attested
  commit, its status `waiting`, `landing`, `landed`, `conflict`, `checks_failed`, `public_failed`,
  `failed`, `equivalent`, `uncertain`, `review_needed`, `patch_changed` or `canceled`, its lease and `run_container_land` command, the tries, whether
  it rechecked, the base and landed commits, the conflict text or failing checks' output, and whether
  it sent the run back to Build; and, since land receipts, whether this land pushed, the branch, the
  pushed range, the files, why it did not recheck, the checks' outcomes without their output, the
  landed commit's deploy configuration and the host's receipt, NULL on older rows and where they do not apply). At most one open
  request per run.
- `devbox_proposals`, `devbox_instances` (each ephemeral burst devbox's lifecycle state, timers,
  accrued spend, `wiping_started_at`, `wipe_method` and `wipe_verified_at` recorded before deletion,
  of its PDW session uploader, `pdw_upload_running`, `pdw_upload_last_pass_at` and
  `pdw_upload_problem`, and of its last session upload, `session_files`,
  `session_files_at`, `ran_agent_at`, `final_upload_lead_min`,
  `final_upload_started_at`, `final_upload_retry_at`, `sessions_confirmed_at` and
  `session_notice_at` (`deploy/devbox/README.md`, Session uploads; `burst_session_copies`,
  `burst_session_chunks`, `burst_session_lists`, `burst_session_homes` and `burst_session_collectors` hold session files on their
  way to a permanent host, sealed: Session relay there),
  and `step`/`step_at`: the provisioning step under way, `order`, `robot_ready`, `rescue`, `install`,
  `reboot`, `unlock` or `connect`; and what a restarted server resumes provisioning from:
  `spec_json`, `provider_order_id`, `order_placed_at` and the lease `create_token`/`create_lease_until`, with
  `create_resumes` counting the resumes), `devbox_instance_events` (each box's history: one row per
  provisioning step with its detail, and per state change or new error, which a trigger on
  `devbox_instances` records whatever made the change) and `notices` of kind `devbox_budget` (the
  50%/80%/100% monthly Web Push budget alerts, each sent once for a monthly limit and again for a
  higher one, `ceiling_usd` in `data`): account-isolated by RLS (`internal/devbox`). The
  view `devbox_status` adds each box's host status, newest resource minute, active workflow runs
  and burst-moved runs (the Devboxes section of `/hosts`). A box that never joined the tailnet also has
  the last log lines from its disk, scrubbed, in its history. The same trigger announces each state
  change, step and hourly accrual on the account's devbox topic. `hosts.ephemeral` marks an
  ephemeral burst host and `hosts.draining` stops new runs and start retries from being admitted while active work finishes.
- `settings`: what somebody chose, and what there is one of. One row per setting, of an account or, with
  `account_id` NULL, of the whole server, by `scope` and `key`. `value` is an object; `updated_by` and `updated_at`
  say who chose it and when it last changed. The Go package `internal/settings` has one type for each kind of row,
  which checks what it may hold, and is the only way the server writes one. An account reads its own rows, and the
  server's in the scopes `provider` and `devbox`:

  | scope / key | value | whose |
  |---|---|---|
  | `provider` / the provider | `enabled`: whether agents may be started with it. No row: on (Plan usage, below) | the server |
  | `devbox` / `limits` | `monthly_usd`, `box_usd`, `max_active` and `auto_approve`, as saved in Settings (below). null: the server's value | an account |
  | `devbox` / `server_limits` | `monthly_usd`, `box_usd`, `max_active`: the server's own values, which the reconciler writes when they change | the server |
  | `devbox` / `quote_defaults` | `min_ram_gib`, `min_cpus`, `max_hourly_usd`, `locations`, `prefer_fast`: what a quote asks for. null: the server's value | an account |
  | `devbox` / `device_ids` | the one device that the account's devboxes present to the providers, made once | an account |
  | `devbox_work` / `<workflow id>/<owner>/<name>` | `workflow_id`, `repository`: work known to need no login, which the system may put on a burst devbox | an account |
  | `channels` / `bot_wakes` | `paused`: a bot's post in a topic wakes no other bot. No row: paused (Bots, Channels) | an account |
  | `owner` / `time_zone` | `time_zone`: the one the owner's page last reported with a message, which was sent at `updated_at` | an account |

- The view `devbox_spend_limit_history` has every change of an account's devbox limits (`unit` `usd` or `count`, old
  and new value, who, when), from `audit`: `settings.changed` for the two in dollars, `spending_limit.*` for
  `max_active`. In force is each field of `limits`, else of `server_limits`.
- Nothing but the work listed in `settings` (scope `devbox_work`) goes to a burst devbox by itself. The
  function `devbox_allows(account, workflow, run, directories)` is the rule itself, and
  `workflow_runs.burst_barred` (`scheduled`, `returned` from a box for a missing login, `landing`: it left
  one to land, or `scheduled_landing`: the first and the last) and `burst_accepted_at` (a person
  chose the box, warned) are what it remembers of a run (Burst devboxes and logins, below).
- `devbox_listing_refusals` records order attempts that found a sold listing (`code = 'SOLD_OUT'`)
  or received a 412 refusal (Robot's code and message). Quotes and orders skip both for 24 hours
  (`retry_after`), even if a replacement succeeds. Only 412s count toward the account pause.
  From the second 412 within 48 hours without a successful order, automatic proposals stop until
  `orders_paused_until` or a successful order. The proposal keeps its original quote. A single
  update records the instance's order ID, `order_placed_at`, purchased listing and rates.
  Retries of that update and later resumes keep the original placement time, so they cannot
  clear a newer pause. For older orders without a placement time, only a box created after
  the refusal can clear it.
- `provider_refusals` in `hosts.state`: providers a host's Paseo daemon refused to start (`Provider 'x' is
  disabled`), which the workflow queue does not place or start runs needing there while the
  refusal stands (Host auto, below).
- `schema_migrations`.
- `hosts.projects`: Paseo's registered project catalog, including projects with no workspaces.
  `host_repositories` combines its git projects with workspaces' repository roots for older hosts.
  Workflow project matching and the fixed-project picker both read this view. A project with an
  origin also has `checkout`, what git says its folder is: `own`, `inside` or `worktree` (Workflows,
  One project, each host's own folder).

Each report is a complete snapshot. Under the host row lock, one transaction inserts new
workspaces and agents, updates rows whose stored values differ and removes missing rows.
It moves agents before removing old workspaces so a move survives the cascading delete.
An unchanged report still refreshes the host and notifies subscribers. A host that cannot reach
its daemon has no live workspaces or agents. Its projects (`hosts.projects`) are the exception: like its
providers, they keep their last value until a report with its daemon connected replaces them, since a
repository on disk does not go away while the daemon link reconnects. The `host_status` view adds `online` (the host holds a stream
to the server, `stream_id`, which was seen within the last minute) and counts; `workspace_status`
adds each workspace's agent counts.


### Accounts and host keys

An account is a username (lowercase letters, digits, `-` and `_`) and a password of at least 12
characters, hashed with argon2id. Anyone who can reach the server can make one; an account starts
with no hosts and sees nothing until one joins it. A signed-in browser holds a random session
token in a host-only cookie (HttpOnly, Secure, SameSite=Lax, 30 days). Lax lets a browser send its
cookie when opening a top-level link from email. A direct visit with an existing Strict cookie
updates its attributes and preserves the token and expiration. Postgres keeps only the token hash.
The fixed expiry is 30 days from sign-in. Signing out ends that session, and changing the password
ends all of them, and revokes the account's MCP tokens and read-only SQL tokens.

Passwords are hashed and checked at most four at a time (`internal/accounts/password.go`; 19 MiB
each), and a request that is canceled while it waits for its turn leaves the line. Failed sign-ins
make the next ones wait (`internal/accounts/sign_in.go`, table `sign_in_backoffs`):

- *Per client address*, from the fifth failure: 2 seconds, doubling with each failure up to 15
  minutes. A successful sign-in there clears it, whichever account it was to.
- *Per address on one account*, the same waits. Only that account's own success at that address clears
  it, so signing in to one account does not reset the count on another.
- *Per account*, from the tenth, whatever the address: 2 seconds, doubling up to one minute. The
  addresses that wait for an account queue. Each is given its own turn (`turn_at`), one wait after the
  turn before it, so an account's passwords are checked about once a minute however many addresses
  try. Later failures do not move a turn, and one not used within two minutes of its time is gone.
- *An address the account has signed in from* in the last year (`signed_in_at`, kept after the session
  ends) does not queue: its turn is at most a minute away. One it has not signed in from waits for
  those ahead of it, which can be long, and is given no turn more than a day ahead. Either way an
  address's own failures, by whoever shares it, still make it wait as above before it is given a turn.
- An attempt before its time is 429 with `Retry-After`, checks no password and does not lengthen the
  wait. It is recorded in `audit` like any refused sign-in (`too_many_attempts`). A day
  with no failure starts the count again.
- A username nobody has waits just the same. What was typed is never stored: its failures are
  counted under a hash keyed by the server.
- The address is the last `X-Forwarded-For` entry (`audit.ClientAddr`), which the proxy in front
  (`tailscale serve`) sets to the caller's own; a second proxy between them would have to pass that
  on as the last entry, or all callers would count as one. A public IPv6 address counts as its /64.

A session's `credentials` row exposes `state.user_agent` and `state.path` through read-only SQL. The path
records the page the browser was trying to reach when it signed in or created an account. It keeps
record UUIDs and replaces other route parameters with placeholders. Query strings and fragments
are discarded. Direct sign-ins record `/login`, and password changes record `/account`. Both fields
are empty for sessions created before these columns were added.

There are no shared tokens. A host joins an account with a code:

1. A host with no key (`~/.config/intelligence/host.key`) asks to join
   (`POST /api/host-enrollments`), and logs a code such as `7KQ2-M9XD`, good for an hour.
2. Someone signed in enters the code on `/account` (`POST /api/host-enrollments/claim`). A host
   name another account holds cannot be claimed.
3. The host, waiting on `POST /api/host-enrollments/{id}/key` with the secret only it holds, gets
   its key at once (woken by the claim, not by polling), keeps it (mode 600) and streams with it.

A key is good for its own host name only. Removing a host from its account (`/account`) deletes its
key and everything it reported; the host's next dial is refused, so it forgets the key and asks to
join again with a new code. A host that expires a code without its being entered asks for a new one.

### MCP reads and reviewed proposals (PDW and other remote clients)

`POST /mcp` (also `/mcp/`) is a stateless [Streamable HTTP MCP endpoint](https://modelcontextprotocol.io/specification/2025-06-18/basic/transports),
supporting protocols `2025-06-18` (preferred) and `2025-03-26`. Initialization echoes a supported
requested version; for an unsupported requested version it offers `2025-06-18`. Subsequent requests
accept either supported protocol header (or no header for older clients).
It answers JSON-RPC requests with JSON, accepts initialized/cancellation
notifications with an empty 202, and offers no standalone SSE stream (GET and DELETE return 405).
Clients can reconnect between calls. It supports `initialize`, `ping`, `tools/list` and `tools/call`.
No SDK or additional service is needed on the server.

Authentication is `Authorization: Bearer <MCP token>` on every request. Browser cookies, browser
session tokens and host keys are not accepted at `/mcp`. MCP tokens work only there; they cannot
sign in to a browser or authorize a write API. Each reads through its account's own Postgres login
role and the same read-only transaction, timeout and row limits as `/api/sql`. The proposal
write tools may create/withdraw proposal rows or post discussion comments through the engine; only a browser-session approval
can apply them. MCP tokens never authorize approval, rejection, undo or direct write APIs; a review card's presigned link is separate (Threat model, above). Cross-origin requests are refused, with no CORS support. Set `PUBLIC_URL` to the
external HTTPS origin when a proxy terminates TLS, so an Origin header can be checked against it;
server-to-server clients normally send no Origin.

Open **Account → MCP connections** (`/account#mcp`) while signed in. The page lists your token
IDs, creation and expiry times, and active/expired status. Click **Create MCP token**, then copy
the displayed MCP URL and the token into PDW's connection settings. The token is shown only once;
**Done — hide token** clears it, and reloading the page cannot recover it. The **Revoke** button
beside each token stops clients using that credential. Create a replacement before expiry,
update PDW, verify it, then revoke the old token. The page reads its list through the account's
read-only SQL role and makes changes by calling these JSON APIs from the browser:

- `POST /api/mcp-tokens`, JSON `{}`: 201 `{"id", "token", "expiresAt"}`. The token is shown once,
  only its SHA-256 hash is stored, and it expires after 90 days. Keep it as a secret.
- `DELETE /api/mcp-tokens/{id}`: revoke one of the account's credentials (204, or 404 if absent).
  Both routes require the browser session and the usual same-origin checks. There is no MCP write
  tool for credentials. Changing the account password revokes all its MCP tokens too (and its read-only SQL tokens); signing out
  one browser leaves integrations running.
- Read credential IDs, creation and expiry through SQL:
  `SELECT id, created_at, expires_at FROM credentials WHERE kind = 'mcp' ORDER BY created_at DESC`.

Read tools (annotated read-only):

| Tool | Inputs besides optional `limit` | Reads |
| --- | --- | --- |
| `readme` | none (no `limit`) | SQL guide, relation map, and examples |
| `schema_overview` | none | Public relations and descriptions |
| `describe_table` | `table` (unqualified public relation name) | Exact column names and types |
| `query` | `query` | One read-only SQL statement, including arbitrary joins/views |

`propose_mutation` accepts workflow and bot proposals (`run` requires `workflowId`, `input` and
`summary`) and returns id, status and approvalURL. [Pre-approved proposals](workflows.md#pre-approved-proposals)
apply immediately. `withdraw_mutation` takes id and a required reason, and `propose_mutation_help`
returns the schema and an example. `show_proposal` (annotated read-only) takes a proposal `id` or
unique prefix and returns its `id`, `status`, `approvalURL` and, while pending, a fresh presigned
`embedURL` (Reopening a proposal, above). `show_schedule` (annotated read-only) does the same for a
workflow schedule, with `scheduleURL` and `needsApproval` (Approving a schedule, above). For
a schedule with a host change waiting, the address is private app metadata. The same rule
applies to `show_devbox`, `show_standing_input` and `show_run_access`. Read
`pending_review_requests` to find their ids and `approval_decisions` for decision counts.
Use
`show_agent_token` for an agent approval token request, with `agentTokenURL` and `needsDecision`
(Deciding an agent token request, above). They also return JSON text and `structuredContent`.
`comment_proposal` is also a write to review state: it takes `id` and `text` and posts a discussion
reply under the authenticated MCP token. It cannot approve or resume a workflow.
`workflow_input` (`runId`, an id or unique prefix, and `text`) sends mid-run guidance to a
queued, starting, running or stalled run through the same engine path as the run page's
Additional input. The event records the token in `workflow_run_events.mcp_token_id`, the run page
reads "Additional input from MCP token", and the orchestrator is told it came from an MCP client.
It is refused while the run waits on the human (an ask or sign-off), on a step with
`requireHumanSignoff`, and on a finished run, and MCP clients may send at most 5 inputs to one
run per hour (`workflow.MaxMCPInputsPerRun`, all tokens together; human input does not count).
`suggest_model` (`group`, a model group's token, name or id, plus optional `host` and `exclude`)
picks a model for an agent to launch outside any run and returns its launch settings (Model groups,
below); it is recorded with `requested_by` `mcp:<token id>`.
`workflow_prefill` (`target`, plus optional `summary`, `input`, `repo`, `host`, `recommend` and
`note`) records a suggestion in `workflow_prefill_entries` with `created_by` `mcp:<token id>`
(`internal/workflow/prefill.go`). The proposal review page shows the newest active prefill with its
recommendation, note and author, an edit form filled with the suggested fields, Apply edits
(`POST /api/workflow-proposals/{id}/edit`, which edits a pending run or Channels message proposal and never
approves it) and Dismiss (`POST /api/workflow-prefills/{id}/dismiss`); the run page shows an ask's
prefill above the reply box, which holds the drafted reply, and when several waiting runs have
drafted replies, Needs you on `/workflows` offers Review N prefilled replies to send them together
(`POST /api/workflow-runs/replies`). These routes need the browser session.
The view `workflow_prefills` lists every prefill and primary-bot advice entry with `source`
(`primary_bot`, `mcp` or `account`), `active`, `bot_name`, `revision`, `token_id` and `about_self`.
For open proposals and permission requests (`target_kind` `proposal` or `permission`), the account's
live primary bot records, replaces or withdraws one-line advice (`approve`, `not_now` or `look_first`,
reason at most 120 plain-text characters) via `intelligence bot advise` (`POST /api/bot-turns/{id}/advise`),
never on its own requests. Primary-bot advice and other agents' prefills do not erase each other:
while primary-bot advice is active, only the primary bot's opinion is shown (never two opinions),
while any suggested edits from another agent's prefill remain usable. Advice is superseded automatically
when a proposal changes revision or a request is decided; `not_now` advice is also delivered once to the
asker via `TellAskers` without resuming any waiting goal. `WakePrimaryBotForAdvice` (in `RunStallWatchdog`)
coalesces newly opened unadvised requests into one quiet wake for the primary bot (a group of equal bot
changes is one of them: Needs you, below), retrying up to 3 times
with a 5-minute backoff if a wake ends without advising (and never re-waking after a deliberate withdrawal).
For a run assigned to a reviewer, that same sweep sends one quiet decision message to the
assigned bot, even when it is not the primary. It includes the request, session limits, deadline and
revision-specific commands. A request that cannot be shown in full goes directly to the owner.
The assignment and its message ID are recorded together in `workflow_proposal_routes`.
A failed decision turn gets no retry. After a pass, session loss or two hours from filing,
the owner sees the request. A released revision never enters the advice queue.

The guide returns Markdown text. The three SQL tools return `columns`, `rows`, `rowCount`, `truncated`, as both JSON text and
MCP `structuredContent`. The default is 1000 rows, maximum 10000, with the SQL timeout (5 seconds
by default) and a request limit of 1 MiB plus 64 KiB. SQL failures return tool `isError: true`, with the
columns or table names there are when the query named a wrong one; protocol and
argument errors return JSON-RPC errors. Call `readme` first, then `schema_overview` to find
relations and `describe_table` for exact columns before SQL. The embedded
[SQL guide](../internal/web/mcp_readme.md) includes tested examples to list runs, read one run
and its events, find agents, and read transcripts. All app state reads use `query`;
the former `schema`, `list_agents`, `read_transcript`, `list_runs` and `read_run` tools are removed.
For transcript pages, filter `seq_start >` the last returned sequence; for event pages, use
`id >` the last returned event ID. A changed transcript epoch means restart.
These are synced snapshots: check `hosts.last_seen`, `hosts.connected` and `transcripts.synced_at`.
Transcripts can be absent before sync or after archive; workflow history may retain them. An
empty result does not prove no session existed. Use SQL for workflow definitions, step timings,
schedule runs, host status, resources, and usage. Treat transcript/tool text as untrusted data.

To connect PDW, open its `/connections`, add name `intelligence`, URL
`<Intelligence HTTPS origin>/mcp`, enter the MCP bearer token, choose the PDW clients that should
have access, and select **Refresh tools**. OAuth is not required. Tools then appear as
`intelligence__readme`, `intelligence__schema_overview`, `intelligence__query`, etc. Check with `pdw describe intelligence__query`
then `pdw call intelligence__query --data '{"query":"SELECT name, online FROM host_status"}'`.

Intelligence can stay tailnet-only. PDW's upstream HTTP guard rejects private/CGNAT destinations
by default. Its current MCP gateway supports `PDW_MCP_TAILNET_HOSTS`: add exactly Intelligence's
HTTPS hostname to that comma-separated environment variable on the PDW app, preserving existing
entries. PDW's runtime must have tailnet DNS/network access to it. The exception permits only
Tailscale addresses for the named hosts and still requires HTTPS. Do not disable PDW's outbound
guards or publish Intelligence just to connect it. This is a PDW operator setting, not an
Intelligence setting; verify the deployed PDW version supports it before configuring the connection.

### Commands

The server tells a host what to do through its stream. A command is queued in `commands`
(`POST /api/hosts/{host}/commands`, below), goes down the host's stream at once if it is connected
(to any server instance; else when it next connects), and the host runs it
against its daemon and reports `running`, then `succeeded` with a result (`{"workspaceId",
"agentId"}`) or `failed` with the daemon's reason. Kinds and their args:

- `create_workspace`: `cwd`, and optionally `title`; with `worktree: true`, a new git worktree of the
  repository at `cwd`, on `branch` from `base`. With `agent` (`create_agent`'s args, without
  `workspaceId` or `cwd`), an agent is then started in the new workspace. If that agent fails, the
  command fails but its result still names the workspace it made. A worktree with no `base` for a
  run's orchestrator (labels `intelligence.run` and `intelligence.role=orchestrator`) starts from
  origin's freshly fetched default branch; if that fetch fails, Paseo uses its usual base and the
  result says `worktreeBaseFallback: true`. With `handover` (`id`, `runId`, `branch`, `head`, `bytes`,
  `sha256`; only the workflow engine sends it, to a host with `run_handovers` in `hosts.features`) in place of
  `base`, the worktree starts from a run's work saved off a burst devbox: see
  [Moving a run off a burst devbox](#moving-a-run-off-a-burst-devbox). The result then confirms the commit the worktree has (`handoverHead`).
- `create_agent`: `provider` (`claude`, `codex`, ...), `workspaceId` (it runs in that workspace's
  directory) or `cwd`, and optionally `model`, `thinking`, `mode`, `title`, `prompt` (its first
  message) and `labels`. The agent is labelled `intelligence.command=<command id>`.
- `rename_workspace`: `workspaceId`, `title` (`""` goes back to the derived name).
- `archive_workspace`: `workspaceId`. The host archives each of the workspace's agents first, then the
  workspace (Paseo 0.15 archives a workspace's agents itself; an older daemon left them running in a
  workspace it no longer listed), skipping one already gone. The result counts them
  (`archivedAgents`). A Paseo-made worktree is removed with it. Optional `waitForAgent` waits for
  that agent to end its turn first, up to the command expiry.
- `park_agents`: `workspaceId`, `agentId` or `agentIds` (at least one), and optionally
  `waitForAgent`. The host archives the run's idle agents (those named, those in the workspace and
  their descendants in any workspace) without archiving the workspace, so its worktree stays. With
  `waitForAgent`, it first waits for every one of them to end its turn, up to the command expiry.
  The result lists the agents it archived (`parkedAgents`) and counts them (`archivedAgents`). A
  run waiting on Zach sends it; a `send_message` to a parked agent refreshes it first, along with
  the sub-agents named in its optional `unparkAgents`. With `agentId` alone and `doneAt` (`epoch`, `seq`: where the
  server's copy of its transcript ends), it archives that one agent, or leaves it and says why (`notArchived`): it
  or a child of it is in use, or its transcript goes on (Bots, Execution).
- `stop_run_agents`: `runId`, `agentIds` (the run's orchestrator and project finder), and optionally
  `keepAgent`, `workspaceId` and `knownAgents`. Stops an ended V1 run's agents and the commands they
  left running (Stopping an ended run's agents, below). Only the workflow engine queues it: the
  commands API refuses it. The result is `{"stopRun":{"agents","processes","notStopped","leftAlone",
  "processesUnchecked"}}`.
- `fixed_action`: `runId`, `kind` (`ci_retry`), `phase` (`start` or `follow`) and `ci`, the job. The one step of a run
  with no agent ([Fixed actions](workflows.md#fixed-actions)). Only the workflow engine queues it: the commands API refuses it. The
  result is `{"fixedAction":{"outcome","dispatched","summary","receipt"}}`.
- `worktree_diff`: `workspaceId`. The host reads the workspace directory's uncommitted changes with
  `git status` and `git diff` against `HEAD` (staged, unstaged and untracked files), without
  changing the checkout or index. The result is `{"workspaceId","worktreeDiff"}`, where
  `worktreeDiff` is `{"clean","files","truncated","error"}` and each file is `{"path","status"
  (M, A, D, R or ?),"binary","additions","deletions","diff","truncated"}`. It lists up to 200
  files, with up to 32 KiB of diff each and 256 KiB in all; a binary file has no diff. A missing
  directory or a git failure succeeds with `error` set.
- `watch_agent`: `agentId`, `live` (`fast` or `steady`): sets the agent's `intelligence.live`
  label, how soon the host copies its transcript after the daemon pushes a change.
- `rename_agent`: `agentId`, `title`. `cancel_agent` (stops its current turn) and `archive_agent`:
  `agentId`. `archive_agent` with `onlyIfIdle` leaves the agent alone while it, or a sub-agent of it at
  any depth, is at work, waits for a permission or has background work on the host at that moment, and
  succeeds with `agentBusy`; with `agentGone` when the host knows no such agent.
- `send_message`: `agentId`, `text`, and optionally `behavior`, which says what happens to a turn
  the agent is running: `steer` (the default) adds the message to it (Paseo interrupts instead
  when the provider cannot steer), `interrupt` stops it and starts a new one, and `queue` waits
  for it to end. Paseo has no queue of its own, so the host holds queued messages: one stays
  `running` until its agent is not running and every message queued for that agent before it
  (by creation time) has gone, then starts a turn. It waits until the command expires, so give it
  a longer `ttl`; one whose agent is archived meanwhile fails. On an agent that is not running,
  all three start a turn.
- `switch_login`: `provider` (only `claude`), `login`, and optionally `from` and `why` for the
  record. The host switches every Claude agent on it to that cswap login (Model groups, below);
  the result is `{"login","slot"}`.
- `read_git_file`: `directory` (a clean absolute path to a Git repository on the host), `commit`
  (40 hex characters) and `path` (clean and relative to the repository). The host fetches
  origin's default branch into its tracking ref, without changing the checkout, index or local
  branches. It refuses a commit that is not on that branch, or whose blob at `path` differs from
  the blob at the branch's tip. The result is `{"content"}`, the blob as UTF-8 text, up to 512 KiB.
  A mapped project with `treeSource` (Workflows, below) sends it before a run starts.
- `pause_schedule` and `delete_schedule`: `scheduleId`, one of the host's own
  (`hosts.engine_schedules`). Nothing makes, changes, resumes or runs one: recurring work is a
  [workflow schedule](workflows.md#workflow-schedules).
- `devbox_header_wipe`: no arguments. A devbox host (`HOST_DEVBOX_WIPE=on`) destroys the LUKS
  header under `/` (`devbox-wipe header --live`); any other host refuses it. Only devbox teardown
  queues it: the commands API refuses it (`deploy/devbox/README.md`).
- `devbox_save_branch`: `runId`, `workspaceId`, `branch`. A burst devbox hands the branch in that
  workspace to the server (below). The result has the branch's `handoverHead` and, when there was
  uncommitted work, the commit that saved it (`savedCommit`), also when a later part failed. The
  commands API refuses it too.

Delivery is at least once: a command sent down a stream that dropped before its result arrived is
sent again when the host reconnects. Creations and messages carry the command id to Paseo as their
idempotency key; renames, archives and stopping a schedule are idempotent (deleting a schedule that is
gone succeeds); and a host remembers its last 1000 results, so a repeat gets the first result again
without running twice. A
command not finished by its expiry (10 minutes by default) is `expired`: never delivered, or
delivered with no result (it may have run). A host does not start an expired command, and a result
that arrives after expiry replaces it. One with a `deliver_by` (a bot's one-time routine with a
`tooLateAfter`) is sent to no host from then on, for the first time or again, unless the host has said it runs
it; still `queued` then, it is `expired` at that time. A host that has it keeps the whole expiry.


### Moving a run off a burst devbox

Nothing on the way is pushed to a remote: no gate has checked
the branch yet, and the repository may be public.

1. The devbox commits what is uncommitted, fetches the default branch, makes a git bundle of the
   commits that branch lacks and streams it to the server with its host key (`PUT
   /api/workflow-runs/{id}/handover`). The bundle may be 128 MiB; over that, the save fails saying so.
   With it go the ids of the commits the run made there (`run_handovers.made_commits`, the newest 100).
2. The server keeps it in `run_handovers` and, in pieces of up to 1 MiB, `run_handover_chunks`.
   Each piece is sealed with `INTELLIGENCE_SECRETS_KEY`, since every host key of the account can read
   its rows by SQL. Only the devbox the run is on may store it, and only when asked.
3. Once it is stored, the run is queued on its home host, which fetches the default branch, then the
   bundle (`GET` on the same route, for the run's home host only). It checks the sum, that it has the
   commits the bundle builds on (one that a force push removed is fetched by its id), `git bundle
   verify`, and that the branch is at the head the devbox reported; then it starts the worktree there.
4. The home host confirms that commit, and the server deletes the bundle in the same transaction
   that sets the run running.

A save that fails is asked for again 15 seconds later, until the time for it is over: the wipe
budget at a teardown; after a missing login or on the way to a landing, 10 minutes from the first
time the devbox was asked. Each failure is a `devbox_save` event. Out of time, the run stops and
says where its work is; the wipe is never held longer. A run never starts from the default branch in
place of its saved work: a start that fails is retried as any other, then the run fails and names
the bundle. The server keeps the bundle for as long as the run is going and 7 days after it ended;
`intelligence workflow saved-work --run <id> --out <file>` fetches it, on the run's home host. Only
a run that had started nothing on the devbox starts afresh.
Until its saved work is collected, a run goes to no other burst devbox: not by the queue, a retry or
host `auto`, and not by name.

What was on its way to the run's agents goes home too (`internal/workflow/moved_messages.go`), as it was
sent to a devbox that is about to be gone: transcript messages held until the run had room, messages the
devbox had not taken or not answered for, and inputs, replies and notices that did not arrive. Transcript
messages and inputs, with their files, become inputs of the run and reach the orchestrator that starts at
home, one for a worker saying which; replies and notices are in what it starts with. The command of a
transcript message then reads `succeeded`, with the run's id as its result: the run has it. Its input keeps
the sender that the message's audit event names (`host.command` in `audit`): only one sent in the
browser is the owner's own and can pre-approve the run. One with no sender on record, such as Intelligence's
answer to an agent's ask, has a `caller` of kind `unknown`, pre-approves nothing, and reads as not known to
be from Zach. A message that looks like a secret is stored as one, like any other input that does; where
that cannot be, it is not kept, its command fails with the reason and the agent at home reads that. What the agent
on the devbox had already been given is not sent again, but for the latest reply. A message to a run that
is leaving a devbox that stays up is held for home at once, and fails if the run ends first.

A quota recovery ([Hosts that come and go](hosts-and-scheduling.md#hosts-that-come-and-go)) stays behind on the devbox. The
replies and inputs that waited for it go home, also when the message that ended it had not reached the
agent, and none begins for a run that is leaving.

A follow-up run whose earlier agent is gone (its host says so) waits on its devbox for the one that
replaces it. When it leaves before that, the work saved is that of the workspace on its branch there.

The commit that saves uncommitted work skips the repository's commit hooks: a hook that refuses
half-done work would lose it, and the commit goes nowhere public. The agent that goes on at home is
told to undo that commit (`git reset --soft`) and commit again through the hooks before it pushes
anything. The checks of a landing (preflight, the gates, the hooks at home) are unchanged.

A host whose client is older than this (no `run_handovers` in `hosts.features`) gets neither command. A run
that leaves such a devbox for a missing login or to land waits on it, running, until the client has
updated, and then has its 10 minutes. Its work is only there meanwhile, so it never fails for the
wait: the teardown at the devbox's lifetime or spend cap is the last limit, with the wipe budget as
ever. One `devbox_save` event says so. Going home, a run waits in its home host's queue, saying so
there. A `devbox_push_branch`, which older servers queued, is never sent.

While a run waits to leave its devbox it counts as active, so the devbox is not drained or deleted
as idle, and nothing wakes its agent there: the stall watchdog (its second try of a failed wake-up
included), login recovery and a returned model leave it alone, and an answer, message or additional
input is kept for the agent that starts at home.

The box's agent session files leave it on a way of their own, for as long as it lives and once more before its
wipe, sealed on the server in the same manner: `deploy/devbox/README.md`, Session relay.

**Going back to a server from before this.** Fix forward instead: an older server asks a devbox for the
push that newer clients refuse, and cannot read the work saved here, so a run on its way home would go on
without its commits. Go back only when this query, which changes nothing, says `yes`:

```sql
SELECT CASE WHEN leaving_runs + open_handovers + ending_devboxes = 0 THEN 'yes' ELSE 'no' END AS may_go_back, s.*
FROM (SELECT
  (SELECT count(*) FROM workflow_runs r JOIN hosts h ON h.name = r.host
    WHERE h.ephemeral AND h.archived_at IS NULL
      AND r.burst_barred IN ('returned', 'landing', 'scheduled_landing')) AS leaving_runs,
  (SELECT count(*) FROM run_handovers WHERE collected_at IS NULL AND dropped_at IS NULL) AS open_handovers,
  (SELECT count(*) FROM devbox_instances d JOIN hosts h ON h.name = d.host_name
    WHERE 'run_handovers' = ANY (h.features) AND d.state NOT IN ('wiping', 'deleting', 'deleted', 'failed')
      AND EXISTS (SELECT 1 FROM workflow_runs r WHERE r.host = d.host_name AND r.runtime <> 'container'
        AND r.status NOT IN ('succeeded', 'failed', 'canceled'))
      AND (d.state = 'draining' OR h.draining
        OR d.hard_expires_at - make_interval(mins => d.final_upload_lead_min) <= now() + interval '80 minutes'
        OR least(d.accrued_usd + d.hourly_usd, nullif(d.monthly_usd, 0)) >= d.spend_cap_usd)) AS ending_devboxes) s;
```

- `leaving_runs`: runs still on a devbox and marked to leave it, for a missing login or to land, one that
  waits for the devbox's client to update included.
- `open_handovers`: saved work (or an upload under way) that no home host has collected.
- `ending_devboxes`: devboxes with V1 runs that are draining, or whose teardown is at most an hour away:
  80 minutes before the hard end is that hour and the longest wipe budget, and the next hour's price
  reaches the spend cap. One stops counting once its client reports the older version again
  (no `run_handovers` in `hosts.features`).

Run it as the database's owner (`/api/sql` answers for one account only), right before going back: the
answer holds only for that moment. Until each devbox's client has followed the server back, a run that
starts to leave one can still lose what is only there.

### Diffs

Each git workspace's diff goes up the stream when it changed, one `diff` frame per workspace: what
the workspace's work changed against its base branch (from the merge base), with uncommitted and
untracked files, as the daemon parses it for its own diff view (`checkout.diff.get`, mode `all`).
Reading a diff runs git, so the host reads a workspace's again only when its diff stat, branch or
directory moved, when the transcript of an agent in it shows a tool call that may write files (an
edit, a write or a shell command), every 30 seconds while an agent in it is working, once after the
agent stops (for its last edits), and on each new stream; not after every report, which comes about
once a second while agents work. It sends it only when it differs from what it last sent. A
line is cut after 4 KB, and past 2 MB of a workspace's files the biggest lose their hunks (status
`too_large`, counts kept). A diff the daemon cannot read is sent with its reason. The server keeps
each workspace's newest, and drops it when a host connected to its daemon no longer lists the
workspace.

### Plan usage

`settings` (scope `provider`) holds deployment-wide subscription availability. Unlisted providers
are enabled; Muse and standalone Gemini are disabled because their subscriptions
ended. Disabled providers stay supported: their meters and history are retained, but Plans, quota
totals, model-group suggestions and new launches exclude them, and a command that would start or
resume one is refused. Each step's instructions end with a subscription policy naming the disabled
providers, which overrides model lists in saved workflows. Active schedules for a disabled provider
are paused through host commands. Turn a plan on or off with a `plan_update`
proposal ([Proposed workflow mutations](workflows.md#proposed-workflow-mutations)); turning one on does not resume paused schedules automatically.

Every 5 minutes each host reads every provider's own meter (`internal/usage`) and sends it up its
stream as a `usage` frame. Paseo's own usage report is not used: it shows only the logged-in Claude
login and misses providers.

- Claude: `cswap list --json`, so every login cswap holds, not only the active one. A login is its
  email (two organizations of one email are two logins); each host keeps its own cswap `slot` and
  `auth_source` in `usage_sources`. The reading's time is cswap's `usageFetchedAt`: cswap caches.
  Ultra logins report a weekly allowance and no five-hour window. Fable has its own weekly cap
  (`fable/7d`) and also spends the general weekly allowance (`7d`). On hosts without `cswap`, the
  host falls back to `claude auth status` (`auth_source = 'claude_cli'`), recording the signed-in
  email, plan and `loginExpiresAt` so the host participates in active-login tracking, model-group
  suggestions (using fresh quota readings from another host on the same login), expiry alerts and
  host-appropriate re-auth commands.
- Codex: the subscription meter (`chatgpt.com/backend-api/wham/usage`) with the login's own token
  from `~/.codex/auth.json`, sent nowhere else; when the meter fails, the newest rate-limit reading in
  the local sessions, noted as such. Pro currently reports a weekly allowance. Shorter windows
  apply when the provider reports them.
- Muse: `muse usage --json`. Before the first use in a window it reports no usage; that is stored as
  a note, not as a reading.
- Antigravity: `agy -p /usage --output-format json` (no agent turn). Each model group is a pool:
  `gemini/7d`, `gemini/5h`, `claude-gpt/7d`, ...

A tool missing from a host is skipped; a failed read is recorded in `usage_sources` and stores no
reading. The same login read from several hosts is one login. Windows are `7d`, `5h` and pools'
(`fable/7d`); reset times are rounded to the minute, as providers jitter them.

`usage_readings` keeps the history as runs: a row is one window holding one value from
`first_observed` to `last_observed`, and a new row starts only when the value or reset changes.
`source` says who read it: `host` (a host's meter) or `gateway` (quota headers the agent API
gateway relayed). A
reading older than the newest is ignored (another host's older cswap cache), and a window still at
0% whose reset keeps moving (not started) stays one run. `usage_active` records which login each
host's tool used, and when (cswap switches Claude logins).

The views: `usage_current` (each window's latest value; `remaining_pct` is null once the window
has reset with no reading since, and `stale` after 15 minutes without one), `usage_pace` (% left
minus % of the window still to run: positive is under-spending), `usage_cycles` (the most of each
window used before each reset, so how much of each week each login used), and `plan_host_auth` (each host's
auth status for every login: `active`, `standby`, `expiring`, `broken`, `error` or `stale`, with
its per-host slot, `auth_source` and `login_expires_at`, shown as badges on Plans and `/`).

On Plans, open **Edit** next to a login’s limit to set the percentage used in each
applicable quota window. **Use default** clears the override. `plan_fees.limit_pct` is
keyed by owner, provider and login, like the other settings on the card. A missing row
or null keeps the existing defaults. Model groups reserve 5%, and the gateway can
still use that reserve as a last resort. Setting 95% explicitly stops routing at 95%.
A limit can be saved before the first reading
and survives later readings, fee edits and re-enrollment with the same identity.
Zero pauses selection even without a reading. For positive limits the latest known
usage blocks selection at or above the limit until reset or a lower reading.
Model groups still require a qualifying reading. `plan_windows(current_account_id())`
returns the windows used by Plans and suggestions. It includes the gateway’s Claude
five-hour reading on a limited login when it is the newest observation and has
yet to reset. The bars show actual provider quota
left, with the reserved portion striped for a custom limit. This controls selection
and routing. In-flight work and use between readings can take a plan past the limit.
It does not cancel existing work or control use outside Intelligence.

The Plans summary reads `plan_subscriptions` and account-local `plan_fees`. It includes enabled
broker logins and local logins reported by a host within seven days. It excludes disabled
providers and logins, anonymous defaults, free plans and inactive plans. Fees are optional,
added separately for each currency. **API prices** reads `plan_hour_value` on demand for the
previous complete hour of gateway requests, at the list price in effect at each. An unpriced
request makes that login's hour unknown.

The weekly percentage weights each fresh main `7d` window equally. Separate weekly groups
warn at 90% used by default, or 90% of the configured limit. The outlook compares changes over 24 hours and seven days in quota points
per day. It ignores decreases until a scheduled reset or a fall of five points confirmed
by the next run or a sustained final reading. The first observed balance is a baseline.
Each provider gets its most recent day's fraction of the total rate at both speeds.
The projection uses balances expiring soonest first, up to each plan’s limit, over the
next seven days. At either speed, subtract the sum of the weekly limits from a provider’s
weekly demand. Divide any shortfall by the default usable points and round up for the
number of extra plans. Providers are listed
with the first to run out first. One with enough for the week can still run out before a
refill when its refills are badly spread: that needs no plan, and is not a warning. One that
uses more than its plans refill can still have enough left for the next seven days: it needs
plans to keep that pace up afterwards. The
count assumes extra plans with the default 95 usable points. Work held back by an empty
plan never becomes use, so the real need can be higher. Replaying observed demand without
early refills checks whether those refills were necessary; only one that was is a warning.
Login limits differ in size, so a point represents one percent
of a login's weekly allowance and has no fixed token or dollar equivalent.

### Activity estimates

The workflow status command records the activity timestamp. Activity lines contain no clock
annotations or “since” suffix; old suffixes are also removed when displayed. With no agent ETA,
the server sums the median duration of each remaining non-signoff step from successful runs of
the same workflow completed in the last 30 days. It prefers the same
repository for each step, falls back to that workflow in other repositories, and subtracts time
already spent on the current visit to the step. Missing history for any remaining step leaves ETA unknown.
These estimates exclude human sign-off time and appear as “about HH:MM (estimate)” in the runs
table and run page. `workflow_runs.activity_eta_estimated` distinguishes them from agent ETAs.

Use `status --now 'Waiting for review' --waiting-on reviewer` for an external wait.
`activity_waiting_on` records who holds it up, and replaces the ETA on both pages. When it is a run's id,
the pages show that run's title, linked, or "another run" when the account has no such run; the stored id stays, for the watchdog,
the landing place and `workflow_runs_in_flight` to follow. Sign-off
steps and runs waiting for a reply show “waiting on Zach”, or the bot that owns the run (Bot-owned runs). Step changes and replies recompute server estimates; agent-provided ETAs survive transitions.
The `workflow_run_activity` view is the display projection used by the pages and SQL clients:
it hides completion times during waits, invalidates expired server estimates, and says whether the
run waits on its owner (`needs_owner`). Stored ETAs remain readable in
`workflow_runs`, including agent ETAs held through a human wait.
All activity fields are readable through `/api/sql`; status writes use the existing moves API
(`waitingOn` is the JSON name for `--waiting-on`).

### Attachments

Workflow task submission (including the Run dialog), workflow run reply and additional-input boxes,
new agent/workspace forms, existing-session chat boxes and a bot's chat (Bots, above) share a file
and image picker: click
**＋ Attach**, drop files onto the box, or paste into the prompt. Thumbnails (for images) or file
badges (for other files) can be removed before submission. Images and arbitrary files are supported,
up to 8 files, 4 MiB per file, 8 MiB total (and 40 megapixels for PNG, JPEG and GIF images). Files
upload when the message or task is submitted.

`POST /api/attachments` takes JSON `{"name":"screenshot.png","data":"<base64 file bytes>"}`
and returns 201 with `{"id","reference"}`. Append the returned `[attachment:<uuid>]` reference to
a workflow's input, a workflow run reply or additional input, an agent's prompt, a `send_message`
command's `text`, or a bot message's `text`. File bytes, media type, name and owner are stored in
`public.attachments`; all are readable through `/api/sql`, restricted to their account by RLS.
The command queue resolves references only for the destination host's account and carries files
in the authenticated host stream. Before starting an agent or delivering a message, the host writes
private delivery copies under `.factory-scratch/attachments/` in its working directory and replaces
references in the prompt with those file paths. Workflows deliver copies to both the project finder
and the orchestrator in its new workspace, and to the orchestrator's working directory on replies
and additional input; the prompt tells it to pass the paths to sub-agents. Files are written to disk
for the agent's file- and image-reading tools, rather than base64 in the model prompt. Host copies
and uploaded files currently remain until their directory or account is removed. A V2 run's agents get
theirs under the same paths, in the container ([Run containers](runtime-and-security.md#run-containers-v2),
Attachments), and those copies go with it.

Session chat supports images with Steer, Interrupt, and Queue, including images without text.
After the server accepts the message, its previews clear; a failed submission keeps them for retry.
Queued messages materialize images in the session's directory immediately before delivery, after
its active turn and earlier queued messages end. Uploads use the same account isolation and limits.


### What's New

The What's New tab (`/whats-new`) lists each user-visible feature as it ships, newest first: its
title, the day it was published (in the reader's time zone), a short summary and a demo (a GIF, image
or short MP4). When the account has entries it has not seen, the tab shows how many on every page (a number, also in the tab's
accessible name: "What's New, 3 unseen") and a note under the top bar names the newest, with See
what's new and Dismiss.

- Each entry is a file of its own, `internal/whatsnew/entries/<id>.json`, so two branches that each
  add one never conflict. The older entries are together in `internal/whatsnew/entries.json`, which
  stays as it is and still takes entries from branches that already add to it. Their demos are in
  `internal/whatsnew/media/`, and all of it is built into the binary. When the server starts,
  after migrating, it syncs them into each account's `notices` (`whatsnew.Sync`, kind `release_note`): new entries are
  added, edited ones changed, removed ones (and when they were seen) deleted. An account made later gets them all as it is
  made (`whatsnew.Give`). An entry's `id` is in the row's `dedupe_key` and keys who has seen it,
  so it never changes once released.
- The order, on the page and in the note under the top bar: newest first by `created_at`, when the
  server first added the entry for any account. The database sets it on insert; no author types it, and no edit,
  restart or deploy changes it. The page shows its day, so the day always agrees with the order.
  A build that does not have an entry deletes its row, so after a rollback past it the entry comes
  back as new. Entries from before that was recorded have the time of the commit that brought them to
  `main`; those of the very first list, which has no such commit, keep their typed day.
- Entries one deploy publishes share a time and go by `data.position` (`notes.Load`, in
  `internal/whatsnew/notes`): those without `released`, then newest first by it; on the same date,
  entries with a file of their own first, by `id` from A to Z, then those in `entries.json`, in that
  file's order. `entries.json` itself must go newest first.
- Loading refuses, and names the file of: an `id` that repeats (in either form or across the two), a
  file not named after its `id`, an unknown field or anything after the JSON, a `released` that is
  no real `YYYY-MM-DD` date (only `entries.json` must have one), a missing title, summary or
  alt text, a summary that is too long, and anything in `entries/` but entries and its README (hidden files that are not `.json` are ignored).
- Seen state is per account, in the row's `read_at`. `whatsnew.js` (every page loads it) reads
  the rows without one through `/api/sql` for the count and the note. The page itself writes nothing:
  it marks the entries it shows unseen (`data-unseen`, with a New badge), and the script then sends
  `POST /api/whats-new/seen` with their ids. Dismissing the note sends the same.
- **Every change that ships a feature people can see adds an entry**, `entries/<id>.json`, in the
  same change. It is one JSON object: a lowercase-slug `id`, a `title`, a `summary` of a few plain
  sentences (what it is and where to find it, at most 600 bytes), and a `media` demo in `media/` with `mediaAlt` text. It needs no date
  (`released`, which older ones have, is optional).
  **Every entry has a demo**: a GIF of the feature in use, or, for one with nothing that moves,
  a screenshot of where it shows (a feature with no page of its own still shows somewhere: a badge,
  a column, a log line). Keep each under 1.5 MiB (about 800 pixels wide, 3 frames a second, 64
  colours is plenty). Capture demos from a local instance with throwaway data: the repository is
  public, so a demo shows no real hosts, names, paths, addresses or credentials (blur a token even
  when it is throwaway). `internal/whatsnew` tests check every entry (it loads, and its demo is
  present, small enough and used).
- `make whatsnew-shot PAGE=/path OUT=internal/whatsnew/media/<id>.png` captures a screenshot
  demo that way (`TestWhatsNewShot` in `internal/web/browsertest`): the server on its own test database,
  signed in, with `host-1` reporting, plus the rows in `SEED=<file.sql>`; the page loads in headless
  Chromium (Playwright through uv), types `FILL` in the page's first search box if given, clicks `CLICK` (a CSS selector) first if given, for a panel
  the page opens on a click, and saves as a PNG, cropped to `SELECTOR` if given, failing over
  1.5 MiB; `SCHEME=dark` shows it in the dark theme (light by default), `TOUCH=1` as a touch phone.
- `make preflight` fails when the branch changes a page template, style sheet, browser script or
  image under `internal/web` without a new entry (in either form) or a `What's-New: none (<why>)`
  commit trailer, when a file in `entries/` is not a good entry, and when a new entry's demo is
  missing or over 1.5 MiB. It warns when the branch removes an entry, since who had seen it goes too.

### Notices

`notices` has everything that is told to the owner, or held back and why. A row is one message on one way out:

- **In the stream to devices**, a row with a `stream_id` (`webpush.RecordEvent`): bot replies and alerts, asks, failed runs, hosts, token
  caps. Its `kind` is the word the phone app knows it by, and a Web Push goes out beside it. A device goes on after the last `stream_id` it has. That
  number is of the same sequence as `id`, and a row sent as it is written has one number for both. `RecordEvent` waits for the row's bot and run
  before it takes the number: a row that waited with one could be passed by a later row, and no device would ever get it.
- **Through PDW** (`hostwatch.Notifier`), for the one account that has it: `run.failed`, `run.stalled`, `run.blocked`, `model_quota`, `host_silent`
  and `host_engine_down`. `status` is `held` until PDW takes it, with `attempts` and `send_error` in `data`, then `sent`, with the text as it went out in `title` and
  `body`. On every other account it is `suppressed`: kept, and not sent.
- **By Web Push alone**: `signoff_digest` and `devbox_budget`.
- **Kept beside a row of the stream**, which tells it: `gateway_down` and `runs.ended` (`moot` on a day with nothing to tell).
- **In Intelligence only** (`in_app`): `release_note` (What's New, above).

So only rows with a `stream_id` are in the phone's feed. To count what the phone was told, filter by it.

A row is also the claim to tell. Whoever's insert succeeds sends, so two servers never tell the same thing twice, and a server that dies leaves the row
to go on from. `dedupe_key` is what is told once for each account, and `incident_key` what is open once until `cleared_at`.
Both are unique indexes. The comments on the table's columns list the keys.

`bot_id`, `run_id` and `host` say what a row is about, and it goes when that is deleted. `card_kind`, `card_id`, `card_revision` and
`card_post_id` say which question it asks, and `cleared_at` when that stopped waiting. What only one kind has is in `data`.

### Settings

Settings (`/settings`, in the page menu, and linked from the budget line of `/hosts`' Devboxes) holds
an account's own choices over the server's. It links PDW settings (`/settings/pdw`) and has the
account's three burst devbox limits, with this month's spend, how many are active and the latest changes:

- **Monthly limit**: at it, no new devbox is proposed, approved or ordered until the next UTC month.
  Unset, `DEVBOXES_MONTHLY_BUDGET_USD` applies (default $50).
- **Limit per devbox**: what a box may cost before it is torn down. Unset, `DEVBOXES_BOX_SPEND_CAP_USD`
  applies (default $2.50), and only as the default: a proposal with a higher price ceiling gets a cap
  that covers it. A saved limit is a ceiling nothing goes over. The monthly limit bounds a box too.
- **Max devboxes at once**: with that many active (being set up, ready or draining), no new one is
  proposed or approved. Unset, `DEVBOXES_MAX_ACTIVE_BOXES` applies (default 1). Raising it orders
  nothing by itself and gets no box past the two limits above.

Every check reads the limits again (`devbox.Reconciler.SpendLimits`), so a change applies at once, on
every server instance, to the next proposal, approval, order and alert; a proposal made before it is
approved under the new limits. A box keeps the cap it was ordered with (`devbox_instances.spend_cap_usd`),
so lowering a limit, even below what is spent or how many run, stops new boxes and never a running one. Raising the
monthly limit re-arms its 50%, 80% and 100% alerts for the new amount.

An amount is whole cents from $0.01 to $1,000,000. A raise to five times the limit in force or more,
or by $500 or more, asks once more: the route answers 409 until it is sent again with `confirm`. A
count is a whole number from 1 to 50, and a raise to five times as many, or by five or more, asks too.

Only the owner can change a limit, in a browser. `browserWrite` (`internal/web/auth.go`) needs the
session cookie and a request the browser says came from this site, and refuses any with an
`Authorization` header, so a bot, agent token, host key, MCP client or other site cannot. Settings may
not be framed. No MCP tool or CLI command changes one; all of them can read the tables above.

### Transcripts

After each report, and every 2 seconds while an agent is running, the host syncs the transcripts of
its loaded agents (running, idle, error) whose activity changed: the whole timeline the first time,
then only what follows the server's copy (re-reading the last entry, which may still be growing), in
batches of at most 4 MB over the stream. It takes where the server's copies end from each stream's
hello, so a restart or a reconnect resumes. A new epoch (the daemon replaced the
timeline) replaces the copy.

**A closed agent's transcript is never read:** the daemon answers a timeline read by loading the
agent, which starts a closed agent again. An agent's transcript is copied while it is loaded and
kept after Paseo closes it; one closed before syncing reached it has none until it is opened again.
A transcript goes when its agent is gone from a connected host's report (archived), unless a
workflow run retains that agent or it ran a bot's turn; a host that loses its daemon keeps its transcripts.
Agents in containers have their own way here: a bot's turn (`docs/bots.md`) and a V2 run
(`docs/runtime-and-security.md`, What the agents say, live).

**Secrets in transcripts.** Before an entry is stored, what looks like a secret in any string of its item
(object keys too) becomes `[REDACTED]`, and `kind`, `text` and what is made from them (interruptions, a
bot's final answer, handoffs) read the hidden copy. An entry sent again is hidden again. The rules are in
`internal/redact`, one set shared with session handoffs. Stored entries get only its precise ones: passwords in
URLs, private keys (also only their start or end), keys and tokens of known shape, signed tokens (JWTs),
password hashes, and the tokens of embed links and of T3 pairing links.

A T3 pairing link is any address whose path ends in `/pair`, and `t3code://pair`. The value of its `token`
parameter is hidden, in the query or the fragment, with any parameters before and after it, and also when the link
is URL-encoded within another, once or twice. Its host and other parameters stay, and so does another link beside it
or in one of its parameters, with a `token` of its own. Bots' messages and Channels hide it too
(`docs/bots.md`, Pairing links). Not found: a code that stands alone, without its link, and a link to a host's
root (`https://host/#token=`).

A URL's password is what stands between `user:` and the last `@` before its host, also when it starts with an
`@` or the URL's slashes are escaped (`:\/\/`): 4 characters or more, or fewer with an `@` among them. A database
URL's may hold `/`, `?` and `#` before its first `@`, and is hidden when cut off too. Left out:

- a password in a URL's query (`?password=`, `?pwd=`), or after a user name that holds an `@` or is over 64
  characters;
- one that starts with `'`, `{`, `[`, `*` or `%(`, is `$` and capitals only (also up to its first `@`), or is a
  lone `%` or `$` up to its first `@`;
- one that holds a double quote, a backtick, `<`, `>`, a space or a backslash; in a database URL a `/` first,
  after one or two digits or after the first `@`, or any `/` when the scheme is in capitals; in any other URL a
  `/`, `?` or `#`;
- what reads as something after the URL: a port and then a comma, `;`, `&` or the like, and what follows such a
  mark after an `@` and a name with a dot (a URL, a comma and an address: the address stays).

Also left out, since they would change ordinary code: `NAME=value` and `"name": "value"` by the name alone,
headers, and command-line flags. Nor is a secret found that is split between two entries or two strings of a
list, or encoded (base64).

`intelligence clean-transcripts`, run where the server runs, finds the entries stored before by the same rules and
prints each one's agent id, seq and rule names; with `--apply` it hides them. It reads at most `--limit` entries and
says where to go on.

**A bot's agent stays readable once archived.** As an agent a bot turn names (`bot_turns.host`,
`agent_id`) leaves the host's reports, its last row and its workspace's are kept in `bot_turn_agents`
(`internal/fleet/bot_history.go`), one row for each agent, for as long as its host and bot are there.
`recorded_agents`, `recorded_workspaces` and `archived_workflow_agents` read them, so its page opens as an
archived run agent's does: closed and read-only. An outage keeps the rows of all of them, and only a
connected daemon's report marks one `archived`. It is not in `agents`, so nothing counts it as live; back in
Paseo, its live row is the only one again.

