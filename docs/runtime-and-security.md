# V2 Runtime, Containers, Brokers, and Security

> Split from the root `README.md`. Update this file (not `README.md`) when changing
> the subscription broker, run credentials, secret broker, SSH access, agent API gateway,
> runtime image, network isolation, run containers, repository environments, saved copies,
> saved setups, or container liveness.

### Subscription broker

Ephemeral devboxes use the same subscriptions as the long-lived hosts (both Claude logins, Codex,
Antigravity) without holding a refresh token. Claude's and Codex's refresh tokens rotate and are
single-use, so two holders of one race and kill it; Google caps a login at 100 refresh tokens.
Intelligence therefore holds **one dedicated grant per login**, signed in apart from every host's
own, and is the only thing that ever refreshes it (`internal/subbroker`).

- **Enroll** on an enrolled permanent host (the server refuses a burst devbox): `intelligence broker enroll claude --login
  <email>` (also `codex`, `antigravity`). It runs the provider's own sign-in inside a throwaway
  directory (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`, or `HOME` for `agy`; in `XDG_RUNTIME_DIR` where
  the host has one), so no login a host's tools use is touched, posts the credential file it wrote
  to `POST /api/broker/logins` with the host's key, and zeroes and removes the directory. The
  server seals it in `broker_provider_logins`. `--from-file <path>` sends a file made another way
  and refuses the host's live credential files. A Codex or Antigravity file that names another
  email is refused, by the CLI and by the server. Enrolling a login again replaces its grant in place. macOS keeps Claude and
  Antigravity logins in the Keychain, so enroll those from a Linux host.
- **Refresh.** Every minute the server refreshes each login that is due, one at a time under one
  advisory lock, so two server instances never spend a refresh token twice: Claude every 6 hours
  (its access token lasts 8), Codex every 7 days (10), Antigravity every 40 minutes (1 hour), and
  never later than 15 minutes before the held token ends. A failed refresh is retried after 5
  minutes, doubling to an hour (`status = 'refresh_failing'`); a refused grant (revoked, past its
  limit, or replayed) stops refreshing (`needs_enroll`). The token endpoints are the CLIs' own
  (Configuration, below); Antigravity's needs its CLI's Google OAuth client, which the
  credential file does not hold. A server without it (`BROKER_ANTIGRAVITY_CLIENT_ID` and
  `BROKER_ANTIGRAVITY_CLIENT_SECRET`) refuses to enroll an Antigravity login, whether from the
  enroll command or a file pasted under **Add a login** on Plans. The page says what to set.
- **Plans** (`/usage`) reads broker metadata and plan usage through the same account's read-only
  role. A card matches the provider and exact email ID in `usage_accounts.account` to
  `broker_login_health.login`. A display name, slot or anonymous meter cannot establish a match.
  Unmatched logins remain visible. Login changes use the signed-in `/api/broker/*` routes.
  The owner can set a limit for either kind of login through `PUT /api/usage/limit`.
- **Alerts.** `login_alerts` shows a broker login (host `broker`) as broken when it needs enrolling
  again, or is failing with its access token gone, and as expiring when its sign-in ends within 5
  days (Claude's refresh token lasts about 30 days: `refreshTokenExpiresAt`, else 30 days from
  enrollment). The fix is the enroll command. Devboxes report the same end for their leased logins,
  so they add no alert of their own.
- **Leases.** `POST /api/broker/leases` (signed in; a host cannot lease itself anything) leases
  every usable broker login to one of the account's hosts for up to 24 hours. Claude logins get
  slots 1, 2, …. The broker uses the gateway's quota ranking to choose the initial Claude
  and Codex logins (Which login, in Agent API gateway, below). Because a default credential
  has no model yet, the broker checks every pool on a login with a custom limit. If all
  logins for a provider are capped, the broker skips that provider on the first lease.
  On later syncs, a capped lease marked `noDefault` keeps its per-login files and any
  numbered Claude slot for metering and other pools. The devbox excludes it from the
  default credentials.
  The devbox (one where `/run/devbox-secrets` exists, `HOST_BROKER_SECRETS_DIR`) pulls
  `POST /api/broker/leases/sync` every minute with its key and writes exactly what it gets: the
  provider's own credential file with the current access token and an empty refresh token
  (`claude-credentials.json`, `claude-<slot>.json`, `codex-auth.json`, `agy-oauth-token`), each
  replaced atomically, into that directory only when it is RAM-backed (tmpfs), never through a
  symlink. Its image symlinks the CLIs' credential paths there. A refresh reaches it within a
  minute; the devbox never refreshes.
- **Antigravity across a refresh** (`internal/agylease`). agy reads its token once, when it starts, and
  an agent's `agy acp` lives as long as the agent: from 5 minutes before that token ends, every turn
  failed, also one a parent agent started with `paseo send`, which the host client never sees. agy
  does renew a token when it has a refresh token, so on a devbox the provider wrapper (`intelligence
  sandbox exec`, the `command` in the box's Paseo config) stays its parent, gives it a placeholder
  one and answers the refresh itself with the access token leased now. agy's token file is then in
  the leased-credentials directory (`agy-live/<login>/gemini`, passed as `--gemini-dir`; everything else in
  it is links to `~/.gemini`), as agy saves each token by replacing the file. The wrapper is agy's
  `HTTPS_PROXY`, on loopback behind a password of that agent's own: it tunnels everything unread,
  through the agents' proxy, but `oauth2.googleapis.com`, where it answers that one refresh and
  refuses the rest, with a CA of that agent's own (its key only in memory, and good for that host
  alone). A lease that ends wipes the directory and refuses the refresh. An agy with no lease, one on
  the gateway, or one the wrapper cannot set this up for starts as it did, and a message or bot turn
  from the server still reloads it first.
- **A bot's Antigravity agent after a refresh** (`internal/hostclient/earlyreload.go`). That reload
  can take most of a minute, so for a bot's warm agent the host does it ahead of the next message, one
  agent at a time: at each rotation of the login, and after the end of a turn during which it rotated,
  but never within 45 seconds of a turn's end: the server ends the turn and posts its answer only while
  the agent is idle, and a turn already waiting goes first. It does so only for an agent its bot would go on
  with (the newest of a chat's or a goal's in its folder, started in the same environment) that is
  idle now and whose last turn ended less than 60 minutes ago. It never opens a closed agent, and never
  touches one that runs or initializes. The 60 minutes count from the end of that turn, never from a
  reload (after a restart of the host client, from the turn's message, which came earlier). Paseo closes
  an agent an hour after it was last used or loaded, so one reloaded late in its hour stays in memory
  for up to about 2 hours after its last turn. The host has no memory limit of its own to hold these
  reloads back. A turn that comes during one waits for the rest of it only, and if the reload fails goes
  to a new agent, as when its own reload fails. An agent whose turn kind the server did not name is
  reloaded with its next message, as any other Antigravity agent is.
- **Plan balancing.** The devbox reports its leased logins with `auth_source = 'broker'`, the
  Claude ones with their slots, so `plan_host_auth` counts a standby one as switchable and model
  groups rank it Needs login switch, unchanged. `switch_login` swaps the active Claude file in RAM
  (no cswap). Quota is per login, so the devbox shares the meters the other hosts read.
- **Archived hosts.** An archived host takes no new work, so the run loop ends its live leases
  (`revoke_reason = 'policy'`) and renews none; its `broker_lease_hosts` row stays, so unarchiving
  it leases it again.
- **Teardown.** `POST /api/broker/leases/revoke` `{"host","reason":"teardown"}` ends the host's
  leases at once; its next sync gets none and zeroes and unlinks every file, as does
  `intelligence broker wipe` on the devbox. A lease past its end expires (`revoke_reason =
  'expired'`) and wipes the same way. A devbox lost at teardown holds no refresh token: at most
  access tokens that end within an hour (Antigravity), 8 hours (Claude) or 10 days (Codex).
- **PDW access** (`internal/pdwtokens`, `internal/web/host_pdw.go`). With
  `DEVBOXES_PDW_ISSUER_TOKEN`, each host the broker leases to with `broker_lease_hosts.pdw` on (every
  devbox, from when it turns ready; a long-lived host only when set with `"pdw": true` on `POST
  /api/broker/hosts`, below) can read PDW, and only read it. The setting is a PDW delegated issuer
  (`pdw token create --scope issuer`, PDW's `docs/agents/access-tokens.md`), which can only mint, list
  and revoke its own short-lived agent tokens; PDW's master secret is refused, and so is the
  `DEVBOXES_PDW_ADMIN_TOKEN` this replaced. Use one of its own, not the secret broker's, so revoking
  either leaves the other working. The server mints one PDW token per host (agent scope, a hard end
  of `DEVBOXES_PDW_TOKEN_TTL`, default and at most 24 hours, an idle timeout of
  `DEVBOXES_PDW_IDLE_TIMEOUT`, 5 minutes to the default 1 hour, and PDW's own limits on top), named
  `intelligence-run-<host>` in PDW's token list with the labels `run_id` `host-<host>` and
  `workflow_id` `host-read-access`. PDW cannot make such a token read-only, so the server keeps it,
  and the host's lease sync carries a key of the host's own (`ihp_...`) to
  `/api/host-pdw/api/tools`, which passes on PDW's read tools (the secret broker's list,
  `secretbroker.PDWAllows`) and answers 403 to every other. The host writes the key RAM-only as the
  `pdw` CLI's config (`pdw-config.json` in its leased-credentials directory), with the address it
  reaches this server at, and links `~/.config/pdw/config.json` to it unless the host has its own
  `pdw` login there, so every agent's `pdw` works. The server replaces the token and its key before
  half its idle timeout (or TTL) has passed and revokes the old one in PDW five minutes later; when
  PDW cannot mint, the host keeps the one it holds, and one PDW refuses is replaced on the next sync.
  Teardown (with the leases) or leaving the broker ends the key at once, a just-replaced one too, and
  the token in PDW within a minute. `credentials` (kind `host_pdw`) has each token's id, end, last use and revoke.
  This key cannot sign session uploads: with `DEVBOXES_PDW_INGEST_SECRET`, burst devboxes, and no
  other host, also get an upload-only key in the same sync, as `pdw-ingest.env`
  (`deploy/devbox/README.md`, Session uploads), and those uploads go to PDW directly.

### Run credentials (V2)

A V2 container run gets its own short-lived credentials, like a Tailscale ephemeral key
(`internal/runcreds`, `internal/gatewayauth`). Nothing in V1 mints them: a run on the `paseo`
runtime is refused, and only the routes below write them.

- **`irt_`, the root.** Before a container's entrypoint starts, the host agent asks for one with
  its host key: `POST /api/v2/runs/{id}/credentials`
  `{"container_id","generation"}`. The run must be the account's, placed on that host,
  not ended, and on the `container` runtime. The token is `irt_` and 256 random bits (43 URL-safe
  base64 characters); only its SHA-256 is stored, bound to the account, run, host,
  container and generation. A run has one live root: a newer generation revokes the old
  (`generation`), the same container and generation renews it (`ttl`), and an older generation or
  another container at the same one is refused (409). After `container_exit`, `manual` or
  `anomaly` only a new generation gets one. It lasts 24 hours at most and ends after 30 minutes
  without a heartbeat (`idle`). The server sweeps every minute and revokes an expired one (as
  does its next use), with everything derived from it.
- **Using the root.** Every route that takes a root also takes the host key, and the container the
  host agent knows from the socket the call came through; the root goes in
  `X-Intelligence-Run-Token`, so a stolen `irt_` is useless off its host and container.
- **`igt_`, gateway tokens.** `derived_credentials` rows of kind `gateway`: the providers and
  secret-injection routes they may use, an estimated budget and a token cap. One derived from a
  root is bound to its host and ends no later than the root. A host-scoped one
  (`POST /api/v2/hosts/gateway-tokens`, no run) carries its own budget and cap and lasts up to 24
  hours: the V1 canary's gateway bearer. A Paseo bot turn's one
  (`POST /api/v2/bot-turns/{id}/gateway-tokens`, host key, bound to that host's live Paseo turn
  via `derived_credentials.bot_turn_id`, up to 24 hours) attributes the turn's gateway requests to
  its `bot_id`, `bot_turn_id` and `routine_id`; it revokes immediately on `failed`, `canceled`, or
  when a newer turn in the same folder (the bot's main one, or the lane's own, on that host) mints a token, while a
  `succeeded` turn's token stays live until then or its TTL so post-`done` LLM calls succeed and stay
  attributed, whatever the bot's other lanes start meanwhile. If the gateway ever refuses a cached bot
  token with 401 (for example after a turn is canceled), the loopback relay clears the cached bot
  token and retries once with a host-scoped one.
- **Client gateway tokens.** A long-lived, named host-scoped `igt_` for an interactive client such
  as T3 Code: `POST /api/gateway-tokens` `{"name", "host", "providers", "ttl_days", "cap_tokens",
  "budget_usd"}` (signed-in browser session only, never a host key), or **Account -> Client gateway
  tokens**. `host` must be one of the account's hosts (404 otherwise), `providers` only `claude`,
  `codex` or `antigravity` (no secret-injection routes; a `routes` field is 400), and it lasts
  `ttl_days` (default 365, at most 3650). It has **no token cap unless `cap_tokens` is set**: an
  interactive client has no workflow baseline, and a default cap would cut it off without warning
  after enough turns. It is stored hashed like any gateway token, shown once in the 201 answer
  (`{"credential_id", "token", "name", "host", "providers", ...}`), verified only from its host,
  never accepted on the hub's `/v0/management/*`, and ended at once by
  `POST /api/gateway-tokens/{id}/revoke` (the account page's Revoke). The host key's
  `POST /api/v2/hosts/gateway-tokens` stays capped at 24 hours. The form can open preset:
  `/account?host=<host>&providers=<csv>&name=<name>#gateway-tokens` selects that host (only one of
  the account's non-archived hosts), checks those providers (only `claude`, `codex` and
  `antigravity`) and fills in the name (only a valid token name); anything else is ignored and the
  form keeps its defaults (the first host, Claude and Codex, no name). An orchestrator asking for
  a client gateway token links it (Temporary secrets, below), so the token is minted for the host
  that needs it, not the list's first.
- **Token caps.** Each gateway token carries `cap_tokens`, the most tokens (input, cache write,
  cache read and output) its scope may use through the gateway: the whole run for a run's token
  (every gateway request of the run counts), the token itself for a host-scoped or session token.
  It is set at mint (a client gateway token gets one only if asked): the `cap_tokens` asked for, else the larger of
  `INTELLIGENCE_GATEWAY_DEFAULT_CAP_TOKENS` (default 100,000,000) and three times the median of the
  workflow's succeeded runs (`workflow_token_baselines`, once it has three), so a workflow's history
  raises the default and never lowers it; `cap_source` says which. Use
  against the cap reads from `gateway_token_budgets`. Over the cap, the
  gateway refuses (below) and signals once per scope and cap, with one `gateway_budget_events` row
  and one push from the server (`internal/gatewaybudget`): `waiting_budget` for a V2 run, an alert
  for anything else. For a run that an active bot owns, the bot is woken in place of the push. Any refusal that finds a V2 run starting or running moves it to
  `waiting_budget`, without another push, so a run that went over while parked for a sign-off says so
  at its first call after the approval. A run with a newer live token that has room goes on: a late
  call on the old token is refused and changes nothing.
  The cap of a V2 run is raised, never lowered, with `raise-cap` ([Agent approval tokens](workflows.md#agent-approval-tokens),
  step 4), to at most 300,000,000: its live tokens get the new cap at once, `workflow_runs.token_cap_tokens` keeps it for
  the tokens minted later, and a run in `waiting_budget` is `running` again, its orchestrator told to go on. The gateway
  may hold the old cap for 30 seconds.
- **Kill switch.** `POST /api/workflow-runs/{id}/gateway/revoke` (signed-in browser session only)
  revokes every live gateway token of the run: the gateway refuses the run's new requests within
  a second or so (by the same `NOTIFY`), and no new gateway token is minted for the run after it
  (409). Streams in flight finish; with `?hard=1` the gateway cuts them too (`NOTIFY
  run_credential_revoked` `cut:<id>` for each of the run's gateway tokens). The run's root is
  untouched. Each use is a `gateway_revocations` row.
- **Revoking one token.** `POST /api/v2/hosts/gateway-tokens/{id}/revoke` `{}` (the host key) ends
  one of the calling host's own gateway tokens, such as the V1 canary's bearer at teardown;
  another host's is 404. `POST /api/gateway-tokens/{id}/revoke` `{}` (signed-in browser session
  only) ends any of the account's. Both answer `{"credential_id","revoked":true}`, 404 for a token
  that is not live, and the gateway refuses it within a second or so (the same `NOTIFY`); streams in
  flight finish.
- **Revocation.** Revoking a root revokes everything derived from it in the same transaction
  (gateway tokens `ok`; other kinds wait for the secret broker's upstream revocation). A run that
  ends (`run_ended`) or a session that is archived (`session_ended`) revokes its roots. Every
  revocation, suspension and deletion sends `NOTIFY run_credential_revoked` (`rc:<id>` or
  `dc:<id>`).
- **Verifying `igt_`.** The gateway calls `gatewayauth.Verifier.Verify(token, host)` with the
  tailnet host the request came from, and gets the run, account, providers, routes and budget.
  Grants are cached in memory for up to 30 seconds only while its `LISTEN run_credential_revoked`
  connection is up, and dropped as each notification arrives, so a revocation reaches the gateway
  in milliseconds; while not listening it reads the database every time.
- Tokens never reach a log, an error or a table: `runcreds.Secret` prints as `irt_…`, and agent
  text, `make preflight` and the repository scan refuse `irt_` and `igt_` tokens.

### Secret broker (V2)

`intelligence secret-broker` (`internal/secretbroker`) is the one process that holds the upstream
roots for run secrets: the dedicated Vaultwarden broker account, the PDW issuer token (the pdw
engine, below) and the GitHub App's private key (GitHub App engine, below). The gateway's secret,
`/pdw/` and `/git/` routes call it (`secretbroker.Client`), and so does the server, for V2 admission
(`/v1/evaluate`) and containers' git credentials (`/v1/github/credential`). It is kept apart from
the server three ways:

- **Its own database role.** The migration makes the group role `intelligence_secret_broker`; with
  `SECRET_BROKER_DATABASE_URL` set, the server creates or updates that URL's login role as a member
  of it (`db.EnsureSecretBrokerRole`), and the broker connects with the same URL as
  `BROKER_DATABASE_URL`. The role reads the catalog, grants, requests, approvals, run credentials
  and a few columns of `workflow_runs`, and writes only `derived_credentials`
  (never a gateway token), `secret_*` tables and, once it is given that right, `secret.*` rows of `audit`, column by column: it can ask for an approval and
  mark one used, never decide one, and it cannot write `secret_grants` or `secret_catalog` at all.
  The broker refuses to start as any other role (`db.CheckSecretBrokerRole`: a superuser, a role
  that can create roles or bypass row-level security, or one that can delete rows or write any other
  column).
- **Its own key.** `BROKER_SEALING_KEY` seals its upstream roots (`secret_broker_roots`, bound to
  account and name; `put-root` reads one on stdin). It refuses to start with
  `INTELLIGENCE_SECRETS_KEY` in its environment, so neither process holds the other's key.
- **A Unix socket only.** It listens on `BROKER_SOCKET` (default
  `/run/intelligence-secret-broker/broker.sock`, mode 0660), shared with the server and the
  gateway, and on no network port.

Policy is `requested ∩ granted`:

- `secret_catalog` lists what a run may be given: a name (`acme/APIFY_TOKEN`), the Vaultwarden item
  and field (`password`, `username`, `notes` or a custom field's name), the default delivery
  (`proxy`, `exec_env` or `tmpfs_file`; a proxy entry needs a `proxy_rule`: host, optional path
  prefix and methods, and a header template with `{{value}}`), the sensitivity (`low`, `high`,
  `spend`), the approval (`none`, `per_run`, `per_use`; unset: `spend` is `per_use`, `high`
  `per_run`, `low` `none`) and the lease length (8 hours by default, 24 at most). Never a value:
  the routes refuse anything that looks like a credential, and a `value` field.
- `secret_grants` gives an entry to a workflow (its id), a repository (the run's checkout directory
  or its last element, `acme`, or a V2 run's `repo_url`, `github.com/acme/app`) or the whole
  account (`account_default`), optionally pinning a delivery, raising the approval (a grant never
  lowers it), narrowing a minting engine's `access` to `read` and expiring. The most specific live
  grant applies: workflow, then repository, then account.
- `secret_requests` is what a run asked for, from its workflow, its repository or
  itself. The server sends a V2 run's at admission (`POST /v1/evaluate` on the socket), when the host
  mints its container's run credential: the PDW access its workflow declares (`"pdw"`, V2 workflow
  runs, below), under the account's pdw catalog entry, and each proxy secret it declares
  (`"secrets": ["acme/STRIPE_KEY", ...]`, at most 20, V2 only), by name with delivery `proxy`, all
  with source `workflow`; and each secret the run's pinned `.intelligence/environment.yaml` lists
  (Repository secrets, below), with source `repo`. A broker that is
  down or unset (`BROKER_SOCKET`) leaves the run without it, and the server logs why; the mint goes
  on. Each comes back `granted`, `awaiting_approval`, `per_use`, `denied`,
  `ungranted` (an ask for Zach) or `unknown`. A request grants nothing, so a repository file or an injected commit cannot pull a
  secret into a run. A request may strengthen the delivery, never weaken it below the catalog's.
- `secret_approvals`: a `per_run` grant asks once per run (shown with the run's own approval);
  a `per_use` grant asks for every delivery, with the agent's reason and cost estimate, and the
  fetch answers 202 with the approval's id until it is decided. One approval is one delivery.
  An approval asks about a run that is going: once its run has ended (succeeded, failed or
  canceled) one still pending is no longer a decision. Its row stays exactly as asked, as the
  record (nothing is approved, denied or granted, and no one is recorded as deciding), and
  deciding it answers 409. An approval of a shell session (Shell sessions, below) is the same for the session, and
  `shell_approval_status` reads those. The view `secret_approval_status` reads each approval with its run:
  `effective_status` (`pending`, `approved`, `denied`, or `run_ended` for one left pending) and
  `actionable` (pending on a run that has not ended, queued, waiting or parked for sign-off
  included); the PDW panel and `pending_approvals` count only actionable ones. It also reads
  `run_runtime` (`container` for V2), what the run asked for of that entry (its
  `secret_requests` row): `requested_access` (PDW's `read` or `write`; NULL when not asked),
  `requested_delivery` (NULL: the catalog's) and `request_source`, `catalog_delivery`, and what the
  live grants that could cover the run allow: `live_grants`, `grant_accesses` (write where none is
  pinned) and `possible_deliveries` (a grant's pin, else the request's when at least as strong as
  the catalog's, else the catalog's). The broker uses the most specific grant, so these are a
  superset (every repository grant of the entry counts): the run page says read-only only when the
  run asked for read-only or every candidate pins read, and names one delivery only when every
  candidate gives it.

These change only from a signed-in browser session (same-origin JSON; a host key or API key gets
401): `POST /api/secret-catalog`, `PUT` and `DELETE /api/secret-catalog/{id}`,
`POST /api/secret-grants` (`{"catalog","principal_kind","principal","delivery","approval","access","expires_at"}`),
`DELETE /api/secret-grants/{id}` (the row stays, revoked) and
`POST /api/secret-approvals/{id}/approve|deny`. All of it reads through `/api/sql`.

**Proxy secrets from the account page** (`/proxy-secrets`, linked from **Account → Proxy
secrets**; `internal/secretbroker/proxy_secret.go`). The owner's path for one static API key kept
in Vaultwarden, without writing a request by hand:

- **Register** (`POST /api/proxy-secrets` `{"name", "vault_item_id", "field", "host",
  "path_prefix", "methods", "header_name", "header_scheme", "sensitivity", "approval",
  "max_lease_minutes"}` → 201 with its `proxy_secret_policy` row). Metadata only: the item's id (a
  UUID), the field that holds the key (`password` by default; never `notes`, `username`, `uri` or
  `totp`), one public host (no wildcard, address, port or private name such as `.internal` or
  `.ts.net`), a narrow path prefix (not `/`, no query or dot segment), one or more of `GET`,
  `HEAD`, `POST`, `PUT`, `PATCH` and `DELETE`, and a header name with a scheme from a fixed list
  (`Bearer`, `Token`, `Bot` or none), so the template holds nothing but `{{value}}`. It is always
  delivered by `proxy`, `high` (or `spend`) sensitivity, approved `per_run` at least (`per_use` for
  spend), with a lease of an hour (5 to 480 minutes). A value, a note, a free-form header or any
  other field is refused (400), and no refusal repeats what was sent. The page shows every term
  before the owner confirms. Nothing reads Vaultwarden then: a registered item id is **not proof**
  the broker can read the item; the first run that asks finds out (a 503 or 403 with the reason).
- **See it** through `/api/sql`: `proxy_secret_policy` (each static entry's rule spelled out, its
  approval, `eligible` and `ineligible_reason`: an entry made by hand that delivers into the
  container, needs no approval, is `low`, allows every path or method, or has a template with more
  than the value is shown but never granted here; its live grants; the V2 workflows that declare
  it) and `proxy_secret_workflow_access` (each entry with each workflow: `v2`, `declared`,
  `project_mode` with `fixed_repo` or `project_repos`, its own grant and `state`, `broader_grants`,
  `covered_by`, `effective_approval`, `effective_delivery`, `runs_get_secret`, `pending_approvals`
  and `review_digest`).
- **Grant one V2 workflow** (`POST /api/proxy-secrets/{id}/grants` `{"workflow_id",
  "expires_at", "approval", "review_digest"}` → 200 with its `proxy_secret_workflow_access` row).
  `expires_at` is required, in the future and at most 7 days away; `approval` is `per_run` or
  `per_use` (empty: the entry's); the grant pins delivery `proxy`. The page first shows what will
  change (a new grant, or the workflow's current one ended and replaced), what each run waits on,
  how far it reaches and what runs fall back to. **A workflow grant is not access to one run or
  one repository:** it covers every run of the workflow, in every repository it works in (a fixed
  project, each mapped repository, or whatever repository an agent picks). Account-wide and
  repository grants that also reach the workflow are listed and never changed; their stricter
  approval, and a replaced grant's, carry into the new grant, which decides for the workflow's runs
  while it lasts. The workflow must also declare the secret (`"secrets"`, V2 workflow runs) or its
  runs never ask, and the page says so, as it says when this server has no broker (`BROKER_SOCKET`).
- **Bound to the review.** In one transaction the route locks the workflow, the entry and the
  entry's live grants, reads the row again and grants only if its `review_digest` (a digest of the
  entry's whole policy and identity, the workflow's version, its own grant and the broader grants)
  is the one reviewed. A replaced entry (deleted and registered again) is a new id: 404. A modified
  entry, a changed workflow, a grant made meanwhile, or the same review confirmed twice is 409 and
  grants nothing. A V1 workflow or an ineligible entry is 400; a workflow grant that already allows
  more (no expiry, or another delivery) is 409: revoke it first. Another account's entry or
  workflow is 404.
- **Revoke exactly** (`DELETE /api/proxy-secrets/{id}/grants/{grant}` → 200 with the workflow's
  row). Only that workflow grant of that entry, live or expired: one already replaced or revoked,
  a broader grant, or another account's is 404, so a stale page never ends what replaced the grant
  it showed. Ending a grant (revoked or expired) ends only that grant: the broker decides each
  run's next request again, which then follows any account-wide or repository grant that still
  covers it, or is refused. The page says which, and that how soon it applies depends on the
  releases deployed (below).
- **What a grant does not settle.** It names the workflow, not a version: later edits change what
  it reaches without a new review (another project, or the secret taken off its `secrets`). A run
  already going is covered from its next request if it asked as it started. A `per_run` approval
  belongs to the run and the entry, not to a grant, so a run already approved under another grant
  is not asked again.
- **No draft leaves the page.** The register panel is no form and its fields have no `name`, so
  without the page's script (or before it loads) nothing can be submitted into a URL, a log or
  history; autocomplete is off, and a draft or review is cleared when the page is hidden or
  restored from the back-forward cache.

These routes are a signed-in browser session's only (a host key, an API key, a signed link, a
host client, an agent and a delegate get 401). They add no new kind of authority: what they write
is an ordinary `secret_catalog` row and `secret_grants` row, which the broker decides on as above,
and `/api/secret-catalog` and `/api/secret-grants` work for API clients as before. They never
touch the pdw or github_app engines, SSH grants, run credentials or V1's temporary secrets.
**Releases:** the server ships this on its own, and what it writes is read by the broker and
gateway already deployed: nothing it adds needs a new broker or gateway to stay safe (a grant only
narrows what an older release allowed through `/api/secret-grants`). Prompt enforcement of an ended
grant does need a broker and gateway that decide every `/secrets/` request (Every delivery is
decided now, above); an older gateway that caches a delivery may reuse it until its lease ends (an
hour by default from this page). The server cannot see which releases are deployed, and a
configured `BROKER_SOCKET` is not proof the broker runs or has its Vaultwarden engine, so the page
promises neither. A grant made before the broker's Vaultwarden engine or the gateway's `/secrets/`
route is deployed answers 503 (or 404) until they are.
`TestOwnerProxySecretAllowAndDeny` (gateway) runs it end to end with a synthetic item and a fake
upstream: refused before the grant and the run's approval, allowed within the rule with the value
masked, refused for another method, path or workflow and after the exact revocation.

**Repository secrets** (`/proxy-secrets#repos`; `internal/secretbroker/repo_proxy_secret.go`). A
repository asks for a secret by name, with a reason, under `secrets` in its
`.intelligence/environment.yaml` (Repository environments, below). The file only asks: it registers
no catalog entry, grants nothing and has no key for a value.

- **The request.** When a V2 run pins the file, and whenever a later container of the run is
  admitted, the server sends each entry of the pinned file to the broker (`source` `repo`, `delivery`
  `proxy`, and its `why`, cut at 500 bytes). It never fails the start: with a broker that is unset
  or down, or a secret that is ungranted or not in the catalog, the run goes on without it, and the
  server logs names and statuses only. A name the workflow declares too keeps the workflow's request.
- **Static proxy secrets only.** For an entry of another engine (`github_app`, `pdw`) the broker
  records no request and answers `ungranted`, whatever is granted to the account; those engines also
  ignore a repository's request recorded before the entry was registered. A static entry whose grant
  pins a delivery into the container is refused too: a repository's request is delivered by proxy only.
- **Where it stands.** The run's page names each secret the file asks for and links to the page
  where it is granted when the run does not get it. In SQL: `run_repository_secrets` (one run's:
  `not_registered`, `ungranted` or `granted`, and `requested`), `repository_secret_requests` (each
  repository's: `why`, `declared` by the file its newest run pinned, and `catalog_status`
  `eligible`, `ineligible` or `not_registered`) and `proxy_secret_repo_access` (each static entry
  with each repository the account's V2 runs worked in: its own grant and `state`, `other_grants`
  and `review_digest`).
- **Granting it.** `/proxy-secrets?repo=github.com/<owner>/<repo>#repos` opens on one repository.
  `POST /api/proxy-secrets/{id}/repo-grants` `{"repo", "expires_at", "approval", "review_digest"}`
  → 200 with its `proxy_secret_repo_access` row, and `DELETE
  /api/proxy-secrets/{id}/repo-grants/{grant}`, from a signed-in browser session only, under the
  rules of a workflow's grant above: an eligible entry, delivered by `proxy` only, an expiry at most
  7 days away, `per_run` or `per_use`, 409 on a stale review, and each audited (`audit`,
  `proxy_secret.grant` and `proxy_secret.revoke`). What is written is a `secret_grants` row with
  `principal_kind` `repo` and `principal` `github.com/<owner>/<repo>`. A grant with no expiry or
  another delivery, or one under the repository's other names (its last element or clone URL),
  which the broker might pick instead, is 409 until revoked; the same `DELETE` ends it.
- **Which grant counts.** The run page follows the broker. A live workflow grant takes
  precedence over a repository grant, which takes precedence over the account default. At the
  winning level, any grant that pins delivery into the container blocks the repository request,
  even if another name for the same repository allows proxy delivery. Ties go to the stricter
  approval, then the first principal in byte order, then the lowest grant ID.
  The grant page lists live repository grants under clone URLs and short names even if the file
  no longer requests the secret. Revoking one ends it for every repository matching that name.
- **What it reaches.** Every V2 run that works in the repository and asks for the secret, whichever
  workflow started it; a workflow's own grant still decides for that workflow's runs. A run whose
  pinned file lists secrets has the gateway's `secrets` route on its token, so its agents call
  `$INTELLIGENCE_SECRETS_URL/<name>/<path>`; the broker still delivers only what was asked for and
  granted. The setup and check run before any login or secret is there, so they must pass without.

**Read-only PDW for a workflow** (`internal/secretbroker/workflow_pdw.go`). The owner of a V2
workflow gives it read-only PDW until a time they choose from its editor (Trigger, PDW access),
which shows what access it already has, what that means for its runs and the PDW approvals its
runs are waiting on (Approve and Deny there; the list loads with the page and again on Refresh,
so a run that starts while the page is open shows after Refresh). It reads `workflow_pdw_access` through `/api/sql`
(`state`: `not_v2`, `setup_needed`, `none`, `granted` or `expired`; `declared_access`, what its
runs ask for: `read` by default, with `declared_by_default`, empty when it opts out; the workflow's own grant;
`fixed_repo`; the live account and repository grants that also reach it, `broader_grants`;
`covered_by`, the grant that decides for its runs as the broker picks it: the workflow's own while
live, then its fixed project's repository's, then the account's; `runs_get_pdw`;
`effective_access`; `effective_approval`, `per_run` when each run needs the owner's approval of PDW (the run starts
anyway; only its PDW requests are refused, 403, until approved, and its agent may need to retry
them);
`effective_delivery`, `proxy`, inherited from the catalog or pinned on the grant;
`pending_approvals`, those its runs that have not ended wait on). A repository grant reaches a fixed project's runs when it names the clone URL
(`https://github.com/<owner>/<repo>`), its last element or the canonical `github.com/<owner>/<repo>`,
compared exactly as the broker compares a run's `repo` and `repo_url`; with no fixed project it
reaches only runs in that repository, so none is counted on. One repository may have a grant under more than one
of those names; the broker takes whichever it reads first, so where they differ the view says
`coverage_ambiguous` and leaves each term they differ in NULL instead of naming the stricter one,
and the panel lists them all with their terms (also as what runs fall back to after a revoke). It writes with two signed-in browser
routes:

- `PUT /api/workflows/{id}/pdw-access {"expires_at", "approval", "set_up"}` grants the workflow
  the account's pdw catalog entry with `access` `read`, expiring at `expires_at` (required, in the
  future, at most 90 days away; renew it after). `approval` is `per_run` or `none` (empty: the
  catalog's). **First-time setup:** with no pdw catalog entry it answers 409 `{"error",
  "setup_needed": true}` unless `set_up` is true, which first adds one (`pdw`, sensitivity high,
  delivery `proxy`): the approval chosen then becomes the catalog entry's, the account's PDW policy
  for every grant (`per_run` by default; a grant only raises it), while read access and the expiry
  are this workflow's grant alone. **Renewal:** a live read grant with an expiry, or one
  that has expired, is closed (`revoked_by` the owner) and replaced, so renewal after an expiry
  works the same. **Preservation:** an existing catalog entry and every account or repository grant
  stay as they are; their stricter approval (and a replaced live grant's) carries into the new
  grant, which takes their place for this workflow's runs, and a grant never lowers the catalog's
  approval. The grant's delivery is left to the catalog's (`proxy`); a replaced live grant's pinned
  delivery stays. A live workflow grant that allows more (write, or no expiry) is a 409: revoke it first.
  400 for a V1 workflow, 404 for another account's. Answers 200 with the `workflow_pdw_access` row.
- `DELETE /api/workflows/{id}/pdw-access` revokes the workflow's own grant (live or expired), never a
  broader one, and answers its `workflow_pdw_access` row (200; 404 with none to revoke).

Neither issues a credential: a run gets its PDW child token from the broker on its first call, and
the broker checks the grants on every request, so after the expiry or the revocation a run's next
request follows the broader grant that still covers it (the panel names it), or is refused when
none does. A run gets PDW only when it asked for it as it started, which every V2 workflow's runs
do (read-only, or full where Standing full PDW, below, gives it) unless it opts out with
`"pdw": "none"` (the editor's Runs ask for PDW: No PDW).

**Standing read-only PDW** (`internal/secretbroker/standing_pdw.go`). The owner can let every V2
workflow of the account, the current ones and any made later, read PDW with no further approval,
from PDW settings (`/settings/pdw`, linked from each V2 workflow's PDW panel). It is one grant of
the account's pdw catalog entry with `principal_kind` `v2_workflows` (principal `all`, access
`read`, approval `none`); the catalog's own policy is never changed. The broker reads it below every
other grant and only:

- for V2 runs (`workflow_runs.runtime` `container`) created at or after it was granted (the time is
  taken once the decision holds the grants' table lock), so a run already queued or running keeps
  the approval it was asked for;
- where no workflow, repository or account-wide grant decides for the run: each of those keeps
  deciding, so a stricter grant stays effective, and an account-wide grant blocks turning it on;
- for a run whose own per-run PDW approval was never asked (one denied or pending still decides);
- read only: the access is forced to read, and PDW's write tools stay refused (`PDWAllows`). Each
  run's child token is minted as above (at most 8 hours, idle 30 minutes, revoked with the run); where PDW declines to let the issuer assert the workflow, it is an ordinary agent child, held to the run's own access, so the issuer's assertion list is not a workflow or project access restriction, and the page says so before the owner confirms).

The owner reviews every live grant it would sit under (`exceptions`) and may move selected
read-only workflow grants of V2 workflows to it in the same decision: a moved grant is
`superseded_at` (by, and `superseded_for` the standing grant) and decides only for runs created
before; a read-only one still caps the workflow's later runs at read, whatever grant then decides
for them, past its own expiry too, until it is revoked or restored. A write grant, a
repository's, a V1 workflow's, and any grant while a live repository
grant allows writes (access `write` or unset) cannot be moved. Routes (signed-in browser session,
same-origin JSON; a host or API key gets 401, or 403 from the `POST`, which only a page of this site
can send, with no key beside the session):

- `POST /api/pdw/standing-read {"confirm": true, "review_token", "transition_grant_ids"}` turns it
  on. `review_token` is `pdw_standing_read.review_token` as reviewed: a change to the catalog's
  policy or any grant since is 409 `{"error", "stale": true}`; 409 `setup_needed` with no pdw
  catalog entry, and 409 for an unsafe or ambiguous decision or when it is on already. 200 with the
  `pdw_standing_read` row.
- `DELETE /api/pdw/standing-read {"grant_id"}` revokes the standing grant named (another is 409
  stale) and restores the grants it superseded; every run's next PDW request then follows them or
  is refused. `DELETE /api/secret-grants/{id}` of it does the same.

`pdw_standing_read` (one row per account with PDW in its catalog) reads its state, the exceptions
(with `selectable` and `reason`), the moved grants, `review_token`, the current issuer (sealed when,
children minted since, `unasserted_workflows` it could not act for; a replaced issuer's children
are not counted) and what the broker reported. `audit` records each change (`object_kind` `secret_policy`): who
(`data.actor`), when (`at`), the action (`grant.standing_read_enabled`, `grant.standing_read_revoked`,
`grant.superseded`, `grant.restored`) and its scope (`data.scope`).

**Standing full PDW.** While standing read is on, the owner may raise it on the same page to full
access, the same tools a V1 run's agents have: every PDW tool and every connected tool, proposals and
writes included. The grant's `access` stays `read`; `full_access_at` and `full_access_by` on it add
full access:

- for V2 runs created from then on; one from before stays as it was;
- where the workflow names no `"pdw"` (the editor's Default) or `"pdw": "write"`. One that names
  `read` or `none` keeps that. A workflow grant moved to standing access follows it;
- only where standing access decides: a workflow, repository or account grant, or a run's own PDW
  approval, still decides as above and gives what it gave before. While an account-wide grant decides
  for every run, the page says full access is not in effect and can still turn it off;
- only for a run the server recorded as admitted with write (`secret_requests.admitted_access`).

PDW's own review and approval rules still decide each mutation, but a connected tool that writes
without PDW's review acts at once. The run's child token is still a PDW `agent` one that never
enters the container: it cannot approve a mutation, manage tokens or act for another run. The same
routes change it, and `/api/sql` reads it in `pdw_standing_full`:

- `POST /api/pdw/standing-read {"access": "full", "confirm": true, "review_token"}`, with
  `pdw_standing_full.full_review_token`; 409 when standing read is off or not in effect, it is on
  already, or the review is stale.
- `DELETE /api/pdw/standing-read {"access": "full", "grant_id"}` returns every run to read on its
  next request. Revoking standing read ends both.

`secret_requests` keeps what a run was admitted with: `admitted_access` (`none`, `read` or `write`,
as the broker answered) and `admitted_awaiting` (it waited for the owner's approval, so that is what
it has once they approve). Its orchestrator is told it: a run still waiting is told it has no access
yet. `audit` records `grant.standing_full_enabled` and `grant.standing_full_revoked`.

**Mixed releases.** A broker that predates standing read matches no `v2_workflows` grant and reads a
moved grant as live, so runs keep their per-run approval (it fails closed); one that predates full
access gives read, and so does a new one before the migration, or to a run that a server which
predates full access admitted (it records no `admitted_access`). Each broker that knows them
writes its version and capabilities (`standing_v2_read`, `standing_v2_full`) to
`secret_broker_status` every minute for each account with PDW (`role_by_column` there says it checks
its database role by column, `deploy/secret-broker/README.md`); PDW settings says each is enforced
only when a broker that knows it reported in the last 5 minutes, and otherwise that it is saved but
not confirmed. Deploy order: the server (which applies the migration) first, then the broker; the
gateway is unchanged. Nothing turns on with an upgrade: each is off until the owner confirms it.

Delivery, on the broker's socket (the gateway calls `/v1/proxy`, `/v1/pdw`, `/v1/github/proxy`
and `/v1/ssh` (SSH access (V2), below); the server will call the rest):

- `POST /v1/fetch {run_token, host, container_id, name, delivery, approval_id, why, cost_estimate}`:
  the server will forward it from a container's agent socket once that socket exists. The broker
  checks the `irt_` itself (live, this host and container) and delivers `exec_env` and
  `tmpfs_file` secrets; a proxy secret is refused, since it must never enter the container.
- `POST /v1/proxy {gateway_token, host, name, approval_id}`: for the gateway's `/secrets/<name>/`
  route, with the catalog's proxy rule. The `igt_` must be derived from a live run credential,
  used from its host, and allow the route `secrets` or `secrets/<name>`. A V2 run's token carries
  `secrets/<name>` for each secret its workflow declares, and its agents reach the entry's API as
  `$INTELLIGENCE_SECRETS_URL/<name, with / as %2F>/<path>` (the run's relay, which adds the token;
  Run containers (V2)): the gateway fills the catalog's header template, sends it only to the
  rule's host, path prefix and methods, and masks the value in the answer, so the value never
  enters the container. This is V1's `intelligence secret` for a catalog secret, without the value.
- A delivery is a lease: a `derived_credentials` row (kind `vault_secret`, the catalog entry's id
  as `upstream_ref`) ending at the first of the catalog's lease, the run credential's hard expiry
  and the deadline of the grant the broker picked. A run fetching the same entry again gets the
  same lease while it ends within those limits as they are now; one that ends later (delivered
  under a grant since revoked or replaced by a shorter one, or before the catalog's lease was
  shortened) is ended and a new lease is made. Refusals are 401 (credential),
  403 (policy, with the reason), 202 (waiting for approval) and 503 (engine not configured).
- **Every delivery is decided now.** A live lease is a record, never an authority: each fetch and
  each gateway `/secrets/` request checks the run's request, the live grant, the delivery, the
  run's `per_run` or this use's `per_use` approval, and a live run credential (and gateway token
  and route), before the vault is read and again, in the transaction that records the delivery,
  after it, so what was revoked, ended or decided while the vault answered stops it. The broker
  reads its clock again as the delivery commits, and the gateway reads its own again when the
  broker's answer arrives: a lease that ended meanwhile (slow queries, a slow answer) is refused
  and nothing goes upstream. A grant or lease is live until its deadline: at that instant exactly,
  it is over.
- **Refusing new requests is not recalling a value.** Revoking a grant, or its expiry, refuses the
  next request at once; it cannot take back what was already delivered. A `/secrets/` value goes
  only into the request it was fetched for, and a request already sent upstream finishes (a revoked
  gateway token cuts it; a revoked grant does not). An `exec_env` or `tmpfs_file` value stays in the
  container's process until it ends, whatever the lease says, and the upstream still honours a
  static key until it is rotated: rotate it when a run that had it is suspect (the `expose`
  events, below).

Every mint, fetch, refusal (`deny`), revocation and exposure is an `audit` row (`secret.mint` and so on), by name and
id, never a value. The broker writes it itself once its role may; until then it writes `secret_events`, and the trigger
`bridge_secret_events` adds the same row to `audit` ([its deployment](../deploy/secret-broker/README.md#the-audit)).
When a run credential is revoked (the cascade marks its leases revoked) or a
lease expires, the broker, woken by `NOTIFY run_credential_revoked` and every 30 seconds, finishes
each lease: one the gateway held is `ok`; a static value that was in a container (`exec_env`,
`tmpfs_file`) cannot be recalled, so it is `exposed`, with an `expose` event for the rotation report.

**The pdw engine** gives each run its own PDW identity (`internal/secretbroker/pdw.go`),
through PDW's delegated issuer (`POST /api/tokens/children`, `DELETE
/api/tokens/children/{id}`; PDW's `docs/agents/access-tokens.md`). Zach mints the issuer once with
PDW's master secret and seals it in the broker: `intelligence secret-broker put-root -account N
-name pdw_issuer`; `BROKER_PDW_URL` is PDW's origin. Unset, or with no root, PDW calls answer 503.

- **Policy.** PDW is a catalog entry with `"engine": "pdw"` (one per account, no vault item or proxy
  rule, delivered by `proxy` only, approval `none` or `per_run`), requested and granted like any
  other. A V2 workflow requests it with `"access": "read"` at admission, by default or when it
  names `"pdw": "read"` (`"pdw": "write"` with `"access": "write"`; `"pdw": "none"`, nothing), and a grant may
  pin `read`; either one makes the run's access read (`Decision.access`), but for a run
  admitted under standing full access (above). Without either it is
  `write`: PDW's own review gate still decides every mutation.
- **`POST /v1/pdw {gateway_token, host, method, path, rejected_credential_id}`**, for the gateway's
  `/pdw/` route, once per request: the `igt_` must be live, from its host, derived from a live run
  credential and allow the route `pdw`, and the run must have requested and been granted PDW. The
  request must be PDW's tools API (`GET /api/tools`, `POST /api/tools/<tool>`, all an agent token
  reaches); with read access only PDW's read tools (`sql`, `search`, `context`, `query`, `run`,
  `feed_list` and the rest of `secretbroker.PDWAllows`'s list, and of the tools PDW proxies from its
  connections only the skills library's reads, `skills__skill_read`, `skills__skill_file`,
  `skills__skill_search` and `skills__skill_list`, which an agent's startup reads, and
  Intelligence's reads, in its guide's order, `intelligence__readme`,
  `intelligence__schema_overview`, `intelligence__describe_table` and `intelligence__query`, each
  run as Intelligence's read-only role), so `propose_mutation`, `feed_push`, `feed_update`,
  `notify`, `connection_call`, Intelligence's other tools (`intelligence__propose_mutation`,
  `intelligence__suggest_model`, `intelligence__workflow_input`, the `show_` cards), every other
  `<connection>__<tool>` and any tool not yet listed are refused (403, a `deny` event). Each name
  is exact; no prefix matches. The list lives in the broker alone: the gateway asks the broker on
  every `/pdw/` request and keeps no list of its own, so a change to it needs only the broker. It
  answers `{token, client_name, base_url, access, derived_credential_id, token_id,
  expires_at}`: the gateway sends `Authorization: Bearer <client_name>:<token>` to `base_url`.
- **Bot turns** get full PDW `write` access (every tool on PDW's tools API, with no per-bot
  capability allowlist), while PDW's own review gate and auto-approval policies still govern
  mutations. A bot may also ask for a temporary approval token and read, claim or withdraw that
  request (`/api/approval-token-requests`), so PDW binds the grant to the bot; it never decides one.
  A Paseo bot turn has no run credential: its `igt_` names the turn and the broker takes that as
  the root (PDW identity on Paseo, in `docs/bots.md`). `read` and `write` keep what they always reached.
- **Minting.** Lazily, on the run's first call: scope `agent`, TTL the run credential's remaining
  life or 8 hours if sooner, idle 30 minutes, named `intelligence-run-<run>-<generation>`, labelled
  `run_id`, `workflow_id` and `host`, asserting `parent_principal: workflow:<id>` (when Zach has not
  let the issuer assert it, the child is minted without one and its proposals go to review). A bot
  turn's is named `intelligence-bot-<turn>`, labelled `bot_id` (the bot's slug), `turn_id` and
  `host`, and asserts `bot:<slug>`. When PDW will not take that name, because the issuer may not
  assert it (403) or PDW is older than bots' names (400), a container bot's child is minted without
  it, as a run's is on a 403, and serves reads and proposals alike. A Paseo bot turn's nameless child
  serves its reads alone: a proposal (`propose_mutation`, `onepassword_request_credential`), or
  asking for, claiming or withdrawing an approval token, is refused with a 403 that says why
  (`no_bot_name`) and never sent, even when a read has already minted that child. Each such call asks
  PDW for the name again, so once it is allowed the same turn can propose. PDW takes no mix of the two
  shapes. A new bot may take an archived one's slug, and with it what PDW still grants that
  principal: revoke an archived bot's grants in PDW. The token lives in the broker's memory only; the child is a
  `derived_credentials` row (`pdw_token`, `upstream_ref` PDW's token id) with a `mint` event.
- **Agents never see an expiry.** The broker replaces the child ten minutes before its end, or
  once it has gone 25 minutes unused (PDW's idle clock is a minute coarse), and at once when the
  gateway reports PDW refused it (`rejected_credential_id`, then retry). A broker that restarts
  mints a new child and retires the one it no longer holds.
- **Revocation.** A replaced or expired child, and every child of a revoked run credential (the
  cascade) or of a Paseo bot turn that ended, is revoked through the issuer by the sweep (`DELETE`), retried with backoff (30 seconds
  doubling, at most 10 minutes) while PDW or the issuer fails, and settled `already_expired` once
  past its own expiry, when PDW refuses it anyway. Revoking the issuer in PDW kills every child.

The static engine reads Vaultwarden through `bw serve` (the Vault Management API) on loopback,
signed in as the broker's own account: `BROKER_VAULTWARDEN_URL` (`http://127.0.0.1:8087`),
`BROKER_VAULTWARDEN_ACCOUNT` (the address bw must be signed in as; any other is refused),
`BROKER_VAULTWARDEN_PASSWORD` or `BROKER_VAULTWARDEN_PASSWORD_FILE` (to unlock) and, optionally,
`BROKER_VAULTWARDEN_COLLECTION` (only items in that collection are read). It unlocks when bw is
locked and syncs hourly. Unset, the broker runs without it and such fetches answer 503.

#### GitHub App engine

The `github_app` engine mints GitHub App installation tokens: each scoped to exactly
one repository and to a profile's least permissions, never `workflows`, `administration`,
`secrets` or `actions:write`.

- **The App.** `BROKER_GITHUB_APP_ID` (its numeric id) and, for GitHub Enterprise,
  `BROKER_GITHUB_API_URL` (default `https://api.github.com`; https only). Its private key is the
  account's sealed root `github_app_key` (`put-root -name github_app_key < app.pem`, PKCS#1 or
  PKCS#8 RSA). For each mint the broker signs the App's JWT (RS256, nine minutes), looks up the
  repository's installation and calls `POST /app/installations/{id}/access_tokens` with that one
  repository and the profile's permissions. A token GitHub returns with more (another permission,
  a higher level, another repository) is deleted at once and refused.
- **Profiles.** `read`: `contents:read`, `metadata:read`. `land`: `contents:write`,
  `metadata:read`, only while the run holds the repository's live land lease
  (`repo_land_leases`: unreleased and before its expiry).
- **Which repositories.** The run's own (`workflow_runs.repo_url`, which the server writes with
  the run's repository: V2 workflow runs, Repository), or a catalog entry with engine
  `github_app` named after the repository (`github.com/acme/lib`; no vault item or proxy rule;
  approval `none` or `per_run`) that the run requested and was granted, like any catalog entry.
  Anything else is refused with the reason: `<repo> is not granted to this run`.
- **Access check** (`internal/secretbroker/github_access.go`). `POST /v1/github/access {account_id,
  repo}` says whether the App reaches a repository, without a run: `{"repo", "status", "reason",
  "settings_url"}`, `status` `allowed`, `denied` (not installed on the owner, an installation that
  leaves the repository out, a suspended one, or no permission to read contents) or `unconfigured`
  (no App id, no key for the account, or one GitHub does not take). It asks GitHub with the App's
  JWT only, mints no token and records nothing; `settings_url` is GitHub's page for that
  installation, or for installing the App. The server answers it to a signed-in session at `GET
  /api/repository-access?repo=github.com/<owner>/<repo>` (Check GitHub access, on
  `/proxy-secrets#repos`), 502 when GitHub or the broker did not answer, and asks it before a Set up
  a repository run starts. [Deploy the secret broker first](configuration-and-deploy.md#deploy).
  A broker from before this route answers 404 and lacks the restrictions on repository requests
  for other repositories and PDW.
- **Two routes on the broker's socket.** `POST /v1/github/credential {run_token, host,
  container_id, repo}` gives a container a `read` token (delivery `credential_helper`); it takes no
  other profile, so a write token never reaches a container. `POST /v1/github/proxy
  {gateway_token, host, repo, profile}` serves the gateway's `/git/` route: `read` with the `git`
  route on the `igt_`, `land` with the `git` and `land` routes and the lease.
- **Reuse.** A run asking again gets the same token while it has more than ten minutes left, then a
  new one.
- **Records and revocation.** Each token is a `derived_credentials` row (kind
  `github_installation`, the repository as `upstream_ref`) and a `secret_github_tokens` row with the
  token sealed. When its run credential is revoked (the cascade), its land lease ends, or it
  expires, the broker's sweep calls `DELETE /installation/token` with the token, records `ok` (or
  `already_expired`) and clears the sealed copy. A failed delete is `failed:<why>`, keeps the sealed
  token and is tried again every sweep until the token expires on its own (one hour at most).

A V2 run's own push never asks for a login that can write: the gateway keeps it on Intelligence's private Git server
([Merging pushed branches](workflows.md#merging-pushed-branches)), and `origin` in the container is that route.

`intelligence git-credential` is the container's side. The host agent's git config for the
container names it, with `useHttpPath` so git says which repository:

```
[credential "https://github.com"]
	helper = !intelligence git-credential
	useHttpPath = true
```

`get` sends `POST /v2/git-credential {"host": "github.com", "path": "<owner>/<repo>"}` to the agent
socket (`INTELLIGENCE_AGENT_SOCK`, default `/run/intelligence/sock/agent.sock`), where the host
agent adds the run credential, its host and the container's id and forwards it to
`/v1/github/credential`. It answers git with `x-access-token` and the token and keeps no local
cache on disk, so every Git read checks current run authorization even when the container's home or
cache directory survives a host restart, while the broker reuses a valid scoped token until ten
minutes before it expires. `store` and `erase` keep nothing. A refusal is printed with its reason
and stops git (`quit=1`) rather than prompting; a host other than github.com gets no answer, so git
tries its other helpers. A V2 run container's agent socket (Run containers (V2)) serves
`/v2/git-credential`: the host agent forwards it to the server's
`POST /api/v2/run-credentials/git-credential`, which calls the broker's `/v1/github/credential`
(`BROKER_SOCKET`).

### SSH access (V2)

A V1 run's agents run on their host and reach other machines with the host's own `ssh`. A V2
run's container reaches only the gateway, so its agents get SSH access to an administration target the
same way they get secrets: brokered, scoped and temporary, with the owner's grant
(`internal/sshaccess`, `internal/secretbroker/ssh.go`, `internal/gateway/ssh.go`). The container
never holds a private key, never reaches the target itself, never forwards an agent, and nothing
on the target changes but what its operator set up once.

- **Targets.** `ssh_targets`: a name (`web-1`), an address and port, the login, the principal the
  target's sshd admits for that login, one to eight pinned host keys (OpenSSH public key lines;
  the gateway refuses any other) and the longest one session may last (`max_session`, an hour by
  default, at most 8). Metadata only. The operator sets the target up once: `TrustedUserCAKeys`
  with the account's SSH user CA's public key, and an `AuthorizedPrincipalsFile` listing the
  principal for the login (a target may list `intelligence-run-<run id>` instead, to admit one run
  only). Intelligence never edits a target.
- **The CA.** The account's user CA is a sealed broker root, `ssh_user_ca` (`intelligence
  secret-broker put-root -account N -name ssh_user_ca < ca_key`, an OpenSSH private key). Without
  it SSH sessions answer 503.
- **Grants.** `ssh_grants` gives one live V2 container run one live target until `expires_at` (at
  most 24 hours away), optionally pinned to one exact `command`. A V1 run gets none. It ends at
  its expiry; when the owner revokes it; when its run ends (succeeded, failed or canceled, a trigger
  on `workflow_runs`: `run_ended`); and when its target is removed (`target_disabled`). Each
  revocation sends `NOTIFY ssh_grant_revoked`. `ssh_grant_status` shows each grant's `state`
  (`live`, `expired`, `revoked`) and its sessions.
- **Routes** (signed-in browser session only, same-origin JSON; a host key, an API key and the run's
  own agents get 401): `POST /api/ssh-targets/review` `{"name", "address", "port", "login",
  "principal", "host_keys", "max_session_seconds"}` (200: what registering would store, each pinned
  key's `type` and SHA256 `fingerprint`, as `ssh-keygen -l` prints it, and the review's `digest`;
  stores nothing, contacts no host), `POST /api/ssh-targets` (the same, plus `"host_keys_verified":
  true`, the owner's word that they checked the fingerprints against the target themselves, the
  reviewed `"fingerprints"` and its `"review_digest"`, which covers every field and key: without
  them 400, for any other target 409; 201 `{"id"}`; a live target's name is unique, 409; no
  private key field, 400; a value that looks like a private key, token or password, in any field or
  a key's comment, 400 without repeating it), `DELETE /api/ssh-targets/{id}` (removed, its grants
  revoked; 404 when already removed or another account's),
  `POST /api/ssh-grants` `{"run_id", "target", "target_id", "command", "reason", "expires_at"}` (201 `{"id"}`;
  404 for another account's run or an unknown target; `target_id`, optional, binds the grant to the
  target the owner reviewed, so one removed and replaced under the same name since is a 404, and
  the target row is locked while the grant is made) and `POST /api/ssh-grants/{id}/revoke` `{}`
  (204; 404 when not live). An agent that needs access asks for it with `intelligence workflow ask`.
- **The SSH targets page** (`/ssh-targets`, linked from Account) is the owner's setup path: it
  lists the account's targets (ID, destination, login, principal, longest session, each pinned key's
  fingerprint, live grants and open sessions) and the removed ones, says whether the broker's SSH
  user CA is configured from the sealed root's presence alone (`secret_broker_roots`, its times,
  never its bytes), and explains that registering grants no access: the operator-managed CA, the
  target's sshd trusting it, network reachability and a separate per-run grant are all needed, and
  agents then use `intelligence ssh`. It claims no connection was tested. Registering reviews the
  draft first and needs the owner's independent host-key confirmation; removing first reads, fresh,
  what it ends. A field that looks like a private key or credential is cleared in the browser and
  never sent, and so is a host key line that is not a supported public key (its type's wire data,
  checked in the browser; comments are stripped before sending). The register section is not a
  form and names no field, so nothing submits without its script. An edit, Clear, leaving the page
  or a newer review aborts a review in flight and its late answer is ignored. The draft is never
  stored (no browser storage, cleared when the page is left).
  `TestSSHTargetsBrowser` (`SSH_TARGETS_BROWSER_OUT`) walks it at desktop and phone sizes.
- **The run page's Access panel.** A V2 run's page (`/workflow-runs/{id}`; not a V1 run's, nor
  the embedded page) has an Access panel (`internal/web/ts/workflows_run/access.ts`) where the
  owner sees and acts on what the run needs, without the workflow editor or handwritten HTTP
  calls. It reads through `/api/sql` (`secret_approval_status`, `ssh_targets`, `ssh_grant_status`,
  `ssh_sessions`) and changes nothing but through the routes above and
  `POST /api/secret-approvals/{id}/approve|deny`, from the signed-in browser session:
  - **Waiting for your approval**: each actionable approval of the run (PDW for the run, or a
    declared proxy secret for the run or one use), with the run, scope, name, requested access,
    delivery, the agent's reason and cost estimate, and Approve and Deny. PDW access that is not
    guaranteed read-only says it may include write (so does its Approve button), and a delivery
    that a grant pins differently from the request, or that would put the value in the container
    (`exec_env`, `tmpfs_file`), is named and flagged.
  - **SSH**: the run's live grants (target, login and address, the exact command or "any command",
    sessions) with Revoke, which asks first; the account's enabled targets; and a grant form: a
    target, a short length (5 minutes to 4 hours, 30 minutes by default) and one exact command by
    default. Any command is a separate choice with its own tick and a warning. Review grant shows
    who (this run and its agents), where, how long (counted from the Grant click) and the command
    scope; only Grant sends it, with the reviewed target's id. A review whose target was removed
    or replaced in the meantime is dropped when the panel next reads, and the server refuses the
    old id in any case.
  - **History**: approvals approved, used, denied or ended (pending when the run ended), grants
    expired, revoked, ended with the run or with their target, and sessions (never their
    commands, input or output).
  - It reads again on Refresh, after each change and when the run changes. A stale action (decided
    or revoked in another tab, or a run that has ended) is refused by the route and the panel says
    so and shows where things stand. Notices and errors never repeat a command. An ended run's
    panel shows its history only. It never decides or grants anything by itself.

  **How a V2 agent asks for SSH access.** It asks the owner with `intelligence workflow ask`,
  naming the target, the exact command and why. The owner grants it on the run's page. The agent
  then runs `intelligence ssh <target> -- <command> [args...]`; it never handles a key (the gateway
  holds a short-lived certificate for each session), and passes any value the command needs on
  stdin, never in its arguments. PDW and proxy secrets need no ask: the run requests them as it
  starts, and a per-run or per-use approval waits in the same panel.
- **`intelligence ssh <target> -- <command> [args...]`** (or one shell command string) inside the
  container runs one command: stdin to it, its stdout and stderr back, its exit status as the
  CLI's (255 when the session ended otherwise, with the reason on stderr). No pty, no interactive
  shell, no forwarding. It asks `INTELLIGENCE_SSH_URL` (the run's relay, `http://127.0.0.1:<port>/ssh`)
  for an HTTP upgrade (`intelligence-ssh/1`, the command in `X-Intelligence-Ssh-Command`), and
  the relay adds the run's gateway token, as for every gateway call.
- **The gateway's `/ssh/<target>` route** checks the token (its host, by WhoIs; the `ssh` route,
  which every V2 run's token carries, since the grant is the policy), then asks the broker
  (`POST /v1/ssh` on its socket) for the session. The broker checks the token again, finds the
  run's live grant for the target that allows the command (pinned to it, or to none), makes a fresh
  ed25519 key and signs a user certificate with the CA: principals the target's and
  `intelligence-run-<run id>`, key id `intelligence run=<id> grant=<id> target=<name>` (sshd logs
  it), valid from 30 seconds ago until the grant, the run credential or the target's longest
  session ends, whichever is first, `force-command` the exact remote command, and no extensions
  at all (no pty, no agent, port or X11 forwarding, no user rc). Each is a `derived_credentials`
  row (`ssh_cert`, the grant as `upstream_ref`) with a `mint` event; a refusal is a `deny` event,
  and the agent gets 403 with the reason. The key lives only in the broker's and the gateway's
  memory. The gateway dials the target, checks its host key against the pins, offering only their
  algorithms, and runs the command. Each session is an `ssh_sessions` row: `command_match`
  (`pinned`, the grant's exact command, or `unpinned`), `command_bytes`, the certificate's serial,
  start, end and `end_reason`. Never the command's text, its stdin or its output: an agent's command
  may hold anything, and the row outlives the grant. A pinned grant's `command` is the owner's own
  (refused if it looks like a credential). Nothing logs a command, stdin or output either: the
  gateway logs the target, run, grant and how the session ended; a refusal names the target only.
  `TestSSHAccessEndToEnd` puts synthetic markers in a command's arguments, its stdin and its output
  and finds none in any SSH, secret, credential or gateway row or in the gateway's log, for a refused
  session, an open one and a finished one.
- **Secrets on the target: stdin, not arguments.** A command's arguments are visible on the target
  (its process list, and sshd's own log of the forced command at `LogLevel VERBOSE`) and are part of
  the certificate the gateway holds in memory. Pass a value the command needs on stdin (`printf
  '%s' "$VALUE" | intelligence ssh web-1 -- tool --password-stdin`), which is streamed to the
  command and kept nowhere, or keep it on the target.
- **Ending a session.** OpenSSH refuses a client's signal to a forced-command session, and closing
  a session without a pty sends its command nothing, so the remote command is a supervisor
  (`sshaccess.Wrap`, POSIX sh): it runs the agent's command in sshd's new process group and, when
  its sshd session process goes (the connection closed) or the certificate's time is up, sends the
  whole group TERM, then KILL two seconds later. So the gateway ends a session by closing it, and
  one cut without a word still ends on time. It does so when the grant is revoked or the run
  ends (the `NOTIFY`, at once), at the grant's end (a timer), when a re-check every 15 seconds finds
  the grant or the gateway token gone, on a hard revoke of the token, when the agent goes away, and
  when the gateway drains (after the drain timeout). The broker's sweep then settles each
  certificate (`revoke_result` `ok`, a `revoke` event).
- **Limits of remote cleanup.** The supervisor ends the command's process group, so background
  jobs, `nohup` and processes ignoring TERM end too (KILL). It cannot end what the command moves out
  of reach: a process in another session or process group (`setsid`, a double fork, a service it
  starts through `systemctl`, `at` or cron), or what a privileged command changes. Those last past
  the session, as with any SSH session: grant a pinned command when that matters. The supervisor
  needs a POSIX `sh`, `date`, `kill` and `ps` on the target and a login shell that runs `exec sh -c
  ...`; it notices a closed connection within about a second, and its own deadline counts from the
  session's start on the target's clock. A target whose sshd keeps its session process after the
  connection closes ends the command at the deadline only.
- **Releases.** The gateway, the secret broker and the server deploy apart, in any order: a broker
  released before SSH access answers the gateway's `/v1/ssh` with 404, which the agent gets as 503
  "SSH access is not available yet"; a broker running before the server's migration settles no SSH
  certificates (there are none) and sweeps the rest as before; a gateway released before it sends
  `/ssh/` on to the provider routes (404); and runs started before the server's release carry no
  `ssh` route (403) until their next container generation. No existing route, row or token changes
  meaning.
- **The lab.** `internal/sshaccess/sshlab` runs an isolated OpenSSH target for tests: `sshd` as the
  test's own user on a free loopback port, with a host key and user CA made fresh in a temporary
  directory, trusting only that CA for the principals it lists. `TestLab*` (sshaccess) check the
  certificate, pinning, principals, expiry, refused forwarding, the forced command and every way a
  command ends; `TestSSHAccessEndToEnd` (gateway) runs the whole path against Postgres: the owner's
  target and grant, the broker as its own role on its socket, the real token verifier, the run's
  relay, a session, the owner's revocation and the run's end each ending a command in flight on the
  target, the next session refused and every certificate settled. Hosts without `sshd` (the image
  build's Alpine stage) skip them.

### Agent API gateway (V2)

`intelligence gateway` (`internal/gateway`) is the one place agents' model API traffic (and the
PDW, GitHub and API-key traffic that needs a secret) leaves from, so a provider sees every
container on every host as one network, and a container never holds a provider token or one of
those secrets. Only a V1 host in gateway mode (`HOST_GATEWAY_URL`, Configuration) routes traffic
to it yet. `docs/v2/provider-egress-matrix.md` records how
each CLI behaves behind it.

- **Anthropic (base-URL mode).** Claude Code runs with `ANTHROPIC_BASE_URL=<gateway>/anthropic` and
  a placeholder `.credentials.json` in the OAuth shape whose access token is the run's `igt_`
  token, so it sends that token as its bearer and keeps its plan, `/usage`, connectors and skills
  (`docs/v2/provider-egress-matrix.md`). The gateway also accepts the token from
  `ANTHROPIC_AUTH_TOKEN` or `x-api-key`, but those are not recommended for Claude Code: they make it
  act as an API-key user with no plan. Only
  `POST /v1/messages`, `POST /v1/messages/count_tokens`, `GET /api/oauth/usage` and
  `GET /api/oauth/profile` are forwarded, to `api.anthropic.com`, matched exactly as sent; any other
  path or method is refused with 403. An unknown prefix is 404.
- **OpenAI / Codex (base-URL mode).** Codex runs with a custom `model_provider` in
  `~/.codex/config.toml` (no `auth.json`): `base_url = "<gateway>/openai/backend-api/codex"`,
  `wire_api = "responses"` and `env_key` naming the variable that holds the run's `igt_` token,
  which Codex sends as its bearer. `supports_websockets` stays unset (off). Only
  `POST /backend-api/codex/responses`, `POST /backend-api/codex/responses/compact` and
  `GET /backend-api/codex/models` are forwarded, to `chatgpt.com`; anything else is 403. The
  gateway injects the login's ChatGPT access token and sets `chatgpt-account-id` from the broker's
  credential; a client's `chatgpt-account-id` is always dropped, so a run cannot choose the account.
  Codex's `originator`, `version`, `session-id`, `thread-id`, `x-codex-turn-state` and other headers
  pass through. `Accept-Encoding` is narrowed to what the usage tap reads (Codex offers `zstd`). A
  successful `POST /backend-api/codex/responses` whose media type arrives as `text/plain` or not at
  all is read for usage as the event stream it is (the client still gets the response's own headers
  and bytes); no other route, status, media type or provider is (`deploy/gateway/README.md`,
  Changes that need their own gateway release). A
  stream ends at `response.completed` (or `response.incomplete` / `response.failed`): the gateway
  closes it to the client then, as Codex streams were seen held open after it.
- **Antigravity / agy (base-URL mode, plus interception).** agy runs with
  `CLOUD_CODE_URL=<gateway>/google` and a placeholder `~/.gemini/antigravity-cli/antigravity-oauth-token`
  whose access token is the run's `igt_` token (its expiry in the future), which it sends as its
  bearer. Only the Cloud Code RPCs agy makes are forwarded, all `POST /v1internal:<rpc>`
  (`loadCodeAssist`, `fetchAdminControls`, `fetchUserInfo`, `fetchAvailableModels`,
  `listExperiments`, `retrieveUserQuotaSummary`, `writeTrajectoryAcls`, `generateContent`,
  `streamGenerateContent`), to `daily-cloudcode-pa.googleapis.com`, with the login's Google access
  token as the bearer; anything else is 403 in Google's error shape (`{"error": {"message", "status"}}`).
  What does not follow `CLOUD_CODE_URL` reaches the gateway through the CONNECT proxy
  (`HTTPS_PROXY=http://run:<igt_ token>@<gateway>:3128`, with `SSL_CERT_FILE` holding the system
  roots plus the gateway CA), which intercepts TLS for four hosts only, by name, on port 443, and
  only for a token that allows `antigravity`: `www.googleapis.com` (`GET /oauth2/v2/userinfo`) and
  `aicode.googleapis.com` (`/v1alpha:fetchConfig`) get the login's bearer like the route above;
  `play.googleapis.com` (telemetry) is refused, so the run token is never sent there; and agy's
  refresh, `POST oauth2.googleapis.com/token` with `grant_type=refresh_token`, is answered by the
  gateway with the run token as the access token and `expires_in` the run token's remaining
  seconds, with no refresh token, and never forwarded (any other request there is refused). The
  gateway never connects to `play` or `oauth2`; it answers the client's TLS with a leaf
  certificate for the host minted from its CA (`INTELLIGENCE_GATEWAY_CA`, cached in memory a day
  at a time), cuts a ClientHello that names another server, and sends allowed requests to the
  real host over its own TLS connection, verified against the system roots. A tunnel is kept
  alive across requests, so each request checks the run token again (as the routes do): once it is
  revoked or expires, every request on an open tunnel, the refresh included, is 401 in Google's
  error shape (403 if it no longer allows `antigravity`), recorded, and nothing is injected,
  answered or forwarded. Every other CONNECT,
  including these hosts on another port or by address, and every tunnel of a token without
  `antigravity`, is untouched: the client sees the real certificate. Usage comes from
  `response.usageMetadata` in the `generateContent` JSON body or the last `streamGenerateContent`
  chunk that carries it (the counts are cumulative). Input is `promptTokenCount` less
  `cachedContentTokenCount` plus `toolUsePromptTokenCount`, the cached part is the cache read,
  and `candidatesTokenCount` plus `thoughtsTokenCount` the output (the thoughts its reasoning), so
  the classes add up to `totalTokenCount`. Intercepted requests are recorded too, their path
  prefixed with the host, and routed like the routes' (the same Router: session affinity,
  failover on a rate limit, the in-flight cap and token buckets, and token caps). Google sends no
  quota headers.
- **Health.** With a database, each gateway process writes its `gateway_heartbeats` row every 30
  seconds, draining included (`internal/gatewayhealth`). The server checks the newest every
  minute: once it is over 3 minutes old, each account holding a live gateway token gets one
  `gateway_down` row in `notices`, one in the stream (`gateway_health`) and one push, never
  repeated while the gateway stays down, and one more of each when it beats again. Nothing alerts
  before a gateway has ever beaten.
- **Run activity.** Each gateway process also counts every V2 run's requests in flight (provider
  streams, WebSocket sessions, secret-route calls) and the last time the run started or finished
  one or moved bytes through a CONNECT tunnel (an intercepted one counts by its requests), and writes
  both to the run's container every 30 seconds (`RunActivity`; `containers.gateway_open_at` and
  `gateway_called_at`): the stall watchdog's gateway signal (Run container liveness (V2)). It waits for no other
  transaction: a container that one holds is written 30 seconds later. Calls refused over the token cap are left out.
  A gateway from before these two columns writes `gateway_run_activity`, and the watchdog reads both.
- **WebSockets, off by default.** With `-websockets` (`INTELLIGENCE_GATEWAY_WEBSOCKETS=true`) the
  gateway relays Codex's Responses over WebSocket: only `GET /backend-api/codex/responses` with an
  Upgrade (what the built-in ChatGPT provider, or a custom one with `supports_websockets = true`,
  sends). It makes the upstream handshake itself, with the credentials an HTTP request gets
  (same stripping and injection, client cookies and account id dropped, `Set-Cookie` dropped from
  the answer), and offers upstream only the client's `permessage-deflate`, the one extension it
  reads. After the 101 it relays every frame both ways byte for byte, pings, pongs and close frames
  included, so close codes reach the other side as sent; when either side hangs up, so does the
  gateway. A refused handshake (401, 429, ...) reaches the client as sent. A copy of each text
  message is inflated (context takeover kept per direction) and read: each response, from the
  client's `response.create` to the server's `response.completed` (or `.incomplete`, `.failed`,
  `error`), is a `gateway_requests` row with status 101 and its usage, and the `codex.rate_limits`
  frame that a WebSocket gets in place of the `x-codex-*` headers is kept as those headers (quota,
  `usage_readings`). A response cut short is recorded with what ended it (`client_closed`,
  `upstream_closed`, `idle`, `drained`, or `revoked` when a hard revoke of the token cuts the
  session as it cuts an HTTP stream); a session with no response is one row. An upgrade from a
  token over its budget is refused like any request (403 `intelligence_budget_exceeded`). A session that
  sends nothing either way for the idle timeout is cut, and a drain waits for sessions as it waits
  for requests. A session is routed as a request is: it holds one of the run's in-flight slots
  while it lasts (one response at a time), its login is the one its `session-id` is bound to, and a
  handshake refused as rate-limited (429, 529), or a rate-limit `error` frame in the session, cools
  that login; nothing is retried once upgraded, so Codex's own reconnect lands on the next login.
  Off (the default), every upgrade is refused with 403 and Codex uses SSE.
- **Who may call.** The token is checked with `gatewayauth` against the tailnet host the request
  came from: tailscaled's local API WhoIs of the caller's address, which must name the token's
  host. Behind `tailscale serve` the connection comes from loopback, so the caller is the last
  `X-Forwarded-For` entry (`-trust-forwarded`, on by default; only loopback connections are
  read that way, and connections from `-trusted-forwarders`, for `tailscale serve` in a sidecar
  container on a Docker network). A missing, unknown, expired, revoked or other host's token is 401; a token that
  does not allow the provider is 403; a caller that is not a tailnet node is 401. Errors from the
  gateway itself use the provider's error JSON with an `intelligence_*` type
  (`intelligence_unauthorized`, `intelligence_forbidden`, `intelligence_no_login`,
  `intelligence_run_busy`, `intelligence_throttled`, `intelligence_budget_exceeded`,
  `intelligence_gateway_unavailable`, `intelligence_upstream_unreachable`).
- **Token caps and revocation.** A request whose token's scope (its run, or the token itself) has
  used its `cap_tokens` (Run credentials, above), as recorded in `gateway_requests`, is refused
  with 403 `intelligence_budget_exceeded` before any login is touched, and signalled (Run
  credentials, above). The request that crosses the cap is not cut, so a scope can end a turn over
  it. If the use cannot be read, the request is refused with 503. A revoked token is refused as soon
  as the revocation's `NOTIFY` arrives; a hard revoke (`cut:<id>`) also cuts that token's requests
  in flight, recorded with `error_type` `revoked`.
- **Credentials.** Every client credential and forwarding header (`Authorization`, `x-api-key`,
  `Proxy-Authorization`, `Cookie`, `Forwarded`, `X-Forwarded-*`, `X-Real-Ip`, `Tailscale-*`) is
  stripped, and the account's broker login's access token is injected as the bearer, with
  `anthropic-beta: oauth-2025-04-20` merged in if missing (Anthropic) or `chatgpt-account-id` set
  (Codex). The gateway reads the token from the login's sealed `broker_provider_logins` row
  (`INTELLIGENCE_SECRETS_KEY`), picked as below; the broker is still the only code that spends a
  refresh token.
- **Which login (quota-aware routing).** Each session (provider, run (or a host-scoped token's
  host), and the CLI's session id: Claude Code's `x-claude-code-session-id`, Codex's `session-id`,
  else the token's) stays on the login its first request was given, in `gateway_affinity` until
  the token ends, so its prompt cache and server-side state stay on one account. An unbound session
  gets the eligible login whose quota would expire unused first: the highest pace, percent left
  minus percent of the window still to run, the lower of its 5-hour and 7-day windows (the rule of
  `usage_pace` and `model_group_candidates`; `subbroker.Quota`). For each window the gateway
  compares the latest header observation (`gateway_login_state.quota_windows`, with
  `last_headers` for older records) with the meter. It uses the meter if the header is
  missing, expired or older. A newer header without a reset can still use the meter's
  time remaining. If the meter query fails or exceeds 0.3 seconds, only logins without
  custom limits can serve, using headers alone. A login nothing has
  read counts as exactly on pace (0), and equal paces go to the most left. A login with 5% or less
  left in either window (the reserve; a window that has reset is full) comes after every other, but
  still serves when no other can. An explicit usage limit on Plans overrides this fallback.
  Once any applicable window reaches that limit, even a bound session must move, and
  a request blocked by plan limits gets 429 with the earliest retry time across logins.
  Each login waits for all its limiting windows to reset. A paused plan or an unknown
  reset gets a one-minute retry.
  A generation whose model cannot be identified checks all pools with a custom limit.
  Identifiable models check only their own and shared pools.
  A bound session does not move because another login ranks higher,
  only when its own is no longer eligible, or is at the reserve while another eligible one is not.
  Eligible: enabled, not `needs_enroll`, a live access token, and not cooling. A rate-limit or
  overload answer (429, 529, or a quota marked `rejected`) cools the login until the provider's
  reset (`retry-after`, else the exhausted window's reset, else a minute; 30 s for an overload), in
  `gateway_login_state.cooling_until`. If it comes before any byte reached the client, the session
  is rebound to the next best login and the request is sent there once (requests over 32 MiB are not
  kept to send again); the client never sees it, and the `gateway_requests` row names the attempt it
  failed over from. After bytes have streamed (an error event inside the stream), it passes through
  and the CLI's own retry lands on the rebound login.
  **Antigravity's models and quota groups.** Google meters an Antigravity login in two groups,
  `claude-gpt` and `gemini` (`subbroker.AntigravityGroup` maps a model to its group), and also
  refuses a single model that is out of capacity while the others of its group go on. So a 429 to a
  generation holds only part of the login (`gateway_login_holds`), and every other model, and calls
  that are no generation (`fetchAvailableModels`, `loadCodeAssist`, ...), go on using it:
  - **The exact model**, always: until the time Google's refusal gives (`retry-after`, or in the
    error body `RetryInfo`'s `retryDelay`, `ErrorInfo`'s `quotaResetDelay` or `quotaResetTimeStamp`,
    or the message's "reset after ..."; the latest, from 5 seconds to 8 days), else a minute.
  - **Its whole group**, only when the newest reading of one of the group's windows
    is under 15 minutes old and not from the future, at 100%, and has a reset to come no later than
    the window is long (`gateway_used_up_windows`): until that reset. Each request checks the same
    again: once a reading shows quota left or cannot be trusted, or none has come for 15 minutes, the
    group's hold no longer counts, so a wrong or old reading never blocks a group for hours. The
    model's own hold stays.

  A request waits for the later of the two. With a second login, a held model moves to it under a
  binding of its own, and the session's other calls stay where their prompt cache is. With none, the
  client gets 429 `intelligence_no_login` that names the group, if the group is what is used up on
  every login, or else the model, and the time. A login has at most 32 models held; past that the
  ones that end soonest go. Ended holds are deleted when the login is next held, and every ten minutes.

  The model is the request body's top-level `model`, read in the copy already kept for a second try;
  no body is stored. A generation whose model cannot be read (a body over 32 MiB, encoded or not
  plain JSON, or a name over 200 characters or with odd ones), or is of neither group, ignores
  holds on named models and groups. Custom plan limits still apply across all pools.
  A 429 to one holds only such generations, for a minute at most. The gateway
  logs, once an hour at most, that a model could not be read, and why. A 429 to a call that is no
  generation cools the whole login, as for Claude and Codex.
  A 401 asks the broker to refresh the login if the refused token is still its current one (under
  the broker's advisory lock, so racing requests refresh it once) and is sent once more. With no
  eligible login, the client gets 429 `intelligence_no_login` with `retry-after` the soonest a
  cooling login comes back (503 if none will by itself). Fairness: each run (or host-scoped token)
  has at most 8 requests in flight (a ninth waits up to a minute, then 429
  `intelligence_run_busy`), and a token bucket on each login (2 requests a second, bursts of 60;
  a request held up to 30 s, then 429 `intelligence_throttled`), so one runaway run cannot drain a
  shared login for every other. A host-scoped token is a whole V1 host's, so its host's in-flight
  cap and requests a second are set apart (`-host-run-cap`, `-host-bucket-rate`; default a run's).
- **Pass-through.** Every other request header and the body go upstream byte for byte; the
  response streams back as it comes (each chunk flushed) with its status, headers and encoding,
  but no `Set-Cookie`. An upstream that sends nothing for 10 minutes is cut.
- **Dead upstream connections.** A network that drops for a moment can leave a connection to a provider
  dead with no reset, and every request multiplexed on it would hang until the kernel gave up, after
  about 15 minutes. So every connection the gateway opens to a provider, a secret route's upstream, a
  token endpoint or a usage meter is dropped within about 30 seconds of going silent
  (`internal/gateway/upstream.go`): HTTP/2 sends a PING after 15 seconds without a frame and waits 10
  for the answer, sent bytes may stay unacknowledged for 30 seconds (`TCP_USER_TIMEOUT`, Linux only),
  and keepalive probes find the ones without a PING (HTTP/1.1, WebSocket). The requests on it get 502
  (`upstream_unreachable`; a stream under way is `stream_cut`), and the next one opens a new
  connection. A model that thinks without sending anything is not cut: its server still answers pings
  and probes. CONNECT tunnels have the same probes and a limit of 2 minutes, since Linux also counts a
  peer that is there but reads nothing.
- **Accounting.** A tap reads a copy of each response (gzip or deflate decoded; SSE or JSON) for
  the model and usage: Anthropic's `message_start` and `message_delta` give input, cache write (in
  all, and the parts kept for 5 minutes and an hour: Prompt cache lifetimes, below) and read,
  output and thinking tokens; Codex's `response.completed` gives `input_tokens` (of which
  `cached_tokens` and `cache_write_tokens`; the row's `input_tokens` is the rest, so the three add
  up to the provider's input and each is priced once), `output_tokens` and `reasoning_tokens`. It
  never holds the stream: past 4 MiB behind, it gives up on the parse. Each request becomes a
  `gateway_requests` row (refusals of a verified token too), and the quota headers
  (`anthropic-ratelimit-unified-*`, or Codex's `x-codex-*` but the opaque `x-codex-turn-state`)
  become the login's `gateway_login_state`. Codex's primary and secondary windows
  (`x-codex-*-used-percent`, `-window-minutes`, `-reset-at`) and Claude's week
  (`anthropic-ratelimit-unified-7d-utilization`, a fraction read as a percent, and `-7d-reset`)
  also become `usage_readings` with `source = 'gateway'`, as runs like hosts' readings, on the
  plan login hosts name it by (made if no host reads it, and then readable by the account that
  holds the broker login). A gateway-routed host runs no `cswap`, and headers come only with
  traffic, so the gateway also reads every enabled Claude broker login's meter
  (`GET https://api.anthropic.com/api/oauth/usage`, with the login's own token) at start and every
  5 minutes (`ClaudeMeter`), and writes its `7d` and model-scoped weeks (`fable/7d`) the same way:
  a login the router sends nothing to, or one every run waits on, keeps a current week. A login
  whose token ended or was refused is refreshed by the broker and read once more. Claude's 5-hour
  window stays in gateway state. The `plan_windows` function includes it for explicitly
  limited logins. In `gateway_login_state`, `last_seen_at` tracks completed responses and
  `headers_at` dates the last raw quota headers. `quota_windows` keeps the latest usage,
  reset and observation time independently for each five-hour and weekly window.
  The observation time comes from the HTTP response headers or WebSocket quota frame.
  A partial response leaves other windows alone, even when streams finish out of order
  or records are replayed. Rows are written in batches every second. While the database
  is unreachable they wait in a spool file on local
  disk (`-spool-dir`, bounded by `-spool-max-bytes`; past it, new records are dropped and logged)
  and are replayed once it is back, by this process or the next. A row the database refuses on
  replay (its account deleted meanwhile) is dropped. No token reaches a log, a row, an error or a
  response header.
- **T3 Code hub (CLIProxyAPI management routes).** The gateway's HTTP port also answers the
  management routes of a CLIProxyAPI hub, so T3 Code (**Settings -> Providers -> Usage providers ->
  Add hub**) shows the broker logins' pooled limits, and Codex's reset credits, under **Usage ->
  Limits** and in thread details. They are on the same origin as `/anthropic/*` and `/openai/*`, so
  T3 Code binds them to the Claude and Codex instances whose endpoints are those routes. Off until
  `INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY` (at least 32 characters, never an `igt_` or `irt_`
  token) and `INTELLIGENCE_GATEWAY_HUB_ACCOUNT` (the username whose broker logins it serves) are
  set; off, every route is 404. Each takes the key as its bearer, compared in constant time over
  its SHA-256, from a tailnet node (WhoIs, as above); a missing or wrong key, or a run or gateway
  token, is 401, and the key is never a gateway token on the provider routes.
  - `GET /v0/management/auth-files`: `{"files": [...]}`, the account's Claude and Codex broker
    logins, each with `id` and `auth_index` (the login's id), `provider` (`claude` or `codex`),
    `email` (the login), `status`, `disabled` (disabled, or waiting for a new enrollment) and, for
    Codex, `id_token: {chatgpt_account_id, plan_type}`. No token.
  - `POST /v0/management/api-call` `{auth_index, method, url, header, data}`: one call with the
    login's current access token as the bearer (the client's `Authorization: Bearer $TOKEN$` is
    replaced, `chatgpt-account-id` is set from the login, and `anthropic-beta: oauth-2025-04-20`
    added for Claude), answered `{status_code, body}`. Only these, matched byte for byte, with the
    login's own provider: `GET https://api.anthropic.com/api/oauth/usage` (Claude);
    `GET https://chatgpt.com/backend-api/wham/usage`,
    `GET https://chatgpt.com/backend-api/wham/rate-limit-reset-credits` and
    `POST https://chatgpt.com/backend-api/wham/rate-limit-reset-credits/consume` (Codex). Any other
    URL or method, a query, port or escape, another provider's login, another ChatGPT account, a
    disabled login and an upstream redirect (never followed) are 403, so the key never makes the
    gateway a general credential-injecting proxy. Only `Accept`, `Content-Type`, `User-Agent`,
    `anthropic-beta`, `anthropic-version`, `OpenAI-Beta` and `Originator` go upstream from the
    client's headers; `data` (a JSON string) is the body. A token within a minute of its end, or one
    the provider refuses with 401, is refreshed by the broker (as for a turn) and the call sent once
    more. The token is masked in the answer and never logged; an unreachable provider is 502.
  - `POST /v0/management/reset-quota` `{auth_index}`: ends the login's cooling in
    `gateway_login_state` and the holds of its models and groups, and drops its quota headers, so turns are routed to it again at once,
    after T3 Code redeems a Codex reset credit. `{"status":"ok","cleared":<was cooling>}`.
  - `GET /v0/management/auth-files/models`: 404, so T3 Code counts each login for every model of
    its provider.

  Set up T3 Code on a tailnet host the gateway's ACL lets reach port 8443, with a client gateway
  token for that host (Run credentials, above): on **Account -> Client gateway tokens**, name it
  (say "T3 Code"), pick the host T3 Code runs on, keep Claude and Codex, and copy the `igt_` token
  it shows once (or `POST /api/gateway-tokens` `{"name":"T3 Code","host":"<host>",
  "providers":["claude","codex"]}` from a signed-in session). It lasts a year by default and has
  no token cap unless you set one, so T3 Code needs no daily re-mint; revoke it on the same page
  and T3 Code's turns are refused within a second or so. Both instances below and the hub use the
  same gateway origin. T3 Code puts the hub's limits on an instance whose endpoint is the hub's
  origin, and reads that endpoint from the instance itself: a Claude instance's from
  `ANTHROPIC_BASE_URL` in its environment (or Claude's `settings.json` env), a Codex instance's from
  the base URL of the model provider its app-server's `config/read` reports. With
  `intelligence client` installed on the host (Direct clients through the gateway, below), the
  token stays in a file and out of T3 Code:
  1. Claude instance: binary path `claude-via-intelligence` (the shim), and in its environment
     `ANTHROPIC_BASE_URL=https://<gateway>:8443/anthropic` (not secret; the shim adds the token).
     Without the shim: that and `ANTHROPIC_AUTH_TOKEN=<igt_ token>` (sensitive).
  2. Codex instance: binary path `codex-via-intelligence`; its `-c` model provider is what
     `config/read` reports. Without the shim: in its `config.toml`, a `model_provider` with
     `base_url = "https://<gateway>:8443/openai/backend-api/codex"`, `wire_api = "responses"` and
     `env_key` naming the variable that holds the `igt_` token.
  3. **Settings -> Providers -> Usage providers -> Add hub**: URL `https://<gateway>:8443`, management
     key the gateway's `INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY`.
  4. Antigravity instance (a token that allows `antigravity`, and `intelligence client` with the
     gateway CA): binary path `named/agy` in the shims' directory, since T3 Code takes an
     Antigravity binary only when it is called `agy` or `antigravity`; no environment. T3 Code
     runs it as `agy acp --gemini-dir <its profile> --app-data-dir antigravity-acp` and keeps its
     own Google sign-in in that profile, so the instance still needs one sign-in in T3 Code (it
     only satisfies T3 Code; turns use the broker's logins). The hub lists only Claude and Codex
     logins, so no hub limits show on it; T3 Code's own quota check (`agy usage --json`, run with
     a private `HOME`) is not routed and shows that sign-in's own quota.

  `TestHubEndToEndAsT3Code` runs T3 Code's exact sequence (auth-files, the usage and credit calls,
  consume and reset-quota) beside Claude and Codex turns on one gateway origin.
- **Direct clients through the gateway (`intelligence client`, `internal/clientgw`).** The host
  side of a client gateway token, for Claude Code, Codex, Antigravity (`agy`) and T3 Code run by
  hand on a host. It never changes a client's own login (`~/.claude`, `~/.codex`, agy's
  `antigravity-oauth-token`, a keychain): it changes only the env and arguments of the process it
  starts (and, for agy, a private overlay of agy's directory), so the host's own login stays ready
  as the fallback.
  - `intelligence client install --token-file <path> --gateway https://<gateway>:<port>
    [--gateway-ca <cert>] [--providers claude,codex,antigravity] [--proxy <host>:<port>]` copies
    the `igt_` token from a file (never an argument) to `~/.config/intelligence/client-gateway.token`
    (0600; a token anyone else can read is refused), keeps the one it replaces as
    `client-gateway.token.prev`, and writes the gateway, providers (default all three; `agy` is
    taken for `antigravity`) and CONNECT port (default the gateway's host, port 3128) to
    `client-gateway.json` (no secret). `--gateway-ca` copies the gateway CA's certificate (the
    public `INTELLIGENCE_GATEWAY_CA` certificate, never the file with its key: a PEM with any block
    but `CERTIFICATE`, or a certificate that is not a CA, is refused) to
    `client-gateway-ca.crt`; agy is routed only with it. It prints only the token's fingerprint
    (the first 12 hex digits of its SHA-256) and the CA's subject. The gateway URL may be quoted, as
    an env file holds it.
  - `intelligence client exec -- <claude|codex|agy> [args]` runs the CLI in place of itself.
    - Claude Code gets `ANTHROPIC_BASE_URL=<gateway>/anthropic` and
      `ANTHROPIC_AUTH_TOKEN=<token>`, and an hour's prompt cache unless its env names a lifetime
      (Prompt cache lifetimes, below).
    - Codex gets `-c model_providers.intelligence={…base_url="<gateway>/openai/backend-api/codex",
      wire_api="responses",env_key="INTELLIGENCE_CLIENT_GATEWAY_TOKEN"}` and
      `-c model_provider="intelligence"` ahead of its own arguments, with the token in that
      variable, and loses `OPENAI_BASE_URL`.
    - agy (or `antigravity`) gets what a run's agy gets (Antigravity, above):
      `CLOUD_CODE_URL=<gateway>/google`; `HTTPS_PROXY` (and `https_proxy`) the CONNECT port with
      the token as the password, so the hosts agy reaches outside the Cloud Code route are
      intercepted; `NO_PROXY` (and `no_proxy`) the gateway's host, its domain (the host less its
      first label, when two or more labels remain: the tailnet's), loopback, the private and CGNAT
      ranges (RFC 1918's three, the CGNAT range of RFC 6598 that tailnet addresses use, `fc00::/7`
      and `fe80::/10`) and `.local`, which the CONNECT port refuses, so the tools an agy session starts
      still reach tailnet and LAN hosts directly; `AGY_CA_CERT` the gateway CA and
      `SSL_CERT_FILE` a bundle of the existing `SSL_CERT_FILE` (else the system's) plus that CA;
      and `AGY_CLI_FORCE_FILE_TOKEN_STORAGE=1`, agy's switch to read its credential from a file,
      not a keychain. (T3 Code sets `AGY_ACP_FORCE_FILE_STORAGE=1` for `agy acp` on its own; agy
      1.5.29 has no such variable, so whether `agy acp` reads the file on macOS is checked per
      host before a T3 Code Antigravity instance is pointed at the gateway.) It runs against an overlay in
      `~/.local/share/intelligence/client-agy/<hash of the source>/`: of the `--gemini-dir` it was
      given (T3 Code's profile; the flag and `GEMINI_HOME` are pointed at the overlay), else of
      `GEMINI_HOME`, else of `$HOME` (`HOME` pointed at it). Every entry of the source is
      symlinked in except the app data directory's `antigravity-oauth-token` (`antigravity-cli`,
      or `--app-data-dir`), which is a placeholder holding the token (no refresh token, an expiry
      30 days ahead; the real file's `auth_method` and email kept, never its tokens), rewritten at
      each start. agy evicts a credential a server rejects: through the overlay, a revoked token
      removes only the placeholder, and the host's own login is never sent to the gateway. New
      files agy writes at the top of the overlay stay there.
      In an overlay of a Gemini directory (`--gemini-dir` or `GEMINI_HOME`, not `$HOME`), agy's
      `brain` and `conversations` are kept in the source's app data directory, since T3 Code reads
      there what a swarm is doing, follows no link, and stops a turn that looks idle for 15 minutes.
      Each start makes them there (0700) if they are missing, and moves ones an earlier start left
      in the overlay: directory and link change places in one step (`renameat2` on Linux,
      `renamex_np` on macOS), under a lock on both app data directories. A move waits for a later
      start while an agy uses the overlay or the source (by its flag, `GEMINI_HOME`, `HOME` or, on
      Linux, an open file). Nothing is merged or overwritten: with a real directory on both sides, a
      link or file that does not belong, or the two on different filesystems, they stay as they are.
      agy starts in every case, with the reason on stderr. `worktrees` stays in the overlay, since
      Git worktrees hold its absolute path.
    - Every other credential variable is dropped.
    - An endpoint variable already set to the gateway's own route (`ANTHROPIC_BASE_URL` to its
      `/anthropic`, `CLOUD_CODE_URL` to its `/google`; a T3 Code instance's environment) is routed
      the same; set to anything else (a run agent on the gateway relay), or agy given
      `--cloud_code_endpoint`, the CLI starts unchanged.
    - It starts the CLI on the host's own login, and says why on stderr, when the switch is off,
      nothing is installed, the setup does not name the provider, the token file is unreadable or
      loose, the agent is bound to a leased broker login, the gateway's `/healthz` does not answer
      200 within 3 seconds, or, for agy, no gateway CA is installed, `HOME` is not absolute or the
      overlay cannot be made. If the setup names a gateway, it then also removes an
      `ANTHROPIC_BASE_URL` or `CLOUD_CODE_URL` set to that gateway's route (and an `igt_`
      `ANTHROPIC_AUTH_TOKEN` beside it), which would send the host's login to the gateway and be
      refused. With nothing installed it cannot tell the gateway's URL from another, so it leaves
      the URL as it is.
    - `INTELLIGENCE_CLIENT_GATEWAY=off` in its env does the same for one shell or process. Other
      CLIs pass through untouched. The token is in the CLI's env, so the processes it starts
      inherit it, as a run agent's do.
  - **Paseo agents.** The provider wrapper (`intelligence sandbox exec`, Configuration's
    `HOST_GATEWAY_URL`) gives every Paseo agent the relay does not take the same route
    (`clientgw.AgentRoute`): Zach's own agents, a schedule's, a run's agy, and a run's agent whose
    relay is gone or whose provider the host token does not allow, so on a host with a client
    gateway set up every Paseo agent of its providers runs on the gateway. A host without one
    leaves them as they were, silently; a setup that cannot take one (off, a provider it does not
    allow, a leased login, no gateway CA for agy) says why on stderr and leaves it as it was. A bot's
    agy takes this route too, but for its model calls (Gateway attribution on Paseo).
  - **Meters.** On such a host the usage meters do not read its own sign-ins for the providers it
    routes (`clientgw.RoutedProviders`: its setup on and naming them, a readable token, and for
    antigravity a gateway CA; the gateway is not probed): no `cswap`, `claude auth status`, `agy`
    or `~/.codex` read for them, only the broker logins it leases. The read says so, and the server
    sets `usage_sources.gateway` on the provider's row (`account` `''`, note saying so), closes the
    open `login_incidents` on the host's own logins for it (`resolved_by = 'gateway'`), and
    `login_alerts` shows nothing about them, broken or expiring. `intelligence client off` reads
    them, and alerts on them, again from the next read (5 minutes). Claude's week then comes from
    the gateway's quota headers (Accounting, above). The host's own agy sign-in, which usage names
    `default`, is no longer read either: migration `20261214T1738` moved model group members on
    Antigravity `default` to the account's broker login where the readings showed one account (the
    same window, percent and reset within 10 minutes); pick the broker login's email for new ones.
  - `intelligence client shim [--dir <dir>]` writes `claude-via-intelligence`,
    `codex-via-intelligence`, `agy-via-intelligence` and `named/agy` (the agy shim again, under the
    only name T3 Code takes for Antigravity) in `~/.local/share/intelligence/client-shims/` by
    default: two-line `sh` scripts that run `intelligence client exec -- <absolute path of the
    CLI>`, for clients that take a binary path but no arguments. In T3 Code, add Claude, Codex and
    Antigravity instances whose binary path is the shim (the Claude one with the gateway's
    `ANTHROPIC_BASE_URL` in its environment, T3 Code hub above), beside the instances on the host's
    own login, so either is one pick away. A later `-c model_provider=…` from the caller overrides
    the shim's for Codex.
  - `intelligence client off` sends every new session back to the host's own login at once (the
    rollback); `on` routes them through the gateway again; `status` shows the switch, the gateway,
    the providers, the gateway CA, the installed and previous tokens' fingerprints and whether the
    gateway answers. A session already running keeps the env it started with: after `off`, start
    it again to move it.
  - **Rotation.** Mint a new token for the same host and name on **Account -> Client gateway
    tokens**, `install` it (new sessions take it at once; agy's placeholder is rewritten at each
    start), restart the sessions that should move, then revoke the old token once
    `client_gateway_tokens.last_used_at` shows it idle. To go back mid-rotation,
    `install --token-file ~/.config/intelligence/client-gateway.token.prev`.
  - **Checking it.** `client_gateway_tokens` shows each token's `last_used_at` and `used_tokens`, and
    `gateway_requests` rows whose `credential_id` is the token's `id` (and `run_id` NULL) are the
    clients' turns, `provider` `claude`, `codex` or `antigravity` (agy's intercepted requests have
    their path prefixed with the host).
- **CONNECT egress (proxy port, `:3128`).** General egress for everything that is not a provider
  API (git, npm, Go modules, pip): `HTTPS_PROXY=http://run:<igt_ token>@<gateway>:3128`. Each
  `CONNECT host:port` carries the token in `Proxy-Authorization`: Basic with the token as the
  password (or the user), Basic with the bare token, or Bearer. It is checked as for the provider
  routes, against the caller's tailnet host; a missing, unknown, expired, revoked or other host's
  token, or a caller that is not a tailnet node, is 407 with a `Basic` challenge, on a connection
  left open so the client can answer it (curl's and git's `anyauth`). Only `CONNECT` is served
  (405 otherwise). The gateway resolves the target itself, so clients need no DNS, and refuses
  with 403 a name or any resolved address on the deny list (`-connect-deny`) and any loopback,
  private, link-local, tailnet (CGNAT) or `localhost` destination, so a run cannot reach the
  gateway's own machine or the tailnet through it; it dials the address it checked. An unresolvable
  or unreachable target is 502 (504 on timeout). After the 200 it reads the client's TLS
  ClientHello for its SNI without holding up a server that speaks first (an SSH banner); a denied
  SNI is cut before a byte reaches the destination. It terminates TLS only for antigravity's
  intercepted hosts (above); every other tunnel is opaque. Behind
  `tailscale serve --tcp --proxy-protocol 2` connections come from loopback, so the caller is the
  PROXY protocol header's source (v1 or v2, `-trust-forwarded`); a loopback connection without one
  is refused. A tunnel idle for 10 minutes is cut; on SIGTERM, tunnels idle for 5 seconds are
  closed and busy ones waited for, up to the drain timeout.
- **Egress accounting.** Bytes each way and tunnels opened are summed in memory per run (or host,
  for a host-scoped token), caller host, SNI (the CONNECT host when there is none) and minute, and
  added to `gateway_egress` every second. While the database is unreachable the sums stay in memory
  (up to 100,000 rows; past it new rows are dropped and logged), and what is left at exit is
  written to a file in the spool directory, which the next flush of a gateway sharing it adds back.
- **Prompt cache lifetimes (`internal/promptcache`).** Claude Code keeps its prompt cache for an hour
  on a subscription and for 5 minutes with an API key, and the bearer (`ANTHROPIC_AUTH_TOKEN`) that
  routes it here counts as a key. An hour's cache write costs 1.6 times a 5-minute one, so it pays
  only for a session that goes quiet for longer than 5 minutes and then goes on. Each launch says
  which it is with `CLAUDE_CODE_PROMPT_CACHE_TTL` (the main conversation);
  `CLAUDE_CODE_SUBAGENT_PROMPT_CACHE_TTL` (its own subagents) is always `5m`:

  | Claude session | Lifetime | Set by |
  | --- | --- | --- |
  | A bot's warm session on a Paseo host (chat, goal, a routine that shares it) | `1h` | the host's launch (`hostclient.botAgentEnv`) |
  | A container bot's turn whose session its host may keep for the next one | `1h` | the same, and the container's Paseo daemon for a session gone on with |
  | A bot's isolated turn (`isolated_session`), and any container turn on a host that keeps no sessions (`bot_sessions` in `hosts.features`) | `5m` | the same |
  | The orchestrator of a one-step workflow started automatically by a schedule (V1 or V2) | `5m` | the host's launch (`hostclient.createAgent`) |
  | All other run orchestrators, including a schedule's **Run now** | `1h` | the same |
  | A run's project finder, an answer to a proposal question | `5m` | the same |
  | A run worker launched without a lifetime, including a builder or lander | `1h` | the provider wrapper or client gateway (V1), or the container's Paseo daemon (V2) |
  | A checker or reviewer that only reads and reports once, or another short-lived worker | `5m` | the orchestrator's `paseo run --env CLAUDE_CODE_PROMPT_CACHE_TTL=5m` |
  | A checker or reviewer that waits on tests of over 5 minutes, or that is asked to look again | `1h` | the same, with `1h` |
  | A Paseo schedule's agent | `5m` | the provider wrapper, which finds its workspace in Paseo's schedule files |
  | A person's own session (`intelligence client`, T3 Code, a Paseo agent) | `1h` | `clientgw` |

  The server records automatic firings in `workflow_runs.automatic_schedule`. Deleting the schedule
  or starting an already queued run by hand leaves that flag unchanged. For automatic firings with
  exactly one step in the run's saved workflow version, the server sends the orchestrator label
  `intelligence.singleStepSchedule=true`. These runs usually finish in one burst. A wait for an
  answer or a slow command can expire the cache, but the lifetime stays at `5m` on resume.
  If either the server or host predates the label, the orchestrator keeps `1h`.

  In V1, the wrapper and `clientgw` respect a lifetime already in the environment. In V2, Paseo
  applies each agent's `--env` over the daemon's defaults for that launch. A session keeps the env it
  started with: the first turn after a host takes a change to it starts a warm bot's session afresh
  (`env_changed`), and a run's agent keeps its old lifetime until it ends. The gateway and the
  host's relay pass `anthropic-beta` and the body's `cache_control` on as sent (the gateway only adds
  its OAuth beta when missing).

  `gateway_requests` says what each request got: `cache_write_5m_tokens` and `cache_write_1h_tokens`,
  Anthropic's `cache_creation.ephemeral_5m_input_tokens` and `ephemeral_1h_input_tokens`, are the
  parts of `cache_write_tokens`. Both are 0 beside a cache write from before the columns, or from a
  gateway that predates them. `run_llm_usage`, `bot_llm_usage`
  and `gateway_request_agents` have them too, and `est_cost_usd` prices an
  hour's write at 1.6 times `model_prices`' cache write rate, which is the 5-minute one. To check
  bots' sessions against the table above:

  ```sql
  SELECT t.isolated_session, count(*) AS requests,
         sum(g.cache_write_5m_tokens) AS written_5m, sum(g.cache_write_1h_tokens) AS written_1h
  FROM gateway_requests g JOIN bot_turns t ON t.id = g.bot_turn_id
  WHERE g.provider = 'claude' AND t.runtime = 'paseo' AND g.cache_write_tokens > 0
    AND g.started_at > now() - interval '1 hour'
  GROUP BY 1;
  ```

  A warm session (`isolated_session` false) writes for an hour, with some 5-minute writes from its
  subagents; an isolated one writes only for 5 minutes. A container turn (`t.runtime = 'container'`) does as a warm
  session, unless it is isolated or its host keeps no sessions. **Rollout:** the server's migration
  adds the columns and the hosts update themselves, but the gateway fills the columns only once it is
  released itself (a new `gateway-v<N>` tag, `deploy/gateway/README.md`). Until then new rows read 0
  in both.
- **Which agent made a call.** The gateway verifies a request's token, so each `gateway_requests`
  row's run, token and host are trusted. It cannot tell a V2 run's agents apart: they share the
  container, its relay and its token, and anything a request carries that names an agent (a header,
  a body) is the guest's own say-so, so `gateway_requests.agent_id` stays empty and no header that
  claims an agent is read. What it keeps is the client's session id (Claude Code's
  `X-Claude-Code-Session-Id`, Codex's `session-id`) in `client_session`, only when it is a UUID
  (lower-cased); `client_session_state` says `uuid`, `absent`, `malformed` (something else was
  sent, and is not kept, so no text a guest chooses reaches a row or a log), `conflicting` (more
  than one different value, in a repeated header or several session headers: none is chosen or
  kept) or `unrecorded` (a gateway that predates it, a spooled record of one, or a secret route).
  Routing is unchanged: affinity still keys on the first session header's value, as before.
  Antigravity (agy) sends no session header. On a run's token, the gateway reads each
  `streamGenerateContent` body's own label from the bounded replay buffer it already keeps (a body
  past 32 MiB is not read), and keeps it in `generation_kind`:
  - `agent`: an agent turn, in print mode or ACP. Its `requestType` is exactly `"agent"` and its
    top-level `requestId` is exactly `agent/<native session UUID>/<milliseconds>/<request
    UUID>/<index>`. Only the native session UUID is kept, in `client_session` (`uuid`).
  - `checkpoint`: agy's own checkpoint call. Its `requestType` is exactly `"checkpoint"` and its
    `requestId` is exactly `checkpoint/<request UUID>`. It names no session (`absent`), so it is
    charged to the run and to no agent.
  - `unclassified` (`malformed`): anything else. That covers an encoded body, a body that is not
    valid UTF-8 and exactly one JSON object, and an escaped, repeated, overlong or excess top-level
    key (over 64 keys, or a key over 64 bytes). It also covers a `requestId` or `requestType` key
    in another case or in snake_case (`request_id`, `request_type`, in any case, beside or
    instead of the camelCase keys), an escaped or oversized value, any other shape, and an id and
    a type that disagree.
  - `unrecorded`: every other request, and every row from before the column.

  The nested numeric `request.sessionId` is unrelated and never read. The body is scanned in place
  (nothing in it is copied), and no request id, request UUID, prompt, body or error text is kept,
  logged or spooled. The request is forwarded byte for byte, retried and metered as before. The
  label never moves routing (the run keeps its one binding), never authenticates an agent and is
  never trusted. A run-less token's calls (a client or host token) are not read at all. The
  recorder and the database (`gateway_requests_generation_kind`) accept a kind other than
  `unrecorded` only on a run's `antigravity` `/v1internal:streamGenerateContent` row, an `agent`
  only with its UUID, and a `checkpoint` or `unclassified` only with no session.
  Every attempt of a
  request (a failover, a refreshed retry) and every WebSocket response keeps it. Every minute (the
  renewal loop's `Heartbeat`), at each checkpoint and before removal, the run's host reads the
  agents of the run's own Paseo daemon, archived ones included (the daemon lists archived agents
  only on a page whose own `fetch_agents_request` sets `filter.includeArchived`, so every page of
  this read sets it; the read opens no update subscription, and the host's other agent reads ask
  for unarchived agents only, as before), and sends the session each holds
  with its host key: `POST /api/v2/runs/{id}/container/agent-sessions {"container_id",
  "generation", "agents": [{"id", "parent", "provider", "session_id"}]}` (a report unchanged since
  the last one the server took is not sent). The run must be a container run placed on that host
  and the report from its current container and generation (409 otherwise, 403 from another host);
  an agent with no session yet, or one that is not a UUID, is left out. Each becomes a
  `run_agent_sessions` row, first and last seen, with the role the run gave the agent then
  (`orchestrator` or `project_finder`, so a restarted run's old orchestrator keeps its role). It
  answers `{"run_id", "recorded"}`. Read-only views reconcile the two, never on timing, token
  counts or an agent a request names:
  - `gateway_request_agents`: one row per `gateway_requests` row. `trusted_scope` is what the
    gateway verified (`run`, `bot_turn` for a bot turn's verified token on either Paseo or
    container, `token` for a host-scoped or client token, `none`), and `bot_id`, `bot_turn_id` and
    `routine_id` carry the bot turn's identity when present. `agent_evidence`
    is `guest_reported` when exactly one agent of the same run and provider reported the request's
    session (`agent_id`, `agent_role`), `ambiguous` when more than one did (`candidate_agents`;
    a resumed session after a restart, or a daemon that reports one session for two agents), else
    `unknown` with `unknown_reason`: `not_a_run`, `not_a_model_call`, `checkpoint` (an Antigravity
    checkpoint: its charge stays the run's, with no agent), `unclassified_generation`,
    `session_not_recorded`, `no_session`, `malformed_session`, `conflicting_sessions` or
    `session_not_reported` (no agent of this run reported it: a session of another run's agent
    never matches). `generation_kind` is the request's.
    `session_in_transcripts` says whether the
    run's copied transcripts (`run_agent_transcripts`, same run, account and provider) include that
    session, by their `client_session` (a Codex rollout name's UUID too, see Run containers, Agent
    transcripts); it is guest-made evidence too, and never makes an agent known. No agent association is
    trusted: the session header and the daemon's report both come from inside the container, so a
    guest can make one agent's calls look like another's within its own run, but never another
    run's, and never change the run's totals. Every request has one row, so the guest-reported,
    ambiguous and unknown ones add up to `gateway_requests`' own totals, by run or by login.
  - `run_agent_roles`: each reported agent's role from the run's own records: `orchestrator`,
    `project_finder`, `reviewer` (it recorded a gate review), `builder` (it was in the run's daemon
    when the run left a work step, `workflow_run_step_agents` with `step_kind = 'step'`) or `other`
    (including gate-only helpers recorded with `step_kind = 'gate'`).

  Not covered: an agent that started and ended between two reads and was not kept archived by the
  daemon, an agent the daemon's listing leaves out even with archived ones included (an internal
  or background agent, one with no project placement, or a stored one whose provider the daemon
  cannot load), agents past the report's 500, a report that failed (each is best-effort: the
  next read sends it again while the container lasts, none after its removal), requests a CLI
  sends without a session id,
  Antigravity calls a gateway predating `generation_kind` served, Antigravity agents whose host
  reports Paseo's plugin handle rather than its native UUID (the server keeps only a UUID and
  never decodes a handle; reading the native UUID out of the handle is a separate runner change,
  and until a host has it, its Antigravity agents report nothing to match), V1 hosts' agents (no run agents are reported) and requests
  made before this change. A host that predates `filter.includeArchived` on every page reported
  no archived agent, so its runs' short-lived workers' calls stay `unknown`
  (`session_not_reported`); nothing backfills them. They are all `unknown`, never guessed.

  Before forwarding a stamped move (`next`, `skip`, `done`, `back`, `review`, `land`, `base-check`),
  the host's agent socket reuses the same validated live and archived roster to send any changed
  session metadata to `/api/v2/runs/{id}/container/agent-sessions` within a bounded timeout
  (default 3s)
  so a short-lived worker or gate reviewer first appears on the right step before the transition or
  verdict lands. Only provider-specific native UUIDs are sent (`claude` and `codex` bare UUIDs;
  `antigravity`/`gemini` bare UUIDs or Paseo's v1 `plugin:{"version":1,"data":{"sessionId":"<UUID>"}}`
  envelope, never decoding `persistence.metadata`). A failed or timed-out pre-transition sync logs
  a generic diagnostic, leaves heartbeat and checkpoint retries intact, and never alters move
  authorization or outcomes. Session reports are guest claims, kept separate from authenticated
  identity and from the host-stamped inventory that governs gate reviews.

  **Upgrade order.** The server and the gateway deploy separately; deploy the server first (it adds
  the columns when it starts), then the gateway, then hosts. Any order keeps every request counted:
  a gateway that predates the columns writes its rows (and replays its spool) as before, and they
  read as `unrecorded`; a newer gateway on a schema without them writes each batch without the
  session columns (logged once) rather than holding records back, and tries them again with the
  next batch; a newer gateway's spool file replays in an older one, which ignores the session
  fields. A host that predates the route sends no reports, and its runs' calls stay `unknown`
  (`session_not_reported`); an older server answers a newer host's report with 404, which the host
  logs and tries again next minute.

  **Generation kinds: the separate gateway rollout.** The server's migration
  (`20261221T1548_gateway_request_generation_kind`) adds `generation_kind` with default
  `unrecorded` and backfills nothing. Ship it as follows:
  1. Deploy the server. Then check `SELECT generation_kind, count(*) FROM gateway_requests GROUP BY 1`:
     every row is `unrecorded`, and run totals in `gateway_request_agents` are unchanged.
  2. Roll out the gateway as its own Coolify resource, from the same image. This is a separate,
     approved step, never part of the server deploy. The still-deployed gateway keeps writing
     meanwhile, with sessions and without kinds, and its rows read `unrecorded`.
  3. Verify the rollout in three checks:
     - A fresh heartbeat in `gateway_heartbeats` is necessary, but it does not prove the upgrade on
       its own. Its `version` is whatever the build stamped, and that can be a symbolic ref such as
       `HEAD` rather than a commit SHA.
     - Independently resolve the approved tag to its commit, and check that commit against what
       the deployed, healthy gateway instance runs.
     - Confirm that new requests from a V2 run's agy calls read `agent`, `checkpoint` or
       `unclassified`, and that earlier rows still read `unrecorded` with their run and login
       totals unchanged.

  Any order keeps every charge:
  - This gateway against the previous schema (no `generation_kind`) writes sessions without kinds,
    logged once.
  - Against a schema predating sessions, it writes the accounting alone, logged once.
  - Both retry the full columns with every batch.
  - Failovers stay linked, and checkpoints keep their own rows.
  - Its spool lines replay in the deployed gateway, which ignores `generation_kind`, and the
    deployed gateway's spool replays here as `unrecorded`.

  To roll back, redeploy the previous gateway: its rows read `unrecorded` again, and nothing else
  changes.
- **What ended runs cost.** "Finished" is
  `workflow_runs.finished_at`; all of a run's requests count, whenever they were made; tokens are
  input, cache write, cache read and output; costs are the list-price estimates of `run_llm_usage`
  (`model_prices`). V1 (`paseo`) runs have no gateway attribution, so
  what they used is unknown, never zero.
  - `succeeded_run_costs`: one row per workflow, provider, model and role (`run_agent_roles`, or
    `unknown` when no one agent is known to have made the requests), over runs that succeeded in the last
    168 hours: `succeeded_runs` in which that role used that model, `median_tokens`, `max_tokens`,
    `median_est_cost_usd` and `max_est_cost_usd` per run, and the totals `tokens` and `est_cost_usd`. A cost is
    NULL when any of its tokens has no price. `outlier` is true when the median cost is more than
    twice `compared_median_est_cost_usd`, the median of the medians of the same workflow and role's
    other provider and model pairs that have a price and at least three runs (`compared_pairs` of
    them), and NULL with nothing to compare. The row itself may have fewer than three runs, so
    read `succeeded_runs` beside it. V1 runs have no row.
  - How all ended runs, canceled and failed ones too, spent their tokens is `run_llm_usage` joined to
    `workflow_runs` by `status`: the MCP guide (`intelligence readme`) has the query. A canceled run that
    another carried on has a `cancel` event that names it (`workflow_run_events.replaced_by`), and a run that
    went over its cap has a `gateway_budget_events` row.
- **Secret-injection routes.** The same pipeline serves non-LLM secrets, so their values never
  reach a host or a container: they come from the secret broker over its Unix socket
  (`-broker-socket`, `INTELLIGENCE_GATEWAY_BROKER_SOCKET`, by default the broker's own path) and
  stay in the gateway's memory: `/git/` tokens are cached at most 5 minutes, `/secrets/` and
  `/pdw/` values not at all: the broker decides every `/secrets/` request as it comes (a broker
  that cannot answer is a 503, never a value the gateway had before). The container authenticates with
  its `igt_` as the bearer (or as the pdw CLI sends it, `Bearer <client>:<igt_…>`), `x-api-key` or
  a Basic password (what git's credential helper sends), and each route must be in the token's routes, else 403 (the broker checks again):
  - `/pdw/<path>` (route `pdw`): to PDW, at the origin the broker names, with the run's PDW child
    token (`Authorization: Bearer <client>:<token>`). The broker is asked on every request, with
    its method and path, so a run's PDW access holds (only PDW's tools API, and with read access
    only its read tools; secret broker's pdw engine, below). When PDW answers 401 the gateway
    names the refused token to the broker, which mints another, and sends the request again once
    (a body is held for that, up to 1 MiB).
  - `/git/<owner>/<repo>[.git]/...` (route `git`): git smart HTTP only (`info/refs` and
    `git-upload-pack` to fetch, `git-receive-pack` to push) to `github.com` with an installation
    token as Basic auth (`/v1/github/proxy`: a read token, or a land token to push); anything else
    is 403. A push to GitHub needs the route `land` and the repository's live land
    lease (`repo_land_leases`), or it is refused before a land token is asked for; the broker
    checks both again. A run's token without `land`, which every run's container has, pushes to Intelligence's
    private Git server instead, which answers here ([Merging pushed branches](workflows.md#merging-pushed-branches)).
  - `/secrets/<name>/<path>` (route `secrets` or `secrets/<name>`; a `/` in the name is `%2F`): a
    catalog proxy secret, filled into its `proxy_rule` header template (the container's own copy
    of that header is dropped) and sent only to the rule's host over HTTPS, under its path prefix
    (by segment) and with its methods; a path with dot segments or escaped slashes is refused. A
    `per_use` secret answers 403 `intelligence_approval_pending` with the approval's id; once
    Zach approves, send it back as `X-Intelligence-Approval`, which never goes upstream.

  The hosts `pdw.internal`, `git.internal` and `secrets.internal` are aliases of the three (a
  container's `/etc/hosts` may point them at the gateway): `http://pdw.internal/<path>` is
  `/pdw/<path>`. Client credentials and forwarding headers are stripped as on the provider routes,
  and upstream gzip is decoded so every response can be checked: each occurrence of the value (as
  is, base64, URL-escaped, or as the injected header) in a response header or body is masked with
  `*` before the container sees it, even split across reads; an encoding the gateway cannot read is
  502. Each request is a `gateway_requests` row with provider `secret:pdw`, `secret:git` or
  `secret:<name>`, its path (`/acme/widgets/git-upload-pack`), status and byte counts, and never a
  body. Gateway-made errors use the JSON shape above (`intelligence_approval_pending`,
  `intelligence_not_configured` when the broker has no engine for it yet); git gets plain text and,
  with no token, a Basic challenge.

### Runtime image (V2)

`Dockerfile.runner` builds `intelligence-runtime`, the image V2 run containers will start from
(`deploy/runtime/README.md`). It is built from the devbox rootfs's pins (`deploy/devbox/versions.env`),
so both run the same CLIs; it holds no credentials, only placeholder logins that its entrypoint
(`intelligence-runtime-env`) fills with the run's `igt_` token and gateway as the Agent API gateway
section above describes; and it trusts the gateway's interception CA. `deploy/runtime/build`
builds it, runs the devbox secret scan on it, and captures its **provider model catalog** by
running its own Paseo daemon with no login and no network. With `RUNTIME_PUSH=1` it pushes it to a
private GHCR package (`ghcr.io/zachlatta/intelligence-runtime`), and `intelligence runtime-image
publish` records it in `images` (`kind = 'runtime'`, by registry digest) with its manifest: its pins, the CA's
sha256 and the catalog in the `hosts.providers` shape, so a run's models are a property of its image rather
than of a host's daemon. Claude Code and Codex list their models offline; Antigravity's list comes
from its backend, so it is recorded unavailable. A host with `HOST_RUNNER=on` runs it as a run
container (Run containers (V2)), from the newest published image; V1 hosts and devboxes
are unchanged. The image builder rebuilds and publishes it every Monday, Wednesday and Friday
(`deploy/runtime/rebuild` and its user timer), after the devbox image, normally with the same
refreshed pins. Each container host pulls it with its own Docker login to GHCR, a `read:packages` token
that `deploy/runtime/registry-login` hands to `docker login` (`deploy/runtime/README.md`).

### Run network isolation (V2)

`internal/runner/netfw` gives each V2 run its own Docker bridge network and fences it with host
nftables, so a run container (and the services that share its network) reaches the gateway and
nothing else: not the host's own ports, the LAN, the tailnet, the cloud metadata address, another
run's network or the internet directly. The run container lifecycle (Run containers (V2), below)
creates and removes them; containers on the host network are untouched.

- **Names.** Run `<id>` gets network `ir-<first 12 hex digits>` on bridge interface
  `br-ir<first 10>`, labelled `intelligence.managed`, `intelligence.run` and
  `intelligence.netfw.policy` (the policy as JSON). The `br-` prefix matters: the devbox image's
  `DOCKER-USER` chain lets new connections out only from `docker0`, `br-*` and `tailscale0`.
- **Policy.** Gateway endpoints (single addresses, default ports 8443 and 3128, anywhere: the
  tailnet, or the host itself in host gateway mode) and an optional bypass list of public endpoints
  (private, CGNAT, loopback, link-local, multicast and ULA ranges are refused). TCP only, matched on
  the connection's original destination, so a port published on the host counts as its address.
- **Rules.** One table, `inet intelligence_runner`. Its `forward` and `input` base chains look the
  input interface up in a verdict map and jump to the run's chain, which accepts traffic between the
  run's own containers and TCP to its endpoints (the host only for gateway endpoints) and rejects
  the rest (`admin-prohibited`, so a client fails at once). Any `br-ir*` bridge with no entry is
  rejected, so a run network whose rules are missing has no egress rather than all of it. A drop in
  any nftables table is final, so the table only narrows what Docker and the host firewall allow.
  Each change is one `nft -f` transaction.
- **Lifecycle.** `Create` writes the base rules, makes the network, writes the run's rules and only
  then returns (attach containers after it, with `ContainerArgs`); if the rules fail, the network
  it made is removed. `Remove` deletes the network first: while a container is attached Docker
  refuses and the rules stay; then it removes the run's rules, whether or not they were there.
  `Reconcile` (for host start, since nftables rules do not survive a reboot and Docker networks do)
  rewrites every labelled network's rules from its label and removes rules whose network is gone.
  `Probe` checks Docker and runs the base rules through `nft -c`.
- **Privilege.** nft needs `CAP_NET_ADMIN`; `Manager.NFT` is the command with any prefix that
  grants it (`["sudo", "-n", "nft"]` on a host whose client runs as a user).
- **Acceptance test.** `INTELLIGENCE_NETFW_TEST=1 INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run
  Isolation -v ./internal/runner/netfw` fences real networks on the host and probes from `alpine:3`
  containers: the gateway (played by a public endpoint, `INTELLIGENCE_NETFW_TEST_GATEWAY`, default
  `one.one.one.one:80`) and the run's own service answer; the gateway's other ports, another
  internet address, the metadata address, a host listener and a sibling run's service do not; a
  `--network host` container keeps its egress; a `br-ir*` bridge without rules has none; under
  `ContainerArgs` the run's service resolves by name while an internet name, a sibling run's service
  and the host's own name under each of its search domains (its tailnet name, on a tailnet host,
  found at run time and never printed) do not; and after `Remove` neither network nor rules remain.
  It skips without Docker egress to the stand-in.
- **DNS.** Every container on a run network (the run container and its services) must be started
  with `netfw.ContainerArgs(runID)`: `--network ir-<id> --dns 192.0.2.1 --dns-search .`. Docker's
  embedded resolver (`127.0.0.11`) still answers the names of containers on the run's network, so
  services resolve by name, and forwards everything else to its upstream. With the host's resolvers
  as upstream (a loopback stub such as systemd-resolved's `127.0.0.53`) it forwards from the host's
  network namespace, where the run's rules never see the query, so a run could resolve internet and
  tailnet names and carry data out in them. `192.0.2.1` (`netfw.DNSServer`, in TEST-NET-1) makes it
  forward from the container's namespace instead, where the run's chain rejects the query; no
  policy may admit TEST-NET-1 or make the sinkhole a gateway. `--dns-search .` drops the host's
  search domains, which name the tailnet. Containers reach the gateway by address or by the
  `/etc/hosts` entry the host adds for its name (`HOST_RUNNER_GATEWAY_ADDRS`), and proxied clients
  send hostnames for the gateway to resolve.

### Run containers (V2)

`internal/runner` runs a V2 workflow run (`workflow_runs.runtime = 'container'`) in one container
per run, from the runtime image, on the run's fenced network. Nothing in V1 starts
one: the pool scheduler (below) places container runs on hosts and, with
`WORKFLOW_CONTAINER_RUNTIME=on`, sends a placed run's `run_container_create` (V2 workflow runs,
below), and a host only
runs them with `HOST_RUNNER=on`. A run with no repository yet (its project finder's) gets a
container with no checkout: its agents work in `/work/home`, and it keeps no checkpoints.

- **Host commands.** `run_container_create {runId, generation, image (pinned by digest), repo,
  branch, base, cpus, memoryMb, pidsLimit, providers, routes, capTokens, noPaseo, noRestore,
  ttlSeconds, claudeModels}`, `run_container_exec {runId, argv}`, `run_container_checkpoint {runId, reason, step}`
  and `run_container_remove {runId, collect, containerId, generation, abandoned}`. The engine
  queues a checkpoint at every `next`, `back` and `skip` of a container run (for the step it
  leaves), and when the run ends (succeeded, failed or canceled) a `run_container_remove` with
  `collect` in place of V1's workspace archive. When a container host is lost and its run moves to
  another host or ends terminally, the scheduler arms a cleanup of each potentially surviving generation
  (`containers.cleanup_status`, `cleanup`) without touching the
  first pinned retry or its surviving checkout. When the lost host reconnects (including while
  draining or after a restart or prolonged absence), the scheduler dispatches a strictly scoped
  `run_container_remove` (`containerId`, `generation`, `abandoned: true`) that legacy clients
  reject (fail closed) and updated hosts execute without touching newer replacements: stopping only
  that container, retiring its network, relays and credential state, copying final transcripts, and
  preserving all non-credential work under `work/` separately in
  `<HOST_RUNNER_STATE_DIR>/recovered/<run12>-g<generation>/work/` (the newest 64, for 14 days).
- **Create.** The host (`runner.Manager`) removes any older container of the run, makes the run's
  network (`netfw`), mints a run credential bound to the container `ir-<run12>-g<generation>`
  (`POST /api/v2/runs/{id}/credentials`), derives a gateway token from it, and, when the run has
  no checkout on this host yet, downloads the run's latest checkpoint. It then serves the run's
  agent socket and starts the container: `--init --cap-drop ALL --security-opt no-new-privileges
  --read-only`, the run's user (the host client's uid), caps, `netfw.ContainerArgs`, `/tmp` on
  tmpfs (Docker's default `noexec`; `GOTMPDIR` is `/work/.go-tmp`, which the runner makes, so
  `go build`, `go tool` and `go test` run what they build; the run's private secret directory,
  `/tmp/intelligence-secrets`, 0700, is there too: Temporary secrets, Secret files in a V2 run
  container), and two host directories: `work/` at
  `/work` (checkouts, `HOME`, the Paseo home) and `io/` at `/run/intelligence/sock`. The host's own `intelligence` binary is mounted read-only at
  `/usr/local/bin/intelligence` and replaces the image's entrypoint (`--entrypoint`), with the
  command `runner`. The image's `intelligence-runtime-env` refuses the gateway URL without a token,
  and the container's environment has no token, so the runner calls it for the Paseo daemon with
  its relay's placeholder instead (Credentials, below). Neither token is in the container's spec:
  the run credential never enters the container, and the gateway token is the file
  `io/gateway.json`, which only the runner reads. A container that
  exits before it is ready fails the run with the last lines of its output (`docker logs`).
  A start may take as long as its command lives (an hour), less a reserve for its teardown (two
  minutes, or a tenth of what is left), not the host's ordinary five-minute command limit: a slow
  clone or restore is bounded by the runner's `ReadyTimeout` (30 minutes) instead. Its deadline is
  never past its expiry, however little of that is left. A start that
  fails, its command's time having run out or the host client stopping included, still tears its
  container, credential and network down and reports `failed` (with any cleanup that failed), in
  its own bounded time; it keeps the work directory (a surviving checkout may have work no
  checkpoint has) and a failed record (`run.json`, `failed`) that only the run's removal acts on.
  A start a newer generation replaced on the host stops waiting, and touches only its own
  container and credential. What starts do to a run on the host (all but the wait for ready) and
  its removal run one at a time: a newer generation waits for an older one's teardown, and an
  older one whose credential arrives after a newer one began stands down and revokes it.
- **`intelligence runner`** (inside). It writes git's global config in `/work/home`
  (`credential.https://github.com.helper = !intelligence git-credential`, `useHttpPath`), clones
  the repository (`--filter=blob:none`) onto the run branch from `origin/<base>` (the default
  branch unless named), and restores the checkpoint in `io/restore` onto a fresh clone: the bundle
  (checked against its sha256 and `git bundle verify`), then the diff. A checkout the work
  directory already has (a restarted container) is kept as is. A workflow run's clone starts from the
  host's saved copy of the repository when it has one (Saved copies of repositories (V2), below).
  With a gateway proxy, git's HTTPS goes
  through its CONNECT port with the gateway token. It then starts the run's own Paseo daemon
  through `intelligence-runtime-env` (so its agents get the gateway logins, at its relay) and serves it on
  `io/paseo.sock`, a Unix socket it bridges to the daemon's loopback port, with the daemon's local
  credential in `io/paseo-credential`. Before the daemon it makes the repository's environment ready,
  when the repository declares one (Repository environments (V2), below). It reports each phase
  (`cloning`, `restoring`, `services`, `setup`, `check`, `starting`, `ready`, `failed`, ...) in
  `io/status.json` and as a JSON line on stdout, with any token redacted.
  A daemon that takes no connection for about 30 seconds is started again (`keepPaseo`): when its supervisor is
  killed, as when the container runs out of memory, the daemon and every agent end with it. The agents are kept in the
  daemon's folder, so the next message to one has it go on. At most five times an hour; after that the container is left
  as it is, and the run stalls. `io/status.json` counts it (`daemon_restarts`, `daemon_gone`), the host's minute sample passes that on,
  and the server records each as a `container` event of the run and tells its orchestrator at once (`daemon_restarts` in `containers.state`).
  On SIGTERM it stops the daemon and writes its last checkpoint to `io/collect`.
- **Paseo.** The host dials each run's daemon over its socket (`paseo.Target.Socket`), one
  connection per run (`Manager.Paseo`), so it can serve many runs' daemons beside its own. It dials
  `ws://localhost/ws` (`runner.PaseoSockURL`): the socket carries the connection, but the daemon
  sees the URL's host as `Host` and its DNS-rebinding guard answers a non-loopback one with 403.
  `paseotest` refuses one the same way.
- **Attachments.** The files given with a run or with a message to it are written before the agent starts or gets
  the message, at `.factory-scratch/attachments/<uuid>.<ext>` in the agent's working directory (`/work/home` or the
  checkout), as on a V1 host. The host writes them through the run's `work/` directory (`Manager.RunWorkDir`) and
  opens everything in it through an `os.Root`, as the run's agents can put a link anywhere: one that leads out of
  `work/`, or an agent that works outside `/work`, fails the command, and nothing is started or sent. A `.gitignore`
  beside the files has Git ignore them, so no checkpoint or sign-off has them. They go with the container's directory,
  and work that stays on the host without its container (a kept checkout, `recovered/`) stays without them.
- **Claude models.** Paseo's built-in Claude list is fixed per release, and a permanent host may have
  newer models added by hand to its Paseo config (`agents.providers.claude.additionalModels`), which
  a run can then be given. So the create command carries `claudeModels`: every Claude model the
  account's permanent hosts (not burst boxes or archived hosts) offered in the last day, with its
  thinking levels (`fleet.PermanentClaudeModels`, which burst boxes use too). The host leaves them in
  `io/claude-models.json`, and before the run's Paseo daemon starts the runner adds them to
  `/work/.paseo/config.json` (0600), keeping everything else a restarted container's config has; a
  new config also turns the daemon's relay off, as the daemon's own default does. Claude Code passes
  a model id it does not know straight through, so a new model needs no new image. A container bot's
  turn gets them the same way. The field goes only to a host whose client is the server's version
  (`hosts.client_version`): an older one refuses a field it does not know, so its containers have the
  image's models alone until it updates (always, with `HOST_AUTOUPDATE=off` on another version). With
  no such models, no field and no config is written. The catalog in `images.manifest` stays what the image
  itself listed when it was built; nothing refuses a run for a model missing from it.
- **Tools and PDW.** With `HOST_RUNNER_TOOLS_DIR`, the host's tools directory is mounted read-only
  at `/opt/intelligence/tools` (its `bin/` is on the image's `PATH`): tools the image does not bake,
  such as `pdw`. When the run's gateway token carries the `pdw` route (every V2 workflow's unless
  it opts out with `"pdw": "none"`), the container gets `INTELLIGENCE_RUNNER_PDW=on`, and the runner
  writes the startup reminder a V1 host's own instructions give its agents (`runner.PDWStartup`:
  read the start-here skill once with the pdw CLI, `pdw call skills__skill_read --output text --data '{"name":"start-here","format":"markdown"}'`, exactly as written
  (never curl or `PDW_API_URL` directly), whole and unpiped, with no excerpt or separate check of its
  last line; on `intelligence_approval_pending` carry on without retrying in a loop, on
  `intelligence_forbidden` not at all; never ask for a PDW token, a grant or an approval, or use a
  host's login) into the user-level instructions Claude Code, Codex and Antigravity read at
  every start (`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, `~/.gemini/GEMINI.md` in `/work/home`),
  so a repository's own AGENTS.md need not say it, and starts the Paseo daemon
  (so every agent) with `PDW_API_URL` the relay's `/pdw` (Credentials, below), `PDW_SECRET_TOKEN`
  its placeholder, `PDW_CLIENT_NAME=intelligence-run` and `PDW_NO_AUTO_UPDATE=1`, and no other
  `PDW_` setting: the agents' `pdw` reaches PDW only through the relay, which sends the run's
  current gateway token, and the gateway's `/pdw/` route, which swaps it for the run's own PDW
  child token (secret broker's pdw engine), so no PDW credential enters the container.
- **Agent socket.** `io/agent.sock`, served by the host, forwards only `/v2/git-credential` (to `POST
  /api/v2/run-credentials/git-credential`, with the run credential and the container id added) and
  this run's own `/api/workflow-runs/{id}/(moves|suggestions|answers|answer-resolution|live-checks|secrets/fetch)`,
  with the host key added host-side. The host itself answers `/v2/environment/try` (Repository
  environments (V2), Trying a file). A container bot turn's socket forwards only its own turn's
  `/v2/bot-turns/{id}/(reply|advise|quiet|notify|files|sql|owner-profile|done|fail|agent-session)`, `.../runs/<run>/(approve|deny|reply|input|escalate|cancel)`
  and `.../workflows/<id>/runs`, with the run credential and the container id added too, and of the
  agent's headers only `Accept`, `X-Paseo-Agent-Id` and `Idempotency-Key` (Bots, V2 container turns
  and Agent sessions). A container bot's routine gate's socket forwards only `/v2/bot-gates/{id}/sql`.
- **Liveness.** Every minute the host also samples the container's cgroup CPU for the stall
  watchdog (Run container liveness (V2), below).
- **Credentials.** Every minute the host heartbeats the run credential, renews it (same container
  and generation) an hour before its hard expiry, and derives a new gateway token an hour before the
  current one ends (into `io/gateway.json`, replaced atomically). The daemon and its agents never
  hold it: the runner serves the gateway relay (`gatewayrelay.Relay`, the one a V1 host in gateway
  mode serves) on the container's loopback, and starts the daemon with the relay as its gateway URL,
  CONNECT proxy and pdw route (`PDW_API_URL=http://127.0.0.1:<port>/pdw`), its SSH and proxy
  secret routes (`INTELLIGENCE_SSH_URL=http://127.0.0.1:<port>/ssh`, `INTELLIGENCE_SECRETS_URL=
  http://127.0.0.1:<port>/secrets`; SSH access (V2), Secret broker (V2)), and a fixed placeholder,
  `igt_run-gateway-relay`, as `INTELLIGENCE_RUN_TOKEN` and `PDW_SECRET_TOKEN` (loopback in
  `NO_PROXY`). The relay reads `io/gateway.json` for each request and sends the current token in the
  placeholder's place, so a renewal reaches agents started before it as well as after; a stream in
  flight finishes on the token it started with; with no usable token (missing, empty, malformed or
  expired) it answers 503 and sends nothing on. Land tokens are separate (the
  host's alone, which pushes) and the runner's own git reads the file directly. Removal revokes the credential
  (`container_exit`), which revokes every gateway token derived from it.
- **Checkpoints.** `intelligence runner checkpoint` writes a git bundle of `HEAD`'s commits that
  `origin/<base>` lacks and a binary diff of the uncommitted changes, untracked files included
  (through a throwaway index, so the agent's own is untouched), with `meta.json`. A clean checkout
  at its base has nothing to keep. The host records the files (`POST /api/v2/runs/{id}/checkpoints`
  with the run credential), uploads them straight to object storage with the presigned PUT URLs it
  gets back (`RUN_CHECKPOINTS_S3_*`), and completes the checkpoint (`.../checkpoints/{cp}/complete`,
  which checks each object's size). `.../checkpoints/latest` gives the newest complete one with
  presigned GETs. They are never pushed to origin.
- **Remove.** With `collect`, a last checkpoint (if it fails the removal goes on and says why), then
  a first copy of the agents' transcripts (below), `docker stop` (30 s), the container's removal, the
  credential's revocation, the network, the last copy of the transcripts, now that nothing can write
  them, and the run's directory. Every end of a run queues it, `done`, `cancel`
  and `fail` alike, as the run's `archive_command`. The run's credentials are revoked the moment it
  ends, so the last checkpoint goes up on the removal instead: the host reports `collecting`, the
  server answers with `collect_command`, the removal's id, while the run has ended, that command is
  its archive command, taken by that host and not expired, and the container is the run's current
  one; the host then records and completes the checkpoint (`POST .../checkpoints` and
  `.../complete`, reason `collect`) with `X-Intelligence-Collect-Command: <id>` in place of the run
  credential. Nothing else takes it: no other route, reason or container, no read (`latest`), a
  second collect checkpoint of the container (409), and a revoked run credential stays refused. A
  container that already stopped left its last checkpoint in `io/collect`, uploaded the same way.
  When no last checkpoint was taken (no container, or it failed) and the run has a checkout, the
  work directory stays on the host and the removal's `checkpointError` and `removed` report say so.
  The run's record, `io` and the clone in progress beside the checkout (`<repo>.clone`) go, and a
  host-only `kept.json` (no credential) names the checkout, so a removal run again (its answer
  lost, or the host client restarted) keeps the same one, a repository named `*.clone` included;
  with no name to go by, it keeps every directory with a `.git`. A run with no finished
  checkout keeps nothing. A start whose credential is still on its way when its run is removed
  stands down when it arrives (revoking it) rather than recreating what the removal took away; a
  newer generation asked for after the removal starts as ever.
  A removal whose cleanup fails (the container, the credential or the network) fails, reports
  `failed` rather than `removed`, and keeps the run's record, with the receipts of the transcripts it
  copied, so it can be run again (with no record to go by, it keeps the work directory, and no
  credential, until a removal succeeds). A run's
  agents can leave directories without their owner's write permission (the go command makes its
  module cache's 0555), which a host that is not root cannot empty. A removal that takes the whole
  run directory, its container stopped and removed, removes it itself (`runner.removeRunDir`), only
  through directories it opened without following a symlink, checking each one's mount before it
  reads, changes or removes anything in it: the run directory must be on its parent's mount, and
  no directory on another mount, not the host user's or more than 256 deep is entered. In each
  directory it enters it adds its owner's write and search permission if missing, then unlinks
  what is in it as it is (a file, which a hard link can share, is never changed). A mount is its
  device and, on Linux, its `statx` mount id, so a bind mount of the same device is told apart
  too; elsewhere (and on Linux before 5.8) only the device tells. A kept checkout and a failed
  start's directory are left as before. Whatever it cannot remove (a directory it cannot read,
  another mount) fails the removal, which says so, as before: the server takes a removal's
  transcript receipts only from one that succeeded. A start still
  waiting for the container it removed stops at once, without a teardown or a report of its own;
  and the server refuses (409) any phase but `removed` for a generation already reported removed, so
  a late report cannot bring it back (a newer generation's reports go on as ever).
- **What the agents say, live.** A run's agents are in its container's own Paseo daemon, which no
  report of the host shows. The host client (`hostclient.WatchRunTranscripts`) lists each container's
  agents every 2 seconds, archived ones included, reads what is new in the timelines of those that are
  loaded, and posts it to `POST /api/v2/runs/{id}/container/transcript`: `agents` when they changed, or
  one agent's `transcript`, in place of the server's copy or, with `append`, after it. It is the sync of
  the host's own agents (`TranscriptSync`), with the entry limits, checks and hiding of secrets of a container bot's turn
  (`docs/bots.md`). The run page, the agents' pages and the workflow API read them as they read a V1 run's.
  - *Whose.* It takes the container's run credential, and only the container and generation the run
    has now, on the host it is placed on (401, 403 or 409 otherwise). The guest names its agents, so an id is refused that
    the host's own Paseo, another run, a bot's turn or an existing transcript has; a parent outside the run is left out. The guest's agent
    socket does not forward the route. The agents are in `workflow_run_agents` with their `container_id`,
    archived: the recorded views show them closed, `agents` never has them, nothing can write to
    them, and they count neither as the host's load nor as agents on record.
  - *The last words.* Just before a container stops, at the run's end or as its next container
    replaces it, the host reads once more (`HostConfig.BeforeRemove`), for at most 5 seconds. An ended
    run's credential is revoked, so that report carries the removal's command, as the last checkpoint
    does. A container left on a lost host sends nothing more.
  - *Nothing waits for it.* Each container has its own pass, and a failure is tried again, up to 30 seconds
    apart: for the container when it or the server is away, for one agent alone when only its timeline fails. No move, gate, land or removal fails for a transcript. What an agent said just before it was
    archived can be missed, as reading an archived agent would start it again.
  - *Limits.* 8,192 entries and 16 MiB an agent, 64 MiB and 500 agents a run. At a limit what is
    stored stays, the other agents go on, `workflow_run_agents.transcript_limit` says whose limit it was, and the pages
    and the API say what is missing. An entry over 8 MiB is replaced by a note.
  - *When there is nothing.* The run page says why: the host's client is too old
    (`hosts.run_transcripts_since`), the host is away, the container cannot be read
    (`transcripts_unread_since` in `containers.state`), or the run ended before its host could send them.
    Runs from before are not backfilled.
- **Agent session files.** The run's agents write their CLI sessions in the container's `HOME`
  (`/work/home`: Claude Code's `.claude/projects`, Codex's `.codex/sessions`, agy's
  `.gemini/antigravity-cli/brain`, below), which goes with the
  container. After each checkpoint and at removal the host copies them
  (`runner.CopyTranscripts`) into its own session directories, `HOST_RUNNER_TRANSCRIPTS_DIR` (the
  host user's home by default), as `.claude/projects/intelligence-run-<run>-<project>/...` and
  `.codex/sessions/intelligence-run-<run>/...`, where the host's agent session ingest (PDW) reads
  them with every other agent's. It reads the home through an `os.Root` and copies only regular
  `.jsonl` files (at most 256 MiB each, 1 GiB a copy), so a symlink left in the container cannot take
  a host file out. Each copy is in the command's result (`transcripts`: provider, session id (the
  file's name less `.jsonl`), path, bytes, sha256), and the server keeps it in
  `run_agent_transcripts`, the run's audit trail of its agents' sessions: which, where on which
  host, how large, and which command copied each last. Its `client_session` is the session id the
  name stands for, derived from the stored row (so older rows and older hosts' reports count too):
  the name when it is exactly a lower-case UUID (Claude Code's `<UUID>.jsonl`), or for Codex the
  UUID that ends an exact rollout name (`rollout-YYYY-MM-DDTHH-MM-SS-<UUID>.jsonl`, the session-id
  Codex sends the gateway) when its date and time are real (Gregorian leap years, hours 00-23,
  minutes and seconds 00-59), else empty: a suffix after the UUID, another prefix, an impossible
  or malformed date or time, or upper case stand for no session, and the row is still kept. A copy that fails is logged; the move or removal goes on.
- **The last session files.** The agents' CLIs still write as their container stops: its SIGTERM has
  the runner stop Paseo, and they flush, archive or even start a session. So a removal copies twice,
  before the stop (what there is, should the stop lose it) and after it, just before the run's
  directory goes; a kept checkout's removal does too. The credential's revocation and the network's
  removal come before the last copy and never wait for it. The removal's receipts (`transcripts`)
  are the last copy's, and the first copy's for a session the last one lacks (deleted, or left out)
  while the host's file still has that size and SHA-256. Both copies keep the host's earlier copy of
  a session whose file is now shorter, and log how many (a checkpoint's copy follows the file). A
  removal that fails part way keeps its receipts in the run's record for the one run again, by a
  restarted host client too. A failed start, and a start a newer generation replaced, copy nothing:
  the run's home stays for its removal. Delivery stays best effort, and never holds up or fails a
  removal. It does not cover what a CLI had not written when the stop's 30 seconds ended and it was
  killed; a session over the limits (its earlier copy, if any, stays, with that copy's receipt); or
  a last copy that fails (a full disk, say), which is logged, the home going all the same.
- **Terminal removal receipt recovery.** A host can receive the same `run_container_remove` command
  again when its stream drops before the server acknowledges the result. Within the same host
  process, `hostclient.Runner` resends its cached result. Across an ordinary host process restart,
  `runner.Manager.RemoveCommand` keeps a private, digest-checked removal receipt under
  `<HOST_RUNNER_STATE_DIR>/remove-receipts/` (`0700` directory, `0600` files, outside every run
  directory and guest mount), bounded (256 receipts) and expiring (24 hours or shortly after the
  command's expiry). Each receipt binds the server URL, command id, run id, container id and
  generation, and `collect` scope, and stores only the minimal checkout/checkpoint outcome and
  transcript metadata (`provider`, `sessionId`, `path`, `bytes`, `sha256`) — never session
  contents, diffs, raw errors, bearer material, or run credentials. On redelivery after a restart:
  a valid completed receipt replays the recorded outcome (`replayed: true`) with no duplicate
  cleanup and no effect on any replacement container; a recorded cleanup failure retries cleanup
  for the same generation; and when recovery is impossible (missing, damaged, expired, or
  mismatched receipt with an absent container or a newer replacement generation), the host reports
  uncertainty (`failed` with `uncertain: true`) rather than empty success. On the server,
  `fleet.Registry.UpdateCommand` commits the command result and its valid `run_agent_transcripts`
  rows atomically in one transaction (a rejected receipt write rolls back so the command stays
  retryable; only succeeded commands, and failed `abandoned` removals that copied some, record
  receipts). Repeated replies for the same command are
  no-ops and keep `copied_at` unchanged; older checkpoint replies (delayed first replies or
  duplicates) never overwrite a newer checkpoint or a committed removal receipt (whether the run's
  `archive_command` or a retired generation's removal on a move or host loss), while preserving
  earlier evidence for other paths and enforcing account and host isolation. Recovery boundaries:
  if the host loses or corrupts its local receipt directory, or the receipt expires before
  redelivery after the container directory is gone, the host cannot reconstruct lost transcripts
  and reports uncertainty (the copies themselves remain in `HOST_RUNNER_TRANSCRIPTS_DIR`).
- **Archived Codex rollouts.** Codex archives a session by moving its rollout, under the same name,
  from `.codex/sessions/YYYY/MM/DD/` to a flat `.codex/archived_sessions/` (unarchiving moves it
  back to the day its name gives), so a worker whose session was archived before a copy would
  leave none. The same copies take each archived rollout (`runner.copyCodexArchived`): only a file
  directly in `archived_sessions` with an exact rollout name (real date and time, lower-case UUID),
  regular with one link, every directory on the way (the home included) opened without following
  a symlink, so no symlink, hard link, FIFO, nested file or other name is copied. It goes where the
  run's copy of that rollout goes whether live or archived: `.codex/sessions/intelligence-run-<run>/`
  in its name's day (or where an earlier copy of it already is), `0600` in `0700` directories,
  reported as provider `codex` with the same session id, so a rollout archived between a checkpoint
  and removal keeps one copy and one `run_agent_transcripts` row, brought up to date, and PDW reads
  it where it reads a live one. Archived rollouts share the copy's limits (256 MiB each, 1 GiB in
  all, after the live ones); one that does not fit is left out whole, never cut short. One whose
  name a live rollout also has in this copy (the live one is copied), or with copies in more than
  one day already, is left out rather than copied over another, and so is an empty one (no session,
  earlier copy or not). An archived rollout replaces the
  run's earlier copy of it only when it is that copy or that copy grown (every byte of it, then
  more, compared before anything is written); one that is empty, shorter, or different anywhere in
  what the copy holds, at the same length or longer, is left out and the earlier copy kept. Any
  copy written this way (an Antigravity transcript too) that reads fewer bytes than the file had
  when opened is not published, and the file it would have replaced stays. What is left out is
  logged, as a count, never a session's name or content. Not covered: an archived rollout Codex
  deleted; a live rollout's copy still follows the live file as before (one over a limit is left
  out without a log line, and at a checkpoint one that shrank replaces its copy); and runs whose containers were
  removed before this change, whose archived rollouts are gone.
- **Antigravity transcripts.** agy keeps each session in `.gemini/antigravity-cli/brain/<session
  UUID>/`, and its one authoritative stream is `.system_generated/logs/transcript_full.jsonl` there
  (`transcript.jsonl` beside it truncates; `chunks/` holds fragments). The same copies (each
  checkpoint and at removal, same limits, the same `transcripts` report) take only that file
  (`runner.copyAntigravityTranscripts`), for each session directory named exactly by a lower-case
  UUID (at most 1024 a copy, the first by id). Every directory on the way, the container's home
  included, is opened without following a symlink, and the file must be regular with one link, so
  no symlink, hard link, FIFO or crafted name takes anything else out; agy's credential, settings,
  summaries database, annotations, truncated transcripts and chunks stay in the container. The copy
  goes to a root of the host's own, `.intelligence/antigravity-sessions/` under
  `HOST_RUNNER_TRANSCRIPTS_DIR`, never the host's `~/.gemini`, so the host's own agy never sees a
  run's session and a run's session never meets the host's of the same id: one directory per run
  and session, `intelligence-run-<run>-<session UUID>/.system_generated/logs/transcript_full.jsonl`,
  written through an `os.Root` (nothing out of the root), its directories `0700` and the file
  `0600`. It is reported as provider `antigravity`, session id the UUID; the server keeps it only
  in exactly that shape for the command's own run (and the table's
  `run_agent_transcripts_antigravity_path` check holds every row to it, and keeps other providers
  out of that root), once per run, host and path, and a later copy updates that row. No transcript
  text is logged, reported or stored: only the path, size and SHA-256. agy sends the gateway no
  session id, so the copies match no request (`session_in_transcripts`) and, like every
  transcript, never name an agent: a run's metering is the gateway's authenticated record alone.
  **Read-only ingest.** A reader finds the copies on the host by listing the root's directories and
  taking those named exactly `intelligence-run-<run UUID>-<session UUID>` (both lower case, 90
  characters), reading only `.system_generated/logs/transcript_full.jsonl` in each; or with
  `/api/sql`: `SELECT run_id, host, session_id, path, bytes, sha256 FROM run_agent_transcripts
  WHERE provider = 'antigravity'`. The directory names the run and the session; the file is the
  guest's own account and proves neither. The root holds no `conversation_summaries.db` or
  `annotations/`, so a reader finds no title or working directory for them. PDW's Argon reader
  takes one session directory per session under one configured root
  (`AGENT_SESSIONS_ARGON_SESSIONS_DIR`, default the host's own `brain`), so it reads these files
  as they are, but only when pointed at this root instead of the host's own; reading both needs a
  second root in PDW (a separate change), whose session id should be the UUID read from the
  directory's name, with the run kept apart.
- **State.** `containers` with `kind` `run` (one row for each generation, and `current` is the one the run has now:
  host, container, generation, image, `status` (its phase), `commit_sha` (its checkout's HEAD), the checkpoint it
  restored; of one left on a lost host also its cleanup: `cleanup_status`, and in `cleanup` the attempts, the
  last error and the work it preserved), `run_container_events` (every phase reported, `POST
  /api/v2/runs/{id}/container`, refused from an older generation), `run_artifacts` (each
  checkpoint file's object key, size, sha256, head, branch, base and expiry, 14 days) and
  `run_agent_transcripts` (above). A host client that restarts picks its running run containers up
  again from `run.json` in each run's directory, and goes on with a start whose environment was being
  made ready (Repository environments, A replaced host client).

### Box ownership

The box store, host sync and runner share one lifecycle for a workspace and
its container generations. Each box has a row in `pods`. A personal box uses
one shell session per generation, linked by `shell_sessions.pod_id`.
A workflow box adopts the scheduler's existing admission and uses the run's
credentials and broker policy. The host checks the box generation and keeps
the relay token outside the guest. Workflow boxes allow command execution
through the workflow adapter. Interactive attach, phone viewing, idle stop
and retention reminders apply only to personal boxes.

The workflow adapter is exercised in tests. Live V2 runs still use their
existing container lifecycle.

### Personal boxes

Run `intelligence shell --repo acme/app --branch topic` from a connected computer.
Omit the branch to use the repository default, or omit both flags for an empty home.
The server picks a permanent container host with room. The client needs a host key
and HTTPS. It needs no local Docker daemon. A full pool leaves the request queued.
The Shells page and `intelligence shell list` show where the box is and why it waits.

- Use `intelligence shell status <id>` for generation, image, terminals and retention.
- Press Ctrl-] to detach. A network drop also detaches. A foreground command and
  its terminal keep running. Use `intelligence shell attach <id> --terminal <tid>`
  to reconnect, or omit the terminal for another shell. Exiting ends that terminal.
  Replay is bounded to the newest 128 KiB and at most 256 frames per terminal.
- Use `intelligence shell exec <id> -- git status` for a command with piped input,
  separate output streams and its own exit code. Piping into a new shell runs Bash.
- Start daemon-managed agents with `paseo run`. The daemon keeps its state in
  `/work/.paseo`. A standalone interactive CLI lives in its terminal.
- Use `intelligence shell stop <id>` to revoke access and release compute.
  This ends processes. Files remain on the assigned host. `intelligence shell resume <id>`
  waits for that host and requests fresh credentials. Storage has no automatic failover.
- A connected display, foreground or background job, or busy daemon agent prevents
  idle stop. A failed activity probe counts as busy. At 23 hours the box records a
  warning. At 24 hours the controller checks again under the box lock and stops it.
  After 30 days stopped, the Shells page reminds you that files are still there.
  Files stay until explicitly removed.
- Stop first, then run `intelligence shell remove <id>` to review the warning.
  A separate network-disabled container checks Git on the read-only mount with
  hooks disabled. That check can miss work, including other checkouts. Treat unknown
  files as valuable. Copy out anything you need. Only `remove <id> --discard`
  requests deletion. The runner checks both the generation and the full stopped
  tree manifest again before discarding it. A change requires a fresh confirmation.

**Trust and transport.** Every permanent host connected to the account can open,
attach to, stop, resume and remove personal boxes. Protect those host keys like
owner credentials. Burst machines and container agent sockets cannot use these APIs.
The opener, caller, target and result are auditable. The control stream delivers
a one-use invitation. Dedicated WebSockets carry bounded binary terminal frames.
Tickets expire in seconds and go in headers. Terminal contents and command lines
stay out of command rows and audit events. A server restart may require reconnecting.

Each generation gets one live shell session. The host relay holds the gateway
credential in memory. The guest has a loopback address and a placeholder. Every
command and agent in a personal box can read repositories reachable by the GitHub
App, read PDW, and use the account's proxy secrets at their configured destinations
without another prompt. Even a prompt-injected agent can use those permissions.
Only run trusted code. No raw secret delivery, PDW writes or pushes. Stop, loss
and owner termination revoke access. The broker must support linked shell epochs
before relying on this policy. Unlinked sessions and workflow runs keep their policies.

**Following agents on a phone.** On each durable runner, set `HOST_BOX_PHONE_NODE`
to the phone's stable Tailscale node ID from `tailscale whois --json <phone-address>`
(the Node object's StableID). Allow that phone to reach TCP port 6768 on the
runner over the private network. Restart the host client using the normal rollout.
In Paseo on the phone use Add Host once per runner, direct connection, that
runner's private address and port 6768. The path is `/ws`. No pairing per box.
Keep Tailscale connected. Remove the setting and restart the host client to
disable the listener. Revoke the device in the private network to cut access.

The optional listener binds to the runner's Tailscale address only. It checks the
peer through the local Tailscale client, rejects browser origins, and builds
read-only agent lists and timeline updates from each personal daemon. It never
forwards a phone request to an owner socket. No file, terminal, permission or
agent control calls are available. Agent messages and tool output may themselves
contain sensitive information. Reconnect or reload to refresh the list.
Verify discovery, live updates and reconnect on the target mobile app after rollout.

**Rollback.** Pause personal opens, stop the boxes and check for live linked
epochs and remaining containers before reverting server and hosts. Preserve the
mounts and additive schema. Use the previous broker only with its compatible
server. Existing V2 workflow runs still use the same commands and placement
tables. The local fallback below remains available during rollout.

### Shell sessions (V2)

`intelligence shell --local [--repo <owner>/<repo>] [--secret <name>]...`, on a host with `HOST_RUNNER=on`, opens a person's shell
in a V2 container of its own and removes the container when the shell ends. The container is a run's
(Run containers (V2), above: the newest published runtime image, the fenced network, the hardening, the
host's binary and tools), but no run, agent or Paseo daemon is in it: idle, it takes about 55 MB of
memory and no CPU, and it may take 16 GiB. Any number run at once, each with its own id, network,
directory and credential. The code is `internal/runner/shell.go`.

- **What is in it.** Claude Code, Codex and Antigravity work through the gateway, as a run's agents do:
  the runner serves the gateway relay on the container's loopback and the shell holds only its placeholder
  (Credentials, above). `git` reads the repository. Once they are approved (below), `pdw` reads PDW and proxy
  secrets are at `$INTELLIGENCE_SECRETS_URL/<name, with / as %2F>/<path>`. The shell starts in the checkout, on the default branch, or
  in the empty `/work/home` with no `--repo`. The repository's environment
  (`.intelligence/environment.yaml`) is not set up: its services and setup are a run's.
- **`--repo`** takes `<owner>/<repo>`, a GitHub URL or ssh remote, a directory that a host of the account
  reports, or the repository's name alone when only one that the hosts report has it. The server settles it and asks
  whether the GitHub App reaches it before the host makes anything; a refusal says why and where to
  change it. The clone is a download: the host's saved copies are for runs.
- **Who.** The host's own user, with the host's key: whoever can read the key, an agent on the host
  included, can open one. A burst devbox opens none (403), and neither does a V2 container.
- **What its credential opens.** A session has its own run credential (`run_credentials.shell_id`),
  renewed while the shell is open, also after the host slept past its idle timeout. The secret broker
  (`internal/secretbroker/shell.go`) gives it, and nothing else:
  - read tokens for its own repository, and for a `github_app` entry granted to the account or repository.
    It never pushes: `git push` is refused, and landing is a run's;
  - PDW, read-only whatever a grant allows;
  - static proxy secrets, one registered on `/proxy-secrets` and granted to nobody included. Only the gateway gets the
    value, and there is no SSH.

  Of several grants for the repository under its names (`github.com/<owner>/<repo>`, its clone URL, its last
  element, in any case) the strictest decides, and a repository's goes before the account's.
  PDW or a secret that is granted to the account or the repository with no approval works at once. Every
  other one waits for the owner.
- **The owner's yes.** A session asks with an ordinary `secret_approvals` row that has its `shell_id` in
  place of a run: for PDW as it opens, when the account has PDW, for each `--secret`, and for any other proxy secret as
  something in the shell first uses it. The shell opens at once. The terminal says what waits, the shell's short id and the page,
  and a call that is refused meanwhile names the page too. The owner decides on **Settings → Shells** (`/shells`),
  which shows each request with its shell and what it opens, through
  `POST /api/secret-approvals/{id}/approve|deny`: a signed-in browser session only, never a host key.
  - A yes is for that session alone. Another shell, in the same repository too, asks for itself. An entry
    whose approval is `per_use` asks for each use.
  - A no stands for the session. A new shell may ask again.
  - It ends with the session. One still waiting then cannot be decided (409), and one that was approved opens
    nothing: the session's credential is gone and it gets no other. A session whose host has said nothing for a day is
    ended by the server (`lost`), so no yes is left behind for it.
  - Standing PDW is no yes to a shell: the owner gave that to V2 workflows.
  - An entry that is delivered into a container (`exec_env`, `tmpfs_file`) is refused without asking.

  The agents' startup instructions say to use PDW (Tools and PDW, above) only once it works: it is granted or
  approved, and then PDW itself has answered this shell (`GET /pdw/api/tools` through the relay). That is as the shell
  opens when it is granted, or within seconds of the yes, after whatever the person has written there. With no PDW
  engine, or no issuer, in the secret broker the owner is asked for nothing, the terminal says that PDW is not
  available, and the shell goes on. When that comes after the yes, the agents are told nothing until PDW answers. An agent that was open already
  reads them when it next starts. A secret broker from before shells refuses all three; the agents work all the same.
- **The terminal.** `docker exec` puts the terminal in raw mode, follows its size and passes the shell's exit
  status on. `TERM` and `COLORTERM` go in; a `TERM` that the image does not know becomes
  `xterm-256color`. Input or output that is not a terminal gets no terminal inside:
  `echo 'make test' | intelligence shell --local --repo acme/app` runs a script and exits with its status.
- **The end.** The shell's exit, a closed terminal (SIGHUP), SIGINT or SIGTERM to the command, or a start
  that fails: the command removes the container, tells the server (which revokes the credential and all
  derived from it), removes the network, copies the agents' session files out as a run's removal does, and removes the
  directory. **Everything in the container is gone then, commits that nobody pushed included.** After a signal it
  exits with 128 and the signal's number.
- **When the command itself is killed.** It chooses the session's id and holds a lock (`flock`) on `shell.json` in the
  session's directory from before it asks the server for the session, for as long as it lives. So a session whose answer was lost, or
  that an interrupt cut off as it opened, is ended by its id, and nothing of it waits for the owner. The host client looks every minute, and each new shell as it opens, for sessions whose lock is
  free, and removes them (`lost`). So a host client that restarts never touches an open shell. What could not be removed
  or told to the server is left with its record and tried again the same way.
- **State.** `shell_sessions`: each session's host, repository, image, when it opened and ended, why
  (`exit`, `failed`: it never opened, `lost`) and the shell's exit code. Opening and ending are in the
  audit log. `shell_approval_status`: what each session asked for, what it opens (a secret's host, path and methods,
  never its item or value), and how it stands (`effective_status` is `session_ended` for one left waiting;
  `actionable`: it can be decided). Its gateway requests are `gateway_requests` whose credential derives from its own:

  ```sql
  SELECT s.id, s.host, s.repo_url, s.created_at, count(g.*) AS requests
  FROM shell_sessions s JOIN run_credentials r ON r.shell_id = s.id
  JOIN derived_credentials d ON d.run_credential_id = r.id LEFT JOIN gateway_requests g ON g.credential_id = d.id
  GROUP BY s.id ORDER BY s.created_at DESC LIMIT 20
  ```

**Docker test.** `INTELLIGENCE_NETFW_NFT="sudo -n nft" scripts/with-test-postgres --package go test -count=1 -v -run TestShellOnDocker ./internal/web`
opens one as a script, one on a terminal and one that is cut off, in the published runtime image, and
checks that nothing of any is left (the variables of `TestBotGateOnDocker`, below, serve it too).

### Repository environments (V2)

A repository says in one committed file, `.intelligence/environment.yaml`, how it is set up, and a
V2 run of it starts with that environment ready, before any agent exists: its services running,
its setup done and its check passed. `internal/runner/environment.go` parses the file,
`environment_host.go` and `services.go` are the host's part, `environment_inside.go` the runner's.
A repository without the file starts as it always has; V1 runs and bots never read it.
Use [Set up a repository](workflows.md#set-up-a-repository) to write and test this file with an agent.

This repository's [environment file](../.intelligence/environment.yaml) builds Intelligence and checks the read-only SQL contract on a fresh local Postgres database.

**The file.** This is its whole format; only `version` is required.

```yaml
version: 1

services: # containers beside the run's, each reachable by its name
  - name: postgres # its host name: lower-case letters, digits and '-'
    image: docker.io/library/postgres@sha256:<64 hex digits> # public, docker.io or ghcr.io, by digest
    env: {POSTGRES_PASSWORD: postgres, POSTGRES_DB: app}
    command: [postgres, -c, fsync=off] # in place of the image's; one item an argument
    ready: {run: pg_isready -h 127.0.0.1 -U postgres, timeout: 60s} # run in the service with sh until it succeeds
    memoryMB: 1024 # default 512

env: # for setup, check, gates and agents; never a secret
  DATABASE_URL: postgresql://postgres:postgres@postgres:5432/app

setup: # from the top of the checkout, in order; or just the list
  run:
    - uv sync --frozen
    - npm ci
  timeout: 20m # for all of it (the default)

check: make smoke # one command that proves it works; or {run: ..., timeout: 5m}

inputs: [uv.lock, app/go.sum] # files whose change makes a saved setup out of date (default: the lock files at the top)

resources: {cpus: 4, memoryMB: 8192, diskGB: 40}

secrets: # asked for by name and reason, never a value; the owner grants each to the repository
  - {name: example/maps-key, why: the map tests call the live service}

# Read, checked and recorded, but not applied yet:
packages: [libpq-dev] # Debian or Ubuntu packages the work needs
```

- **How it is written.** The part of YAML above and no more: mappings, lists, `{…}` and `[…]` on one
  line, and plain or quoted one-line values. An unknown or repeated key, an anchor, a block scalar or
  a value out of range is refused with its line, and so is anything that looks like a token or a private key,
  in a comment too.
  At most 64 KiB, 8 services (32 to 32768 MB each, 64 GiB in all), 64 items a list or values an
  `env`. `ready` takes up to 10 minutes, `setup` 45, `check` 15 (default 5), and together at most 50.
- **`intelligence environment check [file]`** checks a file offline (by default the one in the
  working directory) and prints what would start, so an agent can write one: exit 1 with the line for
  a bad one. It only reads the file: it pulls, starts and runs nothing, so a file it calls valid may
  still name an image that does not exist or a setup that fails. `intelligence environment try` starts
  it for real (Trying a file, below).
- **`env`** may not set what the run sets itself: `HOME`, `PATH`, `USER`, `SHELL`, `ENV`, `BASH_ENV`,
  `GOTMPDIR`, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `NODE_EXTRA_CA_CERTS`, `NODE_OPTIONS`,
  `CLOUD_CODE_URL`, proxies (`*_PROXY`), the run's PDW settings (`PDW_API_URL`, `PDW_SECRET_TOKEN`,
  `PDW_CLIENT_NAME`, `PDW_NO_AUTO_UPDATE`), and names that start with `INTELLIGENCE_`, `GIT_`, `LD_`,
  `DOCKER_`, `ANTHROPIC_`, `CLAUDE_`, `CODEX_`, `OPENAI_`, `GEMINI_` or `PASEO_`.
- **`.agents/setup`.** With no `setup` key, an executable `.agents/setup` in the checkout is the setup.
- **`inputs`** are files or directories, by their paths in the repository. A saved setup (Saved setups
  (V2), below) is used only while every one of them is as it was. With no `inputs` they are the lock files
  at the top of the checkout: `uv.lock`, `package-lock.json`, `go.sum`, `Cargo.lock` and the like
  (`lockFiles` in `internal/runner/setupcopy.go`). An input that is not there counts as that.
- **`resources`** sets minimums. Each value is the larger of the workflow's and the file's. The file
  may ask for up to 16 CPUs, 32 GiB of memory (`memoryMB: 32768`) and 100 GB of disk. A larger
  request fails validation. Workflows and services keep their own limits.
- **`packages`** is recorded. The host does not install the packages.
- **`secrets`** are a name in the secret catalog and a reason. There is no key for a value. Each run
  asks the secret broker for them, and gets one only where the owner granted it (Secret broker,
  Repository secrets).

**Which version counts.** The file on origin's base branch when the run first clones, and for a run
in progress no other. The runner clones with a git configuration of its own, before anything reads the
run's `HOME` (which outlives a container, so an earlier agent of the run may have left a hook or a URL
rewrite there), and reads the file at the commit the checkout then starts from. A project finder's work
directory does not reach the first container with a repository: the host copies the finder's
transcripts out and removes it. The host parses the file, and the server pins it
(`run_environments`, the first one for good: `POST /api/v2/runs/{id}/environment`). Every later
container of the run, restarted or on another host, gets the pinned one
(`.../environment/pinned`). So an edit to the file on the run's branch, in its refs, or landed on
main meanwhile changes nothing about that run; it counts for runs started after it lands. A try of an
edited file, and the checks of a commit that changes it (both below), are apart from the run and change
nothing about it either. A run
that began before its server pinned environments goes on without one. `.agents/setup` and the scripts
a setup calls are the checkout's own, so a restarted container runs them as the run's branch has them.

**A start.** After `cloning` (and `restoring`), and before `starting`, up to three new phases:

1. `services`: the host pulls each image as anyone could, with no registry login of its own (a file
   cannot name a private image the host can read), starts the containers and waits until each is
   ready. A pull that meets a rate limit, a registry's 5xx or a network fault is tried four times in
   all, 2, 5 and 15 seconds apart; a private or missing image fails at once. An image pulled this way
   before and still on the host is not asked for again, even after the host client restarts (Service
   images on disk, below). A service with no `ready` is ready when it runs. For Postgres give
   `-h 127.0.0.1`: while its entrypoint initializes, a server answers on the Unix socket only.
2. `setup`: first the files of the repository's saved setup, if the host has one (Saved setups (V2),
   below), then all of the commands, each with `sh -c`. Whatever a command leaves running, in a session of its
   own too, is killed with it before the start goes on (`internal/runner/confine_linux.go`). If the runner
   cannot be sure of that, for the command killed what holds it, the start fails, whatever its exit code.
3. `check`.

The container's `/tmp` is `noexec`, for setup, gates and agents alike: work that writes a script there
and runs it needs `env: {TMPDIR: /work/tmp}` and a setup that makes the directory. They run once a
start, a new container on a kept checkout included, so write a setup that can run again. A
failure fails the start, and the run's error has the command, its exit code and the last 20 lines of
its output (and a service's own), credentials redacted; it is not retried as a passing fault is.

**A replaced host client.** A host client that updates itself is gone at once, but the run's container
runs on, and so does its setup. The server then sends the same create command again, and the new client
goes on with the start instead of making the container anew (`internal/runner/rejoin.go`): nothing of the
services, setup and check is done twice, and a phase already reported is not reported again.

- It needs a start that got as far as `services`, on a record (`run.json`, `start`) of this very command: the
  same generation, container, image, repository, branch and token scope. The container must run, its status
  must be readable, and the server must still take the run's credential, which a newer generation, a move or
  the run's end revokes. In any other case, a start still cloning and a record from an older host client
  included, the create command does what it always did: it removes the container and does the whole setup
  again. The first update to a client with this therefore still restarts a setup in progress.
- `ready` still needs the setup and check to have ended. The proof the runner hands back (No login during setup, below)
  is kept in the record, which no container sees, so a setup cannot pass for finished while no client looks.
- A setup or check that failed meanwhile fails the start, as it would have with a client there.
- The start's time counts from when its container was made, the time without a client included.
- A removal does not wait for a server that is slow to answer the new client: it ends the asking, then the run.
- Only an abrupt end is gone on with. A host client that is told to stop (SIGTERM) still ends its starts.
- Such a start does not refresh the host's saved copies. A later start does.

**Trying a file.** `intelligence environment try [commit]`, run by an agent in a V2 run's checkout,
takes a commit of it (`HEAD` unless named; uncommitted changes are not tried) and starts it as a run of
it would start once landed, up to its passed check, in a second, empty container of the run's image:
the same checkout, services, setup and check, by the same code. It prints each phase with its time and,
for a failure, the command, its exit code and its last output, redacted, so the agent can fix the file
and try again. It exits 0 for a pass, 1 for a failure and 3 when the commit could not be tried now.
`internal/runner/environment_try.go` is the host's part, `environment_try_inside.go` the containers'.

- **How.** The CLI asks the run's host through the agent socket (`POST /v2/environment/try`,
  `{"commit"}`), which the host answers itself with a line of JSON for each thing that happens. The host
  has the run's container pack the commit (`intelligence runner try-commit`: its history, tags and files,
  as Git packs), copies the packs out, asks the server for room and starts the container. The runner
  there makes its clone from the packs, with origin's base branch at the commit, so a private
  repository needs no login; Git names every object by its content, so nothing else passes for the
  commit. A call that is cut off does not end the try: the same command again follows it, or
  prints how it ended.
- **Nothing to steal.** For its whole life the try's container holds no provider login, PDW access,
  GitHub login, secret, agent socket or run credential, and nothing of the run's home, work or io
  directories: only the commit, and the `egress` token a setup has (No login during setup, below). It has
  an id of its own (`containers.id`), and by it its own fenced network and services, which
  reach neither the run's nor any other's.
- **Removed on every path.** The host records the try in the run's directory before it makes
  anything, and removes its container, services, network and files when it passes, fails or reaches
  its limit (20 minutes more than the file's own timeouts), when the run's container is removed or
  replaced, when a lost host comes back and is told to remove the run's container, and when a host
  client starts and finds one left. A removal that fails is tried again each minute and fails the
  run container's own removal, which is run again.
- **Room.** A run has one try at a time. The server books it on the run's host for as long as it runs:
  the try container's memory and the services'. A host with no room for both starts
  nothing, and the command says `no room now, try again later`. The run itself is not moved, and while
  it waits for its try it counts as working (Run container liveness (V2), below).
- **The record.** The host, not the agent, tells the server how a try ended, with its host key and the
  run credential, which no container holds (`POST /api/v2/runs/{id}/environment/tries`, then
  `.../tries/{try}/finish`). A pass needs the host's own proof (below), so a setup cannot declare one.
  Its row in `containers` (`kind` `try`) has the run, commit, `fingerprint` (the file's SHA-256), `status`
  (`running`, `passed`, `failed`, `error`, `interrupted`), its error in `detail`, times and `phases`, and the run's
  page shows the newest five. A file that does not parse is refused before anything starts and
  records nothing.
- **Landing a changed file.** A V2 run lands a commit that changes `.intelligence/environment.yaml` only
  when that very commit passed a try of that run. The runner looks just before the checks and the push,
  in the whole tree of what it would push, against the base branch; the host gives it the passed
  file's fingerprint from the server's record. A land that has to rebase would push another commit
  than the one tried, on a base whose scripts or lock files may have changed under the same file, so
  it is refused: rebase on the latest base branch, try the rebased commit, then land that. A refused
  land pushes nothing and says what to do. Removing the file, a land that leaves it alone, and the
  land service's own revert of a failed deploy need no try.

```sql
-- the tries of a run
SELECT created_at, left(commit_sha, 12) AS commit, status, finished_at - created_at AS took, detail AS error
FROM containers WHERE run_id = '<run id>' AND kind = 'try' ORDER BY created_at;
```

**A bad file on the base branch** stops every new V2 run of the repository from starting, and the run's
error says so. Start one **without its environment** to repair it: **Retry without its environment** on the
failed run's page, the checkbox in a V2 workflow's Run dialog, or `"withoutEnvironment": true` on
`POST /api/workflow-runs`, `POST /api/workflow-runs/{id}/retry` and the workflow API's start and retry.
Whoever starts the run chooses it, and it holds for that run: when Intelligence starts the same run
again (a start that failed for a passing cause, a lost host), it is still without its environment.
A retry is a new run: a plain **Retry**, or the automatic retry when the workflow gets a new version, is an ordinary
run with its environment. Intelligence never chooses it, and a V1 workflow refuses it (400). The run
(`workflow_runs.without_environment`) reads no file and pins none: it has no service, setup, check or
value of the file's, and in all else is a run like any other, with no access one does not have. Its page
and its orchestrator's instructions say so. There an agent fixes the file, commits it, tries it and lands
it; runs started after that have their environment again.

**A commit that changes the file.** A gate's and a land's checks of a commit that adds or changes
`.intelligence/environment.yaml` run in the setup that commit brings, not in the one the run started with, so
a repository's first file, and one its checks need, can leave the build step and land.
`internal/runner/environment_own.go` is the host's part, `environment_own_inside.go` the containers'.

- **Which commits.** One whose file is there and not as it was where the commit left the base branch. What
  others changed there since is not its change, and a removal needs no new setup: those are checked in the
  run's own.
- **Run the try first.** That very commit, with that very file (its SHA-256), must have passed `intelligence
  environment try` in this run. Without that (never tried, failed, or a commit made anew by an amendment, a
  rebase or an edit) nothing runs: the gate has one failed check, `environment-setup`, and the land is
  refused, each saying `run the try first`. After the try, `intelligence workflow next --recheck` runs the
  gate's checks again.
- **Where.** In a second, empty container, made as a try's is: its own network and services, the file's
  setup and check, then the checks. For its whole life it holds no provider login, PDW access, GitHub login,
  secret, agent socket or run credential, and nothing of the run's directories; the checks, as the setup,
  get only the `egress` token. A check that needs a login therefore fails there. The run's own agents, pinned
  environment and container are no part of it. It is removed when the checks end, on every path a try is.
- **What runs.** The checks the commit's `gates.yaml` declares, read in the run's container before the setup
  runs. They run on a clone made after the setup ended, from packs the host copies in again, with a Git
  configuration of the runner's and origin's base branch where it is, so nothing the setup did to a checkout,
  to `HOME`'s Git configuration or to its files is part of it. An outcome missing for any declared check is
  no result. A land takes the outcomes only for the commit and base it pushes; a base branch that moves
  meanwhile refuses it. The build of built files in a land is the base branch's command, in the run's setup.
- **Nothing is kept.** No saved copy, image or volume is made of it, and no other run starts from it. Nor
  does it start from one: it gets no saved setup, and the host makes one only of the default branch's commit
  (Saved setups (V2), below), so of this file only once it has landed.
- **Room and record.** It takes the run's one place for a try, books the same memory, and is a row of
  `containers` with `kind` `gate` or `land` (an agent's own is `try`, the only kind that counts
  as a passed try). Its `passed` says that the environment started and the checks ran; how they went is in
  `gate_attestations` and `repo_land_requests`.
- **At the sign-off.** A person sees all of the change before they can approve it, on the run's page and the
  inline sign-off card (`internal/runner/environment_signoff.go`, `internal/workflow/signoff_environment.go`).
  - It is read from the run's commits, from where they left the base branch to `HEAD`: what lands, and not what
    the checkout or its index holds. Intelligence compares the two versions itself, as text, so no Git
    attribute or configuration hides a line. Added lines are shown as they are; in a removed line what looks
    like a credential is taken out. A character that shows nothing or turns the text around is named, as
    `<U+202E>`. A file of the full 64 KiB fits.
  - `signoff_reviews.environment_state` is `changed`, `unchanged` or `unread`, and an unread one never shows as
    unchanged: approving waits (409). When the commits are what is wrong (`environment_fix`: a credential, no
    regular file of at most 64 KiB, another commit than the one signed off) it is not read again: the sign-off
    says what to fix, and the run goes back. Anything else the server reads again by itself, 5 minutes after
    the last checkpoint and at most three more times (`environment_readings`). Then the state is `unreadable`, with
    the reason: a person can approve, and a changed file does not land on that. `unavailable` is for a sign-off
    that shows nothing of the file and never will: a policy of `none`, or a container or a review from before
    this. Once read it is not changed by a later checkpoint.
  - A checkpoint is the run's backup, and never fails for this. A change that is over 384 KiB as text, or over 1 MiB
    as JSON, is left out and said not to be shown in full, so it does not land; only a file full of characters
    that grow when shown gets there. The host holds what any container says to the same bound.
  - A file on the base branch that no run can use (a link, or over 64 KiB) can be put right: the sign-off says in
    one line that it cannot be shown, and shows all of what takes its place.
  - It also names the scripts the setup runs that the commits change (`environment_scripts`): those that a
    `setup` command names by their path in the repository, or `.agents/setup`. It gives their names, not what
    changed in them, and does not see a script reached through another one, after a `cd`, or by `make` or `npm`:
    look for those in the change itself.
  - A changed file is a person's to sign under the `risk` policy, whatever else the change is.
- **Only what was shown lands.** Before any push the land compares the file on the freshly fetched base branch, and
  the one it would push, with the two versions the run's last sign-off showed in full
  (`environment_from`, `environment_fingerprint`). Anything else is refused with `go back to the sign-off`, a removal
  too. A workflow whose policy is `none`, or that has no sign-off step, needs none, and neither does the land
  service's own revert of a failed deploy. A run whose container has a runner from before this shows nothing, so
  where a person signs no added or modified file lands from it, and the land says that the container is too
  old. A removal of the file lands from it as it did before.
- **Every check, at every land.** For a commit that changes the file an earlier pass on the same tree is not
  taken: it may have been in the run's own setup.

What stays with the reviewer: the setup is code of the change's, and could leave a tool of its own in `HOME`
or set a value a build tool obeys. It is the same code every later run would start with, which is why its diff
is at the sign-off.

**A repair run's checks.** Its required checks run and must pass like any run's. A commit that changes the
file is checked as above. For any other commit that passed a try of the run (the file stands, and what
its setup runs was repaired), and for a deploy's smoke checks, the checks of exactly that commit get that
commit's environment in the run's container, but only while its file is the one the base branch has now, as the
run's repository itself says (`baseEnvironment`), whatever the checkout's remotes and Git configuration are: the host asks the server for the file of the passed try (`POST
/api/v2/runs/{id}/environment/checks`), which books its services' memory (waiting up to 10 minutes for
room), starts the services beside the run container, fenced like any run's, and passes the file's
values with the command. Before the required checks of a gate or a land the runner runs the file's setup once, in a checkout of its
own; a setup that fails is a failed check, `environment-setup`. As the checks do, it runs in the run's
container, with the run's logins there. The services and their booking go when the checks end, not when the
host client does: one that restarts while the checks go on keeps their services, and starts no second set. Checks
of another kind wait until then. The run itself still has none. So try a commit before entering a gate with it: one that leaves the
file alone and has no passed try has its checks run without the services, and `intelligence workflow next --recheck` runs them
again after a try. `internal/runner/environment_checks.go` has this.

```sql
-- how long each part of a run's start took
SELECT generation, phase, lead(at) OVER (PARTITION BY generation ORDER BY id) - at AS took
FROM run_container_events WHERE run_id = '<run id>' ORDER BY id;
```

**No login during setup.** From the first of these phases until the check has passed, the container
holds no provider login, PDW access or secret, and the commands get none of the names `env` may not set
from the runner's own environment but those that describe the container (`PATH`, certificates and the
like). The host replaces the gateway token in `io/gateway.json` with one for the `egress` route, which
opens tunnels through the gateway's CONNECT port and nothing else (no provider, `/pdw/`, `/git/`,
`/ssh/` or `/secrets/`), and closes the agent socket, so a setup downloads public packages but nothing
of a private repository. The run's own
token and socket are back before the daemon's first agent, and only once no process of the setup's or
check's is left and the runner has handed back a random value the host gave it, which it took out of
their reach before the first command: the run's status alone, a file they can write, gives nothing
back. The run's record (`run.json`) has it that a container is without logins (`isolated`), so a host
client that restarts meanwhile keeps it so. What a setup leaves on disk is there for the agents, who
may run it with the run's logins, as they may anything else in the repository.

**Services** are fenced like the run container: on its network, with its DNS contract, so they
answer by name there and reach neither the internet, the host nor another run. The one address the
fence lets the network reach is the gateway, which refuses them: they have no token for it. They have no mounts
(a data volume an image declares is anonymous and goes with the container), no published ports, no
Docker socket, no gateway token, no agent socket and none of the run's environment. All capabilities
are dropped but `CHOWN`, `SETGID` and `SETUID`, the fewest the official Postgres entrypoint needs to
give its data to the `postgres` user and become it, with `no-new-privileges`. Memory is capped at
`memoryMB`, CPU at the run's own limit (2 without one) and processes at 2048. They carry the run's
label, so whatever removes the run container removes them: the run's end, a failed start, a newer
generation, and a lost host's cleanup (that generation's only).

**Service images on disk.** Nothing limits an image's size, and it is not counted in the disk the
scheduler books: PDW's Postgres is 709 MB. The host keeps which images it pulled for services in
`<HOST_RUNNER_STATE_DIR>/public-images.json` (`internal/runner/images.go`; the 256 last used). When the
host client starts, and after each pull, it removes those that no service has started with for 7 days,
but never one that the host had before, that has a tag or another name, or that a container uses,
running or stopped. The runtime image is not among them.

**Booking.** A run starts at the workflow's size. After cloning, pinning the file raises
`run_placements.req_cpus`, `req_mem` and `req_disk` where needed and books service memory separately
in `services_mem`. With room for the increase the host raises CPU and memory limits in place with
`docker update` before starting services or setup. Disk is only booked. Without room the run returns
to its pool. Every later container starts at the booked size, even on another host. A run too large
for any host fails. A host with measured memory keeps 5% of allocatable memory free even when idle.
The scheduler checks the size again while a run waits, including when a host starts measuring
memory. After a restart, the host reconnects to a live container and retries any temporary failure
reading or applying its booked limits.

This repository's `.intelligence/environment.yaml` requests at least 4 CPUs and 8 GiB
(`memoryMB: 8192`) for its Go and Bun builds and tests.

A try uses the tried commit's file and a saved setup uses the default branch's file. In both cases the
floor for each value is the original workflow version's size, independent of the running container.
The scheduler books only memory, including services. CPU and disk are not booked for tries or saved
setups. Docker limits CPU and memory.

**Gates and agents.** The agents' daemon starts with the file's `env`. But for a commit that changes the file
(above), gate checks, a land's rechecks
and a deploy's smoke checks, on their scratch checkouts, get the same `env` and reach the same
services: the host passes it with each command from its own record, so nothing an agent writes in the
container changes it. Setup does not run on a scratch checkout. The services' names are in
`NO_PROXY`.

**State.** `run_environments`: each run's pinned file (`source`, `commit_sha`, the parsed
`definition`, `not_applied`, `services_mem`; `found` false for a repository without one). A run's
page shows its environment, how long each part took and what is not applied yet.
`containers` with `kind` `try`: each try of a run's (Trying a file, above). `workflow_runs.without_environment`:
the run was started without its environment.

**Docker tests.** `go test -run TestDocker ./internal/runner` runs a real Postgres as a service does.
`INTELLIGENCE_NETFW_NFT="sudo -n nft" go test -run TestEnvironmentOnDocker -v ./internal/runner` is
the whole of it on fenced networks: a small repository's setup, check and gate reach its Postgres by
name, and neither the service nor the run container reaches the internet, the host or another run's
service. `TestTryOnDocker`, with the same variable, asks for tries from inside a real run container: a
file that is wrong, then right, beside the run's own Postgres. They skip without Docker, and the last two
without `nft`.
`INTELLIGENCE_NETFW_NFT="sudo -n nft" scripts/with-test-postgres --package go test -count=1 -v -run TestBotGateOnDocker ./internal/web`
(after `make build-web`) runs a container bot's gate (`docs/bots.md`, Its gates) in the published runtime image, which a host must
have or be able to pull, with this checkout's binary. One gate reads SQL and PDW and one is cut at its
limit, and then no container, network, network rule or directory of either is left and the host has
revoked its credential. `INTELLIGENCE_BOT_GATE_FULL_LIMIT=1` waits for the real 30 seconds,
`INTELLIGENCE_BOT_GATE_IMAGE` names another image by digest and `INTELLIGENCE_BOT_GATE_BINARY` another
binary. `TestBotTranscriptOnDocker` and `TestRunTranscriptOnDocker`, run the same way, have the real CLI
work in a bot's and in a run's container, and read its words from the database before and after it goes. A test that is killed can leave its `ir-<id>` container and network and its state directory
(`ir*` in the temporary directory).
`INTELLIGENCE_REGISTRY_TEST=1` has `TestDockerRemovesOnlyAnUnusedImage` pull a small image and remove it.

### Saved copies of repositories (V2)

A host keeps one copy of each repository its V2 workflow runs use, per account, and a new run container
gets the repository's data from it and only what is new from GitHub. The run starts at the same commit,
with the same refs, configuration and files, as with a whole download. `HOST_RUNNER_SAVED_COPIES=off`
turns it off: every start downloads, nothing is asked or said about copies, and those there are go when
the host client starts. V1 runs, bots' turns and repositories that are not on github.com have no part in
it. `internal/runner/savedcopy.go` is the store; `repocopy.go` fills it with repositories. It also holds what
their setups made (Saved setups (V2), below).

**A start.** Before the container exists, the host asks the server for the run's own login to the
repository, as the run's `git-credential` does, and has GitHub answer it (`git ls-remote`, the login sent
with the first request, so GitHub judges it for a public repository too). Only if both accept does the
host look whether it has a copy. It then copies the copy's files into the run's work directory
(`/work/.saved-copy`), checking each one's SHA-256 as it goes. The runner makes the checkout's repository
around those files, fetches every branch and tag from GitHub with the run's login, and checks out. A run
that may not read the repository gets nothing, and hears what it would hear if there were no copy. A copy
is under its account's id, which the server gives with the run credential; a server that gives none, no
copy.

**The copy** is Git's pack files of the default branch (every commit and tree, and the files of the newest
commit) and a record, `copy.json`, that lists them with their sizes and checksums, in
`<HOST_RUNNER_STATE_DIR>/saved-copies/<sha256 of kind, account and name>/`. It has no Git configuration,
hooks, refs or remote, and no login. Only the host writes it: once a run that was let in is ready, the
host fetches the default branch from GitHub, with that run's login, in a scratch repository with no
configuration of anyone's. Nothing is taken from a run's checkout.

**A run cannot change it.** No container has the store mounted, and what a run gets are new files of its
own: not a mount, and not hard links, which would be the same files under a second name. The host puts
them there when no container of the run exists, in a directory it has just made.

**When something is wrong** the start downloads as it always did, and says why in its phases. A file that
is missing, cut short or changed does not match the record, and the copy is thrown away. One whose files
match but that Git cannot use is made anew after the start. The record is replaced last, by a rename, so
half a refresh is never read: what a host client that stopped left is removed by the next refresh. Starts
at once each copy for themselves; one refresh runs at a time on a host, and the others then find it done.
After a force-push to the default branch, or when another branch becomes the default, the copy is made
anew, without what was taken out; it is made anew too once it has over 240 files (about 30 refreshes).

**Limits**, checked every hour and at each refresh. A copy goes 72 hours after its last refresh; every
start of its repository refreshes it. The disk is low under 20 GiB free, what the scheduler books for one
run: then nothing is saved, and the copies refreshed longest ago go until it is not. All copies together
take at most 20 GiB and one a quarter of that. On a disk under 200 GiB each 20 GiB is a tenth of the disk
instead. When the disk cannot be read, nothing is saved and no copy goes for its space. A repository over
the limit for one is remembered as such for 72 hours and downloaded each time.
A copy is moved out of the way before it is removed, and only while no start is reading any.

**State.** The `ready` phase in `run_container_events` says where the checkout is from and how long it
took, the host's part (login, copying) included: `checkout from the saved copy in 14.2 s`, or `checkout
downloaded in 120.0 s: no saved copy yet` with the reason. The run's page says it too. A start with the
setting off, or that kept a checkout it had, says nothing there.

```sql
-- starts from the copy beside downloaded ones, by host and repository
SELECT e.host, r.repo, CASE WHEN e.detail LIKE 'checkout from the saved copy%' THEN 'copy' ELSE 'downloaded' END AS source,
       count(*) AS starts, percentile_cont(0.5) WITHIN GROUP (ORDER BY s.seconds) AS median_s, max(s.seconds) AS worst_s
FROM run_container_events e JOIN workflow_runs r ON r.id = e.run_id
CROSS JOIN LATERAL (SELECT substring(e.detail FROM ' in ([0-9.]+) s')::float8 AS seconds) s
WHERE e.phase = 'ready' AND e.detail LIKE 'checkout %' GROUP BY 1, 2, 3 ORDER BY 1, 2, 3;

-- why starts were downloaded
SELECT split_part(detail, ' s: ', 2) AS why, count(*) FROM run_container_events
WHERE phase = 'ready' AND detail LIKE 'checkout downloaded%' GROUP BY 1 ORDER BY 2 DESC;
```

### Saved setups (V2)

A host also keeps what a repository's setup made, so that the next new run there starts its setup from it:
the package and build caches in the home and what the setup left in the checkout. The run's setup and
check always run after that, whole, so a saved setup that is stale or missing costs time and nothing else.
`HOST_RUNNER_SAVED_SETUPS=off` turns it off: nothing is made, given or said, and those there are go when the
host client starts. They are made from the saved copies of repositories, so `HOST_RUNNER_SAVED_COPIES=off`
turns both off. `internal/runner/setupcopy.go` gives them, `setupbuild.go` makes them and `setuparchive.go`
packs and unpacks them.

**What one is of.** One account, repository, run image (its digest), environment file (its SHA-256) and set of
`inputs` (each one's SHA-256; Repository environments (V2)). A change of any of them is another saved setup, and
once that is made the repository's earlier ones go. The scripts a setup calls are not in it unless
`inputs` names them: they run again anyway.

**A start.** The runner reads the file and the inputs at the commit it clones, before anything of the
repository's runs, and leaves their checksums for the host. Only when GitHub took the run's own login to the
repository in this start (Saved copies of repositories (V2)) does the host look for a saved setup. It
unpacks it into the run's work directory (`/work/.saved-setup`) while the runner checks out and the services
start, checking each archive's SHA-256 as it reads it, and once both are whole the runner moves the files into
place as the `setup` phase begins. A file the run has already stays as it is. A run with no access hears what it would hear if there were none.
A run sent back to the pool for room before checkout is still new. It keeps the pinned file and
reads its inputs from the new clone, so it can use a saved setup or request one after a miss.
A run with a checkout, a checkpoint to restore, or an earlier setup or work phase keeps what it
has. After a move, the recorded workspace or orchestrator also identifies a run that worked,
even if the host never reported its phases. An earlier project finder alone does not count.
A try of a file always starts from nothing.

**When it does not serve.** If the setup or the check fails after a saved setup, or it cannot be put in place,
the runner takes away all that it brought and the setup made (the home, and what Git does not track in the
checkout; Git runs there confined, as a setup does, for the setup could configure what it runs), the host
starts the services anew, and setup and check run once more from nothing. (Not if something of the first go
may still run: that fails the start.) Only that decides whether the run starts. When it does, the saved setup
is thrown away and another is made.

**Making one.** Once a run that found none is ready, and the repository's saved copy is up to date, the host
makes one beside it:

- **From the default branch's commit**, as the host itself fetched it from GitHub, in an empty container like a
  try's (Trying a file): its own network and services, and no login, secret, PDW, agent socket or run credential.
  Nothing of any run's container, checkout, home or branch is in it. The one token there opens tunnels
  through the gateway and nothing else, is no run's, and ends with the container.
- **Through its setup and a passed check.** The host packs what is there between the two, when no
  process of the setup's is left, so nothing the check makes is in it, and keeps it only once the check has
  passed.
- **Not the run's.** It goes on when that run ends. The host has one place for it
  (`<HOST_RUNNER_STATE_DIR>/setup-build`) with its record, and a host client that starts removes what one that
  stopped left there. One is made at a time on a host.
- **Never in a run's way.** The server books its memory (the setup container's and its services') only when the
  host has it to spare and no run waits. Every run, its services and its try find the host's memory as if it
  were not there; when one takes the room, the server ends it in the same step and the host stops it within
  seconds (`internal/scheduler/builds.go`). The V1 queue applies the same admission rules with and
  without the booking, including the light-run and balloon rules. Dynamic admission credits the
  build's measured usage in each minute of its memory history. If another transaction holds the
  build row, a run that needs the booking waits for the next queue pass. Runs that fit beside
  the build can still start. Comparing hosts or waiting in a queue leaves the build running.
  Until its container is gone both hold memory, for seconds. Its container has a
  sixteenth of a run's CPU weight, but what CPU it uses counts in the host's load, by which V1 runs queue.
- **What it uses is given back.** A host's newest minute (`host_minutes`) was measured with it. So its host says every
  5 seconds what memory its container and services hold that the kernel cannot take back, and the server
  keeps the most of each minute (`mem_minutes` in `containers.state`). A run is given that minute's, and never more than was
  booked, from the first minute it was there to the last, also once it is over: until a minute that began after its
  container was removed (`removed_at`). While its host has said nothing, nothing is given.
- **When it has to wait.** If there is no room, another setup is being made or a run takes the room,
  the host asks again about every five minutes. It also retries temporary server failures and timeouts.
  Only one ask waits per account and repository on the host. The build lock is free between asks.
  If the requesting run ends or loses access, another run that asked can take its place. Each retry uses
  that run's current credential to fetch the default branch again and checks that commit's file and
  inputs. Waiting never renews a credential or keeps a Git login. A fresh setup or lasting failure
  ends the request. A host client restart can forget the wait.
- **Once.** One whose setup or check fails, or that cannot be kept, is not made again from the same commit
  for 72 hours. One that only ran out of time is: the host may have been busy.

**What is in it.** Two plain tar files in the store of the saved copies, under the same locks, checksums and
limits: 72 hours, here from when it was made, so that it is made anew at least that often; 20 GiB for all, or a
tenth of the disk; a quarter of that for one. Each has at most 250,000 entries, with 64 MiB of names: a setup
that makes more is refused as one that is too big is, and an archive that has more is not unpacked. They have
directories, files and links, no more. Left out are the repository's own files, Git's directories and
configuration, login files and the agents' settings (`notSaved` in `setupbuild.go`: those of Git, SSH, GnuPG, Docker,
npm, PyPI, Cargo and the cloud tools among them, though no login gets into that container), service data, the io
directory, special files, and links to anywhere but the run's checkout and home or the image's programs. If the token of the making is in any file, name or link, as it
is or as a proxy login has it, there is no saved setup.

**A run cannot change one, and one cannot reach out of a run.** No container has the store mounted, and a run gets
files of its own. The host unpacks into a directory it has just made, and only through directories it opened
without following a link: a name that is absolute or has `..`, a hard link, a link that leaves, a device, a FIFO,
a set-id bit or a `.git` ends it, and the setup goes from nothing. No file is written through a link.

**State.** The `setup` phase in `run_container_events` says where the setup started: `setup from the saved copy:
1830 MB, made at 2026-01-02T03:04:05Z from 0123456789ab`, or `setup from nothing: no saved setup yet for this
file, run image and inputs` with the reason. The run's page says it under Environment. A start on a host with
the setting off says nothing. `containers` with `kind` `build` has each making: host, repository, commit, `status`
(`running`, `saved`, `failed`, `error`, `interrupted`, `yielded`), its error in `detail`, `bytes`, times and `phases`,
and the memory it used (`mem_minutes` in `state`).

The Environment section of the run's page also shows the latest reason the host could not make a
saved setup. Read it with `SELECT run_id, setup_build_reason FROM run_environments`. Each ask updates
the same row. The reason clears when a build starts or a fresh setup is available. The host reports
local decisions through `POST /api/v2/runs/{id}/environment/setup-status` with the run credential.

```sql
-- how long setups take from a saved one and from nothing
SELECT r.repo, split_part(e.detail, ':', 1) AS start, count(*) AS starts,
       percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM e.next - e.at)) AS median_s
FROM (SELECT run_id, phase, detail, at, lead(at) OVER (PARTITION BY run_id, generation ORDER BY id) AS next FROM run_container_events) e
JOIN workflow_runs r ON r.id = e.run_id
WHERE e.phase = 'setup' AND e.detail LIKE 'setup from %' GROUP BY 1, 2 ORDER BY 1, 2;

-- what became of each making
SELECT created_at, host, repo, left(commit_sha, 12) AS commit, status, finished_at - created_at AS took, pg_size_pretty(bytes) AS size, detail AS error
FROM containers WHERE kind = 'build' ORDER BY created_at DESC LIMIT 20;
```

`go test -run TestSavedSetupOnDocker`, with what `TestEnvironmentOnDocker` needs, makes one and starts a run
from it in real containers.

### Run container liveness (V2)

V1's stall watchdog (below) reads the agents a host reports; a container run's agents live in
its container's own Paseo daemon, so the server judges a container run by what it does instead:
its calls through the gateway and its container's CPU. A run that runs a 20-hour test suite
without a word is working; one that makes no call and burns no CPU is idle.

- **CPU.** Every minute (the renewal loop's `Heartbeat`) the host samples each run container's
  cgroup CPU time from the container's init process (`/proc/<pid>/cgroup`, then cgroup v2's
  `cpu.stat` `usage_usec` or v1's `cpuacct.usage`; never an exec into the container) and sends it
  with its host key: `POST /api/v2/runs/{id}/container/usage {"container_id", "generation",
  "running", "cpu_usage_usec"}`. The run must be a container run placed on that host and the sample
  from the container and generation of its newest phase report (409 otherwise). The server keeps
  the newest sample in `containers` (`cpu_sampled_at`, `running`, and `cpu_usage_usec` in `state`), the rate
  since the one before (`cpu_rate`, in CPUs; none for the first sample, after a restart or while
  stopped) and `cpu_busy_at`, the last sample at 2% of one core or more. A new generation starts
  its samples afresh. It answers `{"run_id", "cpu_rate", "busy"}`.
- **Gateway.** `containers.gateway_open_at` and `gateway_called_at` (Agent API gateway (V2), Run activity): a run
  has a request in flight until 2 minutes after one was last seen open; its last request is the newer of
  `gateway_called_at` and the end of its newest `gateway_requests` row that was not refused over the token cap
  (`intelligence_budget_exceeded`): a run that only makes such calls is idle.
- **State.** `SELECT * FROM run_liveness_at(run, now())` adds them up (`in_flight`, `last_request_at`,
  `cpu_rate`, `cpu_busy_at`, `cpu_sampled_at`, `container_running`, `phase`, `gateway_up`, `state`).
  The watchdog's last reading is in `workflow_runs.liveness` and `liveness_at`. `state`
  is the first that holds of: `no_container` (none, or removed), `container_down` (phase `failed`
  or `stopped`, or a fresh sample says it is not running), `starting` (creating, cloning,
  restoring, services, setup, check, starting), `stopping` (collecting), `streaming` (a request in flight), `calling` (a
  request in the last 10 minutes), `working_silently` (2% of a core in the last 10 minutes, or an
  environment try of the run's is running),
  `gateway_down` (the newest gateway heartbeat is over 3 minutes old), `no_signal` (no CPU sample
  in 3 minutes: the host is silent, the scheduler's case) and `idle`.
- **Watchdog.** The server's minute stall worker checks up to 100 running container runs after
  the V1 ones, oldest checked first, each in its own transaction (`ReconcileContainerStalls`), and
  records what it read in `workflow_runs.liveness` and `liveness_at`. Only `idle` and
  `container_down` count: an unchanged one opens the idle window (`idle_since`, with the lifecycle
  transition in `idle_observation`, as in V1), and twelve minutes on, the existing schedule's stall,
  the run becomes **Stalled** with a `stalled` event saying which. Any other state, or an open
  model-quota wait, closes the window. So a run is stalled only after ten minutes without a call
  and twelve more without a call, a stream or 2% of a CPU.
- **Continuation.** An `idle` run's orchestrator is asked to continue on V1's schedule: two
  minutes into the idle window, and again ten minutes in, two in all for a step's transition
  (`workflow_run_continuations`, a `continuation` event). The message is a `send_message` with
  `runContainer`, so the host delivers it to the orchestrator in the container's own Paseo daemon,
  as it does moves' replies and Zach's input. A continuation that wakes the run makes a gateway call,
  which closes the window; a run still idle twelve minutes in stalls. A `container_down` run cannot
  be asked: it stalls twelve minutes in.
- **Resume.** Resume of a stalled container run (`POST /api/workflow-runs/{id}/resume`, the run
  page's Resume) reads its liveness now. `idle`: the orchestrator in the container is asked to
  continue, as Resume does for V1. `calling`, `streaming` or `working_silently`: the run is working
  again, so it is running with no message. `container_down` or `no_container`: the run goes back
  to its pool (its `run_placements` row is queued again, as the scheduler does for a lost host's
  runs); the scheduler places it, its next container generation restores the last checkpoint (or
  keeps the host's surviving checkout), and a new orchestrator goes on from the current step. Any
  other state (starting, stopping, gateway down, no signal), a command in flight or a run with no
  placement is refused (409). V1 runs are untouched, and V1's watchdog still skips container runs.
