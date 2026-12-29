package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/cli"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const fixedCommit = "1111111111111111111111111111111111111111"

// fixedLab is a bot with a live session, its host, and the providers that host reaches, which are fakes.
type fixedLab struct {
	*lineUp
	attempt int    // of GitHub Actions run 900
	ended   string // how its later attempt ended
	version int    // of example-skill
	saved   map[int]string
	from    map[int]string                 // provenance
	writes  int                            // provider actions
	loses   bool                           // the provider acts and its answer is lost
	granted func()                         // runs between the grant and the provider's action
	setUp   func(*hostclient.FixedActions) // what else the host is set up with
}

func newFixedLab(t *testing.T) *fixedLab {
	t.Helper()
	l := newLineUp(t)
	rep := wfReport()
	rep.Paseo.Projects = []hostclient.Project{{ID: "p1", Name: "app", Kind: "git", Directory: "/w/app", OriginURL: "https://github.com/acme/app.git"}}
	l.host = sendReport(t, l.h, rep)
	return &fixedLab{lineUp: l, attempt: 1, ended: "success", version: 5, saved: map[int]string{5: "# Example\n\nRead the report first.\nCount every job.\nThen write one line.\n"}, from: map[int]string{}}
}

func (f *fixedLab) engine() *workflow.Engine { return f.h.(*testServer).srv.wf }

func (f *fixedLab) exec(_ context.Context, stdin []byte, name string, args ...string) ([]byte, []byte, error) {
	last := args[len(args)-1]
	say := func(v any) ([]byte, []byte, error) {
		b, err := json.Marshal(v)
		return b, nil, err
	}
	tool := func(v any) ([]byte, []byte, error) {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, nil, err
		}
		return say(map[string]any{"content": []any{map[string]string{"type": "text", "text": string(b)}}})
	}
	lost := func() ([]byte, []byte, error) {
		return nil, []byte("connection reset; Authorization: Bearer " + strings.Repeat("s3cr3t", 8)), errors.New("exit status 1")
	}
	old, now := "2024-01-02T03:04:05Z", time.Now().UTC().Format(time.RFC3339)
	job := func(id, attempt int, name, how, at string) map[string]any {
		return map[string]any{"id": id, "run_attempt": attempt, "name": name, "status": "completed", "conclusion": how, "started_at": at, "completed_at": at}
	}
	switch {
	case name == "gh" && strings.HasSuffix(last, "/jobs/2/rerun"):
		if f.granted != nil {
			f.granted()
		}
		f.writes++
		f.attempt++
		if f.loses {
			return lost()
		}
		return []byte("HTTP/2.0 201 Created\r\nX-Github-Request-Id: AAAA:1\r\n\r\n{}"), nil, nil
	case name == "gh" && strings.Contains(last, "/attempts/1/jobs?"):
		return say(map[string]any{"total_count": 2, "jobs": []any{job(1, 1, "lint", "success", old), job(2, 1, "unit", "failure", old)}})
	case name == "gh" && strings.Contains(last, "/attempts/2/jobs?"):
		return say(map[string]any{"total_count": 2, "jobs": []any{job(11, 2, "lint", "success", old), job(12, 2, "unit", f.ended, now)}})
	case name == "gh":
		how := "failure"
		if f.attempt == 2 {
			how = f.ended
		}
		return say(map[string]any{"id": 900, "status": "completed", "conclusion": how, "run_attempt": f.attempt, "head_sha": fixedCommit, "run_started_at": now})
	case name == "pdw" && args[1] == "skills__skill_read":
		var in struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(stdin, &in); err != nil {
			return nil, nil, err
		}
		if in.Version == 0 {
			in.Version = f.version
		}
		return tool(map[string]any{"name": "example-skill", "version": in.Version, "kind": "procedure", "description": "Use for examples.", "body": f.saved[in.Version]})
	case name == "pdw" && args[1] == "skills__skill_history":
		var vs []any
		for v := range f.saved {
			vs = append(vs, map[string]any{"version": v, "provenance": f.from[v]})
		}
		return tool(map[string]any{"versions": vs})
	case name == "pdw" && args[1] == "skills__skill_edit":
		var in struct {
			Base       int                 `json:"base_version"`
			Provenance string              `json:"provenance"`
			Edits      []map[string]string `json:"edits"`
		}
		if err := json.Unmarshal(stdin, &in); err != nil {
			return nil, nil, err
		}
		if in.Base != f.version {
			b, _, _ := tool(map[string]string{"error": "version conflict: the skill has moved on"})
			return b, nil, errors.New("exit status 1")
		}
		f.writes++
		body := f.saved[f.version]
		for _, e := range in.Edits {
			body = strings.Replace(body, e["old_text"], e["new_text"], 1)
		}
		f.version++
		f.saved[f.version], f.from[f.version] = body, in.Provenance
		if f.loses {
			return lost()
		}
		return tool(map[string]int{"version": f.version})
	}
	return nil, nil, fmt.Errorf("unexpected %s %v", name, args)
}

