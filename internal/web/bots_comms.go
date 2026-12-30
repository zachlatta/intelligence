package web

import (
	"context"
	"errors"
	"log"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/accounts"
	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// Channels (README, Bots: Channels): its routes, page and live stream. The owner writes signed in,
// under /api/comms; a bot, in its turn, under /api/bot-turns/{id}/comms, where the server takes the
// bot from the turn. What either reads is the comms tables and views (internal/bot/comms.go).

func (a *app) commsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/comms/stream", a.panelStream(a.commsStream))
	mux.HandleFunc("PUT /api/comms/settings", a.write(a.botOwner(a.commsSettings)))
	mux.HandleFunc("POST /api/comms/channels", a.write(a.botOwner(a.commsCreateChannel)))
	mux.HandleFunc("POST /api/comms/topics", a.write(a.botOwner(a.commsOwnerPost)))
	mux.HandleFunc("POST /api/comms/topics/{topic}/messages", a.write(a.botOwner(a.commsOwnerPost)))
	mux.HandleFunc("POST /api/comms/topics/{topic}/resolve", a.write(a.botOwner(a.commsResolve)))
	mux.HandleFunc("POST /api/comms/topics/{topic}/reopen", a.write(a.botOwner(a.commsReopen)))
	mux.HandleFunc("POST /api/comms/topics/{topic}/read", a.write(a.botOwner(a.commsMarkRead)))
	mux.HandleFunc("POST /api/comms/messages/{message}/reactions", a.write(a.botOwner(a.commsReact)))
	// a turn's host, as every /api/bot-turns route; POST for the reads too, as an agent socket has only that
	mux.HandleFunc("POST /api/bot-turns/{id}/comms/{op}", a.hostWrite(a.botTurnBound(a.botTurnComms)))
	mux.HandleFunc("GET /api/bot-turns/{id}/peer-page", a.hostRead(a.botTurnBound(a.botTurnPeerPage)))
	mux.HandleFunc("POST /api/bot-turns/{id}/peer-page", a.hostWrite(a.botTurnBound(a.botTurnPeerPage)))
}

// commsPostRequest is POST /api/comms/topics {"channel", "topic" (its title), "text"} and POST
// /api/comms/topics/{topic}/messages {"text"}.
type commsPostRequest struct {
	Channel string    `json:"channel,omitempty"`
	Topic   string    `json:"topic,omitempty"`
	Text    string    `json:"text"`
	Refs    []bot.Ref `json:"refs,omitempty"`
	Owner   string    `json:"owner,omitempty"` // the slug of the bot that is to carry the topic
}

// commsPosted is their answer: the topic, and what became of each bot it was to wake.
type commsPosted struct {
	Topic     bot.Topic  `json:"topic"`
	MessageID int64      `json:"messageId"`
	Wakes     []bot.Wake `json:"wakes"`
	Notice    string     `json:"notice"`
	Unknown   []string   `json:"unknown"`
}

