package web

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// An agent that may launch but not answer gives its run to a bot: what the run asks then waits on that bot, if
// the owner let it answer such runs, and the owner's phone and list stay as they were. Without that, or for what
// is the owner's alone, the run waits on the owner. The agent itself gains nothing.
func TestAnAgentGivesItsRunToABot(t *testing.T) {
	t.Parallel()
	h, d := dbServer(t)
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := createWorkflow(t, h, workflow.Starting)
	_, _, _ = setupBotWithSession(t, h, key, "gardener", "Gardener", wf, []string{"approve", "deny", "input"}, "1d")
	createBotForTest(t, h, "porter", "Porter", "")
	grant := func() string {
		_, token := issueAgentTokenGranting(t, h, key, `{"scope":"workflows","workflows":["`+wf+`"],"actions":["launch"],"ttl":"4h","reason":"Run the made-up job"}`, `{}`)
		return token
	}
	token := grant()
	n := 0
	launch := func(owner string) (int, string) {
		t.Helper()
		n++
		body := `{"input":"Sort the seeds","repo":"/w/app"` + owner + `}`
		rec := call(t, h, http.MethodPost, "/api/agent-token/workflows/"+wf+"/runs", body, launchJSON(token, fmt.Sprint("hand", n)))
		if rec.Code != http.StatusCreated {
			return rec.Code, rec.Body.String()
		}
		var out struct {
			RunID string `json:"runId"`
		}
		decodeBotBody(t, rec.Body.Bytes(), &out)
		for {
			c := host.command()
			succeed(t, host, c, `{"workspaceId":"w-orch","agentId":"orch-1"}`)
			if c.Kind == hostclient.CreateWorkspaceKind {
				return rec.Code, out.RunID
			}
		}
	}
	hand := func(token, run, to string) (int, string) {
		t.Helper()
		rec := call(t, h, http.MethodPost, "/api/agent-token/runs/"+run+"/hand", `{"text":"`+to+`"}`, launchJSON(token, "hand"))
		return rec.Code, rec.Body.String()
	}
	ask := func(run string, more map[string]string) {
		t.Helper()
		body := map[string]string{"move": "ask", "note": "By size or by colour?"}
		for k, v := range more {
			body[k] = v
		}
		if code, msg := move(t, h, key, run, body); code != http.StatusOK {
			t.Fatalf("ask = %d %s", code, msg)
		}
	}
	check := func(what, run, waitsOn string, listed bool, alerts int) {
		t.Helper()
		if got := needOf(needsRows(t, h), run) != nil; got != listed {
			t.Errorf("%s: listed = %v, want %v", what, got, listed)
		}
		if got := countRunAskNotifications(t, d, run); got != alerts {
			t.Errorf("%s: %d alerts, want %d", what, got, alerts)
		}
		if got := readActivityWaitingOn(t, d, run); got != waitsOn {
			t.Errorf("%s: waits on %q, want %q", what, got, waitsOn)
		}
	}

	_, run := launch("")
	if code, msg := hand(token, run, "@gardener"); code != http.StatusOK {
		t.Fatalf("hand = %d %s", code, msg)
	}
	ask(run, nil)
	check("given to a bot", run, "Gardener", false, 0)
	if code, msg := hand(token, run, "porter"); code != http.StatusConflict {
		t.Errorf("given twice: %d %s", code, msg)
	}

	// Given while it waits, it leaves the owner's list.
	_, late := launch("")
	ask(late, nil)
	check("not given", late, "Zach", true, 1)
	if code, msg := hand(token, late, "gardener"); code != http.StatusOK {
		t.Fatalf("hand a waiting run = %d %s", code, msg)
	}
	check("given while it waits", late, "Gardener", false, 1)

	// As it starts.
	code, started := launch(`,"ownerBot":"gardener"`)
	if code != http.StatusCreated {
		t.Fatalf("launch for a bot = %d %s", code, started)
	}
	ask(started, nil)
	check("started for a bot", started, "Gardener", false, 0)
	if code, msg := launch(`,"ownerBot":"nobody"`); code != http.StatusBadRequest || !strings.Contains(msg, "no bot") {
		t.Errorf("for no bot = %d %s", code, msg)
	}

	// The owner's own things stay the owner's, and a bot with no session answers nothing.
	_, money := launch(`,"ownerBot":"gardener"`)
	ask(money, map[string]string{"blockedBy": "money"})
	check("money", money, "Zach", true, 1)
	_, idle := launch(`,"ownerBot":"porter"`)
	ask(idle, nil)
	check("a bot without a session", idle, "Zach", true, 1)

	// Only the token that started a run gives it away.
	mine := startRun(t, h, fixedWorkflow(t, h), "Water the beds")
	for what, c := range map[string]struct{ token, run string }{"the owner's run": {token, mine}, "another agent's run": {grant(), idle}} {
		if code, msg := hand(c.token, c.run, "gardener"); code != http.StatusForbidden {
			t.Errorf("%s: %d %s", what, code, msg)
		}
	}
	if got := needsValue[int](t, d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND permission = 'hand' AND result = 'done'`); got != 2 {
		t.Errorf("%d uses recorded, want 2", got)
	}
}
