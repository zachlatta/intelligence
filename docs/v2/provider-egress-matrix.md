# V2 provider egress matrix (T0.1 spike)

This file records how the three agent CLIs behave behind the V2 agent API gateway. It answers each
**[verify]** in the V2 design (doc 04, §1.4 "Per-provider wiring") with observed behaviour, before
any gateway code depends on it. The redacted recordings it cites are in
[`internal/gateway/testdata/`](../../internal/gateway/testdata/). `manifest.json` lists the usage
and quota values a correct parser must extract from each recording.

## Method

- **CLI versions:** the versions on the fleet's agent host: `claude` 2.1.332, `codex` 0.173.0
  (`codex-cli`, musl build) and `agy` 1.5.23.
- **Proxy:** a throwaway Go recording proxy, kept out of Git. It has three modes:
  - **A (base URL):** a reverse proxy behind a path prefix (`/anthropic/…`, `/chatgpt/…`,
    `/google/<host>/…`).
  - **B (opaque CONNECT):** a plain CONNECT tunnel.
  - **C (CONNECT + TLS interception):** interception with a throwaway CA.

  In modes A and C, the proxy can replace the client's credential with the real one, which it reads
  from the host's own login on every request. It logs auth-like headers only as length and prefix.
- **Placeholder credentials:** each CLI ran with `HOME` (and `CODEX_HOME`) set to an empty scratch
  directory. That directory held only a placeholder credential, so the CLI never saw a real token.
  Mode B is the only exception: it needs the CLI to hold a real token, so it used the host's
  unchanged logins.
- **Bypass check:** each run was under `strace -f -e trace=connect`. That catches any socket that
  skips the proxy.
- **Traffic:** about 40 real calls in total: short "pong" turns, one-command tool turns, `/usage`,
  `/status` and `agy usage`. No Apify and no API keys.

Scenario names below (`C-claude-tool`, `A-codex-tool`, …) are the spike's capture names. They are
only labels.

## Summary matrix

| | Claude Code 2.1.332 | Codex 0.173.0 | Antigravity `agy` 1.5.23 |
|---|---|---|---|
| **Mode A knob** | `ANTHROPIC_BASE_URL` (path prefix kept). Only `/v1/messages` follows it; `/api/*`, `/v1/mcp_servers` and `/api/oauth/usage` stay on `api.anthropic.com` | Custom `model_provider` `base_url` (+ `wire_api="responses"`, `env_key`): everything model-related follows it. Or the top-level `chatgpt_base_url` (built-in provider, **HTTPS origin only**) | **`CLOUD_CODE_URL`** (http or https, path prefix kept): every `v1internal:*` RPC follows it. `CODE_ASSIST_ENDPOINT` and `GOOGLE_GEMINI_BASE_URL` are ignored. `AGY_LLM_GATEWAY_URL` switches to a different (Gemini-API) protocol |
| **Mode B (opaque CONNECT)** | Works; honours `HTTPS_PROXY`; no bypass | Works; honours `HTTPS_PROXY`; no bypass | Works; honours `HTTPS_PROXY`; no bypass |
| **Mode C (TLS interception)** | Works. Trusts `NODE_EXTRA_CA_CERTS` or `SSL_CERT_FILE` | Works. Trusts `SSL_CERT_FILE` | Works. Trusts `SSL_CERT_FILE` (all clients) or `AGY_CA_CERT` (Google API clients only; telemetry and GitHub still fail) |
| **Cert pinning** | None (fails closed on an untrusted CA, accepts the added one) | None (same) | None (same) |
| **Runs on placeholder creds, proxy injects** | **Yes**: placeholder `.credentials.json` (A or C); `ANTHROPIC_AUTH_TOKEN` (A); `CLAUDE_CODE_OAUTH_TOKEN` (A) | **Yes**: custom provider + `env_key`, no `auth.json` (A); placeholder ChatGPT `auth.json`, which must carry the real workspace id (C, or A via `chatgpt_base_url`) | **Yes**: placeholder `antigravity-oauth-token` (A via `CLOUD_CODE_URL`, or C) |
| **Model stream transport** | SSE (`POST /v1/messages?beta=true`) | Built-in ChatGPT provider: **WebSocket** by default (`GET /backend-api/codex/responses` → 101, permessage-deflate), HTTPS SSE fallback. Custom provider: **SSE** unless `supports_websockets = true` | SSE (`POST /v1internal:streamGenerateContent?alt=sse`) |
| **Quota source** | Response headers `anthropic-ratelimit-unified-*`; `GET /api/oauth/usage` | SSE response headers `x-codex-primary-*` / `x-codex-secondary-*`; WS `codex.rate_limits` events; `GET /backend-api/wham/usage` | No headers. `POST /v1internal:retrieveUserQuotaSummary` |
| **Refresh endpoint (must never be forwarded)** | `POST platform.claude.com/v1/oauth/token` (JSON) | `auth.openai.com/oauth/token` (not exercised; see Codex) | `POST oauth2.googleapis.com/token` (form) |

