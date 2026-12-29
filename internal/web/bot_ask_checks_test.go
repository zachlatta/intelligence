package web

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/workflow"
)

var askCheckIDRe = regexp.MustCompile("--check ([0-9a-f-]{36})")

// A bot's turn checks what it asks for over its routes. A session, a proposal and a run handed over are each sent back
// without a check, go through with it, and are refused once there is nothing to ask. None of it grants anything.
func TestBotTurnAsksWithACheck(t *testing.T) {
	t.Parallel()
	h, d := dbServerWithPublicURL(t, "", func(c *Config) { c.BotAskChecks = true })
	host := sendReport(t, h, wfReport())
	key := keyOf(t, h, "host-1")
	wf := agentTokenSignoffWorkflow(t, h, "/w/app")
	_, turn := startedBotTurn(t, h, "example-bot")
	base := "/api/bot-turns/" + turn
	post := func(path, body string, headers map[string]string) (int, string) {
		t.Helper()
		rec := call(t, anon(h), http.MethodPost, path, body, headers)
		return rec.Code, rec.Body.String()
	}
	// asked sends body, which has CHECK in it, without a check and then with the one it was given.
	asked := func(path, body string, headers map[string]string, want int) string {
		t.Helper()
		code, answer := post(path, strings.Replace(body, "CHECK", "", 1), headers)
		id := askCheckIDRe.FindStringSubmatch(answer)
		if code != http.StatusUnprocessableEntity || id == nil {
			t.Fatalf("%s without a check = %d %s", path, code, answer)
		}
		code, answer = post(path, strings.Replace(body, "CHECK", id[1], 1), headers)
		if code != want {
			t.Fatalf("%s with it = %d %s, want %d", path, code, answer, want)
		}
		return answer
	}
	refused := func(what, path, body, says string, headers map[string]string) {
		t.Helper()
		if code, answer := post(path, strings.Replace(body, "CHECK", "", 1), headers); code != http.StatusConflict || !strings.Contains(answer, says) {
			t.Errorf("%s = %d %s, want 409 with %q", what, code, answer, says)
		}
	}

	filer := hostJSON(key)
	filer[workflow.AgentHeader] = "agent-1" // the turn's
	proposal := `{"operation":"run","workflowId":"` + wf + `","input":"Fix the docs","repo":"/w/app","summary":"Docs","check":"CHECK"}`
	asked("/api/workflow-proposals", proposal, filer, http.StatusCreated)
	refused("the same again", "/api/workflow-proposals", proposal, "is the same and waits already", filer)

	session := `{"op":"request","check":"CHECK","scope":"workflow","scopeValue":"` + wf + `","actions":["approve","deny","input","launch"],"ttl":"7d","reason":"Its runs"}`
	var token struct{ ID string }
	if err := json.Unmarshal([]byte(asked(base+"/agent-session", session, hostJSON(key), http.StatusCreated)), &token); err != nil {
		t.Fatal(err)
	}
	refused("a session that waits", base+"/agent-session", session, "waits for the owner", hostJSON(key))
	if n := needsValue[int](t, d, `SELECT count(*)::int FROM agent_approval_tokens WHERE status = 'approved'`); n != 0 {
		t.Fatal("a check granted a session")
	}
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+token.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	refused("a session it has", base+"/agent-session", session, "allows all of it", hostJSON(key))
	refused("a run it may launch", "/api/workflow-proposals", strings.Replace(proposal, "docs", "pages", 1), "launch it yourself", filer)
	if code, answer := post(base+"/checks", `{"ask":"an agent session","access":{"scope":"workflow","scopeValue":"`+wf+`","actions":["approve"],"ttl":"1d"}}`, hostJSON(key)); code != http.StatusCreated || !strings.Contains(answer, `"needsOwner":false`) || !strings.Contains(answer, `"outcome":"done"`) {
		t.Errorf("a check = %d %s", code, answer)
	}
	if code, answer := post(base+"/checks", `{"ask":"x"}`, hostJSON(keyOf(t, h, "host-2"))); code != http.StatusNotFound {
		t.Errorf("another host's check = %d %s", code, answer)
	}

	run := launchBotRun(t, h, key, turn, wf, "Rename it", "idem-ask")
	succeed(t, host, host.command(), `{"workspaceId":"w-orch","agentId":"orch-1"}`)
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "Which name?"}); code != http.StatusOK {
		t.Fatalf("ask = %d %s", code, msg)
	}
	escalate := `{"text":"Only they know.","check":"CHECK"}`
	// the route reads the first value of a body: what follows it does not get past the check
	if code, answer := post(base+"/runs/"+run+"/escalate", `{"text":"Only they know."} x`, hostJSON(key)); code != http.StatusUnprocessableEntity {
		t.Fatalf("a body with more after it, without a check = %d %s", code, answer)
	}
	asked(base+"/runs/"+run+"/escalate", escalate, hostJSON(key), http.StatusOK)
	refused("one that they have", base+"/runs/"+run+"/escalate", escalate, "waits for the owner", hostJSON(key))
	if n := countRunAskNotifications(t, d, run); n != 1 {
		t.Errorf("%d notices of the run's ask", n)
	}
	if rec := call(t, h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Fern."}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("reply = %d %s", rec.Code, rec.Body)
	}
	refused("one that they answered", base+"/runs/"+run+"/escalate", escalate, "was answered", hostJSON(key))
	// the run asks something new: that waits for the bot again, and can be handed over again
	if code, msg := move(t, h, key, run, map[string]string{"move": "ask", "note": "And which colour?"}); code != http.StatusOK {
		t.Fatalf("a new ask = %d %s", code, msg)
	}
	if needsValue[bool](t, d, `SELECT escalated_to_owner FROM workflow_runs WHERE id = $1`, run) {
		t.Error("a new ask is still marked as handed over")
	}
	asked(base+"/runs/"+run+"/escalate", escalate, hostJSON(key), http.StatusOK)
	refused("the new one, again", base+"/runs/"+run+"/escalate", escalate, "waits for the owner", hostJSON(key))
	if n := countRunAskNotifications(t, d, run); n != 2 {
		t.Errorf("%d notices of the run's two asks", n)
	}
	if got := needsValue[string](t, d, `SELECT string_agg(path || ' ' || verdict, ', ' ORDER BY id) FROM bot_ask_log`); got != "proposal sent_back, proposal asked, proposal suppressed, session sent_back, session asked, session suppressed, session suppressed, proposal suppressed, escalate sent_back, escalate sent_back, escalate asked, escalate suppressed, escalate suppressed, escalate sent_back, escalate asked, escalate suppressed" {
		t.Errorf("the log has %s", got)
	}
}

