package bot

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
)

// Leaving a warm session that has grown large (README, Bots: Large sessions). Each request of a session
// reads its whole context, so one that stays large costs that on every turn, related to what filled it or
// not, and keeps its lane on the model it began on. How large it may grow is not limited: work in progress is
// never cut short. Only between turns, at the start of the next, is a session left that is large and
// either was left alone for a while or has been that large for hours. The new one has the handoff any other
// has, and its model is chosen anew. A session that has nothing to hand over yet is gone on with.

const (
	highContext   = 200_000          // tokens from which a context is large
	highIdle      = 30 * time.Minute // a large session left alone this long is not gone on with
	highResidence = 3 * time.Hour    // nor one that has been large this long, however busy
	archiveRetry  = 5 * time.Minute  // how long after a host did not archive a replaced agent it is asked again
)

// The session_break_reasons of a session left for its size.
const (
	breakHighContextIdle      = "high_context_idle"
	breakHighContextSustained = "high_context_sustained"
)

// contextUse is what a session's context had as a turn of it ended: tokens (0: not known), of at most
// window (0: not known).
type contextUse struct {
	Tokens, Window int64
	EndedAt        time.Time
	Dipped         bool // it was not large for a time in the turn
}

// high: the context is large, or fills three quarters of a model's that takes less.
func (c contextUse) high() bool {
	limit := int64(highContext)
	if c.Window > 0 {
		limit = min(limit, c.Window/4*3)
	}
	return c.Tokens >= limit
}

// contextBreak is why a session with turns (newest first) is not gone on with at now, or "". It has been
// large since the first turn that ended so with none since that ended smaller or was so for a time (compacted, say). A turn that
// says nothing of its context changes nothing, but shows that the session was in use.
func contextBreak(turns []contextUse, now time.Time) string {
	var since time.Time
	for _, t := range turns {
		if t.Tokens == 0 {
			continue
		}
		if !t.high() {
			break
		}
		since = t.EndedAt
		if t.Dipped { // compacted in it, and large again by its end
			break
		}
	}
	switch {
	case since.IsZero():
		return ""
	case now.Sub(turns[0].EndedAt) >= highIdle:
		return breakHighContextIdle
	case now.Sub(since) >= highResidence:
		return breakHighContextSustained
	}
	return ""
}

// contextUsesTx is what the ended turns that match of (an SQL condition on bot_turns) say of their session, newest first.
func contextUsesTx(ctx context.Context, tx pgx.Tx, of string, args ...any) ([]contextUse, error) {
	rows, err := tx.Query(ctx, `SELECT coalesce(context_tokens, 0), coalesce(context_window, 0), finished_at, context_low_at IS NOT NULL FROM bot_turns
		WHERE `+of+` AND finished_at IS NOT NULL ORDER BY finished_at DESC`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[contextUse])
}

// contextBreakTx is contextBreak for agent on host, but "" while it or a sub-agent of it is at work: its work
// is not done, and would end with it. It reads every turn of the session: a busy one has many in three hours.
func contextBreakTx(ctx context.Context, tx pgx.Tx, host, agent string, now time.Time) (string, error) {
	turns, err := contextUsesTx(ctx, tx, `host = $1 AND agent_id = $2 AND agent_id <> ''`, host, agent)
	if err != nil {
		return "", err
	}
	why := contextBreak(turns, now)
	if why == "" {
		return "", nil
	}
	busy, err := agentBusy(ctx, tx, host, agent)
	if err != nil || busy {
		return "", err
	}
	return why, nil
}

// agentBusy reports whether agent on host, or a sub-agent of it at any depth, is at work.
func agentBusy(ctx context.Context, tx pgx.Tx, host, agent string) (busy bool, err error) {
	err = tx.QueryRow(ctx, `WITH RECURSIVE tree AS (
			SELECT id, status FROM agents WHERE host = $1 AND id = $2
			UNION SELECT a.id, a.status FROM agents a JOIN tree ON a.host = $1 AND a.parent_id = tree.id)
		SELECT EXISTS (SELECT 1 FROM tree WHERE status IN ('running', 'initializing'))`, host, agent).Scan(&busy)
	return busy, err
}

// noteContexts copies what each agent's context has now to the newest turn it ran, at work or ended: Paseo
// forgets it when it closes an idle agent. One that is not large (contextUse.high) is noted as such too, as it may
// be large again by the turn's end. A turn someone else has locked gets it in the next pass.
func (e *Engine) noteContexts(ctx context.Context) error {
	_, err := e.Store.DB.Exec(ctx, `UPDATE bot_turns t SET context_tokens = n.context_tokens, context_window = n.context_window,
			context_low_at = CASE WHEN n.context_tokens < least($1, nullif(n.context_window, 0) / 4 * 3) THEN $2 ELSE t.context_low_at END
		FROM (SELECT b.id, a.context_tokens, a.context_window FROM agents a
			CROSS JOIN LATERAL (SELECT id FROM bot_turns WHERE host = a.host AND agent_id = a.id AND agent_id <> ''
				ORDER BY started_at DESC NULLS LAST LIMIT 1) newest
			JOIN bot_turns b ON b.id = newest.id
			WHERE a.context_tokens IS NOT NULL AND (b.context_tokens, b.context_window) IS DISTINCT FROM (a.context_tokens, a.context_window)
			FOR UPDATE OF b SKIP LOCKED) n
		WHERE t.id = n.id`, int64(highContext), e.Store.now())
	return err
}

