package web

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/attachment"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// botStreamTail is how many of a thread's newest messages a fresh bot stream starts from.
const botStreamTail = 100

// botStreamState is "bot": the bot's turn state, first and whenever it changes. Label is what the
// page says it is doing: Idle, Queued or Running (Paused while the bot is paused and idle).
type botStreamState struct {
	BotID            string `json:"botId"`
	Slug             string `json:"slug"`
	ThreadID         string `json:"threadId"`
	Status           string `json:"status"` // the bot's: active, paused or archived
	Label            string `json:"label"`
	QueuedTurns      int    `json:"queuedTurns"`
	ActiveTurnID     string `json:"activeTurnId"`
	ActiveTurnStatus string `json:"activeTurnStatus"`
	Host             string `json:"host"`        // the active turn's host
	AgentID          string `json:"agentId"`     // the active turn's agent, once known
	AgentStatus      string `json:"agentStatus"` // that agent's Paseo status (running: it is working)
	AgentURL         string `json:"agentUrl"`    // its live transcript page
}

// botStreamMessage is "message": one of the thread's messages, oldest first, with its Markdown
// rendered (raw HTML shown as text). Its event id resumes the stream after it.
type botStreamMessage struct {
	ID          int64     `json:"id"`
	ThreadID    string    `json:"threadId"`
	Role        string    `json:"role"` // user, bot or system
	OriginClass string    `json:"originClass"`
	Author      string    `json:"author"`
	Body        string    `json:"body"`
	HTML        string    `json:"html"`
	TurnID      string    `json:"turnId"`
	CreatedAt   time.Time `json:"createdAt" tstype:"string"`
}

// botStreamTurn is one of the thread's turns, as "turns" lists them.
type botStreamTurn struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"` // message, routine or heartbeat
	Status      string     `json:"status"`
	Outcome     string     `json:"outcome"`
	Error       string     `json:"error"`
	Summary     string     `json:"summary"`
	RoutineName string     `json:"routineName"`
	Host        string     `json:"host"`
	AgentID     string     `json:"agentId"`
	AgentURL    string     `json:"agentUrl"`
	CreatedAt   time.Time  `json:"createdAt" tstype:"string"`
	FinishedAt  *time.Time `json:"finishedAt" tstype:"string | null"`
}

// botStreamTurns is "turns": the thread's newest turns, newest first, whenever they change.
type botStreamTurns struct {
	Turns []botStreamTurn `json:"turns"`
}

// botRef is the bot (and thread) a bot stream follows.
type botRef struct{ ID, Slug, Thread string }

// resolveBotThread finds, through the account's role, the bot ref names (a live bot's slug, or
// any of its bots' id) and its thread (thread, or the default one); ok is false when either is
// not the account's.
func resolveBotThread(ctx context.Context, v viewer, ref, thread string) (botRef, bool, error) {
	var b botRef
	cond := "b.slug = $1 AND b.deleted_at IS NULL"
	if botIDRe.MatchString(ref) {
		cond = "b.id = $1::uuid"
	} else if !botSlugRe.MatchString(ref) {
		return b, false, nil
	}
	if thread != "" && !botIDRe.MatchString(thread) {
		return b, false, nil
	}
	err := v.pool.QueryRow(ctx, `SELECT b.id::text, b.slug, coalesce(th.id::text, '') FROM bots b
		LEFT JOIN bot_threads th ON th.bot_id = b.id AND CASE WHEN $2 = '' THEN th.is_default ELSE th.id::text = $2 END
		WHERE `+cond+` ORDER BY b.deleted_at NULLS FIRST LIMIT 1`, ref, thread).Scan(&b.ID, &b.Slug, &b.Thread)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && b.Thread == "" {
		return b, false, nil
	}
	return b, err == nil, err
}

