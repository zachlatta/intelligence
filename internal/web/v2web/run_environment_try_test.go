package v2web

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

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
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
	if err := g.d.Owner.QueryRow(ctx, `SELECT string_agg(status || ' ' || left(commit_sha, 12) || ' ' || (mem >> 20) || ' ' || (phases->-1->>'phase'), ',' ORDER BY created_at)
		FROM containers WHERE run_id = $1 AND finished_at IS NOT NULL AND kind = 'try'`, run).Scan(&tried); err != nil {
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

// The secrets a file lists are for runs of it. A try of a commit whose file lists one passes and asks
// the secret broker for nothing; so does a run started without its environment, which holds no token
// for the secrets route; a run that starts with the file asks.
func TestATryAndARepairRunAskForNoSecret(t *testing.T) {
	t.Parallel()
	const lists = "secrets: [{name: example/maps-key, why: the map tests call the live service}]\n"
	g, _ := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: environmentYAML("64", lists)})
	f := &fakeSecretRequests{}
	g.h.App.SetSecretRequests(f)
	routed := func(run string) int {
		t.Helper()
		return g.count(`SELECT count(*) FROM derived_credentials d JOIN run_credentials c ON c.id = d.run_credential_id
			WHERE c.run_id = $1 AND 'secrets' = ANY(d.routes)`, run)
	}
	wf := g.workflow("Ship it", landDefinition(g.repo))
	body, _ := json.Marshal(map[string]any{"workflowId": wf, "input": "Repair it", "withoutEnvironment": true})
	rec := call(t, g.h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
	var out struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &out); rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	g.pass()
	g.deliver()
	if status, _, _ := g.run(out.ID); status != workflow.Running {
		t.Fatalf("the run is %s", status)
	}
	r := g.landing(out.ID)
	commit := r.commit(t, "another check", map[string]string{runner.EnvironmentFile: environmentYAML("64", lists+"check: test -f README.md\n")})
	if said, res := g.tryEnvironment(out.ID, commit); res.Result != runner.TryPassed {
		t.Fatalf("the try: %+v\n%s", res, said)
	}
	var try string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM containers WHERE run_id = $1 AND kind = 'try'`, out.ID).Scan(&try); err != nil {
		t.Fatal(err)
	}
	if asked := append(f.Of(out.ID), f.Of(try)...); len(asked) != 0 || routed(out.ID) != 0 {
		t.Errorf("asked for %+v, %d tokens with the secrets route", asked, routed(out.ID))
	}
	with := g.start(wf, "Add a feature")
	g.pass()
	g.deliver()
	if got := f.Of(with); len(got) != 1 || got[0].Source != "repo" || got[0].Name != "example/maps-key" || routed(with) == 0 {
		t.Errorf("a run with its environment asked for %+v, %d tokens with the secrets route", got, routed(with))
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
	// The environment starts again for a commit's checks only once that commit, with that file, passed a try
	// of this run, for as long as the checks may take. How that ended is no pass of a try.
	own := func(purpose string, seconds int) map[string]any {
		in := begin()
		in["purpose"], in["checks_seconds"] = purpose, seconds
		return in
	}
	for _, purpose := range []string{"gate", "land"} {
		started := post(base, token, own(purpose, 600), http.StatusOK)
		if started["limit_seconds"] != (10+10+20+5+1+10)*60.0 {
			t.Errorf("for a %s: booked %v", purpose, started)
		}
		finish(started["id"], token, "passed", http.StatusOK)
	}
	for _, change := range []map[string]any{{"commit": strings.Repeat("d", 40)}, {"source": environmentYAML("1024", "")}} {
		in := own("gate", 600)
		for k, v := range change {
			in[k] = v
		}
		if out := post(base, token, in, http.StatusConflict); !strings.Contains(out["message"].(string), runner.RunTheTryFirst) {
			t.Errorf("untried: %v", out)
		}
	}
	post(base, token, own("deploy", 600), http.StatusBadRequest)
	post(base, token, own("gate", 5*3600), http.StatusBadRequest)
	post(base, token, own("try", 600), http.StatusBadRequest)
	post(base, otherToken, own("gate", 600), http.StatusForbidden)
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE containers SET status = 'failed' WHERE kind = 'try'`); err != nil {
		t.Fatal(err)
	}
	if got := passed(run, token, commit); got != "" {
		t.Errorf("a start for the checks counts as a passed try: %v", got)
	}
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE containers SET status = 'passed' WHERE id = $1`, second["id"]); err != nil {
		t.Fatal(err)
	}
	// A land is told what the run's sign-off showed of the file: nothing is needed where no person signs, and
	// a change counts as shown only when all of it was.
	signed := func(decision, policy, state string, full bool) any {
		t.Helper()
		if _, err := g.d.Owner.Exec(t.Context(), `INSERT INTO signoff_reviews (account_id, run_id, step, policy, decision, reasons, created_at, decided_at,
				environment_state, environment_full, environment_from, environment_fingerprint)
			SELECT account_id, id, 0, $2, $3, '[]', now(), now(), $4, $5, '-', 'shown-version' FROM workflow_runs WHERE id = $1`, run, policy, decision, state, full); err != nil {
			t.Fatal(err)
		}
		return post(base+"/passed", token, map[string]any{"commit": commit, "land_request": 0}, http.StatusOK)["signoff"]
	}
	for _, tt := range []struct {
		decision, policy, state string
		full                    bool
		want                    string
	}{
		{"auto", "none", "unavailable", false, `{"from":"","needed":false,"to":""}`},
		{"human", "always", "changed", true, `{"from":"-","needed":true,"to":"shown-version"}`},
		{"auto", "none", "unavailable", false, `{"from":"-","needed":true,"to":"shown-version"}`}, // decides nothing after a person did
		{"human", "always", "changed", false, `{"from":"","needed":true,"to":""}`},
		{"human", "risk", "unchanged", false, `{"from":"","needed":true,"to":""}`},
		{"auto", "risk", "unchanged", false, `{"from":"","needed":true,"to":""}`},
		{"human", "none", "unread", false, `{"from":"","needed":true,"to":""}`},
	} {
		if got := mustJSON(t, signed(tt.decision, tt.policy, tt.state, tt.full)); got != tt.want {
			t.Errorf("%s under %s, %s, full %v: %s, want %s", tt.decision, tt.policy, tt.state, tt.full, got, tt.want)
		}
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
	if n := g.count(`SELECT count(*) FROM containers WHERE kind IN ('try', 'gate', 'land') AND finished_at IS NULL`); n != 0 {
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
// has none of them, and its gate says to run the try first; once its commit has passed one, the gate's checks
// run in a container of their own that has them, and pass, and the fix lands. No check is skipped, and the
// run still has no environment of its own.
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
	if got := checks(); got != "environment-setup fail,database skipped" || len(eng.started()) != before {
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
	if got := checks(); got != "environment-setup fail,database skipped,database pass" {
		t.Fatalf("tried, its checks are %q", got)
	}
	// Beside the run, not in it: the setup it repairs has not landed.
	if got := eng.started()[tried:]; len(got) != 1 || got[0] == g.container(run)+"-postgres" || len(eng.names()) != 0 {
		t.Errorf("the checks had services %v, and %v are left", got, eng.names())
	}
	if n := g.count(`SELECT services_mem::int FROM run_placements WHERE run_id = $1`, run); n != 0 {
		t.Errorf("%d bytes stay booked", n)
	}
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("out of the gate: %d %s", code, out)
	}
	if b, err := os.ReadFile(seen); err != nil || string(b) != "ran\n" {
		t.Fatalf("after the gate, the check ran %q (%v)", b, err)
	}
	if status, detail := g.askToLand(r); status != "landed" || g.remoteGit("rev-parse", "main") != fix {
		t.Fatalf("the fix: %s %s", status, detail)
	}
	// At the gate, and again at the land: no earlier pass stands in for the checks of a changed file.
	if b, err := os.ReadFile(seen); err != nil || string(b) != "ran\nran\n" {
		t.Errorf("after the gate and land, the check ran %q (%v)", b, err)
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
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT host, repo, mem, status FROM containers WHERE id = $1 AND run_id = $2 AND commit_sha = $3`, id, run, commit).
		Scan(&host, &repo, &mem, &got); err != nil || mem != 5<<30 || got != "running" || repo == "" {
		t.Fatalf("recorded %s %s %d %s (%v)", host, repo, mem, got, err)
	}
	may := func() (s string) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT concat_ws(' ', d.host, d.providers, d.routes, d.run_credential_id, CASE WHEN d.revoked_at IS NULL THEN 'live' ELSE 'revoked' END)
			FROM derived_credentials d JOIN containers b ON b.credential_id = d.id WHERE b.id = $1 AND d.expires_at = $2`, id, first["expires_at"]).Scan(&s); err != nil {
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
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT max((m ->> 1)::bigint) FROM containers, jsonb_array_elements(state -> 'mem_minutes') m WHERE id = $1`, id).Scan(&mem); err != nil || mem != 5<<20 {
		t.Errorf("it used %d (%v)", mem, err)
	}
	// Each minute stays, newest first, also when a later one was said before it.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE containers SET state = jsonb_build_object('mem_minutes', jsonb_build_array(
		jsonb_build_array(now() + interval '1 hour', 7), jsonb_build_array(now() - interval '1 hour', 8))) WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	post(said, "", map[string]any{"memory_bytes": 5 << 20}, http.StatusOK)
	var minutes string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT string_agg(m ->> 1, ' ' ORDER BY n) FROM containers, jsonb_array_elements(state -> 'mem_minutes') WITH ORDINALITY x(m, n) WHERE id = $1`, id).
		Scan(&minutes); err != nil || minutes != "7 5242880 8" {
		t.Errorf("its minutes are %q (%v)", minutes, err)
	}
	removed := func(id string) (s string) {
		t.Helper()
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT status || CASE WHEN removed_at IS NULL THEN '' ELSE ' removed' END FROM containers WHERE id = $1`, id).Scan(&s); err != nil {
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

	// A second ask leaves the active making alone.
	begin["container_id"] = "ir-" + strings.ReplaceAll(other, "-", "")[:12] + "-g0"
	again := "/api/v2/runs/" + other + "/environment/setup-builds"
	second := post(again, otherToken, begin, http.StatusOK)["id"].(string)
	if busy := post(again, otherToken, begin, http.StatusOK); busy["no_room"] == nil || alive(second) != false || removed(second) != "running" {
		t.Error("the second ask interrupted an active build")
	}
	rec := call(t, g.h, http.MethodPost, "/api/sql", q("SELECT status, bytes FROM containers WHERE kind = 'build' ORDER BY created_at, status"), sameOriginFetch)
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
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE containers SET mem = 1::bigint << 40 WHERE kind = 'build'`); err != nil {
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
			(SELECT string_agg(status || CASE WHEN removed_at IS NULL THEN '' ELSE ' removed' END, ',' ORDER BY created_at) FROM containers WHERE kind = 'build')`, next).Scan(&placed, &results); err != nil {
		t.Fatal(err)
	}
	if placed != "host-a" || results != "yielded removed,running" {
		t.Errorf("the run is placed on %s, the makings are %s", placed, results)
	}
}

