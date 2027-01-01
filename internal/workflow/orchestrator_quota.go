package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/plans"
)

// One durable handoff per run. The watchdog and explicit Resume share the
// same safety checks. Competing wakes leave input under the same run lock.
type quotaRecovery struct {
	Phase   string           `json:"phase"` // waiting, archiving, creating, held, replaced or resumed
	Old     string           `json:"old"`   // the orchestrator that ran out of quota
	Step    int              `json:"step"`
	Seq     int              `json:"seq"` // its last transcript entry, with Epoch, Turn and At
	At      time.Time        `json:"at"`
	StageAt time.Time        `json:"stageAt"`
	Command string           `json:"command"`
	Reason  string           `json:"reason"`
	Member  string           `json:"member"` // the model group member chosen for the replacement
	Model   string           `json:"model"`
	Epoch   string           `json:"epoch"`
	Turn    string           `json:"turn"`
	Pending map[int64]string `json:"pending,omitempty"` // prompts not yet sent, by event
	Wake    string           `json:"wake,omitempty"`    // the message that ended the recovery
	Sent    map[int64]string `json:"sent,omitempty"`    // the prompts it took from Pending, for a move before it arrives (carryMessages)
}

func (r run) quotaHeld() bool {
	return r.Recovery != nil && r.Recovery.Phase != "replaced" && r.Recovery.Phase != "resumed"
}

// The host authenticates the CLI. Require its agent header too once there
// could be two generations. Check after locking, even on retries.
func (r run) checkWriter(ctx context.Context) error {
	twoGenerations := r.Recovery != nil && (r.Recovery.Phase == "replaced" || r.Recovery.Member != "")
	if r.quotaHeld() || (twoGenerations && callerAgentIDFrom(ctx) != r.Orchestrator) {
		return conflict("Orchestrator quota recovery: this agent cannot write the run.")
	}
	return nil
}

// An approval token authorizes independent reviewers. A superseded
// orchestrator cannot use one to steer, approve or cancel its old run.
func (r run) checkAgentInput(agent string) error {
	if r.Recovery != nil && r.Recovery.Phase != "resumed" && (agent == "" || agent == r.Recovery.Old) {
		return conflict("This agent cannot steer the recovering run.")
	}
	return nil
}

// Only a reviewer descended from the replacement may submit a review.
// The normal gate and land checks still decide whether it is admissible.
func (r run) checkMoveWriter(ctx context.Context, tx pgx.Tx, move string) error {
	if move == "review" {
		return r.checkAgentTree(ctx, tx)
	}
	return r.checkWriter(ctx)
}

// Reviews and secret fetches can come from the current agent's workers.
func (r run) checkAgentTree(ctx context.Context, tx pgx.Tx) error {
	err := r.checkWriter(ctx)
	if err == nil || r.Recovery == nil || r.quotaHeld() {
		return err
	}
	var descendant bool
	if queryErr := tx.QueryRow(ctx, `WITH RECURSIVE tree AS (
 SELECT id FROM agents WHERE host=$1 AND parent_id=$2
 UNION SELECT a.id FROM agents a JOIN tree t ON a.parent_id=t.id WHERE a.host=$1
 ) SELECT EXISTS(SELECT FROM tree WHERE id=$3 AND id<>$4)`, r.Host, r.Orchestrator, callerAgentIDFrom(ctx), r.Recovery.Old).Scan(&descendant); queryErr != nil {
		return queryErr
	}
	if !descendant {
		return err
	}
	return nil
}

