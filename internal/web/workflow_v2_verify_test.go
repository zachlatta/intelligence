package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zachlatta/intelligence/internal/fleet"
	"github.com/zachlatta/intelligence/internal/hostclient"
	"github.com/zachlatta/intelligence/internal/runner"
	"github.com/zachlatta/intelligence/internal/workflow"
)

// fakeDeploy is a deploy's version endpoint: it reports what version returns on every poll.
type fakeDeploy struct {
	srv     *httptest.Server
	version func() string
	polls   atomic.Int64
}

func newFakeDeploy(t *testing.T, version func() string) *fakeDeploy {
	t.Helper()
	d := &fakeDeploy{version: version}
	d.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		d.polls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"status":"ok","version":%q,"database":"ok"}`, d.version())
	}))
	t.Cleanup(d.srv.Close)
	return d
}

func (g *v2Rig) verificationStatuses() map[string]int {
	g.t.Helper()
	rows, err := g.d.Owner.Query(g.t.Context(), `SELECT status, count(*) FROM repo_deploy_verifications GROUP BY status`)
	if err != nil {
		g.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var s string
		var n int
		_ = rows.Scan(&s, &n)
		out[s] = n
	}
	return out
}

func (g *v2Rig) lastMessageTo(agent, like string) string {
	g.t.Helper()
	var text string
	if err := g.d.Owner.QueryRow(g.t.Context(), `SELECT args->>'text' FROM commands WHERE kind = 'send_message' AND args->>'agentId' = $1
		AND args->>'text' LIKE $2 ORDER BY created_at DESC, id DESC LIMIT 1`, agent, like).Scan(&text); err != nil {
		g.t.Fatalf("no message like %q to %s: %v", like, agent, err)
	}
	return text
}

// deliverHolding plays host-a as deliver does, but claims and holds back every command of kind
// hold, unrun; finish runs them.
func (g *v2Rig) deliverHolding(hold string) (held []fleet.Command) {
	g.t.Helper()
	ctx := g.t.Context()
	for range 10 {
		cmds, err := g.reg.Claim(ctx, "host-a", fleet.ClaimOptions{}, time.Now())
		if err != nil {
			g.t.Fatal(err)
		}
		if len(cmds) == 0 {
			return held
		}
		for _, c := range cmds {
			if c.Kind == hold {
				held = append(held, c)
				continue
			}
			g.finish(c)
		}
	}
	g.t.Fatal("host-a never ran out of commands")
	return nil
}

// finish runs a claimed command on host-a and reports it.
func (g *v2Rig) finish(c fleet.Command) {
	g.t.Helper()
	ctx := g.t.Context()
	res, err := g.w.Execute(ctx, hostclient.Command{ID: c.ID, Kind: c.Kind, Args: c.Args})
	u := hostclient.CommandUpdate{ID: c.ID, Status: hostclient.CommandSucceeded}
	u.Result, _ = json.Marshal(res)
	if err != nil {
		u.Status, u.Error = hostclient.CommandFailed, err.Error()
	}
	if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
		g.t.Fatal(err)
	}
	if err := g.h.srv.wf.CommandUpdated(ctx, c.ID); err != nil {
		g.t.Fatal(err)
	}
}

// landOne commits a change in r, moves it into its land step and asks to land it.
func (g *v2Rig) landOne(r landRun, msg string, files map[string]string) {
	g.t.Helper()
	r.commit(g.t, msg, files)
	if code, out := g.sockMove(r.id, r.orch, `{"move":"next","summary":"built it"}`); code != http.StatusOK {
		g.t.Fatalf("into land: %d %s", code, out)
	}
	if code, out := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK {
		g.t.Fatalf("land: %d %s", code, out)
	}
}

// A deploy endpoint that never reports the landed commit: the land lands, verification waits its
// deploy_timeout and fails, and the report policy has the orchestrator report it with the
// evidence. Nothing is reverted, and the run can carry on once it is reported.
func TestV2DeployVerificationTimesOutAndReports(t *testing.T) {
	t.Parallel()
	dep := newFakeDeploy(t, func() string { return strings.Repeat("0", 40) })
	g, runs := landRigWith(t, 1, "deploy_version_url: "+dep.srv.URL+"/healthz\ndeploy_timeout: 1s\n"+
		"checks:\n  - {name: readme, run: test -f README.md}\n")
	ctx := t.Context()
	r := runs[0]
	g.landOne(r, "add a", map[string]string{"a.txt": "a\n"})
	held := g.deliverHolding(hostclient.RunContainerVerifyKind)
	if g.landStatuses()["landed"] != 1 || len(held) != 1 || g.verificationStatuses()["verifying"] != 1 {
		t.Fatalf("after the land: %v, %d verify commands, %v", g.landStatuses(), len(held), g.verificationStatuses())
	}
	landed := g.remoteGit("rev-parse", "main")
	// While the deploy is verified the run stays at its land step, and land says so.
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"next"}`); code != http.StatusConflict || !strings.Contains(msg, "verifying the deploy") {
		t.Fatalf("next while verifying: %d %s", code, msg)
	}
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK || !strings.Contains(msg, "verifying its deploy") {
		t.Fatalf("land while verifying: %d %s", code, msg)
	}
	g.finish(held[0])
	if st := g.verificationStatuses(); st["timed_out"] != 1 {
		t.Fatalf("verification: %v", st)
	}
	if dep.polls.Load() < 2 {
		t.Fatalf("the deploy was polled %d times", dep.polls.Load())
	}
	var policy, sha, detail, seen string
	var polls int
	if err := g.d.Owner.QueryRow(ctx, `SELECT policy, sha, detail, seen, polls FROM repo_deploy_verifications WHERE run_id = $1`, r.id).
		Scan(&policy, &sha, &detail, &seen, &polls); err != nil {
		t.Fatal(err)
	}
	if policy != "report" || sha != landed || seen != strings.Repeat("0", 40) || polls < 2 || !strings.Contains(detail, "never reported "+landed[:12]) {
		t.Fatalf("verification: %s %s %q %q %d", policy, sha, detail, seen, polls)
	}
	if got := g.remoteGit("rev-parse", "main"); got != landed {
		t.Fatalf("main moved to %s under the report policy", got)
	}
	verifying := g.lastMessageTo(r.orch, "Landed %")
	if !strings.Contains(verifying, "verifies the deploy") || !strings.Contains(verifying, dep.srv.URL) {
		t.Fatalf("the landed message: %s", verifying)
	}
	told := g.lastMessageTo(r.orch, "The deploy of %")
	for _, want := range []string{"failed its verification", "Report it", "intelligence workflow ask", "never reported " + landed[:12]} {
		if !strings.Contains(told, want) {
			t.Errorf("the report lacks %q:\n%s", want, told)
		}
	}
	var events int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind = 'deploy_failed'`, r.id).Scan(&events)
	if events != 1 {
		t.Fatalf("%d deploy_failed events", events)
	}
	status, _, step := g.run(r.id)
	if status != workflow.Running || step != 1 {
		t.Fatalf("run is %s at step %d", status, step)
	}
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK || !strings.Contains(msg, "failed verification") {
		t.Fatalf("land after the failure: %d %s", code, msg)
	}
	g.seenLive(r.id)
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"next","summary":"reported"}`); code != http.StatusOK {
		t.Fatalf("next after reporting: %d %s", code, msg)
	}
}