func readBotStreamState(ctx context.Context, v viewer, ref botRef) (botStreamState, error) {
	st := botStreamState{BotID: ref.ID, Slug: ref.Slug, ThreadID: ref.Thread}
	var queued int64
	err := v.pool.QueryRow(ctx, `SELECT s.status, s.queued_turns, coalesce(s.active_turn_id::text, ''), coalesce(s.active_turn_status, ''),
			coalesce(s.active_turn_host, ''), coalesce(s.active_turn_agent_id, ''),
			coalesce((SELECT a.status FROM agents a WHERE a.host = s.active_turn_host AND a.id = s.active_turn_agent_id), '')
		FROM bot_status s WHERE s.id = $1`, ref.ID).Scan(&st.Status, &queued, &st.ActiveTurnID, &st.ActiveTurnStatus, &st.Host, &st.AgentID, &st.AgentStatus)
	if err != nil {
		return st, err
	}
	st.QueuedTurns = int(queued)
	st.Label = botTurnLabel(st.Status, st.ActiveTurnStatus, queued)
	if st.Host != "" && st.AgentID != "" {
		st.AgentURL = "/hosts/" + st.Host + "/agents/" + st.AgentID
	}
	return st, nil
}

// botTurnLabel is what a bot is doing, in a word: Running (a turn is starting or running), Queued
// (one waits), Paused (paused and idle), Archived, or Idle.
func botTurnLabel(status, activeTurn string, queued int64) string {
	switch {
	case activeTurn != "":
		return "Running"
	case queued > 0:
		return "Queued"
	case status == bot.StatusPaused:
		return "Paused"
	case status == bot.StatusArchived:
		return "Archived"
	}
	return "Idle"
}

// readBotMessages is the thread's messages after id after, oldest first: all of them after a
// positive id, else its newest limit.
func readBotMessages(ctx context.Context, v viewer, thread string, after int64, limit int) ([]botStreamMessage, error) {
	rows, err := v.pool.Query(ctx, `SELECT * FROM (
			SELECT id, thread_id::text, role, origin_class, author, body, coalesce(turn_id::text, ''), created_at FROM bot_messages
			WHERE thread_id = $1 AND id > $2 ORDER BY id DESC LIMIT $3) m ORDER BY id`, thread, after, limit)
	if err != nil {
		return nil, err
	}
	msgs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamMessage, error) {
		var m botStreamMessage
		if err := r.Scan(&m.ID, &m.ThreadID, &m.Role, &m.OriginClass, &m.Author, &m.Body, &m.TurnID, &m.CreatedAt); err != nil {
			return m, err
		}
		m.CreatedAt = m.CreatedAt.UTC()
		return m, nil
	})
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range msgs {
		for _, ref := range attachment.Reference.FindAllStringSubmatch(m.Body, -1) {
			ids = append(ids, ref[1])
		}
	}
	files, err := readBotAttachments(ctx, v, ids)
	if err != nil {
		return nil, err
	}
	for i := range msgs {
		msgs[i].HTML = botMessageHTML(msgs[i].Body, files)
	}
	return msgs, nil
}

// tagOrAttachment matches an HTML tag or an attachment reference in text.
var tagOrAttachment = regexp.MustCompile(`<[^>]*>|` + attachment.Reference.String())

// botAttachment is a file a message attaches, as its chat shows it.
type botAttachment struct{ Name, MediaType string }

// readBotAttachments is the names and media types of the account's attachments ids, by id.
func readBotAttachments(ctx context.Context, v viewer, ids []string) (map[string]botAttachment, error) {
	out := map[string]botAttachment{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := v.pool.Query(ctx, `SELECT id::text, name, media_type FROM attachments WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var a botAttachment
		if err := rows.Scan(&id, &a.Name, &a.MediaType); err != nil {
			return nil, err
		}
		out[id] = a
	}
	return out, rows.Err()
}

// botMessageHTML is a message's body rendered (localMarkdown), with each [attachment:<id>]
// reference shown as the file it names: bots.js puts an image's preview there and lets a file be
// downloaded, reading its bytes through /api/sql.
func botMessageHTML(body string, files map[string]botAttachment) string {
	return tagOrAttachment.ReplaceAllStringFunc(string(localMarkdown(body)), func(ref string) string {
		m := attachment.Reference.FindStringSubmatch(ref)
		if strings.HasPrefix(ref, "<") || m == nil {
			return ref // a tag: a reference in a link's address stays as it is
		}
		id := m[1]
		a, ok := files[id]
		if !ok {
			return `<span class="bot-attachment missing" title="This file is not available">file unavailable</span>`
		}
		name := cmp.Or(attachment.SafeDisplayName(a.Name), "file")
		return `<span class="bot-attachment" data-attachment-id="` + id + `" data-media-type="` + html.EscapeString(a.MediaType) +
			`" data-name="` + html.EscapeString(name) + `">` + html.EscapeString(name) + `</span>`
	})
}

