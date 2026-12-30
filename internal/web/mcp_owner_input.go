package web

import "strings"

// ownerInputProposalsSQL lists the proposals waiting on the owner's review: pending, not expired
// and not stale (effective_status), with how many of their dependencies still wait or are blocked.
const ownerInputProposalsSQL = `SELECT p.id, p.operation, split_part(p.summary, E'\n', 1) AS summary, p.repo, p.host,
       p.created_at, p.expires_at, coalesce(d.dependencies, 0) AS dependencies,
       coalesce(d.waiting, 0) AS dependencies_waiting, coalesce(d.blocked, 0) AS dependencies_blocked
FROM workflow_proposal_status p
LEFT JOIN (SELECT proposal_id, count(*) AS dependencies,
                  count(*) FILTER (WHERE state = 'waiting') AS waiting,
                  count(*) FILTER (WHERE state = 'blocked') AS blocked
           FROM workflow_proposal_dependency_status GROUP BY proposal_id) d ON d.proposal_id = p.id
WHERE p.effective_status = 'pending'
  AND NOT EXISTS (SELECT 1 FROM workflow_proposal_bot_waits d WHERE d.proposal_id=p.id)
ORDER BY p.created_at DESC, p.id DESC LIMIT 50`

// ownerInputRunsSQL lists the runs waiting on the owner: an ask (waiting) or a sign-off (waiting on a
// sign-off step's ask, or a V2 run parked for its sign-off, parked_signoff), with the title of the
// step each waits in, read from the run's own workflow version, and what it needs: signoff or reply.
const ownerInputRunsSQL = `SELECT r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.status,
       CASE WHEN r.status = 'parked_signoff' OR v.definition->'steps'->r.step->>'kind' = 'signoff' THEN 'signoff' ELSE 'reply' END AS needs,
       r.step, v.definition->'steps'->r.step->>'title' AS step_title, r.note, r.updated_at, ws.fallback_notice
FROM workflow_runs r
JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
JOIN workflow_run_wait_status ws ON ws.run_id = r.id
WHERE r.status IN ('waiting', 'parked_signoff') AND ws.needs_owner
ORDER BY r.updated_at DESC, r.id DESC LIMIT 50`

// ownerInputSchedulesSQL lists the workflow schedules waiting for the owner's approval: made or
// changed with a host key (pending_approval), staged paused and never approved, or with a change of
// only their model or only their host waiting (pending_model, pending_host).
const ownerInputSchedulesSQL = `SELECT s.id, s.name, s.status, s.workflow_name, s.cron, s.timezone, s.every_seconds, s.run_at,
       s.host, s.created_by, s.source, s.runs_may_end, s.pending_model, s.pending_host
FROM workflow_schedule_status s
WHERE s.status = 'pending_approval' OR (s.status = 'paused' AND s.approved_at IS NULL) OR s.pending_model IS NOT NULL OR s.pending_host IS NOT NULL
ORDER BY s.name, s.id LIMIT 50`

// ownerInputAgentTokensSQL lists the agents' requests for an approval token still waiting on the
// owner: what each asked for, for how long, and why.
const ownerInputAgentTokensSQL = `SELECT t.id, t.requested_agent_id, t.requested_host, t.requested_scope, t.requested_scope_value,
       t.requested_actions, t.requested_ttl_seconds, t.reason, t.created_at, t.request_expires_at
FROM agent_approval_token_status t
WHERE t.effective_status = 'pending'
ORDER BY t.created_at DESC, t.id DESC LIMIT 50`

const ownerInputPlaceholder = "{{owner_input}}"

const ownerInputRequestsSQL = `SELECT 'show_' || kind AS tool, id, title, source, asked_at, link
FROM pending_review_requests ORDER BY asked_at DESC`

