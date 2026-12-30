package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
)

// A land command redelivered to a host client that restarted and lost what the first delivery
// left, after that first delivery really pushed. Synthetic local fixtures only.

// runDir is where host-a keeps r: run.json and the land receipts beside it, outside what the container mounts.
func (g *v2Rig) runDir(r landRun) string {
	return filepath.Join(g.state, strings.ReplaceAll(r.id, "-", "")[:12])
}

// restartedHost is a new host client on host-a's state directory: it knows only what is on disk.
func (g *v2Rig) restartedHost() *hostclient.Watcher {
	g.t.Helper()
	m, err := runner.NewManager(g.cfg)
	if err != nil {
		g.t.Fatal(err)
	}
	g.t.Cleanup(m.Close)
	return &hostclient.Watcher{RunContainers: m}
}

// pushUnheard lands r's change through its first delivery, whose result never reaches the server
// (the host client stopped after the push), and returns the command, still unfinished.
func (g *v2Rig) pushUnheard(r landRun) fleet.Command {
	g.t.Helper()
	c := g.heldLand(r, "change", map[string]string{"c.txt": "c\n"})
	before := g.remoteGit("rev-parse", "main")
	res, err := g.w.Execute(g.t.Context(), c.Wire())
	if err != nil || res.RunContainer == nil || res.RunContainer.Land == nil || res.RunContainer.Land.Outcome != runner.LandLanded {
		g.t.Fatalf("first delivery: %+v %v", res, err)
	}
	if g.remoteGit("rev-parse", "main") == before {
		g.t.Fatal("the first delivery did not push")
	}
	return c
}

