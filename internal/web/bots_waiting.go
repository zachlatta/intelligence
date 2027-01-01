package web

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/bot"
)

// The owner's messages that wait for their turn (README, Bots: Changing a message that waits): the routes that
// change one, and what the bot's stream says of those changed and of turns the owner stopped.

// botWaitingEditRequest is PUT /api/bots/{id}/messages/{mid}: expectText is what the message said when the
// edit began.
type botWaitingEditRequest struct {
	Text       string `json:"text"`
	ExpectText string `json:"expectText"`
}

// botWaitingRefusal is the 409 of a change to a message that waits: nothing changed. Reason is taken (the bot
// has it), changed (it says something else by now), not_now (the reply under way cannot take it; it goes on
// waiting), answered (it is an answer that was passed on) or heard (other work of the bot has it, and may
// act on it). Current is the message as it is.
type botWaitingRefusal struct {
	Message string            `json:"message"`
	Reason  string            `json:"reason"`
	Current *botStreamMessage `json:"current,omitempty"`
}

func (a *app) botWaitingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("PUT /api/bots/{id}/messages/{mid}", a.write(a.editWaitingBotMessage))
	mux.HandleFunc("DELETE /api/bots/{id}/messages/{mid}", a.write(a.removeWaitingBotMessage))
	mux.HandleFunc("POST /api/bots/{id}/messages/{mid}/send-now", a.write(a.sendWaitingBotMessage))
}

// botMessageID is the route's message id, 0 for one that is none.
func botMessageID(r *http.Request) int64 {
	id, err := strconv.ParseInt(r.PathValue("mid"), 10, 64)
	if err != nil || id < 0 {
		return 0
	}
	return id
}

// editWaitingBotMessage: PUT /api/bots/{id}/messages/{mid} {"text", "expectText"}: 200 the message, or 409
// botWaitingRefusal.
func (a *app) editWaitingBotMessage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botWaitingEditRequest
		if !decodeBot(w, r, &req) {
			return
		}
		m, err := a.bots.EditWaiting(r.Context(), v.acct.ID, bot.Owner(v.acct.Username), r.PathValue("id"), botMessageID(r), req.ExpectText, req.Text)
		a.answerWaiting(w, r, v, m, err)
	}
}

// removeWaitingBotMessage: DELETE /api/bots/{id}/messages/{mid}: 200, or 409 botWaitingRefusal.
func (a *app) removeWaitingBotMessage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		err := a.bots.RemoveWaiting(r.Context(), v.acct.ID, bot.Owner(v.acct.Username), r.PathValue("id"), botMessageID(r))
		if err != nil {
			a.answerWaiting(w, r, v, bot.Message{}, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]any{"removed": true})
	}
}

// sendWaitingBotMessage: POST /api/bots/{id}/messages/{mid}/send-now {}: 200 the message, on its way into the
// reply under way, or 409 botWaitingRefusal.
func (a *app) sendWaitingBotMessage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		m, err := a.bots.SendWaitingNow(r.Context(), v.acct.ID, bot.Owner(v.acct.Username), r.PathValue("id"), botMessageID(r))
		a.answerWaiting(w, r, v, m, err)
	}
}

func (a *app) answerWaiting(w http.ResponseWriter, r *http.Request, v viewer, m bot.Message, err error) {
	var refused *bot.WaitingError
	if err != nil && !errors.As(err, &refused) {
		botAnswer(w, err)
		return
	}
	if refused != nil {
		m = refused.Current
	}
	shown, readErr := a.readBotMessage(r, v, m.ThreadID, m.ID)
	if refused != nil {
		botJSON(w, http.StatusConflict, botWaitingRefusal{Message: refused.Error(), Reason: refused.Reason, Current: shown})
		return
	}
	if readErr != nil || shown == nil { // it is done all the same, and the stream says so
		botJSON(w, http.StatusOK, struct{}{})
		return
	}
	botJSON(w, http.StatusOK, shown)
}

// readBotMessage is one message of a thread as its stream sends it, nil when it is not there.
func (a *app) readBotMessage(r *http.Request, v viewer, thread string, id int64) (*botStreamMessage, error) {
	msgs, err := a.readBotMessages(r.Context(), r, v, thread, id-1, id+1, 1)
	if err != nil || len(msgs) == 0 {
		return nil, err
	}
	m, err := msgs[0].withRev()
	return &m, err
}

