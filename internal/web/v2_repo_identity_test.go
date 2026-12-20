package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// fakeSecretRequests is the secret broker's Evaluate, recording what each run asked for.
type fakeSecretRequests struct {
	mu   sync.Mutex
	reqs map[string][]secretbroker.Requested // by run
	acct []int64
}

func (f *fakeSecretRequests) Evaluate(_ context.Context, account int64, o secretbroker.Owner, reqs []secretbroker.Requested) ([]secretbroker.Decision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reqs == nil {
		f.reqs = map[string][]secretbroker.Requested{}
	}
	f.reqs[o.RunID] = append(f.reqs[o.RunID], reqs...)
	f.acct = append(f.acct, account)
	var out []secretbroker.Decision
	for _, r := range reqs {
		out = append(out, secretbroker.Decision{Name: r.Name, Status: "ungranted"})
	}
	return out, nil
}

func (f *fakeSecretRequests) of(run string) []secretbroker.Requested {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[run]
}

// v2RunRepo is a run's repository as the container clones it and as the secret broker authorizes
// it ("" for NULL).
func (g *v2Rig) v2RunRepo(run string) (repo, repoURL string) {
	g.t.Helper()
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT repo, coalesce(repo_url, '') FROM workflow_runs WHERE id = $1`, run).Scan(&repo, &repoURL); err != nil {
		g.t.Fatal(err)
	}
	return repo, repoURL
}

// createArgs is the newest generation's create command: the finder's choice queues a second one.
func (g *v2Rig) createArgs(run string) hostclient.RunContainerCreateArgs {
	g.t.Helper()
	var raw json.RawMessage
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT args FROM commands WHERE kind = 'run_container_create' AND args->>'runId' = $1
		ORDER BY created_at DESC LIMIT 1`, run).Scan(&raw); err != nil {
		g.t.Fatal(err)
	}
	var a hostclient.RunContainerCreateArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		g.t.Fatal(err)
	}
	return a
}

// reportRepos has host-a report a checkout of each directory with its origin, as its Paseo daemon
// does (hosts.projects, read through host_repositories).
func (g *v2Rig) reportRepos(dirOrigin map[string]string) {
	g.t.Helper()
	var projects []map[string]string
	for dir, origin := range dirOrigin {
		projects = append(projects, map[string]string{"kind": "git", "directory": dir, "name": dir[strings.LastIndex(dir, "/")+1:], "originUrl": origin})
	}
	b, _ := json.Marshal(projects)
	if _, err := g.d.Owner.Exec(g.t.Context(), `UPDATE hosts SET projects = $1 WHERE name = 'host-a'`, b); err != nil {
		g.t.Fatal(err)
	}
}

// A fixed V2 project's run carries the repository's one identity: the https URL its container
// clones and the canonical github.com/<owner>/<repo> the secret broker authorizes the
// container's git credential against (workflow_runs.repo_url). Before, the launcher wrote only
// repo and the broker read only repo_url, so no run could read its own private repository.
func TestV2FixedRunCarriesRepoURL(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Fixed", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: "https://github.com/Example-Org/Example-Repo.git"}))
	run := g.start(wf, "Fix the README")
	repo, repoURL := g.v2RunRepo(run)
	if repo != "https://github.com/Example-Org/Example-Repo" || repoURL != "github.com/example-org/example-repo" {
		t.Fatalf("repo %q repo_url %q", repo, repoURL)
	}
	g.pass()
	if a := g.createArgs(run); a.Repo != repo || strings.Join(a.Routes, ",") != "ssh,pdw" {
		t.Fatalf("run_container_create repo %q routes %v: a workflow that names no pdw gets the ssh route and pdw (read by default)", a.Repo, a.Routes)
	}
}