## Answers to each [verify] in §1.4

### Claude Code

1. **Gateway adds `anthropic-beta: oauth-2025-04-20` to OAuth requests. Verified, with a
   correction.** With an OAuth-shaped credential (`.credentials.json` or `CLAUDE_CODE_OAUTH_TOKEN`),
   the CLI already sends `oauth-2025-04-20` in `anthropic-beta`, so the gateway has nothing to add.
   With `ANTHROPIC_AUTH_TOKEN` the CLI omits the beta. Even so, `/v1/messages` with an injected
   OAuth bearer and *no* OAuth beta returned 200 (`messages-base-url-auth-token.exchange.json`).
   Keep "merge if missing" as cheap insurance, but it is not required today. `/api/oauth/usage` is
   sent with `anthropic-beta: oauth-2025-04-20` alone.
2. **`ANTHROPIC_AUTH_TOKEN` makes the CLI behave as an API-key user. Verified: it does.**
   - The banner reads "API Usage Billing", not the plan name.
   - `/usage` shows only session cost, with no plan limits, and makes no request.
   - The CLI makes no `/api/oauth/profile`, `/v1/mcp_servers`, `mcp-proxy` or skills calls, so the
     claude.ai MCP connectors and skills are gone.
   - It sends fewer betas.

   A placeholder **`.credentials.json`** (OAuth shape, with `subscriptionType` and `rateLimitTier`)
   keeps the plan behaviour: the banner shows the plan, `/usage` shows weekly limits, and connectors
   and skills load. That holds in both mode C and mode A.

   `CLAUDE_CODE_OAUTH_TOKEN` also works, but the CLI then knows no plan. Its default model fell to
   Sonnet (bootstrap `model=claude-sonnet-5-5`), and it loaded no connectors.

   **Pick: the placeholder `.credentials.json`.**
3. **Endpoints outside `/v1/messages` need injection. Verified, and the list is longer than the
   draft assumed.** With an OAuth credential, these all carry `Authorization: Bearer` and need the
   real token:
   - `api.anthropic.com`: `/api/claude_cli/bootstrap`, `/api/oauth/profile`,
     `/api/oauth/account/settings`, `/api/oauth/usage`, `/api/eval/sdk-*`, `/v1/mcp_servers`,
     `/api/claude_code_penguin_mode`, `/api/claude_code_grove`, `/api/event_logging/v2/batch`,
     `/api/oauth/organizations/<org>/skills/…`, `/api/organizations/<org>/model_selector/cc`,
     `/v1/privacy-consents/*`, `/v1/ultrareview/quota`, `/api/frame/contract/latest` and
     `/api/artifacts/mcp`.
   - `mcp-proxy.anthropic.com/v1/mcp/<server>`.

   `/api/directory/server-urls` is sent without auth.

   **None of the `/api/*` or MCP calls follow `ANTHROPIC_BASE_URL`, even with it set**
   (`A-claude-oauthfile`), so mode A alone cannot inject them. A 401 on any of them (we saw it on
   `mcp-proxy`) makes the CLI refresh. If that refresh fails, the CLI **wipes `accessToken` and
   `refreshToken` in `.credentials.json`** and stops with "OAuth session expired and could not be
   refreshed".

   So the gateway must do three things:
   - inject on `api.anthropic.com` and `mcp-proxy.anthropic.com`;
   - answer `platform.claude.com/v1/oauth/token` itself;
   - deny the other paths with an error the CLI tolerates, not a 401.