// Antigravity exposes the gateway's refusal as an assistant item. Never
// search prose. Match only the last two distinct terminal turns separated by
// their prompt, with a contemporaneous server-side rejection for each. V1
// gateway credentials can be host-scoped. Require independent meter evidence.
const quotaTurns = `WITH tail AS MATERIALIZED (
 SELECT t.*,row_number() over(order by seq_start desc) n
 FROM transcript_entries t WHERE host=$1 AND agent_id=$2 ORDER BY seq_start DESC LIMIT 3
), failures AS (
 SELECT * FROM tail WHERE n IN (1,3) AND kind='assistant_message' AND provider='antigravity' AND turn_id<>'' AND item->>'messageId' ~ '^step-[0-9]+$'
 AND text ~ E'^\\n⚠ intelligence_no_login [(]code 429[)]: (every antigravity subscription login is rate-limited|the claude-gpt model group of antigravity is used up on every login that could serve it,) until [0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z\\n$'
 AND at BETWEEN $3::timestamptz-interval '30 minutes' AND $3
 AND abs(extract(epoch from (at-received_at)))<=60
)
SELECT a.seq_start,a.at,tr.epoch,a.turn_id FROM failures a JOIN tail u ON u.n=2 JOIN failures b ON b.n=3
 JOIN workflow_runs r ON r.id=$4
 JOIN transcripts tr ON tr.host=r.host AND tr.agent_id=r.orchestrator_id
 WHERE a.n=1 AND u.kind='user_message' AND u.turn_id=a.turn_id AND b.turn_id<>a.turn_id
 AND EXISTS(SELECT FROM workflow_run_continuations k JOIN commands c ON c.id=k.command_id
 WHERE k.run_id=r.id AND c.host=r.host AND c.status='succeeded' AND c.kind='send_message'
 AND c.args->>'agentId'=r.orchestrator_id AND c.args->>'text'=u.text AND c.id::text=u.item->>'clientMessageId'
 AND c.created_at BETWEEN b.at AND a.at)
 AND a.at-b.at>=interval '1 minute' AND a.at>=$3-interval '10 minutes' AND b.at>=r.launched_at
 AND NOT EXISTS (SELECT FROM workflow_run_events e WHERE e.run_id=r.id AND e.at>=b.at
 AND NOT coalesce(r.orchestrator_recovery->'pending' ? e.id::text,false)
 AND e.kind IN ('next','back','skip','resume','reply','ask'))
 AND NOT EXISTS (SELECT FROM failures f WHERE NOT EXISTS (
 SELECT FROM gateway_requests g WHERE g.account_id=r.account_id AND g.host=r.host AND g.provider=f.provider
 AND g.status=429 AND g.error_type='intelligence_no_login'
 AND g.started_at BETWEEN f.at-interval '2 seconds' AND f.at+interval '1 second'
 AND (g.run_id IS NULL OR g.run_id=r.id) AND g.agent_id IN ('',r.orchestrator_id)))`

// Only the measured third-party pool is supported. A reset without a
// reading is unknown. A positive reading must clear both windows on one
// login and be newer than the failure before the old agent can be woken.
func quotaMeter(ctx context.Context, tx pgx.Tx, r run, now, failed time.Time) (empty, returned bool, err error) {
	err = tx.QueryRow(ctx, `WITH meters AS (
 SELECT u.account, bool_or(u.remaining_pct<=coalesce(100-f.limit_pct,0)) empty,
 count(*)=2 AND bool_and(coalesce(u.remaining_pct>coalesce(100-f.limit_pct,model_group_reserve_pct()) AND u.last_observed>$4,false)) ready
 FROM usage_current u
 LEFT JOIN plan_fees f ON f.account_id=$1 AND f.provider=u.provider AND f.login=u.account
 WHERE u.provider='antigravity' AND u.window_id IN ('claude-gpt/5h','claude-gpt/7d')
 AND NOT u.stale AND u.last_observed BETWEEN $3::timestamptz-interval '15 minutes' AND $3
 AND u.resets_at>$3 AND (EXISTS (SELECT FROM broker_provider_logins p WHERE p.account_id=$1 AND p.enabled AND p.provider=u.provider AND p.login=u.account)
 OR EXISTS (SELECT FROM usage_sources s WHERE s.host=$2 AND s.provider=u.provider AND s.account=u.account AND s.ok))
 GROUP BY u.account)
 SELECT coalesce(bool_and(empty),false),coalesce(bool_or(ready),false) FROM meters`, r.Account, r.Host, now, failed).Scan(&empty, &returned)
	return
}

