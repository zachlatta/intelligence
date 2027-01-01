package web

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/caller"
)

// The audit log page (GET /audit, linked from Account): audit_log, newest first, each row said in
// plain words. It reads with the account's read-only SQL role, as /api/sql would, and changes
// nothing: nobody can edit or delete a row.

//go:embed audit.html
var auditHTML string

var auditTmpl = template.Must(template.New("audit").Funcs(localFuncs).Parse(auditHTML + layoutHTML))

const auditPageSize = 100

// auditPageSQL is a page of the log. A run's own steps (every move its orchestrator makes) are most
// of it and are on the run's page, so they are left out unless asked for ($5) or searched by object.
// $1 is an object's id or part of its name, $2 and $3 an actor kind and id, $4 the event the page
// before this one ended with. It picks the page's rows first and reads what they say after: the view
// puts a summary together for every row that it is asked one of, which is what takes long.
const auditPageSQL = `WITH after AS (SELECT created_at, event_id FROM audit_log WHERE event_id = $4),
page AS MATERIALIZED (
	SELECT created_at, event_id FROM audit_log
	WHERE ($1 = '' OR object_id = $1 OR strpos(lower(object_id), lower($1)) > 0
			OR source = 'audit_events' AND strpos(lower(coalesce(summary->>'name', '')), lower($1)) > 0) -- no other trail names its object there
		AND ($2 = '' OR actor_kind = $2) AND ($3 = '' OR actor_id = $3)
		AND ($5 OR $1 <> '' OR source <> 'workflow_run_events' OR action = ANY($6))
		AND ($4 = '' OR (created_at, event_id) < (SELECT created_at, event_id FROM after))
	ORDER BY created_at DESC, event_id DESC
	LIMIT $7)
SELECT event_id, created_at, actor_kind, actor_id, action, object_type, object_id, result, summary, deleted_counts,
	coalesce(session_id::text, ''), device, client_addr
FROM audit_log
WHERE created_at BETWEEN (SELECT min(created_at) FROM page) AND (SELECT max(created_at) FROM page) AND event_id = ANY(ARRAY(SELECT event_id FROM page))
ORDER BY created_at DESC, event_id DESC`

// auditRunActions are the run events a person or an agent caused, not the run's own steps.
var auditRunActions = []string{"workflow_run.reply", "workflow_run.input", "workflow_run.cancel", "workflow_run.resume", "workflow_run.retried",
	"workflow_run.signoff_approved", "workflow_run.denied", "workflow_run.moved", "workflow_run.secret_stored", "workflow_run.secrets_dismissed"}

// auditActorKinds are the kinds of actor the page filters by, as it names them.
var auditActorKinds = []struct{ Kind, Label string }{
	{audit.ActorBrowser, "You, in a browser"},
	{audit.ActorHostKey, "Hosts"},
	{audit.ActorAgentToken, "Agents with an approval token"},
	{audit.ActorBotTurn, "Bots"},
	{audit.ActorMCP, "MCP clients"},
	{audit.ActorAPIKey, "API keys"},
	{audit.ActorServer, "Intelligence itself"},
	{audit.ActorAnonymous, "Not signed in"},
	{audit.ActorUnknown, "Not recorded"},
}

