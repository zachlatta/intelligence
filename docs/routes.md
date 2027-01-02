# HTTP Routes and API Reference

> Split from the root `README.md`. Update this file (not `README.md`) when adding or
> changing HTTP or API routes.

## Routes

The read-only MCP tools `show_devbox`, `show_standing_input`, `show_run_access` and
`show_schedule` open [owner review cards](workflows.md). Their embedded forms use a signed
review scoped to the request. For rentals, standing inputs, run access and schedule host
changes the signature also binds the version. Each form calls the same service as the
signed-in page. Only the card receives the private panel address for these decisions.

Every page and read route needs a signed-in account and shows only its own hosts: a page sends a
browser that is not signed in to `/login`, and an API route answers 401. Only `/healthz`, `/readyz`, `/login`, `/bots-shell`,
the account and enrollment routes, the host binaries and the streams (with a host key) are open.

Only Intelligence's own pages may frame a page, `/login` and `/bots-shell` included
(`Content-Security-Policy: frame-ancestors 'self'`, `X-Frame-Options: SAMEORIGIN`, set by `page` in
`internal/web/auth.go`; the service worker sends the same with a Bots page from the device), and
nothing may frame `/settings` (`'none'`, `DENY`). The panels under `/embed/` are made for other apps to
frame, each with its own signed token (Inline review cards, above), and carry neither limit.

