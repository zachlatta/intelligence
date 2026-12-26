package bot

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Four kinds (README, Bots: Channels, *A decision has its kind*). Only what costs money, goes to a person, opens new
// access or cannot be undone is the owner's to decide. A bot names which (bot_owner_posts.decision_kind). One that
// names none is told once to decide by itself (sentBackTx), and then let through: the server judges no words.

var decisionKinds = []string{"money", "message", "new_access", "cannot_be_undone"}

const (
	kindRequest = "request" // what it is about says it: a proposal of another need, or a sign-off
	kindNone    = "none"    // the bot named none of the four, and was let through
)

// kindNote is what a decision without one of the four is sent back with.
const kindNote = "It does not say why only the owner can decide it. Add `--kind money` (it spends), `--kind message` (it goes to a person), " +
	"`--kind new_access` or `--kind cannot_be_undone`. If none of them is so, decide, do it, say what you did. " +
	"If your files or the owner say to ask them this, send it again as it is, and do nothing until they answer."

// namedKind is the one of the four that a bot named, or none.
func namedKind(kind string) string {
	if kind = strings.TrimSpace(kind); slices.Contains(decisionKinds, kind) {
		return kind
	}
	return kindNone
}

// requestKindTx is the kind of a decision about q: what q asks for, as its filer said, never guessed.
func requestKindTx(ctx context.Context, tx pgx.Tx, account int64, q postRequest) (string, error) {
	switch q.Kind {
	case "permission":
		return "new_access", nil
	case "proposal":
		var need string
		err := tx.QueryRow(ctx, `SELECT owner_need FROM workflow_proposal_routes WHERE account_id = $1 AND proposal_id = $2::uuid ORDER BY revision DESC LIMIT 1`, account, q.ID).Scan(&need)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return "", err
		}
		switch need {
		case "money", "message":
			return need, nil
		case "access", "security":
			return "new_access", nil
		case "destructive":
			return "cannot_be_undone", nil
		}
	}
	return kindRequest, nil
}

// kindRule is what the prompt says of kinds.
const kindRule = ". A decision's `--kind`: money, message, new_access or cannot_be_undone; else, if your files allow, do it, say so"

// told is rule, in the prompt of a bot that is held to kinds: "" for one with its legacy prompt.
func (b Bot) told(rule string) string {
	if b.LegacyPrompt {
		return ""
	}
	return rule
}