// Whatever the sign-off policy, a run whose change touches the environment file shows what it does to it,
// as a diff, where the sign-off is decided: on the run's page and on the inline card. One that leaves the
// file alone shows nothing.
func TestSignoffShowsTheSetupsChange(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.PublicURL = "https://intel.example.test" })
	_, token := mintMCP(t, g.h)
	for _, tc := range []struct {
		name, policy string
		human        bool
		file         string
	}{
		{"Risk", "risk", false, runner.EnvironmentFile},
		{"Always", "always", false, runner.EnvironmentFile},
		{"Required", "none", true, runner.EnvironmentFile},
		{"Other", "always", false, "docs/guide.md"},
	} {
		wf := g.workflow("Setup "+tc.name, signoffDefinition(g.repo, tc.policy, tc.human))
		run, work := g.startedRun(wf, "Setup "+tc.name)
		g.commit(work, tc.file, "version: 1\ncheck: make smoke-<b>test</b>\n")
		g.workMove(run, `{"move":"next","summary":"built it"}`)
		g.deliver()
		if tc.policy == "risk" {
			if said := g.lastMessage(run); !strings.Contains(said, runner.EnvironmentFile) || !strings.Contains(said, "say in the ask what it changes") {
				t.Errorf("the orchestrator is told %q", said)
			}
		}
		g.move(run, `{"move":"ask","note":"Please look at it."}`)
		body, _ := signoffPanel(t, g.h, showSignoff(t, g.h, token, run[:8]).EmbedURL)
		for where, got := range map[string]string{"page": g.page(run), "card": body} {
			shown := strings.Contains(got, "Changes how the repository is set up") && strings.Contains(got, "check: make smoke-&lt;b&gt;test&lt;/b&gt;")
			changed := tc.file == runner.EnvironmentFile
			if shown != changed || strings.Contains(got, "): unchanged.") == changed || strings.Contains(got, "smoke-<b>") || strings.Contains(got, "not read yet") {
				t.Errorf("%s: the %s shows the setup's change: %v", tc.name, where, shown)
			}
		}
		g.moveCode(run, `{"move":"fail","reason":"enough"}`)
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflow_runs SET status = 'canceled' WHERE id = $1`, run); err != nil {
			t.Fatal(err)
		}
	}
}

// The whole way of an ordinary run whose commit changes the environment file and needs the new one: its
// gate says to run the try first, then, tried, passes in an empty container with the new setup and
// services, and so does its land. The run keeps the environment it started with.
func TestV2RunLandsAChangedEnvironmentItsChecksNeed(t *testing.T) {
	t.Parallel()
	value := func(v string) string {
		return environmentYAML("64", "env: {APP_MODE: "+v+"}\nsetup: [\"echo $APP_MODE > $HOME/mode\"]\n")
	}
	needs := func(v string) string {
		return "checks:\n  - {name: mode, run: 'test \"$APP_MODE\" = " + v + " && test \"$(cat \"$HOME/mode\")\" = " + v + "'}\n"
	}
	g, eng := newEnvironmentRig(t, map[string]string{runner.EnvironmentFile: value("old"), runner.GatesFile: needs("old")})
	d := landDefinition(g.repo)
	d.Steps = []workflow.Step{d.Steps[0], {ID: "check", Kind: workflow.KindGate, Title: "Check it", Instructions: "Check it."}, d.Steps[1]}
	run := g.start(g.workflow("Ship it", d), "Change the setup")
	g.pass()
	g.deliver()
	r := g.landing(run)
	pinned := func() string {
		var s string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT source FROM run_environments WHERE run_id = $1`, run).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	if pinned() != value("old") {
		t.Fatalf("pinned %s", pinned())
	}
	for name, body := range map[string]string{runner.EnvironmentFile: value("new"), runner.GatesFile: needs("new")} {
		if err := os.WriteFile(filepath.Join(r.work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sha := r.commit(t, "another setup", nil)
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into the gate: %d %s", code, out)
	}
	const reviewer = "reviewer-1"
	g.daemon.SetAgents(runAgent(r.orch, ""), runAgent(reviewer, r.orch))
	g.deliver()
	if code, out := g.sockMove(run, reviewer, `{"move":"review","verdict":"pass","summary":"fine"}`); code != http.StatusOK {
		t.Fatalf("review: %d %s", code, out)
	}
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"checked"}`); code != http.StatusConflict || !strings.Contains(out, runner.RunTheTryFirst) {
		t.Fatalf("an untried setup: %d %s", code, out)
	}
	if said, res := g.tryEnvironment(run, sha); res.Result != runner.TryPassed {
		t.Fatalf("%+v\n%s", res, said)
	}
	if code, out := g.sockMove(run, r.orch, `{"move":"next","recheck":true,"summary":"checked"}`); code != http.StatusConflict || !strings.Contains(out, "run again") {
		t.Fatalf("recheck: %d %s", code, out)
	}
	g.deliver()
	if code, out := g.sockMove(run, r.orch, `{"move":"next","summary":"checked"}`); code != http.StatusOK {
		t.Fatalf("out of the gate: %d %s", code, out)
	}
	if status, detail := g.askToLand(r); status != "landed" || g.remoteGit("rev-parse", "main") != sha {
		t.Fatalf("the land: %s %s", status, detail)
	}
	if pinned() != value("old") || g.count(`SELECT (services_mem >> 20)::int FROM run_placements WHERE run_id = $1`, run) != 64 {
		t.Errorf("the run's own environment became %s", pinned())
	}
	if got := eng.names(); len(got) != 1 || got[0] != g.container(run)+"-postgres" {
		t.Errorf("services left: %v", got)
	}
	if !strings.Contains(g.page(run), "for its gate’s checks") {
		t.Error("the run's page does not say what the environment was started for")
	}
}

// setupRow is what run's latest sign-off has recorded of the environment file.
func (g *v2Rig) setupRow(run string) (state, reason, diff, fingerprint string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT environment_state, environment_reason, environment_change, environment_fingerprint
		FROM signoff_reviews WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, run).Scan(&state, &reason, &diff, &fingerprint); err != nil {
		g.t.Fatal(err)
	}
	return state, reason, diff, fingerprint
}

// A sign-off that Intelligence has not read the setup file for says so, not that it is unchanged, and waits:
// it cannot be approved, on the page, the card or by the API. Read, it can; and what it showed stays what it
// showed, whatever the run commits afterwards.
func TestAnApprovalWaitsUntilTheSetupFileIsRead(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.PublicURL = "https://intel.example.test" })
	_, token := mintMCP(t, g.h)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "always", false)), "A setup")
	file := "version: 1\ncheck: make smoke\n"
	g.commit(work, runner.EnvironmentFile, file)
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.move(run, `{"move":"ask","note":"Please look at it."}`)
	approve := func() (int, string) {
		rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Ship it","approve":true}`, sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	waits := func(when, reason string) {
		t.Helper()
		if state, why, _, _ := g.setupRow(run); state != "unread" || !strings.Contains(why, reason) {
			t.Fatalf("%s: %s (%s)", when, state, why)
		}
		if code, out := approve(); code != http.StatusConflict || !strings.Contains(out, "has not read yet") {
			t.Fatalf("%s, an approval: %d %s", when, code, out)
		}
		card, _ := signoffPanel(t, g.h, showSignoff(t, g.h, token, run[:8]).EmbedURL)
		for where, got := range map[string]string{"page": g.page(run), "card": card} {
			if !strings.Contains(got, "ile not read yet") || strings.Contains(got, "): unchanged.") {
				t.Errorf("%s, the %s does not say that it was not read", when, where)
			}
		}
		if !strings.Contains(card, `data-action="approve" disabled`) || !strings.Contains(g.page(run), `data-approve="true" disabled`) {
			t.Errorf("%s, it offers an approval", when)
		}
	}
	waits("before the checkpoint", "")

	// The checkpoint is lost. A later one is taken without anyone asking, but not at once.
	g.loseCheckpoint(run)
	wf := g.h.App.Workflows()
	waits("after a lost checkpoint", "the host restarted")
	checkpoints := func() int { return g.checkpoints(run) }
	if err := wf.ReconcileSignoffReviews(t.Context()); err != nil || checkpoints() != 1 {
		t.Fatalf("%d checkpoints at once (%v)", checkpoints(), err)
	}
	g.anHourLater(run)
	if err := wf.ReconcileSignoffReviews(t.Context()); err != nil || checkpoints() != 2 {
		t.Fatalf("%d checkpoints an hour later (%v)", checkpoints(), err)
	}
	g.deliver()
	state, _, diff, fingerprint := g.setupRow(run)
	if state != "changed" || !strings.Contains(diff, "+check: make smoke") || fingerprint != runner.EnvironmentFingerprint(file) {
		t.Fatalf("read: %s %s\n%s", state, fingerprint, diff)
	}

	// Another commit, and another checkpoint: the sign-off keeps what it showed.
	g.commit(work, runner.EnvironmentFile, "version: 1\ncheck: make other\n")
	g.askCheckpoint(run)
	g.deliver()
	if s, _, d, f := g.setupRow(run); s != state || d != diff || f != fingerprint {
		t.Errorf("a later checkpoint made it %s %s\n%s", s, f, d)
	}
	if code, out := approve(); code != http.StatusNoContent {
		t.Fatalf("an approval of what was read: %d %s", code, out)
	}
	if s, _, d, f := g.setupRow(run); s != state || d != diff || f != fingerprint {
		t.Errorf("approved, it became %s %s\n%s", s, f, d)
	}
}