4. **The synthetic refresh answer works. Verified.** With an expired placeholder, the CLI posted
   `{"grant_type":"refresh_token","refresh_token":…,"client_id":…,"scope":…}` to
   `platform.claude.com/v1/oauth/token`. It accepted the synthetic
   `{"access_token","refresh_token","expires_in":28800,"token_type","scope"}`, wrote it to
   `.credentials.json` (`expiresAt` set to now + 8 h) and finished the turn
   (`oauth-token-refresh.*.json`).
5. **Usage. Verified.**
   - `message_start.message.usage` carries `input_tokens`, `cache_creation_input_tokens` and
     `cache_read_input_tokens`.
   - `message_delta.usage` carries the final `output_tokens` and repeats the input classes.
   - Bodies are gzip-encoded when the client offers it (`accept-encoding: gzip, deflate, br, zstd`),
     so the usage parser must decode before parsing SSE.
6. **Quota headers. Verified names.** Response headers on `/v1/messages`:
   - **Overall:** `anthropic-ratelimit-unified-status`, `-reset` (Unix seconds),
     `-representative-claim` (`seven_day`), `-fallback-percentage`, `-overage-status`,
     `-overage-disabled-reason` and `-upgrade-paths`.
   - **Per window:** `anthropic-ratelimit-unified-7d-status`, `-7d-reset`, `-7d-utilization`
     (fraction, `0.79`) and `-7d-surpassed-threshold`.
   - **Five-hour window:** this account has no five-hour window today (`/api/oauth/usage` returned
     `"five_hour": null`), so no `-5h-*` headers appeared. The parser should accept any
     `anthropic-ratelimit-unified-<window>-*` family and not hard-code `5h`/`7d`.
   - **Also returned:** `anthropic-organization-id`, `anthropic-workspace-id` and
     `anthropic-routing-hint`. Treat all three as account identifiers: keep them out of logs and
     rows.
7. **Session header. Verified.** The CLI sends `x-claude-code-session-id` on every request in
   every mode. This is the sticky-routing key.

**Base-URL mode changes what Claude sends.** Pointed at a non-first-party base URL, the CLI drops
these betas:
- `prompt-caching-scope-2026-01-05`
- `mid-conversation-system-clear-at-2026-08-21`
- `thinking-binding-controls-2026-08-01`
- `cache-diagnosis-2026-04-07`
- `message-threads-2026-08-12`

It also drops these headers:
- `anthropic-dispatch-id`
- `x-claude-1p-request-class`
- `x-claude-code-request-class`
- `x-claude-code-prompt-id`
- `x-claude-code-sandy-plover`
- `x-client-request-id`

And it drops these body fields: `data_flow`, `diagnostics` and `thread`.

Compare `messages-oauth.exchange.json` with the two `messages-base-url-*` files. So mode A is
"byte-identical pass-through" of a *different* client behaviour, and it may cost prompt-cache
scope.

**Recommendation for T1.1:** run Claude in **mode C** (intercept `api.anthropic.com`,
`mcp-proxy.anthropic.com` and `platform.claude.com`) with a placeholder `.credentials.json`. This
keeps first-party behaviour. Mode A plus a placeholder `.credentials.json` also works, but it still
needs mode C for the account endpoints, so it saves nothing.

### Codex CLI

1. **Custom `model_provider` with `env_key`, no `auth.json`. Verified.**
   - **Config:** `model_provider = "intelligence"`, with `[model_providers.intelligence]` set to
     `base_url = "<gw>/chatgpt/backend-api/codex"`, `wire_api = "responses"` and
     `env_key = "INTELLIGENCE_RUN_TOKEN"`.
   - **Requests:** the CLI sends `POST <base_url>/responses` with
     `Authorization: Bearer <env value>` and no `chatgpt-account-id`. The gateway adding the bearer
     and account id produced a 200 (`responses-base-url-env-key.exchange.json`).
   - **Hosts the CLI reaches:** only the base URL, `ab.chatgpt.com` (OTLP metrics) and GitHub (the
     plugin catalogue: `api.github.com/repos/openai/plugins…`, `codeload.github.com`). It makes no
     ChatGPT account calls, so no plugins/apps MCP, and `/status` shows
     "Limits: data not available yet" with no request.
   - **Refresh:** none in this mode.