// filingFixture is a bot's running turn that files proposals with its host's key, with a check when one is asked for.
type filingFixture struct {
	t             *testing.T
	h             http.Handler
	key, turn, wf string
	ids           []string // group
}

func newFilingFixture(t *testing.T) *filingFixture {
	t.Helper()
	h, _ := dbServerWithPublicURL(t, "", func(c *Config) { c.BotAskChecks = true })
	sendReport(t, h, wfReport())
	f := &filingFixture{t: t, h: h, key: keyOf(t, h, "host-1"), wf: agentTokenSignoffWorkflow(t, h, "/w/app")}
	_, f.turn = startedBotTurn(t, h, "example-bot")
	for _, slug := range []string{"fern", "moss"} {
		if rec := call(t, h, http.MethodPost, "/api/bots", `{"slug":"`+slug+`","name":"Example","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`, sameOriginFetch); rec.Code != http.StatusCreated {
			t.Fatalf("create %s = %d %s", slug, rec.Code, rec.Body)
		}
	}
	return f
}

// group is what a group of kind changes in this fixture's server, made once.
func (f *filingFixture) group(kind string) []string {
	f.t.Helper()
	if f.ids == nil {
		f.ids = makeGroup(f.t, f.h, kind, []string{"/w/app", "/w/other"})
	}
	return f.ids
}