// A change of the setup file is always a person's to sign where the policy asks for one: a review of the
// whole change that found nothing risky does not approve it.
func TestAChangedSetupFileIsAPersonsToSign(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "risk", false)), "A setup")
	g.commit(work, runner.EnvironmentFile, "version: 1\ncheck: make smoke\n")
	// The checkout does not have the file any more, but the commit does.
	if err := os.Remove(filepath.Join(work, runner.EnvironmentFile)); err != nil {
		t.Fatal(err)
	}
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.deliver()
	decision, reasons, _ := g.review(run)
	if state, _, diff, _ := g.setupRow(run); decision != "human" || !strings.Contains(strings.Join(reasons, "; "), "setup: the commits change") ||
		state != "changed" || !strings.Contains(diff, "+check: make smoke") {
		t.Errorf("decided %s %v, setup file %s", decision, reasons, state)
	}
}

// Where the workflow's policy is that no person signs, a changed setup file is approved as any change is.
func TestAPolicyOfNoneSignsAChangedSetupFile(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "none", false)), "A setup")
	g.commit(work, runner.EnvironmentFile, "version: 1\ncheck: make smoke\n")
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.deliver()
	if decision, _, _ := g.review(run); decision != "auto" {
		t.Errorf("decided %s", decision)
	}
	if _, _, step := g.run(run); step != 2 {
		t.Errorf("the run is at step %d", step)
	}
}