// next is the host's next command, which has to be a fixed action's.
func (f *fixedLab) next() hostclient.Command {
	f.t.Helper()
	c := f.host.command()
	if c.Kind != hostclient.FixedActionKind {
		f.t.Fatalf("the host was sent %s: a fixed action starts nothing else", c.Kind)
	}
	return c
}

// does carries out c as the host client does, asking the server for the grant.
func (f *fixedLab) does(c hostclient.Command) hostclient.CommandUpdate {
	f.t.Helper()
	fa := &hostclient.FixedActions{Exec: f.exec, Poll: time.Millisecond, Window: 5 * time.Millisecond,
		Grant: hostclient.FixedActionGrant(f.srv.Client(), f.srv.URL, func(context.Context) (string, error) { return f.key, nil })}
	if f.setUp != nil {
		f.setUp(fa)
	}
	res, err := (&hostclient.Watcher{FixedActions: fa}).Execute(f.t.Context(), c)
	raw, merr := json.Marshal(res)
	if merr != nil {
		f.t.Fatal(merr)
	}
	u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded, Result: raw}
	if err != nil {
		u.Status, u.Error = hostclient.CommandFailed, err.Error()
	}
	return u
}

func (f *fixedLab) report(u hostclient.CommandUpdate) {
	f.t.Helper()
	if ack := f.host.call(hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &u}); ack.Error != "" {
		f.t.Fatal(ack.Error)
	}
}

// settle has the host carry out commands until run's action ends.
func (f *fixedLab) settle(run string) {
	f.t.Helper()
	for range 5 {
		if f.action(run, "state") == "ended" {
			return
		}
		f.report(f.does(f.next()))
	}
	f.t.Fatalf("run %s has not ended", run)
}

func (f *fixedLab) action(run, column string) string {
	f.t.Helper()
	return f.scalar(`SELECT coalesce(`+column+`::text, '') FROM workflow_fixed_actions WHERE run_id = $1`, run)
}

const ciRequest = `{"kind":"ci_retry","reason":"The runner lost its disk.","ci":{"repo":"acme/app","commit":"` + fixedCommit + `","run":900,"attempt":1,"job":2}}`
const skillRequest = `{"kind":"skill_edit","reason":"Carried results are no runs.","skill":{"name":"example-skill","version":5,"edits":[{"oldText":"Count every job.","newText":"Count only jobs that ran."}]}}`

type fixedAnswer struct {
	RunID    string `json:"runId"`
	Replayed bool   `json:"replayed"`
	Status   string `json:"status"`
	Message  string `json:"message"`
}

func (f *fixedLab) ask(body string) (int, fixedAnswer, string) {
	f.t.Helper()
	rec := call(f.t, anon(f.h), http.MethodPost, "/api/bot-turns/"+f.turn+"/workflows/"+f.wf+"/actions", body, hostJSON(f.key))
	var a fixedAnswer
	if rec.Code/100 == 2 {
		decodeBotBody(f.t, rec.Body.Bytes(), &a)
	}
	return rec.Code, a, rec.Body.String()
}

func (f *fixedLab) started(body string) string {
	f.t.Helper()
	code, a, raw := f.ask(body)
	if code != http.StatusCreated || a.Replayed {
		f.t.Fatalf("ask = %d %s", code, raw)
	}
	return a.RunID
}

func (f *fixedLab) maintains(on bool) {
	f.t.Helper()
	if rec := call(f.t, f.h, http.MethodPost, "/api/bots/"+f.bot+"/maintains", fmt.Sprintf(`{"skill":"example-skill","maintains":%t}`, on), sameOriginFetch); rec.Code != http.StatusOK {
		f.t.Fatalf("maintains = %d %s", rec.Code, rec.Body)
	}
}

func (f *fixedLab) counts() (runs, writes int) {
	f.t.Helper()
	if err := f.d.Owner.QueryRow(f.t.Context(), `SELECT count(*) FROM workflow_runs`).Scan(&runs); err != nil {
		f.t.Fatal(err)
	}
	return runs, f.writes
}

// wantNoAgent: no project finder, orchestrator, worktree or worker was asked for.
func (f *fixedLab) wantNoAgent() {
	f.t.Helper()
	if n := f.scalar(`SELECT count(*)::text FROM commands WHERE kind <> 'fixed_action'`); n != "0" {
		f.t.Errorf("%s commands other than the fixed action were queued", n)
	}
	if n := f.scalar(`SELECT count(*)::text FROM workflow_runs WHERE orchestrator_id <> '' OR project_agent_id <> '' OR workspace_id <> ''`); n != "0" {
		f.t.Errorf("%s runs have an agent or a worktree", n)
	}
}

