package bot

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// About you (README, Bots: About you): what every bot of an account knows about its owner and how they
// want bots to work. The owner edits it on /bots, and the primary bot as they talk (owner_profile.go).
// It is stored as bot_owner_rules, the name it began with.

// MaxOwnerRulesBytes is the most UTF-8 bytes About you holds (16 KiB).
const MaxOwnerRulesBytes = 16 << 10

// OwnerRules is an account's About you, which the prompt of each of its bots carries.
type OwnerRules struct {
	Content   string    `json:"content"`
	SHA256    string    `json:"sha256"`
	Revision  int       `json:"revision"`
	UpdatedBy string    `json:"updatedBy"`
	UpdatedAt time.Time `json:"updatedAt" tstype:"string"`
}

func checkOwnerRulesContent(content string) error {
	if len(content) > MaxOwnerRulesBytes {
		return &Error{Status: 413, Msg: "About you would be larger than 16 KiB: shorten it"}
	}
	if !utf8Valid(content) {
		return bad("About you must be UTF-8 text without NUL characters")
	}
	return nil
}

// ownerRulesHash is the bot_turns.owner_rules_hash of content: empty when it is blank, as when
// nothing was ever written (the prompt has no section either way), otherwise its hex SHA-256.
func ownerRulesHash(content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	return SHA256(content)
}

// GetOwnerRules returns the account's About you (empty with revision 0 when never written).
func (s *Store) GetOwnerRules(ctx context.Context, account int64) (OwnerRules, error) {
	return ownerRulesOf(ctx, s.DB, account)
}

func ownerRulesOf(ctx context.Context, q querier, account int64) (OwnerRules, error) {
	var r OwnerRules
	err := q.QueryRow(ctx, `SELECT content, sha256, revision, updated_by, updated_at
		FROM bot_owner_rules WHERE account_id = $1`, account).
		Scan(&r.Content, &r.SHA256, &r.Revision, &r.UpdatedBy, &r.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnerRules{}, nil
	}
	return r, err
}

// ownerRulesEdit is one change of About you: text makes the new content of the current one. expect,
// unless empty, is the SHA-256 the writer read ("new": nothing was written yet).
type ownerRulesEdit struct {
	actor, reason, expect string
	turn                  string // the primary bot's turn that makes it
	evidence              int64  // the owner's message it rests on
	text                  func(now string) (string, error)
}

