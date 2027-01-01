package web

import (
	"bytes"
	"encoding/json"
	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/workflow"
	"net/http"
	"strings"
)

func proposalMCPTools() []mcpTool {
	var schema map[string]any
	_ = json.Unmarshal(proposalSchema, &schema)
	return []mcpTool{
		{"comment_proposal", "Post an answer or comment in a proposal discussion. Include questionId to complete a dispatched answer job idempotently. Read workflow_proposal_comments and workflow_proposal_question_status with query first. Does not approve or change workflows.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "text"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "text": map[string]any{"type": "string", "minLength": 1, "maxLength": 20000}, "questionId": map[string]any{"type": "integer", "minimum": 1, "description": "Optional dispatched reviewer question id; links one answer and completes its job"}}}, map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}, nil},
		{"propose_mutation", "Propose creating, replacing or deleting a workflow, changing several workflows or several schedules in one request, asking the owner to pause, resume, run or delete one schedule, starting a workflow run, or creating, updating or deleting a bot or one of its routines (pause and resume included), changing a model group, or turning a provider's plan on or off, after approval, or at once when an agent approval token sent as the X-Intelligence-Agent-Token header covers it. Schedule proposals always need the owner. For a schedule action, external cards also require the owner’s password in Intelligence’s frame. Returns id, status, approvalURL, and (while pending with PUBLIC_URL configured) a 24h presigned embedURL scoped to that proposal for inline MCP App approval without cookies; without PUBLIC_URL, review pending proposals at approvalURL in a signed-in browser. Call propose_mutation_help first.", schema, map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}, mcpUIToolMeta()},
		{"withdraw_mutation", "Withdraw this MCP token's pending proposal with a required reason; cannot withdraw another token's or host's proposal.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id", "reason"}, "properties": map[string]any{"id": map[string]any{"type": "string"}, "reason": map[string]any{"type": "string", "minLength": 1, "maxLength": 2000}}}, map[string]any{"readOnlyHint": false, "destructiveHint": false, "idempotentHint": false, "openWorldHint": false}, nil},
		{"show_proposal", "Show an existing workflow proposal in this account again, by id or unique prefix, for the human to review: when they ask to see a proposal or what still needs their input, call this for each pending proposal instead of proposing it again. Returns id, status (workflow_proposal_status.effective_status), approvalURL and, while the proposal is pending and PUBLIC_URL is configured, a fresh 24h presigned embedURL scoped to that proposal, so the MCP App card frames inline Approve and Reject. For a schedule action, either decision needs the owner’s password in the external frame or their signed-in session in Bots. It creates no proposal and changes no proposal or suggested edit.", map[string]any{"type": "object", "additionalProperties": false, "required": []string{"id"}, "properties": map[string]any{"id": map[string]any{"type": "string", "maxLength": 36, "description": "workflow_proposals.id, or a unique prefix of it"}}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, mcpUIToolMeta()},
		{"propose_mutation_help", "Workflow mutation schema, full example, review/undo rules, SQL discovery guidance and the queries and links for what needs owner input.", map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}}, map[string]any{"readOnlyHint": true, "destructiveHint": false, "idempotentHint": true, "openWorldHint": false}, nil},
	}
}