// checkpoints is how many checkpoints of run its host was asked for.
func (g *v2Rig) checkpoints(run string) int {
	g.t.Helper()
	return g.count(`SELECT count(*) FROM commands WHERE kind = 'run_container_checkpoint' AND args->>'runId' = $1`, run)
}

// askCheckpoint asks run's host for another checkpoint of it.
func (g *v2Rig) askCheckpoint(run string) {
	g.t.Helper()
	if err := pgx.BeginFunc(g.t.Context(), g.d.Owner, func(tx pgx.Tx) error {
		_, err := fleet.EnqueueTx(g.t.Context(), tx, "host-a", hostclient.RunContainerCheckpointKind,
			json.RawMessage(`{"runId":"`+run+`","reason":"manual"}`), time.Hour, time.Now())
		return err
	}); err != nil {
		g.t.Fatal(err)
	}
}

// loseCheckpoint has the checkpoint of run that its host was asked for fail.
func (g *v2Rig) loseCheckpoint(run string) {
	g.t.Helper()
	var id string
	if err := g.d.Owner.QueryRow(g.t.Context(), `UPDATE commands SET status = 'failed', error = 'the host restarted', finished_at = now()
		WHERE kind = 'run_container_checkpoint' AND args->>'runId' = $1 AND status = 'queued' RETURNING id::text`, run).Scan(&id); err != nil {
		g.t.Fatal(err)
	}
	if err := g.h.App.Workflows().CommandUpdated(g.t.Context(), id); err != nil {
		g.t.Fatal(err)
	}
}

