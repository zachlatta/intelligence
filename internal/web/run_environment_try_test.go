package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// tryEnvironment is `intelligence environment try` in run's container.
func (g *v2Rig) tryEnvironment(run, commit string) (string, runner.TryResult) {
	g.t.Helper()
	sock := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	resp, err := c.Post("http://agent"+runner.TryRoute, "application/json", strings.NewReader(`{"commit":"`+commit+`"}`))
	if err != nil {
		g.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var said strings.Builder
	for dec := json.NewDecoder(resp.Body); ; {
		var u runner.TryUpdate
		if err := dec.Decode(&u); err != nil {
			g.t.Fatalf("trying %s: %d %s (%v)", commit, resp.StatusCode, &said, err)
		}
		if u.Result != nil {
			return said.String(), *u.Result
		}
		said.WriteString(u.Line + "\n")
	}
}

func landDefinition(repo string) workflow.Definition {
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: repo})
	d.Steps = []workflow.Step{
		{ID: "build", Kind: workflow.KindStep, Title: "Do the work", Instructions: "Do {{input}}."},
		{ID: workflow.LandStepID, Kind: workflow.KindStep, Title: "Land and deploy", Instructions: "Land it."},
	}
	return d
}

// landing is run as its orchestrator's, working in its checkout.
func (g *v2Rig) landing(run string) landRun {
	g.t.Helper()
	r := landRun{id: run, work: filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "work", "app")}
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT orchestrator_id FROM workflow_runs WHERE id = $1`, run).Scan(&r.orch); err != nil || r.orch == "" {
		g.t.Fatalf("orchestrator %q (%v)", r.orch, err)
	}
	g.daemon.SetAgents(runAgent(r.orch, ""))
	return r
}

func (g *v2Rig) askToLand(r landRun) (status, detail string) {
	g.t.Helper()
	if code, out := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK {
		g.t.Fatalf("land: %d %s", code, out)
	}
	g.deliver()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT status, detail FROM repo_land_requests WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, r.id).
		Scan(&status, &detail); err != nil {
		g.t.Fatal(err)
	}
	return status, detail
}

func (g *v2Rig) retry(run, body string) string {
	g.t.Helper()
	rec := call(g.t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/retry", body, sameOriginFetch)
	if rec.Code != http.StatusCreated {
		g.t.Fatalf("retry: %d %s", rec.Code, rec.Body)
	}
	var out struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	g.pass()
	g.deliver()
	return out.ID
}

func (g *v2Rig) page(run string) string {
	g.t.Helper()
	return call(g.t, g.h, http.MethodGet, "/workflow-runs/"+run, "", nil).Body.String()
}

// The whole way back from a bad file on the base branch. Every run fails its start, and says how to
// go on; a plain retry fails the same way. One started without its environment, by whoever asks for
// that, says so and gets nothing else. It repairs the file, cannot land it untried, sees a first
// attempt fail its try and the second pass, and lands. The next run starts with its environment.
func TestV2RunRepairsABadEnvironmentFile(t *testing.T) {
	t.Parallel()
	g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("64", "setup: [\"echo broken; exit 9\"]\n"),
		runner.GatesFile: "checks:\n  - {name: readme, run: test -f README.md}\n"})
	ctx := t.Context()
	wf := g.workflow("Ship it", landDefinition(g.repo))
	first := g.start(wf, "Repair the environment")
	g.pass()
	g.deliver()
	second := g.retry(first, `{}`)
	for _, run := range []string{first, second} {
		if status, _, _ := g.run(run); status != workflow.Failed {
			t.Fatalf("a run of a bad file is %s", status)
		}
		page := g.page(run)
		for _, want := range []string{"failed (exit 9)", "start one without its environment", "intelligence environment try"} {
			if !strings.Contains(page, want) {
				t.Errorf("a failed start's page lacks %q", want)
			}
		}
	}
	if page := g.page(second); !strings.Contains(page, `id="retry-without-environment"`) || strings.Contains(page, `id="without-environment"`) {
		t.Error("the failed run's page does not offer the retry without its environment")
	}

	run := g.retry(second, `{"withoutEnvironment":true}`)
	if status, _, _ := g.run(run); status != workflow.Running {
		t.Fatalf("without its environment the run is %s", status)
	}
	if !strings.Contains(g.page(run), `id="without-environment"`) || !strings.Contains(g.orchestratorPrompt(run), "started without its repository's environment") {
		t.Error("the run and its page do not say that it has no environment")
	}
	if n := g.count(`SELECT count(*) FROM run_environments WHERE run_id = $1`, run); n != 0 || len(eng.names()) != 0 {
		t.Errorf("it pinned %d environments and started %v", n, eng.names())
	}
	// Its container is an ordinary one: the same mounts and variables as any other run's.
	other := g.start(g.workflow("Other", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Other")
	if n := g.count(`SELECT count(*) FROM workflow_runs WHERE id = $1 AND NOT without_environment`, other); n != 1 {
		t.Error("a run nobody asked for that of is without its environment")
	}
	g.pass()
	g.deliver()

	r := g.landing(run)
	if err := os.WriteFile(filepath.Join(r.work, runner.EnvironmentFile), []byte(environmentYAML("64", "check: test -f missing\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	wrong := r.commit(t, "try to repair it", nil)
	if code, out := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into land: %d %s", code, out)
	}
	before := g.remoteGit("rev-parse", "main")
	if status, detail := g.askToLand(r); status != "failed" || !strings.Contains(detail, "no passing try of "+wrong[:12]) || g.remoteGit("rev-parse", "main") != before {
		t.Fatalf("an untried file: %s %s", status, detail)
	}
	if text := g.lastMessageTo(r.orch, "%did not finish%"); !strings.Contains(text, "intelligence environment try") {
		t.Errorf("the orchestrator is told %q", text)
	}
	if said, res := g.tryEnvironment(run, wrong); res.Result != runner.TryFailed || !strings.Contains(res.Error, "check command `test -f missing` failed (exit 1)") {
		t.Fatalf("the wrong file's try: %+v\n%s", res, said)
	}
	if status, _ := g.askToLand(r); status != "failed" {
		t.Fatalf("a failed try lets it land: %s", status)
	}
	if err := os.WriteFile(filepath.Join(r.work, runner.EnvironmentFile), []byte(environmentYAML("64", "check: test -f README.md\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	right := r.commit(t, "repair it", nil)
	if said, res := g.tryEnvironment(run, right); res.Result != runner.TryPassed {
		t.Fatalf("the right file's try: %+v\n%s", res, said)
	}
	page := g.page(run)
	for _, want := range []string{`id="run-environment-tries"`, wrong[:12], right[:12], "services 0s", ">passed<", ">failed<", "test -f missing"} {
		if !strings.Contains(page, want) {
			t.Errorf("the run's page lacks %q", want)
		}
	}
	// The pass is of that commit only: any other, though its file is the same, needs its own.
	later := r.commit(t, "more", map[string]string{"more.txt": "more\n"})
	if status, detail := g.askToLand(r); status != "failed" || !strings.Contains(detail, "no passing try of "+later[:12]) {
		t.Fatalf("a commit after the one that passed: %s %s", status, detail)
	}
	e2eGit(t, r.work, "reset", "-q", "--hard", right)
	if status, detail := g.askToLand(r); status != "landed" || g.remoteGit("rev-parse", "main") != right {
		t.Fatalf("the tried commit: %s %s", status, detail)
	}
	var tried string
	if err := g.d.Owner.QueryRow(ctx, `SELECT string_agg(result || ' ' || left(commit_sha, 12) || ' ' || (mem >> 20) || ' ' || (phases->-1->>'phase'), ',' ORDER BY started_at)
		FROM run_environment_tries WHERE run_id = $1 AND finished_at IS NOT NULL`, run).Scan(&tried); err != nil {
		t.Fatal(err)
	}
	if want := "failed " + wrong[:12] + " 4160 check,passed " + right[:12] + " 4160 check"; tried != want {
		t.Errorf("recorded %q, want %q", tried, want)
	}
	if got := eng.names(); len(got) != 0 {
		t.Errorf("the tries left %v", got)
	}

	next := g.start(wf, "Carry on")
	g.pass()
	g.deliver()
	if status, _, _ := g.run(next); status != workflow.Running || len(eng.names()) != 1 {
		t.Fatalf("after the repair a run is %s with %v", status, eng.names())
	}
	// Removing the file needs no try.
	r = g.landing(next)
	e2eGit(t, r.work, "rm", "-q", runner.EnvironmentFile)
	gone := r.commit(t, "no environment", nil)
	if code, out := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into land: %d %s", code, out)
	}
	if status, detail := g.askToLand(r); status != "landed" || g.remoteGit("rev-parse", "main") != gone {
		t.Fatalf("the removal: %s %s", status, detail)
	}
}

// Only V2 runs start with an environment, so only they start without one; and the choice is each
// run's own.
func TestStartingWithoutTheEnvironment(t *testing.T) {
	t.Parallel()
	g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("64", "")})
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	wf := g.workflow("Ship it", d)
	body, _ := json.Marshal(map[string]any{"workflowId": wf, "input": "Repair it", "withoutEnvironment": true})
	rec := call(t, g.h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	var out struct{ ID string }
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	g.pass()
	g.deliver()
	if status, _, _ := g.run(out.ID); status != workflow.Running || len(eng.names()) != 0 {
		t.Fatalf("the run is %s with %v", status, eng.names())
	}
	// A container of the run made again, on this host or another, has none either.
	if n := g.count(`SELECT count(*) FROM run_environments WHERE run_id = $1`, out.ID); n != 0 {
		t.Errorf("%d pinned", n)
	}
	if status, _, _ := g.run(g.startFixed(t)); status != workflow.Running || len(eng.names()) != 1 {
		t.Fatalf("the next run is %s with %v", status, eng.names())
	}
	d.Runtime, d.Project = "", workflow.Project{Mode: workflow.ProjectFixed, Directory: "/srv/app"}
	rec = call(t, g.h, http.MethodPost, "/api/workflows", wfBody(t, "V1", d), sameOriginFetch)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	body, _ = json.Marshal(map[string]any{"workflowId": out.ID, "input": "x", "withoutEnvironment": true})
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "V2") {
		t.Fatalf("a V1 run: %d %s", rec.Code, rec.Body)
	}
}

// The server takes a try, and how it ended, only from the run's host with its container's
// credential: the host key an agent's calls carry is not enough. A try ends once, one of a run is
// open at a time, and a pass counts for its commit and its run.
func TestEnvironmentTryRoutes(t *testing.T) {
	t.Parallel()
	g, _ := newEnvironmentRig(t, map[string]string{"x": "x\n"})
	run, other := g.startFixed(t), g.startFixed(t)
	root := func(run string) (string, string) {
		var st struct{ Root, Container string }
		b, err := os.ReadFile(filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "run.json"))
		if err != nil || json.Unmarshal(b, &st) != nil {
			t.Fatal(err)
		}
		return st.Root, st.Container
	}
	token, container := root(run)
	otherToken, _ := root(other)
	base := "/api/v2/runs/" + run + "/environment/tries"
	post := func(path, tok string, body map[string]any, want int) map[string]any {
		t.Helper()
		hd := map[string]string{"Authorization": "Bearer " + g.key}
		if tok != "" {
			hd[runTokenHeader] = tok
		}
		if body["container_id"] == nil {
			body["container_id"] = container
		}
		b, _ := json.Marshal(body)
		rec := call(t, anon(g.h), http.MethodPost, path, string(b), hd)
		if rec.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", path, b, rec.Code, rec.Body, want)
		}
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	commit, source := strings.Repeat("c", 40), environmentYAML("1024", "check: {run: make, timeout: 5m}\n")
	begin := func() map[string]any {
		return map[string]any{"generation": 0, "commit": commit, "source": source}
	}
	post(base, "", begin(), http.StatusUnauthorized)
	post(base, otherToken, begin(), http.StatusForbidden)
	bad := begin()
	bad["source"] = "version: 2\n"
	post(base, token, bad, http.StatusBadRequest)
	stale := begin()
	stale["generation"] = 4
	post(base, token, stale, http.StatusConflict)
	first := post(base, token, begin(), http.StatusOK)
	if first["memory_mb"] != 4096.0 || first["limit_seconds"] != (10+10+20+5+1)*60.0 {
		t.Errorf("booked %v", first)
	}
	var state string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT (run_liveness_at($1, now() + interval '15 minutes')).state`, run).Scan(&state); err != nil || state != "working_silently" {
		t.Errorf("a run waiting for its try is %q (%v)", state, err)
	}
	passed := func(run, tok, commit string) any {
		_, container := root(run)
		return post("/api/v2/runs/"+run+"/environment/tries/passed", tok, map[string]any{"container_id": container, "commit": commit, "land_request": 1}, http.StatusOK)["fingerprint"]
	}
	finish := func(id any, tok, result string, want int) {
		t.Helper()
		s, _ := id.(string)
		post(base+"/"+s+"/finish", tok, map[string]any{"result": result, "phases": []map[string]any{{"phase": "check", "seconds": 1.5}}}, want)
	}
	second := post(base, token, begin(), http.StatusOK)
	finish(first["id"], token, "passed", http.StatusConflict) // over: the host started another
	if passed(run, token, commit) != "" {
		t.Error("a running try counts as passed")
	}
	finish(second["id"], "", "passed", http.StatusUnauthorized)
	finish(second["id"], otherToken, "passed", http.StatusForbidden)
	finish(second["id"], token, "landed", http.StatusBadRequest)
	finish(second["id"], token, "passed", http.StatusOK)
	finish(second["id"], token, "failed", http.StatusConflict)
	if got := passed(run, token, commit); got != runner.EnvironmentFingerprint(source) {
		t.Errorf("passed %v", got)
	}
	if passed(run, token, strings.Repeat("d", 40)) != "" || passed(other, otherToken, commit) != "" {
		t.Error("a pass counts for another commit or run")
	}
	// The land service's own revert may put a file back untried; no other land of that commit may.
	var revert, land int64
	for kind, id := range map[string]*int64{"revert": &revert, "land": &land} {
		if err := g.d.Owner.QueryRow(t.Context(), `INSERT INTO repo_land_requests (account_id, run_id, repo, step, sha, attested, requested_at, kind, status, finished_at)
			SELECT account_id, id, 'github.com/acme/app', 0, $2, '', now(), $3, 'failed', now() FROM workflow_runs WHERE id = $1 RETURNING id`,
			run, strings.Repeat("e", 40), kind).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	for id, want := range map[int64]bool{revert: true, land: false} {
		if out := post(base+"/passed", token, map[string]any{"commit": strings.Repeat("e", 40), "land_request": id}, http.StatusOK); out["revert"] != want {
			t.Errorf("land request %d: %v, want revert %v", id, out, want)
		}
	}
	// No room: nothing is booked, whatever the run holds.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE hosts SET mem_total = 13::bigint << 30 WHERE name = 'host-a'`); err != nil {
		t.Fatal(err)
	}
	if out := post(base, token, begin(), http.StatusOK); out["id"] != nil || !strings.Contains(out["no_room"].(string), "needs 5.0 GiB memory") {
		t.Errorf("no room: %v", out)
	}
	if n := g.count(`SELECT count(*) FROM run_environment_tries WHERE finished_at IS NULL`); n != 0 {
		t.Errorf("%d tries open", n)
	}
	// The run's agents reach none of this: no route of their socket leads here.
	sock := filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "io", runner.AgentSockName)
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	resp, err := c.Post("http://agent"+base, "application/json", bytes.NewReader([]byte(`{}`)))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("the agent socket answered %d", resp.StatusCode)
	}
}
