package botsweb

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/cli"
)

// TestBotMessageFromATurnBringsItsAnswerBack: `intelligence bot message`, with a bot's own token in a turn,
// shows the server the host's key and the turn; the answer then comes back to the thread that asked. From
// anywhere else the message goes all the same, and the command says that no answer will come.
func TestBotMessageFromATurnBringsItsAnswerBack(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	srv := serve(t, h)
	key, key2 := keyOf(t, h, "host-1"), keyOf(t, h, "host-2")
	for _, slug := range []string{"alpha-bot", "beta-bot"} {
		if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"`+slug+`","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create = %d %s", rec.Code, rec.Body)
		}
		if rec := call(t, h, http.MethodPut, "/api/bots/"+slug, `{"ownerMain":true}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("switch = %d %s", rec.Code, rec.Body)
		}
	}
	token := botToken(t, h, ts.Account.ID, "input")
	sum := sha256.Sum256([]byte(token))
	if _, err := d.Owner.Exec(t.Context(), `UPDATE agent_approval_tokens SET requested_agent_id = 'agent-old' WHERE token_hash = $1`, hex.EncodeToString(sum[:])); err != nil {
		t.Fatal(err)
	}
	ask := func(text, agent string) string {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/bots/alpha-bot/messages", `{"text":"`+text+`"}`, sameOriginFetch)
		var m bot.Message
		decodeBotBody(t, rec.Body.Bytes(), &m)
		if _, err := ts.App.Bots().StartTurn(t.Context(), ts.Account.ID, m.TurnID, "host-1", agent); err != nil {
			t.Fatal(err)
		}
		return m.TurnID
	}
	old := ask("Hi", "agent-old")
	if _, err := ts.App.Bots().Done(t.Context(), ts.Account.ID, "host-1", old, ""); err != nil {
		t.Fatal(err)
	}
	turn := ask("Ask Beta", "agent-new")

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "bot", ".turns"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"host.key": key, "host2.key": key2, "bot/.turn": old, "bot/.turns/agent-new": turn} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	message := func(env map[string]string, args ...string) (bot.Message, string, string) {
		t.Helper()
		all := map[string]string{"HOME": dir, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": filepath.Join(dir, "host.key"), "INTELLIGENCE_AGENT_TOKEN": token,
			"INTELLIGENCE_BOT_DIR": filepath.Join(dir, "bot"), "PASEO_AGENT_ID": "agent-new"}
		for k, v := range env {
			all[k] = v
		}
		var out, errb bytes.Buffer
		code := cli.BotCLI(t.Context(), append([]string{"message", "beta-bot", "--text", "Which way?"}, args...), func(k string) string { return all[k] },
			strings.NewReader(""), &out, &errb, srv.Client())
		if code != 0 {
			t.Fatalf("message = %d %s %s", code, &out, &errb)
		}
		var m bot.Message
		decodeBotBody(t, out.Bytes(), &m)
		var from string
		if err := d.Owner.QueryRow(t.Context(), `SELECT coalesce(from_turn_id::text, '') FROM bot_messages WHERE id = $1`, m.ID).Scan(&from); err != nil {
			t.Fatal(err)
		}
		return m, from, errb.String()
	}

	m, from, said := message(nil)
	if from != turn || said != "" || m.Origin != bot.OriginExternalUntrusted || !strings.HasPrefix(m.Author, "agent-token:") {
		t.Fatalf("sent from %q (want %s) as %s by %s, and it says %q", from, turn, m.Origin, m.Author, said)
	}
	for what, env := range map[string]map[string]string{
		"an agent of no bot": {"INTELLIGENCE_BOT_DIR": "", "PASEO_AGENT_ID": "agent-x"},
		"a host's bad key":   {"HOST_KEY_FILE": filepath.Join(dir, "bot", ".turn")},
		"another host's key": {"HOST_KEY_FILE": filepath.Join(dir, "host2.key")},
		"another agent":      {"PASEO_AGENT_ID": "agent-x", "INTELLIGENCE_BOT_DIR": "", "INTELLIGENCE_BOT_TURN_ID": turn},
	} {
		if m, from, said := message(env); from != "" || m.TurnID == "" || !strings.Contains(said, "will not come back by itself") {
			t.Errorf("%s: sent from %q in turn %q, and it says %q", what, from, m.TurnID, said)
		}
		if _, _, said := message(env, "--no-answer"); said != "" {
			t.Errorf("%s: with --no-answer it says %q", what, said)
		}
	}
	if _, from, _ := message(map[string]string{"INTELLIGENCE_BOT_DIR": ""}, "--turn", turn); from != turn {
		t.Errorf("with --turn it was sent from %q", from)
	}
}
