package bot

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// The primary bot keeps About you (owner_rules.go) up to date as the owner talks, with no approval:
// it adds or rewrites lines during a turn, and the other bots pass on what the owner tells them as
// notes for it. As the text reaches every bot, the server checks that each change rests on the owner's
// own words: the turn answers only them, or another bot passed them on in a note that still waits. What a
// web page, an email, a routine or another agent says is never enough, whatever message it has the bot name.

const (
	maxProfileReason = 300 // characters
	maxProfileNote   = 500 // characters
	maxPendingNotes  = 20  // one bot's notes that wait at once
	promptNotes      = 10  // pending notes a prompt lists
	noteWordsShown   = 300 // characters of the owner's message shown with a note
)

// ProfileEdit is a change of About you by the primary bot in its turn: it adds the lines of Append, or
// replaces the text with Content where Expect is the SHA-256 it read ("new": nothing was written yet).
type ProfileEdit struct {
	Append  string
	Content string
	Expect  string
	Replace bool // Content, rather than Append
	Reason  string
	// EvidenceMessage is the owner's message it rests on (bot_messages.id), and Notes the pending notes
	// it adds, which rest on one each. A turn that answers only the owner needs neither; any other needs a
	// pending note, or the message of one (profileEvidenceTx).
	EvidenceMessage int64
	Notes           []int64
}

// ProfileEdited is About you after a ProfileEdit; Changed is false when it said so already.
type ProfileEdited struct {
	OwnerRules
	Changed bool `json:"changed"`
}

// ProfileNote is what the owner told a bot that belongs in About you, for the primary bot to add.
type ProfileNote struct {
	ID             int64     `json:"id"`
	Bot            string    `json:"bot"` // the slug of the bot that passed it on
	Text           string    `json:"text"`
	OwnerMessageID int64     `json:"ownerMessageId"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"createdAt"`

	words string // the beginning of the owner's message
}

const (
	errNotSteward = "only your primary bot writes About you: pass it on with `intelligence bot profile note`"
	errNoSteward  = "no primary bot keeps About you up to date: tell the owner they can edit it in /bots (About you), or mark a bot as Primary in its Settings (without Use legacy prompt) to keep it for them"
	errNoEvidence = "About you changes only on the owner's own words, and this turn does not answer just them: it can only add what another bot passed on, with --note <id> of a note that waits. Leave the rest for a turn where the owner says it"
)

// TurnCaller is who runs a command in a turn: the host that runs the turn, and the agent there, when it
// says who it is (its PASEO_AGENT_ID).
type TurnCaller struct {
	Account     int64
	Host, Agent string
	Turn        string
}

// TurnProfile is About you, for any bot in the turn c runs.
func (s *Store) TurnProfile(ctx context.Context, c TurnCaller) (OwnerRules, error) {
	if _, err := s.HostTurn(ctx, c.Account, c.Host, c.Turn); err != nil {
		return OwnerRules{}, err
	}
	return s.GetOwnerRules(ctx, c.Account)
}

// profileTurn runs fn on the turn c runs and its bot, whose row it locks. One host runs the turns of
// many bots with one key, so an agent that says it is not the turn's own is refused.
func (s *Store) profileTurn(ctx context.Context, c TurnCaller, fn func(tx pgx.Tx, t Turn, b Bot, now time.Time) error) error {
	_, err := s.hostTurn(ctx, c.Account, c.Host, c.Turn, func(tx pgx.Tx, t *Turn, now time.Time) error {
		b, err := loadBot(ctx, tx, c.Account, t.BotID, true)
		if err != nil {
			return err
		}
		if agent := strings.TrimSpace(c.Agent); b.Runtime == RuntimePaseo && agent != "" && t.AgentID != "" && agent != t.AgentID {
			return forbidden("turn %s is another agent's: use your own", t.ID)
		}
		return fn(tx, *t, b, now)
	})
	return err
}

