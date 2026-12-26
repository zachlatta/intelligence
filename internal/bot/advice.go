package bot

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// Advice verdicts the primary bot may give on an open request.
const (
	AdviceApprove   = "approve"
	AdviceNotNow    = "not_now"
	AdviceLookFirst = "look_first"

	MaxAdviceReason = 120
)

// Advice is the primary bot's one-line opinion on an open proposal or permission request,
// stored in workflow_prefill_entries so one request never holds two competing opinions.
type Advice struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"`
	RequestID string    `json:"requestId"`
	Revision  int       `json:"revision"`
	BotID     string    `json:"botId"`
	BotName   string    `json:"botName"`
	TurnID    string    `json:"turnId"`
	Verdict   string    `json:"verdict"`
	Reason    string    `json:"reason"`
	AboutSelf bool      `json:"aboutSelf,omitempty"`
	Also      []string  `json:"also,omitempty"` // the other proposals of its group (bot_update_proposal_groups) that it goes for
	AdvisedAt time.Time `json:"advisedAt"`
}

// NormalizeAdviceVerdict normalizes approve, not_now/not-now/not now, and look_first/look-first/look first.
func NormalizeAdviceVerdict(raw string) (string, bool) {
	s := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(raw, "-", " ")), "_"))
	switch s {
	case AdviceApprove, AdviceNotNow, AdviceLookFirst:
		return s, true
	default:
		return "", false
	}
}

// AdviceVerdictLabel returns the plain-English label shown in the UI for verdict.
func AdviceVerdictLabel(verdict string) string {
	switch verdict {
	case AdviceApprove:
		return "Approve"
	case AdviceNotNow:
		return "Not now"
	case AdviceLookFirst:
		return "Look first"
	default:
		return ""
	}
}

// resolveAdviceTarget validates that reqID is an open proposal or permission request in account
// matching revision and not filed by primaryBotID. It returns (kind, aboutSelf, err).
func resolveAdviceTarget(ctx context.Context, tx pgx.Tx, account int64, primaryBotID, reqID string, revision int, now time.Time) (string, bool, error) {
	var propStatus, effStatus, propOp, targetBotID, askerBotID string
	var curRev int
	err := tx.QueryRow(ctx, `SELECT p.status, e.effective_status, p.operation, coalesce(p.bot_id::text, ''), p.revision, coalesce(k.bot_id::text, '')
		FROM workflow_proposals p
		JOIN workflow_proposal_status e ON e.id = p.id
		LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
			CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
			p.filed_by_agent_id, p.proposed_by, p.created_at, p.id) k ON true
		WHERE p.account_id = $1 AND p.id = $2::uuid
		FOR UPDATE OF p`, account, reqID).Scan(&propStatus, &effStatus, &propOp, &targetBotID, &curRev, &askerBotID)
	switch {
	case err == nil:
		if propStatus != "pending" || effStatus != "pending" {
			return "", false, conflict("proposal is no longer open")
		}
		if revision != curRev {
			return "", false, conflict("proposal changed (now revision %d, you advised on revision %d); read it again", curRev, revision)
		}
		if askerBotID == primaryBotID {
			return "", false, forbidden("the primary bot cannot advise on its own request")
		}
		aboutSelf := (propOp == "bot_update" || propOp == "bot_delete" || propOp == "bot_unarchive") && targetBotID == primaryBotID
		return "proposal", aboutSelf, nil
	case errors.Is(err, pgx.ErrNoRows):
		var tokStatus string
		var notExpired bool
		err = tx.QueryRow(ctx, `SELECT t.status, t.request_expires_at > $3, coalesce(k.bot_id::text, '')
			FROM agent_approval_tokens t
			LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at, t.id) k ON true
			WHERE t.account_id = $1 AND t.id = $2::uuid
			FOR UPDATE OF t`, account, reqID, now).Scan(&tokStatus, &notExpired, &askerBotID)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, ErrNotFound
		}
		if err != nil {
			return "", false, err
		}
		if tokStatus != "pending" || !notExpired {
			return "", false, conflict("request is no longer open")
		}
		if revision != 0 {
			return "", false, conflict("permission request revision is 0, not %d", revision)
		}
		if askerBotID == primaryBotID {
			return "", false, forbidden("the primary bot cannot advise on its own request")
		}
		return "permission", false, nil
	default:
		return "", false, err
	}
}

