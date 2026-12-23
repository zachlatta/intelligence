package bot

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// What the server before Channels asked of bot_turns to choose what starts next, verbatim (its
// lanes.go), and its start alert's test of a turn that waits too long.
const (
	previousBlocks = `(a.status IN ('starting', 'running') OR (a.own_folder AND a.status IN ('succeeded', 'failed') AND a.collected_at IS NULL AND a.agent_id <> ''
		AND a.finished_at > $2::timestamptz - interval '7 days')
	OR NOT a.own_folder AND a.status IN ('succeeded', 'failed') AND (a.collect_command_id IS NOT NULL AND a.collected_at IS NULL
		OR a.settled_at IS NULL AND a.agent_id <> '' AND a.finished_at > $2::timestamptz - interval '1 day'))`
	previousMain   = `t.lane_id = (SELECT h.id FROM bot_threads h WHERE h.bot_id = t.bot_id AND h.is_default)`
	previousMainR  = `r.lane_id = (SELECT h.id FROM bot_threads h WHERE h.bot_id = r.bot_id AND h.is_default)`
	previousActive = `(SELECT count(*) FROM bot_turns r WHERE r.bot_id = t.bot_id AND r.status IN ('starting', 'running'))`
	previousPlace  = `CASE WHEN b.owner_main THEN ` + previousMain + ` OR (SELECT count(*) FROM bot_turns r WHERE r.bot_id = t.bot_id AND r.status IN ('starting', 'running') AND NOT ` + previousMainR + `)
				< greatest(coalesce(b.max_turns, $3::int) - 1, 1)
			OR t.from_owner AND t.kind = 'message' AND ` + previousActive + ` < coalesce(b.max_turns, $3::int)
		ELSE ` + previousActive + ` < CASE WHEN t.kind = 'message' THEN coalesce(b.max_turns, $3::int) ELSE greatest(coalesce(b.max_turns, $3::int) - 1, 1) END END`
	previousRank = `CASE WHEN t.kind <> 'message' THEN 4 WHEN NOT b.owner_main THEN 0 WHEN ` + previousMain + ` THEN 0 WHEN t.from_owner THEN 1
		WHEN t.urgent THEN 2 ELSE 3 END`
	previousDispatch = `SELECT q.id::text FROM (
			SELECT DISTINCT ON (t.bot_id, t.lane_id) t.id, t.account_id, t.created_at,
				` + previousRank + ` AS rank,
				` + previousPlace + ` AS place FROM bot_turns t JOIN bots b ON b.id = t.bot_id
			WHERE t.status = 'queued' AND b.status = 'active' AND b.deleted_at IS NULL
			  AND (t.start_retry_at IS NULL OR t.start_retry_at <= $2)
			  AND NOT EXISTS (SELECT 1 FROM bot_turns a WHERE a.bot_id = t.bot_id AND a.lane_id = t.lane_id AND ` + previousBlocks + `)
			ORDER BY t.bot_id, t.lane_id, CASE WHEN b.owner_main THEN ` + previousRank + ` END, t.created_at, t.id) q
		WHERE q.place ORDER BY q.rank, q.created_at, q.id LIMIT $1`
	previousDelayed = `SELECT t.id::text FROM bot_turns t WHERE t.status = 'queued' AND t.start_delayed_since <= $1`
)

// Requirement 7: after a rollback the previous server finds topic turns queued, one of them to be
// tried again: it starts none, and alerts for none, and chats and routines start as ever. Back on
// this server they start.
func TestThePreviousServerLeavesQueuedTopicTurnsAlone(t *testing.T) {
	t.Parallel()
	f := commsFixture(t)
	f.ownerMain("beta-bot", true)
	first := f.asks("Plan", "@alpha-bot what is next?").Wakes[0].TurnID
	again := f.asks("Feed", "@beta-bot is it late?").Wakes[0].TurnID
	f.exec(`UPDATE bot_turns SET start_failures = 1, start_retry_at = $2 WHERE id = $1`, again, f.clock.Now().Add(time.Second))
	f.clock.Add(time.Hour)
	chat := f.say("alpha-bot", "", "Hi")
	f.clock.Add(time.Second)
	main := f.say("beta-bot", "", "Hello")
	ids := func(sql string, args ...any) []string {
		t.Helper()
		rows, err := f.d.Owner.Query(f.ctx, sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := ids(previousDispatch, engineBatch, f.clock.Now(), DefaultMaxTurns); !slices.Equal(got, []string{chat, main}) {
		t.Fatalf("the previous server would start %v, want only the chats %s and %s", got, chat, main)
	}
	if got := ids(previousDelayed, f.clock.Now().Add(-alertAfter)); len(got) != 0 {
		t.Fatalf("the previous server would alert for %v", got)
	}
	// it reads a turn's columns by name, and none of them is NULL where it takes no NULL
	if got := ids(`SELECT kind || ' ' || status || ' ' || start_retry_at::date FROM bot_turns WHERE kind = 'comms' ORDER BY id`); len(got) != 2 || !strings.HasPrefix(got[0], "comms queued 9999") {
		t.Fatalf("queued topic turns = %v", got)
	}
	f.exec(`UPDATE bot_turns SET status = 'canceled', finished_at = now() WHERE id IN ($1, $2)`, chat, main)
	f.pass()
	for _, id := range []string{first, again} {
		if _, _, ok := f.started(id); !ok {
			t.Errorf("topic turn %s did not start once this server was back", id)
		}
	}
}
