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
ORDER BY p.created_at DESC, p.id DESC LIMIT 50`

// ownerInputRunsSQL lists the runs waiting on the owner (an ask or a sign-off), with the title of
// the step each waits in, read from the run's own workflow version.
const ownerInputRunsSQL = `SELECT r.id, coalesce(nullif(r.task_summary, ''), r.title) AS title, r.step,
       v.definition->'steps'->r.step->>'title' AS step_title, r.note, r.updated_at
FROM workflow_runs r
JOIN workflow_versions v ON v.workflow_id = r.workflow_id AND v.version = r.version
WHERE r.status = 'waiting'
ORDER BY r.updated_at DESC, r.id DESC LIMIT 50`

// ownerInputSchedulesSQL lists the workflow schedules waiting for the owner's approval: made or
// changed with a host key (pending_approval), or staged paused and never approved.
const ownerInputSchedulesSQL = `SELECT s.id, s.name, s.status, s.workflow_name, s.cron, s.timezone, s.every_seconds, s.run_at,
       s.host, s.created_by, s.source
FROM workflow_schedule_status s
WHERE s.status = 'pending_approval' OR (s.status = 'paused' AND s.approved_at IS NULL)
ORDER BY s.name, s.id LIMIT 50`

const ownerInputPlaceholder = "{{owner_input}}"

// ownerInputGuide is the "What needs owner input" guide, with links on the deployment at origin
// (requestOrigin), so agents never guess the hostname.
func ownerInputGuide(origin string) string {
	return "## What needs owner input\n\n" +
		"To answer \"what needs my input\", run the three queries with `query` and link each row. A proposal\n" +
		"needs review while `workflow_proposal_status.effective_status = 'pending'` (not expired or\n" +
		"stale; `status` alone still says pending after expiry). A run needs a reply or sign-off while\n" +
		"`workflow_runs.status = 'waiting'`; `note` is its question.\n\n" +
		"Pending proposals, newest first, with dependency state from\n" +
		"`workflow_proposal_dependency_status` (`dependencies_blocked` > 0 means approval will not\n" +
		"start the run until a blocked dependency is fixed):\n\n" +
		"```sql\n" + ownerInputProposalsSQL + "\n```\n\n" +
		"Runs waiting on the owner, newest first, with the current step's title:\n\n" +
		"```sql\n" + ownerInputRunsSQL + "\n```\n\n" +
		"Workflow schedules an agent made or changed, which fire nothing until the owner approves them\n" +
		"(`pending_approval`, or staged `paused` with `approved_at IS NULL`):\n\n" +
		"```sql\n" + ownerInputSchedulesSQL + "\n```\n\n" +
		"Links on this deployment (replace `<id>` with the row's `id`): review a proposal at\n" +
		"`" + origin + "/workflow-proposals/<id>`, reply to a waiting run at\n" +
		"`" + origin + "/workflow-runs/<id>`, approve a schedule at `" + origin + "/schedules/<id>`. Only\n" +
		"the owner acts there, in the browser.\n\n" +
		"To show a pending proposal in the chat (an MCP Apps host such as T3 Code), call\n" +
		"`show_proposal` with its `id`: the review card then frames inline Approve and Reject through a\n" +
		"freshly presigned `embedURL`. It writes nothing, so never re-propose or prefill a proposal just\n" +
		"to show it again, and never link `" + origin + "/embed/workflow-proposals/<id>` yourself: without\n" +
		"its signature that link is invalid by design.\n\n" +
		"Likewise, to show a schedule waiting for approval in the chat, call `show_schedule` with its\n" +
		"`id`: the card frames an inline Approve through a freshly presigned `embedURL`, which approves\n" +
		"only the version it shows. It writes nothing; never link\n" +
		"`" + origin + "/embed/workflow-schedules/<id>` yourself.\n"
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
