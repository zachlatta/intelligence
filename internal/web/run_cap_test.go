package web

import (
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

// A V2 run over its token cap goes on where it was once the agent that started it, or the bot that owns it,
// raises the cap. No other agent raises it, and nobody without end.
func TestAnAgentRaisesTheTokenCapOfItsRun(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Seeds", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	grant := func() string {
		_, token := issueAgentTokenGranting(t, g.h, g.key, `{"scope":"workflows","workflows":["`+wf+`"],"actions":["launch"],"ttl":"4h","reason":"Run the made-up job"}`, `{}`)
		return token
	}
	token := grant()
	rec := call(t, g.h, http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", `{"input":"Sort the seeds"}`, launchJSON(token, "cap1"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		RunID string `json:"runId"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	run := out.RunID
	ownerExec(t, g.d, `UPDATE hosts SET last_seen = now() WHERE name = 'host-a'`)
	g.pass()
	g.deliver()
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("the run is %s", status)
	}
	raise := func(token, run, to string) (int, string) {
		t.Helper()
		rec := call(t, g.h, http.MethodPost, "/api/agent-token/runs/"+run+"/raise-cap", `{"text":"`+to+`"}`, launchJSON(token, "cap"))
		return rec.Code, rec.Body.String()
	}
	capOf := func() int64 {
		t.Helper()
		return needsValue[int64](t, g.d, `SELECT d.cap_tokens FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id
			WHERE c.run_id = '`+run+`' AND d.kind = 'gateway' ORDER BY d.minted_at DESC LIMIT 1`)
	}
	first := capOf()

	// The gateway refused it: it used what it had.
	ownerExec(t, g.d, `INSERT INTO gateway_requests (account_id, run_id, host, provider, path, status, input_tokens, started_at)
		SELECT account_id, id, host, 'claude', '/v1/messages', 200, 120000000, now() FROM workflow_runs WHERE id = '`+run+`'`)
	ownerExec(t, g.d, `UPDATE workflow_runs SET status = 'waiting_budget' WHERE id = '`+run+`'`)
	for what, c := range map[string]struct {
		token, to string
		code      int
		want      string
	}{
		"another agent":      {grant(), "200M", http.StatusForbidden, "runs it started"},
		"less than was used": {token, "110M", http.StatusConflict, "has used 120M"},
		"without end":        {token, "301M", http.StatusBadRequest, "up to 300M"},
		"no number":          {token, "more", http.StatusBadRequest, "up to 300M"},
	} {
		if code, msg := raise(c.token, run, c.to); code != c.code || !strings.Contains(msg, c.want) {
			t.Errorf("%s: %d %s", what, code, msg)
		}
	}
	if status, _, _ := g.run(run); status != workflow.WaitingBudget || capOf() != first {
		t.Fatalf("a refused raise left the run %s with a cap of %d", status, capOf())
	}

	if code, msg := raise(token, run, "200M"); code != http.StatusOK {
		t.Fatalf("raise = %d %s", code, msg)
	}
	if status, _, _ := g.run(run); status != workflow.Running || capOf() != 200_000_000 {
		t.Errorf("after the raise the run is %s with a cap of %d", status, capOf())
	}
	if got := g.lastMessage(run); !strings.Contains(got, "go on where you were") {
		t.Errorf("its orchestrator was told %q", got)
	}

	// A bot raises only its own run's. A run with room keeps on, with no message.
	botKey := keyOf(t, g.h, "host-1")
	_, turn, _ := setupBotWithSession(t, g.h, botKey, "gardener", "Gardener", wf, []string{"launch"}, "1d")
	botRaise := func(to string) (int, string) {
		t.Helper()
		rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+turn+"/runs/"+run+"/raise-cap", `{"text":"`+to+`"}`, hostJSON(botKey))
		return rec.Code, rec.Body.String()
	}
	if code, msg := botRaise("250M"); code != http.StatusForbidden || !strings.Contains(msg, "its own runs") {
		t.Errorf("a bot that does not own the run: %d %s", code, msg)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/agent-token/runs/"+run+"/hand", `{"text":"gardener"}`, launchJSON(token, "hand")); rec.Code != http.StatusOK {
		t.Fatalf("hand = %d %s", rec.Code, rec.Body)
	}
	before := g.lastMessage(run)
	if code, msg := botRaise("250,000,000"); code != http.StatusOK || capOf() != 250_000_000 || g.lastMessage(run) != before {
		t.Errorf("the owner bot's raise = %d %s, cap %d", code, msg, capOf())
	}

	// One that is over stays as it ended.
	g.end(run, "the job is not needed")
	if code, msg := raise(token, run, "290M"); code != http.StatusConflict || !strings.Contains(msg, "is over") {
		t.Errorf("a run that ended: %d %s", code, msg)
	}
}
