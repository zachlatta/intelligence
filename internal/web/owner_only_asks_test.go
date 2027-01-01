package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// askRig is a bot-owned run, a bot session that may do everything on it, and an agent approval token
// that may too.
type askRig struct {
	t                      *testing.T
	h                      http.Handler
	d                      dbtest.DB
	host                   *rawHost
	key, turn, wf, run, tk string
}

func newAskRig(t *testing.T) *askRig {
	t.Helper()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	g := &askRig{t: t, h: h, d: d, host: sendReport(t, h, wfReport()), key: keyOf(t, h, "host-1")}
	g.wf = agentTokenSignoffWorkflow(t, h, "/w/app")
	_, g.turn, _ = setupBotWithSession(t, h, g.key, "ask-bot", "Ask Bot", g.wf, []string{"approve", "deny", "input", "launch"}, "7d")
	_, g.tk = issueAgentToken(t, h, g.key, `{"scope":"all","actions":["approve","deny","input"],"ttl":"1h","reason":"asks"}`)
	g.run = g.launch("ask")
	return g
}

func (g *askRig) launch(name string) string {
	g.t.Helper()
	run := launchBotRun(g.t, g.h, g.key, g.turn, g.wf, "Synthetic task "+name, "idem-"+name)
	succeed(g.t, g.host, g.host.command(), `{"workspaceId":"w-`+name+`","agentId":"orch-`+name+`"}`)
	return run
}

func (g *askRig) move(m workflow.Move) {
	g.t.Helper()
	if code, msg := moveAny(g.t, g.h, g.key, g.run, m); code != http.StatusOK {
		g.t.Fatalf("%s = %d %s", m.Move, code, msg)
	}
}

// act is action on the run by both kinds of agent: the bot's session and the agent token.
func (g *askRig) act(action, text string) map[string]*httptest.ResponseRecorder {
	g.t.Helper()
	body := mustJSON(g.t, map[string]string{"text": text})
	return map[string]*httptest.ResponseRecorder{
		"bot session": call(g.t, anon(g.h), http.MethodPost, "/api/bot-turns/"+g.turn+"/runs/"+g.run+"/"+action, body, hostJSON(g.key)),
		"agent token": call(g.t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+g.run+"/"+action, body, tokenJSON(g.tk)),
	}
}

// refusesAgents checks that no agent can approve, deny or reply, that each try is recorded as
// refused, and that the ask still waits on the owner.
func (g *askRig) refusesAgents(reason, status string) {
	g.t.Helper()
	answers := countRows(g.t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('reply', 'denied', 'signoff_approved')`, g.run)
	refused := countRows(g.t, g.d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND run_id = $1 AND result = 'refused'`, g.run)
	for _, action := range []string{"approve", "deny", "reply"} {
		for who, rec := range g.act(action, "Go ahead.") {
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), reason) || !strings.Contains(rec.Body.String(), "only Zach") {
				g.t.Errorf("%s %s on a %s ask = %d %s, want 409", who, action, reason, rec.Code, rec.Body)
			}
		}
	}
	if n := countRows(g.t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('reply', 'denied', 'signoff_approved')`, g.run); n != answers {
		g.t.Errorf("%d answers recorded, want %d", n, answers)
	}
	if n := countRows(g.t, g.d, `SELECT count(*) FROM audit WHERE action = 'grant.use' AND run_id = $1 AND result = 'refused'`, g.run); n != refused+6 {
		g.t.Errorf("%d refusals recorded, want %d", n, refused+6)
	}
	if got := runStatus(g.t, g.h, g.run); got != status {
		g.t.Errorf("run is %s, want %s", got, status)
	}
}

// TestAgentsCannotAnswerOwnerOnlyAsks: an ask about money, something destructive or security is
// Zach's to answer, at an ordinary step and at a sign-off: a bot's session and an agent approval
// token are refused whatever they answer, and the owner's own answer goes through.
func TestAgentsCannotAnswerOwnerOnlyAsks(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"money", "destructive", "security"} {
		for _, signoff := range []bool{false, true} {
			name := reason + " at a step"
			if signoff {
				name = reason + " at a sign-off"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				g := newAskRig(t)
				if signoff {
					g.move(workflow.Move{Move: "next", Summary: "Built."})
				}
				g.move(workflow.Move{Move: "ask", Note: "May the run go on?", BlockedBy: reason})
				g.refusesAgents(reason, workflow.Waiting)
				if got := readActivityWaitingOn(t, g.d, g.run); got != "Zach" {
					t.Errorf("waits on %q, want Zach", got)
				}

				body, _ := json.Marshal(map[string]any{"text": "Yes, go on.", "approve": signoff})
				if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/reply", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
					t.Fatalf("owner's answer = %d %s", rec.Code, rec.Body)
				}
				if got := runStatus(t, g.h, g.run); got != workflow.Running {
					t.Errorf("after the owner's answer the run is %s", got)
				}
				want := 0
				if signoff {
					want = 1
				}
				if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_approved' AND agent_token_id IS NULL`, g.run); n != want {
					t.Errorf("%d owner approvals recorded, want %d", n, want)
				}
			})
		}
	}
}

