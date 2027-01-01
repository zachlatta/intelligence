package needshistory

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Retried captures who requested a retry while that identity is still
// known. A failed start can return to the queue with the very same ID.
func Retried(ctx context.Context, tx pgx.Tx, account int64, turn string, delegated bool, now time.Time) error {
	if err := lock(ctx, tx, account); err != nil {
		return err
	}
	actor := "owner"
	if delegated {
		actor = "bot"
	}
	_, err := tx.Exec(ctx, `UPDATE needs_you_history SET closed_at=greatest($3,shown_at),closed_by=$4,close_reason='retried'
 WHERE account_id=$1 AND kind='failed' AND id=$2 AND closed_at IS NULL`, account, turn, now, actor)
	return err
}

// Recover phone issues even when the card and the notice both closed between
// passes. An old server can issue a digest without writing history. Never
// infer a presentation from a pre-migration digest or an unkeyed old alert.
const missingPhone = `WITH since AS (
 SELECT applied_at FROM schema_migrations WHERE version LIKE '%\_needs\_you\_history'
), issued AS (
 SELECT account_id,card_kind kind,card_id id,card_revision revision,created_at at
 FROM notices e WHERE card_id IS NOT NULL AND card_kind<>'topic' AND created_at>=(SELECT applied_at FROM since)
 AND (card_kind<>'failed' OR EXISTS(SELECT 1 FROM bot_turns t WHERE t.id=e.card_id AND t.status='failed'))
 UNION ALL
 SELECT d.account_id,'run',r.id,coalesce((SELECT max(a.id) FROM workflow_run_events a
 WHERE a.run_id=r.id AND a.kind='ask' AND a.at<=d.sent_at),0),d.sent_at
 FROM notices d JOIN workflow_runs r ON r.account_id=d.account_id AND r.id=ANY(ARRAY(SELECT jsonb_array_elements_text(d.data->'run_ids')::uuid))
 WHERE d.kind='signoff_digest' AND d.sent_at>=(SELECT applied_at FROM since)
)
SELECT i.account_id,i.kind,i.id::text,i.revision,ARRAY[i.id]::text[],min(i.at)
FROM issued i WHERE NOT EXISTS (SELECT 1 FROM needs_you_history h
 WHERE h.account_id=i.account_id AND h.kind=i.kind AND i.id=ANY(h.member_ids)
 -- A processed member notice may outlive its group. Only cover issues
 -- from the group's own lifetime when checking for missing phone records.
 AND (h.revision=i.revision OR (h.kind='proposal' AND cardinality(h.member_ids)>1
      AND (h.closed_at IS NULL OR i.at<=h.closed_at)))
 AND h.phone_told AND h.shown_at<=i.at)
GROUP BY i.account_id,i.kind,i.id,i.revision ORDER BY i.account_id,i.kind,i.id,i.revision LIMIT 256`

