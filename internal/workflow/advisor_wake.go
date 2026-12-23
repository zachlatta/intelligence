package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
)

// adviseWakeMost caps how many pending requests are batched into one wake pass per account.
const adviseWakeMost = 50

type pendingAdviceItem struct {
	kind     string
	id       string
	revision int
	asker    string
	summary  string
}

// WakePrimaryBotForAdvice finds accounts with an active primary bot and open proposals or
// permission requests (not filed by the primary bot itself) that have neither current advice nor
// a wake for their current revision, and wakes each account's primary bot ONCE with all of them
// coalesced into a single system message. It sends no owner notification and never decides any
// request. RunStallWatchdog calls it each minute.
func (e *Engine) WakePrimaryBotForAdvice(ctx context.Context) error {
	if e.BotProposals == nil {
		return nil
	}
	now := e.Now()
	rows, err := e.p.Query(ctx, `SELECT DISTINCT b.account_id, b.id::text
		FROM bots b
		WHERE b.is_primary AND b.deleted_at IS NULL AND b.status = 'active'
		  AND (
		      EXISTS (
		          SELECT 1
		          FROM workflow_proposals p
		          JOIN workflow_proposal_status e ON e.id = p.id
		          LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
		              CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
		              p.filed_by_agent_id, p.proposed_by, p.created_at) k ON true
		          WHERE p.account_id = b.account_id
		            AND p.status = 'pending'
		            AND e.effective_status = 'pending'
		            AND p.advisor_woken_revision < p.revision
		            AND k.bot_id IS DISTINCT FROM b.id
		            AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
		                            WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'proposal' AND a.proposal_id = p.id AND a.revision = p.revision)
		      )
		      OR EXISTS (
		          SELECT 1
		          FROM agent_approval_tokens t
		          LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
		          WHERE t.account_id = b.account_id
		            AND t.status = 'pending'
		            AND t.request_expires_at > $1
		            AND t.advisor_woken_at IS NULL
		            AND k.bot_id IS DISTINCT FROM b.id
		            AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
		                            WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'permission' AND a.token_id = t.id AND a.revision = 0)
		      )
		  )`, now)
	if err != nil {
		return err
	}
	type target struct {
		Account int64
		BotID   string
	}
	targets, err := pgx.CollectRows(rows, pgx.RowToStructByPos[target])
	if err != nil {
		return err
	}
	var failures []error
	for _, tgt := range targets {
		if err := pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
			return e.wakePrimaryBotForAdviceTx(ctx, tx, tgt.Account, tgt.BotID)
		}); err != nil {
			failures = append(failures, fmt.Errorf("wake primary bot %s for advice: %w", tgt.BotID, err))
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) wakePrimaryBotForAdviceTx(ctx context.Context, tx pgx.Tx, account int64, botID string) error {
	now := e.Now()
	var items []pendingAdviceItem
	var propIDs []string
	var permIDs []string

	// Lock and collect unwoken pending proposals for this account (excluding primary bot's own).
	pRows, err := tx.Query(ctx, `SELECT p.id::text, p.revision,
			coalesce(
				(SELECT o.name FROM bots o WHERE o.id = k.bot_id),
				(SELECT nullif(btrim(a.title), '') FROM agents a WHERE p.filed_by_agent_id <> '' AND a.id = p.filed_by_agent_id AND 'host:' || a.host = p.proposer LIMIT 1),
				substring(btrim(p.proposed_by) FROM '^[[:alpha:]][[:alpha:] .''-]{0,39}$'),
				'An agent'),
			p.summary
		FROM workflow_proposals p
		JOIN workflow_proposal_status e ON e.id = p.id
		LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
			CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
			p.filed_by_agent_id, p.proposed_by, p.created_at) k ON true
		WHERE p.account_id = $1
		  AND p.status = 'pending'
		  AND e.effective_status = 'pending'
		  AND p.advisor_woken_revision < p.revision
		  AND k.bot_id IS DISTINCT FROM $2::uuid
		  AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
		                  WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'proposal' AND a.proposal_id = p.id AND a.revision = p.revision)
		ORDER BY p.created_at ASC, p.id ASC
		LIMIT $3
		FOR UPDATE OF p SKIP LOCKED`, account, botID, adviseWakeMost)
	if err != nil {
		return err
	}
	for pRows.Next() {
		var it pendingAdviceItem
		it.kind = "proposal"
		if err := pRows.Scan(&it.id, &it.revision, &it.asker, &it.summary); err != nil {
			pRows.Close()
			return err
		}
		items = append(items, it)
		propIDs = append(propIDs, it.id)
	}
	pRows.Close()
	if err := pRows.Err(); err != nil {
		return err
	}

	// Lock and collect unwoken pending permission requests (excluding primary bot's own).
	rem := adviseWakeMost - len(items)
	if rem > 0 {
		tRows, err := tx.Query(ctx, `SELECT t.id::text,
				coalesce(
					(SELECT o.name FROM bots o WHERE o.id = k.bot_id),
					(SELECT nullif(btrim(a.title), '') FROM agents a WHERE a.host = t.requested_host AND a.id = t.requested_agent_id),
					'An agent'),
				t.reason
			FROM agent_approval_tokens t
			LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
			WHERE t.account_id = $1
			  AND t.status = 'pending'
			  AND t.request_expires_at > $2
			  AND t.advisor_woken_at IS NULL
			  AND k.bot_id IS DISTINCT FROM $3::uuid
			  AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
			                  WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'permission' AND a.token_id = t.id AND a.revision = 0)
			ORDER BY t.created_at ASC, t.id ASC
			LIMIT $4
			FOR UPDATE OF t SKIP LOCKED`, account, now, botID, rem)
		if err != nil {
			return err
		}
		for tRows.Next() {
			var it pendingAdviceItem
			it.kind = "permission"
			it.revision = 0
			if err := tRows.Scan(&it.id, &it.asker, &it.summary); err != nil {
				tRows.Close()
				return err
			}
			items = append(items, it)
			permIDs = append(permIDs, it.id)
		}
		tRows.Close()
		if err := tRows.Err(); err != nil {
			return err
		}
	}

	if len(items) == 0 {
		return nil
	}

	if err := e.BotProposals.WakeAdviceTx(ctx, tx, account, botID, formatAdviceWake(items)); err != nil {
		return err
	}
	if len(propIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals SET advisor_woken_revision = revision WHERE id = ANY($1::uuid[])`, propIDs); err != nil {
			return err
		}
	}
	if len(permIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET advisor_woken_at = $2 WHERE id = ANY($1::uuid[])`, permIDs, now); err != nil {
			return err
		}
	}
	return nil
}

