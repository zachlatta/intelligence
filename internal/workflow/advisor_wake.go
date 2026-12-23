package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// adviseWakeMost caps how many pending requests are batched into one wake pass per account.
	adviseWakeMost = 50
	// adviceWakeMaxAttempts caps total wake tries per request revision (1 initial + 2 retries).
	adviceWakeMaxAttempts = 3
	// adviceWakeRetryBackoff is how long after a wake that ended without advising before retrying.
	adviceWakeRetryBackoff = 5 * time.Minute
	// adviceThreadTitle matches internal/bot's dedicated advice thread title.
	adviceThreadTitle = "Request advice"
)

type pendingAdviceItem struct {
	kind     string
	id       string
	revision int
	asker    string
	summary  string
}

// WakePrimaryBotForAdvice finds accounts with an active primary bot and open proposals or
// permission requests (not filed by the primary bot itself) that have neither current advice nor
// a deliberate withdrawal for their current revision, and either have not been woken yet for this
// revision or whose previous wake ended without advising after adviceWakeRetryBackoff (up to
// adviceWakeMaxAttempts tries). It wakes each account's primary bot ONCE with all eligible
// requests coalesced into a single system message. It sends no owner notification and never
// decides any request. RunStallWatchdog calls it each minute.
func (e *Engine) WakePrimaryBotForAdvice(ctx context.Context) error {
	if e.BotProposals == nil {
		return nil
	}
	now := e.Now()
	retryBefore := now.Add(-adviceWakeRetryBackoff)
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
		            AND (p.advisor_woken_revision < p.revision
		                 OR (p.advisor_wake_attempts < $2
		                     AND (p.advisor_woken_at IS NULL OR p.advisor_woken_at <= $3)
		                     AND NOT EXISTS (
		                         SELECT 1 FROM bot_turns bt JOIN bot_threads th ON th.id = bt.thread_id
		                         WHERE bt.bot_id = b.id AND th.title = $4 AND th.archived_at IS NULL
		                           AND bt.status IN ('queued', 'starting', 'running'))))
		            AND k.bot_id IS DISTINCT FROM b.id
		            AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
		                            WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'proposal' AND a.proposal_id = p.id AND a.revision = p.revision)
		            AND NOT EXISTS (SELECT 1 FROM workflow_prefill_entries w
		                            WHERE w.target_kind = 'proposal' AND w.proposal_id = p.id AND w.revision = p.revision
		                              AND w.bot_id = b.id AND w.status = 'withdrawn')
		      )
		      OR EXISTS (
		          SELECT 1
		          FROM agent_approval_tokens t
		          LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
		          WHERE t.account_id = b.account_id
		            AND t.status = 'pending'
		            AND t.request_expires_at > $1
		            AND (t.advisor_woken_at IS NULL
		                 OR (t.advisor_wake_attempts < $2
		                     AND t.advisor_woken_at <= $3
		                     AND NOT EXISTS (
		                         SELECT 1 FROM bot_turns bt JOIN bot_threads th ON th.id = bt.thread_id
		                         WHERE bt.bot_id = b.id AND th.title = $4 AND th.archived_at IS NULL
		                           AND bt.status IN ('queued', 'starting', 'running'))))
		            AND k.bot_id IS DISTINCT FROM b.id
		            AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
		                            WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'permission' AND a.token_id = t.id AND a.revision = 0)
		            AND NOT EXISTS (SELECT 1 FROM workflow_prefill_entries w
		                            WHERE w.target_kind = 'permission' AND w.token_id = t.id AND w.revision = 0
		                              AND w.bot_id = b.id AND w.status = 'withdrawn')
		      )
		  )`, now, adviceWakeMaxAttempts, retryBefore, adviceThreadTitle)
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
	retryBefore := now.Add(-adviceWakeRetryBackoff)

	// Check whether an advice turn is already queued/running: new requests/revisions still steer it,
	// while retries wait until the current advice turn has finished.
	var busy bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM bot_turns bt JOIN bot_threads th ON th.id = bt.thread_id
		WHERE bt.bot_id = $1::uuid AND th.title = $2 AND th.archived_at IS NULL
		  AND bt.status IN ('queued', 'starting', 'running')
	)`, botID, adviceThreadTitle).Scan(&busy); err != nil {
		return err
	}

	var items []pendingAdviceItem
	var propIDs []string
	var permIDs []string

	// Lock and collect eligible pending proposals for this account (excluding primary bot's own and withdrawn).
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
		  AND (p.advisor_woken_revision < p.revision
		       OR (NOT $6 AND p.advisor_wake_attempts < $4 AND (p.advisor_woken_at IS NULL OR p.advisor_woken_at <= $5)))
		  AND k.bot_id IS DISTINCT FROM $2::uuid
		  AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
		                  WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'proposal' AND a.proposal_id = p.id AND a.revision = p.revision)
		  AND NOT EXISTS (SELECT 1 FROM workflow_prefill_entries w
		                  WHERE w.target_kind = 'proposal' AND w.proposal_id = p.id AND w.revision = p.revision
		                    AND w.bot_id = $2::uuid AND w.status = 'withdrawn')
		ORDER BY p.created_at ASC, p.id ASC
		LIMIT $3
		FOR UPDATE OF p SKIP LOCKED`, account, botID, adviseWakeMost, adviceWakeMaxAttempts, retryBefore, busy)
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

	// Lock and collect eligible pending permission requests (excluding primary bot's own and withdrawn).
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
			  AND (t.advisor_woken_at IS NULL
			       OR (NOT $7 AND t.advisor_wake_attempts < $5 AND t.advisor_woken_at <= $6))
			  AND k.bot_id IS DISTINCT FROM $3::uuid
			  AND NOT EXISTS (SELECT 1 FROM workflow_prefills a
			                  WHERE a.active AND a.source = 'primary_bot' AND a.target_kind = 'permission' AND a.token_id = t.id AND a.revision = 0)
			  AND NOT EXISTS (SELECT 1 FROM workflow_prefill_entries w
			                  WHERE w.target_kind = 'permission' AND w.token_id = t.id AND w.revision = 0
			                    AND w.bot_id = $3::uuid AND w.status = 'withdrawn')
			ORDER BY t.created_at ASC, t.id ASC
			LIMIT $4
			FOR UPDATE OF t SKIP LOCKED`, account, now, botID, rem, adviceWakeMaxAttempts, retryBefore, busy)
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
		if _, err := tx.Exec(ctx, `UPDATE workflow_proposals
			SET advisor_wake_attempts = CASE WHEN advisor_woken_revision < revision THEN 1 ELSE advisor_wake_attempts + 1 END,
			    advisor_woken_revision = revision,
			    advisor_woken_at = $2
			WHERE id = ANY($1::uuid[])`, propIDs, now); err != nil {
			return err
		}
	}
	if len(permIDs) > 0 {
		if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens
			SET advisor_wake_attempts = advisor_wake_attempts + 1,
			    advisor_woken_at = $2
			WHERE id = ANY($1::uuid[])`, permIDs, now); err != nil {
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