// This repository's own deploy verification, as its gates.yaml ships it: a land verifies against
// the Intelligence server itself (intelligence:healthz), under the report policy, for its
// deploy_timeout, and the host's verify command lives that long and the margin, no longer.
func TestV2SelfDeployVerificationUsesTheShippedConfig(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "..", runner.GatesFile))
	if err != nil {
		t.Fatal(err)
	}
	var keys strings.Builder
	for _, line := range strings.Split(string(src), "\n") {
		if strings.HasPrefix(line, "deploy_") {
			keys.WriteString(line + "\n")
		}
	}
	g, runs := landRigWith(t, 1, keys.String()+"checks:\n  - {name: readme, run: test -f README.md}\n")
	ctx := t.Context()
	r := runs[0]
	g.landOne(r, "add a", map[string]string{"a.txt": "a\n"})
	held := g.deliverHolding(hostclient.RunContainerVerifyKind)
	if g.landStatuses()["landed"] != 1 || len(held) != 1 || g.verificationStatuses()["verifying"] != 1 {
		t.Fatalf("after the land: %v, %d verify commands, %v", g.landStatuses(), len(held), g.verificationStatuses())
	}
	var url, policy, sha string
	var timeout int
	if err := g.d.Owner.QueryRow(ctx, `SELECT version_url, policy, timeout_seconds, sha FROM repo_deploy_verifications WHERE run_id = $1`, r.id).
		Scan(&url, &policy, &timeout, &sha); err != nil {
		t.Fatal(err)
	}
	if url != runner.SelfDeployURL || policy != runner.DeployReport || timeout != int((30*time.Minute)/time.Second) || sha != g.remoteGit("rev-parse", "main") {
		t.Fatalf("verification: %s %s %ds %s", url, policy, timeout, sha)
	}
	var lives time.Duration
	if err := g.d.Owner.QueryRow(ctx, `SELECT extract(epoch FROM expires_at - created_at)::bigint * 1000000000 FROM commands WHERE id = $1`, held[0].ID).
		Scan(&lives); err != nil {
		t.Fatal(err)
	}
	if lives != time.Hour {
		t.Fatalf("the verify command lives %s", lives)
	}
	if msg := g.lastMessageTo(r.orch, "Landed %"); !strings.Contains(msg, "verifies the deploy") || !strings.Contains(msg, runner.SelfDeployURL) {
		t.Fatalf("the landed message: %s", msg)
	}
	// the new version waits for a database dump, and then gives up on it
	if _, err := g.d.Owner.Exec(ctx, `INSERT INTO deploy_waits (server, version, status, detail, until) VALUES ('new', $1, 'waiting', 'it waits for a dump', now())`, sha); err != nil {
		t.Fatal(err)
	}
	if code, msg := g.sockMove(r.id, r.orch, `{"move":"land"}`); code != http.StatusOK || !strings.Contains(msg, "it waits for a dump") {
		t.Fatalf("land while the new version waits: %d %s", code, msg)
	}
	if _, err := g.d.Owner.Exec(ctx, `UPDATE deploy_waits SET status = 'gave_up', detail = 'the dump is stuck', seen_at = now() + interval '1 minute'`); err != nil {
		t.Fatal(err)
	}
	u := hostclient.CommandUpdate{ID: held[0].ID, Status: hostclient.CommandSucceeded}
	u.Result, _ = json.Marshal(hostclient.CommandResult{RunContainer: &hostclient.RunContainerResult{Verify: &runner.VerifyResult{Outcome: runner.VerifyTimedOut, Sha: sha, Detail: "never reported it"}}})
	if err := g.reg.UpdateCommand(ctx, "host-a", u, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := g.h.srv.wf.CommandUpdated(ctx, held[0].ID); err != nil {
		t.Fatal(err)
	}
	if told := g.lastMessageTo(r.orch, "The deploy of %"); !strings.Contains(told, "never reported it. The new version") || !strings.Contains(told, "the dump is stuck") {
		t.Fatalf("the report does not say why: %s", told)
	}
}

