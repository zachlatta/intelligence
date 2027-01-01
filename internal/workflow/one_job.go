package workflow

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// One request, one job (README, Bots: Agent sessions). Two turns of a bot can have the same request: a message
// and a topic's post of one turn, or two bots that work on one thing the owner said. So a bot that launches a run
// is told what it launched and gave input to lately, and of its other turns at work; and when another turn of it is,
// or was, at that on the same request, it launches only once it says that this is a separate job. What one turn
// launches is its own to count: it knows what it did.

// ownJobsFor is how far back a bot's own launches and inputs are told to it.
const ownJobsFor = 30 * time.Minute

// ownJob is a launch, an input or a turn at work of the bot that launches now.
type ownJob struct {
	Action   string // launch, proposal-auto-approve (a run it proposed, started as it was filed), input or turn
	Run      string // the run's id, or the turn's
	Title    string
	At       time.Time
	ThisTurn bool
	Same     bool // it is another turn's, on the same request: one turn of a bot sent both, or both cite one message
}

func (j ownJob) String() string {
	what := map[string]string{AgentTokenLaunch: "you launched run ", AgentTokenProposalAutoApprove: "you launched run ", AgentTokenInput: "you gave input to run ", "turn": "another turn of yours is at work: "}[j.Action] + j.Run
	if j.Title != "" {
		what += fmt.Sprintf(" (%q)", j.Title)
	}
	what += " since "
	if j.Action != "turn" {
		what = strings.TrimSuffix(what, "since ") + "at "
	}
	what += j.At.UTC().Format(time.RFC3339)
	switch {
	case j.Action == "turn":
	case j.ThisTurn:
		what += ", in this turn"
	default:
		what += ", in another turn"
	}
	if j.Same {
		what += ", for the same request as this one"
	}
	return what
}

// ownJobsTx is what turn's bot did lately and does now: what is for the same request first, so that no number of
// others hides it, and then the newest. What a turn was asked by, its origins,
// are the turns that sent it its messages or posted what woke it, and the messages it works for or was shown.
func ownJobsTx(ctx context.Context, tx pgx.Tx, account int64, turn string, now time.Time) ([]ownJob, error) {
	rows, err := tx.Query(ctx, `WITH me AS (SELECT * FROM bot_turns WHERE id = $1::uuid AND account_id = $2),
		jobs AS (
			SELECT u.permission AS action, u.run_id::text AS ref, left(coalesce(r.title, ''), 100) AS title, u.at, u.turn_id AS turn
			FROM audit u JOIN bot_turns t ON t.id = u.turn_id JOIN me ON me.bot_id = t.bot_id JOIN workflow_runs r ON r.id = u.run_id
			WHERE u.account_id = $2 AND u.action = 'grant.use' AND u.result = 'done' AND u.permission IN ('launch', 'proposal-auto-approve', 'input') AND u.at > $3
			UNION ALL
			SELECT 'turn', t.id::text, left(h.title, 100), coalesce(t.started_at, t.created_at), t.id
			FROM bot_turns t JOIN me ON me.bot_id = t.bot_id AND me.id <> t.id JOIN bot_threads h ON h.id = t.thread_id
			WHERE t.status IN ('starting', 'running') AND t.kind <> 'reflect'),
		turns AS (SELECT t.* FROM bot_turns t WHERE t.id IN (SELECT turn FROM jobs UNION SELECT id FROM me)),
		posts AS (SELECT t.id, c.turn_id, c.refs FROM turns t JOIN comms_messages c ON c.topic_id = t.topic_id AND c.mentions @> ARRAY[t.bot_id]
			AND c.created_at BETWEEN t.created_at AND coalesce(t.started_at, $4)),
		origins (turn, origin) AS (
			SELECT t.id, 'turn:' || m.from_turn_id FROM turns t JOIN bot_messages m ON m.bot_id = t.bot_id AND m.turn_id = t.id AND m.role = 'user'
			UNION SELECT id, 'turn:' || substring(created_by FROM ':turn:([0-9a-f-]{36})$') FROM turns WHERE kind = 'comms'
			UNION SELECT id, 'turn:' || turn_id FROM posts
			UNION SELECT id, 'message:' || asked_message_id FROM turns
			UNION SELECT p.id, 'message:' || (x ->> 'id') FROM posts p, jsonb_array_elements(p.refs) x WHERE x ->> 'kind' = 'owner_message')
		SELECT j.action, j.ref, j.title, j.at, j.turn = $1::uuid,
			j.turn <> $1::uuid AND EXISTS (SELECT 1 FROM origins a JOIN origins b ON b.origin = a.origin WHERE a.turn = $1::uuid AND b.turn = j.turn) AS same
		FROM jobs j ORDER BY same DESC, j.at DESC, j.ref LIMIT 20`, turn, account, now.Add(-ownJobsFor), now)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ownJob])
}

// oneJobTx is what the bot that launches a run in the turn ctx acts for is told of its other work, or why it
// is not to launch: another turn of it is on the same request, and it did not say that this is a separate job.
func oneJobTx(ctx context.Context, tx pgx.Tx, account int64, separate bool, now time.Time) (string, error) {
	turn, ok := botTurnOf(ctx).(string)
	if !ok {
		return "", nil
	}
	jobs, err := ownJobsTx(ctx, tx, account, turn, now)
	if err != nil || len(jobs) == 0 {
		return "", err
	}
	var same, all []string
	for _, j := range jobs {
		all = append(all, "- "+j.String())
		if j.Same {
			same = append(same, "- "+j.String())
		}
	}
	if len(same) > 0 && !separate {
		return "", conflict("no run was launched: another turn of yours has this request.\n%s\nGive that run your input, or leave it to that turn. "+
			"If this is a separate job, launch it again with --separate-job", strings.Join(same, "\n"))
	}
	return "Your own work of the last 30 minutes, and your other turns at work now:\n" + strings.Join(all, "\n"), nil
}