func (e *Engine) quotaHold(ctx context.Context, tx pgx.Tx, r run) (bool, error) {
	if r.Runtime != RuntimePaseo || (r.Status != Running && r.Status != Stalled) || r.Orchestrator == "" {
		return false, nil
	}
	if r.quotaHeld() {
		return true, nil
	}
	var model string
	if err := tx.QueryRow(ctx, `SELECT model FROM agents WHERE host=$1 AND id=$2 AND workspace_id=$3 AND parent_id=''
 AND provider='antigravity' AND (model LIKE 'claude-%' OR model LIKE 'gpt-%')`, r.Host, r.Orchestrator, r.WorkspaceID).Scan(&model); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	// One that is leaving its devbox gets another agent at home, whatever this one's quota.
	if leaving, err := goingHome(ctx, tx, r); err != nil || leaving {
		return false, err
	}
	q := &quotaRecovery{Old: r.Orchestrator, Step: r.Step, Model: model}
	err := tx.QueryRow(ctx, quotaTurns, r.Host, r.Orchestrator, e.Now(), r.ID).Scan(&q.Seq, &q.At, &q.Epoch, &q.Turn)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	empty, _, err := quotaMeter(ctx, tx, r, e.Now(), q.At)
	if err != nil || !empty {
		return false, err
	}
	if r.Recovery != nil {
		return true, e.waitQuota(ctx, tx, r, q, "held", "Repeated exhaustion after recovery. Inspect the run before continuing.")
	}
	return true, e.waitQuota(ctx, tx, r, q, "waiting", "Checking the current step, workers and available models.")
}

// The owning bot wakes once per stall event. Wake it again when automatic
// recovery stops and someone needs to inspect the run.
func (r run) quotaWaitEvent(phase, why string) string {
	if r.Status == Running || (phase == "held" && (r.Recovery == nil || r.Recovery.Phase != "held")) {
		return "stalled"
	}
	if r.Recovery != nil && r.Recovery.Phase == phase && r.Recovery.Reason == why {
		return ""
	}
	return "model_wait"
}