// auditWords are an action as done, and as tried ("tried to ..."), where %s is its object. An action
// without words here is named as it is.
var auditWords = map[string][2]string{
	"account.create":                        {"created the account", "create an account"},
	"account.password_change":               {"changed the account password", "change the account password"},
	"session.sign_in":                       {"signed in", "sign in"},
	"session.sign_out":                      {"signed out", "sign out"},
	"session.revoke":                        {"signed out another browser", "sign out another browser"},
	"session.revoke_all":                    {"signed out every browser", "sign out every browser"},
	"host.claim":                            {"added host %s", "add a host"},
	"host.remove":                           {"removed host %s", "remove host %s"},
	"host.archive":                          {"archived host %s", "archive host %s"},
	"host.unarchive":                        {"unarchived host %s", "unarchive host %s"},
	"host.command":                          {"sent host %s a command", "send host %s a command"},
	"host.update":                           {"changed host %s", "change host %s"},
	"host.admission_update":                 {"changed how much work host %s takes", "change how much work host %s takes"},
	"host.admission_clear":                  {"cleared the work limits of host %s", "clear the work limits of host %s"},
	"host_key.create":                       {"made a key for host %s", "make a key for host %s"},
	"host_key.replace":                      {"replaced the key of host %s", "replace the key of host %s"},
	"host_key.revoke":                       {"revoked the key of host %s", "revoke the key of host %s"},
	"agent_token.request":                   {"asked for agent token %s", "ask for an agent token"},
	"agent_token.approve":                   {"approved agent token %s", "approve agent token %s"},
	"agent_token.deny":                      {"denied agent token %s", "deny agent token %s"},
	"agent_token.claim":                     {"collected agent token %s", "collect agent token %s"},
	"agent_token.revoke":                    {"revoked agent token %s", "revoke agent token %s"},
	"agent_token.withdraw":                  {"withdrew the request for agent token %s", "withdraw the request for agent token %s"},
	"agent_token.use":                       {"used an agent token", "use an agent token that is not valid"},
	"mcp_token.create":                      {"created an MCP token", "create an MCP token"},
	"mcp_token.revoke":                      {"revoked an MCP token", "revoke an MCP token"},
	"mcp_token.use":                         {"used an MCP token", "use an MCP token that is not valid"},
	"approval_link.use":                     {"used an approval link", "use an approval link that is not valid"},
	"sql_token.create":                      {"created SQL token %s", "create a SQL token"},
	"sql_token.revoke":                      {"revoked SQL token %s", "revoke SQL token %s"},
	"gateway_token.create":                  {"created gateway token %s", "create a gateway token"},
	"gateway_token.revoke":                  {"revoked gateway token %s", "revoke gateway token %s"},
	"workflow_api_key.create":               {"created workflow API key %s", "create a workflow API key"},
	"workflow_api_key.revoke":               {"revoked workflow API key %s", "revoke workflow API key %s"},
	"device.register":                       {"turned on notifications on a device", "turn on notifications on a device"},
	"device.connect":                        {"connected device %s", "connect a device"},
	"device.remove":                         {"removed a device from notifications", "remove a device from notifications"},
	"device.auto_remove":                    {"removed a device that no longer takes notifications", "remove a device"},
	"gmail.connect":                         {"connected mailbox %s", "connect a mailbox"},
	"gmail.disconnect":                      {"disconnected mailbox %s", "disconnect mailbox %s"},
	"gmail.owners_update":                   {"changed whose email to %s starts work", "change whose email starts work"},
	"model_group.create":                    {"created model group %s", "create a model group"},
	"model_group.update":                    {"changed model group %s", "change model group %s"},
	"model_group.delete":                    {"deleted model group %s", "delete model group %s"},
	"devbox_allowed_work.add":               {"let a workflow use devboxes by itself", "let a workflow use devboxes by itself"},
	"devbox_allowed_work.remove":            {"stopped a workflow from using devboxes by itself", "stop a workflow from using devboxes"},
	"devbox.end":                            {"ended devbox %s", "end devbox %s"},
	"devbox.add_repo":                       {"added a repository to devbox %s", "add a repository to devbox %s"},
	"devbox_proposal.approve":               {"approved a devbox", "approve a devbox"},
	"devbox_proposal.deny":                  {"turned down a devbox", "turn down a devbox"},
	"devbox_image.register":                 {"registered devbox image %s", "register a devbox image"},
	"devbox_image.activate":                 {"made devbox image %s the one new devboxes install", "change which image new devboxes install"},
	"runtime_image.publish":                 {"published runtime image %s", "publish a runtime image"},
	"spending_limit.update":                 {"changed the devbox spending limits", "change the devbox spending limits"},
	"spending_limit.clear":                  {"cleared the devbox spending limits", "clear the devbox spending limits"},
	"spending_limit.waiting_budget":         {"reached a token limit", "go past a token limit"},
	"spending_limit.alert":                  {"passed a token limit", "go past a token limit"},
	"bot.create":                            {"created bot %s", "create a bot"},
	"bot.update":                            {"changed bot %s", "change bot %s"},
	"bot.delete":                            {"deleted bot %s", "delete bot %s"},
	"bot.restore":                           {"brought back bot %s", "bring back bot %s"},
	"bot_message.edit":                      {"changed message %s before its bot started on it", "change message %s"},
	"bot_message.remove":                    {"removed message %s before its bot started on it", "remove message %s"},
	"bot_alert_key.create":                  {"made device alert key %s", "make a device alert key"},
	"bot_alert_key.revoke":                  {"revoked device alert key %s", "revoke device alert key %s"},
	"bot_goal.update":                       {"changed goal %s", "change goal %s"},
	"bot_routine.create":                    {"created routine %s", "create a routine"},
	"bot_routine.update":                    {"changed routine %s", "change routine %s"},
	"bot_routine.delete":                    {"deleted routine %s", "delete routine %s"},
	"bot_routine.auto_pause":                {"paused routine %s", "pause routine %s"},
	"bot_routine.auto_resume":               {"let routine %s go on", "let routine %s go on"},
	"bot_routine.auto_end":                  {"ended routine %s", "end routine %s"},
	"bot_comms.update":                      {"changed whether bots can wake each other in Channels", "change whether bots can wake each other in Channels"},
	"merges.switch":                         {"switched merging on or off for %s projects", "switch merging on or off for %s projects"},
	"merges.retry":                          {"put pushed branch %s back in line", "put pushed branch %s back in line"},
	"merges.remove":                         {"took pushed branch %s out", "take pushed branch %s out"},
	"merges.push_allowed":                   {"allowed one merge to be pushed to %s", "allow a merge to be pushed to %s"},
	"merge_queue.settings":                  {"changed the merge queue of %s", "change the merge queue of %s"},
	"merge_queue.confirm":                   {"confirmed landing by the merge queue of %s", "confirm landing by the merge queue of %s with their password"},
	"merge_queue.resolve_stuck":             {"settled a push of the merge queue of %s whose host went away, by what the branch holds", "settle a push of the merge queue of %s whose host went away"},
	"merge_queue.check_login":               {"checked the release login for the merge queue of %s", "check the release login for the merge queue of %s"},
	"merge_queue.push_grant":                {"was allowed one push for the merge queue of %s", "get permission to push for the merge queue of %s"},
	"merge_queue.push":                      {"began a push for the merge queue of %s", "begin a push for the merge queue of %s"},
	"merge_queue.push_result":               {"ended a push for the merge queue of %s", "make a push for the merge queue of %s"},
	"merge_queue.stop":                      {"stopped the merge queue of %s", "stop the merge queue of %s"},
	"merge_queue.start":                     {"started the merge queue of %s", "start the merge queue of %s"},
	"merge_queue.take_out":                  {"took a change out of the merge queue of %s", "take a change out of the merge queue of %s"},
	"merge_queue.put_back":                  {"put a change back in the merge queue of %s", "put a change back in the merge queue of %s"},
	"merge_queue.put_first":                 {"put a change first in the merge queue of %s", "put a change first in the merge queue of %s"},
	"merge_queue.resolve_lease":             {"released a held push in the merge queue of %s, after checking that nothing was still sending", "release a held push in the merge queue of %s"},
	"gate_reviews.update":                   {"changed whether V1 gates need a recorded verdict", "change whether V1 gates need a recorded verdict"},
	"merge_queue.land_settled":              {"settled a landing with an unknown result for the merge queue of %s, by what the branch holds", "settle a landing for the merge queue of %s"},
	"comms_channel.create":                  {"created channel %s", "create a channel"},
	"bot_file.write":                        {"wrote bot file %s", "write bot file %s"},
	"bot_file.delete":                       {"deleted bot file %s", "delete bot file %s"},
	"bot_owner_rules.update":                {"changed the standing rules for bots", "change the standing rules for bots"},
	"workflow.create":                       {"created workflow %s", "create a workflow"},
	"workflow.update":                       {"changed workflow %s", "change workflow %s"},
	"workflow.delete":                       {"deleted workflow %s", "delete workflow %s"},
	"workflow.restore":                      {"brought back workflow %s", "bring back workflow %s"},
	"workflow.set_default":                  {"changed whether workflow %s is the default", "change the default workflow"},
	"workflow_schedule.create":              {"created schedule %s", "create a schedule"},
	"workflow_schedule.update":              {"changed schedule %s", "change schedule %s"},
	"workflow_schedule.delete":              {"deleted schedule %s", "delete schedule %s"},
	"workflow_schedule.pause":               {"paused schedule %s", "pause schedule %s"},
	"workflow_schedule.resume":              {"resumed schedule %s", "resume schedule %s"},
	"workflow_schedule.approve":             {"approved schedule %s", "approve schedule %s"},
	"workflow_schedule.ask_model":           {"asked to change the model of schedule %s", "ask to change the model of schedule %s"},
	"workflow_schedule.approve_model":       {"approved a new model for schedule %s", "approve a new model for schedule %s"},
	"workflow_schedule.keep_model":          {"turned down a new model for schedule %s", "turn down a new model for schedule %s"},
	"workflow_schedule.ask_host":            {"asked to change the machine of schedule %s", "ask to change the machine of schedule %s"},
	"workflow_schedule.approve_host":        {"approved a new machine for schedule %s", "approve a new machine for schedule %s"},
	"workflow_schedule.keep_host":           {"turned down a new machine for schedule %s", "turn down a new machine for schedule %s"},
	"workflow_schedule.auto_end":            {"ended schedule %s", "end schedule %s"},
	"standing_input.create":                 {"gave a workflow a standing instruction", "give a workflow a standing instruction"},
	"standing_input.approve":                {"approved a standing instruction", "approve a standing instruction"},
	"standing_input.withdraw":               {"withdrew a standing instruction", "withdraw a standing instruction"},
	"broker_login.enroll":                   {"added subscription login %s", "add a subscription login"},
	"broker_login.set_enabled":              {"turned subscription login %s on or off", "turn a subscription login on or off"},
	"broker_login.remove":                   {"removed subscription login %s", "remove a subscription login"},
	"broker_lease.issue":                    {"lent subscription logins to host %s", "lend subscription logins to host %s"},
	"broker_lease.revoke":                   {"took back a subscription login", "take back a subscription login"},
	"broker_lease.revoke_host":              {"took back the subscription logins of host %s", "take back the subscription logins of host %s"},
	"broker_lease_host.set":                 {"set which subscription logins host %s gets", "set which subscription logins host %s gets"},
	"broker_lease_host.remove":              {"stopped lending subscription logins to host %s", "stop lending subscription logins to host %s"},
	"secret_catalog.create":                 {"added secret %s to the catalog", "add a secret to the catalog"},
	"secret_catalog.update":                 {"changed secret %s in the catalog", "change a secret in the catalog"},
	"secret_catalog.delete":                 {"removed secret %s from the catalog", "remove a secret from the catalog"},
	"secret_grant.create":                   {"granted a secret", "grant a secret"},
	"secret_grant.revoke":                   {"revoked a grant of a secret", "revoke a grant of a secret"},
	"secret_grant.pdw_grant":                {"let a workflow read PDW", "let a workflow read PDW"},
	"secret_grant.pdw_revoke":               {"stopped a workflow from reading PDW", "stop a workflow from reading PDW"},
	"secret_approval.approved":              {"approved the use of a secret", "approve the use of a secret"},
	"secret_approval.denied":                {"denied the use of a secret", "deny the use of a secret"},
	"proxy_secret.grant":                    {"let a workflow use a proxy secret", "let a workflow use a proxy secret"},
	"proxy_secret.revoke":                   {"stopped a workflow from using a proxy secret", "stop a workflow from using a proxy secret"},
	"ssh_target.create":                     {"registered SSH target %s", "register an SSH target"},
	"ssh_target.disable":                    {"removed SSH target %s", "remove an SSH target"},
	"ssh_grant.create":                      {"granted a run SSH access", "grant a run SSH access"},
	"ssh_grant.revoke":                      {"revoked a run's SSH access", "revoke a run's SSH access"},
	"secret.mint":                           {"was given a short-lived credential", "get a credential"},
	"secret.fetch":                          {"fetched secret %s", "fetch secret %s"},
	"secret.revoke":                         {"had a short-lived credential revoked", "revoke a credential"},
	"secret.deny":                           {"was denied secret %s", "use secret %s"},
	"secret_policy.standing_read_enabled":   {"let every V2 workflow read PDW", "let every V2 workflow read PDW"},
	"secret_policy.standing_read_revoked":   {"stopped letting every V2 workflow read PDW", "stop letting every V2 workflow read PDW"},
	"secret_policy.standing_full_enabled":   {"gave V2 workflows full PDW access", "give V2 workflows full PDW access"},
	"secret_policy.standing_full_revoked":   {"returned V2 workflows to read-only PDW", "return V2 workflows to read-only PDW"},
	"workflow_proposal.approved":            {"approved proposal %s", "approve proposal %s"},
	"workflow_proposal.rejected":            {"rejected proposal %s", "reject proposal %s"},
	"workflow_proposal.withdrawn":           {"withdrew proposal %s", "withdraw proposal %s"},
	"workflow_proposal.edited":              {"edited proposal %s", "edit proposal %s"},
	"workflow_proposal.undone":              {"undid proposal %s", "undo proposal %s"},
	"workflow_proposal.reopened":            {"reopened proposal %s", "reopen proposal %s"},
	"workflow_proposal.created":             {"filed proposal %s", "file a proposal"},
	"workflow_proposal.commented":           {"commented on proposal %s", "comment on proposal %s"},
	"workflow_proposal.question_retried":    {"asked again for an answer on proposal %s", "ask again for an answer on proposal %s"},
	"workflow_run.reply":                    {"replied to run %s", "reply to run %s"},
	"workflow_run.input":                    {"sent input to run %s", "send input to run %s"},
	"workflow_run.cancel":                   {"canceled run %s", "cancel run %s"},
	"workflow_run.resume":                   {"resumed run %s", "resume run %s"},
	"workflow_run.retried":                  {"retried run %s", "retry run %s"},
	"workflow_run.moved":                    {"moved run %s to another host", "move run %s to another host"},
	"workflow_run.signoff_approved":         {"signed off run %s", "sign off run %s"},
	"workflow_run.denied":                   {"denied what run %s asked", "deny what run %s asked"},
	"workflow_run.secret_stored":            {"gave run %s a secret", "give run %s a secret"},
	"workflow_run.dependencies_added":       {"made run %s wait for more runs", "make run %s wait for more runs"},
	"workflow_run.answer_recorded":          {"recorded an answer sent for run %s", "record an answer sent for run %s"},
	"workflow_run.answer_resolved":          {"settled the answer run %s owed", "settle the answer run %s owed"},
	"server_cleanup.prune_sessions":         {"cleared expired sign-ins", "clear expired sign-ins"},
	"server_cleanup.prune_request_timings":  {"cleared old request timings", "clear old request timings"},
	"server_cleanup.prune_host_metrics":     {"cleared old host measurements", "clear old host measurements"},
	"server_cleanup.prune_broker_refreshes": {"cleared old login refresh records", "clear old login refresh records"},
	"server_cleanup.prune_bot_outages":      {"cleared bot outages that are over", "clear bot outages"},
	"server_cleanup.purge_run_secrets":      {"wiped run secrets that expired", "wipe expired run secrets"},
	"server_cleanup.remove_chats":           {"deleted saved chats of agents archived on host %s", "delete saved chats of host %s"},
	"request.refused":                       {"was refused %s", "%s"},
}