// The two retries and the skill edit that used to be made in a turn, each as one run and one provider action.
func TestFixedActionsReplayWhatBotsDidInTheirTurns(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		body, ended, outcome, status string
		want                         []string
	}{
		"a CI retry that passes":      {ciRequest, "success", "succeeded", "succeeded", []string{"Attempt 2 ended as success", "unit (success)", "1 earlier success was carried over"}},
		"a CI retry that fails again": {ciRequest, "failure", "failed", "failed", []string{"Attempt 2 ended as failure", "unit (failure)"}},
		"a skill edit":                {skillRequest, "", "succeeded", "succeeded", []string{"example-skill is at version 6", "exactly the reviewed edit"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixedLab(t)
			f.ended = c.ended
			f.maintains(true)
			run := f.started(c.body)
			if got := f.status(run); got != "running" || f.writes != 0 {
				t.Fatalf("at once: %s, %d provider actions", got, f.writes)
			}
			f.settle(run)
			if runs, writes := f.counts(); runs != 1 || writes != 1 {
				t.Errorf("%d runs, %d provider actions, want one of each", runs, writes)
			}
			if got := f.status(run); got != c.status || f.action(run, "outcome") != c.outcome {
				t.Errorf("the run %s, the action %s", got, f.action(run, "outcome"))
			}
			wantAll(t, "summary", f.action(run, "summary"), c.want...)
			f.wantNoAgent()
			// Who, in which turn, by which authority, when, and what the provider said are one row.
			if got := f.scalar(`SELECT (a.bot_id = r.owner_bot_id AND a.bot_turn_id::text = $2 AND a.agent_token_id = a.granted_token_id AND a.requested_at <= a.granted_at
				AND a.granted_at <= a.dispatched_at AND a.dispatched_at <= a.ended_at AND a.receipt <> '{}' AND a.reason <> '' AND r.agent_token_id = a.agent_token_id)::text
				FROM workflow_fixed_actions a JOIN workflow_runs r ON r.id = a.run_id WHERE a.run_id = $1`, run, f.turn); got != "true" {
				t.Error("the record does not hold the request, its authority, times and receipt together")
			}
			// The bot is woken with the outcome, by the run's own end.
			if _, err := f.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET finished_at = finished_at - interval '2 minutes' WHERE id = $1`, run); err != nil {
				t.Fatal(err)
			}
			if err := f.h.(*testServer).srv.botEngine.Pass(t.Context()); err != nil {
				t.Fatal(err)
			}
			told := f.told(run)
			if len(told) != 1 {
				t.Fatalf("the bot was woken %d times", len(told))
			}
			wantAll(t, "the wake", told[0], c.want[0])
			// The run page says that no agent works on it, and offers no retry.
			page := get(t, f.h, "/workflow-runs/"+run, nil).Body.String()
			wantAll(t, "the run page", page, "its one step is fixed")
			for _, not := range []string{`id="retry"`, `id="nothing-ran"`, `id="additional-input"`, `id="follow-up-input"`} {
				if strings.Contains(page, not) {
					t.Errorf("the run page has %s", not)
				}
			}
		})
	}
}

func TestFixedActionRefusesStaleAndUnauthorizedInput(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	replace := func(body, from, to string) string { return strings.Replace(body, from, to, 1) }
	for name, c := range map[string]struct {
		body string
		code int
		says string
	}{
		"a skill nobody maintains":  {skillRequest, http.StatusForbidden, "no bot is recorded"},
		"another repository":        {replace(ciRequest, "acme/app", "acme/other"), http.StatusForbidden, "not a repository"},
		"no reason":                 {replace(ciRequest, "The runner lost its disk.", " "), http.StatusBadRequest, "reason"},
		"no failed job":             {replace(ciRequest, `"job":2`, `"job":0`), http.StatusBadRequest, "job"},
		"a command":                 {replace(ciRequest, `"kind"`, `"command":"make","kind"`), http.StatusBadRequest, "command"},
		"another kind":              {replace(ciRequest, "ci_retry", "deploy"), http.StatusBadRequest, "unknown fixed action"},
		"a secret in the reason":    {replace(ciRequest, "The runner lost its disk.", "ghp_"+strings.Repeat("a", 36)), http.StatusBadRequest, "secret"},
		"a skill's files":           {replace(skillRequest, `"oldText"`, `"putFile":{},"oldText"`), http.StatusBadRequest, "putFile"},
		"a tag for a field":         {replace(skillRequest, `"oldText"`, `"field":"tags","oldText"`), http.StatusBadRequest, "ordinary"},
		"a skill with no old text":  {replace(skillRequest, "Count every job.", ""), http.StatusBadRequest, "oldText"},
		"a skill as a path to it":   {replace(skillRequest, "example-skill", "../example-skill"), http.StatusBadRequest, "name"},
		"a request of nothing else": {`{"kind":"ci_retry","reason":"x"}`, http.StatusBadRequest, "needs ci"},
	} {
		if code, _, raw := f.ask(c.body); code != c.code || !strings.Contains(raw, c.says) {
			t.Errorf("%s = %d %s, want %d saying %q", name, code, raw, c.code, c.says)
		}
	}
	if runs, writes := f.counts(); runs != 0 || writes != 0 {
		t.Fatalf("%d runs, %d provider actions after refusals", runs, writes)
	}
	if got := f.scalar(`SELECT count(*)::text FROM agent_approval_token_uses WHERE NOT allowed AND bot_turn_id = $1`, f.turn); got == "0" {
		t.Error("refusals are not recorded")
	}
	if got := f.scalar(`SELECT count(*)::text FROM agent_approval_token_uses WHERE refusal LIKE '%ghp_aaaa%'`); got != "0" {
		t.Error("a refusal holds the secret")
	}

	// Stale: the provider has moved on. The run says so, sends nothing, and does not hold the request.
	f.attempt = 2
	run := f.started(ciRequest)
	f.settle(run)
	if f.action(run, "outcome") != "refused" || f.status(run) != "failed" || f.writes != 0 || f.action(run, "granted_at") != "" {
		t.Fatalf("stale: %s, %d provider actions", f.action(run, "outcome"), f.writes)
	}
	f.attempt = 1
	again := f.started(ciRequest)
	if again == run {
		t.Fatal("a request that was never sent holds its place")
	}

	// Another bot maintains the skill: the edit goes to it.
	other, _ := startedBotTurn(t, f.h, "bot-beta")
	if rec := call(t, f.h, http.MethodPost, "/api/bots/"+other.ID+"/maintains", `{"skill":"example-skill","maintains":true}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("maintains = %d %s", rec.Code, rec.Body)
	}
	if code, _, raw := f.ask(skillRequest); code != http.StatusForbidden || !strings.Contains(raw, "bot-beta") {
		t.Errorf("an edit of another's skill = %d %s", code, raw)
	}
	// A bot does not make itself one: neither its turn's host key nor its session sets it.
	if rec := call(t, anon(f.h), http.MethodPost, "/api/bots/"+f.bot+"/maintains", `{"skill":"example-skill","maintains":true}`, hostJSON(f.key)); rec.Code != http.StatusUnauthorized {
		t.Errorf("a host key records a maintainer = %d %s", rec.Code, rec.Body)
	}
}

func TestFixedActionOfTwoCallersAtOnceIsOneRun(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	const callers = 8
	answers := make([]fixedAnswer, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			body := strings.Replace(ciRequest, "lost its disk", fmt.Sprintf("lost its disk %d", i), 1)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+"/api/bot-turns/"+f.turn+"/workflows/"+f.wf+"/actions", strings.NewReader(body))
			if err != nil {
				t.Error(err)
				return
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+f.key)
			res, err := f.srv.Client().Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = res.Body.Close() }()
			if err := json.NewDecoder(res.Body).Decode(&answers[i]); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	first := 0
	for _, a := range answers {
		if a.RunID == "" || a.RunID != answers[0].RunID {
			t.Fatalf("answers differ: %+v", answers)
		}
		if !a.Replayed {
			first++
		}
	}
	if first != 1 {
		t.Errorf("%d callers were told that they started it", first)
	}
	f.settle(answers[0].RunID)
	if runs, writes := f.counts(); runs != 1 || writes != 1 {
		t.Fatalf("%d runs, %d provider actions", runs, writes)
	}
	// Later, and after a restart, it is still that run.
	if code, a, raw := f.ask(ciRequest); code != http.StatusOK || !a.Replayed || a.RunID != answers[0].RunID || a.Status != "succeeded" {
		t.Errorf("asked again = %d %s", code, raw)
	}
	if code, _, raw := f.ask(strings.Replace(ciRequest, fixedCommit, strings.Repeat("2", 40), 1)); code != http.StatusBadRequest {
		t.Errorf("the same job of another commit = %d %s", code, raw)
	}
	if runs, writes := f.counts(); runs != 1 || writes != 1 {
		t.Fatalf("%d runs, %d provider actions after asking again", runs, writes)
	}
}