func (e *Engine) waitQuota(ctx context.Context, tx pgx.Tx, r run, q *quotaRecovery, phase, why string) error {
	kind := r.quotaWaitEvent(phase, why)
	if kind == "" {
		return nil
	}
	q.Phase, q.Reason = phase, why
	reason := "Orchestrator quota exhausted. " + why
	if phase == "held" {
		reason += " After inspecting the agents and outcomes, use Resume to recheck safely."
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET status='stalled',error=$2,orchestrator_recovery=$3,
 idle_since=NULL,idle_observation='',updated_at=$4 WHERE id=$1`, r.ID, reason, q, e.Now()); err != nil {
		return err
	}
	return e.event(ctx, tx, r, kind, ptr(r.Step), nil, reason)
}

// The host can timestamp the completed CLI tool just after the server's
// move. Accept only the literal, standalone invocation for that event.
// Never parse arbitrary shell or ignore a second call in the same window.
const boundaryMove = `b.kind='next' AND b.step+1=b.to_step AND b.to_step=$6
 AND t.agent_id=$4 AND t.provider='antigravity' AND t.tool='run_command'
 AND t.at BETWEEN b.at AND b.at+interval '2 seconds'
 AND t.status='completed' AND t.item->>'error' IS NULL
 AND t.item->'detail'->>'type'='shell' AND t.item->'detail'->'exitCode'='0'::jsonb
 AND position(chr(39) in b.text)=0 AND b.text !~ '[[:cntrl:]]'
 AND t.item->'detail'->>'command'='intelligence workflow next --run '||b.run_id||
 CASE WHEN b.text='' THEN '' ELSE ' --summary '||quote_literal(b.text) END
 AND t.item->'detail'->>'output' LIKE '%Step '||b.to_step||' is done.%Step '||(b.to_step+1)||' of %'`

// A new writer cannot infer the outcome of a current-step tool call. The
// original session retains its context but must still wait for terminal tools.
func quotaSafety(ctx context.Context, tx pgx.Tx, r run, now time.Time, expectedSeq int, inPlace, manual bool) (string, error) {
	q := r.Recovery
	var fresh, blocked, pending bool
	var status, observation string
	if err := tx.QueryRow(ctx, idleSnapshot, r.Host, q.Old, now, r.WorkspaceID, r.ID).Scan(&fresh, &status, &blocked, &pending, &observation); err != nil {
		return "", err
	}
	if !fresh || blocked || pending || (q.Phase == "waiting" && status != "idle") {
		return "Waiting for a fresh report, idle agents, cleared permissions and no pending commands.", nil
	}
	var ambiguous, busy bool
	err := tx.QueryRow(ctx, `WITH boundary AS (
 SELECT * FROM workflow_run_events WHERE run_id=$1 AND kind IN ('workspace','next','back','skip') ORDER BY at DESC,id DESC LIMIT 1
 ), members AS (
 SELECT agent_id id FROM workflow_run_agents WHERE run_id=$1 AND host=$2
 UNION SELECT id FROM agents WHERE host=$2 AND workspace_id=$3
 UNION SELECT $4
 ), tools AS (
 SELECT t.status, (`+boundaryMove+`) IS TRUE AS own_move
 FROM members m JOIN transcript_entries t ON t.host=$2 AND t.agent_id=m.id,boundary b
 WHERE t.kind='tool_call' AND (t.at IS NULL OR t.at>=b.at OR t.status='running')
 )
 SELECT NOT EXISTS(SELECT FROM boundary)
 OR NOT EXISTS(SELECT FROM (
 SELECT tr.epoch,t.seq_start,t.at,t.turn_id,t.kind,t.provider FROM transcripts tr
 JOIN transcript_entries t USING(host,agent_id) WHERE tr.host=$2 AND tr.agent_id=$4
 ORDER BY t.seq_start DESC LIMIT 1
 ) last_item WHERE (epoch=$7 AND seq_start=$5)
 -- A resync can renumber entries. Only an operator returning to the same
 -- session can accept a new epoch, with the same terminal turn still last.
 OR ($11 AND turn_id=$12 AND turn_id<>'' AND at=$13 AND kind='assistant_message' AND provider='antigravity'))
 OR EXISTS(SELECT FROM agents WHERE host=$2 AND id=$4 AND (provider<>'antigravity' OR model<>$8 OR workspace_id<>$3 OR parent_id<>''))
 OR NOT EXISTS(SELECT FROM workspaces WHERE host=$2 AND id=$3 AND listed)
 OR NOT EXISTS(SELECT FROM workflow_run_agents WHERE run_id=$1 AND host=$2 AND agent_id=$4 AND archived=$9)
 OR (SELECT CASE WHEN $10 THEN count(*) FILTER(WHERE status NOT IN ('completed','failed'))>0
 ELSE count(*)>1 OR count(*) FILTER(WHERE NOT own_move)>0 END FROM tools)
 OR EXISTS(SELECT FROM workflow_runs WHERE id=$1 AND (step<>$6 OR note<>'' OR pending_command IS NOT NULL OR workspace_id='')),
 EXISTS(SELECT FROM members m JOIN agents a ON a.host=$2 AND a.id=m.id WHERE a.status NOT IN ('idle','closed') OR a.attention_reason='permission')
 OR EXISTS(SELECT FROM permission_resolutions p JOIN members m ON m.id=p.agent_id WHERE p.host=$2 AND p.status IN ('pending','error','stuck') AND p.cleared_at IS NULL)
 OR EXISTS(SELECT FROM commands c JOIN members m ON m.id=c.args->>'agentId' WHERE c.host=$2 AND c.status IN ('queued','sent','running'))`,
		r.ID, r.Host, r.WorkspaceID, q.Old, expectedSeq, q.Step, q.Epoch, q.Model, q.Phase != "waiting", inPlace, manual && inPlace, q.Turn, q.At).Scan(&ambiguous, &busy)
	if err != nil {
		return "", err
	}
	if ambiguous {
		return "Inspect current-step tools, pending asks and external outcomes before continuing. No work will be replayed.", nil
	}
	if busy {
		return "Waiting for workers, commands and permissions.", nil
	}
	return "", nil
}

// A held run keeps the last command. Derive the stage from its durable
// result on Resume, never by reissuing an archive or a promptless create.
type quotaCommand struct {
	kind, status, agent, provider, model           string
	reported, archived, alternativeLive, uncertain bool
}

func loadQuotaCommand(ctx context.Context, tx pgx.Tx, r run) (quotaCommand, error) {
	var c quotaCommand
	err := tx.QueryRow(ctx, `SELECT c.kind,c.status,coalesce(c.result->>'agentId',''),coalesce(c.args->>'provider',''),coalesce(c.args->>'model',''),
 coalesce(h.report_received_at>c.finished_at,false),
 EXISTS(SELECT FROM workflow_run_agents a WHERE a.run_id=$1 AND a.host=h.name AND a.agent_id=$2 AND a.archived)
 AND NOT EXISTS(SELECT FROM agents a WHERE a.host=h.name AND a.id=$2),
 c.kind='create_agent' AND EXISTS(SELECT FROM agents a WHERE a.host=h.name AND a.id=c.result->>'agentId'),
 c.status='expired' AND c.sent_at IS NOT NULL AND coalesce(h.started_at<=c.finished_at,true)
 FROM commands c JOIN hosts h ON h.name=c.host WHERE c.id=$3 AND c.host=$4`,
		r.ID, r.Recovery.Old, r.Recovery.Command, r.Host).Scan(&c.kind, &c.status, &c.agent, &c.provider, &c.model, &c.reported, &c.archived, &c.alternativeLive, &c.uncertain)
	return c, err
}

// Explicit Resume authorizes a checked continuation, never a new switch.
// Only the watchdog can initiate archival within the evidence window.
func (e *Engine) recheckQuota(ctx context.Context, tx pgx.Tx, r run, manual bool) error {
	// Keep the locked row's phase for waitQuota while the safety checks
	// use the stage inferred from the command result.
	saved := r
	q := *r.Recovery
	r.Recovery = &q
	wait := func(phase, why string) error {
		if manual {
			return conflict("Orchestrator quota recovery: %s", why)
		}
		return e.waitQuota(ctx, tx, saved, &q, phase, why)
	}
	// A stalled run may have given up its place. Keep the quota fence
	// until admission succeeds so the next pass checks safety again.
	finish := func(agent string) error {
		if r.Waits && !manual {
			// Resume already holds the queue lock. The watchdog holds
			// the run first and must never wait for the queue.
			if ok, err := tryLockQueue(ctx, tx, r.Host); err != nil || !ok {
				return err
			}
		}
		if _, why, err := e.admitWake(ctx, tx, r); err != nil {
			return err
		} else if why != "" {
			return wait(q.Phase, why)
		}
		return e.finishQuota(ctx, tx, r, agent)
	}
	now := e.Now()
	if r.Orchestrator != q.Old || r.Step != q.Step || r.Step < 0 || r.Step >= len(r.Def.Steps) {
		return wait("held", "The run changed. Inspect the run before continuing.")
	}
	if q.Command == "" {
		if !manual && now.Sub(q.At) > 24*time.Hour {
			return wait("held", "Recovery expired. Inspect the run before continuing.")
		}
		q.Phase = "waiting"
	} else if !manual && now.Sub(q.StageAt) > 10*time.Minute {
		return wait("held", "The handoff stage timed out. Inspect the agents before continuing.")
	}
	var agent, provider, model string
	if q.Command != "" {
		c, err := loadQuotaCommand(ctx, tx, r)
		if errors.Is(err, pgx.ErrNoRows) {
			return wait("held", "Missing handoff command. Inspect the agents before continuing.")
		}
		if err != nil {
			return err
		}
		failed := c.status == "failed" || c.status == "expired"
		if failed && (!manual || c.uncertain) {
			return wait("held", "Agent command failed or expired. Check its outcome and restore the original session before Resume.")
		}
		if !c.reported || (!failed && c.status != "succeeded") {
			return wait(q.Phase, "Waiting for a command result and a subsequent host report.")
		}
		switch {
		case manual && !c.archived && !c.alternativeLive:
			// The operator restored the original in Paseo or archive failed.
			// Still require a live, idle session and freshly returned quota.
			q.Phase = "waiting"
		case failed || !c.archived:
			return wait(q.Phase, "Check archival and the command outcome. Restore the original alone before Resume.")
		case c.kind == hostclient.ArchiveAgentKind:
			q.Phase = "archiving"
		case c.kind == hostclient.CreateAgentKind:
			q.Phase = "creating"
			agent, provider, model = c.agent, c.provider, c.model
		default:
			return wait("held", "Unexpected handoff command.")
		}
	}
	// A direct Paseo turn can advance the original session during the wait.
	// Only manual Resume may follow it. Require readings after that turn and
	// recheck its position in the same epoch without moving the saved fence.
	expectedSeq, meterAfter := q.Seq, q.At
	if manual && q.Phase == "waiting" {
		err := tx.QueryRow(ctx, `SELECT seq_start,at FROM transcript_entries
 WHERE host=$1 AND agent_id=$2 AND seq_start>$3 AND at>$4 AND turn_id<>'' AND turn_id<>$5
 AND provider='antigravity' AND kind IN ('assistant_message','tool_call')
 ORDER BY seq_start DESC LIMIT 1`, r.Host, q.Old, q.Seq, q.At, q.Turn).Scan(&expectedSeq, &meterAfter)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
	}
	empty, returned, err := quotaMeter(ctx, tx, r, now, meterAfter)
	if err != nil {
		return err
	}
	inPlace := q.Phase == "waiting" && returned
	if manual && q.Phase == "waiting" && !returned {
		return wait(q.Phase, "The original model needs fresh quota before Resume.")
	}
	if why, err := quotaSafety(ctx, tx, r, now, expectedSeq, inPlace, manual); err != nil {
		return err
	} else if why != "" {
		return wait(q.Phase, why)
	}
	// A free-text instruction can narrow a group. Treat even an ambiguous
	// provider or model reference in the task, current step or steering as
	// a reason to keep the original agent.
	var pinned bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM (
 SELECT $2::text AS body UNION ALL SELECT text FROM workflow_run_events WHERE run_id=$1 AND kind IN ('input','reply','message')
 UNION ALL SELECT jsonb_each_text.value FROM workflow_runs r, jsonb_each_text(r.orchestrator_recovery->'pending') WHERE r.id=$1
 ) i WHERE body ~* '(antigravity|claude|codex|opus|sonnet|gpt|openai|anthropic|haiku|gemini|fable|--model|--provider|same (model|provider)|(do not|don''t|don’t|never) (switch|change)|(keep|stay|stick)([[:space:]]+(on|with|the|current|same|this|existing|original|your))*[[:space:]]+(model|provider))')`,
		r.ID, r.Input+"\n"+r.Def.Steps[r.Step].Instructions+"\n"+r.Def.Orchestrator.Instructions).Scan(&pinned); err != nil {
		return err
	}
	if pinned && q.Phase != "waiting" {
		return wait("held", "Model instructions changed. Check the requested provider before continuing.")
	}
	if q.Phase != "waiting" && !empty {
		return wait(q.Phase, "Waiting for fresh confirmation of exhaustion before switching.")
	}
	if q.Phase == "creating" {
		var ready bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM agents a WHERE a.host=$1 AND a.id=$2 AND a.workspace_id=$3 AND a.provider=$4 AND a.model=$5 AND a.parent_id='' AND a.status='idle'
 AND NOT EXISTS(SELECT FROM transcript_entries t WHERE t.host=a.host AND t.agent_id=a.id))`, r.Host, agent, r.WorkspaceID, provider, model).Scan(&ready); err != nil {
			return err
		}
		if !ready || agent == "" || agent == q.Old {
			return wait(q.Phase, "Waiting for an unused replacement in the same workspace on the selected model.")
		}
		if err := lockModels(ctx, tx, r.Account); err != nil {
			return err
		}
		var eligible bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM model_group_candidates c JOIN model_groups g ON g.id=c.group_id
 WHERE c.account_id=$1 AND (g.token=$2 OR $2=ANY(g.token_aliases)) AND c.host=$3 AND c.provider=$4 AND c.model=$5
 AND c.eligible AND c.reason='' AND c.id::text=$6)`, r.Account, GroupRef(r.Def.Orchestrator.ModelGroup), r.Host, provider, model, q.Member).Scan(&eligible); err != nil {
			return err
		}
		why, err := hostModelReason(ctx, tx, r.Host, modelNeed{Provider: provider, Model: model, Who: roleOrchestrator})
		if err != nil {
			return err
		}
		if !eligible || why != "" {
			return wait(q.Phase, "Waiting for the replacement model to be eligible again.")
		}
		return finish(agent)
	}
	group := GroupRef(r.Def.Orchestrator.ModelGroup)
	if q.Phase == "waiting" {
		if returned && group == "" {
			return finish(q.Old)
		}
		if group == "" {
			return wait("waiting", "The orchestrator is pinned. Waiting for fresh quota on its provider.")
		}
		if !empty && !returned {
			return wait("waiting", "Waiting for fresh quota readings.")
		}
	}
	if err := lockModels(ctx, tx, r.Account); err != nil {
		return err
	}
	g, err := groupOnHost(ctx, tx, r.Host, modelNeed{Account: r.Account, Group: group, Who: roleOrchestrator})
	if err != nil {
		return err
	}
	var excluded []string
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(distinct x),'{}') FROM (
 SELECT unnest(exclude) x FROM workflow_model_suggestions WHERE run_id=$1 AND (role='orchestrator' OR step=$2 AND role='')
 UNION SELECT unnest(exclude) FROM workflow_model_waits WHERE run_id=$1 AND resolved_at IS NULL
 ) routes`, r.ID, r.Step).Scan(&excluded); err != nil {
		return err
	}
	excluded = append(excluded, g.refused...)
	for _, raw := range g.raw {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			return err
		}
		p := candidateString(m, "provider")
		if q.Phase == "waiting" && returned && p == antigravity && candidateString(m, "model") == q.Model && m["eligible"] == true && m["reason"] == "" && !slices.Contains(excluded, candidateRoute(m)) {
			return finish(q.Old)
		}
		if (p != "claude" && p != "codex") || m["reason"] == "Stale meter fallback" {
			excluded = append(excluded, candidateRoute(m))
		}
	}
	if inPlace {
		return wait("waiting", "The original model is not eligible in its group yet.")
	}
	if pinned {
		return wait("waiting", "A model is named in the instructions. Waiting for the original model.")
	}
	candidate, err := chooseCandidate(g.raw, excluded)
	if err != nil {
		return err
	}
	if candidate == nil {
		return wait(q.Phase, "No eligible alternative in "+group+". Checking again on the next watchdog pass.")
	}
	if q.Phase == "waiting" {
		if !empty || now.Sub(q.At) > 10*time.Minute {
			return wait("waiting", "The exhaustion evidence is no longer current. Inspect the run before switching.")
		}
		// An epoch reset or corrected transcript can invalidate the signal
		// while the run was waiting for its workers.
		var seq int
		var at time.Time
		var epoch, turn string
		err := tx.QueryRow(ctx, quotaTurns, r.Host, q.Old, now, r.ID).Scan(&seq, &at, &epoch, &turn)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && (seq != q.Seq || epoch != q.Epoch || turn != q.Turn || !at.Equal(q.At)) {
			return wait("held", "The exhaustion evidence changed. Inspect the agent before continuing.")
		}
		if err != nil {
			return err
		}
		args, _ := json.Marshal(hostclient.AgentArgs{AgentID: q.Old})
		c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.ArchiveAgentKind, args, 2*time.Minute)
		if err != nil {
			return err
		}
		q.Command, q.StageAt = c.ID, now
		return wait("archiving", "Archiving the idle orchestrator before replacement.")
	}
	s, err := e.suggestModelFor(ctx, tx, r, r.Step, roleOrchestrator, group, excluded)
	if err != nil {
		return err
	}
	if !s.Eligible {
		return wait(q.Phase, "The selected model is no longer available.")
	}
	q.Member = fmt.Sprint(s.chosen["id"])
	provider = candidateString(s.chosen, "provider")
	model = candidateString(s.chosen, "model")
	login, err := plans.BrokerLogin(ctx, tx, r.Host, provider, model)
	if err != nil {
		return err
	}
	a := hostclient.CreateAgentArgs{WorkspaceID: r.WorkspaceID, Provider: provider, Model: model, Thinking: candidateString(s.chosen, "thinking"), Mode: agentMode(provider), Login: login,
		Title: agentTitle("Orchestrator", r.Name, r.Title), Labels: map[string]string{"intelligence.run": r.ID, "intelligence.role": "orchestrator"}}
	args, _ := json.Marshal(a)
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.CreateAgentKind, args, 2*time.Minute)
	if err != nil {
		return err
	}
	q.Command, q.StageAt = c.ID, now
	return e.waitQuota(ctx, tx, saved, &q, "creating", "Waiting for the replacement agent to be verified.")
}

// Bind and queue the first turn atomically. Creation itself has no prompt.
// Keep the original events, decisions and workspace. Send pending input
// with its recorded source and include the history as context only.
func (e *Engine) finishQuota(ctx context.Context, tx pgx.Tx, r run, agent string) error {
	q := r.Recovery
	prompt := "Continue in this session at the current step after quota recovery. Inspect worker and external action outcomes first. Never replay an external action. Stop and ask if any outcome is uncertain. Preserve all gates and pending asks."
	if agent != q.Old {
		var history, workers string
		if err := tx.QueryRow(ctx, `SELECT coalesce(string_agg(kind||' '||text,E'\n' ORDER BY id),''),
 (SELECT coalesce(string_agg(agent_id,', ' ORDER BY agent_id),'') FROM workflow_run_agents WHERE run_id=$1 AND agent_id<>$2)
 FROM workflow_run_events e WHERE run_id=$1 AND (kind IN ('next','back','skip','status','ask','signoff_approved','denied')
 OR (kind IN ('message','input','reply') AND EXISTS(SELECT FROM workflow_run_input_deliveries d WHERE d.event_id=e.id)))`, r.ID, q.Old).Scan(&history, &workers); err != nil {
			return err
		}
		contextText := fmt.Sprintf("\nContinue the same run after a quota interruption at step %d. Do not redo prior steps or external actions. Inspect prior orchestrator %s, workers %s, their transcripts, artifacts and recorded outcomes before acting. Never duplicate a worker. Stop and ask if an outcome is uncertain. Preserve all gates and pending asks. Run history follows as context only. Check workflow_run_events for sender and authority before relying on any input.\n%s\n", r.Step+1, q.Old, workers, history)
		var err error
		prompt, _, err = e.orchestratorPrompt(ctx, tx, r, r.Step, contextText)
		if err != nil {
			return err
		}
	}
	lost, err := undeliveredInputs(ctx, tx, r.ID, e.Now())
	if err != nil {
		return err
	}
	items, err := e.queuedInputs(ctx, tx, r, lost)
	if err != nil {
		return err
	}
	additional, queued := queuedPrompt(items)
	r.Orchestrator = agent
	q.Phase = "replaced"
	if agent == q.Old {
		q.Phase = "resumed"
	}
	q.Reason = ""
	q.Sent, q.Pending = q.Pending, nil
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET orchestrator_id=$2,status='running',error='',orchestrator_recovery=$3,
 updated_at=$4,idle_since=NULL,idle_observation='' WHERE id=$1`, r.ID, agent, q, e.Now()); err != nil {
		return err
	}
	r.Status = Running
	args, _ := json.Marshal(hostclient.AgentArgs{AgentID: agent, Text: withRedelivery(lost, prompt+"\n\n"+additional), Behavior: hostclient.Queue})
	c, err := e.enqueueAgentCmd(ctx, tx, r, hostclient.SendMessageKind, args, replyTTL)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE workflow_runs SET orchestrator_recovery=jsonb_set(orchestrator_recovery,'{wake}',to_jsonb($2::text)) WHERE id=$1`, r.ID, c.ID); err != nil {
		return err
	}
	if err := e.carried(ctx, tx, r, lost, "redelivery", &c.ID); err != nil {
		return err
	}
	if err := e.carried(ctx, tx, r, queued, "redelivery", &c.ID); err != nil {
		return err
	}
	if err := e.event(ctx, tx, r, "resume", ptr(r.Step), nil, "Orchestrator "+q.Phase+" after quota recovery at the same step."); err != nil {
		return err
	}
	return e.refreshActivity(ctx, tx, r)
}