// TestAgentsStillAnswerOrdinaryAsks: a reason that is not the owner's alone leaves the agents' grant
// as it was, and so does an owner-only ask once it is answered.
func TestAgentsStillAnswerOrdinaryAsks(t *testing.T) {
	t.Parallel()
	g := newAskRig(t)
	answer := func(m workflow.Move) {
		t.Helper()
		g.move(m)
		rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+g.turn+"/runs/"+g.run+"/reply", `{"text":"Take the first."}`, hostJSON(g.key))
		if rec.Code != http.StatusOK {
			t.Fatalf("reply to %+v = %d %s", m, rec.Code, rec.Body)
		}
	}
	answer(workflow.Move{Move: "ask", Note: "Which name?"})
	answer(workflow.Move{Move: "ask", Note: "Which scope?", BlockedBy: "scope-change"})
	g.move(workflow.Move{Move: "ask", Note: "May I spend it?", BlockedBy: "money"})
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/reply", `{"text":"Yes."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("owner's reply = %d %s", rec.Code, rec.Body)
	}
	answer(workflow.Move{Move: "ask", Note: "Which color?", BlockedBy: "other", Why: "two fit"})
}

// TestOwnerOnlyAskAheadStaysTheOwners: an owner-only ask made ahead is refused to agents while the
// run works on, and still when something other than an answer cleared the reason kept on the run.
func TestOwnerOnlyAskAheadStaysTheOwners(t *testing.T) {
	t.Parallel()
	g := newAskRig(t)
	g.move(workflow.Move{Move: "ask", ForStep: "land", Note: "May I buy the plan?", BlockedBy: "money"})
	g.refusesAgents("money", workflow.Running)

	forget := func() {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET ask_blocked_by = '', note = '' WHERE id = $1`, g.run); err != nil {
			t.Fatal(err)
		}
	}
	// What a message that wakes a waiting run leaves (resumeWaiting).
	forget()
	g.refusesAgents("money", workflow.Running)

	// The next move shows the question again, with its reason.
	g.move(workflow.Move{Move: "next", Summary: "Built."})
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND ask_blocked_by = 'money'`, g.run); n != 1 {
		t.Error("the move did not restore the open ask's reason")
	}

	// A sign-off ask that carries it is the owner's too.
	forget()
	g.move(workflow.Move{Move: "ask", Note: "Please approve."})
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE id = $1 AND ask_blocked_by = 'money'`, g.run); n != 1 {
		t.Error("the ask that carries it lost its reason")
	}
	g.refusesAgents("money", workflow.Waiting)
}

// TestOwnerOnlySignoffStaysTheOwnersThroughAHold: the owner approves a money sign-off with a hold.
// No agent can answer while it is held, nor when the hold breaks and the run asks again.
func TestOwnerOnlySignoffStaysTheOwnersThroughAHold(t *testing.T) {
	t.Parallel()
	g := newAskRig(t)
	other := g.launch("other")
	g.move(workflow.Move{Move: "next", Summary: "Built."})
	g.move(workflow.Move{Move: "ask", Note: "Please approve the spend.", BlockedBy: "money"})
	body, _ := json.Marshal(map[string]any{"approve": true, "hold": "land after run " + other + " lands"})
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+g.run+"/reply", string(body), sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("owner's approval with a hold = %d %s", rec.Code, rec.Body)
	}
	g.refusesAgents("money", workflow.Waiting)
	if err := g.h.(*testServer).srv.botEngine.Pass(t.Context()); err != nil {
		t.Fatal(err)
	}
	if countRows(t, g.d, `SELECT count(*) FROM notification_events WHERE card_id=$1 AND kind='workflow_ask' AND card_closed_at IS NOT NULL`, g.run) != 1 || needOf(needsRows(t, g.h), g.run) != nil {
		t.Fatal("the approved ask survived its hold")
	}

	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+other+"/cancel", `{}`, sameOriginFetch); rec.Code/100 != 2 {
		t.Fatalf("cancel = %d %s", rec.Code, rec.Body)
	}
	if err := g.h.(*testServer).srv.wf.ReconcileHolds(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM signoff_changes WHERE run_id = $1 AND hold_state = 'broken'`, g.run); n != 1 {
		t.Fatal("the hold is not broken")
	}
	g.refusesAgents("money", workflow.Waiting)
	if got := readActivityWaitingOn(t, g.d, g.run); got != "Zach" {
		t.Errorf("asking again it waits on %q, want Zach", got)
	}
}

