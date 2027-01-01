// Package needshistory records presentation and settlement of owner cards.
package needshistory

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A run or goal may ask again without changing its ID. Leave the proposal
// revision used for approval alone and send this identity with the rendered row.
const RevisionSQL = `CASE n.kind
 WHEN 'run' THEN coalesce((SELECT max(e.id) FROM workflow_run_events e WHERE e.run_id=n.id AND e.kind='ask'),0)
 WHEN 'goal' THEN coalesce((SELECT max(e.id) FROM bot_goal_events e WHERE e.goal_id=n.id AND e.kind='needs_input'),0)
 ELSE n.revision END`

type Card struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
}

type exposure struct {
	Account  int64
	Kind     string
	ID       string
	Revision int64
	Members  []string
	At       time.Time
}

// Shown accepts only identities still present for this owner. No page limit,
// client clock, phone flag or client-supplied group membership participates.
func Shown(ctx context.Context, pool *pgxpool.Pool, account int64, cards []Card) error {
	data, err := json.Marshal(cards)
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := lock(ctx, tx, account); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT n.account_id,n.kind,n.id::text,c.revision,n.group_ids::text[],statement_timestamp()
 FROM needs_you n JOIN (SELECT DISTINCT * FROM jsonb_to_recordset($2) AS x(kind text,id uuid,revision bigint)) c
 ON c.kind=n.kind AND c.id=n.id
 WHERE n.account_id=$1 AND n.kind<>'topic' AND c.revision=`+RevisionSQL, account, data)
		if err != nil {
			return err
		}
		return recordRows(ctx, tx, rows, false)
	})
}

// Serialize group matching across browser tabs and phone senders, including
// the first insert when there is no history row to lock yet.
func lock(ctx context.Context, tx pgx.Tx, account int64) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('needs_you_history', $1))", account)
	return err
}

func recordRows(ctx context.Context, tx pgx.Tx, rows pgx.Rows, phone bool) error {
	cards, err := pgx.CollectRows(rows, pgx.RowToStructByPos[exposure])
	if err != nil {
		return err
	}
	for _, c := range cards {
		if err := record(ctx, tx, c, phone); err != nil {
			return err
		}
	}
	return nil
}

// Both presentation and settlement compare an open history row h with a
// live card l. A group's revision belongs to its original lead. A remaining
// member can have a different revision already, so look for a later edit
// or reopening of that member instead of comparing the two counters.
const sameExposureSQL = `h.member_ids && l.group_ids AND CASE
 WHEN h.kind='proposal' AND cardinality(h.member_ids)>1 THEN
   cardinality(l.group_ids)>1 OR NOT EXISTS (
     SELECT 1 FROM audit e
     WHERE e.account_id=h.account_id AND e.object_kind='workflow_proposal' AND e.object_id=l.group_ids[1]::text
       AND e.action IN ('request.edited','request.reopened') AND e.at>h.shown_at)
 ELSE h.revision=l.revision END`

func record(ctx context.Context, tx pgx.Tx, c exposure, phone bool) error {
	// The lead may already have left the group. Retain the first lead as
	// the durable key and remember every member that can succeed it.
	_, err := tx.Exec(ctx, `INSERT INTO needs_you_history AS h(account_id,kind,id,revision,member_ids,shown_at,phone_told)
 SELECT $1,$2,coalesce(prior.id,$3::uuid),coalesce(prior.revision,$4),$5::uuid[],$6,$7
 FROM (SELECT 1) seed LEFT JOIN (
    SELECT h.id,h.revision FROM needs_you_history h
    CROSS JOIN (SELECT $4::bigint AS revision,$5::uuid[] AS group_ids) l
    WHERE h.account_id=$1 AND h.kind=$2 AND h.closed_at IS NULL AND `+sameExposureSQL+`
    ORDER BY h.shown_at,h.id LIMIT 1
 ) prior ON true
 ON CONFLICT(account_id,kind,id,revision) DO UPDATE SET
 shown_at=least(h.shown_at,excluded.shown_at),phone_told=h.phone_told OR excluded.phone_told,
 member_ids=ARRAY(SELECT DISTINCT m FROM unnest(h.member_ids||excluded.member_ids) m ORDER BY m)
 WHERE excluded.shown_at<h.shown_at OR (excluded.phone_told AND NOT h.phone_told)
 OR NOT h.member_ids @> excluded.member_ids`, c.Account, c.Kind, c.ID, c.Revision, c.Members, c.At, phone)
	return err
}

// Phone records the issue, not whether a device displayed the notice.
// Capture proposal membership here before the group can lose its lead.
func Phone(ctx context.Context, tx pgx.Tx, account, event int64) error {
	if err := lock(ctx, tx, account); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT e.account_id,e.card_kind,e.card_id::text,e.card_revision,
 coalesce(CASE WHEN e.card_kind='proposal' THEN (SELECT p.group_ids FROM workflow_proposals_pending p
 WHERE p.account_id=e.account_id AND p.id=e.card_id AND p.revision=e.card_revision) END,ARRAY[e.card_id])::text[],e.created_at
 FROM notification_events e WHERE e.id=$2 AND e.account_id=$1 AND e.card_kind<>'topic'
 AND (e.card_kind<>'failed' OR EXISTS(SELECT 1 FROM bot_turns t WHERE t.id=e.card_id AND t.status='failed'))`, account, event)
	if err != nil {
		return err
	}
	return recordRows(ctx, tx, rows, true)
}