2. **WebSocket knob. Verified name: `supports_websockets`** (per provider). For a custom provider
   it defaults to off, so the transport is SSE. With `supports_websockets = true` the CLI sends
   `GET <base_url>/responses` with an Upgrade (101). **Phase 1 needs no config: just leave it
   unset.**

   The built-in ChatGPT provider uses WebSockets by default:
   - It sends `openai-beta: responses_websockets=2026-02-06` and offers
     `sec-websocket-extensions: permessage-deflate; client_max_window_bits`, which the server
     accepts.
   - The **frames are compressed**, so a frame parser must inflate them, with context takeover per
     direction.
   - After 5 failed WS attempts it falls back to HTTPS SSE.
3. **Placeholder ChatGPT `auth.json` (built-in provider). Verified, with a condition.** Codex
   accepts unsigned, placeholder JWTs for `id_token` and `access_token`, and it does not refresh
   while `last_refresh` is recent. But it compares `chatgpt-account-id` with
   `/backend-api/wham/accounts/check`. A placeholder workspace id failed with "selected workspace
   missing from routing discovery". **The placeholder must carry the login's real
   `chatgpt_account_id`** (an identifier, not a secret). The email in `id_token` is only shown in
   `/status`.

   In this mode the CLI calls:
   - `chatgpt.com/backend-api/codex/models`
   - `/wham/accounts/check`, `/wham/settings/user`, `/wham/usage`,
     `/wham/rate-limit-reset-credits`, `/wham/security-setup`
   - `/ps/plugins/*`, `/ps/mcp`
   - `/codex/analytics-events/events`
   - `*.oaiusercontent.com` (plugin downloads)
   - `ab.chatgpt.com`
4. **`chatgpt_base_url` (top-level) also routes the built-in provider through mode A, with
   limits.**
   - It must be an **HTTPS origin without credentials**. Plain http fails with "workspace backend
     must use an HTTPS origin without credentials".
   - Account calls use the full base path, but the model stream uses *origin* +
     `/backend-api/codex/responses`. So the gateway needs a dedicated origin (host or port) for this
     mode, not a path prefix.
   - `/backend-api/codex/models` and `ab.chatgpt.com` still go to their hard-coded hosts.
5. **Header names. Verified.**
   - **Auth:** `authorization: Bearer`, and `chatgpt-account-id` (built-in provider only).
   - **Session:** `session-id` and `thread-id`. The names use hyphens, not underscores: the draft's
     `session_id` is wrong.
   - **Request ids and metadata:** `x-client-request-id`, `x-codex-window-id` and
     `x-codex-turn-metadata`. The last is a JSON blob with installation, session and thread ids
     plus workspace paths and git remotes; never log it.
   - **Turn state:** `x-codex-turn-state`. The server sets it on a response, and the CLI sends it
     back as a request header on its next `/responses` request (custom provider, `A-codex-tool`).
     The gateway must pass it through unchanged. It is opaque; never log it.
   - **Client identity:**
     - `originator` (`codex_exec` or `codex-tui`)
     - `version` (built-in provider only)
     - `x-codex-beta-features`
     - `x-codex-routing-hint` (WS only)
     - `x-openai-internal-codex-responses-lite: true` (custom provider)
   - **Cookies:** the CLI replays Cloudflare and `__oai` cookies that chatgpt.com sets. The gateway
     should drop `set-cookie` (already in §1.5) and strip client `cookie` from upstream requests,
     or keep its own cookie jar per login.
6. **Quota. Verified names.**
   - **SSE response headers:**
     - `x-codex-primary-used-percent`, `x-codex-primary-window-minutes` (10080),
       `x-codex-primary-reset-at` (Unix seconds) and `x-codex-primary-reset-after-seconds`
     - the same four for `x-codex-secondary-*`
     - `x-codex-primary-over-secondary-limit-percent`, `x-codex-plan-type` and
       `x-codex-active-limit`
     - `x-codex-credits-balance`, `x-codex-credits-has-credits` and `x-codex-credits-unlimited`
     - `x-codex-turn-state`: an opaque blob; never log it.
   - **WebSocket:** the 101 response carries no quota headers. The server sends a
     `codex.rate_limits` text frame before each response:
     `rate_limits.primary.{used_percent,window_minutes,reset_after_seconds,reset_at}`, `secondary`,
     `credits` and `plan_type`.
   - **`/status`:** `GET /backend-api/wham/usage` (`rate_limit.primary_window…`) and
     `/wham/rate-limit-reset-credits`.
