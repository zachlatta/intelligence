package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// queuePost posts to a bot turn's queue route as the turn's host does, with no token: none exists.
func queuePost(t *testing.T, g *queueRig, host, turn, path, body string) (int, string) {
	t.Helper()
	rec := call(t, anon(g.h), http.MethodPost, "/api/bot-turns/"+turn+"/queue/"+path, body, hostJSON(keyOf(t, g.h, host)))
	return rec.Code, rec.Body.String()
}

// A bot acts on the queue from its turn, with the session its owner approved. Stopping and reordering
// are apart, both lists start empty and only the owner fills them; a run's own bot takes it out.
func TestBotsActOnTheMergeQueueFromTheirTurns(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	key := keyOf(t, g.h, "host-1")
	bot := func(slug string, actions ...string) (turn string) {
		t.Helper()
		_, turn, _ = setupBotWithSession(t, g.h, key, slug, slug, g.wf, actions, "7d")
		return turn
	}
	gardener, stopper, sorter, launcher := bot("gardener", "input", "launch"), bot("stopper", "input"), bot("sorter", "input"), bot("launcher", "launch")
	_, idle := startedBotTurn(t, g.h, "idle") // it has no session
	one := g.startAs(func() string { return launchBotRun(t, g.h, key, gardener, g.wf, "Change the app", "one") }, map[string]string{"one.txt": "1\n"})
	g.sign(one)
	two := g.signed(map[string]string{"two.txt": "2\n"})
	g.plan()
	g.wantTrain(1, one, two)
	if got := g.one(`SELECT cardinality(stop_bot_slugs) || ' ' || cardinality(reorder_bot_slugs) FROM repo_queue_settings`); got != "0 0" {
		t.Fatalf("the lists start as %q", got)
	}
	repo := `{"repo":"` + queueRepo + `","why":"a rollback"}`
	first, out := "items/"+two.id+"/prioritize", "items/"+one.id+"/remove"
	as := func(turn, path, body string, want int) string {
		t.Helper()
		code, said := queuePost(t, g, "host-1", turn, path, body)
		if code != want {
			t.Errorf("%s: %d %s, want %d", path, code, said, want)
		}
		return said
	}
	for _, turn := range []string{gardener, stopper, sorter} { // no one is named yet
		as(turn, "stop", repo, http.StatusForbidden)
		as(turn, "start", repo, http.StatusForbidden)
		as(turn, first, `{}`, http.StatusForbidden)
	}
	as(gardener, "settings", `{"repo":"`+queueRepo+`","stopBotSlugs":["gardener"]}`, http.StatusNotFound)
	as(idle, out, `{}`, http.StatusUnauthorized)
	owner := func(path, body string, want int) {
		t.Helper()
		if rec := call(t, g.h, http.MethodPost, "/api/queue/"+path, body, sameOriginFetch); rec.Code != want {
			t.Errorf("the owner's %s: %d %s, want %d", path, rec.Code, rec.Body, want)
		}
	}
	owner("settings", `{"repo":"`+queueRepo+`","stopBotSlugs":["stopper","launcher"],"reorderBotSlugs":["sorter"]}`, http.StatusOK)
	// The name alone is not enough: the session must allow input.
	if said := as(launcher, "stop", repo, http.StatusForbidden); !strings.Contains(said, "input") {
		t.Errorf("a session without input: %s", said)
	}
	// Who may stop may not reorder, nor the other way round.
	as(sorter, "stop", repo, http.StatusForbidden)
	as(stopper, first, `{}`, http.StatusForbidden)
	if code, _ := queuePost(t, g, "host-2", stopper, "stop", repo); code != http.StatusNotFound {
		t.Errorf("another host stops it in the turn's name: %d", code)
	}
	as(stopper, "stop", repo, http.StatusOK)
	if got := g.one(`SELECT stopped_by || ': ' || stopped_reason FROM repo_queue_settings WHERE stopped`); got != "bot:stopper: a rollback" {
		t.Errorf("stopped by %q", got)
	}
	as(stopper, "start", repo, http.StatusOK)
	as(sorter, first, `{}`, http.StatusOK)
	g.plan()
	g.wantTrain(1, two, one)

	as(stopper, out, `{}`, http.StatusForbidden)
	as(sorter, out, `{}`, http.StatusForbidden)
	as(gardener, "items/"+two.id+"/remove", `{}`, http.StatusForbidden)
	as(gardener, out, `{"why":"not yet"}`, http.StatusOK)
	g.wantState(one, "taken_out", "bot:gardener: not yet")
	as(gardener, out, `{"undo":true}`, http.StatusOK)

	// Each use is kept with the session and the turn, a refused one too.
	if n := g.count(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND turn_id = $1 AND run_id = $2 AND result = 'done' AND permission = 'input' AND agent_id = 'bot:gardener'`, gardener, one.id); n != 2 {
		t.Errorf("%d uses of the session are kept, want 2", n)
	}
	if n := g.count(`SELECT count(*) FROM audit WHERE action = 'grant.use' AND turn_id = $1 AND result = 'refused' AND data->>'refusal' <> ''`, stopper); n != 5 {
		t.Errorf("%d refusals are kept, want 5", n)
	}

	// A session covers what the owner approved it for, and nothing once it is revoked.
	other := createWorkflow(t, g.h, workflow.Starting)
	g.exec(`UPDATE agent_approval_tokens SET scope_value = $2 WHERE bot_id = (SELECT id FROM bots WHERE slug = 'gardener') AND scope = $1`, workflow.AgentTokenScopeWorkflow, other)
	if said := as(gardener, out, `{}`, http.StatusForbidden); !strings.Contains(said, "scope") {
		t.Errorf("a run outside the session's scope: %s", said)
	}
	g.exec(`UPDATE agent_approval_tokens SET scope = 'repo', scope_value = 'github.com/acme/other', workflow_ids = '{}' WHERE bot_id = (SELECT id FROM bots WHERE slug = 'stopper')`)
	as(stopper, "stop", repo, http.StatusForbidden)
	g.exec(`UPDATE agent_approval_tokens SET revoked_at = now(), revoked_by = 'x', revoke_reason = 'x' WHERE bot_id = (SELECT id FROM bots WHERE slug = 'sorter')`)
	as(sorter, first, `{}`, http.StatusUnauthorized)
}

// askAsProcess asks for the sign-off of a new run with the command as a process of its own, its output
// read through a pipe as an agent's shell reads it, and says how long that took.
func (g *queueRig) askAsProcess() (string, time.Duration) {
	g.t.Helper()
	r := g.start(map[string]string{"one.txt": "1\n"})
	r.must(r.orch, "next", "--summary", "built")
	r.must(r.orch, "next", "--summary", "passed")
	exe, err := os.Executable()
	if err != nil {
		g.t.Fatal(err)
	}
	cmd := exec.CommandContext(g.t.Context(), exe, "workflow", "ask", "--run", r.id, "--note", "-") //nolint:gosec // this test's own binary
	cmd.Dir, cmd.Env, cmd.Stdin = r.work, os.Environ(), strings.NewReader("Please approve.")
	env := g.getenv(r.orch, r.work)
	for _, k := range []string{"HOST_SERVER", "HOST_KEY_FILE", "PASEO_AGENT_ID", "PWD", "HOME"} {
		cmd.Env = append(cmd.Env, k+"="+env(k))
	}
	at := time.Now()
	out, err := cmd.CombinedOutput()
	took := time.Since(at)
	if err != nil || !strings.Contains(string(out), "Asked Zach") {
		g.t.Fatalf("the ask: %v\n%s", err, out)
	}
	return r.id, took
}

// An ask is over, and its pipe closed, while the store still holds the upload: handing a change over adds
// less than a second to the same ask with nothing to hand over to.
func TestAnAskIsOverWhileTheStoreHangs(t *testing.T) {
	t.Parallel()
	g, plain := newQueueRig(t), newQueueRig(t)
	plain.engine().Bundles = nil
	began, release := make(chan struct{}, 10), make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		began <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	store := g.s3.store()
	store.Endpoint, store.HTTP = srv.URL, srv.Client()
	g.engine().Bundles = store
	var id string
	for try := 1; ; try++ { // again on a machine under load: an ask that waits is late each time
		_, without := plain.askAsProcess()
		var took time.Duration
		if id, took = g.askAsProcess(); took <= without+time.Second {
			break
		}
		if try == 3 {
			t.Fatalf("the ask took %s with a store that hangs, and %s with none", took, without)
		}
	}
	select {
	case <-began: // it was tried, and is held still
	case <-time.After(30 * time.Second):
		t.Error("the change was never handed over")
	}
	if n := g.count(`SELECT count(*) FROM repo_change_bundles WHERE run_id = $1 AND uploaded_at IS NULL`, id); n != 1 {
		t.Errorf("%d uploads under way", n)
	}
}

// An ask for anything but a sign-off hands nothing over, and leaves what the owner said of the change.
func TestAnOrdinaryAskIsNoSignoff(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	r := g.start(map[string]string{"one.txt": "1\n"})
	posts := 0
	g.client = &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "change-bundle") {
			posts++
		}
		return http.DefaultTransport.RoundTrip(req)
	})}
	if out := r.must(r.orch, "ask", "--note", "-"); strings.Contains(out, "merge queue") {
		t.Errorf("an ordinary ask says %q", out)
	}
	time.Sleep(time.Second) // for a hand-over beside the command
	if n := g.count(`SELECT count(*) FROM repo_change_bundles`); n != 0 || posts != 0 {
		t.Errorf("an ordinary ask hands over %d bundles, with %d requests", n, posts)
	}

	solo := g.start(map[string]string{"two.txt": "2\n"})
	solo.must(solo.orch, "next", "--summary", "built")
	solo.must(solo.orch, "next", "--summary", "passed")
	solo.must(solo.orch, "ask", "--note", "-", "--solo", "moves every bed")
	solo.approve("")
	solo.must(solo.orch, "next", "--summary", "approved")
	solo.must(solo.orch, "ask", "--note", "-") // at the land step: a question
	if got := g.one(`SELECT solo_why FROM repo_queue_items WHERE run_id = $1`, solo.id); got != "moves every bed" {
		t.Errorf("after an unrelated ask it is alone because %q", got)
	}
}

// signedRequest says whether r's query string is signed with secret for this very request, as object
// storage checks it: the method, the path and each header that was signed.
func signedRequest(r *http.Request, secret string) error {
	q := r.URL.Query()
	cred := strings.Split(q.Get("X-Amz-Credential"), "/")
	if len(cred) != 5 {
		return errors.New("no credential")
	}
	var headers strings.Builder
	for _, h := range strings.Split(q.Get("X-Amz-SignedHeaders"), ";") {
		v := r.Header.Get(h)
		switch h {
		case "host":
			v = r.Host
		case "content-length":
			v = fmt.Sprint(r.ContentLength)
		}
		headers.WriteString(h + ":" + v + "\n")
	}
	query := q
	sig := query.Get("X-Amz-Signature")
	query.Del("X-Amz-Signature")
	canonical := strings.Join([]string{r.Method, r.URL.EscapedPath(), strings.ReplaceAll(query.Encode(), "+", "%20"), headers.String(), q.Get("X-Amz-SignedHeaders"), "UNSIGNED-PAYLOAD"}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	mac := func(key []byte, s string) []byte {
		m := hmac.New(sha256.New, key)
		m.Write([]byte(s))
		return m.Sum(nil)
	}
	k := []byte("AWS4" + secret)
	for _, part := range cred[1:] {
		k = mac(k, part)
	}
	if want := hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256\n"+q.Get("X-Amz-Date")+"\n"+strings.Join(cred[1:], "/")+"\n"+hex.EncodeToString(sum[:]))); want != sig {
		return errors.New("the signature is not this request's")
	}
	return nil
}

// The store itself refuses an upload of another size than the one that was agreed.
func TestTheStoreRefusesAnUploadOfAnotherSize(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	r := g.signed(map[string]string{"one.txt": "1\n"})
	head, base := strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "HEAD")), strings.TrimSpace(e2eGit(t, r.work, "rev-parse", "origin/main"))
	rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-runs/"+r.id+"/change-bundle",
		fmt.Sprintf(`{"head":%q,"base":%q,"bytes":10,"sha256":%q}`, head, base, strings.Repeat("b", 64)), hostJSON(keyOf(t, g.h, "host-1")))
	var up struct{ URL string }
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil || up.URL == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	u, err := url.Parse(up.URL)
	if err != nil {
		t.Fatal(err)
	}
	put := func(body io.Reader) int {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, up.URL, body)
		if err != nil {
			t.Fatal(err)
		}
		res, err := g.s3.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	there := func() bool {
		g.s3.mu.Lock()
		defer g.s3.mu.Unlock()
		_, ok := g.s3.objects[u.Path]
		return ok
	}
	for name, body := range map[string]io.Reader{"51 MiB": bytes.NewReader(make([]byte, 51<<20)), "one byte more": strings.NewReader("ten bytes!!"),
		"one byte less": strings.NewReader("ten bytes"), "no length": io.MultiReader(strings.NewReader("ten bytes!"))} {
		if code := put(body); code != http.StatusForbidden || there() {
			t.Errorf("%s: the store answers %d, and has it: %v", name, code, there())
		}
	}
	if code := put(strings.NewReader("ten bytes!")); code != http.StatusOK || !there() {
		t.Errorf("the agreed size: %d", code)
	}
}

// A repository whose runs are all V2 gets its queue with no V1 run ever handing over a change; one with
// no queue file is looked at and stays out of sight.
func TestAMergeQueueOfOnlyV2Runs(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	v2, _ := g.v2Signed(map[string]string{"one.txt": "1\n"}, "")
	g.plan()
	if got := g.train(1); got != v2 {
		t.Fatalf("the train has %q, want %q", got, v2)
	}
	off := newQueueRig(t)
	e2eGit(t, off.seed, "pull", "-q", "--rebase", "origin", "main")
	e2eGit(t, off.seed, "rm", "-q", runner.QueueFile)
	e2eGit(t, off.seed, "commit", "-q", "-m", "no queue")
	e2eGit(t, off.seed, "push", "-q", "origin", "HEAD:main")
	off.v2Signed(map[string]string{"one.txt": "1\n"}, "")
	for range 3 {
		off.plan()
	}
	if n := off.count(`SELECT count(*) FROM repo_merge_trains`); n != 0 {
		t.Errorf("%d trains without a queue file", n)
	}
	if n := off.count(`SELECT count(*) FROM commands WHERE kind = 'merge_queue_plan'`); n != 1 {
		t.Errorf("it is looked at %d times in a minute", n)
	}
	if page := get(t, off.h, "/queue/releases", nil).Body.String(); !strings.Contains(page, "No repository has a merge queue yet") {
		t.Error("/queue shows a repository that has no queue")
	}
}

// checkpoint adds a checkpoint of run id with the given files, uploaded or not, at head.
func (g *queueRig) checkpoint(id, head string, uploaded bool, kinds ...string) {
	g.t.Helper()
	cp := g.one(`SELECT gen_random_uuid()::text`)
	for _, kind := range kinds {
		g.exec(`INSERT INTO run_artifacts (checkpoint_id, account_id, run_id, kind, reason, host, container_id, generation, head, base_commit, object_key, bytes, sha256, uploaded_at, expires_at)
			SELECT $2::uuid, account_id, run_id, $3::text, reason, host, container_id, generation, $4, base_commit, object_key || $2::uuid::text || $3::text, bytes, sha256, CASE WHEN $5 THEN now() END, expires_at
			FROM run_artifacts WHERE run_id = $1 ORDER BY created_at LIMIT 1`, id, cp, kind, head, uploaded)
	}
}

// Where a V2 run is, its newest whole checkpoint says, whichever files that has.
func TestAMergeQueueReadsTheNewestCheckpoint(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	id, _ := g.v2Signed(map[string]string{"one.txt": "1\n"}, "")
	v2 := &v1Land{id: id}
	g.plan()
	g.wantTrain(1, v2)
	elsewhere := strings.Repeat("a", 40)
	g.checkpoint(id, elsewhere, false, "bundle", "diff") // still on its way
	g.plan()
	g.wantTrain(1, v2)
	g.checkpoint(id, elsewhere, true, "diff")
	g.plan()
	g.wantState(v2, "edited", "needs a new one")
	if got := g.train(1); got != "" {
		t.Errorf("the train has %q", got)
	}
}

// A plan counts only when it answers what was asked: each change once, at its signed commit, and no other.
func TestAMergeQueuePlanMustAnswerWhatWasAsked(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one, two := g.signed(map[string]string{"one.txt": "1\n"}), g.signed(map[string]string{"login/two.txt": "2\n"})
	three := g.signed(map[string]string{"app.txt": appLine3})
	four := g.signed(map[string]string{"app.txt": strings.Replace(appLine3, "THREE", "tres", 1)})
	b := strings.Repeat("b", 40)
	for name, spoil := range map[string]func(p *runner.PlanResult){
		"another commit":           func(p *runner.PlanResult) { p.Trains[0].Items[0].Sha = b },
		"another commit left out":  func(p *runner.PlanResult) { p.Out[0].Sha = b },
		"a run that was not asked": func(p *runner.PlanResult) { p.Trains[0].Items[0].RunID = "00000000-0000-4000-8000-000000000000" },
		"a change twice":           func(p *runner.PlanResult) { p.Out = append(p.Out, p.Trains[0].Items[0]) },
		"a change missing":         func(p *runner.PlanResult) { p.Out = nil },
		"a gap in the train":       func(p *runner.PlanResult) { p.Trains[0].Items[1].Base = b },
		"a next train elsewhere":   func(p *runner.PlanResult) { p.Trains[1].Base = b },
		"a train on another base":  func(p *runner.PlanResult) { p.Trains[0].Base = b },
		"a state no plan has":      func(p *runner.PlanResult) { p.Out[0].State = "left" },
		"three trains":             func(p *runner.PlanResult) { p.Trains = append(p.Trains, p.Trains[1]) },
		"no commits":               func(p *runner.PlanResult) { p.Trains[0].Items[0].Commits = 0 },
		"unchanged, unasked":       func(p *runner.PlanResult) { *p = runner.PlanResult{Mode: "shadow", Base: p.Base, Unchanged: true} },
		"trains while it is off":   func(p *runner.PlanResult) { p.Mode = "off" },
	} {
		g.settle()
		g.pass(g.engine())
		c := g.asked()
		var res struct {
			Plan *runner.PlanResult `json:"queuePlan"`
		}
		if err := json.Unmarshal([]byte(g.make(c)), &res); err != nil {
			t.Fatal(err)
		}
		if len(res.Plan.Trains) != 2 || len(res.Plan.Out) != 1 {
			t.Fatalf("the honest plan is %+v", res.Plan)
		}
		spoil(res.Plan)
		said, _ := json.Marshal(res)
		succeed(t, g.b, c, string(said))
		if n := g.count(`SELECT count(*) FROM repo_merge_trains WHERE state = 'planned'`) + g.count(`SELECT count(*) FROM repo_merge_train_items`); n != 0 {
			t.Fatalf("%s: %d rows of the plan are kept", name, n)
		}
		if got := g.one(`SELECT state || ' ' || why FROM repo_merge_trains WHERE command_id = $1`, c.ID); !strings.HasPrefix(got, "failed ") {
			t.Errorf("%s: the train is %q", name, got)
		}
		if g.one(`SELECT plan_error FROM repo_queue_settings`) == "" {
			t.Errorf("%s: nothing is said", name)
		}
	}
	g.settle()
	g.plan() // the next one is honest
	g.wantTrain(1, one, three)
	g.wantTrain(2, two)
	g.wantState(four, "conflict", "app.txt")
}

func TestTheLastRunLeavesTheMergeQueue(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one := g.signed(map[string]string{"one.txt": "1\n"})
	g.plan()
	g.wantTrain(1, one)
	g.exec(`UPDATE workflow_runs SET status = 'canceled', finished_at = now() WHERE id = $1`, one.id)
	g.plan()
	g.wantState(one, "left", "")
	if n := g.count(`SELECT (SELECT count(*) FROM repo_merge_queue) + (SELECT count(*) FROM repo_merge_trains WHERE state = 'planned')`); n != 0 {
		t.Errorf("%d rows of the queue are left", n)
	}
}

// What a plan could not fetch is tried again, though neither the line nor main changed.
func TestAMergeQueueRecoversFromAFailedFetch(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one, two := g.signed(map[string]string{"one.txt": "1\n"}), g.signed(map[string]string{"two.txt": "2\n"})
	real, down := g.host.QueuePlanner.BundleURL, g.one(`SELECT id::text FROM repo_change_bundles WHERE run_id = $1`, one.id)
	g.host.QueuePlanner.BundleURL = func(ctx context.Context, command, bundle string) (string, error) {
		if bundle == down {
			return "", errors.New("the storage is away")
		}
		return real(ctx, command, bundle)
	}
	g.settle()
	g.plan()
	g.wantState(one, runner.PlanNoCommits, "storage is away")
	g.wantTrain(1, two)
	g.host.QueuePlanner.BundleURL = real
	g.plan()
	if n := g.count(`SELECT count(*) FROM repo_queue_settings WHERE plan_after > now()`); n != 1 {
		t.Error("it is tried again without a pause")
	}
	g.exec(`UPDATE repo_queue_settings SET plan_after = now() - interval '1 second'`)
	g.plan()
	g.wantTrain(1, one, two)
}

// A change taken out and put back before the next plan is in the train again at once.
func TestAChangePutBackAtOnceIsInTheTrain(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	one, two := g.signed(map[string]string{"one.txt": "1\n"}), g.signed(map[string]string{"two.txt": "2\n"})
	g.plan()
	a := workflow.QueueActor{Account: g.acct(), Username: "someone"}
	for _, back := range []bool{false, true} {
		if err := g.engine().RemoveFromQueue(t.Context(), a, one.id, back, ""); err != nil {
			t.Fatal(err)
		}
	}
	g.plan()
	g.wantTrain(1, one, two)
	if n := g.count(`SELECT count(*) FROM repo_queue_items WHERE state = 'ready'`); n != 0 {
		t.Errorf("%d changes are in no plan", n)
	}
	plans := g.count(`SELECT count(*) FROM commands WHERE kind = 'merge_queue_plan'`)
	for range 3 {
		g.plan()
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'merge_queue_plan'`); n != plans {
		t.Errorf("%d more plans of a line that is as it was", n-plans)
	}
}