// saveOwnerRulesTx applies e with an append-only revision, and tells the account's bots. Writers
// take turns, so text always works on the newest content. changed is false, with no revision, when it
// makes the content that is there.
func saveOwnerRulesTx(ctx context.Context, tx pgx.Tx, account int64, e ownerRulesEdit, now time.Time) (out OwnerRules, changed bool, err error) {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR NO KEY UPDATE`, account); err != nil {
		return OwnerRules{}, false, err
	}
	cur, err := ownerRulesOf(ctx, tx, account)
	if err != nil {
		return OwnerRules{}, false, err
	}
	exists := cur.Revision > 0
	switch expect := strings.TrimSpace(e.expect); {
	case expect == "":
	case expect == "new" && exists:
		return OwnerRules{}, false, conflict("About you is already written (sha256 %s): reload and try again", cur.SHA256)
	case expect != "new" && cur.SHA256 != expect:
		return OwnerRules{}, false, conflict("About you changed: its sha256 is %q, not the expected %q; reload and try again", cur.SHA256, expect)
	}
	content, err := e.text(cur.Content)
	if err != nil {
		return OwnerRules{}, false, err
	}
	if err := checkOwnerRulesContent(content); err != nil {
		return OwnerRules{}, false, err
	}
	if exists && content == cur.Content {
		return cur, false, nil
	}
	out = OwnerRules{Content: content, SHA256: SHA256(content), Revision: cur.Revision + 1, UpdatedBy: e.actor, UpdatedAt: now}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_owner_rules (account_id, content, sha256, revision, updated_by, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (account_id) DO UPDATE SET content = $2, sha256 = $3, revision = $4, updated_by = $5, updated_at = $6`,
		account, out.Content, out.SHA256, out.Revision, e.actor, now); err != nil {
		return OwnerRules{}, false, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO bot_owner_rule_revisions (account_id, revision, content, sha256, size_bytes, actor, at, reason, turn_id, evidence_message_id, caller)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, nullif($9, '')::uuid, nullif($10::bigint, 0), $11)`,
		account, out.Revision, out.Content, out.SHA256, len(out.Content), e.actor, now, e.reason, e.turn, e.evidence, audit.Caller(ctx))
	if isUnique(err, "bot_owner_rule_revisions_account_id_revision_key") { // a server from before the lock above wrote it too
		return OwnerRules{}, false, conflict("About you was just changed: reload and try again")
	}
	if err != nil {
		return OwnerRules{}, false, err
	}
	_, err = tx.Exec(ctx, fleet.NotifySQL, fleet.BotsTopic(account))
	return out, true, err
}

// editOwnerRules is an edit the owner makes themselves: an agent token's, a host's or a bot's is refused.
func (s *Store) editOwnerRules(ctx context.Context, account int64, actor Actor, edit func(tx pgx.Tx) (ownerRulesEdit, error)) (out OwnerRules, err error) {
	if actor.TokenID != "" || actor.Origin != OriginOwner {
		return OwnerRules{}, forbidden("only the account's owner edits About you here")
	}
	err = pgx.BeginFunc(ctx, s.DB, func(tx pgx.Tx) error {
		e, err := edit(tx)
		if err != nil {
			return err
		}
		e.actor = actor.Name
		out, _, err = saveOwnerRulesTx(ctx, tx, account, e, s.now())
		return err
	})
	return out, err
}

// PutOwnerRules replaces the account's About you, as its owner. expectSHA256, when not empty, is the
// text they edited ("new": there was none).
func (s *Store) PutOwnerRules(ctx context.Context, account int64, actor Actor, content, expectSHA256 string) (OwnerRules, error) {
	return s.editOwnerRules(ctx, account, actor, func(pgx.Tx) (ownerRulesEdit, error) {
		return ownerRulesEdit{expect: expectSHA256, text: func(string) (string, error) { return content, nil }}, nil
	})
}

// RevertOwnerRules undoes update revision of the account's About you, as its owner, in a new
// revision. Later updates stay, unless andLater undoes them too; one that changed the same lines
// is a conflict.
func (s *Store) RevertOwnerRules(ctx context.Context, account int64, actor Actor, revision int, andLater bool) (OwnerRules, error) {
	return s.editOwnerRules(ctx, account, actor, func(tx pgx.Tx) (ownerRulesEdit, error) {
		var before, after, why string
		err := tx.QueryRow(ctx, `SELECT coalesce((SELECT p.content FROM bot_owner_rule_revisions p WHERE p.account_id = r.account_id AND p.revision < r.revision
				ORDER BY p.revision DESC LIMIT 1), ''), r.content, r.reason
			FROM bot_owner_rule_revisions r WHERE r.account_id = $1 AND r.revision = $2`, account, revision).Scan(&before, &after, &why)
		if errors.Is(err, pgx.ErrNoRows) {
			return ownerRulesEdit{}, ErrNotFound
		}
		if err != nil {
			return ownerRulesEdit{}, err
		}
		reason := "Reverted an earlier edit"
		if why != "" {
			reason = "Reverted: " + why
		}
		if andLater {
			reason += " (and every update after it)"
		}
		return ownerRulesEdit{reason: clipDescription(reason, maxProfileReason), text: func(now string) (string, error) {
			back := before
			if !andLater {
				var ok bool
				if back, ok = undoLines(before, after, now); !ok {
					return "", conflict("that update was changed or undone since, so it cannot be taken out alone")
				}
			}
			if back == now {
				return "", conflict("nothing of that update is left to revert")
			}
			return back, nil
		}}, nil
	})
}

// undoLines is now without the change that made after of before, line by line: the lines it added
// go, and those it took out come back where they were, unless they are back already. false: a line it
// added is no longer there as it was, or the texts are too different to tell.
// (mergeLines, for a turn's own files, would lose a line reworded since.)
func undoLines(before, after, now string) (string, bool) {
	lines := func(s string) []string {
		if s = strings.TrimRight(s, "\n"); s == "" {
			return nil
		}
		return splitLines(s + "\n")
	}
	b, a, n := lines(before), lines(after), lines(now)
	kept, ok1 := matchLines(b, a)
	still, ok2 := matchLines(a, n)
	if !ok1 || !ok2 {
		return "", false
	}
	old := map[int]bool{} // the lines of after that before had
	for _, i := range kept {
		old[i] = true
	}
	drop := map[int]bool{}
	for i, l := range a {
		switch {
		case old[i]:
		case still[i] >= 0:
			drop[still[i]] = true
		case strings.TrimSpace(l) != "":
			return "", false
		}
	}
	since := map[string]int{} // how many of each line came after after
	for _, l := range n {
		since[l]++
	}
	for i, l := range a {
		if still[i] >= 0 {
			since[l]--
		}
	}
	back, at := map[int][]string{}, -1 // the lines that come back after each line of now
	for i, l := range b {
		switch {
		case kept[i] < 0 && since[l] > 0:
			since[l]--
		case kept[i] < 0:
			back[at] = append(back[at], l)
		case still[kept[i]] >= 0:
			at = still[kept[i]]
		}
	}
	out := slices.Clone(back[-1])
	for i, l := range n {
		if !drop[i] {
			out = append(out, l)
		}
		out = append(out, back[i]...)
	}
	text := strings.Join(out, "")
	if !strings.HasSuffix(now, "\n") {
		text = strings.TrimSuffix(text, "\n")
	}
	return text, true
}
