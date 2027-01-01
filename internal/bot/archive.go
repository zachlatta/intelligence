package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/audit"
)

// Archiving a bot and bringing it back (README, Bots: Archive and Unarchive). archiveBot and
// restoreBot are the only ways: the button, its Undo, the command, the proposals and their Undo all
// come here.

// endedWithBot is the status_reason of a routine that ended because its bot was archived, archivedNote
// what its goals and agent tokens say.
const (
	endedWithBot = "bot deleted"
	archivedNote = "bot archived"
)

// archivedRoutine is what a routine was as its bot was archived (bot_archives.routines).
type archivedRoutine struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// archivedState is what a bot was as it was archived.
type archivedState struct {
	Status   string
	Primary  bool
	Routines map[string]archivedRoutine
}

// archiveBot archives botID in tx: it takes no more turns, its queued and active turns are
// canceled, its routines end, and its agent session (README, Bots: Agent sessions) ends with it,
// with a request still waiting denied, so approving it later never revives an archived bot's
// reach. What it was is kept in bot_archives for restoreBot. It answers the routines it ended with
// their prior status (nil when none), as a bot_delete proposal keeps them too. The caller has locked the bot's
// sessions before the bot (workflow.LockForBotChange).
func archiveBot(ctx context.Context, tx pgx.Tx, account int64, botID, actorName string, now time.Time) (map[string]string, error) {
	var was archivedState
	var slug, name string
	if err := tx.QueryRow(ctx, `SELECT status, is_primary, slug, name FROM bots WHERE id = $1 FOR NO KEY UPDATE`, botID).Scan(&was.Status, &was.Primary, &slug, &name); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bots SET status = 'archived', is_primary = false, deleted_at = $2, updated_at = $2 WHERE id = $1`, botID, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_owner_posts SET status='withdrawn',closed_at=$2 WHERE bot_id=$1 AND reason='decision' AND status IN ('waiting','posted')`, botID, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_turns SET status = 'canceled', outcome = 'canceled', canceled_by = $2, finished_at = $3
		WHERE bot_id = $1 AND status IN ('queued', 'starting', 'running')`, botID, actorName, now); err != nil {
		return nil, err
	}
	if err := dropFollowupsTx(ctx, tx, botID, now); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_goals SET status = 'canceled', pause_reason = $3, next_round_after = NULL, updated_at = $2
		WHERE bot_id = $1 AND status IN ('queued', 'active', 'auditing', 'needs_input', 'paused')`, botID, now, archivedNote); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT id::text, status, status_reason FROM bot_routines WHERE bot_id = $1 AND status <> 'ended' FOR UPDATE`, botID)
	if err != nil {
		return nil, err
	}
	var id string
	var r archivedRoutine
	var ended map[string]string
	was.Routines = map[string]archivedRoutine{}
	if _, err := pgx.ForEachRow(rows, []any{&id, &r.Status, &r.Reason}, func() error {
		if ended == nil {
			ended = map[string]string{}
		}
		was.Routines[id], ended[id] = r, r.Status
		return nil
	}); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE bot_routines SET status = 'ended', status_reason = $3, next_at = NULL, updated_at = $2
		WHERE bot_id = $1 AND status <> 'ended'`, botID, now, endedWithBot); err != nil {
		return nil, err
	}
	if err := dropGatesTx(ctx, tx, botID); err != nil {
		return nil, err
	}
	revoked, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET revoked_at = $2, revoked_by = $3, revoke_reason = $4
		WHERE bot_id = $1 AND status = 'approved' AND revoked_at IS NULL`, botID, now, actorName, archivedNote)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_approval_tokens SET status = 'denied', decided_at = $2, decided_by = $3, decision_note = $4
		WHERE bot_id = $1 AND status = 'pending'`, botID, now, actorName, archivedNote); err != nil {
		return nil, err
	}
	// its device alert keys stay revoked when it comes back, as its agent tokens do
	alertKeys, err := tx.Exec(ctx, `UPDATE credentials SET revoked_at = $3
		WHERE account_id = $1 AND kind = 'bot_alert' AND owner_id = $2 AND revoked_at IS NULL`, account, botID, now)
	if err != nil {
		return nil, err
	}
	routines, err := json.Marshal(was.Routines)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO bot_archives (account_id, bot_id, archived_at, archived_by, status, is_primary, routines)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, account, botID, now, actorName, was.Status, was.Primary, routines); err != nil {
		return nil, err
	}
	if err := audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(account), Action: "bot.delete", ObjectType: "bot", ObjectID: botID,
		Summary: map[string]any{"slug": slug, "name": name, "ended_routines": len(ended), "revoked_agent_sessions": revoked.RowsAffected(), "revoked_alert_keys": alertKeys.RowsAffected()},
	}); err != nil {
		return nil, err
	}
	return ended, publish(ctx, tx, account, botID)
}

