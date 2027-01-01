package bot

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/caller"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Sessions of a bot that runs in containers (docs/bots.md, V2 container turns). A turn's container goes with it, but its
// host keeps the provider's session of one that succeeded, and gives it to the lane's next turn. The server says which
// turn may go on with which: the rules are a warm agent's (startTurnWith, rotate.go), and some of its own (keptSessionTx).
// bot_turns has each session's id, how full its context is, and what became of it.

const (
	sessionTTL  = runner.BotSessionTTL
	routineIdle = time.Hour // when a host's Paseo closes an idle agent, with which a routine's session ends
)

// The session_break_reasons of a container turn, beside a warm agent's.
const (
	breakStartFailed    = "start_failed"
	breakPrevTurnFailed = "prev_turn_failed"
	breakRoutineIdle    = "routine_idle"
	breakContextUnknown = "context_unknown"
	breakSessionNotKept = "session_not_kept"
	breakSessionExpired = "session_expired"
)

// The session_break_reasons of a container turn whose lane has had a session, but none that a turn may go on with.
const (
	breakRuntimeChanged  = "runtime_changed"
	breakMainChatChanged = "main_chat_changed"
)

// warmFrom is sessionOf for the turn whose session a turn of b in lane may go on with. One in a container is its lane's
// alone.
func (b Bot) warmFrom(lane string) string {
	if b.Runtime == RuntimeContainer {
		return `(` + b.sessionOf(lane) + ` AND p.lane_id = '` + lane + `'::uuid)`
	}
	return b.sessionOf(lane)
}

// noSessionReasonTx is why turn id of b, in a container, has no earlier turn in lane whose session it may go on with, by the last one it is
// told of (handoffFrom): it failed or was canceled, was on a host's own Paseo, or was in the main chat before that chat changed.
func noSessionReasonTx(ctx context.Context, tx pgx.Tx, b Bot, lane, id string) (string, error) {
	var why string
	err := tx.QueryRow(ctx, `SELECT CASE WHEN p.status IN ('failed', 'canceled') AND `+b.warmFrom(lane)+` THEN $3
			WHEN p.runtime <> $4 THEN $5 ELSE $6 END
		FROM bot_turns p WHERE p.bot_id = $1 AND p.id <> $2 AND `+b.handoffFrom(lane)+` AND NOT p.isolated_session
			AND (p.agent_id <> '' OR p.runtime = 'container' AND p.status = 'canceled' AND p.host <> '') -- canceled as it started
		ORDER BY coalesce(p.finished_at, p.started_at, p.created_at) DESC LIMIT 1`,
		b.ID, id, breakPrevTurnFailed, b.Runtime, breakRuntimeChanged, breakMainChatChanged).Scan(&why)
	if errors.Is(err, pgx.ErrNoRows) {
		return "no_prior_session", nil
	}
	return why, err
}

// keptSessionTx is the session that turn t of b in lane may go on with in a container, or why it goes on with none: that of prev, the
// lane's last succeeded turn as startTurnWith picks it ("": none), if nothing went wrong in the lane since, its context is known not to
// have grown too large, and its host still has it.
func keptSessionTx(ctx context.Context, tx pgx.Tx, b Bot, lane, prev string, t Turn, now time.Time) (*hostclient.BotSessionResume, string, error) {
	if prev == "" {
		return nil, "", nil
	}
	s := hostclient.BotSessionResume{TurnID: prev}
	var notKept string
	var keptAt *time.Time
	var dropped, failedSince bool
	var endedAt time.Time
	err := tx.QueryRow(ctx, `SELECT p.session_id, p.session_not_kept, p.session_kept_at, p.session_dropped_at IS NOT NULL, coalesce(p.finished_at, p.created_at),
			EXISTS (SELECT 1 FROM bot_turns o WHERE o.bot_id = p.bot_id AND o.lane_id = p.lane_id AND o.id <> $2 AND NOT o.isolated_session
				AND o.started_at > p.started_at AND o.status IN ('failed', 'canceled'))
		FROM bot_turns p WHERE p.id = $1`, prev, t.ID).
		Scan(&s.SessionID, &notKept, &keptAt, &dropped, &endedAt, &failedSince)
	if err != nil {
		return nil, "", err
	}
	switch {
	case t.StartFailures > 0: // the start that failed may have had it
		return nil, breakStartFailed, nil
	case failedSince:
		return nil, breakPrevTurnFailed, nil
	case t.Kind != "message" && t.Kind != "goal" && now.Sub(endedAt) >= routineIdle: // as startTurnWith's routineClosed
		return nil, breakRoutineIdle, nil
	}
	if s.SessionID != "" {
		turns, err := contextUsesTx(ctx, tx, `bot_id = $1 AND lane_id = $2::uuid AND session_id = $3 AND runtime = $4`, b.ID, lane, s.SessionID, RuntimeContainer)
		if err != nil {
			return nil, "", err
		}
		if why := contextBreak(turns, now); why != "" { // use any available handoff without delaying rotation
			return nil, why, nil
		}
	}
	switch {
	case notKept == breakContextUnknown:
		return nil, breakContextUnknown, nil
	case s.SessionID == "" || keptAt == nil:
		return nil, breakSessionNotKept, nil
	case now.Sub(*keptAt) >= sessionTTL:
		return nil, breakSessionExpired, nil
	case dropped:
		return nil, breakSessionNotKept, nil
	}
	return &s, "", nil
}

