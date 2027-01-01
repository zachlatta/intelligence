# Hosts, Capacity, Pool Scheduler, and Recovery

> Split from the root `README.md`. Update this file (not `README.md`) when changing
> hosts, archiving, streams, host resources/capacity, pool scheduling, eBPF probe,
> Paseo integration, permission/login recovery, silent hosts, failed run alerts, or self-update.

### Hosts that come and go

A laptop sleeps, closes its lid and leaves the network. Mark such a host as one that comes and
goes (`hosts.intermittent`) with **Comes and goes** on the account page, with
`intelligence hosts intermittent <host> on` (or `off`) on any enrolled host, or with
`POST /api/hosts/{host}/intermittent` and `{"intermittent": true}` (or `false`). The route takes a
signed-in browser session or, for unattended agents, any of the account's host keys as
`Authorization: Bearer <key>` (what the CLI sends); a key reaches only its own account's hosts. It
answers 204; 404 for a host outside the account; 401 with no session and no valid host key.
`host_status` adds `intermittent`, `online_since` (when the host's current run of being online
began: a stream that takes over a host still online keeps it), `available`, `availability`,
`ephemeral` and `draining`, computed by the SQL function `host_availability(host, at)`:

- `archived`: an old host put away (`hosts.archived_at` set; Archived hosts, below). It overrides
  every other state, `draining` included; `available` is `false`.
- `draining`: a host with `hosts.draining = true` (overrides `available`, `returning`, `away` and
  `offline`; `available` is `false` and the workflow queue and start retries refuse new work while
  existing runs finish).
- `available`: an ordinary host while it is `online`, as before; an intermittent host once it has
  been online for a minute and has sent a resource minute (`host_minutes`) in the last three.
- `returning`: an intermittent host that is online but has only just come back (a dark wake lasts
  seconds) or has stopped measuring itself.
- `away`: an intermittent host with no live stream (asleep or offline); `offline` for any other.

`host_current` carries the same (`available`, `availability`, `intermittent`), so workflows read
whether a host can take work now through `/api/sql`. The machines page, the account page and the
task composer show an intermittent host
as available, returning or away, and offer it only while available. Nothing is done by hand when
it comes back: it is available again once it has been up a minute and reports.

While an intermittent host is not available, no new work goes to it: its queued runs wait, saying
why (`queue_reason`), and so do immediate-priority runs; **Start now** answers 409; proposal answers prefer any available host. Work already on it is paused, not
failed: running runs keep their status and their page says they carry on when the host is back; a
start retry waits, unspent, however long the host is away (an ordinary host offline past
`ReconnectWaitLimit` still fails a run that has started no agent, and past `RetryWaitLimit` one
that has), and is due afresh when the host returns; the queue starts
in order once the host is available; and the host raises no silent-host alert.

After `next`, `skip` or `back`, the orchestrator starts the returned step immediately. It
launches workers with `paseo run --no-wait` so it can inspect each one and enforce the step's
model, workspace and review rules. To give the same worker another task, use
`paseo send --no-wait <id> "<message>"`. After every launch or reassignment call Paseo's
idempotent `subscribe_agent` with that worker ID to create or confirm the subscription.
An already settled worker needs attention now. For active workers the orchestrator can end
its turn. Paseo keeps the subscriptions across turns and daemon restarts, and sends the
worker's outcome or request for attention. A new message can arrive first. Check the current
step, worker and actual results before acting on a notification or repeating an action.
The same rule applies to saved definitions, including ones with older polling instructions.
An ordinary `ask` still ends the turn until a reply arrives. An ask ahead keeps work going.

A worker wait keeps the run running. Never mark it `--paused`. If a subscription is
unavailable, use one `paseo wait <id>` without a timeout. Claude Code's background Bash
and Antigravity's background commands can notify on completion. Codex should keep that
fallback command in the foreground. A shell wait can disappear on interruption or restart.
The watchdog below recovers a missed wake independently of Paseo's notifications. The
[container watchdog](runtime-and-security.md) covers V2 runs.

**Ask early for what only Zach can give.** Every step's rules (`EarlyAskRule`, passed to every
worker) say: when a worker finds that this or a later step needs something only Zach can give (a
token, a login, access, a paid account), it reports it at once, not in a landing plan, and the
orchestrator asks him right away with
`intelligence workflow ask --run <id> --for-step <later step id> --note <file>` (with `--secret`
when it is a secret), sends the worker back to work and keeps the rest of the work and the gates
going; it does not wait for the landing step. A run on 2026-12-06 found a missing registry
login two minutes in and asked at landing, two hours later. An ask ahead is an `ask` event at the
current step with `to_step` set to the step that needs it; it is open until a `reply` event
follows it, and that is read from the events, not the note. Zach is notified as for any ask, and the
run page shows the question, its password fields and a reply box, but the run stays `running`
with the question in `workflow_runs.note`: no agent is parked and every move works. Every move
(the orchestrator's or an automatic sign-off's) and a model-quota resume keep the question in the
note. His reply or stored secrets reach the orchestrator as a message whenever he gives them, while
the run is running, stalled or waiting on model quota or the gateway (an answer does not end those
waits). If the run reaches that step with the ask still open, whoever moved it there, it waits
there (`waiting`, agents parked) like any ask. He was notified when it was asked, and is not again: one
ask alerts once (`notices.dedupe_key`, `ask:<its event>`). One ask ahead is open at a
time; a plain `ask` made while one is open carries its question and its secret fields, and
Intelligence resolving that plain ask by itself (model quota) leaves the ask ahead open. Answers
stay Zach's: an ask ahead is for what he must provide, never a decision an agent takes for him, and
it is refused on a sign-off step.

