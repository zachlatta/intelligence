# intelligence-runtime: the V2 run container image

`Dockerfile.runner` (at the repository root) builds `intelligence-runtime`, the image a V2 run's
container starts from (V2 roadmap T2.1). Nothing runs in it
yet: the container lifecycle, the egress firewall and the scheduler that pick it come later (T2.2
to T2.4). V1 hosts and devboxes are unchanged.

| Path | What it is |
| --- | --- |
| `../../Dockerfile.runner` | The image |
| `build` | Builds it, checks it, captures its provider model catalog and writes its manifest; pushes with `RUNTIME_PUSH=1` |
| `rebuild`, `systemd/` | Refresh the pins, build, push and publish; the builder's every-two-or-three-days timer |
| `registry-login` | Logs a container host's Docker in to the private registry from a token file |
| `rootfs/usr/local/bin/intelligence-runtime-env` | The entrypoint: points the CLIs at the gateway for one run |
| `runtime_test.go`, `rebuild_test.go` | Tests for the entrypoint, the Dockerfile's invariants, the placeholder scan, `rebuild`, its units and `registry-login` (part of `make test`) |

## What is in it

- **Pinned tools, one manifest.** The pins are `deploy/devbox/versions.env`, the devbox rootfs's
  own, so a runtime image and a devbox built from one commit run the same CLIs. The base image is
  pinned by digest, apt reads the archive snapshot `APT_SNAPSHOT`, npm resolves as of
  `NPM_BEFORE`, and every download is checked against its sha256. The file is copied into the
  image as `/usr/share/intelligence-runtime/versions.env`. In it: git, git-lfs, gh, build tools,
  jq, ripgrep, Python, the Postgres client and server (for tests: `make test`'s
  `scripts/with-test-postgres` runs a private one on the container's loopback, since a run
  container has no Docker; no cluster is made, no service runs, and the server's binaries stay off
  `PATH` in `/usr/lib/postgresql/18/bin`), poppler (`pdftoppm`),
  `tesseract` (with English) and `heif-convert` with its HEVC decoder (repositories' own test suites
  read text in pictures and decode HEIC photos), a JDK (`java`, `javac`),
  `rsync`, `zsh`, `shellcheck`, a full browser for repositories' own browser tests (Google
  Chrome's `.deb`, as `google-chrome` and `chromium`, with its libraries and fonts, since Ubuntu's
  `chromium-browser` only installs a snap; in a run container, start it with `--no-sandbox
  --disable-dev-shm-usage`), Go (plus prebuilt `golangci-lint` and `nilaway` binaries built from
  `tools/go.mod` and `tools/go.sum`), Node, Bun, uv, `claude` (native), `codex` and `paseo` (npm).
  `agy` has no public pinned download, so the build copies the build host's
  (`RUNTIME_AGY`, else `agy` on `PATH`) and records its sha256 in the manifest and in
  `/usr/share/intelligence-runtime/inputs.sha256`.
- **Not baked:** `intelligence` (the host bind-mounts its own verified binary, which must match
  the server's version) and `pdw` (the tools volume brings it, so a new `pdw` needs no rebuild).
- **No credentials.** The run user (`runner`, uid 1000, home `/home/runner`) has only
  placeholder logins: `~/.claude/.credentials.json` and agy's
  `~/.gemini/antigravity-cli/antigravity-oauth-token`, whose tokens are the string
  `intelligence-runtime-placeholder`, and Codex's `~/.codex/config.toml` (a custom provider, no
  `auth.json`). The build exports the image and runs `deploy/devbox/image/scan-secrets` on it with
  `SCAN_ALLOW_PLACEHOLDERS=1`: a secret-only path may hold a placeholder (it names the
  placeholder and has no other token-like string), and anything else that looks like a key or
  token fails the build. `/etc/machine-id` is empty.
- **The gateway CA, trusted.** With `RUNTIME_GATEWAY_CA` (a PEM file holding the gateway's
  interception CA **certificate** only), the build checks it (one CA certificate that may sign,
  no key: `intelligence runtime-image check-ca`) and adds it to the system bundle, which
  `SSL_CERT_FILE` (codex, agy, git) and `NODE_EXTRA_CA_CERTS` (claude, Node) both name. Its
  sha256 is in the manifest. The CA's key never leaves the gateway's secret storage; hosts never
  trust the CA. An image built without one cannot be published.