// hostKeepsSessions reports whether host gives a container turn its lane's session (bot_sessions of hosts.features).
func hostKeepsSessions(ctx context.Context, tx pgx.Tx, host string) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT coalesce((SELECT 'bot_sessions' = ANY (features) FROM hosts WHERE name = $1), false)`, host).Scan(&ok)
	return ok, err
}

// containerSession is what a turn that starts on host is told of its lane's session: nil when it is to have and leave none.
// It goes on with s.Session if startTurnWith had it go on with the lane's last agent there (ReuseAgentID), on the model it is on.
func containerSession(ctx context.Context, tx pgx.Tx, s StartSpec, host string) (*hostclient.BotContainerSession, error) {
	keeps, err := hostKeepsSessions(ctx, tx, host)
	if err != nil || !keeps || s.Args.IsolatedSession {
		return nil, err
	}
	out := &hostclient.BotContainerSession{LaneID: s.Lane}
	if s.Session != nil && s.Args.ReuseAgentID != "" && host == s.ReuseHost {
		out.Resume = s.Session
	}
	return out, nil
}

// noteSessionTx records what a container turn's host said of its session as it finished.
func noteSessionTx(ctx context.Context, tx pgx.Tx, turnID string, s *runner.BotTurnSession, now time.Time) error {
	if s == nil {
		return nil
	}
	const most = 1_000_000_000 // more is no count of tokens
	id, tokens, window := "", s.ContextTokens, s.ContextWindow
	if uuidRe.MatchString(s.ID) {
		id = s.ID
	}
	if tokens < 0 || tokens > most {
		tokens = 0
	}
	if window < 0 || window > most {
		window = 0
	}
	low := tokens > 0 && !contextUse{Tokens: tokens, Window: window}.high()
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET session_id = $2, context_tokens = nullif($3::bigint, 0), context_window = nullif($4::bigint, 0),
			context_low_at = CASE WHEN $5 THEN $6 ELSE context_low_at END WHERE id = $1`, turnID, id, tokens, window, low, now); err != nil {
		return err
	}
	why := clipText(caller.Clean(s.ResumeFailed), 64)
	if why == "" {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET reused_agent = false, session_break_reason = $2, agent_id = coalesce(nullif($3, ''), agent_id) WHERE id = $1`,
		turnID, why, caller.Clean(s.AgentID))
	return err
}

// sessionToKeepTx is what the collect of finished turn t has its host keep, or nil, with the reason on the turn when it succeeded.
func sessionToKeepTx(ctx context.Context, tx pgx.Tx, t Turn) (*hostclient.BotSessionKeep, error) {
	var k hostclient.BotSessionKeep
	var isolated, known, archived, able bool
	if err := tx.QueryRow(ctx, `SELECT t.lane_id::text, t.provider, t.model, t.session_id, t.isolated_session, t.context_tokens IS NOT NULL,
			b.deleted_at IS NOT NULL, coalesce((SELECT 'bot_sessions' = ANY (h.features) FROM hosts h WHERE h.name = t.host), false)
		FROM bot_turns t JOIN bots b ON b.id = t.bot_id WHERE t.id = $1`, t.ID).
		Scan(&k.LaneID, &k.Provider, &k.Model, &k.SessionID, &isolated, &known, &archived, &able); err != nil {
		return nil, err
	}
	if t.Status != TurnSucceeded || isolated {
		return nil, nil
	}
	why := ""
	switch {
	case !able:
		why = "host_too_old"
	case archived:
		why = "bot_archived"
	case k.SessionID == "":
		why = "not_reported"
	case !known: // it could grow unseen
		why = breakContextUnknown
	case runner.BotSession{BotID: t.BotID, LaneID: k.LaneID, TurnID: t.ID, Provider: k.Provider, Model: k.Model, SessionID: k.SessionID}.Validate() != nil:
		why = "provider_unknown"
	default:
		return &k, nil
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET session_not_kept = $2 WHERE id = $1`, t.ID, why)
	return nil, err
}