7. **Usage. Verified.** `response.completed.response.usage` carries:
   - `input_tokens`
   - `input_tokens_details.cached_tokens` (and `cache_write_tokens`)
   - `output_tokens`
   - `output_tokens_details.reasoning_tokens`
   - `total_tokens`
   - a per-item `attribution` map

   It is the same in SSE and WS.
8. **Capacity 429.** `POST …/responses` returned
   `429 {"error":{"type":"rate_limit_error","code":"turn_rate_limit_exceeded",…}}` with
   `retry-after: 75` while quota stood at 14% (`responses-429-capacity.exchange.json`). The CLI
   retried it on its own. This is capacity, not quota: failover logic (§1.6) should key on `code`,
   not on the status alone.
9. **Refresh.** Not exercised: placeholders with a recent `last_refresh` never refreshed, and
   mode A has no refresh. If T1.2 uses the `auth.json` mode, it must also answer
   `auth.openai.com/oauth/token`. That shape is still unrecorded.
10. **Runner hazards (found the hard way).**
    - The TUI's update prompt runs `npm install -g @openai/codex`, which changed the host's global
      install. It was restored to 0.173.0.
    - The TUI also installs and starts a long-lived **"Local background server"**
      (`CODEX_HOME/packages/app-server-daemon`). It outlives the TUI and updates itself from
      `releases.openai.com` and `chatgpt.com/codex/install.sh`.

    So the runner image needs three settings:
    - `check_for_update_on_startup = false`;
    - no TUI (use `codex exec`), or the daemon disabled;
    - `NO_PROXY=localhost,127.0.0.1`. Without it, Codex sends its own local MCP traffic
      (`http://127.0.0.1:<port>/mcp`) to the proxy.

### Antigravity (`agy`)

1. **Base URL. Verified: `CLOUD_CODE_URL`.** It takes http or https, and the CLI keeps the path
   prefix (`<gw>/google/daily-cloudcode-pa.googleapis.com/v1internal:…`). Every Cloud Code RPC
   follows it:
   - `loadCodeAssist`, `fetchAdminControls`, `fetchUserInfo`, `fetchAvailableModels`,
     `listExperiments`
   - `retrieveUserQuotaSummary`, `writeTrajectoryAcls`
   - `streamGenerateContent?alt=sse`

   **agy gets mode A** for these. The upstream host is `daily-cloudcode-pa.googleapis.com`; agy
   never contacted `cloudcode-pa.googleapis.com`. These knobs do not work:
   - `CODE_ASSIST_ENDPOINT` (the gemini-cli knob) is ignored.
   - `GOOGLE_GEMINI_BASE_URL` is ignored.
   - `AGY_LLM_GATEWAY_URL` switches to a Gemini-API protocol (`/v1beta/models/<m>:streamGenerateContent`),
     which the subscription backend 404s.
2. **Hosts that stay hard-coded, and so need mode C or deny.**
   - **Need a bearer:** `www.googleapis.com/oauth2/v2/userinfo`, `aicode.googleapis.com/v1alpha:fetchConfig`
     and `play.googleapis.com/log` (telemetry).
   - **No auth:** `lh3.googleusercontent.com` (avatar),
     `antigravity-cli-auto-updater-<n>.us-central1.run.app/manifests/linux_amd64.json` (update
     check) and a `HEAD` of the workspace's git remote on `github.com`.
3. **Placeholder credential. Verified.** The file is `~/.gemini/antigravity-cli/antigravity-oauth-token`:
   `{"token":{"access_token","token_type":"Bearer","refresh_token","expiry","expires_in"},"auth_method":"consumer","id_token_email"}`.
   - **Expiry in the future:** agy runs and makes no refresh call.
   - **Expiry in the past:** agy posts a form to `oauth2.googleapis.com/token` (`grant_type`,
     `refresh_token`, `client_id`, `client_secret`). It accepted the synthetic
     `{"access_token","expires_in","token_type","scope"}`, wrote it to the file and finished a tool
     turn. So the design's plan to answer the refresh synthetically and never forward it works.