- **Quiet CLIs.** `DISABLE_AUTOUPDATER=1`, `DISABLE_TELEMETRY=1`,
  `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, Codex's `check_for_update_on_startup = false`, and
  `NO_PROXY=localhost,127.0.0.1,::1` so Codex's local MCP traffic stays local. agy's update check
  fails closed behind the egress firewall.

## A run's configuration: `intelligence-runtime-env`

The entrypoint takes the run's gateway from the environment and execs its arguments (default a
shell). With `INTELLIGENCE_GATEWAY_URL` and `INTELLIGENCE_RUN_TOKEN` (the run's `igt_` token) set,
it writes the logins again in `$HOME`, each holding the run token, the way the gateway expects
(main README, Agent API gateway):

| CLI | What it gets |
| --- | --- |
| Claude Code | `ANTHROPIC_BASE_URL=<gateway>/anthropic` and an OAuth-shaped `.credentials.json` (so it keeps its plan, `/usage`, connectors and skills) |
| Codex | `config.toml` with `model_provider = "intelligence"` at `<gateway>/openai/backend-api/codex`, `wire_api = "responses"`, `env_key = "INTELLIGENCE_RUN_TOKEN"` |
| agy | `CLOUD_CODE_URL=<gateway>/google` and its OAuth token file |
| everything | with `INTELLIGENCE_GATEWAY_PROXY=<host>:3128`, `HTTPS_PROXY=http://run:<token>@<host>:3128` |

Both logins expire at `INTELLIGENCE_RUN_TOKEN_EXPIRES_AT` (Unix seconds; default eight hours from
now), so neither CLI refreshes while the token lasts. Every value is checked against a strict
character set before anything is written; a bad one stops the container with exit 2. Without
the two variables nothing is written. `intelligence runner` (T2.3) takes this job over.

## Building

On a Linux amd64 host with Docker, Go, git, make and python3:

```
RUNTIME_GATEWAY_CA=<path to the gateway CA certificate> deploy/runtime/build
```

It writes `.factory-scratch/runtime/out/intelligence-runtime-<version>.manifest.json`, where the
version is `<apt snapshot date>-<commit>` (`-dirty` with uncommitted changes, `-v<hash>` with
other pins in `RUNTIME_VERSIONS`). In order, it:

1. assembles a small build context (the Dockerfile, the pins, `rootfs/`, agy, the CA) in
   `.factory-scratch/runtime/context` and builds the image `intelligence-runtime:<version>`;
2. runs the secret scan on the exported image;
3. checks `claude`, `codex`, `paseo` and `chromium` report the pinned versions, and that
   `tesseract` has English and `heif-convert` decodes a HEIC picture
   (`deploy/devbox/image/check-ocr-heic`), all with no network;
4. **captures the provider model catalog**: it runs the image, with no network and no login,
   starts its own Paseo daemon and waits for every provider to finish loading
   (`intelligence runtime-image catalog`), and records each provider as hosts report them in
   `hosts.providers` (models, thinking levels, modes; Antigravity's flat thinking models added);
5. pushes it with `RUNTIME_PUSH=1` and takes the registry's manifest digest (otherwise the
   manifest has the local image id and `pushed: false`);
6. writes the manifest: version, image, digest, platform, source commit, every pin, agy's sha256,
   the CA's sha256 and the catalog.