// EditProfile makes e for the primary bot in the turn c runs, and closes the notes it adds.
func (s *Store) EditProfile(ctx context.Context, c TurnCaller, e ProfileEdit) (ProfileEdited, error) {
	reason, err := profileLine("the reason", e.Reason, maxProfileReason)
	if err != nil {
		return ProfileEdited{}, err
	}
	edit := ownerRulesEdit{reason: reason, expect: e.Expect, text: func(string) (string, error) { return e.Content, nil }}
	switch {
	case e.Replace && strings.TrimSpace(e.Expect) == "":
		return ProfileEdited{}, bad("a write needs the sha256 of the text it replaces (intelligence bot profile get), or new")
	case !e.Replace && strings.TrimSpace(e.Append) == "":
		return ProfileEdited{}, bad("there is no text to add")
	case !e.Replace:
		edit.expect, edit.text = "", func(now string) (string, error) { return addLines(now, e.Append), nil }
	}
	var out ProfileEdited
	err = s.profileTurn(ctx, c, func(tx pgx.Tx, t Turn, b Bot, now time.Time) error {
		if !b.Primary {
			return forbidden(errNotSteward)
		}
		var adds []int64
		var err error
		edit.actor, edit.turn = "bot:"+b.Slug, t.ID
		if edit.evidence, adds, err = profileEvidenceTx(ctx, tx, c.Account, t, e.EvidenceMessage, e.Notes); err != nil {
			return err
		}
		if out.OwnerRules, out.Changed, err = saveOwnerRulesTx(ctx, tx, c.Account, edit, now); err != nil {
			return err
		}
		return closeNotesTx(ctx, tx, c.Account, t.ID, "added", adds, now)
	})
	return out, err
}

// DismissProfileNotes closes pending notes that do not belong in About you, for the primary bot in
// the turn c runs.
func (s *Store) DismissProfileNotes(ctx context.Context, c TurnCaller, ids []int64) error {
	if len(ids) == 0 {
		return bad("name the notes to dismiss")
	}
	return s.profileTurn(ctx, c, func(tx pgx.Tx, t Turn, b Bot, now time.Time) error {
		if !b.Primary {
			return forbidden("only your primary bot dismisses the notes for About you")
		}
		return closeNotesTx(ctx, tx, c.Account, t.ID, "dismissed", ids, now)
	})
}

