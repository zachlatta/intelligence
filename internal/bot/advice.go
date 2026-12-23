package bot

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// Advice verdicts the primary bot may give on an open request.
const (
	AdviceApprove   = "approve"
	AdviceNotNow    = "not_now"
	AdviceLookFirst = "look_first"

	MaxAdviceReason   = 120
	adviceThreadTitle = "Request advice"
)

// Advice is the primary bot's one-line opinion on an open proposal or permission request.
type Advice struct {
	Kind      string    `json:"kind"`
	ID        string    `json:"id"`
	Revision  int       `json:"revision"`
	BotID     string    `json:"botId"`
	BotName   string    `json:"botName"`
	TurnID    string    `json:"turnId"`
	Verdict   string    `json:"verdict"`
	Reason    string    `json:"reason"`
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

// Advise records the primary bot's opinion on an open proposal or permission request pinned to revision.
// Only the account's live primary bot may call it, never on its own requests.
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
	_, err := s.hostTurn(ctx, account, host, turnID, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, account, t.BotID, false)
		if err != nil {
			return err
		}
		if !b.Primary {
			return forbidden("only the primary bot may give advice")
		}

		// Check workflow_proposals first.
		var propStatus, effStatus, askerBotID string
		var curRev int
		err = tx.QueryRow(ctx, `SELECT p.status, e.effective_status, p.revision, coalesce(k.bot_id::text, '')
			FROM workflow_proposals p
			JOIN workflow_proposal_status e ON e.id = p.id
			LEFT JOIN LATERAL asking_bot(p.account_id, p.owner_bot_id,
				CASE WHEN p.proposer LIKE 'host:%' THEN substr(p.proposer, 6) END,
				p.filed_by_agent_id, p.proposed_by, p.created_at) k ON true
			WHERE p.account_id = $1 AND p.id = $2::uuid
			FOR UPDATE OF p`, account, reqID).Scan(&propStatus, &effStatus, &curRev, &askerBotID)
		kind := ""
		switch {
		case err == nil:
			if propStatus != "pending" || effStatus != "pending" {
				return conflict("proposal is no longer open")
			}
			if revision != curRev {
				return conflict("proposal changed (now revision %d, you advised on revision %d); read it again", curRev, revision)
			}
			if askerBotID == b.ID {
				return forbidden("the primary bot cannot advise on its own request")
			}
			kind = "proposal"
		case errors.Is(err, pgx.ErrNoRows):
			// Check agent_approval_tokens.
			var tokStatus string
			var notExpired bool
			err = tx.QueryRow(ctx, `SELECT t.status, t.request_expires_at > $3, coalesce(k.bot_id::text, '')
				FROM agent_approval_tokens t
				LEFT JOIN LATERAL asking_bot(t.account_id, t.bot_id, t.requested_host, t.requested_agent_id, t.requested_agent_id, t.created_at) k ON true
				WHERE t.account_id = $1 AND t.id = $2::uuid
				FOR UPDATE OF t`, account, reqID, now).Scan(&tokStatus, &notExpired, &askerBotID)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if tokStatus != "pending" || !notExpired {
				return conflict("request is no longer open")
			}
			if revision != 0 {
				return conflict("permission request revision is 0, not %d", revision)
			}
			if askerBotID == b.ID {
				return forbidden("the primary bot cannot advise on its own request")
			}
			kind = "permission"
		default:
			return err
		}

		if _, err := tx.Exec(ctx, `INSERT INTO request_advice
				(request_kind, request_id, account_id, revision, bot_id, turn_id, verdict, reason, advised_at)
			VALUES ($1, $2::uuid, $3, $4, $5::uuid, $6::uuid, $7, $8, $9)
			ON CONFLICT (request_kind, request_id) DO UPDATE
			SET revision = EXCLUDED.revision,
			    bot_id = EXCLUDED.bot_id,
			    turn_id = EXCLUDED.turn_id,
			    verdict = EXCLUDED.verdict,
			    reason = EXCLUDED.reason,
			    advised_at = EXCLUDED.advised_at`,
			kind, reqID, account, revision, b.ID, t.ID, normVerdict, cleanReason, now); err != nil {
			return err
		}
		out = Advice{
			Kind:      kind,
			ID:        reqID,
			Revision:  revision,
			BotID:     b.ID,
			BotName:   b.Name,
			TurnID:    t.ID,
			Verdict:   normVerdict,
			Reason:    cleanReason,
			AdvisedAt: now.UTC(),
		}
		return publish(ctx, tx, account, b.ID)
	})
	return out, err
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
		ORDER BY created_at ASC, id ASC LIMIT 1`, account, b.ID, adviceThreadTitle).Scan(&threadID)
	if errors.Is(err, pgx.ErrNoRows) {
		if err := tx.QueryRow(ctx, `INSERT INTO bot_threads (account_id, bot_id, title, is_default, created_by, created_at)
			VALUES ($1, $2::uuid, $3, false, $4, $5) RETURNING id::text`,
			account, b.ID, adviceThreadTitle, decisionAuthor, now).Scan(&threadID); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err := postUserMessage(ctx, tx, account, b, threadID, OriginSystem, decisionAuthor, text, "", true, nil, now); err != nil {
		return err
	}
	return publish(ctx, tx, account, b.ID)
}