// Advise records or replaces the primary bot's opinion on an open proposal or permission request
// in workflow_prefill_entries, pinned to revision. Only the account's live primary bot may call
// it, never on its own requests. Re-submitting identical advice (same revision, verdict, reason)
// is an idempotent no-op so asker_told_at is preserved and the asker is not told twice. Advice on a
// proposal goes for the others of its group as well (Advice.Also, adviceGoesForTx).
func (s *Store) Advise(ctx context.Context, account int64, host, turnID, reqID string, revision int, verdict, reason string) (Advice, error) {
	reqID = strings.ToLower(strings.TrimSpace(reqID))
	if !uuidRe.MatchString(reqID) {
		return Advice{}, bad("id must be a request UUID")
	}
	if revision < 0 {
		return Advice{}, bad("revision must be 0 or greater")
	}
	normVerdict, ok := NormalizeAdviceVerdict(verdict)
	if !ok {
		return Advice{}, bad("verdict must be approve, not_now or look_first")
	}
	cleanReason := strings.Join(strings.Fields(reason), " ")
	if cleanReason == "" {
		return Advice{}, bad("reason is required")
	}
	if !utf8.ValidString(cleanReason) {
		return Advice{}, bad("reason must be valid UTF-8")
	}
	if utf8.RuneCountInString(cleanReason) > MaxAdviceReason {
		return Advice{}, bad("reason must be at most %d characters", MaxAdviceReason)
	}

	var out Advice
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil {
			return err
		}
		if !b.Primary {
			return forbidden("only the primary bot may give advice")
		}
		kind, aboutSelf, err := resolveAdviceTarget(ctx, tx, account, b.ID, reqID, revision, now)
		if err != nil {
			return err
		}

		out = Advice{Kind: kind, RequestID: reqID, Revision: revision, BotID: b.ID, BotName: b.Name, TurnID: t.ID,
			Verdict: normVerdict, Reason: cleanReason, AboutSelf: aboutSelf}
		var others []adviceTarget
		givenOn := "" // apart
		if kind == "proposal" {
			var group bool
			if group, others, err = adviceGoesForTx(ctx, tx, account, b.ID, reqID); err != nil {
				return err
			}
			if group {
				givenOn = reqID
			}
		}
		if err := adviseTx(ctx, tx, account, b, &out, givenOn, now); err != nil {
			return err
		}
		for _, o := range others {
			one := out
			one.RequestID, one.Revision = o.ID, o.Revision
			if err := adviseTx(ctx, tx, account, b, &one, reqID, now); err != nil {
				return err
			}
			out.Also = append(out.Also, o.ID)
		}
		return publish(ctx, tx, account, b.ID)
	})
	return out, err
}

// adviceTarget is an open proposal, at the revision it has.
type adviceTarget struct {
	ID       string
	Revision int
}

