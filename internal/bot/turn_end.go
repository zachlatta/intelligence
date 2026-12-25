package bot

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
)

// When a running turn's agent has really finished. A host's reports (its agents' statuses), its
// commands' results and its transcripts reach the server apart, each as late as it may be, so an
// "idle" from before the agent began, or from before the message it now works on, can be read after
// its first words. Paseo dates a status (agents.updated_at) and a transcript entry (at) with the same
// clock, the host's: a status older than what the turn has since had is no news of it. How long to
// wait is measured on the server's own clock, from when things arrived.
const (
	idleGap    = 500 * time.Millisecond // a turn's last entry is this close before its agent's idle; further, more is on its way
	lateGrace  = 30 * time.Second       // how long an idle agent's turn waits for the end of its transcript
	doneGrace  = 5 * time.Second        // the same for a turn that ended itself (`intelligence bot done`): it is over, and only a last text may follow
	staleGrace = 2 * time.Minute        // a status the host still reports this long after the turn's last news is believed, however old
)

// running is a running turn as the reconciler sees it, with its agent.
type running struct {
	id, host, agentID, outcome, agentStatus, runtime string
	account                                          int64
	since                                            time.Time
	idleSince, steeredAt                             *time.Time
	replied, agentKnown, answered, steerPending      bool

	updatedAt, lastAt      *time.Time // the host's clock: when the agent's status last changed, and the turn's newest entry
	reportedAt, receivedAt *time.Time // the server's: when the host's last report, and that entry, came
	heard                  bool       // every message delivered to the agent for the turn is in its transcript
	endsOnText             bool       // the turn's last entry is what the agent says, not work after it
	hostAwaySince          *time.Time // since when the host's reports come without its Paseo daemon, and so without agents
}

// runningTurns are the running turns, or only turn id.
func runningTurns(ctx context.Context, q interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}, id string) ([]running, error) {
	rows, err := q.Query(ctx, `SELECT t.id::text, t.account_id, t.host, t.agent_id, t.runtime, t.outcome, coalesce(a.status, ''), a.id IS NOT NULL,
			coalesce(t.running_at, t.started_at, t.created_at), t.idle_since, t.replied OR t.reply_held_at IS NOT NULL, coalesce(x.answered, false),
			t.note_command_id IS NOT NULL OR EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = t.id AND m.steer_command_id IS NOT NULL AND m.steered_at IS NULL),
			greatest(t.noted_at, (SELECT max(m.steered_at) FROM bot_messages m WHERE m.turn_id = t.id)),
			a.updated_at, x.at, h.report_received_at, x.received_at,
			-- Paseo keeps the id of the command that sent a message as its clientMessageId; a new agent's first has none
			NOT EXISTS (SELECT 1 FROM (SELECT t.start_command_id AS id WHERE t.reused_agent
					UNION ALL SELECT c.id FROM commands c WHERE c.host = t.host AND c.created_at >= t.started_at AND c.kind = 'send_message'
						AND c.status = 'succeeded' AND c.args->>'agentId' = t.agent_id AND c.args->>'behavior' = 'steer') sent
				WHERE NOT EXISTS (SELECT 1 FROM transcript_entries u WHERE u.host = t.host AND u.agent_id = t.agent_id AND u.kind = 'user_message'
					AND u.item->>'clientMessageId' = sent.id::text)),
			coalesce(x.kind IN ('assistant_message', 'error'), false), h.disconnected_since
		FROM bot_turns t LEFT JOIN agents a ON a.host = t.host AND a.id = t.agent_id LEFT JOIN hosts h ON h.name = t.host
		LEFT JOIN LATERAL (SELECT max(e.at) AS at, max(e.received_at) AS received_at, (array_agg(e.kind ORDER BY e.seq_start DESC))[1] AS kind,
				bool_or(e.kind = 'assistant_message' AND e.text <> '') AS answered
			FROM transcript_entries e WHERE e.host = t.host AND e.agent_id = t.agent_id AND e.seq_start > t.transcript_seq) x ON true
		WHERE t.status = 'running' AND ($1 = '' OR t.id = nullif($1, '')::uuid) ORDER BY t.created_at LIMIT 500`, id)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (running, error) {
		var x running
		return x, r.Scan(&x.id, &x.account, &x.host, &x.agentID, &x.runtime, &x.outcome, &x.agentStatus, &x.agentKnown, &x.since, &x.idleSince, &x.replied, &x.answered, &x.steerPending, &x.steeredAt,
			&x.updatedAt, &x.lastAt, &x.reportedAt, &x.receivedAt, &x.heard, &x.endsOnText, &x.hostAwaySince)
	})
}

