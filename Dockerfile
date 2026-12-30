# The Go toolchain, the module cache and the source, which the build and test stages bind-mount, each
# from a stage of its own: BuildKit checksums what a RUN mounts, and only the source changes with
# every commit. The production image needs the typecheck and build stages alone. No test runs in it.
FROM golang:1.27-alpine@sha256:cf2fc05a29c7c40e7e14c6528ed5ca016d2b82daa1104c8004d9679589c7ed4d AS go

FROM go AS modules
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

FROM scratch AS source
COPY . /src

# The browser scripts type-check (make typecheck) and build into internal/web/dist (uncommitted in
# Git). Bun is .bun-version's (TestBunPinIsTheSameEverywhere), pinned by image digest; bun.lock
# pins TypeScript and its platform binaries by hash; no install scripts run.
FROM oven/bun:1.4.5-alpine@sha256:da816670775f4c2b4e990b6b1847cf5540dcdc721a42033dd331ce7a88ba6a3b AS typecheck
WORKDIR /src
COPY package.json bun.lock ./
RUN bun install --frozen-lockfile --ignore-scripts
COPY tsconfig.json tsconfig.sw.json tsconfig.strict.json .bun-version ./
COPY scripts/typecheck.mjs scripts/build-web.mjs scripts/
COPY internal/web internal/web
RUN bun scripts/build-web.mjs
RUN bun scripts/typecheck.mjs && bun scripts/build-web.mjs --check && touch /typecheck-passed

# Optional, for the test stage alone: the browser script tests.
FROM typecheck AS web-test
COPY bunfig.toml ./
RUN bun test internal/web/ts --parallel=4 && touch /web-tests-passed

# Every release binary: the hosts' four, and the image's own, a copy of the one for its platform. One
# that does not compile fails the build. The Go build cache outlives the build (a BuildKit cache
# mount), so a deploy compiles only what its commit changed.
FROM go AS build
ENV GOTOOLCHAIN=local GOFLAGS=-mod=mod CGO_ENABLED=0 GOCACHE=/root/.cache/go-build
# Coolify passes the deployed commit (include_source_commit_in_build); every binary carries it
ARG SOURCE_COMMIT=dev
WORKDIR /src
RUN --mount=type=bind,from=modules,source=/go/pkg/mod,target=/go/pkg/mod,rw \
    --mount=type=bind,from=source,source=/src,target=/src,rw \
    --mount=type=bind,from=typecheck,source=/src/internal/web/dist,target=/src/internal/web/dist \
    --mount=type=cache,id=intelligence-gocache,target=/root/.cache/go-build \
    set -eu; \
    mkdir -p /out/host; \
    for p in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do \
      GOOS=${p%/*} GOARCH=${p#*/} go build -trimpath -ldflags="-s -w -X main.buildCommit=${SOURCE_COMMIT}" \
        -o "/out/host/intelligence-${p%/*}-${p#*/}" ./cmd/intelligence; \
    done; \
    cp "/out/host/intelligence-$(go env GOOS)-$(go env GOARCH)" /out/intelligence