// AddProfileNote passes text on to the primary bot, from another bot in the turn c runs, which must
// answer only the owner: in any other, whoever wrote what the bot follows could have it name an old message
// of theirs, and a note lets the primary bot change About you. It rests on the turn's last message, or on
// ownerMessage, when that is not 0: an earlier one of the owner's to that bot. Passing the same on twice keeps
// one note. It wakes nobody.
func (s *Store) AddProfileNote(ctx context.Context, c TurnCaller, text string, ownerMessage int64) (ProfileNote, error) {
	text, err := profileLine("the note", text, maxProfileNote)
	if err != nil {
		return ProfileNote{}, err
	}
	out := ProfileNote{Text: text, Status: "pending"}
	err = s.profileTurn(ctx, c, func(tx pgx.Tx, t Turn, b Bot, now time.Time) error {
		if b.Primary {
			return bad("you are the primary bot: add it yourself with `intelligence bot profile append`")
		}
		last, err := onlyOwnerTx(ctx, tx, t)
		if err != nil {
			return err
		}
		if last == 0 {
			return forbidden("only what the owner says is passed on, in a turn that answers just them, and this one does not: leave it for a turn where they say it to you")
		}
		out.OwnerMessageID = last
		if ownerMessage != 0 {
			if err := ownerSaidTx(ctx, tx, c.Account, ownerMessage, b.ID); err != nil {
				return err
			}
			out.OwnerMessageID = ownerMessage
		}
		steward, err := hasStewardTx(ctx, tx, c.Account)
		if err != nil {
			return err
		}
		if !steward {
			return conflict(errNoSteward)
		}
		out.Bot = b.Slug
		const same = `SELECT id, created_at FROM bot_owner_profile_notes WHERE account_id = $1 AND owner_message_id = $2 AND text = $3 AND status = 'pending'`
		err = tx.QueryRow(ctx, same, c.Account, out.OwnerMessageID, text).Scan(&out.ID, &out.CreatedAt)
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM bot_owner_profile_notes WHERE bot_id = $1 AND status = 'pending'`, b.ID).Scan(&waiting); err != nil {
			return err
		}
		if waiting >= maxPendingNotes {
			return &Error{Status: 429, Msg: fmt.Sprintf("%d of your notes still wait for the primary bot", waiting)}
		}
		out.CreatedAt = now
		return tx.QueryRow(ctx, `INSERT INTO bot_owner_profile_notes (account_id, bot_id, turn_id, owner_message_id, text, created_at)
			VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`, c.Account, b.ID, t.ID, out.OwnerMessageID, text, now).Scan(&out.ID)
	})
	return out, err
}

// profileEvidenceTx is the owner's message that a change of About you in turn t rests on, and the pending
// notes it adds. In a turn that answers only the owner, that is the message named, else the first note's,
// else the turn's last. Any other turn may be following someone else's words, and can look up an old
// message of the owner's to name: it needs a pending note, or the message one rests on. As the change
// closes the note, each lets one through.
func profileEvidenceTx(ctx context.Context, tx pgx.Tx, account int64, t Turn, message int64, notes []int64) (evidence int64, adds []int64, err error) {
	own, err := onlyOwnerTx(ctx, tx, t)
	if err != nil {
		return 0, nil, err
	}
	var rests []int64 // the message of each note
	for _, id := range notes {
		var on int64
		err := tx.QueryRow(ctx, `SELECT owner_message_id FROM bot_owner_profile_notes WHERE account_id = $1 AND id = $2 AND status = 'pending'`, account, id).Scan(&on)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil, errNotPending(id)
		}
		if err != nil {
			return 0, nil, err
		}
		if err := ownerSaidTx(ctx, tx, account, on, ""); err != nil {
			return 0, nil, err
		}
		rests = append(rests, on)
	}
	switch {
	case message == 0 && len(rests) > 0:
		return rests[0], notes, nil
	case message == 0 && own == 0:
		return 0, nil, forbidden(errNoEvidence)
	case message == 0:
		return own, nil, nil
	}
	if err := ownerSaidTx(ctx, tx, account, message, ""); err != nil {
		return 0, nil, err
	}
	if len(notes) > 0 {
		if own == 0 && !slices.Contains(rests, message) {
			return 0, nil, forbidden(errNoEvidence)
		}
		return message, notes, nil
	}
	rows, err := tx.Query(ctx, `SELECT id FROM bot_owner_profile_notes WHERE account_id = $1 AND owner_message_id = $2 AND status = 'pending' ORDER BY id`, account, message)
	if err != nil {
		return 0, nil, err
	}
	waiting, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	switch {
	case err != nil:
		return 0, nil, err
	case len(waiting) == 1:
		return message, waiting, nil
	case own != 0: // which of several it adds is not known, and it needs none
		return message, nil, nil
	case len(waiting) == 0:
		return 0, nil, forbidden(errNoEvidence)
	}
	return 0, nil, conflict("notes %v all rest on message %d: name the one this adds with --note <id>", waiting, message)
}

// ownerWroteSQL is the condition on a bot_messages row m that the owner wrote it themselves, signed in.
const ownerWroteSQL = `(m.role = 'user' AND m.origin_class = 'owner' AND m.author LIKE '` + ownerActorPrefix + `%')`

// ownerSaidTx refuses message id unless the account's owner wrote it (to bot botID, when given).
func ownerSaidTx(ctx context.Context, tx pgx.Tx, account, id int64, botID string) error {
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bot_messages m WHERE m.id = $1 AND m.account_id = $2 AND `+ownerWroteSQL+`
		AND ($3 = '' OR m.bot_id::text = $3))`, id, account, botID).Scan(&ok); err != nil {
		return err
	}
	switch {
	case ok:
		return nil
	case botID != "":
		return forbidden("message %d is not one the owner wrote to you", id)
	}
	return forbidden("message %d is not one the owner wrote", id)
}

// onlyOwnerTx is the owner's last message of a chat turn whose every message is theirs, or 0: a
// message of anyone else that joined the turn is one it may be acting on.
func onlyOwnerTx(ctx context.Context, tx pgx.Tx, t Turn) (int64, error) {
	if t.Kind != "message" {
		return 0, nil
	}
	var last int64
	err := tx.QueryRow(ctx, `SELECT CASE WHEN bool_and(`+ownerWroteSQL+`) THEN max(m.id) ELSE 0 END FROM bot_messages m
		WHERE m.turn_id = $1 AND m.role = 'user'`, t.ID).Scan(&last)
	return last, err
}

func errNotPending(id int64) error {
	return conflict("note %d is not waiting: it was added or dismissed already", id)
}

// closeNotesTx gives the account's pending notes ids status.
func closeNotesTx(ctx context.Context, tx pgx.Tx, account int64, turn, status string, ids []int64, now time.Time) error {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	for _, id := range ids {
		tag, err := tx.Exec(ctx, `UPDATE bot_owner_profile_notes SET status = $3, closed_at = $4, closed_turn_id = $5::uuid
			WHERE account_id = $1 AND id = $2 AND status = 'pending'`, account, id, status, now, turn)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return errNotPending(id)
		}
	}
	return nil
}

