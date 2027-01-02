# Configuration, API/Voice Triggers, and Deployment

> Split from the root `README.md`. Update this file (not `README.md`) when changing
> environment variables, API/voice memo triggers, Coolify deployment, or burst devbox ops.

## Configuration

### API-triggered workflows

Check **Allow triggering via API** (`"apiTrigger": true`) in a workflow editor's Trigger panel (or
via `POST /api/workflows` / `PUT /api/workflows/{id}`) to allow external repositories and services to
start, monitor and control runs of that workflow with a scoped API key. This setting is independent
of the primary trigger (`task`, `manual`, `email` or `voice_memo`), so task defaults, email filters
and voice-memo filters all keep working alongside it.

- **Scoped keys.** Issue keys in the workflow editor's Trigger panel (`POST /api/workflows/{id}/api-keys`,
  requiring a normal browser session) and revoke them there (`DELETE /api/workflows/{id}/api-keys/{keyId}`).
  Each key (`iwfk_...`) has 256 bits of random entropy, is shown once at creation, and is stored only
  as its SHA-256 hash in `credentials` (kind `workflow`, account-isolated by RLS). Unchecking **Allow triggering
  via API** stops new starts and retries (`403`) while letting existing runs be monitored, streamed
  and controlled until their key is revoked. Revoking a key (`401`) or deleting the workflow (`403`)
  cuts off all access and immediately closes any active SSE stream.
- **Attribution & sign-off integrity.** Every run started by an API key records `workflow_runs.api_key_id`,
  and every control action (`reply`, `input`, `cancel`, `resume`, `start`, `retry`) records
  `workflow_run_events.api_key_id`. Messages delivered to the orchestrator explicitly name the API key
  (never "Zach replied"), and replies at a sign-off step state that the reply came from an API key and
  is not Zach's personal approval unless the workflow instructions authorize it. On a step with
  `requireHumanSignoff: true`, API-key replies and input are refused (403) instead. A question only Zach
  may answer (`--blocked-by credential`, `money`, `destructive` or `security`), or one that asks for a secret,
  takes no API-key reply (409), whether the run waits on it or asked it ahead: he answers it on the run's page.
- **Why scoped read routes exist alongside `/api/sql`.** Intelligence's general read contract is
  account-scoped read-only SQL (`/api/sql`). A workflow API key is strictly narrower than an account:
  it may only touch runs and transcripts of its single workflow, never other workflows, hosts, or
  account tables. All state still lives in `public` tables (`credentials`, `workflow_runs`,
  `workflow_run_events`, `transcripts`, `transcript_entries`) and every `/api/workflow-api/*` read
  queries through the account's read-only Postgres role (RLS) plus an explicit `workflow_id` filter.
- **Size limits.** Text fields (`input` and `text`) are capped at 1 MiB (`413`), request bodies with
  attachments at 16 MiB (`413`), and queued host commands are checked against `hostclient.MaxFrame`
  (16 MiB) before enqueueing.
- **Network reachability.** Intelligence runs in Coolify on the tailnet (no separate browser login
  proxy sits in front of `/api/workflow-api/*`, matching `/mcp`), so any host or CI runner on the
  tailnet can call it directly with `Authorization: Bearer $WORKFLOW_API_KEY`. Callers outside the
  tailnet would need tailnet access or an authenticated ingress configured outside this repository.

#### Example: trigger, stream and control a workflow

```sh
export INTELLIGENCE_URL="https://intelligence.example.com"
export WORKFLOW_API_KEY="iwfk_..."

# Trigger a run idempotently (retrying with the same Idempotency-Key returns the same run)
RUN_ID=$(curl -fsS -X POST "$INTELLIGENCE_URL/api/workflow-api/runs" \
  -H "Authorization: Bearer $WORKFLOW_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: contract-123-v1" \
  -d '{"input":"Check Acme MSA for unlimited liability and auto-renewal clauses."}' \
  | jq -r '.id')

# Stream live run events and agent transcripts (pass the last id as Last-Event-ID to resume)
curl -N "$INTELLIGENCE_URL/api/workflow-api/runs/$RUN_ID/stream" \
  -H "Authorization: Bearer $WORKFLOW_API_KEY"

# List active runs of this workflow
curl -fsS "$INTELLIGENCE_URL/api/workflow-api/runs?status=active&limit=20" \
  -H "Authorization: Bearer $WORKFLOW_API_KEY"

# When the run status is "waiting" on an ask, answer it with /reply (returns 409 if not waiting, or if only Zach may answer):
curl -fsS -X POST "$INTELLIGENCE_URL/api/workflow-api/runs/$RUN_ID/reply" \
  -H "Authorization: Bearer $WORKFLOW_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"text":"Proceed with the 2x liability cap exception."}'
```

#### Small integration example (Node.js)

```js
const base = process.env.INTELLIGENCE_URL;
const headers = {
  Authorization: `Bearer ${process.env.WORKFLOW_API_KEY}`,
  "Content-Type": "application/json",
};

const res = await fetch(`${base}/api/workflow-api/runs`, {
  method: "POST",
  headers: { ...headers, "Idempotency-Key": `contract-${contractId}` },
  body: JSON.stringify({ input: `Review contract ${contractId}` }),
});
const run = await res.json();

// Inspect state and poll an agent's transcript (use from_seq to observe in-place entry growth)
const detail = await fetch(`${base}/api/workflow-api/runs/${run.id}`, { headers }).then((r) => r.json());
const transcripts = await fetch(`${base}/api/workflow-api/runs/${run.id}/transcripts`, { headers }).then((r) => r.json());
```

### Voice memo workflow triggers