- `GET /`: redirects to `/workflows`.
- `/api/bots/...` and `/api/bot-turns/...` cover [bots and their turns](bots.md), including requests for [fixed actions](workflows.md#fixed-actions).
- `POST /api/fixed-actions/{run}/grant` with `{"command": "<command id>"}` and the run host's key
  grants permission to act once per run. A refusal returns `{"granted": false, "why": "..."}`.
- `GET /bots`, `GET /bots/{slug}`, `GET /bots/{slug}/pages/{name}` (and `/bots-next`, which goes there),
  `GET /api/bots/{id}/stream` and `GET /api/bots/stream`: the bot pages and their live streams (Bots, Pages, above).
- `GET /bots-shell`: the static Bots page that the service worker keeps on a device, the same for everyone
  and open without sign-in; `?shell=<hash>` on a script or style sheet asks for that content of it, else 404 (Bots, Pages, above).
- `GET /bots/channels`, `/bots/channels/{channel}`, `/bots/channels/{channel}/{topic}`, `GET /api/comms/stream`
  (`?topic=<id>`) and `/api/comms/...`: Channels, its live stream and its writes (Bots, Channels, above).
- `POST /api/devbox/proposals` `{"reason"?, "repos"?, "quote"?: {"minRamGiB"?, "minCpus"?, "maxHourlyUsd"?,
  "locations"?, "preferFast"?}}`: quotes a burst devbox now, by hand. It makes the
  detector's checks (a quote, from auction listings read at most 5 minutes ago, which the server reads again in the background every 4, within the per-box spend cap, monthly budget headroom, the active-box
  limit, no other pending proposal) but needs no queue pressure, with no Web Push. `quote` overrides
  the account's saved defaults and the env's (`DEVBOXES_MIN_RAM_GIB` and the detector's RAM and
  CPUs, `DEVBOXES_MAX_HOURLY_USD`, `DEVBOXES_LOCATIONS`) for this proposal: whole numbers above 0, a
  price above 0 and at most `DEVBOXES_MAX_HOURLY_USD_LIMIT` (default $1.00/h), known locations only
  (400 otherwise). What the quote used is `limits` in the answer and `spec_json->'limits'` on the
  proposal. Any replacement must meet those limits. A ceiling above the
  default raises the box's spend cap to cover its hard lifetime at the quoted price. 200
  `{"proposalId", "provider", "cpus", "ramGiB", "hourlyUsd", "estTotalUsd", ..., "limits",
  "matches", "closest"}`; when no listing matches, 200 with no proposal, `matches: []`, a `note`
  and `closest` (up to 3 listings, cheapest first: the cheapest over the ceiling, the biggest with
  less RAM or fewer threads, one that fits in another location); 502 when the auction cannot be
  reached; 409 with the check that failed; 503 on a server without devboxes. `reason` is one short
  line on why (at most 140 characters, else 400), needed only when nothing waits that a box could take
  and no machine is full: 422 without it. Every proposal, by hand or not, keeps in `trigger_reason` one
  sentence written at the request: who asked and their reason, what waited, and how full each of the
  account's own machines was, with the reading's age. A machine is full at the workflow queue's CPU,
  memory or load limit (`WORKFLOW_QUEUE_CPU_PCT` and the rest, or the host's own) in its
  newest complete minute (one with no failed reading, as for the queue); with none in the last
  3 minutes it is unknown, never full. Work that arrives later does not change it.
- `POST /api/devbox/allowed-work` `{"workflowId", "repository"}` (a GitHub `owner/name`): that
  workflow's runs there need no login, so they may go to a burst devbox. `DELETE
  /api/devbox/allowed-work/{workflow id}/{owner}/{name}` takes it back: a run that has started on a box stays,
  a queued one goes home. Both answer 204, for the signed-in owner only; read the list from
  `settings` (scope `devbox_work`).
- `POST /api/devbox/quote-defaults` `{"minRamGiB"?, "minCpus"?, "maxHourlyUsd"?, "locations"?,
  "preferFast"?}`: saves the account's quote defaults (`settings`, scope `devbox`, key `quote_defaults`; `{}` clears them),
  checked as above, and answers with the propose form's defaults (`propose_defaults` in
  `GET /api/devboxes`). It replaces the saved row: an absent field is unset, so the server's default
  (and, for RAM, the queue's 64 GiB, or 128 with six runs queued if a listing has it) applies to
  it. `propose_defaults.saved_fields` lists the saved fields alone, so the form saves what was
  entered over them, and its **Reset to server defaults** sends `{}`.
- `PUT /api/devbox/spend-limits/{monthly|box}` `{"usd": 25, "confirm"?: true}`: saves one of the
  account's devbox spend limits; `"usd": null` brings the server's value back (Settings, above). From
  the owner's browser only: 403 for another site or with an `Authorization` header, 401 signed out.
  200 with the limits in force, saved and the server's (`monthlyUsd`, `savedMonthlyUsd`,
  `serverMonthlyUsd` and the same for `box`); 400 for an amount that is not whole cents above 0; 409
  `{"error", "confirmNeeded": true, "fromUsd", "toUsd"}` for a large raise sent without `confirm`;
  503 on a server without devboxes.
- `GET /queue`: what V2 runs pushed, by state ([Merging pushed branches](workflows.md#merging-pushed-branches));
  `GET /queue/releases`: the older queue. `POST /api/merges/switch` `{"on": true|false, "why"?}` starts or stops
  all merging; `POST /api/merges/{id}/retry` `{}` puts a stuck branch back in line, and `POST /api/merges/{id}/remove`
  `{"why"?}` takes a waiting or stuck one out. For the owner's browser only: 200 `{"message"}`, 403, 404 for no
  such branch, 409 for one that is in another state now.
- `POST /api/v2/runs/{id}/merge-inputs` and `POST /api/v2/runs/{id}/merge-inputs/{branch}` `{"container_id"}`
  (host key + `X-Intelligence-Run-Token`): lists and streams the sealed Git bundles of waiting branches assigned to
  merge-agent run `id` (empty list / 404 for any other run).
- `POST /api/queue/items/{run_id}/remove` `{"why"?, "undo"?: true}`: takes a run's change out of the
  merge queue, or puts it back; `POST /api/queue/items/{run_id}/prioritize` `{}`: puts it first;
  `POST /api/queue/stop` and `/start` take `{"repo", "why"?}`. These routes and the settings route
  below are for the owner's browser only. They return 200 `{"message"}` on success, 403 for a
  forbidden request or 404 for a change or repository in no queue.
- `POST /api/queue/settings` takes `{"repo", "mode"?, "stopBotSlugs"?, "reorderBotSlugs"?, "botIds"?}`.
  Send only changed fields. Omit an unchanged grant list and send `[]` to clear one. On a form save,
  include `botIds` mapping each submitted slug to the bot ID displayed when the form opened. This
  mapping is required for every submitted slug when saving `mode` with grants. A missing or stale
  ID returns 409. Reload before retrying. An unknown slug returns 400. A standalone grant change
  without `mode` or `botIds` explicitly grants rights to the current holders of the submitted names.
  `"mode": "land"` also takes `"password"`, the owner's, and `"landBinding"`, the token for the setup
  and rules shown on `/queue/releases`. 403 for a wrong password, 429 after five wrong ones in 15 minutes, 409 when either changed or
  the release login was not checked in the last ten minutes. A change that leaves out `mode` keeps land on,
  and ends the open handovers. `"unwalledHostAllowlist"` `{"<release host>": ["<run host>"]}` replaces the
  whole list of hosts whose runs a release host may test; `{}` clears it, and a bad name is 400.
- `POST /api/queue/check-login` `{"repo"}`: checks the release login, in any mode. 200 with `ok`, `reason`,
  `binding`, `permissions` and `branch` (its `rules` and `bypass`), kept in `repo_queue_settings.land_check`.
  409 if the server and broker disagree on the setup. For the owner's browser only.
- `POST /api/queue/trains/{id}/resolve` `{"why"?}`: settles an unknown push or a delivery whose host
  cannot verify its range. The server reads the branch and returns 409 if the read fails, the push
  window is still open, or a known delivery is missing or can still be watched. For the owner's browser only.
- Lease recovery requires the release authority described under Releases. The owner must stop the queue,
  stop all senders and inspect the protected branch. Send a separate `POST /api/queue/settings`
  with `{"repo", "resolveLease", "observedTip", "sendersDrained": true, "resolution"}` giving the
  lease UUID, observed commit SHA and a reason. The server checks the tip and refuses an active
  sender or insufficient evidence with 409. For a stopped release it checks the push's own deadline and
  whether the branch has the release, too. For a single run's landing with an unknown result it checks that
  its command and its tokens to push are over; where releases run in containers, that is the only lease it clears.
  A lease that is over already is 409 with when. The audited
  action releases only that lease. It leaves the queue stopped and grants no approval. For the owner's
  browser only.
- `POST /api/bot-turns/{id}/queue/{stop|start}` and `/api/bot-turns/{id}/queue/items/{run}/{remove|prioritize}`,
  with the same bodies and answers, from the turn's host: its bot acts with its live agent session (Merge
  queue, above, says who may do what). 401 without one, 403 for what the session or the owner's lists do
  not allow. There is no such route for the settings.
- `POST /api/workflow-runs/{id}/change-bundle` `{"head", "base", "bytes", "sha256"}` with the key of the
  run's host: 200 `{"id", "url", "expiresAt"}`, a URL to PUT that one bundle to; without `url` when it is
  there already. `POST .../change-bundle/{bundle}/complete` `{}` once it is. 400 over 50 MiB, 403 for
  another host's run, 409 for a commit the run asked no sign-off for, 503 without object storage.
- `POST /api/queue/plans/{command}/bundles/{bundle}` `{}` with the key of the host that plan was asked
  of: 200 `{"url"}`, to read a bundle the plan names while it is made; 404 for any other.
- `PUT /api/devbox/max-active` `{"count": 3, "confirm"?: true}`: saves how many of the account's
  devboxes may be active at once, 1 to 50; `"count": null` brings the server's value back. The same
  caller, answer (`maxActive`, `savedMaxActive`, `serverMaxActive`) and errors as the spend limits
  above, with `{"error", "confirmNeeded": true, "from", "to"}` for a large raise.
- `POST /api/devbox/proposals/{id}/approve` `{"idleTimeoutMin"?, "hardLifetimeMin"?,
  "spendCapUsd"?}` and `.../deny` `{}`: the human decides a proposal (browser session only; 404 for
  another account's, 409 once decided or expired). Approving first checks the listing or an equivalent
  is still for sale: 409 if not, which closes the proposal, and 502 if the auction does not answer,
  which leaves it pending; neither orders or costs anything. It then records the box (`state:
  "provisioning"`) and answers at once; the order and install (usually 5 to 10 minutes on a Hetzner
  auction box) run on the server, so closing the page does not cancel them. If the listing sells or
  Robot refuses it (412), the same approval covers up to three replacements in total, cheapest first,
  within 10% above the quoted hourly rate and the spend cap through hard expiry. Sold and refused
  order attempts put the listing on a 24-hour cooldown. Only 412s count toward an account pause.
  A new order ends earlier pauses. Resuming an existing order preserves its original placement time.
  Confirmed failures before purchase cost nothing. An ambiguous order (5xx, lost response or
  missing transaction ID) stops all retries and keeps the estimated cost pending a check in Robot.
  An auction box has 45 minutes to become ready. Create allows up to 30 minutes for delivery,
  which usually takes 3 to 7 minutes but has taken over 15. The remaining time covers installation,
  unlock and readiness checks. An undelivered order fails the box. If Robot delivers it later,
  the orphan sweep wipes and cancels it. After a restart the next process resumes a recorded
  order (`create_lease_until`, `create_resumes`). A clean shutdown before the first
  order POST allows a fresh start. Shutdown between failed attempts ends provisioning.
  `devbox_proposal_status` shows progress through `devbox_state` and `devbox_error`. A failed
  Create marks the box `failed` and removes its ephemeral `hosts` and `host_keys` rows.
- `POST /api/runtime-images` (the build's manifest.json): host key only, from a permanent host
  named in `RUNTIME_IMAGE_PUBLISHERS` (else 403). Records a pushed runtime image and its catalog in
  `images` (Runtime image (V2)): 201 `{"digest", "ref", "version", "created": true}`, 200
  for the same manifest again, 400 for one that cannot be published (says why), 409 for another
  manifest under a published digest. A new image is recorded in `audit`
  (`runtime_image.publish`: its digest, version and host) in the same transaction.
- `POST /api/workflow-proposals/approve-batch` and `/reject-batch` `{"ids": [...]}`: decide up to 10
  pending proposals, or up to 100 changes to bots, at once (browser session only; per-proposal
  `results`; see Proposed workflow mutations).
- `GET /api/devboxes`: the account's pending burst devbox proposals, and its active burst devboxes
  and those from the last 24 hours, newest first, as JSON: `{"configured", "month_spent_usd",
  "month_budget_usd", "proposals": [...], "boxes": [...]}`, each proposal a pending
  `devbox_proposal_status` row (size, price, estimate, caps, reason, repositories, expiry), each box
  a `devbox_status` row with its `events` (history, oldest first), `runs` (active workflow runs) and
  `burst_runs` (queued runs burst-moved onto it). `GET /api/devboxes/stream`: the same, as
  server-sent events (`event: devboxes`), sent at once and again whenever it changes: a state
  change, provisioning step or hourly accrual, or a proposal made, decided or expired (the account's
  devbox topic), a resource report from
  an active box, and a re-read every 15 seconds (with a keepalive) that catches runs starting and
  ending. It sends only when the payload differs from the last.
- `GET /hosts`: at the top, **Devboxes** (`/hosts#devboxes`), shown when the server provisions
  devboxes or the account had one in the last 24 hours: first a **Propose burst devbox** button
  (shown when the server provisions devboxes), with an optional repository and directory to clone,
  a short reason (needed when nothing is waiting and no machine is full), and the specs and price
  to quote (minimum RAM and threads, maximum $/h, locations, fastest CPU;
  empty fields keep the defaults shown as placeholders; **Save as my default** saves them first)
  (`POST /api/devbox/proposals`): it shows the new pending proposal at once, or, when no listing
  matches, a note with the closest listings and **Use these specs** to fill the form, or why it could not
  (a proposal already pending, no budget left, autoscaling not configured), and provisions
  nothing; then each pending proposal, with its
  size, hourly price, estimated cost, spend cap, idle and lifetime limits, why it was proposed, the
  repositories it will clone, when it expires, and **Approve** and **Deny** (`POST
  /api/devbox/proposals/{id}/approve` or `/deny`; the "Approve burst devbox?" push opens it here);
  then each box live from `GET /api/devboxes/stream`, with its state, its provisioning steps (Order, Robot delivery,
  Rescue, Install, Reboot, Unlock, Connect: each step's detail and time on hover) and teardown steps
  (Draining, Wiping, Deleting, Deleted), its CPU, memory and load (linking to `/resources`), its
  active runs, agents and burst-moved runs, its age, idle and hard-cap countdowns, its spend against
  its cap, why it was torn down, its last error, its history, and **End machine** (`POST
  /api/devboxes/{id}/end`), which moves its runs off it, then wipes and returns it; and the month's devbox spend
  against the budget. The hard-cap warning, budget alerts and orphan-sweep alerts open it. Then a
  collapsible tree of hosts > workspaces (with their project, branch and diff stat) > agents (with their status; sub-agents indented; an ephemeral devbox marked **ephemeral**, and
  **draining** while it takes no new work ahead of teardown),
  with links to make a workspace on each host and start an agent in each workspace, and an Archive
  button on each workspace (with its agents) and each agent, through the commands API. Archiving
  that would stop a running agent, or remove a worktree with uncommitted changes, asks again: the
  button turns red and says why, and a second click within 5 seconds archives.
  Hosts start open, and so do workspaces with an agent running or needing attention; workspaces without
  agents are folded under a count. Each host shows its 20 closed workspaces with the newest agent
  activity, and any whose worktree has uncommitted changes; the rest are folded under a count of
  older closed workspaces. The page holds the agents of the workspaces that start open; what is
  folded loads when it is opened (the three routes below), with **Try again** when that fails. A
  link to an older workspace (`/hosts#ws-<host>-<id>`) opens it there. Problems (Paseo not connected, a client not on the server's version)
  show under the host. The tree refreshes in place every 15 seconds and keeps what was opened or closed, as a reload
  does, and the place on the page.
  Above it, Plans shows each login, the hosts using it and when each quota resets. As on the
  Plans page, the bar shows quota left and the line marks time left. For a fixed window with
  enough recent data, the average usage since it started tells whether the quota should last
  until reset and, if it may run out early, when.
- `GET /hosts/{host}/workspaces/{ws}/agents`: one workspace's agents;
  `GET /hosts/{host}/older-workspaces`: a host's older closed workspaces, `limit` (100) from `offset`
  on, or as many as reach the one `through` names; and
  `GET /hosts/{host}/idle-workspaces`: a host's workspaces without agents. Each comes as the HTML list that
  the Hosts page puts in when the reader opens it. Signed-in session only; 404 for a host or
  workspace that is not the account's.
- `GET /schedules`: the account's workflow schedules (Workflow schedules, above):
  each one's workflow, cadence in words, where it runs, next slot, newest firing and run, with
  Approve, Pause or Resume, Run now and Delete. `GET /schedules/{id}`: one workflow schedule, its
  firings and runs, and the form that edits it. `GET /schedules/new[?workflow=<id>]`: the form that
  makes one. A run's page links the schedule that started it.
- `GET /usage?days=7` opens Plans (⌘5). Choose 1 to 365 days of history. Each login shows
  quota left, resets, host and refresh health, sign-in actions, a chart of usage by window and
  weekly peaks (four recent weeks, with older weeks folded). Interrupted agents, login setup,
  hosts, live leases and model groups follow.
- `GET /credentials` redirects signed-in browsers to Plans. The browser keeps the original
  query and fragment, defaulting to `#credentials` for setup. Bookmarks for `#provider-claude`,
  `#provider-codex`, `#provider-antigravity`, `#hosts` and `#leases` work there too.
- `GET /api/usage`: the logins and their windows, as JSON.
- `PUT /api/usage/limit` saves the usage limit on one Plans card in a same-origin
  owner browser session. Send `{"provider":"codex","login":"user@example.com","limitPct":25}`.
  Use a whole number from 0 to 100. An explicit `null` restores the default. An omitted or
  invalid value returns 400. A login outside the viewer’s reported or saved plans returns
  404. Success returns 204 and records `plan_limit.save` in the audit log. Read
  `plan_fees.limit_pct` by provider and login through `/api/sql`. Reported plans also
  include `limitPct` in `/api/usage`.
- `PUT /api/usage/fees` saves a batch from **Edit fees** on Plans in a same-origin
  owner browser session. Send `{"fees":[{"provider":"claude","login":"user@example.com","monthly":"12.50","currency":"USD","renewal":"2032-01-15"}]}`.
  All fields are strings. An empty amount or date clears it. The currency is a three-letter
  code. A successful change returns 204 and records `plan_fees.save` in the audit log.
  An invalid entry (400) or a login outside the account's subscriptions (404) rejects the batch.
- `GET /resources?hours=1` (1 to 2160; it was `/hosts`, which still sends a link with `hours` here), the Host monitoring tab: each host's CPU, memory,
  load, disk busy time and disk throughput charts, its load averages, disk I/O now and filesystems
  (used, free, total), its OOM kills and its agents ranked by CPU, with their most memory and
  commands started. It lists hosts named in `HOST_MONITORING_ORDER` first in that order, then the
  remaining hosts by name (hosts with resource data but no status report after those, also by name).
  Each card has **Archive**; archived hosts get no card and are listed under **Archived hosts**
  (`#archived`), each with **Unarchive** (Archived hosts, above).
  The home page shows each host's CPU, load, memory, disk (and how much is free),
  a busy disk and pressure under its name, and each agent's memory beside it.
- `GET /api/hosts/resources`: each host's newest minute, probe and agents' memory, as JSON.
- `GET /hosts/{host}/workspaces/{ws}/agents/new`: the form that starts an agent in a workspace.
  `GET /hosts/{host}/workspaces/new`: the form that makes a workspace with an agent in it, by
  default a new git worktree of one of the host's repositories (its workspaces' `project_root`s), or
  of a directory typed in. The home page links to both. Each asks what the agent should do, an
  optional title, and the provider (those the host reports available), model, thinking and mode,
  which start as the newest Opus the host's Paseo lists for `claude` (such as `claude-opus-5-6`;
  Opus 5.5 when it lists none newer), medium thinking, `bypassPermissions`. Model and mode are
  picked from the provider's catalog, with "other…" for a name it does not list, and thinking offers the chosen
  model's levels; a provider whose daemon lists no catalog takes free text. The page sends a command to the
  commands API, follows it through `/api/sql`, then opens the new agent's transcript; a failure
  shows Paseo's reason. The prompt takes dictation as the chat box does (below): ⌘D or Enter again
  in an empty prompt starts the agent.
- `GET /login`: signs a browser in, or makes an account, through the account APIs. Its top bar has
  no tabs, as a signed-out visitor can open none of them.
- `GET /account`: the account's hosts (online, archived, when each joined and last used its key,
  with Archive or Unarchive and Remove), how to
  install one, the form that adds a host by its code, and the password form.
