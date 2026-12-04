# Agent API gateway deployment

`intelligence gateway` is the agent API gateway: the one place agents' model API traffic leaves
from, so every provider sees a single network. It is the same binary and the same image as the
server, run as a **separate Coolify resource** so the two deploy on their own schedules:

- The server redeploys on every push to `main`. A gateway restart would cut every agent turn
  streaming through it (a Claude turn can run 30 minutes or more), so a server deploy must never
  restart the gateway.
- A gateway bug must not take down the UI and workflow engine, nor the reverse.

For now the command is a stub. It answers `GET /healthz` on its HTTP port, accepts connections on
its proxy port and closes them at once, and drains on SIGTERM. The provider proxies, the CONNECT
proxy and run-token checks come later, into this same deployment.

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
| 8443 | Plain HTTP (`/healthz`; later the provider proxies) | `tailscale serve --bg --https 8443 http://localhost:8443`: Tailscale terminates TLS |
| 3128 | TCP (later the CONNECT proxy) | `tailscale serve --bg --tcp 3128 tcp://localhost:3128`: a plain TCP forward |

A Tailscale ACL lets only tagged agent runners reach these two ports. Tailnet membership alone is
not trust: requests will also carry a run token the gateway checks.

### Graceful drain

On SIGTERM the gateway stops accepting on both ports, waits for requests in flight to finish, and
exits 0. A request still open when the drain timeout passes is cut, and the gateway exits 1. The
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

`INTELLIGENCE_GATEWAY_CA` is the **path** inside the container to the gateway's CA certificate and
key (PEM), which the CONNECT proxy will use to intercept TLS for an allowlist of provider hosts.
Generate the CA outside this repository and mount it from Coolify's secret storage; the CA, its
key and its path's contents are never committed. The stub does not read it yet.

There is no signing key for run tokens: they are opaque random values the gateway looks up by
hash in Postgres, so no `INTELLIGENCE_RUN_TOKEN_KEY` exists to set or leak.