// botRuns runs `intelligence bot runs args...` in the rig's bot turn against a live server.
func (g *askRig) botRuns(args ...string) (int, string, string) {
	g.t.Helper()
	srv := httptest.NewServer(g.h)
	defer srv.Close()
	home := g.t.TempDir()
	keyFile := filepath.Join(home, "host.key")
	if err := os.WriteFile(keyFile, []byte(g.key), 0o600); err != nil {
		g.t.Fatal(err)
	}
	env := map[string]string{"HOME": home, "HOST_SERVER": srv.URL, "HOST_KEY_FILE": keyFile, "INTELLIGENCE_BOT_TURN_ID": g.turn}
	var stdout, stderr bytes.Buffer
	code := cli.BotCLI(g.t.Context(), append([]string{"runs"}, args...), func(k string) string { return env[k] },
		strings.NewReader(""), &stdout, &stderr, srv.Client())
	return code, stdout.String(), stderr.String()
}

// TestApprovalTextStoredAsASecretIsSaid: when an agent's words look like a secret they are stored as
// one, and the answer and the CLI say so, without the words. Plain words, a file's path among them,
// arrive as text and get the answer they always did.
func TestApprovalTextStoredAsASecretIsSaid(t *testing.T) {
	t.Parallel()
	secret := "aB3$kL9!mN2@" + "pQ7#rS5%tV8^"
	const notice = "stored encrypted as a secret"

	t.Run("cli", func(t *testing.T) {
		t.Parallel()
		g := newAskRig(t)
		g.move(workflow.Move{Move: "next", Summary: "Built."})
		g.move(workflow.Move{Move: "ask", Note: "Please approve."})
		code, out, errOut := g.botRuns("approve", "--run", g.run, "--text", "Approved, using "+secret)
		if code != 0 || !strings.Contains(out, "Approved the sign-off of") || !strings.Contains(out, notice) || !strings.Contains(out, "not sent as text") {
			t.Errorf("runs approve = %d\n%s%s", code, out, errOut)
		}
		assertNoLeak(t, g.d, g.run, map[string]string{"stdout": out, "stderr": errOut}, secret)
	})

	t.Run("cli with a path", func(t *testing.T) {
		t.Parallel()
		g := newAskRig(t)
		g.move(workflow.Move{Move: "next", Summary: "Built."})
		g.move(workflow.Move{Move: "ask", Note: "Please approve."})
		const words = "Rinse the teapot twice; .pantry-notes/kettle3-descaling-steps.md has the steps."
		code, out, errOut := g.botRuns("approve", "--run", g.run, "--text", words)
		if code != 0 || !strings.Contains(out, "Approved the sign-off of") || strings.Contains(out, "secret") {
			t.Errorf("runs approve = %d\n%s%s", code, out, errOut)
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'signoff_approved' AND text = $2`, g.run, words); n != 1 {
			t.Error("the approval's words did not arrive as text")
		}
		if n := countRows(t, g.d, `SELECT count(*) FROM workflow_run_secrets WHERE run_id = $1 AND status = 'stored'`, g.run); n != 0 {
			t.Errorf("%d secrets stored, want none", n)
		}
	})

	t.Run("api", func(t *testing.T) {
		t.Parallel()
		g := newAskRig(t)
		for _, action := range []string{"reply", "deny"} {
			for _, tc := range []struct {
				text   string
				stored bool
			}{{"Use " + secret, true}, {"Take the first.", false}} {
				g.move(workflow.Move{Move: "ask", Note: "Which one?"})
				rec := call(t, anon(g.h), http.MethodPost, "/api/agent-token/runs/"+g.run+"/"+action, mustJSON(t, map[string]string{"text": tc.text}), tokenJSON(g.tk))
				var out struct {
					Message, RunID, Status string
					StoredAsSecret         *bool
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
					t.Fatalf("%s = %d %s", action, rec.Code, rec.Body)
				}
				if out.StoredAsSecret == nil || *out.StoredAsSecret != tc.stored || strings.Contains(out.Message, notice) != tc.stored || out.RunID != g.run || out.Status != workflow.Running {
					t.Errorf("%s with secret %v = %s", action, tc.stored, rec.Body)
				}
				if strings.Contains(rec.Body.String(), secret) {
					t.Errorf("%s: the answer repeats the secret", action)
				}
			}
		}
	})
}

// TestAgentsKeepToBothRules: what one bot session, and one agent token, may do of a run's asks and of
// proposals. An owner-only ask and a proposal with no filer on record are the owner's; an ordinary ask and
// another recorded agent's proposal are theirs too.
func TestAgentsKeepToBothRules(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithSecrets(t, testSecretBox(t))
	g := &askRig{t: t, h: h, d: d, host: sendReport(t, h, wfReport()), key: keyOf(t, h, "host-1")}
	g.wf = agentTokenSignoffWorkflow(t, h, "/w/app")
	_, g.turn, _ = setupBotWithSession(t, h, g.key, "ask-bot", "Ask Bot", g.wf, []string{"approve", "deny", "input", "launch", "proposal-approve"}, "7d")
	knownTurn(t, d, g.turn, "agent-bot-ask-bot")
	_, g.tk = issueAgentToken(t, h, g.key, `{"scope":"all","actions":["approve","deny","input","proposal-approve"],"ttl":"1h","reason":"asks"}`)
	knownApprover(t, d)
	g.run = g.launch("ask")
	propose := func(filer string) string {
		return proposeRunAs(t, h, g.key, g.wf, "Print the signs", "Do it", filer, "", "")
	}
	approvers := map[string]func(string) (int, string){
		"bot session": func(id string) (int, string) { return approveWithSession(t, h, g.key, g.turn, id) },
		"agent token": func(id string) (int, string) {
			rec := call(t, anon(h), http.MethodPost, "/api/agent-token/proposals/"+id+"/approve", `{}`, tokenJSON(g.tk))
			return rec.Code, rec.Body.String()
		},
	}
	owner := func(path, body string, want int) {
		t.Helper()
		if rec := call(t, h, http.MethodPost, path, body, sameOriginFetch); rec.Code != want {
			t.Errorf("the owner's %s = %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}

	g.move(workflow.Move{Move: "ask", Note: "May I buy the plan?", BlockedBy: "money"})
	g.refusesAgents("money", workflow.Waiting)
	unfiled := propose("")
	for who, approve := range approvers {
		if code, body := approve(unfiled); code != http.StatusForbidden || !strings.Contains(body, "no record of which agent filed") {
			t.Errorf("%s, a proposal with no filer on record = %d %s, want 403", who, code, body)
		}
	}
	owner("/api/workflow-runs/"+g.run+"/reply", `{"text":"Yes, buy it."}`, http.StatusNoContent)

	for who, reply := range map[string]struct {
		path string
		hdr  map[string]string
	}{
		"bot session": {"/api/bot-turns/" + g.turn + "/runs/" + g.run + "/reply", hostJSON(g.key)},
		"agent token": {"/api/agent-token/runs/" + g.run + "/reply", tokenJSON(g.tk)},
	} {
		g.move(workflow.Move{Move: "ask", Note: "Which name?"})
		if rec := call(t, anon(h), http.MethodPost, reply.path, `{"text":"Take the first."}`, reply.hdr); rec.Code != http.StatusOK {
			t.Errorf("%s, an ordinary ask = %d %s", who, rec.Code, rec.Body)
		}
	}
	for who, approve := range approvers {
		if code, body := approve(propose(knownFiler)); code != http.StatusOK {
			t.Errorf("%s, another recorded agent's proposal = %d %s", who, code, body)
		}
	}
	g.move(workflow.Move{Move: "ask", Note: "Which color?"})
	owner("/api/workflow-runs/"+g.run+"/reply", `{"text":"Blue."}`, http.StatusNoContent)
	owner("/api/workflow-proposals/"+unfiled+"/approve", `{}`, http.StatusOK)
	owner("/api/workflow-proposals/"+propose(knownFiler)+"/approve", `{}`, http.StatusOK)
}

// TestAPIKeyCannotAnswerTheOwnersAsks: a workflow API key answers a run's ordinary question, and not one
// that is the owner's alone or that asks for a secret, whether the run waits on it or asked it ahead.
func TestAPIKeyCannotAnswerTheOwnersAsks(t *testing.T) {
	t.Parallel()
	def := workflow.Starting
	def.APITrigger = true
	def.Project = workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"}
	def.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it."},
		{ID: "land", Kind: workflow.KindStep, Title: "Land", Instructions: "Land it."},
	}
	for _, tc := range []struct {
		name  string
		ask   workflow.Move
		wants string // what the refusal names; "": the key may answer
	}{
		{"ordinary", workflow.Move{Note: "Which name?"}, ""},
		{"scope change", workflow.Move{Note: "Which scope?", BlockedBy: "scope-change"}, ""},
		{"guessed credential slot", workflow.Move{Note: "This may need your password later. Which name?"}, ""},
		{"money", workflow.Move{Note: "May I spend it?", BlockedBy: "money"}, "money"},
		{"destructive", workflow.Move{Note: "May I delete it?", BlockedBy: "destructive"}, "destructive"},
		{"security", workflow.Move{Note: "May I open it?", BlockedBy: "security"}, "security"},
		{"credential", workflow.Move{Note: "Which login?", BlockedBy: "credential"}, "only Zach can give"},
		{"secret", workflow.Move{Note: "I need the key.", Secrets: []workflow.SecretRequest{{Name: "Example key"}}}, "Example key"},
	} {
		for _, ahead := range []bool{false, true} {
			name := tc.name
			if ahead {
				name += " ahead"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				h, d := dbServerWithSecrets(t, testSecretBox(t))
				host := sendReport(t, h, wfReport())
				key := keyOf(t, h, "host-1")
				wf := createWorkflow(t, h, def)
				_, apiKey := issueAPIKey(t, h, wf, "caller")
				run := startRun(t, h, wf, "Build the drill")
				succeed(t, host, host.command(), `{"workspaceId":"w-run","agentId":"orch-1"}`)
				ask, status := tc.ask, workflow.Waiting
				ask.Move = "ask"
				if ahead {
					ask.ForStep, status = "land", workflow.Running
				}
				if code, msg := moveAny(t, h, key, run, ask); code != http.StatusOK {
					t.Fatalf("ask = %d %s", code, msg)
				}
				reply := func() *httptest.ResponseRecorder {
					return callAPI(t, h, http.MethodPost, "/api/workflow-api/runs/"+run+"/reply", apiKey, `{"text":"Go ahead."}`)
				}
				rec := reply()
				if tc.wants == "" {
					if rec.Code != http.StatusOK {
						t.Fatalf("reply = %d %s, want 200", rec.Code, rec.Body)
					}
					return
				}
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), tc.wants) || !strings.Contains(rec.Body.String(), "only Zach") {
					t.Errorf("reply = %d %s, want 409 naming %q", rec.Code, rec.Body, tc.wants)
				}
				if n := countRows(t, d, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('reply', 'secrets_dismissed')`, run); n != 0 {
					t.Errorf("%d answers recorded, want none", n)
				}
				if got := runStatus(t, h, run); got != status {
					t.Errorf("run is %s, want %s", got, status)
				}
				// The owner still answers it.
				if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Go ahead."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
					t.Errorf("owner's reply = %d %s", rec.Code, rec.Body)
				}
			})
		}
	}
}
