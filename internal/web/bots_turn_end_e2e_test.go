package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
)

// lateReports is a way to the server at url on which each of the host's reports takes delay, as when the
// server or the host is overloaded, while its transcripts and its commands' results pass at once.
func lateReports(t *testing.T, url string, delay time.Duration) string {
	t.Helper()
	var held sync.WaitGroup
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		up, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http")+r.URL.Path,
			&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": r.Header["Authorization"]}})
		if err != nil {
			code := http.StatusBadGateway
			if resp != nil {
				code = resp.StatusCode
			}
			w.WriteHeader(code)
			return
		}
		defer up.CloseNow()
		down, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer down.CloseNow()
		up.SetReadLimit(hostclient.MaxFrame)
		down.SetReadLimit(hostclient.MaxFrame)
		held.Go(func() {
			defer cancel()
			for {
				f, err := hostclient.ReadFrame(ctx, up)
				if err != nil || hostclient.WriteFrame(ctx, down, f) != nil {
					return
				}
			}
		})
		for {
			f, err := hostclient.ReadFrame(ctx, down)
			if err != nil {
				return
			}
			if f.Type != hostclient.ReportFrame {
				if hostclient.WriteFrame(ctx, up, f) != nil {
					return
				}
				continue
			}
			held.Go(func() {
				select {
				case <-ctx.Done():
				case <-time.After(delay):
					_ = hostclient.WriteFrame(ctx, up, f)
				}
			})
		}
	}))
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close(); held.Wait() })
	return srv.URL
}

// The real engine and host client, with every report of the host late while its transcripts pass: each turn
// ends once, after its agent's end, with all its agent had to say. Three bots, one on each agent CLI,
// work at once. BOT_TURN_END_REPORT_DELAY=15s runs it with that delay, and more kinds of turn.
func TestTurnsEndWithTheirWholeAnswerWhileReportsAreLate(t *testing.T) {
	t.Parallel()
	delay, interval, long := 500*time.Millisecond, 250*time.Millisecond, false
	if s := os.Getenv("BOT_TURN_END_REPORT_DELAY"); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			t.Fatal(err)
		}
		delay, interval, long = d, time.Second, true
	}
	r := newLaneRigVia(t, func(url string) string { return lateReports(t, url, delay) }, interval)

	const whole = "You have two meetings on Tuesday, and the afternoon is free."
	const progress, half = "Checking the calendar first.", "You have two meetings on Tue"
	say := func(agent, text string) { r.daemon.Write(agent, paseotest.Message("assistant_message", text)) }
	use := func(agent string) { r.daemon.Write(agent, paseotest.ToolCall("shell", "completed")) }
	type turn struct {
		name, want string
		only       bool // only in the long run
		work       func(id, agent string)
	}
	turns := []turn{
		{name: "A: new agent, progress line, more work", want: whole, work: func(id, agent string) {
			say(agent, progress)
			for range 3 {
				use(agent)
			}
			time.Sleep(delay * 5 / 2)
			say(agent, whole)
		}},
		{name: "B: warm agent, half a message for long", want: whole, work: func(id, agent string) {
			say(agent, half)
			time.Sleep(delay * 3 / 2)
			r.daemon.Rewrite(agent, paseotest.Message("assistant_message", whole))
		}},
		{name: "C: warm agent, early bot reply, tool calls, second reply", want: "On it, I will check. // " + whole, work: func(id, agent string) {
			reply := func(text string) {
				if code, out := r.cli(r.env(id), "reply", "--text", text); code != 0 {
					t.Errorf("reply %q: exit %d: %s", text, code, out)
				}
			}
			reply("On it, I will check.")
			for range 3 {
				use(agent)
				time.Sleep(delay / 2)
			}
			reply(whole)
			say(agent, bot.NoReply)
		}},
		{name: "warm agent, quick answer", want: whole, only: true, work: func(id, agent string) { say(agent, whole) }},
		{name: "warm agent, ends on a tool call", want: whole, only: true, work: func(id, agent string) {
			say(agent, whole)
			use(agent)
		}},
	}

	var all sync.WaitGroup
	for _, p := range []struct{ provider, model string }{{"claude", "claude-opus-5-5"}, {"antigravity", "example-agy"}, {"codex", "example-codex"}} {
		var b bot.Bot
		r.post("/api/bots", `{"slug":"on-`+p.provider+`","name":"On `+p.provider+`","provider":"`+p.provider+`","model":"`+p.model+`","bgProvider":"`+p.provider+`","bgModel":"`+p.model+`","host":"host-1"}`, &b)
		all.Go(func() {
			for _, x := range turns {
				if x.only && !long {
					continue
				}
				var m bot.Message
				rec := call(t, r.h, http.MethodPost, "/api/bots/on-"+p.provider+"/messages", `{"text":"What is on this week?"}`, sameOriginFetch)
				if rec.Code >= 300 {
					t.Errorf("message = %d %s", rec.Code, rec.Body)
					return
				}
				decodeBotBody(t, rec.Body.Bytes(), &m)
				read := func(sql string) (s string) {
					if err := r.d.Owner.QueryRow(t.Context(), `SELECT coalesce((`+sql+`)::text, '')`, m.TurnID).Scan(&s); err != nil {
						t.Errorf("%s: %v", sql, err)
					}
					return s
				}
				until := func(what string, d time.Duration, ok func() bool) bool {
					for end := time.Now().Add(d); !ok(); time.Sleep(20 * time.Millisecond) {
						if time.Now().After(end) || t.Context().Err() != nil {
							t.Errorf("%s, %s: timed out waiting for %s", p.provider, x.name, what)
							return false
						}
					}
					return true
				}
				var agent string
				if !until("its agent", 6*delay+30*time.Second, func() bool {
					agent = read(`SELECT agent_id FROM bot_turns WHERE id = $1 AND status = 'running'`)
					return agent != "" && r.daemon.AgentStatus(agent) == "running"
				}) {
					return
				}
				x.work(m.TurnID, agent)
				early := read(`SELECT status FROM bot_turns WHERE id = $1`)
				idle := time.Now()
				r.daemon.MoveAgent(agent, "idle")
				until("its end", 3*delay+45*time.Second, func() bool {
					return read(`SELECT status FROM bot_turns WHERE id = $1 AND status IN ('succeeded', 'failed')`) != ""
				})
				took := time.Since(idle)
				time.Sleep(time.Second) // anything it would still post
				n := read(`SELECT count(*) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`)
				got := read(`SELECT string_agg(body, ' // ' ORDER BY id) FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`)
				status := read(`SELECT status FROM bot_turns WHERE id = $1`)
				t.Logf("| %s | %s | %s | %s | %.1f s | %s | %t |", p.provider, x.name, early, status, took.Seconds(), n, got == x.want)
				if early != "running" || status != "succeeded" || n != strconv.Itoa(1+strings.Count(x.want, " // ")) || got != x.want {
					t.Errorf("%s, %s: %s when its agent ended, then %s with %q, want it open, then %q", p.provider, x.name, early, status, got, x.want)
				}
			}
		})
	}
	all.Wait()
}