// anHourLater makes all that run asked of its host, and its sign-off, an hour older.
func (g *v2Rig) anHourLater(run string) {
	g.t.Helper()
	for _, q := range []string{`UPDATE commands SET created_at = created_at - interval '1 hour' WHERE args->>'runId' = $1`,
		`UPDATE signoff_reviews SET created_at = created_at - interval '1 hour' WHERE run_id::text = $1`} {
		if _, err := g.d.Owner.Exec(g.t.Context(), q, run); err != nil {
			g.t.Fatal(err)
		}
	}
}

func (g *v2Rig) approve(run string) (int, string) {
	g.t.Helper()
	rec := call(g.t, g.h, http.MethodPost, "/api/workflow-runs/"+run+"/reply", `{"text":"Ship it","approve":true}`, sameOriginFetch)
	return rec.Code, rec.Body.String()
}

// An approval waits for the setup file, but not for good. After three more readings that fail the sign-off says
// that it could not be read, which is not that it is unchanged, and can be approved. The land is then told
// that nothing was shown, so a changed file does not land on it.
func TestAnApprovalNeverWaitsForGood(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.PublicURL = "https://intel.example.test" })
	_, token := mintMCP(t, g.h)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "always", false)), "A setup")
	g.commit(work, runner.EnvironmentFile, "version: 1\n")
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.move(run, `{"move":"ask","note":"Please look at it."}`)
	g.loseCheckpoint(run)
	for i := range 3 {
		if state, _, _, _ := g.setupRow(run); state != "unread" {
			t.Fatalf("after %d more readings: %s", i, state)
		}
		if code, out := g.approve(run); code != http.StatusConflict {
			t.Fatalf("after %d more readings, an approval: %d %s", i, code, out)
		}
		g.anHourLater(run)
		if err := g.h.App.Workflows().ReconcileSignoffReviews(t.Context()); err != nil || g.checkpoints(run) != i+2 {
			t.Fatalf("%d checkpoints (%v), want %d", g.checkpoints(run), err, i+2)
		}
		g.loseCheckpoint(run)
	}
	state, reason, diff, _ := g.setupRow(run)
	if state != "unreadable" || !strings.Contains(reason, "the host restarted") || diff != "" {
		t.Fatalf("after them all: %s (%s) %s", state, reason, diff)
	}
	g.anHourLater(run)
	if err := g.h.App.Workflows().ReconcileSignoffReviews(t.Context()); err != nil || g.checkpoints(run) != 4 {
		t.Fatalf("%d checkpoints (%v)", g.checkpoints(run), err)
	}
	card, _ := signoffPanel(t, g.h, showSignoff(t, g.h, token, run[:8]).EmbedURL)
	for where, got := range map[string]string{"page": g.page(run), "card": card} {
		if !strings.Contains(got, "etup file could not be read") || !strings.Contains(got, "the host restarted") || strings.Contains(got, "): unchanged.") {
			t.Errorf("the %s does not say that it could not be read", where)
		}
	}
	if code, out := g.approve(run); code != http.StatusNoContent {
		t.Fatalf("an approval: %d %s", code, out)
	}

	var st struct{ Root, Container string }
	b, err := os.ReadFile(filepath.Join(g.state, strings.ReplaceAll(run, "-", "")[:12], "run.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		t.Fatal(err)
	}
	rec := call(t, anon(g.h), http.MethodPost, "/api/v2/runs/"+run+"/environment/tries/passed",
		mustJSON(t, map[string]any{"container_id": st.Container, "commit": strings.Repeat("c", 40), "land_request": 0}),
		map[string]string{"Authorization": "Bearer " + g.key, runTokenHeader: st.Root})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"signoff":{"needed":true,"from":"","to":""}`) {
		t.Errorf("a land is told: %d %s", rec.Code, rec.Body)
	}
}

// A host that never says how a checkpoint ended does not keep a sign-off waiting either.
func TestASilentHostDoesNotKeepAnApprovalWaiting(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, _ := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "always", false)), "A setup")
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.move(run, `{"move":"ask","note":"Please look at it."}`)
	for range 4 {
		g.anHourLater(run)
		if err := g.h.App.Workflows().ReconcileSignoffReviews(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if state, reason, _, _ := g.setupRow(run); state != "unreadable" || !strings.Contains(reason, "no checkpoint") || g.checkpoints(run) != 4 {
		t.Fatalf("%s (%s) after %d checkpoints", state, reason, g.checkpoints(run))
	}
	if code, out := g.approve(run); code != http.StatusNoContent {
		t.Errorf("an approval: %d %s", code, out)
	}
}

// A setup file that cannot be shown for what the commit holds is not read again at that commit: the sign-off
// says what to fix, and that the run goes back for it.
func TestASetupFileToFixIsNotReadAgain(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "always", false)), "A setup")
	g.commit(work, runner.EnvironmentFile, "version: 1\n# ghp_"+strings.Repeat("a", 36)+"\n")
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.deliver()
	g.move(run, `{"move":"ask","note":"Please look at it."}`)
	before := g.checkpoints(run)
	for range 5 {
		g.anHourLater(run)
		if err := g.h.App.Workflows().ReconcileSignoffReviews(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	state, reason, _, _ := g.setupRow(run)
	if state != "unread" || !strings.Contains(reason, "line 2") || g.checkpoints(run) != before {
		t.Fatalf("%s (%s), %d more checkpoints", state, reason, g.checkpoints(run)-before)
	}
	if code, out := g.approve(run); code != http.StatusConflict || !strings.Contains(out, "send the run back to fix that") || strings.Contains(out, "again by itself") {
		t.Errorf("an approval: %d %s", code, out)
	}
	if page := g.page(run); !strings.Contains(page, "waiting does not help") || !strings.Contains(page, "line 2") {
		t.Error("the page does not say what to fix")
	}
}

// What the commits need fixed stays what the sign-off says when a later checkpoint of the run fails: that one
// read nothing, so the file is not read again for it, nor called unreadable, however often it was read before.
func TestALateFailedCheckpointPreservesAFixableSetupCause(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "always", false)), "A setup")
	g.commit(work, runner.EnvironmentFile, "version: 1\n# ghp_"+strings.Repeat("a", 36)+"\n")
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.deliver()
	g.move(run, `{"move":"ask","note":"Please look at it."}`)
	_, cause, _, _ := g.setupRow(run)
	if !strings.Contains(cause, "line 2") {
		t.Fatalf("the cause to fix: %q", cause)
	}
	for _, readings := range []int{0, 3} {
		if _, err := g.d.Owner.Exec(t.Context(), `UPDATE signoff_reviews SET environment_readings = $2 WHERE run_id = $1`, run, readings); err != nil {
			t.Fatal(err)
		}
		g.askCheckpoint(run)
		g.loseCheckpoint(run)
		before := g.checkpoints(run)
		g.anHourLater(run)
		if err := g.h.App.Workflows().ReconcileSignoffReviews(t.Context()); err != nil {
			t.Fatal(err)
		}
		state, reason, _, _ := g.setupRow(run)
		fix := g.count(`SELECT count(*) FROM signoff_reviews WHERE run_id = $1 AND environment_fix AND environment_readings = $2`, run, readings)
		if state != "unread" || reason != cause || fix != 1 || g.checkpoints(run) != before {
			t.Errorf("after %d readings: %s (%s), %d to fix, %d more checkpoints", readings, state, reason, fix, g.checkpoints(run)-before)
		}
		if code, out := g.approve(run); code != http.StatusConflict || !strings.Contains(out, "send the run back to fix that") {
			t.Errorf("after %d readings, an approval: %d %s", readings, code, out)
		}
	}
}

// The largest change of a setup file there can be, of characters that all grow when they are shown and sent,
// costs the run no checkpoint: its files are stored, its result fits a host's message many times over, and
// the sign-off says that the change was not shown in full.
func TestALargeSetupChangeArrivesWithItsCheckpoint(t *testing.T) {
	t.Parallel()
	const most = 64 << 10 // an environment file's size limit
	g := newV2Rig(t)
	run, work := g.startedRun(g.workflow("Setup", signoffDefinition(g.repo, "always", false)), "A setup")
	g.landElsewhere(map[string]string{runner.EnvironmentFile: strings.Repeat("\u202e", most/len("\u202e"))})
	e2eGit(t, work, "fetch", "-q", "origin")
	e2eGit(t, work, "reset", "-q", "--hard", "origin/main")
	g.commit(work, runner.EnvironmentFile, strings.Repeat("\x01", most))
	g.workMove(run, `{"move":"next","summary":"built it"}`)
	g.deliver()
	var status string
	var raw []byte
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT status, result FROM commands WHERE kind = 'run_container_checkpoint' AND args->>'runId' = $1`, run).Scan(&status, &raw); err != nil {
		t.Fatal(err)
	}
	if n := g.count(`SELECT count(*) FROM run_artifacts WHERE run_id = $1 AND uploaded_at IS NOT NULL`, run); status != hostclient.CommandSucceeded || n == 0 {
		t.Fatalf("the checkpoint %s, with %d stored files", status, n)
	}
	var res hostclient.CommandResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	frame := mustJSON(t, hostclient.Frame{Type: hostclient.CommandUpdateFrame, Update: &hostclient.CommandUpdate{Status: status, Result: json.RawMessage(mustJSON(t, res))}})
	if len(frame) > hostclient.MaxFrame/4 {
		t.Errorf("its message is %d bytes, of %d", len(frame), hostclient.MaxFrame)
	}
	var full bool
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT environment_full FROM signoff_reviews WHERE run_id = $1`, run).Scan(&full); err != nil {
		t.Fatal(err)
	}
	if state, _, diff, _ := g.setupRow(run); state != "changed" || full || !strings.HasPrefix(diff, "NOT SHOWN IN FULL") {
		t.Errorf("the sign-off: %s, full %v, %.80s", state, full, diff)
	}
}
