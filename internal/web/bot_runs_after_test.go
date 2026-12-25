package web

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/zachlatta/intelligence/internal/dbtest"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// lineUp is a bot in a running turn, with a live agent session that launches wf, and the CLI as its
// agent runs it.
type lineUp struct {
	t            *testing.T
	h            http.Handler
	d            dbtest.DB
	host         *rawHost
	key          string
	wf, bot      string
	turn         string
	srv          *httptest.Server
	hostKeyFile  string
	turnRunsPath string
}

func newLineUp(t *testing.T) *lineUp {
	t.Helper()
	h, d := dbServer(t)
	l := &lineUp{t: t, h: h, d: d, host: sendReport(t, h, wfReport()), key: keyOf(t, h, "host-1")}
	l.wf = createWorkflow(t, h, workflow.Definition{
		Host:         "host-1",
		Trigger:      workflow.TriggerManual,
		Project:      workflow.Project{Mode: workflow.ProjectFixed, Directory: "/w/app"},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "opus", Instructions: "Orchestrate."},
		Steps:        []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."}},
	})
	b, turn := startedBotTurn(t, h, "bot-alpha")
	l.bot, l.turn, l.turnRunsPath = b.ID, turn, "/api/bot-turns/"+turn+"/workflows/"+l.wf+"/runs"
	rec := call(t, anon(h), http.MethodPost, "/api/bot-turns/"+turn+"/agent-session",
		`{"op":"request","scope":"workflow","scopeValue":"`+l.wf+`","actions":["launch"],"ttl":"7d","reason":"Line up the docs jobs"}`, hostJSON(l.key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("session request = %d %s", rec.Code, rec.Body)
	}
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	if rec := call(t, h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve session = %d %s", rec.Code, rec.Body)
	}
	l.srv = serve(t, h)
	l.hostKeyFile = filepath.Join(t.TempDir(), "host.key")
	if err := os.WriteFile(l.hostKeyFile, []byte(l.key), 0o600); err != nil {
		t.Fatal(err)
	}
	return l
}

// cli is `intelligence bot runs launch --turn <turn> --workflow <wf> args...`.
func (l *lineUp) cli(args ...string) (int, string, string) {
	l.t.Helper()
	env := map[string]string{"HOST_SERVER": l.srv.URL, "HOST_KEY_FILE": l.hostKeyFile, "HOME": l.t.TempDir()}
	var out, errb bytes.Buffer
	code := workflow.BotCLI(l.t.Context(), append([]string{"runs", "launch", "--turn", l.turn, "--workflow", l.wf}, args...),
		func(k string) string { return env[k] }, strings.NewReader(""), &out, &errb, l.srv.Client())
	return code, out.String(), errb.String()
}

var launchedRunRe = regexp.MustCompile(`Launched run ([0-9a-f-]{36})`)

// launch launches a run with the CLI and returns its id and what the CLI said.
func (l *lineUp) launch(args ...string) (string, string) {
	l.t.Helper()
	code, out, errOut := l.cli(args...)
	m := launchedRunRe.FindStringSubmatch(out)
	if code != 0 || m == nil {
		l.t.Fatalf("launch %v: exit %d\n%s%s", args, code, out, errOut)
	}
	return m[1], out
}

func (l *lineUp) scalar(sql string, args ...any) string {
	l.t.Helper()
	var s string
	if err := l.d.Owner.QueryRow(l.t.Context(), sql, args...).Scan(&s); err != nil {
		l.t.Fatalf("%s: %v", sql, err)
	}
	return s
}

func (l *lineUp) status(run string) string {
	l.t.Helper()
	return l.scalar(`SELECT status FROM workflow_runs WHERE id = $1`, run)
}

