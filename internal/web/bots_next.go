package web

import (
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/fleet"
)

// The Bots app (README, Bots: Pages): one React page at /bots, /bots/{slug} and
// /bots/{slug}/pages/{name}. The server sends the same shell for each address, with the roster in
// it; the app (ts/bots_next.tsx) routes in the browser, stays live through GET /api/bots/stream and
// GET /api/bots/{id}/stream, reads the rest as SQL and writes through /api/bots.

//go:embed bots_next.html
var botsNextHTML string

//go:embed dist/bots_next.js
var botsNextJS []byte

//go:embed dist/bots_next.css
var botsNextCSS []byte

// parsed after the layout, whose themecolor it replaces
var botsNextTmpl = template.Must(template.Must(template.New("botsnext").Funcs(localFuncs).Parse(layoutHTML)).Parse(botsNextHTML))

var (
	botsNextScript = zippedAsset("bots_next.js", "text/javascript; charset=utf-8", botsNextJS)
	botsNextStyle  = zippedAsset("bots_next.css", "text/css; charset=utf-8", botsNextCSS)
)

// zippedAsset is asset for a large bundle: gzipped (once, when first asked for) to a browser that
// takes it.
func zippedAsset(name, contentType string, body []byte) http.HandlerFunc {
	plain := asset(name, contentType, body)
	hash := assetHash(name, body)
	etag := `"` + hash + `-gzip"`
	zipped := sync.OnceValue(func() []byte {
		var b bytes.Buffer
		zw, err := gzip.NewWriterLevel(&b, gzip.BestCompression)
		if err != nil {
			return nil
		}
		if _, err := zw.Write(body); err != nil {
			return nil
		}
		if err := zw.Close(); err != nil {
			return nil
		}
		return b.Bytes()
	})
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Encoding")
		if !acceptsGzip(r.Header.Get("Accept-Encoding")) || zipped() == nil {
			plain(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		if shellAsset(w, r, hash) {
			return
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(zipped()))
	}
}

// acceptsGzip reports whether an Accept-Encoding header names gzip and does not refuse it (q=0).
func acceptsGzip(header string) bool {
	for part := range strings.SplitSeq(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		// The weight name is case-insensitive and the decimal point can
		// have zero to three digits after it.
		q := strings.ToLower(strings.TrimSpace(params))
		return q != "q=0" && q != "q=0." && q != "q=0.0" && q != "q=0.00" && q != "q=0.000"
	}
	return false
}

// botRosterRow is one bot as the app's roster shows it.
type botRosterRow struct {
	ID              string     `json:"id"`
	Slug            string     `json:"slug"`
	Name            string     `json:"name"`
	Avatar          string     `json:"avatar"`      // its emoji, or its name's first letter
	Tone            int        `json:"tone"`        // its avatar's colour (botTones)
	AvatarShape     string     `json:"avatarShape"` // its character, chosen or from its slug (bot.Look)
	AvatarColor     string     `json:"avatarColor"`
	Role            string     `json:"role"`
	Status          string     `json:"status"` // active, paused or archived
	Archived        bool       `json:"archived"`
	Primary         bool       `json:"primary"`
	Label           string     `json:"label"` // botTurnLabel: Idle, Queued, Running, Paused or Archived
	Unread          int64      `json:"unread"`
	Preview         string     `json:"preview"` // its newest message as plain text
	LastMessageRole string     `json:"lastMessageRole"`
	LastMessageAt   *time.Time `json:"lastMessageAt" tstype:"string | null"`
	FromOwner       bool       `json:"fromOwner"` // whether the owner wrote its newest message
	Sender          string     `json:"sender"`    // else who did, by name
	GoalTitle       string     `json:"goalTitle"` // its live goal (active, auditing or needs_input)
	GoalStatus      string     `json:"goalStatus"`
	RunningGoals    []string   `json:"runningGoals"` // when several run, their titles, the oldest first
	OpenGoals       int64      `json:"openGoals"`
	// The goal that waits for the owner's answer (the last to ask), and how many do; nil when none.
	Waiting         *botWaitingGoal `json:"waiting" tstype:"BotWaitingGoal | null"`
	WaitingGoals    int64           `json:"waitingGoals"`
	Model           string          `json:"model"`
	ModelIsGroup    bool            `json:"modelIsGroup"`
	Host            string          `json:"host"`
	DefaultThreadID string          `json:"defaultThreadId"`
}

// botWaitingGoal is a goal that waits for the owner's answer, in its thread.
type botWaitingGoal struct {
	ID       string `json:"id"`
	ThreadID string `json:"threadId"`
	Title    string `json:"title"`
	Question string `json:"question"` // as plain text
}

// botRoster is "roster": every bot of the account, first and whenever any of them changes: the
// primary first, then by newest message, the archived last.
type botRoster struct {
	Bots []botRosterRow `json:"bots"`
}

// botStreamBeat is the roster stream's "ready" and "ping".
type botStreamBeat struct {
	At int64 `json:"at"` // the server's time, Unix milliseconds
}

func readBotRoster(ctx context.Context, p *pgxpool.Pool) (botRoster, error) {
	active, paused, archived, err := loadBotRoster(ctx, p)
	if err != nil {
		return botRoster{}, err
	}
	rows, err := p.Query(ctx, `SELECT bot_id::text, id::text FROM bot_threads WHERE is_default`)
	if err != nil {
		return botRoster{}, err
	}
	threads := map[string]string{}
	var botID, thread string
	if _, err := pgx.ForEachRow(rows, []any{&botID, &thread}, func() error {
		threads[botID] = thread
		return nil
	}); err != nil {
		return botRoster{}, err
	}
	out := botRoster{Bots: []botRosterRow{}}
	for _, group := range [][]botRow{active, paused, archived} {
		for _, b := range group {
			shape, color := b.Look()
			row := botRosterRow{
				ID: b.ID, Slug: b.Slug, Name: b.Name, Avatar: b.Avatar(), Tone: b.Tone(), AvatarShape: shape, AvatarColor: color, Role: b.Role, Status: b.Status,
				Archived: b.Archived(), Primary: b.Primary, Label: b.Label(), Unread: b.UnreadCount, Preview: b.PreviewText(),
				LastMessageRole: b.LastMessageRole, GoalTitle: b.ActiveGoalTitle, GoalStatus: b.ActiveGoalStatus, OpenGoals: b.OpenGoals,
				FromOwner: b.LastMessageFromOwner, Sender: b.LastMessageSender, WaitingGoals: b.WaitingGoals,
				Model: b.ModelLabel(), ModelIsGroup: b.GroupFirst(), Host: b.Host, DefaultThreadID: threads[b.ID],
			}
			row.RunningGoals = []string{}
			if len(b.RunningGoals) > 1 {
				row.RunningGoals = b.RunningGoals
			}
			if b.LastMessageAt != nil {
				at := b.LastMessageAt.UTC()
				row.LastMessageAt = &at
			}
			if b.WaitingGoalID != "" {
				row.Waiting = &botWaitingGoal{ID: b.WaitingGoalID, ThreadID: b.WaitingGoalThread, Title: b.WaitingGoalTitle, Question: botQuestionText(bot.InView(b.WaitingQuestion))}
			}
			out.Bots = append(out.Bots, row)
		}
	}
	return out, nil
}

// botRosterStream is GET /api/bots/stream: Server-Sent Events that keep the account's whole roster
// live, and what waits on the owner, read through its read-only role. It sends roster (botRoster) and
// needs (needsYou) first and whenever one changes, ready after the first, and ping at each keepalive interval, which a page can hear: one
// that stops hearing it (a phone back from sleep, a lost network) knows to connect again.
func (a *app) botRosterStream(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "streaming unsupported", http.StatusInternalServerError)
			return
		}
		ctx := r.Context()
		// Subscribe before the first read, so no change between a read and the wait is missed.
		wake, stop := a.changes.Subscribe(fleet.BotsTopic(v.acct.ID))
		defer stop()
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)

		var last botRoster
		refresh := func() error {
			next, err := readBotRoster(ctx, v.pool)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("bot roster stream: %v", err)
				}
				return err
			}
			if reflect.DeepEqual(next, last) {
				return nil
			}
			last = next
			return writeSSE(w, flusher, "roster", "", next)
		}
		var lastNeeds needsYou
		refreshNeeds := func() error {
			next, err := readNeedsYou(ctx, v.pool)
			if err == nil {
				next.GroupResults, err = a.groupResults(r, v)
			}
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("bot roster stream: needs you: %v", err)
				}
				return err
			}
			if reflect.DeepEqual(next, lastNeeds) {
				return nil
			}
			live, err := a.withReviewCards(r, v, next)
			if err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Printf("bot roster stream: needs you: %v", err)
				}
				return ctx.Err() // what was sent before stays, and the next look reads again
			}
			lastNeeds = next
			return writeSSE(w, flusher, "needs", "", live)
		}
		if refresh() != nil || refreshNeeds() != nil || writeSSE(w, flusher, "ready", "", botStreamBeat{At: a.cfg.Now().UnixMilli()}) != nil {
			return
		}
		interval := a.sseKeepalive
		if interval <= 0 {
			interval = defaultSSEInterval
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		look := time.NewTicker(needsYouEvery)
		defer look.Stop()
		looks := look.C
		if a.needsLooks != nil {
			looks = a.needsLooks(needsYouEvery)
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
				if refresh() != nil || refreshNeeds() != nil {
					return
				}
			case <-looks:
				if refreshNeeds() != nil {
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

// botsNextPreset is a botPreset as the app's New bot form offers it.
type botsNextPreset struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Template string `json:"template"`
	Emoji    string `json:"emoji"`
	Role     string `json:"role"`
}

// botsNextBoot is what the shell gives the app to start from, in its #bots-next-data script.
type botsNextBoot struct {
	Version   string           `json:"version"`
	Account   string           `json:"account,omitempty"` // signed-in account id, to scope the offline cache
	Roster    botRoster        `json:"roster"`
	Needs     needsYou         `json:"needs"`
	Presets   []botsNextPreset `json:"presets"`
	Dictation string           `json:"dictation"`           // where dictation gets its token; "" when it is off
	PingMs    int64            `json:"pingMs"`              // how often the roster stream sends ping
	Outliner  string           `json:"outliner,omitempty"`  // the only origin whose proposal cards a chat may frame; none: no cards
	PDWReview string           `json:"pdwReview,omitempty"` // PDW's origin, when this account reviews its requests in the chat (pdw_review.go)
}

// botsNextMoved is /bots-next and everything under it, where the app was before it became /bots: it
// goes to the same address there, its query kept (the browser keeps what follows #). Not a permanent
// redirect: a browser would remember that even were the address used again.
func botsNextMoved(w http.ResponseWriter, r *http.Request) {
	to := "/bots" + strings.TrimPrefix(r.URL.EscapedPath(), "/bots-next")
	if r.URL.RawQuery != "" {
		to += "?" + r.URL.RawQuery
	}
	http.Redirect(w, r, to, http.StatusFound)
}

// botsNextPage is GET /bots, /bots/{slug} (?thread=) and /bots/{slug}/pages/{name}: the app's
// shell. A living page's address also carries that page, rendered here, which is where the app
// takes every page's HTML from; and /bots?about=1 carries About you.
func (a *app) botsNextPage(v viewer) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		fail := func(err error) { http.Error(w, err.Error(), http.StatusInternalServerError) }
		data := map[string]any{"Title": "Bots", "Dictation": dictationPath(a.cfg)}
		if ref := r.PathValue("slug"); ref != "" {
			botID, name, ok, err := findBot(ctx, v.pool, ref)
			if err != nil {
				fail(err)
				return
			}
			if !ok {
				http.NotFound(w, r)
				return
			}
			data["Title"] = name
			if thread := r.URL.Query().Get("thread"); thread != "" {
				_, ok, err := resolveBotThread(ctx, v, botID, thread)
				if err != nil {
					fail(err)
					return
				}
				if !ok {
					http.NotFound(w, r)
					return
				}
			}
			if name := r.PathValue("name"); name != "" {
				f, ok, err := readLivingPage(ctx, v.pool, botID, name)
				if err != nil {
					fail(err)
					return
				}
				if !ok {
					http.NotFound(w, r)
					return
				}
				data["Title"], data["BotID"], data["Name"], data["File"] = name, botID, name, f
				data["UpdatedAt"] = f.UpdatedAt.UTC().Format(time.RFC3339)
			}
		}
		if r.URL.Path == "/bots" && r.URL.Query().Get("about") == "1" {
			var about botFileRow
			if err := v.pool.QueryRow(ctx, `SELECT coalesce((SELECT content FROM bot_owner_rules), '')`).Scan(&about.Content); err != nil {
				fail(err)
				return
			}
			data["Title"], data["About"] = "About you", about
		}
		roster, needs, err := readBotsHome(ctx, v.pool)
		if err != nil {
			fail(err)
			return
		}
		boot := botsNextBoot{Version: a.cfg.Version, Account: strconv.FormatInt(v.acct.ID, 10), Roster: roster, Needs: needs, Dictation: dictationPath(a.cfg), PingMs: defaultSSEInterval.Milliseconds(), Outliner: a.cfg.OutlinerURL, PDWReview: a.pdwReviewFor(v.acct)}
		if a.sseKeepalive > 0 {
			boot.PingMs = a.sseKeepalive.Milliseconds()
		}
		for _, p := range botPresets {
			boot.Presets = append(boot.Presets, botsNextPreset(p))
		}
		b, err := json.Marshal(boot) // escapes <, > and &, so nothing in it can end its script element
		if err != nil {
			fail(err)
			return
		}
		data["Outliner"], data["Policy"] = a.cfg.OutlinerURL, strictMetaPolicy(a.cfg)
		data["Boot"] = template.JS(b) //nolint:gosec // json.Marshal output, inert in a type="application/json" script
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := botsNextTmpl.ExecuteTemplate(w, "botsnext", data); err != nil {
			fail(fmt.Errorf("bots: %w", err))
		}
	}
}

// readLivingPage is the bot's living page name (pages/<name>.md); ok is false when it has none.
func readLivingPage(ctx context.Context, p *pgxpool.Pool, botID, name string) (f botFileRow, ok bool, err error) {
	if !botPageNameRe.MatchString(name) {
		return f, false, nil
	}
	err = p.QueryRow(ctx, `SELECT path, origin_class, updated_by, content, revision, updated_at FROM bot_files
		WHERE bot_id = $1 AND path = $2`, botID, "pages/"+name+".md").
		Scan(&f.Path, &f.Origin, &f.UpdatedBy, &f.Content, &f.Revision, &f.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, false, nil
	}
	return f, err == nil, err
}