// sessionCollectedTx records whether t's host kept its session, from its collect's result.
func sessionCollectedTx(ctx context.Context, tx pgx.Tx, t Turn, c commandRow, now time.Time) error {
	var kept bool
	why := "collect_failed"
	if s := c.result.BotSession; s != nil && c.status == hostclient.CommandSucceeded {
		kept, why = s.Kept, cmp.Or(clipText(caller.Clean(s.Reason), 64), "not_kept")
	}
	_, err := tx.Exec(ctx, `UPDATE bot_turns SET session_kept_at = CASE WHEN $2 THEN $4::timestamptz END, session_not_kept = CASE WHEN $2 THEN '' ELSE $3 END
		WHERE id = $1 AND runtime = $5 AND status = 'succeeded' AND session_id <> '' AND session_not_kept = '' AND session_kept_at IS NULL AND NOT isolated_session`,
		t.ID, kept, why, now, RuntimeContainer)
	return err
}

// dropSessions has hosts delete the kept sessions that no turn will go on with: of a bot that is archived or runs in no container
// any more, and of a lane that has gone on without it, on another host or with a turn that did not succeed. The host of one that the
// lane's next turn there had or replaced has seen to it, and any host does by itself after sessionTTL, so nothing here is tried twice.
func (e *Engine) dropSessions(ctx context.Context) error {
	now := e.Store.now()
	const later = `EXISTS (SELECT 1 FROM bot_turns o WHERE o.bot_id = t.bot_id AND o.lane_id = t.lane_id AND NOT o.isolated_session AND o.started_at > t.started_at AND `
	if _, err := e.Store.DB.Exec(ctx, `UPDATE bot_turns SET session_dropped_at = $1 WHERE id IN (SELECT t.id FROM bot_turns t
			WHERE t.session_kept_at IS NOT NULL AND t.session_dropped_at IS NULL
				AND (t.session_kept_at <= $1::timestamptz - $2::interval OR `+later+`o.host = t.host AND o.runtime = 'container' AND o.running_at IS NOT NULL))
			FOR UPDATE SKIP LOCKED)`, now, sessionTTL); err != nil {
		return err
	}
	rows, err := e.Store.DB.Query(ctx, `SELECT t.id::text FROM bot_turns t JOIN bots b ON b.id = t.bot_id
		WHERE t.session_kept_at IS NOT NULL AND t.session_dropped_at IS NULL AND (b.deleted_at IS NOT NULL OR b.runtime <> 'container'
			OR `+later+`(o.host <> t.host AND o.running_at IS NOT NULL OR o.status IN ('failed', 'canceled')))) LIMIT 500`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			var host string
			var a hostclient.BotSessionDropArgs
			err := tx.QueryRow(ctx, `UPDATE bot_turns SET session_dropped_at = $2 WHERE id = (SELECT id FROM bot_turns
				WHERE id = $1 AND session_dropped_at IS NULL FOR UPDATE SKIP LOCKED) RETURNING host, bot_id::text, lane_id::text, id::text`, id, now).
				Scan(&host, &a.BotID, &a.LaneID, &a.TurnID)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil, nil
			}
			if err != nil {
				return nil, err
			}
			err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
				_, err := enqueue(ctx, sp, host, hostclient.BotSessionDropKind, a, sessionTTL, now)
				return err
			})
			if err != nil { // the host is gone, say
				e.logf("bot %s turn %s: its session's removal not queued: %v", a.BotID, id, err)
			}
			return nil, nil
		}))
	}
	return errors.Join(errs...)
}