- `GET /ended-runs/{day}` (`2006-01-02`) lists [dropped runs](hosts-and-scheduling.md#dropped-runs) first, then other
  ended runs. The page is available even on mornings with no notice.
- `GET /audit`: the audit log in plain words, newest first, 100 a page (linked from Account). Filters:
  `?object=` (an id, or part of an id or name), `?actor=` (a kind, or `kind:id`) and `?steps=1` (every step
  of workflow runs too); `?before=` is the event the page before ended with.
- `GET /hosts/{host}/agents/{id}`: one agent's transcript as turns: messages rendered as Markdown
  (raw HTML shown as text, unsafe links dropped, file-share images loaded inline and other images named), thinking folded to
  a line, and runs of tool calls as a compact list that opens per call (commands with exit codes,
  diffs, reads, writes, searches). Long output is cut, with a link to the whole entry. Search,
  thinking and tool toggles, and Archive (asking again while the
  agent is running), which goes back to `/` once the agent is archived. While the agent is loaded the
  page re-fetches from its last block every 4 seconds and replaces it, so a growing message updates
  in place. A chat box at the bottom sends the agent a message through the commands API: Enter
  (or Steer) steers its running turn, Queue (Alt+Enter) waits for the turn to end, and Interrupt
  (Cmd/Ctrl+Enter) stops it; Shift+Enter is a new line. Messages not yet delivered are listed
  above it, read through `/api/sql`; one that fails says why and comes back into the chat box.
  With `ASSEMBLYAI_API_KEY` set, ⌘D (or Ctrl+D, or the mic button) dictates: the browser streams the
  microphone to AssemblyAI's streaming speech-to-text (`assemblyai-stt-3-7-realtime-agent`, falling back
  to `universal-3-6-pro` if rejected) in English with manual turn mode and domain keyterms (`DICTATION_KEYTERMS`
  appends extra comma-separated terms), and the words appear in the box
  as they are said. With text already in the box they go in at the cursor and stay there. In an empty
  box, ⌘D or Enter again stops and sends them, Edit stops and leaves them to change, Esc drops them.
  On the left, a sidebar of every agent in the workspace (this one marked, sub-agents indented, with
  their status), re-read every 15 seconds, and a link to start another there. On the right, for a git
  workspace, its diff: each changed file with its counts, opening to its lines with old and new
  line numbers, read from `workspace_diffs` whenever the host sends a new one (checked every 5
  seconds). Each panel folds away (its button in the toolbar, or `[` and `]`) and stays as it was
  left; on a narrow screen they lie over the page and start closed. Both read through `/api/sql`.
  Under its title, the agent's resources from `agent_minutes` and `oom_kills`: its CPU time (average
  and peak cores), memory now and at its peak, most processes, commands started and OOM kills, opening to charts of its CPU and memory over its life; re-read every minute while live.
- `GET /hosts/{host}/agents/{id}/resources`: those resources alone, as HTML, for the live page.
- `GET /hosts/{host}/agents/{id}/blocks?from={seq}`: the blocks from a seq on, as HTML, for the live
  page (`X-Epoch`, `X-Agent-Status`).
- `GET /hosts/{host}/agents/{id}/entries/{seq}`: one entry whole.
- `GET /api/hosts/{host}/stream`: a host's stream (WebSocket). Needs `Authorization: Bearer
  <the host's key>`, a key for that host name; else 401.
- `POST /api/hosts/{host}/commands` with `{"kind": "...", "args": {...}, "ttl": "10m"}`: queue a
  command (kinds above; `ttl` from 1s to 24h) for one of the account's hosts. A `send_message` to a
  run without room stays `queued` until it has some, and its `ttl` starts then (The run queue). 202 with the command
  and its `Location`; 400 for a kind or args that do not parse, 404 for a host that is not the
  account's.
- `GET /api/hosts/{host}/commands/{id}`, optionally `?wait=30s` (at most 1m): the command, after
  waiting until it finishes or the wait is up (woken by its update, not polling). 404 for another
  account's host.
- `GET /api/hosts`: the same, as JSON (including any per-host `admissionOverride`).
- `PUT /api/hosts/{host}/admission` with optional `{"maxConcurrentRuns", "cpuPct", "memPct",
  "memPeakPct", "loadPerCpu", "reservedMemoryBytes", "reservedCpus", "note"}`: sets per-host workflow
  queue admission overrides without a redeploy (204; 400 on invalid bounds; 404 outside the
  account or for a host that has not reported yet; accepts browser session or host key bearer). `DELETE /api/hosts/{host}/admission` clears
  the overrides so the host inherits global defaults again (204). Both re-check the queue immediately.
- `POST /api/accounts` with `{"username", "password"}`: makes an account and signs the browser in
  (201); 409 for a taken username, 400 for one that cannot be used or a password under 12 characters.