func TestFixedActionWaitsForNoBusyClaim(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	f.maintains(true)
	other, _ := f.launch("--input", "Rewrite the skill")
	if _, err := f.d.Owner.Exec(t.Context(), `INSERT INTO workflow_run_claims (run_id, account_id, deliverable, claimed_at) SELECT id, account_id, 'shared skill example-skill', now() FROM workflow_runs WHERE id = $1`, other); err != nil {
		t.Fatal(err)
	}
	if code, _, raw := f.ask(skillRequest); code != http.StatusConflict || !strings.Contains(raw, other) {
		t.Fatalf("ask = %d %s", code, raw)
	}
	if runs, writes := f.counts(); runs != 1 || writes != 0 {
		t.Fatalf("%d runs, %d provider actions", runs, writes)
	}
}

// What a bot may do is checked again as its host is about to act.
func TestFixedActionAuthorityIsCheckedAgainBeforeActing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ sql, says string }{
		"the session expired":             {`UPDATE agent_approval_tokens SET expires_at = now() - interval '1 second'`, "session has ended"},
		"the session was revoked":         {`UPDATE agent_approval_tokens SET revoked_at = now(), revoked_by = 'account:example'`, "session has ended"},
		"the session no longer launches":  {`UPDATE agent_approval_tokens SET actions = '{input}'`, "does not allow launch"},
		"another repository only":         {`UPDATE agent_approval_tokens SET launch_repos = '{github.com/acme/other}'`, "launches only in"},
		"the bot was paused":              {`UPDATE bots SET status = 'paused'`, "paused"},
		"the bot maintains it no more":    {`DELETE FROM skill_maintainers`, "maintain"},
		"the run was canceled":            {`UPDATE workflow_runs SET status = 'canceled', finished_at = now()`, "over"},
		"the workflow was deleted":        {`UPDATE workflows SET deleted_at = now()`, "deleted"},
		"the command is no longer theirs": {`UPDATE workflow_fixed_actions SET command_id = gen_random_uuid()`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixedLab(t)
			f.maintains(true)
			run := f.started(skillRequest)
			if name == "another repository only" {
				run = f.started(ciRequest)
				f.next() // the skill's
			}
			cmd := f.next()
			if _, err := f.d.Owner.Exec(t.Context(), c.sql); err != nil {
				t.Fatal(err)
			}
			f.report(f.does(cmd))
			if f.writes != 0 || f.action(run, "granted_at") != "" {
				t.Fatalf("it acted: %d provider actions", f.writes)
			}
			if c.says != "" && (f.action(run, "outcome") != "refused" || !strings.Contains(f.action(run, "summary"), c.says)) {
				t.Errorf("outcome %s: %s", f.action(run, "outcome"), f.action(run, "summary"))
			}
		})
	}
}