// readBotTurns is the thread's newest turns, newest first.
func readBotTurns(ctx context.Context, v viewer, thread string, limit int) ([]botStreamTurn, error) {
	rows, err := v.pool.Query(ctx, `SELECT t.id::text, t.kind, t.status, t.outcome, t.error, t.summary, coalesce(r.name, ''), t.host, t.agent_id,
			t.created_at, t.finished_at
		FROM bot_turns t LEFT JOIN bot_routines r ON r.id = t.routine_id
		WHERE t.thread_id = $1 ORDER BY t.created_at DESC, t.id LIMIT $2`, thread, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (botStreamTurn, error) {
		var t botStreamTurn
		if err := r.Scan(&t.ID, &t.Kind, &t.Status, &t.Outcome, &t.Error, &t.Summary, &t.RoutineName, &t.Host, &t.AgentID, &t.CreatedAt, &t.FinishedAt); err != nil {
			return t, err
		}
		t.CreatedAt = t.CreatedAt.UTC()
		if t.FinishedAt != nil {
			at := t.FinishedAt.UTC()
			t.FinishedAt = &at
		}
		if t.Host != "" && t.AgentID != "" {
			t.AgentURL = "/hosts/" + t.Host + "/agents/" + t.AgentID
		}
		return t, nil
	})
}

// botPageStream is GET /api/bots/{id}/stream (?thread=): Server-Sent Events that keep a bot's
// chat live, read through the signed-in account's read-only role. {id} is the bot's id or slug;
// the thread is its default one unless ?thread= names another of its threads. It sends:
//
//   - bot: the bot's turn state (botStreamState), first and whenever it changes;
//   - turns: the thread's newest turns (botStreamTurns), first and whenever they change;
//   - message: each of the thread's messages (botStreamMessage), oldest first: its newest
//     botStreamTail, or those after ?after_event_id= or Last-Event-ID;
//   - blocks: the running turn's agent's transcript as rendered blocks (runStreamBlocks), from the
//     turn's first entry (at most its last runStreamTail), then its tail whenever it changes;
//   - ready, once the above have been sent; then the same events as things change.
//
// Every event that moves the stream on carries an id; a client that reconnects with it as
// Last-Event-ID is sent only what came after.
func (a *app) botPageStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cursor, err := parseStreamCursor(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()
		ref, found, err := resolveBotThread(ctx, v, r.PathValue("id"), r.URL.Query().Get("thread"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		// Subscribe before the first reads, so no change between a read and the wait is missed.
		botWake, stopBot := a.changes.Subscribe(fleet.BotTopic(ref.ID))
		defer stopBot()

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		s := &botPageStreamer{a: a, v: v, w: w, flusher: flusher, ctx: ctx, ref: ref, cursor: cursor, wake: make(chan struct{}, 1)}
		defer s.unfollow()
		if err := s.refresh(true); err != nil {
			s.fail(err)
			return
		}
		if err := s.send("ready", "", s.state); err != nil {
			return
		}
		interval := a.sseKeepalive
		if interval <= 0 {
			interval = defaultSSEInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// a missed wake costs at most an interval
				if err := s.refresh(false); err != nil {
					s.fail(err)
					return
				}
				if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
					return
				}
				flusher.Flush()
			case <-botWake:
				if err := s.refresh(false); err != nil {
					s.fail(err)
					return
				}
			case <-s.agentsWake():
				if err := s.sendState(); err != nil {
					s.fail(err)
					return
				}
			case <-s.wake:
				if err := s.flushBlocks(); err != nil {
					s.fail(err)
					return
				}
			}
		}
	}
}

// botPageStreamer is one open bot stream: what it has sent, and the running agent it follows.
type botPageStreamer struct {
	a       *app
	v       viewer
	w       http.ResponseWriter
	flusher http.Flusher
	ctx     context.Context
	ref     botRef
	cursor  *streamCursor // eventID: the last message sent; agents: the followed agent's transcript

	state botStreamState
	sent  bool // state was sent
	turns []botStreamTurn

	// the running turn's agent it follows: its host's agents topic, and its transcript
	host, agent string
	floor       int
	agents      <-chan struct{}
	stopFollow  func()
	mu          sync.Mutex
	wake        chan struct{}
}

