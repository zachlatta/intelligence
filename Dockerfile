# The module and its source, which the build and test stages share: `docker build --target test .`
# (make test-docker, CI) runs the tests without building the release binaries.
FROM golang:1.27-alpine AS source
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

FROM source AS build
# Coolify passes the deployed commit (include_source_commit_in_build); every binary carries it
ARG SOURCE_COMMIT=dev
# The Go build cache outlives the build (a BuildKit cache mount, shared with the test stage), so a
# deploy compiles only what its commit changed. The five binaries build at once; each is waited
# for by its PID, so a failed one fails the build.
RUN --mount=type=cache,id=intelligence-gocache,target=/root/.cache/go-build \
    set -eu; ldflags="-s -w -X main.buildCommit=${SOURCE_COMMIT}"; \
    mkdir -p /out/host; pids=""; \
    CGO_ENABLED=0 go build -trimpath -ldflags="$ldflags" -o /out/intelligence ./cmd/intelligence & pids="$pids $!"; \
    for p in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do \
      CGO_ENABLED=0 GOOS=${p%/*} GOARCH=${p#*/} go build -trimpath -ldflags="$ldflags" \
        -o /out/host/intelligence-${p%/*}-${p#*/} ./cmd/intelligence & pids="$pids $!"; \
    done; \
    for pid in $pids; do wait "$pid"; done

# The browser scripts type-check (make typecheck) before the tests run. Bun is pinned by image
# digest; bun.lock pins TypeScript and its platform binaries by hash; no install scripts run.
FROM oven/bun:1.4.5-alpine@sha256:da816670775f4c2b4e990b6b1847cf5540dcdc721a42033dd331ce7a88ba6a3b AS typecheck
WORKDIR /src
COPY package.json bun.lock ./
RUN bun install --frozen-lockfile --ignore-scripts
COPY tsconfig.json tsconfig.sw.json tsconfig.strict.json ./
COPY scripts/typecheck.mjs scripts/build-web.mjs scripts/
COPY internal/web internal/web
RUN bun scripts/typecheck.mjs && bun scripts/build-web.mjs --check && bun test internal/web/ts && touch /typecheck-passed

# Every test passes, the read-only SQL contract with them, against a throwaway Postgres 18,
# before an image exists: a failure fails the build, so Coolify never deploys it.
# Its tools are BusyBox's, not GNU's, so CI runs this stage too (docker build --target test .).
# That Postgres is tuned as scripts/with-test-postgres tunes make test's: its data on tmpfs and
# durability off, since it is thrown away with the stage (production's Postgres is not this one).
# The suite's databases peak at about 4.7 GiB there (measured 2026-12-06), hence the 8 GiB cap.
# -count=1 runs every test on every build; only compiling reuses the shared Go build cache.
FROM postgres:18-alpine AS test
# git: workflow naming tests check branch names. Browser script behaviour tests run under Bun in the
# typecheck stage (bun test internal/web/ts); their Go callers skip here, where there is no Bun.
RUN apk add --no-cache git
COPY --from=source /usr/local/go /usr/local/go
COPY --from=source /go/pkg/mod /go/pkg/mod
ENV PATH=/usr/local/go/bin:$PATH GOPATH=/go GOCACHE=/root/.cache/go-build GOTOOLCHAIN=local GOFLAGS=-mod=mod CGO_ENABLED=0
COPY --from=source /src /src
# the test stage, and so the image, needs the type check to have passed
COPY --from=typecheck /typecheck-passed /typecheck-passed
WORKDIR /src
RUN --mount=type=cache,id=intelligence-gocache,target=/root/.cache/go-build \
    --mount=type=tmpfs,target=/run/pgtest,size=8g \
    set -eu; \
    chown postgres /run/pgtest; \
    su postgres -c "initdb -D /run/pgtest/data -U postgres --auth=trust >/dev/null"; \
    su postgres -c "pg_ctl -D /run/pgtest/data -w start >/dev/null -o '-k /run/pgtest \
      -c listen_addresses=127.0.0.1 -c max_connections=2000 \
      -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
      -c wal_level=minimal -c max_wal_senders=0 -c checkpoint_timeout=1h -c max_wal_size=2GB \
      -c autovacuum=off -c jit=off -c shared_buffers=256MB -c scram_iterations=1'"; \
    TEST_DATABASE_URL="postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable" go test -tags=lint -count=1 ./...; \
    echo "test Postgres tmpfs used: $(du -sk /run/pgtest | cut -f1) KiB"; \
    su postgres -c "pg_ctl -D /run/pgtest/data -m fast stop >/dev/null"; \
    touch /tests-passed

# alpine, not distroless: Coolify's health check runs through /bin/sh and wget in the container
FROM alpine:3
# Patch the base's OS packages: alpine images lag Alpine's security fixes (OpenSSL CVE-2026-124709, CVE-2026-107494).
RUN apk upgrade --no-cache
RUN adduser -D -H -u 65532 app
COPY --from=test /tests-passed /usr/local/share/intelligence/tests-passed
COPY --from=build /out/host /usr/local/share/intelligence/host
COPY --from=build /out/intelligence /usr/local/bin/intelligence
USER app
ENV PORT=8080
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/intelligence"]