// A run started with an explicit repository resolves it to the same identity, in any form a
// caller names it: an https URL, a GitHub ssh remote, or a directory a host of the account
// reports (what V1 proposals and agents name), by its origin. A directory no host reports with a
// GitHub origin is refused, and so is a V1-style relative name.
func TestV2ExplicitRepoResolves(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	g.reportRepos(map[string]string{
		"/srv/example-repo": "git" + "@github.com:example-org/example-repo.git",
		"/srv/local-only":   "",
	})
	wf := g.workflow("Match", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."}))
	startWith := func(repo string) (int, string) {
		body, _ := json.Marshal(map[string]string{"workflowId": wf, "input": "Fix it", "repo": repo})
		rec := call(t, g.h, http.MethodPost, "/api/workflow-runs", string(body), sameOriginFetch)
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out.ID == "" {
			return rec.Code, rec.Body.String()
		}
		return rec.Code, out.ID
	}
	for _, in := range []string{"/srv/example-repo", "git" + "@github.com:example-org/example-repo.git", "https://github.com/example-org/example-repo.git"} {
		code, run := startWith(in)
		if code/100 != 2 {
			t.Fatalf("repo %q: %d %s", in, code, run)
		}
		repo, repoURL := g.v2RunRepo(run)
		if repo != "https://github.com/example-org/example-repo" || repoURL != "github.com/example-org/example-repo" {
			t.Fatalf("repo %q: run repo %q repo_url %q", in, repo, repoURL)
		}
	}
	for _, in := range []string{"/srv/local-only", "/srv/unknown", "example-repo"} {
		if code, body := startWith(in); code != http.StatusBadRequest {
			t.Fatalf("repo %q: %d %s, want 400", in, code, body)
		}
	}
}

// The project finder's choice sets repo_url with the repository, and none clears both.
func TestV2FinderChoiceSetsRepoURL(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	wf := g.workflow("Find", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."}))
	run := g.start(wf, "Fix the README")
	g.pass()
	if kinds := g.deliver(); strings.Join(kinds, ",") != "run_container_create,create_agent" {
		t.Fatalf("host-a ran %v", kinds)
	}
	g.move(run, `{"move":"project","directory":"https://github.com/Example-Org/Example-Repo.git"}`)
	repo, repoURL := g.v2RunRepo(run)
	if repo != "https://github.com/Example-Org/Example-Repo" || repoURL != "github.com/example-org/example-repo" {
		t.Fatalf("after the finder's choice: repo %q repo_url %q", repo, repoURL)
	}
	if a := g.createArgs(run); a.Repo != repo || a.Generation != 1 {
		t.Fatalf("the next generation clones %q (generation %d)", a.Repo, a.Generation)
	}
}

// A V2 workflow gets PDW by default, as a V1 run's agents do on their host: its runs' gateway
// tokens carry the pdw route, and its containers the pdw CLI (the host's tools directory,
// read-only) set up to reach PDW through the gateway, whether it names pdw (read) or, like an older
// definition, names none. A workflow that opts out (pdw none) gets neither the route nor the PDW
// settings.
func TestV2PDWWorkflowGetsThePDWRoute(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	d := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	d.PDW = workflow.PDWRead
	run := g.start(g.workflow("PDW", d), "Read the warehouse")
	byDefault := g.start(g.workflow("Default", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})), "Fix it")
	out := v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo})
	out.PDW = workflow.PDWNone
	plain := g.start(g.workflow("No PDW", out), "Fix it")
	g.pass()
	for _, r := range []string{run, byDefault} {
		if a := g.createArgs(r); strings.Join(a.Routes, ",") != "ssh,pdw" {
			t.Fatalf("routes %v, want ssh,pdw", a.Routes)
		}
	}
	if a := g.createArgs(plain); strings.Join(a.Routes, ",") != "ssh" {
		t.Fatalf("a workflow that opts out of PDW has routes %v, want ssh alone", a.Routes)
	}
	g.deliver()
	spec := func(run string) runner.ContainerSpec {
		g.t.Helper()
		eng := g.eng
		eng.mu.Lock()
		defer eng.mu.Unlock()
		for _, s := range eng.specs {
			if s.Labels[runner.LabelRun] == run {
				return s
			}
		}
		t.Fatalf("no container for run %s", run)
		return runner.ContainerSpec{}
	}
	s := spec(run)
	if s.Env[runner.EnvPDW] != "on" {
		t.Fatalf("the PDW run's container env %v lacks %s=on", s.Env, runner.EnvPDW)
	}
	if s := spec(byDefault); s.Env[runner.EnvPDW] != "on" {
		t.Fatalf("the default run's container env %v lacks %s=on", s.Env, runner.EnvPDW)
	}
	tools := false
	for _, m := range s.Mounts {
		if m.Target == runner.ToolsDir && m.Source == g.tools && m.ReadOnly {
			tools = true
		}
	}
	if !tools {
		t.Fatalf("the container's mounts %+v lack the host's tools directory, read-only at %s", s.Mounts, runner.ToolsDir)
	}
	if v, ok := spec(plain).Env[runner.EnvPDW]; ok {
		t.Fatalf("a run that opts out of pdw has %s=%q", runner.EnvPDW, v)
	}
}