// Reconcile runs after posts and alerts settle. Work per account, under the
// same lock as presentation. Never use a limited page or a read cursor.
func Reconcile(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, missingPhone)
	if err != nil {
		return err
	}
	phones, err := pgx.CollectRows(rows, pgx.RowToStructByPos[exposure])
	if err != nil {
		return err
	}
	pending := map[int64][]exposure{}
	for _, c := range phones {
		pending[c.Account] = append(pending[c.Account], c)
	}
	rows, err = pool.Query(ctx, "SELECT DISTINCT account_id FROM needs_you_history WHERE closed_at IS NULL AND kind<>'topic'")
	if err != nil {
		return err
	}
	accounts, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return err
	}
	for _, a := range accounts {
		if _, ok := pending[a]; !ok {
			pending[a] = nil
		}
	}
	for account, cards := range pending {
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := lock(ctx, tx, account); err != nil {
				return err
			}
			for _, c := range cards {
				if err := record(ctx, tx, c, true); err != nil {
					return err
				}
			}
			_, err := tx.Exec(ctx, closeSQL, account)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// The view determines whether a question still waits. The source of a
// settled card supplies the actor and event time. A reopened proposal can
// already be back in the view when its first decision reaches this pass.
const closeSQL = `WITH live AS MATERIALIZED (
 SELECT n.kind,n.group_ids,` + RevisionSQL + ` AS revision FROM needs_you n WHERE n.account_id=$1 AND n.kind<>'topic'
), gone AS MATERIALIZED (
 SELECT h.* FROM needs_you_history h
 WHERE h.account_id=$1 AND h.closed_at IS NULL AND h.kind<>'topic'
 AND (NOT EXISTS(SELECT 1 FROM live l WHERE h.kind=l.kind AND ` + sameExposureSQL + `)
 OR (h.kind='proposal' AND cardinality(h.member_ids)=1 AND EXISTS (
 SELECT 1 FROM audit e WHERE e.object_kind='workflow_proposal' AND e.object_id=h.id::text AND e.account_id=$1 AND e.at>=h.shown_at
 AND e.action='request.decided' AND e.data->>'decision' IN ('approved','rejected'))))
), outcomes(kind,id,revision,at,actor,reason) AS (
 SELECT h.kind,h.id,h.revision,coalesce(change.at,p.decided_at,CASE WHEN p.effective_status='expired' THEN p.expires_at END),
 CASE WHEN change.grant_id IS NOT NULL OR (change.data->>'on_behalf_of')::boolean THEN 'bot'
      WHEN change.action IS NOT NULL THEN 'owner'
      WHEN p.status='withdrawn' OR p.decided_agent_token_id IS NOT NULL THEN 'bot'
      WHEN p.status IN ('applied','rejected','undone') THEN 'owner' ELSE 'state' END,
 CASE WHEN change.action='request.edited' THEN 'revised'
      WHEN change.action='request.decided' THEN 'decided'
      WHEN cardinality(h.member_ids)=1 AND p.revision>h.revision THEN 'revised'
      WHEN EXISTS(SELECT 1 FROM workflow_proposals x WHERE x.account_id=h.account_id AND x.replaces_id=p.id) THEN 'replaced'
      WHEN p.status='withdrawn' THEN 'withdrawn'
      WHEN p.effective_status='expired' THEN 'expired'
      WHEN p.status IN ('applied','rejected','undone') THEN 'decided' ELSE 'stale' END
 FROM gone h LEFT JOIN LATERAL (
 SELECT s.* FROM workflow_proposal_status s WHERE s.account_id=h.account_id AND s.id=ANY(h.member_ids)
 ORDER BY s.decided_at DESC NULLS LAST,s.expires_at DESC,s.id LIMIT 1) p ON true
 LEFT JOIN LATERAL (
 SELECT e.* FROM audit e WHERE e.object_kind='workflow_proposal' AND e.object_id=ANY(h.member_ids::text[]) AND e.account_id=h.account_id
 AND ((e.action='request.edited' AND cardinality(h.member_ids)=1 AND (e.data->>'revision')::bigint=h.revision+1)
   OR (e.action='request.decided' AND e.data->>'decision' IN ('approved','rejected') AND e.at>=h.shown_at))
 ORDER BY e.at,e.id LIMIT 1) change ON true
 WHERE h.kind='proposal'
 UNION ALL
 SELECT h.kind,h.id,h.revision,coalesce(e.created_at,o.closed_at),
 CASE WHEN o.status IN ('answered','dismissed') THEN 'owner'
      WHEN e.caller->>'kind'='browser' THEN 'owner'
      WHEN e.caller->>'kind' IN ('agent_token','bot_turn','host_key') OR e.turn_id IS NOT NULL THEN 'bot'
      WHEN e.kind IS NOT NULL THEN 'state'
      WHEN o.status='withdrawn' AND b.deleted_at IS NULL THEN 'bot' ELSE 'state' END,
 CASE WHEN o.status IN ('answered','dismissed') THEN o.status WHEN b.deleted_at IS NOT NULL THEN 'archived'
      WHEN e.kind='canceled' THEN 'canceled' WHEN e.kind='resumed' THEN 'answered'
      WHEN e.kind IS NOT NULL THEN 'ended'
      WHEN o.status='withdrawn' THEN 'withdrawn' ELSE 'ended' END
 FROM gone h LEFT JOIN bot_owner_posts o ON o.account_id=h.account_id AND o.id=h.id
 LEFT JOIN bots b ON b.id=o.bot_id
 -- A sweep withdrawing a goal's post only reflects the action that ended
 -- the wait. Anchor it to the asking turn so earlier rounds cannot decide it.
 LEFT JOIN LATERAL (
   SELECT a.* FROM bot_goal_events ask JOIN bot_goal_events a
     ON a.account_id=ask.account_id AND a.goal_id=ask.goal_id AND a.id>ask.id
   WHERE ask.account_id=o.account_id AND ask.goal_id=o.goal_id AND ask.kind='needs_input'
     AND ask.turn_id=coalesce(o.goal_turn_id,o.turn_id)
     AND a.kind IN ('paused','completed','canceled','resumed') AND a.created_at<=o.closed_at
   ORDER BY a.id LIMIT 1
 ) e ON o.status='withdrawn' AND o.withdraw_reason IS NULL
 WHERE h.kind='decision'
 UNION ALL
 SELECT h.kind,h.id,h.revision,coalesce(t.decided_at,t.request_expires_at),
 CASE WHEN t.decided_via IN ('browser','mcp_card') THEN 'owner'
      WHEN t.status='denied' AND t.decision_note IS DISTINCT FROM 'bot archived' THEN 'bot' ELSE 'state' END,
 CASE WHEN t.status='pending' THEN 'expired' WHEN t.decided_via IN ('browser','mcp_card') THEN 'decided'
      WHEN t.decision_note='bot archived' THEN 'archived' WHEN t.status='denied' THEN 'withdrawn' ELSE 'decided' END
 FROM gone h LEFT JOIN agent_approval_tokens t ON t.account_id=h.account_id AND t.id=h.id WHERE h.kind='permission'
 UNION ALL
 SELECT h.kind,h.id,h.revision,coalesce(e.at,r.updated_at),
 CASE WHEN e.kind='ask' THEN 'state' WHEN e.caller->>'kind'='browser' THEN 'owner'
      WHEN e.agent_token_id IS NOT NULL OR e.actor_host IS NOT NULL OR e.api_key_id IS NOT NULL
        OR e.mcp_token_id IS NOT NULL OR e.caller->>'kind' IN ('agent_token','bot_turn','host_key') THEN 'bot' ELSE 'state' END,
 CASE e.kind WHEN 'ask' THEN 'superseded' WHEN 'cancel' THEN 'canceled' WHEN 'reply' THEN 'answered'
 WHEN 'signoff_approved' THEN 'decided' WHEN 'denied' THEN 'decided' ELSE 'ended' END
 FROM gone h LEFT JOIN workflow_runs r ON r.account_id=h.account_id AND r.id=h.id
 LEFT JOIN LATERAL (SELECT a.* FROM workflow_run_events a WHERE a.run_id=h.id AND a.account_id=h.account_id
 AND a.id>h.revision AND a.kind IN ('reply','denied','signoff_approved','ask','cancel') ORDER BY a.id LIMIT 1) e ON true
 WHERE h.kind='run'
 UNION ALL
 SELECT h.kind,h.id,h.revision,coalesce(e.created_at,g.updated_at),
 CASE WHEN e.caller->>'kind'='browser' THEN 'owner' WHEN e.caller->>'kind' IN ('agent_token','bot_turn','host_key')
 OR e.turn_id IS NOT NULL THEN 'bot' ELSE 'state' END,
 CASE e.kind WHEN 'resumed' THEN 'answered' WHEN 'needs_input' THEN 'superseded' WHEN 'canceled' THEN 'canceled' ELSE 'ended' END
 FROM gone h LEFT JOIN bot_goals g ON g.account_id=h.account_id AND g.id=h.id
 LEFT JOIN LATERAL (SELECT a.* FROM bot_goal_events a WHERE a.goal_id=h.id AND a.account_id=h.account_id AND a.id>h.revision
 AND a.kind IN ('resumed','paused','completed','canceled','needs_input') ORDER BY a.id LIMIT 1) e ON true
 WHERE h.kind='goal'
 UNION ALL
 SELECT h.kind,h.id,h.revision,coalesce(t.dismissed_at,retry.created_at,m.created_at,th.archived_at,b.deleted_at),
 CASE WHEN t.dismissed_at IS NOT NULL OR retry.id IS NOT NULL OR t.status<>'failed' THEN 'owner'
 WHEN m.role='bot' THEN 'bot' WHEN m.origin_class='owner' THEN 'owner' ELSE 'state' END,
 CASE WHEN t.dismissed_at IS NOT NULL THEN 'dismissed' WHEN retry.id IS NOT NULL OR t.status<>'failed' THEN 'retried'
 WHEN m.id IS NOT NULL THEN 'answered' ELSE 'archived' END
 FROM gone h LEFT JOIN bot_turns t ON t.account_id=h.account_id AND t.id=h.id
 LEFT JOIN bot_threads th ON th.id=t.thread_id LEFT JOIN bots b ON b.id=t.bot_id
 LEFT JOIN LATERAL (SELECT x.id,x.created_at FROM bot_turns x WHERE x.retry_of_turn_id=t.id ORDER BY x.created_at LIMIT 1) retry ON true
 LEFT JOIN LATERAL (SELECT a.* FROM bot_messages a LEFT JOIN bot_turns n ON n.id=a.turn_id
 WHERE a.bot_id=t.bot_id AND a.id>(SELECT max(id) FROM bot_messages WHERE turn_id=t.id AND origin_class='owner' AND role='user')
 AND ((a.role='bot' AND NOT a.ack AND a.turn_id IN (t.id,t.retry_of_turn_id)) OR
 (a.role='user' AND a.origin_class='owner' AND n.status IS DISTINCT FROM 'canceled'
 AND (a.thread_id=t.thread_id OR a.created_at>coalesce(t.finished_at,t.created_at))))
 ORDER BY a.id LIMIT 1) m ON true WHERE h.kind='failed'
)
UPDATE needs_you_history h SET closed_at=greatest(coalesce(x.at,now()),h.shown_at),
 closed_by=x.actor,close_reason=x.reason FROM outcomes x
WHERE h.account_id=$1 AND h.kind=x.kind AND h.id=x.id AND h.revision=x.revision AND h.closed_at IS NULL`