4. **Headers. Verified.** Only `authorization: Bearer`, `content-type` and
   `user-agent: antigravity/cli/1.5.23 (aidev_client; os_type=linux; arch=amd64; cl=…; auth_method=consumer)`.
   - There is no session or beta header. The session is `request.sessionId` in the JSON body, next
     to `project`, `model`, `requestId`, `requestType` and `userAgent`.
   - There are no quota headers. Quota comes only from `retrieveUserQuotaSummary`: `groups[].buckets[]`
     with `bucketId` (`gemini-weekly`, `gemini-5h`, `3p-weekly`, `3p-5h`), `window`, `resetTime`
     and `remainingFraction`. The gateway can poll it with the broker token, or snoop it when agy
     calls it at start-up.
5. **Usage. Verified.** `response.usageMetadata` in each SSE chunk is *cumulative*
   (`promptTokenCount`, `candidatesTokenCount`, `thoughtsTokenCount`, `totalTokenCount`, and
   `cachedContentTokenCount` when present), so take the **last** chunk's value, never a sum.
6. **TLS. Verified.**
   - `SSL_CERT_FILE` covers every client. `AGY_CA_CERT` covers the Google API clients but not
     `play.googleapis.com` or GitHub.
   - There is no pinning: without the CA, agy fails with "x509: certificate signed by unknown
     authority".
   - Socket and DNS behaviour: all TCP went through `HTTPS_PROXY`. The only non-proxy sockets were
     UDP `connect()` probes to the local resolver for address selection, with no queries sent.

## Hosts by phase

"Default" means no traffic-reduction env.

- **Claude** (OAuth placeholder, mode C)
  - **Start:** the `api.anthropic.com` paths listed in Claude item 3, plus a 1-token
    `claude-haiku-4-5` `/v1/messages` probe (interactive only), `mcp-proxy.anthropic.com`,
    `downloads.claude.ai` (plugin catalogue), `raw.githubusercontent.com` (changelog) and
    `http-intake.logs.us5.datadoghq.com` (logs).
  - **Turn:** `api.anthropic.com/v1/messages`.
  - **Tool turn:** the same, two or more requests.
  - **`/usage`:** `GET api.anthropic.com/api/oauth/usage`.
  - **Refresh:** `platform.claude.com`.
  - **With `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` and `DISABLE_TELEMETRY=1`:** start is
    only `/v1/mcp_servers` and `mcp-proxy`. Datadog, event logging, downloads and GitHub stop.
    `/usage` then made no request and showed the plan figures it already had.
- **Codex** (built-in provider, placeholder `auth.json`)
  - **Start:** the `chatgpt.com` paths in Codex item 3, `*.oaiusercontent.com` and
    `ab.chatgpt.com`. The TUI adds `raw.githubusercontent.com`, `api.github.com` and
    `registry.npmjs.org` (update check), plus `releases.openai.com` (daemon).
  - **Turn and tool turn:** a WS to `chatgpt.com/backend-api/codex/responses`. One WS carries
    several `response.create` messages (`previous_response_id` chains them).
  - **`/status`:** `wham/usage` and `wham/rate-limit-reset-credits`.
  - **Custom provider:** start is GitHub (plugins) and `ab.chatgpt.com`; turns go to the base URL
    only.
- **agy** (placeholder token)
  - **Start:** the `daily-cloudcode-pa` RPCs, `www.googleapis.com`, `aicode.googleapis.com`,
    `lh3.googleusercontent.com`, the auto-updater, `github.com` (`HEAD`) and `play.googleapis.com`.
  - **Turn:** `writeTrajectoryAcls` and `streamGenerateContent`.
  - **Tool turn:** two or more `streamGenerateContent`.
  - **`agy usage`:** the start-up RPCs plus `retrieveUserQuotaSummary`.
  - **Refresh:** `oauth2.googleapis.com`.

## What this changes in the design

- **§0 item 1 and §1.3:**
  - **Claude:** default to **mode C**, not A (Claude items 2–3 and the base-URL note).
  - **agy:** gets **mode A** through `CLOUD_CODE_URL`, plus a small mode-C allowlist for
    `www.googleapis.com`, `aicode.googleapis.com` and `play.googleapis.com` (or deny telemetry).
  - **Codex:** stays mode A (custom provider, SSE).
