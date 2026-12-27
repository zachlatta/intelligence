package web

import (
	"context"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/bot"
)

// botStartsShown is how many of a thread's turns that could not start its chat shows, newest first.
const botStartsShown = 50

// botStreamStart is one of the thread's turns whose start failed (README, Bots: a turn that cannot
// start): one waiting to be tried again, or one given up on, which the chat shows with its messages.
type botStreamStart struct {
	TurnID      string     `json:"turnId"`
	Kind        string     `json:"kind"`        // message, goal, routine or heartbeat
	RoutineName string     `json:"routineName"` // a routine's turn
	Retrying    bool       `json:"retrying"`
	RetryAt     *time.Time `json:"retryAt" tstype:"string | null"` // retrying: when next (null: now)
	Reason      string     `json:"reason"`                         // why, in plain words that follow a colon
	Detail      string     `json:"detail"`                         // why, as the server or host said it
	Uncertain   bool       `json:"uncertain"`                      // its agent may have started all the same
	CanRetry    bool       `json:"canRetry"`                       // POST /api/bots/{id}/turns/{tid}/retry takes it
	CreatedAt   time.Time  `json:"createdAt" tstype:"string"`
}

// botStreamStarts is "starts": the thread's turns that could not start, newest first, whenever they
// change.
type botStreamStarts struct {
	Starts []botStreamStart `json:"starts"`
}

// readBotStarts is the thread's turns whose start failed and that have not run since, but for a
// reflection, which no chat shows. Of a
// recurring routine's, only its newest turn counts: its next slot has passed any other by. A goal's
// round given up on counts while it holds a message (its next round takes them).
func readBotStarts(ctx context.Context, v viewer, thread string) ([]botStreamStart, error) {
	rows, err := v.pool.Query(ctx, `SELECT t.id::text, t.kind, coalesce(r.name, ''), t.status <> 'failed', t.start_retry_at, t.error, t.start_uncertain,
			t.status = 'failed' AND (t.kind = 'message' OR t.kind <> 'goal' AND r.id IS NOT NULL), t.created_at
		FROM bot_turns t LEFT JOIN bot_routines r ON r.id = t.routine_id
		WHERE t.thread_id = $1 AND t.kind <> 'reflect' AND (t.start_failures > 0 OR t.start_delayed_since IS NOT NULL) AND (t.status IN ('queued', 'starting') OR t.status = 'failed' AND t.start_failed)
		  AND (t.routine_id IS NULL OR r.run_at IS NOT NULL OR NOT EXISTS (
			SELECT 1 FROM bot_turns n WHERE n.routine_id = t.routine_id AND n.created_at > t.created_at))
		  AND (t.kind <> 'goal' OR t.status <> 'failed' OR EXISTS (SELECT 1 FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'user'))
		ORDER BY t.created_at DESC, t.id LIMIT $2`, thread, botStartsShown)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamStart, error) {
		var s botStreamStart
		if err := r.Scan(&s.TurnID, &s.Kind, &s.RoutineName, &s.Retrying, &s.RetryAt, &s.Detail, &s.Uncertain, &s.CanRetry, &s.CreatedAt); err != nil {
			return s, err
		}
		s.CreatedAt = s.CreatedAt.UTC()
		if s.RetryAt != nil {
			at := s.RetryAt.UTC()
			s.RetryAt = &at
		}
		s.Reason = botStartReason(s.Detail)
		return s, nil
	})
}

// botStartReason says in plain words why a turn could not start, from its error.
func botStartReason(detail string) string {
	d := strings.ToLower(detail)
	has := func(words ...string) bool {
		for _, w := range words {
			if strings.Contains(d, w) {
				return true
			}
		}
		return false
	}
	switch {
	case d == "":
		return "it could not start"
	case has(strings.ToLower(bot.NoHostForGroup)): // before NoHostForModel, which it begins with
		return "no always-on connected computer can run its model group"
	case has(strings.ToLower(bot.NoHostForModel)):
		return "no always-on connected computer can run its model"
	case has("allowed to run bot turns"):
		return "no computer that may run bots could take it"
	case has("no connected host"):
		return "no computer was connected to run it"
	case has("no eligible model", "model group", "unknown provider", "model or thinking unavailable"):
		return "no model was available"
	case has("expired", "timed out", "deadline exceeded", "not connected", "connection closed"):
		return "its computer did not answer in time"
	case has("attachment", "attached"):
		return "its attached files could not be sent"
	case has("not an enrolled host", "container runtime", "runtime image"):
		return "it is set up to run somewhere that is not available"
	}
	return "its computer could not start the agent"
}