// dropGatesTx lets no gate of botID that still runs wake it later, and forgets which could not run.
func dropGatesTx(ctx context.Context, tx pgx.Tx, botID string) error {
	if _, err := tx.Exec(ctx, `UPDATE bot_routine_firings SET status = 'skipped', reason = 'the bot was archived' WHERE bot_id = $1 AND status = 'gating'`, botID); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE bot_routines SET gate_failing_since = NULL, gate_alerted_at = NULL WHERE bot_id = $1 AND gate_failing_since IS NOT NULL`, botID)
	return err
}

// comeback is what an archived bot is once it is back, and what it is not.
type comeback struct {
	kept     bool   // what it was is known: false for one archived before that was kept
	status   string // active or paused
	primary  bool   // it is the primary bot again
	other    string // it was, but this bot is now
	routines []Routine
	passed   []string // the one-time routines among them whose time has passed
	goals    int      // goals the archive canceled
	access   int      // agent tokens and requests it ended
}

// comebackOf is what archived bot b comes back as at now. Without a row of bot_archives, known is
// what a proposal kept of it (nil: nothing did). Then nothing is guessed: it is active, not primary,
// and the routines that ended with it are paused.
func comebackOf(ctx context.Context, tx pgx.Tx, b Bot, known *archivedState, now time.Time) (comeback, error) {
	c := comeback{status: StatusActive}
	var was archivedState
	var routines []byte
	err := tx.QueryRow(ctx, `SELECT a.status, a.is_primary, a.routines FROM bot_archives a JOIN bots b ON b.id = a.bot_id
		WHERE b.id = $1 AND a.archived_at = b.deleted_at AND a.restored_at IS NULL AND a.status IS NOT NULL ORDER BY a.id DESC LIMIT 1`, b.ID).
		Scan(&was.Status, &was.Primary, &routines)
	switch {
	case err == nil:
		if err := json.Unmarshal(routines, &was.Routines); err != nil {
			return c, err
		}
		known = &was
	case !errors.Is(err, pgx.ErrNoRows):
		return c, err
	}
	if known != nil {
		c.kept = true
		if known.Status == StatusPaused {
			c.status = StatusPaused
		}
		if known.Primary {
			err := tx.QueryRow(ctx, `SELECT name FROM bots WHERE account_id = $1 AND is_primary AND deleted_at IS NULL AND id <> $2`, b.Account, b.ID).Scan(&c.other)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return c, err
			}
			c.primary = errors.Is(err, pgx.ErrNoRows)
		}
	}
	// One ended by "bot deleted" that is not in what was kept ended at another time: it stays ended.
	rows, err := tx.Query(ctx, `SELECT `+routineColumns+` FROM bot_routines WHERE bot_id = $1 AND status = 'ended' AND status_reason = $2 ORDER BY created_at, id FOR UPDATE`, b.ID, endedWithBot)
	if err != nil {
		return c, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (Routine, error) { return scanRoutine(r) })
	if err != nil {
		return c, err
	}
	for _, r := range list {
		r.Status, r.StatusReason, r.NextAt = RoutinePaused, "it ended with the archived bot: resume it if you want it", nil
		if known != nil {
			was, ok := known.Routines[r.ID]
			if !ok {
				continue
			}
			r.Status, r.StatusReason = was.Status, was.Reason
		}
		switch {
		case r.RunAt != nil && !r.RunAt.After(now):
			r.Status, r.StatusReason = RoutineEnded, "its one time passed before the bot was brought back"
			c.passed = append(c.passed, r.Name)
		case r.Status == RoutineActive:
			r.StatusReason = "" // it was about a slot from before
			activate(&r, now)
		}
		c.routines = append(c.routines, r)
	}
	err = tx.QueryRow(ctx, `SELECT
			(SELECT count(*) FROM bot_goals g WHERE g.bot_id = b.id AND g.status = 'canceled' AND g.pause_reason = $2 AND g.updated_at >= b.deleted_at),
			(SELECT count(*) FROM agent_approval_tokens t WHERE t.bot_id = b.id AND (t.revoke_reason = $2 AND t.revoked_at = b.deleted_at AND t.expires_at > t.revoked_at
				OR t.status = 'denied' AND t.decision_note = $2 AND t.decided_at = b.deleted_at AND t.request_expires_at > t.decided_at))
		FROM bots b WHERE b.id = $1`, b.ID, archivedNote).Scan(&c.goals, &c.access)
	return c, err
}

func counted(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// back says in plain words what comes back.
func (c comeback) back() []string {
	out := []string{"Its chat, files and settings"}
	if c.status == StatusPaused {
		out = append(out, "It is paused, as it was")
	}
	if c.primary {
		out = append(out, "It is the primary bot again")
	}
	var active, paused int
	for _, r := range c.routines {
		switch r.Status {
		case RoutineActive:
			active++
		case RoutinePaused, RoutineAutoPaused:
			paused++
		}
	}
	var parts []string
	if active > 0 {
		parts = append(parts, fmt.Sprintf("%d active", active))
	}
	if paused > 0 {
		parts = append(parts, fmt.Sprintf("%d paused", paused))
	}
	if len(parts) > 0 {
		out = append(out, counted(active+paused, "routine", "routines")+": "+strings.Join(parts, ", "))
	}
	return out
}

// notes say in plain words what does not come back as it was: nothing when all of it does.
func (c comeback) notes() []string {
	out := []string{}
	if !c.kept {
		note := "It was archived before its state was kept, so it is active and not the primary bot"
		if n := len(c.routines) - len(c.passed); n > 0 {
			note += ", and " + counted(n, "routine is", "routines are") + " paused: resume what you want"
		}
		out = append(out, note+".")
	}
	if c.other != "" {
		out = append(out, fmt.Sprintf("“%s” is the primary bot now, and stays it.", c.other))
	}
	switch len(c.passed) {
	case 0:
	case 1:
		out = append(out, fmt.Sprintf("The one-time routine “%s” stays ended: its time has passed.", c.passed[0]))
	default:
		out = append(out, fmt.Sprintf("%d one-time routines stay ended: their time has passed.", len(c.passed)))
	}
	switch {
	case c.goals > 0 && c.access > 0:
		out = append(out, "Its goals and its access must be given again.")
	case c.goals > 0:
		out = append(out, "Its goals must be given again.")
	case c.access > 0:
		out = append(out, "Its access must be given again.")
	}
	return out
}

// slugTaken is the refusal when a live bot of account has slug now ("" for none).
func slugTaken(ctx context.Context, tx pgx.Tx, account int64, slug string) error {
	var name string
	err := tx.QueryRow(ctx, `SELECT name FROM bots WHERE account_id = $1 AND slug = $2 AND deleted_at IS NULL`, account, slug).Scan(&name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return conflict("“%s” has the short name %s now, so nothing was changed. Bring this bot back under another short name, or archive “%s” first.", name, slug, name)
}

// newSlug is the slug archived bot b comes back under: its own, or the one asked for.
func newSlug(b Bot, asked string) (string, error) {
	asked = strings.TrimSpace(asked)
	if asked == "" || asked == b.Slug {
		return b.Slug, nil
	}
	if !slugRe.MatchString(asked) {
		return "", bad("short name %q: 1 to 48 lower-case letters, digits and -, starting with a letter or digit", asked)
	}
	return asked, takenByChannels(asked)
}

// restoreBot brings archived bot b (locked) back in tx, the same bot: its chat, files, settings and
// earlier status, and the routines that ended because of this archive, whose next run is after now.
// It takes the primary title from no other bot, and what the archive canceled (turns, goals) or
// revoked (its agent tokens) stays so. slug is a new short name, or "" for its own; when a live bot
// has that, it refuses and tx must be rolled back. known is as comebackOf takes it.
func restoreBot(ctx context.Context, tx pgx.Tx, b Bot, slug, actorName string, known *archivedState, now time.Time) (Bot, comeback, error) {
	slug, err := newSlug(b, slug)
	if err != nil {
		return Bot{}, comeback{}, err
	}
	if err := slugTaken(ctx, tx, b.Account, slug); err != nil {
		return Bot{}, comeback{}, err
	}
	c, err := comebackOf(ctx, tx, b, known, now)
	if err != nil {
		return Bot{}, c, err
	}
	// before the bots row, whose deleted_at says which archive this ends
	tag, err := tx.Exec(ctx, `UPDATE bot_archives a SET restored_at = $2, restored_by = $3 FROM bots b
		WHERE b.id = $1 AND a.bot_id = b.id AND a.archived_at = b.deleted_at AND a.restored_at IS NULL`, b.ID, now, actorName)
	if err != nil {
		return Bot{}, c, err
	}
	if tag.RowsAffected() == 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO bot_archives (account_id, bot_id, archived_at, restored_at, restored_by)
			SELECT account_id, id, deleted_at, $2, $3 FROM bots WHERE id = $1`, b.ID, now, actorName); err != nil {
			return Bot{}, c, err
		}
	}
	for {
		// a savepoint: another bot may take the slug or the title at this moment
		err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
			_, err := sp.Exec(ctx, `UPDATE bots SET deleted_at = NULL, status = $2, is_primary = $3, slug = $4, updated_at = $5 WHERE id = $1`,
				b.ID, c.status, c.primary, slug, now)
			return err
		})
		if isUnique(err, "bots_account_primary") && c.primary {
			c.primary = false
			if err := tx.QueryRow(ctx, `SELECT coalesce((SELECT name FROM bots WHERE account_id = $1 AND is_primary AND deleted_at IS NULL), 'Another bot')`, b.Account).Scan(&c.other); err != nil {
				return Bot{}, c, err
			}
			continue
		}
		if isUnique(err, "bots_account_slug") {
			if taken := slugTaken(ctx, tx, b.Account, slug); taken != nil {
				return Bot{}, c, taken
			}
			return Bot{}, c, err
		}
		if err != nil {
			return Bot{}, c, err
		}
		break
	}
	if err := dropGatesTx(ctx, tx, b.ID); err != nil { // a server from before bot_archives left them
		return Bot{}, c, err
	}
	for _, r := range c.routines {
		if err := saveRoutine(ctx, tx, r, now); err != nil {
			return Bot{}, c, err
		}
	}
	if err := audit.RecordTx(ctx, tx, audit.Entry{
		CreatedAt: now, AccountID: audit.AccountID(b.Account), Action: "bot.restore", ObjectType: "bot", ObjectID: b.ID,
		Summary: map[string]any{"slug": slug, "name": b.Name, "status": c.status, "primary": c.primary, "routines": len(c.routines)},
	}); err != nil {
		return Bot{}, c, err
	}
	if err := publish(ctx, tx, b.Account, b.ID); err != nil {
		return Bot{}, c, err
	}
	back, err := loadBot(ctx, tx, b.Account, b.ID, false)
	return back, c, err
}