// hasStewardTx reports whether a primary bot keeps the account's About you: one on the legacy prompt
// is not told of it.
func hasStewardTx(ctx context.Context, tx pgx.Tx, account int64) (bool, error) {
	var ok bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bots WHERE account_id = $1 AND is_primary AND NOT legacy_prompt AND deleted_at IS NULL)`, account).Scan(&ok)
	return ok, err
}

// pendingProfileNotesTx is the account's oldest pending notes, and how many more there are.
func pendingProfileNotesTx(ctx context.Context, tx pgx.Tx, account int64) (notes []ProfileNote, more int, err error) {
	rows, err := tx.Query(ctx, `SELECT n.id, b.slug, n.text, n.owner_message_id, n.status, n.created_at, left(m.body, $2), count(*) OVER ()
		FROM bot_owner_profile_notes n JOIN bots b ON b.id = n.bot_id JOIN bot_messages m ON m.id = n.owner_message_id
		WHERE n.account_id = $1 AND n.status = 'pending' ORDER BY n.id LIMIT $3`, account, noteWordsShown+1, promptNotes)
	if err != nil {
		return nil, 0, err
	}
	var all int
	notes, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ProfileNote, error) {
		var n ProfileNote
		return n, r.Scan(&n.ID, &n.Bot, &n.Text, &n.OwnerMessageID, &n.Status, &n.CreatedAt, &n.words, &all)
	})
	return notes, all - len(notes), err
}

// profileLine is text on one line, refused when it is empty or longer than most characters.
func profileLine(what, text string, most int) (string, error) {
	if !utf8Valid(text) {
		return "", bad("%s must be UTF-8 text without NUL characters", what)
	}
	text = oneLineText(text)
	if text == "" {
		return "", bad("%s is empty", what)
	}
	if utf8.RuneCountInString(text) > most {
		return "", bad("%s is longer than %d characters", what, most)
	}
	return text, nil
}

// listMarkRe is what begins a line that is not to become an item of a list: it is one, or a heading.
var listMarkRe = regexp.MustCompile(`^([-*+]|[0-9]+[.)]|#+)\s`)

// addLines is text with each line of more it does not have yet at its end, as an item of a list.
func addLines(text, more string) string {
	bare := func(l string) string {
		l = strings.TrimSpace(l)
		return strings.TrimSpace(strings.TrimPrefix(l, listMarkRe.FindString(l)))
	}
	have := map[string]bool{"": true}
	for l := range strings.Lines(text) {
		have[bare(l)] = true
	}
	for l := range strings.Lines(more) {
		if have[bare(l)] {
			continue
		}
		have[bare(l)] = true
		if l = strings.TrimSpace(l); !listMarkRe.MatchString(l) {
			l = "- " + l
		}
		if text = strings.TrimRight(text, " \t\r\n"); text != "" {
			text += "\n"
		}
		text += l
	}
	return text
}
