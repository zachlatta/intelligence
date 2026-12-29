package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/agenttext"
)

// The answers an agent offers with a question: `intelligence workflow ask --choice "<key>=<text>"`.
// They are data on the ask event (workflow_run_events.choices), never read out of the question's
// prose. The owner sees a button with the whole text of each beside the reply field, and a tap
// replies with exactly that text. What is posted is the key: the server takes the text from the ask
// the answer is bound to.

// Choice is one answer offered with an ask.
type Choice struct {
	Key  string `json:"key"`  // names it in a form's address: ASCII letters, digits, - and _, a letter or digit first
	Text string `json:"text"` // the button's words, and the reply
}

const (
	minChoices     = 2
	maxChoices     = 6
	maxChoiceRunes = 80 // of the text; the key does not count
)

var choiceKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,15}$`)

// ValidateChoices checks what m offers, and that it goes with an ask that a button can answer whole:
// not one made ahead (which is for what the owner must provide) nor one for a secret. MoveRun
// calls it, and the CLI before it sends anything.
func ValidateChoices(m Move) ([]Choice, error) {
	if len(m.Choices) == 0 {
		return nil, nil
	}
	switch {
	case m.Move != "ask":
		return nil, bad("--choice goes with ask")
	case m.ForStep != "":
		return nil, bad("--choice does not go with --for-step: an ask ahead is for what only Zach can provide, not for a decision")
	case len(m.Secrets) > 0 || strings.EqualFold(strings.TrimSpace(m.BlockedBy), "credential"):
		return nil, bad("--choice does not go with an ask for a secret (--secret, --blocked-by credential): a button cannot give one. Ask without --choice")
	case len(m.Choices) < minChoices || len(m.Choices) > maxChoices:
		return nil, bad("an ask offers %d to %d choices, not %d", minChoices, maxChoices, len(m.Choices))
	}
	out := make([]Choice, len(m.Choices))
	keys, texts := map[string]bool{}, map[string]bool{}
	for i, c := range m.Choices {
		key, text := strings.TrimSpace(c.Key), strings.TrimSpace(c.Text)
		if !choiceKeyRe.MatchString(key) {
			return nil, bad("a choice's key is 1 to 16 letters, digits, - or _, and starts with a letter or digit: --choice 'A=<short text>'")
		}
		if keys[strings.ToLower(key)] {
			return nil, bad("two choices have the key %q", key)
		}
		if text == "" || !utf8.ValidString(text) || utf8.RuneCountInString(text) > maxChoiceRunes || hasDisallowedLineRune(text) || !hasVisibleRune(text) {
			return nil, bad("choice %s needs one line of 1 to %d characters that can be seen", key, maxChoiceRunes)
		}
		same := strings.ToLower(strings.Join(strings.Fields(text), " ")) // a button shows any run of spaces as one
		if texts[same] {
			return nil, bad("choice %s has the same text as another", key)
		}
		if err := agenttext.Validate(text); err != nil {
			return nil, bad("%s", err)
		}
		if LooksLikeSecretReply(text) { // its reply would be stored as a secret, not sent as it is
			return nil, bad("choice %s looks like it holds a secret: say it in other words", key)
		}
		keys[strings.ToLower(key)], texts[same] = true, true
		out[i] = Choice{Key: key, Text: text}
	}
	return out, nil
}

// blankRunes are letters and symbols that draw nothing.
const blankRunes = "\u115f\u1160\u2800\u3164\uffa0\U0001d159"

// hasVisibleRune says whether a button with only s on it would show anything.
func hasVisibleRune(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S) && !strings.ContainsRune(blankRunes, r)
	})
}

// aheadToCarry is r's open ask ahead, which a plain ask m carries. It refuses choices where one button
// could not answer the whole ask: at a sign-off step, and beside an open ask ahead.
func aheadToCarry(ctx context.Context, tx pgx.Tx, r run, m Move) (aheadAsk, error) {
	if len(m.Choices) > 0 && onSignoffStep(r) {
		return aheadAsk{}, bad("--choice does not go with a sign-off: Zach approves it or replies in his own words. Say in the note what he can decide, and ask without --choice.")
	}
	ahead, err := openAheadAsk(ctx, tx, r.ID)
	if err == nil && ahead.Open && len(m.Choices) > 0 {
		return aheadAsk{}, bad("your ask ahead for step %d is still open, and this ask carries it: one button cannot answer both. Ask without --choice.", ahead.Step+1)
	}
	return ahead, err
}

// askEvent records r's plain ask with the choices it offers, and returns the event's id.
func (e *Engine) askEvent(ctx context.Context, tx pgx.Tx, r run, note string, choices []Choice) (int64, error) {
	id, err := e.eventID(ctx, tx, r, "ask", ptr(r.Step), nil, note)
	if err != nil || len(choices) == 0 {
		return id, err
	}
	raw, err := json.Marshal(choices)
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `UPDATE workflow_run_events SET choices = $2 WHERE id = $1`, id, raw)
	return id, err
}

// readChoices is what askEvent kept: none for an ask without choices.
func readChoices(raw []byte) ([]Choice, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out []Choice
	err := json.Unmarshal(raw, &out)
	return out, err
}

// choiceText is the text of the choice key among choices, exactly as the ask keeps it.
func choiceText(choices []Choice, key string) (string, error) {
	for _, c := range choices {
		if c.Key == key {
			return c.Text, nil
		}
	}
	return "", bad("this ask offers no such choice")
}

// ReplyChoiceFromBrowser is ReplyFromBrowserForAsk with the text of the choice key of ask
// askEventID, which the run must still wait on.
func (e *Engine) ReplyChoiceFromBrowser(ctx context.Context, account int64, runID, key string, askEventID int64) error {
	if !uuidRe.MatchString(runID) {
		return ErrNotFound
	}
	if askEventID <= 0 {
		return bad("a choice needs the askEventId it was offered with")
	}
	ctx = withExpectedAskEventID(ctx, askEventID)
	return pgx.BeginFunc(ctx, e.p, func(tx pgx.Tx) error {
		r, err := e.lockQueueAndRun(ctx, tx, account, runID)
		if err != nil {
			return err
		}
		var raw []byte
		err = tx.QueryRow(ctx, `SELECT choices FROM workflow_run_events WHERE id = $1 AND run_id = $2 AND kind = 'ask'`, askEventID, r.ID).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		choices, err := readChoices(raw)
		if err != nil {
			return err
		}
		text, err := choiceText(choices, key)
		if err != nil {
			return err
		}
		// A reply may also reach a run that waits on nothing (a stalled one), and an answered ask stays its
		// latest: a choice is only for the question that is open now.
		open, err := openQuestion(ctx, tx, r)
		if err != nil {
			return err
		}
		if open.ID != askEventID {
			return conflict("%s", questionAnswered)
		}
		return e.replyTx(ctx, tx, account, runID, text, true, false)
	})
}