// adviceGoesForTx says whether advice on id is for its group (bot_update_proposal_groups), and locks the others
// of the group that it goes for: those that followed the last advice on id, and those with none. It is for id
// apart when what the primary bot said of it last, at this revision, was, or was given on another. One of the
// others that was advised on apart keeps that, and so do one whose advice was taken back and one being decided now.
func adviceGoesForTx(ctx context.Context, tx pgx.Tx, account int64, primary, id string) (bool, []adviceTarget, error) {
	var group bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_update_proposal_groups WHERE account_id = $1 AND proposal_id = $2::uuid)
		AND coalesce((SELECT f.given_on IS NOT DISTINCT FROM f.proposal_id FROM workflow_prefill_entries f JOIN workflow_proposals p ON p.id = f.proposal_id
			WHERE f.proposal_id = $2::uuid AND f.bot_id = $3::uuid AND f.revision = p.revision
			ORDER BY f.status = 'pending' DESC, f.created_at DESC, f.id DESC LIMIT 1), true)`, account, id, primary).Scan(&group); err != nil || !group {
		return false, nil, err
	}
	const entry = `SELECT 1 FROM workflow_prefill_entries f WHERE f.bot_id = $3::uuid AND f.proposal_id = m.proposal_id`
	rows, err := tx.Query(ctx, `SELECT m.proposal_id::text FROM bot_update_proposal_groups l
		JOIN bot_update_proposal_groups m ON m.account_id = l.account_id AND m.group_key = l.group_key AND m.proposal_id <> l.proposal_id
		WHERE l.account_id = $1 AND l.proposal_id = $2::uuid
		  AND (EXISTS (`+entry+` AND f.status = 'pending' AND f.given_on = $2::uuid)
		       OR m.advice_verdict = '' AND NOT EXISTS (`+entry+` AND f.status = 'withdrawn' AND f.revision = m.revision AND f.given_on IS DISTINCT FROM $2::uuid))`,
		account, id, primary)
	if err != nil {
		return false, nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return true, nil, err
	}
	rows, err = tx.Query(ctx, `SELECT id::text, revision FROM workflow_proposals WHERE id = ANY($1::uuid[]) AND status = 'pending'
		ORDER BY id FOR UPDATE SKIP LOCKED`, ids)
	if err != nil {
		return false, nil, err
	}
	others, err := pgx.CollectRows(rows, pgx.RowToStructByPos[adviceTarget])
	return true, others, err
}

// adviseTx records a, b's advice on one open request, given on proposal givenOn for its group, or on it apart ("").
func adviseTx(ctx context.Context, tx pgx.Tx, account int64, b Bot, a *Advice, givenOn string, now time.Time) error {
	// If the active pending entry is already identical advice from this primary bot, keep it
	// in place (preserving asker_told_at so TellAskers does not notify the asker twice).
	var existingID, existingVerdict, existingNote, existingBotID, existingGivenOn string
	var existingRev int
	var existingAt time.Time
	col := "proposal_id"
	if a.Kind == "permission" {
		col = "token_id"
	}
	err := tx.QueryRow(ctx, `SELECT id::text, recommendation, note, coalesce(bot_id::text, ''), revision, updated_at, coalesce(given_on::text, '')
		FROM workflow_prefill_entries
		WHERE account_id = $1 AND target_kind = $2 AND `+col+` = $3::uuid AND status = 'pending' AND bot_id IS NOT NULL
		ORDER BY created_at DESC, id DESC LIMIT 1`, account, a.Kind, a.RequestID).Scan(
		&existingID, &existingVerdict, &existingNote, &existingBotID, &existingRev, &existingAt, &existingGivenOn)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err == nil && existingBotID == b.ID && existingRev == a.Revision && existingVerdict == a.Verdict && existingNote == a.Reason {
		a.ID, a.AdvisedAt = existingID, existingAt.UTC()
		if existingGivenOn != givenOn { // the same words, now said of this one apart, or of the group
			_, err = tx.Exec(ctx, `UPDATE workflow_prefill_entries SET given_on = nullif($2, '')::uuid WHERE id = $1::uuid`, existingID, givenOn)
		}
		return err
	}

	// Supersede ONLY prior primary-bot advice on this request; preserve any other agent's
	// suggested edits (bot_id IS NULL) so advice and prefills never erase each other.
	if _, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries
		SET status = 'superseded', updated_at = $4
		WHERE account_id = $1 AND target_kind = $2 AND `+col+` = $3::uuid AND status = 'pending' AND bot_id IS NOT NULL`,
		account, a.Kind, a.RequestID, now); err != nil {
		return err
	}

	var propID, tokID *string
	if a.Kind == "proposal" {
		propID = &a.RequestID
	} else {
		tokID = &a.RequestID
	}
	a.AdvisedAt = now.UTC()
	return tx.QueryRow(ctx, `INSERT INTO workflow_prefill_entries
			(account_id, proposal_id, token_id, run_id, target_kind, ask_event_id, recommendation, note, created_by, revision, bot_id, turn_id, status, created_at, updated_at, given_on)
		VALUES ($1, $2::uuid, $3::uuid, NULL, $4, 0, $5, $6, $7, $8, $9::uuid, $10::uuid, 'pending', $11, $11, nullif($12, '')::uuid)
		RETURNING id::text`,
		account, propID, tokID, a.Kind, a.Verdict, a.Reason, "bot:"+b.Slug, a.Revision, b.ID, a.TurnID, now, givenOn).Scan(&a.ID)
}