// lockArchivedOr is the account's bot ref names, locked, and whether it is archived: any bot by its
// id, else the one archived bot whose slug it was, else the live one. Several archived ones of a slug
// are told apart only by id.
func lockArchivedOr(ctx context.Context, tx pgx.Tx, account int64, ref string) (Bot, bool, error) {
	ref = strings.TrimSpace(ref)
	if !uuidRe.MatchString(ref) {
		if !slugRe.MatchString(ref) {
			return Bot{}, false, ErrNotFound
		}
		rows, err := tx.Query(ctx, `SELECT id::text, to_char(deleted_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI') FROM bots
			WHERE account_id = $1 AND slug = $2 AND deleted_at IS NOT NULL ORDER BY deleted_at DESC LIMIT 10`, account, ref)
		if err != nil {
			return Bot{}, false, err
		}
		var id, at string
		var ids, said []string
		if _, err := pgx.ForEachRow(rows, []any{&id, &at}, func() error {
			ids, said = append(ids, id), append(said, id+" (archived "+at+" UTC)")
			return nil
		}); err != nil {
			return Bot{}, false, err
		}
		switch len(ids) {
		case 0:
			b, err := loadBot(ctx, tx, account, ref, true)
			return b, false, err
		case 1:
			ref = ids[0]
		default:
			return Bot{}, false, conflict("more than one archived bot was called %s: give the id of the one you mean: %s", ref, strings.Join(said, ", "))
		}
	}
	return loadBotAnyTx(ctx, tx, account, ref)
}