// lastTurnHeardTx reports whether anything agent on host said or did in the last turn that succeeded on it has
// come: without it, a handoff ends before the session does.
func lastTurnHeardTx(ctx context.Context, tx pgx.Tx, host, agent string) (heard bool, err error) {
	err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcript_entries WHERE host = $1 AND agent_id = $2 AND kind IN ('assistant_message', 'tool_call')
		AND seq_start > (SELECT transcript_seq FROM bot_turns WHERE host = $1 AND agent_id = $2 AND status = 'succeeded' ORDER BY finished_at DESC LIMIT 1))`,
		host, agent).Scan(&heard)
	return heard, err
}

// archiveReplaced has hosts archive the agents whose sessions were left for their size, once the turn that left
// one has succeeded on an agent of its own. Until then, and when that turn fails or is canceled, the agent left is still
// the one its lane goes on with: the last that succeeded (startTurnWith). A turn that succeeded can fail yet, as it settles or
// as the end of an answer that was held back comes (mendCut), so that is waited for; and an archived agent's transcript is
// copied no more, so one that is not here whole is waited for while the last answer may yet be put right.
//
// The host does it only if neither the agent nor a sub-agent is in use by then (OnlyIfIdle), and is asked again while
// it has not: in use, failed, or never answered. One that is archived, or that the host does not know, is done with
// (replaced_agent_archived_at); that an agent is not in the host's report settles nothing. One that a later turn went on
// with is kept. Its transcript stays (bot_turn_agents), and a host asked to go on with an archived agent brings it back.
func (e *Engine) archiveReplaced(ctx context.Context) error {
	now := e.Store.now()
	rows, err := e.Store.DB.Query(ctx, `SELECT t.id::text, t.replaced_agent_host, t.replaced_agent_id, coalesce(c.id::text, ''), coalesce(c.status, ''),
			coalesce((c.result->>'agentBusy')::boolean, false), coalesce(c.finished_at, c.expires_at)
		FROM (SELECT DISTINCT ON (replaced_agent_host, replaced_agent_id) * FROM bot_turns
				WHERE replaced_agent_id <> '' AND replaced_agent_archived_at IS NULL AND status = 'succeeded' AND settled_at IS NOT NULL AND agent_id NOT IN ('', replaced_agent_id)
				ORDER BY replaced_agent_host, replaced_agent_id, started_at DESC) t
			JOIN hosts h ON h.name = t.replaced_agent_host AND h.connected AND h.last_seen > $1::timestamptz - interval '1 minute'
			LEFT JOIN commands c ON c.id = t.replaced_archive_command_id
		WHERE (c.id IS NULL OR c.status IN ('succeeded', 'failed', 'expired') OR c.expires_at <= $1)
			AND NOT EXISTS (SELECT 1 FROM bot_turns o WHERE o.host = t.replaced_agent_host AND o.agent_id = t.replaced_agent_id
				AND (o.started_at > t.started_at OR o.status IN ('starting', 'running')))
			AND NOT EXISTS (SELECT 1 FROM bot_turns o JOIN commands s ON s.id = o.start_command_id
				WHERE o.host = t.replaced_agent_host AND o.status IN ('starting', 'running') AND o.agent_id = '' AND s.args->>'reuseAgentId' = t.replaced_agent_id)
			AND NOT EXISTS (SELECT 1 FROM bot_turns o LEFT JOIN agents a ON a.host = o.host AND a.id = o.agent_id AND a.status <> 'closed'
				LEFT JOIN transcripts w ON w.host = a.host AND w.agent_id = a.id
				WHERE (o.id = t.id OR o.host = t.replaced_agent_host AND o.agent_id = t.replaced_agent_id) AND o.settled_at > $1::timestamptz - $2::interval
					AND (right(o.summary, length($3::text)) = $3::text OR a.id IS NOT NULL AND (w.whole_at IS NULL OR w.whole_at < a.updated_at)))
		LIMIT 500`, now, cutLook, cutOff)
	if err != nil {
		return err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[replacedAgent])
	if err != nil {
		return err
	}
	var errs []error
	for _, a := range list {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) { return nil, archiveReplacedTx(ctx, tx, a, now) }))
	}
	return errors.Join(errs...)
}

// replacedAgent is an agent whose session was left by turn Turn, and the last command to archive it, if any.
type replacedAgent struct {
	Turn, Host, Agent, Command, Status string
	Busy                               bool       // the host found it, or a sub-agent, at work
	EndedAt                            *time.Time // when the command ended, or was to
}

func archiveReplacedTx(ctx context.Context, tx pgx.Tx, a replacedAgent, now time.Time) error {
	var id string // of the turn: another server may be at it, or have been
	err := tx.QueryRow(ctx, `SELECT id::text FROM bot_turns WHERE id = $1 AND replaced_agent_id = $2 AND replaced_agent_archived_at IS NULL AND status = 'succeeded'
		AND coalesce(replaced_archive_command_id::text, '') = $3 FOR UPDATE SKIP LOCKED`, a.Turn, a.Agent, a.Command).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if a.Status == hostclient.CommandSucceeded && !a.Busy {
		_, err := tx.Exec(ctx, `UPDATE bot_turns SET replaced_agent_archived_at = $3
			WHERE replaced_agent_host = $1 AND replaced_agent_id = $2 AND replaced_agent_archived_at IS NULL`, a.Host, a.Agent, now)
		return err
	}
	if a.EndedAt != nil && now.Sub(*a.EndedAt) < archiveRetry {
		return nil
	}
	if busy, err := agentBusy(ctx, tx, a.Host, a.Agent); err != nil || busy {
		return err
	}
	d, err := enqueue(ctx, tx, a.Host, hostclient.ArchiveAgentKind, hostclient.AgentArgs{AgentID: a.Agent, OnlyIfIdle: true}, startTTL, now)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE bot_turns SET replaced_archive_command_id = $2 WHERE id = $1`, a.Turn, d.CommandID)
	return err
}
