package bot

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo"
)

// An isolated turn's session is of no use once the turn is over: no turn goes on with it, and its
// transcript is kept here (bot_turn_agents). Left alone it holds its memory until Paseo closes it, an hour
// after it went idle. So the engine has the host archive it. Nothing waits on that: what became of it is
// read from commands alone, and never touches the turn.
const (
	oneTimeQuiet    = 15 * time.Second // nothing new of the session for this long: its last words, or a stop, may still be on the way
	oneTimeWindow   = time.Hour        // after this Paseo has closed it itself
	oneTimeTries    = 5                // then it is left to Paseo
	oneTimeFirstGap = time.Minute      // between the first two tries, and twice as long after each
	oneTimeTTL      = 2 * time.Minute  // a host that comes back later than this is asked anew
)

// oneTimeSessionsSQL are the sessions to archive as of $1. The host looks again, at what only it knows
// (background work, a pending permission, children), and at whether the transcript ends where $seq says.
// Every pass runs it, so what it asks of commands and bot_turns is put as their indexes take it: by t's own columns.
var oneTimeSessionsSQL = fmt.Sprintf(`SELECT t.id::text, t.host, t.agent_id, s.epoch, x.seq
	FROM agents a JOIN bot_turns t ON t.host = a.host AND t.agent_id = a.id JOIN hosts h ON h.name = a.host
	JOIN transcripts s ON s.host = a.host AND s.agent_id = a.id
	CROSS JOIN LATERAL (SELECT max(e.seq_end) AS seq, max(e.received_at) AS received_at FROM transcript_entries e
		WHERE e.host = a.host AND e.agent_id = a.id) x
	CROSS JOIN LATERAL (SELECT count(*) AS n, max(c.created_at) AS last, coalesce(bool_or(c.error LIKE '%%unknown field%%'), false) AS too_old FROM commands c
		WHERE c.host = a.host AND c.created_at >= t.finished_at AND c.kind = '%s' AND c.args->>'agentId' = a.id) tried
	WHERE a.status IN ('idle', 'error') AND h.connected AND h.last_seen > $1::timestamptz - interval '1 minute'
		AND t.isolated_session AND t.runtime = '%s' AND t.kind NOT IN ('message', 'goal', '%s')
		AND t.status IN ('succeeded', 'failed', 'canceled') AND t.finished_at > $1::timestamptz - make_interval(secs => $2)
		-- its files are back, or were given up; a canceled turn's are never fetched
		AND (t.status = 'canceled' OR t.settled_at IS NOT NULL
			AND (t.collected_at IS NOT NULL OR NOT t.own_folder AND t.collect_command_id IS NULL))
		AND x.seq IS NOT NULL AND greatest(t.finished_at, t.collected_at, x.received_at) <= $1::timestamptz - make_interval(secs => $3)
		AND NOT EXISTS (SELECT 1 FROM bot_turns o WHERE o.host = t.host AND o.agent_id = t.agent_id AND o.agent_id <> '' AND o.id <> t.id
			AND (NOT o.isolated_session OR o.status IN ('queued', 'starting', 'running')))
		-- no command is on its way to it (a stop, a start that goes on with it, the last try), nor did anyone write to it since
		AND NOT EXISTS (SELECT 1 FROM commands c WHERE c.host = t.host AND t.agent_id IN (c.args->>'agentId', c.args->>'reuseAgentId')
			AND (c.status IN ('queued', 'sent', 'running') AND c.expires_at > $1 OR c.kind = 'send_message' AND c.created_at >= t.finished_at)
			AND c.created_at >= t.created_at)
		AND NOT tried.too_old AND tried.n < $4 AND (tried.n = 0 OR tried.last <= $1::timestamptz - make_interval(secs => $5 * 2 ^ (tried.n - 1)))
	ORDER BY t.finished_at LIMIT $6`, hostclient.ParkAgentsKind, RuntimePaseo, KindComms)

// archiveOneTimeSessions asks the hosts to archive the sessions of isolated turns that are over and collected.
// Two servers at once may both ask, which does no harm: an archived session is archived.
func (e *Engine) archiveOneTimeSessions(ctx context.Context) error {
	now := e.Store.now()
	rows, err := e.Store.DB.Query(ctx, oneTimeSessionsSQL, now, oneTimeWindow.Seconds(), oneTimeQuiet.Seconds(), oneTimeTries, oneTimeFirstGap.Seconds(), engineBatch)
	if err != nil {
		return err
	}
	type session struct {
		turn, host, agent string
		end               paseo.Cursor
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (session, error) {
		var x session
		return x, r.Scan(&x.turn, &x.host, &x.agent, &x.end.Epoch, &x.end.Seq)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range list {
		if err := e.inTx(ctx, func(tx pgx.Tx, now time.Time) ([]pending, error) {
			_, err := enqueue(ctx, tx, x.host, hostclient.ParkAgentsKind, hostclient.ParkAgentsArgs{AgentID: x.agent, DoneAt: &x.end}, oneTimeTTL, now)
			return nil, err
		}); err != nil {
			errs = append(errs, fmt.Errorf("archive the session of bot turn %s: %w", x.turn, err))
		}
	}
	return errors.Join(errs...)
}