func formatAdviceWake(items []pendingAdviceItem) string {
	var b strings.Builder
	if len(items) == 1 {
		b.WriteString("A new request is waiting in Needs you and needs your one-line advice:\n\n")
	} else {
		fmt.Fprintf(&b, "%d new requests are waiting in Needs you and need your one-line advice:\n\n", len(items))
	}
	for _, it := range items {
		summary := clipRunes(oneLine(it.summary), 160)
		if summary == "" {
			summary = "(no summary)"
		}
		fmt.Fprintf(&b, "- %s `%s` (revision %d, from %s): %s\n", it.kind, it.id, it.revision, oneLine(it.asker), summary)
	}
	b.WriteString("\nFor each request:\n" +
		"1. Inspect its full details via `intelligence sql` (`workflow_proposal_status`, `agent_approval_token_status`, `needs_you`).\n" +
		"2. Record your one-line opinion with:\n" +
		"   `intelligence bot advise --id <id> --revision <rev> --verdict approve|not_now|look_first --reason \"<plain words, at most 120 chars>\"`\n" +
		"3. If you cannot judge a request or lack context, advise `look_first` and say why in plain words.\n" +
		"4. Never approve, reject, deny, edit or withdraw any request from this wake. Do not call `intelligence bot notify`.\n" +
		"5. When finished, run `intelligence bot quiet` so nothing is posted to chat.")
	return b.String()
}