// auditCounted are what deleted_counts counts that a person cares about, one and many.
var auditCounted = []struct{ Key, One, Many string }{
	{"transcripts", "saved agent chat", "saved agent chats"},
	{"agents", "agent", "agents"},
	{"workspaces", "workspace", "workspaces"},
	{"schedules", "schedule", "schedules"},
	{"broker_lease_hosts", "subscription login setting", "subscription login settings"},
	{"sessions", "browser sign-in", "browser sign-ins"},
	{"mcp_tokens", "MCP token", "MCP tokens"},
	{"sql_read_tokens", "read-only SQL token", "read-only SQL tokens"},
	{"workflow_schedule_firings", "record of its runs", "records of its runs"},
	{"bot_routine_firings", "record of its firings", "records of its firings"},
	{"devbox_credential_leases", "lease", "leases"},
	{"secret_grants", "grant", "grants"},
	{"http_requests", "request timing", "request timings"},
	{"page_loads", "page timing", "page timings"},
	{"host_minutes", "host measurement", "host measurements"},
	{"agent_minutes", "agent measurement", "agent measurements"},
	{"broker_refreshes", "refresh record", "refresh records"},
	{"workflow_run_secrets", "secret", "secrets"},
}

type auditRow struct {
	EventID                                                  string
	At                                                       time.Time
	ActorKind, ActorID, Action, ObjectType, ObjectID, Result string
	Summary                                                  map[string]any
	Deleted                                                  map[string]int64
	SessionID, Device, ClientAddr                            string

	Who, Did, From, Why string // the sentence, in its parts
	Caller              string // which agent used the token, when Who is an agent with one
	Gone                string // what was deleted with it
	Changed             string
	Details             string // the summary as JSON
	WhoURL, ObjectURL   string
}

