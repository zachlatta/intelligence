package v2web

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// The outline a V2 map's routes come from, on host-b's checkout of it (outlineDir). Its titles
// are in no run's input, so one in a command for a run's container would be the outline leaking
// into it.
const (
	outlineDir    = "/srv/contracts"
	outlinePath   = "outliner/outline.md"
	outlineMain   = "1111111111111111111111111111111111111111"
	outlineOld    = "2222222222222222222222222222222222222222"
	cRootID       = "10000000-0000-4000-8000-000000000001"
	cAlphaID      = "10000000-0000-4000-8000-000000000010"
	cAlphaLeafID  = "10000000-0000-4000-8000-000000000011"
	cBetaID       = "10000000-0000-4000-8000-000000000020"
	cBetaLeafID   = "10000000-0000-4000-8000-000000000021"
	outlineMarker = "Alpha leaf title only the outline has"
	v2Outline     = `- Contracts <!-- id:10000000-0000-4000-8000-000000000001 -->
  - Alpha <!-- id:10000000-0000-4000-8000-000000000010 -->
    - ` + outlineMarker + ` <!-- id:10000000-0000-4000-8000-000000000011 -->
  - Beta <!-- id:10000000-0000-4000-8000-000000000020 -->
    - Beta leaf <!-- id:10000000-0000-4000-8000-000000000021 -->
`
)

// outlineHost plays host-b, a host of the account with a checkout of the outline and no
// container runtime: it answers read_git_file as a host does, with the outline at outlineMain
// while that is the tip of origin's default branch (stale false), and refuses any other commit,
// or outlineMain once stale is set (the outline changed since). It returns how many it answered.
func (g *v2Rig) outlineHost(stale *atomic.Bool) *atomic.Int64 {
	g.t.Helper()
	keyOf(g.t, g.h, "host-b")
	projects, _ := json.Marshal([]map[string]string{{"kind": "git", "directory": outlineDir, "name": "contracts", "originUrl": "https://github.com/example-org/contracts"}})
	if _, err := g.d.Owner.Exec(g.t.Context(), `INSERT INTO hosts (name, last_seen, projects) VALUES ('host-b', now(), $1)
		ON CONFLICT (name) DO UPDATE SET last_seen = now(), projects = excluded.projects`, projects); err != nil {
		g.t.Fatal(err)
	}
	var answered atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	g.t.Cleanup(func() { close(stop); <-done })
	ctx := g.t.Context()
	go func() {
		defer close(done)
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
			}
			rows, err := g.d.Owner.Query(ctx, `SELECT id::text, args FROM commands WHERE host = 'host-b' AND kind = $1 AND status = 'queued'`, hostclient.ReadGitFileKind)
			if err != nil {
				continue
			}
			type cmd struct {
				id   string
				args []byte
			}
			var cmds []cmd
			for rows.Next() {
				var c cmd
				if rows.Scan(&c.id, &c.args) == nil {
					cmds = append(cmds, c)
				}
			}
			rows.Close()
			for _, c := range cmds {
				var a hostclient.ReadGitFileArgs
				_ = json.Unmarshal(c.args, &a)
				u := hostclient.CommandUpdate{ID: c.id, Status: hostclient.CommandFailed,
					Error: "outline_commit_sha " + a.Commit + " is not the tip of origin's default branch for " + a.Path}
				if a.Directory == outlineDir && a.Path == outlinePath && a.Commit == outlineMain && !stale.Load() {
					res, _ := json.Marshal(hostclient.CommandResult{Content: v2Outline})
					u = hostclient.CommandUpdate{ID: c.id, Status: hostclient.CommandSucceeded, Result: res}
				}
				if g.reg.UpdateCommand(ctx, "host-b", u, time.Now()) == nil {
					answered.Add(1)
				}
			}
		}
	}()
	return &answered
}

// outlineInput is a run's input routed by the outline: leaf under parent under the root, at commit.
func outlineInput(commit, parent, leaf, body string) string {
	return "---\ncontract_ids: [" + leaf + "]\noutline_commit_sha: " + commit + "\ncontract_tree:\n  - id: " + cRootID +
		"\n    children:\n      - id: " + parent + "\n        children:\n          - id: " + leaf + "\n---\n" + body
}