// Only a proposal that would ask someone needs a check. A retry with the same key
// reads the existing proposal even when that proposal is still waiting.
func TestBotProposalChecksOnlyWhenItWouldWait(t *testing.T) {
	t.Parallel()
	f := newFilingFixture(t)
	base := "/api/bot-turns/" + f.turn
	post := func(path, body string, headers map[string]string, want int) string {
		t.Helper()
		rec := call(t, anon(f.h), http.MethodPost, path, body, headers)
		if rec.Code != want {
			t.Errorf("%s = %d %s, want %d", path, rec.Code, rec.Body, want)
		}
		return rec.Body.String()
	}
	ask := func(path, body string) string {
		t.Helper()
		raw := post(path, body, hostJSON(f.key), http.StatusUnprocessableEntity)
		if m := askCheckIDRe.FindStringSubmatch(raw); m != nil {
			return strings.TrimSuffix(body, "}") + `,"check":"` + m[1] + `"}`
		}
		t.Errorf("missing check in %s", raw)
		return ""
	}
	run := `{"operation":"run","workflowId":"` + f.wf + `","input":"Fix docs","repo":"/w/app","summary":"Docs","idempotencyKey":"docs"}`
	if checked := ask(base+"/proposals", run); checked != "" {
		post(base+"/proposals", checked, hostJSON(f.key), http.StatusCreated)
		post(base+"/proposals", checked, hostJSON(f.key), http.StatusOK)
	}
	session := ask(base+"/agent-session", `{"op":"request","scope":"workflow","scopeValue":"`+f.wf+`","actions":["launch"],"ttl":"1d","reason":"Docs"}`)
	grantBotSession(t, f.h, f.key, f.turn, session)
	hdr := hostJSON(f.key)
	hdr[workflow.AgentHeader], hdr[workflow.BotTurnHeader] = "agent-1", f.turn
	raw := post("/api/workflow-proposals", strings.ReplaceAll(run, "docs", "pages"), hdr, http.StatusCreated)
	if !strings.Contains(raw, `"autoApproved":true`) {
		t.Errorf("expected the turn's grant to apply: %s", raw)
	}
	// A live launch grant cannot cover a workflow edit. The first attempt
	// must leave neither a proposal nor a server-assigned version behind.
	change := proposalJSON(t, map[string]any{"operation": "create", "summary": "Docs",
		"workflow": map[string]any{"name": "Daily docs", "definition": apiWorkflowDef("host-1")}})
	if checked := ask(base+"/proposals", change); checked != "" {
		post(base+"/proposals", checked, hostJSON(f.key), http.StatusCreated)
	}
}

// files proposes body (a JSON object without its end) as the turn's agent, and once more with the check it is given.
// It answers the proposal's id, or the refusal.
func (f *filingFixture) files(body string) (id, refusal string) {
	f.t.Helper()
	filer := hostJSON(f.key)
	filer[workflow.AgentHeader] = "agent-1"
	rec := call(f.t, anon(f.h), http.MethodPost, "/api/workflow-proposals", body+`}`, filer)
	if m := askCheckIDRe.FindStringSubmatch(rec.Body.String()); rec.Code == http.StatusUnprocessableEntity && m != nil {
		refusal = rec.Body.String()
		rec = call(f.t, anon(f.h), http.MethodPost, "/api/workflow-proposals", body+`,"check":"`+m[1]+`"}`, filer)
	}
	switch rec.Code {
	case http.StatusCreated:
		var out struct{ ID string }
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			f.t.Fatal(err)
		}
		return out.ID, refusal
	case http.StatusConflict:
		return "", rec.Body.String()
	}
	f.t.Fatalf("%s = %d %s", body, rec.Code, rec.Body)
	return "", ""
}

func (f *filingFixture) want(what, body, says string) string {
	f.t.Helper()
	id, said := f.files(body)
	if (id == "") != (says != "" && !strings.HasPrefix(says, "filed: ")) || !strings.Contains(said, strings.TrimPrefix(says, "filed: ")) {
		f.t.Errorf("%s: filed %q, told %s, want %q", what, id, said, says)
	}
	return id
}