// botStreamRemoved is "removed": a message that the owner removed before the bot started on it.
type botStreamRemoved struct {
	ID              int64  `json:"id"`
	ClientMessageID string `json:"clientMessageId,omitempty"`
}

// botStreamChanges is how many of a thread's newest changes a stream that resumes hears of.
const botStreamChanges = 50

// sendChanges sends what the owner changed or removed among the messages sent already: to a stream that
// resumes, first the thread's newest changes, as its page may have been away for them.
func (s *botPageStreamer) sendChanges(first bool) error {
	if first && s.cursor.eventID == 0 { // it is sent the messages as they are. OFFSET 0: not by reading every newer row of another kind
		return s.v.pool.QueryRow(s.ctx, `SELECT coalesce(max(id), 0) FROM (SELECT id FROM audit WHERE account_id = $1 AND object_kind = $2 OFFSET 0) x`, s.v.acct.ID, bot.MessageAuditType).Scan(&s.changed)
	}
	rows, err := s.v.pool.Query(s.ctx, `SELECT id, action = $4, object_id, coalesce(data->>'client_id', '') FROM audit
		WHERE account_id = $6 AND object_kind = $1 AND data->>'thread_id' = $2 AND id > $3 ORDER BY id DESC LIMIT $5`,
		bot.MessageAuditType, s.ref.Thread, s.changed, bot.MessageAuditRemove, botStreamChanges, s.v.acct.ID)
	if err != nil {
		return err
	}
	type change struct {
		id      int64
		removed bool
		object  string
		client  string
	}
	changes, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (change, error) {
		var c change
		return c, r.Scan(&c.id, &c.removed, &c.object, &c.client)
	})
	if err != nil {
		return err
	}
	told := map[int64]bool{}
	for _, c := range changes { // newest first: what became of a message last is all there is to say
		s.changed = max(s.changed, c.id)
		id, err := strconv.ParseInt(c.object, 10, 64)
		if err != nil || told[id] || id > s.cursor.eventID && !c.removed {
			continue
		}
		told[id] = true
		if !c.removed {
			m, err := s.a.readBotMessage(s.r, s.v, s.ref.Thread, id)
			if err != nil {
				return err
			}
			if m != nil {
				if err := s.send("edited", "", m); err != nil {
					return err
				}
			}
			continue
		}
		if err := s.send("removed", "", botStreamRemoved{ID: id, ClientMessageID: c.client}); err != nil {
			return err
		}
	}
	return nil
}

// botStreamStop is a turn of the thread that the owner stopped. MessageID is its last message, which the
// chat's mark is under; 0 when it has none, as a routine's, whose mark is at its time.
type botStreamStop struct {
	TurnID    string `json:"turnId"`
	MessageID int64  `json:"messageId"`
	Began     bool   `json:"began"` // it was at work; else it still waited
	At        string `json:"at"`
}

// botStreamStops is "stops", first and whenever they change.
type botStreamStops struct {
	Stops []botStreamStop `json:"stops"`
}

// botStopsKept is how many of a thread's newest stopped turns its chat marks.
const botStopsKept = 200

// readBotStops is the thread's turns that the account's owner stopped, newest first: canceled by them, and
// not by what else they did (they archived the bot, or removed or sent the message of a turn that waited).
// One that ended by itself, by a failure or by a restart is none, nor is one that an agent's token canceled.
func readBotStops(s *botPageStreamer) ([]botStreamStop, error) {
	rows, err := s.v.pool.Query(s.ctx, `SELECT * FROM (SELECT t.id::text, coalesce(greatest(
				(SELECT max(m.id) FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'user' AND m.origin_class = 'owner'),
				(SELECT max(m.id) FROM bot_messages m WHERE m.turn_id = t.id AND m.role = 'bot')), t.trigger_message_id, 0) AS message_id,
				t.started_at IS NOT NULL AS began, to_char(t.finished_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"')
			FROM bot_turns t WHERE t.thread_id = $1 AND t.kind <> 'reflect' AND t.status = 'canceled' AND t.canceled_by = $2
				AND NOT EXISTS (SELECT 1 FROM bot_archives x WHERE x.bot_id = t.bot_id AND x.archived_at = t.finished_at)
			ORDER BY t.finished_at DESC, t.id LIMIT $3) s WHERE message_id > 0 OR began`, s.ref.Thread, bot.Owner(s.v.acct.Username).Name, botStopsKept)
	if err != nil {
		return nil, err
	}
	stops, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamStop, error) {
		var x botStreamStop
		return x, r.Scan(&x.TurnID, &x.MessageID, &x.Began, &x.At)
	})
	if stops == nil {
		stops = []botStreamStop{}
	}
	return stops, err
}

