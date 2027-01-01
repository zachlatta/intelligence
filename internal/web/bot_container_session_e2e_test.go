package web

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/paseo/paseotest"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A container bot's second message is answered in the session of the first, in a container of its own: the host keeps the
// session's file, and nothing else of the first container's home, when that container and its credential are gone, and puts it in
// the second. Another bot's turn in between has none of it.
func TestV2BotContainerTurnsShareASession(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil)
	g.w.BotContainerPoll = 20 * time.Millisecond
	g.h.srv.botEngine.Settle = time.Millisecond
	allowBotTurns(t, g.d, "host-a")
	needsExec(t, g.d, `UPDATE hosts SET features = array_append(features, 'bot_sessions') WHERE name = 'host-a'`)
	for _, slug := range []string{"alpha", "beta"} {
		body := `{"slug":"` + slug + `","name":"` + slug + `","provider":"claude","model":"claude-opus-5-5","runtime":"container"}`
		if rec := call(t, g.h, http.MethodPost, "/api/bots", body, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create %s: %d %s", slug, rec.Code, rec.Body)
		}
	}
	const session = "0123abcd-0000-4000-8000-0000000b0c01"
	file := filepath.Join(".claude", "projects", "-work-bot", session+".jsonl")
	home := func(turn string) string {
		dir, err := g.m.BotDir(turn)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(filepath.Dir(dir), "home")
	}
	write := func(turn, p, content string) {
		t.Helper()
		p = filepath.Join(home(turn), p)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	send := func(slug, text string) (turn, agent string) {
		t.Helper()
		rec := call(t, g.h, http.MethodPost, "/api/bots/"+slug+"/messages", `{"text":"`+text+`"}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("message %s: %d %s", slug, rec.Code, rec.Body)
		}
		var msg bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &msg)
		g.botDeliver()
		st, _, agent := g.botTurnRow(msg.TurnID)
		if st != bot.TurnRunning || agent == "" {
			t.Fatalf("%s's turn = %s with agent %q", slug, st, agent)
		}
		return msg.TurnID, agent
	}
	old := []map[string]any{paseotest.Entry(1, 1, paseotest.Message("user_message", "The word is maple.")), paseotest.Entry(2, 2, paseotest.Message("assistant_message", "Noted."))}
	answers := func(turn, agent string, entries ...map[string]any) {
		t.Helper()
		a := paseotest.Agent(agent, "wks", "idle")
		a["persistence"] = map[string]any{"sessionId": session}
		a["lastUsage"] = map[string]any{"contextWindowUsedTokens": 21000, "contextWindowMaxTokens": 200000}
		g.daemon.SetTimeline(agent, "e-"+agent, entries...)
		g.daemon.SetAgents(a)
		if st := g.waitTurn(turn); st != bot.TurnSucceeded {
			t.Fatalf("turn = %s", st)
		}
		g.botDeliver()
	}

	one, agent := send("alpha", "The word is maple.")
	write(one, file, "maple")
	write(one, ".claude/.credentials.json", "a login")
	answers(one, agent, old...)
	var live int
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM run_credentials WHERE bot_turn_id = $1 AND revoked_at IS NULL`, one).Scan(&live); err != nil || live != 0 {
		t.Fatalf("the first turn's live credentials = %d %v", live, err)
	}
	if _, err := g.m.BotDir(one); !errors.Is(err, runner.ErrNoRun) {
		t.Fatalf("the first turn's container: %v", err)
	}

	other, agent := send("beta", "What was the word?")
	if _, err := os.Stat(filepath.Join(home(other), file)); !errors.Is(err, os.ErrNotExist) || len(g.daemon.Requests("import_agent_request")) != 0 {
		t.Fatalf("beta has alpha's session: %v", err)
	}
	write(other, file, "beta's own")
	answers(other, agent, old...)

	g.daemon.OnImport(func(map[string]any) (map[string]any, []map[string]any, string) { return nil, old, "" })
	two, agent := send("alpha", "What was the word?")
	if b, err := os.ReadFile(filepath.Join(home(two), file)); err != nil || string(b) != "maple" {
		t.Fatalf("the second container's session = %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(home(two), ".claude/.credentials.json")); err == nil && string(b) == "a login" {
		t.Fatal("the first container's login is in the second")
	}
	var reused bool
	var why string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT reused_agent, session_break_reason FROM bot_turns WHERE id = $1`, two).Scan(&reused, &why); err != nil || !reused || why != "" {
		t.Fatalf("reused %v, %q, %v", reused, why, err)
	}
	sent := g.daemon.Requests("send_agent_message_request")
	if len(sent) != 1 || !strings.Contains(sent[0]["text"].(string), "What was the word?") || strings.Contains(sent[0]["text"].(string), "The word is maple.") {
		t.Fatalf("sent = %v", sent)
	}
	answers(two, agent, append(old, paseotest.Entry(3, 3, paseotest.Message("user_message", "What was the word?")), paseotest.Entry(4, 4, paseotest.Message("assistant_message", "Maple.")))...)
	var reply string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT body FROM bot_messages WHERE turn_id = $1 AND role = 'bot'`, two).Scan(&reply); err != nil || reply != "Maple." {
		t.Fatalf("the reply = %q %v", reply, err)
	}
	// Archived: what is kept goes.
	if n := len(keptSessionDirs(t, g.state)); n != 2 {
		t.Fatalf("%d sessions kept, want one for each bot", n)
	}
	if rec := call(t, g.h, http.MethodDelete, "/api/bots/alpha", "", sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body)
	}
	if kinds := g.botDeliver(); !contains(kinds, hostclient.BotSessionDropKind) || len(keptSessionDirs(t, g.state)) != 1 {
		t.Fatalf("host-a ran %v; still kept: %v", kinds, keptSessionDirs(t, g.state))
	}
}

func keptSessionDirs(t *testing.T, state string) []string {
	t.Helper()
	dirs, err := filepath.Glob(filepath.Join(state, "bot-sessions", "*", "*", "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	return dirs
}