// A run proposal for a V2 workflow is checked as a V2 run will be: a workflow with no host (any
// container host) can be proposed, and its repo is the repository's URL, or a directory a host of
// the account reports, resolved by its origin, not a directory on the workflow's host. Approval
// starts the run with the repository's one identity.
func TestV2RunProposalRepo(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	g.reportRepos(map[string]string{"/srv/example-repo": "https://github.com/example-org/example-repo.git"})
	d := v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."})
	d.Host, d.Runtime = "", workflow.RuntimeV2
	body, _ := json.Marshal(map[string]any{"name": "Any host", "definition": d})
	rec := call(t, g.h, http.MethodPost, "/api/workflows", string(body), sameOriginFetch)
	var created struct {
		ID string `json:"id"`
	}
	if _ = json.Unmarshal(rec.Body.Bytes(), &created); rec.Code != http.StatusCreated || created.ID == "" {
		t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	wf := created.ID
	propose := func(repo string) (int, string) {
		b, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wf, "input": "Fix it", "summary": "Fix it", "repo": repo})
		rec := call(t, anon(g.h), http.MethodPost, "/api/workflow-proposals", string(b), map[string]string{"Authorization": "Bearer " + g.key})
		var p struct{ ID string }
		_ = json.Unmarshal(rec.Body.Bytes(), &p)
		if p.ID == "" {
			return rec.Code, rec.Body.String()
		}
		return rec.Code, p.ID
	}
	for _, in := range []string{"https://github.com/example-org/example-repo", "/srv/example-repo"} {
		code, id := propose(in)
		if code != http.StatusCreated {
			t.Fatalf("propose repo %q: %d %s", in, code, id)
		}
		if rec := call(t, g.h, http.MethodPost, "/api/workflow-proposals/"+id+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
			t.Fatalf("approve repo %q: %d %s", in, rec.Code, rec.Body)
		}
		var run string
		if err := g.d.Owner.QueryRow(t.Context(), `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, id).Scan(&run); err != nil {
			t.Fatal(err)
		}
		repo, repoURL := g.v2RunRepo(run)
		if repo != "https://github.com/example-org/example-repo" || repoURL != "github.com/example-org/example-repo" {
			t.Fatalf("proposed repo %q: run repo %q repo_url %q", in, repo, repoURL)
		}
	}
	if code, body := propose("/srv/unknown"); code != http.StatusBadRequest {
		t.Fatalf("an unreported directory: %d %s, want 400", code, body)
	}
}

// When a run container is admitted (its host mints its run credential), the server asks the
// secret broker for the workflow's PDW access, under the account's pdw catalog entry: the request
// half of requested ∩ granted, which the broker's /pdw/ route checks. A workflow that names no pdw
// asks for read, the default; one that opts out (pdw none), or an account with no pdw entry, asks
// for nothing.
func TestV2AdmissionRequestsDeclaredPDW(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	f := &fakeSecretRequests{}
	g.h.srv.cfg.SecretRequests = f
	d := v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."})
	d.PDW = workflow.PDWRead
	withPDW := g.workflow("PDW", d)
	byDefault := g.workflow("Default", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."}))
	out := v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."})
	out.PDW = workflow.PDWNone
	without := g.workflow("No PDW", out)

	// No pdw catalog entry yet: nothing to ask for.
	early := g.start(withPDW, "Read the warehouse")
	g.pass()
	g.deliver()
	if got := f.of(early); len(got) != 0 {
		t.Fatalf("with no pdw catalog entry the run asked for %+v", got)
	}

	if _, err := g.d.Owner.Exec(ctx, `INSERT INTO secret_catalog (account_id, name, engine, delivery_default, sensitivity)
		SELECT account_id, 'example/pdw', 'pdw', 'proxy', 'high' FROM workflow_runs WHERE id = $1`, early); err != nil {
		t.Fatal(err)
	}
	run := g.start(withPDW, "Read the warehouse")
	def := g.start(byDefault, "Read the warehouse")
	plain := g.start(without, "Fix the README")
	g.pass()
	g.deliver()
	for _, r := range []string{run, def} {
		got := f.of(r)
		if len(got) != 1 || got[0].Name != "example/pdw" || got[0].Access != "read" || got[0].Source != "workflow" {
			t.Fatalf("the PDW run asked for %+v, want example/pdw read from its workflow", got)
		}
	}
	if got := f.of(plain); len(got) != 0 {
		t.Fatalf("a workflow that opts out of pdw asked for %+v", got)
	}
}

// A V2 workflow's declared proxy secrets are requested at admission, each by name with source
// workflow, beside its PDW access: the request half the broker's /secrets/<name>/ route checks.
func TestV2AdmissionRequestsDeclaredSecrets(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	f := &fakeSecretRequests{}
	g.h.srv.cfg.SecretRequests = f
	d := v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."})
	d.Secrets = []string{"example/STRIPE_KEY", "example/APIFY_TOKEN"}
	wf := g.workflow("Secrets", d)
	run := g.start(wf, "Refund the order")
	g.pass()
	g.deliver()
	got := f.of(run)
	if len(got) != 2 || got[0].Name != "example/STRIPE_KEY" || got[1].Name != "example/APIFY_TOKEN" ||
		got[0].Source != "workflow" || got[0].Delivery != "proxy" {
		t.Fatalf("the run asked for %+v, want both declared secrets by proxy from its workflow", got)
	}

	// With a pdw catalog entry, the default asks for read-only PDW beside the declared secrets,
	// and none drops PDW alone: the secrets are still asked for, and their routes and ssh stay.
	if _, err := g.d.Owner.Exec(context.Background(), `INSERT INTO secret_catalog (account_id, name, engine, delivery_default, sensitivity)
		SELECT account_id, 'example/pdw', 'pdw', 'proxy', 'high' FROM workflow_runs WHERE id = $1`, run); err != nil {
		t.Fatal(err)
	}
	out := d
	out.PDW = workflow.PDWNone
	byDefault := g.start(wf, "Refund the order")
	optOut := g.start(g.workflow("Secrets, no PDW", out), "Refund the order")
	g.pass()
	g.deliver()
	names := func(r string) string {
		var n []string
		for _, q := range f.of(r) {
			n = append(n, q.Name+":"+q.Access+q.Delivery)
		}
		return strings.Join(n, ",")
	}
	if got := names(byDefault); got != "example/pdw:read,example/STRIPE_KEY:proxy,example/APIFY_TOKEN:proxy" {
		t.Errorf("the default run asked for %s", got)
	}
	if got := names(optOut); got != "example/STRIPE_KEY:proxy,example/APIFY_TOKEN:proxy" {
		t.Errorf("the run that opts out of pdw asked for %s", got)
	}
	for r, want := range map[string]string{
		byDefault: "ssh,pdw,secrets/example/STRIPE_KEY,secrets/example/APIFY_TOKEN",
		optOut:    "ssh,secrets/example/STRIPE_KEY,secrets/example/APIFY_TOKEN",
	} {
		if a := g.createArgs(r); strings.Join(a.Routes, ",") != want {
			t.Errorf("run %s routes %v, want %s", r, a.Routes, want)
		}
	}
	// The ssh route is only a place to ask: admission grants no SSH access.
	var grants int
	if err := g.d.Owner.QueryRow(context.Background(), `SELECT count(*) FROM ssh_grants`).Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("admission made %d SSH grant(s): %v", grants, err)
	}
}

// v2HostlessWorkflow makes a V2 workflow of project with no host (any container host) and
// returns its id and account.
func (g *v2Rig) v2HostlessWorkflow(name string, project workflow.Project) (string, int64) {
	g.t.Helper()
	d := v2Definition(project)
	d.Host, d.Runtime = "", workflow.RuntimeV2
	body, _ := json.Marshal(map[string]any{"name": name, "definition": d})
	rec := call(g.t, g.h, http.MethodPost, "/api/workflows", string(body), sameOriginFetch)
	var created struct {
		ID string `json:"id"`
	}
	if _ = json.Unmarshal(rec.Body.Bytes(), &created); rec.Code != http.StatusCreated || created.ID == "" {
		g.t.Fatalf("create workflow: %d %s", rec.Code, rec.Body)
	}
	var acct int64
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT account_id FROM workflows WHERE id = $1`, created.ID).Scan(&acct); err != nil {
		g.t.Fatal(err)
	}
	return created.ID, acct
}

