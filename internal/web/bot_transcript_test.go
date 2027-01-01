package web

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/redact"
	"github.com/zachlatta/intelligence/internal/runner"
)

func (g *v2Rig) transcriptBot() {
	t := g.t
	t.Helper()
	g.h.srv.botEngine.Settle = time.Millisecond
	allowBotTurns(t, g.d, "host-a")
	needsExec(t, g.d, "UPDATE hosts SET features = array_append(features, 'bot_sessions') WHERE name='host-a'")
	if r := call(t, g.h, http.MethodPost, "/api/bots", `{"slug":"orchard","name":"Orchard","provider":"claude","model":"claude-opus-5-5","runtime":"container"}`, sameOriginFetch); r.Code != 201 {
		t.Fatal(r.Body)
	}
}

func (g *v2Rig) askOrchard(text string) (string, string) {
	t := g.t
	t.Helper()
	r := call(t, g.h, http.MethodPost, "/api/bots/orchard/messages", `{"text":"`+text+`"}`, sameOriginFetch)
	if r.Code != 201 {
		t.Fatal(r.Body)
	}
	var msg bot.Message
	decodeBotBody(t, r.Body.Bytes(), &msg)
	g.botDeliver()
	state, _, agent := g.botTurnRow(msg.TurnID)
	if state != bot.TurnRunning || agent == "" {
		t.Fatalf("start: %s, %q, %s", state, agent, needsValue[string](t, g.d, "SELECT error FROM bot_turns WHERE id=$1", msg.TurnID))
	}
	return msg.TurnID, agent
}

func TestContainerTranscriptEnds(t *testing.T) {
	t.Parallel()
	for _, end := range []string{"error", "cancel", "limit", "idle", "unreachable"} {
		t.Run(end, func(t *testing.T) {
			var attempts atomic.Int32
			g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
				base := c.Client.Transport
				c.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
					if strings.HasSuffix(r.URL.Path, "/transcript") {
						attempts.Add(1)
						if end == "unreachable" {
							select {
							case <-r.Context().Done():
								return nil, r.Context().Err()
							case <-time.After(5 * time.Second):
								return nil, errors.New("offline")
							}
						}
					}
					return base.RoundTrip(r)
				})}
			})
			g.w.BotContainerPoll = 30 * time.Millisecond
			g.transcriptBot()
			turn, agent := g.askOrchard("Inspect the trees.")
			secret, pair := "ghp_"+strings.Repeat("Q", 36), strings.Repeat("QX7Z", 3) // made up
			tool := paseotest.ToolCall("Bash", "completed")
			tool["detail"] = map[string]string{"type": "shell", "command": "ls", "output": "apple " + secret + " t3code://pair?token=" + pair + "&label=desk"}
			entries := []map[string]any{paseotest.Entry(1, 1, paseotest.Message("user_message", "Inspect the trees.")), paseotest.Entry(2, 2, tool), paseotest.Entry(3, 3, paseotest.Message("assistant_message", "Three trees."))}
			if end == "cancel" || end == "limit" {
				g.daemon.SetAgents(paseotest.Agent(agent, "wks", "running"))
				g.daemon.SetTimeline(agent, "epoch", entries[:2]...)
				for deadline := time.Now().Add(2 * time.Second); ; {
					if tr, err := g.reg.Transcript(t.Context(), "host-a", agent, 0); err == nil && len(tr.Entries) == 2 {
						break
					}
					if time.Now().After(deadline) {
						t.Fatal("no live work")
					}
					time.Sleep(10 * time.Millisecond)
				}
				g.botDeliver()
				if st, _, _ := g.botTurnRow(turn); st != bot.TurnRunning {
					t.Fatalf("reconciler ended a running turn: %s", st)
				}
			}
			g.daemon.SetTimeline(agent, "epoch", entries...)
			if end == "cancel" || end == "limit" {
				g.daemon.SetAgents(paseotest.Agent(agent, "wks", "running"))
				if end == "cancel" {
					if r := call(t, g.h, http.MethodPost, "/api/bots/orchard/turns/"+turn+"/cancel", `{}`, sameOriginFetch); r.Code != 200 {
						t.Fatal(r.Body)
					}
				} else {
					needsExec(t, g.d, "UPDATE bot_turns SET running_at=now()-interval '3 hours' WHERE id=$1", turn)
				}
			} else {
				status, want := "idle", bot.TurnSucceeded
				if end == "error" {
					status, want = "error", bot.TurnFailed
				}
				start := time.Now()
				g.daemon.SetAgents(paseotest.Agent(agent, "wks", status))
				if got := g.waitTurn(turn); got != want {
					t.Fatalf("ended %s, want %s", got, want)
				}
				if end == "unreachable" && (time.Since(start) > time.Second || needsValue[string](t, g.d, "SELECT body FROM bot_messages WHERE role='bot' AND turn_id=$1", turn) != "Three trees.") {
					t.Fatal("answer blocked")
				}
			}
			g.botDeliver()
			if _, err := g.m.BotDir(turn); !errors.Is(err, runner.ErrNoRun) {
				t.Fatalf("not removed: %v", err)
			}
			if end == "unreachable" {
				if attempts.Load() == 0 {
					t.Fatal("never tried to send a transcript")
				}
				return
			}
			if end == "limit" && !needsValue[bool](t, g.d, "SELECT timed_out FROM bot_turns WHERE id=$1", turn) {
				t.Error("did not reach limit")
			}
			tr, err := g.reg.Transcript(t.Context(), "host-a", agent, 0)
			if err != nil || len(tr.Entries) != 3 || tr.Entries[2].Text != "Three trees." {
				t.Fatalf("missing transcript: %d, %v", len(tr.Entries), err)
			}
			if item := string(tr.Entries[1].Item); strings.Contains(item, secret) || strings.Contains(item, pair) || !strings.Contains(item, "t3code://pair?token="+redact.Marker+"&label=desk") {
				t.Fatal("tool output not redacted")
			}
			if n := needsValue[int](t, g.d, "SELECT count(*) FROM agents WHERE id=$1", agent); n != 0 {
				t.Error("live agent")
			}
			rec := call(t, g.h, http.MethodGet, "/hosts/host-a/agents/"+agent, "", nil)
			if rec.Code != 200 || !strings.Contains(rec.Body.String(), "Three trees.") || strings.Contains(rec.Body.String(), `id="chat"`) {
				t.Fatalf("transcript page %d, missing text or writable", rec.Code)
			}
		})
	}
}