A server watchdog checks up to 100 running or quota-recovering runs each minute, oldest checked first,
except those on their way home from a burst devbox ([Moving a run off a burst
devbox](architecture.md#moving-a-run-off-a-burst-devbox)). For an unchanged eligible idle snapshot,
attempts are due at two and ten minutes and the run becomes **Stalled** at twelve minutes, measured from
`idle_since`. These are idle-window thresholds, not deadlines measured from the first detection of a
stuck run.

A continuation normally wakes the orchestrator and changes its reported activity. Once it
becomes idle again, the next observation starts a new idle window. The remaining second attempt
then needs ten unchanged idle minutes; after that attempt wakes it again, marking it stalled
needs twelve unchanged idle minutes. There are still at most two attempts per lifecycle
transition. For example, brief wakeups can produce attempts at minutes 2 and 13, then a stall at
minute 26. The minute worker and host reporting can add their normal scheduling delay.

The watchdog checks the same workspace, recorded workers and descendants as host admission,
including workers whose parent link is missing after a reconnect. The host reports the number
of active background jobs and awaited agents as `agents.waiting_on`. It uses Paseo's
`waitingOn`, falling back to `backgroundWork.runningCount` or, on older daemons, `backgroundWork.count`.
An idle turn with work outstanding still holds its place and prevents automatic recovery.
When the last work disappears, the idle window starts afresh. Active workers and permission
blocks also prevent automatic recovery. Worker or
agent snapshot changes and stale/offline hosts reset the idle window; pending commands pause
reconciliation until they clear. Ordinary idle recovery keeps the existing agent and every gate. Hosts send
a full snapshot every 30 seconds; the watchdog requires a heartbeat and a report received within
the last minute. Older host clients must update before their idle runs can be recovered.
The same schedule applies when Paseo reports the orchestrator as `closed` or `error`. A failed
wake-up of a parked orchestrator takes precedence (next). A missing orchestrator needs that
failed wake-up for recovery. An agent waiting for a working login leaves recovery to the login worker.

An ask parks the orchestrator: its host archives it, so it is missing from the host's reports. If
the message that wakes it (a reply, leaving the queue, more input, a model available again) fails or
expires, the watchdog sends the wake-up once more after two minutes, any lost input first, as a
continuation that also unparks the sub-agents parked with it. If that fails too, the run becomes
**Stalled** two minutes later. It sends nothing when a later message arrived, when the agent's
transcript or its host shows it got the message all the same, when the run has moved since, when
the host is a burst devbox being torn down (it wakes no idle orchestrator there either), when the
run is on its way home from one, or in any of the cases above that prevent recovery. Messages that
wait for the failed one are failed with it, so that what they carry goes along with the retry.

**Repeated provider exhaustion on Paseo.** For Antigravity's Claude/GPT pool the watchdog
checks for two recent failed turns separated by a successful Intelligence continuation.
The exact terminal warnings must agree with gateway refusals and fresh exhausted usage.
The change from `running` to **Stalled** records the reason in `error` and writes
one `stalled` event. Later phase changes write `model_wait`, except that entering
`held` writes one more `stalled` event to wake the owning bot. Read
`workflow_runs.orchestrator_recovery` for the phase and command. Input and replies
queue during this wait. If the run gave up its place on the host, it stays stalled
until the host has room. The watchdog rechecks safety before waking it. A transcript
message during recovery returns 409. Use **Additional input** on the run instead.

An explicit model stays pinned. Once both quota windows are freshly above reserve, the
original eligible session can continue with its own context, including completed and
failed tools. It must still be live and idle on the connected host, with no active
workers, outstanding permissions, unfinished tools or pending commands.
After a newer turn in the same idle session, use **Resume** once fresh readings confirm
quota is back, tools and workers have finished and no permissions or commands are pending.

For a group, within ten minutes of confirmed exhaustion the watchdog can archive the
idle original once. Any current-step tool blocks a switch except the one successful,
standalone `workflow next` call matching the step event, command and result within two
seconds. Archival and promptless creation each get ten minutes for a subsequent host
report and safety checks. Only after confirming archival can the watchdog create a
dormant agent on an eligible alternative in the same workspace. It verifies eligibility
again before binding and prompting that agent at the saved step. Host-key requests
to move the run, suggest models, record answers or record live checks then require
the new agent's identity. Only that agent and its live descendants can fetch run secrets.

After a day waiting, another exhaustion, a failed command or a handoff timeout, the
phase becomes `held`. Inspect the command result, sessions and external outcomes,
then use **Resume**. It rechecks safety and can finish a confirmed handoff without
repeating the last command. If the original has quota again, archive any unused
replacement and restore the original session in Paseo without prompting it. Wait for
a fresh idle report before Resume. If a sent command expired, first verify its late
result or wait for a Paseo daemon restart and a new report. After a transcript resync,
Resume can recognize the same final turn and timestamp. If the session or outcomes
cannot be verified, keep the run held and investigate before continuing. A run moved off
its devbox leaves its recovery behind: it starts at the same step on its home host with
a fresh orchestrator and the replies and messages that were waiting.

`workflow_runs.idle_since`, `idle_observation`, `stall_checked_at`, status and error, and
`workflow_run_continuations` (event, attempt, command and creation time) expose recovery through SQL.

Zach's replies and later input reach the orchestrator as messages, which fail while its host's
Paseo daemon is down. Use **Additional input** on a queued, starting, running or stalled run's page
to send a follow-up to its orchestrator (inputs sent before the orchestrator starts are recorded and
delivered in order once it starts). Outside quota recovery, a follow-up resumes a stalled run at its current step.
A waiting run shows the reply box. The note and delivery status appear under **What happened**.
`workflow_run_input_deliveries` links each `reply`, `message` or `input` event to every message that
carried it (`original`, `redelivery`, or `ask`), and the `started` event of an email follow-up whose
first prompt may not have arrived to those that carried that prompt. Messages kept while a run waits
go out in the one prompt that wakes it, linked to one event for all of it: the reply's, or else a message's. The view
`workflow_run_inputs` shows whether each was delivered, is pending, or has been retried. An input
whose every carrier failed or expired goes
again verbatim at the head of the next message to the orchestrator: a continuation, Resume, or
more input. A reply is marked as the answer to the open ask. An `ask` made while a reply is
undelivered does not reach Zach: the move answers with the reply instead, and the run keeps running.
Run row locks and the unique `(run_id, event_id, attempt)` key coordinate server instances.
Each continuation attempt and the stalled transition write an event and update `updated_at`, so
both appear in What happened. Finished-turn attention is not a permission block; only a current
`permission` attention reason or an open pending/error/stuck permission audit prevents recovery.
Queued runs and startup retries are excluded before scanning and again under the run lock.
An idle run that declared a pause gets no continuation, even after Paseo unloads its
orchestrator as `closed`. The watchdog still retries a failed wake, recovers an orchestrator
in error and wakes a run that missed the end of its wait. If the pause released capacity,
that wake and a manual Resume go through admission (The run queue). Neither spends a startup
retry. Each run reconciles in its own transaction, and failures are reported together so one
bad run cannot roll back healthy recoveries. The minute worker lives beside `RunStartRetries`
and stops with the server.
`workflow_run_latest_transition` is a security-invoker view of the latest lifecycle event;
label edits and message events do not create a new recovery epoch. Agent activity still resets
the idle grace period. Runs without a lifecycle event are skipped until a transition provides
the epoch needed to deduplicate recovery attempts.
Attempts survive server restarts. Continuations expire after one minute; progress, asking,
cancellation or completion invalidates them before delivery. An already delivered message cannot
be recalled. The agent must check prior outcomes before repeating work.

For an ordinary idle stall, accepted run replies and forwarded
thread messages clear the stalled reason, record a resume event and start a fresh recovery
generation before sending the input to the existing orchestrator. An authenticated valid move
also clears it in the same transaction, then applies normally; invalid moves roll everything
back. This includes a new ask, completion or failure, whose normal resulting status still applies.
These paths neither send an extra continuation nor create an agent. Direct agent conversations
can carry on and clear the run's marker with their next valid move; they do not require a web-only
unlock. A running run's label edits and messages still do not reset its recovery budget.

**Resume** on the runs list or run page calls `POST /api/workflow-runs/{id}/resume` with `{}`.
For an ordinary stall it starts a new recovery generation at the same step on the same
orchestrator, reported as `idle`, `closed` or `error`, or wakes a parked one whose wake-up
failed. During quota recovery it can continue the original session or finish a handoff
the watchdog started, as described above. Resume requires a fresh online host without
active workers, permission blocks, pending commands or agents waiting for a working login.
It never approves tools. It returns 204 on success, 409 when unsafe or not stalled, and
404 outside the account.

**Retry** on a failed run's page calls `POST /api/workflow-runs/{id}/retry` with `{}` (or
`{"withoutEnvironment": true}` for a V2 run: Repository environments (V2), A bad file on the base branch). It starts a
new run of the same workflow, on its latest version, with the same input, and opens it. The new
run's `workflow_runs.retried_from_run_id` names the failed run, both timelines record the link
(`retried`, `retry_of`), and a failed run that expected an answer is settled as steered to the new
run (`workflow_run_answer_resolutions`), so the new run's answer counts for it. A run can be retried
once: the button is gone, and the route answers 409, once a retry exists; also 409 for a run that is
not failed or whose workflow was deleted. When a workflow gets a new version (an edit, a restore or
an approved proposal), its runs that failed to start in the last 24 hours
(`workflow.AutoRetryWindow`: no orchestrator, an older version, not yet retried, no checked answer
or answer resolution) are retried the same way in that transaction, the event reading
“Automatically retried”. A retry the queue or a disabled provider refuses is logged and skipped,
never blocking the save.

### Archived hosts

An old host that no longer runs anything (retired, replaced or reinstalled under another name)
can be archived: **Archive** on its Host monitoring card or on the account page,
`intelligence hosts archive <host>` (and `unarchive <host>`) on any enrolled host, or
`POST /api/hosts/{host}/archived` with `{"archived": true}` (or `false`), which takes a browser
session or any of the account's host keys as `Authorization: Bearer <key>`, as the intermittent
route does. It answers 204; 404 for a host outside the account or one that has never reported; 409,
saying how many, for a host with active runs (`queued`, `finding_project`, `starting`, `running`,
`waiting` or `stalled`: archiving would hide the host they wait on). Unarchiving is never refused,
and archiving an archived host again keeps when it was first archived.

An archived host keeps its key, its row and everything it reported: past runs, transcripts and
resource history stay readable. `hosts.archived_at` says since when; `host_status` adds `archived`
and `archived_at`, and its `availability` is `archived` (so `host_current` and `available` say it takes no work). Host monitoring leaves it out of the charts and lists it under
**Archived hosts** at the end of the page, with when it was archived, when it last reported and
**Unarchive**; the machines page leaves it out and says how many are archived; the account page
shows it as archived with **Unarchive**; the task composer does not offer it.
It takes no new work: a run for it waits in the queue saying why (`queue_reason`: "is archived"),
also at immediate priority, **Start now** answers 409, a start retry does not go to it, and `host auto`
never picks it. It raises no silent-host or daemon alert,
and an alert left open from before it was archived leaves the red banner.
Its own logins, broken or expiring, leave `login_alerts` too, until it is unarchived; so do those of a
burst devbox that is retired, being torn down, deleted or failed.

Archiving is a choice, not something the host reports: an archived host that comes back online
keeps reporting (so its history is whole if it is unarchived) but stays archived until someone
unarchives it. To delete a host outright instead, with everything it reported, use **Remove** on
the account page (`DELETE /api/hosts/{host}`): its key stops working, and its workspaces, agents,
transcripts and resource history go with it.

### The stream

A host dials `GET /api/hosts/{host}/stream` (a WebSocket, with its own key) and keeps it
open, dialing again 5 seconds after it drops. Each frame is a JSON `hostclient.Frame`:

- server to host: `hello` first (where its transcript copies end), then `command`s. The server's
  version is in the dial's `X-Intelligence-Version` header.
- host to server: `report` (on each new stream, and within a second of a change; the host re-reads
  the daemon's status every 15 seconds and sends a full snapshot every 30 seconds), `transcript`
  batches, `usage` (every 5 minutes), `host` (every minute), `capacity` (on each new stream and when
  it changed, Host capacity below), `schedules` (when they changed, [Schedules on a host](workflows.md#schedules-on-a-host)), `diff` (a workspace's diff, when it
  changed, below) and `command_update`s. Each carries an `id`, and the server answers each with an
  `ack` once it is stored (or with why not), transcript batches on their own so a large one holds up
  nothing else.

When both peers negotiate the `bot-files-v1` WebSocket subprotocol, a Paseo
`bot_turn_start` can travel in a `bot_files` frame. For a repeated file object still
in the stream's dictionary, the server sends the SHA-256 of its earlier JSON in its
place. Objects under 96 bytes always travel in full. The host checks each reference
against the immutable bytes it received and restores the complete command before
dispatch. Both sides evict the oldest literals at 16 MiB or 4,000 entries. A missing
or invalid reference closes the connection for replay with a fresh dictionary.
Older peers always use full command frames. The stored command, workspace writes
and base files used to collect edits stay the same.

Each side pings the other: the host every 30 seconds (an unanswered ping, or a frame not acked in 30
seconds, drops the stream, and the host dials again) and the server every 20 seconds, recording the
host as seen. A newer stream for the same host takes it over and ends the older one, on whichever
server instance holds it. Only the host's current stream is given commands (`fleet.Claim`): one that was
replaced could mark a command sent and write it to a connection no one reads.

Server instances learn of each other's changes through Postgres `NOTIFY` on the `fleet` channel
(`fleet.Changes`): a queued command, a command's update, a stream taking a host over, a workflow
change (`wf:<id>`), a workflow run event or newly recorded agent (`wfrun:<id>`), a change to the
workflow map's runs, proposals or dependencies (`wfmap`, from database triggers), a revoked workflow
API key (`wfkey:<id>`) and a transcript update (`transcript:<host>:<agent>`).
Workflow start retries additionally reconcile finished startup commands every five seconds.
The stall watchdog checks inactive orchestrators each minute through the same command queue.


### Host resources

Every host measures itself (`internal/resources`) and sends each finished minute up its stream as a
`host` frame; minutes the server could not take are kept (up to three hours) and sent with the next.

- The host, every 5 seconds: CPU (busy % and hypervisor steal %, from `/proc/stat`; busy %
  remains executing + steal so capacity and queue admission never count stolen time as free), load,
  memory and swap (`/proc/meminfo`), the home filesystem's space, pressure (`/proc/pressure`: the
  share of time tasks waited for CPU, memory or I/O), the kernel's OOM kill count (`/proc/vmstat`)
  and the Paseo daemon's cgroup (all its agents: memory less page cache, its peak, its OOM kills). A
  minute keeps the average and peak CPU and steal (`cpu_steal_avg_pct`, `cpu_steal_max_pct`), the 1,
  5 and 15-minute load, the least memory and disk available, the most pressure, and the kills. CPU
  pressure has both the most of the minute's 10-second averages (`psi_cpu_some`, by which the queue
  decides) and the average over the whole minute (`psi_cpu_some_avg`), from the change of the
  kernel's own count (`total`) since the minute before. The average is normally the lower one; a
  stall in a calm minute's last seconds may show in it first. It is NULL, never 0, when it is not
  known: a host client from before it, macOS, a kernel without the count, the first minute after the
  client starts or the host sleeps, or a count that began again. macOS hosts report CPU, load,
  memory, swap and disk (`sysctl`, `vm_stat`, `iostat`). A tool that does not finish in time, on a
  busy Mac, leaves its value out of that sample, and the minute's other samples still give it. A
  value no sample of the minute could read is stored as 0 (CPU use as null), and the hosts pages say
  "no reading".
- Disk I/O, every 5 seconds: across the physical disks (`/proc/diskstats`, keeping the devices
  `/sys/block` gives a `device`, so partitions, device mapper, RAID and loop devices are not
  counted twice, and leaving out optical drives), bytes read and written a second, operations a second, and the busiest disk's
  share of the time it had I/O in flight (Linux's %util: near 100% the disk is saturated). A minute
  keeps the averages, the fastest read and write, and the average and peak busy time
  (`host_minutes.disk_*`). macOS reports bytes and operations (`ioreg`), not busy time.
- Filesystems, once a minute: each local filesystem's total and available space (Linux:
  `/proc/self/mounts`, each device once, a ZFS pool once, network filesystems left out, as statfs
  on one whose server is gone can hang; macOS: `df -kPl`, its Data volume and external volumes,
  not Xcode's read-only simulator images).
  The newest reading replaces the host's rows in `host_filesystems` (`used_frac` is how full).
- Each agent, every 15 seconds: its processes are those whose environment names it
  (`PASEO_AGENT_ID`, which commands inherit); a minute keeps their most memory (proportional set
  size on Linux, resident size on macOS) and how many there were. On macOS this walks the current
  user's processes with Darwin syscalls (`kern.proc.uid`, `KERN_PROCARGS2`, and `PROC_PIDTASKINFO`),
  also attributing descendant processes via PPID, without root or Full Disk Access.
- Each agent's CPU and commands, and every OOM kill, from the eBPF probe where it runs (Linux,
  below); otherwise CPU comes from the processes alive at each 15-second walk, which misses
  short-lived commands (`cpu_source` says which).

The server keeps 90 days of minutes (OOM kills are kept). `host_current` is each host's newest
minute (with `load1_per_cpu`, `cpu_steal_avg_pct`, `cpu_steal_max_pct`, and `cpu_exec_avg_pct`);
`host_days` sums days (the day's executing and stolen CPU, highest load, fullest home filesystem,
busiest disk and bytes read and written).

### Host capacity

A host also says what it has to give, in a `capacity` frame (`internal/capacity`), on each new stream
and when it changes (it reads itself every 5 minutes; free disk counts as a change once it moved
1 GiB): its architecture, CPUs and memory; the size and free space of Docker's data root (`disk_of =
'docker'`), or of its home without a Docker engine it can use (`'home'`); the engine's version and
OCI runtimes (`docker info`); its NVIDIA GPUs (`nvidia-smi --query-gpu`: index, uuid, model, memory,
MIG mode; `hosts.gpu_error` says why they could not be read, and a host without NVIDIA tools has
none); its pool and labels (`HOST_POOL`, `HOST_LABELS`); how many runs it takes at once
(`HOST_RUN_SLOTS`); and what it keeps for itself (`system_reserved`: 1 CPU, 2 GiB and 20 GiB). The
server keeps it on the host's row (`capacity_at` is when) and its GPUs in `host_gpus`, replaced
whole, and refuses a frame with a bad pool, label, runtime or GPU. An older server refuses the frame
too; the host then does not send it again on that stream.

`host_capacity` reads, per host, its `allocatable_cpus`, `allocatable_mem` and `allocatable_disk`
(capacity less `system_reserved` and the host's `host_admission_overrides` reserves), what is free
now (`cpus_free` and `mem_free` from its newest minute, null without one in the last 3 minutes;
`disk_free`), `gpus` and `gpu_vram_bytes`, and `slots` (the smaller of `run_slots` and the
override's `max_concurrent_runs`; null when neither limits), `active_runs` and `slots_free`.

`hosts.runtime` (`paseo`, the default; `container`; `both`) and `hosts.lifecycle` (`enrolling`,
`ready`, the default, `draining`, `drained`, `retired`, `lost`) are for V2's container runs and
its pool scheduler (below). A host running with `HOST_RUNNER=on` reports `runner: true` in its
capacity frame, which upgrades `hosts.runtime` from `paseo` to `both` automatically (preserving
`container`-only hosts) and drops `both` back to `paseo` if `HOST_RUNNER` is turned off; an owner
can also set a host's runtime directly with `POST /api/hosts/{host}/runtime`. A trigger keeps
`hosts.draining`, which the queue,
start retries and the devbox reconciler use, in step with `lifecycle`: setting either sets the other
(`draining` is `lifecycle` `draining` or `drained`). An `enrolling` host becomes `ready` when its first
capacity frame arrives. Nothing in V1's queue reads the capacity: it still admits by host minutes.

### Pool scheduler (V2)

`internal/scheduler` places V2 container runs (`workflow_runs.runtime = 'container'`: V2 workflow
runs, below) on hosts. V1 (`paseo`) runs and hosts are never its business: the queue above still places them. The server runs a
pass every 15 seconds.

A container run waits in its account's pool, not on a host: `scheduler.Enqueue` keeps what it
needs in `run_placements` (CPUs, memory and disk to book, from the workflow's `resources`, whole
GPUs with a least VRAM and a model glob, labels, architecture, OCI runtime, and a host when the
definition pins one), sets the run
`queued` with `workflow_runs.pool`, and refuses a run that no host of the pool could take however
idle. Each pass, per account and pool under one advisory lock, takes the waiting runs in the queue's
order (started by hand, immediate, runs whose host was lost, answered, oldest), and for each:

- **Filters** the pool's hosts with runtime `container` or `both`: lifecycle `ready`, `available`,
  a container engine, a capacity frame, the run's labels, architecture, OCI runtime and free GPUs,
  a free run slot, and room. Room is the tighter of the host's book (`host_capacity`'s allocatable
  less what its placed, room-holding container runs booked, their services included) and its newest complete minute of the last 3 (memory available
  less the reserves, less what runs still starting will take, less 5% of allocatable). A saved setup being
  made (Saved setups (V2)) gives way when a placement needs its memory. The scheduler credits
  measured setup usage before comparing the two limits, then subtracts the setup booking once
  to see whether the placement fits beside it. The scheduler
  expires abandoned builds separately. A queued run alone never ends a build, even if
  it names the same host. A host that
  sent minutes, none of them complete, takes no run, nor does one with its own memory or CPU floor
  that sent none.
- **Scores** the hosts that fit: 25 × fit (free memory left after it, of allocatable: spread on
  owned hosts, pack on ephemeral ones), 15 for an owned host, −20 × the newest minute's CPU or
  memory pressure, −30 for a host with free GPUs when the run needs none, +5 for the host of the
  workflow's last succeeded container run. The highest wins; ties go by name.
- **Places** the run there: `run_placements.host` and its GPUs, the run `starting` on that host.
  A run no host fits stays queued and says why in `queue_reason` (the binding constraint on the
  roomiest host that could take it), and lighter runs behind it may still go.

Every decision is in `scheduler_decisions`: `placed`, `queued` (once per new reason), `lost` or
`failed`, with each host weighed (`candidates`: eligible or why not, score and terms, free memory
and CPUs) and the weights used.

A `ready` container host that is not intermittent and whose stream has been gone 5 minutes becomes
`lost`, and `ready` again once it is available. Every room-holding run on a host that is gone (lost,
retired, archived, or silent 5 minutes whatever its lifecycle, so a draining host's runs too) has
its run credentials revoked (`host_lost`), a `host_lost` event, and waits in its pool again, ahead
of the others, to go on from its current step on another host: once. That placement is a
`reschedule` in `workflow_run_host_moves`. A run that loses a second host fails. An intermittent
host that is away keeps its runs. What a lost host still runs of a run that moved or ended is
cleaned up when the host is back (`run_container_cleanups`; Run containers, Host commands).


### The eBPF probe

`intelligence probe` runs as root on each Linux host (`deploy/install-probe`). It loads four small
programs, written with `cilium/ebpf`'s assembler (no C toolchain), on kernel tracepoints whose field
offsets it reads from the kernel at load time:

- `sched_switch`: charges each CPU's time since its last switch to the process switched away from,
  when that process belongs to an agent. Exact, and it counts every process, however short.
- `sched_process_fork`: a new process or thread belongs to its parent's agent (and a pid reused by
  a process with no agent is cleared).
- `sched_process_exec`: counts each program an agent's process starts; a program started by a
  process with no agent is passed to user space, which reads its environment for `PASEO_AGENT_ID`
  (so an agent the Paseo daemon starts is found at once). A scan every 5 seconds catches the rest.
- `oom:mark_victim`: each process the kernel chooses to kill for memory, its agent and its memory.

So a process belongs to the agent whose process tree started it. The probe serves its counters on
`/run/intelligence/probe.sock`, readable by the host user only; it holds no token. Checked on a
host: an agent's 200 short commands and CPU burn were charged within 1% of the kernel's own
accounting, and an OOM kill in a 64 MB scope was recorded with its agent.

The probe follows the server's version like the host client: every minute it asks the server's
version and, when it differs, downloads the server's binary, checks its sha256, checks that it runs
the probe (`<binary> probe version`, so a server rolled back to before the probe never replaces
it), replaces `/usr/local/lib/intelligence/intelligence` and re-executes. Its trust is the host
client's: the client already runs the server's binary as the host user. The unit limits it to
the capabilities it needs (BPF, perfmon, ptrace read of other processes' environment, memlock).


### Talking to Paseo

`internal/paseo` speaks the daemon's protocol directly: a WebSocket to the daemon `~/.paseo/paseo.pid`
names, then
`daemon.get_status`, `fetch_workspaces` and `fetch_agents` requests (paged, the first page
subscribing), and pushed `workspace_update` and `agent_update` messages. Commands use
`workspace.create`, `agent.create`, `workspace.title.set`, `archive_workspace`, `update_agent`,
`send_agent_message`, `cancel_agent` and `archive_agent`, diffs with `checkout.diff.get`, live
agents' timeline pushes with `agent.timeline.set_subscription` (`agent_stream`, released with
`subscription.release`), and for schedules `schedule/list`, `pause` and `delete`; a refusal comes back as
the daemon's error. The hello opts in to
explicit subscriptions; without that the daemon streams every running agent's timeline. It decodes
only the fields stored here: agent records can carry credentials in other fields. The protocol is
not published as stable; `internal/paseo/paseotest` is a fake daemon that validates requests the
way Paseo 0.15 does, and the client was checked against a live daemon.

How the host reaches its daemon depends on the Paseo version, and the host reads `paseo.pid` again
on every reconnect, so an upgrade or a rollback needs no change here:

- **Paseo 0.22 and later:** the owner socket `paseo.pid` names in `ownerEndpoint`, a Unix socket
  only the daemon's user can open (in `$XDG_RUNTIME_DIR/paseo/` or `/tmp/paseo-<uid>/`). A
  connection there is the owner's, so the hello carries no credential. The TCP listener no longer
  takes the local credential, and 0.22 removes `~/.paseo/local-credential`; a stale copy left by an
  older daemon is ignored. Right after an in-place upgrade from 0.21 the old supervisor leaves
  `ownerEndpoint` out of `paseo.pid`; the host then takes the socket from
  `~/.paseo/worker-owner-endpoint.json`, as Paseo does, only when that record names the same
  supervisor and server and its worker is still running in this boot.
- **Before 0.22:** `ws://<listen>/ws` (loopback when it listens on every interface), with a hello
  authenticated by `~/.paseo/local-credential`.

A run container's daemon is bridged to `io/paseo.sock` the same way: the bridge forwards to the
owner socket or the TCP listener, and `io/paseo-credential` is empty for an owner socket.

**Returning to 0.22 after a rollback loses workspaces unless the registries are reconciled.**
Paseo 0.22 keeps its workspace registry in `~/.paseo/projects/workspaces.v2.json`: its first start
copies `workspaces.json` there once, and it never reads `workspaces.json` again. A daemon rolled
back to 0.21 reads and writes only `workspaces.json`, so every workspace made or changed during the
rollback (workflow runs' included) is missing after the return. Before starting 0.22 again, stop
the daemon and run `intelligence paseo reconcile-workspaces` (`--home DIR`, default
`HOST_PASEO_HOME` or `~/.paseo`). It adds the workspaces only `workspaces.json` has and takes a
later change there (`updatedAt`) over the v2 record, removes nothing, never writes
`workspaces.json`, and copies the v2 file to `workspaces.v2.json.before-reconcile-<time>` first. It
refuses while the daemon runs. `--check` only reports, runs beside a live daemon, and exits 1 when
the v2 file is missing a change.

**Paseo 0.23 moves its stores into `~/.paseo/paseo.db`.** Its first start imports the agents, workspaces
and receipts into tables there, writes the row `legacy_json_import_v1` in each store's meta table and
renames the files to `*.migrated`. From that row on it never reads the files again, so the row decides
here too:

- `intelligence paseo reconcile-workspaces` refuses such a home (`workspace_registry_meta`, or the
  marker `projects/workspaces.v2.json.sqlite-migrated`), changes nothing and exits 1, with `--check`
  too. It also refuses when it cannot read the database to tell. An older Paseo started on a moved
  home shows no workspaces and no sessions: put back a copy of the home made before the move.
- The `Paseo GUI` tag comes from the creation receipts: from `creations/`, else from
  `creation_claims` and `creation_receipts` when `creation_store_meta` has the row. A database that
  cannot be read is an error that is tried again, never "no receipt".

The host opens the database read-only, beside a running daemon or without one, with the pure Go
driver `modernc.org/sqlite`: the client is built without cgo for Linux and macOS, and a host need not
have a `sqlite3` command.

### The Paseo version of new images

New devboxes and run containers get the Paseo of their image, so the scheduled rebuilds
(`deploy/devbox/rebuild`, `deploy/runtime/rebuild`) take the newest version a machine has proven, not
npm's newest. `intelligence paseo proven-version`, on the image builder, prints it. It is the newer of:

- the newest stable version in `proven` of the Paseo updater's record,
  `~/.local/state/paseo-update/state.json` (`{"proven": {"<version>": {"host", "at"}}}`);
- the stable version every connected machine runs now (`host_status`: online, connected, not
  archived), unless the record's `first` says a machine is still trying it.

A version under an unexpired hold (`~/.config/paseo-update/holds/<version>.json`) is neither. So a new
release reaches images by itself once it is proven, and stops while it is held. The updater writes a
hold when a machine rolls a version back because the server did not see it come back, and when the
first machine to try a version rolls it back or fails its proof three times; a person can write one
too. A later machine that rolls back because its own checks failed writes none, so the version stays
proven: hold it by hand to keep it out of images. With no record the machines alone decide.

It refuses, and nothing is built or published, when neither gives a version: the machines differ,
one reports no stable version, none is connected, or the server does not answer. It always refuses
when the record or a hold is there but cannot be read. Each rebuild asks before the build and again
before it publishes, with what the built image's own `paseo --version` said (`--installed`): any other
version, older or newer, is refused.

### Unattended permission recovery

The host watches pending permissions from its initial agent read and pushed updates once a
second, on a worker separate from transcript and status reporting. It acts only on explicit
never-ask modes: Claude `bypassPermissions`, Codex and Antigravity `full-access`, and Muse
`allowAll`. Other modes and unknown providers are left alone. This covers all unarchived
agents on the enrolled host, including workflow sub-agents started directly with `paseo run`.
No Intelligence label or workflow ownership is required: **every never-ask-mode agent on the
host is covered**.

A bypass mode can still request permission on shell safety checks. Intelligence denies these
prompts and approves only one kind: a Claude agent reading its own persisted tool output.
Claude Code saves a result too large for the conversation under
`<config dir>/projects/<project slug>/<session id>/tool-results/` and tells the agent to read it
there. The host allows a `Read` of an existing file inside that agent's own directory (its `cwd`
gives the slug, its persistence handle the session; links are resolved first), or a `Bash`
pipeline of `cat`, `head`, `tail`, `wc`, `grep` and `jq` whose only files are there (`jq` takes only
its read-only output and input flags, and a filter that names `import`, `include` or `modulemeta`
is refused: modules load from any directory). It does not
allow another session's or project's output, the files beside `tool-results/`, other commands,
redirections, substitutions, expansions, globs or options that name other files. These allows are
not audit rows; the host reads only a prompt's file path and command, in memory.
The denial asks the agent to rewrite the authorized step: Write/Edit for multiline files,
simple shell commands, and `git -C`. Deleting files or directories with `rm` or `rmdir` is
denied in never-ask mode; leave git-ignored scratch (`.factory-scratch/`) in place, since
archiving the workspace removes the worktree. Do not retry the same blocked command.
Generated workflow instructions carry the same guidance, including for saved definitions.
This does not expand the agent's task or waive approvals.

Claude Code's `Monitor`, `ScheduleWakeup` and `CronCreate` never wake an idle Paseo agent, so a
worker that ends its turn waiting on one stops. Every Claude agent the host starts for a run (a
command labelled `intelligence.run`: an orchestrator in a worktree, in `~` for a run with no
repository, or in a run container's checkout, and any agent started into a run's workspace) is
created with them in Paseo's launch option `providerOptions.disallowedTools`, which binds wherever
the agent runs. The orchestrator's own sub-agents come from `paseo run`, which has no tool option, so
when a host makes a workflow run's worktree, before its orchestrator starts, it also adds the three
tools to `permissions.deny` in the worktree's `.claude/settings.local.json`, keeping any settings
already there, and lists that file in the repository's `info/exclude`. Paseo starts Claude with
user, project and local settings, so every sub-agent started in that worktree loses those tools, in
`bypassPermissions` too. A sub-agent an orchestrator starts in `~` (a run with no repository) has
only the instruction. A settings file there would change Zach's own sessions. Workers keep their
turn open until they finish. The orchestrator uses Paseo's notifications as described above.

The host sets `CLAUDE_CODE_AUTO_COMPACT_WINDOW=150000` for Claude Code workflow orchestrators
at launch. Claude summarizes older context as the conversation grows. The run, its current step
and recorded checks still live in Postgres. After compaction, consult those records and any
review ledger before continuing. Workers and other harnesses keep their own settings.

When investigating a stalled workflow, check the host's `client_version` against the deployed
server before assuming this recovery is active. Check both the orchestrator and its workers
for pending permissions, then follow their audit rows and transcripts: a cleared prompt proves
the request disappeared, while a completed tool or workflow move proves work resumed. An idle
orchestrator can be waiting on a live background command whose completion starts its next turn.
The stall watchdog also checks worker activity, permission blocks, pending fleet commands and
host freshness before sending a continuation; inspect prior outcomes before repeating work.

Each attempt first stores a `permission_resolutions` row through the authenticated host stream.
The row is account-scoped and readable through `/api/sql`; it survives agent removal.
`pending` means the audit landed before contacting the daemon; `denied` means the daemon
acknowledged; `error` means the attempt failed and will retry. Each prompt has one row, updated
in place. Denial failures back off independently per prompt, doubling from one second to five
minutes; failed audit uploads have their own backoff. The initial intent is not rewritten on
each retry. A confirmed denial is not sent again while the same prompt remains.

After 20 minutes pending following a confirmed denial, or 20 minutes of failing to deny a
prompt, its status becomes `stuck`. The host and agent pages show “permission recovery stuck”.
SQL exposes `first_seen_at`, `denied_at`, `stuck_at` and `cleared_at`; when the watcher observes
the prompt gone it marks the row `cleared` and removes the warning. A daemon disconnect is not
treated as proof of clearance. On host startup and on either daemon or server reconnect,
the watchdog loads this host's unresolved audits in pages over its authenticated stream,
then reconciles them against the first authoritative daemon snapshot. Missing prompts are
cleared even when they were first observed by a previous host process. Confirmed denials and
stuck timestamps are retained, and `next_retry_at` / `retry_delay_ns` restore failed denials'
backoff. A restore failure backs off and prevents recovery from acting on incomplete state.
Newer local outcomes awaiting upload are preserved during reconnect. Audit-upload backoff is
in-process; denial backoff and the audit remain in Postgres. No email is sent. Reports and daemon reconnects
do not remove the audit. Failed uploads retry, even after a prompt disappears. A host process
crash between denial and its final upload can leave `pending`, which deliberately does not
claim a confirmed outcome. While the server is unreachable the worker waits to store the audit
before acting. Raw commands, tool inputs and prompt contents are not copied into this table.

### Broken logins and login recovery

A Claude or Codex sign-in can end under the agents using it: Claude logins have a hard limit of
about 30 days (the refresh token's `refreshTokenExpiresAt`), after which Claude Code wipes the
host's credential. Every agent on the host then fails its next turn with the provider's own
message and sits idle as if it had finished. On 2026-11-19 that was “Failed to authenticate: this
login reached its time limit and cannot be renewed. Run `claude auth login` to sign in again…”,
sent as the whole of an assistant message. Intelligence now recognises it, resumes what it
stopped once a working login is active, and asks for the fix.

- **Detection.** As transcripts arrive, the server runs `internal/interrupt` on each new entry: only
  an agent's own message (`assistant_message` or `error`, never a user message, tool call or
  reasoning) of at most 700 characters that opens with the provider's wording (`Failed to
  authenticate` with Claude's follow-up, `API Error: 401`, `OAuth token has expired`, `Invalid API
  key · Please run /login`, `Not logged in · Please run /login`, Codex's `Your access token could
  not be refreshed` or `unexpected status 401` with its sign-in wording, Antigravity's `[System
  Error] Antigravity authentication failed`). Agents mention 401s and
  logins all the time (every file-share check says “anonymous GET 401”), so a keyword is never
  enough. An entry more than 6 hours older than its arrival (a first sync's history) is not news.
  Each match is one `agent_interruptions` row, keyed by host, agent and entry, so a resend records
  nothing twice. The host's meter is a second witness: cswap's `relogin_required` or
  `no_credentials` for a login opens an incident before any agent trips over it
  (`token_expired` is cswap deferring a refresh, and is ignored).
- **The broken login.** The interruption's login is the one the host's tool was using then
  (`usage_active`); `login_incidents` keeps one open row per host, provider and login (`''` when
  unknown). It closes by itself when a meter reading of that login taken after it opened works
  again (`resolved_by = 'reading'`), when the host's agents move to the gateway for its provider
  (`resolved_by = 'gateway'`, Direct clients through the gateway, Meters), when the subscription broker
  serves it (`resolved_by = 'broker'`, Antigravity below), or when someone marks it
  fixed. A model group member on a
  broken login is not suggested (`model_group_candidates.reason = 'Login broken'`), so new launches
  avoid it.
- **Recovery.** Every 15 seconds `RecoverInterruptions` looks at each waiting interruption, under its
  row lock. It waits while the host is away or the login its tool uses now still has an open
  incident (cswap fails over to another login within minutes; a host with no meter waits for Mark
  fixed). Then it resumes the same agent, so the same model carries on with its context intact:
  a queued `send_message` saying the turn did not run, why, and to check before repeating any
  external action. A sub-agent belongs to its parent (an orchestrator may already have replaced it),
  so the parent is told instead, with the `paseo send` that resumes it and the `--provider` of a
  replacement on the same model; a parent that was interrupted too is resumed first. Each agent is
  resumed once: an agent that failed again later (a nudge or a message on the same dead login) has
  its older interruptions settled as `superseded` and is resumed for the newest, and a message sent
  to it since it failed (still queued or on its way) is left to get it going instead. An agent with
  a newer turn in its transcript is `superseded`; one no longer on its host is `gone`; one resumed 3
  times in 6 hours and failing again is `gave_up`; one with no working login for 24 hours is
  `expired`. Each outcome is on the row (`status`, `target_agent_id`, `command_id`, `outcome`,
  `acted_at`).
- **Antigravity.** agy's “[System Error] Antigravity authentication failed” is recorded like a
  Claude failure, but each resume also waits 2, 5 or 15 minutes from the failure (on a host that
  does not read its agy login, the waits alone), as a running agy cannot renew a broker-leased token.
  When the host leases the login from the broker, synced it in the last 5 minutes (it does so every
  minute) and the broker's own copy works (enabled, not waiting to be enrolled, its access token
  live), only the host's copy or the agent's memory of the token is old, which no sign-in or Mark fixed mends. So the incident is closed as it is recorded
  (`resolved_by = 'broker'`: in the history, never an alert), and as soon as the host has synced a
  token with 6 minutes left the agent is reloaded and resumed, the first time without waiting; a
  sub-agent is reloaded too, beside the message to its parent. If the broker's login is the broken
  one, or the host never synced the lease (it uses a login of its own) or stopped syncing it, the
  alerts and waits are as before, and once the host syncs a working one they close by themselves.
- **Runs.** An interruption of a run's orchestrator, of one of its descendants or of an agent in
  its workspace adds an `interrupted` event to the run, and each recovery a `login_recovery` event,
  both in What happened. While an agent of the run's tree waits for a working login, the stall
  watchdog counts it as pending: it neither nudges the orchestrator (the nudge would fail on the
  same dead login and spend the run's two continuations, as one did on 2026-11-19) nor stalls the
  run.
- **In the interface.** Every page loads `logins.js`, which reads `login_alerts` through `/api/sql`
  and shows a note under the top bar for each broken login (which login on which host, since when,
  how many agent turns it stopped and where their recovery stands) and for each login whose
  sign-in ends within 5 days (cswap's `loginExpiresAt`, kept in `usage_sources.login_expires_at`).
  The note has the fix (How to fix, with the command, and Copy command) and, for a broken login,
  Mark fixed, which calls `POST /api/login-incidents/{id}/resolve` with JSON
  `{"note"}` (204; 404 outside the account; 400 for a bad note) and lets the waiting agents carry
  on. Dismiss on any note hides it in this browser only (`localStorage`), changing nothing about the
  login: that alert stays hidden until it ends, and a new incident or a new end of the sign-in shows.
  A broken login also puts “⚠ Login broken” in the tab's title, until its note is dismissed. On Plans
  (`/usage`), each matching login keeps its host repair steps even after dismissal. **Sign in
  again** opens setup for the saved login. Below the logins, Plans lists the last 50 interrupted
  agents and what Intelligence did about each. Manage host access under `/usage#hosts` and
  revoke individual leases under `/usage#leases`.

The fix text and the command come from SQL functions (`login_fix`, `login_fix_command`,
`login_fix_first_step`), so every note says the same. For a Claude login cswap manages (its email is
known and `auth_source` is not `claude_cli`), the command is the whole safe sequence from the
2026-11-19 fix: sign in inside a throwaway
`CLAUDE_CONFIG_DIR` (`claude auth login --claudeai --email …`), `cswap add` and `export` there with a
throwaway `XDG_DATA_HOME`, then `cswap import --force` into the host's store. It never signs in over
the live login every agent on the host uses, which a bare `claude auth login` would. On a host
without cswap (`auth_source = 'claude_cli'`), the command is `claude auth login --claudeai --email …`
directly, and a routine `claude auth status` check will not close a transcript auth incident until a
fresh sign-in advances `login_expires_at` (or someone marks it fixed). Where the login
is unknown (no cswap meter or CLI status), the button says Copy first step and copies only `claude auth login
--claudeai`, and How to fix says to use a throwaway config directory if cswap manages the host.
Signing in still happens on the host (an OAuth link to open and a code to paste).

### Dropped runs

A failed run normally sends its own notice. A bot's failed run that it did not escalate, or
a canceled run, goes on the next morning's list. Between 8 AM and noon in the owner's last reported
zone (`settings`, scope `owner`, else the server's notice zone), `SendEndedRunDigests` checks once
per local day. A missed morning is made up the next day.

Only dropped runs count in the notice. Intelligence follows recorded replacements, completions,
retries and follow-ups, including ones that started fresh. If any path reaches work that succeeded
or is still going, the page links toward it and the source stays quiet. A newly failed destination
still counts for its own work. Words alone never take a run out of the notice.

If every path ended, the page follows the newest handoff at each step. A chain counts once at
its last run, even if that run appeared in a previous list. A failure notice or a stop by the
owner in a signed-in browser covers work already handed to that run. If more work was handed
to it afterward, the morning notice counts it again. A loop counts once at the most recently
ended eligible run.

To cancel a run, `intelligence bot runs cancel`, `intelligence agent-token cancel` and
`intelligence workflow cancel` take `--run` and require exactly one of the following.

- `--replaced-by <run UUID>` names the run taking over.
- `--finished-in <run UUID>` names the run that finished the work.
- `--dropped-because '<reason>'` says why the work stopped. It also accepts `@file` or `-` for stdin.

The cancel routes and the cancel move accept the corresponding optional JSON strings
`replaced_by`, `finished_in` and `dropped_because`. The named run must be another run in the
same account. Older clients can still stop a run without any of these fields. Existing permission
checks still apply. The fields live on the cancel event in `workflow_run_events` alongside
the caller, including the session for a browser. With an agent token, the notice and page name
who used it, as the Agent tokens page does (Agent approval tokens: Who used it). Read all recorded handoffs and owner stops in
`workflow_run_handoffs`.

`ended_run_digest_runs` records each run's first list. A row of `notices` of kind `runs.ended`, one a day
(`dedupe_key`), records the check and its distinct `dropped_run_ids` (in `data`) before sending, so two servers
or a restart cannot send twice. Its `status` is `moot` when nothing was dropped.
The notice keeps kind `workflow_failed` for the phone app. It opens `/ended-runs/<day>`, with
dropped runs first and other ended runs below. A quiet morning still has a page. Older lists
keep their runs and have no recorded drop count.

### Silent hosts

When a host stops reporting, Intelligence says so, once.
`internal/hostwatch` checks every minute (one server instance at a time, under a Postgres advisory
lock). A host is silent when the server has not heard from it (`hosts.last_seen`: a report or a
ping on its stream) for 8 minutes (`hostwatch.After`), so that with the check each minute the alert
is out before 10 have passed, counted from no earlier than the server's own start, so a server
that was down itself does not alert on every host. A silent host gets one row in
`notices`, for its account, of kind `host_silent`. Its `data` has when it was last heard from, the active runs it holds up by kind (`queued`,
`finding_project`, `starting`, `running`, `waiting`, `parked_signoff` or `stalled`; there may be
none; `waiting_runs` counts those waiting on Zach, sign-offs included, and `bot_waiting_runs` those
waiting on the bot that owns them), the bots pinned to it (`pinned_bots`, from `bots.host`), and the OOM kills
its probe last recorded (`oom_kills`: those in the hour up to its latest, however old, since a
wedged host's probe often cannot upload until it is back). Hosts that go away on purpose never
alert: one that comes and goes (`hosts.intermittent`, above), an archived one (`hosts.archived_at`,
Archived hosts above), an ephemeral devbox (`hosts.ephemeral`) and a draining host
(`hosts.draining`). Nor does a host with no active runs that was last heard from over 24 hours ago
(`hostwatch.GoneAfter`): it is long gone, not newly silent.
There is one open row per host (`incident_key`, a unique index), so the alert never repeats while the host stays
down, on any instance or after a restart. When the host is heard from again the row
gets `cleared_at`.

A host can also keep reporting while its Paseo daemon is disconnected, so it is not silent, yet no
run can start or move there. Its reports record since when (`hosts.disconnected_since`, the first
report saying the daemon is not connected; NULL once connected). A host (by the same rules, and
not a container-only one, which has no daemon) whose daemon has been disconnected for the same 8 minutes, while it still reports, gets a row of kind
`host_engine_down`, whose `last_seen` is when the daemon
disconnected, with the same feed row, phone notification and Web Push ("'s Paseo daemon is disconnected",
tag `host-daemon-<host>`) and one more when it reconnects (`cleared_at` is when the check saw
it connected). One open row per host and kind. A silent host's alert covers its daemon too, and the
red note below shows silent hosts only. Start retries of runs that have started no agent wait for
such a host to reconnect, up to `workflow.ReconnectWaitLimit` (see start retries, above).

- **In the notification feed.** The transaction that opens or closes an alert also writes one
  row with a `stream_id` for the host's account (kind `host_alert`, then `host_recovered`), which
  the Android app shows from its own connection to Intelligence. It is exactly one row each
  (`event_id`, `recovery_event_id` in the alert's `data`), committed before PDW or Web Push is called, so it arrives
  when PDW is down with the host. It links to `/bots`: the bots-only Android app drops any notice
  that is not a bot's and does not link there.
- **Through PDW.** With `PDW_NOTIFY_KEY` set, each alert on a host of `PDW_INTELLIGENCE_ACCOUNT`'s
  sends one push through PDW's `notify` tool (`POST <PDW_URL>/api/tools/notify`,
  time-sensitive, thread `intelligence-hosts`): the host, how long it has been silent, the runs it
  holds up, its bots and the OOM kills. Recovery sends one more ("is reporting again", with how long
  it was away). A send that fails, or that PDW reports reached no device, keeps its error
  (`send_error`, `recovery_error` in `data`) and is retried (`due_at`) after 1 minute, then 2, 4, 8,
  16 and every 30, until PDW takes it, the host recovers or it is archived. When the host recovers
  before PDW took the alert, PDW gets one message covering both (`sent_at` stays NULL),
  tried for up to 24 hours after the recovery. The text sent is kept (`title` and `body`, and
  `recovery_text`). No email. A phone with both the Android app and PDW's notifications shows both.
- **In the interface.** Every page loads `hostalerts.js`, which reads each open
  `host_silent` notice, with the host's live silence and active runs, through `/api/sql` and shows a red note
  under the top bar for each, with whether the phone notification went out. It goes when the host
  reports again. It shows for every account's own hosts, phone or not.

### Failed run alerts

When a run that expects an answer (an email or voice memo run) fails, by any path (its start
retries run out, the queue refuses it, a disabled provider, a `fail` move), the same transaction
adds one row to `notices` of kind `run.failed` (the run, its title and error; one a run, by `dedupe_key`), so the alert is never
repeated across retries or restarts. A follow-up that stalls (Email, above) gets one too (`run.stalled`), which says it
stalled and what can be done, is not sent once the run goes on, and is replaced by that of a later failure.
Task runs get none. With `PDW_NOTIFY_KEY` set, an alert on a run
of `PDW_INTELLIGENCE_ACCOUNT`'s (`status` is `held` until then, and `suppressed` on any other's) goes out as soon as the failure commits, through PDW's
`notify` tool (time-sensitive, thread `intelligence-workflow-failures`): the workflow, the error in
plain words and that fixing the workflow re-runs it (Retry, above). One server instance sends at a
time (a Postgres advisory lock). A send that fails keeps its error (`data.send_error`) and is retried by
the start retry worker every 5 seconds, up to 10 times (`data.attempts`); the text sent is kept (`title`, `body`,
`sent_at`).

### Self-update

Every response carries `X-Intelligence-Version`, the server's commit. The image builds the host
binary for linux and darwin (amd64 and arm64) at that commit and serves it at
`/api/host/binary/{os}/{arch}` with its sha256. When a host sees a version other than its own
as it dials its stream (a refused dial too, so a host can update to a server it cannot talk to), it
downloads that binary (at most once a minute), checks the sha256 and that the binary runs and
reports that version, replaces its own executable and re-executes itself. A deploy restarts the
server, which drops every stream, so each host sees the new version within seconds. A host
follows the server both forward and back, so a rollback rolls the hosts back too.