// leaks lists what of the outline reached run's container: the commands for it and the
// container's mounts and environment.
func (g *v2Rig) leaks(run string) []string {
	g.t.Helper()
	var out []string
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT kind, host, args::text FROM commands WHERE args->>'runId' = $1 OR args->>'runContainer' = $1`, run)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var kind, host, args string
		if err := rows.Scan(&kind, &host, &args); err != nil {
			g.t.Fatal(err)
		}
		n++
		if host != "host-a" || strings.Contains(args, outlineDir) || strings.Contains(args, outlineMarker) || strings.Contains(args, outlinePath) {
			out = append(out, kind+" on "+host+": "+args)
		}
	}
	if n == 0 {
		g.t.Fatalf("no commands for run %s", run)
	}
	g.eng.Mu.Lock()
	defer g.eng.Mu.Unlock()
	for name, s := range g.eng.Specs {
		if g.eng.Runs[name] != run {
			continue
		}
		for _, m := range s.Mounts {
			if strings.Contains(m.Source, outlineDir) || strings.Contains(m.Source, "contracts") {
				out = append(out, "mount "+m.Source+":"+m.Target)
			}
		}
		for k, v := range s.Env {
			if strings.Contains(v, outlineDir) || strings.Contains(v, outlineMarker) {
				out = append(out, "env "+k)
			}
		}
	}
	return out
}

// A V2 workflow whose map takes its routes from a Git outline (treeSource) is routed as a V1 one
// is: Intelligence reads the outline on a host with its checkout (host-b, not the container host)
// at the input's commit, verifies the input's contract_tree against it, and walks it to the most
// specific route. The route's repository is pinned on the run, in its canonical form, before the
// run is placed; the container clones it and nothing of the outline. A stale commit, a tree the
// outline does not have, or no tree are refused before any run is made. Credentials are no wider
// than a key-only map's run's. A dependent run is routed when it is released, by the outline then.
func TestV2MappedProjectFromAVerifiedOutline(t *testing.T) {
	t.Parallel()
	g := newV2Rig(t)
	ctx := t.Context()
	var stale atomic.Bool
	reads := g.outlineHost(&stale)
	// Any container host: the outline is read wherever it is checked out.
	wf, _ := g.v2HostlessWorkflow("Contracts", workflow.Project{Mode: workflow.ProjectMap,
		Routes: []workflow.ProjectRoute{
			{Keys: []string{cRootID}, Directory: "https://github.com/example-org/default"},
			{Keys: []string{cAlphaID}, Directory: g.repo, Slug: "app"},
			{Keys: []string{cBetaID}, Directory: "git" + "@github.com:Example-Org/Beta.git"},
		},
		TreeSource: &workflow.ProjectTreeSource{Directory: outlineDir, Path: outlinePath}})
	runs := func() int { return countRows(t, g.d, `SELECT count(*) FROM workflow_runs WHERE workflow_id = $1`, wf) }

	// Refused before a run is made: a commit not at the outline's tip, a tree the outline does
	// not have (Alpha's leaf under Beta), and no tree at all.
	for _, tc := range []struct{ input, want string }{
		{outlineInput(outlineOld, cAlphaID, cAlphaLeafID, "Stale."), "could not verify contract_tree against Git"},
		{outlineInput(outlineMain, cBetaID, cAlphaLeafID, "Wrong parent."), "does not match Git outline"},
		{"---\ncontract_ids: [" + cAlphaLeafID + "]\n---\nNo tree.", "requires contract_tree"},
	} {
		if code, _, body := g.tryStartV2(wf, tc.input, nil); code != http.StatusBadRequest || !strings.Contains(body, tc.want) {
			t.Fatalf("%q: %d %s, want 400 saying %q", tc.input, code, body, tc.want)
		}
	}
	if n := runs(); n != 0 {
		t.Fatalf("%d runs made from unverified outlines", n)
	}

	// Alpha's leaf routes to Alpha's repository (its most specific mapped ancestor, not the root's).
	alpha := g.startV2(wf, outlineInput(outlineMain, cAlphaID, cAlphaLeafID, "Fix the alpha leaf."), nil)
	if repo, _ := g.v2RunRepo(alpha); repo != g.repo {
		t.Fatalf("alpha run pinned %q", repo)
	}
	// Beta's leaf: the route's GitHub repository, pinned as the URL its container clones and the
	// canonical name the secret broker authorizes, before any host has the run.
	beta := g.startV2(wf, outlineInput(outlineMain, cBetaID, cBetaLeafID, "Fix the beta leaf."), nil)
	if repo, repoURL := g.v2RunRepo(beta); repo != "https://github.com/Example-Org/Beta" || repoURL != "github.com/example-org/beta" {
		t.Fatalf("beta run pinned repo %q repo_url %q", repo, repoURL)
	}
	if status, host, _ := g.run(beta); status != workflow.Queued || host != "" {
		t.Fatalf("beta run is %s on %q before placement", status, host)
	}
	if rec := call(t, g.h, http.MethodPost, "/api/workflow-runs/"+beta+"/cancel", `{}`, sameOriginFetch); rec.Code != http.StatusNoContent {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if reads.Load() == 0 {
		t.Fatal("host-b read no outline")
	}

	// The container: on host-a, cloning the pinned repository, with none of the outline.
	g.launch(alpha)
	if a := g.createArgs(alpha); a.Repo != g.repo {
		t.Fatalf("alpha's container clones %q", a.Repo)
	}
	if l := g.leaks(alpha); len(l) > 0 {
		t.Fatalf("the outline reached the run's container: %v", l)
	}
	if strings.Contains(g.orchestratorPrompt(alpha), outlineMarker) {
		t.Fatal("the orchestrator's prompt carries the outline")
	}
	// No wider credentials than a key-only map's run: the same providers and routes.
	keysOnly := g.workflow("Keys only", mapDefinition(workflow.ProjectRoute{Keys: []string{"app"}, Directory: g.repo}))
	plain := g.startV2(keysOnly, "---\nkeys: [app]\n---\nControl.", nil)
	g.launch(plain)
	ca, cp := g.createArgs(alpha), g.createArgs(plain)
	if !slices.Equal(ca.Providers, cp.Providers) || !slices.Equal(ca.Routes, cp.Routes) {
		t.Fatalf("outline-routed run's container may call %v %v, a key-only run's %v %v", ca.Providers, ca.Routes, cp.Providers, cp.Routes)
	}

	// A dependent run waits unrouted and unplaced, and is routed by the outline when released.
	down := g.startV2(wf, outlineInput(outlineMain, cAlphaID, cAlphaLeafID, "After alpha."), map[string]any{"dependsOn": []string{alpha}})
	staleDown := g.startV2(wf, outlineInput(outlineMain, cAlphaID, cAlphaLeafID, "After alpha, later."), map[string]any{"dependsOn": []string{plain}})
	for _, run := range []string{down, staleDown} {
		g.waitsUnplaced(run, workflow.WaitingDependency)
		if repo, _ := g.v2RunRepo(run); repo != "" {
			t.Fatalf("a waiting run was routed before its release: %q", repo)
		}
	}
	g.end(alpha, "")
	g.reconcileDeps()
	if repo, repoURL := g.v2RunRepo(down); repo != g.repo || repoURL != "" {
		t.Fatalf("released dependent run pinned %q %q", repo, repoURL)
	}
	g.launch(down)
	if l := g.leaks(down); len(l) > 0 {
		t.Fatalf("the outline reached the dependent run's container: %v", l)
	}

	// The outline moves on while the other waits: its commit is stale at release, so it fails
	// there, never placed, with no credential.
	stale.Store(true)
	g.end(plain, "")
	g.reconcileDeps()
	var status, errText string
	if err := g.d.Owner.QueryRow(ctx, `SELECT status, error FROM workflow_runs WHERE id = $1`, staleDown).Scan(&status, &errText); err != nil {
		t.Fatal(err)
	}
	if status != workflow.Failed || !strings.Contains(errText, "could not verify contract_tree against Git") {
		t.Fatalf("a run whose outline went stale is %s: %s", status, errText)
	}
	if n := g.containerCreates(staleDown); n != 0 {
		t.Fatalf("%d containers for a run refused at release", n)
	}
	if n := countRows(t, g.d, `SELECT count(*) FROM run_credentials WHERE run_id = $1`, staleDown); n != 0 {
		t.Fatalf("%d credentials for a run refused at release", n)
	}
	// Only host-b read the outline: no command to read it went to the container host.
	if n := countRows(t, g.d, `SELECT count(*) FROM commands WHERE kind = $1 AND host <> 'host-b'`, hostclient.ReadGitFileKind); n != 0 {
		t.Fatalf("%d outline reads off the outline's host", n)
	}
}
