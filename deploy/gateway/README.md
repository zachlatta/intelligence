# Agent API gateway deployment

`intelligence gateway` is the agent API gateway: the one place agents' model API traffic leaves
from, so every provider sees a single network. It is the same binary and the same image as the
server, run as a **separate Coolify resource** so the two deploy on their own schedules:

- The server redeploys on every push to `main`. A gateway restart would cut every agent turn
  streaming through it (a Claude turn can run 30 minutes or more), so a server deploy must never
  restart the gateway.
- A gateway bug must not take down the UI and workflow engine, nor the reverse.

It answers `GET /healthz` and serves the Anthropic and OpenAI (Codex) reverse proxies
(`/anthropic/*` and `/openai/*`, with run-token checks) and the secret-injection routes (`/pdw/`,
`/git/<owner>/<repo>`, `/secrets/<name>/`, also under the host names `pdw.internal`,
`git.internal` and `secrets.internal`, see
[Agent API gateway](../../docs/runtime-and-security.md#agent-api-gateway-v2)) on its HTTP port
and the CONNECT egress proxy (the same token, in `Proxy-Authorization`) on its proxy port,
and drains both on SIGTERM (WebSocket sessions included). Codex's Responses over WebSocket is
relayed only with `-websockets` (off by default). With `INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY`
it also serves T3 Code's CLIProxyAPI hub routes (`/v0/management/`) on the HTTP port, so T3 Code
shows the broker logins' pooled limits; the T3 Code host must be let through the ACL to 8443. The other providers come later, into this same
deployment.

## The Coolify resource

| Setting | Value |
| --- | --- |
| Source | This repository's `Dockerfile` (the server's image) |
| Git ref | Pinned to a `gateway-v<N>` tag, never `main`; auto-deploy on push off |
| Command | `gateway` (the image's entrypoint is `intelligence`) |
| Health check | `GET /healthz` on port 8443, expecting 200 |
| Stop grace period | Longer than the drain timeout: with the default 45 minutes, 46 minutes |
| Deploy | Start the new container before stopping the old, so both serve during the overlap |
| Tailnet name | Its own machine name, not the server's; the private infrastructure config names it |

### The pinned tag

The resource builds only the commit a `gateway-v<N>` tag names. A new tag is made only when the
gateway itself changes (`internal/gateway`, this directory, or what they depend on), so pushes to
`main` leave it alone. A published tag is never moved. To release a gateway change once it is on
`main`, CI has passed on it and the server that has it is live:

1. Publish an annotated `gateway-v<N+1>` tag at that landed commit from a workflow run: ask for its own
   approval with `intelligence workflow ask --tag`, then `intelligence workflow land --tag`
   (see [Release tags](../../docs/workflows.md#release-tags)). Branch approval covers only the branch.
   Publishing the tag leaves the running gateway unchanged.
   The run needs no commit of its own. From its worktree, one step of its workflow after the other:

   ```sh
   # The sign-off step: ask for the tag, and wait for its approval. On the run page, the approver
   # types "Publish gateway-v7" and presses Approve; without that text it is refused
   intelligence workflow ask --run <id> --note release.md --tag gateway-v7 --target <landed commit> \
     --reviewed-main <main's commit> --reviewed-live <live commit> --intervening <each commit of main after it>
   intelligence workflow next --run <id> --summary 'gateway-v7 approved'
   # The public repository check: there is no outgoing commit
   intelligence workflow next --run <id> --summary 'no outgoing commit; the target is on public main'
   # The land step: publish, then finish. There is no landing to report and no live check to record
   intelligence workflow land --run <id> --tag gateway-v7
   intelligence workflow next --run <id> --summary 'published gateway-v7'
   ```
2. Point the resource's Git ref (or commit) at the new tag and deploy it.
3. Watch the old container drain: it logs `draining` at SIGTERM and `drained` when the last
   request in flight finishes.

To roll back, point the resource back at the previous tag and deploy again.

### Changes that need their own gateway release

A change to the gateway reaches traffic only when a new tag is released as above: a server deploy
from `main` never carries it, for V1 hosts in gateway mode and V2 runs alike, since both reach the
providers through this one resource. Until the release, the running gateway behaves as its tag did.

- **Prompt cache writes by lifetime.** The gateway records how much of a Claude response's cache write
  is kept for 5 minutes and how much for an hour (`cache_write_5m_tokens`, `cache_write_1h_tokens`).
  See Prompt cache lifetimes in [Agent API gateway](../../docs/runtime-and-security.md#agent-api-gateway-v2).
  Deploy the server first, since its migration adds the
  columns, then release as above. A gateway released before this leaves both 0; the sessions get
  their lifetimes either way.
- **Codex streams without an event-stream media type.** The gateway reads the usage of a
  successful `POST /backend-api/codex/responses` whose media type arrives as `text/plain` (gzip or
  not) or not at all as the event stream it is. A gateway released before this records such
  responses with no model and no tokens, so the usage views, budgets and login readings miss them.
  Release it as above; nothing else changes, and rows recorded before the release stay as they
  were (nothing rewrites them).
- **Antigravity's non-streaming generation.** The gateway forwards `POST /v1internal:generateContent`,
  which Antigravity's web search calls, and records its usage. A gateway released before this answers
  it 403, so the search fails. Release it as above; nothing else changes.
- **Antigravity's models and quota groups.** A 429 to an Antigravity generation holds only that
  model on the login, and its quota group only while the meter shows the group used up
  (`gateway_login_holds`, see Antigravity's models and quota groups in
  [Agent API gateway](../../docs/runtime-and-security.md#agent-api-gateway-v2)). Deploy the server
  first, since its migration adds the table and the view the gateway reads, then release as above. A
  gateway released before this ignores both and goes on cooling the whole login, which newer ones
  honour, so old and new may run together. A new gateway that meets a database without them serves
  every request, logs that the holds cannot be read or written, and holds no model or group. To roll
  back, point the resource at the previous tag; the holds left behind end by themselves and nothing
  else reads them but views. Leave the migration in place: the server before it works with it too.
- **Pushes of V2 runs.** The gateway takes what a V2 run pushes and keeps it for the merge queue
  ([Merging pushed branches](../../docs/workflows.md#merging-pushed-branches)); none of it goes on to GitHub.
  Release it after the server that has the tables, and after the secret broker of the same version: a
  merge's container gets its GitHub login from that one. Releasing it is what turns this on: runs
  started from then on are told to push, and those under way land as before. To roll back, point the resource at the
  previous tag: new runs land as before, a run that was told to push and has not cannot, and branches already pushed
  are in the database and are merged without the gateway's new part.
- **Runs' containers in one table.** The gateway writes a run's activity to `containers`, and a push finds the
  run's checks by `commands.run_id`. Release it only once the server whose migration adds both is live: on a
  database without them every push of a V2 run fails, and no run's activity is written. A gateway released
  before this works with the newer server too: it writes `gateway_run_activity`, which the stall watchdog also
  reads. So to roll back, point the resource at the previous tag.
- **Bot turns on requests.** The gateway writes `bot_id`, `bot_turn_id` and `routine_id` on
  `gateway_requests` from the token it verified. One released before that leaves them empty, and the
  database fills them from the request's `credential_id` (trigger `gateway_requests_bot_turn`), so no
  release is needed for `bot_llm_usage`.
- **Dead upstream connections.** The gateway drops an upstream connection that went silent within about
  30 seconds and opens a new one (Dead upstream connections in
  [Agent API gateway](../../docs/runtime-and-security.md#agent-api-gateway-v2)). A gateway released
  before this leaves requests hanging on it for 15 minutes or more. Release it as above; it needs no
  migration and no new setting, and rolls back to the previous tag.

### Ports and the tailnet

The gateway is reachable on the tailnet only, under its own machine name (a Tailscale node beside
the container, for example a sidecar sharing its network), never on a public address:

| Port | In the container | On the tailnet |
| --- | --- | --- |
| 8443 | Plain HTTP (`/healthz` and the provider proxies) | `tailscale serve --bg --https 8443 http://localhost:8443`: Tailscale terminates TLS |
| 3128 | The CONNECT proxy | `tailscale serve --bg --tcp 3128 --proxy-protocol 2 tcp://localhost:3128`: a TCP forward that names the caller in a PROXY protocol header |

A Tailscale ACL lets only tagged agent runners reach these two ports. Tailnet membership alone is
not trust: requests also carry a run token the gateway checks against the caller's tailnet host.
The TCP forward connects from localhost, so without `--proxy-protocol` the gateway cannot tell who
called and refuses every connection on 3128.

### `tailscale serve` in a sidecar container

When the tailnet node is a sidecar container beside the gateway (on a shared Docker network, so the
gateway's own deploys can overlap old and new containers) rather than `tailscale serve` on the
gateway's loopback, the forwarded connections come from the sidecar's address. Then:

- Name the sidecar in `INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS` (its container name on the shared
  network, or that network's range if nothing else on it is untrusted). Without it the gateway
  takes the sidecar itself as the caller, which WhoIs does not know, and refuses everything with
  401 (HTTP) or 407 (3128). Only these peers' headers are read; anyone else's are ignored.
- Forward 3128 with the PROXY protocol (`"ProxyProtocol": 2` on the TCP handler in the serve
  config, or `--proxy-protocol 2`). A trusted forwarder's connection with no header is refused.
- Share the sidecar's tailscaled socket with the gateway (its `TS_SOCKET` on a volume both mount)
  and point `INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET` at it: WhoIs is the sidecar's tailnet view.
  WhoIs needs only read access to the local API, which a non-root client has.

### Graceful drain

On SIGTERM the gateway stops accepting on both ports, waits for requests in flight to finish, and
exits 0. CONNECT tunnels idle for 5 seconds are closed rather than waited for, so kept-alive
connections do not hold the drain. A request still open when the drain timeout passes is cut, and the gateway exits 1. The
timeout defaults to 45 minutes, the longest agent turn it must not cut; set it with
`-drain-timeout` or `INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT`. Docker sends SIGKILL when the stop grace
period ends, so that period must be longer than the drain timeout, or the drain is cut short.

## Configuration

Each flag falls back to its environment variable, then its default. Set them in Coolify.

| Flag | Environment | Default | What it is |
| --- | --- | --- | --- |
| `-http-addr` | `INTELLIGENCE_GATEWAY_HTTP_ADDR` | `:8443` | HTTP listen address |
| `-proxy-addr` | `INTELLIGENCE_GATEWAY_PROXY_ADDR` | `:3128` | Proxy listen address |
| `-drain-timeout` | `INTELLIGENCE_GATEWAY_DRAIN_TIMEOUT` | `45m` | How long SIGTERM waits for requests in flight |
| `-tailscale-socket` | `INTELLIGENCE_GATEWAY_TAILSCALE_SOCKET` | `/var/run/tailscale/tailscaled.sock` | tailscaled's local API, for WhoIs |
| `-trust-forwarded` | `INTELLIGENCE_GATEWAY_TRUST_FORWARDED` | `true` | On loopback connections, the caller is the last `X-Forwarded-For` entry (HTTP) or the PROXY protocol header's source (3128) |
| `-connect-deny` | `INTELLIGENCE_GATEWAY_CONNECT_DENY` | empty | Host names (with subdomains), IPs and CIDRs the CONNECT proxy refuses, comma-separated |
| `-git-dir` | `INTELLIGENCE_GATEWAY_GIT_DIR` | the temp dir's `intelligence-gateway-git` | The private Git server's cache: the history of the branches that V2 runs push for. Nothing in it is needed after a restart; on a volume, the first push after one is quicker |
| `-spool-dir` | `INTELLIGENCE_GATEWAY_SPOOL_DIR` | the temp dir's `intelligence-gateway-spool` | Where request records and egress counts wait while the database is down |
| `-spool-max-bytes` | `INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES` | `67108864` | The spool's bound in bytes |
| `-ca` | `INTELLIGENCE_GATEWAY_CA` | empty | PEM file with the interception CA's certificate and key; empty intercepts nothing |
| `-broker-socket` | `INTELLIGENCE_GATEWAY_BROKER_SOCKET` | `/run/intelligence-secret-broker/broker.sock` | The secret broker's Unix socket, where the secret routes' values come from |
| `-trusted-forwarders` | `INTELLIGENCE_GATEWAY_TRUSTED_FORWARDERS` | empty | Besides loopback, the peers whose `X-Forwarded-For` (HTTP) and PROXY protocol header (3128) name the caller: comma-separated addresses, CIDRs and names (looked up every 30 s), for `tailscale serve` in a sidecar container |
| `-host-run-cap` | `INTELLIGENCE_GATEWAY_HOST_RUN_CAP` | a run's (8) | Requests in flight for a host-scoped token's host, which every agent on a V1 host in gateway mode shares |
| `-host-bucket-rate` | `INTELLIGENCE_GATEWAY_HOST_BUCKET_RATE` | a run's (2) | Requests a second on each login for a host-scoped token's host |
| `-websockets` | `INTELLIGENCE_GATEWAY_WEBSOCKETS` | `false` | Relay Codex's Responses over WebSocket; off, upgrades are refused with 403 |
| none | `INTELLIGENCE_GATEWAY_HUB_MANAGEMENT_KEY` | empty (off) | The T3 Code hub's management key, at least 32 characters (`openssl rand -hex 32`); set it as a Coolify secret, never in Git. Empty: `/v0/management/` is 404 |
| none | `INTELLIGENCE_GATEWAY_HUB_ACCOUNT` | empty | The username whose broker logins the hub lists and calls with; the gateway refuses to start with the key and no such account |

The secret routes need the secret broker's socket volume mounted at
`/run/intelligence-secret-broker` (deploy/secret-broker), in the group that may use it. Without
it, they answer 503; the provider proxies do not use it. Secret values stay in the gateway's
memory: nothing here writes one to disk, including the spool, which holds only counts.

The gateway also reads the server's `DATABASE_URL` (owner) and `INTELLIGENCE_SECRETS_KEY`, to check
run tokens, open the broker's sealed logins and write `gateway_requests` and `gateway_egress`. Without `DATABASE_URL` it
serves `/healthz` only. It needs tailscaled's socket mounted (the sidecar's) for WhoIs, and the
tailnet's `tailscale serve` in front, so the caller arrives on loopback in `X-Forwarded-For` (HTTP
port) or a PROXY protocol header (proxy port). Mount
a volume at the spool directory to keep spooled records across a restart.

`INTELLIGENCE_GATEWAY_CA` is the **path** inside the container to the gateway's CA certificate and
key (PEM, one file), which the CONNECT proxy uses to intercept TLS for antigravity's hard-coded
Google hosts (see [Agent API gateway](../../docs/runtime-and-security.md#agent-api-gateway-v2)).
Generate the CA outside this repository and mount it from
Coolify's secret storage; the CA, its key and its path's contents are never committed. The gateway
reads it once at start and refuses to start if it is missing, unparsable, not a CA or not matched by
its key; unset, it intercepts nothing. Only V2 run containers trust its certificate (never hosts).

There is no signing key for run tokens: they are opaque random values the gateway looks up by
hash in Postgres, so no `INTELLIGENCE_RUN_TOKEN_KEY` exists to set or leak.

## Canary on a V1 host

The first traffic is one V1 host's agents (V2 roadmap T1.7), in **gateway mode**
(`HOST_GATEWAY_URL` and the other `HOST_GATEWAY_` variables in
[Configuration](../../docs/configuration-and-deploy.md#configuration)). The host client mints a
host-scoped gateway token with its own key, keeps it in memory, and serves a loopback relay that
adds it. New agents on the host get the relay as their
CONNECT proxy and as Claude Code's `ANTHROPIC_BASE_URL` (`/anthropic`), with a placeholder
credential, so providers see the gateway's network and Claude turns use the broker's logins
through the gateway. Every other host is unchanged: gateway mode is off unless its variable is set.

What the gateway needs first:

- The deployment above at a tag with the gateway's routes, `DATABASE_URL` (owner) and
  `INTELLIGENCE_SECRETS_KEY` (the server's), the tailscaled socket and, for a sidecar, the trusted
  forwarder and PROXY protocol (above). Raise `-host-run-cap` (and `-host-bucket-rate`) to what the
  host runs at once: all its agents share the host token's 8 slots otherwise.
- The tailnet policy lets the canary host reach the gateway's ports 8443 and 3128.
- `INTELLIGENCE_GATEWAY_CA` may stay set: a token that does not allow `antigravity` (the host
  default allows only `claude`) is never intercepted, so the host need not trust the CA, and must not.

Cut over, in this order:

1. Add the `HOST_GATEWAY_` variables to the host's `host.env` (`HOST_GATEWAY_URL`, a budget and
   cap) and restart `intelligence-host`. The budget and cap bound each minted token, not the host:
   a new token, with the whole budget and cap again, is minted past half the old one's life and on
   every start of the host client, since the token is kept only in memory. Its log says
   `gateway mode: relay on …` and `gateway token: minted`. Agents started from now on use the
   gateway; agents already running keep their leased logins and the old proxy.
   A run's orchestrator starts most of its agents with `paseo run`, which the host client never
   sees, so make each provider's Paseo command the wrapper (`agents.providers.<name>.command` in
   the Paseo `config.json`) and restart the Paseo daemon once no agent is running: the wrapper
   points every agent in a run's workspace at the relay
   ([`HOST_GATEWAY_URL`](../../docs/configuration-and-deploy.md#configuration)). To
   route Codex's turns through the gateway's `/openai` route as well, add `codex` to
   `HOST_GATEWAY_PROVIDERS` (never `antigravity`). Every other Paseo agent (your own, a
   schedule's, a run's agy) goes through the host's client gateway token when `intelligence client
   install` (with `--gateway-ca`, for agy) set one up, and the host then stops reading, and
   alerting on, its own sign-ins for those providers; without one they are left alone. So for a
   host where everything uses the gateway: the client gateway installed with all three providers
   and the CA, `HOST_GATEWAY_PROVIDERS=claude,codex`, and all three providers' Paseo commands the
   wrapper.
   - Paseo replaces a provider's whole launch command with the override and adds nothing back
     for an ACP provider, so the override must keep its subcommand: Antigravity is
     `["/path/to/intelligence", "sandbox", "exec", "--", "agy", "acp"]`. Claude is
     `[..., "--", "claude"]` and Codex `[..., "--", "codex"]` (Paseo appends `app-server` itself).
   - Name the `intelligence` binary by its absolute path (`/path/to/intelligence`: where the host
     installed it): Paseo looks a bare name up on its own `PATH`, which on a macOS launchd daemon
     may not hold the user's bin directory, and a command it cannot find breaks every agent of
     that provider, interactive ones included.
   - After the restart, start one plain interactive Paseo agent of each wrapped provider (outside
     any run) and check that it starts and answers; restore the backed-up `config.json` if not.
2. Once the agents started before the cutover have ended, stop leasing the host Claude logins:
   `POST /api/broker/hosts` with the host's other providers only (record the current list first,
   from `broker_lease_hosts`). Its lease files are wiped on its next sync. Codex and agy keep
   their leases: on a V1 host they reach the gateway only through its CONNECT port.

**Host client restarts cut the canary's traffic.** The relay runs inside `intelligence host`.
Every restart of it closes the relay: a self-update (the host client re-executes itself after each
server deploy to `main`), a crash (systemd restarts it) or a manual restart. Claude streams in
progress, CONNECT tunnels (a `git push`, a long download) and requests made in the few seconds
until it is back all fail, where on V1 the agents talked to their proxy directly and a host client
restart never touched them. For a measured canary, either set `HOST_AUTOUPDATE=off` on the host for
the window (updating it once, by hand, at the start), or count the errors at each restart (the
host client's journal gives the times) apart from the gateway's own. Moving the relay into a
process of its own is the lasting fix.

Acceptance:

- **Egress IP.** From the host, `curl -x http://127.0.0.1:13128 https://<an IP-echo service>`
  prints the gateway's public address, not the host's.
- **Real turns.** `gateway_requests` has rows with the host's name, `provider = 'claude'`, status
  200 and token counts, and `gateway_egress` has the host's tunnels.
- **Added time to first byte.** Before step 2, send the same small request (`POST
  /v1/messages/count_tokens`) repeatedly through the relay and directly with the host's own leased
  token through its old proxy, and compare the p95 of `curl`'s `time_starttransfer`: the
  difference is the gateway's cost, and must be under 150 ms.
- **48 hours.** No run on the host fails because of the gateway: watch `gateway_requests` for
  `error_type` values that are the gateway's own (`intelligence_*` other than a provider's quota)
  and 5xx statuses, `gateway_health`, and the host's failed runs.

Rollback, newest step first:

- **Soft** (the gateway works, but the canary should stop): put the host's Claude logins back
  (`POST /api/broker/hosts` with the recorded provider list), wait for the lease files, then set
  `HOST_GATEWAY_AGENTS=off` and restart `intelligence-host`. New agents start as before, on the
  leases and `HOST_AGENT_PROXY`, while the relay keeps serving the agents already pointed at it.
  Remove the `HOST_GATEWAY_` variables once those have ended.
- **Hard** (the gateway is failing): put the leases back as above, remove every `HOST_GATEWAY_`
  variable and restart `intelligence-host`. Agents started in gateway mode lose their way to their
  providers (the relay is gone) and must be restarted; new ones start as before.
- Neither revokes the host's gateway tokens: they end at their expiry (a day at most), and work only
  from that host.
