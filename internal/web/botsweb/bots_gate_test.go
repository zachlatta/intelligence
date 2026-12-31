package botsweb

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/bot"
	"github.com/zachlatta/intelligence/internal/hostclient"
)

// answerGates plays host-1: it answers every bot_gate_run with result until the test ends.
func answerGates(t *testing.T, ts *testServer, result hostclient.BotGateResult) {
	t.Helper()
	b, err := json.Marshal(hostclient.CommandResult{Gate: &result})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for t.Context().Err() == nil {
			_, _ = ts.DB.Owner.Exec(t.Context(), `UPDATE commands SET status = 'succeeded', result = $1, finished_at = now()
				WHERE kind = 'bot_gate_run' AND status = 'queued'`, b)
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

// TestBotGateTestRoutes: the owner and an agent token test a saved routine's gate, and the owner
// one being written, on the bot's host; the answer is the gate's verdict and output, and nothing
// fires, queues or counts. Who may do it is checked as for every bot route.
func TestBotGateTestRoutes(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	acct := ts.Account.ID
	ts.App.BotEngine().GateTestWait = 10 * time.Second
	key1 := keyOf(t, h, "host-1")
	if _, err := d.Owner.Exec(t.Context(), `INSERT INTO hosts (name, last_seen, connected) VALUES ('host-1', now(), true)
		ON CONFLICT (name) DO UPDATE SET last_seen = now(), connected = true`); err != nil {
		t.Fatal(err)
	}
	allowBotTurns(t, d, "host-1")
	if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"watch","name":"Watch","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch); rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	rec := call(t, h, http.MethodPost, "/api/bots/watch/routines", `{"name":"PRs","instructions":"Check PRs.","every":"15m","gateCommand":"./check-prs"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("routine = %d %s", rec.Code, rec.Body)
	}
	var routine bot.Routine
	decodeBotBody(t, rec.Body.Bytes(), &routine)
	answerGates(t, ts, hostclient.BotGateResult{ExitCode: 0, ValidJSON: true, WakeAgent: true, Summary: "2 new PRs",
		Data: json.RawMessage(`{"prs":[1,2]}`), Stdout: "{\"wakeAgent\":true}", Stderr: "checked", DurationMs: 40})

	path := "/api/bots/watch/routines/" + routine.ID + "/test-gate"
	rec = call(t, h, http.MethodPost, path, `{}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner saved gate test = %d %s", rec.Code, rec.Body)
	}
	var res map[string]any
	decodeBotBody(t, rec.Body.Bytes(), &res)
	for k, want := range map[string]any{"ok": true, "validJson": true, "wakeAgent": true, "exitCode": 0.0, "summary": "2 new PRs",
		"stdout": "{\"wakeAgent\":true}", "stderr": "checked", "error": "", "durationMs": 40.0, "host": "host-1"} {
		if res[k] != want {
			t.Errorf("%s = %#v, want %#v (%s)", k, res[k], want, rec.Body)
		}
	}
	if data, _ := json.Marshal(res["data"]); string(data) != `{"prs":[1,2]}` {
		t.Errorf("data = %s", data)
	}
	rec = call(t, h, http.MethodPost, "/api/bots/watch/test-gate", `{"gateCommand":"echo '{\"wakeAgent\": false}'"}`, sameOriginFetch)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("owner ad-hoc gate test = %d %s", rec.Code, rec.Body)
	}
	var cmdArgs string
	if err := d.Owner.QueryRow(t.Context(), `SELECT args->>'command' FROM commands WHERE kind = 'bot_gate_run' ORDER BY created_at DESC LIMIT 1`).Scan(&cmdArgs); err != nil ||
		cmdArgs != `echo '{"wakeAgent": false}'` {
		t.Fatalf("ad-hoc command %q (%v)", cmdArgs, err)
	}
	if rec := call(t, h, http.MethodPost, "/api/bots/watch/test-gate", `{"gateCommand":""}`, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty ad-hoc gate = %d %s", rec.Code, rec.Body)
	}

	// Agent tokens: launch or input for a saved gate; a command of its own needs create.
	talker := botToken(t, h, acct, "input")
	creator := botToken(t, h, acct, "create")
	if rec := call(t, anon(h), http.MethodPost, path, `{}`, tokenJSON(talker)); rec.Code != http.StatusOK {
		t.Fatalf("input token saved gate test = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, path, `{}`, tokenJSON(creator)); rec.Code != http.StatusForbidden {
		t.Fatalf("create token saved gate test = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/watch/test-gate", `{"gateCommand":"true"}`, tokenJSON(talker)); rec.Code != http.StatusForbidden {
		t.Fatalf("input token ad-hoc gate test = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/watch/test-gate", `{"gateCommand":"true"}`, tokenJSON(creator)); rec.Code != http.StatusOK {
		t.Fatalf("create token ad-hoc gate test = %d %s", rec.Code, rec.Body)
	}
	scoped := scopedBotToken(t, h, acct, "repo", "example.com/acme/widgets", "input", "launch")
	if rec := call(t, anon(h), http.MethodPost, path, `{}`, tokenJSON(scoped)); rec.Code != http.StatusForbidden {
		t.Fatalf("repo-scoped token gate test = %d %s", rec.Code, rec.Body)
	}
	for _, c := range []struct {
		name   string
		header map[string]string
	}{{"anonymous", sameOriginFetch}, {"host key", hostJSON(key1)}} {
		if rec := call(t, anon(h), http.MethodPost, path, `{}`, c.header); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s gate test = %d %s", c.name, rec.Code, rec.Body)
		}
	}
	other := extraAccountFor(t, h, "other")
	if rec := call(t, anon(h), http.MethodPost, path, `{}`, sameOriginFetch, sessionFor(t, ts.Store, other)); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account gate test = %d %s", rec.Code, rec.Body)
	}

	// Nothing fired, queued or counted.
	var firings, turns, failures int
	if err := d.Owner.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM bot_routine_firings), (SELECT count(*) FROM bot_turns),
		(SELECT consecutive_failures FROM bot_routines WHERE id = $1)`, routine.ID).Scan(&firings, &turns, &failures); err != nil ||
		firings != 0 || turns != 0 || failures != 0 {
		t.Fatalf("a gate test left %d firings, %d turns, %d failures (%v)", firings, turns, failures, err)
	}
}

// TestBotReadRoute: the owner's browser marks a bot read, which clears its unread_count; nobody
// else can.
func TestBotReadRoute(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	ts := h.(*testServer)
	rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"chief","name":"Chief","provider":"claude","model":"claude-opus-5-5","bgProvider":"claude","bgModel":"claude-haiku-5-5"}`, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	var b bot.Bot
	decodeBotBody(t, rec.Body.Bytes(), &b)
	var newest int64
	if err := d.Owner.QueryRow(t.Context(), `INSERT INTO bot_messages (account_id, bot_id, thread_id, role, origin_class, body)
		VALUES ($1, $2, $3, 'bot', 'bot', 'news'), ($1, $2, $3, 'bot', 'routine', 'alert') RETURNING id`, ts.Account.ID, b.ID, b.DefaultThreadID).Scan(&newest); err != nil {
		t.Fatal(err)
	}
	unread := func() int {
		t.Helper()
		var n int
		if err := d.Owner.QueryRow(t.Context(), `SELECT unread_count FROM bot_status WHERE id = $1`, b.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := unread(); n != 2 {
		t.Fatalf("unread = %d", n)
	}
	talker := botToken(t, h, ts.Account.ID, "input", "launch", "create")
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/chief/read", `{}`, tokenJSON(talker)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("token read = %d %s", rec.Code, rec.Body)
	}
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/chief/read", `{}`, sameOriginFetch); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous read = %d %s", rec.Code, rec.Body)
	}
	other := extraAccountFor(t, h, "other")
	if rec := call(t, anon(h), http.MethodPost, "/api/bots/chief/read", `{}`, sameOriginFetch, sessionFor(t, ts.Store, other)); rec.Code != http.StatusNotFound {
		t.Fatalf("cross-account read = %d %s", rec.Code, rec.Body)
	}
	if n := unread(); n != 2 {
		t.Fatalf("a refused read changed unread to %d", n)
	}
	rec = call(t, h, http.MethodPost, "/api/bots/chief/read", `{}`, sameOriginFetch)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner read = %d %s", rec.Code, rec.Body)
	}
	var res struct {
		LastReadMessageID int64 `json:"lastReadMessageId"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &res)
	if res.LastReadMessageID < newest || unread() != 0 {
		t.Fatalf("after read: %+v, unread %d", res, unread())
	}
}
