# The proxy in front of the server

A deploy starts the new server while the old one still answers. This proxy (HAProxy, `haproxy.cfg`)
is what `tailscale serve` points at, and it sends each request to the server that is ready, so no
request fails because one replaces the other. It is a small resource of its own, started once and
not touched by server deploys.

## How a deploy goes

1. The new container starts, migrates the database beside the old server, and answers `/healthz`.
   It stands by: `/readyz` is 503, and it does no background work.
2. The deploy tool sees it healthy and stops the old one (SIGTERM). The old one ends its background
   work and gives up the lead, a Postgres advisory lock (`internal/lead`). The new one, waiting for
   that lock, leads at once: its `/readyz` is 200 and its background work starts.
3. The old one goes on answering until the proxy has moved over, then says 503 to `/readyz` and
   `/healthz`, and two seconds later closes its listener. It ends its streams, which reconnect to the
   new one, and waits up to 30 seconds for requests under way.

If the new server never becomes healthy it is stopped, and the old one never noticed.

A migration marked `-- deploy: restart (why)` cannot run beside the old server. The new one then has
the old one step aside first: it says 503 to `/readyz`, and once the proxy has moved away it ends its
streams and answers nothing, then lets the migration run. Callers get the restarting answer until it is
done. If it fails, the old server goes on by itself. A container's restart policy then starts the new one
again and again, but it finds its earlier try in `deploy_restarts` (by container and version) and leaves the
old server alone. A new deploy is a new container, and may try once more.

While a database dump (`pg_dump`) holds the tables a migration needs, the new server waits for it, up to 20
minutes, and is not healthy yet. The old one goes on answering, and steps aside for a migration marked
`-- deploy: restart` only after the dump (`docs/architecture.md`, Database dumps).

## What callers see when no server is ready

- A page (GET or HEAD that accepts HTML, not under `/api/`): 503 and a page that reloads itself.
- Everything else: 503 in plain text.
- Both have `Retry-After: 2` and `X-Intelligence-Restarting: 1`. That header means no server had the
  request, so even a write is safe to send again. A 502 means one may have had it.

The proxy itself sends a request again only when the server could not be reached, or, for GET and HEAD,
when it closed the connection without an answer.

## Setting it up

The server's containers need, in the deploy tool:

- one network alias they all share, on the network the proxy joins;
- no published port. Two containers cannot share one, so a deploy with one stops the old first;
- no fixed container name, for the same reason;
- `/healthz` as the health check, with a start period of 25 minutes (1500 s): it covers the longest wait
  for a database dump, 20 minutes, and the longest migration. No deploy takes longer for it when the new
  server is healthy sooner, as long as the deploy tool looks at the health from the start (Coolify does;
  an old version waited out the start period). The deploy tool's limit on a whole deploy has to be
  longer still. A new server that never becomes healthy takes as long to fail, unless someone cancels
  its deploy;
- a stop grace period of 60 s: the handover takes up to 14 s, requests under way up to 30 s, and work on releases up to 5 s.

Then, in this directory, with the alias:

    INTELLIGENCE_ALIAS=<alias> docker compose up -d

It listens on `127.0.0.1:8091` (`PROXY_PORT`). `INTELLIGENCE_NETWORK` is the Docker network, `coolify`
by default. The proxy is bound to loopback because the server believes the forwarded address and
identity headers `tailscale serve` sets; the proxy passes every header on as it came and adds none.

It takes 1,000 connections at a time; more wait until one ends. Each has a buffer of 128 KiB each way, so
250 MiB in all, inside the container's 512 MiB (`mem_limit`). With 1,000 downloads that nobody reads,
HAProxy used 310 MB. Raise `maxconn`, `tune.bufsize` and `mem_limit` together.

After a change to `haproxy.cfg`, `docker compose up -d --force-recreate` restarts the proxy, which
closes open streams and refuses connections for about a second.

Its log has errors, retries and changes of server, never a query string or a header:
`docker compose logs proxy`.

## Tests

`go test ./deploy/proxy` runs `haproxy.cfg` itself with real server processes on one database, and
swaps two versions under steady requests. It needs `haproxy` 3.2 on the `PATH`, or its path in
`HAPROXY_BIN`, and skips without one. Run it before changing the configuration, the image or
`internal/lead`:

    HAPROXY_BIN=/path/to/haproxy make test-pkg PKG=./deploy/proxy