// With deploy_on_failure: auto_revert, the deploy reports the landed commit but a smoke check
// fails: the runner's revert of the landed range lands through the land service (under the lease,
// rechecked), main's tree is back where it was, and the run fails with the evidence.
func TestV2DeploySmokeFailureAutoRevertsThroughTheLandService(t *testing.T) {
	t.Parallel()
	var g *v2Rig
	dep := newFakeDeploy(t, func() string { return g.remoteGit("rev-parse", "main") })
	g, runs := landRigWith(t, 1, "deploy_version_url: "+dep.srv.URL+"/healthz\ndeploy_on_failure: auto_revert\n"+
		"checks:\n  - {name: readme, run: test -f README.md}\n  - {name: smoke, run: 'test ! -f broken.txt || { echo the deploy is broken; exit 1; }', smoke: true}\n")
	ctx := t.Context()
	r := runs[0]
	before := g.remoteGit("rev-parse", "main")
	treeBefore := g.remoteGit("rev-parse", "main^{tree}")
	g.landOne(r, "break it", map[string]string{"broken.txt": "x\n"})
	g.deliverUntil("the land and its revert landed", func() bool { return g.landStatuses()["landed"] == 2 })
	var landed string
	if err := g.d.Owner.QueryRow(ctx, `SELECT landed_sha FROM repo_land_requests WHERE run_id = $1 AND kind = 'land'`, r.id).Scan(&landed); err != nil {
		t.Fatal(err)
	}

	var kind, revertSha string
	var rechecked bool
	if err := g.d.Owner.QueryRow(ctx, `SELECT kind, sha, rechecked FROM repo_land_requests WHERE run_id = $1 ORDER BY id DESC LIMIT 1`, r.id).
		Scan(&kind, &revertSha, &rechecked); err != nil || kind != "revert" || !rechecked {
		t.Fatalf("the revert's land request: %s %s rechecked %t (%v)", kind, revertSha, rechecked, err)
	}
	var status, vRevert, checks string
	if err := g.d.Owner.QueryRow(ctx, `SELECT status, revert_sha, checks::text FROM repo_deploy_verifications WHERE run_id = $1`, r.id).
		Scan(&status, &vRevert, &checks); err != nil || status != "smoke_failed" || vRevert != revertSha || !strings.Contains(checks, "the deploy is broken") {
		t.Fatalf("verification: %s %s %s (%v)", status, vRevert, checks, err)
	}
	if tree := g.remoteGit("rev-parse", "main^{tree}"); tree != treeBefore {
		t.Fatalf("main's tree after the revert is %s, want %s", tree, treeBefore)
	}
	if parent := g.remoteGit("rev-parse", "main^"); parent != landed {
		t.Fatalf("the revert sits on %s, want the landed %s (no force)", parent, landed)
	}
	if n := g.remoteGit("rev-list", "--count", before+"..main"); n != "2" {
		t.Fatalf("main gained %s commits, want the land and its revert", n)
	}
	var live int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM repo_land_leases WHERE released_at IS NULL`).Scan(&live)
	if live != 0 {
		t.Fatalf("%d leases still held", live)
	}
	st, _, _ := g.run(r.id)
	var runErr string
	_ = g.d.Owner.QueryRow(ctx, `SELECT error FROM workflow_runs WHERE id = $1`, r.id).Scan(&runErr)
	if st != workflow.Failed || !strings.Contains(runErr, "reverted") || !strings.Contains(runErr, "the deploy is broken") {
		t.Fatalf("run is %s: %q", st, runErr)
	}
	told := g.lastMessageTo(r.orch, "The deploy failed its verification, and the land service reverted it%")
	if !strings.Contains(told, "smoke check smoke") || !strings.Contains(told, "marked failed") {
		t.Fatalf("the orchestrator's message: %s", told)
	}
	var events int
	_ = g.d.Owner.QueryRow(ctx, `SELECT count(*) FROM workflow_run_events WHERE run_id = $1 AND kind IN ('deploy_failed', 'fail')`, r.id).Scan(&events)
	if events != 2 {
		t.Fatalf("%d deploy_failed and fail events, want 2", events)
	}
}

// When a run fails because its deploy verification failed and the land service auto-reverted it,
// any live run waiting on it (status --waiting-on <holder>) has its wait cleared, receives the
// run-ended notice event, and has its orchestrator resumed.
func TestV2DeployFailureRevertWakesWaiter(t *testing.T) {
	t.Parallel()
	var g *v2Rig
	var holderID, waiterID string
	var waited atomic.Bool
	dep := newFakeDeploy(t, func() string {
		// Waiter starts waiting on holder after holder's initial land, while verification is in flight.
		if waiterID != "" && waited.CompareAndSwap(false, true) {
			if code, body := g.moveCode(waiterID, `{"move":"status","now":"Waiting on deploy verification","waitingOn":"`+holderID+`"}`); code != http.StatusOK {
				t.Errorf("waiter status: %d %s", code, body)
			}
		}
		return g.remoteGit("rev-parse", "main")
	})
	g, runs := landRigWith(t, 2, "deploy_version_url: "+dep.srv.URL+"/healthz\ndeploy_on_failure: auto_revert\n"+
		"checks:\n  - {name: readme, run: test -f README.md}\n  - {name: smoke, run: 'test ! -f broken.txt || { echo the deploy is broken; exit 1; }', smoke: true}\n")
	ctx := t.Context()
	holder, waiter := runs[0], runs[1]
	holderID, waiterID = holder.id, waiter.id
	if _, err := g.d.Owner.Exec(ctx, `UPDATE workflow_runs SET step = 1 WHERE id = $1`, waiter.id); err != nil {
		t.Fatal(err)
	}

	// Holder lands, verification fails, and auto-revert lands, failing holder through finishRevert.
	g.landOne(holder, "break it", map[string]string{"broken.txt": "x\n"})
	g.deliverUntil("the land and its revert landed", func() bool { return g.landStatuses()["landed"] == 2 })
	if !waited.Load() {
		t.Fatal("deploy version endpoint was never polled during verification")
	}
	if st, _, _ := g.run(holder.id); st != workflow.Failed {
		t.Fatalf("holder status = %s, want %s", st, workflow.Failed)
	}
	var waitingOn string
	if err := g.d.Owner.QueryRow(ctx, `SELECT activity_waiting_on FROM workflow_runs WHERE id = $1`, waiter.id).Scan(&waitingOn); err != nil || waitingOn != "" {
		t.Fatalf("waiter still waits on %q (err=%v)", waitingOn, err)
	}
	var eventText string
	if err := g.d.Owner.QueryRow(ctx, `SELECT text FROM workflow_run_events WHERE run_id = $1 AND kind = 'message' ORDER BY id DESC LIMIT 1`, waiter.id).Scan(&eventText); err != nil {
		t.Fatalf("waiter has no notice event after holder failed verification: %v", err)
	}
	if !strings.Contains(eventText, holder.id) || !strings.Contains(eventText, workflow.Failed) {
		t.Fatalf("waiter notice event = %q, want holder id %s and status %s", eventText, holder.id, workflow.Failed)
	}
	told := g.lastMessage(waiter.id)
	if !strings.Contains(told, holder.id) || !strings.Contains(told, workflow.Failed) || !strings.Contains(strings.ToLower(told), "claim") {
		t.Fatalf("waiter resume message = %q, want holder id %s, status %s, and claim notice", told, holder.id, workflow.Failed)
	}
}