# Optional, and no part of the image: make test-docker. The whole Go suite on Alpine, where the tools
# are BusyBox's, not GNU's, against a throwaway Postgres 18. It takes the browser script tests and what
# the image build checks from their stages, which run beside it.
# That Postgres is tuned as scripts/with-test-postgres tunes make test's: its data on tmpfs and
# durability off, since it is thrown away with the stage (production's Postgres is not this one).
# It allocates with jemalloc: under musl's malloc it spent about a third more CPU on the suite.
# Its dynamic shared memory is in the data directory, as there: a build's /dev/shm is 64 MiB, which
# two parallel queries at once fill ("could not resize shared memory segment").
# The suite wants a database for every test running at once: 6.3 GiB at the peak on 16 processors,
# more than the 8 GiB cap on 48 (measured 2026-12-26). So internal/dbtest/space.go keeps a reserve
# free, which grows with the databases, and tests wait for one. The size left at the end is no peak.
# go test starts a package's tests only once every package before it on its command line is
# built, so the slowest packages come first.
FROM postgres:18-alpine@sha256:4239b4eefbca93fc6c8acc998198c6fdccfdf74d1c05f4aebf882998bdc01411 AS test
# Bash and Git run the repository scripts in temporary checkouts. Browser tests run in web-test;
# their Go callers skip here, where there is no Bun (INTELLIGENCE_NO_BUN: scripts/bun would fetch one).
RUN apk add --no-cache bash git jemalloc
ENV PATH=/usr/local/go/bin:$PATH GOPATH=/go GOCACHE=/root/.cache/go-build GOTOOLCHAIN=local GOFLAGS=-mod=mod CGO_ENABLED=0 INTELLIGENCE_NO_BUN=1
WORKDIR /src
# CI passes "alpine" for the BusyBox and root cases (cmd/testshard).
# Empty runs every test, as in make test-docker.
ARG TEST_SHARD=
# make test-docker alone passes it, on a machine whose tests get fewer CPUs (scripts/test-cpus).
# Unset, as in production and CI, Go uses every CPU.
ARG GOMAXPROCS
RUN --mount=type=bind,from=go,source=/usr/local/go,target=/usr/local/go \
    --mount=type=bind,from=modules,source=/go/pkg/mod,target=/go/pkg/mod,rw \
    --mount=type=bind,from=source,source=/src,target=/src,rw \
    --mount=type=bind,from=typecheck,source=/src/internal/web/dist,target=/src/internal/web/dist,rw \
    --mount=type=cache,id=intelligence-gocache,target=/root/.cache/go-build \
    --mount=type=tmpfs,target=/run/pgtest,size=8g \
    set -eu; \
    chown postgres /run/pgtest; \
    su postgres -c "initdb -D /run/pgtest/data -U postgres --auth=trust >/dev/null"; \
    su postgres -c "LD_PRELOAD=/usr/lib/libjemalloc.so.2 pg_ctl -D /run/pgtest/data -w start >/dev/null -o '-k /run/pgtest \
      -c listen_addresses=127.0.0.1 -c max_connections=2000 \
      -c fsync=off -c synchronous_commit=off -c full_page_writes=off \
      -c wal_level=minimal -c max_wal_senders=0 -c checkpoint_timeout=1h -c max_wal_size=256MB \
      -c autovacuum=off -c jit=off -c shared_buffers=256MB -c scram_iterations=1 \
      -c dynamic_shared_memory_type=mmap'"; \
    shard=""; \
    if [ -n "$TEST_SHARD" ] && [ -d cmd/testshard ]; then shard="go run ./cmd/testshard $TEST_SHARD"; fi; \
    TEST_DATABASE_URL="postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable" $shard go test -tags=lint -count=1 -trimpath \
      ./internal/db ./internal/dbtest ./internal/web ./internal/bot ./internal/preflight ./internal/devbox \
      ./deploy/devbox ./internal/hostwatch ./internal/fleet ./internal/scheduler ./...; \
    echo "test Postgres tmpfs used: $(du -sk /run/pgtest | cut -f1) KiB"
COPY --from=web-test /web-tests-passed /web-tests-passed
COPY --from=build /out/intelligence /release-binary

# alpine, not distroless: Coolify's health check runs through /bin/sh and wget in the container
FROM alpine:3@sha256:69447917796609cfd4bc55d0e4989e311549510ca3c5ee4eb768e25dce5f78bc
# Patch the base's OS packages: alpine images lag Alpine's security fixes (OpenSSL CVE-2026-124709, CVE-2026-107494).
RUN apk upgrade --no-cache
# The gateway takes V2 runs' pushes with Git's own programs (internal/gitproxy).
RUN apk add --no-cache git
RUN adduser -D -H -u 65532 app
# Without the type check there is no image: BuildKit runs only the stages that the last one needs.
COPY --from=typecheck /typecheck-passed /usr/local/share/intelligence/typecheck-passed
COPY --from=build /out/host /usr/local/share/intelligence/host
COPY --from=build /out/intelligence /usr/local/bin/intelligence
USER app
ENV PORT=8080
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/intelligence"]