// end lets run's orchestrator start and make its last move: done, or fail.
func (l *lineUp) end(run, how, why string) {
	l.t.Helper()
	for l.scalar(`SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run) == "" {
		cmd := l.host.command() // another run's start, or tidying up after one that ended, may come first
		of := l.scalar(`SELECT coalesce((SELECT id::text FROM workflow_runs WHERE pending_command = $1), 'no-run-00')`, cmd.ID)
		succeed(l.t, l.host, cmd, `{"workspaceId":"w-`+of[:8]+`","agentId":"orch-`+of[:8]+`"}`)
	}
	if code, msg := move(l.t, l.h, l.key, run, map[string]string{"move": how, "summary": why, "why": why}); code != http.StatusOK {
		l.t.Fatalf("%s = %d %s", how, code, msg)
	}
}

// told is what the bot was told of run by Intelligence, each message in order.
func (l *lineUp) told(run string) []string {
	l.t.Helper()
	rows, err := l.d.Owner.Query(l.t.Context(), `SELECT body FROM bot_messages WHERE bot_id = $1 AND origin_class = 'system' AND author = 'intelligence'
		AND body LIKE '%' || $2 || '%' ORDER BY id`, l.bot, run)
	if err != nil {
		l.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			l.t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		l.t.Fatal(err)
	}
	return out
}

func wantAll(t *testing.T, what, text string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, text)
		}
	}
}

// TestBotLinesUpRunsThatStartByThemselves: with --after a bot launches A, B after A and C after B in
// one turn. Each says what it waits for. B starts by itself when A succeeds; when B fails, C is
// blocked and the bot is told so once, in the thread it launched C from, with what it can do.
func TestBotLinesUpRunsThatStartByThemselves(t *testing.T) {
	t.Parallel()
	l := newLineUp(t)
	a, out := l.launch("--input", "Job A")
	if strings.Contains(out, "waits for") {
		t.Errorf("a run with no --after says it waits:\n%s", out)
	}
	b, out := l.launch("--input", "Job B", "--after", a[:13])
	wantAll(t, "launch of B", out, "waits for", a, "on_success", "waiting_dependency", "starts by itself")
	if got := l.status(b); got != "waiting_dependency" {
		t.Fatalf("B = %s, want waiting_dependency", got)
	}
	c, out := l.launch("--input", "Job C", "--after", strings.ToUpper(b))
	wantAll(t, "launch of C", out, b, "on_success")
	// D waits on two runs, however they end.
	d, out := l.launch("--input", "Job D", "--after", a, "--after", b, "--after-condition", "on_any_finish")
	wantAll(t, "launch of D", out, a, b, "on_any_finish")

	// The run page shows what C waits for.
	wantAll(t, "C's page", get(t, l.h, "/workflow-runs/"+c, nil).Body.String(), `id="waiting-dependency-note"`, `id="dependencies"`, "/workflow-runs/"+b, "on_success")

	l.end(a, "done", "Built A")
	if got := l.status(b); got != "starting" && got != "queued" {
		t.Fatalf("after A succeeded, B = %s, want it to start by itself", got)
	}
	if got := l.status(c); got != "waiting_dependency" {
		t.Fatalf("after A succeeded, C = %s, want waiting_dependency", got)
	}
	if n := len(l.told(c)); n != 0 {
		t.Fatalf("the bot was told of C %d times before anything failed", n)
	}
	// The turn that launched them is over long before.
	if rec := call(t, anon(l.h), http.MethodPost, "/api/bot-turns/"+l.turn+"/done", `{}`, hostJSON(l.key)); rec.Code != http.StatusOK {
		t.Fatalf("done = %d %s", rec.Code, rec.Body)
	}

	l.end(b, "fail", "The example build broke")
	if got := l.status(c); got != "dependency_blocked" {
		t.Fatalf("after B failed, C = %s, want dependency_blocked", got)
	}
	if got := l.status(d); got != "starting" && got != "queued" {
		t.Fatalf("after B failed, D (on_any_finish) = %s, want it to start by itself", got)
	}
	for range 2 {
		if err := l.h.(*testServer).srv.wf.ReconcileDependencies(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	told := l.told(c)
	if len(told) != 1 {
		t.Fatalf("the bot was told of C %d times, want once: %q", len(told), told)
	}
	wantAll(t, "what the bot is told", told[0], c, b[:8], "The example build broke", "intelligence bot runs launch", "intelligence bot runs cancel --run "+c)
	if n := len(l.told(d)); n != 0 {
		t.Errorf("the bot was told that D is blocked, which it is not")
	}
	if got := l.scalar(`SELECT (m.thread_id = t.thread_id AND q.status = 'queued')::text FROM bot_messages m JOIN bot_turns q ON q.id = m.turn_id, bot_turns t
		WHERE t.id = $1 AND m.bot_id = $2 AND m.origin_class = 'system'`, l.turn, l.bot); got != "true" {
		t.Errorf("the notice is not in the launching turn's thread with a turn to take it up")
	}
}

// TestBotBlockedRunWithNoLaunchingTurn: a bot's own run that a bot turn did not launch (a proposal of
// the bot's that was approved, say) tells the bot too, and a run no bot owns tells none.
func TestBotBlockedRunWithNoLaunchingTurn(t *testing.T) {
	t.Parallel()
	l := newLineUp(t)
	a, _ := l.launch("--input", "Job A")
	start := func() string {
		t.Helper()
		rec := call(t, l.h, http.MethodPost, "/api/workflow-runs", `{"workflowId":"`+l.wf+`","input":"Next","dependsOn":["`+a+`"]}`, sameOriginFetch)
		if rec.Code != http.StatusCreated {
			t.Fatalf("start = %d %s", rec.Code, rec.Body)
		}
		return l.scalar(`SELECT id::text FROM workflow_runs ORDER BY created_at DESC, id LIMIT 1`)
	}
	owners := start()
	if _, err := l.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET created_at = created_at - interval '1 minute' WHERE id = $1`, owners); err != nil {
		t.Fatal(err)
	}
	bots := start()
	if _, err := l.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET owner_bot_id = $2, owner_bot_slug = 'bot-alpha' WHERE id = $1`, bots, l.bot); err != nil {
		t.Fatal(err)
	}
	l.end(a, "fail", "Broke")
	if l.status(owners) != "dependency_blocked" || l.status(bots) != "dependency_blocked" {
		t.Fatalf("owner's run %s, bot's run %s; want both blocked", l.status(owners), l.status(bots))
	}
	if n := len(l.told(bots)); n != 1 {
		t.Errorf("the bot was told of its run %d times, want 1", n)
	}
	if n := len(l.told(owners)); n != 0 {
		t.Errorf("the bot was told of the owner's run %d times, want 0", n)
	}
}

// TestBotLaunchAfterIsRefusedPlainly: what a bot may not wait on, or could never wait out, starts no
// run and says why. A run of another account reads as one that does not exist.
func TestBotLaunchAfterIsRefusedPlainly(t *testing.T) {
	t.Parallel()
	l := newLineUp(t)
	a, _ := l.launch("--input", "Job A", "--idempotency-key", "job-a")

	other := extraAccount(t, l.d, "other")
	elsewhere := l.scalar(`WITH w AS (INSERT INTO workflows (account_id, name, version, created_at, updated_at) VALUES ($1, 'Elsewhere', 1, now(), now()) RETURNING id, account_id),
		v AS (INSERT INTO workflow_versions (workflow_id, account_id, version, definition, created_at) SELECT w.id, w.account_id, 1, (SELECT definition FROM workflow_versions WHERE workflow_id = $2 LIMIT 1), now() FROM w)
		INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, created_at, updated_at)
		SELECT w.account_id, w.id, 1, 'host-1', 'Private title', 'x', 'running', now(), now() FROM w RETURNING id::text`, other.ID, l.wf)
	runs := l.scalar(`SELECT count(*)::text FROM workflow_runs`)

	const unknown = "00000000-0000-4000-8000-000000000000"
	refused := func(ref string) string {
		t.Helper()
		code, out, errOut := l.cli("--input", "Next", "--after", ref)
		if code != 1 || out != "" {
			t.Errorf("--after %s: exit %d %q, want a refusal", ref, code, out)
		}
		return strings.ReplaceAll(errOut, ref, "<run>")
	}
	if there, not := refused(elsewhere), refused(unknown); there != not || !strings.Contains(not, "no workflow run matching") {
		t.Errorf("another account's run answers %q, an unknown one %q; want the same", there, not)
	}
	if there, not := refused(elsewhere[:12]), refused(unknown[:12]); there != not {
		t.Errorf("a prefix of another account's run answers %q, an unknown one %q; want the same", there, not)
	}

	// The API refuses what the CLI would not send.
	for _, c := range []struct {
		body, want string
		code       int
	}{
		{`{"input":"Next","dependsOn":[""]}`, "no such run", http.StatusNotFound},
		{`{"input":"Next","dependsOn":["` + a + `"],"dependencyCondition":"whenever"}`, "on_any_finish", http.StatusBadRequest},
		{`{"input":"Next","dependencyCondition":"on_any_finish"}`, "dependsOn", http.StatusBadRequest},
	} {
		rec := call(t, anon(l.h), http.MethodPost, l.turnRunsPath, c.body, keyed(hostJSON(l.key), "k-"+c.want))
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s = %d %s, want %d and %q", c.body, rec.Code, rec.Body, c.code, c.want)
		}
	}

	// Waiting on a run the session does not cover is no way to launch what it does not cover.
	outside := agentTokenSignoffWorkflow(t, l.h, "/w/app")
	rec := call(t, anon(l.h), http.MethodPost, "/api/bot-turns/"+l.turn+"/workflows/"+outside+"/runs", `{"input":"Next","dependsOn":["`+a+`"]}`, keyed(hostJSON(l.key), "outside"))
	if rec.Code != http.StatusForbidden {
		t.Errorf("launch outside the session = %d %s, want 403", rec.Code, rec.Body)
	}

	// The same key again, but to wait for its own run (the one way a launch could make a cycle).
	if code, _, errOut := l.cli("--input", "Job A", "--idempotency-key", "job-a", "--after", a); code != 1 || !strings.Contains(errOut, "already used for a different launch") {
		t.Errorf("a run after itself: exit %d %s", code, errOut)
	}
	if got := l.scalar(`SELECT count(*)::text FROM workflow_runs`); got != runs {
		t.Errorf("refused launches made runs: %s, had %s", got, runs)
	}

	// One key is one launch, dependencies included.
	b, _ := l.launch("--input", "Job B", "--after", a, "--idempotency-key", "job-b")
	if code, out, errOut := l.cli("--input", "Job B", "--after", a[:20], "--idempotency-key", "job-b"); code != 0 || !strings.Contains(out, "already started run "+b) || !strings.Contains(out, "waits for") {
		t.Errorf("the same launch again: exit %d %s%s", code, out, errOut)
	}
	for _, args := range [][]string{{}, {"--after", b}, {"--after", a, "--after-condition", "on_any_finish"}} {
		if code, _, errOut := l.cli(append([]string{"--input", "Job B", "--idempotency-key", "job-b"}, args...)...); code != 1 || !strings.Contains(errOut, "already used for a different launch") {
			t.Errorf("the key of B with %v: exit %d %s", args, code, errOut)
		}
	}

	// A run that failed can never be waited out for its success, but it has finished.
	l.end(a, "fail", "Broke")
	runs = l.scalar(`SELECT count(*)::text FROM workflow_runs`)
	code, _, errOut := l.cli("--input", "Next", "--after", a)
	if code != 1 {
		t.Errorf("after a failed run: exit %d, want a refusal", code)
	}
	wantAll(t, "the refusal after a failed run", errOut, a[:8], "failed", "--after-condition on_any_finish", "no run was started")
	if got := l.scalar(`SELECT count(*)::text FROM workflow_runs`); got != runs {
		t.Errorf("the refused launch left a run: %s, had %s", got, runs)
	}
	if n := len(l.told(a)); n != 0 {
		t.Errorf("the refused launch told the bot %d times as well", n)
	}
	// The retry of a launch that was made finds its run, whatever became of the one before.
	if code, out, _ := l.cli("--input", "Job B", "--after", a, "--idempotency-key", "job-b"); code != 0 || !strings.Contains(out, "dependency_blocked") {
		t.Errorf("the same launch again once blocked: exit %d %s", code, out)
	}
	e, out := l.launch("--input", "Clean up", "--after", a, "--after-condition", "on_any_finish")
	if got := l.status(e); got != "starting" && got != "queued" {
		t.Errorf("on_any_finish after a failed run = %s, want it to start", got)
	}
	wantAll(t, "a launch after a finished run", out, "nothing left to wait for")
}

// TestAgentTokenLaunchTakesDependencies: an agent's own approval token launches through the same code.
// No bot waits for such a run, so its answer promises none a message.
func TestAgentTokenLaunchTakesDependencies(t *testing.T) {
	t.Parallel()
	l := newLineUp(t)
	a, _ := l.launch("--input", "Job A")
	req := requestAgentToken(t, l.h, l.key, `{"scope":"workflow","scopeValue":"`+l.wf+`","actions":["launch"],"ttl":"1h","reason":"Line up"}`)
	if rec := call(t, l.h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	rec := call(t, l.h, http.MethodPost, "/api/agent-tokens/"+req.ID+"/claim", `{"claimSecret":"`+req.ClaimSecret+`"}`, hostJSON(l.key))
	var claimed struct {
		Token string `json:"token"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &claimed)
	rec = call(t, anon(l.h), http.MethodPost, "/api/agent-token/workflows/"+l.wf+"/runs", `{"input":"Next","dependsOn":["`+a[:12]+`"]}`, keyed(tokenJSON(claimed.Token), "t1"))
	if rec.Code != http.StatusCreated {
		t.Fatalf("launch = %d %s", rec.Code, rec.Body)
	}
	var out struct {
		Status    string `json:"status"`
		DependsOn []struct {
			RunID     string `json:"runId"`
			Condition string `json:"condition"`
			State     string `json:"state"`
		} `json:"dependsOn"`
		Message string `json:"message"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &out)
	if out.Status != "waiting_dependency" || len(out.DependsOn) != 1 || out.DependsOn[0].RunID != a || out.DependsOn[0].Condition != "on_success" || out.DependsOn[0].State != "waiting" {
		t.Errorf("launch answer = %s", rec.Body)
	}
	if strings.Contains(out.Message, "you are told") {
		t.Errorf("an agent with a token is promised a message it never gets: %s", out.Message)
	}
}

// TestLaunchAfterKeepsToTheLaunchRepositories: a run that waits has its repository checked when it is
// launched, so waiting is no way into one the owner did not approve.
func TestLaunchAfterKeepsToTheLaunchRepositories(t *testing.T) {
	t.Parallel()
	l := newLineUp(t)
	a, _ := l.launch("--input", "Job A")
	anywhere := createWorkflow(t, l.h, workflow.Definition{
		Host:         "host-1",
		Trigger:      workflow.TriggerManual,
		Project:      workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Model: "opus", Instructions: "Find it."},
		Orchestrator: workflow.Orchestrator{Provider: "claude", Model: "opus", Instructions: "Orchestrate."},
		Steps:        []workflow.Step{{ID: "build", Kind: workflow.KindStep, Title: "Build", Instructions: "Build {{input}}."}},
	})
	rec := call(t, anon(l.h), http.MethodPost, "/api/bot-turns/"+l.turn+"/agent-session",
		`{"op":"request","scope":"workflow","scopeValue":"`+anywhere+`","actions":["launch"],"launchRepos":["/w/app"],"ttl":"7d","reason":"The app only"}`, hostJSON(l.key))
	var asked struct {
		ID string `json:"id"`
	}
	decodeBotBody(t, rec.Body.Bytes(), &asked)
	if rec := call(t, l.h, http.MethodPost, "/api/agent-tokens/"+asked.ID+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d %s", rec.Code, rec.Body)
	}
	for _, c := range []struct {
		repo, input string
		code        int
	}{
		{"/w/elsewhere", "Next", http.StatusForbidden},
		{"", "Repo: /w/elsewhere\\nNext", http.StatusForbidden},
		{"", "Next", http.StatusForbidden},
		{"/w/app", "Next", http.StatusCreated},
	} {
		rec := call(t, anon(l.h), http.MethodPost, "/api/bot-turns/"+l.turn+"/workflows/"+anywhere+"/runs",
			`{"input":"`+c.input+`","repo":"`+c.repo+`","dependsOn":["`+a+`"]}`, keyed(hostJSON(l.key), "in"+c.repo+c.input[:4]))
		if rec.Code != c.code {
			t.Errorf("repo %q, input %q = %d %s, want %d", c.repo, c.input, rec.Code, rec.Body, c.code)
		}
	}
}