type commsRef struct {
	Kind     string `json:"kind"`
	ID       string `json:"id"`
	Bot      string `json:"bot"`
	Path     string `json:"path"`
	Verified bool   `json:"verified"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Link     string `json:"link"`
	Approved bool   `json:"approved,omitempty"` // an owner_message that an agent wrote and the owner approved
}

// commsMessage is bot.TopicMessage with the MCP App cards of its turn, on the turn's last message.
type commsMessage struct {
	ID        int64           `json:"id"`
	Sender    string          `json:"sender"` // owner, bot or system
	Bot       string          `json:"bot"`
	TurnID    string          `json:"turnId"`
	Body      string          `json:"body"`
	HTML      string          `json:"html"` // body, rendered
	Mentions  []string        `json:"mentions"`
	Silent    []string        `json:"silent"`
	Refs      []commsRef      `json:"refs"`
	Reactions []bot.Reaction  `json:"reactions"`
	Cards     []botStreamCard `json:"cards"`
	CreatedAt time.Time       `json:"createdAt" tstype:"string"`
	// Proposed is set on an owner's message that an agent wrote and the owner approved.
	Proposed *bot.MessageProposal `json:"proposed,omitempty"`
}

// commsOverview is the stream's "overview": the account's channels and topics, newest first, first
// and whenever any changes.
type commsOverview struct {
	Paused   bool          `json:"paused"`  // bots' posts wake no bot
	Enabled  []string      `json:"enabled"` // slugs of the bots that topics may wake
	Channels []bot.Channel `json:"channels"`
	Topics   []bot.Topic   `json:"topics"`
}

// commsThread is the stream's "topic": the topic it was opened for, whole, first and whenever it
// changes.
type commsThread struct {
	Topic    bot.Topic      `json:"topic"`
	Messages []commsMessage `json:"messages"`
	Earlier  int64          `json:"earlier"`
	// Questions are those that wait on the owner, whole, oldest first.
	Questions []commsMessage `json:"questions"`
}

func readCommsOverview(ctx context.Context, v viewer) (commsOverview, error) {
	var out commsOverview
	var err error
	if out.Paused, err = bot.CommsPaused(ctx, v.pool, v.acct.ID); err != nil {
		return out, err
	}
	rows, err := v.pool.Query(ctx, `SELECT slug FROM bots WHERE comms_wakes_enabled AND deleted_at IS NULL ORDER BY slug`)
	if err != nil {
		return out, err
	}
	if out.Enabled, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return out, err
	}
	if out.Channels, err = bot.ReadChannels(ctx, v.pool, v.acct.ID); err != nil {
		return out, err
	}
	out.Topics, err = bot.ReadTopics(ctx, v.pool, v.acct.ID, "", "all")
	return out, err
}

// commsMessageOf is m as the page shows it, without cards.
func commsMessageOf(m bot.TopicMessage) commsMessage {
	row := commsMessage{ID: m.ID, Sender: m.Sender, Bot: m.Bot, TurnID: m.TurnID, Body: m.Body, HTML: string(localMarkdown(m.Body)), Mentions: m.Mentions, Silent: m.Silent,
		Refs: []commsRef{}, Reactions: m.Reactions, Cards: []botStreamCard{}, CreatedAt: m.CreatedAt, Proposed: m.Proposed}
	for _, c := range m.Refs {
		row.Refs = append(row.Refs, commsRef{Kind: c.Kind, ID: c.ID, Bot: c.Bot, Path: c.Path, Verified: c.Verified, Title: c.Title, Body: c.Body, Link: c.Link, Approved: c.Approved})
	}
	return row
}

func (a *app) readCommsThread(ctx context.Context, r *http.Request, v viewer, topic string) (commsThread, error) {
	t, err := bot.ReadTopic(ctx, v.pool, v.acct.ID, topic, 0)
	if err != nil {
		return commsThread{}, err
	}
	out := commsThread{Topic: t.Topic, Messages: make([]commsMessage, 0, len(t.Messages)), Earlier: t.Earlier, Questions: make([]commsMessage, 0, len(t.Questions))}
	for _, m := range t.Questions {
		out.Questions = append(out.Questions, commsMessageOf(m))
	}
	last := map[string]int{} // each turn's last message
	for i, m := range t.Messages {
		out.Messages = append(out.Messages, commsMessageOf(m))
		if m.Sender == bot.SenderBot && m.TurnID != "" {
			last[m.TurnID] = i
		}
	}
	turns := make([]string, 0, len(last))
	for id := range last {
		turns = append(turns, id)
	}
	cards, err := a.hydrateTopicCards(ctx, r, v, topic, turns)
	for id, list := range cards {
		out.Messages[last[id]].Cards = oneCardPerPDWRequest(list)
	}
	if origin := a.pdwReviewFor(v.acct); origin != "" {
		shown := map[int64]bool{}
		for _, list := range [][]commsMessage{out.Messages, out.Questions} { // a question can be older than the messages shown
			for i, m := range list {
				if m.Sender == bot.SenderBot && !shown[m.ID] {
					list[i].Cards = withPDWLinks(m.Cards, "t"+strconv.FormatInt(m.ID, 10), m.Body, origin)
				}
				shown[m.ID] = true
			}
		}
	}
	return out, err
}

// hydrateTopicCards is hydrateBotMessageCards for the turns of a topic, by turn: what they invoked
// hangs on no message of a chat.
func (a *app) hydrateTopicCards(ctx context.Context, r *http.Request, v viewer, topic string, turns []string) (map[string][]botStreamCard, error) {
	out := map[string][]botStreamCard{}
	if len(turns) == 0 {
		return out, nil
	}
	rows, err := v.pool.Query(ctx, `SELECT c.id::text, c.turn_id::text, c.server, c.resource_uri, c.tool_name, c.tool_result
		FROM bot_mcp_app_invocations c JOIN bot_turns t ON t.id = c.turn_id
		WHERE c.turn_id = ANY($1::uuid[]) AND c.message_id IS NULL AND t.kind = 'comms' AND t.topic_id = $2::uuid ORDER BY c.created_at, c.id`, turns, topic)
	if err != nil {
		return nil, err
	}
	type invocation struct {
		id, turn, server, uri, tool string
		result                      []byte
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (invocation, error) {
		var x invocation
		return x, r.Scan(&x.id, &x.turn, &x.server, &x.uri, &x.tool, &x.result)
	})
	if err != nil {
		return nil, err
	}
	for _, x := range list {
		c, ok, err := a.hydrateOneMCPApp(r, v.acct, x.id, x.server, x.uri, x.tool, x.result)
		if err != nil {
			return nil, err
		}
		if ok {
			out[x.turn] = append(out[x.turn], c)
		}
	}
	return out, nil
}

// sameThread: whether a and b show the same. Their cards' links are minted afresh at each read, so
// only which cards there are counts.
func sameThread(a, b commsThread) bool {
	bare := func(t commsThread) commsThread {
		t.Messages = slices.Clone(t.Messages)
		for i := range t.Messages {
			cards := slices.Clone(t.Messages[i].Cards)
			for j := range cards {
				cards[j].StructuredContent = nil
				cards[j].Meta = nil
			}
			t.Messages[i].Cards = cards
		}
		return t
	}
	return reflect.DeepEqual(bare(a), bare(b))
}

// commsStream is GET /api/comms/stream (?topic=<id>): Server-Sent Events that keep the Channels page
// live, read through the account's read-only role: overview, and topic for the one that is open, each
// first and whenever it changes; ready after the first; ping at each keepalive interval. The account's
// first look at Channels makes its default channels.
func (a *app) commsStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()
		// here, not in commsPage: the Bots app comes to Channels without loading a page
		if err := a.bots.EnsureComms(ctx, v.acct.ID); err != nil {
			botAnswer(w, err)
			return
		}
		// Subscribe before the first read, so no change between a read and the wait is missed.
		wake, stop := a.changes.Subscribe(fleet.BotsTopic(v.acct.ID))
		defer stop()
		topic := r.URL.Query().Get("topic")
		var thread commsThread
		if topic != "" {
			var err error
			if thread, err = a.readCommsThread(ctx, r, v, topic); err != nil {
				botAnswer(w, err)
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		fail := func(err error) error {
			if !errors.Is(err, context.Canceled) {
				log.Printf("channels stream: %v", err)
			}
			return err
		}
		var last commsOverview
		overview := func() error {
			next, err := readCommsOverview(ctx, v)
			if err != nil {
				return fail(err)
			}
			if reflect.DeepEqual(next, last) {
				return nil
			}
			last = next
			return writeSSE(w, flusher, "overview", "", next)
		}
		refresh := func() error {
			if err := overview(); err != nil || topic == "" {
				return err
			}
			next, err := a.readCommsThread(ctx, r, v, topic)
			if err != nil {
				return fail(err)
			}
			if sameThread(next, thread) {
				return nil
			}
			thread = next
			return writeSSE(w, flusher, "topic", "", next)
		}
		if overview() != nil || topic != "" && writeSSE(w, flusher, "topic", "", thread) != nil ||
			writeSSE(w, flusher, "ready", "", botStreamBeat{At: a.cfg.Now().UnixMilli()}) != nil {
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
			case <-wake:
				if refresh() != nil {
					return
				}
			case <-ticker.C:
				// a missed wake costs at most an interval
				if refresh() != nil || writeSSE(w, flusher, "ping", "", botStreamBeat{At: a.cfg.Now().UnixMilli()}) != nil {
					return
				}
			}
		}
	}
}

// commsPage is GET /bots/channels, /bots/channels/{channel} and /bots/channels/{channel}/{topic}:
// the Bots app's shell, at a channel and topic there are.
func (a *app) commsPage(v viewer) http.HandlerFunc {
	shell := a.botsNextPage(v)
	return func(w http.ResponseWriter, r *http.Request) {
		if slug := r.PathValue("slug"); slug != "" && slug != "channels" {
			http.NotFound(w, r)
			return
		}
		channel, topic := r.PathValue("channel"), r.PathValue("topic")
		var there bool
		if err := v.pool.QueryRow(r.Context(), `SELECT ($1 = '' OR EXISTS (SELECT 1 FROM comms_channels WHERE slug = $1))
			AND ($2 = '' OR EXISTS (SELECT 1 FROM comms_topic_status WHERE channel_slug = $1 AND id::text = $2))`, channel, topic).Scan(&there); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !there {
			http.NotFound(w, r)
			return
		}
		r.SetPathValue("slug", "")
		shell(w, r)
	}
}

// commsSettings: PUT /api/comms/settings {"paused"}: 200 {"paused"}: whether bots' posts wake bots.
func (a *app) commsSettings(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Paused *bool `json:"paused"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		if req.Paused == nil {
			workflowMessage(w, http.StatusBadRequest, "paused is true or false")
			return
		}
		if err := a.bots.SetCommsPaused(r.Context(), account, actor, *req.Paused); err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, req)
	}
}

