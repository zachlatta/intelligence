package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/scheduler"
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
	// The checks of a commit get a passed file only in a run started without its environment.
	checks := func(commit string) map[string]any {
		return post("/api/v2/runs/"+run+"/environment/checks", token, map[string]any{"commit": commit}, http.StatusOK)
	}
	if out := checks(commit); out["source"] != "" {
		t.Errorf("an ordinary run's checks get %v", out)
	}
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET without_environment = true WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	post("/api/v2/runs/"+run+"/environment/checks", "", map[string]any{"commit": commit}, http.StatusUnauthorized)
	booked := func() int {
		return g.count(`SELECT (services_mem >> 20)::int FROM run_placements WHERE run_id = $1`, run)
	}
	if out := checks(commit); out["source"] != source || booked() != 1024 {
		t.Errorf("a repair run's checks get %v, with %d MB", out, booked())
	}
	if out := checks(strings.Repeat("d", 40)); out["source"] != "" {
		t.Errorf("an untried commit's checks get %v", out)
	}
	post("/api/v2/runs/"+run+"/environment/checks/finish", token, map[string]any{}, http.StatusOK)
	if booked() != 0 {
		t.Errorf("%d MB stay booked", booked())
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

// A repository whose required check needs the environment's service, values and setup. A repair run
// has none of them, and its gate says so; once its commit has passed a try, the gate's checks get
// them, for as long as they take, and pass, and the fix lands. No check is skipped, and the run still has no
// environment of its own.
func TestV2RepairRunsChecksGetTheTriedEnvironment(t *testing.T) {
	t.Parallel()
	seen := filepath.Join(t.TempDir(), "seen")
	const values = "env: {APP_DATABASE: \"postgresql://postgres@postgres/app\"}\n"
	needs := "sh ./needs " + seen
	g, eng := newEnvironmentRig(t, map[string]string{
		runner.EnvironmentFile: environmentYAML("64", values+"setup: [\"exit 9\"]\n"),
		// Its setup left a table in the database, played by a file; its service is up while it runs.
		"needs":          "test \"$APP_DATABASE\" = postgresql://postgres@postgres/app && test -s \"$1.table\" && echo ran >> \"$1\"\n",
		runner.GatesFile: "checks:\n  - {name: database, run: \"" + needs + "\"}\n"})
	d := landDefinition(g.repo)
	d.Steps = []workflow.Step{d.Steps[0], {ID: "check", Kind: workflow.KindGate, Title: "Check it", Instructions: "Check it."}, d.Steps[1]}
	first := g.start(g.workflow("Ship it", d), "Repair the environment")
	g.pass()
	g.deliver()
	if status, _, _ := g.run(first); status != workflow.Failed {
		t.Fatalf("a run of a bad file is %s", status)
	}
	run := g.retry(first, `{"withoutEnvironment":true}`)
	r := g.landing(run)
	const reviewer = "reviewer-1"
	before := len(eng.started()) // the failed start's
	if err := os.WriteFile(filepath.Join(r.work, runner.EnvironmentFile), []byte(environmentYAML("64", values+"setup: [\"echo widgets > "+seen+".table\"]\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	fix := r.commit(t, "repair it", nil)
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into the gate: %d %s", code, out)
	}
	g.daemon.SetAgents(runAgent(r.orch, ""), runAgent(reviewer, r.orch))
	g.deliver()
	checks := func() string {
		t.Helper()
		var s string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT coalesce(string_agg(check_name || ' ' || result, ',' ORDER BY id), '') FROM gate_attestations
			WHERE run_id = $1 AND kind = 'check' AND sha = $2`, run, fix).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := checks(); got != "database fail" || len(eng.started()) != before {
		t.Fatalf("untried, its checks are %q with services %v", got, eng.started())
	}
	if code, out := g.sockMove(run, reviewer, `{"move":"review","verdict":"pass","summary":"fine"}`); code != http.StatusOK {
		t.Fatalf("review: %d %s", code, out)
	}
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"checked"}`); code != http.StatusConflict {
		t.Fatalf("a failed required check lets the gate go: %d %s", code, out)
	}
	if said, res := g.tryEnvironment(run, fix); res.Result != runner.TryPassed {
		t.Fatalf("%+v\n%s", res, said)
	}
	if err := os.Remove(seen + ".table"); err != nil { // the try's own database is gone
		t.Fatal(err)
	}
	tried := len(eng.started())
	if code, out := g.sockMove(run, r.orch, `{"move":"next","recheck":true,"summary":"checked"}`); code != http.StatusConflict || !strings.Contains(out, "run again") {
		t.Fatalf("recheck: %d %s", code, out)
	}
	g.deliver()
	if got := checks(); got != "database fail,database pass" {
		t.Fatalf("tried, its checks are %q", got)
	}
	container := g.container(run)
	if got := eng.started()[tried:]; len(got) != 1 || got[0] != container+"-postgres" || len(eng.names()) != 0 {
		t.Errorf("the checks had services %v, and %v are left", got, eng.names())
	}
	if n := g.count(`SELECT services_mem::int FROM run_placements WHERE run_id = $1`, run); n != 0 {
		t.Errorf("%d bytes stay booked", n)
	}
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("out of the gate: %d %s", code, out)
	}
	if status, detail := g.askToLand(r); status != "landed" || g.remoteGit("rev-parse", "main") != fix {
		t.Fatalf("the fix: %s %s", status, detail)
	}
	if b, err := os.ReadFile(seen); err != nil || string(b) != "ran\n" {
		t.Errorf("the check ran %q (%v)", b, err)
	}
	if n := g.count(`SELECT count(*) FROM run_environments WHERE run_id = $1`, run); n != 0 || len(eng.names()) != 0 {
		t.Errorf("the run has %d environments and %v", n, eng.names())
	}
}

// Only the host of a live run has a saved setup made, with that run's credential: it gets a gateway token that
// opens tunnels and is no run's, and memory booked. From then on the host key alone says that it lives and
// how it ended, whatever became of the run; ended, its token is dead.
func TestSetupBuildRoutes(t *testing.T) {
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
	post := func(path, tok string, body map[string]any, want int) map[string]any {
		t.Helper()
		hd := map[string]string{"Authorization": "Bearer " + g.key}
		if tok != "" {
			hd[runTokenHeader] = tok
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
	base, commit, source := "/api/v2/runs/"+run+"/environment/setup-builds", strings.Repeat("c", 40), environmentYAML("1024", "setup: [make]\ncheck: {run: make, timeout: 5m}\n")
	begin := map[string]any{"container_id": container, "commit": commit, "source": source}
	post(base, "", begin, http.StatusUnauthorized)
	post(base, otherToken, begin, http.StatusForbidden)
	post(base, token, map[string]any{"container_id": container, "commit": "main", "source": source}, http.StatusBadRequest)
	post(base, token, map[string]any{"container_id": container, "commit": commit, "source": "version: 2\n"}, http.StatusBadRequest)

	first := post(base, token, begin, http.StatusOK)
	id, _ := first["id"].(string)
	igt, _ := first["token"].(string)
	if first["memory_mb"] != 4096.0 || first["limit_seconds"] != (10+10+20+5+1)*60.0 || !strings.HasPrefix(igt, "igt_") {
		t.Fatalf("booked %v", first)
	}
	var host, repo, got string
	var mem int64
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT host, repo, mem, result FROM saved_setup_builds WHERE id = $1 AND run_id = $2 AND commit_sha = $3`, id, run, commit).
		Scan(&host, &repo, &mem, &got); err != nil || mem != 5<<30 || got != "running" || repo == "" {
		t.Fatalf("recorded %s %s %d %s (%v)", host, repo, mem, got, err)
	}
	may := func() (s string) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT concat_ws(' ', d.host, d.providers, d.routes, d.run_credential_id, CASE WHEN d.revoked_at IS NULL THEN 'live' ELSE 'revoked' END)
			FROM derived_credentials d JOIN saved_setup_builds b ON b.credential_id = d.id WHERE b.id = $1 AND d.expires_at = $2`, id, first["expires_at"]).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := may(); got != host+" {} {"+runner.SetupRoute+"} live" { // and no run's
		t.Errorf("its token: %s", got)
	}
	alive := func(id string) any {
		return post("/api/v2/setup-builds/"+id+"/alive", "", map[string]any{}, http.StatusOK)["over"]
	}
	if alive(id) != false {
		t.Error("it is over as it begins")
	}
	said := "/api/v2/setup-builds/" + id + "/alive"
	for _, n := range []int{3 << 20, 5 << 20, 4 << 20} { // the most of a minute stays
		post(said, "", map[string]any{"memory_bytes": n}, http.StatusOK)
	}
	post(said, "", map[string]any{"memory_bytes": -1}, http.StatusBadRequest)
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT max(mem) FROM saved_setup_build_minutes WHERE build_id = $1`, id).Scan(&mem); err != nil || mem != 5<<20 {
		t.Errorf("it used %d (%v)", mem, err)
	}
	removed := func(id string) (s string) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT result || CASE WHEN removed_at IS NULL THEN '' ELSE ' removed' END FROM saved_setup_builds WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	post("/api/v2/setup-builds/"+run+"/alive", "", map[string]any{}, http.StatusNotFound)
	post("/api/v2/setup-builds/x/alive", "", map[string]any{}, http.StatusNotFound)

	// The run ends, and it goes on; its host then says how it went.
	g.move(run, `{"move":"fail","why":"done with it"}`)
	g.deliver()
	g.pass()
	if alive(id) != false {
		t.Error("it ended with its run")
	}
	end := "/api/v2/setup-builds/" + id + "/finish"
	post(end, "", map[string]any{"result": "passed"}, http.StatusBadRequest)
	post(end, "", map[string]any{"result": runner.SetupSaved, "bytes": -1}, http.StatusBadRequest)
	post(end, "", map[string]any{"result": runner.SetupSaved, "bytes": 4096, "error": "", "phases": []map[string]any{{"phase": "setup", "seconds": 4.5}}}, http.StatusOK)
	if got := removed(id); got != "saved" {
		t.Errorf("with its container still there: %s", got)
	}
	if out := post(end, "", map[string]any{"result": runner.SetupFailed, "bytes": 4096, "removed": true}, http.StatusOK); out["result"] != runner.SetupSaved || removed(id) != "saved removed" {
		t.Errorf("said twice, it became %v, %s", out, removed(id))
	}
	if alive(id) != true {
		t.Error("it is not over")
	}
	if got := may(); !strings.HasSuffix(got, " revoked") {
		t.Errorf("its token still works: %s", got)
	}
	post(base, token, begin, http.StatusUnauthorized) // the ended run's credential

	// A host makes one at a time: another means that the first is over.
	begin["container_id"] = "ir-" + strings.ReplaceAll(other, "-", "")[:12] + "-g0"
	again := "/api/v2/runs/" + other + "/environment/setup-builds"
	second := post(again, otherToken, begin, http.StatusOK)["id"].(string)
	third := post(again, otherToken, begin, http.StatusOK)["id"].(string)
	if alive(second) != true || alive(third) != false {
		t.Error("two are being made on one host")
	}
	if a, b := removed(second), removed(third); a != "interrupted removed" || b != "running" {
		t.Errorf("the first is %s, the other %s", a, b)
	}
	rec := call(t, g.h, http.MethodPost, "/api/sql", q("SELECT result, bytes FROM saved_setup_builds ORDER BY started_at, result"), sameOriginFetch)
	if rows := rec.Body.String(); !strings.Contains(rows, "saved") || !strings.Contains(rows, "4096") {
		t.Errorf("read with SQL: %s", rows)
	}
}

// The run's page says where its setup started from, and why not from a saved one.
func TestRunPageSaysWhereItsSetupStartedFrom(t *testing.T) {
	t.Parallel()
	g, _ := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("64", "setup: ['true']\n")})
	run := g.startFixed(t)
	if page := g.page(run); strings.Contains(page, `id="run-setup-copy"`) {
		t.Error("a host with saved setups off says something of them")
	}
	for detail, want := range map[string]string{
		"setup from nothing: no saved setup yet for this file, run image and inputs":         "Setup from nothing: no saved setup yet for this file, run image and inputs.",
		"setup from the saved copy: 1830 MB, made at 2026-01-02T03:04:05Z from 0123456789ab": "Setup from the saved copy: 1830 MB, made at 2026-01-02T03:04:05Z from 0123456789ab.",
	} {
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE run_container_events SET detail = $2 WHERE run_id = $1 AND phase = 'setup'`, run, detail); err != nil {
			t.Fatal(err)
		}
		if page := g.page(run); !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
}

// A host starts another making while its last one was never said to be over, and a pass that places a run ends that
// same one. Both take the pool's lock first and the making's row after it, so they come one after the other. The
// other way round each would have what the other waits for, until Postgres ended one of them.
func TestStartingASetupBuildDoesNotDeadlockWithPlacing(t *testing.T) {
	t.Parallel()
	g, _ := newEnvironmentRig(t, map[string]string{"x": "x\n"})
	run := g.startFixed(t)
	var st struct{ Root, Container string }
	b, err := os.ReadFile(filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "run.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		t.Fatal(err)
	}
	body := mustJSON(t, map[string]string{"container_id": st.Container, "commit": strings.Repeat("c", 40), "source": "version: 1\nsetup: [make]\n"})
	begin := func() *httptest.ResponseRecorder {
		return call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/environment/setup-builds", body,
			map[string]string{"Authorization": "Bearer " + g.key, runTokenHeader: st.Root})
	}
	if rec := begin(); rec.Code != http.StatusOK {
		t.Fatalf("the first: %d %s", rec.Code, rec.Body)
	}
	// It has all that the host can spare, so the next run ends it.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE saved_setup_builds SET mem = 1::bigint << 40`); err != nil {
		t.Fatal(err)
	}
	next := g.start(g.workflow("Ship more", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Add another feature")

	waiting := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			var got int
			if err := g.d.Owner.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
				AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%d wait for the pool, want %d", got, n)
			}
		}
	}
	passed, begun := make(chan error, 1), make(chan *httptest.ResponseRecorder, 1)
	if err := pgx.BeginFunc(t.Context(), g.d.Owner, func(tx pgx.Tx) error {
		if err := scheduler.LockRunPool(t.Context(), tx, run); err != nil {
			return err
		}
		go func() { passed <- g.sched.Pass(t.Context()) }()
		waiting(1) // the pass is next to have the pool
		go func() { begun <- begin() }()
		waiting(2) // and then the host, whatever it has locked by now
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-passed; err != nil {
		t.Errorf("the pass: %v", err)
	}
	if rec := <-begun; rec.Code != http.StatusOK {
		t.Errorf("the second making: %d %s", rec.Code, rec.Body)
	}
	var placed, results string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT (SELECT coalesce(host, 'nowhere') FROM run_placements WHERE run_id = $1),
			(SELECT string_agg(result || CASE WHEN removed_at IS NULL THEN '' ELSE ' removed' END, ',' ORDER BY started_at) FROM saved_setup_builds)`, next).Scan(&placed, &results); err != nil {
		t.Fatal(err)
	}
	if placed != "host-a" || results != "yielded removed,running" {
		t.Errorf("the run is placed on %s, the makings are %s", placed, results)
	}
}