func (f *filingFixture) owner(path, body string) {
	f.t.Helper()
	if rec := call(f.t, f.h, http.MethodPost, path, body, sameOriginFetch); rec.Code >= 300 {
		f.t.Fatalf("%s = %d %s", path, rec.Code, rec.Body)
	}
}

// A proposal of any operation is not filed twice, nor again once the owner turned it down, until they write to the bot:
// the check then names the refusal. Another target or another change is another proposal.
func TestAProposalOfAnyOperationIsFiledOnce(t *testing.T) {
	t.Parallel()
	const def = `"definition":{"host":"host-1","trigger":"manual","project":{"mode":"fixed","directory":"/w/app"},"orchestrator":{"provider":"claude","model":"opus","instructions":"Orchestrate."},"steps":[{"id":"work","kind":"step","title":"Work","instructions":"PROMPT"}]}`
	update := func(wf, prompt string) string {
		return `{"operation":"update","workflowId":"` + wf + `","baseVersion":1,"summary":"S","workflow":{"name":"Docs","description":"","` + strings.TrimPrefix(strings.Replace(def, "PROMPT", prompt, 1), `"`) + `}`
	}
	create := func(name string) string {
		return `{"operation":"create","summary":"S","workflow":{"name":"` + name + `","description":"","` + strings.TrimPrefix(strings.Replace(def, "PROMPT", "Do it.", 1), `"`) + `}`
	}
	// Two items, in either order: the prompt of the second, or when it runs, tells one change from another.
	workflows := func(prompt string, order ...int) func(f *filingFixture) string {
		return func(f *filingFixture) string {
			ids := f.group("workflow")
			items := []string{
				`{"workflowId":"` + ids[0] + `","baseVersion":1,"workflow":` + wfBody(f.t, groupNames[0], groupWorkflow("/w/app", "Read it.")) + `}`,
				`{"workflowId":"` + ids[1] + `","baseVersion":1,"workflow":` + wfBody(f.t, groupNames[1], groupWorkflow("/w/other", prompt)) + `}`,
			}
			return `{"operation":"workflow_update","summary":"` + prompt + `","workflows":[` + items[order[0]] + `,` + items[order[1]] + `]`
		}
	}
	schedules := func(cron string, order ...int) func(f *filingFixture) string {
		return func(f *filingFixture) string {
			ids := f.group("schedule")
			items := []string{
				`{"scheduleId":"` + ids[0] + `","schedule":{"cron":"30 7 * * 1"}}`,
				`{"scheduleId":"` + ids[1] + `","schedule":{"cron":"` + cron + `"}}`,
			}
			return `{"operation":"schedule_update","summary":"` + cron + `","schedules":[` + items[order[0]] + `,` + items[order[1]] + `]`
		}
	}
	for name, c := range map[string]struct{ same, again, other func(f *filingFixture) string }{
		"workflow_update": {workflows("Read it.", 0, 1), workflows("Read it.", 1, 0), workflows("Read it twice.", 0, 1)},
		"schedule_update": {schedules("30 7 * * 2", 0, 1), schedules("30 7 * * 2", 1, 0), schedules("30 8 * * 2", 0, 1)},
		"channel_post": {
			func(*filingFixture) string {
				return `{"operation":"channel_post","summary":"Ask","post":{"channel":"general","topic":"Feed","text":"Ready?"}`
			},
			func(*filingFixture) string {
				return `{"operation":"channel_post","summary":"Again","post":{"channel":"#general","title":"Feed","text":"Ready?"}`
			},
			func(*filingFixture) string {
				return `{"operation":"channel_post","summary":"Ask","post":{"channel":"general","topic":"Feed","text":"When?"}`
			}},
		"delete": {
			func(f *filingFixture) string {
				return `{"operation":"delete","workflowId":"` + f.wf + `","baseVersion":1,"summary":"Old"`
			},
			func(f *filingFixture) string {
				return `{"operation":"delete","workflowId":"` + f.wf + `","baseVersion":1,"summary":"In other words"`
			},
			func(f *filingFixture) string {
				return `{"operation":"delete","workflowId":"` + agentTokenSignoffWorkflow(f.t, f.h, "/w/app") + `","baseVersion":1,"summary":"Old"`
			}},
		"update": {
			func(f *filingFixture) string { return update(f.wf, "Read it.") }, func(f *filingFixture) string { return update(f.wf, "Read it.") },
			func(f *filingFixture) string { return update(f.wf, "Read it twice.") }},
		"create": {
			func(*filingFixture) string { return create("Weekly docs") }, func(*filingFixture) string { return create("Weekly docs") },
			func(*filingFixture) string { return create("Daily docs") }},
		"bot_update": {
			func(*filingFixture) string {
				return `{"operation":"bot_update","botId":"fern","summary":"S","bot":{"role":"Waters it."}`
			},
			func(*filingFixture) string {
				return `{"operation":"bot_update","botSlug":"fern","summary":"T","bot":{"role":"Waters it."}`
			},
			func(*filingFixture) string {
				return `{"operation":"bot_update","botId":"fern","summary":"S","bot":{"role":"Feeds it."}`
			}},
		"bot_update of another": {
			func(*filingFixture) string {
				return `{"operation":"bot_update","botId":"fern","summary":"S","bot":{"role":"Waters it."}`
			},
			func(*filingFixture) string {
				return `{"operation":"bot_update","botId":"fern","summary":"S","bot":{"role":"Waters it."}`
			},
			func(*filingFixture) string {
				return `{"operation":"bot_update","botId":"moss","summary":"S","bot":{"role":"Waters it."}`
			}},
		"bot_delete": {
			func(*filingFixture) string { return `{"operation":"bot_delete","botId":"fern","summary":"S"` }, func(*filingFixture) string { return `{"operation":"bot_delete","botId":"fern","summary":"T"` },
			func(*filingFixture) string { return `{"operation":"bot_delete","botId":"moss","summary":"S"` }},
		"bot_create": {
			func(*filingFixture) string {
				return `{"operation":"bot_create","summary":"S","bot":{"slug":"reed","name":"Reed","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`
			},
			func(*filingFixture) string {
				return `{"operation":"bot_create","summary":"T","bot":{"slug":"reed","name":"Reed","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`
			},
			func(*filingFixture) string {
				return `{"operation":"bot_create","summary":"S","bot":{"slug":"rush","name":"Rush","provider":"claude","model":"m","bgProvider":"claude","bgModel":"m"}`
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFilingFixture(t)
			id := f.want("the first", c.same(f), "filed: not proposed already")
			f.want("the same while it waits", c.again(f), "proposal "+id+" is the same and waits already")
			f.want("another", c.other(f), "filed: not proposed already")
			f.owner("/api/workflow-proposals/"+id+"/reject", `{}`)
			f.want("the same once it was turned down", c.again(f), "the owner turned the same down in proposal "+id)
			f.owner("/api/bots/example-bot/messages", `{"text":"I thought about it again."}`)
			f.want("once they wrote", c.again(f), "filed: turned this down before, in proposal "+id+" at ")
		})
	}
}

