package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
	// AdviceThreadTitle names the primary bot's thread that the wakes go to.
	AdviceThreadTitle = "Request advice"
)

type pendingAdviceItem struct {
	kind     string
	id       string
	revision int
	asker    string
	summary  string
	bots     []string // of a group of bot changes, those that the advice goes for: it is asked of once
}

// WakePrimaryBotForAdvice first handles assigned run decisions. It then finds, for each account's active primary bot, open proposals and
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
	decisionErr := e.sweepProposalDecisions(ctx)
	rows, err := e.p.Query(ctx, `SELECT account_id, id::text FROM bots WHERE is_primary AND deleted_at IS NULL AND status = 'active'`)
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
	failures := []error{decisionErr}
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
	)`, botID, AdviceThreadTitle).Scan(&busy); err != nil {
		return err
	}

	if err := shareAdviceTx(ctx, tx, account, botID, now); err != nil {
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
			p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k ON true
		WHERE p.account_id = $1
		  AND p.status = 'pending'
		  AND e.effective_status = 'pending'
		  AND NOT EXISTS (SELECT 1 FROM workflow_proposal_routes d
		                  WHERE d.proposal_id=p.id AND d.revision=p.revision AND (d.bot_id IS NOT NULL OR d.woken_at IS NOT NULL OR d.session_id IS NOT NULL))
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
	}
	pRows.Close()
	if err := pRows.Err(); err != nil {
		return err
	}

	if items, propIDs, err = askOnceOfGroupsTx(ctx, tx, account, botID, items, busy, retryBefore); err != nil {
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
			LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at, t.id) k ON true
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
			WHERE id IN (SELECT id FROM workflow_proposals WHERE id = ANY($1::uuid[]) AND status = 'pending' FOR UPDATE SKIP LOCKED)`, propIDs, now); err != nil {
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

// shareAdviceTx gives what primary bot botID says of a group of bot changes (bot_update_proposal_groups) to those
// of it that were filed since. What it says of one bot apart (given_on NULL) is that one's alone.
func shareAdviceTx(ctx context.Context, tx pgx.Tx, account int64, botID string, now time.Time) error {
	_, err := tx.Exec(ctx, `WITH g AS MATERIALIZED (
			SELECT group_key, proposal_id, revision, advice_verdict FROM bot_update_proposal_groups WHERE account_id = $1 AND group_count > 1
		), said AS (
			SELECT g.group_key, f.* FROM g JOIN workflow_prefill_entries f ON f.proposal_id = g.proposal_id AND f.revision = g.revision
			WHERE f.target_kind = 'proposal' AND f.status = 'pending' AND f.bot_id = $2::uuid AND f.given_on IS NOT NULL
		), one AS (
			SELECT group_key FROM said GROUP BY group_key HAVING count(DISTINCT (recommendation, note)) = 1
		)
		INSERT INTO workflow_prefill_entries (account_id, proposal_id, target_kind, ask_event_id, recommendation, note, created_by,
			revision, bot_id, turn_id, status, created_at, updated_at, asker_told_at, given_on)
		SELECT $1, g.proposal_id, 'proposal', 0, a.recommendation, a.note, a.created_by, g.revision, a.bot_id, a.turn_id, 'pending', $3, $3, a.asker_told_at, a.given_on
		FROM g JOIN one USING (group_key)
		CROSS JOIN LATERAL (SELECT s.* FROM said s WHERE s.group_key = g.group_key ORDER BY s.given_on = s.proposal_id DESC, s.updated_at DESC, s.id LIMIT 1) a
		WHERE g.advice_verdict = '' AND NOT EXISTS (SELECT 1 FROM workflow_prefill_entries w WHERE w.target_kind = 'proposal' AND w.proposal_id = g.proposal_id
			AND w.revision = g.revision AND w.bot_id = $2::uuid AND w.status IN ('pending', 'withdrawn'))`, account, botID, now)
	return err
}

// askOnceOfGroupsTx makes one item of the proposals in items that are one group of bot changes, and is the items
// and every proposal that they ask of. A group of which botID was asked lately is not asked of again for one more
// bot: what it says of it goes for that one too. Those it advised on, or took its advice back on, are not asked of.
func askOnceOfGroupsTx(ctx context.Context, tx pgx.Tx, account int64, botID string, items []pendingAdviceItem, busy bool, retryBefore time.Time) ([]pendingAdviceItem, []string, error) {
	type group struct {
		ids, bots []string
		quiet     bool // not to be asked of now
		at        int  // where in the answer it is; 0 when it is not
	}
	of := map[string]*group{} // by the id of a proposal
	byKey := map[string]*group{}
	rows, err := tx.Query(ctx, `SELECT g.group_key, g.proposal_id::text, coalesce(nullif(g.bot_name, ''), g.bot_slug), g.advice_verdict <> ''
				OR EXISTS (SELECT 1 FROM workflow_prefill_entries w WHERE w.target_kind = 'proposal' AND w.proposal_id = p.id AND w.revision = p.revision
					AND w.bot_id = $2::uuid AND w.status = 'withdrawn'),
			p.advisor_woken_revision >= p.revision AND ($3 OR coalesce(p.advisor_woken_at > $4, false))
		FROM bot_update_proposal_groups g JOIN workflow_proposals p ON p.id = g.proposal_id
		WHERE g.account_id = $1 AND g.group_count > 1 ORDER BY 3, 2`, account, botID, busy, retryBefore)
	if err != nil {
		return nil, nil, err
	}
	var key, id, name string
	var done, quiet bool
	if _, err := pgx.ForEachRow(rows, []any{&key, &id, &name, &done, &quiet}, func() error {
		g := byKey[key]
		if g == nil {
			g = &group{}
			byKey[key] = g
		}
		if of[id] = g; !done {
			g.ids, g.bots, g.quiet = append(g.ids, id), append(g.bots, name), g.quiet || quiet
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	var out []pendingAdviceItem
	var ids []string
	for _, it := range items {
		g := of[it.id]
		switch {
		case g == nil:
			ids = append(ids, it.id)
		case g.quiet || g.at > 0:
			continue
		default:
			it.bots, ids = g.bots, append(ids, g.ids...)
		}
		if out = append(out, it); g != nil {
			g.at = len(out)
		}
	}
	return out, ids, nil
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
		same := ""
		if len(it.bots) > 1 {
			same = ", the same change for " + forBots(it.bots) + "; what you say of this id goes for all of them"
		}
		fmt.Fprintf(&b, "- %s `%s` (revision %d, from %s%s): %s\n", it.kind, it.id, it.revision, oneLine(it.asker), same, summary)
	}
	if slices.ContainsFunc(items, func(it pendingAdviceItem) bool { return len(it.bots) > 1 }) {
		b.WriteString("\nWhere one of several bots needs other advice, advise on the id first, then on that bot's own (`bot_update_proposal_groups`).\n")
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