// auditNames are the names of what rows only give the id of.
type auditNames map[string]string

type auditFilter struct {
	Object, Actor, Kind, ID string
	Steps                   bool
}

func (f auditFilter) url(before string) string {
	q := url.Values{}
	for k, v := range map[string]string{"object": f.Object, "actor": f.Actor, "before": before} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if f.Steps {
		q.Set("steps", "1")
	}
	if len(q) == 0 {
		return "/audit"
	}
	return "/audit?" + q.Encode()
}

func auditFilterFrom(q url.Values) auditFilter {
	f := auditFilter{Object: auditParam(q, "object"), Actor: auditParam(q, "actor"), Steps: q.Get("steps") == "1"}
	f.Object = strings.ToValidUTF8(f.Object[:min(len(f.Object), 200)], "") // without the half of a character the cut may leave
	f.Kind, f.ID, _ = strings.Cut(f.Actor, ":")
	return f
}

// auditParam is q's name as text Postgres takes: no NUL and no invalid UTF-8.
func auditParam(q url.Values, name string) string {
	return strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(q.Get(name), ""), "\x00", ""))
}

func auditPage(cfg Config, v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f := auditFilterFrom(r.URL.Query())
		before := auditParam(r.URL.Query(), "before")
		rows, err := readAuditRows(r.Context(), v.pool, f, before)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		older := ""
		if len(rows) > auditPageSize {
			rows = rows[:auditPageSize]
			older = f.url(rows[auditPageSize-1].EventID)
		}
		names, err := readAuditNames(r.Context(), v.pool, rows)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for i := range rows {
			rows[i].say(names, v.acct.Username)
		}
		actorName := ""
		if f.ID != "" {
			actorName = auditWho(names, v.acct.Username, f.Kind, f.ID)
			if names["actor:"+f.ID] == "" && len(rows) > 0 {
				actorName = rows[0].Who
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = auditTmpl.ExecuteTemplate(w, "audit", map[string]any{
			"Version": cfg.Version, "Rows": rows, "Filter": f, "Kinds": auditActorKinds, "ActorName": actorName,
			"Older": older, "Newest": f.url(""), "Paged": before != "",
		})
	}
}

func readAuditRows(ctx context.Context, p *pgxpool.Pool, f auditFilter, before string) ([]auditRow, error) {
	rows, err := p.Query(ctx, auditPageSQL, f.Object, f.Kind, f.ID, before, f.Steps, auditRunActions, auditPageSize+1)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (auditRow, error) {
		var a auditRow
		var deleted []byte
		if err := row.Scan(&a.EventID, &a.At, &a.ActorKind, &a.ActorID, &a.Action, &a.ObjectType, &a.ObjectID, &a.Result, &a.Summary, &deleted,
			&a.SessionID, &a.Device, &a.ClientAddr); err != nil {
			return a, err
		}
		return a, json.Unmarshal(deleted, &a.Deleted)
	})
}