// redeliver claims c again, as a server does for a host whose stream came back, and runs it on w.
func (g *v2Rig) redeliver(c fleet.Command, w *hostclient.Watcher) runner.LandResult {
	g.t.Helper()
	cmds, err := g.reg.Claim(g.t.Context(), "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
	if err != nil {
		g.t.Fatal(err)
	}
	var again *fleet.Command
	for i := range cmds {
		if cmds[i].ID == c.ID {
			again = &cmds[i]
		}
	}
	if again == nil || again.Attempts != 2 {
		g.t.Fatalf("the land was not redelivered: %+v", cmds)
	}
	res, err := w.Execute(g.t.Context(), again.Wire())
	if err != nil || res.RunContainer == nil || res.RunContainer.Land == nil {
		g.t.Fatalf("redelivery: %+v %v", res, err)
	}
	g.report(*again, &res, "")
	return *res.RunContainer.Land
}

func TestV2LandRedeliveryAfterLostStateIsUncertain(t *testing.T) {
	t.Parallel()
	for _, lose := range []string{"run record", "generation", "receipt"} {
		t.Run(lose, func(t *testing.T) {
			g, runs := landRig(t, 1)
			a := runs[0]
			before := g.remoteGit("rev-parse", "main")
			c := g.pushUnheard(a)
			w := g.restartedHost()
			dir := g.runDir(a)
			switch lose {
			case "run record":
				if err := os.Remove(filepath.Join(dir, "run.json")); err != nil {
					t.Fatal(err)
				}
			case "generation":
				bumpGeneration(t, dir)
			case "receipt":
				var a hostclient.RunContainerLandArgs
				_ = json.Unmarshal(c.Args, &a)
				if err := os.Remove(filepath.Join(dir, "land", jsonName(a.RequestID))); err != nil {
					t.Fatal(err)
				}
			}
			l := g.redeliver(c, w)
			if l.Outcome != runner.LandUncertain || l.Pushed {
				t.Fatalf("redelivery: %+v", l)
			}
			q := g.landRequest(c.ID)
			if q.status != "uncertain" || q.pushed != nil {
				t.Fatalf("request: %+v", q)
			}
			if msg := g.lastMessageTo(a.orch, "Landing %"); strings.Contains(msg, "pushed nothing") {
				t.Fatalf("told %q", msg)
			}
			if n := g.eng.lands.Load(); n != 1 {
				t.Fatalf("%d land execs, want the first delivery's only", n)
			}
			if got := g.remoteGit("rev-list", "--count", before+"..main"); got != "1" {
				t.Fatalf("main gained %s commits, want 1", got)
			}
		})
	}
}

func jsonName(id int64) string {
	b, _ := json.Marshal(id)
	return string(b) + ".json"
}

// The controls: a redelivery whose receipt is intact replays the land; a first delivery that
// failed before any push (its container is another generation) pushed nothing; a command the host
// never received pushed nothing; and the server takes a not-run answer to a redelivered command
// only when the host replayed it from its receipt.
func TestV2LandRedeliveryControls(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 4)
	ctx := t.Context()

	// Intact receipt: the redelivery replays the land.
	a := runs[0]
	c := g.pushUnheard(a)
	l := g.redeliver(c, g.restartedHost())
	if l.Outcome != runner.LandLanded || l.Receipt == nil || !l.Receipt.Replayed {
		t.Fatalf("intact replay: %+v", l)
	}
	if q := g.landRequest(c.ID); q.status != "landed" || q.pushed == nil || !*q.pushed {
		t.Fatalf("intact replay's request: %+v", q)
	}
	if n := g.eng.lands.Load(); n != 1 {
		t.Fatalf("%d land execs", n)
	}

	// First delivery, container of another generation: not run, nothing pushed.
	b := runs[1]
	c = g.heldLand(b, "change b", map[string]string{"b.txt": "b\n"})
	bumpGeneration(t, g.runDir(b))
	before := g.remoteGit("rev-parse", "main")
	res, err := g.restartedHost().Execute(ctx, c.Wire())
	if err != nil {
		t.Fatal(err)
	}
	g.report(c, &res, "")
	var args hostclient.RunContainerLandArgs
	if q := g.landRequest(c.ID); q.status != "failed" || q.pushed == nil || *q.pushed || g.remoteGit("rev-parse", "main") != before {
		t.Fatalf("first-delivery pre-push failure: %+v", q)
	}
	if msg := g.lastMessageTo(b.orch, "Landing %"); !strings.Contains(msg, "pushed nothing") {
		t.Fatalf("told %q", msg)
	}

	// Never sent: expired before any host received it.
	d := runs[2]
	d.commit(t, "change d", map[string]string{"d.txt": "d\n"})
	if code, out := g.sockMove(d.id, d.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into land: %d %s", code, out)
	}
	if code, out := g.sockMove(d.id, d.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("land: %d %s", code, out)
	}
	var cmd string
	if err := g.d.Owner.QueryRow(ctx, `SELECT command_id::text FROM repo_land_requests WHERE run_id = $1 AND status = 'landing'`, d.id).Scan(&cmd); err != nil {
		t.Fatal(err)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE commands SET created_at = now() - interval '2 seconds', expires_at = now() - interval '1 second' WHERE id = $1`, cmd); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.ReconcileLand(ctx); err != nil {
		t.Fatal(err)
	}
	if q := g.landRequest(cmd); q.status != "failed" || q.pushed == nil || *q.pushed {
		t.Fatalf("never sent: %+v", q)
	}

	// A redelivered command's not-run answer: unbound (not from a receipt), uncertain, and so is an older
	// host's replay that does not say at which try it ended; replayed from the first delivery's receipt after its
	// first try, or that delivery's own and in it, failed.
	e := runs[3]
	for i, from := range []string{"nowhere", "replayed, uncounted", "replayed", "settled"} {
		replayed, settled, tries := strings.HasPrefix(from, "replayed"), from == "settled", 0
		files := map[string]string{"e.txt": "e\n"}
		if i > 0 {
			files = nil
		}
		if from == "replayed" {
			tries = 1
		}
		c = g.heldLand(e, "change e", files)
		cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
		if err != nil || len(cmds) != 1 || cmds[0].Attempts != 2 {
			t.Fatalf("redelivery: %+v %v", cmds, err)
		}
		_ = json.Unmarshal(cmds[0].Args, &args)
		rc := receiptFor(t, cmds[0])
		rc.Branch, rc.Replayed, rc.Settled = "", replayed, settled
		g.reportLand(cmds[0], runner.LandResult{Outcome: runner.LandNotRun, Sha: args.Sha, Protocol: runner.LandProtocol, Attempts: tries,
			Detail: "nothing ran", Receipt: rc})
		want := "uncertain"
		if tries == 1 || settled {
			want = "failed"
		}
		if q := g.landRequest(c.ID); q.status != want {
			t.Fatalf("not run, from %s: %+v", from, q)
		}
	}
}

// The server restarts while a land runs: the host's stream comes back, the command is sent again and
// the host ignores it, for it runs. The one answer is the first delivery's own. When that pushed nothing
// the land failed, and the lease goes to the next land.
func TestV2LandSentAgainWhileItRunsFails(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 1)
	c := g.heldLand(runs[0], "change", map[string]string{"c.txt": "c\n"})
	before := g.remoteGit("rev-parse", "main")
	first := c.Wire()
	cmds, err := g.reg.Claim(t.Context(), "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
	if err != nil || len(cmds) != 1 || cmds[0].Attempts != 2 {
		t.Fatalf("redelivery: %+v %v", cmds, err)
	}
	bare := strings.TrimPrefix(g.repo, "file://")
	if err := os.Rename(bare, bare+".away"); err != nil {
		t.Fatal(err)
	}
	res, err := g.w.Execute(t.Context(), first)
	if rerr := os.Rename(bare+".away", bare); rerr != nil {
		t.Fatal(rerr)
	}
	if err != nil || res.RunContainer == nil || res.RunContainer.Land == nil || res.RunContainer.Land.Outcome != runner.LandNotRun || res.RunContainer.Land.Receipt.Replayed {
		t.Fatalf("the first delivery: %+v %v", res, err)
	}
	g.report(c, &res, "")
	if q := g.landRequest(c.ID); q.status != "failed" || q.pushed == nil || *q.pushed || g.remoteGit("rev-parse", "main") != before {
		t.Fatalf("request: %+v", q)
	}
	if n := g.count(`SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`); n != 0 {
		t.Fatalf("%d leases held", n)
	}
}

// Recovering from an uncertain land whose push did happen: the orchestrator asks to land again,
// the new land finds the base branch already has the change (rebased, so patch-equivalent), says
// what to do without "retry", and following it the run leaves its land step through the delivery
// check.
func TestV2LandRecoversFromUncertainThroughEquivalent(t *testing.T) {
	t.Parallel()
	g, runs := landRig(t, 1)
	a := runs[0]
	seedMove(t, g, "other.txt") // main moves: the land rebases, so its push is not the run's commit
	c := g.pushUnheard(a)
	g.report(c, nil, "the host client stopped")
	if q := g.landRequest(c.ID); q.status != "uncertain" {
		t.Fatalf("lost result: %+v", q)
	}
	msg := g.lastMessageTo(a.orch, "Landing %")
	if !strings.Contains(msg, "intelligence workflow land --run "+a.id) {
		t.Fatalf("uncertain message does not say how to recover: %q", msg)
	}
	// As told: land again.
	if code, out := g.sockMove(a.id, a.orch, `{"move":"land"}`); code != http.StatusOK {
		t.Fatalf("land again: %d %s", code, out)
	}
	g.deliverUntil("the second land finished", func() bool { return g.landStatuses()["equivalent"] == 1 })
	told := g.lastMessageTo(a.orch, "%already has%")
	if strings.Contains(strings.ToLower(told), "retry") || !strings.Contains(told, "git reset --hard origin/main") {
		t.Fatalf("equivalent message: %q", told)
	}
	if n := g.count(`SELECT count(*) FROM repo_land_requests WHERE run_id = $1`, a.id); n != 2 {
		t.Fatalf("%d requests", n)
	}
	// Leaving the land step before following it is refused; after it, allowed.
	if code, _ := g.sockMove(a.id, a.orch, `{"move":"next","summary":"landed"}`); code != http.StatusConflict {
		t.Fatalf("next before the reset: %d", code)
	}
	e2eGit(t, a.work, "fetch", "-q", "origin")
	e2eGit(t, a.work, "reset", "-q", "--hard", "origin/main")
	g.seenLive(a.id)
	if code, out := g.sockMove(a.id, a.orch, `{"move":"next","summary":"landed"}`); code != http.StatusOK {
		t.Fatalf("next after the reset: %d %s", code, out)
	}
	if got := g.remoteGit("log", "--format=%s", "main"); strings.Count(got, "change") != 1 {
		t.Fatalf("main:\n%s", got)
	}
}

// bumpGeneration replaces the run's container on disk with one of the next generation.
func bumpGeneration(t *testing.T, dir string) {
	t.Helper()
	var st map[string]any
	b, _ := os.ReadFile(filepath.Join(dir, "run.json"))
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	st["generation"] = st["generation"].(float64) + 1
	st["container"] = st["container"].(string) + "-next"
	b, _ = json.Marshal(st)
	if err := os.WriteFile(filepath.Join(dir, "run.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// damageReceipt changes one field of the result in r's finished receipt for request id.
func damageReceipt(t *testing.T, path string, damage func(map[string]any)) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	damage(rec["result"].(map[string]any))
	b, _ = json.Marshal(rec)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

const deployGates = "checks:\n" +
	"  - {name: readme, run: test -f README.md}\n" +
	"  - {name: public, run: '! git log --format=%B \"$INTELLIGENCE_LAND_RANGE\" | grep -q PRIVATE', public: true}\n" +
	"deploy_version_url: https://deploy.example.com/version\n"

// A real rebased push whose reply is withheld, then a receipt damaged in one field and a
// redelivery: the server records it uncertain, never a push and never "nothing was pushed"; the
// land does not run again, no deploy is verified, and reconciliation goes on. The intact receipt
// replays the land.
func TestV2LandDamagedReceiptIsUncertain(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"branch", "null check", "checks_failed", "files -1", "intact"} {
		t.Run(name, func(t *testing.T) {
			g, runs := landRigWith(t, 1, deployGates)
			a := runs[0]
			seedMove(t, g, "other.txt")
			before := g.remoteGit("rev-parse", "main")
			c := g.pushUnheard(a)
			var args hostclient.RunContainerLandArgs
			_ = json.Unmarshal(c.Args, &args)
			path := filepath.Join(g.runDir(a), "land", jsonName(args.RequestID))
			switch name {
			case "branch":
				damageReceipt(t, path, func(r map[string]any) { r["branch"] = "other" })
			case "null check":
				damageReceipt(t, path, func(r map[string]any) { r["checks"].([]any)[0] = nil })
			case "checks_failed":
				damageReceipt(t, path, func(r map[string]any) { r["outcome"] = runner.LandChecksFailed })
			case "files -1":
				damageReceipt(t, path, func(r map[string]any) { r["files"] = -1 })
			}
			l := g.redeliver(c, g.restartedHost())
			if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			q := g.landRequest(c.ID)
			if g.eng.lands.Load() != 1 {
				t.Fatalf("%d land execs", g.eng.lands.Load())
			}
			if got := g.remoteGit("rev-list", "--count", before+"..main"); got != "1" {
				t.Fatalf("main gained %s commits", got)
			}
			verifications := g.count(`SELECT count(*) FROM repo_deploy_verifications`)
			if name == "intact" {
				if l.Outcome != runner.LandLanded || q.status != "landed" || q.pushed == nil || !*q.pushed || verifications != 1 {
					t.Fatalf("intact: %+v %+v (%d verifications)", l, q, verifications)
				}
				return
			}
			if l.Outcome != runner.LandUncertain || l.Pushed || q.status != "uncertain" || q.pushed != nil || q.landed != "" || q.files != nil {
				t.Fatalf("damaged: %+v %+v", l, q)
			}
			if verifications != 0 {
				t.Fatal("a damaged receipt started a deploy verification")
			}
			if msg := g.lastMessageTo(a.orch, "Landing %"); strings.Contains(msg, "This land pushed nothing") || strings.Contains(msg, "again to retry it") || !strings.Contains(msg, "may or may not have pushed") {
				t.Fatalf("told %q", msg)
			}
			if n := g.count(`SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`); n != 0 {
				t.Fatalf("%d leases held", n)
			}
		})
	}
}

// The server rejects inconsistent current-protocol payloads bound by a valid, replayed receipt,
// with no digest to catch them: each is uncertain, stores nothing invalid, and reconciliation
// completes.
func TestV2LandServerRejectsInconsistentReplays(t *testing.T) {
	t.Parallel()
	g, runs := landRigWith(t, 1, deployGates)
	a := runs[0]
	sha := a.commit(t, "change a", map[string]string{"a.txt": "a\n"})
	if code, out := g.sockMove(a.id, a.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		t.Fatalf("into land: %d %s", code, out)
	}
	base := g.remoteGit("rev-parse", "main")
	pushed := strings.Repeat("e", 40)
	for _, tc := range []struct {
		name   string
		mutate func(*runner.LandResult)
	}{
		{"branch differs from the receipt", func(l *runner.LandResult) { l.Branch = "other" }},
		{"invalid branch", func(l *runner.LandResult) { l.Branch, l.Receipt.Branch = "a..b", "a..b" }},
		{"null check", func(l *runner.LandResult) { l.Checks = append(l.Checks, runner.GateOutcome{}) }},
		{"checks_failed that pushed", func(l *runner.LandResult) { l.Outcome = runner.LandChecksFailed }},
		{"files -1", func(l *runner.LandResult) { l.Files = -1 }},
		{"attempts -1", func(l *runner.LandResult) { l.Attempts = -1 }},
	} {
		c := g.heldLand(a, "", nil)
		cmds, err := g.reg.Claim(t.Context(), "host-a", fleet.ClaimOptions{Replay: true}, time.Now())
		if err != nil || len(cmds) != 1 {
			t.Fatalf("%s: redelivery %+v %v", tc.name, cmds, err)
		}
		rc := receiptFor(t, cmds[0])
		rc.Replayed = true
		l := runner.LandResult{Outcome: runner.LandLanded, Sha: sha, Base: base, Landed: pushed, Range: base + ".." + pushed, Pushed: true,
			Protocol: runner.LandProtocol, Branch: "main", Rechecked: true, Attempts: 1, Files: 1, Receipt: rc,
			Deploy: &runner.DeployConfig{VersionURL: "https://deploy.example.com/version"},
			Checks: []runner.GateOutcome{{Name: "readme", Required: true, Result: runner.GatePass}}}
		tc.mutate(&l)
		g.reportLand(cmds[0], l)
		if err := g.h.srv.wf.ReconcileLand(t.Context()); err != nil {
			t.Fatalf("%s: reconcile: %v", tc.name, err)
		}
		q := g.landRequest(c.ID)
		if q.status != "uncertain" || q.pushed != nil || q.landed != "" || q.files != nil || q.rng != nil {
			t.Fatalf("%s: %+v", tc.name, q)
		}
	}
	if n := g.count(`SELECT count(*) FROM repo_deploy_verifications`); n != 0 {
		t.Fatal("an inconsistent payload started a deploy verification")
	}
}
