package web

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// Land receipts across host, server and database: a land delivered twice, results the server must
// not take as landed, and the lease on each path. Synthetic local fixtures only.

// heldLand moves r into its land step, asks to land, and returns the land command, claimed and
// held unrun.
func (g *v2Rig) heldLand(r landRun, msg string, files map[string]string) fleet.Command {
	g.t.Helper()
	if files != nil {
		r.commit(g.t, msg, files)
		if code, out := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
			g.t.Fatalf("into land: %d %s", code, out)
		}
	}
	if code, out := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK {
		g.t.Fatalf("land: %d %s", code, out)
	}
	held := g.deliverHolding(hostclient.RunContainerLandKind)
	if len(held) != 1 {
		g.t.Fatalf("%d land commands held, want 1", len(held))
	}
	return held[0]
}

// report reports u for c as host-a and lets the engine follow it.
func (g *v2Rig) report(c fleet.Command, res *hostclient.CommandResult, errText string) {
	g.t.Helper()
	u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded}
	if res != nil {
		u.Result, _ = json.Marshal(res)
	}
	if errText != "" {
		u.Status, u.Error = hostclient.CommandFailed, errText
	}
	if err := g.reg.UpdateCommand(g.t.Context(), "host-a", u, time.Now()); err != nil {
		g.t.Fatal(err)
	}
	if err := g.h.srv.wf.CommandUpdated(g.t.Context(), c.ID); err != nil {
		g.t.Fatal(err)
	}
}

func (g *v2Rig) reportLand(c fleet.Command, l runner.LandResult) {
	g.t.Helper()
	g.report(c, &hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Land: &l}}, "")
}

type landRow struct {
	status, base, landed, detail string
	pushed                       *bool
	rng, branch                  *string
	files                        *int
	receipt                      []byte
}