Choose “A voice memo is transcribed in PDW” in the workflow editor, or save a definition
through `POST /api/workflows` or `PUT /api/workflows/{id}` with `"trigger": "voice_memo"`
and `"voiceMemo": {"title": "ideas", "words": "build", "without": "private"}`.
Each optional field is a case-insensitive substring; all filled fields must match.
`words` and `without` search the title and full transcript. An empty filter `{}` accepts all.
One memo starts one run: the matching workflow with the most filled fields wins, with the
oldest workflow winning ties. Deleted workflows do not match.
Only the owner's own recorders (PDW sources `apple_voice_memos` and `google_recorder`, a
constant in `internal/voicememo`, not a workflow setting) start runs. Other sources, such as
`android_voicemails` and `android_call_recordings`, are kept as ignored receipts naming the
source, so a caller's words never reach an agent as a request.

The server reads PDW's scoped `GET /api/external-feeds/voice-memos` feed every second
(`VOICE_MEMO_POLL_INTERVAL`), one read at a time. A read PDW takes long to answer is followed
by a wait as long again, and failed reads back off from 2 to 64 seconds. The next read's time
and the failures in a row are in `voice_memo_polling` (`next_poll_at`, `retry_count`), shared by
every server instance.
PDW supplies transcribed, enriched recordings from the last 48 hours (including separate
parts of stopped and restarted recordings). The first scan establishes a baseline and does
not start runs for existing recordings. Later arrivals start runs; feed updates and retries
cannot start the same source/account/recording ID twice. The arrival cursor survives server
restarts. An outage longer than the feed's 48-hour window can lose recordings.

Run input contains the title, recording time, duration, PDW identity, at most the first 1000
Unicode characters of transcript, its total character count, and a truncation notice when
needed. PDW's summary is included when available, also capped at 1000 Unicode characters.
The transcript preview comes first. The title is labelled `Voice memo title (generated)` and
the summary `PDW summary (generated)`; neither is identity evidence. Initial run, workspace,
agent and branch names come from the transcript preview alone, using the usual task naming
rules. An empty preview is named “Voice memo”. Generated metadata never supplies fallback names.
It includes exact SQL and a shell-quoted `pdw sql` command to fetch the full transcript
by source, account and recording ID. Agents use their own normal PDW access for that command;
the server's feed key cannot run SQL. Full transcripts are used for matching but never stored
in Intelligence or embedded in run input.

Read `voice_memo_polling` through `/api/sql` for the cursor, initialization, last check, next
check and poll error. Read `voice_memos` for previews, lengths, decisions and linked workflow/run IDs.
Both tables are restricted to their owning Intelligence account.
The workflow editor shows whether PDW is configured for the signed-in account, the last check
and the last poll error. `/workflows/voice-memos` shows the latest 200 receipts with their
recording time and reason: baseline backlog skipped, no transcript, no workflow matched, or the
run started. A recording that arrives with an empty transcript is kept as ignored and never retried.
If a matching workflow refuses to start (for example, its host was removed or has not reported),
its memo is kept as ignored with the matched workflow and refusal reason. Later memos still run.
Unexpected database or infrastructure failures leave the memo and cursor retryable instead.
The run page links back to its triggering memo.
If `PDW_INTELLIGENCE_ACCOUNT` names no existing account, the server log names the missing
username and setting to correct; no account-owned polling row can be stored until it exists.

Set all three server variables to enable polling:

- `PDW_URL`: PDW's HTTPS origin, without a path.
- `PDW_API_KEY`: a PDW external-feed key with the `feed:voice-memos` scope. The server sends
  `Authorization: Bearer intelligence:<key>`; it does not need general SQL access.
- `PDW_INTELLIGENCE_ACCOUNT`: the existing Intelligence username that owns this PDW connection.
  Only this account's workflows can receive its memos; other accounts never receive this data.

Unset all three to disable polling. Removing configuration preserves cursors and receipts.

`PDW_NOTIFY_KEY` is optional: a PDW access token whose scope reaches its tools API (an agent
token), for the phone notification when a host of `PDW_INTELLIGENCE_ACCOUNT`'s
stops reporting (Silent hosts, above), and when one of its email or voice memo runs fails (Failed
run alerts, above). It needs `PDW_URL` and `PDW_INTELLIGENCE_ACCOUNT`. Unset, silent hosts show
only in the notification feed and as a banner, and failed runs only on their pages. `NOTIFY_TIME_ZONE` (default `America/New_York`) is the zone the
notification gives times in, and the home zone in bots' prompts (Bots: The prompt).

`VOICE_MEMO_POLL_INTERVAL` is optional: a Go duration, default `1s`, minimum `1s`.

Server:

- `DATABASE_URL`: the app's database, as a role that owns its tables and can create roles.
- `READONLY_DATABASE_URL`: the same database as the read-only role. The server creates or updates
  that role (name and password from the URL) and its grants on every start. Each account's role
  is named after it, and its password derived from its password (keep the name under 40 characters).
- `SECRET_BROKER_DATABASE_URL`: optional (V2); the secret broker's own role, as the broker connects
  (its `BROKER_DATABASE_URL`). The server creates or updates that role (name and password from the
  URL) as a member of `intelligence_secret_broker` on every start (Secret broker (V2), above).
- `PORT`: listen port, default `8080`.
- `LISTEN_HOST`: optional; the one address to listen on, default all.
- `HOST_BINARIES`: where the host binaries are; default `/usr/local/share/intelligence/host`.
- `WORKFLOW_CONTAINER_RUNTIME`: optional (V2); `on` lets a workflow with `"runtime": "v2"` start
  runs, each in its own run container placed by the pool scheduler (V2 workflow runs); unset or
  `off`, such a run is refused (400) and V1 is untouched. Anything else stops the server.