// The host dies right after the provider acted: its result never comes, and the command comes to it again.
func TestFixedActionCrashAfterDispatchDoesNotActTwice(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"ci": ciRequest, "skill": skillRequest} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixedLab(t)
			f.maintains(true)
			run := f.started(body)
			cmd := f.next()
			f.does(cmd) // and is not reported
			if f.writes != 1 {
				t.Fatalf("%d provider actions", f.writes)
			}
			f.report(f.does(cmd))
			f.settle(run)
			if f.writes != 1 || f.action(run, "outcome") != "succeeded" {
				t.Fatalf("%d provider actions, outcome %s: %s", f.writes, f.action(run, "outcome"), f.action(run, "summary"))
			}
		})
	}
}

// The host never comes back with an answer: the expired command is followed by looks, not by another try.
func TestFixedActionLostHostIsLookedUpNotRepeated(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	run := f.started(ciRequest)
	f.does(f.next())
	later := time.Now().Add(11 * time.Minute)
	f.engine().Now = func() time.Time { return later }
	for range 2 { // the second pass changes nothing
		if err := f.engine().ReconcileFixedActions(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if f.action(run, "state") != "granted" || f.action(run, "command_id") != "" {
		t.Fatalf("state %s, command %q", f.action(run, "state"), f.action(run, "command_id"))
	}
	later = later.Add(2 * time.Minute)
	if err := f.engine().ReconcileFixedActions(t.Context()); err != nil {
		t.Fatal(err)
	}
	cmd := f.next()
	if !strings.Contains(string(cmd.Args), `"follow"`) {
		t.Fatalf("the host was asked for %s", cmd.Args)
	}
	f.report(f.does(cmd))
	f.settle(run)
	if f.writes != 1 || f.action(run, "outcome") != "succeeded" {
		t.Fatalf("%d provider actions, outcome %s", f.writes, f.action(run, "outcome"))
	}
	// And one that was never let act ends with nothing sent.
	f.maintains(true)
	run = f.started(skillRequest)
	f.next()
	later = later.Add(11 * time.Minute)
	if err := f.engine().ReconcileFixedActions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.action(run, "outcome") != "refused" || f.writes != 1 {
		t.Fatalf("outcome %s, %d provider actions", f.action(run, "outcome"), f.writes)
	}
}

// Its host is a burst devbox that is torn down: no agent is started for it at home, and it ends by itself.
func TestFixedActionOnATornDownDevboxStartsNoAgentAtHome(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	run := f.started(ciRequest)
	f.next()
	keyOf(t, f.h, "host-2")
	for _, sql := range []string{
		`INSERT INTO hosts (name, last_seen, projects) VALUES ('host-2', now(), '[{"directory":"/w/app","name":"app","kind":"git"}]')
			ON CONFLICT (name) DO UPDATE SET projects = excluded.projects`,
		`UPDATE hosts SET ephemeral = true, draining = true WHERE name = 'host-1'`,
	} {
		if _, err := f.d.Owner.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.engine().EvacuateFromDevbox(t.Context(), f.h.(*testServer).acct.ID, run, "the devbox is at its cap"); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(`SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, run); got != "running on host-1" {
		t.Errorf("the run is %s, want running on host-1", got)
	}
	later := time.Now().Add(11 * time.Minute)
	f.engine().Now = func() time.Time { return later }
	if err := f.engine().ReconcileFixedActions(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := f.scalar(`SELECT status || ' on ' || host FROM workflow_runs WHERE id = $1`, run); got != "failed on host-1" || f.action(run, "outcome") != "refused" || f.writes != 0 {
		t.Errorf("the run is %s, outcome %s, %d provider actions", got, f.action(run, "outcome"), f.writes)
	}
	f.wantNoAgent()
}

// The provider acted and its answer was lost, with a credential in what the tool printed.
func TestFixedActionLostAnswerIsReconciledAndRedacted(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"ci": ciRequest, "skill": skillRequest} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixedLab(t)
			f.maintains(true)
			f.loses = true
			run := f.started(body)
			f.settle(run)
			if f.writes != 1 || f.action(run, "outcome") != "succeeded" || f.action(run, "dispatched_at") != "" {
				t.Fatalf("%d provider actions, outcome %s, dispatched %q", f.writes, f.action(run, "outcome"), f.action(run, "dispatched_at"))
			}
			if got := f.scalar(`SELECT (SELECT count(*) FROM commands WHERE result::text || error LIKE '%s3cr3t%')
				+ (SELECT count(*) FROM workflow_run_events WHERE text LIKE '%s3cr3t%')
				+ (SELECT count(*) FROM workflow_fixed_actions WHERE summary || receipt::text LIKE '%s3cr3t%') || ''`); got != "0" {
				t.Errorf("%s records hold the credential", got)
			}
		})
	}
}

func TestFixedSkillEditConflictsAndNoOp(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	f.maintains(true)
	// Somebody else saves a version between this host's check and its edit.
	run := f.started(skillRequest)
	cmd := f.next()
	inner := f.exec
	w := &hostclient.FixedActions{Exec: inner, Grant: func(context.Context, string, string) error {
		if g, err := f.engine().GrantFixedAction(t.Context(), f.h.(*testServer).acct.ID, "host-1", run, cmd.ID); err != nil || !g.Granted {
			t.Errorf("grant = %+v %v", g, err)
		}
		f.version++
		f.saved[f.version], f.from[f.version] = f.saved[5]+"Another line.\n", "somebody/else"
		return nil
	}}
	var args hostclient.FixedActionArgs
	if err := json.Unmarshal(cmd.Args, &args); err != nil {
		t.Fatal(err)
	}
	res, err := w.Do(t.Context(), cmd.ID, args)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(hostclient.CommandResult{FixedAction: &res})
	if err != nil {
		t.Fatal(err)
	}
	f.report(hostclient.CommandUpdate{ID: cmd.ID, Status: hostclient.CommandSucceeded, Result: raw})
	if f.writes != 0 || f.action(run, "outcome") != "failed" || !strings.Contains(f.action(run, "summary"), "conflict") {
		t.Fatalf("%d provider actions, %s: %s", f.writes, f.action(run, "outcome"), f.action(run, "summary"))
	}
	// An edit that changes nothing sends nothing, and the run succeeds.
	same := `{"kind":"skill_edit","reason":"Nothing.","skill":{"name":"example-skill","version":6,"edits":[{"oldText":"Count every job.","newText":"Count every job."}]}}`
	run = f.started(same)
	f.settle(run)
	if f.writes != 0 || f.action(run, "outcome") != "unchanged" || f.status(run) != "succeeded" {
		t.Fatalf("%d provider actions, %s", f.writes, f.action(run, "outcome"))
	}
}

// Off, nothing starts and nothing that has not acted yet acts. What was sent is followed to its end, its record
// stays, and an ordinary launch works.
func TestFixedActionsOffKeepsReceiptsAndWatches(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	f.maintains(true)
	sent, waits := f.started(ciRequest), f.started(skillRequest)
	first, second := f.next(), f.next()
	f.report(f.does(first))
	if f.action(sent, "state") != "granted" || f.writes != 1 {
		t.Fatalf("state %s, %d provider actions", f.action(sent, "state"), f.writes)
	}
	f.engine().FixedActionsOff = true
	f.report(f.does(second))
	if f.writes != 1 || f.action(waits, "outcome") != "refused" {
		t.Fatalf("%d provider actions, outcome %s", f.writes, f.action(waits, "outcome"))
	}
	f.settle(sent)
	if f.action(sent, "outcome") != "succeeded" || !strings.Contains(f.action(sent, "receipt"), "AAAA:1") {
		t.Fatalf("outcome %s, receipt %s", f.action(sent, "outcome"), f.action(sent, "receipt"))
	}
	if code, _, raw := f.ask(skillRequest); code != http.StatusConflict || !strings.Contains(raw, "ordinary run") {
		t.Errorf("ask while off = %d %s", code, raw)
	}
	if code, a, _ := f.ask(ciRequest); code != http.StatusOK || a.RunID != sent {
		t.Errorf("the run that has it = %d %+v", code, a)
	}
	f.launch("--input", "An ordinary job")
}

// No agent works on such a run, so nothing meant for one reaches it, and saving its workflow does not start it
// anew as an ordinary run.
func TestFixedActionRunTakesNoMovesInputOrRetries(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	run := f.started(ciRequest)
	if code, msg := move(t, f.h, f.key, run, map[string]string{"move": "next", "summary": "x"}); code != http.StatusConflict {
		t.Errorf("move = %d %s", code, msg)
	}
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/input", `{"text":"Hurry"}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("input = %d %s", rec.Code, rec.Body)
	}
	if err := f.engine().ReconcileStalls(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.ended = "failure"
	f.settle(run)
	if rec := call(t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/retry", `{}`, sameOriginFetch); rec.Code != http.StatusConflict {
		t.Errorf("retry = %d %s", rec.Code, rec.Body)
	}
	d := workflow.Definition{Host: "host-1", Trigger: workflow.TriggerManual, Project: workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "opus", Instructions: "Orchestrate."},
		Steps:        []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build it: {{input}}."}}}
	if _, err := f.engine().UpdateWorkflow(t.Context(), f.h.(*testServer).acct.ID, f.wf, "Task", "for a test", d); err != nil {
		t.Fatal(err)
	}
	if runs, writes := f.counts(); runs != 1 || writes != 1 {
		t.Errorf("%d runs, %d provider actions", runs, writes)
	}
	f.wantNoAgent()
}

// another starts an ordinary run, and returns what its orchestrator claims with.
func (f *fixedLab) another() func(what string) (int, string) {
	f.t.Helper()
	run, _ := f.launch("--input", "Do it by hand")
	if _, err := f.d.Owner.Exec(f.t.Context(), `UPDATE workflow_runs SET status = 'running', orchestrator_id = 'orch-other', pending_command = NULL WHERE id = $1`, run); err != nil {
		f.t.Fatal(err)
	}
	return func(what string) (int, string) {
		return move(f.t, f.h, f.key, run, map[string]string{"move": "claim", "deliverable": what})
	}
}

func (f *fixedLab) cancel(run string) (int, string) {
	f.t.Helper()
	rec := call(f.t, f.h, http.MethodPost, "/api/workflow-runs/"+run+"/cancel", `{}`, sameOriginFetch)
	return rec.Code, rec.Body.String()
}

// wokenWith is what the bot is woken with for run, which has ended, as if that was a while ago.
func (f *fixedLab) wokenWith(run string) string {
	f.t.Helper()
	if _, err := f.d.Owner.Exec(f.t.Context(), `UPDATE workflow_runs SET finished_at = finished_at - interval '2 minutes' WHERE id = $1`, run); err != nil {
		f.t.Fatal(err)
	}
	if err := f.h.(*testServer).srv.botEngine.Pass(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	told := f.told(run)
	if len(told) != 1 {
		f.t.Fatalf("the bot was woken %d times, want once: %q", len(told), told)
	}
	return told[0]
}

// Once a run was let act, neither its owner nor its bot cancels it: it goes on to its end, its claim with it, and
// the bot is woken with what came of it.
func TestFixedActionCanceledAfterDispatchKeepsItsRecord(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ body, ended, outcome, status, says, claim string }{
		"ci": {ciRequest, "success", "succeeded", "succeeded", "Attempt 2 ended as success", "https://github.com/acme/app/actions/runs/900"},
		"ci that fails again": {ciRequest, "failure", "failed", "failed", "Attempt 2 ended as failure",
			"https://github.com/acme/app/actions/runs/900"},
		"skill": {skillRequest, "", "succeeded", "succeeded", "exactly the reviewed edit", "shared skill example-skill"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixedLab(t)
			f.maintains(true)
			f.ended, f.loses = c.ended, true // so that the skill's edit is followed too
			run := f.started(c.body)
			f.report(f.does(f.next()))
			if f.action(run, "state") != "granted" || f.writes != 1 {
				t.Fatalf("state %s, %d provider actions", f.action(run, "state"), f.writes)
			}
			if code, raw := f.cancel(run); code != http.StatusConflict || !strings.Contains(raw, "let act") {
				t.Errorf("the owner's cancel = %d %s", code, raw)
			}
			rec := call(t, anon(f.h), http.MethodPost, "/api/bot-turns/"+f.turn+"/runs/"+run+"/cancel", `{"text":"Not needed"}`, hostJSON(f.key))
			if rec.Code != http.StatusConflict {
				t.Errorf("the bot's cancel = %d %s", rec.Code, rec.Body)
			}
			if f.status(run) != "running" {
				t.Fatalf("the run is %s", f.status(run))
			}
			claims := f.another()
			if code, msg := claims(c.claim); code != http.StatusConflict || !strings.Contains(msg, run) {
				t.Errorf("another run's claim meanwhile = %d %s", code, msg)
			}
			for f.action(run, "state") != "ended" {
				if cmd := f.host.command(); cmd.Kind == hostclient.FixedActionKind {
					f.report(f.does(cmd))
				}
			}
			if f.status(run) != c.status || f.action(run, "outcome") != c.outcome || f.writes != 1 {
				t.Fatalf("the run %s, the action %s, %d provider actions", f.status(run), f.action(run, "outcome"), f.writes)
			}
			if code, msg := claims(c.claim); code != http.StatusOK {
				t.Errorf("another run's claim once it ended = %d %s", code, msg)
			}
			wantAll(t, "the wake", f.wokenWith(run), c.says)
			if code, a, _ := f.ask(c.body); code != http.StatusOK || a.RunID != run {
				t.Errorf("asked again = %d %+v", code, a)
			}
		})
	}
}

// Before that a cancel ends both at once: nothing is sent, and the claim and the request are free.
func TestFixedActionCanceledBeforeTheGrantSendsNothing(t *testing.T) {
	t.Parallel()
	for name, body := range map[string]string{"ci": ciRequest, "skill": skillRequest} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixedLab(t)
			f.maintains(true)
			f.canceledBeforeTheGrant(body)
		})
	}
}