// A plan takes the first 100 changes; the rest wait in line, and the plan stands.
func TestAMergeQueueOfMoreThanAPlanTakes(t *testing.T) {
	t.Parallel()
	g := newQueueRig(t)
	first := g.signed(map[string]string{"one.txt": "1\n"})
	g.settle()
	g.exec(`WITH r AS (
			INSERT INTO workflow_runs (account_id, workflow_id, version, host, title, input, status, step, repo, repo_url, runtime, created_at, updated_at)
			SELECT account_id, workflow_id, version, host, 'Change ' || n, 'in', 'running', 2, 'https://`+queueRepo+`', '`+queueRepo+`', 'container', now(), now()
			FROM workflow_runs, generate_series(1, 100) n WHERE id = $1 RETURNING id, account_id),
		e AS (INSERT INTO workflow_run_events (run_id, account_id, at, kind, step, text) SELECT id, account_id, now(), 'signoff_auto', 2, '' FROM r RETURNING id, run_id, account_id),
		c AS (INSERT INTO signoff_changes (account_id, run_id, step, sha, created_at, approved_at, approved_event_id)
			SELECT account_id, run_id, 2, md5(run_id::text) || 'abcdef01', now(), now() + row_number() OVER (ORDER BY run_id) * interval '1 millisecond', id FROM e)
		INSERT INTO run_artifacts (checkpoint_id, account_id, run_id, kind, reason, host, container_id, generation, head, object_key, bytes, sha256, uploaded_at, expires_at)
		SELECT gen_random_uuid(), account_id, id, 'bundle', 'next', 'host-1', 'c', 1, md5(id::text) || 'abcdef01', 'k/' || id, 1, repeat('a', 64), now(), now() + interval '1 day' FROM r`, first.id)
	last := &v1Land{id: g.one(`SELECT run_id::text FROM signoff_changes WHERE approved_at IS NOT NULL ORDER BY approved_at DESC LIMIT 1`)}
	g.pass(g.engine())
	c := g.asked()
	var q runner.PlanRequest
	if err := json.Unmarshal(c.Args, &q); err != nil || len(q.Items) != 100 {
		t.Fatalf("a plan of %d changes is asked for (%v)", len(q.Items), err)
	}
	if slices.ContainsFunc(q.Items, func(i runner.PlanItem) bool { return i.RunID == last.id }) {
		t.Fatal("the last change is in the plan")
	}
	base := strings.Repeat("a", 40)
	res := runner.PlanResult{Mode: "shadow", Base: base}
	tr := runner.PlannedTrain{Base: base}
	at := base
	for i, it := range q.Items {
		tip := fmt.Sprintf("%040x", i+1)
		tr.Items = append(tr.Items, runner.PlanOutcome{RunID: it.RunID, Sha: it.Sha, State: runner.PlanTrain, Base: at, Tip: tip, Commits: 1})
		at = tip
	}
	tr.Tip = at
	res.Trains = []runner.PlannedTrain{tr}
	b, _ := json.Marshal(map[string]any{"queuePlan": res})
	succeed(t, g.b, c, string(b))
	if n := g.count(`SELECT count(*) FROM repo_merge_queue WHERE train = 1`); n != 100 {
		t.Fatalf("the train has %d changes: %s", n, g.one(`SELECT string_agg(state || ' ' || why, '; ') FROM repo_merge_trains`))
	}
	g.wantState(last, "ready", "100")
	for range 3 {
		g.pass(g.engine())
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'merge_queue_plan' AND status NOT IN ('succeeded', 'failed', 'expired')`) + g.count(assembling); n != 0 {
		t.Errorf("%d more plans of the same line", n)
	}
}