func (a *app) mcpProposalCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, acct accounts.Account, proposer, name string, args json.RawMessage) {
	parse := func(target any) error {
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		dec := json.NewDecoder(bytes.NewReader(args))
		dec.DisallowUnknownFields()
		return decodeMCP(dec, target)
	}
	var result any
	var err error
	switch name {
	case "comment_proposal":
		var req struct {
			ID         string `json:"id"`
			Text       string `json:"text"`
			QuestionID int64  `json:"questionId,omitempty"`
		}
		if err := parse(&req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		switch {
		case req.QuestionID < 0:
			mcpError(w, id, -32602, "invalid questionId")
			return
		case req.QuestionID > 0:
			err = a.wf.AnswerProposal(r.Context(), acct.ID, req.ID, req.QuestionID, proposer, req.Text)
		default:
			err = a.wf.Comment(r.Context(), acct.ID, req.ID, proposer, req.Text)
		}
		result = map[string]string{"id": req.ID, "status": "posted"}
	case "propose_mutation_help":
		if err := parse(&struct{}{}); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		example := workflow.Starting
		example.Host = "your-host"
		pool, poolErr := a.store.Reader(r.Context(), acct)
		if poolErr != nil {
			mcpError(w, id, -32603, "reader unavailable")
			return
		}
		rows, readErr := runReadonly(r.Context(), a.cfg, pool, sqlRequest{Query: "SELECT host FROM host_keys ORDER BY host LIMIT 1", Limit: 1})
		if readErr != nil {
			mcpError(w, id, -32603, "host lookup unavailable")
			return
		}
		if len(rows.Rows) > 0 {
			example.Host = rows.Rows[0][0].(string)
		}
		result = map[string]any{"description": proposalHelp, "ownerInput": ownerInputGuide(requestOrigin(a.cfg, r)), "schema": proposalSchema, "example": map[string]any{"operation": "create", "summary": "Add a task workflow", "workflow": map[string]any{"name": "Task workflow", "description": "", "definition": example}}}
	case "propose_mutation":
		var req workflow.ProposalRequest
		if err := parse(&req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		var res proposedAnswer
		propCtx := workflow.WithProposalFilerAgent(r.Context(), r.Header.Get(workflow.AgentHeader))
		var with workflow.Preapproval
		if with, err = a.tokenPreapproval(r, acct.ID); err != nil {
			break
		}
		if res, err = a.propose(propCtx, r, acct.ID, proposer, req, with); err == nil {
			if res.Status == "pending" {
				res.EmbedURL = a.embedProposalURL(r, acct.ID, res.ID)
			}
			result = res
		}
	case "show_proposal":
		var req struct {
			ID string `json:"id"`
		}
		if err := parse(&req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		result, err = a.mcpShowProposal(r, acct.ID, req.ID)
	case "withdraw_mutation":
		var req struct {
			ID     string `json:"id"`
			Reason string `json:"reason"`
		}
		if err := parse(&req); err != nil {
			mcpError(w, id, -32602, err.Error())
			return
		}
		err = a.wf.Withdraw(r.Context(), acct.ID, proposer, req.ID, req.Reason)
		result = map[string]string{"id": req.ID, "status": "withdrawn"}
	}
	if err != nil {
		mcpResult(w, id, map[string]any{"isError": true, "content": []any{map[string]string{"type": "text", "text": err.Error()}}})
		return
	}
	body, _ := json.Marshal(result)
	mcpResult(w, id, map[string]any{"isError": false, "structuredContent": result, "content": []any{map[string]string{"type": "text", "text": string(body)}}})
}

// botShapeNames and botColorNames are what a bot's character is made of, for the help.
var botShapeNames, botColorNames = strings.Join(bot.AvatarShapes, ", "), strings.Join(bot.AvatarColors, ", ")

var proposalHelp = `One proposal changes one workflow, changes several workflows or several schedules together, requests one schedule action, starts one run, creates/updates/deletes/brings back one bot, posts one message in Channels, or changes one routine, model group or provider plan, atomically. ` +
	`For bots: operation=bot_create requires bot {slug, ` +
	`name, ` +
	`avatarShape?, ` +
	`avatarColor?, ` +
	`emoji?, ` +
	`role?, ` +
	`primary?, ` +
	`template?, ` +
	`modelGroup?, ` +
	`bgModelGroup?, ` +
	`preferModel?, ` +
	`bgPreferModel?, ` +
	`reflectEnabled?, ` +
	`reflectEveryHours?, ` +
	`provider?, ` +
	`model?, ` +
	`thinking?, ` +
	`bgProvider?, ` +
	`bgModel?, ` +
	`bgThinking?, ` +
	`runtime?, ` +
	`host?, ` +
	`repo?, ` +
	`repoUrl?, ` +
	`notifyPolicy?, ` +
	`maxTurns?, ` +
	`turnLimitMinutes?, ` +
	`maxGoals?, ` +
	`ownerMain?, ` +
	`quietHours?, ` +
	`files?} ` +
	`(with no botId/` +
	`botSlug/` +
	`baseUpdatedAt; ` +
	`ownerMain defaults to true except when turns share a Paseo checkout, and false starts it off; ` +
	`new bots default to maxTurns: 2 so they chat while working with 1 place always reserved for chat, or pass maxTurns: 1 for a single-lane bot such as a canary); ` +
	`avatarShape ` +
	`and avatarColor are the bot's character in the Bots app: a shape (` + botShapeNames + `) ` +
	`and a colour (` + botColorNames + `), or empty for the one from its slug; ` +
	`operation=bot_update requires botId ` +
	`or botSlug ` +
	`(or botIds, to propose the same change for several bots at once, all or none), ` +
	`optional baseUpdatedAt (RFC 3339 optimistic concurrency check against bots.updated_at), ` +
	`and bot (partial patch of any bot fields, ` +
	`turnLimitMinutes (how long one of its chat, routine or topic turns may run before it is stopped, 15 to 240; 0 for the default, 20), ` +
	`maxTurns (how many of its turns run at once, 1 to 20; new bots default to 2, existing bots with NULL stay at 1, ` +
	`and 0 resets to the legacy default of 1 on update; e.g. {"maxTurns": 3} lets it chat while a goal and a routine run), ` +
	`maxGoals (how many goals it works on at once, 1 to 5, the others wait, oldest first; 0 for the default, 2; one while its turns share a checkout, whatever is set), ` +
	`ownerMain (true makes its main chat only the owner and the bot: other bots', agents' and Intelligence's messages, ` +
	`goals and routines go to one background thread, which reaches the owner only with a reason; false turns it off and loses nothing), ` +
	`allowEmergencyNotices (true lets it send --urgency emergency notices, which sound on the phone even at night; only the owner can approve turning it on) and ` +
	`preferModel / ` +
	`bgPreferModel (true runs the fixed provider/model whenever it can and the model group only as its backup, ` +
	`for chat / for routines; it needs both; false asks the group first; e.g. {"modelGroup": "s_tier_model", ` +
	`"preferModel": true} gives a bot on a fixed model a backup), ` +
	`reflectEnabled (true has the bot go over its recent chats and failures in the background, silently, and tidy its own memory and skills) and ` +
	`reflectEveryHours (at most once in this many hours, 1 to 168; 24 by default) included, ` +
	`plus optional files map ` +
	`and deleteFiles list); ` +
	`operation=bot_delete requires botId ` +
	`or botSlug ` +
	`and optional baseUpdatedAt ` +
	`(with no bot payload); ` +
	`operation=bot_unarchive brings an archived (deleted) bot back as it was (chat, files, settings, status and the routines that ended with it; ` +
	`not its goals, canceled turns or access) ` +
	`and requires botId ` +
	`(or botSlug when only one archived bot had it), ` +
	`optional baseUpdatedAt ` +
	`and optional bot {slug} (a new slug, for when a live bot has its own now). ` +
	`Approving a bot proposal applies it atomically (including primary promotion, model groups, runtime and files) and records bot_id; ` +
	`Undo restores the prior bot state and files (or un-archives a deleted bot, or archives a brought-back one again) unless the bot changed since approval. ` +
	`For Channels (the topics where the owner and the bots talk): operation=channel_post requires post, which starts a topic with {channel (comms_channels.slug), topic (its title), text, refs?, owner? (the slug of the bot that is to carry it)} or replies in one with {topicId (comms_topics.id), text, refs?}. ` +
	`refs are what it rests on: {kind: owner_message, run or proposal, id} or {kind: page, bot, path}. ` +
	`Only the account owner approves it, and may edit it first: ` +
	`it is posted in the owner's name, says that the filer wrote it and the owner approved it, wakes each bot it mentions with @slug, only tells one mentioned with @_slug, ` +
	`and with no mention in a reply wakes the bots that wait there for the owner to answer, else the bot that carries the topic or wrote there last. ` +
	`A new topic is refused while one of that title is open in the channel: reply there. ` +
	`Approval posts once, records after_state {topicId, messageId, link, wakes} and comms_messages.proposal_id, and has no Undo. ` +
	`For a bot's routines (read bot_routines and bot_routine_status), which need no agent token to propose: operation=bot_routine_create requires botId or botSlug and routine {name, instructions, and one cadence: cron with tz, every (30m, 2h) or at (RFC 3339) with optional tooLateAfter; host?, gateCommand?, isolatedSession?, overlapPolicy? (skip|queue), modelClass? (background|foreground), maxConsecutiveFailures?, postsToMain?, status?}; ` +
	`operation=bot_routine_update requires botId or botSlug, routineId and routine with only what changes, e.g. {"operation":"bot_routine_update","botSlug":"scout","routineId":"<bot_routines.id>","summary":"Pause the hourly check","routine":{"status":"paused"}} ("active" resumes it); ` +
	`operation=bot_routine_delete requires botId or botSlug and routineId. ` +
	`It goes stale when the routine's settings change, not when it runs. ` +
	`Every bot may change its own routines without the owner: it uses intelligence bot routine in its turn, or files the proposal with the intelligence CLI there, and it is applied at once and recorded (status applied, pre_approval own_routine). ` +
	`Through MCP, for another bot's routine, or for postsToMain, a proposal waits for the owner. ` +
	`An agent that the owner gave a token for one bot's routines (bot_routine_edit), one model group (model_group_edit) or one provider's plan (plan_edit) has such a change applied at once: it sends the token with the proposal, or uses intelligence agent-token propose <file>. ` +
	`For model groups (read model_groups and model_group_members): operation=model_group_create requires modelGroup {name, members}; ` +
	`operation=model_group_update requires modelGroupId (id or token), modelGroup {name?, members?} (members replaces the whole list, in order) and optional baseRevision (model_groups.revision); ` +
	`operation=model_group_delete requires modelGroupId. ` +
	`A member is {provider, model, thinking?, login, longWindow, eligibleUntil?, enabled?}, checked as in the Model groups editor. ` +
	`operation=plan_update requires plan {provider, enabled} and turns agents of that provider on or off for the whole server (settings, scope provider; ` +
	`only the server's first account). ` +
	`All of these support Undo unless what they changed has changed since. ` +
	`For workflows: operation=run requires workflowId ` +
	`and input (the full task); ` +
	`baseVersion is optional, and the current complete workflow is snapshotted when proposed. ` +
	`Do not send workflow for run proposals. ` +
	`Optional host (run proposals only) starts the run on the one of the account's hosts you name and keeps it there (workflow_proposals.host); ` +
	`name one only when the work needs that computer. ` +
	`Empty means the machine with the project that has the most room. ` +
	`A project is matched across hosts by its GitHub origin and runs in the host's own folder for it. ` +
	`A burst devbox (hosts.ephemeral) has no PDW or vault login: name one only for work that needs none; the response then carries a warning, and the reviewer sees it before approving. ` +
	`It creates no run or launch command before approval. ` +
	`Approval refuses drift, starts exactly one run and records started_run_id; repeat approval cannot create another. ` +
	`Run proposals cannot be undone; cancel the resulting run separately using browser controls. ` +
	`input is only valid for run proposals. ` +
	`operation=create requires workflow {name, ` +
	`description, ` +
	`definition}; ` +
	`operation=update requires workflowId, ` +
	`baseVersion ` +
	`and a complete replacement workflow; ` +
	`operation=delete requires workflowId ` +
	`and baseVersion, ` +
	`with no workflow. ` +
	`When one decision is about several workflows, file operation=workflow_update once with workflows: [{workflowId, ` +
	`baseVersion, ` +
	`workflow}] ` +
	`(1 to 20, each as operation=update takes it, with no workflowId, baseVersion or workflow outside the list); ` +
	`when it is about several schedules, file operation=schedule_update once with schedules: [{scheduleId, ` +
	`baseRevision?, ` +
	`schedule}] ` +
	`(1 to 20; schedule is a partial patch with the fields of PUT /api/workflow-schedules/{id}: name, ` +
	`input, ` +
	`workflowId, ` +
	`host, ` +
	`repo, ` +
	`modelGroup or provider/model/thinking, ` +
	`cron, ` +
	`timezone, ` +
	`every, ` +
	`at, ` +
	`overlap, ` +
	`queuePriority, ` +
	`catchUp, ` +
	`maxRuns, ` +
	`expiresAt, ` +
	`source, ` +
	`runsMayEnd; ` +
	`baseRevision guards against workflow_schedules.revision). ` +
	`Either is one request with one summary, whose card shows the change of each item: approval applies all of them or none, ` +
	`a change of any one since makes the whole proposal stale, and Undo restores them together. ` +
	`Only the owner approves a schedule_update. For one schedule use operation=schedule_pause, schedule_resume, schedule_run or schedule_delete with scheduleId, summary and optional baseRevision (workflow_schedules.revision). Include proposedBy and reason. ` +
	`The same pending action returns the existing proposal. Only the owner decides. Resume and Run now require prior schedule approval and no pending host or model change. ` +
	`Pause and Delete can be requested while a change waits. Delete also works before first approval. Neither approves any change. An approved staged schedule stays paused until the owner resumes it or approves schedule_resume. ` +
	`Run now uses the saved input and overlap rule. Delete removes firing history and keeps runs. Only pause and resume support Undo. These actions exclude ended schedules. ` +
	`For schedule_update, resolve outstanding approvals first. Ended schedules and a model variant beside its source workflow are refused. ` +
	`summary is safe Markdown (up to 2000 bytes); ` +
	`make the first line say in plain words what changes for the owner, with no settings names (e.g. "Send the weekly summary on Mondays", ` +
	`not "schedule_cron: 0 9 * * 1"), then explain why. ` +
	`Read workflow_proposal_comments ordered by id to see reviewer questions. ` +
	`Reviewer questions automatically dispatch answer agents. ` +
	`Answer with comment_proposal {id,` +
	`questionId,` +
	`text}; ` +
	`text is safe Markdown, up to 20000 bytes. ` +
	`The questionId links one answer idempotently to its dispatch job; omit it for a standalone comment. ` +
	`Agent comments do not dispatch more agents or approve changes. ` +
	`Read workflows and workflow_versions using query first; preserve fields you do not intend to change. ` +
	`definition.orchestrator ` +
	`and definition.project (mode match) ` +
	`each take a modelGroup (a model group's token; ` +
	`read model_groups) instead of provider, ` +
	`model, ` +
	`thinking ` +
	`and serviceTier: never both. ` +
	`definition uses the existing workflow format (host, ` +
	`trigger, ` +
	`optional apiTrigger, ` +
	`project, ` +
	`orchestrator, ` +
	`steps, ` +
	`optional email ` +
	`or voiceMemo, ` +
	`and priority; ` +
	`trigger is task, ` +
	`manual, ` +
	`email ` +
	`or voice_memo, and ` +
	`apiTrigger: true enables triggering via scoped workflow API keys alongside the primary trigger). ` +
	`project.mode is match (finder agent), ` +
	`fixed (single directory), ` +
	`or map (deterministic routing using ` +
	`routes: [{keys, ` +
	`directory, ` +
	`slug?}] ` +
	`and optional treeSource: {directory, ` +
	`path}). ` +
	`Without treeSource, map matches only direct exact keys in leading YAML frontmatter (contract_ids ` +
	`or keys) and refuses any caller-supplied hierarchy. ` +
	`With treeSource, input must include contract_tree ` +
	`and a 40-hex outline_commit_sha; ` +
	`Intelligence dispatches read_git_file on the host (doesn't change the checkout; refreshes the origin tracking ref), ` +
	`verifies outline_commit_sha is on origin's default branch and that treeSource.path at outline_commit_sha matches the current tip of ` +
	`origin's default branch (refusing stale/changed outlines), checks every node and parent link in contract_tree against Git, ` +
	`and walks the verified tree most-specific-first. ` +
	`Map mode fails closed (HTTP 400 before creating a run) on unmapped keys, multi-repository batches, unverified ancestor chains, ` +
	`tree/Git mismatches, stale or off-main commits, unreported host repositories, or caller-supplied repository fields. ` +
	`priority is normal (wait for host capacity) ` +
	`or immediate (skip the capacity queue); ` +
	`empty or omitted priority stays Automatic in the saved definition and resolves to immediate for email and voice_memo triggers, normal otherwise. ` +
	`workflow_runs.priority snapshots the effective priority at run creation; join workflow_versions to read the configured setting. ` +
	`runtime is optional: omit it or use v1 ` +
	`or paseo (agents run on the host's Paseo daemon, the default; refused while the server has WORKFLOW_HOST_RUNTIME off); ` +
	`v2 ` +
	`or container runs each run in its own container and starts only while the server has WORKFLOW_CONTAINER_RUNTIME on. ` +
	`A V2 workflow may leave host empty (any container host), ` +
	`its fixed project's directory is the repository's https URL, ` +
	`a map's route directories are repositories' https URLs (one repository however it is spelled; ` +
	`a treeSource is a checkout on any host of the account's, read and verified there before the run and never given to its container, and the routed repository is pinned on the run), ` +
	`and its runs and run proposals take dependsOn as V1's do; ` +
	`a V2 run proposal's repo is the repository's https URL (https://github.com/<owner>/<repo>), a GitHub ssh remote, ` +
	`or a directory one of the account's hosts reports, which is resolved to its origin's https URL when proposed. ` +
	`driver (V2 only, optional) is orchestrator (default LLM orchestrator) or direct (Go-driven 3-step V2 coding state machine with zero LLM orchestrator tokens: Build + deterministic checks, one fresh combined Reviewer, Risk sign-off + Git-proxy merge queue). ` +
	`direct (when driver is direct, optional) configures {builder?, reviewer?, maxCheckRetries? (1..3), maxReviewSendBacks? (1..2), buildTokenCap?, reviewTokenCap?, checks?}. ` +
	`signoff (V2 only) is none, ` +
	`risk ` +
	`or always. ` +
	`pdw (V2 only) sets the PDW access its runs ask for: ` +
	`omitted, its runs get read-only PDW by default, or full access while the owner's PDW settings give it, and their agents read the start-here skill with the pdw CLI at startup; ` +
	`"read" keeps them read-only whatever those settings say; ` +
	`"write" asks for read and write; ` +
	`"none" opts out (no PDW route, no request). ` +
	`Each run requests the account's pdw secret catalog entry with that access and reaches PDW only through its own gateway route, ` +
	`and gets it only where the account owner's grant allows it: the default grants nothing. ` +
	`secrets (V2 only, optional, at most 20) lists secret catalog proxy entries by name (acme/STRIPE_KEY), whatever pdw says: ` +
	`each run requests them and its agents call the entry's API through the gateway at $INTELLIGENCE_SECRETS_URL/<name>/<path>, ` +
	`which injects the value only where the account owner's grant allows it; the value never enters the container. ` +
	`resources (V2 only, optional) is the size of each run's container: {"cpus": 2, ` +
	`"memoryMB": 8192, ` +
	`"diskGB": 40}; ` +
	`any part left out takes the default (1 CPU, ` +
	`4096 MB, ` +
	`20 GB), and a run no host of the pool could ever fit is refused (409) when it starts. ` +
	`A V2 run's agents reach an SSH target with intelligence ssh only under an SSH grant the account owner makes for that run; no workflow field creates one. ` +
	`workflow_runs.runtime snapshots it at run creation, and ` +
	`workflow_runs.repo_url is a V2 run's github.com/<owner>/<repo>, which the secret broker authorizes the run's git credential against. ` +
	`Steps contain id, ` +
	`kind, ` +
	`title, ` +
	`instructions and, on signoff steps only, ` +
	`an optional requireHumanSignoff boolean that enforces in code an ask followed by an explicit typed human browser-session approval action ` +
	`in Intelligence (refusing plain-text or rejection replies, email replies, API-key replies, API-key steering on that step, ` +
	`replayed earlier approvals, and skips) before advancing (insert model group tokens such as {{frontier_model}} into instructions); ` +
	`orchestrator contains provider, ` +
	`model, ` +
	`thinking and, ` +
	`for codex only, an optional serviceTier (priority ` +
	`or ultrafast; omit it for the default speed). ` +
	`The example includes a valid complete definition. ` +
	`For pending proposals when PUBLIC_URL is configured, propose_mutation and proposal-targeted workflow_prefill also return a presigned embedURL (scoped to that account and proposal, valid for 24 hours) ` +
	`so the human can approve or reject in the MCP App. For schedule_pause, schedule_resume, schedule_run and schedule_delete, the link alone cannot decide. ` +
	`Both decisions require the owner’s password in Intelligence’s external panel or their signed-in session in Bots. Never ask for a password in chat. ` +
	`For other proposals, whoever holds the MCP token can approve or reject via embedURL. Leave all decisions to the human. ` +
	`When PUBLIC_URL is not configured, the owner reviews pending proposals at approvalURL in a signed-in browser. Pre-approval works with or without PUBLIC_URL. ` +
	`To show an existing proposal again, call show_proposal {id}: it writes nothing and returns a fresh embedURL while the proposal is pending. ` +
	`Proposals expire after seven days. ` +
	`Review/undo conflicts if current state differs from the stored snapshot. ` +
	`Read/list proposals with query against workflow_proposals (before_state, ` +
	`proposed_state, ` +
	`after_state, ` +
	`status, ` +
	`expires_at, ` +
	`undo_state, ` +
	`undone_at). ` +
	`withdraw_mutation requires id ` +
	`and reason, and takes back a pending proposal from this same MCP token. ` +
	`propose_mutation accepts optional proposedBy (Paseo agent identity), ` +
	`runId (workflow run identity), ` +
	`and replacesId; replacement atomically withdraws this MCP token's old pending, unexpired proposal with a recorded reason. ` +
	`Setting the default workflow is not proposable; updates preserve the default while the trigger remains task. ` +
	`To have a change applied at once under a grant the owner already made, send the agent approval token as the header X-Intelligence-Agent-Token of the MCP request ` +
	`(never as an argument, and never in a proposal's text), with who uses it in the header X-Paseo-Agent-Id: a Paseo agent id, claude-session:<session id> or codex-session:<thread id>; ` +
	`a client that cannot set headers files with the CLI instead: intelligence workflow propose <file> --auto-approve [--token <id>]. ` +
	`When the token covers all of the change (launch: runs of its workflows; ` +
	`create: a new workflow or, with scope all, a non-primary bot; ` +
	`bot_edit, bot_delete, bot_unarchive: bots with scope all; ` +
	`proposal-auto-approve: runs in its repository or workflows; ` +
	`proposal-auto-approve-privileged: changes to workflows there), ` +
	`the answer has status applied, autoApproved true, agentTokenId, grant and startedRunId, workflowId or botId; ` +
	`the proposal, its snapshots and Undo are kept as for any other. ` +
	`No operation changes a bot's routine: a token with bot_edit does that on the bot's own routes, ` +
	`and the change is then on record here as a bot_update with routine in its snapshots, without Undo. ` +
	`Without a token, or outside what it covers, the proposal waits (status pending, with autoApprovalNote when a token was shown). ` +
	`autoApprove true claims the approval: the request is refused and nothing is filed when no grant covers it. ` +
	`autoApprove false has the owner review it all the same. ` +
	`Only the owner approves proposals for the built-in repository setup workflow and its variants. ` +
	`Never pre-approved: secret slots, automatic triggers, secrets or data access, another project, host or runtime, a changed sign-off, and any schedule proposal. ` +
	`A workflow_update is pre-approved only when the grant covers the change of every workflow in it. ` +
	`idempotencyKey (or the Idempotency-Key header) makes a retry safe: the same request with the same key returns the first proposal (replayed true) and starts nothing twice. ` +
	`There is no MCP tool to approve, reject or undo a proposal (undo always requires a signed-in browser).`

var proposalSchema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":[` +
	`"operation",` +
	`"summary"` +
	`],"properties":{` +
	`"ownerNeed":{"type":"string","enum":[` +
	`"money",` +
	`"access",` +
	`"message",` +
	`"destructive",` +
	`"security",` +
	`"other"` +
	`],"description":"Set for a run that needs its owner's decision immediately."},` +
	`"operation":{"type":"string","enum":[` +
	`"create",` +
	`"update",` +
	`"delete",` +
	`"run",` +
	`"workflow_update",` +
	`"schedule_update","schedule_pause","schedule_resume","schedule_run","schedule_delete",` +
	`"bot_create",` +
	`"bot_update",` +
	`"bot_delete",` +
	`"bot_unarchive",` +
	`"channel_post",` +
	`"bot_routine_create",` +
	`"bot_routine_update",` +
	`"bot_routine_delete",` +
	`"model_group_create",` +
	`"model_group_update",` +
	`"model_group_delete",` +
	`"plan_update"` +
	`]},` +
	`"summary":{"type":"string","minLength":1,"maxLength":2000},` +
	`"reason":{"type":"string","maxLength":500,"description":"Optional short plain reason: which request of the owner's this proposal belongs to"},` +
	`"workflowId":{"type":"string","description":"Workflow UUID, required for update/` +
	`delete/` +
	`run"},` +
	`"baseVersion":{"type":"integer","minimum":1,"description":"Current workflows.version, required for update/` +
	`delete; ` +
	`optional drift guard for run"},` +
	`"input":{"type":"string","minLength":1,"maxLength":1048576,"description":"Full task input, required only for operation=run; quoted for review, never executed before approval"},` +
	`"workflow":{"type":"object","additionalProperties":false,"required":[` +
	`"name",` +
	`"definition"` +
	`],"properties":{` +
	`"name":{"type":"string","maxLength":100},` +
	`"description":{"type":"string"},` +
	`"definition":{"type":"object","description":"Full workflow definition; call propose_mutation_help for a valid example, or read workflow_versions.definition with query"}}},` +
	`"workflows":{"type":"array","minItems":1,"maxItems":20,"description":"workflow_update only: the workflows it changes with one summary and one decision, all of them or none","items":{"type":"object","additionalProperties":false,"required":[` +
	`"workflowId",` +
	`"baseVersion",` +
	`"workflow"` +
	`],"properties":{` +
	`"workflowId":{"type":"string","description":"Workflow UUID"},` +
	`"baseVersion":{"type":"integer","minimum":1,"description":"Current workflows.version"},` +
	`"workflow":{"type":"object","additionalProperties":false,"required":[` +
	`"name",` +
	`"definition"` +
	`],"properties":{` +
	`"name":{"type":"string","maxLength":100},` +
	`"description":{"type":"string"},` +
	`"definition":{"type":"object","description":"Full replacement definition, as for operation=update"}}}}}},` +
	`"scheduleId":{"type":"string","format":"uuid","description":"Required for schedule_pause, schedule_resume, schedule_run and schedule_delete"},` +
	`"schedules":{"type":"array","minItems":1,"maxItems":20,"description":"schedule_update only: the workflow schedules it changes with one summary and one decision, all of them or none","items":{"type":"object","additionalProperties":false,"required":[` +
	`"scheduleId",` +
	`"schedule"` +
	`],"properties":{` +
	`"scheduleId":{"type":"string","description":"workflow_schedules.id"},` +
	`"baseRevision":{"type":"integer","minimum":1,"description":"Optional drift guard: current workflow_schedules.revision"},` +
	`"schedule":{"type":"object","description":"Partial patch, the fields of PUT /api/workflow-schedules/{id}, e.g. {\"cron\":\"30 7 * * 1\"}"}}}},` +
	`"botId":{"type":"string","description":"Bot UUID or slug, required for bot_update/` +
	`bot_delete/` +
	`bot_unarchive ` +
	`and bot_routine_* ` +
	`(or use botSlug)"},` +
	`"botSlug":{"type":"string","description":"Bot slug, alternative to botId"},` +
	`"botIds":{"type":"array","minItems":1,"maxItems":100,"items":{"type":"string"},"description":"bot_update only, in place of botId: several bots (UUIDs or slugs) that get the same change with one summary, one proposal each, for all of them or none. ` +
	`The answer lists them in proposals; id, ` +
	`approvalURL ` +
	`and embedURL are the first one's, and approvalURL shows them together"},` +
	`"baseUpdatedAt":{"type":"string","description":"Optional RFC 3339 bots.updated_at optimistic concurrency guard for bot_update/` +
	`bot_delete/` +
	`bot_unarchive"},` +
	`"bot":{"type":"object","description":"Bot specification for bot_create, ` +
	`or partial patch (including optional files ` +
	`and deleteFiles) for bot_update, ` +
	`or optional {slug} for bot_unarchive"},` +
	`"post":{"type":"object","additionalProperties":false,"required":["text"],"description":"channel_post only: the message, posted in the owner's name once they approve. Give channel and topic to start a topic, or topicId to reply in one","properties":{` +
	`"channel":{"type":"string","description":"The channel's slug (comms_channels.slug), for a new topic"},` +
	`"topic":{"type":"string","description":"The new topic's title"},` +
	`"title":{"type":"string","description":"Another name for topic"},` +
	`"topicId":{"type":"string","description":"UUID of the topic to reply in (comms_topics.id)"},` +
	`"text":{"type":"string","minLength":1,"maxLength":65536,"description":"Markdown. @slug wakes that bot, @_slug only tells it"},` +
	`"refs":{"type":"array","maxItems":10,"items":{"type":"object","additionalProperties":false,"required":["kind"],"properties":{` +
	`"kind":{"type":"string","enum":["owner_message","run","proposal","page"]},"id":{"type":"string"},"bot":{"type":"string"},"path":{"type":"string"}}}},` +
	`"owner":{"type":"string","description":"Slug of the bot that is to carry the topic"}}},` +
	`"routineId":{"type":"string","description":"bot_routines.id, required for bot_routine_update/bot_routine_delete"},` +
	`"routine":{"type":"object","additionalProperties":false,"description":"New routine for bot_routine_create, or only what changes for bot_routine_update","properties":{"name":{"type":"string"},"instructions":{"type":"string"},"cron":{"type":"string"},"every":{"type":"string","description":"Duration such as 30m or 2h"},"at":{"type":"string","description":"RFC 3339 time to run once"},"tooLateAfter":{"type":"string"},"tz":{"type":"string"},"host":{"type":"string","description":"Computer it runs on; empty for its bot's"},"gateCommand":{"type":"string"},"isolatedSession":{"type":"boolean"},"overlapPolicy":{"type":"string","enum":["skip","queue"]},"modelClass":{"type":"string","enum":["background","foreground"]},"maxConsecutiveFailures":{"type":"integer","minimum":0,"maximum":100},"postsToMain":{"type":"boolean"},"status":{"type":"string","enum":["active","paused"]}}},` +
	`"modelGroupId":{"type":"string","description":"model_groups.id or token, required for model_group_update/model_group_delete"},` +
	`"baseRevision":{"type":"integer","minimum":1,"description":"Optional model_groups.revision or workflow_schedules.revision guard"},` +
	`"modelGroup":{"type":"object","additionalProperties":false,"description":"New model group, or what changes: name, or members (the whole list, in order)","properties":{"name":{"type":"string","maxLength":100},"members":{"type":"array","maxItems":100,"items":{"type":"object","additionalProperties":false,"required":["provider","model","login"],"properties":{"provider":{"type":"string"},"model":{"type":"string"},"thinking":{"type":"string"},"login":{"type":"string"},"longWindow":{"type":"string","description":"Longest usage_current.window_id of its quota pool"},"eligibleUntil":{"type":"string"},"enabled":{"type":"boolean"}}}}}},` +
	`"plan":{"type":"object","additionalProperties":false,"required":["provider","enabled"],"description":"plan_update: whether agents may be started with a provider, for the whole server","properties":{"provider":{"type":"string"},"enabled":{"type":"boolean"}}},` +
	`"proposedBy":{"type":"string","maxLength":500,"description":"Optional Paseo agent id or proposer label; authenticated credential remains authoritative"},` +
	`"runId":{"type":"string","maxLength":200,"description":"Optional workflow run id for attribution"},` +
	`"replacesId":{"type":"string","description":"Your pending proposal UUID to withdraw atomically when this proposal is created"},` +
	`"host":{"type":"string","maxLength":100,"description":"Optional, run proposals only: one of the account's hosts to start the run on instead of the workflow's, or \"auto\" to let the queue place it on any connected host with its repository and room; empty means the same, the one with the most room, and a named host is waited for"},` +
	`"repo":{"type":"string","maxLength":1000,"description":"Optional, run proposals only: explicit repository directory on the target host; skips the project finder for match-mode workflows"},` +
	`"autoApprove":{"type":"boolean","description":"Optional: true claims the owner's pre-approval (an agent approval token in the X-Intelligence-Agent-Token header) and is refused without one that covers this; ` +
	`false always waits for the owner; left out, it applies when covered and waits otherwise"},` +
	`"idempotencyKey":{"type":"string","maxLength":255,"description":"Optional: a key of yours for this request; sending the same request with it again returns the first proposal and does nothing twice"},` +
	`"dependsOn":{"type":"array","items":{"type":"string"},"description":"Optional, run proposals only: upstream run or run-proposal UUIDs to wait on after approval"},` +
	`"dependencyCondition":{"type":"string","enum":[` +
	`"on_success",` +
	`"on_any_finish"` +
	`],"description":"Optional, run proposals only: when dependencies are satisfied (default on_success)"},` +
	`"check":{"type":"string","maxLength":36,"description":"Optional: the id of the check that a bot's turn made before it files with its host's key (intelligence bot check); not looked at here"},` +
	`"secretSlots":{"type":"array","maxItems":10,"items":{"type":"object","additionalProperties":false,"required":[` +
	`"name"` +
	`],"properties":{` +
	`"name":{"type":"string","minLength":1,"maxLength":120},` +
	`"purpose":{"type":"string","maxLength":500},` +
	`"username":{"type":"string","maxLength":120},` +
	`"multiline":{"type":"boolean"}}},` +
	`"description":"Optional, run proposals only: metadata-only secret slots (never values) that the reviewer may optionally fill when approving"}` +
	`}}`)