func (g *v2Rig) landRequest(cmd string) landRow {
	g.t.Helper()
	var q landRow
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT status, base_sha, landed_sha, detail, pushed, land_range, branch, files, receipt
		FROM repo_land_requests WHERE command_id = $1`, cmd).Scan(&q.status, &q.base, &q.landed, &q.detail, &q.pushed, &q.rng, &q.branch, &q.files,
		&q.receipt); err != nil {
		g.t.Fatal(err)
	}
	return q
}

// The real run: one run_container_land delivered twice at once, as two host clients would run it.
// It lands once: one push, the first result stands with its base, pushed commit, range, files,
// checks and receipt; the sibling run is told once; one deploy verification starts.
func TestV2LandDeliveredTwiceLandsOnce(t *testing.T) {
	t.Parallel()
	deploy := newFakeDeploy(t, func() string { return "" })
	g, runs := landRigWith(t, 2, "checks:\n"+
		"  - {name: readme, run: test -f README.md}\n"+
		"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n"+
		"deploy_version_url: "+deploy.srv.URL+"/version\n")
	a, b := runs[0], runs[1]
	before := g.remoteGit("rev-parse", "main")
	// main moves on before the land: the land rebases (a changed-base push).
	seedMove(t, g, "other.txt")
	c := g.heldLand(a, "change a", map[string]string{"a.txt": "a\n"})

	var wg sync.WaitGroup
	results := make([]hostclient.CommandResult, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = g.w.Execute(t.Context(), hostclient.Command{ID: c.ID, Kind: c.Kind, Args: c.Args})
		}()
	}
	wg.Wait()
	for i := range 2 {
		if errs[i] != nil || results[i].RunContainer == nil || results[i].RunContainer.Land == nil {
			t.Fatalf("delivery %d: %+v %v", i, results[i], errs[i])
		}
	}
	l0, l1 := results[0].RunContainer.Land, results[1].RunContainer.Land
	if l0.Outcome != runner.LandLanded || l1.Outcome != runner.LandLanded || l0.Landed != l1.Landed || l0.Receipt.Replayed == l1.Receipt.Replayed {
		t.Fatalf("deliveries: %+v / %+v", l0, l1)
	}
	if got := g.remoteGit("rev-list", "--count", before+"..main"); got != "2" {
		t.Fatalf("main gained %s commits, want 2 (the move and one land)", got)
	}
	// The replay is reported first; the first run's after it. Either way: one land, once.
	replay, firstRun := results[1], results[0]
	if l0.Receipt.Replayed {
		replay, firstRun = results[0], results[1]
	}
	g.report(c, &replay, "")
	g.report(c, &firstRun, "")

	q := g.landRequest(c.ID)
	main := g.remoteGit("rev-parse", "main")
	if q.status != "landed" || q.pushed == nil || !*q.pushed || q.landed != main || q.rng == nil || *q.rng != q.base+".."+main ||
		q.files == nil || *q.files != 1 || q.branch == nil || *q.branch != "main" {
		t.Fatalf("request: %+v", q)
	}
	var rc runner.LandReceipt
	if json.Unmarshal(q.receipt, &rc) != nil || rc.CommandID != c.ID || rc.Sha == "" || rc.RunID != a.id {
		t.Fatalf("receipt %s", q.receipt)
	}
	if n := g.count(`SELECT count(*) FROM repo_land_requests WHERE command_id = $1 AND jsonb_array_length(checks) > 0`, c.ID); n != 1 {
		t.Fatal("the request kept no check outcomes")
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 AND args->>'text' LIKE 'Another run landed%'`, b.orch); n != 1 {
		t.Fatalf("the sibling was told %d times", n)
	}
	if n := g.count(`SELECT count(*) FROM repo_deploy_verifications WHERE run_id = $1`, a.id); n != 1 {
		t.Fatalf("%d verifications", n)
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'run_container_verify'`); n != 1 {
		t.Fatalf("%d verify commands", n)
	}
	if n := g.count(`SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`); n != 0 {
		t.Fatalf("%d leases held", n)
	}
}

// seedMove pushes a commit to the rig's main from outside any run.
func seedMove(t *testing.T, g *v2Rig, name string) {
	t.Helper()
	dir := t.TempDir() + "/seed"
	e2eGit(t, t.TempDir(), "clone", "-q", g.repo, dir)
	if err := os.WriteFile(dir+"/"+name, []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e2eGit(t, dir, "add", ".")
	e2eGit(t, dir, "commit", "-q", "-m", "move "+name)
	e2eGit(t, dir, "push", "-q", "origin", "HEAD:main")
}

// receiptFor is the receipt a current host would bind a result for c to.
func receiptFor(t *testing.T, c fleet.Command) *runner.LandReceipt {
	t.Helper()
	var a hostclient.RunContainerLandArgs
	if err := json.Unmarshal(c.Args, &a); err != nil {
		t.Fatal(err)
	}
	if a.Generation == nil || a.Repo == "" {
		t.Fatalf("the land command does not bind a generation and repository: %s", c.Args)
	}
	return &runner.LandReceipt{RequestID: a.RequestID, CommandID: c.ID, RunID: a.RunID, Generation: *a.Generation, Repo: a.Repo, Branch: "main",
		Sha: a.Sha, Attested: a.Attested}
}

// Results the server must not take as landed end uncertain: never landed, nothing told to the
// other runs, no deploy verified, nothing retried; and the orchestrator hears that the push may
// have happened. A genuine no-op lands with nothing pushed; a lost command is uncertain too.
func TestV2LandServerChecksTheReceipt(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 2)
	a, b := runs[0], runs[1]
	sha := a.commit(t, "change a", map[string]string{"a.txt": "a\n"})
	if code, out := g.sockMove(a.id, a.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into land: %d %s", code, out)
	}
	base := g.remoteGit("rev-parse", "main")
	other := strings.Repeat("d", 40)
	uncertain := func(what string, c fleet.Command, held bool) {
		t.Helper()
		q := g.landRequest(c.ID)
		if q.status != "uncertain" || (q.pushed != nil && *q.pushed) || q.landed != "" {
			t.Fatalf("%s: %+v", what, q)
		}
		msg := g.lastMessageTo(a.orch, "Landing %")
		if !strings.Contains(msg, "may or may not have pushed") || strings.Contains(msg, "Nothing was pushed") {
			t.Fatalf("%s: told %q", what, msg)
		}
		live := g.count(`SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`)
		if held != (live == 1) {
			t.Fatalf("%s: %d leases held, want held=%v", what, live, held)
		}
		if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 AND args->>'text' LIKE 'Another run landed%'`, b.orch); n != 0 {
			t.Fatalf("%s: the sibling was told", what)
		}
		if n := g.count(`SELECT count(*) FROM repo_deploy_verifications`); n != 0 {
			t.Fatalf("%s: a verification started", what)
		}
	}

	// An older host's result, the duplicate delivery's: landed with base equal to landed, no
	// range, files, checks or receipt.
	c := g.heldLand(a, "", nil)
	g.reportLand(c, runner.LandResult{Outcome: runner.LandLanded, Sha: sha, Base: base, Landed: base, Attempts: 2})
	uncertain("older host's empty land", c, false)

	// A receipt bound to another request.
	c = g.heldLand(a, "", nil)
	rc := receiptFor(t, c)
	rc.RequestID++
	g.reportLand(c, runner.LandResult{Outcome: runner.LandLanded, Sha: sha, Base: base, Landed: other, Range: base + ".." + other, Pushed: true,
		Protocol: runner.LandProtocol, Branch: "main", Rechecked: true, Attempts: 1, Receipt: rc})
	uncertain("wrong binding", c, false)

	// A bound receipt whose range is not base..landed.
	c = g.heldLand(a, "", nil)
	g.reportLand(c, runner.LandResult{Outcome: runner.LandLanded, Sha: sha, Base: base, Landed: other, Range: other + ".." + base, Pushed: true,
		Protocol: runner.LandProtocol, Branch: "main", Rechecked: true, Attempts: 1, Receipt: receiptFor(t, c)})
	uncertain("wrong range", c, false)

	// A landed result with no recheck and no reason it skipped one.
	c = g.heldLand(a, "", nil)
	g.reportLand(c, runner.LandResult{Outcome: runner.LandLanded, Sha: sha, Base: base, Landed: other, Range: base + ".." + other, Pushed: true,
		Protocol: runner.LandProtocol, Branch: "main", Attempts: 1, Receipt: receiptFor(t, c)})
	uncertain("no recheck receipt", c, false)

	// A command that failed with no result: the push may have happened.
	c = g.heldLand(a, "", nil)
	g.report(c, nil, "the host client stopped")
	uncertain("no result", c, false)

	// An earlier delivery may still be running: the lease stays held until it expires, and the next
	// land waits for it.
	c = g.heldLand(a, "", nil)
	g.reportLand(c, runner.LandResult{Outcome: runner.LandUncertain, Sha: sha, Protocol: runner.LandProtocol, InFlight: true,
		Detail: "an earlier delivery may still be running", Receipt: receiptFor(t, c)})
	uncertain("in flight", c, true)
	if code, out := g.sockMove(a.id, a.orch, `{"move":"land"}`); code != http.StatusOK || !strings.Contains(out, "waiting for the repository's land lease") {
		t.Fatalf("land while a delivery may run: %d %s", code, out)
	}
	if held := g.deliverHolding(hostclient.RunContainerLandKind); len(held) != 0 {
		t.Fatal("a land was dispatched while an earlier delivery may still run")
	}
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE repo_land_leases SET acquired_at = now() - interval '2 seconds', expires_at = now() - interval '1 second' WHERE released_at IS NULL`); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	held := g.deliverHolding(hostclient.RunContainerLandKind)
	if len(held) != 1 {
		t.Fatalf("%d lands dispatched after the lease expired", len(held))
	}

	// A genuine no-op: the branch has the commit. Landed, nothing pushed, no notice, no verification.
	c = held[0]
	g.reportLand(c, runner.LandResult{Outcome: runner.LandAlreadyLanded, Sha: sha, Base: base, Landed: sha, Protocol: runner.LandProtocol,
		Branch: "main", Attempts: 1, Detail: "main already has it", Receipt: receiptFor(t, c)})
	q := g.landRequest(c.ID)
	if q.status != "landed" || q.pushed == nil || *q.pushed || q.landed != sha || q.rng == nil || *q.rng != "" {
		t.Fatalf("no-op: %+v", q)
	}
	if msg := g.lastMessageTo(a.orch, "Landed%"); !strings.Contains(msg, "pushed nothing") {
		t.Fatalf("no-op told %q", msg)
	}
	if n := g.count(`SELECT count(*) FROM repo_deploy_verifications`); n != 0 {
		t.Fatal("a no-op started a verification")
	}
	if n := g.count(`SELECT count(*) FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1 AND args->>'text' LIKE 'Another run landed%'`, b.orch); n != 0 {
		t.Fatal("a no-op told the sibling")
	}
	if n := g.count(`SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`); n != 0 {
		t.Fatalf("%d leases held after the no-op", n)
	}
	// A result with no receipt (an older host's, or none at all) leaves the receipt columns NULL.
	if n := g.count(`SELECT count(*) FROM repo_land_requests WHERE run_id = $1 AND status = 'uncertain' AND receipt IS NOT NULL`, a.id); n != 4 {
		t.Fatalf("%d uncertain requests keep a receipt, want the four a current host bound", n)
	}
	if n := g.count(`SELECT count(*) FROM repo_land_requests WHERE run_id = $1 AND receipt IS NULL AND pushed IS NULL AND land_range IS NULL`, a.id); n != 2 {
		t.Fatalf("%d requests without a receipt, want 2", n)
	}
}

// A land command that expires without a result is uncertain unless the host never received it.
func TestV2LandExpiredCommandIsUncertain(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 1)
	a := runs[0]
	c := g.heldLand(a, "change a", map[string]string{"a.txt": "a\n"})
	if _, err := g.d.Owner.Exec(t.Context(), `UPDATE commands SET expires_at = now() - interval '1 second' WHERE id = $1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
		t.Fatal(err)
	}
	if q := g.landRequest(c.ID); q.status != "uncertain" {
		t.Fatalf("expired land: %+v", q)
	}
}