Claude Code and Codex list their models offline, so their catalogs come from the image alone.
**Antigravity's does not**: agy asks its backend for the account's models
(`fetchAvailableModels`), so in the build it is recorded as unavailable ("Authentication
required"). The catalog contract (`runtimeimage.CheckCatalog`) requires `claude` and `codex`,
each available with at least one model, each model once, and a default thinking level the model
takes.

## Publishing

The registry is a **private GHCR package**, `ghcr.io/zachlatta/intelligence-runtime`
(`RUNTIME_REGISTRY` overrides it). Pushing needs `docker login ghcr.io` with a token that may
write packages, kept in the builder's Docker credential store; never pass it on a command line.
A new package on GHCR is private; Dockerfile.runner sets no `org.opencontainers.image.source`
label, so it is not linked to this public repository and does not inherit its visibility. Check
it before the first host pulls: `gh api /users/zachlatta/packages/container/intelligence-runtime
--jq .visibility` must print `private`.

```
RUNTIME_PUSH=1 RUNTIME_GATEWAY_CA=<ca.pem> deploy/runtime/build
intelligence runtime-image publish .factory-scratch/runtime/out/intelligence-runtime-<version>.manifest.json
```

`publish` posts the manifest with the host's key to `POST /api/runtime-images`, which the server
takes only from a permanent host named in `RUNTIME_IMAGE_PUBLISHERS`. The server checks the
manifest again (pushed, a registry digest, a gateway CA, the pins, agy's sha256, the catalog
contract) and records it in `images` (`kind = 'runtime'`, `id` is the digest). Publishing the same manifest
again is a no-op; another manifest under a published digest is a 409. The manifest's `catalog` lists the
image's providers as `hosts.providers` does a host's:

```sql
SELECT p ->> 'name' AS provider, m ->> 'id' AS id, m -> 'thinking' AS thinking, m ->> 'defaultThinking' AS default_thinking
FROM images i, jsonb_array_elements(i.manifest -> 'catalog') p, jsonb_array_elements(p -> 'models') m
WHERE i.id = 'sha256:...' ORDER BY 1, 2;
```

New run containers start from the newest published runtime image (`images` by `published_at`), so
publishing a build rolls every later run onto it; a running container keeps its own.

## Pull credentials on container hosts

A host with `HOST_RUNNER=on` starts a run container with `docker run <image>@sha256:<digest>`, so
Docker pulls the image with the credentials of the user that runs `intelligence host` (a user
unit, so that user's `~/.docker/config.json` or its credential helper). The package is private,
so every container host logs in to GHCR once, as that user:

1. Make a GitHub personal access token (classic) with only `read:packages`, for an account that
   can read the package (its owner, or one given read access in the package's settings). GHCR
   takes no fine-grained tokens. The image builder needs `write:packages` instead, and that one
   login also pulls, so a host that builds and runs containers needs only the builder's.
2. Put it in `~/.config/intelligence/ghcr-pull.token`, mode 600, from the secret store, never
   through a command line or a chat.
3. Run `RUNTIME_REGISTRY_USER=<github user> deploy/runtime/registry-login`. It refuses a token
   file anyone else can read and hands the token to `docker login ghcr.io --password-stdin`.
   With `RUNTIME_REGISTRY_CHECK=ghcr.io/zachlatta/intelligence-runtime@sha256:<digest>` it then
   pulls that image, to prove the login reads the package.

Without a login, a launch fails at `docker run` with GHCR's `unauthorized` or `denied`, and the
run rolls back. Rotating the token is the same three steps. Delivering a short-lived pull
credential per pull, so no host keeps one, is later work.

## Rebuilding on a schedule

The image goes stale the way the devbox image does: its CLIs fall behind the fleet's and its
catalog with them. So the image builder rebuilds and publishes it every Monday, Wednesday and
Friday at 10:00 UTC (`systemd/runtime-image-rebuild.timer`), after that day's devbox rebuild
(07:00 UTC), with `rebuild`:

1. `intelligence paseo proven-version` names the newest Paseo a machine has proven
   (docs/hosts-and-scheduling.md, "The Paseo version of new images"), and
   `deploy/devbox/refreshversions` writes a copy of `versions.env` to `.factory-scratch/runtime/`
   with that Paseo and every other input at its newest release at least a day old (the devbox
   rebuild's rule, so both images normally run the same CLIs); the version ends in `-v<hash of its
   pins>`.
2. `build` builds, checks and pushes it (`RUNTIME_PUSH=1`) with the gateway CA.
3. `intelligence paseo proven-version --installed <what the image's paseo --version said>` asks
   again: an image whose Paseo is older than the proven version, or not proven, is not published, so
   no run starts from it. `build` and `runtime-image publish` by hand (above) do not ask.
4. `intelligence runtime-image publish` records it; then the local tags are removed and the
   manifest is kept in `.factory-scratch/runtime/`.

It refuses to start without `RUNTIME_GATEWAY_CA` (the server would refuse the image) or with local
changes in the checkout. `RUNTIME_REBUILD_NO_PUBLISH=1` builds and checks without pushing or
publishing; `RUNTIME_REBUILD_SKIP_REFRESH=1` builds from the committed pins,
if their Paseo is the proven version.

To set up a builder: a permanent, enrolled host (`~/.config/intelligence/host.env` and
`host.key`, or `HOST_SERVER`/`HOST_KEY_FILE` in the env file) named in the server's
`RUNTIME_IMAGE_PUBLISHERS`, with Docker logged in to `ghcr.io` with a `write:packages` token
(`registry-login` with that token's file), Go, git, make, python3 and `agy`. Clone the repository to
`~/.local/share/intelligence-runtime-image`, keep the gateway CA certificate (no key) on the host,
put the host's `PATH`, `RUNTIME_GATEWAY_CA=<its path>` and any `RUNTIME_AGY` in
`~/.config/intelligence/runtime-image-rebuild.env`, install the two units from `systemd/` as user
units, enable the timer and enable lingering. `systemctl --user start runtime-image-rebuild` runs
one now; `journalctl --user -u runtime-image-rebuild` has its log.
