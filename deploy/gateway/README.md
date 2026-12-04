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
`git.internal` and `secrets.internal`; the main README's Agent API gateway section) on its HTTP
port and the CONNECT egress proxy (the same token, in `Proxy-Authorization`) on its proxy port,
and drains both on SIGTERM (WebSocket sessions included). Codex's Responses over WebSocket is
relayed only with `-websockets` (off by default). The other providers come later, into this same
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

The resource builds only the commit a `gateway-v<N>` tag names. The tag moves only when the
gateway itself changes (`internal/gateway`, this directory, or what they depend on), so pushes to
`main` leave it alone. To release a gateway change once it is on `main`:

1. Tag the commit: `git tag gateway-v<N+1> <commit>` and push the tag.
2. Point the resource's Git ref (or commit) at the new tag and deploy it.
3. Watch the old container drain: it logs `draining` at SIGTERM and `drained` when the last
   request in flight finishes.

To roll back, point the resource back at the previous tag and deploy again.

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
| `-spool-dir` | `INTELLIGENCE_GATEWAY_SPOOL_DIR` | the temp dir's `intelligence-gateway-spool` | Where request records and egress counts wait while the database is down |
| `-spool-max-bytes` | `INTELLIGENCE_GATEWAY_SPOOL_MAX_BYTES` | `67108864` | The spool's bound in bytes |
| `-ca` | `INTELLIGENCE_GATEWAY_CA` | empty | PEM file with the interception CA's certificate and key; empty intercepts nothing |
| `-broker-socket` | `INTELLIGENCE_GATEWAY_BROKER_SOCKET` | `/run/intelligence-secret-broker/broker.sock` | The secret broker's Unix socket, where the secret routes' values come from |
| `-websockets` | `INTELLIGENCE_GATEWAY_WEBSOCKETS` | `false` | Relay Codex's Responses over WebSocket; off, upgrades are refused with 403 |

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
Google hosts (README, Agent API gateway). Generate the CA outside this repository and mount it from
Coolify's secret storage; the CA, its key and its path's contents are never committed. The gateway
reads it once at start and refuses to start if it is missing, unparsable, not a CA or not matched by
its key; unset, it intercepts nothing. Only V2 run containers trust its certificate (never hosts).

There is no signing key for run tokens: they are opaque random values the gateway looks up by
hash in Postgres, so no `INTELLIGENCE_RUN_TOKEN_KEY` exists to set or leak.