- `POST /api/session` with `{"username", "password"}`: signs a browser in (204, with the session
  cookie); 401 for a wrong username or password, 429 with `Retry-After` after several failures
  ([Accounts and host keys](architecture.md#accounts-and-host-keys)). `DELETE /api/session` signs it out.
  `DELETE /api/sessions/{id}` signs out any one browser of the account by its `credentials.id` (204;
  404 for one the account does not have).
  Both sign-in and account creation accept an optional `next` local path for session diagnostics.
- `PUT /api/account/password` with `{"current", "password"}`: changes the password, signs every
  browser of the account out and this one in again, and revokes the account's MCP tokens and
  read-only SQL tokens (204).
- `POST /api/host-enrollments` with `{"host"}` (from a host, no account): 201 with `{"id",
  "code", "secret", "expiresAt"}`. `POST /api/host-enrollments/{id}/key?wait=50s` (at most 1m)
  with `Authorization: Bearer <secret>`: 200 `{"key", "host"}` once the code is entered (once only),
  202 while it is not, 404 once it expired.
- `POST /api/host-enrollments/claim` with `{"code"}`: adds the host showing that code to the
  account (200 `{"host"}`); 404 for no such code, 409 for a host name another account holds.
- `DELETE /api/hosts/{host}`: removes the host from the account, with everything it reported (204),
  its saved agent chats and its `broker_lease_hosts` row included. Archive it instead to keep them.
- `POST /api/hosts/{host}/intermittent` `{"intermittent": true|false}`: marks the host as one that
  comes and goes, or not (204; Hosts that come and go, above). A browser session or a host key of
  the same account.
- `POST /api/hosts/{host}/bot-turns` `{"allowed": true|false}`: whether bots' turns may run on the host
  (204; Bots, Which host, above). On: a browser session, or an agent approval token with `bot_edit` and scope `all`; a host key gets 403.
  Off: those, or a host key of the same account.
- `POST /api/hosts/{host}/archived` `{"archived": true|false}`: archives an old host, or brings it
  back (204; 409 while it has active runs; Archived hosts, above). A browser session or a host key
  of the same account.
- `POST /api/hosts/{host}/runtime` `{"runtime": "paseo"|"container"|"both"}`: sets which runtimes
  the host accepts (204, 400 for an invalid runtime, 404 for an unknown host). Owner session only.
  Changes are audited as `host.update`. This complements the automatic `HOST_RUNNER=on` sync
  described in [Host capacity](hosts-and-scheduling.md#host-capacity).

Writes from a browser (everything but the host's own enrollment calls) must come from this
origin (another site's request is refused with 403), and those with a body must send JSON (else
415), which another site cannot send without the server's leave.
- `POST /api/dictation/token` with `{}`: a token for one AssemblyAI streaming session (60 seconds to
  open it, 30 minutes long), minted with the server's key, which the browser never sees: 200
  `{"token", "url", "fallbackUrl", "expiresIn"}`; 503 with no `ASSEMBLYAI_API_KEY`, 502 with AssemblyAI's reason
  when it refuses. Nothing is stored.
- `POST /api/sql` with `{"query": "...", "limit": 1000}`, or `GET /api/sql?q=...&limit=`: one
  read-only query, as the account's own role, so it reads only the account's rows. Returns `{"columns": [{"name", "type"}], "rows": [[...]], "rowCount",
  "truncated"}`, or 400 with `{"error", "hint"?}`: a query that names a column that is not there gets
  the columns of the tables and views it reads as `hint`, and one that names a table that is not
  there where its rows went or the names most like it, so that the next query needs no look-up. At most 10000 rows; the
  query is stopped once it has more than its limit; 5 seconds per query. It takes a
  signed-in session or a host's key (`Authorization: Bearer`, as `intelligence sql` sends it),
  which reads as the key's account through the same role; a request with a key is never read as a
  session, and a bad key is 401. A session reads only from this site's own pages: a request a browser
  marks as another origin's (`Sec-Fetch-Site`, or `Origin` without it) or as a navigation
  (`Sec-Fetch-Mode: navigate`, an address opened as a page) is 403 and runs nothing. A client that
  sends no such header reads as before, and a key or an SQL token reads whatever they say. No answer
  is kept by a browser (`Cache-Control: no-store`).
- `POST /api/bot-turns/{id}/sql` accepts the same JSON and uses the same account SQL pool,
  limits and response as `POST /api/sql` with a host key. The host forwards
  `POST /v2/bot-turns/{id}/sql` from the active bot turn's socket with its host key,
  `X-Intelligence-Run-Token` and `X-Intelligence-Container`. The token must be live and bound
  to that turn and container. Workflow run credentials cannot use this route.
- `POST /api/bot-gates/{id}/sql` is the same for a container bot's running routine gate, whose id is
  its `bot_gate_run` command's: the host forwards `POST /v2/bot-gates/{id}/sql` from the gate
  container's socket. 401 once the gate has ended, 403 for another gate's, container's, host's or
  account's token.
- `POST /api/v2/bot-gates/{id}/credentials` `{"container_id", "generation", "image_digest"}` with
  the host key: that gate container's `irt_` root, for at most 2 minutes. 201 as
  `POST /api/v2/runs/{id}/credentials` answers, without `account_id`; 403 for an unpublished image or
  a gate on another host, 404 for none in the account, 409 for one that is not running or has no container.
- `GET /api/host/binary/{os}/{arch}`: the host binary at the server's version.
- `GET /install-host`: the standalone host installer (`deploy/install-host`) with `HOST_SERVER` defaulted to this server's origin.
- `GET /dictation.js`: the dictation engine shared by the new agent and workspace forms, the new task
  box, the workflow run dialog, the reply to a waiting run and workflow proposal questions. Each uses the small row; `large: true` gives a composer-wide
  action bar instead. It loads `GET /dictation_tap.js`, its AudioWorklet, as a file of its own, since the
  pages' strict policy (`docs/bots.md`, PDW's review app) runs no script from a `blob:`.
- `GET /app-signin/pdw`: where PDW's sign-in returns to, with its script `GET /pdw_signin.js`
  (`docs/bots.md`, PDW's review app); 404 while `PDW_REVIEW_ORIGIN` is unset.
- `POST /api/attachments` with `{"name", "data"}` (base64 file bytes, up to 4 MiB): stores one file
  in `attachments` and answers 201 with `{"id", "reference"}` (see Attachments, above).
- `GET /attachments.js`: the file and image picker shared by the chat box, the new agent and
  workspace forms, the workflows task box, the workflow run dialog, the workflow run reply and
  additional-input boxes and a bot's chat.
- `GET /submitkeys.js`: loaded by every page with its stylesheet. Cmd/Ctrl+Enter in any text box
  sends it: the default button of its form, or, for a box outside a form, the button named by the
  nearest `data-submit` ancestor. A disabled button sends nothing; plain Enter is unchanged.
- `GET /whats-new`: the release notes (What's New, above), marking those the account had not seen.
- `POST /api/whats-new/seen` with `{"ids": ["<entry id>", ...]}` (1 to 200): the account has seen
  those entries (204; marking one again keeps when it was first seen); 400 for an id of
  no entry.
- `GET /whatsnew.js`: loaded by every page with its stylesheet: the unseen count on the What's New
  tab and the note under the top bar.
- `GET /whats-new/media/{name}`: an entry's demo, built into the binary; no sign-in needed.
- `POST /api/login-incidents/{id}/resolve` with `{"note": "..."}` (one line, at most 500
  characters; `{}` is fine): marks a broken login fixed, so the agents waiting for it are resumed
  (204, also when it was already fixed); 404 when the incident is not on the account's hosts.
- `GET /logins.js`: loaded by every page with its stylesheet: the note under the top bar for each
  broken or soon-ending login (`login_alerts`), and the Plans page's interrupted agents.
- `GET /hostalerts.js`: loaded by every page with its stylesheet: the red note under the top bar
  for each host that stopped reporting (the open `host_silent` notices; Silent hosts).
- `GET /pageload.js`: loaded by every page with its stylesheet. On a signed-in page, after its load
  event, it reads the page's navigation timing (`performance.getEntriesByType('navigation')`) and
  posts it once to `POST /api/page-loads` (`fetch` with `keepalive`), with the page's path but not
  its query. When a plain click opens a link to another page of this site, it asks for
  `GET /api/page-probe` at once and every 200 ms until the page is unloaded, at the new page's first
  byte, or for 10 seconds, and leaves its notes in `sessionStorage` for the new page to report
  (`ts/lib/pageprobes.ts`). On every page, signed in or not, it then asks again for each style sheet that was lost
  while the page loaded, as when a phone changes networks: after 0.5, 1 and 2 seconds
  (`ts/lib/pagestyles.ts`).
- `POST /api/page-loads` with `{"path": "/workflow-runs/…", "navigationType": "navigate",
  "ttfbMs": 12.5, "domContentLoadedMs": 80, "loadMs": 120, "durationMs": 121, "workerStartMs": 0,
  "connectMs": 2, "serverWaitMs": 9.5, "responseId": "…", "protocol": "h2", "firstByteAgoMs": 110,
  "probes": [{"sentMs": -2, "serverAtMs": 1704164645000, "backMs": 80}]}`: stores the page
  load in `page_loads` (204) under the route pattern that serves the path (`/workflow-runs/{id}`),
  never the path itself. `workerStartMs`, `connectMs` and `serverWaitMs` are optional (older
  browsers omit them and store NULL), as are the four after them: the id in the page's
  `Server-Timing` header, the connection's protocol, how long before the report the first byte came,
  and at most 60 probes. The server adds the device, the streams' bytes and the hosts' pings itself.
  `navigationType` is `navigate`, `reload`, `back_forward` or `prerender`;
  timings are milliseconds, 0 or more, clamped to ten minutes; 400 for anything else, an unknown
  field or a body over 8 KiB.
- `GET /api/page-probe`: the time the server got the request, in Unix milliseconds, as text. It needs no
  sign-in and uses no database, and is not in `http_requests`.
- `POST /api/bot-chat-openings` with `{"opened": "switch", "source": "saved", "outcome": "ready",
  "shownMs": 31.5, "readyMs": 420}`: stores how long a bot's chat took to open in
  `bot_chat_openings` (204). `opened` is `load` or `switch`, `source` is `memory`, `saved` or
  `stream`, and `outcome` is `ready`, `left`, `hidden` or `failed`; one that is not `ready` has
  `endedMs` in place of `readyMs`, and `shownMs` only if it showed messages. Timings as for page
  loads; 400 for anything else, any other word or an unknown field. `reportId`, a random UUID, is
  optional: a report with one that the account has sent before is not stored again (204).
- `POST /api/page-errors` with `{"message", "component", "version"}`: writes a page that failed to
  draw to the server's log as one line, `page error: …` (204). The browser cuts the message at the
  first thing it quotes, so it holds no chat text. 400 without a message or for a field over 1,000 bytes.
- Signed-in pages are sent with `Cache-Control: no-store`, so going back always asks the server and
  never shows an older version's page. The first page a browser gets also has
  `Clear-Site-Data: "cache"`, which drops the pages it kept before, and sets the cookie
  `intelligence_pages`, so that is once. Storage, cookies and the service worker's own copies stay.
- `GET /localtime.js`: loaded by every page with its stylesheet. Pages show every time in the
  reader's own time zone and locale: the server writes each as an instant
  (`<time datetime="<RFC 3339, UTC>" data-format="…">`, with the time in UTC as its text for a
  browser that runs no script, or `data-datetime` on a chart's SVG label) through `localTime`
  (`internal/web/localtime.go`), and the script rewrites it with the browser's
  `Intl.DateTimeFormat`, titling each `<time>` with the full local instant (relative times such as
  "5m ago" keep their words), also in content a page adds later. No page formats a clock time on
  the server (`TestNoServerFormattedClockTimes`, which reads every package): text stored for a page
  to show (a queued run's reason, a mailbox's error) names its instant in RFC 3339, UTC, which the
  page shows locally. Other API and SQL values stay as they are.
- `GET /ui.css`: the one stylesheet every page shares, with the top bar (`layout.html`) that links the
  pages.
- `GET /workflow_dag.js` and `GET /workflow_dag.css`: the workflow map (Workflows, above), loaded by
  `/workflows`. The script mounts itself into any `[data-workflow-dag]` element.
- `GET /embedded.js`: loaded by a run or proposal page asked for with `?embed=1`, as the workflow
  map's panel frames it. That page has no top bar, opens its links in the window around it
  (`<base target="_top">`), and may be framed only by Intelligence itself (`Content-Security-Policy:
  frame-ancestors 'self'`, `X-Frame-Options: SAMEORIGIN`). The script asks the map to open a linked
  run or proposal in the panel, or (Escape) to close it; opened on its own, the page goes to its
  full version.
- `GET /api/workflow-map/stream`: Server-Sent Events that wake the workflow map (401 signed out):
  `ready` once it listens, then `changed` (at most one per 400 ms) whenever a run, a proposal or a
  dependency between them changes, in any account. Both carry `{}`: the map reads the graph again
  through `/api/sql`.
- `GET /workflows`: in this order, a new task (for workflows triggered by a task: pick the
  workflow, which names its host, with the default first and selected), Needs you, the Workflow
  map (with how many are unfinished and how many need you; Hide map folds it away, remembered in
  the browser; ⤢ expands it to the window), In progress,
  the runs history, and the account's workflows last. Without workflows, a button adds the
  starting one (`workflow.Starting`) on the account's first host. **Needs you** has a card for
  each run waiting on a reply, oldest first: the workflow and run, the start of its note as plain
  text (280 characters at most), its step and how long since its latest `ask` event, with a link
  to the reply box (`/workflow-runs/{id}#reply`). When two or more of them can take a plain reply
  (not on a human sign-off step and not asking for secrets), **Reply to several** opens a panel
  listing those runs, each with a checkbox, its title, its ask's first line and an editable reply;
  a box for one shared reply fills the checked runs' replies (Use for checked runs). When two or
  more of those have an active ask-reply prefill (`workflow_prefill`), **Review N prefilled replies** opens
  the same panel with the drafted replies filled in and those runs checked. **Send selected** posts
  the checked replies to `POST /api/workflow-runs/replies`, which sends each as the run page's
  reply box does, and each run shows Sent or why not; unchecked runs keep waiting with their
  prefills active. The page stops refreshing Needs you while the panel is open, and works at
  390 px wide. **In progress** lists the live runs (finding the
  project, starting, running, queued or stalled), newest first and at most 200: each with its
  step (“Step 2 of 7 · Meets the request”, or where it is in the queue), a bar of its steps, host,
  project and activity line, and above them how many runs are at each place (queued, finding the
  project, starting, each step title across workflows, stalled). The history table shows the host
  and the project's last directory under each run's What.
  Tabs above Runs filter by All, Running, Waiting on dep, Blocked, Queued, Needs you, Stalled,
  Completed, Failed or Canceled, with counts across the account's full run history. The linkable
  `?status=` filter accepts `all`, `running`, `waiting_dependency`, `dependency_blocked`, `queued`,
  `waiting`, `stalled`, `completed`, `failed` or `canceled` (default: `all`). In progress also lists
  runs waiting on or blocked on a dependency.
  Waiting-run banners stay visible on every filter.
  Runs are listed newest first, 50 a page (`?page=2`, with Newer and Older links), so all of
  history is reachable. The search box above them (`?q=`) finds runs, across all pages, that
  hold every word typed, in any case, in their summary or title, prompt, workflow name, status,
  host, project, branch (which holds the run's id) or workspace; `%` and `_` match themselves.
  Both are plain reads of `workflow_runs` and `workflows` through the account's role, the same
  rows `/api/sql` returns. A waiting run's note shows above, whatever page it is on.
  The task composer has a full-width prompt and an action bar for images, dictation (when enabled),
  workflow selection and submission. Cmd/Ctrl+Enter submits; Enter keeps its newline. Images can be
  picked, dropped or pasted, and appear as removable thumbnail chips; image limits open on demand.
  Submission locks the draft while uploading and starting the run; a failure keeps it for retry.
  The task box takes dictation: ⌘D or Enter again in an empty box submits the task.
- Task workflow cards offer Make default (one per account) and Clear default; without a default,
  the task picker keeps creation order. The choice is readable as `workflows.is_default`.
- `DELETE /api/workflows/{id}`: deletes the workflow (204), from its card on `/workflows` or its
  editor, after a confirmation. 409 while any of its runs is still going (cancel them or let them
  finish); 404 for another account's or an already deleted one. The row and its versions stay,
  marked `workflows.deleted_at`, so its runs and their events stay readable (marked “deleted”); it
  leaves the list, the editor and the task picker, stops being the default, and cannot be edited,
  chosen or run again. Email no longer starts it (a reply in one of its runs' threads is ignored),
  and its senders are free for another workflow.
- `PUT /api/workflows/{id}/default` with `{"default": true}` (or `false` to clear):
  chooses the account's default task workflow (204); 404 for another account's workflow.
- `POST /api/workflows/{id}/api-keys` with `{"name"}`: issues a scoped API key (`iwfk_...`) for
  workflow `{id}` (201 `{"id", "workflowId", "name", "prefix", "key", "createdAt"}`, `Cache-Control: no-store`).
  The secret is shown once; only its SHA-256 hash is stored. Requires a same-origin browser session.
- `DELETE /api/workflows/{id}/api-keys/{keyId}`: revokes key `{keyId}` for workflow `{id}` (204, or
  404 if absent) and immediately disconnects any active SSE streams using it. Requires a same-origin
  browser session.
- `PUT /api/workflows/{id}/pdw-access` with `{"expires_at", "approval", "set_up"}` and `DELETE
  /api/workflows/{id}/pdw-access`: grant a V2 workflow read-only PDW until `expires_at` (setting PDW
  up first when `set_up`), renew it, or revoke it; each answers its `workflow_pdw_access` row
  (Secret broker (V2), Read-only PDW for a workflow). Requires a same-origin browser session.
- `GET /shells`: the Shells page, with its script `GET /shells.js`: what open shells ask the owner for (Shell sessions
  (V2) in `docs/runtime-and-security.md`). It decides with `POST /api/secret-approvals/{id}/approve|deny`.
- `GET /proxy-secrets` (the page), `POST /api/proxy-secrets`, `POST /api/proxy-secrets/{id}/grants`
  with `{"workflow_id", "expires_at", "approval", "review_digest"}` and `DELETE
  /api/proxy-secrets/{id}/grants/{grant}`: register a static Vaultwarden proxy secret by item id
  and metadata, grant it to one V2 workflow for up to 7 days bound to the reviewed
  `proxy_secret_workflow_access` row, and revoke that exact grant (Secret broker (V2), Proxy
  secrets from the account page). Requires a same-origin browser session.
- `POST /api/proxy-secrets/{id}/repo-grants` with `{"repo", "expires_at", "approval",
  "review_digest"}` and `DELETE /api/proxy-secrets/{id}/repo-grants/{grant}`: the same for one GitHub
  repository, bound to its `proxy_secret_repo_access` row (Secret broker (V2), Repository secrets).
  Requires a same-origin browser session.
- `GET /api/repository-access?repo=github.com/<owner>/<repo>`: whether the account's GitHub App
  reaches the repository, as `{"repo", "status", "reason", "settings_url"}` (GitHub App engine,
  Access check). It asks GitHub and changes nothing. Requires a signed-in session.
- Scoped workflow API-key routes (all require `Authorization: Bearer iwfk_...`; browser cookies,
  host keys and MCP tokens are not accepted, and workflow API keys are never accepted on `/api/sql`
  or any other route. All errors are JSON; text fields are capped at 1 MiB and bodies at 16 MiB):
  - `GET /api/workflow-api/workflow`: metadata (`trigger`, `apiTrigger`, `steps`, `priority`) of the key's workflow.
  - `POST /api/workflow-api/runs` with `{"input", "title"?, "summary"?, "attachments"?: [{"name", "data"}], "idempotencyKey"?}`
    and optional `Idempotency-Key` header: requires `apiTrigger: true` (else 403); triggers a run
    through the normal queue and startup path (201, or 200 with `Idempotency-Replayed: true` on an
    exact idempotent retry, 409 on a mismatched idempotency payload, 413 if `input` exceeds 1 MiB
    or body exceeds 16 MiB). Optional `title` is a single line of 1–80 characters; when omitted,
    Intelligence derives a readable title after stripping any leading YAML frontmatter. Optional
    `summary` is a single line of 1–280 characters saved as the run's task summary; it is part of
    the idempotency payload.
  - `GET /api/workflow-api/runs?status=&limit=&cursor=`: lists runs of this workflow, newest first.
  - `GET /api/workflow-api/runs/{id}`: one run's state, steps, events (including `apiKeyId` / `apiKeyName`) and agents (404 outside this workflow).
  - `GET /api/workflow-api/runs/{id}/transcripts`: the run's agents and their transcript metadata:
    `limit` (`agent` or `run`) on one that was cut short, `host` on one that is not on the run's, and a
    `note` when a V2 run's are missing, with why.
  - `GET /api/workflow-api/runs/{id}/transcripts/{agentId}?from_seq=&after_seq=&limit=`: one agent's
    synced transcript entries (404 if the agent does not belong to this run). Poll with `from_seq`
    (inclusive) rather than `after_seq` to observe in-place growth of the newest streaming entry.
  - `GET /api/workflow-api/runs/{id}/stream` (optional `Last-Event-ID` header, `?after_event_id=`,
    `?include_transcripts=true|false`): resumable Server-Sent Events stream of `run`, `run_event`,
    `transcript`, `done` and `error` events. Each `run_event` and `transcript` event carries a
    composite `id` (`v1:<eventID>;<agentID>=<epoch>:<seqStart>:<seqEnd>:<textLen>,...`) so
    reconnecting with `Last-Event-ID` skips already-delivered events and transcript entries. Keeps
    open for a short grace window after completion to deliver final synced transcripts before `done`,
    and closes immediately with `event: error` if the key is revoked or the workflow is deleted.
    Reconnect once with the last `id` as `Last-Event-ID` after `done` to collect any late transcript
    lines synced after the grace window.
  - `POST /api/workflow-api/runs/{id}/cancel` with `{}` or [cancel fields](hosts-and-scheduling.md#dropped-runs),
    `/retry` (requires `apiTrigger: true`, else 403; takes
    `{"withoutEnvironment": true}` too),
    `/resume`, `/start` (body `{}`), and `/reply`, `/input` (body `{"text", "attachments"?}`, text
    capped at 1 MiB): control a run of this workflow using the same engine methods as the web UI.
    Every API-key action records `api_key_id` on its event and names the key in messages to the
    orchestrator (including an explicit non-Zach notice at sign-off steps).
- `GET /workflows/{id}`: the editor: the host and trigger, how the project is found, the orchestrator, and
  the steps (add, reorder, edit, remove), or the definition as JSON. Saving makes a new version.
  A model variant's editor names the workflow it follows, with Detach; any other has Make model
  variant (Model variants, above).
  A project that is always the same repository is picked from those the workflow's host reported
  (its workspaces' `project_root`s), or typed. The “Run this workflow” dialog takes the run's task;
  with `ASSEMBLYAI_API_KEY` set, its mic button or ⌘D/Ctrl+D uses the shared dictation controls.
- `GET /workflow-runs/{id}`: a run. At the top, a stepper over the project finder and every step:
  each step's state (done, skipped, sent back, running, asking you, failed), how long the run
  spent on it (summed over its visits, each visit in the tooltip; the current step so far), and
  what the run is doing now. Below it, **Activity**: the live chat of the run's agents (the
  stream below), with tabs for each agent. Beside it, while the run waits, the orchestrator's note
  with a reply box (and Approve sign-off on a sign-off), or, while it works, **Additional input**;
  both take dictation. The side column has the request, the agents, each step's instructions and
  events, and What happened.
- `GET /api/workflow-runs/{id}/stream`: Server-Sent Events that keep the run page live, read
  through the signed-in account's read-only role (401 signed out, 404 for a run it cannot see).
  `run` (status, step, current activity) first and on every change; `agents` (the run's agents in
  tree order, each with its role and transcript link) first and on every change, with a `note` when some of what
  they said is missing, or why none of it is there; `run_event`, each
  of `workflow_run_events` rendered as the page shows it, with its step titles and whether it is
  a move; `blocks`, each agent's transcript as the transcript page's blocks (a message, reasoning,
  or a run of tool calls folded to one line each), starting from its last 150 entries, then its
  tail again whenever the transcript changes (`from`: the blocks it replaces start there; `reset`:
  a new transcript replaces all of them); `ready` once that is sent; and `done` a few seconds
  after the run finishes. Each event that moves the stream on has an id; reconnecting with it as
  `Last-Event-ID` sends only what came after. It reads what `/api/sql` can read: a push of it, not
  a new kind of state.
- `POST /api/workflows` with `{"name", "description", "definition"}`: 201 `{"id", "version": 1}`;
  400 for a definition that cannot run. `PUT /api/workflows/{id}`, the same body: the next version.
  Either takes an optional `"variantOf"` (a source workflow's id, or `""` for none): Model variants, above.
- `POST /api/workflow-runs` with `{"workflowId", "input"}`: starts a run on the machine with the
  most room (201, with its `Location`), or queues it while none has room (The most room, above); 400 for a workflow
  saved without one. Optional `"dependsOn"` (run or run-proposal UUIDs) and
  `"dependencyCondition"` make it a dependent run (Dependencies, above); optional `"repo"` skips the
  project finder (Explicit repository, above); optional `"withoutEnvironment"` starts a V2 run without
  its repository's environment (Repository environments (V2), above).
- `POST /api/workflow-runs/{id}/start-anyway` with `{}`: a human browser session's override for a
  `dependency_blocked` run: marks its dependencies overridden and releases it (204; refused for any
  key; 409 for a run that is not blocked).
- `POST /api/workflow-runs/{id}/dependencies` with `{"dependsOn", "dependencyCondition"?}`: adds
  upstream dependencies to a `waiting_dependency` run (204; 400 for a cycle or an unknown id, 409
  for any other status).
- `POST /api/workflow-runs/{id}/start` with `{}`: starts a queued run now, ahead of its queue and
  whatever its host's load, or sends a run's queued start retry the same way (it still counts as
  a retry) (204; 409 for a run that is not queued, or a retry still in its backoff, past its
  deadline or whose host is not ready).
- `POST /api/workflow-runs/{id}/host` with `{"host"}` (one of the account's hosts, or `"auto"`):
  moves a run that has not started to that host in place, the same run and approval (200
  `{"message"}`; 400 for a host not the account's or without the run's repository, 409 for a run
  that has started or is already there). Requires a same-origin browser session (Moving a queued
  run, above).
- `POST /api/workflow-runs/{id}/retry` with `{}` or `{"withoutEnvironment": true}`: starts a new run of a failed run's workflow (latest
  version) with the same input (201 `{"id"}`, with its `Location`; 409 for a run that is not failed,
  already retried, or whose workflow was deleted). Requires a same-origin browser session.
- `POST /api/workflow-runs/{id}/input` with `{"text"}`: records a follow-up and queues delivery
  to the orchestrator of a running or stalled run (204; 409 if the run is waiting for a reply or
  has no active orchestrator), from a same-origin browser session. With a host's key
  (`intelligence workflow input`) it is an agent's input instead (Input from agents, below):
  `{id}` may be a prefix of the run's id, `X-Paseo-Agent-Id` names the agent, and it answers 200
  `{"message", "runId", "status"}`; 403 during a human sign-off, 409 past the per-run limit or for
  a run waiting on a reply, 404 for another account's run.
- `POST /api/workflow-runs/{id}/reply` with `{"text", "approve"?, "hold"?, "askEventId"?}`, or `{"choice", "askEventId"}` to reply with the text of that ask's choice of that key (400 for a key it does not offer): answers the note the run waits on (204; `hold`, with `approve`, is a run to land after: Approved changes and holds; when `askEventId` is given and is no longer the run's open ask (it asked again, or that ask was answered and the run has stalled since), 409 `"This question was answered. Here is the new one."` so an inline answer never lands on a newer question;
  409 when it waits on none). `"approve": true` is valid only on a sign-off step and also records a
  `signoff_approved` event (empty text becomes “Approved”).
- `POST /api/agent-tokens` with `{"scope", "scopeValue"?, "workflows"?, "actions", "launchRepos"?,
  "ttl"?, "reason"?}` and a host's key: an agent asks for an agent approval token (201 `{"id",
  "approvalURL", "claimSecret", ...}`). `POST /api/agent-tokens/{id}/claim` `{"claimSecret"}` with
  the same host's key: 200 `{"id", "token", "expiresAt", "scope", "scopeValue", "actions",
  "workflows", "launchRepos"}` once, 202 while pending. `POST /api/agent-tokens/{id}/approve`
  `{"scope"?, "scopeValue"?, "workflows"?, "actions"?, "launchRepos"?, "ttl"?, "note"?}`, `/deny`
  `{"note"?}` and `/revoke` `{"reason"?}`: signed-in browser only. With the token
  (`Authorization: Bearer iapt_...`) only: `GET /api/agent-token`, `POST /api/agent-token/revoke`
  `{}`, `POST /api/agent-token/runs/{id}/approve|deny|reply|input|escalate|cancel|hand|raise-cap` `{"text"?, "hold"?}` (for cancel, see [Dropped runs](hosts-and-scheduling.md#dropped-runs)), `POST
  /api/agent-token/proposals` (the JSON of `POST /api/workflow-proposals`, for a routine, model group or plan the token covers), `POST
  /api/agent-token/proposals/{id}/approve|reject|edit|withdraw`, `POST
  /api/agent-token/workflows/{id}/runs` `{"input", "repo"?, "dependsOn"?, "dependencyCondition"?}` with an `Idempotency-Key` header
  (launch) and `POST /api/agent-token/workflows` `{"name", "description"?, "definition"}` (create)
  (Agent approval tokens, above). `GET /agent-tokens`: the page; `?token=<id>` adds and opens that token.
- `POST /api/workflow-runs/replies` with `{"replies": [{"runId", "text"}]}` (1 to 50 different
  full run ids): same-origin browser session only, like `/reply`, with no MCP or API-key path.
  Sends each reply through the same engine call as `/reply` (without `approve`), each in its own
  transaction, so one refusal does not stop the others, and answers 200 `{"results": [{"runId",
  "status", "message"?}]}` in request order: `sent` (a `reply` event, as from the run page),
  `conflict` (it no longer waits on a reply), `not_found`, `needs_individual` (it is on a human
  sign-off step or `parked_signoff`, or asks for secrets a plain reply would dismiss: answer it on
  its page) or `error` (for example empty text). 400 for a bad or repeated id. The Needs you bulk
  reply panel calls it.
- `POST /api/workflow-runs/{id}/secrets` with `{"secrets": [{"id", "value"}], "text"?, "approve"?}`:
  same-origin browser session only (`Cache-Control: no-store`). Seals every value the ask the run
  waits on requested and resumes the orchestrator with how to fetch them, never the values
  (Temporary secrets, above); `"approve"` as on `/reply`. 204; 503 without
  `INTELLIGENCE_SECRETS_KEY`, 404 for another account's run, 409 when the run waits on no secrets,
  400 when a value is missing or also pasted into `text`.
- `POST /api/workflow-runs/{id}/secrets/{secret}/delete` with `{}`: wipes a stored secret now (204;
  409 if it holds no value).
- `POST /api/workflow-runs/{id}/secrets/fetch` with `{"name"}` and `Authorization: Bearer <the
  run's host's key>`: `intelligence secret`. Answers `{"id", "name", "value"}` (`Cache-Control:
  no-store`) and records the fetch; 404 for a run not of that host and account, 409 when the
  secret is not given yet, wiped, expired or the run has ended, 503 without
  `INTELLIGENCE_SECRETS_KEY`.
- `PUT /api/workflow-runs/{id}/handover?command=&head=&saved=&made=&bytes=&sha256=` with
  `Authorization: Bearer <host key>` and a git bundle as the body: a burst devbox stores the branch of
  the run on it, for its `devbox_save_branch` command ([Moving a run off a burst devbox](architecture.md#moving-a-run-off-a-burst-devbox)). 403
  from any other host, or unasked; 413 over 128 MiB; 400 when the body is not as announced, 409
  without `INTELLIGENCE_SECRETS_KEY`.
- `GET /api/workflow-runs/{id}/handover[?id=]` with `Authorization: Bearer <host key>`: that bundle, for
  the run's home host only (403 otherwise; 409 once collected, replaced or expired). `X-Handover-Branch`,
  `-Head` and `-Sha256` describe it. The bytes are in no SQL answer but sealed.
- The devbox session relay (`deploy/devbox/README.md`), each with `Authorization: Bearer <host key>`:
  - `POST /api/devbox-sessions/offer` `{"files": [{"kind", "path", "bytes", "sha256"}], "others", "never", "counted", "ageMs"}`, an
    active burst devbox only (403): `{"on", "states", "waiting"}`, for each file `wanted`, `held` (sealed
    here), `saved` (on a permanent host) or `refused` (over a limit, badly named, or without a sum as the box
    cannot send it), and how many copies of the box's are held. `others` counts files it cannot name, `never` those of them that no try can save (a file has its own `never`), `counted` is
    the box's own count of its session files then, and `ageMs` how long ago it looked.
  - `PUT /api/devbox-sessions` with the file as the body and those four fields as a query in
    `X-Session-File`: 400 for a bad name or a body not as announced, 413 over a limit, 409 when nobody collects.
  - `POST /api/devbox-sessions/collect` `{}`, a permanent host only: `{"copies"}`, those that wait for it.
  - `GET /api/devbox-sessions/{id}`: one's bytes, and `POST /api/devbox-sessions/{id}/collected` `{"bytes",
    "sha256"}`: it is on disk. Both 403 for any host but the one the file goes to, and
    for that one once it may collect no more (archived, removed, ephemeral or intermittent).
- `POST /api/v2/runs/{id}/credentials` with
  `{"container_id", "generation", "image_digest"}` and `Authorization: Bearer <the host key>`: a
  container's `irt_` root (Run credentials, above). 201 `{"credential_id", "token", "generation",
  "hard_expires_at", "idle_timeout_seconds", "account_id"}` (`Cache-Control: no-store`); 403 when `image_digest`
  is not a published runtime image (`images` of `kind = 'runtime'`: the container-image allowlist, checked
  before anything is minted) or for a run placed on another host, 404 for none in the account, 409 for one ended, not on the `container`
  runtime, or held by a newer generation.
- Personal boxes' routes (Personal boxes in `docs/runtime-and-security.md`), each with the key of a connected permanent
  host: 403 for a burst devbox, a host with no live stream, or a call from inside a container. Reads are SQL. A host key
  with the header `X-Box-Read` may send `POST /api/sql` one query, the box list that `intelligence shell list` uses.
  - `POST /api/boxes` `{"request", "repo", "branch"}` (`request` is a UUID, and the same one again answers with the same box; both
    others may be empty): 201 with the box, `ID`, `Generation`, `Phase` and the rest. 400 for a bad name, 409 when the GitHub App
    does not reach the repository or no runtime image is published.
  - `POST /api/boxes/{id}/stop`, `.../resume` and `.../remove`, each with `{"generation"}`, and for `remove` the `manifest` of the
    stopped files: 200 `{"accepted": true}`. 409 when the box has changed since or is not in a phase that allows it.
  - `POST /api/boxes/{id}/attach` `{"generation", "terminal"}` (`terminal` empty for a new one) and `.../exec` `{"generation", "args"}`:
    201 `{"Token", "Terminal"}`, a ticket for one display that ends in 20 seconds.
  - `GET /api/boxes/display`: the WebSocket that carries a terminal's binary frames (`internal/boxwire`), for the caller and for
    the box's host, each with its ticket in `X-Box-Ticket`.
  - `POST /api/boxes/sync` `{}`: what the calling host should run, stop or remove; it also says that the host can run boxes.
    `POST /api/boxes/report`: what it found of one (`boxwire.Report`).
- `intelligence shell --local`'s routes (Shell sessions (V2) in `docs/runtime-and-security.md`), each with the host key:
  - `POST /api/v2/shells` `{"id", "repo", "secrets"}` (empty for none; `id` is a UUID that the host chooses, so that it
    can end a session whose answer it never got): opens a session on the calling host, and asks the
    owner for read-only PDW and each proxy secret that waits for them. 201 `{"id", "image", "repo", "providers",
    "access", "approve_at"}`, with `repo` the URL to clone, `access` each one's `{"name", "pdw", "status"}` (`granted`,
    `awaiting_approval`, `per_use`, `denied`, `unknown` or `unavailable`) and `approve_at` the Shells page; 400 for a name that is no GitHub repository or could
    be several, 403 for a burst devbox, 409 when the GitHub App does not reach it (with why and where to
    change that), no runtime image is published or the id was used or ended before, 502 when GitHub did not answer.
  - `POST /api/v2/shells/{id}/credentials`, as `POST /api/v2/runs/{id}/credentials` for the session's container:
    403 for one of another host, 404 for none in the account, 409 for one that has ended.
  - `POST /api/v2/shells/{id}/end` `{"reason", "exit_code"}` (`exit`, `failed` or `lost`): it is over, and its
    credential revoked. 200 `{"ended": true}`, also when it had ended before, which stands, or was never opened, and then cannot be; 404 for one that is
    not the calling host's.
- `POST /api/v2/run-credentials/heartbeat` `{"container_id"}`, `.../revoke` `{"container_id",
  "reason"}` (`container_exit`, `manual` or `anomaly`) and `.../gateway-tokens` `{"container_id",
  "providers", "routes", "budget_usd", "cap_tokens", "ttl_seconds"}`, each with the host key and the root in
  `X-Intelligence-Run-Token`: 401 for an unknown, revoked or expired root, 403 for another host or
  container, 409 for a run whose gateway access was revoked. `POST /api/v2/hosts/gateway-tokens`
  `{"providers", "routes", "budget_usd", "cap_tokens", "ttl_seconds"}` with the host key: a
  host-scoped `igt_`. Both gateway routes take an optional `cap_tokens` and answer 201
  `{"credential_id", "token", "host", "providers", "routes", "budget_usd", "cap_tokens",
  "cap_source", "expires_at"}`.
- `POST /api/gateway-tokens` `{"name", "host", "providers", "ttl_days", "cap_tokens",
  "budget_usd"}`: signed-in browser session only (a host key gets 401). A client gateway token
  (Run credentials, above). 201 `{"credential_id", "token", "name", "host", "providers", "routes",
  "budget_usd", "cap_tokens", "cap_source", "expires_at"}` (`Cache-Control: no-store`); 400 for a
  bad name, a provider other than `claude`, `codex` or `antigravity`, `routes`, or `ttl_days` out
  of 0 to 3650; 404 for a host not in the account. `POST /api/gateway-tokens/{id}/revoke` `{}`
  ends it (or any of the account's gateway tokens).
- `POST /api/workflow-runs/{id}/gateway/revoke` with `{}` (`?hard=1` to cut streams in flight):
  signed-in browser session only (a host key gets 401). Revokes every live gateway token of the
  run and stops new ones being minted for it (Run credentials' kill switch, above). 200
  `{"revoked": <live tokens revoked>, "hard"}`; 404 for a run not in the account.
- `POST /api/broker/logins` with `{"provider", "login", "file"}` and `Authorization: Bearer <a host
  key>`: `intelligence broker enroll`. Seals `file`, the provider's credential file, as the
  account's broker login (Subscription broker, above). 201 with the login (`id`, `provider`,
  `login`, `status`, `accessExpiresAt`, `loginExpiresAt`, `nextRefreshAt`), never its tokens; 400
  for a bad provider, login or file, and for a file that names another email than `login` (compared
  without case; an alias is another email); 403 for a burst devbox (`hosts.ephemeral`); 503 without
  `INTELLIGENCE_SECRETS_KEY`.
- `POST /api/broker/leases` with `{"host", "hours"}` (default 8, at most 24): signed-in session
  only. Leases every usable broker login to one of the account's hosts, or extends its live
  leases; `{"leases": [...]}` without files. 404 for a host not in the account.
- `POST /api/broker/leases/revoke` with `{"host", "reason"}` (`teardown` or `manual`, the
  default): signed-in session only. Ends every live lease of the host; `{"revoked": n}`.
- `POST /api/broker/hosts` with `{"host", "providers", "leaseHours", "pdw"}`: signed-in session
  only (**Lease to this host** on Plans under Hosts). The broker leases the host those providers' logins on
  its own and renews each lease before it ends (`broker_lease_hosts`); with `"pdw": true` the host
  also gets read-only PDW (Subscription broker's PDW access, above). A new host defaults
  to `["claude", "codex"]`, 24-hour leases and no PDW access; on a host already there, an omitted
  `providers` or `pdw` keeps what it has, so turning PDW access on is `{"host", "pdw": true}` and
  editing providers leaves PDW access as it is. Answers the host's settings (`host`, `kind`,
  `providers`, `leaseHours`, `enabled`, `pdw`). 404 for a host not in the account, 400 for an
  unknown provider or `leaseHours` outside 1 to 24.
- `DELETE /api/broker/hosts/{host}`: signed-in session only. Stops leasing to the host and ends
  its leases and PDW token (`policy`); its next sync wipes its files.
- `POST /api/broker/leases/sync` with `{}` and `Authorization: Bearer <the host's key>`: the
  devbox's lease sync. `{"leases": [{"provider", "login", "plan", "slot", "active", "expiresAt",
  "accessExpiresAt", "loginExpiresAt", "file"}]}` (`file` is base64 of the access-token-only
  credential file; `Cache-Control: no-store`); an empty list for a host with no live lease. An
  active devbox also gets `"git"` (its GitHub credentials), and a host with PDW access `"pdw"`:
  `{"basePath", "clientName", "token", "tokenId", "expiresAt"}`, its key to the read-only PDW route at
  that path of this server (next; `tokenId` is PDW's id for the token behind it; a PDW failure leaves it out and is logged, never failing the sync). With
  `DEVBOXES_PDW_INGEST_SECRET`, an active devbox also gets `"pdwIngest"`: `{"baseUrl", "secret",
  "account"}`, its upload-only key, and may send `{"sessionUploader": {"running", "lastPassAt"}}`
  instead of `{}`, kept on its `devbox_instances` row. 503 without `INTELLIGENCE_SECRETS_KEY`.
- `GET /api/host-pdw/api/tools` and `POST /api/host-pdw/api/tools/{tool}`, with `Authorization: Bearer
  <client>:<the key of the host's lease sync>`: PDW's tools API for that host, read tools only (PDW
  access, above). The answer is PDW's. Its own refusals are `{"error": {"code", "message"}}`: 401
  `unauthorized` for a key that has ended, 403 `read_only` for any other tool, 413 over 4 MiB, 502
  when PDW cannot be reached, and 503 when no issuer is set or PDW refused the token (try again in a
  minute).
- `POST /api/workflow-runs/{id}/cancel` with `{}` or [cancel fields](hosts-and-scheduling.md#dropped-runs): ends the run and
  stops its agents (204; Stopping an ended run's agents, above).
- `POST /api/workflow-runs/{id}/moves` with `{"move", "directory", "step", "summary", "why",
  "note", "deliverable", "into", "secrets", "blockedBy", "change", "check", "verdict", "gate", "work", "tag", "by", "nothing", "finish"}` and `Authorization: Bearer <the run's host's key>`:
  `intelligence workflow`, which reads `change` (an ask's or review's commit, base and patch),
  `check` (how a V1 run's rebased commit stands against the approved one), `work` (the commit or
  report a V1 gate's verdict is on) and `finish` (a V1 run's own commits against its base branch) from
  the worktree. `tag` is a release tag's review with an `ask`, and its proof or result with a `land`
  (see [Release tags](workflows.md#release-tags)).
  `landed` takes `by` (the run that landed this one's commits) or `nothing` (why nothing was to land). Answers
  `{"message"}`, what the agent reads next; 400 or 409 (with the reason as the message) for a move
  that cannot be made, 404 for a run not on that host.
- `POST /api/workflow-runs/{id}/test-attempts` starts or finishes a diagnostic Go observation. The run socket adds the host key, current run credential and container binding. Send an `attempt` UUID, then the same UUID with `exit` and `report` (see Test observations in `docs/workflows.md`).
- `POST /api/workflow-runs/{id}/live-checks` and `POST /api/live-checks/{id}/close`: record a run's
  live check, and close an open one (Its live check, above).
- `GET /workflows/email`: the mailbox (connect, the account holder's own addresses, disconnect) and
  what each email did.
- `POST /api/gmail/sign-in` with `{}`: `{"url", "paste"}`, Google's consent page; `paste` when the
  client is a Desktop one, whose redirect to `http://localhost` does not load and is pasted back.
  503 when email triggers are off.
- `GET /gmail/callback`: where Google sends a web client's browser. The page posts the code
  from this origin to the JSON endpoint that connects the mailbox.
- `POST /api/gmail/connect` with `{"code", "state"}` or `{"url"}` (where Google sent the browser):
  connects the mailbox, `{"address"}`; 400 for a sign-in started by another account or expired.
- `PUT /api/gmail/owners` with `{"owners": [addresses]}` (204), and `DELETE /api/gmail` (204;
  its emails stay).
- `GET /healthz`: `{"status":"ok","version":"<commit>","database":"ok"}`, 503 when the database is
  unreachable.
- `GET /readyz`: `{"status":"leading","version":"<commit>"}` from the server that requests go to; 503, with `standby`,
  `aside` or `left`, from one that another replaces or that is about to replace one (see [Deploy](configuration-and-deploy.md#deploy)).

Pages read through SQL and write through the API (see `AGENTS.md`).

Workflow prompts (including saved workflows) tell agents to publish images and Markdown reports
with public, unguessable links, using the `file-share` skill on the agent's host. New files go to
`https://files.hackclub.com` for Hack Club work, and to `https://files.zachlatta.com` for the account
owner's personal projects, for what must stay off Hack Club infrastructure and when it is unclear. The
account owner's request comes first, then a host that the saved step names. An existing file is replaced
on its current host. This overrides the skill's restricted-delivery default. Agents verify the hash
and anonymous access, embed images with Markdown image syntax, and link Markdown reports uploaded
as `text/plain; charset=utf-8` so they open in the browser. They also rewrite local file references
inside those reports. File delivery is allowed in any step, including sign-off, unless that step
explicitly forbids uploads; it is an exception to the external changes deferred to landing.
Donor, contact, financial and student data stay restricted to the verified recipients specified
by the request or saved workflow, or to Zach by default, and are linked as text unless Zach explicitly asks to publish that data or
an authorized sharing manager requests publication as described below. So do internal metrics (counts, rates or spend,
even aggregate) and every internal report, even one with no metrics: audits, reviews, walkthroughs of
runs, agents, workflows or incidents, and anything naming security weaknesses or credentials. Agents verify anonymous access returns 401 for
these private files. A worker explicitly barred from uploading preserves artifacts for an authorized
step. No upload credentials are held by the app.
For existing links, an authorized request to make the file public authorizes its current
contents. Zach can authorize publication. For others, sharing authority must come from Zach's instructions or the owning workflow, including a workflow that creates collateral for their role to share externally. Honor any workflow sign-off gate. Viewing access alone is insufficient.
No request to make an existing link public permits redacting, trimming, rewriting, swapping maps or media, rebuilding or re-uploading. If authority is missing or sign-off is pending, leave the files and access untouched. Ask Zach whether to open the existing link as-is when his decision is needed.
Follow file-share for access changes and give the requester the original link and public notice.
Sharing-policy review must never redact, trim, rewrite, rebuild, swap maps or media, or re-upload content to satisfy a restriction. If public access lacks authorization under the defaults, correct only allowed_emails on the existing bytes, honoring the specified recipients. If public access is authorized, preserve it and at most add a missing notice to the message.
Public Git review governs Git contents. Keep private deliverable URLs out of public repositories,
issues and pages.

Every step's prompt (saved workflows included) also says that a run whose result is a deliverable
for Zach (a report, investigation, answer, proposal, plan, deck or analysis) rather than landed code
or a change to hosts or services ends with that deliverable emailed to him from the zrl-bot mailbox,
as the `zrl-bot-email` skill says, in any repository and even when nothing lands: the full
substance in the body, with file links. Earlier steps draft it; only the last step (or, when the
run ends early, a worker started before the run is failed or skipped to its end) sends it, once:
first it searches zrl-bot's sent mail from the run's request date (by subject, by the report's URL
and in the request thread) and inspects every match. The run's final summary names the sent
message, or the earlier one that already delivered it. The app never sends mail itself: its only
mail credential is the read-only token of an email trigger's mailbox (above).
Notes, step reports and transcripts render images from both file shares inline; other image origins and local
paths remain placeholders. Existing local-path notes must be republished by an agent on the host
that still holds the files; the server cannot recover them from a path alone.
