package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/zachlatta/intelligence/internal/secretbroker"
	"github.com/zachlatta/intelligence/internal/workflow"
)

const demoInstallation = "https://github.com/organizations/example/settings/installations/42"

// fakeGitHubAccess is the secret broker's access check: the App reaches github.com/example/demo.
type fakeGitHubAccess struct {
	mu    sync.Mutex
	asked []string
	err   error
}

func (f *fakeGitHubAccess) GitHubAccess(_ context.Context, _ int64, repo string) (secretbroker.GitHubAccess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, repo)
	if f.err != nil {
		return secretbroker.GitHubAccess{}, f.err
	}
	out := secretbroker.GitHubAccess{Repo: repo, Status: secretbroker.GitHubAllowed, SettingsURL: demoInstallation}
	if repo != demoRepo {
		out.Status, out.Reason = secretbroker.GitHubDenied, "The GitHub App is installed on example, but its installation does not include "+repo+"."
	}
	return out, nil
}

func (f *fakeGitHubAccess) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked)
}

func (f *fakeGitHubAccess) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

// A signed-in session checks any repository without starting a run; keys and signed-out requests
// cannot, and a check GitHub did not answer says so without the cause.
func TestRepositoryAccessRoute(t *testing.T) {
	t.Parallel()
	logs := captureServerLog(t)
	f := &fakeGitHubAccess{}
	g := newPinRig(t, func(c *Config) { c.GitHubAccess = f })
	get := func(repo string, want int) secretbroker.GitHubAccess {
		t.Helper()
		rec := call(t, g.h, http.MethodGet, "/api/repository-access?repo="+repo, "", nil)
		if rec.Code != want {
			t.Fatalf("%s: %d %s, want %d", repo, rec.Code, rec.Body, want)
		}
		if strings.Contains(rec.Body.String(), "eyJ") || strings.Contains(rec.Body.String(), "ghs_") {
			t.Fatalf("the answer holds a token: %s", rec.Body)
		}
		var out secretbroker.GitHubAccess
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return out
	}
	if got := get("https://github.com/Example/Demo.git", http.StatusOK); got.Status != "allowed" || got.Repo != demoRepo {
		t.Fatalf("allowed: %+v", got)
	}
	if got := get("github.com/example/other", http.StatusOK); got.Status != "denied" || got.Reason == "" || got.SettingsURL != demoInstallation {
		t.Fatalf("denied: %+v", got)
	}
	for _, bad := range []string{"", "demo", "gitlab.com/example/demo"} {
		get(bad, http.StatusBadRequest)
	}
	before := f.calls()
	for _, hd := range []map[string]string{nil, {"Authorization": "Bearer " + g.key}} {
		if rec := call(t, anon(g.h), http.MethodGet, "/api/repository-access?repo="+demoRepo, "", hd); rec.Code != http.StatusUnauthorized {
			t.Fatalf("not signed in: %d", rec.Code)
		}
	}
	if f.calls() != before {
		t.Fatal("a refused request asked GitHub")
	}
	f.fail(errors.New("secret broker: 502 GitHub answered 500"))
	rec := call(t, g.h, http.MethodGet, "/api/repository-access?repo="+demoRepo, "", nil)
	if rec.Code != http.StatusBadGateway || strings.Contains(rec.Body.String(), "502") || !strings.Contains(rec.Body.String(), "Try again") {
		t.Fatalf("unanswered: %d %s", rec.Code, rec.Body)
	}
	if out := logs(); !strings.Contains(out, "GitHub App access to "+demoRepo) || strings.Contains(out, "eyJ") {
		t.Fatalf("logged: %s", out)
	}

	unset := newPinRig(t)
	rec = call(t, unset.h, http.MethodGet, "/api/repository-access?repo="+demoRepo, "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"unconfigured"`) || !strings.Contains(rec.Body.String(), secretbroker.GitHubInstallationsPage) {
		t.Fatalf("no broker: %d %s", rec.Code, rec.Body)
	}
}