func (f *fixedLab) canceledBeforeTheGrant(body string) {
	f.t.Helper()
	run := f.started(body)
	cmd := f.next()
	if code, raw := f.cancel(run); code/100 != 2 {
		f.t.Fatalf("cancel = %d %s", code, raw)
	}
	if f.status(run) != "canceled" || f.action(run, "outcome") != "refused" || f.action(run, "holds") != "false" {
		f.t.Fatalf("the run %s, the action %q, holds %s", f.status(run), f.action(run, "outcome"), f.action(run, "holds"))
	}
	again := f.started(body) // which takes the same claim
	if again == run {
		f.t.Fatal("the canceled run still has the request")
	}
	f.report(f.does(cmd)) // the host had it already
	if f.writes != 0 || f.action(run, "granted_at") != "" || f.status(run) != "canceled" {
		f.t.Fatalf("%d provider actions, granted %q, the run %s", f.writes, f.action(run, "granted_at"), f.status(run))
	}
	wantAll(f.t, "the wake", f.wokenWith(run), "The owner canceled run "+run+". Do not start it again unless they ask.")
}

func TestFixedActionCommandIsNotForTheCommandsAPI(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	body := `{"kind":"fixed_action","args":{"runId":"11111111-2222-4333-8444-555555555555","kind":"ci_retry","phase":"start","ci":{"repo":"acme/app","commit":"` + fixedCommit + `","run":900,"attempt":1,"job":2}}}`
	if rec := call(t, f.h, http.MethodPost, "/api/hosts/host-1/commands", body, sameOriginFetch); rec.Code != http.StatusBadRequest {
		t.Fatalf("commands API = %d %s", rec.Code, rec.Body)
	}
}

func TestFixedActionFromTheCommandLine(t *testing.T) {
	t.Parallel()
	f := newFixedLab(t)
	env := map[string]string{"HOST_SERVER": f.srv.URL, "HOST_KEY_FILE": f.hostKeyFile, "HOME": t.TempDir()}
	cli := func(args ...string) (int, string, string) {
		var out, errb strings.Builder
		code := cli.BotCLI(t.Context(), args, func(k string) string { return env[k] }, strings.NewReader(ciRequest), &out, &errb, f.srv.Client())
		return code, out.String(), errb.String()
	}
	code, out, errOut := cli("runs", "action", "--turn", f.turn, "--workflow", f.wf, "--input", "-")
	if code != 0 || !strings.Contains(out, "with no agent") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if code, _, errOut := cli("runs", "action", "--turn", f.turn, "--workflow", f.wf, "--input", `{"kind":"ci_retry","shell":"x"}`); code != 2 || !strings.Contains(errOut, "shell") {
		t.Errorf("an unknown field: exit %d %s", code, errOut)
	}
	if code, _, _ := cli("maintains", "bot-alpha", "example-skill", "on"); code == 0 {
		t.Error("maintains worked without an agent approval token")
	}
}