- `WORKFLOW_HOST_RUNTIME`: optional; `off` starts no new run on a host's Paseo daemon (V1) and saves no V1 workflow
  ([Ending V1](workflows.md#ending-v1)). Unset or `on`, V1 works as ever. With this and `WORKFLOW_CONTAINER_RUNTIME`
  both off no workflow run starts. Anything else stops the server.
- `WORKFLOW_FIXED_ACTIONS`: optional; `off` starts no more fixed actions and lets none act that has not yet
  ([Fixed actions](workflows.md#fixed-actions)). Unset or `on`, bots may ask for them. Anything else stops the server.
- `BOT_REPLY_LENGTH_CHECK`: optional; `off` posts every reply of a bot at once. Unset or `on`, one whose part
  in view is too long for the owner is sent back to the bot once (Length of a reply, above). Anything else
  stops the server.
- `BOT_ASK_CHECK`: optional; `off` lets every question of a bot to its owner through as it is. Unset or `on`, one needs a
  live check of what it is about (Check before asking, in [`bots.md`](bots.md)). Anything else stops the server.
- `EMBED_SIGNING_KEY`: optional; at least 32 random characters that sign the links review cards frame
  (`/embed/...?token=`). Unset, the key is derived from the read-only role's password. Set or change it to
  end every link handed out before; cards mint new ones.
- `HOST_MONITORING_ORDER`: optional; comma-separated host names to list first on Host monitoring
  (`/resources`), in that order (for example `host-a,host-b,host-c`). Remaining hosts follow by
  name. Unset, all hosts are listed by name.
- `RUNTIME_IMAGE_PUBLISHERS`: optional (V2); comma-separated permanent hosts that may publish
  runtime images (`intelligence runtime-image publish`, Runtime image (V2)). Unset, none may.
- `RUN_CHECKPOINTS_S3_ENDPOINT`, `RUN_CHECKPOINTS_S3_BUCKET`, `RUN_CHECKPOINTS_S3_ACCESS_KEY_ID`,
  `RUN_CHECKPOINTS_S3_SECRET_ACCESS_KEY` and optionally `RUN_CHECKPOINTS_S3_REGION` (default the
  endpoint's first label): optional (V2); the S3-compatible bucket V2 run checkpoints go to, through
  presigned URLs only (Run containers (V2)). Unset, the checkpoint routes answer 503.
- `BROKER_SOCKET`: optional (V2); the secret broker's Unix socket, for run containers' GitHub read
  tokens (`POST /api/v2/run-credentials/git-credential`). Unset, that route answers 503.
- `ASSEMBLYAI_API_KEY`: optional; turns on dictation everywhere a task or agent work starts (the
  pages `/dictation.js` lists). Unset, there is none.
- `DICTATION_KEYTERMS`: optional; comma-separated extra words (host names, people, products) for
  dictation to recognise, added after the built-in list (at most 100 terms, each up to 50
  characters). Unset, the built-in list only.
- `GOOGLE_OAUTH_CLIENT_JSON` and `CONNECTIONS_KEY`: optional, together; turn on email triggers. The
  first is a Google OAuth client's JSON (raw or base64), Desktop ("installed") or web (with
  `<PUBLIC_URL>/gmail/callback` as a redirect URI), with the Gmail API enabled. The second is 32
  random bytes in base64 (`openssl rand -base64 32`); it seals each mailbox's token, so changing
  it means connecting again.
- `EMAIL_POLL_INTERVAL`: optional Go duration, default `1s`, minimum `1s`. Idle reads use
  only Gmail history (2 quota units/tick). Full message fetches and backfills are paced at
  50 units/second per mailbox. Backfill reads one preview message per poll, after new arrivals.
  Four workers keep a slow mailbox from blocking all reads.
  Retry deadlines and exponential backoff (1–64s plus jitter, or a longer `Retry-After`)
  are stored in `gmail_connections`, shared across server instances and restarts.
- `PUBLIC_URL`: optional; the server's origin, for Google's redirect. Default each request's.
- `OUTLINER_URL`: optional, not secret; the Outliner's origin, exactly `https://host[:port]` with no
  path or closing slash, which shows its proposals as cards in Bots (The Outliner's proposal card).
  Empty by default: no cards. It must be on the same site as `PUBLIC_URL` (or the card's sign-in does not
  hold) but not the same origin, and the Outliner must allow `PUBLIC_URL`'s origin to frame it. The
  server does not start with another form of address. Pages already open show cards once reloaded.
- `PDW_REVIEW_ORIGIN`: optional, not secret; PDW's origin, exactly `https://host[:port]`. It shows PDW's
  own review app in the Bots chat of `PDW_INTELLIGENCE_ACCOUNT`, which it needs, and gives every page a strict
  script policy (`docs/bots.md`, PDW's review app). PDW must have the other end: `PDW_REVIEW_PAGE_ORIGIN`, the
  origin people open Intelligence at, and `PDW_REVIEW_PAGE_REDIRECT_URI`, that origin with
  `/app-signin/pdw`. An Android app too old to keep the sign-in in its window says to update. Unset, chats
  have only links. The server does not start with another form of address.
- `VAPID_PUBLIC_KEY`, `VAPID_PRIVATE_KEY` and `VAPID_SUBJECT`: optional, together; turn on native
  Web Push notifications for the installable PWA (Android Chrome "Add to Home screen" / "Install
  app"). Generate a fresh key pair with `intelligence vapid-keys -subject mailto:you@example.com`
  (or an `https://` URI). The public key is a 65-byte uncompressed P-256 point in unpadded
  base64url and the private key is its 32-byte scalar in unpadded base64url. Unset, the app still
  installs as a standalone PWA and the notification controls on `/account` degrade cleanly.
  Subscriptions are stored in `push_subscriptions` with their endpoint and keys sealed with
  AES-256-GCM (derived from `VAPID_PRIVATE_KEY`), so `/api/sql` can inspect subscribed devices
  (`id`, `endpoint_host`, `user_agent`, `created_at`, `last_sent_at`, `last_error`) without
  exposing push endpoints or keys. `last_error` and the server's log keep only what went wrong with a
  failed push, without the address it was sent to. Changing `VAPID_PRIVATE_KEY` invalidates every stored
  subscription (existing rows can no longer be unsealed and the push service rejects the old key),
  so devices must re-enable notifications on `/account`. Subscriptions that return 404 or 410 from
  the push service are removed automatically.
- `INTELLIGENCE_SECRETS_KEY`: optional; 32 random bytes in base64 (`openssl rand -base64 32`).
  Seals the temporary secrets Zach gives workflow runs on their asks (Temporary secrets, above).
  Unset, asks say secret storage is not configured and storing returns 503. Changing it makes
  stored secrets unreadable; they expire within 7 days anyway. It also seals the subscription
  broker's logins (unset, the broker is off); changing it means enrolling them again.
- `BROKER_ANTIGRAVITY_CLIENT_ID`, `BROKER_ANTIGRAVITY_CLIENT_SECRET`: the `agy` CLI's Google OAuth
  client, which the subscription broker refreshes its Antigravity login with; unset, the server
  refuses to enroll one, and one enrolled before shows as failing. `BROKER_CLAUDE_TOKEN_URL`, `BROKER_CLAUDE_CLIENT_ID`,
  `BROKER_CODEX_TOKEN_URL`, `BROKER_CODEX_CLIENT_ID` and `BROKER_GOOGLE_TOKEN_URL` override the
  CLIs' own token endpoints and client IDs, which are the defaults.
- `WORKFLOW_QUEUE_CPU_PCT`, `WORKFLOW_QUEUE_MEM_PCT`, `WORKFLOW_QUEUE_MEM_PEAK_PCT`,
  `WORKFLOW_QUEUE_LOAD_PER_CPU`: optional; when a host is near capacity, so a new workflow run
  queues (The run queue, above). Defaults 85, 80, 95 and 1.5; `0` or `off` turns one off.
  `WORKFLOW_QUEUE_MEM_PEAKS`: how many memory peaks of the runs going the host keeps room for
  beside a new run's own; default 1. `WORKFLOW_QUEUE_MIN_DISK_FREE`: minimum free disk space on a
  host's freshest root filesystem or capacity `DiskOf` reading before new runs queue (a size such as
  `10GiB`, `20GB` or `512MiB`, all binary units so `20GB` is 20 GiB; default `10GiB`; `0` or `off` turns it off).
  `WORKFLOW_QUEUE_REPLACE_AFTER`: how long a run waits queued on
  a host it may have been meant for before the queue re-places it, once, on another eligible host
  with room (a Go duration; default `30m`; `0` or `off` turns it off).
  `WORKFLOW_QUEUE_HEAVY_START_CHECKS`: `on` (or `1`) holds heavy runs that come together to three
  more checks (Many runs at once, above); default `off` (or `0`), which only logs what they would
  have held.
  `WORKFLOW_QUEUE_DYNAMIC_ADMISSION`: `on` (or `1`) lets the dynamic check decide whether a host has
  room (Room by what the host reports, above); default `off` (or `0`), which only records in
  `admission_checks` what it would say. It changes no host's overrides.

The version is stamped at build (`-X main.buildCommit`, from Coolify's `SOURCE_COMMIT` build
argument); else `SOURCE_COMMIT` at run time, else Go's VCS stamp, else `dev`.

Host (in `~/.config/intelligence/host.env`):

- `HOST_SERVER`: the server's base URL.
- `HOST_KEY_FILE`: optional; where the host keeps its key; default `~/.config/intelligence/host.key`.
  With none there, the host joins an account (above).
- `HOST_NAME`: optional; default the lowercased hostname (on a Mac often `name.local`: set it to
  choose the name).
- `HOST_INTERVAL`: optional time between re-reads of the daemon's status (reported when it
  changes); default `15s`.
- `HOST_PASEO_HOME`: optional Paseo home; default `~/.paseo`.
- `HOST_AUTOUPDATE`: `off` keeps the installed binary; default on.
- `HOST_PROBE_SOCKET`: the eBPF probe's socket; default `/run/intelligence/probe.sock`; `off` for none.
- `HOST_POOL`: the pool the host's capacity frame places it in (lowercase letters, digits and
  `. _ - /`); default `default`.
- `HOST_LABELS`: its placement labels, `key=value,key=value` (keys as pools); default none.
- `HOST_RUN_SLOTS`: how many runs it takes at once, for V2's scheduler (`hosts.run_slots`); default
  none (`0`). V1's queue uses `maxConcurrentRuns` of `hosts.limits` instead.
- `HOST_BROKER_SECRETS_DIR`: a devbox's RAM-only directory for leased credentials; default
  `/run/devbox-secrets`; `off` for none. The host syncs leases only when it exists (Subscription
  broker, above).
- `HOST_DEVBOX_WIPE`: `on` lets the server's `devbox_header_wipe` command destroy the host's LUKS
  header at teardown (`devbox-wipe header --live`, through passwordless sudo); default off, and a
  host without it refuses the command. Only devbox provisioning writes it.
- `HOST_AGENT_PROXY`: an HTTP CONNECT proxy, `http://<host>:<port>` (no credentials or path), that
  every agent the host starts reaches its provider through; default none. Only devbox provisioning
  writes it (from the server's `DEVBOXES_AGENT_PROXY_URL`). The host client adds `HTTPS_PROXY`,
  `HTTP_PROXY`, `grpc_proxy` (and their lowercase forms), `NODE_USE_ENV_PROXY=1` and `NO_PROXY` to
  each agent's Paseo env (its `launchEnv`, so a resumed agent keeps them). The box's own services (git, Docker, apt, uv) never get them. `NO_PROXY` sends
  what an agent's tools fetch directly: loopback (agy's language server), link-local, the tailnet,
  this server, git hosts, package registries and toolchains, Docker, apt and Hetzner
  (`hostclient.AgentProxyEnv`). The proxy refuses any other host, so an agent's `curl` to a site off
  both lists fails.
- `HOST_AGENT_NO_PROXY`: extra hosts (comma-separated names, addresses or CIDR ranges) those agents
  reach directly; from the server's `DEVBOXES_AGENT_NO_PROXY` and its PDW's host
  (`DEVBOXES_PDW_URL`, else `PDW_URL`), which the proxy refuses. On a host enrolled by hand that
  sets `HOST_AGENT_PROXY`, add PDW's host here too, or its agents' `pdw` gets `CONNECT Forbidden`.
- `HOST_GATEWAY_URL`: gateway mode, the V2 canary on a V1 host (`deploy/gateway/README.md`, Canary
  on a V1 host): the agent API gateway's HTTP port, `https://<gateway>:<port>`; default none (off).
  The host client then mints a host-scoped gateway token with its key (`POST
  /api/v2/hosts/gateway-tokens`), keeps it in memory only and mints a new one once it is past half
  its life (a day at most), and serves a relay on loopback that adds it: a `CONNECT` goes on to the
  gateway's CONNECT port with the token as `Proxy-Authorization`, and a request for a path (the
  gateway's `/anthropic/` route) goes to the gateway with the token as its bearer, streamed back as
  it comes. Every agent it starts gets the relay as its proxy (in place of `HOST_AGENT_PROXY`, the
  same variables and `NO_PROXY`), `ANTHROPIC_BASE_URL=http://<relay>/anthropic` and
  `ANTHROPIC_AUTH_TOKEN=intelligence-gateway-relay` (a placeholder: the relay replaces it), so no
  agent's env, and nothing on disk, holds the token, and an agent that outlives a token keeps
  working. Claude Code then runs as an API-key user (no claude.ai connectors or org skills) on
  whichever broker login the gateway picks. The usage meters use the relay as their proxy.
  The sub-agents a run's orchestrator starts with `paseo run` never pass through the host client,
  so it also keeps a note for the provider wrapper (`~/.config/intelligence/run-agents.json`,
  rewritten every 5 seconds, no token in it): the Paseo workspaces that hold a run's agents (those
  labelled `intelligence.run`, and every agent started from one, by `paseo.parent-agent-id`) and the
  relay's env, with the bots' workspaces and providers (Gateway attribution on Paseo).
  `intelligence sandbox exec` gives an agent whose `PASEO_WORKSPACE_ID` is listed that env, with no
  other credential variable, and Codex, when `HOST_GATEWAY_PROVIDERS` has `codex`, a
  `model_provider` on the gateway's `/openai/backend-api/codex` route through the relay (its
  `env_key` holds the placeholder). Every other agent (Zach's own and a schedule's), a run's agy, a
  run's agent whose provider the host token does not allow, and one whose note is over 2 minutes
  old or whose relay does not answer go through the host's client gateway when it is set up
  (Direct clients through the gateway, Paseo agents); without one they start as before (the run's
  agent with the relay's env, on the host's own login) and the wrapper says why on stderr. One
  bound to a leased login is left as it is. It
  routes only the providers whose Paseo command is the wrapper (`agents.providers.<name>.command`
  in Paseo's `config.json`: `["/path/to/intelligence", "sandbox", "exec", "--", "<cli>", <its
  subcommand, if Paseo adds one: "acp" for agy>]`, as `deploy/gateway/README.md` says). A relay that cannot listen stops
  the host client. The relay lives in the host client's process, so whenever that restarts (a
  self-update after each server deploy, unless `HOST_AUTOUPDATE=off`; a crash; a manual restart)
  the agents' streams and tunnels through it are cut and their requests are refused until it is
  back, a few seconds later.
- `HOST_GATEWAY_PROXY`: the gateway's CONNECT port, `<host>:<port>`; default `HOST_GATEWAY_URL`'s
  host, port 3128.
- `HOST_GATEWAY_RELAY`: the relay's loopback address and port; default `127.0.0.1:13128`. It is kept
  in agents' env, so change it only with no agent started in gateway mode left.
- `HOST_GATEWAY_PROVIDERS`: the providers the host token allows on the gateway's routes,
  comma-separated; default `claude`; a host routing its agents through the gateway sets
  `claude,codex`. Leave out `antigravity`: a token that allows it has the CONNECT port intercept
  TLS for Google's hosts, which no agent on the relay trusts. A run's agy goes through the client
  gateway instead (`intelligence client install --gateway-ca`), which has the gateway CA and agy's
  overlay. The CONNECT port tunnels every provider's traffic whatever this says.
- `HOST_GATEWAY_BUDGET_USD`, `HOST_GATEWAY_CAP_TOKENS`: each host token's budget and token cap
  (Run credentials, above); default none and the server's default cap. They bound each minted
  token (each bot turn's too), not the host: a token is renewed past half its life (12 hours) and,
  since it is kept only in memory, minted anew on every start of the host client (a restart, a crash, a self-update), and
  each new token starts with the whole budget and cap again.
- `HOST_GATEWAY_AGENTS`: `off` starts new agents as without gateway mode (`HOST_AGENT_PROXY`, the
  leased logins) while the relay keeps serving the agents already pointed at it; default `on`.
- `HOST_GATEWAY_BOT_PDW`: the Paseo bots whose PDW calls carry their own principal (Bots, PDW
  identity on Paseo, in `docs/bots.md`): `off` (default), `on` for every bot, or bot ids separated by commas.
  Linux only. It needs the gateway's secret broker with its pdw engine, and PDW's issuer allowed to
  assert each `bot:<slug>`.
- `HOST_RUNNER`: `on` lets this host run V2 run containers (Run containers (V2), above: the
  `run_container_*` commands); default `off`, and the host refuses them. It needs Docker and nft,
  and a Docker login that can pull the private runtime image (`deploy/runtime/registry-login`).
  `intelligence shell --local` needs the same `HOST_RUNNER_` settings. What its own environment lacks it reads from
  `~/.config/intelligence/host.env` and then `runner.env`, which wins: keep them in one of those two, not only in the
  host client's service.
- `HOST_BOX_PHONE_NODE`: optional, with `HOST_RUNNER`; the stable Tailscale node ID of the one phone that may follow the
  agents of this host's personal boxes, read-only, on port 6768 (Following agents on a phone in
  `docs/runtime-and-security.md`); default none, and nothing listens.
- `HOST_RUNNER_GATEWAY_URL`: required with `HOST_RUNNER`; the gateway's provider routes as run
  containers reach them, `https://<gateway>:<port>` (their `INTELLIGENCE_GATEWAY_URL`).
- `HOST_RUNNER_GATEWAY_ADDRS`: required with `HOST_RUNNER`; the gateway's addresses,
  comma-separated: the only ones a run network may reach (ports 8443 and 3128). A run network
  resolves no names, so the host names in `HOST_RUNNER_GATEWAY_URL` and `HOST_RUNNER_GATEWAY_PROXY`
  go into each run container's `/etc/hosts` (`--add-host`) at the first of these (IPv4 first), and,
  with a proxy, its `NO_PROXY` adds the gateway's host, so the CLIs reach the provider routes
  directly and not through the CONNECT port (which refuses the gateway's own tailnet address).
- `HOST_RUNNER_GATEWAY_PROXY`: the gateway's CONNECT port as containers reach it, `<host>:<port>`;
  default `HOST_RUNNER_GATEWAY_URL`'s host, port 3128.
- `HOST_RUNNER_NFT`: the nft command with any prefix that gives it `CAP_NET_ADMIN`, such as
  `sudo -n nft`; default `nft`.
- `HOST_RUNNER_STATE_DIR`: each run's directory (`run.json`, `io/`, `work/`); default
  `~/.local/state/intelligence-runs`. Keep it short: a run's sockets live under it.
- `HOST_RUNNER_BINARY`: the `intelligence` binary run containers mount read-only; default this one.
- `HOST_RUNNER_GIT_NAME`, `HOST_RUNNER_GIT_EMAIL`: optional; the committer run containers' git uses.
  Either one left unset is the service identity's (`Intelligence Runner`,
  `noreply@example.com`), never the host's own git config.
- `HOST_RUNNER_TOOLS_DIR`: optional; an absolute directory of tools the runtime image does not bake
  (`pdw` in its `bin/`), mounted read-only in every run container at `/opt/intelligence/tools`
  (Run containers (V2), Tools and PDW); unset mounts none.
- `HOST_RUNNER_SAVED_COPIES`: `off` has every V2 run download its repository; default `on`, and the
  host keeps a copy of each to start runs from (Saved copies of repositories (V2)).
- `HOST_RUNNER_SAVED_SETUPS`: `off` has every V2 run set its repository up from nothing; default `on`, and
  the host keeps what each setup made for the next run (Saved setups (V2)). `HOST_RUNNER_SAVED_COPIES=off`
  turns this off too.
- `HOST_RUNNER_TRANSCRIPTS_DIR`: where the agents' session files are copied out of run containers
  (Run containers (V2), Agent transcripts), an absolute path; default `HOME`, so they land among the
  host's own `~/.claude/projects` and `~/.codex/sessions`; `off` copies none. Burst devboxes' session
  files are collected into it too (`deploy/devbox/README.md`, Session relay).

Hosts were called dev boxes until migration `0011`. A host installed then runs the new binary when
it updates itself, from its old unit, and keeps working: `intelligence devbox` is `intelligence host`,
each `HOST_` variable may still be set by its `DEVBOX_` name (on the server, `DEVBOX_BINARIES` too),
`~/.config/intelligence/devbox.key` is used while there is no `host.key`, and the server still serves
updates at `/api/devbox/binary/{os}/{arch}` and sends `/devboxes/...` pages to `/hosts/...`.
Running `deploy/install-host` again moves the host to the new names (env file, key and unit).

Probe (in `/etc/intelligence/probe.env`, written by `deploy/install-probe`):

- `PROBE_SERVER`: the server's base URL, to follow its version.
- `PROBE_USER`: the host user, the only one who may read the socket.
- `PROBE_SOCKET`: optional; default `/run/intelligence/probe.sock`.
- `PROBE_AUTOUPDATE`: `off` keeps the installed binary; default on.

## Deploy

- **Repository setup and secrets.** Deploy the secret broker before pushing the server to `main`.
  Check that the broker's `/healthz` answers and `POST /v1/github/access` no longer returns 404.
  Older brokers lack the GitHub access check and the restrictions that keep repository requests
  limited to static proxy secrets.
- Server: Coolify builds the `Dockerfile` (with the commit as `SOURCE_COMMIT`) and redeploys on
  every push to `main`. The build type-checks, checks the bundles and compiles the release binaries,
  and runs no tests; it reuses the Go build cache of earlier builds (cold again after the
  builder cache is pruned; a `go.mod` change downloads the modules again). One server at a time leads
  (`internal/lead`, a Postgres advisory lock): it does all background work, and answers 200 to
  `GET /readyz`. A server that starts beside another stands by until that one stops. On SIGTERM the
  old one ends its background work (up to 6 seconds, for a devbox being provisioned to be handed over),
  lets the next one lead, and answers until the proxy in front has moved over. Then it ends its
  long-lived streams (browsers' event streams, hosts' WebSocket streams; `internal/streams`), which
  reconnect to the new one, and waits only for ordinary requests. With no other server waiting it
  stops in about a second. The app has no public domain: it is reached through a loopback port on
  the machine it runs on, which `tailscale serve` publishes over HTTPS to the tailnet only. That
  machine's details are kept outside this repo.
- Proxy: `deploy/proxy` is the small HAProxy between `tailscale serve` and the server, which makes a
  deploy a swap of two running servers. It is a resource of its own that server deploys leave alone.
  `deploy/proxy/README.md` has how a deploy goes, the container settings it needs, and what callers
  get when no server is ready. Without it, and with the server's own port published, a deploy stops the
  old server and then starts the new one.
- Agent API gateway: `intelligence gateway` runs from the same image as a separate Coolify
  resource, pinned to a `gateway-v<N>` tag that moves only when the gateway changes, so a server
  deploy never restarts it. It answers `GET /healthz` (200, `ok <version>`) and serves the provider
  proxies (Agent API gateway, above) on its HTTP port and the CONNECT egress proxy on its proxy
  port (without a database it accepts there and closes at once), and on SIGTERM stops accepting,
  waits for requests and tunnels in flight, and exits (1 if the drain timeout cut any). It needs the server's
  `DATABASE_URL` and `INTELLIGENCE_SECRETS_KEY`; without `DATABASE_URL` it serves `/healthz` only.
  Flags, each falling back to its environment variable:

  | Flag | Environment | Default | What it is |
  | --- | --- | --- | --- |
  | `-http-addr` | `INTELLIGENCE_GATEWAY_HTTP_ADDR` | `:8443` | HTTP listen address (`tailscale serve` terminates TLS in front) |
  | `-proxy-addr` | `INTELLIGENCE_GATEWAY_PROXY_ADDR` | `:3128` | CONNECT proxy listen address (a tailnet TCP forward with the PROXY protocol in front) |
  | `-drain-timeout` | `INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT` | `45m` | How long SIGTERM waits for requests in flight |
  | `-tailscale-socket` | `INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET` | `/var/run/tailscale/tailscaled.sock` | tailscaled's local API, for WhoIs |
  | `-trust-forwarded` | `INTELLIGENCE_GATEWAY_TRUST_FORWARDED` | `true` | On loopback connections (`tailscale serve`), the caller is the last `X-Forwarded-For` entry, or on the proxy port the PROXY protocol header's source |
  | `-connect-deny` | `INTELLIGENCE_GATEWAY_CONNECT_DENY` | empty | Comma-separated host names (each with its subdomains), IPs and CIDR prefixes the CONNECT proxy refuses |
  | `-spool-dir` | `INTELLIGENCE_GATEWAY_SPOOL_DIR` | the temp dir's `intelligence-gateway-spool` | Where request records and unwritten egress counts wait while the database is unreachable; mount a volume to keep them across restarts |
  | `-spool-max-bytes` | `INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES` | `67108864` (64 MiB) | The spool's bound |
  | `-ca` | `INTELLIGENCE_GATEWAY_CA` | empty | Path to a PEM file with the interception CA's certificate and private key; empty intercepts nothing |
  | `-websockets` | `INTELLIGENCE_GATEWAY_WEBSOCKETS` | `false` | Relay Codex's Responses over WebSocket; off, upgrades are refused with 403 |
  | none | `INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY` | empty (off) | The T3 Code hub's management key (`openssl rand -hex 32`); with it, `/v0/management/` serves the broker logins' limits (Agent API gateway, above) |
  | none | `INTELLIGENCE_GATEWAY_HUB_ACCOUNT` | empty | The username whose broker logins the hub serves; needed with the key |

  The CA file is never in Git: the gateway reads it once at start (a missing, unparsable, non-CA
  or mismatched file stops it) and never writes it or its key anywhere. Run tokens are opaque and looked up by hash, so there is no signing key to configure.
  `deploy/gateway/README.md` has the resource's settings, ports, tailnet and release steps.
- Host: once per host, run `curl -fsSL <server>/install-host | bash` (no repository checkout or Go
  needed: it downloads the host binary from `/api/host/binary/{os}/{arch}`, verifies its SHA-256
  checksum, and installs the service). From a checkout of `main`, `HOST_SERVER=<server>
  deploy/install-host` still works too (building from source when Go is installed, or downloading
  from the server otherwise). It prints the host's code: enter it on the server's `/account` page.
  After that the host updates itself. Running it again updates and restarts the client and keeps
  `host.env` and the key.
  - Linux: a systemd user service, `intelligence-host`. Logs: `journalctl --user -u intelligence-host`.
  - macOS: a launchd user agent, `~/Library/LaunchAgents/intelligence-host.plist` (label
    `intelligence-host`), started at login and restarted when it exits. Logs:
    `~/Library/Logs/intelligence-host.log`; a code printed later: `grep 'enter the code'` in that
    file. Status: `launchctl print gui/$(id -u)/intelligence-host`. launchd gives agents a bare
    `PATH`, so the agent gets the installing shell's `PATH` (with `~/.local/bin` and Homebrew's `bin`
    in front): run the script from a shell that finds `paseo` and the agents' CLIs, and again after
    that changes. The agent reads `host.env` when it starts. To remove it: `launchctl bootout
    gui/$(id -u)/intelligence-host` and delete the plist. A Mac reports the host's own numbers
    (below) but not each agent's processes, CPU or OOM kills: those read `/proc` and the eBPF probe.
- eBPF probe: once per Linux host, after the host client, run `deploy/install-probe` (it needs
  sudo). After that the probe updates itself. Logs: `journalctl -u intelligence-probe`.
- Burst devboxes (on-demand Hetzner auction servers): `deploy/devbox` builds the devbox rootfs
  image (a versioned `.tar.zst` with a sha256 manifest, ready for object storage), the Rescue
  installer (LUKS2 over NVMe RAID0, unlocked over dropbear SSH with a key that is never on disk) and
  the teardown wipe with its verification, and `bucket` sets up the private Object Storage bucket
  for the image. `internal/devbox/hetzner_robot.go` is the Robot provider for the devboxes Hetzner
  account (quote, order, Rescue LUKS2 install from a presigned image URL, RAM-only key unlock,
  verified wipe, cancellation now). Its credentials come only from the environment.
  Sold listings and 412 refusals share a limit of three replacements per approval. Both order
  outcomes put the listing on a 24-hour cooldown in `devbox_listing_refusals`. Only 412s count
  toward a pause in automatic proposals. The server verifies its lease before each order POST.
  A box that a person approved and that nobody would sell (refused or sold out, `devbox_instances.not_sold_at`) is
  ordered again by itself for three hours after the approval: 15 minutes later, then 30, then each hour, one listing at
  a time (Robot takes 20 orders a day), within the same price, spend cap and times and the limits as they are then. Each
  try is a box of its own; the last one is the proposal's (`internal/devbox/order_again.go`). Hetzner refuses every listing
  while the account has as many servers as it may have, and for up to about an hour after one is canceled. The box says on
  `/hosts` until when, with **Stop ordering** (`POST /api/devboxes/{id}/end`); another box that a person approves later takes its place.
  The first recorded placement (`order_placed_at`) ends earlier pauses. A failed provision
  sends a notice only if its pause is still current. A clean shutdown before the first POST lets
  the next process start the order. Shutdown between unsuccessful attempts ends provisioning
  with zero accrued cost. If Robot may have accepted an order but returned no usable transaction
  ID, the box keeps its estimated cost and fails without retrying. Check Robot before ordering
  again. With a recorded ID, the next process resumes the same order.
  Each box joins the tailnet (`DEVBOXES_TAILSCALE_AUTH_KEY`) and Intelligence as a host
  (`DEVBOXES_SERVER_URL`) on its first boot. With `DEVBOXES_AGENT_PROXY_URL` (an HTTP CONNECT
  proxy on the tailnet, on a US network) its agents reach Claude, OpenAI and Google through it
  (`HOST_AGENT_PROXY`, above), so the plans see one US network rather than a European datacenter;
  `DEVBOXES_AGENT_NO_PROXY` adds hosts they reach directly, as does PDW's host
  (`DEVBOXES_PDW_URL`, else `PDW_URL`) on its own. With `DEVBOXES_PDW_ISSUER_TOKEN` (a PDW
  delegated issuer; it needs `INTELLIGENCE_SECRETS_KEY`) each box's `pdw` reads PDW through this
  server (Subscription broker's PDW access, above). With
  `DEVBOXES_PDW_INGEST_SECRET` and `DEVBOXES_PDW_INGEST_ACCOUNT` each box sends its agent sessions to
  PDW while it lives, and the last of them before its disk is wiped. Without that key it sends them,
  just so, to the server with its own host key, and a permanent host with `HOST_RUNNER=on` collects them for its
  own PDW uploader (`INTELLIGENCE_SECRETS_KEY` seals them on the way; `deploy/devbox/README.md`,
  Session relay). Every box of an account also presents
  one synthetic device to each provider (`settings`, scope `devbox`, key `device_ids`: Claude's `machineID` and `userID`,
  Codex's and agy's `installation_id`, written into the box before its first boot), not a new
  machine per box. Boxes are named `<prefix>-YYYYMMDD-<6 hex>`;
  `DEVBOXES_NAME_PREFIX` sets the prefix (default `devbox`, for example `zrl-devbox`), and in a
  shared account (`DEVBOXES_SHARED_ACCOUNT=1`) the orphan sweep touches only servers named with it,
  with one exception: an unnamed server that one of this install's own orders delivered after its
  box was given up on, until the sweep has cancelled it (`devbox_instances.order_adopted_at`).
  `deploy/devbox/README.md` has the details. Only work listed as needing no login goes to a
  box by itself (Burst devboxes and logins, above). Placement never re-homes, auto-places or starts an
  unlaunched run on a devbox whose remaining lifetime (`hard_expires_at` minus its provider's wipe
  budget and, where boxes upload their sessions, 15 minutes for the last upload) is shorter than the
  workflow's typical run duration (the p75 of that workflow's succeeded
  runs over the last 30 days, with a 2-hour floor), preferring newer boxes with more time left. When
  a devbox hits its hard-lifetime or spend cap with started V1 runs, the reconciler does not cancel
  them outright: it holds broker lease revocation and disk wiping while the box saves each run's
  branch, uncommitted work too, on the server within the wipe budget ([Moving a run off a burst devbox](architecture.md#moving-a-run-off-a-burst-devbox);
  nothing is pushed). Once it is saved, the run is re-queued on its home host (the
  permanent host it last came from, else its workflow's, else another, the first that has its project)
  keeping its step, worktree branch and any pending reply, with a `moved` event; the home host starts
  the new orchestrator at the saved step, in a worktree with that work, with handoff context. A save or
  a move that fails is tried again; when the wipe budget is over, the run is canceled, saying where its
  work is, before wiping proceeds. It is canceled at once, saying why too, when no permanent host has
  its project (Burst devboxes and logins, above). While a run on an active devbox is waiting on a human
  reply, both the ask card on `/workflow-runs/{id}` and the Needs you tray on `/workflows` show the
  devbox's teardown time so the deadline is visible. To try a box without waiting for queue
  pressure, click **Propose burst devbox** on `/hosts#devboxes` (or `POST /api/devbox/proposals`),
  with a short `reason` when nothing is waiting and no machine is full, and approve the proposal
  there; the box provisions on the server whether or not the page stays
  open. To end a box before its limits do, click **End machine** on its card (`POST
  /api/devboxes/{id}/end`, the owner's browser only): it takes nothing new, the started V1 runs on it
  go home as at a cap, with 15 minutes to save their work, and it is wiped and returned
  (`end_requested_at`, `delete_reason` `manual`). A container (V2) run cannot move: the box waits for
  it, at most until its own limits.