// ownerInputGuide is the "What needs owner input" guide, with links on the deployment at origin
// (requestOrigin), so agents never guess the hostname.
func ownerInputGuide(origin string) string {
	return "## What needs owner input\n\n" +
		"To answer \"what needs my input\", run the queries below with `query` and link each row. A proposal\n" +
		"needs review while `workflow_proposal_status.effective_status = 'pending'` (not expired or\n" +
		"stale) and it has no row in `workflow_proposal_bot_waits`. A run needs a reply or sign-off while\n" +
		"`workflow_runs.status = 'waiting'` (an ask) or `status = 'parked_signoff'` (a V2 run parked for its sign-off);\n" +
		"`note` is its question, and `needs` says `signoff` (it waits on a sign-off step) or `reply`.\n\n" +
		"Pending proposals, newest first, with dependency state from\n" +
		"`workflow_proposal_dependency_status` (`dependencies_blocked` > 0 means approval will not\n" +
		"start the run until a blocked dependency is fixed):\n\n" +
		"```sql\n" + ownerInputProposalsSQL + "\n```\n\n" +
		"Runs waiting on the owner (asks and sign-offs, parked ones included), newest first, with the current step's title:\n\n" +
		"```sql\n" + ownerInputRunsSQL + "\n```\n\n" +
		"For rentals, standing inputs and run access to a secret or PDW, call the listed read tool with the request id. Leave each decision to the owner.\n\n" +
		"```sql\n" + ownerInputRequestsSQL + "\n```\n\n" +
		"Workflow schedules an agent made or changed, which fire nothing until the owner approves them\n" +
		"(`pending_approval`, or staged `paused` with `approved_at IS NULL`), and approved ones that keep firing\n" +
		"while changes wait for approval (`pending_model` and `pending_host`, with\n" +
		"why). Review each separately in `show_schedule` or at `" + origin + "/schedules#machine-changes`:\n\n" +
		"```sql\n" + ownerInputSchedulesSQL + "\n```\n\n" +
		"Agents' requests for an approval token, which work only once the owner approves them\n" +
		"(`agent_approval_token_status.effective_status = 'pending'`; `requested_ttl_seconds` counts from approval):\n\n" +
		"```sql\n" + ownerInputAgentTokensSQL + "\n```\n\n" +
		"Links on this deployment (replace `<id>` with the row's `id`): review a proposal at\n" +
		"`" + origin + "/workflow-proposals/<id>`, reply to a waiting run at\n" +
		"`" + origin + "/workflow-runs/<id>`, approve a schedule at `" + origin + "/schedules/<id>`, decide an\n" +
		"agent token request at `" + origin + "/agent-tokens#token-<id>`. Only the owner acts there, in the browser.\n\n" +
		"To show a pending proposal in the chat (an MCP Apps host such as T3 Code), call\n" +
		"`show_proposal` with its `id`: the review card then frames inline Approve and Reject through a\n" +
		"freshly presigned `embedURL`. It writes nothing, so never re-propose or prefill a proposal just\n" +
		"to show it again, and never link `" + origin + "/embed/workflow-proposals/<id>` yourself: without\n" +
		"its signature that link is invalid by design.\n\n" +
		"Likewise, to show a schedule waiting for approval in the chat, call `show_schedule` with its\n" +
		"`id`: the card frames an inline Approve through a freshly presigned `embedURL`, which approves\n" +
		"only the version it shows. It writes nothing; never link\n" +
		"`" + origin + "/embed/workflow-schedules/<id>` yourself.\n\n" +
		"To show an agent token request in the chat, call `show_agent_token` with its `id`: the card shows who\n" +
		"asked, why, the exact targets, actions and lifetime, and frames Approve, narrow and Deny, with\n" +
		"everything asked checked. It writes nothing; like the other cards' panels it decides inline without\n" +
		"a password, so leave the decision to the owner and never approve a token yourself; without MCP Apps,\n" +
		"send the owner to `" + origin + "/agent-tokens#token-<id>`.\n\n" +
		"To show a run waiting on its sign-off in the chat (`needs = 'signoff'`: an ordinary or required\n" +
		"sign-off step's ask, or `parked_signoff`), call `show_signoff` with its `id`: the card shows the run,\n" +
		"the step, what it asks and, for a V2 run, why the sign-off policy needs the owner and the changed files,\n" +
		"and frames Approve sign-off and a separate Reply (which never approves). It writes nothing, and its\n" +
		"link cannot decide: each decision takes the owner's signed-in session in Bots, or in other hosts their\n" +
		"account password, typed into Intelligence's own frame, and names the exact ask it showed. Secrets the\n" +
		"ask wants are given there too, never in the chat (without an `embedURL`, on the run's page).\n" +
		"Never approve a sign-off for the owner or ask for the password in the chat; without MCP Apps, send\n" +
		"the owner to `" + origin + "/workflow-runs/<id>`.\n\n" +
		"To show a run's question in the chat (`needs = 'reply'`), call `show_signoff` with its `id` too (`kind`\n" +
		"`question`): in Bots the card has a button for each answer the run offered and a reply field, and the\n" +
		"owner answers with their signed-in session; other hosts show the question and a link to its page.\n" +
		"Nothing in the result can answer it, and an answer never signs anything off. `workflow_prefill` can\n" +
		"draft a reply for the owner to review.\n"
}

// renderMCPReadme is the readme with the owner-input guide for this deployment.
func renderMCPReadme(origin string) string {
	return strings.Replace(mcpReadme, ownerInputPlaceholder, ownerInputGuide(origin), 1)
}

// cliReadmeHeader maps the readme's MCP tools to the `intelligence` commands that do the same
// with a host's key.
const cliReadmeHeader = `On the command line, on any enrolled host (this host's key, unattended):

| MCP tool | Command |
| --- | --- |
| query | intelligence sql '<SELECT ...>' (or @<file>, or - for standard input; --table, --json, --limit) |
| schema_overview | intelligence schema [<name filter>] |
| describe_table | intelligence describe <table or view> |
| workflow_input | intelligence workflow input --run <id> --text <text>\|@<file>\|- |
| suggest_model | intelligence workflow suggest <group> |
| propose_mutation | intelligence workflow propose <file.json>\|- |

`

// CLIReadme is the SQL guide `intelligence readme` prints: the MCP readme for origin, the
// server's URL, with the commands for its tools.
func CLIReadme(origin string) string {
	return cliReadmeHeader + renderMCPReadme(strings.TrimRight(origin, "/"))
}