// Each account gets the "Set up a repository" workflow once it has one of its own; it keeps what the
// owner makes of it, and one they deleted stays deleted.
func TestSetUpARepositoryIsSeeded(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.SeedWorkflows = true })
	count := func() int {
		return countRows(t, g.d, `SELECT count(*) FROM workflows WHERE builtin = 'repository_setup'`)
	}
	if count() != 0 {
		t.Fatal("an account with no workflows got one")
	}
	g.workflow("Ship it", v2Definition(workflow.Project{Mode: workflow.ProjectFixed, Directory: g.repo}))
	if count() != 1 {
		t.Fatalf("%d after the account's first workflow", count())
	}
	id := setupWorkflow(t, g)
	var isDefault bool
	var name, trigger string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT w.name, w.is_default, v.definition ->> 'trigger' FROM workflows w JOIN workflow_versions v ON v.workflow_id = w.id AND v.version = w.version
		WHERE w.id = $1`, id).Scan(&name, &isDefault, &trigger); err != nil {
		t.Fatal(err)
	}
	if name != workflow.RepositorySetupName || isDefault || trigger != workflow.TriggerTask {
		t.Fatalf("%q default %v trigger %s", name, isDefault, trigger)
	}
	for range 2 {
		if err := g.h.srv.wf.SeedRepositorySetup(t.Context()); err != nil || count() != 1 {
			t.Fatalf("seeded again: %d, %v", count(), err)
		}
	}
	if rec := call(t, g.h, http.MethodDelete, "/api/workflows/"+id, "", sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body)
	}
	if err := g.h.srv.wf.SeedRepositorySetup(t.Context()); err != nil || countRows(t, g.d, `SELECT count(*) FROM workflows WHERE builtin <> '' AND deleted_at IS NULL`) != 0 {
		t.Fatalf("the deleted one came back: %v", err)
	}
}

func setupWorkflow(t *testing.T, g *v2Rig) string {
	t.Helper()
	var id string
	if err := g.d.Owner.QueryRow(t.Context(), `SELECT id::text FROM workflows WHERE builtin = 'repository_setup'`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A setup conversation starts only when the GitHub App reaches its repository. Otherwise no run is
// made, and the answer says what is missing and links to the page that changes it. A renamed
// workflow and a model variant of it are held to the same; any other workflow asks nothing.
func TestSetUpARepositoryChecksAccessFirst(t *testing.T) {
	t.Parallel()
	f := &fakeGitHubAccess{}
	g := newV2RigWith(t, nil, func(c *Config) { c.SeedWorkflows, c.GitHubAccess = true, f })
	g.workflow("Any other", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick."}))
	id := setupWorkflow(t, g)
	start := func(wf, input, repo string) (int, string) {
		t.Helper()
		b, _ := json.Marshal(map[string]string{"workflowId": wf, "input": input, "repo": repo})
		rec := call(t, g.h, http.MethodPost, "/api/workflow-runs", string(b), sameOriginFetch)
		return rec.Code, rec.Body.String()
	}
	runs := func() int { return countRows(t, g.d, `SELECT count(*) FROM workflow_runs`) }

	code, body := start(id, "Set it up", "github.com/example/other")
	if code != http.StatusBadRequest || !strings.Contains(body, "cannot reach it") || !strings.Contains(body, demoInstallation) || !strings.Contains(body, "does not include") {
		t.Fatalf("denied: %d %s", code, body)
	}
	if code, body = start(id, "Set up my repository", ""); code != http.StatusBadRequest || !strings.Contains(body, "Name the GitHub repository") {
		t.Fatalf("no repository: %d %s", code, body)
	}
	f.fail(errors.New("secret broker: connection refused"))
	if code, body = start(id, "Set it up", demoRepo); code != http.StatusBadRequest || strings.Contains(body, "refused") || !strings.Contains(body, "Try again") {
		t.Fatalf("unanswered: %d %s", code, body)
	}
	f.fail(nil)
	if runs() != 0 {
		t.Fatalf("%d runs were made", runs())
	}

	before := f.calls()
	if code, body = start(id, "Set up https://github.com/Example/Demo please", ""); code != http.StatusCreated {
		t.Fatalf("allowed, named in the task: %d %s", code, body)
	}
	if f.calls() != before+1 {
		t.Fatalf("asked %d times", f.calls()-before)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE repo_url = 'github.com/example/demo' AND project_selected AND runtime = 'container'`); n != 1 {
		t.Fatal("the run does not work in the repository the task named")
	}

	// Renamed, and a variant with another model.
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE workflows SET name = 'Prepare a repo' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"name": "Setup, another model", "definition": workflow.RepositorySetup, "variantOf": id})
	rec := call(t, g.h, http.MethodPost, "/api/workflows", string(b), sameOriginFetch)
	var variant struct{ ID string }
	if _ = json.Unmarshal(rec.Body.Bytes(), &variant); rec.Code != http.StatusCreated {
		t.Fatalf("variant: %d %s", rec.Code, rec.Body)
	}
	for _, wf := range []string{id, variant.ID} {
		if code, body = start(wf, "Set it up", "github.com/example/other"); code != http.StatusBadRequest || !strings.Contains(body, demoInstallation) {
			t.Fatalf("%s: %d %s", wf, code, body)
		}
	}

	// A run an agent proposes is checked as it is approved, and stays pending while the App has no
	// access.
	proposal := proposeRunForTest(t, g.h, g.key, id, "Set up the other repository", "Set it up", "agent-1", "github.com/example/other")
	rec = call(t, g.h, http.MethodPost, "/api/workflow-proposals/"+proposal+"/approve", `{}`, sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), demoInstallation) {
		t.Fatalf("approve: %d %s", rec.Code, rec.Body)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM workflow_proposals WHERE status = 'pending' AND started_run_id IS NULL`); n != 1 {
		t.Fatal("the refused proposal is no longer pending")
	}

	// Any other workflow's runs are not checked.
	before = f.calls()
	other := g.workflow("Yet another", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick."}))
	if code, body = start(other, "Fix it", "github.com/example/other"); code != http.StatusCreated || f.calls() != before {
		t.Fatalf("another workflow: %d %s, %d checks", code, body, f.calls()-before)
	}
}

// A server with no GitHub App says so and links to GitHub's list of installations.
func TestSetUpARepositoryWithoutAnApp(t *testing.T) {
	t.Parallel()
	g := newV2RigWith(t, nil, func(c *Config) { c.SeedWorkflows = true })
	g.workflow("Any other", v2Definition(workflow.Project{Mode: workflow.ProjectMatch, Provider: "claude", Instructions: "Pick."}))
	b, _ := json.Marshal(map[string]string{"workflowId": setupWorkflow(t, g), "input": "Set it up", "repo": demoRepo})
	rec := call(t, g.h, http.MethodPost, "/api/workflow-runs", string(b), sameOriginFetch)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "no GitHub App") || !strings.Contains(rec.Body.String(), secretbroker.GitHubInstallationsPage) {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}