// Quick replies (README, Bots: Quick replies).
const (
	botChoicesMost = 9 // one for each number key
	botChoiceRunes = 160
)

var botChoiceRe = regexp.MustCompile(`^ {0,3}([1-9])[.)][ \t]+(\S.*)$`)

// botChoices are the answers a bot's words offer, as plain text, none when they offer none: what the owner
// sees at once ends with a line that asks which of several (botPicks), or is answered by yes or no, and under it
// a list numbered from 1, of 2 to 9 short answers of a line each, none of which decides a request. Anything else
// is prose, and stays prose.
func botChoices(body string) []string {
	lines := []string{}
	for line := range strings.Lines(bot.InView(body)) {
		if line = strings.TrimRight(line, " \t\r\n"); line != "" {
			lines = append(lines, line)
		}
	}
	at := len(lines)
	for at > 0 && botChoiceRe.MatchString(lines[at-1]) {
		at--
	}
	n := len(lines) - at
	if at == 0 || n < 2 || n > botChoicesMost {
		return nil
	}
	question := strings.TrimSpace(botPlainText(lines[at-1]))
	if !strings.HasSuffix(question, "?") {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for i, line := range lines[at:] {
		m := botChoiceRe.FindStringSubmatch(line)
		text := strings.TrimSpace(botPlainText(m[2]))
		if m[1] != strconv.Itoa(i+1) || text == "" || strings.HasSuffix(text, "?") || strings.Contains(text, "[attachment:") || strings.HasPrefix(text, "/") ||
			utf8.RuneCountInString(text) > botChoiceRunes || botDecidesRe.MatchString(text) || seen[text] || strings.ContainsFunc(text, botHiddenRune) {
			return nil
		}
		seen[text] = true
		out = append(out, text)
	}
	if !botPicks(question) && slices.ContainsFunc(out, func(s string) bool { return !botYesNoRe.MatchString(s) }) {
		return nil
	}
	return out
}

var (
	// answers that decide a request, which only its own buttons do
	botDecidesRe = regexp.MustCompile(`(?i)\b(?:approv\w*|den(?:y|ies|ied)|reject\w*|sign(?:s|ed|ing)?[\s-]*off)\b`)
	botYesNoRe   = regexp.MustCompile(`(?i)^(?:yes|no|not (?:now|yet))\b`)
	// where the last sentence of a line begins, and its last part
	botSentenceRe = regexp.MustCompile(`[.!?]\s+`)
	botWhichRe    = regexp.MustCompile(`(?i)^which\b`)
	botPartRe     = regexp.MustCompile(`[.!?:;,]\s+|\s[-–—]\s`)
	botPicksRe    = regexp.MustCompile(`(?i)^(?:(?:and|so|then|but|now)\s+)?(?:(?:at|by|for|from|in|on|to|with|until)\s+)?(?:which|what|when|where|who|whom|whose|how)\b`)
	// they begin like a question for a choice, and ask for a yes
	botAsksYesRe = regexp.MustCompile(`(?i)^(?:(?:and|so|then|but|now)\s+)?(?:what (?:do you say|if|about)|how (?:about|does (?:this|that|it)|do (?:these|those|they) (?:sound|look)))\b`)
)

// botPicks reports whether question asks which of several: it begins with which, or its last part with that, what,
// when and the like.
// Under one that asks for a yes ("OK to ...", "Should I ...") a list is what the yes is to, not its answers, and to
// tap one of it would be to say yes to it.
func botPicks(question string) bool {
	parts := botPartRe.Split(question, -1)
	last := parts[len(parts)-1]
	if sentences := botSentenceRe.Split(question, -1); botWhichRe.MatchString(sentences[len(sentences)-1]) { // "Which day, Friday or Saturday?"
		return true
	}
	return botPicksRe.MatchString(last) && !botAsksYesRe.MatchString(last)
}

// botHiddenRune is one that makes words read as others than they are.
func botHiddenRune(r rune) bool {
	return unicode.IsControl(r) || r >= 0x202A && r <= 0x202E || r >= 0x2066 && r <= 0x2069 || r == 0x200B || r == 0xFEFF
}