func (s *botPageStreamer) send(event, id string, payload any) error {
	return writeSSE(s.w, s.flusher, event, id, payload)
}

func (s *botPageStreamer) fail(err error) {
	if !errors.Is(err, context.Canceled) {
		log.Printf("bot stream %s: %v", s.ref.ID, err)
	}
}

func (s *botPageStreamer) agentsWake() <-chan struct{} { return s.agents }

// refresh sends what changed: the bot's state, its thread's turns, its new messages, and the
// running agent's transcript (following a new one). first sends the state and turns regardless.
func (s *botPageStreamer) refresh(first bool) error {
	if err := s.sendState(); err != nil {
		return err
	}
	turns, err := readBotTurns(s.ctx, s.v, s.ref.Thread, 10)
	if err != nil {
		return err
	}
	if first || !slices.EqualFunc(turns, s.turns, sameBotTurn) {
		s.turns = turns
		if err := s.send("turns", "", botStreamTurns{Turns: turns}); err != nil {
			return err
		}
	}
	limit := botStreamTail
	if s.cursor.eventID > 0 {
		limit = 1000
	}
	msgs, err := readBotMessages(s.ctx, s.v, s.ref.Thread, s.cursor.eventID, limit)
	if err != nil {
		return err
	}
	for _, m := range msgs {
		s.cursor.eventID = m.ID
		if err := s.send("message", s.cursor.encode(), m); err != nil {
			return err
		}
	}
	if err := s.follow(); err != nil {
		return err
	}
	return s.flushBlocks()
}

func sameBotTurn(a, b botStreamTurn) bool {
	return a.ID == b.ID && a.Status == b.Status && a.Outcome == b.Outcome && a.Error == b.Error && a.AgentID == b.AgentID &&
		a.Summary == b.Summary && (a.FinishedAt == nil) == (b.FinishedAt == nil)
}

// sendState sends the bot's state when it changed (or was never sent).
func (s *botPageStreamer) sendState() error {
	st, err := readBotStreamState(s.ctx, s.v, s.ref)
	if err != nil {
		return err
	}
	if s.sent && st == s.state {
		return nil
	}
	s.state, s.sent = st, true
	return s.send("bot", "", st)
}

// follow follows the running turn's agent (its host's agents and its transcript), and stops
// following one that no longer runs a turn.
func (s *botPageStreamer) follow() error {
	host, agent := s.state.Host, s.state.AgentID
	if host == s.host && agent == s.agent {
		return nil
	}
	s.unfollow()
	s.host, s.agent = host, agent
	if host == "" || agent == "" {
		return nil
	}
	var seq int
	if err := s.v.pool.QueryRow(s.ctx, `SELECT transcript_seq FROM bot_turns WHERE id = $1`, s.state.ActiveTurnID).Scan(&seq); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	s.floor = max(seq+1, 0)
	agentsCh, stopAgents := s.a.changes.Subscribe(fleet.AgentsTopic(host))
	trCh, stopTr := s.a.changes.Subscribe(fleet.TranscriptTopic(host, agent))
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-s.ctx.Done():
				return
			case <-trCh:
				select {
				case s.wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	s.agents = agentsCh
	s.mu.Lock()
	s.stopFollow = func() { close(done); stopTr(); stopAgents() }
	s.mu.Unlock()
	return nil
}

func (s *botPageStreamer) unfollow() {
	s.mu.Lock()
	stop := s.stopFollow
	s.stopFollow = nil
	s.mu.Unlock()
	if stop != nil {
		stop()
	}
	s.agents = nil
}

// flushBlocks sends the followed agent's new transcript blocks.
func (s *botPageStreamer) flushBlocks() error {
	if s.agent == "" {
		return nil
	}
	out, pos, ok, err := agentStreamBlocks(s.ctx, s.a.cfg.Now(), s.v, s.host, s.agent, s.cursor.agents[s.agent], s.floor)
	if err != nil || pos == nil {
		return err
	}
	clear(s.cursor.agents) // only the running agent's place is worth keeping
	s.cursor.agents[s.agent] = pos
	if !ok {
		return nil
	}
	return s.send("blocks", s.cursor.encode(), out)
}
