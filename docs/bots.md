# Bots

> Split from the root `README.md`. Update this file (not `README.md`) when changing
> bots, routines, goals, lanes, channels, or bot turns.

### Bots

Bots are persistent, specialized AI teammates the account owns (`internal/bot`): the data model,
storage, API and CLI, the execution engine that runs their turns and routines on enrolled hosts
(Execution, below), the bot pages with their live stream (Pages, below), and the V2 container
runtime, which runs each turn in a fenced run container of its own (V2 container turns, below).

**A bot** has a `slug` (`^[a-z0-9][a-z0-9-]{0,47}$`, unique among the account's live bots), a name
and role, at most one `is_primary` bot per account (its chief of staff), explicit foreground
(`provider`, `model`, `thinking`) and background (`bg_provider`, `bg_model`, `bg_thinking`) models,
each of which can instead be a model group (Model groups, below):
`model_group_id` and `bg_model_group_id` name one of the account's `model_groups` (the API takes
`modelGroup` and `bgModelGroup` as its token, name or id; `""` clears it). With a group, a new
session takes the group's best eligible provider, model and thinking as it starts and keeps them
(Execution, below), and a fixed provider/model given as well is only the fallback for when nothing in
the group is eligible; without a group, the fixed model is required. `prefer_model` and
`bg_prefer_model` (`preferModel`, `bgPreferModel`; false unless set) turn that round: the fixed model
is the bot's preferred one, run whenever it can, and the group is its backup. Each needs both a fixed
model and a group (400), and goes back to false when the group is cleared. A background with neither a group nor a model follows
the foreground. A group a live bot uses cannot be deleted (409). Then
a `runtime` (`paseo`, V1, or `container`, V2), an optional `host` (without one, and without `keep_host`, each turn goes to the allowed host with
the most room: Which host, below), `repo` (a checkout's absolute
path) and `repo_url`, a `notify_policy` (`all`, `important` (default: normal and urgent),
`urgent_only` or `none`), `quiet_hours` (`{"start":"22:00","end":"07:00","tz":"<zone>"}`, which
hold back all but urgent notices), `max_turns`, how many of its turns run at once (Lanes, below), and `max_goals`, how many of its goals do (Goals, below). Every bot gets full PDW access (all PDW tools; PDW's own review
gate and auto-approval policies still govern mutations), with no per-bot capability checkboxes.
Deleting a bot archives it: its unfinished turns are canceled, its routines end, and its files and
history stay readable.

**Files.** Each bot has its own files in Postgres, and no other bot's: `SOUL.md`, `AGENTS.md`,
`USER.md`, `MEMORY.md`, `memory/YYYY-MM-DD.md`, a `SKILL.md` for each of its own individual skills
(one directory per skill under its skills directory, for procedures specific to that bot) with the
skill's companion text files (scripts, templates and references beside it, up to one directory deeper),
`pages/<slug>.md` and `state/*.json`. Fleet-wide knowledge lives in PDW's shared skill library
(`skills__skill_read`, `skills__skill_write`, `skills__skill_edit`, `skills__skill_delete`), and
bots are instructed to pass `provenance` naming the bot, turn ID and reason
(`bot/<slug> (turn <turn-id>): <concise reason>`) on every shared skill change. A path is relative, at most 512
bytes and 8 segments, with no `.` or `..` segment, leading `/`, backslash, NUL or other control
character; content is UTF-8 of at most 256 KiB (413 past it; `intelligence bot file write|put` refuses it
before sending, with the size and the limit). Every write is atomic with its
`bot_file_revisions` row; `expectSha256` (or `new`) refuses a write over someone else's change
(409). Full-text search (`to_tsvector('english', path || ' ' || content)`, GIN-indexed) is always
filtered to one bot. `origin_class` says where content came from: `owner` (a browser), `bot` (a
chat turn), `routine` (a routine turn), `reflect` (a reflection), `external_untrusted` (another agent, through an agent
approval token) or `system` (a template). Creating a bot seeds `SOUL.md`, `AGENTS.md` and
`MEMORY.md` from its template (`blank`, `chief-of-staff` or `monitor`); `files` in the request
replace any of them.

**Files that were not saved** (`internal/hostclient/botunsaved.go`, `internal/bot/unsaved.go`). A turn's
collect cannot take a file that is over 256 KiB, binary, not UTF-8, unreadable or not a regular file, one past
the 8 MiB it returns, a symlink that leads out of the bot's folder, or a file past the 1,000 beside `SKILL.md` files.

- **It is kept.** The next turn's layout writes the saved version over the file, so the collect first copies it
  whole to `unsaved/<checksum>-<name>` in the bot's main folder (moved there when it cannot be copied); the same
  content is there once, and nothing there is written over or removed but by the bot. A layout, or a
  gate's refresh, does the same with such a file that no collect saw (a canceled turn's), which is not reported. A file beside a
  `SKILL.md` that the server never had stays in its place (`in_place`); when a later turn or gate brings another version of
  it, that one is copied to `unsaved/` first. A container's are copied to
  the bot's folder on its host, and into `/work/bot/unsaved` of its next container there.
- **The bot is told.** A collect runs once its turn is over, so the bot's next turn, in any thread, starts with
  each file, its size, why, and the host and path it is kept at. `bot_unsaved_files` has a row for each. A row is told once (again when the
  turn that was told failed or was canceled), and the same content left again is the same row. It is resolved when the file is
  saved, or deleted, after that. A file in its place that changed (its content, its size, or how many there are) gets a new row, which is told; one that the next
  collect of the same folder no longer finds is resolved. Links to the bot's own shared files are no loss, and nothing is said of them.
- **Near the limit.** A saved file of 200 KiB or more is a row too (`near_limit`), told once until it is smaller:
  at once in the answer of an `intelligence bot file write` (`warning`), else at the start of the next turn.

For example, what is open now: `SELECT b.slug, u.path, u.reason, u.size_bytes, u.host, u.kept_path, u.told_turn_id FROM
bot_unsaved_files u JOIN bots b ON b.id = u.bot_id WHERE u.resolved_at IS NULL ORDER BY u.created_at DESC`.

**About you** (`internal/bot/owner_rules.go`, `owner_profile.go`). One text of at most 16 KiB for the
whole account: who the owner is and how they want every bot to work. It is kept in `bot_owner_rules`,
the name it began with as the standing rules, each version in `bot_owner_rule_revisions`. Every bot's
prompt carries it as `## About the owner` (its first 4,000 characters, then how to read the rest;
nothing when it is empty). A continuing session is told the new text at
its next turn after a change (`bot_turns.owner_rules_hash`). New bots are not seeded with facts about the
owner in a `USER.md`; one a bot has stays its own.

- *The primary bot keeps it*, with no approval, in its own turn: `intelligence bot profile append --text
  <line> --reason <why>` adds the lines it does not have yet, and `profile write --content <text> --expect
  <sha256> --reason <why>` replaces the text it read (409 when it changed since). The bot mentions it in its answer.
- *Only on the owner's own words*, which the server checks: the turn is a chat turn whose every message
  is the owner's (`--evidence-message <id>` may then name an earlier message the owner wrote themselves, signed in).
  Any other turn (a routine, a goal's round, a topic in Channels, another agent's message, or the owner's joined by one) may be following
  what an email, a page or an agent told it, and could look up any old message of the owner's to name, so it changes
  About you only to add a pending note of another bot's, below: with `--note <id>`, or `--evidence-message` with the message
  the note rests on (409 when several notes do). The change closes the note, so each works once. Without one it is refused
  (403), and so is any other bot. A message an agent's token wrote is
  never the owner's, nor is the opening message of a goal it made. The server cannot tell
  whether the change says what the message says: each version keeps the message, and the History shows it.
- *Other bots pass it on*: `intelligence bot profile note --text <line>` leaves a note
  (`bot_owner_profile_notes`), only in a chat turn whose every message is the owner's. It rests on their last message
  there, or on an earlier one to that same bot that `--owner-message <id>` names. Any other turn (one the primary bot or
  another delegated, a routine, a goal's round, a topic in Channels, an agent's message, or the owner's joined by one) is
  refused (403), whatever message it names: otherwise a page the primary bot read could have it ask another bot for
  the very note it then adds. It wakes and tells nobody; the same note is kept once, and 20 of a bot's wait at
  most (429). Each turn of the primary bot is given the 10 oldest, with the owner's words, and adds them (`--note`) or drops
  them (`profile note --dismiss <id>`). With no primary bot, a note is refused (409),
  and the bot tells the owner where to write it themselves.
- *One host runs many bots with one key*, so a command from an agent that says it is not the turn's own
  (`X-Paseo-Agent-Id`, as the CLI sends it) is refused (403). That stops a mistaken `--turn`, not a program on the
  host that lies about itself: the host's key speaks for every turn it runs, as for all of `intelligence bot`.
- *The owner* reads and edits it under **About you**, beside + New bot on `/bots` (`/bots?about=1`). Its History says who made
  each update, why, on which of their messages and what changed, and **Revert** takes one out in one click, as an
  update of its own, keeping later ones (`POST /api/bots/profile/revert`); when a later one changed the same lines, it
  offers to go back to before it. The page also names what waits to be added.
- *Outside a turn only the owner's browser session writes it*: that page, `PUT /api/bots/profile`, or `intelligence bot
  profile set --content @about.md --session-file <path>` with a signed-in browser's session cookie value. An agent
  token, whatever its actions, an MCP token and a host key are refused (403), and an agent token's attempt is recorded
  (`bot_owner_rules_edit`; a refused read, `bot_owner_rules_read`). Any bot reads it (`intelligence bot profile get`, or
  `/api/sql`).
- *Its first names go on working*: `/api/bots/owner-rules` and `intelligence bot owner-rules get|set`. The server from before
  About you runs on the same tables, with what was written since.

Every bot uses the same prompt. The server ignores `bots.legacy_prompt`. The column keeps its default of
`false` so an older server can still use this database after a rollback. For older clients, omitting
`legacyPrompt` or sending `false` or `null` has no effect. Sending `true` returns HTTP 400.
Stored proposals still show the old setting. Approval refuses a change that would turn it on.
Undo restores the other settings and explains when it cannot bring back the old prompt.

**Device alert keys** (`internal/bot/alert_keys.go`, `internal/web/bot_alerts.go`). To let one
trusted device send plain-text alerts to the owner's phone under a bot even when every host is
offline, the owner creates a scoped `ibak_` key in that bot's **Settings** tab (`/bots/<slug>#settings`,
`POST /api/bots/{id}/alert-keys`) and revokes it there (`POST /api/bots/{id}/alert-keys/{keyId}/revoke`).
Only the owner's browser session can create or revoke one (host keys, agent approval tokens,
workflow API keys and SQL tokens are refused). Archiving a bot permanently revokes its alert keys
in the same transaction; undoing the archive does not restore them. Only the SHA-256 hash and prefix are stored
(`bot_alert_keys`, listed without hashes via `bot_alert_key_status`), and every key requires an
expiry (up to 365 days). The key is accepted only on `POST /api/bot-alerts` with `Authorization: Bearer <key>` and JSON
`{"id","title","body","urgency"}` (`urgency` strictly `"normal"` or `"urgent"`; plain text only,
no links, bare domains, emails, markup, or hidden control/format/separator characters; no unknown
fields; per-key burst and hourly rate limits: 5 per 5 minutes and 20 per hour). Unknown, expired,
revoked and wrong-kind credentials all receive the same 401 response. The bot's `notify_policy` and
`quiet_hours` apply through the same rules as bot turns: when held back, the endpoint answers 409
with JSON `{"error":"...","code":"held_back"}` without storing a delivery or consuming `id` or
rate-limit quota, so a caller can tell a held-back alert apart from auth errors. A device whose
next step depends on acceptance must send `"urgency": "urgent"`, since quiet hours hold back
`"normal"` alerts while never holding back `"urgent"` alerts. Accepted alerts write a
`notification_events` row (`kind = 'bot_alert'`, `conversation_id = 'bot-<bot id>'`,
`url = '/bots/<slug>'`, device name in the title), notify SSE phone clients, and dispatch Web Push
under a detached context without starting any turn or workflow run; repeating `id` (including
concurrently) returns the first result without sending twice. A 2xx response promises durable
Postgres storage, Postgres `NOTIFY` to live SSE clients (with `Last-Event-ID` catch-up), and
detached best-effort Web Push dispatch (a server crash between commit and push dispatch can still
miss Web Push while the stored row stays in `notification_events`). It does not promise phone
connectivity, third-party push relay receipt, OS/DND override, an Android banner while that bot's
chat is open on screen (device alerts are not written as chat messages and the app suppresses
banners for the visible chat), or that unread earlier alerts for the same bot stay separate
(Android replaces an earlier one of the same bot and urgency; Web Push, any earlier one of the
same bot).

**Threads, messages and turns.** Every bot has a default thread, made with it. A posted message
queues a `bot_turns` row (`queued`), unless its thread already has a message turn waiting to
start, which reads every new message. A follow-up to the thread's running chat turn (a
turn whose agent is `running`, or a container's that its host has not finished, that has neither replied, nor had its reply sent back, nor ended itself, with no turn queued
behind it, and the message attaches no file) joins that turn instead: it is steered into the
turn's agent (`send_message`, `steer`, headed with the turn's id and asking for one answer to
both), and `bot_messages.steer_command_id` records the command. How a container's agent gets it, and why none is lost
or answered twice as its turn ends, is under V2 container turns (Follow-ups and wrap-ups).

While the turn is `starting`, an eligible follow-up records the `bot_turn_start` ID in that
column. Once the host returns an agent, the engine queues one `send_message` for those
follow-ups in message order and replaces the start ID with the send ID in the same transaction.
The host can claim or replay that send only while the original turn still accepts replies.
An answer (including one held for revision) records any successful delivery so a restart
cannot queue it again. The engine recovers missed results and retires unclaimed sends to
closed turns on its next pass. A failed start or undelivered batch queues the remaining follow-ups
together. Withdrawing one follow-up leaves the shared start intact. The engine checks each
message again before sending or requeueing it. Owner cancellation notices and automatic
request retries never take new input.

The engine ignores an idle report while a steer is pending and for 10 seconds after delivery
(`steered_at`), since the host's report may lag. A steer that fails or expires, or lands after
the turn ended, queues the message for a turn as any other.

Only message turns with a new message from the owner or a copy of one get the following
instructions (`ackPrompt`). Urgent steps come first. Quick answers take one short reply.
For more than 20 seconds of tool work, the bot opens with one line saying only what it is
checking (`intelligence bot reply --ack`).

After the first few checks and before each long step, the bot looks for a result it can share.
It sends at most one checked update per request with `--ack`. The opening line does not count
toward this limit. In at most 60 words the bot reports verified findings or completed work it
has checked, along with what is still under way. It shares only results that later checks
should leave unchanged and skips the update if the full answer is seconds away.

The bot finishes all checks and says first if a result changed. Its final answer stands alone,
answering every question, giving the outcome of each action, briefly restating results already
sent and flagging unknowns. After only an opening line or a checked update it still owes the
answer and must never end with `NO_REPLY`. The server stores both kinds of update alike
(`bot_messages.ack`) and leaves their timing, count and length to the prompt. Follow-ups can
still steer the turn and the owner still gets a notification for the final answer. A topic's
turn cannot post an ack.

The first owner turn (`firstOwnerTurnTx`) is also told to shape the bot's own files.
A turn goes `queued`, `starting` (a host took it),
`running`, then `succeeded`, `failed` or `canceled`; a thread runs one turn at a time, and the
threads of a bot that may run several at once run beside each other (Lanes, below). Every change sends `NOTIFY` on the bot's topics (`fleet.BotTopic`, `bot:<id>`, and
`fleet.BotsTopic`, `bots:<account>`), so a stream or the engine wakes once it commits.

**Lanes** (`internal/bot/lanes.go`). Newly created bots default to two turns at once
(`bot.NewBotDefaultMaxTurns`: 2, one place always kept for chat; pass `maxTurns: 1` for a
single-lane bot, and existing bots with `bots.max_turns IS NULL` stay at `bot.DefaultMaxTurns`: 1).
With more than one, a bot chats while it works: its turns run one at a time in
each lane, and lanes run at once. A thread's chat and goal turns are one lane, each routine's
turns are a lane of their own (`bot_turns.lane_id`), and so are the bot's reflections, so neither a goal's long round in its own
thread nor a routine holds up the main chat. The rules:

- *One active turn per lane*: the unique index `bot_turns_one_active` on `(bot_id, lane_id)`. The
  server starts a turn once, under the bot's row lock, however many turns the bot runs.
- *A cap*: at most `bots.max_turns` turns of a bot run at once (1 to 20; new bots start at 2 via
  `bot.NewBotDefaultMaxTurns`, while legacy rows with NULL stay at `bot.DefaultMaxTurns`: 1, one
  turn at a time, each in the bot's main folder, chat first). Higher caps can be set per bot; 3 is
  a goal, a routine and a chat (an agent is a process of several hundred MB, and the smallest hosts
  have 16 GiB for every bot and workflow). With more than one, one of the places is always chat's:
  goal rounds and routines never take the last. It holds from the next turn on, with no restart.
- *Raising it for one bot*. The owner: `PUT /api/bots/{id} {"maxTurns": 3}`, or with an agent token
  that has `bot_edit`, `intelligence bot update <bot> --max-turns 3`. An agent proposes it for the
  owner to approve (nobody else can, when it comes through MCP), with the `propose_mutation` tool, `{"operation": "bot_update", "botSlug":
  "<bot>", "summary": "Chat while it works", "bot": {"maxTurns": 3}}`, or with the command line,
  `intelligence bot propose update <bot> --max-turns 3 --summary "Chat while it works"`; both
  answer the `approvalURL`, whose page shows **Turns at once**. The same with `1` (or `0`, the
  default), or **Undo** on the approved proposal, goes back.
- *A folder each*: the main chat works in the bot's main folder on its host, every other lane in
  `threads/<lane id>` under it (On the host, below), and what they change is merged (Settling,
  below). Two turns never have one folder.
- *One at a time all the same* for a bot with a `repo` or `repo_url` on the `paseo` runtime, whose
  turns would edit one checkout, and on a host whose client is older than lanes (`hosts.bot_lanes`
  false), where every turn has the main folder.
- *A routine on another computer* is counted apart (below).

**A routine on another computer than its bot** (`internal/bot/routine_host.go`, `bot_routines.host`), so that a
check still runs when the bot's own computer is dead. Its gate and its turns run on that host; empty, as every
routine is until someone says otherwise, is the bot's own. Set it as **Computer** in the Routines tab's form, with `host` in
the API, or with `--host` of `intelligence bot routine create|update`; `--host ""` clears it. It takes an
enrolled, always-on host of the account that may run bots (Which host, below) and gives lanes a folder (not one archived, `ephemeral` or
`intermittent`), and a bot on the `paseo` runtime with no repository attached; while a routine has one, the bot takes
neither a repository nor the container runtime (409). Such a turn is *away* (`bot_turns.away`):

- It waits for its own routine's turns, and for another away turn: one of a bot's is away at a time
  (the unique index `bot_turns_one_away`). It waits for nothing else, and nothing else waits for it, also with one turn at
  a time. It takes none of the places of `max_turns`. So a turn stuck on a dead computer (it ends at
  its time limit, 20 minutes by default) holds back only what runs there.
- It always has its lane's own folder, gets the bot's files as they are when it starts, and what it changed is merged as
  any lane's is.
- While its computer is not connected (no report for a minute) its run stays `queued`, holds no place, and starts once
  that is back. It never moves by itself. The run's `error`, the firing's `reason`, `bot_routine_status.host_off`, `bot
  routine ls` (`hostOff`) and the Routines tab say which computer, and since when. After 10 minutes the owner gets one urgent
  `bot_alert` that names the routine and the computer (`bot_routines.host_alerted_at`), also when the alert of the bot's own
  outage is out; the next comes only after it has run there again.
- A run that was given up on and comes back to life with its computer can post nothing more, and one whose start is
  answered for only after the routine ran again is stopped.
- Naming the bot's own host is an ordinary routine, pinned: it counts with the bot's other turns.

A server from before this runs such a routine on the bot's own host, and leaves its `host` as it is for when this
one is back. An away turn at work then counts as the bot's own there until it ends, and the older server does not fetch
its files (*Deploying and going back*, step 2).

`bot_thread_status` has each thread with its own live activity (its turn, what waits behind it, the
routines posting to it and its goal), and `bot_status.active_turns` counts a bot's turns at work, a
reflection (below) included: it takes one of the bot's places, though `active_turn_id` never names it.

*Deploying and going back.* The server goes first, then the hosts, which update themselves from it.
In between, an old host is sent nothing it cannot read (`laneId` goes only to a host that reports
lanes) and runs one turn per bot at a time; a new host with an old server gets no `laneId` and does
the same. A turn at work through either upgrade, or a server restart, goes on and is never started
twice. To go back:

1. *With no deploy*: set `maxTurns` to 1, or 0 for the default (which is 1), on each bot that was
   given more (`SELECT slug, max_turns FROM bots WHERE max_turns > 1`). Turns at work finish, nothing
   starts beside them, and from then on the bot runs one turn at a time in its main folder. Every
   other bot runs so already. Goals keep their threads.
2. *With the older server*, deployed over this database (keep the migration: it only adds, and
   the older server runs on it). Best after step 1, once `SELECT count(*) FROM bot_turns WHERE status
   IN ('starting', 'running') OR own_folder AND status IN ('succeeded', 'failed') AND
   collected_at IS NULL AND finished_at > now() - interval '7 days'` is 0. Without step 1 the
   turns at work still end with their replies and none starts twice, but the older server does not
   fetch what they changed in a thread's own folder: the files stay on the host, and a server with
   lanes fetches and merges them if it is back within 7 days.
3. *The old index is not needed*: the older server checks for itself that a bot runs one turn at a
   time. If you put it back anyway (`CREATE UNIQUE INDEX ... ON bot_turns (bot_id) WHERE status IN
   ('starting', 'running')`), it fails with a unique violation, changing nothing, while a bot has two
   turns active; wait for step 1 first. Drop it before a server with lanes returns.

**Attachments.** The owner sends a bot images and files as every other prompt box does
(Attachments, below): each is uploaded with `POST /api/attachments`, and the message's text keeps
its `[attachment:<uuid>]` reference. Posting refuses a reference that is not one of the account's
attachments (400), more than 8 files or 8 MiB in one message (400), and any reference in a message
that is not the owner's (403: another agent never sends the owner's files to a bot). A message
joins its thread's queued turn only while all that turn's messages stay within those limits;
past them it gets a turn of its own. When the turn starts, the command queue resolves the
references in the turn's own part of the prompt (its messages or routine, never the bot's files)
into the turn's `bot_turn_start` `attachments`, and the prompt names each file's path (a message
cut to the prompt's 16,000-character budget keeps every reference it lost, listed after the cut); the host
writes the files under the bot's directory (`.factory-scratch/attachments/<uuid>.<ext>`, in
`/work/bot` for a container turn) before the agent gets the turn. They are not bot files: the
workspace sync never reads them back. The bot files the turn carries make room in the host frame
for the files, base64.

**Pairing links** (`internal/bot/pairing.go`). Whoever has a T3 pairing link's token can pair, so no message keeps
it: `[REDACTED]` stands in its place, and the rest of the link and the text stay. This holds for all that is written to
`bot_messages` and `comms_messages`, by the owner or a bot, and for what goes with them: a reply that is held, topics'
titles and decisions, posts to the owner, notices, goals, turns' summaries and proposed Channels posts. The chat, the
phone and the bot's prompt read what is stored, so a link sent through a bot's chat pairs nothing: open it where it was made.
The rule is `pairing_token` in `internal/redact`, which stored transcripts use as well (Secrets in transcripts,
`docs/architecture.md`). Messages stored before are left as they are. A bot's files, its routines' instructions and attached files
are not messages, and are kept as written.

**Details of a reply** (`internal/bot/details.go`). A bot ends a reply with what the owner may also want
to know, under a line that has only the word `Details`. The chat shows what is above the line, then
that word as one quiet line that opens the rest in place. The message is kept as it was written
(`bot_messages.body`), so search, the transcript, SQL and any reader that does not know of details have all of it,
with the line in it. The last such line counts, outside code, with something to read above it and under
it; a heading, bold or quoted "Details" (in a draft, say) stays in view.

- *Elsewhere there is only what is above the line*: the notice on the phone, the bot list and Needs you.
- *The chat's HTML* has the details as one block at the end (`<div data-details>`, its first line
  "Details": `botReplyHTML`), which the app folds (`ts/bots_next/details.ts`). An older app shows that
  block open, as plain text, and the app shows older HTML, without the block, whole.
- *Copying* a reply whose closed line is in the selection copies the details too. A search result whose words are not
  all in view opens them (`&find=` in its address has the words).
- *Only for the owner*: what a bot answers another bot, what bots and agents write to it, and the
  owner's own messages are shown and passed on as written.

**Quick replies** (`botChoices` in `internal/web/bots_waiting.go`, `ts/bots_next/quick_replies.tsx`). A bot
offers answers by ending what the owner sees at once with a question and a numbered list, in plain Markdown:

```
When should it go out?

1. Tonight
2. Tomorrow morning
```

- *The format*: the last line before the list ends with `?`; the list is numbered from 1 without a gap, has 2 to 9
  different answers of one line and at most 160 characters each, none of them a question, a `/` command or a
  file, and is the end of the reply but for its details. Anything else stays prose.
- *The question* asks which of several: it begins with which, or its last part with that, what, when, where, who or how. Under one that
  asks for a yes ("OK to ...?", "Should I ...?") a list is mostly what the yes is to, so it has buttons only when
  every answer is itself a yes or no. No list has any with an answer that says approve, deny, reject or sign off.
- *Buttons show only when a bot writes so.* A line of its prompt says how, and never to do it for an approval or a
  purchase (`ownerReplyRules` in `internal/bot/prompt.go`). Its own files can tell it too.
- *What shows*: the answers, as plain text, in a panel above the box, while that question is the last word in the
  thread. It goes once the owner or the bot writes anything, and is not in a saved copy of the chat, where the
  question may be answered already. The stream sends them as `choices` of the message.
- *What it does*: a tap sends the words of the answer as the owner's own ordinary message, through the same route as one
  that is typed, once. With a keyboard the keys 1 to 9 do so too, but only while the box is empty and has the
  focus (or nothing else has), with no dialog open, no modifier and no key held down, and not in the
  first 0.6 seconds. Words of one's own can always be written instead.
- *Never an approval*: a message with a card, or that is about a proposal, a permission or a run at its sign-off, gets
  none; those are settled by their own buttons alone. A tap weighs as much as the same words typed: a bot may act on it.
- *To what asked*: the answer to an open post goes to what asked it, the answer to a question that a goal's round wrote
  (`goalId` of the message) to that goal while it waits, and any other to neither. While the box is answering
  something else, as its **Answering** line says, the panel is not there (`openReplies` in `ts/bots_next/engine.ts`).

**Changing a message that waits** (`internal/bot/waiting.go`, `ts/bots_next/waiting.tsx`). The owner's message that waits
behind a reply, marked "Next, after this reply", has **Send now**, **Edit** and **Remove**, until the bot starts on it.

- *Who is first*: each change locks the bot's row, as the start of a turn does, so either the bot gets the message as
  changed or the change is refused with 409, `reason` and the message as it is (`current`): `taken` (the bot has
  it), `heard` (its other work has), `changed` (its words are others than the edit began with, `expectText`), `not_now`, or
  `answered` (it is an answer that was passed on). A 404: it was removed. What was typed in an edit stays in any case: it can go as a
  new message, take the place of the other change, or, when the message is gone, it is put in the box.
