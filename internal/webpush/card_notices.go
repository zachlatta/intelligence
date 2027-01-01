package webpush

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/needshistory"
)

// LinkCard binds an event to the exact question that produced it in the sender's
// transaction. The browser key is independent of the reusable conversation tag.
func LinkCard(ctx context.Context, tx pgx.Tx, account, event int64, kind, id, post string) (string, error) {
	if event == 0 || id == "" {
		return "", nil
	}
	_, err := tx.Exec(ctx, `UPDATE notices SET card_kind=$3, card_id=$4,
   card_post_id=nullif($5,'')::uuid, card_revision=CASE $3
    WHEN 'proposal' THEN (SELECT revision FROM workflow_proposals WHERE id=$4 AND account_id=$1)
    WHEN 'run' THEN coalesce((SELECT max(id) FROM workflow_run_events WHERE run_id=$4 AND account_id=$1 AND kind='ask'),0)
    WHEN 'goal' THEN coalesce((SELECT max(id) FROM bot_goal_events WHERE goal_id=$4 AND kind='needs_input' AND account_id=$1),0)
    ELSE 0 END
   WHERE account_id=$1 AND id=$2`, account, event, kind, id, post)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("event:%d", event), needshistory.Phone(ctx, tx, account, event)
}

// A post can follow a still-pending member when its group changes lead. In
// that case the post itself remains authoritative. A read cursor never decides
// whether a question was answered. A topic's question whose row is its topic's
// (urgent behind an open decision, or of a bot with one chat) has a notice of
// kind topic with its post: it closes as the question leaves the topic.
const closeEventsSQL = `WITH settled AS (
 SELECT e.id FROM notices e
 WHERE e.card_id IS NOT NULL AND e.cleared_at IS NULL AND (e.card_kind <> 'topic' OR e.card_post_id IS NOT NULL)
 AND NOT CASE
 WHEN e.card_kind='topic' THEN EXISTS (
   SELECT 1 FROM bot_owner_posts p JOIN bots b ON b.id=p.bot_id JOIN comms_topics t ON t.id=p.topic_id
   WHERE p.id=e.card_post_id AND p.account_id=e.account_id AND p.status IN ('waiting','released')
     AND b.deleted_at IS NULL AND t.status='waiting_owner' AND p.topic_message_id=ANY(t.asking_message_ids))
 WHEN e.card_post_id IS NOT NULL THEN EXISTS (
   SELECT 1 FROM bot_owner_posts p JOIN bots b ON b.id=p.bot_id
   WHERE p.id=e.card_post_id AND p.account_id=e.account_id AND p.status='posted'
     AND b.deleted_at IS NULL AND b.owner_main)
 WHEN e.card_kind='goal' THEN EXISTS (
   SELECT 1 FROM bot_goals g JOIN bots b ON b.id=g.bot_id
   WHERE g.id=e.card_id AND g.account_id=e.account_id AND g.status='needs_input' AND b.deleted_at IS NULL
    AND NOT EXISTS (SELECT 1 FROM bot_goal_events a WHERE a.goal_id=g.id AND a.kind='needs_input' AND a.id>e.card_revision))
 -- The single-turn delay alert can precede a failed start. It is the
 -- only notice for that failure. A manual retry resets start_alerted.
 WHEN e.card_kind='failed' THEN EXISTS (
   SELECT 1 FROM bot_turns t WHERE t.id=e.card_id AND t.account_id=e.account_id
    AND t.status IN ('queued','starting') AND t.start_alerted AND t.start_delayed_since IS NOT NULL)
 OR EXISTS (
   SELECT 1 FROM needs_you_candidates n WHERE n.kind='failed' AND n.account_id=e.account_id AND n.id=e.card_id)
 WHEN e.card_kind='run' THEN EXISTS (
   SELECT 1 FROM workflow_runs r WHERE r.id=e.card_id AND r.account_id=e.account_id
   AND (r.status IN ('waiting','parked_signoff') OR
     (r.status IN ('running','stalled','waiting_quota','waiting_gateway') AND EXISTS (
      SELECT 1 FROM workflow_run_events a WHERE a.run_id=r.id AND a.kind='ask' AND a.to_step IS NOT NULL
       AND NOT EXISTS (SELECT 1 FROM workflow_run_events x WHERE x.run_id=r.id AND x.id>a.id AND x.kind='reply'))))
   AND NOT EXISTS (SELECT 1 FROM workflow_run_events a WHERE a.run_id=r.id AND a.id>e.card_revision
                    AND a.kind IN ('ask','reply','denied','signoff_approved'))
   AND NOT EXISTS (SELECT 1 FROM signoff_changes h WHERE h.run_id=r.id AND h.hold_state='waiting'))
 WHEN e.card_kind='proposal' THEN EXISTS (SELECT 1 FROM workflow_proposal_status p
    WHERE p.id=e.card_id AND p.account_id=e.account_id AND p.revision=e.card_revision AND p.effective_status='pending'
    -- Reopening keeps the revision but ends the previous notice's lifetime.
    AND NOT EXISTS (SELECT 1 FROM workflow_proposal_reopens r
                    WHERE r.proposal_id=p.id AND r.reopened_at>e.created_at))
 WHEN e.card_kind='permission' THEN EXISTS (SELECT 1 FROM agent_approval_tokens t
    WHERE t.id=e.card_id AND t.account_id=e.account_id AND t.status='pending' AND t.request_expires_at>now())
 ELSE false END
 LIMIT 128 FOR UPDATE OF e SKIP LOCKED
)
UPDATE notices e SET cleared_at=now() FROM settled s
WHERE e.id=s.id RETURNING e.account_id, 'event:'||e.id`