// commsCreateChannel: POST /api/comms/channels {"name", "slug"?, "description"?}: 201 the channel.
func (a *app) commsCreateChannel(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name        string `json:"name"`
			Slug        string `json:"slug"`
			Description string `json:"description"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		c, err := a.bots.CreateChannel(r.Context(), account, actor, req.Slug, req.Name, req.Description)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusCreated, c)
	}
}

// commsOwnerPost: POST /api/comms/topics and POST /api/comms/topics/{topic}/messages
// (commsPostRequest): 201 commsPosted.
func (a *app) commsOwnerPost(account int64, actor bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req commsPostRequest
		if !decodeBot(w, r, &req) {
			return
		}
		if id := r.PathValue("topic"); id != "" {
			if !uuidPattern.MatchString(id) {
				botAnswer(w, bot.ErrNotFound)
				return
			}
			req.Topic = id
		}
		p, err := a.bots.PostTopic(r.Context(), account, actor, bot.CommsPost{Channel: req.Channel, Topic: req.Topic, Text: req.Text, Refs: req.Refs, Owner: req.Owner})
		if err != nil {
			botAnswer(w, err)
			return
		}
		a.botEngine.Kick()
		out := commsPosted{Topic: p.Topic, MessageID: p.Message.ID, Wakes: p.Wakes, Notice: p.Notice, Unknown: p.Unknown}
		if out.Unknown == nil {
			out.Unknown = []string{}
		}
		botJSON(w, http.StatusCreated, out)
	}
}

// commsResolve: POST /api/comms/topics/{topic}/resolve {"decision"?}: 200 the topic.
func (a *app) commsResolve(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Decision string `json:"decision"`
		}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.ResolveTopic(r.Context(), account, r.PathValue("topic"), req.Decision)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, t)
	}
}

// commsReopen: POST /api/comms/topics/{topic}/reopen {}: 200 the topic.
func (a *app) commsReopen(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct{}
		if !decodeBot(w, r, &req) {
			return
		}
		t, err := a.bots.ReopenTopic(r.Context(), account, r.PathValue("topic"))
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, t)
	}
}

// commsMarkRead: POST /api/comms/topics/{topic}/read {"lastReadMessageId"?}: 200 {"read": true}. 0
// marks up to its newest message.
func (a *app) commsMarkRead(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req botReadRequest
		if !decodeBot(w, r, &req) {
			return
		}
		if err := a.bots.MarkTopicRead(r.Context(), account, r.PathValue("topic"), req.LastReadMessageID); err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]bool{"read": true})
	}
}

// commsReactRequest is a reaction: POST /api/comms/messages/{message}/reactions, and a turn's react,
// which names the message too.
type commsReactRequest struct {
	Message int64  `json:"message"`
	Emoji   string `json:"emoji"`
	Remove  bool   `json:"remove"`
}

// commsReact: POST /api/comms/messages/{message}/reactions {"emoji", "remove"?}: 200 {"reacted"}.
func (a *app) commsReact(account int64, _ bot.Actor) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req commsReactRequest
		if !decodeBot(w, r, &req) {
			return
		}
		id, err := strconv.ParseInt(r.PathValue("message"), 10, 64)
		if err != nil {
			botAnswer(w, bot.ErrNotFound)
			return
		}
		if err := a.bots.React(r.Context(), account, id, req.Emoji, req.Remove); err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, map[string]bool{"reacted": !req.Remove})
	}
}

// botTurnComms: POST /api/bot-turns/{id}/comms/{op}, for the bot whose turn it is: channels {},
// topics {"channel"?, "status"?}, read {"topic"}, post (bot.CommsPost; 201 bot.CommsPosted, with
// what became of each wake), react {"message", "emoji", "remove"?}, resolve {"topic", "decision"?},
// withdraw {"topic", "why", "question"?}, settle {"topic", "ref", "question"?} and, for the primary bot, turns {"topic"}.
func (a *app) botTurnComms(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, turn := r.Context(), r.PathValue("id")
		code := http.StatusOK
		var out any
		var err error
		switch r.PathValue("op") {
		case "channels":
			var req struct{}
			if !decodeBot(w, r, &req) {
				return
			}
			var list []bot.Channel
			list, err = a.bots.HostChannels(ctx, acct.ID, host, turn)
			out = map[string]any{"channels": list}
		case "topics":
			var req struct {
				Channel string `json:"channel"`
				Status  string `json:"status"`
			}
			if !decodeBot(w, r, &req) {
				return
			}
			var list []bot.Topic
			list, err = a.bots.HostTopics(ctx, acct.ID, host, turn, req.Channel, req.Status)
			out = map[string]any{"topics": list}
		case "read":
			var req struct {
				Topic string `json:"topic"`
			}
			if !decodeBot(w, r, &req) {
				return
			}
			var v bot.TopicView
			v, err = a.bots.HostTopic(ctx, acct.ID, host, turn, req.Topic)
			out = struct {
				Rule string `json:"rule"`
				bot.TopicView
			}{bot.CommsRule, v}
		case "post":
			var req bot.CommsPost
			if !decodeBot(w, r, &req) {
				return
			}
			out, err = a.bots.HostPostTopic(ctx, acct.ID, host, turn, req)
			code = http.StatusCreated
			if err == nil {
				a.botEngine.Kick()
			}
		case "react":
			var req commsReactRequest
			if !decodeBot(w, r, &req) {
				return
			}
			err = a.bots.HostReact(ctx, acct.ID, host, turn, req.Message, req.Emoji, req.Remove)
			out = map[string]bool{"reacted": !req.Remove}
		case "resolve":
			var req struct {
				Topic    string `json:"topic"`
				Decision string `json:"decision"`
			}
			if !decodeBot(w, r, &req) {
				return
			}
			out, err = a.bots.HostResolveTopic(ctx, acct.ID, host, turn, req.Topic, req.Decision)
		case "withdraw":
			var req struct {
				Topic    string `json:"topic"`
				Why      string `json:"why"`
				Question int64  `json:"question"`
			}
			if !decodeBot(w, r, &req) {
				return
			}
			out, err = a.bots.HostWithdrawQuestion(ctx, acct.ID, host, turn, req.Topic, req.Why, req.Question)
		case "settle":
			var req struct {
				Topic    string  `json:"topic"`
				Ref      bot.Ref `json:"ref"`
				Question int64   `json:"question"`
			}
			if !decodeBot(w, r, &req) {
				return
			}
			out, err = a.bots.HostSettleQuestion(ctx, acct.ID, host, turn, req.Topic, req.Ref, req.Question)
		case "turns":
			var req struct {
				Topic string `json:"topic"`
			}
			if !decodeBot(w, r, &req) {
				return
			}
			out, err = a.bots.HostMoreTurns(ctx, acct.ID, host, turn, req.Topic)
		default:
			http.NotFound(w, r)
			return
		}
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, code, out)
	}
}

// botTurnPeerPage: GET /api/bot-turns/{id}/peer-page?bot=<slug>&path=pages/<name>.md, or POST with
// {"bot", "path"}: 200 that page of another bot of the account (bot.PeerPage).
func (a *app) botTurnPeerPage(acct accounts.Account, host string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		req := struct {
			Bot  string `json:"bot"`
			Path string `json:"path"`
		}{r.URL.Query().Get("bot"), r.URL.Query().Get("path")}
		if r.Method == http.MethodPost && !decodeBot(w, r, &req) {
			return
		}
		p, err := a.bots.HostPeerPage(r.Context(), acct.ID, host, r.PathValue("id"), req.Bot, req.Path)
		if err != nil {
			botAnswer(w, err)
			return
		}
		botJSON(w, http.StatusOK, p)
	}
}