- *Send now* puts the message into the reply under way, as a follow-up sent while the bot works goes. Others that
  wait stay. If the computer does not deliver it, it waits again. A reply takes none when it is given already or only
  starting, when the bot works on a goal or a routine there, or when its agent is not
  working; nor does any reply take a message with files. The button is then faint, says why on a tap (`notNow` in the
  stream's state), and the message goes next as it would have. It never stops the reply under way.
- *What other work has heard is not taken back.* With `owner_main`, work beside the main chat is told at once what the
  owner says there, also what still waits for its answer. From then on Edit and Remove are refused (`heard`), and their buttons are
  faint and say so (`heardTo` in the stream's state): that work may act on the words, or have done so, and a
  new message, which reaches it the same way, corrects them. Send now stays: it changes no words.
- *Edit* keeps the message's files and its place. *Remove* deletes the message, and its turn when that has no other;
  the notice offers to put its words back in the box.
- *Other pages* hear of it by the stream's `edited` and `removed`; one that was away hears when it is back. These come from
  `audit_events` (`bot_message.edit`, `bot_message.remove`: which message, never its words), which also keeps
  a removed message from coming back when a device that never heard it was sent sends it again.
- *On a server from before this* the messages are as they were changed; a page that is open on it does not hear of changes.

**Stopped by you.** A turn that the owner stops leaves a quiet mark in the chat, under its last message, or at its time
when it had none, as a routine's. It is on every device and after a reload, for a thread's newest 200, and in the
copy saved on the device. It is read from `bot_turns` (`status = 'canceled'` and `canceled_by` the owner's
`account:<username>`), so turns stopped earlier have it too. A turn that failed, ran out of time or was canceled by
Intelligence, by an agent's token or with its bot's archiving has none (`readBotStops`).

**Length of a reply** (`internal/bot/reply_length.go`). A reply to the owner whose part in view (above its
details) has more than 60 words is sent back to the bot once: `intelligence bot reply` fails (422) and says
why, and how to use details. The second try is posted, whatever its length.

- *What counts*: words in view, but for quoted lines (`>`) and blocks of code, which drafts come in. A
  long list the owner asked for is sent back once, and posted when the bot sends it again as it is.
  A reply that promises to come back (`--later`: Kept promises, below) is posted at once, whatever its length, with its promise.
- *No reply is lost, or waits for more than that one try*: the first is kept in `bot_turns.held_reply`
  (`reply_held_at` says when it was sent back). It is posted when the turn ends, however it does, with no
  second try (the trigger `bot_turn_post_held_reply`, so whichever server ends it), or after two minutes. Until
  then a new message gets a turn of its own, and what the owner says in the main chat is told to the next one.
- *Only for the owner*: the first reply of a turn with a message of theirs. Not a reply to another bot,
  a routine's, one in a topic of Channels, or one in the background to the owner's words passed on.
- *A final answer* that does not go through that command cannot be sent back without another turn, so it is
  posted as it is. One written after the call that shows that a reply was sent back is the second try, and is
  posted in its place. Else the reply that was sent back is posted: always one of the two, never both.
- *To turn it off*: `BOT_REPLY_LENGTH_CHECK=off`, and restart the server. What was sent back by then is still posted.
  How often it sends one back, and what the second try took: `SELECT date(t.reply_held_at) AS day, count(*),
  percentile_cont(0.5) WITHIN GROUP (ORDER BY m.created_at - t.reply_held_at) AS median_wait FROM bot_turns t
  JOIN LATERAL (SELECT min(created_at) AS created_at FROM bot_messages WHERE turn_id = t.id AND role = 'bot') m
  ON true WHERE t.reply_held_at IS NOT NULL GROUP BY 1 ORDER BY 1`.

**Check before asking** (`internal/bot/ask_check.go`, `ask_gate.go`, `internal/workflow/ask_check.go`). Before a bot
asks the owner something, the server reads, just then, what the question is about. What is done, covered by a grant,
asked already or turned down is not asked. A check is evidence of a read and grants nothing: who may approve what is
decided where it was before.

- *The check*: `intelligence bot check --ask <title> [--request <id>,...] [--queue <repo> --mode <mode>] [--actions ...]`
  (`POST /api/bot-turns/{id}/checks`) reads each thing named and answers with its outcome, the owner's newest words to the
  bot and the questions they have already. The outcomes: `ask` (the owner is needed), `done`, `pending`, `refused`, `bot` (a bot
  decides it), `over`, `unreadable`. Its rows are in `bot_ask_checks`: account, bot, turn, target, source, scope, revision, time and outcome,
  with no credential and nobody's words.
- *What is read*: of a proposal its effective status and revision, and whether the bot's live session lets it launch
  that run itself (after the runs it waits for, but not after a proposal); of a permission what was granted of it, and whether it ended; of a run its newest ask, and who may
  answer it (`workflow_run_waits`); of an agent session its actions, scope, repositories, end and any request that
  waits (a renewal is new once less than half of the time asked for is left); of a merge queue the mode the owner chose,
  apart from whether it is stopped; of a new proposal, of any operation, whether one that would do the same (its target, its change
  and what it waits for, whatever its words) waits already or was turned down. A no holds until the owner writes to the bot again, about anything. The check then
  names that refusal and its time, and says to ask only if the new words bear on it: whether they do is for the bot to read.
- *Where it is held to* (`gateAskTx`): a decision notice, `@owner` or `--escalate` in a topic, a goal's `needs_input`, a request for
  an agent session, `runs escalate`, and a proposal that a turn's own agent files. Each goes with `--check <id>` (`"check"` in
  JSON), a check of the same turn, for the same question, at most 10 minutes old. The server reads everything again: a
  question with no such check, or whose target or the owner's words changed since, is sent back (422) with how it stands now
  and the id to send it again with. One with nothing left to ask is refused (409). Requests that a text links to, and `/queue`, must be in the check.
  A run that is only linked to, and waits for nobody, is background and stops nothing.
- *Not a question*: a bot's change to its own routine, proposed with its turn's key, is applied at once and needs no check
  (`applyOwnRoutineTx`). One that the owner decides, such as `postsToMain`, does.
- *Asked once*: a target that an open question is about already is `pending`, with the post to join. Access is each bot's own: another bot's question about it is another one, and the request for a session goes out
  while its bot's question is open. An account's questions pass
  one at a time, so of two bots that ask at once one does. A goal cannot join: its question waits behind the other, unseen.
- *Read again*: a question that waited behind another is read once more before it is shown, and a goal's as its turn settles. With
  a part of it settled it is not shown as it is written: it closes, and what asked is told what is left. An
  open one closes, with its notice and its topic's wait, once what it asked for came about elsewhere (`closeSettledAsks`);
  what asked is told. Notices of a run's ask and its fallback to the owner read the run as they are sent, as before.
- *What cannot be read* asks nothing (503): it is `blocked` in `bot_ask_log`, with its bot and turn, and the next try reads it
  anew. A queued question waits, is read in every pass and holds up no other. After 10 minutes it counts as blocked
  (`bot_owner_posts.blocked_at`) and what asked is told, once; it is asked if it can be read later. A goal's turn settles all the
  same: its question waits like that, or, of a bot with one chat for all, the goal pauses and says why.
- *Never held*: an `urgent` or `emergency` notice, and anything that asks nothing.
- *In a plain reply* (`internal/bot/ask_reply.go`, `bot_reply_asks`): the text of a reply to the owner, and of a turn's final answer, is
  covered **in part**, with no model asked. It counts as a repeat only when one of its sentences asks for a decision and names a target
  that is settled as the reply goes out: by a link, by an id (whole, or its first 8 characters) or exact title that fits
  exactly one proposal, permission or run, or, of the merge queue while it is not stopped, by its page with the wish that it land. What fits several is no match. Such a
  reply is sent back once, with how it stands, and kept as a reply that is too long is (Length of a reply, above): the next one is
  posted whatever it says, and with none this one is, once. A final answer is sent back as a message to its agent, whose
  turn goes on for it. What cannot be read, or takes over 2 seconds, holds nothing up. Nor is one sent back whose first words tell of
  danger, or whose turn sent an urgent notice or replied already.
- *What a plain reply can still repeat*: (1) a request that it does not name; (2) one that another service holds, of which the server
  knows nothing; (3) in the final text of a container bot, whose agent is gone by then. Also in a final text after `intelligence bot done`,
  an ack or a reply that promises to come back, and in a topic (also with `@owner`). Those that name what is settled are posted and counted.
- *What is kept of replies*: ids, time, rule and verdict, never a word: `sent_back`, `missed` (posted though settled), `unread` and
  `looks_like_an_ask` (posted, with nothing settled in it). `SELECT date(at) AS day, rule, verdict, count(*) FROM bot_reply_asks GROUP BY 1, 2, 3 ORDER BY 1`.
- *Not covered elsewhere*: the text of a notice that is no decision; a
  proposal filed over MCP, or by an agent that the turn's agent started, which nothing ties to the turn; and what another
  service holds, of which the server knows nothing. A review card shows its request's state as it is opened. A turn that began with a
  `intelligence` from before this cannot send a check; the next one can.
- *What became of each*: `SELECT l.at, l.path, l.verdict, l.why, c.target, c.outcome, c.source FROM bot_ask_log l LEFT JOIN bot_ask_checks c ON
  c.id = l.check_id AND c.kind <> 'words' ORDER BY l.id DESC`.
- *To turn it off*: `BOT_ASK_CHECK=off`, and restart the server. Questions then go out as before. Nothing that was
  refused is asked by itself, and no request or approval changes.

**The main chat** (`bots.owner_main`, `internal/bot/sides.go`, `owner_posts.go`, `returns.go`,
`main_words.go`). A bot's main chat can be only its owner and the bot. New bots start with it on
and their background thread created in the same transaction (every create path: the New bot page,
`POST /api/bots`, `intelligence bot create` and `bot_create` proposals), except bots whose turns
share one repository checkout on the `paseo` runtime, which start with it off without error when
not asked for by name (asking for it by name on such a bot is refused, 400). Pass `ownerMain:
false`, `--owner-main=false`, or untick **Only you and the bot in the main chat** in New bot to
start a bot with it off; existing bots keep their setting, and the column default stays `false`
(waiting `bot_create` proposals from before this change apply as off). On an existing bot, change
it with **Only you and the bot in the main chat** in the bot's settings, `PUT /api/bots/{id}
{"ownerMain": true}`, `intelligence bot update <bot> --owner-main`, or a proposal
(`intelligence bot propose update`). With it on:

- *Two sides.* The bot has one background thread (`bot_threads.is_background`, "Background"). Who
  sent a message decides where it goes when it names no thread: the owner's to the main chat;
  another bot's, an agent's or Intelligence's own to the background, with the answers. So do routines'
  posts, and goals that have no thread of their own. A named thread always wins. A decision notice
  goes to the thread of the turn that asked, as before.
- *A routine the owner reads* has **posts to the main chat** (`bot_routines.posts_to_main`,
  `postsToMain`, `--posts-to-main`), seen and changed on the routine. The owner sets it, or a token
  with `bot_edit`; the bot's own turn cannot (403).
- *Bringing work to the owner.* `intelligence bot notify` from a turn outside the main chat is a
  post there (`bot_owner_posts`) and the notification it always was, and it must say why (400 if not):
  `--reason decision` (only the owner can decide it; it needs a `--body`), `asked` (the outcome of
  something they asked for: linked to their message, which the turn knows or `--asked <id>` names) or
  `urgent` (harm or a missed deadline if they do not see it today; also what `--urgency urgent`
  without a reason means). It links to the messages it is about (`--about`, else the turn's own). A
  bot has one open `decision` at a time (an emergency one goes past it, below); the next is `waiting`, and is posted once the owner answers or
  dismisses that one, or the bot takes it back (`--withdraw <post id>` with an optional `--why <reason>`), or the request it is about is settled. A
  goal that needs input asks in the same way, and so does a topic in Channels (*A question is one record*, below).
- *A decision about a request that waits by itself* (`internal/bot/post_requests.go`): a proposal, a permission
  request or a run at its sign-off. The bot names it with `--request <id>` (400 for what is no whole id or goes with
  another reason, 404 for one that is not the account's, 409 for one that does not wait for the owner now), and
  with none named the server takes the one that the post links to, if exactly one of those waits. Links to two or
  more that wait, or to none, make an ordinary decision. The two are one question
  (`bot_owner_posts.request_kind`, `request_id`): Needs you has the request's row alone, with the post's words as
  the reason, and the post in the chat has the request's buttons in place of **Answer**, with **Reply** for words.
  A reply goes to the bot as any answer does and settles nothing: a post never approves a thing, and who may
  approve what is as it was. When the request is approved, turned down, answered, withdrawn or canceled, by whoever
  and wherever, triggers on its table close the post in the same transaction (`status` `withdrawn`,
  `request_outcome`), and wake the engine (`fleet.BotPostsTopic`) to post the bot's next decision. What only expires or
  goes out of date writes no row, so the list drops it at once and the engine's next pass closes the post. A goal
  that asked goes on with what became of it, and the bot's other turns are told for 72 hours. A request that a bot
  filed without its name counts as that bot's once its post names it (`asking_bot` with the request's id), unless a
  known bot or agent filed it, the bot gave advice on it, or it was filed under another name while none of the bot's
  turns was at work.
- *The answer goes back.* The owner taps **Answer** or **Reply** on a post, in the chat or in Needs you,
  and what they write (`postId`) goes in their words (`copy_of_message_id`) to the thread or goal that asked,
  before its other work. The post then says **Answered**, and the main chat has no turn for it: its next one is told.
  Words they just type, or from a client that names no post, answer nothing by themselves. The main chat's
  turn has them, with the open decision, and when they do answer it the bot runs `intelligence bot notify
  --pass-on <post id>`: that copies the owner's own messages of the turn word for word, once, with no words
  of the bot's. An open decision is a row in **Needs you** until it is answered or dismissed, so a forgotten one
  does not hold back those behind it. Dismissing a goal's question pauses the goal.
- *What the owner asked for comes back.* The id of their message (`asked_message_id`) goes along
  with what a turn hands on: a message to another bot, a goal, a one-time routine, a workflow run. The
  turn that hears the outcome is told what they asked (`bot_turns.reports`), and its answer is posted as
  `asked` unless it posted one itself or kept quiet. That post's title is the answer's own first sentence
  (`answerPost`), shortened at a word boundary to 100 characters with `"…"` for lists and notices when longer;
  in the chat the entire first sentence stands uncut on one bold line followed by the rest, and where title
  and body appear together (Needs you, notices) the full body is shown once rather than repeating the shortened
  title. Beside the post is what they asked, or, when that was an answer to a post or a word or three right after
  one, that post's title. For each run the bot started for them, Intelligence
  says once in the background that it ended (`bot_run_outcomes`; those started in one thread for one message are
  one message when they end close together: once quiet for 15 seconds, at most a minute after the first). While the
  request is open, a bot without `owner_main` hears it the same way. What else its runs need it for is below, *Runs wake their bot*.
- *Nothing asked for ends without a word.* A goal the owner gave or asked for tells them, or the bot that
  handed it over, when it finishes, each time it pauses and when its bot stops it. The bot that handed it over is not
  woken for a pause that names what the goal waits for (*A goal that waits*, under Goals, below). When all the work on
  something they asked for is over, with no turn, goal, run or ask of it open, and 10 minutes later no post has told them,
  it depends on the last turn (`tellSilentEnds`). When the bot they asked had it and kept quiet on purpose
  (`intelligence bot quiet --summary <why>`, or `NO_REPLY`), that is its decision: nothing is posted, and the
  main chat's next turn has it, with why, in its list of background work. When the turn failed, or another
  bot's ended and its words reached nobody, the bot they asked is woken in its background, once
  (`bot_messages.untold`), with those words and that the owner asked for this and has not been told. It tells
  them or keeps quiet. A turn that fails as it hears an outcome wakes it at once. Only when that turn comes to
  nothing too does Intelligence post it to the owner, with what was said last.
- *A bot's answer to another bot goes back by itself*, once (`answer_to_message_id`), to the thread
  that asked, when the bot that asked has the switch on. It asks for no answer, so two bots never go
  back and forth by themselves. What another bot asked of a bot is not handed on (`bot delegate` answers 403), but
  the answer to its own request is no such thing: with it the bot may ask for the next step, which carries the
  owner's message along. The outcome is then still to come, so what that turn says is not posted to the owner. One
  chain of requests and answers has at most 5 requests, whoever began it (`mayHandOnTx`); the sixth is refused, and
  the bot tells the owner or stops. `--no-answer` on `bot delegate` and `bot message` asks for none; `--urgent` puts the
  message before the bot's other background work.
  A message sent with an agent approval token (`intelligence bot message`) carries the turn it was sent from
  (`bot_messages.from_turn_id`) when the server is shown it: with the token the command sends the host's key and
  the turn (`--turn`, else as for `intelligence bot reply`), and the server takes the turn only when that host
  runs it now on the agent that sends, and the token was not asked for by an agent of another bot
  (`askingTurnTx`). So a token goes on working when the bot's agent changes, each of a bot's turns hears its own
  answers, and a bot's token names no other bot's turn. A token that no bot's agent is known to have asked for has
  only the host's key, the turn and the agent id its sender gives to go by, and the bots of a host share its key.
  What a bot sends back itself in the turn that has the question is its answer. The message gets no more trust:
  it stays `external_untrusted`, and only carries along what the owner asked, as a delegated one does. When it
  wants an answer and none can come back (no turn shown, one that has ended, an agent of no bot, a bot with the
  switch off), it is sent all the same, and the command says so with why and how to read the answer (`answerNote`).
- *Each side knows of the other.* The main chat's turn is given every post there that its session
  did not write, and at most 10 lines on what the background did since its last turn, with the query
  that reads more. A background turn is given the owner's messages in the main chat since its last
  one, as the owner's words; one at work as they write is told at once (`send_message`), on the
  `paseo` runtime. What other bots and agents wrote is quoted in both as untrusted, never as
  instructions.
- *The owner never waits for it.* The place `max_turns` keeps for chat is the main chat's alone.
  A queued message turn carrying the owner's words or their answer to a post (`copy_of_message_id`)
  may also use the last free place beside running background work (never more than one extra turn,
  never in a busy lane, and never for a bot's or agent's urgent message); the main chat keeps its own
  place beside both. In the background, within one thread too, the owner's messages and answers to
  posts go first, then other urgent messages, then other messages, then goal rounds and routines
  (`turnRank`). A
  bot that runs one turn at a time (existing bots with `max_turns` NULL or explicit `1`, while new
  bots default to `2`) runs one in the background and the main chat's beside it, so the owner's
  message starts at once. On a host whose client is older than
  lanes the two share the bot's main folder. When background work
  has waited an hour for a start, the owner is told once (`bots.stall_told_at`).
  `bot_turns.from_owner` says whether a waiting turn keeps the owner waiting.
- *Sessions.* The background keeps the bot's main folder and with it the session the main chat had,
  as most of that session is background work. The main chat starts a new one in
  `threads/<lane id>`, with the bot's files, the last messages there and the summary its old session
  left. That is one more warm agent on the host for such a bot.
- *On and off.* Turning it on makes the background thread and moves no message: unfinished goals of
  the main chat go on in the background from their next round, and a queued message stays where it is.
  Turning it off moves nothing either: the background stays as an ordinary thread, its session goes
  back to the main chat with what that chat's own turns said, and decisions that waited are posted.
- *Going back to an older server.* An older server works on this schema, but knows only one side, so turn the
  switch off for every bot first. Turn every bot off without a server running with this one statement, as the
  database's owner. A trigger (`bot_owner_main_off`) posts the decisions that waited, and no message goes:

  ```sql
  UPDATE bots SET owner_main = false, updated_at = now() WHERE owner_main;
  ```

A failure that nobody else would see reaches the owner in the main chat, as before.

**Routines** run instructions on a cadence: `cron` in an IANA `tz` (the parser workflow schedules
use), `every` (at least 1m) or once `at`, with an optional `gateCommand` the turn runs first,
`isolatedSession` (default `true`: its own session, a new agent each time; `false`
continues the routine's own last agent, never a chat's: `intelligence bot routine create ... --isolated=false`, or unchecking **isolated
session**, checked for a new routine, in the Routines tab's form; the CLI sends it only when
`--isolated` is given), `overlapPolicy` `skip` (default) or `queue`, the model class (`background` by
default) and `maxConsecutiveFailures` (default 3; the routine pauses itself after that many failed
turns in a row; 0 never). `bot_routine_firings` keeps one row per scheduled slot (unique), fired or
skipped and why, and each manual run. One that runs once may say when it is too late to (`tooLateAfter`, below).
Routines start active at once without owner approval, whether
created by the owner, through an agent approval token or by a bot itself during a turn (which can
also update, pause, resume and delete its own routines). A routine whose turns (or gate) fail
`maxConsecutiveFailures` times in a row pauses itself (`auto_paused`, with `status_reason`) and
sends one `bot_routine_paused` notice; setting its status back to `active` resumes it.

**One-time routines that expire** (`internal/bot/too_late.go`). A routine that runs once may have a
`tooLateAfter` (`bot_routines.too_late_after`, RFC 3339, after its `at`; `""` clears it, and making the
routine recur drops it; 400 with `cron` or `every`): `--too-late-after` of `intelligence bot routine
create|update`, or **Too late after** in the Routines tab's form. Without one, a run that cannot start is
retried for 24 hours, as below. From that time on the scheduler starts nothing for it: not its slot, a run
that waits in the queue or to be tried again, nor its gate or a run its gate asks for; nor does it wait for
a try that would come later than that. A run or a gate queued before goes to no host from that time on
(`commands.deliver_by`), so a host that comes back later is not given it; one that a host has by then goes
on: the run runs, a gate that then fails or asks for a run expires the routine, with why in the firing's
`reason`, and one that says there is nothing to do is `gate_skipped`. The routine is `ended` (`status_reason`: `expired past its too-late time`), its firing
`expired`, a queued run `canceled` with the same `error`, and a failed run is not retried (409). Its bot is
then told, not the owner: one message of Intelligence's, where those go, names all that expired together, in
one turn that waits its turn (it is not steered into one at work); what expires before that turn starts
joins it. The bot looks at how things are, does what still needs doing or keeps quiet, and its reply
notifies no one. A paused bot is not woken. The owner hears of it only when that turn cannot start: a
`bot_alert` that names the routines, once it is given up on or has been unable to start for 10 minutes, even
with an alert of the same outage out, and once for each routine (`bot_routine_firings.expiry_message_id` and
`expiry_alerted_at`). **Run now** works all the same, and its run is told that it is late.

**Reflection** (`internal/bot/reflect.go`). A bot learns from use by itself: now and then a silent
background turn (`bot_turns.kind` `reflect`) reviews its conversations, successful work and failures since
the last one and folds verified lessons into its files and skills.

- *When.* At most once every `reflect_every_hours` (1 to 168; 24), counted from when the last one that
  succeeded began (`bots.last_reflected_at`; a bot that never did, once it is an hour old), and only when
  there is something new: a message of the owner's, a turn that failed, or three turns that succeeded
  (`dueReflectionsSQL`). That check is one query: an idle bot costs no turn, no model call and no write.
  One that failed is tried again 6 hours later, not at once and not on another model; a canceled one
  waits for the next time.
- *How.* It runs in a lane of its own, in a new session that nothing continues, on the bot's background
  model, after everything else the bot has queued, topics in Channels included. A bot with `max_turns` over 1 chats on meanwhile; one that runs
  one turn at a time runs the reflection as that one, so a message sent then waits for it to end.
- *What it is told* (`ReflectDigest`). The reflection has a 32,000-character budget. Direct chat fits the
  remaining space after the other sections, up to 16,000 characters for the latest 60 messages from the
  signed-in owner and the bot's replies to them.
  When older messages are left out, a bot on a Paseo host gets an `intelligence sql` query that includes
  each message's role, origin and author. It also sees up to 12 failures, gates included, and up to 60
  file sizes in 3,000 characters, with large files marked (a `SKILL.md` over 16 KiB, `MEMORY.md` over 8 KiB).
- *Channels*, when enabled, covers topics the bot worked in successfully during the interval, including
  topics it posted in from other turns. The owner's posts come first, newest first across all those topics,
  with their own 4,000 characters (up to 16 posts, 300 characters each, with 256 characters reserved for
  topic IDs for omitted posts). Topic records get a separate 4,000 characters for up to 16 topics
  ordered by their newest post, with room for at least ten if available.
  Each record (up to 310 characters) gives the topic ID, quoted title and decision, post count in the
  interval and up to 120 characters of the bot's newest post, or the newest post with its author if
  the bot posted nothing. One line counts omitted topics and owner posts and lists up to six distinct
  topic IDs for omitted owner posts, even beyond the 16-post limit. The bot can read more with
  `intelligence bot comms read <topic id>` without advancing its read cursor.
- *Successful work* gets another 4,000 characters for up to 12 results of 350 characters each, including
  routine summaries, goal checkpoints and background replies. Empty results are skipped. A quiet round
  with recorded progress ranks alongside other work. Remaining space goes to quiet checks with summaries.
  One line counts results left out by either limit.
- *What counts as evidence.* Only the owner's own words in server-labelled direct chat and Channels posts
  can establish preferences, rules and corrections. Bot claims, quotes, topic titles and decisions,
  summaries and errors cannot authorize changes. The same rules apply to further reads. The prompt
  requires independent evidence for a lesson before any edit.
- *What it changes.* What every agent should know goes to the matching PDW shared skill, with provenance, and leaves a
  one-line pointer; its own procedures to its own skills; the owner's corrections to `AGENTS.md` or
  `USER.md`, with what contradicts them deleted; dated notes out of `MEMORY.md`. Its edits come back and are
  merged as any turn's are (Settling, below), with `origin_class` `reflect`.
- *Silence.* The server keeps it, whatever the agent does. Its last words are the turn's `summary`, never a
  message; it raises no unread count, notice or alert, also when it fails or cannot start; and `reply`,
  `notify`, `delegate`, `advise`, every change to a routine or goal, use of the bot's agent session, and a post, reaction or decision in
  Channels (it may read there) from it are refused (403, `outwardTurn`). No chat or topic shows it.
- *Settings.* **Learn in the background** and **At most every** in the bot's Settings, with how the last one
  went and **Reflect now**; `PUT /api/bots/{id} {"reflectEnabled": false, "reflectEveryHours": 48}`,
  `intelligence bot update <bot> --reflect=true|false --reflect-every <hours>`, or a proposal. It is on for a
  new bot, and off for each bot made before it came, until its owner turns it on. Turning it off cancels one
  that waits. `POST /api/bots/{id}/reflect` and `intelligence bot reflect <bot>` have it reflect now, whether or
  not it is due or on. `bot_status` has the settings, `last_reflected_at`, and the newest one's
  `last_reflect_status`, `last_reflect_summary` (what it changed, or why it failed) and `last_reflect_at`.
- *Going back to an older server.* It works on this schema, making and editing bots included, and starts
  no reflection, but it would take one that is queued or at work for a heartbeat and post its answer. So first
  run, as the database's owner:

  ```sql
  UPDATE bots SET reflect_enabled = false WHERE reflect_enabled;
  UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', finished_at = now()
  WHERE kind = 'reflect' AND status IN ('queued', 'starting', 'running');
  ```

**Goals** (`bot_goals`, `bot_goal_events`; `internal/bot/goals.go`, `goals_engine.go`) give any bot
autonomous multi-round follow-through orchestrated by the server across V1 Paseo hosts, V2
containers and model groups:

- **Assigning and managing goals.** In any bot chat, `/goal <objective>` starts a tracked goal
  (or queues it, oldest first, while the bot runs as many as it may), while `/goal status`, `/goal list`,
  `/goal pause [id]`, `/goal resume [id]` and `/goal cancel [id]` answer immediately without
  queuing an LLM turn. Goals are read with read-only SQL (`/api/sql` against `bot_goals`,
  `bot_goal_events` and `bot_status`) and mutated from the **Goals** tab in the Workspace drawer,
  the `/api/bots/{id}/goals` JSON write routes, or `intelligence bot goal
  ls|show|create|checkpoint|pause|resume|cancel`.
- **Autonomous self-created and delegated goals.** Bots can promote broad multi-step requests or
  issues surfaced by routines into their own tracked goals (`intelligence bot goal create`) with
  verifiable finish criteria, and the Primary bot can delegate a tracked goal to a specialist bot
  with `intelligence bot delegate --to <slug> --text ... --as-goal [--title ...] [--criteria ...]`.
- **A thread of its own.** A goal gets a new thread, named after it, unless one is named when it is
  made (`threadId`): its rounds, progress and questions are there, and a reply there answers it.
  The main chat gets one short line with a link when a goal starts, needs input, pauses or finishes
  (the background, with `owner_main`: The main chat, above).
  It stays free to chat only for a bot with `owner_main`, or one that may run more than one turn at a time (`maxTurns` above 1 — the default for new bots is 2 —
  and on the `paseo` runtime no repository: Lanes, above); for single-lane bots (`maxTurns` 1 or legacy NULL, or a shared Paseo checkout), a message
  there waits for the round at work, and the answer to `/goal` says so. A goal made before this keeps the thread it had.
- **Two goals at once.** A bot works on up to two goals at a time (`active` or `auditing`); the others wait,
  oldest first, one that waits with your answer before them. `bots.max_goals` changes that for one bot, 1 to 5
  (NULL for 2): **Goals at once** in its Settings, `PUT /api/bots/{id} {"maxGoals": 3}`, `intelligence bot update
  <bot> --max-goals 3`, or a proposal (`intelligence bot propose update <bot> --max-goals 3 --summary ...`, or
  `propose_mutation` with `"bot": {"maxGoals": 3}`); 0 goes back to the default.
  - *They share the bot's turns* and never add to them (`max_turns`: Lanes, above). With `max_turns` 2, one place is
    chat's and the goals' rounds take the other in turn, the one whose last round is oldest first; with 3 they
    overlap; with 1, chat takes its turn between rounds, as with one goal. A routine that falls due
    goes after the round at work, however long the goals run, and a pause of a few seconds between rounds lets a topic in Channels or a reflection in.
  - *One goal at a time all the same* while the bot's turns share one checkout (a `repo` or `repo_url` on the `paseo`
    runtime), whatever is set: each goal would find the other's half-done work there. Its Settings say so.
  - *The database holds the limit*, not only the server: a goal that starts to run takes one of its bot's places
    (`bot_goals.running_slot`) under the bot's row lock, and the trigger `bot_goals_take_slot` refuses one past
    `bot_goal_limit(bots)`, so two servers in a deploy never start a third.
  - *With a lower limit* (the setting, or a repository attached) nothing is cut off: the goals past it end
    the round they are in and go back in the queue, the newer first, with all they have done. A note in their thread says why.
  - *A command that names no goal* means the one of its thread. In the main chat, with several running, `/goal pause`
    and `/goal cancel` ask which. `/goal resume` past the limit is refused and names those that run.
  - *Deploying it and going back.* The first pass of the new server starts goals that already wait behind a
    running one, up to the limit; nothing else about them changes. An older server works on this schema, starts
    no second goal and goes on with two that run. To have one at a time again without a deploy, set `maxGoals` to 1.
- **A goal that waits** (`internal/bot/goal_waits.go`, `goal_waits_for.go`). A bot that pauses a goal another bot gave
  it, and names what the goal waits for, does not wake that bot (the giver): `intelligence bot goal pause <id>
  --waits-for run:<id>|routine:<id>|time:<RFC 3339>`, or `"waitsFor"` with `"op": "pause"` on `POST
  /api/bot-turns/{id}/goals`. The giver's next turn, of any kind but a reflection or an isolated one, has the notice
  at its end: what the goal waits for, the reason, and what became of it since.
  - *It must be there.* One of: a run of the account that has not ended or stalled, an active routine of the bot's own
    (either by its id or the first 8 digits or more), or a time to come, with its zone and at most 31 days off (a
    later one is most likely a slip, and would leave the goal asleep). Anything else is refused (400 or 409) with what
    to do instead, and the goal goes on: for a run that has just ended, to look at its result. The pause's event keeps
    it (`bot_goal_events.decision`, `waits_for run <id>`). It resumes nothing: a routine of the bot's has to run `goal
    resume`, or the turn that the run's end wakes. A run's end wakes the bot that owns it, or that started it for
    something the owner asked (*Runs wake their bot*); the end of anyone else's run wakes nobody here.
  - *Any other pause wakes the giver*, as before: one without it, whatever its `--reason` says, and one by
    Intelligence itself (`stalled`, `max_rounds_reached`, a failed turn). So does one with it whose reason also has a
    word that says that the bot is stuck, asks something, or needs input, a decision, an approval or a person
    (`reasonAsksMore`, a short list of words; a name alone is not one). The answer then has `giverWoken`, and the
    command says so and how to avoid it. A round of such a goal, an audit too, has one line on the option
    (`pauseToWait`), in the turn's own text. The end of a goal always wakes the giver. What a goal asks
    (`needs_input`) is a post to the owner, and never woke it.
  - *Who pauses it otherwise* tells whom it always did: the owner, on the page, with `/goal pause` or by dismissing
    its question, a token (`--bot`), and a goal that makes room for another. A host client from before the option
    pauses as before it.
  - *A goal the owner gave to the bot that works on it* tells them of each pause, as ever. One that they asked another
    bot for is told to that bot, so of a wait they hear when that bot does.
  - *Nothing is lost.* The notice is kept on the goal (`bot_goals.giver_notice_event`, the pause it is of,
    `giver_notice_since`, `giver_notice_told`). A turn that fails or is canceled has told nobody. One pause wakes the
    giver once at most (`tellGiverNotices`): after a day in which it had no turn to be told in, or, told or not, 2
    hours after what the goal waited for is over (the time has passed, the run has ended or stalled, the routine is
    not active any more and no turn of it is on its way) when nobody has resumed it. The 2 hours are for a routine
    that looks every hour, or the turn that a run's end wakes. While the wait holds, a giver that was told is left
    alone, for weeks if need be. A second wait replaces the first and keeps its day; newer word that wakes the giver
    (the end, a pause of another kind) drops it. A goal that has gone on wakes nobody for a wait that is over, also
    when it is paused again for something else: the next turn's line says so. A paused giver is told once it is active
    again.
  - *What the owner asked does not end with it.* A goal that only waits counts as work that is open (`tellSilentEnds`,
    The main chat, above) until the giver is woken for it as above; that turn then brings the owner word, as for any
    pause.
- **Checkpoints, mandatory self-audit and safety rails.** Each goal round runs as a `kind='goal'`
  turn (reusing the thread's warm session) and checkpoints via `intelligence bot goal checkpoint
  --id <id> --decision continue|needs_input|audit|complete --progress "..."`. Claiming `complete`
  from a work round enters a mandatory `auditing` round that skeptically verifies every criterion
  against real state before completion (or loops back to `active` if gaps remain). Consecutive
  rounds without progress or without a checkpoint auto-pause (`stalled`), hitting `max_rounds`
  auto-pauses (`max_rounds_reached`), and replying in its thread when a goal is `needs_input`
  automatically resumes it and carries the reply into the next round (`answerGoalTx`): at once, or,
  while the bot runs as many goals as it may, first in line after those, which a note in the thread
  says. A message with a `goalId` answers that goal; without one, the goal of the thread that asked last, unless it says `notAnswer`: then it is an
  ordinary message and the goal goes on waiting. Live progress appears in the
  slim Goal Strip beneath the chat header of the goal's thread (only when it is `active`, `auditing`
  or `needs_input`) and in the Workspace drawer's Goals tab. The main chat has the strip of every goal that runs, and
  a tap opens its thread (with `owner_main` the background thread has them, and the main chat its one line); the bot
  list names them when several run. A goal that waits shows its question
  there in plain text, first, with an **Answer** button in place of Resume, and in the main chat and
  the bot list as well: Answer opens the goal's thread with the box ready for the answer. A long
  question shows its first lines and **Show all**; of more than two goals the first shows, and a
  line that opens the rest. Whenever what you send in a thread answers a goal, or a post you picked, the box says
  **Answering:** and which; its × makes what you send there ordinary messages, until the goal asks
  something else or you tap Answer.

**Execution** (`internal/bot/engine.go`, `scheduler.go`; `bot.Engine`, run by the server's
workers) makes a pass every 15 seconds, and at once (a second at most) when a message is posted, a
routine is run by hand, one of its host commands finishes, a running turn's agent runs
`intelligence bot reply|quiet|done|fail`, or the host of a starting or running turn reports its
agents (`fleet.AgentsTopic`, so an agent that goes idle ends its turn then); a pass that leaves a
turn settling asks for the next as soon as it is due:

- **Routines.** Due slots fire (`FOR UPDATE SKIP LOCKED`, once per slot, as before). A scheduled
  slot of a routine with a `gate_command` first queues `bot_gate_run` (firing `gating`): the host
  runs it with `sh -c` in the folder of the routine's lane, for at most 30 seconds and 1 MiB of output, at no
  model cost. It fails closed: only exit 0 with a last non-empty stdout line that is a JSON object
  with a boolean `wakeAgent` (and optionally a string `summary` and any JSON `data`) is a verdict
  (`hostclient.ParseBotGate`). `{"wakeAgent": false, "summary": "..."}` records the firing
  `gate_skipped` and resets the routine's failures; `{"wakeAgent": true, "summary": "...", "data":
  ...}` queues the turn with that summary and data in its prompt (`fired`). Anything else, a
  nonzero exit (with a verdict or not), a timeout, too much output, no output, a line that is no
  JSON object, a missing or non-boolean `wakeAgent` (`"true"` is a string), or a waking verdict
  from a host too old to say it was valid JSON (`validJson`), never wakes the agent: the firing is
  `gate_failed`, its `reason` says why with the exit code and the tails of stderr and stdout, and it
  counts toward the routine's pause (`auto_paused` and one `bot_routine_paused` notice at
  `maxConsecutiveFailures`); at the third in a row (`bot_routines.consecutive_gate_errors`) of a
  routine that has not paused, the owner gets one `bot_alert` until the gate runs cleanly again.
  `bot_routine_status` counts a gate's quiet runs (`gate_skipped`) and errors (`gate_errors`), with its
  newest run in `last_gate_at`, `last_gate_status` and `last_gate_error`. A gate that never ran (no host took it, or the host could not run it
  or never answered) is `gate_failed` too, but counts toward nothing, so the routine stays active: the
  gate is tried again, up to 15 minutes apart, for 24 hours from its slot (a recurring routine's until
  its next slot at most), `status_reason` says so, and the owner is alerted after 10 minutes (a turn
  that cannot start, below). A manual run skips the gate.

  *A gate's tools* (`internal/hostclient/gatetools.go`). The host starts `/bin/sh` for a gate, on
  Linux and macOS alike, whatever `PATH` its service has. The gate's `PATH` is `~/.local/bin`, the
  directory of the running host client, the service's `PATH`, then the system's directories
  (`/usr/local/bin`, `/usr/bin`, `/bin`, `/usr/sbin`, `/sbin`): so it finds `intelligence` and
  `pdw`, as a turn does, and `cat` or `grep`. A tool that is only in another directory of the Paseo
  daemon's `PATH`, which a turn has and the host cannot read apart from the rest of the daemon's
  environment, must be called by its full path. No login shell is asked, so nothing that a profile
  sets reaches a gate. Without `intelligence` on that `PATH` the host does not run the gate, and
  says so: that is a gate that never ran.

  A quiet verdict fails (`gate_failed`, counted as any error) when stderr has a line in which a
  shell, or `env`, says that it did not find a command: `sh: 4: x: not found`,
  `gate.sh: 4: x: not found`, `gate: line 4: x: command not found`, `gate: 4: exec: x: not found`,
  `zsh:4: command not found: x`, `env: 'x': No such file or directory`. A shell on another computer,
  whose `.bashrc` says so over SSH, counts too. Send such a line to `/dev/null` when it does not
  matter, as when a gate runs an optional tool to see if it is there. A probe with `command -v`,
  `type`, `hash` or `which` is none. A false alarm would be worse than a miss, so a line that a
  program may print as well (`page: 404: x: not found`) counts only when it starts with a shell's
  name or a script's that ends like `.sh`. Not seen: a command missing in a dash or BusyBox script
  with no such ending, a missing file named by its path in bash or zsh (they say the same of a file
  to read), a missing program that another one, such as a Python script, reports in its own words,
  and a verdict given after a tool ran and failed. A waking verdict still wakes.
- **Which host** (`internal/bot/host_choice.go`). First, a host must be allowed to run bots: `hosts.bot_turns_allowed`,
  off for a new host, because a turn carries the bot's private files and chats. Set it with **Bot turns** on
  the account page, `intelligence hosts bot-turns <host> on|off` or `POST /api/hosts/{host}/bot-turns`. Only the owner's signed-in
  browser, or an agent approval token that may edit bots (`bot_edit`, scope `all`), turns it on; a host key, the host's own or another's,
  may only turn it off (403 otherwise). It holds for every turn
  and gate, however it comes to a host: a first start, a warm agent, a start tried again, a bot or a routine with a host
  of its own, a container turn, a gate or its test. What was queued for a host before it was turned off is not
  handed to it (`fleet.Registry.Claim`). Nothing falls back to a host that is not allowed: the turn stays queued, no failed start, and
  its `error` says which computer it waits for and why. The one exception is a turn that wakes a bot for the decision on its proposal:
  it never waits, and fails at once when no allowed host is up. A turn already at work goes on to its end.

  Of the allowed hosts that are always on (connected, not archived, draining, ephemeral or `intermittent`), a turn goes to
  the one with the most room, by the numbers a workflow run's host is chosen by (`workflow.Engine.BotRoomsTx`): the tighter of the
  memory and the processors left with the turn on it, counting bot turns that the newest minute does not show yet. A host
  short of room (at a limit that queues a run, or with programs waiting for memory) comes after those that are
  not, and one without measurements after the measured. The check that decides for its runs, the static or the dynamic one, says whether it is
  short; a cap on its runs holds no turn by itself. When all are short, the roomiest takes it. A tie goes to the host of the bot's last
  turn, then by name.

  These stay where they are however full that is: a bot with a `host` or a routine with one; a bot with `keep_host` (`keepHost` in the API,
  `intelligence bot update <bot> --keep-host[=false]`; true for every bot from before hosts were chosen by room), which goes to the host of its last
  turn or, when that is down or not allowed, the first allowed one by name; a bot whose repository is a checkout on its host; a turn whose agent is still at work there, or whose gate
  just ran there (of a bot without `keep_host`). A lane's warm agent keeps its next turn only while its host is allowed, connected and not short of memory:
  one short of processors alone keeps it, since a new session elsewhere reads the whole conversation again.
  An agent that is still loaded keeps it as long as the host, as it is now, is within its limits on memory: it is in what the host uses
  already, so neither its own start nor those of others count against it. One minute over the limit does not move it, three in a row do. One that Paseo has closed needs room for one more agent.

  A routine's gate, which is light, goes to its *good host* (`bot_routines.gate_good_host`), however
  full that is, and its turn follows it as above: a bot that may move for room does not take its
  gated routines along. The first good verdict (exit 0, quiet or waking, with nothing on stderr)
  makes its host the good one; until then a gate goes to the host of its routine's own last
  successful turn, or of the bot's when the routine has none, if that is not short of room. While
  the good host is down the gate runs on another allowed one, chosen by room, so that no watch goes
  silent, and a failure there is reported as any other. It goes back as soon as its good host is up,
  also when it passed meanwhile: a gate that could not read what it watches, because a tool is
  missing or SSH is refused, may answer quietly all the same, and the server cannot tell that from a
  pass. The same goes for a good host that is up but not always on (`intermittent`, `ephemeral`) or
  draining: the gate runs on another one by room, and settles there only by the bot's `host`.

  A good verdict changes the good host only when the gate was sent to a host set by hand (the bot's
  `host`), or when the old one was archived or no longer allowed by then
  (`bot_routine_firings.gate_settles_over`, settled as the gate is sent). It does not when the
  routine's own `host` or its gate command was changed before the answer, even if it was changed
  back. To move a gate, set the bot's `host`, wait until a scheduled run has passed there and
  `gate_good_host` names it, then clear the bot's `host`. Only a scheduled run's pass moves a gate;
  a test of it (**Test gate**) never does. To see where each belongs:
  `intelligence sql "SELECT name, gate_good_host FROM bot_routines WHERE gate_command <> '' AND status = 'active' ORDER BY name"`.
  A host set by hand comes first: a gate runs on its routine's `host` or its bot's. A routine with a
  `host` has no good host, and changing that `host` forgets one.

  A bot that moves keeps its bot files (the next turn waits until the last one's are back) and gets a handoff from its last
  session in the new one's prompt. Other files in its folder stay behind: keep the host of a bot that has some. A lane never has agents at work on two hosts: while
  one of its agents still works on another connected host, that is stopped first (told again at most once a minute) and the turn waits, saying so (`bot_turns.agent_wait_since`); and one that
  comes back with its lost host while the lane runs elsewhere is stopped. An agent that its host only reloads while it is idle (`initializing`, with nothing sent to it since) is not at work. After 10 minutes, once the owner is told that the bot cannot start, the wait ends: the
  turn starts on that host, if it may run there and no other host has an agent of the lane at work, and else fails, saying why, for the owner to retry.
- **Testing a gate** (`Engine.TestGate`, `internal/bot/gatetest.go`). `POST
  /api/bots/{id}/routines/{rid}/test-gate` runs a routine's saved gate, and `POST
  /api/bots/{id}/test-gate {"gateCommand"}` one being written, as `bot_gate_run` on the host a
  scheduled slot would use, waits up to 35 seconds for it and answers `{ok, validJson, wakeAgent,
  exitCode, summary, data, stdout, stderr, error, durationMs, host, commandId}` (`ok` is a verdict
  a slot would act on). It costs no model and changes nothing of the routine's: no firing, no
  turn, no failure count. A host that does not answer in time gives `ok: false` with why. A
  container bot's gate runs in a container of its own (V2 container turns, Its gates), and its test
  waits up to 80 seconds. `intelligence bot routine test-gate <bot> <routine id>`
  (or `--gate <command>`) prints the answer and exits 1 unless `ok`.
- **Turns.** A lane runs at most one turn at a time (`starting` or `running`), the oldest queued
  first and chat before other work, while the bot has a place for it (Lanes, above); the next also
  waits until the last one is settled and its workspace sync has landed, so it never rewrites the
  lane's folder before what the last agent wrote there is read back. Its
  runtime's `TurnLauncher` starts it: `paseo` (V1) queues `bot_turn_start` on the bot's `host`
  (or the routine's own, if it has one: Lanes, above), else on the best always-on host of the account that can run
  its model (Which host, below). None up that may run bots: it stays
  queued, saying why; some up, but none that can run the model: the turn cannot start (below), saying so.
  A gate goes to its good host or, before it has one or while that is down, to another allowed always-on one. `container` runs it in a run container (V2 container turns, below) while the server has the V2 runtime on
  (`WORKFLOW_CONTAINER_RUNTIME`), and fails it with `container runtime for bots is wired in V2`
  while it is off. A chat turn
  runs on the foreground model, a routine's on its model class (background by default:
  `bg_provider`, `bg_model`, `bg_thinking`). A fixed model needs a host whose `provider_models` list it
  and whose daemon has not refused its provider, as a workflow run's does. A bot with a model group
  picks its model (`internal/bot/models.go`) from the first of these that can run on one of those
  hosts, each tried on every host, in the same order, before the next:
  1. its preferred model, with `prefer_model` (`bg_prefer_model`);
  2. the model its session is on, when the turn carries one on: a chat's or goal's earlier turn in the
     thread, or an earlier run of a routine that is not isolated, unless it leaves that session for its
     size (Large sessions, below). A bot whose model settings for that class changed since that turn
     (`bots.model_changed_at`, `bg_model_changed_at`), or whose group no longer has that model enabled,
     chooses again. For a bot with a preferred model, this keeps the backup it is on until the preferred
     one can run again;
  3. the group's best eligible model;
  4. the fixed model, as the last resort.

  The first two are passed over only when they cannot run (`workflow.ModelCannotRun`): the provider is
  disabled or the host does not have the model, or every login in use there is signed out or has under
  1% left of a window that covers it, until that window resets. A session's model that came from the
  group stops sooner, at the reserve the group keeps for other work (5%, `model_group_reserve_pct()`,
  which `model_group_candidates` reads too): the group is then asked once, and the session stays on
  what it gives. A login or quota nothing is known of can run. A retry after a
  provider's error skips the model that failed at every step but the last. `bot_turns.backup_for` is
  the preferred `provider/model` a turn stood in for (for a group-first bot on its fixed model, the
  group's name), empty otherwise. The group is asked, on each host in turn up to the first that has an
  eligible model (hosts passed over record no suggestion), with the same
  suggestion engine as workflows (`workflow.Engine.SuggestGroupModelTx`, in the start's
  transaction: ranked by available quota and charged to its pool, recorded in
  `workflow_model_suggestions` with `requested_by` `bot:<bot id>`). Nothing eligible (or the group
  deleted) on any of them: the fixed model if the bot has one, on a host that has it, else the turn
  cannot start (below). A bot's own `host` is kept whatever it reports. A turn that waits
  for a host asks nothing. The warm agent carries over only while the chosen provider and model
  stay the same, and its context has not stayed large (Large sessions, below); in a container, its session does (V2
  container turns, below). `bot_turns` records the
  `runtime`, `provider`, `model`, `thinking`, `model_group_id` (when the group was asked, or the kept
  model came from it), `model_suggestion_id` (when the group was asked), `start_command_id`,
  `workspace_id` and whether it `reused_agent`; when it did not, why in `session_break_reason` and
  whether its prompt had a handoff (`handoff_included`). `context_tokens`, of at most `context_window`,
  is how full its agent's context was at its end. `prompt_rules_hash` (the shared rules it ran with) and
  `end_files` (the bot files it left) are what the next turn compares.
- **Large sessions** (`internal/bot/rotate.go`). Every request of a warm session reads its whole context, so
  one that stays large costs that on each turn, whatever the turn is about, and keeps its lane on the model it
  began on. How large a session may grow is not limited, and work in progress is never cut short. Each host reports
  how many tokens each agent's context has (`agents.context_tokens`, of at most `context_window`), as its provider
  tells Paseo, whatever the provider (Claude, Codex and Antigravity do), and the agent's newest turn keeps it
  (`bot_turns.context_tokens`), as Paseo forgets it when it closes an idle agent. A context is large from 200,000
  tokens, or from three quarters of a model's that takes less. When a turn is about to go on with a session that is
  large, it starts a new one instead, if the old one
  - has been idle for 30 minutes (`session_break_reason` `high_context_idle`), or
  - has been large for 3 hours, however busy (`high_context_sustained`): since the first of its turns that ended so
    with none since that ended smaller, as after a compaction, over all of them, however many. A turn whose context
    was smaller for a time and large again by its end (`context_low_at`) starts the count again at its end. A turn
    that says nothing of its context changes neither.

  Not while the agent or a sub-agent of it is at work, nor when nothing is known of its context (an
  older host, or a provider that does not say). Nor while there is nothing to hand over: the session
  goes on, and the next turn looks again, until its transcript has come (something it said or did in its
  last turn included) and gives a handoff that tells of this session. The new session has that handoff,
  and in a chat the recent conversation, that any new one has; a topic's turn or a routine's gets a
  handoff then too. Its model is chosen as a new session's: the preferred one, else the group's best
  now, not the one the old session was on. Its host is chosen as any new session's too: the one its
  folder is on, or, for a bot that may move, the one with the most room. Once the turn succeeds on
  an agent of its own, the old one (`replaced_agent_id`, on `replaced_agent_host`) is archived; its
  transcript stays. When the turn fails or is canceled the old one is kept, as the next turn goes on from the
  last that succeeded. Each pass of the engine looks for those still to be archived
  (`replaced_agent_archived_at` is NULL) and sends one `archive_agent` with `onlyIfIdle`
  (`replaced_archive_command_id`) when the host is connected and neither the agent nor a sub-agent is
  known to work; in the 15 minutes after the turn, or the old agent's last, settled, only once that one's
  transcript is here whole and no answer of it is held back, as a cut answer may still be put right, or
  fail its turn. The host asks its Paseo daemon again just before it archives, and leaves an agent alone
  that works by then, waits for a permission or has background work, or has a sub-agent at any depth that
  does (result `agentBusy`). After that, or a command that failed or expired, another is sent five minutes later, until the agent is archived or its
  host no longer knows it. One that a later turn went on with is kept. An isolated turn's
  session is never left so: it is archived on its own terms (below). Those still waiting: `SELECT id,
  replaced_agent_host, replaced_agent_id, replaced_archive_command_id FROM bot_turns WHERE
  replaced_agent_id <> '' AND replaced_agent_archived_at IS NULL AND status = 'succeeded'`. For example, each session left so and
  how large it was: `SELECT t.started_at, t.session_break_reason, p.context_tokens, p.provider AS was,
  t.provider AS now FROM bot_turns t CROSS JOIN LATERAL (SELECT context_tokens, provider FROM bot_turns
  WHERE agent_id = t.replaced_agent_id AND bot_id = t.bot_id ORDER BY finished_at DESC LIMIT 1) p WHERE
  t.replaced_agent_id <> '' ORDER BY t.started_at DESC`.
- **A turn that cannot start** (`internal/bot/start_retry.go`) is delayed, not lost, and its work is
  never done twice. When it is certain that no agent got the turn, it goes back to `queued` with
  `start_failures` counted, why in `error` (kept until it runs), and `start_retry_at`: after 15
  seconds, then doubling to 5 minutes (a one-time routine's scheduled run: to 15 once it has failed
  for an hour), for 24 hours. It is
  certain when the server refused the start (no eligible model, say), when the command expired
  before any host was sent it, or when the host answers `neverGiven`, or, sent it once, `notStarted`. `notStarted`
  is of that delivery: it failed before asking Paseo for an agent, or Paseo refused and keeps no agent with
  the command's label. `neverGiven` is of every delivery, so a start that a restart of the host client
  cut off, and that then fails, is retried too. For it the host notes the command in
  `~/.local/state/intelligence-host/bot-starts` (`internal/hostclient/bot_start_marks.go`) just before each
  request that can give an agent the turn, on the host and in a container, and takes back only its own note, with
  the same proof. It does not make the request without the note, keeps notes for 7 days, and does not say
  `neverGiven` when they cannot be read, or of a command sent again that is older than the directory. The bot's
  other turns run meanwhile, and a new message in the thread joins the waiting turn and has it tried
  at once. When the time is up, or a retry cannot help (a start too large to send, a runtime this
  server lacks), or it is not certain (a start sent with no answer, or an older host's failure), the
  turn is `failed` with `start_failed` (and `start_uncertain`), and the owner gets a `bot_alert`
  (unless the 10-minute delayed-start alert already went out for this start attempt): for
  a message, a one-time routine, or a recurring routine's first run in a row to fail so. When a message's turn
  only worked for something the owner had asked in another chat, the bot they asked hears of it first, with
  the switch of The main chat (`owner_main`) on; if no turn of that bot can start either, or without the switch,
  the owner is told that their message was answered but the work behind it could not start. `POST
  /api/bots/{id}/turns/{tid}/retry` queues that same turn again (a message's turn that did run, and
  failed without a reply, is replaced by a new one instead, `retry_of_turn_id`, which takes its
  messages and is told what it is, once; one that failed at its provider is tried on another model,
  if a group has one); a goal's round is not retried
  (409): the goal goes on by its own rules, and its next round takes the message a round that
  never started had. A start that turns out to have worked after its turn was given up on is that
  turn's agent after all, or is stopped if its lane runs another turn by then (not for another lane's,
  unless both work in the bot's main folder); one that worked after
  a retry had replaced it (`bot_turn_replaced_starts`) is stopped too, so one agent does the work. None of this counts
  toward a routine's `maxConsecutiveFailures`. A one-time routine is not used up by it: it stays
  `active` while its run waits, `ended` once that has an agent, or `paused` (saying its job was not
  done) when it is given up on; pausing or rescheduling a routine cancels its waiting run. Removing one, by
  its bot or its owner, cancels every turn of it that has not started, retried or not (`error`: `its routine was
  removed before it started`), as its instructions go with it; one already started goes on.
  Once a turn, or a routine's gate, has been unable to start or run for 10 minutes (its start fails, no
  host is connected, no host can run the gate: `bot_turns.start_delayed_since`,
  `bot_routines.gate_failing_since`), the owner gets an urgent `bot_alert`, which quiet hours do not
  hold back (`internal/bot/start_alert.go`). It is sent once per outage and account, naming the bots
  delayed by then: it covers others that follow until a turn of the account starts, or a gate that had been
  failing runs (`passed_at`; editing or pausing a routine ends nothing), and
  the bots it named until they start themselves, so a bot that alone is broken is told of once
  (`bot_start_outages`). A bot it covered without naming that is still stuck 20 minutes after the
  outage passed gets an alert of its own, and a gate gets one until it runs again. An outage nothing
  was seen of for two days is over. For a bot that runs several turns at once, each lane's delay is
  its own: a chat that starts neither puts off the alert of a routine that cannot start beside it nor
  has it sent again. A turn that waits only for its lane or for a place is not delayed, also when its
  own start had failed before: it waits for a turn that has an agent. Behind turns that are themselves
  only starting it goes on being delayed, so several that all fail, tried by turns, alert on time too.
  The same goes for a topic's turn (Channels), also behind work of the bot's own that is due and cannot start.
  A one-time routine with a `tooLateAfter` is retried until then at most, and expires (above).
  A one-time job that starts over 5 minutes late is told so, and to check first that it is still
  wanted and not already done, else to do nothing but say it skipped it. For example, what waits or
  was given up on: `SELECT bot_id, kind, status, error, start_failures, start_retry_at FROM bot_turns
  WHERE start_failed OR status = 'queued' AND start_failures > 0 ORDER BY created_at DESC`.
- **On the host.** `bot_turn_start` writes the bot's files into its own directory,
  `~/.local/share/intelligence/bots/<bot id>` (mode 0700; `hostclient.Watcher.BotsDir`), or with a
  `laneId` into `threads/<lane id>` under it (`internal/hostclient/botlanes.go`), refusing
  any path that is absolute, hidden, has `..` or passes through a symlink, and removes workspace
  files the bot no longer has (but a skill's companion file only once the server has sent it,
  `.skill-files.json`: one whose collect was lost, or a binary, stays) and any `CLAUDE.md`, `CLAUDE.local.md` or `AGENTS.override.md` the
  turn did not send (left from an earlier turn or written by the agent, one would stop its agent
  loading `AGENTS.md`); it writes the turn's id to `.turn`, and to `.turns/<agent id>` for the agent
  that serves it. A start (and a gate's refresh) carries at most 2,000 files and 12 MiB, attachments included:
  companion files are left out first, and named (`keepFiles`) so the host keeps its copies
  (`hosts.bot_keep_files`). Once one is finished, its row in `commands` keeps all its `args` but the `files`: the
  server drops those after it has followed the result, and looks once after it starts for rows that still have them
  (`internal/bot/sent_files.go`).
  A folder syncs at most 1,000 companion files; the rest stay on the host.
  A skill's script (`#!`) is written executable. What the bot keeps in its main folder that is not a
  bot file (data, a skill's binary) is linked into a lane's folder at the same path, and the main folder itself at `shared`.
  Each folder is a Paseo
  directory workspace: no Git repository. Unless the turn is isolated (`isolatedSession`), the
  warm agent (for a chat or goal turn, its thread's last succeeded turn's, so a routine never evicts
  it; for a routine that is not isolated, that routine's own last succeeded turn's, never a thread's
  or another routine's; on the same host, provider, model, shared rules and launch environment) is
  reloaded if archived or (for a chat or goal turn) closed by Paseo for being idle, and gets the turn
  with steer (a send whose outcome is
  unknown fails the turn: a second agent would do its work twice); if it is gone, errored, closed (for
  a routine), launched with another environment or refuses it, a new agent starts there with the whole bot prompt and `INTELLIGENCE_BOT_ID`, `INTELLIGENCE_BOT_TURN_ID` and
  `INTELLIGENCE_BOT_DIR` in its env. `intelligence bot reply|request|card|quiet|notify|file|done|fail` take the
  turn from `--turn`, else `$INTELLIGENCE_BOT_DIR/.turns/$PASEO_AGENT_ID`, else
  `$INTELLIGENCE_BOT_DIR/.turn`, else `$INTELLIGENCE_BOT_TURN_ID`, so an agent never acts as another's turn.
- **How long a start took.** A `bot_turn_start`'s `commands.result` has `botStart`: the milliseconds
  each step took (`filesMs`, `connectMs`, `lockMs`, `inspectMs`, `reloadMs`, `sendMs`, `workspaceMs`,
  `createMs`, `totalMs`), `reloadReason` (why the warm agent was reloaded first: `closed`, `archived`
  or `stale`, an Antigravity login that rotated since it was loaded; `error`: it had failed, so a new
  agent was started instead; else `none`) and `idleMs`, how long the agent had been idle, counted from
  `idleFrom`: `turn_end`, or `last_message` when the host client started after that turn ended (the
  real time is then shorter). It has no text of the turn. The host logs a start past 5 seconds. The host
  client starts again at every update of the server: it first lets starts under way end, for at most 30
  seconds, and keeps which Antigravity agents hold the current login in
  `~/.local/state/intelligence-host/fresh-agents.json` (`internal/hostclient/freshagents.go`), so that
  an update makes no warm agent `stale`. A host
  client from before it reports none. For container starts see V2 container turns below.

  ```sql
  SELECT result->'botStart'->>'reloadReason' AS reason, count(*),
    percentile_cont(0.9) WITHIN GROUP (ORDER BY (result->'botStart'->>'totalMs')::int) AS p90_ms
  FROM commands WHERE kind = 'bot_turn_start' AND result ? 'botStart'
    AND NOT (result->'botStart' ? 'container') GROUP BY 1;
  ```
- **The prompt** (`internal/bot/prompt.go`) gives the bot's identity (name, slug, role, bot and
  turn ids), `SOUL.md`, `AGENTS.md` and `USER.md` (4,000 characters each) and `MEMORY.md`
  (12,000) (but not `AGENTS.md` when the turn's provider, a model group's choice included, loads it
  from the bot's directory as its project instructions: Claude Code, Codex and Antigravity do, so
  a one-line note stands in for it and it reaches the model once; it stays when the turn could not
  write it there, or when the bot has a file that stops the agent loading it, written there this
  turn or not: Claude Code's `CLAUDE.md` or `CLAUDE.local.md`, Codex's `AGENTS.override.md`), an
  index of its own skills (each with its `SKILL.md` frontmatter `description`, else its first line of
  text, how many companion files it has, and a note when a `SKILL.md` is over 16 KiB), pages and
  recent memory, About you (above), the rules (fleet-wide skills in PDW via
  `skills__skill_search`, `skills__skill_read`, `skills__skill_edit`, `skills__skill_write` and
  `skills__skill_delete`, with provenance naming the bot, turn ID and reason; bot-specific skills and
  files in its own directory), the `intelligence bot` commands, then the turn: the thread's new messages, or the routine's instructions (and what
  its gate said) with the `HEARTBEAT_OK` / `NO_REPLY` convention. Its rules also say to read
  skills (start-here included) silently, never quoting or dumping one into a reply, to answer a
  quick ping or simple question in a sentence or two without a full sweep, and to hand off
  building, changes/fixes and multi-step errands to a Factory Task (keeping thinking, planning,
  briefing and review in its own turn, and verifying the brief's proof of done before reporting done).
  In a turn it may change its own files and routines, send messages, edit shared skills and take urgent safety
  steps (heat, locks). Reruns, services, timers, production settings and database writes always go through a workflow
  (one failed CI job or build: `intelligence bot runs action`), as does work that grows. **Writing to the owner** covers only what the owner reads (briefs, notes,
  messages to bots and guest or business messages keep their own rules, and a style in the bot's own files
  wins): the answer first, then one ask at most, in at most 60 words, and the rest as the reply's details (above),
  with no limit for a draft to approve or a list the owner asked for. Its mistakes, who can wrongly get in or is locked out, what is
  unsafe or broken and any question are never only in the details; what was checked, timing, small risks and what is unconfirmed go there. Plain words, full links, times in the owner's zone, and that a goal's answer, or a decision on
  the bot's own proposal or session request, wakes it by itself (Askers hear the decision, below), so it never asks for a
  "Done" (other approvals it checks itself). These shared rules are no
  longer than they were before replies had details (`TestSharedRulesDoNotGrow`): add a rule by cutting another.
  Every turn, a continuing one too, starts with the time where the owner is, by its zone's name: the zone
  their phone or browser last reported when they sent a bot a message (`owner_time_zones`). When the home
  zone's clock (`NOTIFY_TIME_ZONE`) differs, its time is beside it, for the home and its guests, and an example shows how to write both
  to the owner (a message for someone else gives only the time where they or the place are; commands, schedules and files keep their format). With no
  zone known, neither is given. Both are in the turn, not in the rules that `prompt_rules_hash` covers, and
  routines keep the zones of their own schedules. A chat
  turn's whole prompt (what a new agent gets: a first turn, a restart, a model switch, a host move, a
  large session left, or a container turn that does not go on with its lane's session) ends with `## Recent conversation history`: the thread's
  newest 16 messages other
  than the turn's own, oldest first, within 16 KiB (each cut to 4,000 characters), each one whose
  turn failed marked `NOT ANSWERED`, and one whose turn was canceled marked to be left. A chat or
  goal turn's then has `## Handoff from previous session` (`internal/bot/handoff.go`): a compact summary of
  the lane's last useful session, from `transcript_entries` with secrets redacted, and one `intelligence sql`
  command to read the rest. A warm agent
  gets the turn alone, as it has them, led by what may be stale in its session: the time now and how
  long it was away (after more than an hour), the bot files that changed since its last turn (`SOUL.md`,
  `AGENTS.md`, `USER.md` and `MEMORY.md` to read first, the others only if needed), its open goals
  (`None.` when it has none) and, for the primary bot, the live roster. The turn itself names the messages that went unanswered since
  the thread's last succeeded turn, without their files. An attachment reference in those messages, a goal
  or the roster is not resolved: only the turn's own files are sent.
- **Live facts** (`internal/bot/live_facts.go`). A turn of the account's primary bot that answers the owner (a
  message of theirs in a chat, or a topic that their post woke it in; no routine, goal round or other bot's
  message) has a short block in its turn part, "Live facts, read by the server at ...", in the owner's zone, so
  that it does not answer from memory:
  - what needs the owner: each row of `needs_you`, then the waiting topics, the open decisions
    (`bot_owner_posts`, also those that wait behind another) and every open urgent post that it
    does not have, one line for each thing (urgent posts of the last 24 hours first; outcomes, `asked`, are not listed), with its full link (`PUBLIC_URL`; without it, a path);
    A decision that links to a run's current question is on the run's line and counted with it, and the count says
    how many posts are so linked: at a regular step a run takes no request from a post, and that both ask the same is not proved.
    It must be about no request, and its only link to a run or request the full address of that run's page here; the run must
    wait for the owner, and have asked last before the post was written. Only these lines are changed, no record and no rule;
  - the runs that wait for a step only the owner can do (`workflow_run_wait_status.needs_owner`), listed only
    when they are not among those;
  - each machine's running, queued and waiting runs, free run slots ("no limit" for a host with none, where
    `host_capacity.slots_free` is 0), free CPUs and memory and the age of that reading, over 3 minutes old "not
    checked", as is CPUs or memory the host could not read in that minute; one that is away says so;
  - each Claude login the gateway routes to: whether it is cooling now, and each quota window's percent used and
    reset (`subbroker.LoginQuotas`, with the router's own reading of the quota headers in `gateway_login_state`, and `usage_pace`), over 15
    minutes old "not checked";
  - that Outliner proposals are not checked: the server cannot read them.

  The facts are read when the turn really starts, also after a wait or a retry, before the transaction that starts
  it and with the bot not locked: each source in a read-only transaction of its own, all within 0.9 seconds. One that
  fails or is too slow says "not checked" and why (the server's log has the error), and the turn starts all the same; "none" is
  only for a read that found nothing. Others' words are quoted, on one line, cut, with secrets redacted and
  attachment references disabled. The block aims at 1,500 characters and is never over 2,500: a list that is cut
  says how many it leaves out and where to read them. A message steered into a turn that is already running
  brings no new block: no prompt is built for it.
- **Reconciling.** A running turn ends when its agent has finished (`internal/bot/turn_end.go`): it is
  `idle` after it replied, kept quiet or answered otherwise (`transcript_entries` after the turn's
  `transcript_seq`), and that idle is news of this turn. A host's reports and its transcripts arrive apart,
  each as late as it may be, so an idle whose `agents.updated_at` is older than the turn's newest entry
  (`at`; both are the host's clock), or from before a message its transcript does not show yet, ends
  nothing: the turn stays open. The same goes for an `error` or `closed`. The turn then ends a second after
  the idle and the whole transcript are both here, so a provider's error, which comes last, is seen.
  An agent's text is sent as it is written, piece by piece, and a first piece looks like a short answer, so
  only its host can say that this is all: each time it has read a timeline to the end while the agent was not running, it
  says so with the last batch it sends, or with an empty one (`transcripts.whole_at`, the `agents.updated_at` it was
  read at). Without that word for the idle the turn ends on (a host with an older client never gives it) the turn waits for it,
  for at most 30 seconds. An agent's error waits for it in the same way. A status that never catches up, or has no time, is believed once the host has still
  reported it 2 minutes after the turn's last news, so such a turn ends within about 3 minutes; after 5 seconds when all that is newer than
  the idle is tool calls that failed or were canceled at most a quarter of a second later, which is how stopping an agent dates them. Unless
  the turn kept quiet (`no_change`), its final `assistant_message` written **after** its last
  `intelligence bot reply` call (in transcript order, never host-vs-server clocks) is posted to the
  thread as its reply (outcome `replied`), even when the turn already posted an earlier reply —
  including a turn the agent ended with `intelligence bot done`, which waits until the agent is idle
  and its transcript has caught up (up to 2 minutes) before reading its final answer, notifying, or
  collecting. Such a turn is over, so without its host's word that the transcript is whole it waits only 5 seconds
  after the later of the idle and the newest entry for a last text; but 30 seconds when its last entry is a text
  from less than half a second before the idle, which may be a first piece.
  A recorded reply stands at the tool call whose command has `intelligence bot reply` and
  whose output shows its `"id": N`, so output shortened with `head` or `grep` will do, or at any call
  that shows its whole JSON (`internal/hostclient/bot_reply_calls.go`, for both runtimes).
  A reply that cannot be placed, for example one sent to `/dev/null`, has nothing more posted after it.
  Nothing extra is posted when nothing was said after the last `bot reply`, when the text is empty,
  `HEARTBEAT_OK` or `NO_REPLY`, or when it is the same as or part of a reply already posted in that
  turn (ignoring spaces and line breaks). When a turn has not replied yet, a
  routine's `HEARTBEAT_OK` or `NO_REPLY` (alone, or as the first or last word) posts nothing
  (`no_change`). Such a word takes back only what the agent said in the same one of its own turns. When a command that it had left
  running ends, an agent wakes by itself, and often has nothing to add: the quiet word it then says leaves the last
  text of its own turn before that one (before all of them, if it woke more than once) as the answer, which is posted by the
  same rules, once. It stays quiet when that text is a quiet word or a provider's error too, stands before a reply, was posted
  already, or when a message reached the agent in between. Other words that it says once awake are the answer, as the last text always is.
  `transcript_entries.turn_id` says which turn is which, and only for Claude does it say who began it (`foreground-turn-…`,
  `autonomous-turn-…`): for other agents, and for an entry without one, the last text alone counts. `intelligence bot quiet` and a reflection
  are not changed by this. The phone notice (still one notice for the turn), the bot list preview, Needs you,
  the answer returned to another bot that asked, and MCP cards all use the turn's last reply. It fails
  when its agent errors or stops for 10 minutes without
  answering, or it runs past its limit (its agent is canceled); a routine's failure counts toward its
  pause. A report sent while the host's Paseo daemon is away has no agents, so a missing agent may still
  be at work: only one missing for 5 minutes without a break ends its turn, with the last it said, or as
  failed (`its agent is gone`). Each time it is back the count starts again, as it does when the server
  restarts (it is kept in memory).
- **An answer that was cut off is put right** (`internal/bot/cut_answer.go`). When the 30 seconds were not enough, what
  is here is posted, unless it may be the beginning of `NO_REPLY`, `HEARTBEAT_OK` or a provider's error, or comes after a
  reply and would post nothing (a quiet word, or words that are in the reply): then nothing is, and
  the turn's `summary` says that the end of its answer had not come. If no more comes and its host still has not said that this is all,
  what was held back is posted later when it can be an answer in itself: one word such as `NO`, `You` or `Your` 30 seconds after the turn ended,
  and `API` or several words of an error (`Not logged in`) 10 minutes after. If such a word then turns out to begin an error or a quiet word, it
  stays as it was posted. What is no answer (`NO_`, `HEARTBEAT`, `API Error: 5`) is never posted. When the rest comes within 10 minutes, a posted
  text that is the beginning of it becomes the whole text, once, in place (its `client_message_id` is then
  `whole-` and its id), only ever from the text it was read from, not from another of the turn that begins alike, with the cards of the whole turn, and an open chat shows it. A post in the main chat made from it changes too. The owner
  gets no second notice. A bot that got the cut answer gets the whole one as a new message, once, which says that it replaces the
  last; in a topic, so do the bots it mentions. An answer held back, or taken for a quiet one, is then posted, kept quiet or fails the turn, as it would
  have been. What a bot sent with `intelligence bot reply`, what the owner wrote and a text that is not the beginning of the whole one are never changed.
  A container bot's answer cannot be cut: its host sends it in one piece, read from the agent's own timeline once the agent has been idle twice in a row.
- **An isolated turn's session is archived** (`internal/bot/onetime_sessions.go`) once the turn is over (succeeded,
  failed or canceled), its files are back and nothing new came of it for 15 seconds: no turn goes on with it, and
  Paseo would keep it in memory for an hour. Its transcript stays (`bot_turn_agents`). The server sends
  `park_agents` with `doneAt` only for a session that is idle, that no other turn that waits, works or is not
  isolated has, and that nobody wrote to since; the host leaves it alone if it or a child of it works, waits for a permission or has
  background work, or if its transcript has more than the server's copy. It is asked five times at most, 1, 2, 4 and 8 minutes apart; then
  Paseo's hour ends it. The turn never changes for it, and no turn waits for it. The sessions of chats, goals, topics
  and routines that are not isolated stay, as their next turn goes on with them, until one is left for its size (Large sessions). What became of each:
  `SELECT created_at, status, error, result->>'notArchived' AS why FROM commands WHERE kind = 'park_agents' AND args ? 'doneAt'
  ORDER BY created_at DESC`.
- **An agent that finished, but still runs** (`internal/bot/finished.go`). A command that never ends keeps its agent `running`, also when the
  agent went on without it and is done. Such a turn ends after 5 quiet minutes as any other does: its answer is posted, its files are saved, then its goal's
  next round can start; and its agent is stopped, so the lane's next turn starts a new session (`session_break_reason` `agent_stopped`). All of this must
  hold: the turn replied, notified or kept quiet (a goal's round: recorded its checkpoint); the agent's last word is the newest entry of a
  transcript with no part missing, no older than the agent's status, and does not say that it waits, comes back or goes on; no tool call is open, but for one that the agent
  went on without (it thought or spoke after it, and then finished other work); it left nothing running in the background; no
  message is on its way to it; and its host, with its Paseo daemon and the agent, reported all the while: after more than a minute without a report, a time without its
  daemon, or a restart of the server, the 5 minutes start again (`reportedSince`). In any doubt the turn goes on to its limit. It is not told to wrap up
  until those 5 minutes are over, as a message would keep it open.
- **How long a turn may run** (`internal/bot/time_limit.go`). A chat's messages wait behind its running
  turn, so a chat, routine or topic turn is stopped at 20 minutes (`timed_out`), and the owner gets
  one `bot_alert` that says so (or its routine's pause, when that is what it led to; or nothing more, when
  they were told that the routine's own computer is not connected, it still is not, and the routine will run
  again, which a one-time, paused or ended one does not). It has normal urgency:
  quiet hours hold it until they end, and `notify_policy` `urgent_only` lets it through all the same. With
  `none` no alert is sent, as for any other notice: the failed turn shows only in the app and in
  `bot_turns`. At 5 minutes, and again more firmly at 8, its agent is told by a steer to save what it
  found, hand longer work to a workflow run, and reply now, so that it ends within 10 minutes (`wrap_up_at` is the last that arrived; one
  that does not arrive is sent again), also when it has replied, notified or kept quiet by then and works on. It is told to finish an
  urgent safety step (heat, locks, a guest who cannot get in) or an owner's decision first. A retry keeps the turn's own limit. A container's
  agent is told at the same times; its host leaves one that is idle alone, as it may be done. A bot whose turns must be longer has a limit of its
  own: `bots.turn_limit_minutes`, 15 to 240 (`PUT /api/bots/{id} {"turnLimitMinutes": 60}`, `intelligence bot
  update <bot> --turn-limit 60`, or a proposal; 0 for the default), and it is told at 5 and 8 minutes, or
  once, at half a limit above 20. The owner alone can give one unfinished turn its own (`POST /api/bots/{id}/turns/{tid}/limit`). A goal's
  round is told at 5 and 8 minutes too, to record its checkpoint and end, as the next round goes on from it, and is stopped at 30 minutes,
  whatever its bot's limit (one with a longer limit of its own is told once, at half of it). A reflection, which is meant to take long, is told nothing and keeps 2 hours; workflow runs are no turns and have no such limit.
  A turn whose agent has ended it by itself is not stopped at its limit: only the end of its transcript is waited for (Reconciling, above), and its answer is posted.
- **Long chats and routines** (`internal/bot/stall.go`). For a default message or routine turn, the engine
  records `handoff_at` and `handoff_seq` at eight minutes. The same turn keeps its inputs, files and lane.
  After the firm steer, a turn with the full evidence of completion above needs one minute of quiet reports.
  From minute nine, if the agent has only received input or thought, with no progress for a minute,
  the host may stop it once. It checks the live agent and transcript again first. Only a confirmed stop,
  idle report and complete unchanged transcript allow a single retry. Tool use rules out replay.
  If tools went quiet at least two minutes before the checkpoint and only the firm steer followed,
  the same verified stop can instead leave a failed turn with its original request open. Its
  `stall_command_id` points to the action list in `commands.args->'ifStalled'->'actions'`, including
  edits and any uncertain shell. Inspect that transcript and the collected files before continuing.
  Once a stop with an action list has been requested, a later provider error cannot trigger an
  automatic retry, even if the host refused the stop.
  A confirmed tool handoff gets one ordinary notice for any input, including system messages and
  routines. When the failure pauses a routine, the pause notice covers the handoff. The turn audit
  shows `tool_handoff` and the disposition of that notice. Quiet hours defer delivery and restrictive
  policies suppress it. The hard-timeout exception applies only at the actual time limit.
  An open shell requires a visible local agent with no surviving tool process. Pending permissions,
  questions, background work, new activity or a final answer block the stop.
  The usual limit still applies to work in progress. Explicit limits and goal rounds keep their own timing.
- **A turn that ends in a provider's error** (`internal/bot/provider_error.go`): when the agent's
  last message is the provider's or its CLI's own error (an API error, a usage limit, a refused login;
  `DetectProviderError`, which leaves alone a reply that only talks about one), it is never posted as
  the bot's reply, even after an earlier reply. The turn is `failed` with that `error`, and is retried
  once, at once, by a new turn (`bot_turns.retry_of_turn_id`) that takes over its messages or routine
  firing, in a new agent, on another model of the bot's model group when one is eligible
  (`exclude_model` is the one that failed). Its prompt says what failed and to check what was already
  done before acting. A paused bot's turn is not retried, nor a goal's that has checkpointed or whose
  goal has stopped. A retried failure counts toward neither a routine's pause nor a goal's stalls; when
  the retry fails too, it counts and the owner gets one `bot_alert` with the reason
  (`retry_alerted_at`), unless the routine or goal paused and said so, or a try had already answered
  the owner (its reply is the notice then). A chat or goal turn that fails with no retry alerts the
  same way when it leaves a message from the owner unanswered. One that had replied to it on the way (`bot reply`, no `--ack`)
  and then failed at work alerts once too, as `<Bot> stopped before finishing` with the reason (one stopped at its time limit says that instead), unless it was tried again or the
  bot has answered the owner in that thread since. This alert, a failing gate's
  (`gate_error_alerted_at`) and a routine's or goal's own pause (`pause_alerted_at`), when quiet hours
  hold them back, are sent once those end, or after 10 minutes if they never do.
- **Routine notices.** An inactive bot or a policy that excludes ordinary notices closes a gate or pause
  notice without sending it. Each triggering firing keeps its own `notice_state`, `notice_recorded_at`,
  and, for delivery, `notice_event_id` and `notice_sent_at`. A deferred notice can be retired by recovery.
  The routine's alert markers prevent duplicates. Use the firing's event for evidence of notification.
- **Last 24 hours in SQL.** `bot_owner_starts_24h` has one row per owner message and account percentiles
  in seconds. Inputs to an already running turn can have negative intervals. Missing timings stay null.
  `bot_turn_audit_24h` connects attempts, retries, non-ack answer IDs, durations and failure events.
  For failed turns and goal pauses, `failure_notice_state` distinguishes policy suppression from
  quiet-hours deferral and delivery. The first decision time survives later delivery.
  `bot_routine_audit_24h` shows slots, skips, gate results, missed jobs and notice dispositions.
  Both include unfinished work. `alerted_in_15m` is null without an attributed notification event.
  A shared outage notice can precede a terminal failure. These timestamps measure event recording,
  independent of delivery to a device.
- **Settling.** Each finished turn queues `bot_workspace_collect`, which returns the bot's
  workspace files (`SOUL.md`, `AGENTS.md`, `USER.md`, `MEMORY.md`, `memory/*.md`,
  each skill's `SKILL.md` in its skills directory, `pages/*.md`, `state/*.json`; each at most 256 KiB of UTF-8, no hidden,
  symlinked or binary file: Files that were not saved, above) that differ from the checksums it started with (`base_files`); they
  are written to `bot_files` as the turn (`origin_class` `bot`, `routine` or `reflect`, with revisions), and a
  file deleted there is deleted. A file another turn or the owner saved meanwhile is merged
  against the turn's starting copy (`internal/bot/merge.go`): a daily note keeps the lines of both,
  JSON is merged by key and stays valid, any other text is merged by line. What cannot be merged (the
  same lines two ways, or a file deleted by one and edited by the other) is a conflict: the saved
  version stays, the turn's is kept as a bot file under `conflicts/`, `bot_file_conflicts` records
  it, and the bot's next turn is told. A `.json` file that is valid, which a gate may read at any
  time, stays valid: of two values for one key the one saved first stays, broken JSON never replaces
  valid, and valid JSON replaces what another turn left broken (`broken_json`; the version that gave
  way is kept as above). A write with `intelligence bot file` that
  names no `--expect` is merged the same way, and refused (409, saying how to go on) when it
  cannot be. When the turn also edited its folder's copy of a file it saved so, the two are its one
  version (`ownEdit`): a copy made from the save replaces it; else they are put together line by
  line, where the folder's wins only on lines it changed itself, a line both added is there once,
  and what cannot be told apart is a conflict as above. A turn with a message from the owner that
  replied notifies the owner (`bot_reply`, plain text without the reply's details, bot name first; conversation `bot-<id>`,
  link `/bots/<slug>?message=<id>`), as `notify_policy` and `quiet_hours` allow; a routine's posted reply is
  marked unread without alerting the phone, and turns with no owner message (delegated chats,
  intermediate goal rounds) send no reply notice and do not count as unread unless the bot calls
  `intelligence bot notify` (even if held back by policy or quiet hours) or a goal pauses,
  completes, or needs owner input. A turn sends at most one ordinary notice, one urgent notice, and
  (when the bot has permission) one emergency notice.
- **Notice urgency levels (`low`, `normal`, `urgent`, `emergency`).** `low` and `normal` follow the
  bot's `notify_policy` and `quiet_hours`. `urgent` skips the bot's quiet hours; on Android (v4 /
  1.3+) it sounds like an alarm (alarm audio stream, 25 s) by day and arrives silently during the
  phone's local quiet hours (default 11 PM–8 AM, configurable in app Settings), sounding once at
  8 AM if still unread. **Quiet for…** in Bots Settings (v9 / 1.8) does the same for 1, 2 or
  4 hours, for ordinary notices too, while emergencies still ring (`android/README.md`). Do Not
  Disturb still silences both levels when it blocks alarms.
  `emergency` (`--urgency emergency`) is one level above urgent and sounds
  even at night and even when the chat is on screen; it is only for real emergencies (a guest cannot
  get in; heat failing with guests or a pet inside, or pipes about to freeze; fire, flood, a
  break-in or someone in danger; never a failed bot, a login or a deploy). Every bot has
  `bots.allow_emergency_notices = false` by default, and only the owner can grant it (in bot
  settings or by approving a proposal — never by an agent or agent token alone). A bot without
  permission gets a 403 telling it to use `urgent`, and nothing is sent or lowered. Emergency
  notices are never held back by `notify_policy`, `quiet_hours`, prior ordinary/urgent notices in
  the turn, or an open decision; platform alerts never use `emergency`. On the wire
  (`notification_events`), emergency events keep `urgency = "urgent"` and set
  `alert_level = "emergency"` (`alertLevel: "emergency"` in SSE JSON) so older app versions (v3)
  still treat them as urgent rather than normal.
- **A turn never pushes to GitHub** (`internal/hostclient/bot_push.go`): a Factory Task does. The shared prompt says so, and the env of the agent of a turn on a
  host has git refuse such a push in one sentence that names a Factory Task (`GIT_CONFIG_PARAMETERS`, a `pushInsteadOf` for each form of a GitHub
  URL), before it reaches the network. Clone, fetch, pull, other remotes and the saving of its files work as ever. No other agent gets it: the host starts a
  run's agents, also of a run that a bot started, from its own env, and an `intelligence` command drops it as it starts. It is a reminder, not a wall: a remote
  with a push URL of its own gets by. A container bot has no such refusal: its git goes through its own gateway.
- **A turn changes no outside system by hand** (`internal/botguard`): before each shell command the agent program of a turn on a host asks
  `intelligence bot-guard hook`, which reads the command and refuses some, each in one sentence that names what to use.

  | Refused | Use instead |
  |---|---|
  | `gh run rerun`, and the same by `gh api` | the fixed action `ci_retry` ([Fixed actions](workflows.md#fixed-actions)) |
  | `gh workflow run`, and the same by `gh api` | the fixed action `workflow_start` |
  | any other `gh api` with POST, PUT, PATCH or DELETE, a GraphQL mutation, and `gh` commands that change something (`gh pr merge`, `gh run cancel`) | a Factory Task |
  | `systemctl` and `launchctl` that change a unit, a timer (`systemd-run --on-calendar` and the like, `crontab`) | a Factory Task |
  | `docker` and `docker compose` restart, stop, start, kill, rm, update, up, down | a Factory Task |
  | the owner's `coolify-tinker`, but for its help and dry runs, and `coolify-sql --write` | a Factory Task, or `coolify-sql` to read |
  | a write to a production database with `psql` (or a helper script named for it that is given one), or the end of a backend | a Factory Task |
  | `adb install` and `pm install` typed by hand | the bot's install script, which checks for the owner's yes, or a Factory Task |

  It finds them inside `ssh <host> '...'`, `docker exec`, `bash -c`, loops, functions and heredocs that a shell or `psql` reads, and behind `sudo`, `env`, `timeout` and
  variables. The same words in a brief, a message, a search or a comment are text, and run.
  A script that the same command wrote is read as it is run: not at all by `bash -n` or for its `--help`, and only the arm, branch or function that its arguments choose.
  - **Free**, always: reads, the bot's own files, shared skills, `pdw`, `intelligence`, git (but for the push above), a plain `systemd-run --user`, a unit or container that the same
    command started, one with a name of its own for a test (`example-test-pg`), a local database and an app put on an emulator. What the reader is not sure of, it lets run.
  - **Urgent safety is never held up:** `URGENT_SAFETY='<why>'` before the command lets it run, and stands in the turn's transcript.
  - **A reminder, not a wall.** It sees what the agent types, not what a script or a program of its own does, so an install script works as ever. No credential is touched.
  - **How each program asks.** Claude Code reads the hook from `.claude/settings.local.json` in the bot's folder and Antigravity from `.agents/hooks.json`; the host writes both before each turn,
    beside whatever else they hold. Codex runs such a file only in a folder somebody trusted, so the provider wrapper (`intelligence sandbox exec`) gives it the hook as arguments, with the
    trust of that one hook: a host whose Codex is not started through the wrapper, or a Codex that reckons a hook's hash in another way than 0.180 does, starts without it. The shell's `PATH` is not
    used, since a login profile builds it anew. Nothing in the agent's environment changes, so no warm chat ends: Claude Code takes the hook up at once, the others when their agent is next started.
  - **Only a turn's own agent.** The hook does nothing without the turn in its environment: a run's agents, also of a run that the bot started, and the owner's own sessions are never refused, nor is what an
    `intelligence` command does. A container bot has none: its turns reach outside only through their gateway.
  - **When it fails, the command runs:** no binary, an older one, a crash, a command that does not read as a script, or no answer in 10 seconds. It takes about 50 ms a command.
  - **To check the rule** on what turns really ran, read-only: `intelligence bot-guard review --days 7` lists each command it would refuse and counts them, `--missed` those that it lets run though words of a
    change stand in them, and `intelligence bot-guard check '<command>'` says it of one. What they print is private.
- **Gateway attribution on Paseo.** In gateway mode (`HOST_GATEWAY_URL`), a Paseo bot's agent makes
  its model calls through the host's loopback relay, on a path of its lane: `/bot/<id>/anthropic`
  (Claude Code, in the agent's own env), `/bot/<id>/openai/backend-api/codex` (Codex) and
  `/bot/<id>/google` (Antigravity). The id is the bot's in its main folder, else one made of the
  bot's and the lane's (bots answering in one comms topic share a lane), so turns at work at once
  never share a token. The relay strips `/bot/<id>` before forwarding and swaps in a
  turn-scoped `igt_` minted with the host key at `POST /api/v2/bot-turns/{id}/gateway-tokens`
  (`derived_credentials.bot_turn_id`), updating the active turn on every `bot_turn_start` so warm
  reused agents attribute each turn to its own `bot_id`, `bot_turn_id` and `routine_id`.
  - The provider wrapper sets the Codex and Antigravity routes, so those providers' Paseo commands must
    be the wrapper. It takes the id from the agent's `INTELLIGENCE_BOT_ROUTE` (in the env of a bot
    turn's Codex or Antigravity agent), else, for an agent the bot's agent started in its workspace,
    from the `botWorkspaces` map in `run-agents.json`, which lists a new workspace only seconds after
    its first agent starts.
  - Antigravity also needs the host's client gateway set up for it (`intelligence client install
    --gateway-ca`): agy keeps that overlay, CA and CONNECT port, and only its `CLOUD_CODE_URL` is the
    relay's. What it reaches through the CONNECT port (its profile, remote config, telemetry) is no
    model call and stays on the client gateway token, unattributed. An agy on a leased broker login
    does not use the gateway, so its turns have no usage rows.
  - A bot turn's token allows `HOST_GATEWAY_PROVIDERS` and `antigravity`. A bot route with no live turn
    token (between turns, or a turn whose token could not be minted, which the host client logs once)
    goes on with a second host-scoped token of the same providers, minted when first needed and
    unattributed.
  - A `succeeded` turn's token stays live (even after `settled_at`) until the next turn in the same
    folder mints one or its TTL expires, so the agent's post-`done` LLM call succeeds and stays
    attributed; `failed` and `canceled` turns revoke immediately, and if the gateway ever returns 401
    for a revoked bot token the relay clears it and retries once with that second token.
  - `gateway_requests` takes its `bot_id`, `bot_turn_id` and `routine_id` from the token that made the
    request (`credential_id`, trigger `gateway_requests_bot_turn`) when the gateway did not write
    them, so `bot_llm_usage` fills even while the deployed gateway predates bot attribution. Rows from
    before the trigger were filled the same way, but for those of a comms topic where another bot had
    already started a turn: routes were per lane then, so their token may be the other bot's.

- **PDW identity on Paseo** (`hostclient.BotPDW`, `hostclient.PeerAgent`). For a bot named in
  `HOST_GATEWAY_BOT_PDW` (default: none), the host points its agents' pdw CLI at the relay
  (`PDW_API_URL` `http://<relay>/bot/<id>/pdw`, the id as above, with the relay's placeholder for a
  token), so what the bot proposes has `requested_by_principal` `bot:<slug>` in PDW, as a container
  bot's does, and a grant to one bot is of no use to another.
  - *Who is calling* is the kernel's word, so no agent holds a secret that its env, Paseo's files or
    its transcript would show: the relay finds the connection's process in `/proc` and reads
    `PASEO_AGENT_ID` from it and every parent up to the Paseo daemon. They must all name one agent.
    A process that names two, or that left the daemon's tree (detached, or in a Paseo terminal), is
    no agent's.
  - *The token.* For that agent the host asks `POST /api/v2/bot-turns/{id}/gateway-tokens` with
    `routes` `["pdw"]` and `agent_id`. The server gives a token that is PDW's alone, and only for
    the turn's own agent (`bot_turns.agent_id`): 403 for another's, which the relay passes on, and
    425 until the host has reported the turn's agent, for which the relay waits up to 8 seconds. The
    call then goes through the gateway's `/pdw/` and the secret broker as any other.
  - *What cannot be attributed.* A call has no name to go by when its process is no agent's, its turn
    has ended, its body is over 1 MiB, the host does not know its turn, or the server, gateway,
    broker or Paseo daemon cannot be reached. What happens then depends on the call:
    - *A proposal* (`propose_mutation`, or `onepassword_request_credential`, which makes a request
      for review too) is refused and never sent. It would otherwise go with the host's login, where
      an approval token granted to that login and bound to no bot could approve it with no person
      looking. What passes is a 503, `not sent, try again shortly`. What does not says what to do
      instead: over 1 MiB (413), trim or split it; a process that is no agent's (403), run `pdw`
      directly from the bot's own turn, not from a sub-agent, a detached process or a terminal; a
      turn that has ended (409), propose it in the next turn, before `done`; a name PDW will not
      take (403, `no_bot_name`: its issuer may not assert `bot:<slug>`, or PDW is too old), ask the
      owner to allow it or to update PDW. The bot's reads go on in that last case, through the
      gateway with a child that has no principal. This is so whatever
      credential or spelling of the path the proposal comes with.
    - *Asking for, claiming or withdrawing an approval token* is refused in the same way, also when
      a restart lost the turn or the whole lane: the grant would be made out to the host.
    - *Any other call*, reads above all, goes to PDW with the host's own pdw login, as every bot's
      did before, and so with no principal. So do commands beside the tools API. A command that
      carries a credential of its own (an approval token) keeps it.

    A call goes another way only before anything was sent (the gateway marks such refusals
    `X-Intelligence-Not-Sent`), so none is made twice, and the host logs `has no principal` or `was
    not sent` with the reason. A bot that is not named has all its calls, proposals too, go with the
    host's login.
  - *Its limits.* Agents on a Paseo host run as one user, who can read the host key and the host's
    own pdw login. This keeps bots acting as themselves apart; it does not stop code that sets out
    to use the host key. A container bot has no such key. Sub-agents a bot starts with `paseo run`,
    routine gates and PDW reached as an MCP connector do not come through the relay: they use a login
    of the host's, with no principal, for proposals too. Until PDW has no approval token that is
    bound to no bot, one granted to that login can approve those.
  - *Turning a bot on* starts its next turn in a new session (its env changed). First let PDW's
    issuer assert `bot:<slug>`, and bind to it what PDW already granted the bot through the host's
    login: grants with no principal do not cover a proposal that has one. Turning it off takes
    effect at the host client's restart, for agents already running too.

**V2 container turns** (`bot.ContainerLauncher`, `internal/hostclient/bot_containers.go`). A bot
whose runtime is `container` runs each turn in a V2 run container of its own (Run containers (V2):
`runner.Manager`, keyed by the turn's id, so `ir-<turn12>-g0`), never in a directory on the host:

- **Placing.** The turn goes to the bot's `host` when set, else to the host that keeps its lane's session
  (Its session, below) while that one is available and may run bots, else to the account's first container host
  (`runtime` `container` or `both`, lifecycle `ready`, `host_availability` `available`; none: it
  stays queued) as `bot_turn_start` with `container`: the newest published runtime image (none:
  the turn cannot start, and is retried), a `generation` (how many starts of the turn failed before
  this one, so each has a container and credential of its own), the bot's providers, `claudeModels` (Run
  containers (V2): Claude models), and the gateway route `pdw` (full PDW write access;
  PDW's own review gate still governs mutations).
- **Preparing the next container** (`internal/runner/standby.go`). After starting a session turn
  without a repository, a Docker host can start one spare container. Only a follow-up that asks
  to resume a session can take it, on its first start attempt. Retries start from scratch.
  A long turn can outlast its spare. When collection succeeds and the host kept the session,
  it can start a fresh spare if no other run is active and memory permits. A starting or
  ready spare keeps its original deadline. Failed or discarded turns do not trigger a
  replacement. A turn never waits for a spare to finish starting.
  - The spare starts its own Paseo on a separate network with an empty allowlist. Its work and
    socket directories start empty. It has the image tools, fleet model list and local relay
    placeholders. It has no agent, bot identity, bot files, session, host login, agent socket
    or gateway credential. The image also seeds a read-only Node compile cache for the default
    runner user. A cache miss or a different user falls back to normal compilation.
  - A host can claim the spare once, under a lock. The image digest, resource limits, lifetime,
    PDW setting and fleet models must match. After the server accepts the turn's generation
    and container name, the host renames the container and switches it to the turn's fenced
    network. It checks the daemon and waits for the runner to acknowledge the new identity.
    Provider launchers pick up that identity at exec, including for an imported session.
    Only then does the host supply the turn's gateway credential, agent socket, files and
    session. A failed check discards the spare and the same start proceeds normally before
    any prompt is sent.
  - The host drops an idle spare after two minutes, on shutdown, on incompatible work or
    under memory pressure. It requires at least 4 GiB available and, where measured, less
    than 1% memory stall time over ten seconds. An orphan expires inside the container too.
    On restart the host discards unclaimed spares. Docker labels cannot be changed, so a
    private receipt beside the turn's work directory identifies the original container for
    removal. A used container always goes away at collection. Only its saved session can
    go on to the next turn. Before rolling back to a host client that cannot read standby
    metadata, drain active turns and let the host discard its spare.
  - To exercise claim, disposal and fallback with a local runtime, set
    `INTELLIGENCE_BOT_GATE_IMAGE` to the image by digest and run
    `go test -p 1 -count=1 -run '^TestStandbyOnDocker$' ./internal/runner`
    on a host with Docker and the runner's network fence.
- **Its session** (`internal/bot/container_sessions.go`, `internal/hostclient/bot_sessions.go`,
  `internal/runner/bot_sessions.go`). A turn goes on in the session of its lane's last turn, in a new container, with only
  the turn's own prompt, as a warm agent does on a host. What goes from one container to the next is the provider's session
  file, not the agent, so each container, credential and socket still serves one turn.
  - *Kept.* When a turn that succeeded is collected, its host keeps the session once the container has stopped: for Claude
    `.claude/projects/-work-bot/<session>.jsonl`, for Codex the session's rollout, for Antigravity
    `.gemini/antigravity-cli/conversations/<session>.db` (and its `-wal`). Nothing else of the container's home is read: no
    login, settings or environment, nor what a session keeps beside its file (Claude's saved long tool outputs and
    sub-agents, Antigravity's artifacts), so an agent that wants one of those again runs its tool again. The agent wrote the
    file, so it is taken as transcripts are: through no link, only a regular file with a single link, at most 64 MiB. It is
    in `bot-sessions/<bot>/<lane>/` of the runner's state directory, which only the host's user can read and no container
    has. An isolated turn's, or a reflection's, is not kept.
  - *Given.* The next turn's start names the bot, lane, turn, provider, model and session id, all from the server; the host
    gives out only what matches in every one, once. It writes the file into the new container before any agent runs there,
    through no link and over no file, has the container's Paseo import the session, checks that it got that
    session with its history, sets the bot's model, thinking and mode, and sends the turn's prompt. The rules for
    when to start anew are a warm agent's: `rules_changed`, `rules_untracked`, `model_changed`, `isolated_session`,
    `provider_error_retry`, `prev_turn_failed` (also when the lane's last turn was canceled), `host_moved` (its host is away or may
    not run bots: the turn never waits for it) and Large sessions, above. The host says how many tokens the context has with
    `finish`. A session whose size is not known is not kept (`context_unknown`), and a large one is left when the size rules apply.
    The next session gets a handoff from the lane's saved work when available. A missing transcript does
    not delay the switch. Chat turns also have their recent conversation history.
    There are a few of its own, which a turn on a host's Paseo never says: `runtime_changed` (the lane's last session was on a host's own
    Paseo, as after a bot moves to containers), `main_chat_changed` (it was from before the main chat became the owner's alone, or stopped being so), `start_failed` (an earlier start of the same turn may have had the session), `routine_idle` (a routine's was
    idle for an hour, as an agent that Paseo closes), `session_not_kept` and `session_expired`.
  - *Order.* The start's result and `finish` may reach the server in either order. The answer is posted when `finish` comes. The
    turn's container is collected, and the lane goes on, once the result has come too, or two minutes later without it.
    A turn stopped at its limit (How long a turn may run, above) has failed: its container is collected in the same way and its session is not
    kept, so the lane's next turn says `prev_turn_failed`. One that has ended is not touched by a limit while it waits.
  - *Trouble.* Whatever is wrong with the session, the same turn starts a new agent with the whole prompt in the same
    container, and `session_break_reason` says so: `session_missing`, `session_not_put`, `session_import_failed`,
    `session_wrong`, `session_settings_failed` or `send_refused`. A session may also fail only at its first message. If the agent
    called no tool by then and errored, never took the message, or its provider refused what the session holds, it is archived and a new one does the
    turn (`session_failed`). An agent that called a tool is never followed by another in its turn.
  - *Deleted.* When it is given to a turn, when its lane's next turn starts there without it, when a newer one takes its place, after 24
    hours, and by a `bot_session_drop` when the bot is archived or leaves containers, or when its lane went on without it.
  - *On record.* `bot_turns.session_id`, `context_tokens`, `session_kept_at`, `session_not_kept` (why) and
    `session_dropped_at`. For example, how container turns began: `SELECT session_break_reason, count(*) FROM bot_turns
    WHERE runtime = 'container' GROUP BY 1`.
  - *Mixed versions.* The server asks only hosts whose client keeps sessions (`hosts.bot_sessions`); with an older host, or
    an older server, each turn starts anew as before.
- **In the container.** The host starts the container (its network fence, gateway relay and run
  credential as any V2 run's), writes the bot's files into `/work/bot` (`runner.BotWorkDir`, mode
  0700; apart from `/work/<repo>`, a checkout of the bot's `repo_url` when it has one, which must
  be public: a bot turn gets no Git credential), and starts
  the turn's agent there in the container's own Paseo daemon, with `INTELLIGENCE_BOT_ID`,
  `INTELLIGENCE_BOT_TURN_ID` and `INTELLIGENCE_BOT_DIR=/work/bot`. No host login, env or other
  bot's files go in.
- **Timing a container turn.** Join `bot_turns.start_command_id` to `commands.id` for the host's
  `result.botStart`, including failed starts. Its `container` object times preparation through
  network and credential setup (`prepareMs`), Docker create and start together (`runMs`),
  then the wait for the runner, checkout if any, Paseo connection and ready report (`daemonMs`).
  A start that took a spare includes `standbyMs` within `prepareMs`. It counts the network
  switch, health check and binding. In this case `runMs` is zero because Docker already
  started the container, and `daemonMs` covers the final connection and ready report.
  The host then writes files, gets the connection and creates the workspace (`filesMs`,
  `connectMs`, `workspaceMs` on `botStart`). On resume, `container` adds `sessionWriteMs`
  (including dropping the saved copy), `sessionImportMs`, `historyMs` (checking the imported
  timeline) and `settingsMs`. The host times the send with `sendMs` or a fresh agent with
  `createMs`. A zero can mean skipped or less than one millisecond.

  The command can finish before the first model request. Use gateway and message timestamps
  for the rest. This query shows recent warm chats in milliseconds, with no message text.
  `handoffUnixMs` marks the host asking Paseo to send, which can overlap provider startup.
  The host, gateway and server clocks must agree for cross-machine differences. A missing
  generation or final reply leaves its time null. For tool turns the request span includes
  the tools between generations, and a bot can post a reply before its last request ends.

  ```sql
  WITH starts AS (
    SELECT t.id, t.created_at, c.sent_at, c.result->'botStart' AS steps,
           c.result#>'{botStart,container}' AS timing
    FROM bot_turns t JOIN commands c ON c.id = t.start_command_id
    WHERE t.runtime = 'container' AND t.kind = 'message' AND t.reused_agent
      AND c.result#>'{botStart,container}' IS NOT NULL
    ORDER BY t.created_at DESC LIMIT 50
  )
  SELECT s.id, s.steps,
    round(extract(epoch FROM s.sent_at - s.created_at) * 1000) AS queue_ms,
    (s.timing->>'startedUnixMs')::bigint - round(extract(epoch FROM s.sent_at) * 1000) AS dispatch_ms,
    (s.timing->>'runEndedUnixMs')::bigint - round(extract(epoch FROM s.created_at) * 1000) AS queued_to_started_ms,
    round(extract(epoch FROM g.first_at) * 1000) - (s.timing->>'handoffUnixMs')::bigint AS handoff_to_request_ms,
    round(extract(epoch FROM g.done_at - g.first_at) * 1000) AS request_span_ms,
    round(extract(epoch FROM a.posted_at - g.done_at) * 1000) AS done_to_reply_ms
  FROM starts s
  CROSS JOIN LATERAL (
    SELECT min(started_at) AS first_at, max(started_at + duration_ms * interval '1 ms') AS done_at
    FROM gateway_requests WHERE bot_turn_id = s.id
      AND path IN ('/v1/messages', '/v1internal:streamGenerateContent', '/backend-api/codex/responses')
  ) g
  CROSS JOIN LATERAL (
    SELECT max(created_at) AS posted_at FROM bot_messages
    WHERE turn_id = s.id AND role = 'bot' AND NOT ack
  ) a
  ORDER BY s.created_at DESC;
  ```
- **Its credential.** The host mints the container's `irt_` with `POST
  /api/v2/bot-turns/{id}/credentials` (`run_credentials.bot_turn_id`, not a run: exactly one of
  `run_id` and `bot_turn_id`), which binds the turn to that container (`bot_turns.container_id`,
  kept for the turn), and reports its phases to `POST /api/v2/bot-turns/{id}/container`. The
  turn's end revokes it (`run_ended`). The secret broker refuses a bot turn's credential every
  route but PDW: no secrets, SSH or Git credential.
- **Its routes.** The agent's `intelligence bot reply|request|card|quiet|check|notify|file|routine|done|fail|session|runs` go through the
  container's agent socket (`/v2/bot-turns/{id}/...`, including `/v2/bot-turns/{id}/cards`), which serves only its own turn's and
  forwards them to `/api/bot-turns/{id}/...` with the container's run token
  (`X-Intelligence-Run-Token`, `X-Intelligence-Container`); every other socket route is 403. The
  server takes a container turn's routes only with that token, live, from the turn's host and
  bound to the turn and its container (403 otherwise; a host key alone is not enough).
- **Read-only SQL.** During a starting or running turn, `intelligence sql`, `schema`, `describe`,
  `intelligence bot ls` and `bot show` send `POST /v2/bot-turns/{id}/sql` through the agent socket.
  The host forwards it to `POST /api/bot-turns/{id}/sql`. The turn ID binds the request to the
  caller. The account's read-only Postgres role determines which rows it can read, including
  other bots' files and chats in that account. Workflow run sockets refuse SQL, and neither
  socket forwards `/api/sql`.
- **Its transcript.** The host watches the container's Paseo timeline once a second. The chat shows
  the steps as they arrive. Tap one to see its details. After the reply they fold into a summary.
  **Transcript** opens the saved conversation, including tool results. On a resumed session the host
  reads from the end of the import, using the same boundary as it uses to find the answer.
  The host posts changed snapshots to `POST /api/bot-turns/{id}/transcript` with the turn's run token.
  The agent socket does not forward this route. The server checks the assigned host, container and agent,
  and accepts at most 8,192 entries and 16 MiB. It hides secrets as it does for host transcripts.
  The agent and workspace appear only in the recorded views, through an archived `bot_turn_agents`
  row. The host's Paseo has neither.
  The last upload runs independently of `finish`. If it is still needed, including after a stop or
  cancellation, the host has up to three seconds at collection. The token is already revoked then.
  As for a run's final checkpoint, the server checks the host's `X-Intelligence-Collect-Command`
  against this turn's active removal command instead. If the timeline is unavailable or an upload
  fails, the last saved copy stays and removal proceeds.
- **Its PDW.** The container's gateway token (`igt_`) reaches `/pdw/` with full PDW `write` access
  (all PDW tools; PDW's own review gate and auto-approval policies still govern mutations),
  enforced by the broker (`PDWAllows`), and only while the turn is `starting` or `running` and the
  bot is not archived. Its PDW child is
  `intelligence-bot-<turn>` and asserts `bot:<slug>` (secret broker's pdw engine, in `docs/runtime-and-security.md`); an issuer
  that may not assert that principal mints the child without one, for proposals too.
- **Its gates** (`ContainerLauncher.RunGate`, `internal/runner/bot_gate.go`). A routine's gate, a
  slot's or a test's, runs in a fenced container of its own, never in a turn's or on the host. It goes
  to the bot's (or routine's) `host` when set, else the gate's preferred host while that is a ready
  container host, else the first, as `bot_gate_run` with `container`: the newest published runtime image,
  the route `pdw` and no model provider.
  - *In it.* The host writes the bot's current files into `/work/bot` and runs `sh -c <command>` there,
    with no Paseo daemon or agent, `INTELLIGENCE_BOT_ID`, `INTELLIGENCE_BOT_DIR` and
    `INTELLIGENCE_BOT_GATE_ID` (the command's id). The limits are a host gate's: 30 seconds, 1 MiB of
    stdout, 64 KiB of stderr, and only a valid verdict wakes the agent. The image is pulled and the
    container started before the 30 seconds begin.
  - *No session.* It has a home of its own with no provider session in it, keeps none, and leaves its bot's as they are.
  - *Its files are not kept.* What a gate writes goes with its container. A gate that remembers what it
    has seen must read that from SQL, PDW or a file that a turn of the bot saved.
  - *Its credential* (`run_credentials.gate_command_id` and `gate_bot_id`), minted with
    `POST /api/v2/bot-gates/{id}/credentials` while the command is `sent` or `running`, lasts at most 2
    minutes. The host revokes it once the command ends, and the command's end in the database does
    too, however it ends. It opens the account's read-only SQL (`intelligence sql`, `schema`, `describe`,
    through the agent socket's one route, `/v2/bot-gates/{id}/sql`) and PDW, as the bot
    (`bot:<slug>`) with a turn's write access but no approval tokens. It opens no turn's or run's
    routes, secret, SSH or Git credential, and no other site.
  - *Its end.* The container, network, credential and directory are gone before the host answers,
    after a timeout, an error or a cancellation too. A gate whose container could not start or be removed
    is a failed command, not a verdict. The container ends itself after 2 minutes should its host die,
    and that host's next start clears away the rest.
  - *Releases.* A host older than this refuses the command, and a secret broker older than this refuses
    its PDW calls. Both fail closed.
- **Follow-ups and wrap-ups** (`internal/hostclient/bot_steer.go`). What the owner says while a container turn starts or runs,
  *Send now*, and the word to wrap up at 5 and 8 minutes are steered into its agent as into a host's own: a `send_message`
  with `botTurnId`, for whichever agent has the turn by then.
  - *One at a time.* The turn's watcher (Its end, below) and a steer never act at once: each look at the agent, and each
    send, has the turn to itself. So a steer comes wholly before the watcher decides that the turn is over, or wholly after.
  - *Before:* idle is counted anew. `finish` waits until the message is in the agent's timeline (at most 120 looks at an idle
    agent, one a second) and the agent has then been idle for 10 looks in a row, whatever follows the message: that may be the end of
    what it was at, before it begins on the message. If it works again, the 10 begin again. A steered message takes back nothing: an agent that
    writes no more keeps the answer it had given, and a text that the message
    fell into is put together again, when Paseo gave its parts the same `messageId`; other texts stay apart. When a new agent takes over the turn (`session_failed`), it first gets what was steered into the one before.
  - *After*, or when the agent errored or closed, the container is gone, or the command is about to expire: the command fails with
    `notDelivered`, nothing is sent, and the server queues the message a turn. So does a wrap-up (`onlyIfRunning`) for an idle agent,
    which is told again 2 minutes later if its turn still runs.
  - *A connection that breaks as a message is sent:* the agent's timeline tells whether it arrived, else it is sent again under the same
    id, which Paseo takes once.
  - *On the server* the end and the results come apart. `finish` names the commands whose messages the agent got (`steered`), so a
    result that comes after it does not queue one again. One that was refused goes to a turn of its own, and the turn that ended does not settle before that
    (2 minutes at most). While a turn that ended itself (`intelligence bot done`) waits for its `finish`, a delivered message waits with it.
  - *Mixed versions.* An older host refuses `botTurnId` as unknown before it sends anything, so the message is queued a turn as before. An
    older server never sends one, and gets `finish` once more without `steered` if it refuses that.
- **Its end.** The host subscribes to the container's Paseo agent updates and also polls
  every second, including when the subscription fails or disconnects. An idle update can
  trigger the first inspection. The host waits a full second before confirming idle, even
  if several updates arrive. Background work (`waitingOn`) can outlive an answer and does
  not delay it by itself. If the agent wakes up, or its `updatedAt` changes between idle
  polls, the host requires a fresh second of stable idle.
  The host checks again after reading the timeline. One watcher handles both updates and
  polls. Once the agent settles (ten idle observations if it has said and done nothing),
  the host reads the container's Paseo
  timeline in transcript order and posts `POST /api/bot-turns/{id}/finish` with the last text, the ids
  of the replies its tool calls show, in order (`replyIds`), and how many of them come before that text
  (`repliesBefore`), and the last texts of the agent's own turns before it when it began the later ones by itself (`earlier`, for
  a quiet last word, as in Reconciling), and, when the start asked, `session`: its provider's id and how many tokens its context has. The server keeps only the ids it recorded for the turn (a host's older client sends
  none, so nothing is posted after a reply; a host that gets a 400, as from an older server, sends
  `finish` once more without `steered`, then without `session`, then without `earlier`, then without the other two) and posts the final answer unless the turn kept quiet, the
  answer is empty or `HEARTBEAT_OK` / `NO_REPLY`, or it is already among what the turn posted
  (ignoring spaces and line breaks) — including when the agent already ended itself with
  `intelligence bot done` (settling waits up to 2 minutes for `finish` before collecting the container,
  and duplicate `finish` calls are no-ops). An
  errored or closed agent posts `{"error"}` (an errored one with its last message as `answer`) and
  fails the turn; an answer that is a provider's error fails it and retries it once, as above. The
  reconciler leaves running container turns to this (and to the 2-hour timeout). Settling's
  `bot_workspace_collect` (with `container`) reads `/work/bot` back as Settling does, then removes the
  container.
- **Canceled.** A container turn canceled (or whose bot is archived) after a host took it has its
  container, and so its agent, removed: once its start command has finished, so the removal never
  overtakes the container's creation, the engine queues `bot_workspace_collect` with `container`
  and `discard`. The host can still save the timeline. It skips the files in `/work/bot`. Its credential was revoked when it was canceled.

**Archive and Unarchive** (`bot_archives`; `internal/bot/archive.go`). Archiving a bot cancels its
turns and goals, ends its routines (`status_reason` `bot deleted`) and its agent session, and keeps
what it was in a row of `bot_archives`: its status, whether it was primary, and each routine it ended
with the status it had. Unarchive brings the same bot back: its chat, files, settings, status and those
routines, each active or paused as it was, with its next run after now; no run missed meanwhile starts
late. It is one tap in its chat and its Settings, an Undo right after archiving, `intelligence bot
unarchive`, a `bot_unarchive` proposal, or Undo of a `bot_delete` proposal: all one function, `restoreBot`.

- A one-time routine whose time has passed stays ended, as does any routine that ended before the archive.
- It is primary again only if no other bot is: it never takes the title.
- If a live bot has its slug now, nothing changes and the answer names that bot; Unarchive takes another slug.
- Canceled turns and goals stay canceled, and its agent sessions stay revoked or denied: goals and access
  are given again, and the screen says so when there were any.
- A row counts while its `archived_at` is `bots.deleted_at` and `restored_at` is null. A bot with none (archived
  before the table) comes back active and not primary, with the routines that ended with it paused.
- Whoever may archive bots may not thereby bring them back: `bot_unarchive` is a permission of its own, and a
  bot can only propose it.

**Who may change what.**

- The owner's browser session: every route below.
- An agent with an agent approval token (`Authorization: Bearer iapt_...`; Agent approval tokens,
  above): with `create`, `POST /api/bots`, `PUT` and `DELETE /api/bots/{id}/files` and `POST
  /api/bots/{id}/routines` and `.../test-gate` (a gate command of its own: as much as adding a
  routine with it); with `bot_edit`, `PUT /api/bots/{id}` (model/model group, runtime, primary,
  role, status, notify policy), `PUT`/`DELETE /api/bots/{id}/files` (including on
  primary bots), `PUT`/`DELETE /api/bots/{id}/routines/{rid}` and `POST /api/hosts/{host}/bot-turns`; with `bot_delete`,
  `DELETE /api/bots/{id}`; with `bot_unarchive`, `POST /api/bots/{id}/unarchive`; with `launch` or `input`, `POST /api/bots/{id}/messages`, `.../threads`,
  `.../routines/{rid}/run`, `.../routines/{rid}/test-gate`, `.../turns/{tid}/cancel` and `.../turns/{tid}/retry`; with `input` or `bot_edit`, `POST
  /api/bots/{id}/reflect`. Every bot action needs a token with scope
  `all`: a token scoped to a repository, a workflow, selected workflows or a run is refused (403),
  so a grant for some runs never reaches a bot. Without `bot_edit`, a token cannot make a primary
  bot, and cannot change the files or add routines of the primary bot (403); what it writes is
  `external_untrusted`. Every use, allowed or refused, is in
  `agent_approval_token_uses` (`bot_id`, action `bot_create`, `bot_update`, `bot_delete`, `bot_unarchive`,
  `bot_file_put`, `bot_file_delete`, `bot_routine_create`, `bot_routine_update`, `bot_routine_delete`,
  `bot_message`, `bot_thread`, `bot_routine_run`, `bot_turn_cancel`, `bot_turn_retry`, `bot_reflect`,
  `bot_gate_test`, `bot_gate_test_command` or, with no `bot_id`, `bot_host_turns`);
  `bots.created_by_agent_token_id` and `bot_routines.created_by_agent_token_id` name the token.
- Any agent (through MCP `propose_mutation`, whose proposals only Zach approves, or host-key `POST /api/workflow-proposals` /
  `intelligence bot propose create|update|delete|unarchive|routine`) can propose creating, updating (including model
  group, runtime, primary and files), archiving or bringing back a bot (`bot_create`,
  `bot_update`, `bot_delete`, `bot_unarchive`), or creating, changing, pausing or deleting one of its routines
  (`bot_routine_create`, `bot_routine_update`, `bot_routine_delete`), for human review on `/workflow-proposals/{id}` or inline in an MCP App
  review card, with optimistic concurrency (`baseUpdatedAt`) and Undo.
- **Turn keys.** All agents of a V1 host share its key and can read every turn's id and agent with SQL, so none of
  these proves which bot calls. The server therefore gives each turn a key (an HMAC of its id), sent to its host with
  the start, only down the host's stream (`Command.botTurnKey`): it is in no table, `commands.args` included. The host
  keeps it, mode 600, in that turn's folder (`.turn-keys/<turn id>`), and `intelligence bot routine` and `intelligence
  bot propose` show it (`X-Intelligence-Bot-Turn` and `X-Intelligence-Bot-Turn-Key`). Changing routines in a turn
  needs it (403 without; listing does not), as does a proposal for the bot's own routine to be applied at once
  (without it, it waits for the owner). It counts while the turn is live, on its host, for its bot. A container turn
  shows its container's run token instead. A turn that began before its host or the server knew keys has none: its
  next one does. The bots of a V1 host run as one system user, so this keeps out what a request claims, not an agent that
  goes and reads another bot's files on the computer, or the host's own key and stream; for that, run the bot in a container.
- A turn's host, with its key, for the turn it runs (`starting` or `running`) and only that turn's
  bot: the server finds the bot from the turn and never takes one from the caller. Another host's
  or account's turn is 404. The files route reads, searches and writes only the turn's own
  bot's files. SQL reads span the account in both runtimes.

A bot route's `{id}` is the bot's id or slug; another account's bot is 404.

| Route | Who | Does |
| --- | --- | --- |
| `POST /api/bots` | owner, token `create` | 201 the bot (`slug`, `name`, `avatarShape`, `avatarColor` (its character: Bots pages, below), `ownerMain` (the main chat only yours, from the start: on unless its turns share one checkout), `role`, `primary`, `template`, `modelGroup`, `bgModelGroup`, `preferModel`, `bgPreferModel`, `provider`, `model`, `thinking`, `bgProvider`, `bgModel`, `bgThinking`, `runtime`, `host`, `repo`, `repoUrl`, `notifyPolicy`, `maxTurns` (defaults to 2 for new bots; 1 for single-lane), `turnLimitMinutes` (15 to 240; 20 unless given), `quietHours`, `commsWakesEnabled` (owner only, defaults to true), `reflectEnabled`, `reflectEveryHours`, `files`) |
| `PUT /api/bots/{id}` | owner, token `bot_edit` | change any field (including `commsWakesEnabled` for the owner only, `status` `active` or `paused`, and `maxTurns`, how many turns run at once, and `maxGoals`, how many goals; `turnLimitMinutes`, how long one may run; `reflectEnabled` and `reflectEveryHours`: Reflection, above; `keepHost`: Which host, above, and in no proposal) |
| `DELETE /api/bots/{id}` | owner, token `bot_delete` | archive the bot |
| `POST /api/bots/{id}/unarchive` `{"slug"?}` | owner, token `bot_unarchive` | 200 `{"bot", "already", "notes"}`: the archived bot (its id, or its slug when only one archived bot had it) back as it was, `notes` saying what is not; `already` when it was live, and nothing changed; 409 when a live bot has its slug, which `slug` avoids (Archive and Unarchive, above) |
| `GET /api/bots/profile` | owner, any token of scope `all`, a host key | 200 About you (`content`, `sha256`, `revision`, `updatedBy`, `updatedAt`; revision 0 when never written). `GET` and `PUT /api/bots/owner-rules` are the same two routes |
| `PUT /api/bots/profile` `{"content", "expectSha256"?}` | owner only | 200 About you as saved, with a revision unless it says the same; 409 when it is not the one `expectSha256` names (`new`: never written), 413 past 16 KiB, 403 for any token or host key |
| `POST /api/bots/profile/revert` `{"revision", "andLater"?}` | owner only | 200 About you without that update (`andLater`: nor any after it), as a new revision; 409 when later ones changed the same lines or nothing of it is left, 403 for any token or host key |
| `POST /api/bots/{id}/threads` `{"title"}` | owner, token `launch`/`input` | 201 the thread |
| `POST /api/bots/{id}/messages` `{"text", "threadId"?, "clientMessageId"?, "goalId"?, "postId"?, "notAnswer"?, "timeZone"?, "noAnswer"?, "urgent"?}` | owner, token `launch`/`input` | 201 the message with its `turnId`; sent again with the same `clientMessageId` (a page's own id for it), 200 with the message already posted, and 409 when its text or thread differ; `goalId` names the goal of that thread the owner's message answers (404 for any other), and `notAnswer` that it answers none, though one waits there (an agent token's message never answers a goal); `postId` names the post in the main chat the owner's message answers (it then has no turn there, and goes to what asked), and another bot's `noAnswer` and `urgent` say how to take its message (The main chat, above); with a token, the headers `X-Intelligence-Host-Key` and `X-Intelligence-Bot-Turn` show the turn it is sent from, and `answerNote` in the answer says why nothing will come back, or that it joined the turn of a topic (Channels, below); `timeZone` is the IANA zone the owner's page is in (Execution: The prompt), ignored from anyone else or when unknown; the owner's text may carry `[attachment:<uuid>]` references (Attachments, above) |
| `PUT /api/bots/{id}/messages/{mid}` `{"text", "expectText"}` | owner | 200 the message, which still waits, with its new words; 409 `{"message", "reason", "current"}` when the bot has it or it was changed (Changing a message that waits, above) |
| `DELETE /api/bots/{id}/messages/{mid}` | owner | 200 `{"removed": true}`: the message, which still waited, is gone; 409 as above |
| `POST /api/bots/{id}/messages/{mid}/send-now` `{}` | owner | 200 the message, now in the reply under way; 409 as above, also when that reply cannot take it (`not_now`) |
| `PUT /api/bots/{id}/files` `{"path", "content", "expectSha256"?}`, `DELETE` `{"path"}` | owner, token `create` or `bot_edit` | write (with a revision), delete |
| `POST /api/bots/{id}/routines` | owner, token `create`, `bot_edit` or `bot_routine_edit` | 201 the routine (`name`, `instructions`, `cron`+`tz` or `every` or `at`, `tooLateAfter` with `at`, `gateCommand`, `isolatedSession`, `overlapPolicy`, `modelClass`, `maxConsecutiveFailures`, `postsToMain`: The main chat, above, `host`: Lanes, above) |
| `PUT`, `DELETE /api/bots/{id}/routines/{rid}` | owner, token `bot_edit` or `bot_routine_edit` | change, remove |
| `POST /api/bots/{id}/routines/{rid}/run` | owner, token `launch`/`input` | 201 `{"turnId"}` |
| `POST /api/bots/{id}/routines/{rid}/test-gate` `{}` | owner, token `launch`/`input` | 200 the gate test (Testing a gate, above) |
| `POST /api/bots/{id}/test-gate` `{"gateCommand"}` | owner, token `create` or `bot_edit` | 200 the gate test of a command not yet saved |
| `POST /api/bots/{id}/read` `{"lastReadMessageId"?}` | owner | 200 `{"lastReadMessageId"}`: the bot is read up to `lastReadMessageId` (clamped to its newest message, or its newest message when omitted/0; `bot_reads`, never moving back). With `owner_main`, one outside the main chat marks nothing read |
| `POST /api/bots/{id}/posts/{post}/dismiss` `{}` | owner | 204: the owner will not answer this post in the main chat, so the bot's next decision is posted; 409 once it was answered or withdrawn |
| `POST /api/bots/{id}/reflect` `{}` | owner, token `input` or `bot_edit` | 201 `{"turnId", "queued": true}`: the bot reflects now (Reflection, above); 200 with `queued` false and the turn that waits or runs already; 409 while the bot is paused |
| `POST /api/bots/{id}/turns/{tid}/cancel` | owner, token `launch`/`input` | cancel an unfinished turn |
| `POST /api/bots/{id}/turns/{tid}/retry` `{"resume"?}` | owner, token `launch`/`input` (`resume: true` also requires owner or `bot_edit`) | queue a turn that could not start again, or a message's turn that failed without a reply, in a new turn (409 for any other, or a second time); `resume: true` atomically resumes a paused bot first |
| `POST /api/bots/{id}/turns/{tid}/limit` `{"minutes"}` | owner | 200 the turn, which may run so many minutes from when it began (15 to 240; 0: as its bot's turns may); 409 once it ended |
| `POST /api/bots/{id}/turns/{tid}/dismiss` `{}` | owner | 200 the turn: its message, which the bot failed to answer, no longer needs the owner (`dismissed_at`); 409 for any other turn |
| `POST /api/bots/{id}/requests/dismiss` `{"id", "seen"?}` | owner | 204: **Never mind** on the request of message `id`, or with `"seen": true` **Got it** on a drop (Still open, below); 404 for no such request, 409 when it has closed or is busy |
| `POST /api/bots/{id}/alert-keys` `{"deviceName", "ttlDays"? or "expiresAt"?}` | owner only | 201 the device alert key, its `key` shown this once (90 days when neither is given, at most 365; Device alert keys, above) |
| `POST /api/bots/{id}/alert-keys/{keyId}/revoke` `{}` | owner only | 200 `{"id", "revoked"}`; 404 when the bot has no such live key |
| `POST /api/bot-alerts` `{"id", "title", "body"?, "urgency"}` | a device alert key (`ibak_`) only | 201 the alert recorded for the key's bot, 200 when `id` was sent before, 409 when the bot's notify policy or quiet hours hold it back, 429 with `Retry-After` past the key's limits (Device alert keys, above) |
| `POST /api/bot-turns/{id}/reply` `{"text", "ack"?, "later"?}` | the turn's host | 201 post the bot's reply to the turn's thread (`replied`, outcome `replied`); 422, once a turn, when it is too long for the owner (Length of a reply, above); with `"ack": true`, posts a short word of what it is checking, or the part it has already checked, before the answer (`bot_messages.ack`), and leaves `replied` false: the owner's follow-ups still steer into the turn, its final answer is still posted and notified, and failing after it is failing to answer; with `later` (`45m`, `2h` or an RFC 3339 time), a promise to come back about the owner's message by then (Kept promises, below), and 409 in a turn that has none of theirs |
| `POST /api/bot-turns/{id}/delegate` `{"to", "text", "noAnswer"?, "urgent"?}` | the turn's host (primary bot only) | 201 delegate a task from the primary bot's active turn to another live bot (`origin_class = 'bot'`, at most 5 per turn; 403 for what another bot asked of it, and past 5 requests in one chain of requests and answers) |
| `POST /api/bot-turns/{id}/advise` `{"id", "revision", "verdict", "reason"}` or `{"id", "revision", "withdraw": true}` | the turn's host (primary bot only) | 200 the primary bot's one-line advice on an open proposal or permission (`workflow_prefills`, `source = 'primary_bot'`), recorded, replaced or withdrawn; 403 on its own request, 409 when it is closed or at another revision |
| `GET /api/bots/mcp/resource` (`?server=&uri=`) | owner | the document of a Bot Chat MCP App, under a policy of its own that puts it in an opaque origin (`sandbox allow-scripts allow-forms`): `ui://intelligence/review`, or for the account that reviews PDW's requests the empty frame for `ui://pdw/mutation-review` (PDW's review app, below); 404 for any other |
| `POST /api/bots/mcp/tools/call` | owner | standard MCP Apps Host `tools/call` for `ui://intelligence/review`: its read-only `query`, with the card's own statements only. No other server's tools are relayed |
| `GET /app-signin/pdw` | anyone | where PDW's sign-in returns to: a static page whose script finishes it in the browser; 404 while `PDW_REVIEW_ORIGIN` is unset (PDW's review app, below) |
| `POST /api/bot-turns/{id}/request` `{"id", "op", "why", "answer"?, "carrier"?, "old"?}` | the turn's host | 200 `{"id"}`: `done` or `drop` closes the request of message `id`, which the turn's bot carries (Still open, below); 404 when another bot carries it, 409 when it has closed, is busy or, for `done`, was sent again. Any bot may settle an old request whose end is `unknown` (Old requests, below): then `"already": true` says that the same had been done before. With `"old": true` no other request is touched, whoever carries it, and `drop` is refused |
| `POST /api/bot-turns/{id}/quiet` `{"summary"?}` | the turn's host | outcome `no_change`, nothing posted |
| `POST /api/bot-turns/{id}/checks` `{"ask", "requests"?, "access"?, "queue"?: {"repo", "mode"}}` | the turn's host | 201 a live check of what the turn is about to ask the owner about (Check before asking, above): `{"id", "needsOwner", "items", "ownerSaid", "questions"?, "next"}`; 404 a request that is not the account's |
| `POST /api/bot-turns/{id}/notify` `{"title", "body", "urgency", "reason"?, "about"?, "asked"?, "request"?, "check"?}`, or `{"withdraw", "withdrawReason"?}`, or `{"passOn"}` | the turn's host | with `owner_main`, from a turn outside the main chat, a post there that needs its `reason` (The main chat, above; `request` is the id of the proposal, permission request or run at its sign-off that a `decision` is about; also answers `postId` and `postStatus`; `withdraw` takes a post back, and `passOn`, from the main chat's turn, passes the owner's words of it on as the answer to one), and a plain-text `bot_alert` `notification_events` row (conversation `bot-<id>`, link `/bots/<slug>?message=<id>` or `&message=<id>` for a side thread when the turn has a message, bot name first in title, `urgency` carried for channel routing) and a Web Push, unless the notify policy or quiet hours hold it back (`{"notified": false, "reason"}`); at most 1 ordinary, 1 urgent and 1 emergency a turn (429); `emergency` needs `allow_emergency_notices` (403) |
| `POST /api/bot-turns/{id}/sql` `{"query", "limit"?}` | the active container turn's host with its bound run token and container ID | same account-wide read-only query, limits and response as `POST /api/sql` |
| `POST /api/bot-gates/{id}/sql` `{"query", "limit"?}` | the host running that gate, with its container's run token and container ID | the same, for a container bot's running gate |
| `GET /api/bot-turns/{id}/files` (`?path=`, `?q=`, `?prefix=`), `POST` `{"op": "list"\|"read"\|"search"\|"write"\|"delete", ...}` | the turn's host | its own bot's files |
| `GET /api/bot-turns/{id}/owner-profile`, `POST` `{"op": "get"\|"append"\|"write"\|"note"\|"dismiss", ...}` | the turn's host | About you: any bot reads it; the primary bot appends (`text`, `reason`), writes (`content`, `expectSha256`, `reason`), both with `evidenceMessage`? and `notes`? (a pending note is needed unless the turn answers only the owner), and dismisses `notes`; any other bot leaves a `note` (`text`, `ownerMessage`?), in a turn that answers only the owner. 403 when it does not rest on the owner's own words (About you, above) |
| `GET /api/bot-turns/{id}/routines`, `POST` `{"op": "list"\|"create"\|"update"\|"delete", ...}` | the turn's host | its own bot's routines (created active at once, no approval) |
| `POST /api/bot-turns/{id}/done` `{"summary"?}`, `.../fail` `{"error"}` | the turn's host | end the turn; a routine's failures count toward its pause |
| `GET /api/bot-turns/{id}/agent-session`, `POST` `{"op": "request"\|"status"\|"revoke", ...}` | the turn's host | its bot's agent session: ask the owner for one (201 `{"id", "status": "pending", "approvalURL"}`; 409 while one waits), where it stands, give it up (Agent sessions, below) |
| `PUT /api/comms/settings` `{"paused"}` | owner | 200 `{"paused"}`: whether bots' posts in Channels wake no other bot (Channels, below) |
| `POST /api/comms/channels` `{"name", "slug"?, "description"?}` | owner | 201 the channel |
| `POST /api/comms/topics` `{"channel", "topic", "text", "refs"?, "owner"?}`, `POST /api/comms/topics/{topic}/messages` `{"text", ...}` | owner | 201 the topic, the message's id and `wakes`, what became of each bot it was to wake |
| `POST /api/comms/topics/{topic}/resolve` `{"decision"?}`, `.../reopen` `{}`, `.../read` `{"lastReadMessageId"?}` | owner | settle it (or change what a resolved one decided, which the topic then says), open it again, mark it read |
| `POST /api/comms/messages/{message}/reactions` `{"emoji", "remove"?}` | owner | 200 `{"reacted"}`; wakes no bot |
| `POST /api/bot-turns/{id}/comms/{op}` | the turn's host, for a bot let into Channels (403 otherwise) | `channels` `{}`, `topics` `{"channel"?, "status"?}`, `read` `{"topic"}`, `post` `{"channel"?, "topic", "text", "refs"?, "escalate"?, "owner"?}` (201 with `wakes`, and a `warning` when it wakes a bot that its own words only tell something), `react` `{"message", "emoji", "remove"?}`, `resolve` `{"topic", "decision"?}`, `withdraw` `{"topic", "why", "question"?}` (403 but for the bot that asked), `settle` `{"topic", "ref", "question"?}`, `turns` `{"topic"}` (the primary bot; 403 for others) |
| `GET /api/bot-turns/{id}/peer-page` (`?bot=&path=`), `POST` `{"bot", "path"}` | the turn's host, for a bot let into Channels (403 otherwise) | 200 a `pages/*.md` of another bot of the account; 403 for any other file of it |
| `POST /api/bot-turns/{id}/runs/{run}/{action}` `{"text"?, "hold"?}` | the turn's host | approve, deny, reply, input, escalate (send its ask or sign-off to the owner, `text` saying why) or cancel (with `launch`, only for runs this bot owns, see [Dropped runs](hosts-and-scheduling.md#dropped-runs)) on a run (id or prefix) with its bot's live session (401 without one) |
| `POST /api/bot-turns/{id}/proposals` (as `POST /api/workflow-proposals`) + `Idempotency-Key`? | the turn's host | file the bot's proposal: 201, `status` `applied` when its live session covers it, else `pending` (Agent approval tokens: Pre-approved proposals) |
| `POST /api/bot-turns/{id}/workflows/{workflow}/runs` `{"input", "repo"?, "dependsOn"?, "dependencyCondition"?, "separateJob"?}` + `Idempotency-Key` | the turn's host | launch a run with its bot's live session (201, or 200 for a retry; 409 when another turn of the bot has the same request, unless `separateJob`: Agent sessions, below), or line it up after other runs (`dependsOn`, ids or prefixes: Agent sessions, below) |
| `POST /api/bot-turns/{id}/workflows/{workflow}/actions` `{"kind", "reason", "ci", "start", "skill" or "production"}` | the turn's host | ask for one CI retry, workflow start, skill edit or production rebuild as a run with no agent, with its bot's live session (201, or 200 with the run the same request has; [Fixed actions](workflows.md#fixed-actions)) |
| `POST /api/bot-turns/{id}/production-clearances` `{"app", "release", "commit", "deployment", "owner", "reason", "withdraw"?}` | the turn's host | clear one rebuild of a failed deployment for the bot that owns the release, or take that back ([Production rebuilds](workflows.md#production-rebuilds)) |
| `POST /api/bots/{id}/clears` `{"name", "providerId", "repo", "branch", "healthUrl", "claim", "watchMinutes"}` or `{"name", "remove": true}` | the owner, or an agent token with `bot_edit` | record an app whose rebuilds this bot clears |
| `POST /api/bots/{id}/maintains` `{"skill", "maintains"}` | the owner, or an agent token with `bot_edit` | say whether the bot may edit that shared skill with a fixed action |
| `POST /api/bots/{id}/starts` `{"repo", "workflow", "starts", "inputs"?}` | the owner, or an agent token with `bot_edit` | say whether the bot may start that GitHub workflow with a fixed action, and with which inputs |

**Pages** (`internal/web/bots_next.go`, `bots_next.html`, `ts/bots_next.tsx`, `ts/bots_next/`,
`ts/bots_next.css`): one React app at every address below, read through the account's read-only
role and writing only through the routes above. The server sends one shell with the roster in it,
and the app moves between its addresses without loading a page. `bot_status` looks up each bot's newest
message, so the roster takes as long with 20,000 messages as with none, and the list of what needs you has
no parameter, so that Postgres plans its large view once for each connection (`needsYouQuery`);
`TestBotsHomeSpeed` times both. `ts/bots/logic.ts` (request bodies,
SQL) and `ts/bots/mcp_host.ts` (MCP Apps) are its parts that need no React.

- `/bots` (`?new=1`: with the New bot form), Bots in the page switcher (⌘8): the roster from
  `bot_status`, read like a messaging
  inbox: the primary bot first (a gold ★ on its avatar; on a phone, a large avatar at the top of
  the inbox that opens its chat, with the same second line as any row), then the active ones, the one with the newest message first;
  paused and archived ones fold below. Each row shows only its avatar (its character, next; a pulsing dot while any of its
  threads works), name, when its newest message came (`last_message_at`, as "Just now", "2m",
  "Yesterday" or a weekday, in the reader's own days), that message's first line
  with something to read (`last_message_preview`, which skips blank lines, code fences, rules,
  table delimiter rows and bare block markers), shown as plain text without its Markdown, a table
  row's cells joined with " · ", after `You:` when it is yours or its sender's name when another bot
  or an agent wrote it (`Working…` while a turn runs, and what a goal asks, with **Answer**, for as
  long as one waits for you, whatever else runs) and, when it has replied since it was
  last opened, how many messages are unread (`bot_status.unread_count`); its models, runtime,
  routines and pages are in its chat's Workspace, not the list. A search pill at the top
  filters it, on a phone too, and from 2 characters also finds messages in every thread, archived bots'
  included: `search_bot_messages(query, lim, off)`, called through `/api/sql`, answers those with every
  word in them, in any case and also inside a word, newest first, with talk between bots
  (`bot_message_search.between_bots`, the same rule the chat folds by) after the owner's own
  conversations. The function runs as its owner so it can use the trigram and two-character indexes, and
  keeps to the caller's account itself (`current_account_id()`). A result opens the chat at that message,
  marked for a moment, with a window of messages around it: older and newer ones load as the reader
  scrolls, what is unread below it stays unread, and **Latest** goes back to the live end. The chat goes
  where the reader last tapped (a result, a link or **Latest**), however late an earlier answer comes. A
  message that takes a while says that it is loading, and one that did not come says so, with **Retry**
  (`AppState.jump`). A search or a jump cut off by a change of network is asked for once more by itself. Offline, only
  bots are searched. The list stays live while a chat is open. Above it is **Needs you** (below). The page switcher is a round
  button in the roster's corner, and the
  What's New note stays off the Bots pages (`data-quiet-whatsnew`; the switcher keeps its dot).
  The **Bots** menu item, and the page switcher
  beside the proposals count, show on every page how many things need you (`needs_you`, without those
  over 7 days old), or, when none does, how many bots have unread messages. On an open `/bots` the count follows the roster's stream. New bot opens a page of its own (full screen on a phone): the bot's name, its character, large and as
  picked, the 14 shapes and the 11 colours; a name is all it needs. The rest is under **Advanced**: a preset (Blank, Chief of staff,
  Personal Engineering Manager, Home Monitor, Host / Ops Assistant) fills in a stored template,
  an emoji and a role; then whether the main chat is only yours (on, unless the bot works in one checkout), the slug (from the name), host, foreground and background models
  (each a model group from `model_groups`, S Tier, once Frontier Models, preselected for the
  foreground, and an optional fixed `provider/model` offered from `provider_models`; with both, **Use first** says which
  runs first and which is the backup; a background left empty follows the foreground), runtime, notifications and quiet hours. It sends `POST
  /api/bots`. **Edit look**, in a bot's Settings, opens the same page for its name, character, role and emoji.
- **A bot's character** (`bots_next/mascot.tsx`) is one of 14 shapes in one of 11 colours, with eyes that blink
  and look about, look from side to side while the bot works, smile when it writes and close while it is
  paused; nothing moves for a reader who asked for less motion. `bots.avatar_shape` and `avatar_color` hold what
  was chosen (any other value is refused). Empty, as for each bot from before, it comes from the bot's slug, and the primary bot's is a white orb:
  `bot.Look` says which, for the roster's data and the notification stream, and `lookOf` in the browser and
  `Mascot.lookOf` in the Android app say the same (`TestCharactersAreTheSameEverywhere`). `bots.emoji` (at most 16
  characters) stays for what draws no character, as an older Android app.
- **Needs you**, at the top of `/bots`: a row for each thing that waits on the owner, newest first, or
  the line "Nothing needs you". The list and menu count read `needs_you`, `pending_review_requests` and schedules
  waiting for approval in `workflow_schedules`.
  The view shares run waits with the alerts and the Workflows page through `workflow_run_waits`.
  Postgres plans it again on each new connection, and the time that takes grows with its plan.
  `TestNeedsYouIsQuickToPlan` (`internal/db`) limits its size by checking that related rows share reads.

  A run proposal goes first to one active bot whose live session can approve it, preferring
  the primary bot. The owner can still decide on `/workflow-proposals`. Anything with secret slots,
  a rented host, an unknown filer or no eligible reviewer goes directly to the owner. Set
  `ownerNeed` when filing a run that needs money, access, a message to a person, a destructive
  action, security review or another owner decision (`money`, `access`, `message`, `destructive`,
  `security`, `other`). The server also checks the summary and reason for those needs.
  A clear citation of a numbered message (`asked by Fern in message 12`) is not a need by itself.
  `workflow_proposal_routes` records each revision. The wait in `workflow_proposal_bot_waits`
  ends two hours from the original filing, including across edits and replacements. The reviewer
  can hand it back earlier with `intelligence bot proposals pass --proposal <id> --revision <n> --why <reason>`
  (`POST /api/bot-turns/{id}/proposals/{proposal}/pass` with `revision` and `reason`).
  Use `--revision` on approve and reject to decide only the revision reviewed.

  **Closed without your action this week** on `/bots?needs=1` counts cards a bot or a state
  change settled since Monday at 00:00 UTC. The target is zero. A withdrawal counts even
  when the request originally needed you. Its explanation comes from the source.
  The browser posts visible card identities to `POST /api/bots/needs-shown`.
  The server checks them against `needs_you` and records the earliest display or issued
  phone notice in `needs_you_history`. A phone notice does not imply delivery. A grouped
  change counts once. Each new proposal revision, run ask or goal question counts separately.
  For previous weeks use `SELECT week_start, closed_without_owner FROM needs_you_weekly ORDER BY week_start DESC`.
  Weeks with no closures have no row. Topic history is excluded.

  | `kind` | what waits | settled by |
  | --- | --- | --- |
  | `goal` | a bot's goal that asks, whatever else the bot runs | **Answer**: its thread, the box ready |
  | `decision` | the decision open in a bot's main chat (`owner_main`), a goal's too, which then has no row of its own; "2 more wait" counts those behind it (`more_waiting`) | **Answer**: the main chat, the box answering that post; or **Dismiss** |
  | `proposal` | a pending run or change outside its bot review period | **Approve** or **Not now** in the panel |
  | `permission` | a request for an agent approval token | Narrow the request, approve it or turn it down |
  | `schedule` | a new schedule, an edit or a proposed model or host | Approve or delete a first request. Approve or keep the current model and host independently. |
  | `devbox` | a rental quote | Approve at the shown or lower limits, or deny |
  | `standing_input` | instructions for future runs | Approve or withdraw |
  | `run_access` | a run asking for a stored secret or PDW | Approve or deny |
  | `run` | a run waiting for an answer or sign-off | **Answer** for a question, with one of its choices or in words. Tap **Approve** or **Reply without approving** for a sign-off using your signed-in session. Open the run for other secret requests. |
  | `failed` | a chat turn that failed with the owner's message unanswered, until they write to that bot again in any thread (an answer to a goal that has to wait counts too, a later message withdrawn with **Never mind** does not) | **Retry** (**Resume and retry** while the bot is paused), or **Never mind** (`bot_turns.dismissed_at`), which takes it off on every device |
  | `topic` | a topic of Channels that waits on the owner (`waiting_owner`), since a bot wrote `@owner` there, or its bots used up their turns and no primary bot can be told. The row has the question itself, whole, with the name of the bot that asked, whatever was said since; two questions are both in it | **Open**: the topic, where the owner's message or **Resolve** settles it. The bot that asked can withdraw it, and a bot can settle it with the owner's own later message |

  A request has the same review card here as in chat. The panel shows the actions for the
  live request, including when the view says `preview` or `review`. The primary bot's advice
  comes from `needs_you.advice_*`. A bot's post about the request appears with it. A long
  request opens in place with **Show the whole request**. The asker goes by its name: a bot also when only its
  words name it (`asking_bot`: `bot/<slug> turn <id>`, `bot:<slug>`), an agent by its title, and one with
  neither is "An agent" (on a change to bots, "Unknown asker"). `needs_you.asker_kind` says how the
  server knows it: `bot`, `run` or `agent` (`asker_verified`), `claimed` (`asker_claimed`: the run or
  name the filer gives, which the row marks "claimed") or `unknown`; `asker_run_id` and `asker_host`
  are the run and the host it filed from. A run's ask starts with its question or reason, without the "Blocked by"
  line's own words. A run that waits for another run or a model says so without asking, so it is not
  listed; one that asks the owner about a date or another run cannot be told from any other ask.
  Approve and Not now call the same routes as those pages (`/api/workflow-proposals/{id}/approve`
  with the revision that was shown, `/reject`, `/api/agent-tokens/{id}/approve`, `/deny`), with the
  same checks, and a tap within half a second of the rows moving is not taken. The 3 newest rows
  show, so a phone's first screen has the first bots too, and **Show 4 more** opens the rest in place
  until **Show fewer**, also while the list changes; the count is of all of them. A row that is open,
  or that was opened or pressed, stays when newer ones arrive. What waits for over 7
  days (`older`) folds into one line, "6 older requests", last (after Show more, when there is more). A message that was not sent is a row too,
  with Retry; only the browser that holds it knows of it, so no other device or count does.
- **One change to several bots is one request.** Pending `bot_update` proposals of the same asker
  that change exactly the same settings and files to the same values are one row, one card and one
  in every count, in Needs you, on `/workflow-proposals` and in the chat's review card
  (`bot_update_proposal_groups`; `needs_you.group_key`, `group_count` and `group_ids`). A filer does
  nothing for it. The card says who asks, why, and what each setting does in the server's own words
  (`bot_setting_effects`), with the old and new value; the filer's summary is marked as the filer's
  words. Reasons and summaries that are not the same for all are said bot by bot (`needs_you.reason`
  is then empty). A file or long text is shown as the lines that change, under
  **Show the whole request**. One too large to show there has no Approve, only its page. Each bot has a tick: **Approve**
  and **Not now** decide exactly the ticked bots at the revisions shown, a bot left out stays open as
  its own request, one that came in or changed after the card was opened is not decided with it, and
  the checked changes succeed or fail together. Each applied change has its own Undo.
  A change that allows emergency notices (`allowEmergencyNotices`) is **Owner only**
  (`bot_setting_effect.owner_only`), and so is a
  group with one; taking emergency notices away is not. Where a bot's decision is about one request of a
  group, the group's row has its words and says which bot they are about (`needs_you.post_request_id`);
  the post in the chat opens that one request on its page. In another app's chat the card's Approve is
  for its one bot, and it says so.
- **A group is asked, posted and answered once.** The primary bot is asked of a group by one id, with its
  bots named, and what it says of that id goes for all of them (`workflow_prefill_entries.given_on`), also for
  one filed later; advice it gives on one bot's change after that is that one's alone (`given_on` is NULL), and
  taking the group's back takes it from all that had it from there. With no advice left but such a one's, it is
  asked of a bot filed later. A bot's decision that links to several of a group (whose asker the
  server verified) is about the group, and while it has one open a second one is that same post, with no new
  notice (the answer says so). A goal whose turn did so waits for that post (`bot_owner_posts.goal_turn_id`) and
  goes on with the decision; the owner's words in answer go to it and to the thread that asked first. A post is
  one goal's: another goal that waits has its own, which stays behind that one and closes with the decision too. If the one it stands for expires or goes out of date, it is about the next that it links
  to and that still waits; it closes when the owner decides the one it stands for. Whoever asked hears of what was decided
  the same way in one message that names each bot and proposal, after the last of a batch, and of `not_now`
  advice in one too. `bot_update_group_key(<proposal id>)` is the group of a decided one.
- **Askers hear the decision** (`internal/workflow/askers.go`), so the owner need not write "Done". A
  goal's answer, a run's input and a sign-off always went to the one that asked. When the owner
  decides a proposal or a permission, or another bot or agent decides a proposal with its session or
  token, whoever asked is told once, by the name of who decided, at once or within a minute
  (`asker_told_at` on `workflow_proposals` and `agent_approval_tokens`): a bot by a message in the thread it
  asked from (`origin_class = 'system'`, author `intelligence`), which a turn takes up, or, when the goal
  that asked waits for the owner, by that goal going on with it; any other agent by a message in its
  own chat, if it is still there. An approved token's agent has 20 seconds to claim it by itself
  (`--wait` does) before it is told to. A bot or agent that decided its own
  proposal is not told; a withdrawal and an ask that expired tell no one.
- `/bots/{slug}` (`?thread=`, `?message=` to open the chat at one message, with `&find=` the words a search found it by, and a workspace tab's name after `#`, as in `#memory`; an archived bot
  by its id, read-only): the chat beside the roster
  (on a phone, the whole screen, with a back arrow to `/bots`). One slim header row names the bot,
  with a ▾ menu of its threads (the 100 last active and the one shown;
  each says Working or Queued while it is) and its living
  pages, a quiet second line (its model, or, while the thread shown has a turn at work, what that turn is
  doing now in plain words; a tap on it shows the turn's steps so far, for how long, and Stop, without
  moving the chat; `Queued` while one only waits)
  and three icons: New chat, Workspace and Settings. The chat starts with the thread's last 100 messages, and scrolling up loads the ones before them, page by page to the first, without moving what you read; Markdown rendered (raw HTML shown as
  text) with local times, then follows `GET /api/bots/{id}/stream`: new messages, what the bot is
  doing, and the running turn's agent's activity, with a link to its live transcript. The bot's
  replies are prose straight on the page in a centered reading column (code blocks and tables with a Copy
  button, in a row of its own on a touch screen; tables that keep their words whole and scroll
  sideways inside themselves, with a shade at the edge that has more), yours sit in a tinted bubble
  on the right, what another bot or an agent wrote to the bot is on the left under its sender's name,
  and each has a quiet line
  under it with its time, once its turn's agent is known a Transcript link, and **Copy**, for the whole
  message as it was written (Markdown, its details too, each file by its name), which turns into a tick
  (`ts/bots_next/copy.ts`; a table is copied with tabs between its cells, as a spreadsheet takes it). The line
  shows on hover and focus, and always on a touch screen. Code whose block names a language, and diffs, are
  coloured in the browser (`ts/bots_next/highlight.ts`: a few kinds of words, by one regular expression for
  each family of languages), once the chat has been painted and the page is idle, so it never waits for the
  colours; code in a reply that is being written keeps them as it grows. A reply's details are
  closed under one line, Details (Details of a reply, above). A reply from a backup
  model has one more ("Answered by the backup model X: Y could not run."). While a turn
  runs, its reply appears at the foot of the chat as its agent writes it, only its changed blocks
  redrawn, and a block that is new at its end fading in over 0.6 s (`ARRIVE_MS` in `ts/bots_next/html.ts`; not at
  all with reduced motion). Above it is what the turn does (`ts/bots_next/work.tsx`): a line that says it works and for
  how long, and under that its steps, which come one by one without a tap: its agent's words on the way,
  its thoughts, and each call by a plain name ("Checking the database"), never as a command, a prompt or
  an id (`internal/web/bots_plain.go`). The same call again is one line with a count (×3). The last 5
  steps show, and **Earlier steps** has the ones before them. A light goes over the step that runs, and
  stays off for a reader who asks for less motion. A tap on the line folds the steps, and it then says what
  the turn does now. A thought is one quiet line with its first words; it is never in the reply, the
  header or a notice. **A tap opens a step in place**: a command with its output, a file with the change
  made to it, a search with what it found, or the whole thought. Nothing of that is loaded before the tap;
  the page then reads that step's rows of `transcript_entries` through `/api/sql`
  (`ts/bots_next/work_data.ts`). It shows 30 lines of each text at first (at most 4,000 characters), **Show
  more** reads up to 60,000 characters, and past that a link opens the full transcript. One that does not load has
  **Try again**. Once the turn is done its steps fold to one line of what it did, such as "Changed 2 files
  and ran 3 commands · 14s" ("Thought for 9s" when it only thought); a tap loads all its steps, up to the
  last 500. A turn that was stopped, or failed without a reply, keeps this line and its steps too, with
  Stopped under it or the note that says why it failed, and as much of its reply as had come until the page is loaded again.
  A call that was cut off says so, and is not read again. The steps stay open when the reader opened one of them, or is scrolled to the middle of them. The line is
  there for the thread's 10 newest turns when a chat loads, and in the copy of the chat saved on the
  device. The live transcript, linked under a live reply, has everything. The posted reply takes over its row. A message sent meanwhile waits below the
  live reply, marked "Next, after this reply", with Send now, Edit and Remove (Changing a message that waits, above), and the mark goes when its turn starts.
  A question's answers are buttons above the box (Quick replies, above), and a turn you stopped stays marked.
  What bots and agents write to the bot, and its replies to them, fold into one line with who, about
  what and how many messages; a tap opens it in place. A reply that speaks to the owner or asks them
  something, one with a card, a routine's, one that notified, the first unread message and one that a
  link names are never in a fold. An open fold stays open, and what you read in it stays put, as more
  comes. A chat that folds to less than a screen loads at most two older pages by itself; going up, or
  **Load older messages**, loads more. A chat with
  unread messages opens with the first of them near the top of the screen, under a small **New**
  line, whether from the list, a notification or a cold start, and when the page comes back from the
  background at the chat's end; when less than a screen follows it, the chat opens at its end with
  that message in view. With nothing unread it opens at its end, or where you left it; the browser's
  Back always keeps your place. At the bottom, the chat follows what is new.
  Scrolled up, it stays where you are reading:
  messages, live activity, cards, images and app frames that arrive, load or resize do not move it,
  and a **New messages** button above the composer appears when a message or a new reply arrives; it
  goes to the bottom, and goes away once you are there. After 2 minutes without a scroll, touch, key
  or pointer move (`INACTIVE_MS` in `ts/bots_next/scroll.ts`), the next new message (not live activity
  alone) goes to the bottom. Sending a message always does.
  A message whose turn cannot start says so under it, in plain words, with when it is tried again or,
  once it is not, a **Retry** button; a routine's or goal's run that could not start is a line of
  its own, at its time (`startText` in `ts/bots_next/chatstate.ts`). A turn that failed later without
  a reply says why in one plain sentence, with **Retry**, which answers the same message again
  (**Resume and retry** while the bot is paused, which resumes it too), and
  the raw error and the transcript under Details. A
  message's attachments show where its references were: an image as a preview that opens
  over the chat (`ts/bots_next/lightbox.ts`: a click, the wheel, two taps, two fingers or its buttons zoom; Escape,
  Back, a tap beside it or **Close** close it, and the chat is where it was), any other file as its name, which downloads it; the page reads their bytes through
  `/api/sql` (`attachments`), a file's only when it is downloaded. The place of an image says that it
  loads, or that it did not, with **Retry** and the file itself (`ts/bots_next/pictures.ts`). Standard MCP App invocations
  (`bot_mcp_app_invocations`, captured automatically when a turn calls an MCP tool whose definition
  or result advertises `_meta.ui.resourceUri`) mount inline under bot replies inside a pure native
  MCP Apps Host (`ts/bots/mcp_host.ts`, `io.modelcontextprotocol/ui`, protocol `2026-01-26`),
  fetching `ui://` resources from `GET /api/bots/mcp/resource` with freshly minted presigned
  `embedURL`s on read (`bot_mcp_app_invocations` keeps none, and a stored transcript hides their tokens). A card sent again reaches its running app only when
  what it says changed or the app's link has expired, so a panel being filled in is not reloaded. The first-party `ui://intelligence/review` app
  draws compactly (Inline review cards in MCP Apps hosts). Its `query` calls go to `POST /api/bots/mcp/tools/call`, which runs only the card's own
  statements (`ts/mcp_reads/*.sql`) and refuses any other. No card posts to the chat (`ui/message` is refused). A PDW request has PDW's own app
  (PDW's review app, below). A proposal in the Outliner has a card of its own kind (The
  Outliner's proposal card). Living pages open from the header's ▾ menu and
  from the slide-over Workspace drawer, over the whole chat (with Edit and All pages), each at its
  own address, `/bots/{slug}/pages/{name}`. Its composer is one rounded pill (Enter sends,
  Shift+Enter adds a new line, ⌘/Ctrl+Enter also sends; on touch-only devices Enter keeps its
  newline): a round **+** that attaches images or files (its label names the limits; drop or paste
  works too, with or without words, and picked files sit as chips inside the pill), the box, the
  microphone where dictation is set up, and a round Send; it posts to `.../messages`. While a turn
  can be cancelled and the box is empty, Send becomes a round Stop, which cancels the running
  turn of the thread shown, else its oldest queued one. New chat starts a fresh conversation (the bot keeps its files,
  so its memory). Opening the page, and each
  reply that arrives while it is in view and focused (else once it is), marks the bot read
  (`POST /api/bots/{id}/read`), but not while a living page covers it. A bot's notices (`bot_reply`, `bot_alert`, `bot_routine_paused`)
  link to the message they are about (`/bots/<slug>?message=<id>`, with `thread=` for a side thread;
  to the chat when they have none), so tapping one opens the chat there: an open Bots window goes there itself,
  keeping its drafts (`goneTo` in `sw.js`), and any other is loaded there. For a bot whose main chat
  is only the owner's (The main chat, above) the bot list shows that chat's last message, state and
  unread count, and nothing of the background. Each post says why it is there (**Needs your
  decision**, **What you asked for** or **Urgent**), links to their message and to the background, and
  takes an answer; a decision can be dismissed. One about a request shows that request with its own buttons, **Read**
  before **Approve** too, and says **Approved**, **Not now**, **Expired** and so on once it is settled. While the bot works elsewhere a quiet **Working in the
  background** line under the chat's header opens that thread, as the thread menu does; nothing is
  folded there. The Workspace's tabs,
  each with how many it has:
  **Goals** lists the bot's goals, the open ones first, each with its rounds, last progress and
  actions, its title a link to its thread; **Pages** lists each `pages/*.md` as a link to it, with an Edit button; **Memory** lists `MEMORY.md`, `USER.md`,
  `memory/*.md` and other files and searches them all (full text, through `/api/sql`);
  **Skills** lists the bot's own skills (each skill's `SKILL.md` and companion text files in its
  skills directory, with a note on a `SKILL.md` over 16 KiB; fleet-wide skills live in PDW's shared
  skill library);
  **Routines** lists `bot_routine_status` with Run now, Pause, Resume, Edit, Delete and
  each routine's firing log (a gate that found nothing to do, `gate skipped · no model run`, apart
  from a started turn and its result, a failed gate with why and a skipped slot), **Test gate** on
  each routine with a gate, and a form for a new one whose **Test gate** runs the command being
  written; each shows the verdict, `validJson`, `wakeAgent`, the exit code, stdout and stderr;
  **Settings** opens `SOUL.md` and `AGENTS.md` and changes the bot's fields, pauses,
  resumes or archives it. Any file opens in an editor that reads it (and its revisions) through
  `/api/sql` and saves with the SHA-256 it read, so it never overwrites a turn's change (409).
- `/bots/{slug}/pages/{name}`: one living page on its own, with when and by whom (owner, bot,
  routine, template, or an untrusted external agent) it was last written, and a link back.
- How the app keeps things:
  - Everything is kept by thread: messages, live turns, goals, the draft and the place scrolled to
    (the last two also over a reload, in the browser's storage). The last five chats stay on the
    page, hidden, so going back to one is instant and its MCP Apps keep running; one stream follows
    the thread shown, and a chat shown again resumes after its last message.
    A bot is marked read only once the stream has said what was unread, and only up to the newest
    message the page has seen.
  - A message shows on Enter as Sending, and is posted with a `clientMessageId`, the same on every
    try, so it is never posted twice (`ts/bots_next/outbox.ts`). One that fails for lack of a
    connection, a timeout or a restarting server says Will send when you're back online, and goes
    out by itself, in its thread's order, also after a reload (its files wait in IndexedDB,
    `ts/bots_next/outbox_files.ts`). One the server refused, or that waited over 12 hours, keeps its
    words with Retry, Edit and Discard, and is in Needs you. Edit moves its words and files into the
    draft, after what is there, and names a file that can no longer be read; if they do not all fit,
    the message stays, not sent. Such a draft's files are kept over a reload too, in the same store;
    files only picked are not. Each tab keeps its own drafts and unsent
    messages; a tab that opens takes over what closed ones left (`ts/bots_next/tabs.ts`).
  - It connects again by itself, at once when the page wakes or is back online, and says
    Reconnecting… only after four seconds.
  - *A chat saved on the device opens from the device*, without waiting for the server. This works
    in a browser and in the Android app on a secure connection with service worker support. The app
    still receives notices through its native stream and skips Web Push on Account. The service
    worker (`sw.js`) answers its address at once with the static Bots page. It can show the last few
    saved messages while the app starts (`ts/bots_saved.ts`). Where supported the worker sends the
    page in two parts, letting those rows paint before the browser starts the app scripts. It waits
    at most half a second for the page to answer. The app takes over, including the composer, and
    fetches the live bots, settings (`Engine.hydrateBoot`) and chat behind it. The worker
    does so only for `/bots/{slug}` (`?thread=`, and `?message=` when that message is saved too, or is newer
    than all that is saved, as in a new message's notice: the saved end of the chat shows under
    **Updating…**, and the app goes to the message once the stream has brought it, or says that it did
    not load; an older one that is not saved comes from the server), by the
    list of saved chats that the app keeps beside the static page (`tellSavedChats`: ids and short names,
    gone with the copy). Every other address goes to the server. The app says nothing of being offline
    unless the request fails, or 15 s pass without a word from the server.
    - *Whose it is*: until the server has said whose page it is, nothing is saved, and no draft or unsent
      message is dropped or sent (`Engine.mine`): a message written meanwhile goes out right after. Signed
      out, the chat goes from the page and the device at once and sign-in shows; for another account, the
      copy is dropped and the server's page loads.
    - *The static page* is `GET /bots-shell` (`internal/web/bots_shell.go`): what `GET /bots` sends, without
      anything of an account in it. It names its scripts and style sheets by their content
      (`/bots_next.js?shell=<hash>`), and the server answers such an address with that content or a 404,
      so a page kept on a device never runs with files of another version. The worker brings it up to date
      each time a chat opens from the device, so a deploy shows the next time, and stores the page only
      after all its files. It keeps the previous page and files too, in case a file of the new one
      goes missing. No signed-in page and no API answer is ever kept.
    - An opening from the device counts in `page_loads` too, with next to no wait for the server; and
      since the browser asks the server for the page all the same (navigation preload), it costs the
      server one page that nobody reads.
  - *Active bots' main chats and recent threads are saved ahead* (`ts/bots_next/ahead.ts`), including
    topics and goals. Once the open chat is ready and the page idle, the app looks up the most recent
    threads through `/api/sql` at most once a minute. It reads missing or changed chats, newest first,
    one at a time and of each only what is not here (`?have=`). It stops while a chat opens, and
    does nothing on a hidden page, for a
    reader who saves data, or before the server has said whose page it is; the same chat is read again after a
    minute at the soonest. Reading a stream marks nothing as read. The limits are those of the copy (1.5 MB and
    15 chats): a chat saved ahead has at most a fifteenth of the room, with its newest messages if it has more,
    can replace an older one saved ahead, and is the first to go when a chat the reader opens needs it.
  - `/bots` opens without a connection: `sw.js` serves the static page, and the app shows the bot
    list and the last chats read from the browser's storage (`ts/bots_next/offline_cache.ts`),
    marked Offline with when they were saved and with nothing shown as live. `sw.js` does so when
    the server cannot be reached, when a proxy answers for it (a 404 or 5xx without the app's
    `X-Intelligence-App` header), or, if a copy is saved, after 4 s without an answer. The copy
    is one account's, is dropped first when storage is full, and is deleted on sign-out or a 401
    (`ts/lib/offline_clear.ts`); drafts and unsent messages stay.
    Every answer of the server has that header, so the Android app covers any other page while the
    server is away and opens it once it is back (`android/README.md`).
  - A chat not yet seen this visit shows its saved copy at once, under **Updating…**, and its box
    works, while its stream sends the chat as it is now, which then replaces the copy in one go
    (`Engine.showCached`). The app tells the stream which messages it has and as what (`?have=<id>.<rev>,…`,
    `haveOf`; `rev` is a hash of all that the server said of a message), and the stream answers which of them are still
    among the newest and unchanged (`kept`) and sends the others. So one that was edited, came late or was
    removed is right, as without a copy, and a hundred long messages are not sent again (560 KB, most of the
    two seconds that a chat with a copy took to be live on a phone). A message with a card or a post is
    always sent again.
    Until the live chat has replaced the copy, nothing is marked read, no answer is taken from the copy
    about what waits, its cards (approvals) and posts (**Answer**, **Dismiss**) are drawn dimmed
    and cannot be used, and there is no Stop:
    only the box works. Each card is then drawn anew from the live data, so one answered meanwhile
    never works again. A copy opened offline, or by **Latest**, is held the same way. A card that was live
    in the old part of the chat which **Latest** or a sent message leaves is only held: it keeps its
    frame, and what was typed in it (`Engine.jumpToLatest`). A reader who scrolled in the copy is not moved. A copy that an older version
    saved is made whole as it is read (`completeThread` in `offline_cache.ts`), or left out.
  - The newest rows of a chat are drawn first, and those above them a few at a time after that
    (`ts/bots_next/rows.ts`).
  - *How long chats take to open* (`ts/bots_next/openings.ts`, `POST /api/bot-chat-openings`,
    `bot_chat_openings`). Each time a chat comes on screen is one row, also when a living page over it
    is closed. `opened` is `load` (a page loaded at the chat, timed from the navigation's start) or
    `switch` (inside the app, from the tap or key press's own time, or the browser's Back or Forward;
    a new chat or bot from the tap that made it). `source` is what the chat shows first: `memory`
    (seen this visit), `saved` (this device's saved copy) or `stream` (nothing until the live stream
    has sent it). `shown_ms` runs until the first frame with messages, or with an empty chat's empty
    state, has been painted, and `ready_ms` until the one with the live chat has. `outcome` is
    `ready`, or how it ended before that, with the time waited in `ended_ms`: `left` (the reader went
    to another chat or page, or closed this one), `hidden` (the page was hidden: another app or tab,
    or the screen off) or `failed` (three tries in a row did not reach the stream); `shown_ms` is NULL
    when no message ever showed. So no time counts while the page was hidden: an opening is marked
    `hidden` with what was waited until then, one that begins on a hidden page is left out, and so is
    a page loaded in a background tab (where the browser tells: Chrome does). A page left before the
    app's script ran, or that the browser brings back whole from its history, makes no row.
    A row has those words and times, its account, when it was reported and a random id of the report,
    and nothing that says which chat it was. A report goes out only once no messages are waited for, never while the device is
    offline, and its failing changes nothing; one that could not be sent (20 at most) goes with a later
    one, or when the connection is back. What a page has to report as it closes stays on the device
    until the next Bots page (`cache:openings:`, cleared by a sign-out), as a request made then can be
    lost, so `at`, when the report came, may be much later than the opening. The median and p95 for each
    client, kind and source over 30 days: `SELECT * FROM bot_chat_opening_times ORDER BY client, opened, source`
    (`never_shown` and `never_ready` are how many ended first; they count with the time they had
    waited, so slow ones do not vanish, and their real time was longer). Over the last day:
    `SELECT opened, source, count(*), percentile_cont(0.5) WITHIN GROUP (ORDER BY coalesce(shown_ms,
    ended_ms)) AS p50, percentile_cont(0.95) WITHIN GROUP (ORDER BY coalesce(shown_ms, ended_ms)) AS
    p95 FROM bot_chat_openings WHERE at > now() - interval '24 hours' GROUP BY opened, source`.
  - The page's data can be older than the script. What it lacks gets a default
    (`ts/bots_next/boot.ts`), and the app fetches the rest from `/bots` once connected, as it does
    after an offline start.
  - If the app fails to draw, it says so in one line with a Reload button, draws again by itself once
    after a second, and reports each failure (`ts/bots_next/guard.tsx`, `POST /api/page-errors`).
  - Message and page HTML is only what the server rendered; a living page's comes in a `<template>`
    in its own address.
- Its theme is darker and higher in contrast than the rest of Intelligence's, on the Bots pages
  alone: `ts/bots_next.css` sets `ui.css`'s own variables on `html.bots-next`, near-black in dark
  mode and white in light, with the phone's status bar (`theme-color`) to match.
  `TestBotsContrast` reads both style sheets and fails when a text falls under its WCAG contrast
  (main text 15:1, secondary and the colours of code 7:1, the faintest 4.5:1) or a control's border, focus ring or status
  dot under 3:1, or a bot's character under 3:1 on the page or its eyes under 3.5:1 on it, in either
  mode; the `contrast` part of `TestBotsNextBrowser` measures the drawn page.
- `/bots-next` and everything under it, where the app was tried before it became `/bots`, redirects
  to the same address at `/bots`, its query kept.
- `GET /api/bots/stream`: Server-Sent Events of the whole roster: `roster` (every
  bot as a row of the list shows it, in its order) first and whenever any bot changes
  (`fleet.BotsTopic`), `needs` (the Needs you list) first and whenever it changes (looked at every 3
  seconds too, as not every ask or decision has a topic), then `ready`, and a `ping` at each keepalive interval, so a page that slept
  can tell its connection died.
- `GET /api/bots/{id}/stream` (`?thread=`, `?have=`, `?after_event_id=`, `?before_event_id=`, `?around_event_id=`, `?newer_than=`, `?cards=all`: also the cards of
  messages before it, for a page that resumes): Server-Sent Events, as the run
  page's: `bot` (the thread's state: `label`, queued turns, its active turn, that turn's host, agent, agent
  status and transcript link; the bot's live `goals`, each with its `threadId` and, when it waits, its `question`, those first; `workingThreads`, every
  thread of the bot with a turn at work; and, while a message waits, `notNow` and `heardTo`: Changing a message that waits, above), `turns` (the thread's newest 10, each with its `messageIds` and, when it failed without a reply, a plain `failure` and
  whether the retry route takes it, `canRetry`; one that replied or ended has `work`, how many files it changed, commands it ran and so on),
  `starts` (its turns that could not start and have not since: why,
  whether each is being retried and when, and whether the retry route takes it), `stops` (its turns that the owner stopped, each with the message its mark is under), `history` (`firstId` and `lastId`, the thread's very first and newest messages, `unreadId`, its
  first unread one or 0, and `latestId`, the bot's newest message), `message` (each message, oldest first,
  with its rendered `html`, `fromOwner` or its `sender`, `betweenBots` when the chat folds it (with what it is `about`), `waitedUntil`, when its turn started,
  the `goalId` whose round wrote it, the `choices` its question offers,
  and hydrated `cards`; its id resumes the stream), `edited` and `removed` (a message already sent that the owner changed, or took back, while it waited, or a line on a request's steps that took in another), `cards` (updated
  inline cards for an already-streamed message, such as a Living Page card attached after workspace
  collection), `activity` (the running turn's live reply: its agent's newest `assistant_message`
  since the turn began, `text` and rendered `html`; `doing`, what it does now; and `steps`, its last
  12 lines (`earlier`: there are more), each `text` with its `seq` and `status`, `said` when the agent wrote it, `thinking` when it is
  how a thought begins, and `n` and `end` when it stands for that many calls, up to that `seq`; all in plain
  words, with no command, prompt, tool output or whole thought; an empty one once the turn
  ends), then `ready`, then the same as things change. It listens on `fleet.BotTopic`, the running agent's host's agents and its
  transcript, subscribed before each read, and resumes from `Last-Event-ID`.
  `?before_event_id=<message id>` answers with `history`, the 50 messages before that one (with
  `?after_event_id=`, all after it, at most 1,000) and `ready`, and ends. `?around_event_id=<message id>`
  answers the same way with that message and up to 25 on each side of it, and
  `?newer_than=<message id>` with the 50 messages after that one. `?work=<turn id>` answers with `work`,
  the lines of all that turn of the thread did (`steps`, as in `activity`, at most the last 500), and `ready`, and ends.

**Still open** (`internal/bot/request_facts.go`, `request_stops.go`, `request_decisions.go`; `ts/bots_next/still_open.tsx`;
migrations `..._bot_requests.sql` to `..._bot_request_failure_cards.sql`; the function
`bot_request_facts_for` holds the rule of what ends a request). On `/bots`, below the active bots, see who carries each request, how long it has
waited and what it waits for. Open the original message, run or goal there. **Never mind** withdraws
the request. Any run or goal continues until you stop it separately.

Each original owner message has one `bot_requests` row, including small talk. The message id stays
the same when another bot takes over. A reply closes it once all linked work ends and the owner
has its result. A turn must settle before its reply counts. An acknowledgment, a promise
and the closing remark of the promising turn leave it open. If the bot joins another bot's
question, it waits to hear the answer or withdrawal before it can finish the request.
Stopping a turn, run or goal leaves the request in Still open. The list shows
any work still going. If the last work ended because you stopped it, the list says so.
There is no automatic retry or alert for that stop. Later failures still get their usual
handling. A later answer can close the request. The bot can retry an unanswered failure
automatically after ten minutes and only within 24 hours of the failure. After that,
use **Retry** to try again yourself.
If you send the same text again in the same thread after stopping it, the first request becomes
`replaced` once its other work ends. Only leading and trailing spaces are ignored. The original
row links to the next message through `replacement_message_id`. An answer to the original
closes it as done only if it qualified before the repeat. A replacement is final.
Archiving a bot leaves work at another live bot open and drops its remaining unanswered
requests with a visible explanation. The initial
seven-day history shows ongoing work and leaves undecided stops and archives as `unknown`.

If you cancel a run, the bot hears once that you canceled it and should only restart
it if you ask. This sends you no notice. Other run results tell the bot which request
is still open. If the bot cancels its own run
and deliberately keeps quiet with a reason, Still open shows that reason without alerting
your phone. If a failed or otherwise interrupted run gets no answer, the usual recovery
notice applies. Canceling a run yourself skips the retry.

**Set for later** appears below Still open when a one-time routine is all that remains
and the bot posted the result after the other work ended. A scheduling reply alone can
just confirm the schedule. The bot can post the result and schedule a check in the same
turn. A quiet check that schedules its successor keeps the result and shows the new time.
These requests stay open but are left out of the ordinary count and prompt. A repeating
schedule never holds a request open.

If a check is paused, removed, fails or goes over an hour past its time without starting,
the request returns to the ordinary list. Another check ending quietly cannot clear a missed
check. The list change sends no alert.
Reminders and their results keep their usual notifications. The final check finishes the
request when it reports back or deliberately ends quietly. A gate that finds nothing to do
within the hour counts as a quiet check. A failed or missing gate leaves the same hour to
start the check. Never mind withdraws the request and leaves the routine alone.

The turn prompt lists up to five other open requests carried by that bot, oldest first, with
up to 40 characters of each message. Goal rounds omit requests linked to another goal.
To close one explicitly use `intelligence bot request done --id <message number> --why <text>` or use `drop`
in place of `done`. Both commands record `ended_by_kind = 'bot'` and the deciding turn's
id in `ended_by_id`. The kind `answer` identifies an answer and `replaced` identifies a repeat.
A drop appears with the next answer in the original bot's chat that can include the reason.
If an answer goes out while the drop is being updated, or no answer follows, Still open shows
**Dropped** and the reason until you choose **Got it** or read an answer that includes it.
This sends no phone notice. The carrier's
turn posts `{id, op, why}` to `/api/bot-turns/{id}/request`. Never mind posts `{id}` to
`/api/bots/{id}/requests/dismiss` as the signed-in owner. Got it includes `"seen": true` on the same route.

**Steps of a request** (`internal/bot/request_steps.go`; migration `20261230T0808_bot_request_steps.sql`). When
what the owner asked for becomes runs, the server says in the chat where they asked, in one short line, that one
of them went live, failed or was canceled for good, and how far the request is:
`Live: “Fix the gate”. 2 of 5 parts done, 3 still open.` No turn runs for it.

- *Parts* (`bot_request_parts`, a view; the function `bot_request_parts_for`). The runs that the request's turns
  launched, whichever bot had them: the owner's message goes along through every hand-over. Each is followed to
  the run that has its work now (`workflow_run_handoffs`: replaced, finished elsewhere, retried or continued;
  and where it steered to), so a replacement takes its place and is counted once. A failed part that is resumed
  or started again is open again. A turn that carried two requests makes its run a part of one, the one that
  hears of its end.
- *Started afresh.* A bot starts failed work again with an ordinary `intelligence bot runs launch`, which names
  no run. The server records what it takes up (`bot_run_restarts`) in the engine's next pass, so later titles do
  not matter. It looks for that for seven days after the failure. The new run counts as the failed part when a
  turn that came of telling the bot of the failure launched it, it has the same workflow and repository, and it
  has the same summary or, while one of the two has none, nearly the same input (trigram similarity of 0.8 or
  more). It is one new run for one failure, the first launched. Any other run is a part of its own, and the
  failed part stays failed.
- *Live* is a verified landing, on the evidence that lets a run finish: a live check with a result, or the
  deploy verified, since its last landing. A run that finished with its check still to do stays open, and is
  live once somebody closes the check. A run with nothing to deploy is `done` when it finishes: it counts, and
  has no line. So does one from before runs had to verify what they landed.
- *One line for what comes together.* Steps gather for 15 seconds, at most a minute. For 10 minutes after it was
  posted a line takes in further steps, as long as neither the owner nor a bot said anything after it. Open
  pages see it change in place.
- *A request with one run* gets no line when a bot tells the owner of the end. The server waits while the run
  goes on, while a bot is yet to be told of the end, and while a turn that was told of it or came after it is at
  work, whichever bot started the run. The line is posted only if all that ended and nothing was said. An only
  run that failed and what may have taken it up are one piece of work here.
- *A notice* goes out only for a part that failed and that nobody works on again: no run took it up, its bot was
  told of the end (or was not within 2 minutes), no turn that was told of it or came after it waits or runs, and
  the goal that started it does not go on. A goal paused with what it waits for (*A goal that waits*, under
  Goals, above) goes on until 2 hours after that is over, as it does for its giver; any other pause does not.
  Every run that came of telling the bot may be the same work under other words, so none of those may be open
  either (`bot_run_wake_tree`: the turns that were told, their retries, whom they handed it to within 6 hours,
  the rounds of their goal, and what these launched or proposed; after one of those runs fails or is canceled,
  the same again; after one that succeeds, nothing more). If the new run is canceled or fails too, the notice
  comes then, once. Quiet hours hold it, and a notify policy without ordinary notices drops it. When nothing of
  the request goes on at all, the notice that it stopped without an answer (Still open, above) covers it, and
  this one follows only if that did not come within 10 minutes.
- *It is no answer.* The line is a message of the role `system`, by `system:request-steps`, with no turn. It
  closes no request or promise, is never unread, and leaves the buttons of a question before it. Closed requests
  get none. The bot that was asked has it in its next turn there, and in its next turn for that request
  elsewhere.
- *Titles* are the runs' summaries (`workflow_runs.task_summary`), at most 80 characters of three for each kind,
  shown as plain text. A run without one is "a part without a title": its `title` can be made of its private
  input.
- *Once.* `bot_request_steps` has each step told, with its line, and whether its notice is `due`, `sent` or
  `dropped`. A request that was open as this came tells only of steps since then (`bot_requests.steps_from`).

To list the parts and lines of what is open:

```sql
SELECT p.asked_message_id, p.run_id, p.title, p.state, p.at, s.kind AS told, s.told_at, s.told_by, s.push, l.created_at AS line_at, l.body AS line
FROM bot_request_parts p LEFT JOIN bot_request_steps s ON s.asked_message_id = p.asked_message_id AND s.run_id = ANY(p.runs)
LEFT JOIN bot_messages l ON l.id = s.message_id ORDER BY 1, p.at NULLS LAST, p.run_id, s.told_at;
```

*Old requests* (`internal/bot/request_settle.go`; migration `..._bot_request_settled.sql`). The links do not show what
became of each request of the first seven-day history. Any bot that has read one whose state is `unknown` settles it from its
own turn, also when another bot carries it. Each way to do so is a file of its own, `request_settle_<op>.go`.

- `intelligence bot request done --id <n> --why <text>` closes one that asked for nothing.

`settled_by_turn_id`, `settled_at` and `settled_why` keep which turn did it, when and why. The same decision again, from
any bot, changes nothing and answers `"already": true`, also when two bots make it one after the other. A different one is
refused with a 409 that says what the request is now. Two at the very same moment: one wins, and the other is told to try again.

- `intelligence bot request link --id <n> --answer <message number>` closes one that has an answer: `ended_by_id` and
  `ended_at` are that message's. It must be of the same account, a bot's own words and no `--ack`, later than the request by
  number and by time, and stand in a bot's main chat or in a thread the owner has written in. `--why` is optional: without it
  the reason names the message.

No notice, wake or drop card follows, then or later. News from before a request was opened again does not touch, name or move
it: the end of a run (told to its bot as that of a run nobody asked for), the answer of a turn that had ended, a failure not yet
told, or a promise, which closes as `replaced`. Its parts have no line in the chat and no notice (*Steps of a request*, above),
also when they started after it was opened again, and it takes no run from another request that shares its turn.

- `intelligence bot request open --id <n> --carrier <slug> --why <text>` opens one that still needs an end, with that live bot
  as its carrier (`opened_carrier_bot_id`). The links alone would hand it back at once, so for such a request
  `bot_request_facts_for` counts no answer, stop, repeat or dismissal from before `settled_at`, and names that bot as the
  carrier whenever no other bot is at work on it. Later work moves and ends it as usual: a hand-on, run or goal takes it for as
  long as it goes on, and an answer closes it, from the bot first asked or from the new carrier in its own chat (such as
  `intelligence bot notify --reason asked --asked <n>`). So do `done` and `drop` from the carrier, and **Never mind**. Opening
  is refused while another bot is at work on it. If the carrier is archived, the bot first asked carries it. If that one is
  archived too, the request goes back to `unknown`, with no drop to show, and can be opened with another bot. A run launched for
  it later still tells its bot of its end, once, as any run does.

A request in any other state keeps the rules above, and `drop` is for its carrier alone.

- `intelligence bot request --file <path>|-` takes a JSON list of up to 500 of these, in at most 1 MiB, each as
  `{"op", "id", "why", ...}` with what its command takes. It touches only old requests whose end is unknown: an item about any
  other is refused, also when the turn's bot carries it, as is a `drop`. So a list that met a busy request can be sent again
  later without closing what has become live work. The command reads the file where it runs, so a container turn names one of its
  own, and posts each item by itself. One that is wrong stops no other. Each gets a line, such as `12 link: ok`,
  `12 link: already so` or `12 link: refused: <why>`. It exits 0 when every request is as the list says, 1 when any item failed,
  and 2, with nothing sent, when the file is no such list. When the server gives no answer, the rest are `not sent`.

**Kept promises** (`internal/bot/followups.go`; migration `20261227T1956_bot_followups.sql`). A bot that
tells the owner it will come back later says so to the server as well, with `intelligence bot reply --later <time>`
(from now, as `45m` or `2h`, or an RFC 3339 time; from a minute to 30 days ahead; only in a turn that has a message of the
owner's, 409 otherwise). The server never takes a promise from the words of a reply. It holds it in `bot_followups`, tied to the owner's message
and to the reply that made it, one open for each message: a newer one about the same message replaces it. Being in the database, it outlives a restart.

- *Kept.* Only what the owner can see closes it (`closed_by`): the first thing the bot says after the promise about that message, where it
  was sent or in the main chat, and no `--ack` (`answer`). It is `run` when the turn that was told of the end of a run for the message says it, and
  `goal` when a goal for it does, by its end, its pause or its question. The end of a run that the bot keeps to itself, a turn that fails,
  a goal that the owner paused or that another bot looks at first, and a run or a goal that goes on close nothing: the bot said when it would
  come back. Nor does the text that the turn which promised ends with, which is posted after its reply: a last remark is not what was promised.
- *Stopped.* If the owner stops the turn that promised, the promise closes as `replaced`,
  as it does when its request has closed by then in another way, such as **Never mind**. There is no reminder or alert for it. Canceling a separate run leaves the promise in place.
- *Due.* With nothing by then, the bot is woken once (`woken_at`), told of the message and its promise. With `owner_main` that is a turn of
  its background, whose answer is posted in the main chat.
- *Broken.* With still nothing 10 minutes later the owner gets one ordinary notice (`alerted_at`, `alerted`), which waits for the end of
  the bot's quiet hours, and is not sent if the bot has answered by then. A notify policy that lets no ordinary notice through sends none (`dropped`, as when the bot is archived).
- *Going back.* The table only adds: a server from before it leaves the open promises as they are, and the next one that knows them goes on with them.

**Channels** (`internal/bot/comms.go`, `comms_engine.go`; `internal/web/bots_comms.go`;
`ts/bots_next/channels.tsx`; migration `20261224T0146_bot_comms.sql`). The account's bots and owner
talk in topics, in the open, instead of the owner carrying what one bot said to another. A channel
(`comms_channels`; `general`, `engineering`, `home` and `dm` are made the first time Channels is
used, and the owner adds more) holds topics (`comms_topics`), and a topic is one thing being worked
out: its messages (`comms_messages`), its state (`open`, `waiting_owner`, `resolved`, with the
decision as summed up) and how many more turns bots may start in it.

- *Which bots can use Channels.* New bots start with **Topics in Channels may wake it**
  (`bots.comms_wakes_enabled`) checked. This applies to the New bot page, `POST /api/bots`,
  `intelligence bot create` and approved create proposals, including pending ones. The owner can
  uncheck it under **Advanced** during creation, send `commsWakesEnabled: false`, or change it
  later in Settings or **Bots let in** beside the topics. Creation code sets this default. The
  database default stays `false` for older servers. Existing bots keep their setting through
  updates, archiving, restoration and undo. With it off, even the owner cannot wake the bot in a
  topic. Its prompt omits Channels and its Channels routes return 403.
- *Pause bot wakes* applies to the whole account (`bot_comms_settings.bot_comms_paused`, on
  initially and when there is no row). While paused, a bot's post is saved and wakes nobody.
  The owner can still wake bots that allow it. Only the signed-in owner can change either
  switch. Agent tokens and proposals that specify `commsWakesEnabled` on create or update
  receive 403.
- *Who a message wakes.* `@slug` wakes that bot, at most 4 in one message (400 past it). `@_slug` only
  tells it: it reads that in its next topic turn. `@owner`, or `--escalate`, puts the topic in the
  owner's Needs you. When the owner answers in the topic without mentioning a bot, the answer wakes
  each bot that asked a pending question once. If no question ends, the message wakes the bot that carries
  the topic (`owner_bot_id`), or else the last to have written there. An explicit `@slug` wakes only
  the bots the owner names. A topic that no bot carries is carried from then on by the first bot
  a post wakes there, in the order the post names them; the topic shows it, `--owner <slug>` names another, and one that wakes nobody stays without. A reaction is one emoji, never text (400), and wakes no one. A woken bot gets one turn (`bot_turns.kind = 'comms'`,
  background models), which reads the topic as it is when it starts, so a second message while it waits joins it; its
  final answer is posted to the topic, also after what it posted there itself (but not the same words twice), not to its chat, and never to the owner's phone.
  A bot's `comms post` that mentions one aloud in a sentence which itself says that no answer is needed, or FYI, is posted and wakes as
  any other, and its answer has a `warning` that `@_slug` tells without waking (`comms_loud.go`). Quoted text, code, and a
  sentence that also asks something, sets a condition or tells another bot silently get none.
- *A name in code marks wakes nobody.* In backticks or a code block, `@slug` and `@owner` are examples. When a bot's post
  names an active bot or the owner there and nowhere else, its answer says at once `This woke nobody` (`notice`, and on
  stderr of `comms post`; `This did not reach` when it woke others), and so does one line of Intelligence's in the topic.
- *One request, one job* (`internal/bot/one_request.go`). A bot that asks another for the same thing in a message and in a
  topic, in one turn and at most 2 minutes apart, wakes it once: the second joins the turn that the first woke, with a link.
  A message joins the topic's turn, which reads both, and whose answer goes to the topic and back to the bot that asked; a
  post joins the message's turn, and the topic says so, with a link to the message (`wakes` has `joined`, with the reason).
  The two are one request when the message names the topic (its title, of two words or more, or its id), or when the
  shorter has at least 4 telling words, 80% of them in the other and no number of its own; anything else is two requests and two turns.
  A turn that is starting or at work is told as soon as its agent can be; what never reached it (it ended first, or its
  topic was settled) gets a turn of its own, so nothing said is lost. A message sent `--urgent` always wakes its bot as before.
- *Limits, checked as the message is written.* A topic takes 12 turns started by bots' posts
  (`bot_turns_used` of `max_bot_turns`); past the last one it says so and whom it did not wake. That is no
  question: the account's primary bot is told, once (`turns_out_message_id`, `turns_out_told_at`; the scheduler,
  so one of two servers), and gives the topic 12 more turns (`comms turns`) or resolves it. The owner hears
  of it, in Needs you, only where no primary bot can be told: there is none, it is paused, or its Channels are off.
  Each refused wake looks again who that is, so a primary bot paused after it was told, or an owner's answer that
  gave no turns, leaves the topic with nobody only until then; neither is asked twice while the first still stands.
  The owner's next message makes room for 12 more too. A bot is woken by bots at most 20 times in any hour. The
  owner's own messages count toward neither. The topic's row and each bot's lock are held while they
  are counted, so posts at the same moment cannot pass a limit together, and a CHECK in the database
  stands behind it. Every refusal is a line in the topic and `wakes` in the API's answer.
- *A question stays the question.* `comms_topics.asking_message_ids` are the messages that ask the owner, oldest
  first, and `waiting_since` is the time of the oldest: Needs you and the topic's page show those, not the newest message.
  They end together when the owner writes in the topic or it is resolved. One ends by itself when the bot
  that asked takes it back (`comms withdraw <topic-id> --why <reason>`; the reason is posted), or a bot names the owner's own
  message that answered it (`comms settle <topic-id> --ref owner_message:<id>`): the server checks that the owner of this account wrote
  it, later than the question, and the topic shows it. With none left the topic is open again. Where several wait,
  `--question <message-id>` says which. A trigger (`comms_topics_asking`) keeps the columns true under a server that does not know them.
- *A question is one record* (`internal/bot/one_question.go`). What a bot asks the owner in a topic, with `@owner`, `--escalate`
  or `bot notify --reason decision`, is a decision in the main chat of that bot too (`bot_owner_posts.topic_id`,
  `topic_message_id`): one row of Needs you, one notice, and an answer in either place ends it in both. In the main chat
  it goes to the topic in the owner's words, wakes the bot that asked, and ends that question alone; what they write in the
  topic ends all that wait there. Dismissed, taken back, settled or resolved in one place, it is over in the other.
  It waits its turn behind the bot's open decision like any other (`more_waiting` counts it), and the phone is told as it is
  posted; one put with `@owner` that need not wait tells no phone, as before. An urgent one that waits is told of at once,
  its topic has its row until it is posted, and its one notice then stands for the post. A bot with one chat for all
  (`owner_main` off) has nowhere to post it: its record is `released`, and the topic has the row. The note that a
  topic is out of turns is no bot's question and has no record. Whatever ends a question locks the topic, then the bot, then
  the record. What closes a record with no topic held (its request was decided, its bot archived) leaves the topic's side to the
  scheduler (`endClosedQuestions`), and a trigger (`comms_topic_question_ended`) closes the record of a question that
  a server from before records ends in its topic. Topics that waited before this keep their own row until they are answered.
- *A question is asked once* (`internal/bot/question_joins.go`). A bot that puts a decision to the owner (`bot notify --reason
  decision`, `@owner`, `--escalate`) while they are asked something already, or within 24 hours of an answer, gets that
  list back instead (422; the id, bot, words and answer of each, at most 20), once a turn (`bot_turns.decision_sent_back_at`), and nothing was asked. It
  joins one that asks the same, `bot notify --join <id>`, or sends its own again with `--new`; a second try is asked without it too.
  Whether two questions are the same is the bot's to say: the server compares no meanings. It refuses only the
  same words from the same bot (409): while they wait, and for a day after the answer unless `--new` says so. A join
  (`bot_owner_post_joins`) of an answered question gives the answer at once. One of an open question is told by the scheduler what became of it,
  each in a transaction of its own, once (`told_at`): in the topic it joined from, with the owner's message as a checked
  reference, or else in its thread, and that wakes the bot. A dismissed or withdrawn question is told of too. A released record
  is open while its topic waits for it, whatever its `closed_at`. A bot on `paseo` sees and joins every question of the account. A
  `container` bot has only its own and, let into Channels, those asked in topics; another bot's chat answers 403. Urgent and emergency
  decisions are never sent back or refused. Nor is a decision about
  a request, and a goal, whose question is its checkpoint's, joins none.
- *A decision has its kind* (`internal/bot/question_kinds.go`). What a bot puts to the owner names why only they can decide it, `--kind`:
  `money`, `message` (to a person), `new_access` or `cannot_be_undone` (`bot_owner_posts.decision_kind`). Without one of the four it is sent
  back (422) with "decide, do it, say what you did", in the same refusal, once a turn, as the list of what may be joined; a second
  try is asked, and its kind is `none`. Both the refusal and the prompt say that a bot's own files come first: one told to ask still asks. The server reads no kind out of the words. A decision about a request has that one's kind: a
  permission's is `new_access`, a proposal's what its filer said the owner is needed for (`owner_need`), and `request` for any other
  and for a sign-off. It is never sent back for its kind, nor is what is urgent or an emergency. A goal's question (`needs_input`) has no kind, and a question in a final answer is not looked at. A decision of a
  bot with one chat for all, outside a topic, is no post, so its kind is asked for but kept nowhere.
- *A question is settled by the owner's words* (`internal/bot/question_settle.go`). When the owner answers an open question somewhere
  else, any bot of the account that may see it closes it with their message: `bot notify --settle <id> --ref owner_message:<id>`
  (`m<id>` for one in a topic), or `comms settle` for a topic's. The server looks the message up: the owner of this account wrote
  it (never a bot, an agent or Intelligence), later than the question, else 409 and nothing changes. Every copy then closes: the post
  (`settled_message_id` or `answer_topic_message_id`, and `settled_turn_id`, which settled it), the topic's question, its notice and its row in
  Needs you. What asked and what joined get the owner's words, and a goal that waited goes on with them. A decision about a request
  is settled by the request's own buttons only (409). A `container` bot settles what it may join, with a message of its own chat or a topic (403).
- *What counts as the owner's word.* Nothing a bot writes does. A message can carry references
  (`owner_message:<id>`, `run:<id>`, `proposal:<id>`, `page:<slug>/pages/<file>.md`), and the server
  checks each one as it is read (the view `comms_message_refs`). A verified `owner_message` shows the
  original text from the account owner's messages. If an agent drafted it and the owner approved
  [the proposal](workflows.md#proposed-workflow-mutations), the reference says so.
  A `container` bot can cite only its own chats. In the prompt every line of a topic is quoted under who really wrote it, and titles
  and page paths (letters, digits, `.`, `_`, `-` and `/` only) stand in quotation marks. Once a topic is resolved a bot
  cannot resolve it again (409); the owner can change its decision, and the topic says so. A topic
  approves nothing: runs, proposals and permissions are decided where they always were.
- *Other bots' pages.* `intelligence bot page read <slug> <pages/file.md>` reads a page of another
  bot of the account from Postgres, with no turn of that bot. Only `pages/*.md`; its memory, soul,
  user file, skills, state and daily notes are refused (403), and another account's bot is 404. It is
  for bots that are let in. The Channels switch controls the page command. SQL can read
  `bot_files` across the account independently of that switch.
- *Never in the way of the bot's own work.* A topic's turn is a lane of its own (`lane_id` is the
  topic's id), in a folder or container of its own, and hangs on a hidden thread
  (`bot_threads.topic_id`). It starts after everything else that is due (but a reflection), and only when it leaves the
  bot's chat and routines the place they would have without it; it counts for none of `max_turns`,
  and the bot's own turns never wait for it, one at a time or not. A bot runs one topic turn at a time. A
  host whose client is older than lanes cannot give it a folder, so its bots' topic turns wait there.
- *Beside the main chat* (`internal/bot/comms_owner.go`; The main chat, above). A topic's turn is background work. It never has the
  main chat's place and is ranked after everything else (`hasPlace`, `turnRank`), and it waits while either
  side of the bot has work due. One question is one row of Needs you and at most
  one notice: a topic's turn that runs `bot notify --reason decision` asks in its topic, and that question's record is the post;
  a turn that has put a topic in front of the owner cannot post the same decision, nor one with a decision
  open escalate (409, naming the other); and a goal asks with its checkpoint. `asked` and `urgent` from a topic
  are posts in the main chat, with a link to the topic, and the owner's reply to one goes to the topic in
  their own words and wakes the bot that posted it. A plain message in the main chat
  answers no topic by itself. What the owner asked for travels along: a turn woken by a bot's post carries that
  bot's `asked_message_id`, and so does the turn that their answer to a waiting topic wakes, so the
  outcome comes back to the main chat of the bot they asked, once (a topic's second `asked` post for it is 409).
  While such a topic waits on the owner the work counts as open, and nobody is told that it ended in silence.
- *When it cannot start, or fails.* A topic's turn that waits its turn is only queued. One whose host
  cannot start it is tried again as any other, and past 10 minutes the alert (Execution, above) names
  the topic and links to it. One that ran and failed says so in its topic.
- *A finished topic gets closed by its bot* (`internal/bot/comms_idle.go`). Once in each of the owner's days, a bot
  that is let in is shown its own quiet topics: open ones it opened or carries, with no message for 24 hours, and no bot's turn
  waiting or running there. Topics waiting on the owner or on the answer to a question they joined
  stay off the list. The quiet topics stand at the end of the
  prompt of a turn it has anyway (none is started for them; never a reflection, nor a proposal's decision, which has a deadline):
  title, how long silent, the last thing said, and the command that resolves it, 5 at most, oldest first, with how
  many more there are. The server closes no topic. `bot_turns.idle_topic_ids` says which turn was shown which; a turn that failed
  or never started does not count, so the next one is shown them.
- *Going back.* An older server knows nothing of `kind = 'comms'`. So a queued topic turn is kept with
  `start_retry_at` in the year 9999 (a trigger; the real time is `topic_due_at`), which the older
  server takes for a turn that is not due: it leaves it alone, and the bot's chat and routines go on.
  A topic turn at work during the change ends as usual, its answer kept on its hidden thread. Keep
  the migration: it only adds. To stop Channels with no deploy, pause it, and turn off the bots.

`/bots/channels` is its page (`/bots/channels/<channel>/<topic id>` for one topic), beside **Bots** and
**Needs you** at the top of the list; `GET /api/comms/stream` keeps it live. A topic that waits on the
owner is a row of Needs you (`needs_you.kind` `topic`, `link` its page) only for the questions that no post has the row of
(*A question is one record*, above), and leaves it when the owner
writes there, it is resolved, or its questions are withdrawn or settled. With SQL: `comms_topic_status`
(each topic with its newest message, unread count, and the bots waiting or at work in it),
`comms_channel_status`, `comms_messages`, `comms_message_refs`, `comms_reactions`, `comms_reads`. From a
turn, `intelligence bot comms channels|topics|read|post|react|resolve|withdraw|settle|turns` (Who may change what, above, has
the routes). For `comms post`, `intelligence bot propose post` and `intelligence bot reply`, `--text`
can start with a mention. The CLI reads `@<file>` only when a file has that whole name.

**Agent sessions** (`internal/workflow/bot_agent_sessions.go`, `internal/web/bot_agent_sessions.go`).
A bot manages workflow runs itself with an agent session: an agent approval token (Agent approval
tokens, above) that belongs to the bot, not to an agent on a host, so its turns approve
sign-offs, deny what runs asked, answer asks, send input and launch runs within what the owner
grants, across turns, with no token to keep:

- **Asking.** A running turn asks with `intelligence bot session request --actions
  approve,deny,input[,launch] (--workflow <id>... | --scope all | --repo <r> | --run <id>) [--ttl 7d]
  --reason <why>` (`POST /api/bot-turns/{id}/agent-session` `{"op": "request", ...}`, the agent
  token request's fields). The server takes the bot from the turn, records the request with
  `bot_id` and `requested_agent_id` `bot:<slug>`, and answers its approval link
  (`/agent-tokens#token-<id>`), which the bot sends the owner. No claim secret is handed out. A bot
  asks again only once its request is decided or ended (409 naming the one waiting), and never for
  `create` (400): its session manages runs.
- **Deciding.** The owner decides it as any agent's request: on **Agent tokens**, where it reads
  "<name> wants to ..." and "bot, <slug>", or inline with `show_agent_token`, whose card says "Asked by bot ...".
  Approving it makes it live at once (`claimed_at` set, its hash of a token no one keeps): no one
  ever claims or sees it (a claim is 403), and no bearer token for it exists. Approving a bot's new
  session revokes its earlier live one; approving with `create` is refused; an archived bot's is
  refused (409).
- **Using it.** Only the bot's own running turns use it: `intelligence bot runs
  approve|deny|reply|input|escalate --run <id or prefix> [--text|--why ...]`, `intelligence bot runs cancel` (see [Dropped runs](hosts-and-scheduling.md#dropped-runs)), `intelligence bot runs raise-cap
  --run <id or prefix> --text 150M` (a V2 run of its own at its token cap goes on) and `intelligence bot runs launch
  --workflow <id> --input ... [--repo <r>] [--after <run>]... [--separate-job]`, plus `intelligence bot proposals
  approve|reject|edit|withdraw --proposal <id or prefix> [--why ...]` (the bot-turn routes above, the agent token routes'
  own handlers and checks: scope, actions, launch repositories, sign-off rules, proposal self-approval
  and privileged-proposal guards, rate limits, `Idempotency-Key`). The server finds the bot from the turn and the session from the bot; the
  caller names neither. The run page and the orchestrator name the agent as `bot:<slug>`, each use
  is in `agent_approval_token_uses` with `bot_turn_id`, and a launched run's
  `workflow_runs.agent_token_id` is the session. Without a live session the routes answer 401.
  `intelligence bot session status` says what it allows and until when.
- **Repository setup.** Ask a bot to set up `github.com/example/demo`. It launches
  [Set up a repository](workflows.md#set-up-a-repository) with
  `intelligence bot runs launch --workflow <id> --repo github.com/example/demo --input ...`
  and replies with the run link. If its agent session cannot launch that workflow for the
  repository, it proposes a run with `intelligence workflow propose` for the owner to approve.
- **Its own proposals.** `intelligence workflow propose <file>|-` in a turn files with the session: a run that `launch` or
  `proposal-auto-approve` covers starts at once, and a workflow change that `proposal-auto-approve-privileged` covers is made,
  with no other bot to approve it (Agent approval tokens: Pre-approved proposals).
- **Lining runs up.** `intelligence bot runs launch ... --after <run id or prefix>` (again for each
  more run) `[--after-condition on_success|on_any_finish]` makes a run that starts by itself after
  others, so a bot launches a chain in one turn and ends it: it neither waits in a turn nor wakes up to
  start the next. It is `dependsOn` and `dependencyCondition` of the launch route, and the same
  dependencies as any run's (Dependencies, above). The answer (`status`, `dependsOn` with each run's
  `title`, `status`, `condition` and `state`, and `message`, which the command prints) says what the run
  waits for, as its page does. The session must cover the run it launches, and all its checks are made at
  launch, its launch repositories included; a run that waits then starts as a queued one does, also
  when the session has ended since. It waits for at most 50 runs of the bot's own
  account. A V1 (`paseo`) bot may name any of them. A V2 (`container`) bot may name only runs
  it owns or its live session's scope covers (`KnownRuns`). Any other run answers as one
  that does not exist (404), and counts for no prefix. Refused with 409, and no run made: a launch
  after a run that already failed or was canceled, under `on_success`; one after a run that is itself
  `dependency_blocked`, under either condition, since that one ends only when someone starts or cancels it; and an
  idempotency key used again with other dependencies (the same launch again still answers its run). A new run cannot make a cycle: nothing waits for it yet.
  When the run before it does not succeed, the run is `dependency_blocked` for good, and its bot is
  told once, in the thread that launched it (`tellBotBlockedTx`, in the transaction that blocks it), why, that it can launch the work anew or cancel the run, and
  that runs lined up after it keep waiting until it is started or canceled; the owner is alerted as for any blocked run.
- **One retry, one workflow start or one skill edit.** `intelligence bot runs action --workflow <id> --input @<file>` instead of a
  launch, and instead of doing it in the turn: [Fixed actions](workflows.md#fixed-actions).
- **One job for one request** (`internal/workflow/one_job.go`). A launch answers with what the bot launched and gave
  input to in the last 30 minutes and which other turns of it are at work. When another turn of the bot launched, gave input or
  is at work on the same request (the same turn of another bot sent both, or both work for or were shown the same message), it is a 409
  that names it, and no run starts, unless the launch says `--separate-job` (`"separateJob": true`). A turn launches as many
  runs as it likes: its own earlier ones are only told. An
  `Idempotency-Key` that was used is answered with its run before any of that, and a turn that nobody asked for, such as a
  routine's, is never held back.
- **Reading runs.** Both runtimes can query `workflow_runs` with `intelligence sql`. A Paseo
  turn uses its host's key and a container turn uses its agent socket. Acting on runs still
  requires the bot's approved agent session.
- **Bot-owned runs** (`internal/workflow/run_owner.go`). When a bot starts or proposes a run,
  `workflow_runs.owner_bot_id` and `owner_bot_slug` record the bot (NULL/empty for runs owned by
  Zach; existing runs are not backfilled). While a bot-owned run waits on an ask or sign-off,
  `activity_waiting_on` names the bot's display name and the run stays out of Zach's Needs you
  list, waiting-on-you counts, and ask or sign-off notifications, though Zach can still view and
  answer it on the run page. Asks with `--blocked-by credential`, `money`, `destructive`, or
  `security`, asks requesting secrets, and asks the bot explicitly escalates (`intelligence bot
  runs escalate`) still go to Zach, and the first two kinds refuse the bot's own answer (409). The bot can show Zach such a
  question as a card in its chat with `show_signoff` ([Answering a run's question](workflows.md#inline-review-cards-in-mcp-apps-hosts)).
  As a safety fallback so no run is ever lost, a bot-owned run
  returns to Zach's Needs you list (saying which bot has not answered) if it has waited more than
  12 hours, or if its bot is deleted, paused, or has no active session that can answer the run.
  The `workflow_run_wait_status` view says for every run who it waits on now (`waiting_on`), whether
  that is Zach (`needs_owner`), and why a bot's run came back to them (`fallback_reason`,
  `fallback_notice`); the stall watchdog's sweep keeps the stored `activity_waiting_on` in step.
  `workflow_runs_in_flight` puts that beside the run's state and the run at the head of its wait.
- **Runs wake their bot** (`internal/bot/run_wakes.go`). A bot needs no routine that polls its runs:
  Intelligence wakes it when a run it owns (`owner_bot_id`) asks something or is at a sign-off that waits on
  the bot, stalls, or ends (`succeeded`, `failed`, `canceled`). The message names each run, its status and
  step, and quotes the ask, the error or the reason it was canceled for.
  - *Once each.* Every such change is a row of `bot_run_wakes`, keyed by the run and the ask or stall event
    (`workflow_run_events.id`) or the time it ended. A new ask or another stall wakes the bot again; the same
    ask parked later, a new `updated_at` or a restart of the server does not. The row and the message are
    written in one transaction, under the bot's lock.
  - *Only what is the bot's.* `workflow_run_waits` decides: not an ask that waits on the owner (escalated, for
    them alone, no session that can answer it, 12 hours old), nor an approved run held for another, nor a queued
    or running one. An ask that was answered before the wake is left out. An ask that comes to the bot later
    (it gets a session) wakes it then. A paused or archived bot is not woken; ends count for 6 hours.
  - *Together.* It waits until the bot's runs were quiet for 15 seconds, at most a minute, and tells of all
    their changes in one turn. If a turn of that thread is at work, it hears them as a follow-up.
  - *Never in the main chat.* With `owner_main` they go to the background, otherwise to a thread of their
    own, "Workflow runs". The owner gets no notice of it.
  - *Not twice.* The end of a run that the bot started for something the owner asked is told as the outcome of
    that (`bot_run_outcomes`) and not here, while that request is open; its asks and stalls are told here, and so
    is its end once the request has closed or the owner stopped the turn that started it. A run that the owner canceled is told as an outcome only with `owner_main`.
    Each looks at the other's table, so turning the switch on or off tells nothing again. An outcome has a turn of its
    own, whose answer goes to the owner: when it comes at the same time as an ask of another run, that is two turns.

  ```sql
  SELECT told_at, run_id, kind, run_status, message_id FROM bot_run_wakes ORDER BY told_at DESC LIMIT 20;
  ```
  A V2 run that used up its token cap (`waiting_budget`) wakes it too, once for each cap, with what it used and how to raise the
  cap (`bot runs raise-cap`). The owner's devices then hear nothing of it, unless the bot is paused or archived.
- **An agent's runs.** A run that an agent started with its agent approval token
  (`workflow_runs.agent_token_id`) asks that agent first: while the token is live and lets it answer
  (`input`, or `approve` at a sign-off, in its scope), the run neither alerts Zach nor is in their
  Needs you list until its ask is 30 minutes old. Then, or as soon as the token can no longer answer,
  it alerts them once (`ask_alerted_at`) and is listed. What only Zach can give goes to them at once,
  as for a bot's runs, and a failure alerts as ever. `workflow_run_waits(as_of)` is the one rule for
  every run, which the view above and the server both read.
- **Ending.** It ends when it expires, when the owner revokes it on Agent tokens, when the bot
  gives it up (`intelligence bot session revoke`, which also withdraws a waiting request), or when
  the bot is archived (its live session revoked and a waiting request denied in the same
  transaction).
- **Trust.** In a V2 container turn the routes take the container's run token, as the turn's
  other routes do. In V1 a turn's routes take the host's key for a turn that host is running, so
  another agent on that host, holding the same key and the turn's id, could use the bot's session
  while the turn runs: the same trust as an agent approval token saved on that host. The bot prompt
  (`internal/bot/prompt.go`) tells every bot how to ask for, check and use it.

For example, each live bot and its queue: `SELECT slug, status, queued_turns, active_turn_status,
active_routines FROM bot_status WHERE deleted_at IS NULL ORDER BY slug`.

### PDW's review app

With `PDW_REVIEW_ORIGIN` set (`docs/configuration-and-deploy.md`), a PDW request that a bot's message
links to shows under it as PDW's own review app (`ui://pdw/mutation-review`), where the owner approves,
edits and rejects it. Unset, there is the link and nothing else.

- **Who.** Only the account `PDW_INTELLIGENCE_ACCOUNT` names, after a sign-in to PDW in that browser.
  Another account sees the link.
- **What makes a card** (`withPDWLinks` in `internal/web/pdw_review.go`, on each read, so nothing is
  stored). A link in a bot's message, background posts and Channels included, whoever filed the request, or
  a request the message's turn proposed. Not a link in talk between bots, which stays folded in a chat. It
  must be a link as the chat shows it, so not one in code or in the server's own lines (plain text), to exactly
  PDW's origin and `/mutation-review/requests/{id}`. A request has one card in a message. A link's card leaves the message its
  quick replies.
- **The sign-in** is to PDW itself, returns to `/app-signin/pdw`, and is kept in the browser.
  `ts/lib/pdw_session.ts` and its tests have the rest.
- **Asking PDW.** The browser asks PDW itself; this server relays nothing. What PDW answers about a request
  goes only to the frame of that request's card.
- **The frame.** `GET /api/bots/mcp/resource` answers an empty document with its own policy, and the page
  posts it the app's HTML, which it read from PDW. A `srcdoc` or `blob:` frame would inherit the page's
  policy, and the app is one inline script. The frame has `sandbox="allow-scripts allow-forms"`, so this
  origin's storage is closed to it; it may frame PDW and connect to nothing.
- **Trouble.** Signed out, or when the app does not load (PDW is away), a card is the link and one button.
  Signed out, it waits for the owner to sign in. Signed in, it tries again every 30 seconds and when the
  network is back, while the page is visible.

**The page policy.** While the setting is on, every answer has one strict policy (`strictPolicy`): scripts
from this origin's own files only, connections to this origin, PDW and dictation's stream, frames of this
origin and the Outliner. These have one of their own:

| What | Its policy |
|---|---|
| Review panels (`/embed/...`) | as before: this origin's scripts, no inline script, framed by any app |
| `/api/bots/mcp/resource` (both apps) | inline scripts, in an opaque origin, connecting to nothing |
| `/app-signin/pdw`, `/settings` | the strict one, framed by nobody |
| The proxy's own "Intelligence is restarting" page (`deploy/proxy/haproxy.cfg`) | none: the app is not there to give it one. It is fixed text, with no script and nothing from a request |

- **Adding a page or a script:** no inline script, handler or `eval`, and no `blob:` script.
  `TestTemplatesHaveNoExecutableInlineScripts` and `TestStrictPagesBrowser` (every page in Chromium) fail otherwise.
  Set `INTELLIGENCE_TEST_STRICT_PAGES=1` to run any browser test with the policy on.
- **No frame of this origin has `allow-same-origin`** (`TestNoFrameOfThisOriginHasAllowSameOrigin`).
  The Outliner's has it, on its own origin.
- Inline styles stay allowed: they are in many pages, and run nothing.
