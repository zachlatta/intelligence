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
// is an idempotent no-op so asker_told_at is preserved and the asker is not told twice.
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

		// If the active pending entry is already identical advice from this primary bot, keep it
		// in place (preserving asker_told_at so TellAskers does not notify the asker twice).
		var existingID, existingVerdict, existingNote, existingBotID string
		var existingRev int
		var existingAt time.Time
		col := "proposal_id"
		if kind == "permission" {
			col = "token_id"
		}
		err = tx.QueryRow(ctx, `SELECT id::text, recommendation, note, coalesce(bot_id::text, ''), revision, updated_at
			FROM workflow_prefill_entries
			WHERE account_id = $1 AND target_kind = $2 AND `+col+` = $3::uuid AND status = 'pending' AND bot_id IS NOT NULL
			ORDER BY created_at DESC, id DESC LIMIT 1`, account, kind, reqID).Scan(
			&existingID, &existingVerdict, &existingNote, &existingBotID, &existingRev, &existingAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && existingBotID == b.ID && existingRev == revision && existingVerdict == normVerdict && existingNote == cleanReason {
			out = Advice{
				ID:        existingID,
				Kind:      kind,
				RequestID: reqID,
				Revision:  revision,
				BotID:     b.ID,
				BotName:   b.Name,
				TurnID:    t.ID,
				Verdict:   normVerdict,
				Reason:    cleanReason,
				AboutSelf: aboutSelf,
				AdvisedAt: existingAt.UTC(),
			}
			return nil
		}

		// Supersede ONLY prior primary-bot advice on this request; preserve any other agent's
		// suggested edits (bot_id IS NULL) so advice and prefills never erase each other.
		if _, err := tx.Exec(ctx, `UPDATE workflow_prefill_entries
			SET status = 'superseded', updated_at = $4
			WHERE account_id = $1 AND target_kind = $2 AND `+col+` = $3::uuid AND status = 'pending' AND bot_id IS NOT NULL`,
			account, kind, reqID, now); err != nil {
			return err
		}

		var propID, tokID *string
		if kind == "proposal" {
			propID = &reqID
		} else {
			tokID = &reqID
		}
		var newID string
		if err := tx.QueryRow(ctx, `INSERT INTO workflow_prefill_entries
				(account_id, proposal_id, token_id, run_id, target_kind, ask_event_id, recommendation, note, created_by, revision, bot_id, turn_id, status, created_at, updated_at)
			VALUES ($1, $2::uuid, $3::uuid, NULL, $4, 0, $5, $6, $7, $8, $9::uuid, $10::uuid, 'pending', $11, $11)
			RETURNING id::text`,
			account, propID, tokID, kind, normVerdict, cleanReason, "bot:"+b.Slug, revision, b.ID, t.ID, now).Scan(&newID); err != nil {
			return err
		}
		out = Advice{
			ID:        newID,
			Kind:      kind,
			RequestID: reqID,
			Revision:  revision,
			BotID:     b.ID,
			BotName:   b.Name,
			TurnID:    t.ID,
			Verdict:   normVerdict,
			Reason:    cleanReason,
			AboutSelf: aboutSelf,
			AdvisedAt: now.UTC(),
		}
		return publish(ctx, tx, account, b.ID)
	})
	return out, err
}

// WithdrawAdvice withdraws the primary bot's active advice on an open proposal or permission
// request matching revision.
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
			WHERE account_id = $1 AND target_kind = $2 AND `+col+` = $3::uuid AND status = 'pending' AND bot_id IS NOT NULL`,
			account, kind, reqID, now); err != nil {
			return err
		}
		return publish(ctx, tx, account, b.ID)
	})
	return err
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
	var threadID string
	err = tx.QueryRow(ctx, `SELECT id::text FROM bot_threads
		WHERE account_id = $1 AND bot_id = $2::uuid AND title = $3 AND archived_at IS NULL
		ORDER BY created_at ASC, id ASC LIMIT 1`, account, b.ID, workflow.AdviceThreadTitle).Scan(&threadID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by, created_at)
			VALUES ($1, $2::uuid, $3, false, $4, $5) RETURNING id::text`,
			account, b.ID, workflow.AdviceThreadTitle, decisionAuthor, now).Scan(&threadID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	m := Message{ThreadID: threadID, Origin: OriginSystem, Author: decisionAuthor, Body: text}
	if _, err := postUserMessage(ctx, tx, account, b, m, "", true, nil, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, b.ID)
}
