# Intelligence

A web app, inspired by agent-factory, that orchestrates coding agents through Paseo and V2 run
containers across a fleet of hosts. It shows each host's Paseo daemon, workspaces, agents, schedules,
workflows, bots, and subscription plan usage over time, and all of its state lives in Postgres and
is readable with read-only SQL (`/api/sql`). People sign in to accounts with a password, and each
account sees only its own hosts and everything they report.

Owners can [review requests in Bots or an MCP App](docs/workflows.md), including dev box rentals,
standing inputs, run access to secrets or PDW, and schedule changes to a host or model.

> **Documentation lives in `docs/`.** Do not add subsystem documentation to this file on routine
> changes — update the relevant file under [`docs/`](docs/) instead to avoid shared-file merge
> conflicts (see `AGENTS.md`).

## Documentation

| Topic | File | Covers |
|---|---|---|
| Architecture & State | [`docs/architecture.md`](docs/architecture.md) | Binary subcommands, Postgres read-only SQL contract, migrations, RLS, audit log, accounts/host keys, MCP reads, commands, diffs, plan usage, activity estimates, attachments, What's New, settings, transcripts |
| V2 Runtime & Security | [`docs/runtime-and-security.md`](docs/runtime-and-security.md) | Subscription broker, run credentials, secret broker, SSH access, agent API gateway, runtime image, network isolation, run containers, repository environments, saved repo copies, saved setups, container liveness |
| Hosts & Scheduling | [`docs/hosts-and-scheduling.md`](docs/hosts-and-scheduling.md) | Hosts that come and go, archived hosts, WebSocket stream, host resources/capacity, V2 pool scheduler, eBPF probe, Paseo integration, permission/login recovery, silent hosts, failed run alerts, self-update |
| Workflows & Triggers | [`docs/workflows.md`](docs/workflows.md) | Workflows, V2 workflow runs, proposed workflow mutations, gates, sign-offs, merge queue, schedules, workflow schedules, email triggers |
| Bots | [`docs/bots.md`](docs/bots.md) | Bots, routines, goals, lanes, channels, [one-tap sign-offs](docs/workflows.md#inline-review-cards-in-mcp-apps-hosts), turns, notifications, owner rules |
| Development & Testing | [`docs/development.md`](docs/development.md) | Local development, TypeScript type-checking and on-demand web bundling (`internal/web/dist/`), public-repo hygiene, preflight checks, test capacity |
| HTTP & API Routes | [`docs/routes.md`](docs/routes.md) | Complete HTTP, JSON API, SSE, WebSocket, and MCP route reference |
| Configuration & Deploy | [`docs/configuration-and-deploy.md`](docs/configuration-and-deploy.md) | Environment variables, API-triggered workflows, voice memo triggers, Coolify deployment, burst devbox operations |

Agents can [request a schedule action](docs/workflows.md#workflow-schedules) with
`intelligence schedule pause|resume|run|delete <id>`. The owner reviews the proposal in chat
or on the linked page. The schedule keeps its current settings until the owner decides.

## Quick start

- **Build browser bundles on demand:** `make build-web` (uses `scripts/bun`, never bare `bun`;
  `internal/web/dist/` is git-ignored and built automatically by `Makefile` Go targets).
- **Run mechanical preflight + Go strictness wall:** `make preflight` (or `scripts/preflight -fetch=false`).
- **Before a push, test the diff on the newest `main`** with `make test-affected`, even when
  `main` moved. GitHub runs the only routine full suite after the push. See
  [diff tests and shared harness exceptions](docs/development.md#diff-tests).
- **Run host-only browser/Docker tests for your diff:** `make test-host`.
- **Run static checks (typecheck, gofmt, go vet, lint tests):** `make test-static`.
- **Run full native suite (optional):** `make test` (see [`docs/development.md`](docs/development.md)).
- **Run locally:** `make run` (or `make build && ./intelligence`).

## Key operational SQL references

### Querying `audit_log`

Every state change and refused attempt is recorded in `audit_events` and exposed through the
unified `security_invoker` view `audit_log` (full details in
[`docs/architecture.md`](docs/architecture.md)). Browse `/audit` or run with `intelligence sql`:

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

### Rolling back bot `owner_main` without a server

An older server works on this schema, but knows only one side, so turn the switch off for every bot
first (full details in [`docs/bots.md`](docs/bots.md)). Turn every bot off without a server running
with this one statement, as the database's owner. A trigger (`bot_owner_main_off`) posts the
decisions that waited, and no message goes:

```sql
UPDATE bots SET owner_main = false, updated_at = now() WHERE owner_main;
```

## License

MIT. See `LICENSE`.