// Unarchived is POST /api/bots/{id}/unarchive's answer. Already: the bot was not archived (a second
// tap), and nothing changed. Notes say in plain words what did not come back as it was.
type Unarchived struct {
	Bot     Bot      `json:"bot"`
	Already bool     `json:"already"`
	Notes   []string `json:"notes"`
}

// Unarchive brings the account's archived bot ref names back as it was (restoreBot), under slug when
// that is not empty.
func (s *Store) Unarchive(ctx context.Context, account int64, actor Actor, ref, slug string) (Unarchived, error) {
	out := Unarchived{Notes: []string{}}
	err := s.changeSettings(ctx, account, actor, "", func(tx pgx.Tx) error {
		b, archived, err := lockArchivedOr(ctx, tx, account, ref)
		if err != nil {
			return err
		}
		actions, err := s.checkToken(ctx, tx, account, actor, ActionBotUnarchive, b.ID)
		if err != nil {
			return err
		}
		if !archived {
			out.Bot, out.Already = b, true
			return s.recordUse(ctx, tx, account, actor, ActionBotUnarchive, b.ID)
		}
		var c comeback
		if out.Bot, c, err = restoreBot(ctx, tx, b, slug, actor.Name, nil, s.now()); err != nil {
			return err
		}
		out.Notes = c.notes()
		was, is := snapshotFromBot(b, true, nil), snapshotFromBot(out.Bot, false, nil)
		is.ComesBack, is.StaysEnded = c.back(), c.notes()
		return s.recordDirect(ctx, tx, account, actor, actions, ActionBotUnarchive, ActionBotUnarchive, "Bring back the bot "+b.Name, &was, is)
	})
	if err != nil {
		return Unarchived{}, err
	}
	return out, nil
}