// readAuditNames reads the names of the bots, runs, proposals and tokens rows name only by id.
func readAuditNames(ctx context.Context, p *pgxpool.Pool, rows []auditRow) (auditNames, error) {
	ids := []string{}
	for _, a := range rows {
		bot, _, _ := strings.Cut(a.ObjectID, ":")
		for _, id := range []string{a.ObjectID, a.ActorID, bot} {
			if sessionPageID.MatchString(id) && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	names := auditNames{}
	if len(ids) == 0 {
		return names, nil
	}
	found, err := p.Query(ctx, `SELECT 'actor:' || t.id, b.name FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE t.id = ANY($1::text[]::uuid[])
		UNION ALL SELECT 'actor:' || t.id, t.requested_host FROM agent_approval_tokens t WHERE t.id = ANY($1::text[]::uuid[])
		UNION ALL SELECT 'bot:' || b.id, b.name FROM bots b WHERE b.id = ANY($1::text[]::uuid[])
		UNION ALL SELECT 'workflow_run:' || r.id, w.name FROM workflow_runs r JOIN workflows w ON w.id = r.workflow_id WHERE r.id = ANY($1::text[]::uuid[])
		UNION ALL SELECT 'workflow:' || w.id, w.name FROM workflows w WHERE w.id = ANY($1::text[]::uuid[])
		UNION ALL SELECT 'workflow_proposal:' || p.id, w.name FROM workflow_proposals p JOIN workflows w ON w.id = p.workflow_id WHERE p.id = ANY($1::text[]::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	var key, name string
	_, err = pgx.ForEachRow(found, []any{&key, &name}, func() error {
		names[key] = name
		return nil
	})
	return names, err
}

// auditWho names an actor in plain words, as a sentence starts.
func auditWho(names auditNames, me, kind, id string) string {
	name := names["actor:"+id]
	switch kind {
	case audit.ActorBrowser:
		if id == me || id == "" {
			return "You"
		}
		return id
	case audit.ActorHostKey:
		return "Host " + id
	case audit.ActorAgentToken:
		if name != "" {
			return "An agent on " + name
		}
		return "An agent"
	case audit.ActorBotTurn:
		if name != "" {
			return "Bot " + name
		}
		return "A bot"
	case audit.ActorMCP:
		return "An MCP client"
	case audit.ActorAPIKey:
		return "An API key"
	case audit.ActorServer:
		switch id {
		case "email":
			return "An email"
		case "voice_memo":
			return "A voice memo"
		}
		return "Intelligence"
	case audit.ActorAnonymous:
		return "Someone not signed in"
	}
	return "Someone"
}

// auditCaller says which agent used a token, by the name it gave. The records that keep a name and
// have none say so; the others say nothing.
func auditCaller(a auditRow) string {
	if a.ActorKind != audit.ActorAgentToken {
		return ""
	}
	for _, key := range []string{"agent_id", "actor_agent_id"} {
		if name, ok := a.Summary[key].(string); ok && name != "" {
			return caller.Words(name)
		}
	}
	if strings.HasPrefix(a.Action, "agent_token.use.") {
		return "caller not recorded"
	}
	return ""
}

// auditObject is the object's name as a sentence names it.
func auditObject(names auditNames, a auditRow) string {
	if a.ObjectType == "bot_file" {
		bot, path, _ := strings.Cut(a.ObjectID, ":")
		if name := names["bot:"+bot]; name != "" {
			return path + " of " + name
		}
		return path
	}
	for _, key := range []string{"name", "device_name", "login", "address"} {
		if s, ok := a.Summary[key].(string); ok && s != "" {
			return s
		}
	}
	name := names[a.ObjectType+":"+a.ObjectID]
	short := a.ObjectID
	if sessionPageID.MatchString(short) {
		short = short[:8]
	}
	if name != "" && (a.ObjectType == "workflow_run" || a.ObjectType == "workflow_proposal") {
		return short + " (" + name + ")"
	}
	if name != "" {
		return name
	}
	return short
}

// say puts a in words: "You removed host example from Chrome on Mac".
func (a *auditRow) say(names auditNames, me string) {
	a.Who = auditWho(names, me, a.ActorKind, a.ActorID)
	a.Caller = auditCaller(*a)
	words, ok := auditWords[a.Action]
	if !ok {
		plain := strings.NewReplacer("_", " ", ".", ": ", "-", " ").Replace(a.Action)
		words = [2]string{"did “" + plain + "” on %s", "do “" + plain + "” on %s"}
	}
	if _, repo := a.Summary["repo"].(string); repo && strings.HasPrefix(a.Action, "proxy_secret.") {
		for i := range words {
			words[i] = strings.Replace(words[i], "a workflow", "a repository", 1)
		}
	}
	did := words[0]
	if a.Result == audit.ResultRefused {
		did = "tried to " + words[1]
		if a.Action == "request.refused" {
			did = "was refused %s"
			if a.Who == "You" {
				did = "were refused %s"
			}
		}
		if reason, ok := a.Summary["reason"].(string); ok {
			a.Why = strings.ReplaceAll(strings.ReplaceAll(reason, "bad_credentials", "wrong password"), "_", " ")
		} else if refusal, ok := a.Summary["refusal"].(string); ok {
			a.Why = refusal
		}
		if a.Why == "" {
			a.Why = "refused"
		}
	}
	if a.ObjectType == "host_key" && a.ActorKind == audit.ActorHostKey && a.ObjectID == a.ActorID {
		did = "collected a new key"
	}
	if a.Action == "session.sign_in" && a.ActorKind == audit.ActorAnonymous && a.ActorID != "" {
		a.Who, did = "Someone", "tried to sign in as "+a.ActorID
	}
	a.Did = strings.ReplaceAll(did, "%s", auditObject(names, *a))
	if kind, ok := a.Summary["kind"].(string); ok && a.Action == "host.command" {
		a.Did += " (" + strings.ReplaceAll(kind, "_", " ") + ")"
	}
	if a.Result == audit.ResultDone && (a.Action == "spending_limit.update" || a.Action == "spending_limit.clear") {
		if text := spendLimitAuditDid(a.Action, a.Summary); text != "" {
			a.Did = text
		}
	}
	if a.Device != "" {
		a.From = " from " + a.Device
	}
	gone := []string{}
	for _, c := range auditCounted {
		switch n := a.Deleted[c.Key]; {
		case n == 1:
			gone = append(gone, "1 "+c.One)
		case n > 1:
			gone = append(gone, groupDigits(n)+" "+c.Many)
		}
	}
	a.Gone = strings.Join(gone, ", ")
	if fields, ok := a.Summary["changed_fields"].([]any); ok && a.Action != "account.password_change" {
		changed := make([]string, len(fields))
		for i, field := range fields {
			changed[i] = strings.ReplaceAll(fmt.Sprint(field), "_", " ")
		}
		a.Changed = strings.Join(changed, ", ")
	}
	if len(a.Summary) > 0 {
		if raw, err := json.MarshalIndent(a.Summary, "", "  "); err == nil {
			a.Details = string(raw)
		}
	}
	a.WhoURL = auditFilter{Actor: strings.TrimSuffix(a.ActorKind+":"+a.ActorID, ":")}.url("")
	if a.ObjectID != "" {
		a.ObjectURL = auditFilter{Object: a.ObjectID}.url("")
	}
}

// spendLimitAuditDid describes a change of a devbox limit (SaveSpendLimit's, or SaveMaxActive's)
// in plain words, naming which limit and its values before and
// after. It returns "" for quote-default rows, which use auditWords.
func spendLimitAuditDid(action string, summary map[string]any) string {
	var label string
	unit, show := "usd", usdText
	switch summary["limit"] {
	case "monthly":
		label = "monthly devbox spend limit"
	case "box":
		label = "per-devbox spend limit"
	case "active":
		label = "limit of devboxes at once"
		unit, show = "count", func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	default:
		return ""
	}
	inForce := func(key string) (float64, bool) {
		m, ok := summary[key].(map[string]any)
		if !ok {
			return 0, false
		}
		v, ok := m["in_force_"+unit].(float64)
		return v, ok
	}
	before, hasBefore := inForce("before")
	after, hasAfter := inForce("after")
	if action == "spending_limit.clear" {
		server, hasServer := summary["server_"+unit].(float64)
		if hasBefore && hasServer {
			return fmt.Sprintf("reset the %s from %s to the server's value (%s)", label, show(before), show(server))
		}
		if hasServer {
			return fmt.Sprintf("reset the %s to the server's value (%s)", label, show(server))
		}
		return "reset the " + label + " to the server's value"
	}
	if hasBefore && hasAfter {
		return fmt.Sprintf("changed the %s from %s to %s", label, show(before), show(after))
	}
	if hasAfter {
		return fmt.Sprintf("changed the %s to %s", label, show(after))
	}
	return "changed the " + label
}

// groupDigits is n with thousands separators ("1,250").
func groupDigits(n int64) string {
	digits := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, d := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(d)
	}
	return b.String()
}