const closeDigestsSQL = `WITH settled AS (
 SELECT d.id FROM notices d WHERE d.kind='signoff_digest' AND d.cleared_at IS NULL
 AND NOT EXISTS (
   SELECT 1 FROM workflow_runs r JOIN workflow_run_wait_status w ON w.run_id=r.id
   WHERE r.id=ANY(ARRAY(SELECT jsonb_array_elements_text(d.data->'run_ids')::uuid)) AND r.account_id=d.account_id AND r.status='parked_signoff' AND w.needs_owner
    AND NOT EXISTS (SELECT 1 FROM workflow_run_events a WHERE a.run_id=r.id AND a.at>d.sent_at
      AND a.kind IN ('ask','reply','denied','signoff_approved')))
 LIMIT 128 FOR UPDATE OF d SKIP LOCKED
)
UPDATE notices d SET cleared_at=now() FROM settled s
WHERE d.id=s.id RETURNING d.account_id, 'digest:'||coalesce(d.data->>'digest', d.id::text)`

// CloseCards runs after post settlement in the existing server sweep. Two
// servers can share the work. Only the transaction that stamped a row sends
// its close, and a disconnected stream can read the stamp on reconnect.
func CloseCards(ctx context.Context, db *pgxpool.Pool, push Sender) error {
	keys := map[int64][]string{}
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// An older sender recorded the exact post message, but no card identity.
		// Never guess from a conversation, title or notification tag.
		if _, err := tx.Exec(ctx, `UPDATE notices e SET card_post_id=p.id,
 card_kind='decision', card_id=p.id, card_revision=0
 FROM bot_owner_posts p WHERE p.reason='decision' AND p.message_id=e.message_id
  AND p.account_id=e.account_id AND e.bot_id=p.bot_id AND e.kind='bot_alert'
  AND e.card_id IS NULL AND e.created_at>=now()-interval '7 days'`); err != nil {
			return err
		}
		for _, sql := range []string{closeEventsSQL, closeDigestsSQL} {
			rows, err := tx.Query(ctx, sql)
			if err != nil {
				return err
			}
			var account int64
			var key string
			if _, err := pgx.ForEachRow(rows, []any{&account, &key}, func() error { keys[account] = append(keys[account], key); return nil }); err != nil {
				return err
			}
		}
		for account := range keys {
			if _, err := tx.Exec(ctx, "SELECT pg_notify('fleet',$1)", fleet.NotificationsTopic(account)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || push == nil {
		return err
	}
	var errs []error
	for account, ids := range keys {
		for len(ids) > 0 {
			n := min(len(ids), 64)
			if _, _, err := push.SendAccount(ctx, account, Message{CloseCards: ids[:n]}); err != nil {
				errs = append(errs, err)
			}
			ids = ids[n:]
		}
	}
	return errors.Join(errs...)
}