// unarchiveProposal is what a bot_unarchive proposal may say of the bot it brings back.
type unarchiveProposal struct {
	Slug string `json:"slug"`
}

func (s *Store) prepareUnarchiveTx(ctx context.Context, tx pgx.Tx, account int64, ref, baseUpdatedAt string, raw json.RawMessage) (string, []byte, []byte, error) {
	b, archived, err := lockArchivedOr(ctx, tx, account, ref)
	if err != nil {
		return "", nil, nil, err
	}
	if !archived {
		return "", nil, nil, conflict("%s is not archived", b.Slug)
	}
	if err := checkBaseUpdatedAt(baseUpdatedAt, b.UpdatedAt); err != nil {
		return "", nil, nil, err
	}
	var p unarchiveProposal
	if len(raw) > 0 && string(raw) != "null" {
		if err := decodeStrictJSON(raw, &p); err != nil {
			return "", nil, nil, err
		}
	}
	slug, err := newSlug(b, p.Slug)
	if err != nil {
		return "", nil, nil, err
	}
	if err := slugTaken(ctx, tx, account, slug); err != nil {
		return "", nil, nil, err
	}
	c, err := comebackOf(ctx, tx, b, nil, s.now())
	if err != nil {
		return "", nil, nil, err
	}
	before := snapshotFromBot(b, true, nil)
	after := before
	after.Deleted, after.Status, after.Primary, after.Slug, after.UpdatedAt = false, c.status, c.primary, slug, nil
	after.ComesBack, after.StaysEnded = c.back(), c.notes()
	bJSON, err := json.Marshal(before)
	if err != nil {
		return "", nil, nil, err
	}
	pJSON, err := json.Marshal(after)
	return b.ID, bJSON, pJSON, err
}

// unchangedArchivedTx is archived bot botID, locked, when it is as a bot_unarchive proposal's
// before_state saw it; ok is false when it is live again, changed or gone.
func unchangedArchivedTx(ctx context.Context, tx pgx.Tx, account int64, botID string, before BotSnapshot) (Bot, bool, error) {
	b, archived, err := loadBotAnyTx(ctx, tx, account, botID)
	if errors.Is(err, ErrNotFound) {
		return b, false, nil
	}
	if err != nil {
		return b, false, err
	}
	return b, archived && before.UpdatedAt != nil && b.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(before.UpdatedAt.UTC().Truncate(time.Microsecond)), nil
}

// applyUnarchiveTx is ApplyProposalTx for bot_unarchive: what comes back is what does now.
func applyUnarchiveTx(ctx context.Context, tx pgx.Tx, account int64, actorName, botID string, before, proposed BotSnapshot, now time.Time) (string, []byte, bool, error) {
	b, ok, err := unchangedArchivedTx(ctx, tx, account, botID, before)
	if err != nil || !ok {
		return "", nil, err == nil, err
	}
	back, c, err := restoreBot(ctx, tx, b, proposed.Slug, actorName, nil, now)
	if err != nil {
		return "", nil, false, err
	}
	after := snapshotFromBot(back, false, nil)
	after.ComesBack, after.StaysEnded = c.back(), c.notes()
	afterJSON, err := json.Marshal(after)
	return b.ID, afterJSON, false, err
}

// stateOfDelete is what a bot_delete proposal kept of its bot, for one approved before bot_archives.
func stateOfDelete(before, after BotSnapshot) *archivedState {
	s := archivedState{Status: before.Status, Primary: before.Primary, Routines: map[string]archivedRoutine{}}
	for id, status := range after.EndedRoutines {
		if slices.Contains([]string{RoutineActive, RoutinePaused, RoutineAutoPaused}, status) {
			s.Routines[id] = archivedRoutine{Status: status}
		}
	}
	return &s
}