func TestContainerTranscriptBinding(t *testing.T) {
	t.Parallel()
	headers := make(chan http.Header, 1)
	g := newV2RigWith(t, func(c *runner.HostConfig, _ string) {
		base := c.Client.Transport
		c.Client = &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if strings.HasSuffix(r.URL.Path, "/transcript") {
				select {
				case headers <- r.Header.Clone():
				default:
				}
			}
			return base.RoundTrip(r)
		})}
	})
	g.w.BotContainerPoll = 20 * time.Millisecond
	g.transcriptBot()
	turn, agent := g.askOrchard("Check.")
	g.daemon.SetAgents(paseotest.Agent(agent, "wks", "running"))
	g.daemon.SetTimeline(agent, "ep", paseotest.Entry(1, 1, paseotest.Message("user_message", "Check.")))
	path := "/api/bot-turns/" + turn + "/transcript"
	if got := call(t, anon(g.h), http.MethodPost, path, `{}`, hostJSON(g.key)); got.Code != 403 {
		t.Errorf("unbound: %d", got.Code)
	}
	if code, _ := g.botSock(turn, http.MethodPost, "/v2/bot-turns/"+turn+"/transcript", `{}`); code != 403 {
		t.Errorf("guest: %d", code)
	}
	h := hostJSON(g.key)
	select {
	case r := <-headers:
		h[runner.ContainerHeader], h[runTokenHeader] = r.Get(runner.ContainerHeader), r.Get(runTokenHeader)
	case <-time.After(2 * time.Second):
		t.Fatal("no live transcript")
	}
	post := func(id, entries string, want int) {
		t.Helper()
		body := `{"agentId":"` + id + `","epoch":"ep","entries":[` + entries + `]}`
		if rec := call(t, anon(g.h), http.MethodPost, path, body, h); rec.Code != want {
			t.Fatalf("got %d, want %d", rec.Code, want)
		}
	}
	const e = `{"seqStart":1,"seqEnd":1,"item":{"type":"user_message","text":"Check."}}`
	post("another-agent", e, 403)
	post(agent, e+","+e, 400)
	post(agent, `{"seqStart":-1,"seqEnd":1,"item":{}}`, 400)
	post(agent, `{"seqStart":1,"seqEnd":1,"item":{}}`, 400)
	post(agent, `{"seqStart":1,"seqEnd":1,"item":{"type":12}}`, 400)
	post(agent, strings.Repeat(e+",", 8192)+e, 413)
	post(agent, strings.Repeat("{},", runner.MaxBotTranscriptEntries)+"false", 413)
	post(agent, `{"item":"`+strings.Repeat("x", 16<<20)+`"}`, 413)
	post(agent, e, 200)
	box := h[runner.ContainerHeader]
	h[runner.ContainerHeader] = "another"
	post(agent, e, 403)
	h[runner.ContainerHeader] = box
	h[runner.CollectCommandHeader] = turn
	post(agent, e, 403)
	delete(h, runner.CollectCommandHeader)
	g.daemon.SetAgents(paseotest.Agent(agent, "wks", "error"))
	g.waitTurn(turn)
	g.botDeliver()
	post(agent, e, 401)
	delete(h, runTokenHeader)
	h[runner.CollectCommandHeader] = needsValue[string](t, g.d, `SELECT coalesce(collect_command_id,lane_collect_command_id)::text FROM bot_turns WHERE id=$1`, turn)
	post(agent, e, 403)
}