// proposeRun proposes a run of wf with the host's key, with no repo, and returns the proposal.
func (g *v2Rig) proposeRun(wf string) string {
	g.t.Helper()
	b, _ := json.Marshal(map[string]any{"operation": "run", "workflowId": wf, "input": "Fix it", "summary": "Fix it"})
	rec := call(g.t, anon(g.h), http.MethodPost, "/api/workflow-proposals", string(b), map[string]string{"Authorization": "Bearer " + g.key})
	var p struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &p); rec.Code != http.StatusCreated || p.ID == "" {
		g.t.Fatalf("propose: %d %s", rec.Code, rec.Body)
	}
	return p.ID
}

// Editing a V2 run proposal on its review page, and an agent's prefill of one, follow the rules
// a new V2 run proposal does (TestV2RunProposalRepo): the repo is resolved to the URL the
// container clones and stored so, a directory no host reports is refused at once rather than at
// approval, a host is any of the account's (or auto) with no V1 host-directory check, and a fixed
// project takes no repo.
func TestV2RunProposalEditAndPrefillRepo(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	g.reportRepos(map[string]string{"/srv/example-repo": "https://github.com/example-org/example-repo.git"})
	const want = "https://github.com/example-org/example-repo"
	wf, acct := g.v2HostlessWorkflow("Any host", workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick the repository."})
	prop := g.proposeRun(wf)
	edit := func(prop, repo, host string) (int, string) {
		b, _ := json.Marshal(map[string]any{"input": "Fix it", "summary": "Fix it", "repo": repo, "host": host})
		rec := call(t, g.h, http.MethodPost, "/api/workflow-proposals/"+prop+"/edit", string(b), sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	stored := func(prop string) (repo, host string) {
		if err := g.d.Owner.QueryRow(ctx, `SELECT repo, host FROM workflow_proposals WHERE id = $1`, prop).Scan(&repo, &host); err != nil {
			t.Fatal(err)
		}
		return repo, host
	}
	for _, tc := range []struct{ repo, host, wantHost string }{
		{"git" + "@github.com:example-org/example-repo.git", "", ""},
		{"/srv/example-repo", "", ""},
		{want, "host-a", "host-a"},
		{want + ".git", workflow.HostAuto, workflow.HostAuto},
	} {
		if code, body := edit(prop, tc.repo, tc.host); code != http.StatusNoContent {
			t.Fatalf("edit repo %q host %q: %d %s", tc.repo, tc.host, code, body)
		}
		if repo, host := stored(prop); repo != want || host != tc.wantHost {
			t.Fatalf("edit repo %q host %q stored repo %q host %q", tc.repo, tc.host, repo, host)
		}
	}
	for _, tc := range []struct{ repo, host string }{{"/srv/unknown", ""}, {"example-repo", ""}, {want, "no-such-host"}} {
		if code, body := edit(prop, tc.repo, tc.host); code != http.StatusBadRequest {
			t.Fatalf("edit repo %q host %q: %d %s, want 400", tc.repo, tc.host, code, body)
		}
	}

	prefill := func(prop, repo, host string) (string, error) {
		res, err := g.h.srv.wf.PrefillForAccount(ctx, acct, "mcp:test", workflow.PrefillRequest{Target: prop, Repo: repo, Host: host, Note: "Try this"})
		if err != nil {
			return "", err
		}
		var r string
		if err := g.d.Owner.QueryRow(ctx, `SELECT repo FROM workflow_prefill_entries WHERE id = $1`, res.ID).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r, nil
	}
	for _, tc := range []struct{ repo, host string }{{"git" + "@github.com:example-org/example-repo.git", ""}, {"/srv/example-repo", "host-a"}, {want, workflow.HostAuto}} {
		if r, err := prefill(prop, tc.repo, tc.host); err != nil || r != want {
			t.Fatalf("prefill repo %q host %q: stored %q, %v", tc.repo, tc.host, r, err)
		}
	}
	for _, tc := range []struct{ repo, host string }{{"/srv/unknown", ""}, {want, "no-such-host"}} {
		var pe *workflow.PrefillError
		if _, err := prefill(prop, tc.repo, tc.host); !errors.As(err, &pe) || pe.Status != http.StatusBadRequest {
			t.Fatalf("prefill repo %q host %q: %v, want a 400 refusal", tc.repo, tc.host, err)
		}
	}

	// A fixed V2 project takes no repo, edited or prefilled.
	fixed, _ := g.v2HostlessWorkflow("Fixed", workflow.Project{Mode: workflow.ProjectFixed, Directory: want})
	fp := g.proposeRun(fixed)
	if code, body := edit(fp, want, ""); code != http.StatusBadRequest {
		t.Fatalf("edit a fixed V2 proposal's repo: %d %s, want 400", code, body)
	}
	if _, err := prefill(fp, want, ""); err == nil {
		t.Fatal("a prefill gave a fixed V2 proposal a repo")
	}
	if code, body := edit(fp, "", "host-a"); code != http.StatusNoContent {
		t.Fatalf("edit a fixed V2 proposal's host: %d %s", code, body)
	}

	// Approval starts the edited run with the repository's one identity.
	if code, body := edit(prop, "git"+"@github.com:example-org/example-repo.git", ""); code != http.StatusNoContent {
		t.Fatalf("edit: %d %s", code, body)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-proposals/"+prop+"/approve", `{}`, sameOriginFetch); rec.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	var run string
	if err := g.d.Owner.QueryRow(ctx, `SELECT started_run_id::text FROM workflow_proposals WHERE id = $1`, prop).Scan(&run); err != nil {
		t.Fatal(err)
	}
	if repo, repoURL := g.v2RunRepo(run); repo != want || repoURL != "github.com/example-org/example-repo" {
		t.Fatalf("the edited proposal's run: repo %q repo_url %q", repo, repoURL)
	}
}