// WithdrawAdvice withdraws the primary bot's active advice on an open proposal or permission
// request matching revision, and with it what others of the proposal's group had from there.
func (s *Store) WithdrawAdvice(ctx context.Context, account int64, host, turnID, reqID string, revision int) error {
	reqID = strings.ToLower(strings.TrimSpace(reqID))
	if !uuidRe.MatchString(reqID) {
		return bad("id must be a request UUID")
	}
	if revision < 0 {
		return bad("revision must be 0 or greater")
	}
	_, err := s.outwardTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil {
			return err
		}
		if !b.Primary {
			return forbidden("only the primary bot may withdraw advice")
		}
		kind, _, err := resolveAdviceTarget(ctx, tx, account, b.ID, reqID, revision, now)
		if err != nil {
			return err
		}
		col := "proposal_id"
		if kind == "permission" {
			col = "token_id"
		}
		if _, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries
			SET status = 'withdrawn', updated_at = $4
			WHERE account_id = $1 AND target_kind = $2 AND (`+col+` = $3::uuid OR given_on = $3::uuid) AND status = 'pending' AND bot_id IS NOT NULL`,
			account, kind, reqID, now); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return err
}

// WakeProposalDecisionTx always uses a fresh thread. A decision cannot
// steer a prior turn or inherit another request's advice instructions.
func (s *Store) WakeProposalDecisionTx(ctx context.Context, tx pgx.Tx, account int64, botID, text string) (int64, error) {
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if b.Status != StatusActive || len(text) > maxMessageBytes {
		return 0, nil
	}
	now := s.now()
	var thread string
	if err := tx.QueryRow(ctx, `INSERT INTO bot_threads (account_id,bot_id,title,created_by,created_at)
 VALUES ($1,$2,'Run decision',$3,$4) RETURNING id::text`, account, b.ID, decisionAuthor, now).Scan(&thread); err != nil {
		return 0, err
	}
	m, err := postUserMessage(ctx, tx, account, b, Message{ThreadID: thread, Origin: OriginSystem, Author: decisionAuthor, Body: text}, "", true, nil, now)
	if err != nil {
		return 0, err
	}
	return m.ID, publish(ctx, tx, account, b.ID)
}

// WakeAdviceTx queues (or steers) one system wake in the primary bot's dedicated "Request advice"
// thread. Because origin is system (not owner) and kind is message (not routine), it runs day or
// night regardless of quiet hours, sends no owner notification, and does not increment unread_count.
func (s *Store) WakeAdviceTx(ctx context.Context, tx pgx.Tx, account int64, botID, text string) error {
	b, err := loadBot(ctx, tx, account, botID, true)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !b.Primary || b.Status != StatusActive {
		return nil
	}
	now := s.now()
	threadID, err := ownThreadTx(ctx, tx, b, workflow.AdviceThreadTitle, now)
	if err != nil {
		return err
	}
	m := Message{ThreadID: threadID, Origin: OriginSystem, Author: decisionAuthor, Body: text}
	if _, err := postUserMessage(ctx, tx, account, b, m, "", true, nil, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, b.ID)
}

// ownThreadTx is the thread of b called title that Intelligence keeps for messages of its own, made when there is none.
func ownThreadTx(ctx context.Context, tx pgx.Tx, b Bot, title string, now time.Time) (string, error) {
	var id string
	err := tx.QueryRow(ctx, `SELECT id::text FROM bot_threads
		WHERE account_id = $1 AND bot_id = $2::uuid AND title = $3 AND created_by = $4 AND archived_at IS NULL
		ORDER BY created_at ASC, id ASC LIMIT 1`, b.Account, b.ID, title, decisionAuthor).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by, created_at)
			VALUES ($1, $2::uuid, $3, false, $4, $5) RETURNING id::text`, b.Account, b.ID, title, decisionAuthor, now).Scan(&id)
	}
	return id, err
}
