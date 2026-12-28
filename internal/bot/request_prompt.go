package bot

import (
	"context"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

const openRequestsHeader = "\nStill open (context only). Close with intelligence bot request done|drop --id <n> --why <text>. Drops appear in your next answer.\n"

const lastWorkPrompt = "\nRequest #%d is still open. Tell the owner or close it with intelligence bot request done|drop.\n"

// A final hand-on can also return without a run. Run outcomes already
// carry their instruction in the wake itself, once per delivered run.
func lastWorkTx(ctx context.Context, tx pgx.Tx, t Turn) (bool, error) {
	if t.AskedMessageID == 0 || t.Kind != "message" || t.FromOwner {
		return false, nil
	}
	var last bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (
   SELECT 1 FROM bot_messages m
   WHERE m.turn_id=$1 AND m.asked_message_id=$2 AND m.role='user'
     AND (m.answer_to_message_id IS NOT NULL OR m.no_answer AND m.from_turn_id IS NOT NULL)
 ) AND EXISTS (
   SELECT 1 FROM public.bot_request_facts_for(ARRAY[$2::bigint]) f WHERE f.last_turn_id=$1
     AND f.ended_by_kind IS NULL AND coalesce(cardinality(f.untold_run_ids),0)=0
 )`, t.ID, t.AskedMessageID).Scan(&last)
	return last, err
}

// Use the same ordering as the roster, with no history from other
// requests. A preview cannot ask the host to load an attachment.
func openRequestsTx(ctx context.Context, tx pgx.Tx, b Bot, t Turn) (string, error) {
	rows, err := tx.Query(ctx, `WITH mine AS MATERIALIZED (
 SELECT r.asked_message_id,r.asked_at
 FROM bot_requests r JOIN bot_messages m ON m.id=r.asked_message_id
 WHERE r.state='open' AND r.account_id=$1 AND r.carrier_bot_id=$2
   AND r.asked_message_id<>$3 AND m.turn_id IS DISTINCT FROM $4
   -- The message, its copy or the goal itself carries the link.
   -- A thread can also hold unrelated messages.
   AND ($5::uuid IS NULL OR (
       (m.goal_id IS NULL OR m.goal_id=$5)
       AND NOT EXISTS (SELECT 1 FROM bot_messages c WHERE c.copy_of_message_id=m.id AND c.goal_id<>$5)
       AND NOT EXISTS (SELECT 1 FROM bot_goals g WHERE g.asked_message_id=m.id AND g.id<>$5)))
   AND NOT EXISTS (SELECT 1 FROM bot_messages u WHERE u.turn_id=$4 AND u.role='user'
       AND r.asked_message_id IN (u.copy_of_message_id,u.asked_message_id))
), oldest AS (
 SELECT r.asked_message_id,r.asked_at,count(*) OVER () AS total
 FROM mine r JOIN public.bot_request_facts_for((SELECT array_agg(asked_message_id) FROM mine), false) f USING (asked_message_id)
 WHERE f.ended_by_kind IS NULL AND f.set_for_later_at IS NULL
 ORDER BY r.asked_at,r.asked_message_id LIMIT 5
)
 SELECT r.asked_message_id,m.body,r.total FROM oldest r JOIN bot_messages m ON m.id=r.asked_message_id
 ORDER BY r.asked_at,r.asked_message_id`, b.Account, b.ID, t.AskedMessageID, t.ID, t.GoalID)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	var id int64
	var body string
	var total int
	_, err = pgx.ForEachRow(rows, []any{&id, &body, &total}, func() error {
		if out.Len() == 0 {
			out.WriteString(openRequestsHeader)
		}
		fmt.Fprintf(&out, "#%d %q\n", id, requestPreview(body))
		return nil
	})
	if total > 5 {
		fmt.Fprintf(&out, "+%d more\n", total-5)
	}
	if err != nil {
		return "", err
	}
	last, err := lastWorkTx(ctx, tx, t)
	if last {
		fmt.Fprintf(&out, lastWorkPrompt, t.AskedMessageID)
	}
	return out.String(), err
}

func requestPreview(body string) string {
	const limit = 40
	words := strings.Fields(RedactSecrets(neutralizeAttachments(body)))
	n := 0
	for i, word := range words {
		size := utf8.RuneCountInString(word)
		if i > 0 {
			size++ // one space between words
		}
		if n+size > limit {
			if i == 0 {
				return clipText(word, limit)
			}
			first := strings.Join(words[:i], " ")
			if n < limit {
				first += "…"
			}
			return first
		}
		n += size
	}
	return strings.Join(words, " ")
}