// One change to several bots leaves out those it is proposed for already.
func TestAChangeToSeveralBotsLeavesOutWhatWaits(t *testing.T) {
	t.Parallel()
	f := newFilingFixture(t)
	id := f.want("one bot's", `{"operation":"bot_update","botId":"fern","summary":"S","bot":{"role":"Waters it."}`, "filed: not proposed already")
	f.want("both", `{"operation":"bot_update","botIds":["fern","moss"],"summary":"S","bot":{"role":"Waters it."}`, "fern: proposal "+id+" is the same and waits already")
	f.want("the other's", `{"operation":"bot_update","botIds":["moss"],"summary":"S","bot":{"role":"Waters it."}`, "filed: not proposed already")
}

// What a run waits for is part of what is proposed: another wait is another proposal. A launch can wait for runs, which
// the bot is told how to, but for no proposal.
func TestAProposedRunIsComparedWithWhatItWaitsFor(t *testing.T) {
	t.Parallel()
	f := newFilingFixture(t)
	run := func(input, more string) string {
		return `{"operation":"run","workflowId":"` + f.wf + `","input":"` + input + `","repo":"/w/app","summary":"S"` + more
	}
	first := f.want("the first", run("Fix the docs", ""), "filed: not proposed already")
	upstream := startRun(t, f.h, f.wf, "Upstream")
	after := `,"dependsOn":["` + upstream + `"]`
	waits := f.want("after a run", run("Fix the docs", after), "filed: not proposed already")
	f.want("the same wait", run("Fix the docs", after), "proposal "+waits+" is the same and waits already")
	f.want("the same wait, spelled out", run("Fix the docs", after+`,"dependencyCondition":"on_success"`), "proposal "+waits+" is the same and waits already")
	f.want("whatever becomes of it", run("Fix the docs", after+`,"dependencyCondition":"on_any_finish"`), "filed: not proposed already")
	f.want("no wait", run("Fix the docs", ""), "proposal "+first+" is the same and waits already")
	f.want("after a proposal", run("Fix the docs", `,"dependsOn":["`+first+`"]`), "filed: not proposed already")
	f.owner("/api/workflow-proposals/"+waits+"/reject", `{}`)
	f.want("the wait that was turned down", run("Fix the docs", after), "the owner turned the same down in proposal "+waits)
	f.want("another wait after that", run("Fix the docs", `,"dependsOn":["`+upstream+`","`+startRun(t, f.h, f.wf, "Another")+`"]`), "filed: not proposed already")

	pending := f.want("one to look at", run("Look at it", after), "filed: not proposed already")
	behind := f.want("one behind a proposal", run("Look at it", `,"dependsOn":["`+first+`"]`), "filed: not proposed already")
	alone := f.want("one that waits for nothing", run("Look at it", ""), "filed: not proposed already")
	var token struct{ ID string }
	rec := call(t, anon(f.h), http.MethodPost, "/api/bot-turns/"+f.turn+"/agent-session", `{"op":"request","scope":"workflow","scopeValue":"`+f.wf+`","actions":["launch"],"ttl":"1d","reason":"R"}`, hostJSON(f.key))
	m := askCheckIDRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("session = %d %s", rec.Code, rec.Body)
	}
	rec = call(t, anon(f.h), http.MethodPost, "/api/bot-turns/"+f.turn+"/agent-session", `{"op":"request","check":"`+m[1]+`","scope":"workflow","scopeValue":"`+f.wf+`","actions":["launch"],"ttl":"1d","reason":"R"}`, hostJSON(f.key))
	if err := json.Unmarshal(rec.Body.Bytes(), &token); err != nil || token.ID == "" {
		t.Fatalf("session = %d %s", rec.Code, rec.Body)
	}
	f.owner("/api/agent-tokens/"+token.ID+"/approve", `{}`)
	f.want("covered", run("Tidy up", ""), "launch it yourself (`intelligence bot runs launch`)")
	f.want("covered, after a run", run("Tidy up", after), "launch it yourself (`intelligence bot runs launch --after "+upstream+"`)")
	f.want("covered, whatever becomes of it", run("Tidy up", after+`,"dependencyCondition":"on_any_finish"`), "--after "+upstream+" --after-condition on_any_finish")
	f.want("after a proposal, with a grant", run("Tidy up", `,"dependsOn":["`+first+`"]`), "filed: not proposed already")
	for id, says := range map[string]string{pending: "--after " + upstream, behind: "it waits for the owner on its own card", alone: "launch it yourself (`intelligence bot runs launch`)"} {
		rec := call(t, anon(f.h), http.MethodPost, "/api/bot-turns/"+f.turn+"/checks", `{"ask":"A run","requests":["`+id+`"]}`, hostJSON(f.key))
		if !strings.Contains(rec.Body.String(), says) {
			t.Errorf("a check of %s = %s, want %q", id, rec.Body, says)
		}
	}
}