- **§1.4 Codex:** the session headers are `session-id` and `thread-id`. The account id must also be
  in any placeholder `auth.json`. The WS knob is `supports_websockets`, and frames are
  permessage-deflate.
- **§1.5:**
  - Parse usage after decoding `content-encoding` (gzip, br or zstd).
  - Treat Anthropic quota windows generically.
  - Key Codex failover on `error.code`.
  - Do not wait for upstream EOF to finalise a Codex SSE row: record usage at `response.completed`.
    The spike proxy saw base-URL SSE requests stay open after `response.completed`. The exact cause
    was not isolated, so the gateway's tests should cover it.
- **§1.9 runner image:**
  - `NO_PROXY=localhost,127.0.0.1`
  - `SSL_CERT_FILE` (or `NODE_EXTRA_CA_CERTS` for Claude) pointing at a bundle of system roots plus
    the gateway CA
  - Codex: `check_for_update_on_startup = false`, and no TUI daemon
  - Claude: `DISABLE_AUTOUPDATER=1`
  - agy: let the update check fail closed

## Fixtures

All of these are in `internal/gateway/testdata/`. The rules for every file:

- Tokens, emails, account and organisation ids, workspace ids, routing hints, `x-codex-turn-state` (header and WebSocket metadata), cookies, session,
  request and thread UUIDs, `encrypted_content` and `thoughtSignature` are redacted. UUIDs map to
  `00000000-0000-4000-8000-…`.
- `*.exchange.json` holds one request/response header pair. Its `authorization` value names the
  kind of credential the client sent, not the value.
- `manifest.json` gives the expected parsed usage and quota for each stream.

| File | What it is |
|---|---|
| `anthropic/messages-tool-use.sse`, `anthropic/messages-text.sse` | Decoded `/v1/messages` SSE: a `tool_use` turn and the final text turn |
| `anthropic/messages-oauth.exchange.json` | Mode C headers (first-party betas, quota headers) |
| `anthropic/messages-base-url-oauth-file.exchange.json`, `anthropic/messages-base-url-auth-token.exchange.json` | Mode A headers, with the placeholder credential file and with `ANTHROPIC_AUTH_TOKEN` |
| `anthropic/oauth-usage.json`, `anthropic/oauth-usage.exchange.json` | `/api/oauth/usage` (`/usage`) |
| `anthropic/oauth-token-refresh.request.json`, `anthropic/oauth-token-refresh.synthetic-response.json` | The refresh call the gateway must answer, and an answer the CLI accepted |
| `openai/responses-tool-call.sse`, `openai/responses-text.sse` | Custom-provider SSE: a tool call and the final text |
| `openai/responses-base-url-env-key.exchange.json` | Mode A headers with `x-codex-*` quota headers |
| `openai/responses-429-capacity.exchange.json` | Capacity 429 with `retry-after` |
| `openai/responses-websocket-handshake.exchange.json` | Built-in provider WS upgrade (101) |
| `openai/responses-websocket.frames.json` | Decompressed WS text messages: `server_frames` complete and in order, `client_frames` summarised (prompts omitted) |
| `openai/wham-usage.json`, `openai/wham-usage.exchange.json` | `/backend-api/wham/usage` (`/status`) |
| `google/stream-generate-content-tool-call.sse`, `google/stream-generate-content-text.sse`, `google/stream-generate-content.exchange.json` | Cloud Code SSE and its headers |
| `google/retrieve-user-quota-summary.json`, `google/retrieve-user-quota-summary.exchange.json` | `agy usage` quota buckets |
| `google/oauth-token-refresh.request.json`, `google/oauth-token-refresh.synthetic-response.json` | The refresh call the gateway must answer, and an answer agy accepted |
| `manifest.json` | CLI versions, plus the expected usage and quota per fixture |

## Not verified here

- Codex's `auth.openai.com` refresh exchange.
- Behaviour when the gateway returns its own error bodies.
- Very long turns.
- Anthropic five-hour-window headers (absent on this account).

T1.1–T1.3 should record these against their own test upstreams.
