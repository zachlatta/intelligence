package bot

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// MaxOwnerRulesBytes is the maximum UTF-8 size of account-level owner standing rules (16 KiB).
const MaxOwnerRulesBytes = 16 << 10

// OwnerRules is an account's shared standing rules injected into every bot.
type OwnerRules struct {
	Content   string    `json:"content"`
	SHA256    string    `json:"sha256"`
	Revision  int       `json:"revision"`
	UpdatedBy string    `json:"updatedBy"`
	UpdatedAt time.Time `json:"updatedAt" tstype:"string"`
}

func checkOwnerRulesContent(content string) error {
	if len(content) > MaxOwnerRulesBytes {
		return &Error{Status: 413, Msg: "owner standing rules are larger than 16 KiB"}
	}
	if !utf8.ValidString(content) || strings.ContainsRune(content, 0) {
		return bad("owner standing rules must be UTF-8 text without NUL characters")
	}
	return nil
}

// ownerRulesHash is the bot_turns.owner_rules_hash of content: empty when it is blank, as when no
// rules were ever set (the prompt has no section either way), otherwise its hex SHA-256.
func ownerRulesHash(content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	return SHA256(content)
}

// GetOwnerRules returns the account's standing rules (empty OwnerRules with revision 0 when unset).
func (s *Store) GetOwnerRules(ctx context.Context, account int64) (OwnerRules, error) {
	var r OwnerRules
	err := s.DB.QueryRow(ctx, `SELECT content, sha256, revision, updated_by, updated_at
		FROM bot_owner_rules WHERE account_id = $1`, account).
		Scan(&r.Content, &r.SHA256, &r.Revision, &r.UpdatedBy, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnerRules{}, nil
	}
	return r, err
}

// loadOwnerRulesTx reads the account's standing rules, and their ownerRulesHash, for a turn's start.
func loadOwnerRulesTx(ctx context.Context, tx pgx.Tx, account int64) (content, hash string, err error) {
	err = tx.QueryRow(ctx, `SELECT content FROM bot_owner_rules WHERE account_id = $1`, account).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return content, ownerRulesHash(content), err
}

// PutOwnerRules updates the account's standing rules atomically with an append-only revision row.
// Only the account owner may update standing rules (agent tokens are rejected).
// expectSHA256, when non-empty, enforces optimistic concurrency ("new" requires no existing row).
func (s *Store) PutOwnerRules(ctx context.Context, account int64, actor Actor, content, expectSHA256 string) (OwnerRules, error) {
	if actor.TokenID != "" || actor.Origin != OriginOwner {
		return OwnerRules{}, forbidden("owner standing rules can only be updated by the account owner")
	}
	if err := checkOwnerRulesContent(content); err != nil {
		return OwnerRules{}, err
	}
	expect := strings.TrimSpace(expectSHA256)
	var out OwnerRules
	err := pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		var curSum string
		var curRev int
		err := tx.QueryRow(ctx, `SELECT sha256, revision FROM bot_owner_rules WHERE account_id = $1 FOR UPDATE`, account).
			Scan(&curSum, &curRev)
		exists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		switch expect {
		case "":
		case "new":
			if exists {
				return conflict("owner standing rules already exist (sha256 %s)", curSum)
			}
		default:
			if !exists || curSum != expect {
				return conflict("owner standing rules changed: sha256 is %q, not the expected %q; reload and try again", curSum, expect)
			}
		}
		now := s.now()
		sum := SHA256(content)
		rev := 1
		if exists {
			rev = curRev + 1
			if _, err := tx.Exec(ctx, `UPDATE bot_owner_rules SET content = $2, sha256 = $3, revision = $4, updated_by = $5, updated_at = $6
				WHERE account_id = $1`, account, content, sum, rev, actor.Name, now); err != nil {
				return err
			}
		} else {
			if _, err := tx.Exec(ctx, `INSERT INTO bot_owner_rules (account_id, content, sha256, revision, updated_by, updated_at)
				VALUES ($1, $2, $3, 1, $4, $5)`, account, content, sum, actor.Name, now); isUnique(err, "bot_owner_rules_pkey") {
				return conflict("owner standing rules were just set; reload and try again")
			} else if err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `INSERT INTO bot_owner_rule_revisions (account_id, revision, content, sha256, size_bytes, actor, at, caller)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, account, rev, content, sum, len(content), actor.Name, now, audit.Caller(ctx)); err != nil {
			return err
		}
		out = OwnerRules{Content: content, SHA256: sum, Revision: rev, UpdatedBy: actor.Name, UpdatedAt: now}
		_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.BotsTopic(account))
		return err
	})
	return out, err
}