// lockRunning locks turn id and reads it, and its agent, as they are now; ok is false when it no longer runs.
func lockRunning(ctx context.Context, tx pgx.Tx, account int64, id string) (t Turn, x running, ok bool, err error) {
	if t, err = lockTurn(ctx, tx, account, id); err != nil {
		return t, x, false, err
	}
	list, err := runningTurns(ctx, tx, id)
	if err != nil || len(list) == 0 {
		return t, x, false, err
	}
	return t, list[0], true, nil
}

// missingAgent is a running turn's agent that its host's reports do not have: since when this engine has
// seen it missing, and which absence of the host's daemon it was then (running.hostAwaySince).
type missingAgent struct {
	since    time.Time
	hostAway *time.Time
}

// missingFor is how long x's agent has been missing without a break, as this engine has seen it: 0 when it is
// there. The count is kept in memory: an engine that starts, or a second one, counts from its own first look,
// so it ends a turn later at worst, never sooner. A new absence of the host's daemon starts it again: the
// daemon was back in between, though no pass came by to see the agent.
func (e *Engine) missingFor(x running, now time.Time) time.Duration {
	e.missingMu.Lock()
	defer e.missingMu.Unlock()
	if x.agentKnown || x.agentID == "" || x.runtime == RuntimeContainer {
		delete(e.missing, x.id)
		return 0
	}
	m, ok := e.missing[x.id]
	if !ok || m.hostAway != nil && x.hostAwaySince != nil && !m.hostAway.Equal(*x.hostAwaySince) {
		m.since = now
	}
	m.hostAway = x.hostAwaySince
	if e.missing == nil {
		e.missing = map[string]missingAgent{}
	}
	e.missing[x.id] = m
	return now.Sub(m.since)
}

// forgetMissing drops the counts of the turns that run no more.
func (e *Engine) forgetMissing(list []running) {
	e.missingMu.Lock()
	defer e.missingMu.Unlock()
	maps.DeleteFunc(e.missing, func(id string, _ missingAgent) bool {
		return !slices.ContainsFunc(list, func(x running) bool { return x.id == id })
	})
}

// evidence: the turn has answered, replied or kept quiet.
func (x running) evidence() bool { return x.replied || x.outcome != "" || x.answered }

// sameAgent: x's agent is as it was in y.
func (x running) sameAgent(y running) bool {
	return x.agentID == y.agentID && x.agentKnown == y.agentKnown && x.agentStatus == y.agentStatus && sameTime(x.updatedAt, y.updatedAt)
}

func sameTime(a, b *time.Time) bool { return a == b || a != nil && b != nil && a.Equal(*b) }

// latest is the latest of at and those of ts that are set.
func latest(at time.Time, ts ...*time.Time) time.Time {
	for _, t := range ts {
		if t != nil && t.After(at) {
			at = *t
		}
	}
	return at
}

// stale reports whether the status of x's agent, unless it works, is from before what the turn has had
// since: its newest entry, or a message its transcript does not show yet. An idle that cannot be dated
// is as stale. It is believed all the same once the host goes on reporting it staleGrace after the turn's
// last news, so no turn waits on a status that never catches up.
func (x running) stale() bool {
	switch x.agentStatus {
	case "idle", "error", "closed":
	default:
		return false
	}
	dated := x.updatedAt != nil && x.lastAt != nil
	old := !x.heard || dated && x.updatedAt.Before(*x.lastAt) || !dated && x.agentStatus == "idle"
	return old && (x.reportedAt == nil || x.reportedAt.Sub(latest(x.since, x.steeredAt, x.receivedAt)) < staleGrace)
}

// settleLeft is how much longer x waits, its agent idle, before it ends. With its transcript whole (its
// last entry is text, from just before the idle) that is settle after both came; else lateGrace.
func (x running) settleLeft(settle time.Duration, now time.Time) time.Duration {
	left := x.idleSince.Add(lateGrace).Sub(now)
	if x.heard && x.endsOnText && x.updatedAt != nil && x.lastAt != nil {
		if gap := x.updatedAt.Sub(*x.lastAt); gap >= 0 && gap <= idleGap {
			came := *x.idleSince // no later than this, nor than the host's last report
			if x.reportedAt != nil && x.reportedAt.Before(came) {
				came = *x.reportedAt
			}
			left = min(left, latest(came, x.receivedAt).Add(settle).Sub(now))
		}
	}
	return left
}

// over reports whether x's agent has finished and the end of its transcript has had its time to come.
func (x running) over(settle time.Duration, now time.Time) bool {
	return x.agentStatus == "idle" && !x.stale() && !x.steerPending && x.evidence() &&
		(x.steeredAt == nil || now.Sub(*x.steeredAt) >= steerGrace) &&
		x.idleSince != nil && x.settleLeft(settle, now) <= 0
}
